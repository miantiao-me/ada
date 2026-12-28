package ada

import (
	"fmt"
	"regexp/syntax"
	"strconv"
	"strings"
)

func searchFlags(prefix string, insensitive bool) (string, bool) {
	if prefix == "(" {
		return "(?:", insensitive
	}
	flags := prefix[2 : len(prefix)-1]
	on, off, enable := "", "", true
	for _, c := range flags {
		switch c {
		case '-':
			enable = false
		case 'i':
			insensitive = enable
		default:
			if enable {
				on += string(c)
			} else {
				off += string(c)
			}
		}
	}
	if off != "" {
		on += "-" + off
	}
	if on == "" && strings.HasSuffix(prefix, ")") {
		return "", insensitive
	}
	return "(?" + on + prefix[len(prefix)-1:], insensitive
}

func searchFoldedLiteral(ch rune) string {
	return fmt.Sprintf("[\\x{%x}\\x{%x}]", ch, searchOtherCase(ch))
}

func foldSearchEscape(escaped string) string {
	if hex, ok := strings.CutPrefix(escaped, "\\x{"); ok {
		value, _ := strconv.ParseUint(hex[:len(hex)-1], 16, 32)
		if ch := rune(value); ch != searchOtherCase(ch) {
			return searchFoldedLiteral(ch)
		}
	}
	return escaped
}

func writeSearchClassFold(expr *strings.Builder) {
	inner, _ := strings.CutPrefix(expr.String()[1:], "^")
	tree, err := syntax.Parse("["+inner+"]", syntax.Perl)
	if err != nil {
		// The full pattern parser reports this with the source offset.
		return
	}
	for _, pair := range searchCasePairs {
		a, b := searchClassContains(tree, pair[0]), searchClassContains(tree, pair[1])
		switch {
		case a && !b:
			fmt.Fprintf(expr, "\\x{%x}", pair[1])
		case b && !a:
			fmt.Fprintf(expr, "\\x{%x}", pair[0])
		}
	}
}

func searchClassContains(tree *syntax.Regexp, ch rune) bool {
	switch tree.Op {
	case syntax.OpLiteral:
		return len(tree.Rune) == 1 && tree.Rune[0] == ch
	case syntax.OpCharClass:
		return (&syntax.Inst{Op: syntax.InstRune, Rune: tree.Rune}).MatchRune(ch)
	case syntax.OpAnyChar:
		return true
	case syntax.OpAnyCharNotNL:
		return ch != '\n'
	default:
		return false
	}
}

var searchCasePairs = func() [][2]rune {
	var pairs [][2]rune
	for ch := rune('A'); ch <= 0x45f; ch++ {
		if other := searchOtherCase(ch); ch < other {
			pairs = append(pairs, [2]rune{ch, other})
		}
	}
	return pairs
}()

// Ada folds one partner per letter in these ranges. Some Unicode casefold
// groups have additional members, like k, K and the Kelvin sign.
func searchOtherCase(ch rune) rune {
	switch {
	case ch >= 'A' && ch <= 'Z',
		ch >= 0xc0 && ch <= 0xd6, ch >= 0xd8 && ch <= 0xde,
		ch >= 0x391 && ch <= 0x3a1, ch >= 0x3a3 && ch <= 0x3a9,
		ch >= 0x410 && ch <= 0x42f:
		return ch + 32
	case ch >= 'a' && ch <= 'z',
		ch >= 0xe0 && ch <= 0xf6, ch >= 0xf8 && ch <= 0xfe,
		ch >= 0x3b1 && ch <= 0x3c1, ch >= 0x3c3 && ch <= 0x3c9,
		ch >= 0x430 && ch <= 0x44f:
		return ch - 32
	case ch >= 0x400 && ch <= 0x40f:
		return ch + 80
	case ch >= 0x450 && ch <= 0x45f:
		return ch - 80
	case ch == 0xff:
		return 0x178
	case ch == 0x178:
		return 0xff
	case ch >= 0x100 && ch <= 0x12f, ch >= 0x132 && ch <= 0x137, ch >= 0x14a && ch <= 0x177:
		return ch ^ 1
	case ch >= 0x139 && ch <= 0x148, ch >= 0x179 && ch <= 0x17e:
		return ((ch - 1) ^ 1) + 1
	default:
		return ch
	}
}
