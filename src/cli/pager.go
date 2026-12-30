package cli

import (
	"strings"

	"charm.land/bubbles/v2/viewport"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/chzyer/readline"
	"github.com/clipperhouse/uax29/v2/graphemes"
)

func replyViewport(reply string, colors bool) viewport.Model {
	if colors {
		reply = highlightReply(reply)
	} else {
		reply = plain(ansi.Strip(reply))
	}
	lines := strings.Split(reply, "\n")
	for i, line := range lines {
		lines[i] = displayTabs(line, 0)
	}
	v := viewport.New()
	v.HighlightStyle = lipgloss.NewStyle().Underline(true)
	v.SelectedHighlightStyle = lipgloss.NewStyle().Reverse(true)
	v.SetContentLines(lines)
	return v
}

func (p *panel) navigate(k rune) bool {
	switch k {
	case 'q', ctrlO, readline.CharEnter, readline.CharCtrlJ:
		return true
	case '/', readline.CharBckSearch:
		p.query.Reset()
		p.searching = true
	case 'n':
		p.pager.HighlightNext()
	case 'N':
		p.pager.HighlightPrevious()
	case 'g', readline.CharLineStart:
		p.pager.GotoTop()
	case 'G', readline.CharLineEnd:
		p.pager.GotoBottom()
	default:
		p.pager, _ = p.pager.Update(viewportKey(k))
	}
	return false
}

func (p *panel) search() {
	p.searching, p.matches, p.more = false, 0, false
	term := string(p.query.text)
	if term == "" {
		p.pager.SetContent(p.source)
		return
	}
	// The viewport takes byte ranges into its exact LF-normalized content.
	// Remove styles first so a search can span two different token colors.
	text := ansi.Strip(p.source)
	matches, more := replyMatches(text, term)
	p.matches, p.more = len(matches), more
	p.pager.SetContent(text)
	if len(matches) > 0 {
		p.pager.GotoTop()
		p.pager.SetHighlights(matches)
	}
}

func replyMatches(text, term string) ([][]int, bool) {
	var matches [][]int
	// Lip Gloss cuts the original line for every highlighted range. Bound
	// repeated work even for a reply consisting of one long line.
	base, budget := 0, 4<<20
	for line := range strings.SplitSeq(text, "\n") {
		it := graphemes.FromString(line)
		for pos := 0; pos < len(line); {
			i := strings.Index(line[pos:], term)
			if i < 0 {
				break
			}
			budget -= len(line)
			if len(matches) == 1024 || budget < 0 && len(matches) != 0 {
				return matches, true
			}
			// Expand a hit inside a combining sequence or emoji to the whole
			// displayed character. Resume after it to avoid overlapping ranges.
			start, end := pos+i, pos+i+len(term)
			for it.Next() {
				if it.Start() <= start {
					pos = it.Start()
				}
				if it.End() >= end {
					matches = append(matches, []int{base + pos, base + it.End()})
					pos = it.End()
					break
				}
			}
		}
		base += len(line) + 1
	}
	return matches, false
}
