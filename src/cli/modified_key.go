package cli

import (
	"unicode"
	"unicode/utf8"

	uv "github.com/charmbracelet/ultraviolet"
	"github.com/chzyer/readline"
)

// Kitty and xterm can encode all modified keys once Ctrl+Enter is enabled.
// Translate complete key presses to the editor's existing shortcuts. Never
// insert bytes from a terminal response or a key release into the draft.
func modifiedKey(sequence string) rune {
	var decoder uv.EventDecoder
	n, event := decoder.Decode([]byte(sequence))
	key, ok := event.(uv.KeyPressEvent)
	if !ok || n != len(sequence) {
		return 0
	}
	switch key.Mod &^ (uv.ModCapsLock | uv.ModNumLock) {
	case 0:
		switch key.Code {
		case uv.KeyEnter, uv.KeyKpEnter:
			return readline.CharEnter
		case uv.KeyEscape, uv.KeyBackspace, uv.KeyTab:
			return key.Code
		}
		fallthrough
	case uv.ModShift:
		if key.Code == uv.KeyEnter || key.Code == uv.KeyKpEnter {
			return shiftEnter
		}
		if ch, size := utf8.DecodeRuneInString(key.Text); size == len(key.Text) && size > 0 && unicode.IsPrint(ch) {
			return ch
		}
	case uv.ModCtrl:
		if key.Code == uv.KeyEnter || key.Code == uv.KeyKpEnter {
			return ctrlEnter
		}
		if ch := unicode.ToLower(key.Code); ch >= 'a' && ch <= 'z' {
			return ch - 'a' + 1
		}
	case uv.ModAlt:
		switch key.Code {
		case 'b':
			return readline.MetaBackward
		case 'f':
			return readline.MetaForward
		case 'd':
			return readline.MetaDelete
		case uv.KeyBackspace:
			return readline.MetaBackspace
		}
	}
	return 0
}
