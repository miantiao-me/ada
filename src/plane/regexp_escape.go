package plane

import (
	"strings"
	"unicode"

	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/engine"
)

func installRegExpEscape(r *moejs.Realm) error {
	regexp, err := r.Global.GetProp(r, r.KeyFromGoString("RegExp"))
	if err != nil {
		return err
	}
	for _, property := range []string{
		"input", "$_", "lastMatch", "$&", "lastParen", "$+", "leftContext", "$`", "rightContext", "$'",
		"$1", "$2", "$3", "$4", "$5", "$6", "$7", "$8", "$9",
	} {
		if err := regexp.AsObject().DeletePropertyOrThrow(r, r.KeyFromGoString(property)); err != nil {
			return err
		}
	}
	escape := r.NewNativeFunction(r.InternGoString("escape"), 1, regexpEscape)
	return defineRuntimeProperty(r, regexp.AsObject(), "escape", engine.ObjectValue(escape))
}

func regexpEscape(r *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
	input := moejs.Arg(args, 0)
	if !input.IsString() {
		return moejs.Undefined(), r.TypeError("not a string")
	}
	var out engine.StringBuilder
	var reserved int
	for i, c := range input.AsString().UTF16() {
		if i%1024 == 0 {
			if err := r.CheckInterrupt(); err != nil {
				return moejs.Undefined(), err
			}
		}
		asciiWord := c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z'
		switch {
		case c >= '\t' && c <= '\r':
			out.WriteASCII('\\')
			out.WriteASCII("tnvfr"[c-'\t'])
		case c < 0x21, c >= 0x80 && c < 0x100, i == 0 && asciiWord,
			c < 0x80 && strings.ContainsRune(",-=<>#&!%:;@~'`\"", rune(c)):
			writeRegExpHex(&out, c)
		case c >= 0xd800 && c <= 0xdfff, c == 0xfeff, unicode.IsSpace(rune(c)):
			// ECMAScript escapes each surrogate code unit, including paired ones.
			writeRegExpHex(&out, c)
		default:
			if c < 0x80 && !asciiWord && c != '_' {
				out.WriteASCII('\\')
			}
			out.WriteUnit(c)
		}
		if length := out.Len(); length > reserved {
			if length > engine.MaxStringLength {
				return moejs.Undefined(), r.RangeError("Invalid string length")
			}
			next := min(engine.MaxStringLength, max(length, 2*reserved, 64))
			if err := r.ChargeMemory(2 * (next - reserved)); err != nil {
				return moejs.Undefined(), err
			}
			reserved = next
		}
	}
	return engine.StringValue(out.String()), nil
}

func writeRegExpHex(out *engine.StringBuilder, c uint16) {
	const hex = "0123456789abcdef"
	out.WriteASCII('\\')
	if c < 0x100 {
		out.WriteASCII('x')
	} else {
		out.WriteASCII('u')
		out.WriteASCII(hex[c>>12])
		out.WriteASCII(hex[(c>>8)&0xf])
	}
	out.WriteASCII(hex[(c>>4)&0xf])
	out.WriteASCII(hex[c&0xf])
}
