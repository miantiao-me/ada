package cli

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"

	ada "github.com/miantiao-me/ada/src"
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
	var mu sync.Mutex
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
			choices += " / [a]lways (" + plain(strings.Join(q.Rules, ", ")) + ")"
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
			case "a", "always":
				if len(q.Rules) > 0 {
					return ada.Always
				}
			}
		}
		return ada.Deny
	}
}
