package cli

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"charm.land/bubbles/v2/list"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
	"github.com/chzyer/readline"
	ada "github.com/miantiao-me/ada/src"
	"golang.org/x/term"
)

const (
	queryLimit = 64
	enterPanel = ansi.SetModeAltScreenSaveCursor + ansi.HideCursor
	leavePanel = terminalReset + ansi.ShowCursor + ansi.ResetModeAltScreenSaveCursor
)

// Only foreground input reaches this state. History is scoped to the current
// conversation and never includes commands, credentials or dialog answers.
type browser struct {
	kernel  *ada.Kernel
	profile colorprofile.Profile
	history []string
	reply   string
}

func (b *browser) remember(prompt string) bool {
	if commandPrefix(prompt) || len(prompt) > 8192 || b.kernel.Config.Redact(prompt) != prompt {
		return false
	}
	if n := len(b.history); n != 0 && b.history[n-1] == prompt {
		return true
	}
	if len(b.history) == 100 {
		b.history = slices.Delete(b.history, 0, 1)
	}
	b.history = append(b.history, prompt)
	return true
}

type panel struct {
	title     string
	query     *lineBuffer
	picker    list.Model
	pager     viewport.Model
	review    bool
	searching bool
	pasting   bool
	source    string
	matches   int
	more      bool
}

func (b *browser) panel(ctx context.Context, key rune, draft string) (*panel, error) {
	p := &panel{query: editBuffer()}
	var rows []list.Item
	var err error
	var query string
	var filter bool
	switch {
	case key == ctrlO:
		p.title, p.review = "Last reply", true
		reply := b.reply
		if reply == "" {
			reply = "No reply yet in this conversation."
		}
		p.pager = replyViewport(reply, b.profile > colorprofile.ASCII)
		p.source = p.pager.GetContent()
		return p, nil
	case key == readline.CharBckSearch:
		p.title, query, filter = "History", draft, true
		for _, entry := range slices.Backward(b.history) {
			rows = append(rows, choice{lineLabel(draftLabels.Replace(entry), 512), entry})
		}
	case key == readline.CharNext || strings.HasPrefix(draft, "/resume ") && key == readline.CharPrev:
		p.title = "Sessions"
		rows, err = sessionChoices(b.kernel)
		query, filter = strings.CutPrefix(draft, "/resume ")
	case key == readline.CharBell || strings.HasPrefix(draft, "/model "):
		p.title, rows = "Models", modelChoices(b.kernel.Config)
		query, filter = strings.CutPrefix(draft, "/model ")
	default:
		p.title, rows = "Commands", commandChoices(ctx, b.kernel)
		query, filter = strings.CutPrefix(draft, "/")
	}
	p.picker = newPicker(rows)
	if filter && query != "" && utf8.RuneCountInString(query) <= queryLimit && strings.IndexFunc(query, unicode.IsControl) < 0 {
		p.query.WriteString(query)
		p.filter()
	}
	return p, err
}

func (p *panel) queryLine(width int) string {
	marker := "/"
	if !p.review {
		// Reserve up to half a narrow row for the filter. The gap after
		// the title and the cursor need three more cells.
		queryWidth := max(2, ansi.StringWidth(string(p.query.text)))
		if room := width - min(queryWidth, width/2, 8) - 3; room >= 3 {
			marker = ansi.Truncate(p.title, room, "…") + "  "
		}
	}
	return promptLine(marker, p.query, width).text + "▏"
}

func panelText(width int, options ...string) string {
	for _, text := range options {
		if ansi.StringWidth(text) <= width {
			return text
		}
	}
	return ""
}

func replyBody(pager viewport.Model) string {
	if x := pager.XOffset(); x > 0 {
		// The viewport keeps both cells of a glyph cut by the left edge.
		// Blank it before highlighting to preserve columns and avoid wrapping.
		clip := lipgloss.NewStyle().Transform(func(line string) string {
			if ansi.StringWidth(ansi.Cut(line, x, x+1)) > 1 {
				return ansi.Truncate(line, x, "") + "  " + ansi.TruncateLeft(line, x+1, "")
			}
			return line
		})
		pager.StyleLineFunc = func(int) lipgloss.Style { return clip }
	}
	return pager.View()
}

func (p *panel) view(width, height int) string {
	bodyHeight := max(1, height-2)
	var header, body, footer string
	if p.review {
		p.pager.SetWidth(width)
		p.pager.SetHeight(bodyHeight)
		// The viewport only clamps scroll offsets when setting them.
		p.pager.SetYOffset(p.pager.YOffset())
		p.pager.SetXOffset(p.pager.XOffset())
		body = replyBody(p.pager)
		progress := fmt.Sprintf("%.0f%%", p.pager.ScrollPercent()*100)
		header = p.title + "  " + progress
		footer = panelText(width, "↑↓←→ scroll · / search · n/N next/previous · q close",
			"↑↓←→ · / search · n/N · q close", "↑↓←→ / n/N q", "/ n/N q")
		if p.searching {
			footer = p.queryLine(width)
		} else if len(p.query.text) > 0 {
			count := fmt.Sprint(p.matches)
			if p.more {
				count += "+"
			}
			matches := count + " matches"
			if p.matches == 1 && !p.more {
				matches = "1 match"
			}
			header = panelText(width, header+"  "+matches, progress+"  "+matches, matches, "/ "+count)
		}
	} else {
		p.picker.SetSize(width, bodyHeight)
		p.picker.Styles.NoItems = p.picker.Styles.NoItems.MaxWidth(width)
		body = p.picker.View()
		header = p.queryLine(width)
		footer = panelText(width, "↑↓ select · Enter fill · Esc cancel",
			"↑↓ · Enter fill · Esc cancel", "↑↓ Enter Esc", "Enter Esc", "↵ Esc")
	}
	style := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("6"))
	return style.Render(ansi.Truncate(header, width, "…")) + "\n" + body + "\n" + footer
}

func (p *panel) key(k rune, fill func(string)) bool {
	// Keep the entire paste in the panel. Pasted newlines and shortcuts must
	// never select an item, send a draft or reach the next dialog.
	if p.pasting {
		if k == pasteEnd {
			p.pasting = false
			if !p.review {
				p.filter()
			}
		} else if !p.review || p.searching {
			p.appendQuery(k)
		}
		return false
	}
	if k == pasteStart {
		p.pasting = true
		return false
	}
	if k == readline.CharInterrupt || k == readline.CharEsc || k == readline.CharDelete {
		return true
	}
	if p.review {
		if !p.searching {
			return p.navigate(k)
		}
		if k == readline.CharEnter || k == readline.CharCtrlJ {
			p.search()
		} else {
			p.editQuery(k)
		}
		return false
	}
	switch k {
	case readline.CharCtrlJ, readline.CharEnter:
		if selected, ok := p.picker.SelectedItem().(choice); ok {
			fill(selected.value)
		}
		return true
	case keyUp, readline.CharPrev:
		p.picker.CursorUp()
	case keyDown, readline.CharNext:
		p.picker.CursorDown()
	case pageUp:
		p.picker.PrevPage()
	case pageDown:
		p.picker.NextPage()
	case readline.CharLineStart:
		p.picker.GoToStart()
	case readline.CharLineEnd:
		p.picker.GoToEnd()
	default:
		if p.editQuery(k) {
			p.filter()
		}
	}
	return false
}

func (p *panel) editQuery(k rune) bool {
	if k == readline.CharBackspace || k == readline.CharCtrlH || k == readline.CharCtrlU {
		return editKey(p.query, k)
	}
	return p.appendQuery(k)
}

func (p *panel) appendQuery(k rune) bool {
	return k > 0 && !unicode.IsControl(k) && len(p.query.text) < queryLimit && p.query.WriteString(string(k))
}

func (p *panel) filter() {
	if len(p.query.text) == 0 {
		p.picker.ResetFilter()
		p.picker.GoToStart()
	} else {
		p.picker.SetFilterText(string(p.query.text))
	}
}

// Feed Bubble Tea components from the existing keyboard stream. Starting a
// second terminal reader here would race approvals and bracketed paste.
func (e *lineEditor) openPanel(ctx context.Context, key rune) error {
	e.setPrompt(promptRow{})
	text := draftText(e.draft.preview().text)
	p, err := e.browse.panel(ctx, key, draftLabels.Replace(text))
	if err != nil {
		fmt.Fprintln(promptWriter{e, e.tty}, plain(ada.Redact(err.Error())))
		return nil
	}
	defer e.drawPanel("")
	fill := func(value string) {
		// History replaces a draft. A picker command temporarily takes its
		// place, preserving the cursor, attachments and cut buffer.
		command := commandPrefix(strings.TrimLeft(text, terminalWhitespace)) && e.draft.breaks == 0 && len(e.draft.images) == 0
		if key != readline.CharBckSearch && text != "" && !command && e.savedDraft == nil {
			e.savedDraft, e.draft = e.draft, newDraft()
		} else {
			e.draft.Reset()
		}
		e.draft.WriteString(value)
	}
	first := true
	for ctx.Err() == nil {
		k, n := decodeKey(e.input)
		if !p.pasting && (first || n == 0 || e.lastCR) {
			width, height, _ := term.GetSize(int(e.tty.Fd()))
			if width == 0 || height == 0 {
				width, height = 80, 24
			}
			if width < 8 || height < 3 {
				return nil
			}
			e.drawPanel(p.view(min(width-1, 512), min(height, 200)))
			first = false
		}
		if n == 0 {
			var escape <-chan time.Time
			if !p.pasting && e.input == "\x1b" {
				escape = time.After(80 * time.Millisecond)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-escape:
				e.input = ""
				return nil
			case <-e.resize:
			case chunk, ok := <-e.keys:
				if !ok {
					return io.EOF
				}
				e.acceptBatch(chunk)
			}
			continue
		}
		if n == 1 && e.input[0] == '\x1b' {
			k = readline.CharEsc
		}
		if !e.consumeKey(n) {
			continue
		}
		if p.key(k, fill) {
			e.checkCRLF(ctx)
			return nil
		}
	}
	return ctx.Err()
}

func (e *lineEditor) drawPanel(view string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if view == "" {
		e.hide()
		e.frame = ""
		return
	}
	var b strings.Builder
	b.WriteString(ansi.CursorHomePosition + ansi.EraseEntireScreen)
	w := colorprofile.Writer{Forward: &b, Profile: e.browse.profile}
	io.WriteString(&w, view)
	frame := b.String()
	if e.frame == "" {
		io.WriteString(e.tty, enterPanel)
	}
	if frame != e.frame {
		io.WriteString(e.tty, frame)
		e.frame = frame
	}
}

func viewportKey(k rune) tea.KeyPressMsg {
	switch k {
	case keyUp:
		k = tea.KeyUp
	case keyDown:
		k = tea.KeyDown
	case readline.CharBackward:
		k = tea.KeyLeft
	case readline.CharForward:
		k = tea.KeyRight
	case pageUp:
		k = tea.KeyPgUp
	case pageDown:
		k = tea.KeyPgDown
	}
	return tea.KeyPressMsg{Code: k}
}
