package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
	"github.com/chzyer/readline"
	ada "github.com/miantiao-me/ada/src"
)

const lineMarker = "\x1b[1;32m› \x1b[0m"

// One keyboard reader owns the terminal. Only the foreground prompt or the
// current turn consumes its input, including the remainder of a pasted line.
type lineEditor struct {
	in, tty     *os.File
	state       *readline.State
	keys        chan string
	resize      chan os.Signal
	wake        func()
	closeInput  func()
	waiting     bool
	input       string
	lastCR      bool
	pasting     bool
	pasteDialog bool
	paste       strings.Builder // held across keyboard reads and turn boundaries
	draft       *lineBuffer
	savedDraft  *lineBuffer // held while reviewing a command selected from a picker
	unsent      []inputLine // paused submissions, restored for editing only at an idle prompt
	pending     []inputLine
	commandAt   int    // lines after a command must run in its resulting session
	loginAt     int    // last queued command that might prompt for credentials
	loginPrefix string // possible start of a paste split by the sign-in wake
	dialogs     chan lineDialog
	browse      *browser

	// Serialize prompt redraws with both output streams and background notices.
	mu        sync.Mutex
	prompt    promptRow
	column    int
	edge      string
	frame     string
	indicator *time.Timer
}

type runningInput struct {
	interrupt context.CancelFunc
	steer     func(string) error // nil while executing a local command
	drain     bool               // stop at the keyboard wake, before accepting fresh input
}

type lineDialog struct {
	ctx      context.Context
	message  string
	approval bool
	reply    chan string
}

func newLineEditor(in, tty *os.File) *lineEditor {
	return &lineEditor{in: in, tty: tty, draft: newDraft(), dialogs: make(chan lineDialog)}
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
	if e.browse != nil {
		io.WriteString(e.tty, ansi.SetModifyOtherKeys2+ansi.PushKittyKeyboard(ansi.KittyDisambiguateEscapeCodes))
	}
	io.WriteString(e.tty, ansi.SetModeBracketedPaste)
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
		if e.browse != nil {
			io.WriteString(e.tty, ansi.ResetModifyOtherKeys+ansi.PopKittyKeyboard(1))
		}
		io.WriteString(e.tty, ansi.ResetModeBracketedPaste)
		readline.Restore(int(e.in.Fd()), e.state)
		e.state = nil
	}
}

func maySignIn(command, arg string) bool {
	return command == "/login" || command == "/provider" && arg != ""
}

// Only a provider name belongs on a sign-in command. Extra arguments and
// pasted lines may contain a token, so omit them from the draft and scrollback.
func hiddenLogin(text string) string {
	// An attachment separates words just as it does in the submitted prompt.
	mixed := strings.ContainsRune(text, '\x00')
	if mixed {
		text = strings.ReplaceAll(text, "\x00", " ")
	}
	command, arg := splitCommand(strings.TrimLeft(text, terminalWhitespace))
	if maySignIn(command, arg) {
		if _, extra := splitCommand(arg); mixed || extra != "" || strings.Contains(text, "\n") {
			return command + " [arguments hidden]"
		}
	}
	return ""
}

func (b *lineBuffer) preview() *lineBuffer {
	for i, r := range b.text {
		if r < 0 || strings.ContainsRune(terminalWhitespace, r) {
			continue
		}
		if r == '/' && i+1 < len(b.text) && (b.text[i+1] == 'l' || b.text[i+1] == 'p') {
			if label := hiddenLogin(draftText(b.text)); label != "" {
				masked := editBuffer()
				masked.WriteString(label)
				return masked
			}
		}
		break
	}
	return b
}

// A wake marks the end of input already readable on the terminal, including
// a batch the keyboard goroutine is waiting to deliver. Reuse a pending wake
// if the previous turn stopped while opening a dialog.
func (e *lineEditor) wakeKeyboard() {
	if !e.waiting && e.wake != nil {
		e.waiting = true
		e.wake()
	}
}

// Every reader must acknowledge the wake, even when a cancelled dialog
// leaves it for a picker. A CRLF can span several reads before the wake.
func (e *lineEditor) acceptBatch(chunk string) {
	if chunk == "" {
		e.waiting = false
		if !e.pasting {
			e.lastCR = false
		}
	}
	e.input += chunk
}

// When Enter leaves a draft to edit, distinguish an already readable LF
// from a fresh Ctrl+J typed after the draft appears.
func (e *lineEditor) checkCRLF() {
	if e.lastCR && e.input == "" {
		e.wakeKeyboard()
	}
}

// Match the raw bytes so explicitly encoded Enter and Ctrl+J stay independent.
func (e *lineEditor) consumeKey(n int) bool {
	ch := e.input[0]
	e.input = e.input[n:]
	skip := e.lastCR && ch == '\n'
	e.lastCR = ch == '\r'
	return !skip
}

func (e *lineEditor) readBatch(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return false
	case chunk, ok := <-e.keys:
		e.acceptBatch(chunk)
		return ok
	}
}

// Typeahead after a sign-in may contain credentials even if validation fails.
// Drop it without echoing or parsing paths. A paste split across the wake
// belongs entirely to the old reader, including the part after the wake.
func (e *lineEditor) discardLoginInput(ctx context.Context) {
	e.pending, e.draft = nil, newDraft()
	e.commandAt, e.loginAt = 0, 0
	e.lastCR, e.pasteDialog = false, false
	e.paste.Reset()
	if e.state != nil {
		e.wakeKeyboard()
		for ctx.Err() == nil {
			key, n := decodeKey(e.input)
			if n == 0 {
				if !e.waiting {
					// Never wait for another key before reporting an error or
					// starting authentication. Keep only a possible paste marker.
					if e.pasting {
						e.loginPrefix = ansi.BracketedPasteStart
						e.pasting = false
						if strings.HasPrefix(ansi.BracketedPasteEnd, e.input) {
							return
						}
					} else if strings.HasPrefix(ansi.BracketedPasteStart, e.input) {
						e.loginPrefix = e.input
					}
					break
				}
				if !e.readBatch(ctx) {
					break
				}
				continue
			}
			e.input = e.input[n:]
			switch key {
			case pasteStart:
				e.pasting = true
			case pasteEnd:
				e.pasting = false
			}
		}
	}
	e.input, e.pasting, e.pasteDialog, e.lastCR = "", false, false, false
}

// Resolve the prefix only after the next prompt is visible. Leave all new
// input untouched on a mismatch, including any bytes that partly matched.
func (e *lineEditor) finishLoginPaste(ctx context.Context, marker string) {
	partial := e.loginPrefix
	e.loginPrefix = ""
	if !e.continuesPaste(ctx, partial, marker) {
		return
	}
	e.input = e.input[len(ansi.BracketedPasteStart)-len(partial):]
	for {
		if _, rest, ok := strings.Cut(e.input, ansi.BracketedPasteEnd); ok {
			e.input = rest
			return
		}
		// Only the final bytes could be part of a split end marker.
		e.input = e.input[max(0, len(e.input)-len(ansi.BracketedPasteEnd)+1):]
		if !e.readBatch(ctx) {
			e.input = ""
			return
		}
	}
}

// Finish decoding typeahead before reintroducing a previous draft or pausing
// queued turns. An incomplete key or paste stays with the current draft.
func (e *lineEditor) drain(ctx context.Context) {
	if e.state == nil {
		return
	}
	e.wakeKeyboard()
	_, _ = e.read(ctx, e.draft, lineMarker, &runningInput{drain: true}, false)
}

func (e *lineEditor) pauseQueue(ctx context.Context) {
	e.drain(ctx)
	if len(e.pending) == 0 {
		return
	}
	if e.loginAt > 0 {
		// Only input through the first sign-in command is safe to redisplay.
		for _, line := range e.pending {
			e.unsent = append(e.unsent, line)
			if maySignIn(splitCommand(line.prompt())) {
				break
			}
		}
		e.discardLoginInput(ctx)
	} else {
		e.unsent = append(e.unsent, e.pending...)
		e.pending, e.commandAt = nil, 0
	}
	fmt.Fprintln(promptWriter{e, e.tty}, "Queue paused. Review each draft and press Enter to send or Ctrl+C to discard.")
}

func (e *lineEditor) next(ctx context.Context) (inputLine, error) {
	if err := e.open(); err != nil {
		return inputLine{}, err
	}
	if e.loginPrefix != "" {
		e.finishLoginPaste(ctx, lineMarker)
	}
	if len(e.pending) == 0 && (e.savedDraft != nil || len(e.unsent) > 0) && len(e.draft.text) == 0 && !e.pasting {
		e.drain(ctx)
	}
	if len(e.pending) != 0 {
		line := e.pending[0]
		e.pending[0] = inputLine{}
		e.pending = e.pending[1:]
		e.commandAt = max(0, e.commandAt-1)
		e.loginAt = max(0, e.loginAt-1)
		e.commit(lineMarker, line.display())
		return line, nil
	}
	// Do not join a failed submission to the next line or retry it automatically.
	if len(e.draft.text) == 0 && e.input == "" && !e.pasting {
		switch {
		case e.savedDraft != nil:
			e.draft, e.savedDraft = e.savedDraft, nil
		case len(e.unsent) > 0:
			e.draft.restore(e.unsent[0])
			e.unsent[0] = inputLine{}
			e.unsent = e.unsent[1:]
		}
	}
	return e.read(ctx, e.draft, lineMarker, nil, false)
}

func (e *lineEditor) enqueue(line inputLine) {
	e.pending = append(e.pending, line)
	if prompt := line.prompt(); commandPrefix(prompt) {
		e.commandAt = len(e.pending)
		if maySignIn(splitCommand(prompt)) {
			e.loginAt = e.commandAt
		}
	}
}

func (e *lineEditor) submitRunning(active *runningInput, key rune, line inputLine, prompt string) {
	// The running task accepts text only. Images need a full user turn.
	if key != readline.CharEnter || len(line.images) != 0 || active.steer == nil || e.commandAt != 0 || commandPrefix(prompt) {
		e.enqueue(line)
		return
	}
	e.setPrompt(promptRow{})
	if len(prompt) > ada.MaxSteerBytes {
		e.checkCRLF()
		fmt.Fprintln(promptWriter{e, e.tty}, "ada: guidance exceeds 64 KiB. Use Ctrl+Enter or Ctrl+J to queue this draft as one turn.")
		e.draft.restore(line)
		return
	}
	switch err := active.steer(prompt); {
	case err == nil:
		if e.browse != nil {
			e.browse.remember(prompt)
		}
	case errors.Is(err, ada.ErrNoActiveTask):
		e.enqueue(line)
	default:
		e.unsent = append(e.unsent, line)
	}
}

func (e *lineEditor) collect(ctx context.Context, active runningInput) func() {
	ctx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := e.read(ctx, e.draft, lineMarker, &active, false); err == io.EOF {
			active.interrupt()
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

func (e *lineEditor) read(ctx context.Context, buf *lineBuffer, marker string, active *runningInput, approval bool) (inputLine, error) {
	defer e.setPrompt(promptRow{})
	var question *lineDialog
	var invalid bool
	for ctx.Err() == nil {
		key, n := decodeKey(e.input)
		if n == 0 {
			if active != nil && active.drain {
				if !e.waiting || !e.readBatch(ctx) {
					break
				}
				continue
			}
			// Never transfer an in-flight paste or a partially decoded key to
			// a dialog. A wake arrives after all earlier tty reads.
			var dialogs <-chan lineDialog
			if active != nil && !e.waiting && !e.pasting && question == nil {
				dialogs = e.dialogs
			}
			if question != nil && !e.waiting && !e.pasting {
				q := question
				if q.ctx.Err() != nil {
					question = nil
					continue
				}
				// Keep a partial character (or a lone ESC) with the draft.
				partial := e.input
				e.input = ""
				e.setPrompt(promptRow{})
				fmt.Fprint(promptWriter{e, e.tty}, q.message)
				if e.continuesPaste(q.ctx, partial, "> ") {
					e.input = partial + e.input
					q.message = "" // The question is already visible above the draft.
					continue
				}
				question = nil
				line, err := e.read(q.ctx, editBuffer(), "> ", nil, q.approval)
				e.input = partial + e.input
				if err == readline.ErrInterrupt {
					active.interrupt()
				}
				q.reply <- line.text
				continue
			}
			prefix := marker
			if active != nil && len(e.pending) != 0 {
				prefix = fmt.Sprintf("%s[%d queued]%s %s", terminalDim, len(e.pending), terminalReset, marker)
			}
			switch {
			case active != nil && len(e.pending) == 0 && len(buf.text) == 0:
				e.setPrompt(promptRow{})
			case active != nil && e.loginAt > 0:
				e.setPrompt(promptLine(prefix, editBuffer(), e.width()))
			case marker == lineMarker:
				e.setPrompt(promptLine(prefix, buf.preview(), e.width()))
			default:
				e.setPrompt(promptLine(prefix, buf, e.width()))
			}
			select {
			case <-ctx.Done():
				return inputLine{}, ctx.Err()
			case <-e.resize:
			case q := <-dialogs:
				question = &q
				e.wakeKeyboard()
			case chunk, ok := <-e.keys:
				if !ok {
					return inputLine{}, io.EOF
				}
				e.acceptBatch(chunk)
			}
			continue
		}
		// Escape sequences inside a paste are data, even if the terminal can
		// encode a printable key or Enter that way. If a dialog was cancelled,
		// discard its remaining paste before resuming the conversation.
		if e.pasting && key != pasteEnd && (e.input[0] == '\x1b' || e.pasteDialog && marker == lineMarker) {
			e.input = e.input[n:]
			invalid = approval
			continue
		}
		if key == '\t' || key > 0 && !unicode.IsControl(key) {
			var text string
			if e.input[0] == '\x1b' {
				text = string(key) // Insert the decoded character, never the escape sequence.
			} else {
				// Batch plain text, leaving a split UTF-8 sequence for decodeKey.
				end := strings.IndexFunc(e.input[n:], func(r rune) bool { return unicode.IsControl(r) || r == utf8.RuneError })
				if end < 0 {
					end = len(e.input) - n
				}
				n += end
				text = e.input[:n]
			}
			switch {
			case e.pasting && !e.pasteDialog:
				e.appendPaste(text)
			case marker == lineMarker:
				e.writeDraft(buf, text)
			case !buf.WriteString(text) || approval && key == '\t':
				invalid = true
			}
			e.input, e.lastCR = e.input[n:], false
			continue
		}
		if !e.consumeKey(n) {
			continue
		}
		// Pasted control characters must not trigger editor shortcuts.
		if e.pasting && key != pasteEnd && key != '\r' && key != '\n' {
			invalid = approval
			continue
		}
		switch key {
		case readline.CharPrev, readline.CharNext, readline.CharBckSearch, readline.CharBell, ctrlO:
			if approval {
				invalid = true
			} else if e.browse != nil && active == nil && buf == e.draft && marker == lineMarker && e.loginAt == 0 {
				if err := e.openPanel(ctx, key); err != nil {
					return inputLine{}, err
				}
				buf = e.draft
			}
		case pasteStart:
			e.pasting, e.pasteDialog = true, marker != lineMarker
		case pasteEnd:
			if e.pasting && !e.pasteDialog {
				e.writeDraft(buf, e.paste.String())
				e.paste.Reset()
			}
			e.pasting, e.pasteDialog = false, false
		case shiftEnter:
			if marker == lineMarker {
				e.writeDraft(buf, "\n")
			} else {
				invalid = approval
			}
		case readline.CharCtrlJ, readline.CharEnter, ctrlEnter:
			if key == ctrlEnter && marker != lineMarker {
				invalid = approval
				continue
			}
			if e.pasting && !e.pasteDialog {
				e.appendPaste("\n")
				continue
			}
			if e.pasting {
				// Keep questions single-line and require an explicit Enter after
				// the complete paste. A multiline paste cannot grant approval.
				invalid = approval
				buf.WriteString(" ")
				continue
			}
			line := buf.take()
			prompt := line.prompt()
			if marker == lineMarker && prompt == "" && len(line.images) == 0 {
				continue
			}
			if active == nil {
				e.commit(marker, line.display())
				if invalid {
					return inputLine{}, nil
				}
				return line, nil
			}
			e.submitRunning(active, key, line, prompt)
		case readline.CharInterrupt:
			e.pasting = false
			if active != nil && !active.drain {
				active.interrupt()
				return inputLine{}, ctx.Err()
			}
			if marker == lineMarker && (len(buf.text) != 0 || active != nil) {
				buf.Reset()
				if active != nil {
					continue
				}
				e.commit(marker, "^C")
				return inputLine{}, nil
			}
			e.commit(marker, buf.Reset()+"^C")
			return inputLine{}, readline.ErrInterrupt
		case readline.CharDelete, forwardDelete:
			if len(buf.text) != 0 || key == forwardDelete {
				editKey(buf, key)
			} else if active == nil {
				e.commit(marker, "")
				return inputLine{}, io.EOF
			} else {
				e.enqueue(inputLine{text: "/exit"})
			}
		case readline.CharCtrlZ:
			e.setPrompt(promptRow{})
			if err := e.suspend(); err != nil {
				return inputLine{}, err
			}
		case readline.CharCtrlL:
			e.setPrompt(promptRow{})
			io.WriteString(e.tty, ansi.EraseEntireScreen+ansi.CursorHomePosition)
		default:
			if !editKey(buf, key) && approval {
				invalid = true
			}
		}
	}
	return inputLine{}, ctx.Err()
}

// A wake can split a paste marker. Show the prompt even for a lone ESC,
// then look ahead just far enough to decide which reader owns the next bytes.
func (e *lineEditor) continuesPaste(ctx context.Context, partial, marker string) bool {
	tail, ok := strings.CutPrefix(ansi.BracketedPasteStart, partial)
	if !ok || partial == "" {
		return false
	}
	if marker != "" {
		e.setPrompt(promptLine(marker, editBuffer(), e.width()))
	}
	for len(e.input) < len(tail) && strings.HasPrefix(tail, e.input) {
		if !e.readBatch(ctx) {
			return false
		}
	}
	return strings.HasPrefix(e.input, tail)
}

const (
	pasteStart rune = -100 - iota
	pasteEnd
	forwardDelete
	keyUp
	keyDown
	pageUp
	pageDown
	ctrlEnter
	shiftEnter
	ctrlO = 15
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
		// CSI and SS3 cursor keys share the same suffix. Bound partial input
		// and leave independent controls such as Ctrl+C for the next read.
		const maxKey = 33
		_, _, n, state := ansi.DecodeSequence(input[2:min(len(input), maxKey)], ansi.PrefixState, nil)
		n += 2
		if state != ansi.NormalState && n < maxKey {
			return 0, 0
		}
		switch input[:n] {
		case ansi.BracketedPasteStart:
			return pasteStart, n
		case ansi.BracketedPasteEnd:
			return pasteEnd, n
		case "\x1b[3~":
			return forwardDelete, n
		case "\x1b[5~":
			return pageUp, n
		case "\x1b[6~":
			return pageDown, n
		}
		if input[1] == '[' && (input[n-1] == 'u' || input[n-1] == '~' && strings.HasPrefix(input[:n], "\x1b[27;")) {
			return modifiedKey(input[:n]), n
		}
		switch input[n-1] {
		case 'A':
			return keyUp, n
		case 'B':
			return keyDown, n
		case 'C':
			return readline.CharForward, n
		case 'D':
			return readline.CharBackward, n
		case 'H':
			return readline.CharLineStart, n
		case 'F':
			return readline.CharLineEnd, n
		}
		return 0, n
	}
	return 0, 1
}
