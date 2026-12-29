package cli

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/chzyer/readline"
)

const lineMarker = "\x1b[1;32m› \x1b[0m"

// One keyboard reader owns the terminal. Only the foreground prompt or the
// current turn consumes its input, including the remainder of a pasted line.
type lineEditor struct {
	in, tty    *os.File
	state      *readline.State
	keys       chan string
	resize     chan os.Signal
	wake       func()
	closeInput func()
	waiting    bool
	input      string
	lastCR     bool
	pasting    bool
	draft      *readline.RuneBuffer
	pending    []string
	loginAt    int // last queued command that might prompt for credentials
	dialogs    chan lineDialog

	// Serialize prompt redraws with both output streams and background notices.
	mu     sync.Mutex
	prompt promptRow
	column int
	edge   string
}

type lineDialog struct {
	ctx      context.Context
	message  string
	approval bool
	reply    chan string
}

func newLineEditor(in, tty *os.File) *lineEditor {
	return &lineEditor{in: in, tty: tty, draft: editBuffer(), dialogs: make(chan lineDialog)}
}

func editBuffer() *readline.RuneBuffer {
	return readline.NewRuneBuffer(io.Discard, "", &readline.Config{FuncIsTerminal: func() bool { return false }}, 0)
}

func (e *lineEditor) open() error {
	if e.state != nil {
		return nil
	}
	state, err := readline.MakeRaw(int(e.in.Fd()))
	if err != nil {
		return err
	}
	e.keys = make(chan string)
	e.resize = make(chan os.Signal, 1)
	e.waiting = false
	if err := e.startKeyboard(); err != nil {
		readline.Restore(int(e.in.Fd()), state)
		return err
	}
	e.state = state
	io.WriteString(e.tty, "\x1b[?2004h")
	return nil
}

// A wake returns an empty batch only after the keyboard has delivered all
// readable input. Closing the editor also wakes and joins the reader before
// stdin can be handed to the login command.
func (e *lineEditor) runKeyboard(read func() (string, error), wake, cleanup func()) {
	stop, done := make(chan struct{}), make(chan struct{})
	e.wake = wake
	e.closeInput = func() {
		close(stop)
		wake()
		<-done
		cleanup()
	}
	go func() {
		defer close(done)
		defer close(e.keys)
		for {
			batch, err := read()
			if err != nil {
				return
			}
			select {
			case e.keys <- batch:
			case <-stop:
				return
			}
		}
	}()
}

func (e *lineEditor) close() {
	if e.state != nil {
		e.closeInput()
		io.WriteString(e.tty, "\x1b[?2004l")
		readline.Restore(int(e.in.Fd()), e.state)
		e.state = nil
	}
}

func maySignIn(command, arg string) bool {
	return command == "/login" || command == "/provider" && arg != ""
}

// Only a validated sign-in takes over the tty. Text following it can contain
// credentials, including lines already queued while another turn was running.
func (e *lineEditor) startLogin() {
	e.close()
	e.input, e.pending, e.draft = "", nil, editBuffer()
	e.loginAt, e.pasting, e.lastCR = 0, false, false
}

func (e *lineEditor) next(ctx context.Context) (string, error) {
	if err := e.open(); err != nil {
		return "", err
	}
	if len(e.pending) != 0 {
		line := e.pending[0]
		e.pending[0] = ""
		e.pending = e.pending[1:]
		e.loginAt = max(0, e.loginAt-1)
		e.commit(lineMarker, line)
		return line, nil
	}
	return e.read(ctx, e.draft, lineMarker, nil, false)
}

// A queued line is a separate turn. Leave the current model request alone,
// including the final request when steering is no longer possible.
func (e *lineEditor) collect(ctx context.Context, interrupt context.CancelFunc) func() {
	ctx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := e.read(ctx, e.draft, lineMarker, interrupt, false); err == io.EOF {
			interrupt()
		}
	}()
	return func() {
		stop()
		<-done
	}
}

func (e *lineEditor) ask(ctx context.Context, message string) (string, error) {
	return e.dialog(ctx, message, false)
}

func (e *lineEditor) dialog(ctx context.Context, message string, approval bool) (string, error) {
	q := lineDialog{ctx: ctx, message: message, approval: approval, reply: make(chan string, 1)}
	select {
	case e.dialogs <- q:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	select {
	case line := <-q.reply:
		return line, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (e *lineEditor) read(ctx context.Context, buf *readline.RuneBuffer, marker string, interrupt context.CancelFunc, approval bool) (string, error) {
	defer e.setPrompt(promptRow{})
	var question *lineDialog
	var invalid bool
	for ctx.Err() == nil {
		key, n := decodeKey(e.input)
		if n == 0 {
			// Never transfer an in-flight paste or a partially decoded key to
			// a dialog. A wake arrives after all earlier tty reads.
			var dialogs <-chan lineDialog
			if interrupt != nil && !e.waiting && !e.pasting && question == nil {
				dialogs = e.dialogs
			}
			if question != nil && !e.waiting && !e.pasting {
				q := question
				question = nil
				if q.ctx.Err() != nil {
					continue
				}
				// Keep a partial character (or a lone ESC) with the draft.
				partial := e.input
				e.input = ""
				e.setPrompt(promptRow{})
				fmt.Fprint(promptWriter{e, e.tty}, q.message)
				line, err := e.read(q.ctx, editBuffer(), "> ", nil, q.approval)
				e.input = partial + e.input
				if err == readline.ErrInterrupt {
					interrupt()
				}
				q.reply <- line
				continue
			}
			prefix := marker
			if interrupt != nil && len(e.pending) != 0 {
				prefix = fmt.Sprintf("%s[%d queued]%s %s", terminalDim, len(e.pending), terminalReset, marker)
			}
			switch {
			case interrupt != nil && len(e.pending) == 0 && buf.Len() == 0:
				e.setPrompt(promptRow{})
			case interrupt != nil && e.loginAt > 0:
				e.setPrompt(promptLine(prefix, editBuffer(), e.width()))
			default:
				e.setPrompt(promptLine(prefix, buf, e.width()))
			}
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-e.resize:
			case q := <-dialogs:
				question = &q
				e.waiting = true
				e.wake()
			case chunk, ok := <-e.keys:
				if !ok {
					return "", io.EOF
				}
				if chunk == "" {
					e.waiting = false
				}
				e.input += chunk
			}
			continue
		}
		e.input = e.input[n:]
		// Pasted control characters must not trigger editor shortcuts.
		if e.pasting && key != pasteEnd && key != readline.CharInterrupt && key != '\r' && key != '\n' && key != '\t' && (key < 0 || unicode.IsControl(key)) {
			invalid = approval
			continue
		}
		previousCR := e.lastCR
		e.lastCR = key == readline.CharEnter
		switch key {
		case pasteStart, pasteEnd:
			e.pasting = key == pasteStart
		case readline.CharCtrlJ, readline.CharEnter:
			if key == readline.CharCtrlJ && previousCR {
				continue
			}
			line := string(buf.Reset())
			if marker == lineMarker && strings.Trim(line, terminalWhitespace) == "" {
				continue
			}
			if interrupt == nil {
				e.commit(marker, line)
				if invalid {
					return "", nil
				}
				return line, nil
			}
			e.pending = append(e.pending, line)
			if maySignIn(splitCommand(strings.Trim(line, terminalWhitespace))) {
				e.loginAt = len(e.pending)
			}
		case readline.CharInterrupt:
			e.pasting = false
			if interrupt != nil {
				interrupt()
				return "", ctx.Err()
			}
			e.commit(marker, string(buf.Reset())+"^C")
			return "", readline.ErrInterrupt
		case readline.CharDelete, forwardDelete:
			if buf.Len() != 0 || key == forwardDelete {
				buf.Delete()
			} else if interrupt == nil {
				e.commit(marker, "")
				return "", io.EOF
			} else {
				e.pending = append(e.pending, "/exit")
			}
		case readline.CharCtrlZ:
			e.setPrompt(promptRow{})
			if err := e.suspend(); err != nil {
				return "", err
			}
		case readline.CharCtrlL:
			e.setPrompt(promptRow{})
			io.WriteString(e.tty, "\x1b[2J\x1b[H")
		default:
			if !editKey(buf, key) && approval {
				invalid = true
			}
		}
	}
	return "", ctx.Err()
}

const (
	pasteStart rune = -100 - iota
	pasteEnd
	forwardDelete
)

// A zero length leaves an incomplete UTF-8 character or escape sequence for
// the next read. Unknown keys must not silently join two halves of an approval.
func decodeKey(input string) (rune, int) {
	if !utf8.FullRuneInString(input) {
		return 0, 0
	}
	if input[0] != '\x1b' {
		return utf8.DecodeRuneInString(input)
	}
	if len(input) == 1 {
		return 0, 0
	}
	switch input[1] {
	case 'b':
		return readline.MetaBackward, 2
	case 'f':
		return readline.MetaForward, 2
	case 'd':
		return readline.MetaDelete, 2
	case '\x7f':
		return readline.MetaBackspace, 2
	case '[', 'O':
		for i := 2; i < len(input); i++ {
			if input[i] < 0x20 {
				return 0, i // preserve Ctrl+C and other independent keys
			}
			switch input[i] {
			case 'C':
				return readline.CharForward, i + 1
			case 'D':
				return readline.CharBackward, i + 1
			case 'H':
				return readline.CharLineStart, i + 1
			case 'F':
				return readline.CharLineEnd, i + 1
			case '~':
				switch input[2:i] {
				case "3":
					return forwardDelete, i + 1
				case "200":
					return pasteStart, i + 1
				case "201":
					return pasteEnd, i + 1
				}
			}
			if input[i] >= 0x40 || i >= 32 {
				return 0, i + 1
			}
		}
		return 0, 0
	}
	return 0, 1
}

func editKey(buf *readline.RuneBuffer, key rune) bool {
	switch key {
	case readline.CharBackward:
		buf.MoveBackward()
	case readline.CharForward:
		buf.MoveForward()
	case readline.CharLineStart:
		buf.MoveToLineStart()
	case readline.CharLineEnd:
		buf.MoveToLineEnd()
	case readline.CharBackspace, readline.CharCtrlH:
		buf.Backspace()
	case readline.CharCtrlU:
		buf.KillFront()
	case readline.CharKill:
		buf.Kill()
	case readline.CharCtrlW, readline.MetaBackspace:
		buf.BackEscapeWord()
	case readline.MetaBackward:
		buf.MoveToPrevWord()
	case readline.MetaForward:
		buf.MoveToNextWord()
	case readline.MetaDelete:
		buf.DeleteWord()
	case readline.CharCtrlY:
		buf.Yank()
	case readline.CharTranspose:
		if buf.Len() > 1 {
			buf.Transpose()
		}
	default:
		if key <= 0 || unicode.IsControl(key) && key != '\t' || buf.Len() >= bufio.MaxScanTokenSize {
			return false
		}
		buf.WriteRune(key)
		return key != '\t'
	}
	return true
}
