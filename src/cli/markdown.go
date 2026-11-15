package cli

import (
	"bytes"
	"strings"
)

const (
	terminalAccent = "\x1b[36m"
	terminalBold   = "\x1b[1m"
	terminalDim    = "\x1b[2m"
	terminalReset  = "\x1b[0m"
)

type markdownBlock uint8

const (
	markdownUndecided markdownBlock = iota
	markdownParagraph
	markdownHeading
	markdownQuote
	markdownBullet
	markdownCode
	markdownFenceOpen
	markdownFenceClose
	markdownRule
)

type markdownRenderer struct {
	width              int
	measureWidth       func() int
	line               []byte
	block              markdownBlock
	done, start, rank  int
	midLine, fence     bool
	bold, italic, code bool
}

// Keep carriage returns while classifying Markdown, then drop them before display.
func (m *markdownRenderer) feed(text string) string {
	var out strings.Builder
	for {
		line, rest, complete := strings.Cut(text, "\n")
		if !complete {
			if line != "" {
				m.line = append(m.line, line...)
				m.renderLine(&out, m.line, false)
			}
			return strings.ReplaceAll(out.String(), "\r", "")
		}
		if len(m.line) > 0 {
			m.line = append(m.line, line...)
			m.endLine(&out, m.line)
			m.line = m.line[:0]
		} else {
			m.endLine(&out, []byte(line))
		}
		text = rest
	}
}

func (m *markdownRenderer) finish() (string, bool) {
	var out strings.Builder
	if len(m.line) > 0 {
		m.renderLine(&out, m.line, true)
	}
	midLine := m.midLine
	if midLine {
		out.WriteString(terminalReset)
	}
	*m = markdownRenderer{width: m.width, measureWidth: m.measureWidth}
	return strings.ReplaceAll(out.String(), "\r", ""), midLine
}

func (m *markdownRenderer) classify(line []byte, complete bool) (markdownBlock, int, int) {
	body := bytes.TrimLeft(line, " ")
	indent := len(line) - len(body)
	if !complete && len(body) < 3 && bytes.HasPrefix([]byte("```"), body) {
		return markdownUndecided, 0, 0
	}
	fence := bytes.HasPrefix(body, []byte("```"))
	switch {
	case fence && m.fence:
		return markdownFenceClose, 0, 0
	case m.fence:
		return markdownCode, 0, 0
	case fence:
		return markdownFenceOpen, 0, 0
	case len(body) == 0:
		return markdownParagraph, 0, 0
	}
	switch body[0] {
	case '#':
		n := 0
		for n < len(body) && body[n] == '#' {
			n++
		}
		if n == len(body) && !complete {
			return markdownUndecided, 0, 0
		}
		if n < len(body) && n <= 6 && body[n] == ' ' {
			return markdownHeading, indent + n + 1, n
		}
	case '-', '*', '+', '_':
		marker := body[0]
		count, rule := 0, true
		for _, ch := range body {
			if ch == marker {
				count++
			} else if ch != ' ' {
				rule = false
				break
			}
		}
		if rule && !complete {
			return markdownUndecided, 0, 0
		}
		if rule && count >= 3 && marker != '+' {
			return markdownRule, 0, 0
		}
		if marker != '_' && len(body) >= 2 && body[1] == ' ' {
			return markdownBullet, indent + 2, 0
		}
	case '>':
		if len(body) == 1 && !complete {
			return markdownUndecided, 0, 0
		}
		skip := indent + 1
		if len(body) > 1 && body[1] == ' ' {
			skip++
		}
		return markdownQuote, skip, 0
	}
	return markdownParagraph, 0, 0
}

func (m *markdownRenderer) renderLine(out *strings.Builder, line []byte, complete bool) {
	if m.block == markdownUndecided {
		m.block, m.start, m.rank = m.classify(line, complete)
		if m.block == markdownUndecided {
			return
		}
		m.done = m.start
		switch m.block {
		case markdownBullet:
			out.Write(line[:m.start-2])
			out.WriteString(terminalAccent + "•" + terminalReset + " ")
		case markdownQuote, markdownCode:
			out.WriteString(terminalDim + "│ " + terminalReset)
		}
		m.style(out)
	}
	switch m.block {
	case markdownFenceOpen, markdownFenceClose, markdownRule:
		return
	case markdownCode:
		out.Write(line[m.done:])
		m.done = len(line)
	default:
		m.inline(out, line, complete)
	}
	m.midLine = true
}

func (m *markdownRenderer) style(out *strings.Builder) {
	out.WriteString(terminalReset)
	switch m.block {
	case markdownHeading:
		if m.rank == 1 {
			out.WriteString("\x1b[1;4m")
		} else {
			out.WriteString(terminalBold)
		}
	case markdownQuote:
		out.WriteString("\x1b[2;3m")
	}
	if m.bold {
		out.WriteString(terminalBold)
	}
	if m.italic {
		out.WriteString("\x1b[3m")
	}
	if m.code {
		out.WriteString(terminalAccent)
	}
}

func (m *markdownRenderer) inline(out *strings.Builder, line []byte, complete bool) {
	i := m.done
	for i < len(line) {
		if m.code {
			next := bytes.IndexByte(line[i:], '`')
			if next < 0 {
				out.Write(line[i:])
				i = len(line)
				break
			}
			out.Write(line[i : i+next])
			m.code = false
			m.style(out)
			i += next + 1
			continue
		}
		switch line[i] {
		case '`':
			m.code = true
			m.style(out)
			i++
		case '*':
			next := i + 1
			if next == len(line) && !complete {
				m.done = i
				return
			}
			if next < len(line) && line[next] == '*' {
				next++
				if !m.bold && next == len(line) && !complete {
					m.done = i
					return
				}
				opens := !m.bold && next < len(line) && line[next] != ' '
				closes := m.bold && i > m.start && line[i-1] != ' '
				if opens || closes {
					m.bold = opens
					m.style(out)
				} else {
					out.WriteString("**")
				}
			} else {
				opens := !m.italic && next < len(line) && line[next] != ' ' &&
					(i == m.start || !markdownWord(line[i-1]))
				closes := m.italic && i > m.start && line[i-1] != ' '
				if opens || closes {
					m.italic = opens
					m.style(out)
				} else {
					out.WriteByte('*')
				}
			}
			i = next
		default:
			end := len(line)
			if next := bytes.IndexAny(line[i+1:], "`*"); next >= 0 {
				end = i + 1 + next
			}
			out.Write(line[i:end])
			i = end
		}
	}
	m.done = i
}

func markdownWord(ch byte) bool {
	return ch >= 0x80 || ch >= '0' && ch <= '9' || ch >= 'A' && ch <= 'Z' || ch >= 'a' && ch <= 'z'
}

func (m *markdownRenderer) endLine(out *strings.Builder, line []byte) {
	m.renderLine(out, line, true)
	switch m.block {
	case markdownFenceOpen:
		m.fence = true
		language := strings.Trim(strings.TrimLeft(strings.Trim(string(line), " \t\r"), "`"), " \t\r")
		if language != "" {
			out.WriteString(terminalDim + language + terminalReset + "\n")
		}
	case markdownFenceClose:
		m.fence = false
	case markdownRule:
		width := m.width
		if width <= 0 && m.measureWidth != nil {
			width = m.measureWidth()
		}
		if width <= 0 {
			width = 80
		}
		out.WriteString(terminalDim + strings.Repeat("─", min(80, max(10, width-6))) + terminalReset + "\n")
	default:
		out.WriteString(terminalReset + "\n")
	}
	m.block, m.done, m.midLine = markdownUndecided, 0, false
	m.bold, m.italic, m.code = false, false, false
}
