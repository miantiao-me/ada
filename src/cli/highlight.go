package cli

import (
	"context"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/alecthomas/chroma/v3"
	"github.com/alecthomas/chroma/v3/formatters"
	"github.com/alecthomas/chroma/v3/lexers"
	"github.com/alecthomas/chroma/v3/styles"
	"github.com/charmbracelet/x/ansi"
	"github.com/clipperhouse/uax29/v2/graphemes"
	"github.com/sergi/go-diff/diffmatchpatch"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"

	ada "github.com/miantiao-me/ada/src"
)

const (
	maxReplyBytes = 128 << 10
	maxCodeBytes  = 32 << 10
	maxCodeBlocks = 32
	maxDiffBytes  = 64 << 10
	maxDiffLine   = 1024
)

// Fences need only block parsing. In particular, avoid expanding ragged
// GFM tables into padded cells just to find nearby code.
var replyMarkdown = parser.NewParser(parser.WithBlockParsers(parser.DefaultBlockParsers()...))

// A single lexer match can outlive the view's deadline. Bound outstanding
// work even if the user reopens the same reply before that match finishes.
var replyWorker = make(chan struct{}, 1)

func highlightReply(text string) string {
	reply := plain(ansi.Strip(text))
	if len(text) > maxReplyBytes || len(reply) > maxReplyBytes || !utf8.ValidString(text) ||
		!strings.Contains(reply, "```") && !strings.Contains(reply, "~~~") {
		return reply
	}
	select {
	case replyWorker <- struct{}{}:
	default:
		return reply
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	done := make(chan string, 1)
	go func() {
		var result string
		defer func() {
			// Parse and lexer setup run outside Chroma's formatter recovery.
			if recover() != nil {
				result = reply
			}
			<-replyWorker
			done <- result
		}()
		result = highlightBlocks(ctx, reply)
	}()
	select {
	case result := <-done:
		return result
	case <-ctx.Done():
		return reply
	}
}

func highlightBlocks(ctx context.Context, reply string) string {
	source := []byte(reply)
	root := replyMarkdown.Parse(text.NewReader(source))
	var out strings.Builder
	cursor, blocks := 0, 0
	for node := root.FirstChild(); node != nil; node = node.NextSibling() {
		if ctx.Err() != nil {
			return reply
		}
		block, ok := node.(*ast.FencedCodeBlock)
		if !ok || block.Info == nil || block.Lines().Len() == 0 {
			continue
		}
		// An unclosed top-level fence consumes the rest of the document.
		// Slice the source to keep indentation that Goldmark strips from Lines.
		lines := block.Lines()
		start := strings.LastIndexByte(reply[:lines.At(0).Start], '\n') + 1
		end := lines.At(lines.Len() - 1).Stop
		if end == len(reply) || end-start > maxCodeBytes {
			continue
		}
		blocks++
		if blocks > maxCodeBlocks {
			return reply
		}
		language, _, _ := strings.Cut(string(block.Language(source)), "\t")
		out.WriteString(reply[cursor:start])
		out.WriteString(highlightCode(ctx, language, reply[start:end]))
		cursor = end
	}
	out.WriteString(reply[cursor:])
	return out.String()
}

func highlightCode(ctx context.Context, language, code string) string {
	if len(language) > 64 {
		return code
	}
	lexer := lexers.Get(language)
	if lexer == nil {
		return code
	}
	// Tokenise once so multiline strings keep their state. TTY256 resets and
	// reapplies styles at each newline, including those inside a single token.
	tokens, err := chroma.Coalesce(lexer).Tokenise(code)
	if err != nil {
		return code
	}
	var out strings.Builder
	err = formatters.TTY256.Format(&out, styles.Get("monokai"), func(yield func(chroma.Token) bool) {
		for token := range tokens {
			if ctx.Err() != nil || token.Type == chroma.Error || !yield(token) {
				return
			}
		}
	})
	if err != nil || ctx.Err() != nil {
		return code
	}
	styled := new(terminalStyleFilter).feed(out.String())
	if ansi.Strip(styled) != code {
		return code
	}
	return styled
}

func terminalApprovalPrompt(q ada.Ask, colors bool) (string, string) {
	if !colors || q.Diff == "" {
		return approvalPrompt(q)
	}
	// Keep the already redacted, line-limited preview separate from the
	// summary and the decision prompt. Only the local copy of Ask changes.
	diff := strings.TrimRight(q.Diff, "\n")
	q.Diff = ""
	preview, prompt := approvalPrompt(q)
	return preview + highlightDiff(diff) + "\n", prompt
}

func highlightDiff(diff string) string {
	diff = plain(diff)
	if len(diff) > maxDiffBytes || !utf8.ValidString(diff) {
		return diff
	}
	deadline := time.Now().Add(30 * time.Millisecond)
	work := 4 << 20
	dmp := diffmatchpatch.New()
	lines := strings.Split(diff, "\n")
	for i := 0; i+1 < len(lines); i++ {
		old, next := lines[i], lines[i+1]
		// Skip file headers and ambiguous runs of several removals or additions.
		if !strings.HasPrefix(old, "-") || !strings.HasPrefix(next, "+") ||
			strings.HasPrefix(old, "--- ") || strings.HasPrefix(next, "+++ ") ||
			i > 0 && strings.HasPrefix(lines[i-1], "-") || i+2 < len(lines) && strings.HasPrefix(lines[i+2], "+") ||
			len(old) > maxDiffLine || len(next) > maxDiffLine {
			continue
		}
		// Budget the worst-case quadratic comparison across the whole preview.
		n := len(old) + len(next)
		work -= n * n
		dmp.DiffTimeout = time.Until(deadline)
		if work < 0 || dmp.DiffTimeout <= 0 {
			return diff
		}
		old, next = old[1:], next[1:]
		edits := dmp.DiffMain(old, next, false)
		if time.Now().After(deadline) || dmp.DiffText1(edits) != old || dmp.DiffText2(edits) != next {
			return diff
		}
		lines[i] = "-" + highlightEdits(old, edits, diffmatchpatch.DiffDelete, "\x1b[1;4;31m")
		lines[i+1] = "+" + highlightEdits(next, edits, diffmatchpatch.DiffInsert, "\x1b[1;4;32m")
		i++
	}
	return strings.Join(lines, "\n")
}

func highlightEdits(line string, edits []diffmatchpatch.Diff, op diffmatchpatch.Operation, style string) string {
	// go-diff compares runes. Mark affected bytes, then change style only
	// between whole graphemes so adjacent changed clusters share one span.
	changed := make([]bool, len(line))
	pos := 0
	for _, edit := range edits {
		if edit.Type == op {
			for i := range len(edit.Text) {
				changed[pos+i] = true
			}
		}
		if edit.Type == op || edit.Type == diffmatchpatch.DiffEqual {
			pos += len(edit.Text)
		}
	}
	var out strings.Builder
	active := false
	it := graphemes.FromString(line)
	for it.Next() {
		hit := slices.Contains(changed[it.Start():it.End()], true)
		if hit && !active {
			out.WriteString(style)
		} else if !hit && active {
			out.WriteString(terminalReset)
		}
		out.WriteString(it.Value())
		active = hit
	}
	if active {
		out.WriteString(terminalReset)
	}
	return out.String()
}
