package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"github.com/chzyer/readline"
	ada "github.com/miantiao-me/ada/src"
	"github.com/miantiao-me/ada/src/wire"
	"github.com/muesli/cancelreader"
	"golang.org/x/term"
)

// Wait for an in-flight cancellation before releasing the reader or restoring
// terminal settings. The file itself stays open for the caller.
func interruptibleReader(ctx context.Context, file *os.File) (io.Reader, func(), error) {
	reader, err := cancelreader.NewReader(file)
	if err != nil {
		return nil, nil, err
	}
	cancelled := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		reader.Cancel()
		close(cancelled)
	})
	return reader, func() {
		if !stop() {
			<-cancelled
		}
		reader.Close()
	}, nil
}

// Prompt only on an attached terminal. A pipe may contain the next prompt,
// so it must never supply an approval.
func cliApproval(stdin *os.File, activity io.Writer) ada.Approve {
	return terminalApproval(stdin, activity, nil)
}

func terminalApproval(stdin *os.File, activity io.Writer, editor *lineEditor) ada.Approve {
	stderr, _ := activity.(*os.File)
	if stderr == nil || !term.IsTerminal(int(stderr.Fd())) {
		return nil
	}
	input := stderr
	if stdin != nil && term.IsTerminal(int(stdin.Fd())) {
		input = stdin
	}
	mu := &terminalDialog
	return func(ctx context.Context, q ada.Ask) ada.Answer {
		mu.Lock()
		defer mu.Unlock()
		if ctx.Err() != nil {
			return ada.Deny
		}
		status := terminalStatus(activity)
		status.blocked("permission")
		defer status.report("working")
		preview, message := terminalApprovalPrompt(q, terminalColors(activity))
		if editor != nil {
			// A long diff may take time to render. Collect input as normal
			// until the preview is complete and the decision prompt is ready.
			fmt.Fprint(promptWriter{editor, editor.tty}, preview)
			line, err := editor.dialog(ctx, message+"\n", true)
			if err != nil || ctx.Err() != nil {
				return ada.Deny
			}
			return approvalAnswer(q, line)
		}
		tty := reopenTerminal(input)
		if tty != nil {
			defer tty.Close()
		} else if input == stdin {
			tty = stdin
		} else {
			return ada.Deny
		}
		reader, release, err := interruptibleReader(ctx, tty)
		if err != nil {
			return ada.Deny
		}
		defer release()

		fmt.Fprint(activity, preview, message)
		delimiter := byte('\n')
		if runtime.GOOS == "windows" {
			// The Windows console reader delivers Enter as a carriage return.
			delimiter = '\r'
		}
		line, err := bufio.NewReader(reader).ReadSlice(delimiter)
		if err != nil || ctx.Err() != nil {
			return ada.Deny
		}
		return approvalAnswer(q, string(line))
	}
}

func approvalPrompt(q ada.Ask) (string, string) {
	var out strings.Builder
	if q.Label != "" {
		fmt.Fprintf(&out, "[%s] ", plain(q.Label))
	}
	fmt.Fprintln(&out, plain(q.ApprovalSummary()))
	if q.Tool != "bash" && len(q.WritePaths) != 0 {
		fmt.Fprintln(&out, plain(q.WritePathSummary()))
	}
	if q.Diff != "" {
		fmt.Fprintln(&out, plain(strings.TrimRight(q.Diff, "\n")))
	}
	preview := out.String()
	out.Reset()
	fmt.Fprintf(&out, "Allow %s? [y]es / [N]o", plain(q.Tool))
	if len(q.Rules) > 0 {
		fmt.Fprintf(&out, " / [s]ession / [a]lways (%s)", plain(strings.Join(q.Rules, ", ")))
	}
	return preview, out.String() + " "
}

func approvalAnswer(q ada.Ask, line string) ada.Answer {
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return ada.Allow
	case "s", "session":
		if len(q.Rules) > 0 {
			return ada.AllowSession
		}
	case "a", "always":
		if len(q.Rules) > 0 {
			return ada.Always
		}
	}
	return ada.Deny
}

var terminalDialog sync.Mutex

func cliQuestion(stdin *os.File, activity io.Writer, cancel context.CancelFunc, repl *lineEditor) ada.QuestionHandler {
	stderr, ok := activity.(*os.File)
	if stdin == nil || !term.IsTerminal(int(stdin.Fd())) || !ok || !term.IsTerminal(int(stderr.Fd())) {
		return nil
	}
	return func(ctx context.Context, p wire.Object) (wire.Object, error) {
		terminalDialog.Lock()
		defer terminalDialog.Unlock()
		status := terminalStatus(activity)
		status.blocked("question")
		defer status.report("working")
		if repl != nil {
			return answerQuestions(ctx, p, repl.ask)
		}
		editor := newLineEditor(stdin, stderr)
		if err := editor.open(); err != nil {
			return nil, err
		}
		defer editor.close()
		return answerQuestions(ctx, p, func(ctx context.Context, message string) (string, error) {
			fmt.Fprint(activity, message)
			line, err := editor.read(ctx, editBuffer(), "> ", nil, false)
			if errors.Is(err, readline.ErrInterrupt) {
				cancel()
			}
			return line.text, err
		})
	}
}

func answerQuestions(ctx context.Context, p wire.Object, ask func(context.Context, string) (string, error)) (wire.Object, error) {
	var answers []any
	for _, item := range wire.Arr(p["questions"]) {
		q := wire.Obj(item)
		var message strings.Builder
		fmt.Fprintln(&message, plain(wire.Str(q["question"])))
		options := wire.Arr(q["options"])
		for i, v := range options {
			fmt.Fprintf(&message, "  %d. %s\n", i+1, plain(wire.Str(v)))
		}
		if q["multiple"] == true {
			fmt.Fprintln(&message, "Separate choices with commas.")
		}
		if rec := wire.Str(q["recommended"]); rec != "" {
			fmt.Fprintln(&message, "Suggested:", plain(rec))
		}
		line, err := ask(ctx, message.String())
		if err != nil || ctx.Err() != nil || strings.TrimSpace(line) == "" || len(line) >= bufio.MaxScanTokenSize {
			return nil, errors.New("question cancelled")
		}
		choice := func(v string) string {
			v = strings.TrimSpace(v)
			n, _ := strconv.Atoi(v)
			if n > 0 && n <= len(options) {
				return wire.Str(options[n-1])
			}
			return v
		}
		if q["multiple"] == true {
			parts := strings.Split(line, ",")
			for i, v := range parts {
				parts[i] = choice(v)
			}
			answers = append(answers, parts)
		} else {
			answers = append(answers, choice(line))
		}
	}
	return wire.Object{"answers": answers}, nil
}
