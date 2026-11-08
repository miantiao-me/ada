package plane

import (
	"encoding/json"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/MoeForge/moejs/bytecode"
	"github.com/MoeForge/moejs/syntax"
	"github.com/evanw/esbuild/pkg/api"
)

// resourceSource carries byte positions back to the guest's source through
// the compiler's formatting passes and the replacements made in Ada.
type resourceSource struct {
	text   string
	origin func(int) (int, bool)
}

func (s resourceSource) position(offset int) (int, bool) {
	if offset < 0 || offset > len(s.text) {
		return 0, false
	}
	if s.origin == nil {
		return offset, true
	}
	return s.origin(offset)
}

func (s resourceSource) slice(start, end int) resourceSource {
	return resourceSource{s.text[start:end], func(offset int) (int, bool) {
		return s.position(start + offset)
	}}
}

func (s resourceSource) insertion(text string, anchor int) resourceSource {
	return resourceSource{text, func(int) (int, bool) { return s.position(anchor) }}
}

func joinResourceSource(parts ...resourceSource) resourceSource {
	var output strings.Builder
	var offsets []int
	var mapped []resourceSource
	for _, part := range parts {
		if part.text == "" {
			continue
		}
		offsets = append(offsets, output.Len())
		mapped = append(mapped, part)
		output.WriteString(part.text)
	}
	return resourceSource{output.String(), func(offset int) (int, bool) {
		i := sort.Search(len(offsets), func(i int) bool { return offsets[i] > offset }) - 1
		if i < 0 {
			return 0, false
		}
		return mapped[i].position(offset - offsets[i])
	}}
}

type sourceEdit struct {
	start, end int
	value      resourceSource
}

func replaceSource(start, end int, text string) sourceEdit {
	return sourceEdit{start, end, resourceSource{text: text}}
}

func applyResourceEdits(source resourceSource, edits []sourceEdit) (resourceSource, bool) {
	sort.SliceStable(edits, func(i, j int) bool { return edits[i].start < edits[j].start })
	parts := make([]resourceSource, 0, len(edits)*2+1)
	last := 0
	for _, edit := range edits {
		if edit.start < last {
			return resourceSource{}, false
		}
		inserted := edit.value
		if inserted.origin == nil {
			inserted = source.insertion(inserted.text, edit.start)
		}
		parts = append(parts, source.slice(last, edit.start), inserted)
		last = edit.end
	}
	parts = append(parts, source.slice(last, len(source.text)))
	return joinResourceSource(parts...), true
}

type resourceLine struct {
	start, end int
	runes      []int
	utf16      []int
}

type resourceCoordinates []resourceLine

func indexResourceSource(source string) resourceCoordinates {
	start, wide := 0, false
	var lines resourceCoordinates
	appendLine := func(end int) {
		line := resourceLine{start: start, end: end}
		if wide {
			for offset, r := range source[start:end] {
				line.runes = append(line.runes, start+offset)
				line.utf16 = append(line.utf16, start+offset)
				if r > 0xffff {
					line.utf16 = append(line.utf16, start+offset)
				}
			}
			line.runes = append(line.runes, end)
			line.utf16 = append(line.utf16, end)
		}
		lines = append(lines, line)
	}
	for offset, r := range source {
		switch r {
		case '\r':
			if offset+1 < len(source) && source[offset+1] == '\n' {
				continue
			}
			appendLine(offset)
			start, wide = offset+1, false
		case '\n', '\u2028', '\u2029':
			appendLine(offset)
			width := 1
			if r >= '\u2028' {
				width = 3
			}
			start, wide = offset+width, false
		default:
			wide = wide || r >= 0x80
		}
	}
	appendLine(len(source))
	return lines
}

func (p resourceCoordinates) offset(line, column int, utf16 bool) (int, bool) {
	if line < 0 || line >= len(p) || column < 0 {
		return 0, false
	}
	row := p[line]
	if row.runes == nil {
		return row.start + column, column <= row.end-row.start
	}
	offsets := row.runes
	if utf16 {
		offsets = row.utf16
	}
	if column >= len(offsets) {
		return 0, false
	}
	return offsets[column], true
}

func (p resourceCoordinates) lineColumn(offset int) (int, int) {
	line := sort.Search(len(p), func(i int) bool { return p[i].start > offset }) - 1
	row := p[line]
	column := offset - row.start
	if row.runes != nil {
		column = sort.Search(len(row.runes), func(i int) bool { return row.runes[i] >= offset })
	}
	return line + 1, column + 1
}

// Esbuild emits ECMA-426 delta-encoded mappings in UTF-16 columns.
func mapTransformedResource(input resourceSource, result api.TransformResult) resourceSource {
	output := string(result.Code)
	var data struct{ Mappings string }
	if json.Unmarshal(result.Map, &data) != nil {
		return input.insertion(output, 0)
	}
	type segment struct{ output, input int }
	generated, original := indexResourceSource(output), indexResourceSource(input.text)
	var anchors []segment
	var file, line, column int
	for generatedLine, row := range strings.Split(data.Mappings, ";") {
		generatedColumn := 0
		for encoded := range strings.SplitSeq(row, ",") {
			if encoded == "" {
				continue
			}
			fields, count := decodeMapSegment(encoded)
			if count == 0 {
				return input.insertion(output, 0)
			}
			generatedColumn += fields[0]
			if count < 4 {
				continue
			}
			file += fields[1]
			line += fields[2]
			column += fields[3]
			if file != 0 {
				continue
			}
			from, inRange := generated.offset(generatedLine, generatedColumn, true)
			to, mapped := original.offset(line, column, true)
			if inRange && mapped {
				anchors = append(anchors, segment{from, to})
			}
		}
	}
	return resourceSource{output, func(offset int) (int, bool) {
		i := sort.Search(len(anchors), func(i int) bool { return anchors[i].output > offset }) - 1
		if i < 0 {
			return 0, false
		}
		anchor := anchors[i]
		delta := offset - anchor.output
		// Positions inside an unchanged token share its original displacement.
		// Generated syntax has only the original token's position.
		if delta > 0 && anchor.input+delta < len(input.text) && offset < len(output) &&
			output[anchor.output:offset+1] == input.text[anchor.input:anchor.input+delta+1] {
			return input.position(anchor.input + delta)
		}
		return input.position(anchor.input)
	}}
}

func decodeMapSegment(encoded string) ([5]int, int) {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	var fields [5]int
	var value, shift, count int
	for i := range len(encoded) {
		digit := strings.IndexByte(alphabet, encoded[i])
		if digit < 0 || count >= len(fields) || shift > 30 {
			return fields, 0
		}
		value |= (digit & 31) << shift
		shift += 5
		if digit&32 == 0 {
			fields[count] = value >> 1
			if value&1 != 0 {
				fields[count] = -fields[count]
			}
			count++
			value, shift = 0, 0
		}
	}
	if shift != 0 {
		return fields, 0
	}
	return fields, count
}

func restoreResourceSource(code *bytecode.Function, generated resourceSource, original string) *bytecode.Function {
	input := indexResourceSource(generated.text)
	output := indexResourceSource(original)
	var restore func(*bytecode.Function) *bytecode.Function
	restore = func(template *bytecode.Function) *bytecode.Function {
		mapped := *template
		if source := template.Source; source != nil && source.Src == generated.text {
			lines := make([]bytecode.LineEntry, len(template.LineTable))
			for i, line := range template.LineTable {
				if offset, ok := input.offset(int(line.Line)-1, int(line.Col)-1, false); ok {
					if origin, ok := generated.position(offset); ok {
						row, col := output.lineColumn(origin)
						line.Line, line.Col = int32(row), int32(col)
					}
				}
				lines[i] = line
			}
			mapped.LineTable = lines

			start, startOK := generated.position(source.Start)
			last, endOK := generated.position(source.End - 1)
			if source.Start == 0 && source.End == len(generated.text) {
				start, last, startOK, endOK = 0, len(original)-1, true, true
			}
			if startOK && endOK && start <= last && last < len(original) {
				end := originalFunctionEnd(source.End, last, generated, original)
				if template.Kind == bytecode.KindArrow {
					end = restoreArrowParentheses(original, start, end)
				}
				info := *source
				info.Src, info.Start, info.End = original, start, end
				if offset, ok := restoreDefinitionOffset(template, generated, original, start, end); ok {
					row := sort.Search(len(output), func(i int) bool { return output[i].start > offset }) - 1
					info.DefinitionOffset = offset
					info.DefinitionLine = row + 1
					info.DefinitionColumn = max(1, offset-output[row].start+min(row, 1))
				}
				mapped.Source = &info
			}
		}
		if len(template.Children) != 0 {
			mapped.Children = make([]*bytecode.Function, len(template.Children))
			for i, child := range template.Children {
				mapped.Children[i] = restore(child)
			}
		}
		return &mapped
	}
	return restore(code)
}

func restoreDefinitionOffset(code *bytecode.Function, generated resourceSource, original string, start, end int) (int, bool) {
	source := code.Source
	if source.DefinitionLine == 0 {
		return 0, false
	}
	if source.DefinitionOffset == source.Start {
		return start, true
	}
	if code.Kind.IsClassCtor() && source.DefinitionOffset == source.End-1 {
		return end - 1, true
	}
	offset, ok := generated.position(source.DefinitionOffset)
	if !ok {
		return 0, false
	}
	if source.ClassMethodStart != 0 {
		// Source maps can point at the method key when the printer moves
		// the opening parenthesis. Read the original header to find it.
		if key, mapped := generated.position(source.ClassMethodStart); mapped && key < end {
			if relative, found := syntax.ClassMethodParameterOffset(original[key:end]); found {
				offset = key + relative
			}
		}
	}
	return offset, true
}

var resourceNumber = regexp.MustCompile(`(?i)^(?:0x[0-9a-f_]+n?|0b[01_]+n?|0o[0-7_]+n?|(?:[0-9][0-9_]*(?:\.[0-9_]*)?|\.[0-9][0-9_]*)(?:e[+-]?[0-9][0-9_]*)?n?)`)

func originalFunctionEnd(end, last int, generated resourceSource, original string) int {
	if after, ok := generated.position(end); ok && after == last+1 {
		return after
	}
	previous, ok := generated.position(end - 2)
	if ok && previous == last || generated.text[end-1] != original[last] {
		// A changed literal can have a single mapping for the whole token.
		// Preserve its spelling, including the closing quote or digits.
		tail := original[last:]
		switch quote := tail[0]; quote {
		case '\'', '"', '`':
			for i := 1; i < len(tail); i++ {
				if tail[i] == quote {
					return last + i + 1
				}
				if tail[i] == '\\' {
					i++
				}
			}
		case '.', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
			if literal := resourceNumber.FindString(tail); literal != "" {
				return last + len(literal)
			}
		default:
			if width := escapedIdentifierLength(tail); width > 0 {
				return last + width
			}
		}
	}
	_, size := utf8.DecodeRuneInString(original[last:])
	return last + size
}

func escapedIdentifierLength(source string) int {
	var offset int
	for offset < len(source) {
		rest := source[offset:]
		if strings.HasPrefix(rest, `\u{`) {
			if close := strings.IndexByte(rest, '}'); close >= 0 {
				offset += close + 1
				continue
			}
		}
		if strings.HasPrefix(rest, `\u`) && len(rest) >= 6 {
			offset += 6
			continue
		}
		r, size := utf8.DecodeRuneInString(rest)
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r) &&
			r != '$' && r != '_' && r != '\u200c' && r != '\u200d' {
			break
		}
		offset += size
	}
	return offset
}

func restoreArrowParentheses(source string, start, end int) int {
	remainder := skipResourceTrivia(source[end:])
	if !strings.HasPrefix(remainder, ")") {
		return end
	}
	for position := end; ; remainder = skipResourceTrivia(source[position:]) {
		// A complete arrow excludes any parentheses around the function
		// itself. Only extend an incomplete body that the printer unwrapped.
		if _, err := syntax.ParseScript("", "("+source[start:position]+");", syntax.Options{}); err == nil {
			return position
		}
		if !strings.HasPrefix(remainder, ")") {
			return end
		}
		position = len(source) - len(remainder) + 1
	}
}

func skipResourceTrivia(source string) string {
	for {
		source = strings.TrimLeftFunc(source, unicode.IsSpace)
		switch {
		case strings.HasPrefix(source, "/*"):
			if end := strings.Index(source[2:], "*/"); end >= 0 {
				source = source[end+4:]
				continue
			}
		case strings.HasPrefix(source, "//"):
			if end := strings.IndexAny(source, "\r\n\u2028\u2029"); end >= 0 {
				source = source[end:]
				continue
			}
		}
		return source
	}
}
