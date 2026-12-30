package ada

import (
	"strings"
	"testing"
)

func TestHTMLLinkDestinations(t *testing.T) {
	const page = `<a href="JaVa&#x09;Script:void(0)">one</a> <a href="data:text/html,unsafe">two</a> ` +
		`<img src="javascript:alert(1)" alt="three"> <img data-src="file:///private" alt="four"> ` +
		`<a href="mailto:example@example.org">mail</a> <a href="/q?url=https://example.net">search</a>`
	_, got := htmlToMarkdown([]byte(page), "https://example.org/")
	if want := "one two three four [mail](mailto:example@example.org) [search](https://example.org/q?url=https://example.net)"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestArticleIPv6Destinations(t *testing.T) {
	data := []byte(`<article><p>` + strings.Repeat("A report from the city, published today. ", 16) +
		`<a href="https://[2001:db8::42]/guide" title="Read this">Guide</a> ` +
		`<a href="next[1]?q=[city]">Next</a> ` +
		`<a href="photo"><img src="//[2001:db8::7]:8443/pic%5B2%5D.png" alt="Map"></a> ` +
		`<code>https://%5B2001:db8::42%5D/guide</code></p></article>`)
	_, got := articleMarkdown(data, "https://[2001:db8::1]:443/news/index.html")
	for _, want := range []string{
		`[Guide](https://[2001:db8::42]/guide "Read this")`,
		`[Next](https://[2001:db8::1]:443/news/next%5B1%5D?q=%5Bcity%5D)`,
		`[![Map](https://[2001:db8::7]:8443/pic%5B2%5D.png)](https://[2001:db8::1]:443/news/photo)`,
		"`https://%5B2001:db8::42%5D/guide`",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("article missing %q in %q", want, got[max(0, len(got)-300):])
		}
	}
}

func TestHTMLLinkExpansionBudget(t *testing.T) {
	// A long query makes each resolution scan the base without inflating the output.
	const prefix = "https://example.org/news/?q="
	const cost = 8 << 10
	page := prefix + strings.Repeat("x", cost-len(prefix)-len("next"))
	const pairs = htmlURLBudget / (2 * cost)
	data := []byte(`<article><p>` + strings.Repeat("A report from the city, published today. ", 16) +
		strings.Repeat(`<a href="next">go</a> <img src="icon" alt="pic"> `, pairs) +
		`<a href="more">last</a> <img src="late" alt="chart"> <a href="https://cdn.example.org/file">file</a></p></article>`)
	for _, tc := range []struct {
		name   string
		render func([]byte, string) (string, string)
	}{
		{"full page", htmlToMarkdown},
		{"article", articleMarkdown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, got := tc.render(data, page)
			if n := strings.Count(got, "[go](https://example.org/news/next) ![pic](https://example.org/news/icon)"); n != pairs {
				t.Errorf("expanded %d link and image pairs, want %d", n, pairs)
			}
			if !strings.HasSuffix(got, "last chart [file](https://cdn.example.org/file)") {
				t.Errorf("unexpected text after URL budget exhausted: %q", got[max(0, len(got)-120):])
			}
		})
	}
}

func TestHTMLMarkdownStructure(t *testing.T) {
	const page = "https://example.org/guides/intro.html?lang=en"
	cases := []struct{ name, html, want string }{
		{
			name: "cells retain their boundaries and inline formatting",
			html: `<table><caption>Schedule</caption><tr><th colspan="2">Name</th><th>Value</th></tr>` +
				`<tr><td>a|b</td><td><p>1</p><br>2</td></tr><tr><td><a href="/entry">entry</a></td><td></td></tr></table><p>After</p>`,
			want: "Schedule\n\n| Name | Value |\n| --- | --- |\n| a\\|b | 1 2 |\n| [entry](https://example.org/entry) | |\n\nAfter",
		},
		{
			name: "first row acts as table header",
			html: `<table><tr><td>a</td><td>1</td></tr><tr><td>b</td><td>2</td></tr></table>`,
			want: "| a | 1 |\n| --- | --- |\n| b | 2 |",
		},
		{
			name: "nested table becomes cell content",
			html: `<table><tr><th>Outer</th><th>Second</th></tr>` +
				`<tr><td><table><tr><td>a</td><td>b</td></tr></table></td><td>Done</td></tr></table>`,
			want: "| Outer | Second |\n| --- | --- |\n| a b | Done |",
		},
		{
			name: "named anchors and meaningful images",
			html: `<p><a name="named">Name</a> <a href="#">top</a> <a href="#section">section</a> ` +
				`<img src="decorative.png"> <img src="empty.png" alt=" "> <img alt="fallback" src="" data-src="ignored.png"> ` +
				`<a href="/home"><img alt=" Logo &amp; mark " data-src="logo.svg"></a></p>`,
			want: "Name top [section](https://example.org/guides/intro.html?lang=en#section) fallback " +
				"[![Logo & mark](https://example.org/guides/logo.svg)](https://example.org/home)",
		},
		{
			name: "empty labels and original destinations",
			html: `<p><a href="/unused"><b> </b></a><a href="/decorative"><img src="logo.svg"></a>` +
				`<a href="./old/../资料 (1).html?term=a+b&amp;page=%7E#章节">Get [1]</a> ` +
				`<img src="../图 表.png" alt="图表"> <a href="//cdn.example.net/a%2Fb">CDN</a></p>`,
			want: "[Get [1]](https://example.org/guides/资料 (1).html?term=a+b&page=%7E#章节) " +
				"![图表](https://example.org/图 表.png) [CDN](https://cdn.example.net/a%2Fb)",
		},
		{
			name: "literal text and inline elements",
			html: `<div>&gt; text &amp;lt; sign, a_b &amp; [brackets] &lt; 5</div>` +
				`<p>Use&nbsp;<var>project_id</var> and <kbd> X </kbd> or <code> </code>~.</p>` +
				`<p><s>D</s><strike>E</strike><del>F</del></p>`,
			want: "> text &lt; sign, a_b & [brackets] < 5\n\nUse project_id and `X` or ~.\n\n~~D~~~~E~~~~F~~",
		},
		{
			name: "nested markers and adjacent emphasis",
			html: `<strong>Outer <b>Inner</b> Outer</strong> <i>Outer <em>Inner</em> Outer</i> <b>X</b><strong>Y</strong>`,
			want: "**Outer **Inner** Outer** _Outer _Inner_ Outer_ **X****Y**",
		},
		{
			name: "unclosed emphasis across paragraphs",
			html: `<p>Before <b>bold<p>next <code>command`,
			want: "Before **bold\n\nnext `command",
		},
		{
			name: "overlapping emphasis closes in source order",
			html: `<p><b><i>first</strong><p>next</em> after`,
			want: "**_first**\n\nnext_ after",
		},
		{
			name: "deferred emphasis waits for visible content",
			html: `<p><b> </p><p>next</b> <strong><i></i></strong>after</p>`,
			want: "**next** after",
		},
		{
			name: "hidden markup has no effect on emphasis",
			html: `<p><b>Before<button></b>inside</button> after</strong> plain`,
			want: "**Before after** plain",
		},
		{
			name: "double escaped script text stays hidden until the real closing tag",
			html: `one<!-- ignored -->two<script><!--<script>hidden</script><p>still hidden</p>--></script><p>three</p>`,
			want: "onetwo\n\nthree",
		},
		{
			name: "plaintext keeps literal markup",
			html: `<plaintext> <b>six</b>`,
			want: "<b>six</b>",
		},
		{
			name: "paragraphs on either side of center",
			html: `Before<center>middle</center>after`,
			want: "Before\n\nmiddle\n\nafter",
		},
		{
			name: "list items outside a list",
			html: `Before<li>first</li><li>second</li>after`,
			want: "Before\n- first\n- second\nafter",
		},
		{
			name: "paragraphs inside a standalone list item",
			html: `Before<li><p>first</p><p>second</p></li>after`,
			want: "Before\n- first\n\nsecond\n\nafter",
		},
		{
			name: "list ends an open heading",
			html: `<h1>Title<p>paragraph</p><ul><li>item</li></ul>After`,
			want: "# Title paragraph\n\n- item\n\nAfter",
		},
		{
			name: "nested structural block ends an open heading",
			html: `<h2>Title<section><div>intro<ul><li>item</li></ul>tail</div></section>after`,
			want: "## Title intro\n\n- item\n\ntail\n\nafter",
		},
		{
			name: "form feed as text whitespace",
			html: "<p>first\fsecond\vthird</p><pre>example\fone</pre>",
			want: "first second\vthird\n\n```\nexample\fone\n```",
		},
		{
			name: "references in text and link destinations",
			html: `<p>&NotEqualTilde; &ampx &amp &ndash; &#x81; &#4294967361; &#x; a=1&copy=2 ` +
				`<a href="/search?a=1&copy=2&amp;ok=1">Link</a></p>`,
			want: "≂\u0338 &x & – \u0081 � &#x; a=1©=2 [Link](https://example.org/search?a=1&copy=2&ok=1)",
		},
		{
			name: "literal comparison and malformed closing bracket",
			html: "if a < b and 1<2 then <3 </ x> </>",
			want: "if a < b and 1<2 then <3",
		},
		{
			name: "empty and nonempty preformatted examples",
			html: `<p>Before</p><pre><code> </code></pre><pre><code class="highlight lang-sh">` +
				"\n  a<br>b\n\n" + `<span>c</span>` + "\n\n" + `</code></pre><p>After</p>`,
			want: "Before\n\n```sh\n  a\nb\n\nc\n```\n\nAfter",
		},
		{
			name: "tight lists and soft breaks",
			html: `<ul><li>One<ol start="3"><li><p>Three</p></li><li>Four</li></ol></li><li>Two</li></ul>` +
				`<p>First<br>Second<br><br><br>Third</p><hr><p><em>Done</em></p>`,
			want: "- One\n  3. Three\n  4. Four\n- Two\n\nFirst\nSecond\n\nThird\n\n---\n\n_Done_",
		},
		{
			name: "number widths and adjacent lists",
			html: `<ol start="9"><li>Nine</li><li>Ten<ul><li>Nest</li></ul></li><li>Eleven</li></ol><menu><li>Menu</li></menu>`,
			want: "9. Nine\n10. Ten\n    - Nest\n11. Eleven\n\n- Menu",
		},
		{
			name: "ordered list starts are decimal integers",
			html: `<ol start="+10"><li>ten</li><li>eleven</li></ol><ol start="-0"><li>zero</li></ol>`,
			want: "10. ten\n11. eleven\n\n0. zero",
		},
		{
			name: "ordered list and quote at the start of an item",
			html: `<ul><li><ol start="2"><li>two</li><li>three</li></ol></li><li>outer</li>` +
				`<li><blockquote>nested</blockquote>here</li></ul>`,
			want: "2. two\n  3. three\n- outer\n> - nested\n  here",
		},
		{
			name: "definitions and strikethrough",
			html: `<dl><dt>Term</dt><dd>Definition</dd><dt>Other</dt><dd><del>Deleted</del></dd></dl>`,
			want: "Term\nDefinition\nOther\n~~Deleted~~",
		},
		{
			name: "nested quotes and quoted code",
			html: `<blockquote>a<blockquote>b</blockquote><p>Second paragraph</p><pre><code class="language-go">first` +
				"\n  second" + `</code></pre></blockquote>`,
			want: "> a\n>\n> > b\n>\n> Second paragraph\n>\n> ```go\n> first\n>   second\n> ```",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, got := htmlToMarkdown([]byte(tc.html), page)
			if got != tc.want {
				t.Fatalf("got %q\nwant %q", got, tc.want)
			}
		})
	}
}
