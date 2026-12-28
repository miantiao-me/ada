package ada

import (
	"regexp/syntax"
	"strconv"
	"strings"
)

const searchProgramLimit = 100_000

type searchRepeat struct {
	min int
	max int
}

func parseSearchRepeat(pattern string, start int) (searchRepeat, int, error) {
	low, next, err := searchRepeatNumber(pattern, start+1)
	if err != nil || next == start+1 {
		return searchRepeat{}, 0, err
	}
	high := low
	if next < len(pattern) && pattern[next] == ',' {
		high, next, err = searchRepeatNumber(pattern, next+1)
		if err != nil {
			return searchRepeat{}, 0, err
		}
	}
	if next == len(pattern) || pattern[next] != '}' {
		return searchRepeat{}, 0, nil
	}
	return searchRepeat{low, high}, next + 1 - start, nil
}

func searchRepeatNumber(pattern string, pos int) (int, int, error) {
	start, count := pos, 0
	for pos < len(pattern) && pattern[pos] >= '0' && pattern[pos] <= '9' {
		count = count*10 + int(pattern[pos]-'0')
		if count > searchProgramLimit {
			return 0, pos, patternError(start, "repetition count too large")
		}
		pos++
	}
	if pos == start {
		count = -1
	}
	return count, pos, nil
}

// Recover counts before Simplify expands them. Bound nested repeats by
// expanded instruction count, while leaving repetitions of empty groups empty.
func sizeSearchPattern(tree *syntax.Regexp, repeats []searchRepeat) int64 {
	if tree.Op == syntax.OpConcat && len(repeats) > 0 {
		parts := tree.Sub[:0]
		for _, part := range tree.Sub {
			if name, marker := strings.CutPrefix(part.Name, "adaRepeat"); part.Op == syntax.OpCapture && marker {
				index, _ := strconv.Atoi(name)
				prev := parts[len(parts)-1]
				prev.Min, prev.Max = repeats[index].min, repeats[index].max
			} else {
				parts = append(parts, part)
			}
		}
		tree.Sub = parts
	}
	switch tree.Op {
	case syntax.OpCapture:
		if tree.Name == "adaBranch" {
			*tree = syntax.Regexp{Op: syntax.OpEmptyMatch}
			return 0
		}
		return 1
	case syntax.OpEmptyMatch:
		return 0
	case syntax.OpLiteral:
		return int64(len(tree.Rune))
	case syntax.OpAlternate, syntax.OpConcat:
		var size int64
		if tree.Op == syntax.OpAlternate {
			size = int64(len(tree.Sub)-1) * 2
		}
		for _, part := range tree.Sub {
			size += sizeSearchPattern(part, repeats)
			if size >= searchProgramLimit {
				return searchProgramLimit
			}
		}
		return size
	case syntax.OpRepeat:
		if tree.Max == 0 {
			*tree = syntax.Regexp{Op: syntax.OpEmptyMatch}
			return 0
		}
		sub := sizeSearchPattern(tree.Sub[0], repeats)
		if sub == 0 {
			*tree = syntax.Regexp{Op: syntax.OpEmptyMatch}
			return 0
		}
		if tree.Max < 0 {
			copies, branches := max(tree.Min, 1), 1
			if tree.Min == 0 {
				branches = 2
			}
			return min(sub*int64(copies)+int64(branches), searchProgramLimit)
		}
		return min(sub*int64(tree.Max)+int64(tree.Max-tree.Min), searchProgramLimit)
	case syntax.OpPlus, syntax.OpQuest, syntax.OpStar:
		size := sizeSearchPattern(tree.Sub[0], repeats)
		if tree.Op == syntax.OpStar {
			return min(size+2, searchProgramLimit)
		}
		return min(size+1, searchProgramLimit)
	default:
		return 1
	}
}
