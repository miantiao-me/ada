package ada

import (
	"regexp/syntax"
	"strings"
	"unicode/utf8"
)

// Patterns can name Unicode scalars, while a malformed input byte is its own
// matching unit. All such bytes share class membership.
const searchRawByte = utf8.MaxRune + 1

func writeSearchClass(expr *strings.Builder, text string, raw bool) {
	if raw {
		expr.WriteString("(?P<adaRawClass>")
	} else {
		expr.WriteString("(?P<adaScalarClass>")
	}
	expr.WriteString(text)
	expr.WriteByte(')')
}

// Keep class negation separate from the parser's Unicode ranges. For
// example, a scalar range covering all Unicode and a dot can parse to
// the same node even though only the dot admits a malformed byte.
func searchClassDomains(tree *syntax.Regexp, domains map[*syntax.Regexp]bool) {
	if tree.Op == syntax.OpCapture && (tree.Name == "adaRawClass" || tree.Name == "adaScalarClass") {
		domains[tree] = tree.Name == "adaRawClass"
		*tree = *tree.Sub[0]
		return
	}
	for _, child := range tree.Sub {
		searchClassDomains(child, domains)
	}
}

func addSearchRawValues(tree *syntax.Regexp, domains map[*syntax.Regexp]bool) {
	raw, isClass := domains[tree]
	switch tree.Op {
	case syntax.OpAnyChar:
		if !isClass || raw {
			tree.Op, tree.Rune = syntax.OpCharClass, []rune{0, searchRawByte}
		}
	case syntax.OpAnyCharNotNL:
		if !isClass || raw {
			tree.Op, tree.Rune = syntax.OpCharClass, []rune{0, '\n' - 1, '\n' + 1, searchRawByte}
		}
	case syntax.OpNoMatch:
		if raw {
			tree.Op, tree.Rune = syntax.OpCharClass, []rune{searchRawByte, searchRawByte}
		}
	case syntax.OpLiteral:
		if raw {
			ch := tree.Rune[0]
			tree.Op, tree.Rune = syntax.OpCharClass, []rune{ch, ch, searchRawByte, searchRawByte}
		}
	case syntax.OpCharClass:
		if raw {
			tree.Rune = append(tree.Rune, searchRawByte, searchRawByte)
		}
	default:
		for _, child := range tree.Sub {
			addSearchRawValues(child, domains)
		}
	}
}
