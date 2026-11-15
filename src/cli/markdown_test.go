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

func TestPlainPreservesRawJSONSurrogates(t *testing.T) {
	const surrogate = "\xed\xa0\x80"
	got := plain("\x1bbefore" + surrogate + "\xc2\x9b\xff\tafter")
	if want := "before" + surrogate + "\uFFFD\tafter"; got != want {
		t.Fatalf("plain terminal text = %q, want %q", got, want)
	}
}
