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

// Prompt only on an attached terminal. A pipe may contain the next prompt,
// so it must never supply an approval.
func cliApproval(stdin *os.File, activity io.Writer) ada.Approve {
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
		tty := reopenTerminal(input)
		if tty != nil {
			defer tty.Close()
		} else if input == stdin {
			tty = stdin
		} else {
			return ada.Deny
		}
		reader, err := cancelreader.NewReader(tty)
		if err != nil {
			return ada.Deny
		}
		defer reader.Close()
		cancelled := make(chan struct{})
		stop := context.AfterFunc(ctx, func() {
			reader.Cancel()
			close(cancelled)
		})
		defer func() {
			if !stop() {
				<-cancelled
			}
		}()

		if q.Label != "" {
			fmt.Fprintf(activity, "[%s] ", plain(q.Label))
		}
		fmt.Fprintln(activity, plain(q.ApprovalSummary()))
		if q.Tool != "bash" && len(q.WritePaths) != 0 {
			fmt.Fprintln(activity, plain(q.WritePathSummary()))
		}
		if q.Diff != "" {
			fmt.Fprintln(activity, plain(strings.TrimRight(q.Diff, "\n")))
		}
		choices := "[y]es / [N]o"
		if len(q.Rules) > 0 {
			choices += " / [s]ession / [a]lways (" + plain(strings.Join(q.Rules, ", ")) + ")"
		}
		fmt.Fprintf(activity, "Allow %s? %s ", plain(q.Tool), choices)
		delimiter := byte('\n')
		if runtime.GOOS == "windows" {
			// The Windows console reader delivers Enter as a carriage return.
			delimiter = '\r'
		}
		line, err := bufio.NewReader(reader).ReadSlice(delimiter)
		if err == nil && ctx.Err() == nil {
			switch strings.ToLower(strings.TrimSpace(string(line))) {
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
		}
		return ada.Deny
	}
}

var terminalDialog sync.Mutex

func terminalEditor(input io.Reader, output io.Writer, prompt string) (*readline.Instance, error) {
	cfg := &readline.Config{
		Prompt: prompt, Stdin: io.NopCloser(input), Stdout: output, Stderr: output,
		DisableAutoSaveHistory: true, EOFPrompt: "\n",
	}
	if input == os.Stdin {
		// readline translates Windows console key events before editing.
		cfg.Stdin = io.NopCloser(readline.Stdin)
	} else {
		// A transient question must not replace the REPL's resize handler.
		cfg.FuncOnWidthChanged = func(func()) {}
	}
	return readline.NewEx(cfg)
}

func cliQuestion(stdin *os.File, activity io.Writer, cancel context.CancelFunc) ada.QuestionHandler {
	if stdin == nil || !term.IsTerminal(int(stdin.Fd())) || cliApproval(stdin, activity) == nil {
		return nil
	}
	return func(ctx context.Context, p wire.Object) (wire.Object, error) {
		terminalDialog.Lock()
		defer terminalDialog.Unlock()
		tty := reopenTerminal(stdin)
		if tty == nil {
			tty = stdin
		} else {
			defer tty.Close()
		}
		reader, err := cancelreader.NewReader(tty)
		if err != nil {
			return nil, err
		}
		defer reader.Close()
		cancelled := make(chan struct{})
		stop := context.AfterFunc(ctx, func() { reader.Cancel(); close(cancelled) })
		defer func() {
			if !stop() {
				<-cancelled
			}
		}()
		editor, err := terminalEditor(reader, activity, "> ")
		if err != nil {
			return nil, err
		}
		defer editor.Close()
		var answers []any
		for _, item := range wire.Arr(p["questions"]) {
			q := wire.Obj(item)
			fmt.Fprintln(activity, plain(wire.Str(q["question"])))
			options := wire.Arr(q["options"])
			for i, v := range options {
				fmt.Fprintf(activity, "  %d. %s\n", i+1, plain(wire.Str(v)))
			}
			if q["multiple"] == true {
				fmt.Fprintln(activity, "Separate choices with commas.")
			}
			if rec := wire.Str(q["recommended"]); rec != "" {
				fmt.Fprintln(activity, "Suggested:", plain(rec))
			}
			line, err := editor.Readline()
			if errors.Is(err, readline.ErrInterrupt) {
				cancel()
			}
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
}
