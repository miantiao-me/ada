package ada

import (
	"errors"
	"fmt"
	"regexp"
	"regexp/syntax"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

const searchDepthLimit = 200

const (
	wordStart = 1 << (6 + iota)
	wordEnd
)

type searchRegex struct {
	plain   *regexp.Regexp
	prog    *syntax.Prog
	prefix  string
	literal bool
	queue   [2]regexQueue
	stack   []uint32
}

func compileSearchRegex(pattern string, insensitive, multiline bool) (*searchRegex, error) {
	p, err := normalizeSearchPattern(pattern, insensitive)
	if err != nil {
		return nil, err
	}
	expr := p.text
	if multiline {
		expr = "(?ms)" + expr
	}
	tree, err := syntax.Parse(expr, syntax.Perl)
	if err != nil {
		return nil, searchRegexError(pattern, err)
	}
	if size := sizeSearchPattern(tree, p.repeats); size >= searchProgramLimit {
		return nil, patternError(0, "pattern too large")
	}
	domains := make(map[*syntax.Regexp]bool)
	searchClassDomains(tree, domains)
	m := &searchRegex{}
	if !p.directional && (!multiline || !searchCanMatchEmpty(tree)) {
		// The regular expression is already valid and within Ada's program
		// limit. regexp.Compile can still reject counts over its own limit.
		m.plain, _ = regexp.Compile(tree.String())
	}
	addSearchRawValues(tree, domains)
	prog, err := syntax.Compile(tree.Simplify())
	if err != nil {
		return nil, searchRegexError(pattern, err)
	}
	names := tree.CapNames()
	for i := range prog.Inst {
		inst := &prog.Inst[i]
		if inst.Op != syntax.InstCapture || inst.Arg%2 != 0 {
			continue
		}
		switch names[inst.Arg/2] {
		case "adaWordStart":
			inst.Op, inst.Arg = syntax.InstEmptyWidth, wordStart
		case "adaWordEnd":
			inst.Op, inst.Arg = syntax.InstEmptyWidth, wordEnd
		}
	}
	m.prog = prog
	m.prefix, m.literal = prog.Prefix()
	for i := range m.queue {
		m.queue[i].seen = make([]bool, len(prog.Inst))
	}
	return m, nil
}

func searchCanMatchEmpty(tree *syntax.Regexp) bool {
	switch tree.Op {
	case syntax.OpEmptyMatch, syntax.OpBeginLine, syntax.OpEndLine, syntax.OpBeginText, syntax.OpEndText,
		syntax.OpWordBoundary, syntax.OpNoWordBoundary, syntax.OpStar, syntax.OpQuest:
		return true
	case syntax.OpPlus, syntax.OpCapture:
		return searchCanMatchEmpty(tree.Sub[0])
	case syntax.OpRepeat:
		return tree.Min == 0 || searchCanMatchEmpty(tree.Sub[0])
	case syntax.OpConcat:
		for _, part := range tree.Sub {
			if !searchCanMatchEmpty(part) {
				return false
			}
		}
		return true
	case syntax.OpAlternate:
		for _, part := range tree.Sub {
			if searchCanMatchEmpty(part) {
				return true
			}
		}
	}
	return false
}

func patternError(pos int, message string) error {
	return fmt.Errorf("invalid regular expression at offset %d: %s", pos, message)
}

func searchRegexError(pattern string, err error) error {
	if err == nil {
		return nil
	}
	var syntaxErr *syntax.Error
	if !errors.As(err, &syntaxErr) {
		return err
	}
	pos := max(0, strings.LastIndex(pattern, syntaxErr.Expr))
	message := string(syntaxErr.Code)
	switch syntaxErr.Code {
	case syntax.ErrInvalidCharRange:
		message = "invalid range in character class"
		if strings.HasPrefix(syntaxErr.Expr, "[:") {
			message = "unknown POSIX class"
		}
	case syntax.ErrMissingRepeatArgument:
		message = "repetition operator missing expression"
	case syntax.ErrInvalidRepeatOp:
		pos += len(syntaxErr.Expr) - 1
		message = "nested quantifier; wrap the operand in a group"
		if strings.HasSuffix(syntaxErr.Expr, "+") {
			message = "possessive quantifiers are not supported"
		}
	case syntax.ErrInvalidRepeatSize:
		message = "invalid repetition range"
	case syntax.ErrLarge:
		message = "pattern too large"
	}
	return patternError(pos, message)
}

type searchPattern struct {
	text        string
	directional bool
	repeats     []searchRepeat
}

func normalizeSearchPattern(pattern string, insensitive bool) (searchPattern, error) {
	type group struct {
		start       int
		insensitive bool
		branchStart int
		hasBranches bool
	}
	var result searchPattern
	var expr strings.Builder
	var groups []group
	var root group
	var branches []int
	hasAtom, repeated := false, false
	for i := 0; i < len(pattern); {
		pos, c := i, pattern[i]
		i++
		switch {
		case c == '\\':
			escaped, length, err := searchEscape(pattern, pos, false)
			if err != nil {
				return searchPattern{}, err
			}
			shorthandHasRaw := pattern[pos+1] == 'D' || pattern[pos+1] == 'S' || pattern[pos+1] == 'W'
			if shorthandHasRaw {
				writeSearchClass(&expr, escaped, true)
			} else {
				if insensitive {
					escaped = foldSearchEscape(escaped)
				}
				expr.WriteString(escaped)
			}
			i = pos + length
			result.directional = result.directional || strings.HasPrefix(escaped, "(?P<adaWord")
			hasAtom, repeated = true, false
		case c == '[':
			var err error
			i, err = normalizeSearchClass(&expr, pattern, pos, insensitive)
			if err != nil {
				return searchPattern{}, err
			}
			hasAtom, repeated = true, false
		case c == '(':
			prefix, length, opens, err := searchGroup(pattern, pos)
			if err != nil {
				return searchPattern{}, err
			}
			previous := insensitive
			prefix, insensitive = searchFlags(prefix, insensitive)
			expr.WriteString(prefix)
			if opens {
				// The pattern itself uses the first level, before any group.
				if len(groups) == searchDepthLimit-1 {
					return searchPattern{}, patternError(pos+length, "pattern nested too deeply")
				}
				groups = append(groups, group{start: pos, insensitive: previous, branchStart: expr.Len()})
			}
			i = pos + length
			hasAtom, repeated = false, false
		case c == ')':
			if len(groups) == 0 {
				return searchPattern{}, patternError(pos, "unmatched ')'")
			}
			insensitive = groups[len(groups)-1].insensitive
			groups = groups[:len(groups)-1]
			expr.WriteByte(c)
			hasAtom, repeated = true, false
		case c == '|':
			scope := &root
			if len(groups) != 0 {
				scope = &groups[len(groups)-1]
			}
			if !scope.hasBranches {
				branches = append(branches, scope.branchStart)
				scope.hasBranches = true
			}
			expr.WriteByte(c)
			branches = append(branches, expr.Len())
			hasAtom, repeated = false, false
		case c == '*', c == '+', c == '?', c == '{':
			length := 1
			var repeat searchRepeat
			if c == '{' {
				var err error
				repeat, length, err = parseSearchRepeat(pattern, pos)
				if err != nil {
					return searchPattern{}, err
				}
				if length == 0 {
					expr.WriteByte(c)
					hasAtom, repeated = true, false
					continue
				}
			}
			switch {
			case !hasAtom:
				return searchPattern{}, patternError(pos, "repetition operator missing expression")
			case repeated && c == '+':
				return searchPattern{}, patternError(pos, "possessive quantifiers are not supported")
			case repeated:
				return searchPattern{}, patternError(pos, "nested quantifier; wrap the operand in a group")
			case c == '{' && repeat.max >= 0 && repeat.max < repeat.min:
				return searchPattern{}, patternError(pos, "invalid repetition range")
			}
			i = pos + length
			lazy := i < len(pattern) && pattern[i] == '?'
			if lazy {
				i++
			}
			if c == '{' {
				// Use a variable count so syntax.Parse keeps the repeat node
				// and cannot move it out of its branch as a fixed prefix.
				expr.WriteString("{0,1}")
				if lazy {
					expr.WriteByte('?')
				}
				fmt.Fprintf(&expr, "(?P<adaRepeat%d>)", len(result.repeats))
				result.repeats = append(result.repeats, repeat)
			} else {
				expr.WriteString(pattern[pos:i])
			}
			repeated = true
		default:
			ch, size := utf8.DecodeRuneInString(pattern[pos:])
			i = pos + size
			if insensitive && searchOtherCase(ch) != ch {
				expr.WriteString(searchFoldedLiteral(ch))
			} else {
				expr.WriteString(pattern[pos:i])
			}
			hasAtom, repeated = true, false
		}
	}
	if len(groups) > 0 {
		return searchPattern{}, patternError(groups[len(groups)-1].start, "unclosed group")
	}
	result.text = expr.String()
	if len(branches) > 0 {
		// Prevent the syntax parser from merging alternatives before the
		// instruction limit is checked. The markers compile to nothing.
		slices.Sort(branches)
		expr.Reset()
		last := 0
		for _, start := range branches {
			expr.WriteString(result.text[last:start])
			expr.WriteString("(?P<adaBranch>)")
			last = start
		}
		expr.WriteString(result.text[last:])
		result.text = expr.String()
	}
	return result, nil
}

// Parse ranges before handing the class to regexp/syntax so errors point to the original bytes.
func normalizeSearchClass(expr *strings.Builder, pattern string, open int, insensitive bool) (int, error) {
	pos := open + 1
	negated := pos < len(pattern) && pattern[pos] == '^'
	if negated {
		pos++
	}
	var class strings.Builder
	class.WriteString(pattern[open:pos])
	includesRaw := false
	for first := true; pos < len(pattern); first = false {
		if pattern[pos] == ']' && !first {
			if insensitive {
				writeSearchClassFold(&class)
			}
			class.WriteByte(']')
			writeSearchClass(expr, class.String(), negated != includesRaw)
			return pos + 1, nil
		}
		if set, complement := searchPOSIXClass(pattern[pos:]); set != "" {
			if _, err := syntax.Parse("["+set+"]", syntax.Perl); err != nil {
				return 0, patternError(pos, "unknown POSIX class")
			}
			class.WriteString(set)
			includesRaw = includesRaw || complement
			pos += len(set)
			continue
		}
		start := pos
		lo, set, next, err := searchClassMember(pattern, pos)
		if err != nil {
			return 0, err
		}
		pos = next
		if set != "" {
			class.WriteString(set)
			includesRaw = includesRaw || strings.ContainsRune("DSW", rune(pattern[start+1]))
			continue
		}
		fmt.Fprintf(&class, "\\x{%x}", lo)
		if pos+1 >= len(pattern) || pattern[pos] != '-' || pattern[pos+1] == ']' {
			continue
		}
		pos++
		if strings.HasPrefix(pattern[pos:], "[:") {
			return 0, patternError(pos, "invalid range in character class")
		}
		hi, set, next, err := searchClassMember(pattern, pos)
		if err != nil {
			return 0, err
		}
		if set != "" {
			return 0, patternError(pos, "invalid range in character class")
		}
		if hi < lo {
			return 0, patternError(start, "invalid range in character class")
		}
		fmt.Fprintf(&class, "-\\x{%x}", hi)
		pos = next
	}
	return 0, patternError(open, "unclosed character class")
}

func searchPOSIXClass(pattern string) (string, bool) {
	body, ok := strings.CutPrefix(pattern, "[:")
	if !ok {
		return "", false
	}
	name, _, ok := strings.Cut(body, ":]")
	if !ok {
		return "", false
	}
	letters, complement := strings.CutPrefix(name, "^")
	for _, ch := range letters {
		if ch < 'a' || ch > 'z' {
			return "", false
		}
	}
	return pattern[:len(name)+4], complement
}

func searchClassMember(pattern string, pos int) (ch rune, set string, next int, err error) {
	if pattern[pos] != '\\' {
		ch, width := utf8.DecodeRuneInString(pattern[pos:])
		return ch, "", pos + width, nil
	}
	escaped, length, err := searchEscape(pattern, pos, true)
	if err != nil {
		return 0, "", 0, err
	}
	if strings.ContainsRune("dDwWsS", rune(pattern[pos+1])) {
		return 0, escaped, pos + length, nil
	}
	literal, err := syntax.Parse(escaped, syntax.Perl)
	if err != nil {
		return 0, "", 0, patternError(pos, "unrecognized escape")
	}
	return literal.Rune[0], "", pos + length, nil
}

func searchEscape(pattern string, pos int, inClass bool) (string, int, error) {
	if pos+1 == len(pattern) {
		return "", 0, patternError(pos, "trailing backslash")
	}
	c := pattern[pos+1]
	switch c {
	case '0':
		return "", 0, patternError(pos, "octal escapes are not supported; use \\x00")
	case '1', '2', '3', '4', '5', '6', '7', '8', '9', 'k', 'g':
		return "", 0, patternError(pos, "backreferences are not supported")
	case 'p', 'P':
		return "", 0, patternError(pos, "Unicode property classes are not supported")
	case 'b', 'B', 'A', 'z':
		if inClass {
			return "", 0, patternError(pos, "assertions are not allowed in a class")
		}
	case '<', '>':
		if !inClass {
			if c == '<' {
				return "(?P<adaWordStart>)", 2, nil
			}
			return "(?P<adaWordEnd>)", 2, nil
		}
	case 's', 'S':
		class := "[:space:]"
		if c == 'S' {
			class = "[:^space:]"
		}
		if inClass {
			return class, 2, nil
		}
		return "[" + class + "]", 2, nil
	case 'e':
		return "\\x1b", 2, nil
	case 'x', 'u', 'U':
		return searchHexEscape(pattern, pos)
	case 'd', 'D', 'w', 'W', 'n', 't', 'r', 'f', 'v', 'a':
	default:
		if c >= 0x80 || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' {
			return "", 0, patternError(pos, "unrecognized escape")
		}
	}
	return pattern[pos : pos+2], 2, nil
}

func searchHexEscape(pattern string, pos int) (string, int, error) {
	digits := 2
	switch pattern[pos+1] {
	case 'u':
		digits = 4
	case 'U':
		digits = 8
	}
	body := pattern[pos+2:]
	length := digits + 2
	if braces, ok := strings.CutPrefix(body, "{"); ok {
		hex, _, closed := strings.Cut(braces, "}")
		if !closed || len(hex) == 0 || len(hex) > 8 {
			return "", 0, patternError(pos, "invalid hex escape")
		}
		body, length = hex, len(hex)+4
	} else if len(body) >= digits {
		body = body[:digits]
	} else {
		return "", 0, patternError(pos, "invalid hex escape")
	}
	value, err := strconv.ParseUint(body, 16, 32)
	if err != nil {
		return "", 0, patternError(pos, "invalid hex escape")
	}
	if !utf8.ValidRune(rune(value)) {
		return "", 0, patternError(pos, "invalid Unicode code point")
	}
	return "\\x{" + body + "}", length, nil
}

func searchGroup(pattern string, pos int) (string, int, bool, error) {
	suffix, special := strings.CutPrefix(pattern[pos:], "(?")
	if !special {
		return "(", 1, true, nil
	}
	fail := func(offset int, message string) (string, int, bool, error) {
		return "", 0, false, patternError(offset, message)
	}
	switch {
	case strings.HasPrefix(suffix, "="), strings.HasPrefix(suffix, "!"),
		strings.HasPrefix(suffix, "<="), strings.HasPrefix(suffix, "<!"):
		return fail(pos, "look-around is not supported")
	case strings.HasPrefix(suffix, "P="):
		return fail(pos, "backreferences are not supported")
	case strings.HasPrefix(suffix, "P>"):
		return fail(pos, "recursion is not supported")
	case strings.HasPrefix(suffix, ">"):
		return fail(pos, "atomic groups are not supported")
	}
	for _, delimiter := range []struct{ open, close string }{{"P<", ">"}, {"<", ">"}, {"'", "'"}} {
		if rest, ok := strings.CutPrefix(suffix, delimiter.open); ok {
			start := pos + 2 + len(delimiter.open)
			name, _, closed := strings.Cut(rest, delimiter.close)
			if !closed || name == "" || name[0] >= '0' && name[0] <= '9' {
				return fail(start, "invalid group name")
			}
			for _, c := range name {
				if c > 127 || !syntax.IsWordChar(c) {
					return fail(start, "invalid group name")
				}
			}
			// Captures are accepted for matching. Their names are not observed.
			return "(?:", start - pos + len(name) + 1, true, nil
		}
	}
	if strings.HasPrefix(suffix, "P") {
		return fail(pos, "invalid group")
	}
	negate, dangling, anyFlag := false, false, false
	for i, c := range suffix {
		switch c {
		case 'i', 'm', 's':
			dangling, anyFlag = false, true
		case '-':
			if negate {
				return fail(pos+2+i, "repeated '-' in flags")
			}
			negate, dangling = true, true
		case ':', ')':
			if dangling {
				return fail(pos+2+i, "missing flag after '-'")
			}
			if c == ')' && !anyFlag {
				return fail(pos, "empty flag group")
			}
			length := 3 + i
			return pattern[pos : pos+length], length, c == ':', nil
		default:
			return fail(pos+2+i, "unsupported group flag")
		}
	}
	return fail(pos, "unclosed group")
}

type regexThread struct {
	pc    uint32
	start int
}

type regexQueue struct {
	threads []regexThread
	seen    []bool
	visited []uint32
}

func (q *regexQueue) reset() {
	for _, pc := range q.visited {
		q.seen[pc] = false
	}
	q.visited = q.visited[:0]
	q.threads = q.threads[:0]
}

func (m *searchRegex) match(data string) bool {
	if m.plain != nil && utf8.ValidString(data) {
		return m.plain.MatchString(data)
	}
	_, _, found := m.find(data, 0, true)
	return found
}

func (m *searchRegex) eachMatch(data string, visit func(first, last int)) {
	if m.plain != nil && utf8.ValidString(data) {
		for _, loc := range m.plain.FindAllStringIndex(data, -1) {
			visit(loc[0], loc[1])
		}
		return
	}
	for pos := 0; pos <= len(data); {
		first, last, found := m.find(data, pos, false)
		if !found {
			return
		}
		visit(first, last)
		pos = last
		if first == last {
			pos++
		}
	}
}

// Go's FindAll skips empty matches adjacent to a previous match. Ada's
// multiline grep instead restarts at the previous end, advancing one byte
// only for an empty match. The syntax program lets assertions still see the
// whole file at each restart.
func (m *searchRegex) find(data string, pos int, firstMatch bool) (first, last int, found bool) {
	if m.literal {
		start := strings.Index(data[pos:], m.prefix)
		if start < 0 {
			return 0, 0, false
		}
		start += pos
		return start, start + len(m.prefix), true
	}
	cur, next := &m.queue[0], &m.queue[1]
	cur.reset()
	for {
		if !found {
			if len(cur.threads) == 0 && m.prefix != "" {
				skip := strings.Index(data[pos:], m.prefix)
				if skip < 0 {
					return 0, 0, false
				}
				if skip > 0 {
					pos += skip
					cur.reset()
				}
			}
			m.addThread(cur, uint32(m.prog.Start), pos, searchRegexContext(data, pos))
		}
		if pos == len(data) {
			for _, t := range cur.threads {
				if m.prog.Inst[t.pc].Op == syntax.InstMatch {
					return t.start, pos, true
				}
			}
			return
		}
		r, width := utf8.DecodeRuneInString(data[pos:])
		if r == utf8.RuneError && width == 1 {
			r = searchRawByte
		}
		after := pos + width
		cond := searchRegexContext(data, after)
		next.reset()
		for _, t := range cur.threads {
			inst := &m.prog.Inst[t.pc]
			if inst.Op == syntax.InstMatch {
				if firstMatch {
					return t.start, pos, true
				}
				first, last, found = t.start, pos, true
				break
			}
			if inst.MatchRune(r) {
				m.addThread(next, inst.Out, t.start, cond)
			}
		}
		if found && len(next.threads) == 0 {
			return
		}
		cur, next = next, cur
		pos = after
	}
}

// Follow epsilon transitions in left-to-right priority order. Each program
// counter is visited once per input position, even with nested repetition.
func (m *searchRegex) addThread(q *regexQueue, pc uint32, start int, cond uint32) {
	stack := append(m.stack[:0], pc)
pending:
	for len(stack) > 0 {
		pc, stack = stack[len(stack)-1], stack[:len(stack)-1]
		for !q.seen[pc] {
			q.seen[pc] = true
			q.visited = append(q.visited, pc)
			inst := &m.prog.Inst[pc]
			switch inst.Op {
			case syntax.InstAlt, syntax.InstAltMatch:
				stack = append(stack, inst.Arg)
			case syntax.InstEmptyWidth:
				if cond&inst.Arg != inst.Arg {
					continue pending
				}
			case syntax.InstNop, syntax.InstCapture:
			case syntax.InstFail:
				continue pending
			default:
				q.threads = append(q.threads, regexThread{pc, start})
				continue pending
			}
			pc = inst.Out
		}
	}
	m.stack = stack
}

func searchRegexContext(data string, pos int) uint32 {
	before, after := rune(-1), rune(-1)
	if pos > 0 {
		before = rune(data[pos-1])
	}
	if pos < len(data) {
		after = rune(data[pos])
	}
	cond := uint32(syntax.EmptyOpContext(before, after))
	if syntax.IsWordChar(before) {
		if !syntax.IsWordChar(after) {
			cond |= wordEnd
		}
	} else if syntax.IsWordChar(after) {
		cond |= wordStart
	}
	return cond
}
