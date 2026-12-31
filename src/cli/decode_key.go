package cli

import (
	"strings"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
	"github.com/chzyer/readline"
)

const (
	pasteStart rune = -100 - iota
	pasteEnd
	forwardDelete
	keyUp
	keyDown
	pageUp
	pageDown
	ctrlEnter
	shiftEnter
	ctrlO = 15
)

// A zero length leaves an incomplete UTF-8 character or escape sequence for
// the next read. Unknown keys must not silently join two halves of an approval.
func decodeKey(input string) (rune, int) {
	if !utf8.FullRuneInString(input) {
		return 0, 0
	}
	if input[0] != '\x1b' {
		return utf8.DecodeRuneInString(input)
	}
	if len(input) == 1 {
		return 0, 0
	}
	switch input[1] {
	case 'b':
		return readline.MetaBackward, 2
	case 'f':
		return readline.MetaForward, 2
	case 'd':
		return readline.MetaDelete, 2
	case '\x7f':
		return readline.MetaBackspace, 2
	case '[', 'O':
		// CSI and SS3 cursor keys share the same suffix. Bound partial input
		// and leave independent controls such as Ctrl+C for the next read.
		const maxKey = 33
		_, _, n, state := ansi.DecodeSequence(input[2:min(len(input), maxKey)], ansi.PrefixState, nil)
		n += 2
		if state != ansi.NormalState && n < maxKey {
			return 0, 0
		}
		switch input[:n] {
		case ansi.BracketedPasteStart:
			return pasteStart, n
		case ansi.BracketedPasteEnd:
			return pasteEnd, n
		case "\x1b[3~":
			return forwardDelete, n
		case "\x1b[5~":
			return pageUp, n
		case "\x1b[6~":
			return pageDown, n
		}
		if input[1] == '[' && (input[n-1] == 'u' || input[n-1] == '~' && strings.HasPrefix(input[:n], "\x1b[27;")) {
			return modifiedKey(input[:n]), n
		}
		switch input[n-1] {
		case 'A':
			return keyUp, n
		case 'B':
			return keyDown, n
		case 'C':
			return readline.CharForward, n
		case 'D':
			return readline.CharBackward, n
		case 'H':
			return readline.CharLineStart, n
		case 'F':
			return readline.CharLineEnd, n
		}
		return 0, n
	}
	return 0, 1
}
