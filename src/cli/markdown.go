package cli

import (
	"bytes"
	"strconv"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	gfm "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

const (
	terminalAccent = "\x1b[36m"
	terminalBold   = "\x1b[1m"
	terminalDim    = "\x1b[2m"
	terminalReset  = "\x1b[0m"
)

var terminalMarkdown = goldmark.New(goldmark.WithExtensions(extension.GFM)).Parser()

type markdownRenderer struct {
	width        int
	measureWidth func() int
	line, table  []byte
	fence, style string
	containers   []int // Outer to inner, zero for a quote or the list item's indent.
	done, scan   int
	midLine      bool
}

func (m *markdownRenderer) columns() int {
	width := m.width
	if width <= 0 && m.measureWidth != nil {
		width = m.measureWidth()
	}
	if width <= 0 {
		return 80
	}
	return width
}

// The editor owns the cursor. Only append confirmed text, never redraw.
func (m *markdownRenderer) feed(s string) string {
	var out strings.Builder
	for s != "" {
		part, rest, newline := strings.Cut(s, "\n")
		m.line = append(m.line, part...)
		m.render(&out, newline, false)
		if newline {
			if m.midLine {
				out.WriteByte('\n')
			}
			m.line, m.done, m.scan = m.line[:0], 0, 0
			m.style, m.midLine = "", false
		}
		s = rest
	}
	return strings.ReplaceAll(out.String(), "\r", "")
}

func (m *markdownRenderer) finish() (string, bool) {
	var out strings.Builder
	if len(m.line) != 0 {
		m.render(&out, true, true)
	}
	m.flushTable(&out)
	midLine := m.midLine
	*m = markdownRenderer{width: m.width, measureWidth: m.measureWidth}
	return strings.ReplaceAll(out.String(), "\r", ""), midLine
}

func (m *markdownRenderer) render(out *strings.Builder, complete, final bool) {
	if !m.midLine {
		if !m.startLine(out, complete, final) {
			return
		}
		m.midLine, m.scan = true, 0
	}
	if m.fence != "" {
		out.Write(m.line[m.done:])
		m.done = len(m.line)
	} else {
		m.inline(out, complete)
	}
	if complete {
		out.WriteString(terminalReset)
	}
}

// Reuse the inline scan cursor until the block prefix is unambiguous.
func (m *markdownRenderer) pendingMarker() bool {
	line := m.line
	for ; m.scan < len(line); m.scan++ {
		i, c := m.scan, line[m.scan]
		switch {
		case c == '[' || (c == '`' || c == '~') && i >= 2 && line[i-1] == c && line[i-2] == c:
			return true // A task or fence needs the whole line.
		case util.IsNumeric(c):
			// CommonMark ordered list markers have at most nine digits.
			if i >= 9 && len(bytes.TrimLeft(line[i-9:i], "0123456789")) == 0 {
				return false
			}
		case strings.IndexByte(" \t\r#>-+*_.)`~", c) < 0:
			return false
		}
	}
	return true
}

// Recognize the fence before emitting any quote or list markers. Keep nested
// fences verbatim, including their language and the original container prefix.
func (m *markdownRenderer) openFence(block ast.Node) *ast.FencedCodeBlock {
	n := block
	for n != nil && n.FirstChild() != nil && n.FirstChild().Type() == ast.TypeBlock {
		n = n.FirstChild()
	}
	code, ok := n.(*ast.FencedCodeBlock)
	if !ok {
		return nil
	}
	marker := m.line[bytes.IndexAny(m.line, "`~"):]
	m.fence = string(marker[:len(marker)-len(bytes.TrimLeft(marker, string(marker[0])))])
	for parent := block; parent != n; parent = parent.FirstChild() {
		switch v := parent.(type) {
		case *ast.Blockquote:
			m.containers = append(m.containers, 0)
		case *ast.ListItem:
			m.containers = append(m.containers, v.Offset)
		}
	}
	return code
}

// Match the containers of a nested fence without stripping them from output.
// A missing quote or a dedent ends the fence even without a closing marker.
func (m *markdownRenderer) fenceBody(line []byte) ([]byte, bool) {
	for _, indent := range m.containers {
		if indent == 0 {
			width, pos := util.IndentWidthN(line, 0, 4)
			if width > 3 || pos == len(line) || line[pos] != '>' {
				return nil, false
			}
			line = line[pos+1:]
			if len(line) > 0 && (line[0] == ' ' || line[0] == '\t') {
				line = line[1:]
			}
			continue
		}
		pos, _ := util.IndentPosition(line, 0, indent)
		if pos < 0 {
			return nil, util.IsBlank(line)
		}
		line = line[pos:]
	}
	return line, true
}

// Code and pipe tables keep their own line boundaries. Goldmark handles the
// remaining block syntax once, after the initial marker is unambiguous.
func (m *markdownRenderer) startLine(out *strings.Builder, complete, final bool) bool {
	line := m.line
	if m.fence != "" {
		nested := len(m.containers) != 0
		prefix := " \t\r" + m.fence[:1]
		if nested {
			prefix += ">"
		}
		// Wait for a potential closer, scanning only the newly arrived bytes.
		if !complete && len(bytes.TrimLeft(line[m.scan:], prefix)) == 0 {
			m.scan = len(line)
			return false
		}
		code, inside := m.fenceBody(line)
		indent, pos := util.IndentWidthN(code, 0, 4)
		marker := bytes.TrimRight(code[pos:], " \t\r")
		closed := indent <= 3 && len(marker) >= len(m.fence) && len(bytes.TrimLeft(marker, m.fence[:1])) == 0
		if !inside || closed {
			m.fence, m.containers, m.scan = "", nil, 0
		}
		if inside {
			if nested {
				out.Write(line)
				m.done = len(line)
			} else if closed {
				return false
			} else {
				out.WriteString(terminalDim + "│ " + terminalReset)
			}
			return true
		}
	}
	indent, pos := util.IndentWidthN(line, 0, 4)
	body := line[pos:]
	if len(body) == 0 && !complete {
		return false
	}
	if indent <= 3 && bytes.HasPrefix(body, []byte{'|'}) {
		if complete {
			m.tableRow(out, final)
		}
		return false
	}
	m.flushTable(out)
	if indent > 3 || len(body) == 0 || strings.IndexByte("#>-+*_`~0123456789", body[0]) < 0 {
		out.WriteString(terminalReset)
		return true
	}
	if !complete && m.pendingMarker() {
		return false
	}
	block := terminalMarkdown.Parse(text.NewReader(line)).FirstChild()
	if code := m.openFence(block); code != nil {
		if len(m.containers) != 0 {
			return true
		}
		if lang := code.Language(line); len(lang) > 0 && !final {
			out.WriteString(terminalDim + string(lang) + terminalReset + "\n")
		}
		return false
	}
	switch block := block.(type) {
	case *ast.ThematicBreak:
		// Preserve literal CR-terminated markers before the display filter.
		if bytes.HasSuffix(line, []byte{'\r'}) {
			out.Write(line)
		} else {
			out.WriteString(terminalDim + strings.Repeat("─", min(80, max(10, m.columns()-6))))
		}
		m.done = len(line)
		return true
	case *ast.Heading, *ast.Blockquote, *ast.List:
		out.Write(line[:indent])
		m.done = len(line)
		for n := block; n != nil && n.Type() == ast.TypeBlock; n = n.FirstChild() {
			switch v := n.(type) {
			case *ast.Heading:
				m.style = terminalBold
				if v.Level == 1 {
					m.style = "\x1b[1;4m"
				}
			case *ast.Blockquote:
				out.WriteString(terminalDim + "│ " + terminalReset)
				m.style = "\x1b[2;3m"
			case *ast.List:
				if v.IsOrdered() {
					out.WriteString(strconv.Itoa(v.Start) + string(v.Marker) + " ")
				} else {
					out.WriteString(terminalAccent + "•" + terminalReset + " ")
				}
			}
			if n.Lines().Len() > 0 {
				m.done = n.Lines().At(0).Start
				if _, task := n.FirstChild().(*gfm.TaskCheckBox); task {
					out.WriteString(terminalReset + m.style)
					markdownChildren(out, n, line, m.style)
					m.done = len(line)
					return true
				}
			}
		}
	}
	out.WriteString(terminalReset + m.style)
	return true
}

// A candidate span ends after a run of closing punctuation. Let Goldmark
// decide whether the whole span is one inline node. On ambiguity, parse the
// remaining suffix once at end of line. Both cursors index source bytes.
func (m *markdownRenderer) inline(out *strings.Builder, complete bool) {
	s := m.line
	for m.done < len(s) {
		n := bytes.IndexAny(s[m.done:], "*_`~[!<\\")
		if n < 0 {
			out.Write(s[m.done:])
			m.done = len(s)
			return
		}
		out.Write(s[m.done : m.done+n])
		m.done += n
		if m.scan < 0 {
			break
		}
		close := s[m.done]
		// Keep identifiers intact and don't delay prose after an exclamation.
		if close == '_' && m.done > 0 && util.IsAlphaNumeric(s[m.done-1]) ||
			close == '!' && m.done+1 < len(s) && s[m.done+1] != '[' ||
			close == '[' && m.done > 0 && s[m.done-1] == '\x1b' {
			out.WriteByte(close)
			m.done++
			continue
		}
		switch close {
		case '[', '!':
			close = ')'
		case '<':
			close = '>'
		}
		m.scan = max(m.scan, m.done+2)
		for ; m.scan < len(s); m.scan++ {
			if s[m.scan-1] != close || s[m.scan] == close {
				continue
			}
			if s[m.done+1] == close && (m.scan-m.done < 4 || s[m.scan-2] != close) {
				continue
			}
			break
		}
		if m.scan >= len(s) {
			break
		}
		span := s[m.done:m.scan]
		p, ok := terminalMarkdown.Parse(text.NewReader(span)).FirstChild().(*ast.Paragraph)
		if !ok || p.ChildCount() != 1 || p.FirstChild().Kind() == ast.KindText {
			m.scan = -1
			break
		}
		markdownChildren(out, p, span, m.style)
		m.done = m.scan
	}
	if complete && m.done < len(s) {
		rest := s[m.done:]
		// In the CLI a lone emphasis opener before CR styles only the CR,
		// which the terminal output filter drops.
		if bytes.Equal(rest, []byte("*\r")) && m.done > 0 && s[m.done-1] == ' ' {
			return
		}
		if p, ok := terminalMarkdown.Parse(text.NewReader(rest)).FirstChild().(*ast.Paragraph); ok {
			markdownChildren(out, p, rest, m.style)
		} else {
			out.Write(rest)
		}
	}
}

func markdownChildren(out *strings.Builder, parent ast.Node, source []byte, style string) {
	for child := parent.FirstChild(); child != nil; child = child.NextSibling() {
		var add string
		var destination []byte
		switch n := child.(type) {
		case *ast.Text:
			v := n.Value(source)
			if !n.IsRaw() && parent.Kind() != ast.KindCodeSpan {
				v = util.UnescapePunctuations(v)
			}
			out.Write(v)
			continue
		case *ast.RawHTML:
			out.Write(n.Segments.Value(source))
			continue
		case *ast.AutoLink:
			out.Write(n.Label(source))
			continue
		case *gfm.TaskCheckBox:
			if n.IsChecked {
				out.WriteString("[x] ")
			} else {
				out.WriteString("[ ] ")
			}
		case *ast.Emphasis:
			add = "\x1b[3m"
			if n.Level == 2 {
				add = terminalBold
			}
		case *ast.CodeSpan:
			add = terminalAccent
		case *gfm.Strikethrough:
			add = "\x1b[9m"
		case *ast.Link:
			add, destination = "\x1b[4m", n.Destination
		case *ast.Image:
			destination = n.Destination
		}
		if add != "" && strings.Contains(style, add) {
			add = ""
		}
		if add != "" {
			out.WriteString(terminalReset + style + add)
		}
		markdownChildren(out, child, source, style+add)
		if add != "" {
			out.WriteString(terminalReset + style)
		}
		if len(destination) > 0 {
			out.WriteString(" (" + string(destination) + ")")
		}
	}
}
