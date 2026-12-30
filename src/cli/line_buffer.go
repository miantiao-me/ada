package cli

import (
	"bufio"
	"io"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/chzyer/readline"
	"github.com/clipperhouse/uax29/v2/graphemes"
)

const maxDraftBytes = 1 << 20

// Text positions count runes. Editing and display share an index of grapheme
// boundaries. The byte budget includes one byte per image placeholder.
type lineBuffer struct {
	text, cut []rune
	pos       int
	bounds    []int
	breaks    int
	size      int
	limit     int
	images    []string
}

func editBuffer() *lineBuffer { return &lineBuffer{bounds: []int{0}, limit: bufio.MaxScanTokenSize} }
func newDraft() *lineBuffer   { return &lineBuffer{bounds: []int{0}, limit: maxDraftBytes} }

// WriteImage inserts a reference to a local image. Negative runes cannot be
// typed or pasted, and move with the text through cuts and transpositions.
func (b *lineBuffer) WriteImage(path string) bool {
	if !b.replace(b.pos, b.pos, -rune(len(b.images)+1)) {
		return false
	}
	b.images = append(b.images, path)
	return true
}

// NUL separates text around images in a submitted line. It is a grapheme
// boundary, so a combining mark never becomes part of an attachment.
func draftText(chars []rune) string {
	var text strings.Builder
	text.Grow(len(chars))
	for _, r := range chars {
		text.WriteRune(max(0, r))
	}
	return text.String()
}

type inputLine struct {
	text   string
	images []string
}

func (line inputLine) display() string {
	if len(line.images) == 0 {
		return line.text
	}
	if label := hiddenLogin(line.text); label != "" {
		return label
	}
	return strings.ReplaceAll(line.text, "\x00", "[Image]")
}

// A pasted source comment is ordinary text, even at the start of a message.
func commandPrefix(text string) bool {
	return strings.HasPrefix(text, "/") && !strings.HasPrefix(text, "//") && !strings.HasPrefix(text, "/*")
}

// Preserve indentation and blank lines in multiline text. Commands and
// single-line submissions still use the terminal's whitespace conventions.
func (line inputLine) prompt() string {
	if len(line.images) != 0 {
		// Check local commands against the exact text sent with the attachments.
		return strings.Trim(strings.ReplaceAll(line.text, "\x00", " "), terminalWhitespace)
	}
	text := line.text
	trimmed := strings.Trim(text, terminalWhitespace)
	if trimmed != "" && !commandPrefix(trimmed) && strings.Contains(text, "\n") {
		return text
	}
	return trimmed
}

func (b *lineBuffer) take() inputLine {
	line := inputLine{text: draftText(b.text)}
	if len(b.images) != 0 {
		for _, r := range b.text {
			if r < 0 {
				line.images = append(line.images, b.images[-r-1])
			}
		}
		if slices.ContainsFunc(b.cut, func(r rune) bool { return r < 0 }) {
			b.cut = nil
		}
		b.images = nil
	}
	b.text, b.pos, b.bounds = b.text[:0], 0, b.bounds[:1]
	b.breaks, b.size = 0, 0
	return line
}

func (b *lineBuffer) Reset() string { return b.take().display() }

func (b *lineBuffer) restore(line inputLine) {
	chars := []rune(line.text)
	for i, ch := range chars {
		if ch == 0 && len(line.images) > 0 {
			b.images = append(b.images, line.images[0])
			line.images = line.images[1:]
			chars[i] = -rune(len(b.images))
		}
	}
	b.replace(0, len(b.text), chars...)
}

// Index only the changed suffix, once per redraw or edit, not per pasted rune.
func (b *lineBuffer) cursor() int {
	start := b.bounds[len(b.bounds)-1]
	if start < len(b.text) {
		it := graphemes.FromString(draftText(b.text[start:]))
		for it.Next() {
			start += utf8.RuneCountInString(it.Value())
			b.bounds = append(b.bounds, start)
		}
	}
	// A partial insertion may join the graphemes on either side. Display the
	// cursor after the cluster, but keep inserting at the original position.
	i, _ := slices.BinarySearch(b.bounds, b.pos)
	return i
}

func textStats(text []rune) (size, breaks int) {
	for _, r := range text {
		size += max(1, utf8.RuneLen(r))
		if r == '\n' {
			breaks++
		}
	}
	return size, breaks
}

func (b *lineBuffer) replace(start, end int, value ...rune) bool {
	removed, oldBreaks := textStats(b.text[start:end])
	added, newBreaks := textStats(value)
	if b.size-removed+added > b.limit {
		return false
	}
	b.size += added - removed
	b.breaks += newBreaks - oldBreaks
	// The grapheme before the edit may absorb the inserted text.
	if start <= b.bounds[len(b.bounds)-1] {
		i, _ := slices.BinarySearch(b.bounds, start)
		b.bounds = b.bounds[:max(1, i)]
	}
	b.text = slices.Replace(b.text, start, end, value...)
	b.pos = start + len(value)
	return true
}

// Give readline one representative rune per grapheme for its word shortcuts.
func (b *lineBuffer) words(i int) *readline.RuneBuffer {
	chars := make([]rune, len(b.bounds)-1)
	for j := range chars {
		chars[j] = b.text[b.bounds[j]]
	}
	words := readline.NewRuneBuffer(io.Discard, "", &readline.Config{FuncIsTerminal: func() bool { return false }}, 0)
	words.SetWithIdx(i, chars)
	return words
}

func (b *lineBuffer) WriteString(s string) bool {
	return len(s) <= b.limit-b.size && b.replace(b.pos, b.pos, []rune(s)...)
}

func editKey(b *lineBuffer, key rune) bool {
	i := b.cursor()
	b.pos = b.bounds[i]
	last := len(b.bounds) - 1
	prev, next := b.bounds[max(0, i-1)], b.bounds[min(last, i+1)]
	lo, hi := b.pos, b.pos
	switch key {
	case readline.CharBackward:
		b.pos = prev
	case readline.CharForward:
		b.pos = next
	case keyUp, keyDown:
		if b.breaks == 0 {
			return false
		}
		// Move by logical line, counting whole graphemes rather than bytes.
		start := i
		for start > 0 && b.text[b.bounds[start-1]] != '\n' {
			start--
		}
		column := i - start
		if key == keyUp {
			if start == 0 {
				return true
			}
			start--
			for start > 0 && b.text[b.bounds[start-1]] != '\n' {
				start--
			}
		} else {
			start = i
			for start < last && b.text[b.bounds[start]] != '\n' {
				start++
			}
			if start == last {
				return true
			}
			start++
		}
		for column > 0 && start < last && b.text[b.bounds[start]] != '\n' {
			start++
			column--
		}
		b.pos = b.bounds[start]
	case readline.CharLineStart:
		b.pos = 0
	case readline.CharLineEnd:
		b.pos = len(b.text)
	case readline.CharBackspace, readline.CharCtrlH:
		b.replace(prev, b.pos)
	case readline.CharDelete, forwardDelete:
		hi = next
	case readline.CharCtrlU:
		lo = 0
	case readline.CharKill:
		hi = len(b.text)
	case readline.CharCtrlW, readline.MetaBackspace, readline.MetaBackward:
		words := b.words(i)
		words.MoveToPrevWord()
		if key == readline.MetaBackward {
			b.pos = b.bounds[words.Pos()]
			return true
		}
		lo = b.bounds[words.Pos()]
	case readline.MetaForward:
		words := b.words(i)
		words.MoveToNextWord()
		b.pos = b.bounds[words.Pos()]
	case readline.MetaDelete:
		words := b.words(i)
		words.DeleteWord()
		hi = b.bounds[i+last-words.Len()]
	case readline.CharCtrlY:
		return b.replace(b.pos, b.pos, b.cut...)
	case readline.CharTranspose:
		if last > 1 {
			mid := min(max(1, i), last-1)
			a, m, z := b.bounds[mid-1], b.bounds[mid], b.bounds[mid+1]
			b.replace(a, z, slices.Concat(b.text[m:z], b.text[a:m])...)
		}
	default:
		return false
	}
	if lo < hi {
		b.cut = slices.Clone(b.text[lo:hi])
		b.replace(lo, hi)
	} else if key == readline.CharKill {
		b.cut = nil // readline clears the last cut on Ctrl+K at end of line.
	}
	return true
}
