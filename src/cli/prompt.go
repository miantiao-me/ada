package cli

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/charmbracelet/x/ansi"
	"golang.org/x/term"
)

func (e *lineEditor) width() int {
	width, _, _ := term.GetSize(int(e.tty.Fd()))
	if width < 4 {
		return 80
	}
	return width
}

// Expand tabs only for display. The submitted text retains its separators.
func displayTabs(s string, column int) string {
	if !strings.Contains(s, "\t") {
		return s
	}
	var b strings.Builder
	for {
		part, rest, more := strings.Cut(s, "\t")
		b.WriteString(part)
		if !more {
			return b.String()
		}
		column += ansi.StringWidth(part)
		b.WriteString("        "[:8-column%8])
		column = 0
		s = rest
	}
}

type promptRow struct {
	text          string
	cells, cursor int
}

// Keep the live draft on a single terminal row, including while replies stream.
// These substitutions are for display only. The cursor still moves over real
// newlines and treats an entire image as one character.
var draftLabels = strings.NewReplacer("\n", "↵", "\x00", "[Image]")

func promptLine(marker string, buf *lineBuffer, width int) promptRow {
	start := ansi.StringWidth(marker)
	if start >= width-2 {
		marker, start = lineMarker, ansi.StringWidth(lineMarker)
	}
	if buf.breaks > 0 {
		label := fmt.Sprintf("[%d lines] ", buf.breaks+1)
		if start+len(label)+8 < width {
			marker += terminalDim + label + terminalReset
			start += len(label)
		}
	}
	// Leave the last column unused. Many terminals defer wrapping there until
	// the next printable character, making an erase on Enter ambiguous.
	room := width - 1 - start
	// Limit redraw work to the visible part of a long paste.
	pos := buf.cursor()
	lo, hi := buf.bounds[max(0, pos-width)], buf.bounds[min(len(buf.bounds)-1, pos+width)]
	cursor := buf.bounds[pos]
	left := displayTabs(draftLabels.Replace(draftText(buf.text[lo:cursor])), start)
	right := displayTabs(draftLabels.Replace(draftText(buf.text[cursor:hi])), start+ansi.StringWidth(left))
	// Keep text on both sides of the cursor visible while moving through a
	// long line. TruncateLeft retains a wide glyph if the cut falls inside it.
	leftRoom := room - min(room/3, ansi.StringWidth(right))
	if n := ansi.StringWidth(left); n > leftRoom || pos > width {
		left = "…" + ansi.TruncateLeft(left, n-leftRoom+2, "")
	}
	col := start + ansi.StringWidth(left)
	right = ansi.Truncate(right, width-1-col, "")
	row := promptRow{text: marker + left + right, cursor: col, cells: col + ansi.StringWidth(right)}
	if row.cells > col {
		row.text += fmt.Sprintf("\x1b[%dD", row.cells-col)
	}
	return row
}

// A shrink can reflow the old row before SIGWINCH or the next key arrives.
// A wide glyph at the right margin can wrap with one column still empty.
func (p promptRow) erase(width int) string {
	if p.cells <= width {
		return "\r\x1b[2K"
	}
	rows, below, col := 0, 0, 0
	for text, left := p.text, p.cursor; len(text) != 0; {
		_, cells, n, _ := ansi.DecodeSequence(text, 0, nil)
		if n == 0 {
			break
		}
		if col+cells > width {
			rows++
			if left < 0 {
				below++
			}
			col = 0
		}
		col += cells
		left -= cells
		text = text[n:]
	}
	// Erase just the reflowed lines, bottom to top. Erasing the display
	// from its top-left corner would copy the draft to tmux scrollback.
	move := ""
	if below > 0 {
		move = fmt.Sprintf("\x1b[%dB", below)
	}
	return "\r" + move + "\x1b[2K" + strings.Repeat("\x1b[A\x1b[2K", rows)
}

const guidanceMarker = "[next model call]"

// OnSteer can run before the keyboard returns from Steer. Track both counts
// under the editor lock so an older acknowledgement cannot erase a newer note.
type guidancePreview struct {
	submitted, applied int
	text               string
	shown, restore     promptRow
}

func guidanceLabel(text string) string {
	return lineLabel(strings.TrimLeft(text, terminalWhitespace), 120)
}

func (e *lineEditor) previewGuidance(g *guidancePreview, text string) {
	label := guidanceLabel(text)
	e.mu.Lock()
	defer e.mu.Unlock()
	g.submitted++
	g.text = label
}

func (e *lineEditor) acknowledgeGuidance(g *guidancePreview) {
	e.mu.Lock()
	defer e.mu.Unlock()
	g.applied++
	if g.applied == g.submitted && e.prompt == g.shown {
		e.setPromptLocked(g.restore)
	}
}

func guidanceLine(queue, label string, width int) promptRow {
	// Leave room for at least one wide character and the ellipsis.
	prefix := queue + terminalDim + guidanceMarker + terminalReset + " "
	if ansi.StringWidth(prefix)+8 >= width {
		prefix = queue + "→ "
	}
	if ansi.StringWidth(prefix)+3 >= width {
		prefix = "→ "
	}
	if width <= 5 {
		prefix = ""
	}
	text := ansi.Truncate(prefix+displayTabs(label, ansi.StringWidth(prefix)), width-1, "…")
	cells := ansi.StringWidth(text)
	return promptRow{text: text, cells: cells, cursor: cells}
}

func (e *lineEditor) setRunningPrompt(queue string, g *guidancePreview) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var row promptRow
	if queue != "" {
		row = promptLine(queue+lineMarker, editBuffer(), e.width())
	}
	if g != nil && g.submitted > g.applied {
		g.restore = row
		row = guidanceLine(queue, g.text, e.width())
		g.shown = row
	}
	if row.text != "" {
		e.stopWait()
	}
	e.setPromptLocked(row)
}

func (e *lineEditor) setPrompt(prompt promptRow) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if prompt.text != "" {
		e.stopWait()
	}
	e.setPromptLocked(prompt)
}

func (e *lineEditor) setPromptLocked(prompt promptRow) {
	if e.prompt == prompt {
		return
	}
	if e.prompt.text != "" && prompt.text != "" {
		io.WriteString(e.tty, e.prompt.erase(e.width())+prompt.text)
		e.prompt = prompt
		return
	}
	e.hide()
	e.prompt = prompt
	e.show()
}

func (e *lineEditor) commit(marker, line string) {
	if marker == lineMarker {
		if label := hiddenLogin(line); label != "" {
			line = label
		}
		width := e.width()
		if n := strings.Count(line, "\n"); n > 0 {
			line = fmt.Sprintf("[%d lines] %s", n+1, strings.ReplaceAll(line, "\n", "↵"))
		}
		if len(line) > width*2 {
			line = ansi.Truncate(displayTabs(line, ansi.StringWidth(marker)), width-1-ansi.StringWidth(marker), "…")
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.prompt.text == marker+line && e.column == 0 {
		fmt.Fprintln(e.tty)
	} else {
		e.hide()
		fmt.Fprintln(e.tty, marker+line)
	}
	e.prompt = promptRow{}
	e.column, e.edge = 0, ""
}

func (e *lineEditor) hide() {
	if e.frame != "" {
		io.WriteString(e.tty, leavePanel)
		return
	}
	if e.prompt.text != "" {
		io.WriteString(e.tty, e.prompt.erase(e.width()))
		if e.column != 0 {
			io.WriteString(e.tty, "\x1b8"+e.edge)
		}
	}
}

func (e *lineEditor) show() {
	if e.frame != "" {
		io.WriteString(e.tty, enterPanel+e.frame)
		return
	}
	if e.prompt.text != "" {
		if e.column != 0 {
			// Reserve a row before saving the output cursor. Otherwise scrolling
			// at the bottom edge moves the saved position past the partial reply.
			io.WriteString(e.tty, "\x1bD\x1b[A\x1b7\x1bE"+terminalReset)
		}
		io.WriteString(e.tty, e.prompt.text)
	}
}

type promptWriter struct {
	editor *lineEditor
	out    *os.File
}

func (w promptWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	e := w.editor
	e.mu.Lock()
	defer e.mu.Unlock()
	e.stopWait()
	e.hide()
	n, err := w.out.Write(p)
	e.track(p[:n])
	e.show()
	return n, err
}

// DECRC restores a position but terminals may forget a pending soft wrap.
// Repainting just the last cell at the right margin arms that wrap again.
func (e *lineEditor) track(p []byte) {
	if i := bytes.LastIndexByte(p, '\n'); i >= 0 {
		e.column, e.edge = 0, ""
		p = p[i+1:]
	}
	if len(p) == 0 {
		return
	}
	width := e.width()
	for len(p) > 0 {
		seq, cells, n, _ := ansi.DecodeSequence(p, 0, nil)
		if n == 0 || len(seq) == 0 {
			return
		}
		p = p[n:]
		if seq[0] == '\t' {
			e.column, e.edge = min(width-1, (e.column/8+1)*8), ""
			continue
		}
		if cells == 0 {
			continue
		}
		if e.column+cells > width {
			e.column = 0
		}
		e.column += cells
		e.edge = ""
		if e.column == width {
			e.edge = fmt.Sprintf("\x1b[%dG%s", width-cells+1, seq)
		}
	}
}
