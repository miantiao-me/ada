package ada

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
)

const (
	diffContext  = 3
	maxDiffLines = 400
	maxDiffWork  = 40_000_000
)

func approvalDiff(name string, before, after []byte, exists bool) string {
	if bytes.Equal(before, after) {
		return ""
	}
	script := prepareDiff(diffLines(before), diffLines(after))
	var out diffOutput
	if exists {
		out.writeLine("--- a/" + name)
	} else {
		out.writeLine("--- /dev/null")
	}
	out.writeLine("+++ b/" + name)
	script.writeHunks(&out)
	if out.lines > maxDiffLines {
		fmt.Fprintf(&out.text, "… %d more lines\n", out.lines-maxDiffLines)
	}
	preview := []byte(Redact(out.text.String()))
	for i, ch := range preview {
		if ch < ' ' && ch != '\n' && ch != '\t' || ch == 0x7f {
			preview[i] = '?'
		}
	}
	return string(preview)
}

type diffScript struct {
	old, new          []string
	deleted, inserted []bool
}

func prepareDiff(old, new []string) diffScript {
	s := diffScript{old: old, new: new, deleted: make([]bool, len(old)), inserted: make([]bool, len(new))}
	prefix, suffix := equalDiffEnds(old, new)
	oldMid, newMid := old[prefix:len(old)-suffix], new[prefix:len(new)-suffix]
	deleted, inserted := s.deleted[prefix:len(old)-suffix], s.inserted[prefix:len(new)-suffix]
	if len(oldMid) == 0 || len(newMid) == 0 {
		markDiffChanges(deleted, inserted)
		return s
	}
	m := myersDiff{remaining: maxDiffWork}
	// Intern only the changed region so repeated comparisons use line IDs.
	ids := make(map[string]int)
	encode := func(lines []string) []int {
		result := make([]int, len(lines))
		for i, line := range lines {
			id, found := ids[line]
			if !found {
				id = len(ids)
				ids[line] = id
			}
			result[i] = id
		}
		return result
	}
	size := len(oldMid) + len(newMid) + 3
	m.forward, m.backward = make([]int, size), make([]int, size)
	m.compare(encode(oldMid), encode(newMid), deleted, inserted)
	return s
}

func equalDiffEnds[T comparable](old, new []T) (prefix, suffix int) {
	limit := min(len(old), len(new))
	for prefix < limit && old[prefix] == new[prefix] {
		prefix++
	}
	for prefix+suffix < limit && old[len(old)-1-suffix] == new[len(new)-1-suffix] {
		suffix++
	}
	return prefix, suffix
}

func markDiffChanges(deleted, inserted []bool) {
	for i := range deleted {
		deleted[i] = true
	}
	for i := range inserted {
		inserted[i] = true
	}
}

// Bisection finds a shortest edit script while two diagonal arrays are reused
// by every subproblem. The shared work budget caps unrelated replacements.
type myersDiff struct {
	forward, backward []int
	remaining         int
}

func (m *myersDiff) compare(old, new []int, deleted, inserted []bool) {
	prefix, suffix := equalDiffEnds(old, new)
	old, new = old[prefix:len(old)-suffix], new[prefix:len(new)-suffix]
	deleted, inserted = deleted[prefix:len(deleted)-suffix], inserted[prefix:len(inserted)-suffix]
	if len(old) == 0 || len(new) == 0 {
		markDiffChanges(deleted, inserted)
		return
	}
	x, y, found := m.bisect(old, new)
	if !found || x == 0 && y == 0 || x == len(old) && y == len(new) {
		markDiffChanges(deleted, inserted)
		return
	}
	m.compare(old[:x], new[:y], deleted[:x], inserted[:y])
	m.compare(old[x:], new[y:], deleted[x:], inserted[y:])
}

func (m *myersDiff) spend(work int) bool {
	if work > m.remaining {
		m.remaining = 0
		return false
	}
	m.remaining -= work
	return true
}

func (m *myersDiff) bisect(old, new []int) (int, int, bool) {
	if m.remaining < 2 {
		return 0, 0, false
	}
	n, p := len(old), len(new)
	offset := (n + p + 1) / 2
	width := 2 * offset
	forward, backward := m.forward[:width+2], m.backward[:width+2]
	for i := range forward {
		forward[i], backward[i] = -1, -1
	}
	forward[offset+1], backward[offset+1] = 0, 0
	delta := n - p
	odd := delta%2 != 0
	var forwardStart, forwardEnd, backwardStart, backwardEnd int
	for d := 0; d < offset && m.spend(2*d+2); d++ {
		for k := -d + forwardStart; k <= d-forwardEnd; k += 2 {
			i := offset + k
			x := diffDiagonal(forward, i, k, d)
			y := x - k
			start := x
			for x < n && y < p && old[x] == new[y] {
				x++
				y++
			}
			if !m.spend(x - start) {
				return 0, 0, false
			}
			forward[i] = x
			other := offset + delta - k
			switch {
			case x > n:
				forwardEnd += 2
			case y > p:
				forwardStart += 2
			case odd && other >= 0 && other < width && backward[other] >= 0 && x >= n-backward[other]:
				return x, y, true
			}
		}
		for k := -d + backwardStart; k <= d-backwardEnd; k += 2 {
			i := offset + k
			x := diffDiagonal(backward, i, k, d)
			y := x - k
			start := x
			for x < n && y < p && old[n-x-1] == new[p-y-1] {
				x++
				y++
			}
			if !m.spend(x - start) {
				return 0, 0, false
			}
			backward[i] = x
			other := offset + delta - k
			switch {
			case x > n:
				backwardEnd += 2
			case y > p:
				backwardStart += 2
			case !odd && other >= 0 && other < width && forward[other] >= n-x:
				return forward[other], offset + forward[other] - other, true
			}
		}
	}
	return 0, 0, false
}

func diffDiagonal(v []int, i, k, d int) int {
	if k == -d || k != d && v[i-1] < v[i+1] {
		return v[i+1]
	}
	return v[i-1] + 1
}

type diffPosition struct{ old, new int }

func (p diffPosition) context(lines int) diffPosition {
	return diffPosition{p.old + lines, p.new + lines}
}

func (s diffScript) nextChange(p diffPosition) diffPosition {
	for p.old < len(s.old) && p.new < len(s.new) && !s.deleted[p.old] && !s.inserted[p.new] {
		p = p.context(1)
	}
	return p
}

func (s diffScript) changeEnd(p diffPosition) diffPosition {
	for p.old < len(s.old) && s.deleted[p.old] {
		p.old++
	}
	for p.new < len(s.new) && s.inserted[p.new] {
		p.new++
	}
	return p
}

func (s diffScript) done(p diffPosition) bool {
	return p.old == len(s.old) && p.new == len(s.new)
}

func (s diffScript) writeHunks(out *diffOutput) {
	for first := s.nextChange(diffPosition{}); !s.done(first); {
		end := s.changeEnd(first)
		next := s.nextChange(end)
		for !s.done(next) && next.old-end.old <= 2*diffContext {
			end = s.changeEnd(next)
			next = s.nextChange(end)
		}
		start := first.context(-min(diffContext, first.old, first.new))
		end = end.context(min(diffContext, next.old-end.old))
		out.writeLine(fmt.Sprintf("@@ -%s +%s @@", diffRange(start.old, end.old), diffRange(start.new, end.new)))
		for p := start; p != end; {
			switch {
			case p.old < end.old && s.deleted[p.old]:
				out.writeContent('-', s.old[p.old])
				p.old++
			case p.new < end.new && s.inserted[p.new]:
				out.writeContent('+', s.new[p.new])
				p.new++
			default:
				out.writeContent(' ', s.old[p.old])
				p = p.context(1)
			}
		}
		first = next
	}
}

func diffLines(text []byte) []string {
	lines := strings.SplitAfter(string(text), "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

func diffRange(start, end int) string {
	switch size := end - start; size {
	case 0:
		return strconv.Itoa(start) + ",0"
	case 1:
		return strconv.Itoa(start + 1)
	default:
		return fmt.Sprintf("%d,%d", start+1, size)
	}
}

type diffOutput struct {
	text  strings.Builder
	lines int
}

func (out *diffOutput) writeLine(line string) {
	out.lines++
	if out.lines <= maxDiffLines {
		out.text.WriteString(line)
		out.text.WriteByte('\n')
	}
}

func (out *diffOutput) writeContent(prefix byte, line string) {
	out.lines++
	terminated := strings.HasSuffix(line, "\n")
	if out.lines <= maxDiffLines {
		out.text.WriteByte(prefix)
		out.text.WriteString(line)
		if !terminated {
			out.text.WriteByte('\n')
		}
	}
	if !terminated {
		out.writeLine("\\ No newline at end of file")
	}
}
