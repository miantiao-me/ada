package ada

import "strings"

type globOptions struct {
	braces   bool
	foldCase bool
}

// Segments let a brace alternative match against the rest of the pattern
// without copying the suffix for each branch.
type globSegment struct {
	text string
	next *globSegment
}

type globCursor struct {
	seg *globSegment
	pos int
}

func (c globCursor) advance(n int) globCursor {
	c.pos += n
	for c.seg != nil && c.pos == len(c.seg.text) {
		c.seg, c.pos = c.seg.next, 0
	}
	return c
}

func (o globOptions) match(pattern, path string) bool {
	return o.matchFrom(globCursor{seg: &globSegment{text: pattern}}.advance(0), path, 0)
}

func (o globOptions) matchFrom(c globCursor, path string, pos int) bool {
	for c.seg != nil {
		pattern := c.seg.text
		ch := pattern[c.pos]
		switch ch {
		case '*':
			n := 1
			for c.pos+n < len(pattern) && pattern[c.pos+n] == '*' {
				n++
			}
			after := c.advance(n)
			if n >= 2 && (pos == 0 || path[pos-1] == '/') {
				if after.seg == nil {
					return true
				}
				if after.seg.text[after.pos] == '/' {
					rest := after.advance(1)
					if o.matchFrom(rest, path, pos) {
						return true
					}
					for i := pos; i < len(path); i++ {
						if path[i] == '/' && o.matchFrom(rest, path, i+1) {
							return true
						}
					}
					return false
				}
			}
			if after.seg == nil {
				return !strings.Contains(path[pos:], "/")
			}
			for i := pos; ; i++ {
				if o.matchFrom(after, path, i) {
					return true
				}
				if i == len(path) || path[i] == '/' {
					return false
				}
			}
		case '?':
			if pos == len(path) || path[pos] == '/' {
				return false
			}
			pos++
			c = c.advance(1)
			continue
		case '[':
			if end := globClassEnd(pattern, c.pos); end >= 0 {
				if pos == len(path) || path[pos] == '/' || !o.matchClass(pattern[c.pos+1:end], path[pos]) {
					return false
				}
				pos++
				c = c.advance(end + 1 - c.pos)
				continue
			}
		case '{':
			if o.braces {
				if end, comma := globBraceEnd(pattern, c.pos); end >= 0 && comma {
					rest := &globSegment{text: pattern[end+1:], next: c.seg.next}
					body := pattern[c.pos+1 : end]
					for {
						alt, remaining, more := globAlternative(body)
						start := globCursor{seg: &globSegment{text: alt, next: rest}}
						if o.matchFrom(start.advance(0), path, pos) {
							return true
						}
						if !more {
							return false
						}
						body = remaining
					}
				}
			}
		case '\\':
			if c.pos+1 < len(pattern) {
				ch = pattern[c.pos+1]
				c.pos++
			}
		}
		if pos == len(path) || !o.equal(ch, path[pos]) {
			return false
		}
		pos++
		c = c.advance(1)
	}
	return pos == len(path)
}

func (o globOptions) equal(a, b byte) bool {
	return a == b || o.foldCase && globLower(a) == globLower(b)
}

func globLower(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

func (o globOptions) matchClass(body string, b byte) bool {
	negated := body[0] == '!' || body[0] == '^'
	if negated {
		body = body[1:]
	}
	inRange := func(lo, hi, ch byte) bool { return lo <= ch && ch <= hi }
	other := globLower(b)
	if other == b && b >= 'a' && b <= 'z' {
		other = b - ('a' - 'A')
	}
	for len(body) > 0 {
		lo, remaining := globClassByte(body)
		hi := lo
		body = remaining
		if len(body) > 1 && body[0] == '-' {
			hi, body = globClassByte(body[1:])
		}
		if inRange(lo, hi, b) || o.foldCase && inRange(lo, hi, other) {
			return !negated
		}
	}
	return negated
}

func globClassByte(body string) (byte, string) {
	if body[0] == '\\' && len(body) > 1 {
		body = body[1:]
	}
	return body[0], body[1:]
}

func globClassEnd(pattern string, start int) int {
	i := start + 1
	if i < len(pattern) && (pattern[i] == '!' || pattern[i] == '^') {
		i++
	}
	if i < len(pattern) && pattern[i] == ']' {
		i++
	}
	for ; i < len(pattern); i++ {
		switch pattern[i] {
		case '\\':
			i++
		case ']':
			return i
		}
	}
	return -1
}

func globBraceEnd(pattern string, start int) (end int, comma bool) {
	depth := 1
	for i := start + 1; i < len(pattern); i++ {
		switch pattern[i] {
		case '\\':
			i++
		case '[':
			i = max(i, globClassEnd(pattern, i))
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i, comma
			}
		case ',':
			comma = comma || depth == 1
		}
	}
	return -1, false
}

func globAlternative(body string) (alt, rest string, more bool) {
	depth := 0
	for i := 0; i < len(body); i++ {
		switch body[i] {
		case '\\':
			i++
		case '[':
			i = max(i, globClassEnd(body, i))
		case '{':
			depth++
		case '}':
			depth = max(0, depth-1)
		case ',':
			if depth == 0 {
				return body[:i], body[i+1:], true
			}
		}
	}
	return body, "", false
}

func globHasMeta(segment string) bool {
	for i := 0; i < len(segment); i++ {
		switch segment[i] {
		case '*', '?', '\\':
			return true
		case '[':
			if globClassEnd(segment, i) >= 0 {
				return true
			}
		case '{':
			if _, comma := globBraceEnd(segment, i); comma {
				return true
			}
		}
	}
	return false
}
