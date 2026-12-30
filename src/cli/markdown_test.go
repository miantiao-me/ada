package cli

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	ada "github.com/miantiao-me/ada/src"
)

func TestMarkdownStreamsAcrossMarkers(t *testing.T) {
	var md markdownRenderer
	first := md.feed("Got *")
	if first != "\x1b[0mGot " {
		t.Fatalf("first chunk = %q", first)
	}
	second := md.feed("*it**.\n- item\n# Head")
	third := md.feed("ing\n")
	tail, midLine := md.finish()
	want := "\x1b[0mGot \x1b[0m\x1b[1mit\x1b[0m.\x1b[0m\n" +
		"\x1b[36m•\x1b[0m \x1b[0mitem\x1b[0m\n\x1b[0m\x1b[1;4mHeading\x1b[0m\n"
	if got := first + second + third + tail; got != want || midLine {
		t.Fatalf("stream = %q, mid-line = %t, want %q", got, midLine, want)
	}
}

func TestMarkdownOrderedListDigitLimit(t *testing.T) {
	var md markdownRenderer
	const digits = "000000123"
	if got := md.feed(digits); got != "" {
		t.Fatalf("possible list marker emitted early: %q", got)
	}
	if got := ansi.Strip(md.feed(") **item**\n")); got != "123) item\n" {
		t.Fatalf("nine-digit list = %q", got)
	}
	var out strings.Builder
	long := digits + strings.Repeat("4", 4096)
	for i := range len(long) {
		out.WriteString(md.feed(long[i : i+1]))
		if i == 9 && ansi.Strip(out.String()) != long[:10] {
			t.Fatalf("ten digits before newline = %q", out.String())
		}
	}
	if got := ansi.Strip(out.String()); got != long {
		t.Fatalf("streamed %d of %d digits", len(got), len(long))
	}
	if got := ansi.Strip(md.feed(". **value**\n")); got != ". value\n" {
		t.Fatalf("text after digits = %q", got)
	}
}

func BenchmarkMarkdownMarkerStream(b *testing.B) {
	for _, marker := range []string{"7", "-"} {
		b.Run(marker, func(b *testing.B) {
			for b.Loop() {
				var md markdownRenderer
				for range 8192 {
					md.feed(marker)
				}
				md.finish()
			}
		})
	}
}

func TestMarkdownRulesUseTheCurrentTerminalWidth(t *testing.T) {
	columns := 72
	md := markdownRenderer{measureWidth: func() int { return columns }}
	checkRule := func(want int) {
		t.Helper()
		if got := ansi.Strip(md.feed("---\n")); got != strings.Repeat("─", want)+"\n" {
			t.Fatalf("rule = %q, want %d cells", got, want)
		}
	}
	checkRule(66)
	columns = 36
	checkRule(30)
	md.finish()
	columns = 50
	checkRule(44)
	columns = 0
	checkRule(74)
}

func TestMarkdownStreamingAcrossSplits(t *testing.T) {
	sample := "# Title\n\nSome **bold** and `code`.\n> quote\n- item *two*\n" +
		"```go\nfmt.Println(`hello`)\n```\n---\nfinal **partial"
	one := markdownRenderer{width: 44}
	want := one.feed(sample)
	tail, _ := one.finish()
	want += tail
	for split := 0; split <= len(sample); split++ {
		md := markdownRenderer{width: 44}
		got := md.feed(sample[:split]) + md.feed(sample[split:])
		tail, midLine := md.finish()
		if got += tail; got != want || !midLine {
			t.Fatalf("stream split at %d = %q, mid-line = %t, want %q", split, got, midLine, want)
		}
	}
}

func TestTerminalMarkdownClassifiesCRLFBeforeFilteringCarriageReturns(t *testing.T) {
	const sample = "\x1b[36mBefore\x1b[0m\r\n---\r\nMarker *\r\n---\nAfter"
	const width = 36
	rule := strings.Repeat("─", width-6)
	line := "Before\n---\nMarker \n" + rule + "\nAfter\n"
	for split := range len(sample) + 1 {
		var out strings.Builder
		client := lineClient{tty: true, out: &out, markdown: markdownRenderer{width: width}}
		client.emit(ada.Update{Kind: "text", Text: sample[:split]})
		client.emit(ada.Update{Kind: "text", Text: sample[split:]})
		client.endLine()
		if got := ansi.Strip(out.String()); got != line {
			t.Fatalf("line split at byte %d = %q, want %q", split, got, line)
		}
	}
}

func TestTerminalMarkdownKeepsMarkersAdjacentToFilteredCSI(t *testing.T) {
	const clearLine = "\x1b[0K"
	const sample = clearLine + "# Heading\n" + clearLine + "- Item\n" +
		clearLine + "> Quote\n---" + clearLine + "\n# Real heading"
	const want = "# Heading\n- Item\n> Quote\n---\nReal heading"
	const width = 44
	check := func(got, text string) {
		t.Helper()
		if strings.Contains(got, clearLine) || ansi.Strip(got) != text {
			t.Fatalf("rendered %q, want %q with no clear-line sequence", got, text)
		}
	}
	for split := range len(sample) + 1 {
		var out strings.Builder
		client := lineClient{tty: true, out: &out, markdown: markdownRenderer{width: width}}
		client.emit(ada.Update{Kind: "text", Text: sample[:split]})
		client.emit(ada.Update{Kind: "text", Text: sample[split:]})
		client.endLine()
		check(out.String(), want+"\n")
	}
}

func TestMarkdownInlineGFM(t *testing.T) {
	md := markdownRenderer{}
	if got := ansi.Strip(md.feed("开始 **")); got != "开始 " {
		t.Fatalf("first chunk = %q", got)
	}
	if got := md.feed("加粗和 *斜体***，继续"); ansi.Strip(got) != "加粗和 斜体，继续" || !strings.Contains(got, terminalBold) || !strings.Contains(got, "\x1b[3m") {
		t.Fatalf("nested emphasis before newline = %q", got)
	}
	got := md.feed("\n- [x] [Ada](https://ada.agi.li/)\n  - [ ] ~~old~~ `*code*`\n")
	if want := "\n• [x] Ada (https://ada.agi.li/)\n  • [ ] old *code*\n"; ansi.Strip(got) != want || !strings.Contains(got, "\x1b[9m") {
		t.Fatalf("task list = %q, want %q", got, want)
	}
}

func checkMarkdownSplits(t *testing.T, sample, want string) {
	t.Helper()
	wantMid := !strings.HasSuffix(want, "\n")
	for split := range len(sample) + 1 {
		var md markdownRenderer
		got := md.feed(sample[:split]) + md.feed(sample[split:])
		tail, mid := md.finish()
		if got = ansi.Strip(got + tail); got != want || mid != wantMid {
			t.Fatalf("split at %d = %q, mid-line = %t, want %q", split, got, mid, want)
		}
	}
}

func TestMarkdownTableAcrossSplits(t *testing.T) {
	const sample = "Intro\n| 名称 | 得分 |\n| :--- | ---: |\n| **Ada** | 2 |\n| `a\\|b` | 100 |\nAfter"
	const want = "Intro\n名称 │ 得分\n─────┼─────\nAda  │    2\na|b  │  100\nAfter"
	checkMarkdownSplits(t, sample, want)
}

func TestMarkdownTableEscapedFinalPipe(t *testing.T) {
	for _, end := range []string{"", "\n"} {
		checkMarkdownSplits(t, "| A | B |\n|---|---|\n| x | y\\|"+end, "A │ B\n──┼───\nx │ y|"+end)
	}
	checkMarkdownSplits(t, "| A | B\\|  \r\n|---|---|\n| x | y\\| |\n", "A │ B|\n──┼───\nx │ y|\n")
}

func TestMarkdownTableMultipleBackslashes(t *testing.T) {
	const header = "| A | B |\n|---|---|\n"
	for _, row := range []string{`| x | y\\|`, `| x | y\\\|`, `| x\\| y |`} {
		for _, end := range []string{"", "\n"} {
			source := header + row + end
			checkMarkdownSplits(t, source, source)
		}
	}
}

func TestMarkdownContainerFences(t *testing.T) {
	for _, tc := range []struct{ code, next, want string }{
		{"> ```text\n> **literal**\n> ```\n", "> **after**", "│ after"},
		{"- ~~~~go\n  **literal**\n  ~~~\n  `raw`\n  ~~~~\n", "  **after**", "  after"},
		{"> 1. ```md\n>    **literal**\n>    ```\n", "**after**\n", "after\n"},
		{"> ```text\n> **literal**\n", "# After", "After"},
		{"1. ```text\n   **literal**\n", "- **after**", "• after"},
	} {
		checkMarkdownSplits(t, tc.code+tc.next, tc.code+tc.want)
	}
}

func TestMarkdownCodeAndTableBoundaries(t *testing.T) {
	const table = "| a | b |\n| - | - |\n| x | y |"
	var out strings.Builder
	client := lineClient{tty: true, out: &out}
	client.emit(ada.Update{Kind: "text", Text: "~~~~md\n" + table + "\n~~~\n~~~~\n" + table})
	client.endLine()
	client.emit(ada.Update{Kind: "text", Text: "next"})
	client.endLine()
	const want = "md\n│ | a | b |\n│ | - | - |\n│ | x | y |\n│ ~~~\na │ b\n──┼──\nx │ y\nnext\n"
	if got := ansi.Strip(out.String()); got != want {
		t.Fatalf("code and final table = %q, want %q", got, want)
	}
}

func TestMarkdownInlineChunkBoundaries(t *testing.T) {
	const s = "Hi! foo_bar_baz and ~~old~~ **bold** [x](a(b)c) `raw_*`\n" +
		"# 标题 *一*\n> 2. 说明\n- [X] ~~done~~\n\\*literal\\* and **unfinished"
	const want = "Hi! foo_bar_baz and old bold x (a(b)c) raw_*\n" +
		"标题 一\n│ 2. 说明\n• [x] done\n*literal* and **unfinished"
	var md markdownRenderer
	var out strings.Builder
	for i := range len(s) {
		out.WriteString(md.feed(s[i : i+1]))
	}
	tail, mid := md.finish()
	out.WriteString(tail)
	if got := ansi.Strip(out.String()); got != want || !mid {
		t.Fatalf("byte stream = %q, mid-line = %t, want %q", got, mid, want)
	}
	all := md.feed(s)
	tail, _ = md.finish()
	if all+tail != out.String() {
		t.Fatalf("single update = %q, byte stream = %q", all+tail, out.String())
	}
}

func TestMarkdownTableFallbackPreservesText(t *testing.T) {
	const header = "| a | b |\n|---|---|\n"
	for _, s := range []string{
		"| not a table\n",
		header + "| wide text | b |\n",
		header + "| wide text | y\\|\n",
		header + "| x | y | z |\n",
		header + "|" + strings.Repeat("x", 64<<10) + "| y\\|\n",
	} {
		md := markdownRenderer{width: 10}
		text := md.feed(s)
		tail, mid := md.finish()
		if got := ansi.Strip(text + tail); got != s || mid {
			t.Fatalf("table fallback changed text, got %d bytes, want %d, mid-line = %t", len(got), len(s), mid)
		}
	}
}

func TestTerminalMarkdownTableResetsStyles(t *testing.T) {
	const table = "| a | b |\n|---|---|\n| ok | \x1b[31mred |"
	for _, s := range []string{table, table + "\n", "| \x1b[31mraw", "| \x1b[31m" + strings.Repeat("a", 64<<10)} {
		var out strings.Builder
		client := lineClient{tty: true, out: &out}
		client.emit(ada.Update{Kind: "text", Text: s})
		client.endLine()
		if got := strings.TrimRight(out.String(), "\n"); !strings.HasSuffix(got, terminalReset) {
			t.Fatalf("table style leaked into activity after %d bytes", len(s))
		}
	}
}

func TestTerminalMarkdownControlSequencesAndPipes(t *testing.T) {
	const s = "[link](path)\x1b[2J\n| a | b |\n|---|---|\n| ok | \x1b]52;c;SGk=\x07x |"
	for _, tty := range []bool{true, false} {
		var out strings.Builder
		client := lineClient{tty: tty, out: &out}
		for i := range len(s) {
			client.emit(ada.Update{Kind: "text", Text: s[i : i+1]})
		}
		client.endLine()
		got := out.String()
		if !tty && got != s+"\n" {
			t.Fatalf("pipe changed Markdown to %q", got)
		}
		if tty && (strings.Contains(got, "\x1b[2J") || strings.Contains(got, "\x1b]") || !strings.Contains(ansi.Strip(got), "ok │ x\n")) {
			t.Fatalf("unsafe terminal output or missing table: %q", got)
		}
	}
}

func TestPlainPreservesRawJSONSurrogates(t *testing.T) {
	const surrogate = "\xed\xa0\x80"
	got := plain("\x1bbefore" + surrogate + "\xc2\x9b\xff\tafter")
	if want := "before" + surrogate + "\uFFFD\tafter"; got != want {
		t.Fatalf("plain terminal text = %q, want %q", got, want)
	}
}
