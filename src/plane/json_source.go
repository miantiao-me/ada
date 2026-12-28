package plane

import (
	"fmt"
	"strings"

	"github.com/MoeForge/moejs/engine"
)

// Keep offsets in UTF-16 so a reviver can receive an exact slice of the
// input. QuickJS reports syntax positions in UTF-8 bytes.
type jsonSource struct {
	realm *engine.Realm
	text  *engine.String
	ascii string
	units []uint16
	keep  bool

	pos, start, line, lineStart int
	token                       int
	message                     string
	err                         error
}

type jsonSourceValue struct {
	start, end int
	original   engine.Value
	array      []*jsonSourceValue
	object     map[engine.PropertyKey]*jsonSourceValue
	duplicate  bool
}

type jsonSourceMember struct {
	key   engine.PropertyKey
	value *jsonSourceValue
}

const (
	jsonEnd = -1 - iota
	jsonString
	jsonNumber
	jsonLiteral
	jsonWord
)

func scanJSONSource(r *engine.Realm, text *engine.String, keep bool) (*jsonSourceValue, *jsonSource, error) {
	s := &jsonSource{realm: r, text: text, keep: keep, line: 1}
	if ascii, ok := text.ASCII(); ok {
		s.ascii = ascii
	} else {
		s.units = text.UTF16()
	}
	s.next()
	value := s.value()
	if !s.failed() && s.token != jsonEnd {
		s.message = "unexpected data at the end"
	}
	return value, s, s.err
}

func (s *jsonSource) failed() bool { return s.message != "" || s.err != nil }

func (s *jsonSource) unit(pos int) uint16 {
	if pos >= s.text.Len() {
		return 0
	}
	if s.units != nil {
		return s.units[pos]
	}
	return uint16(s.ascii[pos])
}

func (s *jsonSource) advance() {
	s.pos++
	if s.pos%4096 == 0 {
		s.err = s.realm.CheckInterrupt()
	}
}

func (s *jsonSource) byteOffset(pos int) int {
	if s.units == nil {
		return pos
	}
	return len(s.text.Substring(0, pos).GoString())
}

func (s *jsonSource) locationError(message string, at int) {
	pos := s.byteOffset(at)
	line, start := 1, 0
	text := s.text.GoString()
	i := 0
	for ; i < pos; i++ {
		if text[i] == '\r' || text[i] == '\n' {
			if text[i] == '\r' && i+1 < len(text) && text[i+1] == '\n' {
				i++
			}
			// Ada's diagnostic position advances past the newline before
			// continuing its scan. The stack uses the token's own position.
			i++
			line++
			start = i
		}
	}
	s.message = fmt.Sprintf("%s in JSON at position %d (line %d column %d)", message, pos, line, i-start+1)
}

func (s *jsonSource) next() {
	if s.failed() {
		return
	}
	for !s.failed() && s.pos < s.text.Len() {
		switch s.unit(s.pos) {
		case ' ', '\t':
			s.advance()
		case '\n', '\r':
			if s.unit(s.pos) == '\r' && s.unit(s.pos+1) == '\n' {
				s.advance()
			}
			s.advance()
			s.line++
			s.lineStart = s.pos
		default:
			goto token
		}
	}
token:
	s.start = s.pos
	s.token = jsonEnd
	if s.failed() || s.pos == s.text.Len() {
		return
	}
	first := s.unit(s.pos)
	switch {
	case first == '"':
		s.token = jsonString
		s.string()
	case first == '-' || jsonDigit(first):
		s.token = jsonNumber
		s.number()
	case jsonLetter(first):
		s.token = jsonWord
		for !s.failed() && (jsonLetter(s.unit(s.pos)) || jsonDigit(s.unit(s.pos))) {
			s.advance()
		}
		switch s.text.Substring(s.start, s.pos).GoString() {
		case "true", "false", "null":
			s.token = jsonLiteral
		}
	case first >= 128:
		s.message = fmt.Sprintf("Unexpected token '\\u%04x' in JSON", first)
	default:
		s.token = int(first)
		s.advance()
	}
}

func jsonDigit(c uint16) bool { return c >= '0' && c <= '9' }

func jsonLetter(c uint16) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_' || c == '$'
}

func (s *jsonSource) digits() {
	for !s.failed() && jsonDigit(s.unit(s.pos)) {
		s.advance()
	}
}

func (s *jsonSource) number() {
	if s.unit(s.pos) == '-' {
		if !jsonDigit(s.unit(s.pos + 1)) {
			s.locationError("No number after minus sign", s.pos)
			return
		}
		s.advance()
	}
	if s.unit(s.pos) == '0' && jsonDigit(s.unit(s.pos+1)) {
		s.locationError("Unexpected number", s.pos)
		return
	}
	s.digits()
	if s.unit(s.pos) == '.' {
		s.advance()
		if !jsonDigit(s.unit(s.pos)) {
			s.locationError("Unterminated fractional number", s.pos)
			return
		}
		s.digits()
	}
	if c := s.unit(s.pos); c == 'e' || c == 'E' {
		s.advance()
		if c := s.unit(s.pos); c == '+' || c == '-' {
			s.advance()
		}
		if !jsonDigit(s.unit(s.pos)) {
			s.locationError("Exponent part is missing a number", s.pos)
			return
		}
		s.digits()
	}
}

func (s *jsonSource) string() {
	s.advance()
	for !s.failed() && s.pos < s.text.Len() {
		c := s.unit(s.pos)
		s.advance()
		switch {
		case c == '"':
			return
		case c < 0x20:
			s.locationError("Bad control character in string literal", s.pos-1)
		case c == '\\' && s.pos != s.text.Len():
			c = s.unit(s.pos)
			s.advance()
			switch c {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
			case 'u':
				for i := 0; i < 4 && !s.failed(); i++ {
					c = s.unit(s.pos)
					if jsonDigit(c) || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F' {
						s.advance()
					} else {
						s.locationError("Bad Unicode escape", s.pos)
					}
				}
			default:
				s.locationError("Bad escaped character", s.pos-1)
			}
		}
	}
	if !s.failed() {
		s.message = "Unexpected end of JSON input"
	}
}

func (s *jsonSource) value() *jsonSourceValue {
	if s.failed() {
		return nil
	}
	var value *jsonSourceValue
	if s.keep {
		if s.err = s.realm.ChargeMemory(80); s.err != nil {
			return nil
		}
		value = &jsonSourceValue{start: s.start, end: s.pos}
	}
	switch s.token {
	case '{':
		s.readObject(value)
	case '[':
		s.readArray(value)
	case jsonLiteral, jsonNumber, jsonString:
		s.next()
	case jsonEnd:
		s.message = "Unexpected end of JSON input"
	default:
		word := s.text.Substring(s.start, s.pos).GoString()
		if len(word) > 0 && word[0] == 0 {
			word = ""
		}
		s.message = "unexpected token: '" + word + "'"
	}
	return value
}

func (s *jsonSource) readObject(value *jsonSourceValue) {
	s.next()
	var members []jsonSourceMember
	if s.token != '}' {
		for !s.failed() {
			if s.token != jsonString {
				s.locationError("Expected property name or '}'", s.start)
				break
			}
			var key engine.PropertyKey
			if value != nil {
				decoded, err := s.realm.JSONParse(s.text.Substring(s.start, s.pos))
				if err != nil {
					s.err = err
					return
				}
				key = s.realm.KeyFromString(decoded.AsString())
			}
			s.next()
			if s.failed() {
				break
			}
			if s.token != ':' {
				s.locationError("Expected ':' after property name", s.start)
				break
			}
			s.next()
			child := s.value()
			if s.failed() {
				break
			}
			if value != nil {
				members = append(members, jsonSourceMember{key: key, value: child})
			}
			if s.token == '}' {
				break
			}
			if s.token != ',' {
				s.locationError("Expected ',' or '}' after property value", s.start)
				break
			}
			s.next()
		}
	}
	if value != nil && !s.failed() {
		value.object = make(map[engine.PropertyKey]*jsonSourceValue, len(members))
		for _, member := range members {
			if earlier := value.object[member.key]; earlier != nil && len(members) <= 8 {
				// QuickJS uses the first record until this object switches
				// from a linear lookup to a hash table.
				earlier.duplicate = true
			} else {
				value.object[member.key] = member.value
			}
		}
	}
	s.next()
}

func (s *jsonSource) readArray(value *jsonSourceValue) {
	s.next()
	if value != nil {
		value.array = make([]*jsonSourceValue, 0)
	}
	if s.token != ']' {
		for !s.failed() {
			child := s.value()
			if s.failed() {
				break
			}
			if value != nil {
				value.array = append(value.array, child)
			}
			if s.token == ']' {
				break
			}
			if s.token != ',' {
				s.locationError("Expected ',' or ']' after array element", s.start)
				break
			}
			s.next()
		}
	}
	s.next()
}

func (s *jsonSource) syntaxMessage() string {
	// A QuickJS error message uses a fixed UTF-8 buffer.
	if len(s.message) > 255 {
		return strings.ToValidUTF8(s.message[:255], "\uFFFD")
	}
	return s.message
}
