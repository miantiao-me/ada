package ada

import (
	"fmt"
	"regexp/syntax"
	"strconv"
	"strings"
	"unicode"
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

// Hook matchers and grep use one reversible pair per letter. Full Unicode
// folding would, for example, exclude k from a negated Kelvin sign class.
func searchOtherCase(ch rune) rune {
	upper := unicode.ToUpper(ch)
	switch {
	case upper >= 'A' && upper <= 0x17e, upper >= 0x391 && upper <= 0x3a9, upper >= 0x400 && upper <= 0x42f:
		lower := unicode.ToLower(upper)
		if ch == lower {
			return upper
		}
		if ch == upper && unicode.ToUpper(lower) == upper {
			return lower
		}
	}
	return ch
}
