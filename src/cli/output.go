package cli

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
)

const terminalWhitespace = " \t\r\n"

func plain(s string) string {
	var out strings.Builder
	start := 0
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		badUTF8 := r == utf8.RuneError && size == 1
		// Raw JSON can carry a single UTF-16 surrogate encoded as WTF-8.
		if badUTF8 && len(s)-i >= 3 && s[i] == 0xed && s[i+1] >= 0xa0 && s[i+1] <= 0xbf && s[i+2]&0xc0 == 0x80 {
			i += 3
			continue
		}
		if badUTF8 || unicode.IsControl(r) && r != '\n' && r != '\t' {
			out.WriteString(s[start:i])
			if badUTF8 {
				out.WriteRune(utf8.RuneError)
			}
			start = i + size
		}
		i += size
	}
	if start == 0 {
		return s
	}
	out.WriteString(s[start:])
	return out.String()
}

type terminalStyleFilter struct {
	parser *ansi.Parser
}

func (f *terminalStyleFilter) feed(text string) string {
	if f.parser == nil && strings.IndexByte(text, ansi.ESC) < 0 {
		return plain(text)
	}
	if f.parser == nil {
		f.parser = new(ansi.Parser)
		f.parser.SetParamsSize(32)
		f.parser.SetDataSize(1) // Only SGR parameters are rendered.
	}
	var rendered strings.Builder
	f.parser.SetHandler(ansi.Handler{
		Print: func(r rune) {
			if !unicode.IsControl(r) {
				rendered.WriteRune(r)
			}
		},
		Execute: func(b byte) {
			if b == '\n' || b == '\t' {
				rendered.WriteByte(b)
			}
		},
		HandleCsi: func(cmd ansi.Cmd, params ansi.Params) {
			if cmd.Final() != 'm' || cmd.Prefix() != 0 || cmd.Intermediate() != 0 {
				return
			}
			rendered.WriteString("\x1b[")
			for i, param := range params {
				if i > 0 && params[i-1].HasMore() {
					rendered.WriteByte(':')
				} else if i > 0 {
					rendered.WriteByte(';')
				}
				if value := param.Param(-1); value >= 0 {
					rendered.WriteString(strconv.Itoa(value))
				}
			}
			rendered.WriteByte('m')
		},
	})
	for i := range len(text) {
		f.parser.Advance(text[i])
	}
	f.parser.SetHandler(ansi.Handler{})
	return rendered.String()
}

func stepLabel(n int) string {
	if n == 1 {
		return "step"
	}
	return "steps"
}
