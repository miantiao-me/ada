package cli

import (
	"context"
	"regexp"
	"strings"
	"testing"

	ada "github.com/miantiao-me/ada/src"
)

// Strip only SGR. Any other terminal command must fail the byte comparison.
var highlightSGR = regexp.MustCompile(`\x1b\[[0-9;]*m`)

func TestHighlightReplyPreservesSourceAndMultilineTokens(t *testing.T) {
	const source = "# 标题 **bold** `code`\n" +
		"  ```go example.go\n  func hi() {\n\tfmt.Println(\"你好 👋\")  \n  }\n   ```` \n" +
		"~~~js\nconst s = `前缀\nconst x = 42;\n后缀`;\n~~~~\n" +
		"```adaunknown\n  A  中文\tB **x**  \n```\n" +
		"```json\n{\"ok\": true}\n```"
	got := highlightReply(source)
	if highlightSGR.ReplaceAllString(got, "") != source {
		t.Fatalf("source changed: %q", got)
	}
	lines := strings.Split(got, "\n")
	for i, raw := range strings.Split(source, "\n") {
		switch i {
		case 2, 3, 4, 7, 8, 9, 15:
			if !strings.HasPrefix(lines[i], "\x1b[38;5;") || !strings.HasSuffix(lines[i], terminalReset) {
				t.Errorf("line %d cannot be viewed independently: %q", i, lines[i])
			}
		default:
			if lines[i] != raw {
				t.Errorf("unexpected style on line %d: %q", i, lines[i])
			}
		}
	}
}

func TestHighlightReplyFiltersUntrustedControls(t *testing.T) {
	const unsafe = "A\x1b]0;title\aB\x1b[2KC\aD\rE\x1b[31m红\x1b[0m\u009b"
	const safe = "ABCDE红"
	for _, language := range []string{"js", "adaunknown"} {
		source := unsafe + "\r\n```" + language + "\r\nconst msg = \"" + unsafe + "\";\r\n```\r\n"
		want := safe + "\n```" + language + "\nconst msg = \"" + safe + "\";\n```\n"
		got := highlightReply(source)
		if highlightSGR.ReplaceAllString(got, "") != want || strings.Contains(got, "\x1b[31m") || !strings.HasPrefix(got, safe+"\n") {
			t.Errorf("unsafe %s view: %q", language, got)
		}
	}
}

func TestHighlightReplyFallback(t *testing.T) {
	const valid = "```go\nvar n = 1\n```\n"
	for _, source := range []string{
		"no **markup** changes", "```\nvar n = 1\n```", "```go\n```",
		"```go\nvar n = 1", "````go\nvar n = 1\n```\n", "~~~go\nvar n = 1\n```\n",
		"```go\nvar n = 1\n``` extra\n", "```json\n{\"k\": ?}\n```\n",
		"```go\n" + strings.Repeat("x", maxCodeBytes) + "\n```\n",
		"```" + strings.Repeat("x", 65) + ".go\nvar n = 1\n```\n",
		valid + strings.Repeat("x", maxReplyBytes), strings.Repeat(valid, maxCodeBlocks+1),
	} {
		if got := highlightReply(source); got != source {
			t.Errorf("expected plain fallback for %.60q, got %.60q", source, got)
		}
	}
	if got := highlightReply(strings.Repeat("\a", maxReplyBytes) + valid); got != valid {
		t.Fatalf("oversized input was highlighted after filtering: %.60q", got)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got := highlightBlocks(ctx, valid); got != valid {
		t.Fatalf("cancelled highlight returned %q", got)
	}
	replyWorker <- struct{}{}
	defer func() { <-replyWorker }()
	if got := highlightReply("\x1b[2J" + valid); got != valid {
		t.Fatalf("busy worker fallback returned %q", got)
	}
}

func TestHighlightReplySkipsUnrelatedMarkup(t *testing.T) {
	const code = "```go\tfile.go\nvar x = 1\n```\n"
	const html = "<pre>\n" + code + "</pre>\n\n"
	const nested = "> ```go\n> var x = 1\n> ```\n\n"
	table := strings.Repeat("x|", 128) + "\n" + strings.Repeat("-|", 128) + "\n" + strings.Repeat("x\n", 1000)
	prefix := html + nested + table + "\n"
	got := highlightReply(prefix + code)
	if !strings.HasPrefix(got, prefix) || !strings.Contains(got, "\x1b[38;5;") || highlightSGR.ReplaceAllString(got, "") != prefix+code {
		t.Fatalf("unexpected markup or fence boundaries: %.100q", got)
	}
}

func TestTerminalApprovalPromptHighlightsOnlyDiff(t *testing.T) {
	const header = "--- a/file\n+++ b/file\n@@ -1 +1 @@\n"
	q := ada.Ask{
		Tool: "edit", Rules: []string{"edit *"}, Label: "worker", WritePaths: []string{"file"},
		Summary: "file\n-note\n+note2\x1b[2K",
		Diff:    header + "-foo is apple\n+foo is ample\n [REDACTED:key]\x1b]52;c;X\a\n\\ No newline at end of file\n\n",
	}
	want, message := approvalPrompt(q)
	if got, prompt := terminalApprovalPrompt(q, false); got != want || prompt != message || strings.Contains(got, "\x1b") {
		t.Fatalf("plain approval changed: %q %q", got, prompt)
	}
	got, prompt := terminalApprovalPrompt(q, true)
	if highlightSGR.ReplaceAllString(got, "") != want || prompt != message || approvalAnswer(q, "") != ada.Deny {
		t.Fatalf("approval changed: %q %q", got, prompt)
	}
	if !strings.Contains(got, header+"-foo is a\x1b[") || !strings.Contains(got, "+foo is a\x1b[") || strings.Count(got, terminalReset) != 2 {
		t.Fatalf("expected only two highlighted edits: %q", got)
	}
}

func TestHighlightDiffExpandsAndMergesGraphemes(t *testing.T) {
	for _, pair := range [][2]string{{"👩‍💻", "👩‍🔬"}, {"é", "è"}, {"🇨🇳", "🇨🇦"}, {"é👩‍💻", "è👩‍🔬"}, {"\t", " "}} {
		source := "-修复" + pair[0] + "!  \n+修复" + pair[1] + "!  \n"
		got := highlightDiff(source)
		if highlightSGR.ReplaceAllString(got, "") != source || strings.Count(got, terminalReset) != 2 ||
			!strings.Contains(got, "m"+pair[0]+terminalReset) || !strings.Contains(got, "m"+pair[1]+terminalReset) {
			t.Errorf("split or lost a grapheme: %q", got)
		}
	}
}

func TestHighlightDiffFallback(t *testing.T) {
	const pair = "-old\n+new\n"
	long := strings.Repeat("x", maxDiffLine-8)
	for _, diff := range []string{
		"--- a/file\n+++ b/file\n", "-old\n same\n+new", "-old\n\\ No newline at end of file\n+new",
		"-first\n" + pair, pair + "+last", "-same\n+same\n\\ No newline at end of file\n",
		"-" + strings.Repeat("x", maxDiffLine) + "\n+new\n", pair + strings.Repeat(" ", maxDiffBytes),
		strings.Repeat("-"+long+"1\n+"+long+"2\n", 2),
	} {
		if got := highlightDiff(diff); got != diff {
			t.Errorf("expected unchanged preview for %.60q, got %.60q", diff, got)
		}
	}
}
