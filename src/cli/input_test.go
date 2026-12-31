package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/chzyer/readline"
	ada "github.com/miantiao-me/ada/src"
)

func TestModifiedKeys(t *testing.T) {
	for _, test := range []struct {
		input string
		want  rune
	}{
		{"\x1b[13;5u", ctrlEnter}, {"\x1b[27;5;13~", ctrlEnter},
		{"\x1b[13;2u", shiftEnter}, {"\x1b[27;2;13~", shiftEnter},
		{"\x1b[13;5:1u", ctrlEnter}, {"\x1b[13;5:3u", 0},
		{"\x1b[13;69u", ctrlEnter}, {"\x1b[57414;5u", ctrlEnter},
		{"\x1b[13u", '\r'}, {"\x1b[57414u", '\r'}, {"\x1b[27u", '\x1b'},
		{"\x1b[106;5u", '\n'}, {"\x1b[105;5u", '\t'}, {"\x1b[99;5u", '\x03'},
		{"\x1b[27;5;117~", '\x15'}, {"\x1b[112;5u", '\x10'},
		{"\x1b[98;3u", readline.MetaBackward}, {"\x1b[127;3u", readline.MetaBackspace},
		{"\x1b[97;2u", 'A'}, {"\x1b[20013u", '中'}, {"\x1b[?1u", 0},
	} {
		for i := range len(test.input) {
			if _, n := decodeKey(test.input[:i]); n != 0 {
				t.Fatalf("consumed incomplete key %q", test.input[:i])
			}
		}
		if key, n := decodeKey(test.input + "x"); key != test.want || n != len(test.input) {
			t.Errorf("%q decoded as %d in %d bytes, want %d in %d", test.input, key, n, test.want, len(test.input))
		}
	}
}

func TestLineDialogOwnsPaste(t *testing.T) {
	tty, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer tty.Close()
	for _, tc := range []struct {
		pasted, want string
		approval     bool
	}{
		{"yes\x1b[13uno", "", true},
		{"yes\x1b[27;5;99~", "", true},
		{"yes\x03no", "", true},
		{"y\x1b[101us", "", true},
		{"yes\r\nno", "", true},
		{"yes", "yes", true},
		{"one\r\ntwo\nthree", "one two three", false},
	} {
		e := newLineEditor(nil, tty)
		input := ansi.BracketedPasteStart + tc.pasted + ansi.BracketedPasteEnd + "\r"
		e.keys = make(chan string, len(input)+1)
		for i := range len(input) {
			e.keys <- input[i : i+1]
		}
		e.keys <- "after"
		close(e.keys)
		line, err := e.read(t.Context(), editBuffer(), "> ", nil, tc.approval)
		if err != nil || line.text != tc.want || e.pasteTarget != noPaste || e.input != "" || len(e.keys) != 1 {
			t.Errorf("pasted %q returned %q, %v with %d chunks left", tc.pasted, line, err, len(e.keys))
		}
	}
}

func TestCancelledDialogDiscardsRemainingPaste(t *testing.T) {
	tty, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer tty.Close()
	synctest.Test(t, func(t *testing.T) {
		e := newLineEditor(nil, tty)
		e.input = ansi.BracketedPasteStart + "private"
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if _, err := e.read(ctx, editBuffer(), "> ", nil, false); err != context.DeadlineExceeded {
			t.Fatalf("dialog returned %v", err)
		}
		e.input = " tail\r/exit\r" + ansi.BracketedPasteEnd + pasteKeys("fresh") + "\r"
		line, err := e.read(t.Context(), e.draft, lineMarker, nil, false)
		if err != nil || line.text != "fresh" || e.pasteTarget != noPaste || e.input != "" || len(e.pending) != 0 {
			t.Fatalf("resumed draft = %q, %v, remaining input = %q, queued = %d", line.text, err, e.input, len(e.pending))
		}
	})
}

func TestLoginPasteDoesNotDelayPrompt(t *testing.T) {
	tty, err := os.CreateTemp(t.TempDir(), "tty")
	if err != nil {
		t.Fatal(err)
	}
	defer tty.Close()
	synctest.Test(t, func(t *testing.T) {
		for _, tc := range []struct{ keys, want string }{
			{"fresh\r", "fresh"}, // ESC+f would otherwise be a shortcut.
			{"[20ordinary\r", "[20ordinary"},
			{"[200~private-fixture\r" + ansi.BracketedPasteEnd + "fresh\r", "fresh"},
		} {
			e := newLineEditor(nil, tty)
			e.state = new(readline.State)
			e.input = "\x1b"
			e.keys = make(chan string, 1)
			e.wake = func() { e.keys <- "" }
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			e.discardLoginInput(ctx)
			if ctx.Err() != nil {
				t.Fatal("sign-in cleanup blocked before the error or prompt")
			}
			cancel()
			go func() {
				time.Sleep(time.Hour)
				e.mu.Lock()
				if e.prompt.text != lineMarker {
					t.Errorf("missing prompt before next input: %q", e.prompt.text)
				}
				e.mu.Unlock()
				e.keys <- tc.keys
				close(e.keys)
			}()
			if line, err := e.next(t.Context()); err != nil || line.text != tc.want {
				t.Errorf("after ESC: line = %q, %v, want %q", line, err, tc.want)
			}
		}
	})
	if output, err := os.ReadFile(tty.Name()); err != nil || strings.Contains(string(output), "private-fixture") {
		t.Fatalf("sign-in paste echoed: %q, %v", output, err)
	}
}

func TestLoginPasteSplitAtKeyboardWake(t *testing.T) {
	tty, err := os.CreateTemp(t.TempDir(), "tty")
	if err != nil {
		t.Fatal(err)
	}
	defer tty.Close()
	for split := 1; split <= len(ansi.BracketedPasteStart); split++ {
		e := newLineEditor(nil, tty)
		e.state = new(readline.State)
		e.input = ansi.BracketedPasteStart[:split]
		tail := ansi.BracketedPasteStart[split:] + "private-fixture\r\n" + ansi.BracketedPasteEnd
		e.keys = make(chan string, len(tail)+2)
		e.wake = func() {
			e.keys <- ""
			for i := range len(tail) {
				e.keys <- tail[i : i+1]
			}
			e.keys <- "fresh\r"
			close(e.keys)
		}
		e.discardLoginInput(t.Context())
		if line, err := e.next(t.Context()); err != nil || line.text != "fresh" {
			t.Errorf("split at %d: next input = %q, %v", split, line, err)
		}
	}
	if output, err := os.ReadFile(tty.Name()); err != nil || strings.Contains(string(output), "private-fixture") {
		t.Fatalf("sign-in paste echoed: %q, %v", output, err)
	}
}

func TestGuidancePreviewDuringTurn(t *testing.T) {
	tty, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer tty.Close()
	synctest.Test(t, func(t *testing.T) {
		e := newLineEditor(nil, tty)
		e.keys = make(chan string)
		preview := new(guidancePreview)
		stop := e.collect(t.Context(), runningInput{guidance: preview, steer: func(text string) error {
			if text == "fast" {
				e.acknowledgeGuidance(preview)
			}
			e.previewGuidance(preview, text)
			return nil
		}})
		defer stop()
		check := func(want string) {
			t.Helper()
			synctest.Wait()
			if got := ansi.Strip(e.prompt.text); got != want {
				t.Fatalf("prompt = %q, want %q", got, want)
			}
		}
		e.keys <- "later\nfirst\r"
		check("[1 queued] [next model call] first")
		e.keys <- "第二条\r"
		check("[1 queued] [next model call] 第二条")
		e.acknowledgeGuidance(preview)
		check("[1 queued] [next model call] 第二条")
		e.acknowledgeGuidance(preview)
		check("[1 queued] › ")
		e.keys <- "third\r"
		check("[1 queued] [next model call] third")
		e.keys <- "draft"
		check("[1 queued] › draft")
		e.acknowledgeGuidance(preview)
		check("[1 queued] › draft")
		e.keys <- "\x15fast\r"
		check("[1 queued] › ")
	})
}

func TestLineInputDuringTurn(t *testing.T) {
	tty, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer tty.Close()
	resume := func(t *testing.T, e *lineEditor) {
		t.Helper()
		e.state = new(readline.State) // The keyboard already has a closed input stream.
		if line, err := e.next(t.Context()); err != io.EOF {
			t.Fatalf("unexpected automatic submission %q, %v", line, err)
		}
	}
	t.Run("already buffered line", func(t *testing.T) {
		e := newLineEditor(nil, tty)
		e.keys = make(chan string)
		close(e.keys)
		e.state = new(readline.State)
		e.unsent, e.input = []inputLine{{text: "retry later"}}, "second\r"
		if line, err := e.next(t.Context()); err != nil || line.text != "second" {
			t.Fatalf("buffered line = %q, %v", line, err)
		}
		resume(t, e)
		if got := e.draft.Reset(); got != "retry later" {
			t.Fatalf("recovered draft = %q", got)
		}
	})
	t.Run("keyboard batch before unsent draft", func(t *testing.T) {
		e := newLineEditor(nil, tty)
		e.state = new(readline.State)
		e.keys = make(chan string, 2)
		e.keys <- "second\r"
		e.wake = func() { e.keys <- "" }
		e.unsent = []inputLine{{text: "retry later"}}
		if line, err := e.next(t.Context()); err != nil || line.text != "second" {
			t.Fatalf("keyboard input merged with unsent draft: %q, %v", line, err)
		}
		e.wake = nil
		close(e.keys)
		resume(t, e)
		if got := e.draft.Reset(); got != "retry later" {
			t.Fatalf("recovered draft = %q", got)
		}
	})
	t.Run("pause before a sign-in", func(t *testing.T) {
		e := newLineEditor(nil, tty)
		e.state = new(readline.State)
		e.input = "/provider connected\r/login invalid\rprivate\r/login another\rlater"
		e.pauseQueue(t.Context())
		if len(e.unsent) != 1 || e.unsent[0].text != "/provider connected" || len(e.pending) != 0 || len(e.draft.text) != 0 {
			t.Fatal("restored typeahead after the first possible sign-in")
		}
	})
	t.Run("sign-in across keyboard reads", func(t *testing.T) {
		e := newLineEditor(nil, tty)
		e.state = new(readline.State)
		e.enqueue(inputLine{text: "/provider connected"})
		e.enqueue(inputLine{text: "/login invalid"})
		if _, err := e.next(t.Context()); err != nil || e.loginAt != 1 {
			t.Fatalf("lost the following sign-in: %d, %v", e.loginAt, err)
		}
		e.input = ansi.BracketedPasteStart + "private-"
		e.keys = make(chan string, 3)
		e.wake = func() {
			e.keys <- ""
			e.keys <- "tail" + ansi.BracketedPasteEnd + "\r"
			e.keys <- "fresh\r"
		}
		e.discardLoginInput(t.Context())
		if line, err := e.next(t.Context()); err != nil || line.text != "fresh" {
			t.Fatalf("credential crossed into conversation: %q, %v", line, err)
		}
	})
	t.Run("queue oversized guidance with Ctrl+J", func(t *testing.T) {
		text := strings.Repeat("x", ada.MaxSteerBytes+1)
		for _, submit := range []string{"\n", "\x1b[106;5u"} {
			e := newLineEditor(nil, tty)
			e.input = pasteKeys(text) + "\r"
			e.keys = make(chan string, 2)
			e.wake = func() {
				e.keys <- ""
				e.keys <- submit
				close(e.keys)
			}
			active := &runningInput{steer: func(string) error {
				t.Fatal("sent a truncated prompt")
				return nil
			}}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			_, err := e.read(ctx, e.draft, lineMarker, active, false)
			cancel()
			if err != io.EOF {
				t.Fatal(err)
			}
			if len(e.pending) != 1 || e.pending[0].text != text || len(e.draft.text) != 0 {
				t.Errorf("%q left %d draft characters and %d queued lines", submit, len(e.draft.text), len(e.pending))
			}
		}
	})
	t.Run("draft larger than steering limit", func(t *testing.T) {
		e := newLineEditor(nil, tty)
		e.keys = make(chan string)
		close(e.keys)
		text := strings.Repeat("x", ada.MaxSteerBytes+1)
		e.input = pasteKeys(text) + "\r"
		active := &runningInput{steer: func(string) error {
			t.Fatal("sent a truncated prompt")
			return nil
		}}
		if _, err := e.read(t.Context(), e.draft, lineMarker, active, false); err != io.EOF {
			t.Fatal(err)
		}
		resume(t, e)
		if string(e.draft.text) != text || len(e.pending) != 0 {
			t.Fatalf("oversized input left %d draft characters and %d queued lines", len(e.draft.text), len(e.pending))
		}
	})
	for _, test := range []struct {
		name, input string
		steerErr    error
		attempts    []string
		queue       []string
		draft       string
	}{
		{
			name: "interleave", input: "later\x1b[13;5u  first \r\n\rsecond\x1b[13uafter\x1b[106;5udraft",
			attempts: []string{"first", "second"}, queue: []string{"later", "after"}, draft: "draft",
		},
		{
			name: "encoded text", input: "\x1b[20013u\x1b[105;5u\x1b[97;2u\x1b[13;5:3u!\r",
			attempts: []string{"中\tA!"},
		},
		{
			name: "commands", input: " /new\rnext session\r/login codex\rprivate\r",
			queue: []string{" /new", "next session", "/login codex", "private"},
		},
		{
			name: "paste", input: ansi.BracketedPasteStart + "first\r\nse\x1b[13;5ucond\nthird" + ansi.BracketedPasteEnd + "\r",
			attempts: []string{"first\nsecond\nthird"},
		},
		{
			name: "keep indentation", input: pasteKeys("  one\r\n  two\n") + "\r", attempts: []string{"  one\n  two\n"},
		},
		{
			name: "paste without submit", input: "before" + ansi.BracketedPasteStart + "a\r\n\t中\r/exit\n\x03" + ansi.BracketedPasteEnd + "after",
			draft: "beforea\n\t中\n/exit\nafter",
		},
		{
			name: "queue whole paste", input: ansi.BracketedPasteStart + "a\nb\n" + ansi.BracketedPasteEnd + "\x1b[13;5u",
			queue: []string{"a\nb\n"},
		},
		{
			name: "last request", input: "late\r", steerErr: fmt.Errorf("%w accepting input", ada.ErrNoActiveTask),
			attempts: []string{"late"}, queue: []string{"late"},
		},
		{
			name: "storage error", input: " retry later \rsecond\r", steerErr: errors.New("cannot save"),
			attempts: []string{"retry later", "second"}, draft: " retry later ",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			e := newLineEditor(nil, tty)
			e.keys = make(chan string, len(test.input))
			for i := range len(test.input) {
				e.keys <- test.input[i : i+1]
			}
			close(e.keys)
			var attempts []string
			active := &runningInput{steer: func(text string) error {
				attempts = append(attempts, text)
				if len(attempts) == 1 {
					return test.steerErr
				}
				return nil
			}}
			if _, err := e.read(t.Context(), e.draft, lineMarker, active, false); err != io.EOF {
				t.Fatal(err)
			}
			if len(test.queue) == 0 {
				resume(t, e)
			}
			queued := slices.EqualFunc(e.pending, test.queue, func(line inputLine, want string) bool {
				return line.text == want && len(line.images) == 0
			})
			if draft := e.draft.Reset(); !slices.Equal(attempts, test.attempts) || !queued || draft != test.draft {
				t.Fatalf("steer %q, queue %q, draft %q", attempts, e.pending, draft)
			}
		})
	}
}
