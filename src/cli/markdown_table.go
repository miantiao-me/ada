package cli

import (
	"bytes"
	"regexp"
	"strings"

	"github.com/charmbracelet/x/ansi"
	gfm "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/text"
)

// A leading pipe lets us hold the header before the delimiter row arrives.
// Bound the delay and memory for long runs of pipe-prefixed text.
func (m *markdownRenderer) tableRow(out *strings.Builder, final bool) {
	if len(m.table)+len(m.line) > 64<<10 {
		out.Write(m.table)
		out.Write(m.line)
		out.WriteString(terminalReset)
		m.table = nil
		m.midLine = true
		return
	}
	m.table = append(m.table, m.line...)
	if !final {
		m.table = append(m.table, '\n')
	}
}

// Render once, when all display widths are known, without moving the cursor.
func (m *markdownRenderer) flushTable(out *strings.Builder) {
	if len(m.table) == 0 {
		return
	}
	source, newline := bytes.CutSuffix(m.table, []byte{'\n'})
	m.table = nil
	m.midLine = !newline
	if !m.writeTable(out, source) {
		out.Write(source)
	}
	out.WriteString(terminalReset)
	if newline {
		out.WriteByte('\n')
	}
}

var escapedTableEnd = regexp.MustCompile(`(?m)\\\|[ \t\r]*$`)

func (m *markdownRenderer) writeTable(out *strings.Builder, source []byte) bool {
	// A run of backslashes may end at a real column boundary. Goldmark
	// checks only the last backslash, so preserve the whole table verbatim.
	if bytes.Contains(source, []byte(`\\|`)) {
		return false
	}
	// Goldmark pads short rows and discards surplus cells. Keep irregular
	// rows verbatim to avoid both memory amplification and lost text.
	columns := 0
	for row := range bytes.Lines(source) {
		row = bytes.TrimSpace(row)
		pipes := bytes.Count(row, []byte{'|'}) - bytes.Count(row, []byte(`\|`))
		if bytes.HasSuffix(row, []byte{'|'}) && !bytes.HasSuffix(row, []byte(`\|`)) {
			pipes--
		}
		if pipes == 0 || columns != 0 && columns != pipes {
			return false
		}
		columns = pipes
	}
	// Goldmark strips the last pipe even when escaped. Give only the parser
	// an explicit right border so a verbatim fallback keeps the original text.
	if bytes.Contains(source, []byte(`\|`)) {
		source = escapedTableEnd.ReplaceAllLiteral(source, []byte(`\||`))
	}
	table, ok := terminalMarkdown.Parse(text.NewReader(source)).FirstChild().(*gfm.Table)
	if !ok || table.NextSibling() != nil || len(table.Alignments) != columns {
		return false
	}
	widths := make([]int, columns)
	var rows [][]string
	for row := table.FirstChild(); row != nil; row = row.NextSibling() {
		cells := make([]string, len(widths))
		cell := row.FirstChild()
		for i := range cells {
			var b strings.Builder
			markdownChildren(&b, cell, source, "")
			cells[i] = displayTabs(b.String(), 0)
			widths[i] = max(widths[i], ansi.StringWidth(cells[i]), 1)
			cell = cell.NextSibling()
		}
		rows = append(rows, cells)
	}
	width := 3 * (len(widths) - 1)
	for _, w := range widths {
		width += w
	}
	if width > m.columns() {
		return false
	}
	for r, row := range rows {
		if r > 0 {
			out.WriteByte('\n')
		}
		for i, cell := range row {
			if i > 0 {
				out.WriteString(terminalDim + " │ " + terminalReset)
			}
			pad := widths[i] - ansi.StringWidth(cell)
			left := 0
			switch table.Alignments[i] {
			case gfm.AlignRight:
				left = pad
			case gfm.AlignCenter:
				left = pad / 2
			}
			out.WriteString(strings.Repeat(" ", left))
			out.WriteString(cell)
			if i < len(row)-1 {
				out.WriteString(strings.Repeat(" ", pad-left))
			}
		}
		if r == 0 {
			out.WriteString("\n" + terminalDim)
			for i, w := range widths {
				if i > 0 {
					out.WriteString("─┼─")
				}
				out.WriteString(strings.Repeat("─", w))
			}
			out.WriteString(terminalReset)
		}
	}
	return true
}
