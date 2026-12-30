package cli

import (
	"bufio"
	"io"
	"slices"
	"unicode/utf8"

	"github.com/chzyer/readline"
	"github.com/clipperhouse/uax29/v2/graphemes"
)

// Text and the input limit are in runes. Editing and display share an index
// of grapheme boundaries, including both ends of the line.
type lineBuffer struct {
	text, cut []rune
	pos       int
	bounds    []int
}

func editBuffer() *lineBuffer { return &lineBuffer{bounds: []int{0}} }

func (b *lineBuffer) Reset() string {
	line := string(b.text)
	b.text, b.pos, b.bounds = b.text[:0], 0, b.bounds[:1]
	return line
}

// Index only the changed suffix, once per redraw or edit, not per pasted rune.
func (b *lineBuffer) cursor() int {
	start := b.bounds[len(b.bounds)-1]
	if start < len(b.text) {
		it := graphemes.FromString(string(b.text[start:]))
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

func (b *lineBuffer) replace(start, end int, value ...rune) {
	// The grapheme before the edit may absorb the inserted text.
	if start <= b.bounds[len(b.bounds)-1] {
		i, _ := slices.BinarySearch(b.bounds, start)
		b.bounds = b.bounds[:max(1, i)]
	}
	b.text = slices.Replace(b.text, start, end, value...)
	b.pos = start + len(value)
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
	text := []rune(s)
	n := min(len(text), bufio.MaxScanTokenSize-len(b.text))
	b.replace(b.pos, b.pos, text[:n]...)
	return n == len(text)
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
		if len(b.text)+len(b.cut) > bufio.MaxScanTokenSize {
			return false
		}
		b.replace(b.pos, b.pos, b.cut...)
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
