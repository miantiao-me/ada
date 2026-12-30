package ada

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/miantiao-me/ada/src/wire"
)

func TestWebApprovalShowsRequestAndReusableRules(t *testing.T) {
	const address = "https://fixture.example.test:8443/doc/index?a=example#section"
	const bareAddress = "fixture.example.test/doc/guide"
	const prefix = "Search for "
	query := prefix + strings.Repeat("é", 100) + "\nSecond line"
	var fixture strings.Builder
	for _, reply := range []wire.Object{
		{"tool": "web_fetch", "input": wire.Object{"url": address}},
		{"tool": "web_fetch", "input": wire.Object{"url": bareAddress}},
		{"tool": "web_search", "input": wire.Object{"query": query}},
		{"text": "Fixture completed."},
	} {
		fixture.WriteString(wire.JSON(reply) + "\n")
	}
	k, _ := mockKernel(t, fixture.String(), func(c *Config) { c.Titles = false })
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	var asks []Ask
	result, err := k.Prompt(t.Context(), session.ID, Prompt{
		Text: "Ask before any network access.", Mode: "ask",
		Approve: func(_ context.Context, ask Ask) Answer {
			asks = append(asks, ask)
			return Deny
		},
	})
	if err != nil || result.Text != "Fixture completed." {
		t.Fatalf("prompt with denied tools: %+v, %v", result, err)
	}
	for i, want := range []struct {
		summary string
		rules   []string
	}{
		{"web_fetch " + address, []string{"web_fetch(domain:fixture.example.test)"}},
		{"web_fetch " + bareAddress, nil},
		{"web_search " + prefix + strings.Repeat("é", 74), []string{"web_search"}},
	} {
		if i >= len(asks) {
			t.Fatalf("only received %d approval requests", len(asks))
		}
		if got := asks[i]; got.ApprovalSummary() != want.summary || !slices.Equal(got.Rules, want.rules) {
			t.Errorf("approval %d = %q, %q, want %q, %q", i+1, got.ApprovalSummary(), got.Rules, want.summary, want.rules)
		}
	}
}

func TestWebFetchHTMLContent(t *testing.T) {
	const fragment = "\uFEFF\n<DIV><h1>Guide</h1></DIV>"
	const xhtml = `<?xml version="1.0"?><html xmlns="http://www.w3.org/1999/xhtml"><body><h1>Guide</h1></body></html>`
	const rss = `<?xml version="1.0"?><rss><channel><title>Feed</title></channel></rss>`
	const titles = `<html><head><title> First </title><title>Duplicate</title></head><body><p>Body</p></body></html>`
	for _, tc := range []struct {
		name, mediaType, body, want, exclude string
		raw                                  bool
	}{
		{name: "fragment without a content type", body: fragment, want: "# Guide", exclude: "<h1>"},
		{name: "XHTML without a content type", body: xhtml, want: "# Guide", exclude: "<?xml"},
		{name: "XML feed stays raw", body: rss, want: rss, exclude: "Title:"},
		{name: "explicit plain text", mediaType: "text/plain", body: fragment, want: fragment, exclude: "# Guide"},
		{name: "raw HTML", body: fragment, want: fragment, exclude: "# Guide", raw: true},
		{name: "first title", mediaType: "text/html", body: titles, want: "Title: First\n\nBody", exclude: "Duplicate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := Scope{}.renderFetch("https://example.com/page", tc.mediaType, []byte(tc.body), false, wire.Object{"raw": tc.raw})
			if result.IsError || !strings.Contains(result.Content, tc.want) || strings.Contains(result.Content, tc.exclude) {
				t.Fatalf("want %q without %q, got %q", tc.want, tc.exclude, result.Content)
			}
		})
	}
}

func TestWebFetchArticle(t *testing.T) {
	story := strings.Repeat(`<p>City workers reopened the river crossing this morning, restoring the direct route between the old station and the school. According to the published survey, the journey takes eleven minutes, including the new pedestrian signal.</p>`, 3)
	page := `<title>River crossing | News</title><base href="/elsewhere/">` +
		`<nav><a href="/menu">MENU</a></nav><article>` + story +
		`<blockquote>Report <a href="survey?day=1&amp;lang=en#p2">source</a> <a href="#n1">note</a></blockquote>` +
		`<p><em>Update</em> <a href="JaVaScript:void(0)">action</a> <a href="data:text/html,hidden">text</a>` +
		` <img alt="map" src="../map.png"> <img alt="diagram" src="javascript:void(0)">` +
		` <img alt="view" srcset="small.png 1x, large.png 2x"> <img alt="photo" data-srcset="/small.png 1x, /large.png 2x">` +
		` <img alt="thumb" data-src="/thumb.png"></p>` +
		`<title>hidden-title</title><script src="/app.js">hidden-script</script><button>hidden-button</button><template>hidden-template</template>` +
		`<svg><text>hidden-svg</text></svg><iframe src="/embed">hidden-frame</iframe></article><footer>FOOTER</footer>`
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "/news/story?rev=1", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, page)
	}))
	defer server.Close()
	script := wire.JSON(wire.Object{"tool": "web_fetch", "input": wire.Object{"url": server.URL + "/start", "article": true}})
	k, _ := mockKernel(t, script+"\n"+`{"text":"Read."}`, func(c *Config) {
		c.Titles = false
		c.Permissions.Allow = []string{"web_fetch(domain:127.0.0.1)"}
	})
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	var fetched Update
	_, err = k.Prompt(t.Context(), session.ID, Prompt{Text: "Read this story.", Mode: "yolo", Emit: func(u Update) {
		if u.Kind == "tool_result" {
			fetched = u
		}
	}})
	text := TaintBody(fetched.Text)
	if err != nil || fetched.IsError || fetched.Text == text || requests.Load() != 2 {
		t.Fatalf("article = %q, %v, requests = %d", fetched.Text, err, requests.Load())
	}
	for _, want := range []string{"URL: " + server.URL + "/news/story?rev=1", "Title: River crossing | News", "City workers", "*Update*",
		"[source](" + server.URL + "/news/survey?day=1&lang=en#p2)", "[note](" + server.URL + "/news/story?rev=1#n1)", "action", "diagram", "![map](" + server.URL + "/map.png)",
		"view photo ![thumb](" + server.URL + "/thumb.png)"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in %q", want, text)
		}
	}
	for _, unwanted := range []string{"menu", "footer", "javascript:", "data:text", "elsewhere", "hidden-"} {
		if strings.Contains(strings.ToLower(text), unwanted) {
			t.Errorf("unexpected %q in %q", unwanted, text)
		}
	}
}

func TestWebFetchArticleFallbackAndPaging(t *testing.T) {
	const address = "https://example.org/story"
	const nav = `<nav><a href="/menu">MENU</a></nav>`
	story := nav + `<article><p>` + strings.Repeat("汉", 401) + `</p></article>`
	s := Scope{}
	page := func(start int) string {
		return s.renderFetch(address, "text/html", []byte(story), false, wire.Object{"article": true, "max_chars": 1000, "start": start}).Content
	}
	first, last := page(0), page(999)
	if !utf8.ValidString(first+last) || !strings.Contains(first, "next start=999") || strings.Count(first+last, "汉") != 401 || strings.Contains(first, "MENU") {
		t.Fatalf("pages = %q, %q", first, last)
	}
	for _, tc := range []struct {
		name, kind, body string
		raw, truncated   bool
	}{
		{"index", "text/html", nav, false, false},
		{"plain", "text/plain", story, false, false},
		{"raw", "text/html", story, true, false},
		{"truncated", "text/html", story, false, true},
		{"oversize", "text/html", story + strings.Repeat(" ", articleHTMLLimit), false, false},
		{"code", "text/html", story + `<pre><code class="language-go">run()</code></pre>`, false, false},
		{"table", "text/html", story + `<table><tr><td>outer<table><tr><td>inner</td></tr></table></td></tr></table>`, false, false},
	} {
		opts := wire.Object{"raw": tc.raw}
		want := s.renderFetch(address, tc.kind, []byte(tc.body), tc.truncated, opts)
		opts["article"] = true
		got := s.renderFetch(address, tc.kind, []byte(tc.body), tc.truncated, opts)
		if got.IsError || got.Content != want.Content || !strings.Contains(got.Content, "MENU") {
			t.Errorf("%s did not retain the full page: %.160s", tc.name, got.Content)
		}
	}
}

func TestWebFetchPaginationUsesDeclaredArguments(t *testing.T) {
	const address = "https://example.com/page"
	body := []byte(strings.Repeat("Sample text\n", 500))
	s := Scope{}
	want := s.renderFetch(address, "text/plain", body, false, nil).Content
	for _, input := range []wire.Object{
		{"max_chars": "invalid"},
		{"max_chars": json.Number("1e400")},
		{"start": json.Number("9223372036854775808")},
		{"offset": json.Number("20")},
	} {
		result := s.renderFetch(address, "text/plain", body, false, input)
		if result.IsError || result.Content != want {
			t.Errorf("pagination with %v changed the unpaged response", input)
		}
	}
	result := s.renderFetch(address, "text/plain", body, false, wire.Object{"start": 120, "max_chars": 200})
	if !strings.HasSuffix(result.Content, "[bytes 120-1120 of 6000, next start=1120]") {
		t.Error("pagination did not enforce the 1000-character minimum")
	}
}

func TestWebFetchPagesResumeAtUTF8Boundaries(t *testing.T) {
	s := Scope{toolBatchSize: 8}
	const url = "https://example.com/text"
	body := strings.Repeat("中文📖", 560)
	var joined strings.Builder
	for start := 0; start < len(body); {
		result := s.renderFetch(url, "text/plain", []byte(body), false, wire.Object{"start": start})
		_, content, ok := strings.Cut(result.Content, "\n\n")
		part, footer, _ := strings.Cut(content, "\n\n[bytes ")
		if !ok || len(part) == 0 || !utf8.ValidString(part) || len(result.Content) > 2<<10 {
			t.Fatalf("invalid page at %d: %q", start, result.Content)
		}
		joined.WriteString(part)
		start += len(part)
		if start < len(body) && !strings.HasSuffix(footer, fmt.Sprintf("next start=%d]", start)) {
			t.Fatalf("wrong continuation at %d: %s", start, footer)
		}
	}
	if joined.String() != body {
		t.Error("pages did not reproduce the original text")
	}
}

func TestWebFetchHTTPResponseBoundaries(t *testing.T) {
	type response struct {
		status                  int
		contentType, body, next string
		headers                 http.Header
	}
	const page = "<html><head><title>Fixture</title></head><body><h1>Reached the page.</h1></body></html>"
	responses := map[string]response{
		"/target":             {200, "text/plain", "Reached the target.", "", nil},
		"/error":              {429, "text/html", "<title>Internal title</title><h1>Try again later</h1><p>Details below.</p>", "", nil},
		"/malformed":          {200, "text/plain", "Start:\xff\xfd\xfe\x00\xc3\x28-end.", "", nil},
		"/choices":            {300, "text/plain", "Multiple choices", "target", nil},
		"/not-modified":       {304, "text/plain", "", "target", nil},
		"/no-location":        {302, "text/plain", "This body is ignored.", "", nil},
		"/loop":               {302, "text/plain", "", "loop", nil},
		"/private":            {300, "text/plain", "", "", nil},
		"/unusual-type":       {200, "text/html note; charset=utf-8", page, "", nil},
		"/unicode-space":      {200, "text/html\u00a0", page, "", nil},
		"/unicode-case":       {200, "application/Éxample", "payload", "", nil},
		"/plain":              {status: 200, body: page, headers: http.Header{"Content-Type": {"text/html", "text/plain"}}},
		"/html":               {status: 200, body: page, headers: http.Header{"Content-Type": {"text/plain", "Text/HTML; charset=="}}},
		"/redirect":           {status: 302, headers: http.Header{"Location": {"target", "plain"}, "Content-Encoding": {"x-gzip"}}},
		"/empty-location":     {status: 302, contentType: "text/plain", headers: http.Header{"Location": {"target", ""}}},
		"/invalid-coding":     {status: 302, next: "target", headers: http.Header{"Content-Encoding": {"GZIP"}}},
		"/unsupported-coding": {status: 302, next: "target", headers: http.Header{"Content-Encoding": {"compress"}}},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		item, ok := responses[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", item.contentType)
		if r.URL.Path == "/private" {
			w.Header().Set("Location", "http://"+strings.Replace(r.Host, "127.0.0.1", "localhost", 1)+"/target")
		} else if item.next != "" {
			w.Header().Set("Location", item.next)
		}
		for name, values := range item.headers {
			w.Header()[name] = values
		}
		w.WriteHeader(item.status)
		_, _ = io.WriteString(w, item.body)
	}))
	defer server.Close()
	for _, tc := range []struct {
		path, want string
		start      int
		isError    bool
	}{
		{"/error", "HTTP 429 from " + server.URL + "/error: # Try again later", 0, true},
		{"/malformed", "URL: " + server.URL + "/malformed\n\n���(-end.\n\n[bytes 9-24 of 24]", 8, false},
		{"/choices", "URL: " + server.URL + "/target\n\nReached the target.", 0, false},
		{"/not-modified", "URL: " + server.URL + "/target\n\nReached the target.", 0, false},
		{"/no-location", "URL: " + server.URL + "/no-location\n\n", 0, false},
		{"/loop", "too many redirects (last: " + server.URL + "/loop)", 0, true},
		{"/private", "localhost is a local or private address", 0, true},
		{"/unusual-type", "URL: " + server.URL + "/unusual-type\n\n" + page, 0, false},
		{"/unicode-space", "URL: " + server.URL + "/unicode-space\n\n" + page, 0, false},
		{"/unicode-case", "URL: " + server.URL + "/unicode-case\n[binary content (application/Éxample, 7 bytes) not shown]", 0, true},
		{"/plain", "URL: " + server.URL + "/plain\n\n" + page, 0, false},
		{"/html", "URL: " + server.URL + "/html\nTitle: Fixture\n\n# Reached the page.", 0, false},
		{"/redirect", "URL: " + server.URL + "/plain\n\n" + page, 0, false},
		{"/empty-location", "URL: " + server.URL + "/empty-location\n\n", 0, false},
		{"/invalid-coding", "fetching " + server.URL + "/invalid-coding failed: HttpHeadersInvalid", 0, true},
		{"/unsupported-coding", "fetching " + server.URL + "/unsupported-coding failed: HttpContentEncodingUnsupported", 0, true},
	} {
		t.Run(tc.path[1:], func(t *testing.T) {
			script := wire.JSON(wire.Object{"tool": "web_fetch", "input": wire.Object{"url": server.URL + tc.path, "start": tc.start}})
			k, _ := mockKernel(t, script+"\n"+`{"text":"Fetched the fixture."}`, func(c *Config) {
				c.Titles = false
				c.Permissions.Allow = []string{"web_fetch(domain:127.0.0.1)"}
			})
			session, err := k.NewSession("")
			if err != nil {
				t.Fatal(err)
			}
			var fetched Update
			result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Fetch the fixture.", Mode: "yolo", Emit: func(u Update) {
				if u.Kind == "tool_result" {
					fetched = u
				}
			}})
			if err != nil || result.Text != "Fetched the fixture." {
				t.Fatalf("fetch turn: %+v, %v", result, err)
			}
			text := TaintBody(fetched.Text)
			matches := text == tc.want
			if tc.path == "/private" {
				matches = strings.Contains(text, tc.want)
			}
			if !matches || fetched.IsError != tc.isError {
				t.Fatalf("tool result %q (error = %v), want %q (error = %v)", text, fetched.IsError, tc.want, tc.isError)
			}
		})
	}
}

func TestWebFetchPrivateDNSUsesUserConfig(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cwd := t.TempDir()
	project := ProjectConfig(cwd)
	user := filepath.Join(ConfigDir(), "config.json")
	write := func(path, data string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(project, `{"web_fetch":{"allow_private_dns":true}}`)
	c, err := LoadConfig(cwd)
	if err != nil || c.WebFetch.AllowPrivateDNS {
		t.Fatalf("repository enabled private DNS, config=%+v err=%v", c.WebFetch, err)
	}
	write(user, `{"web_fetch":{"allow_private_dns":true}}`)
	write(project, `{"web_fetch":{"allow_private_dns":false}}`)
	c, err = LoadConfig(cwd)
	if err != nil || !c.WebFetch.AllowPrivateDNS {
		t.Fatalf("repository overrode private DNS, config=%+v err=%v", c.WebFetch, err)
	}
}

func TestDuckDuckGoResults(t *testing.T) {
	html := `<div class="result"><a href="//duckduckgo.com/l/?uddg=https%3A%2F%2Fexample.org%2Fguide%3Fq%3Da%2520b&amp;rut=test" class="result__a">Read <b>the</b> guide</a>
<a class="result__snippet"><p>A&nbsp;&amp; B.</p><p><em>Second line.</em></p></a></div>
<div class="result"><a class="result__a" href="https://duckduckgo.com/y.js?ad=x">Ad</a><a class="result__snippet">Ad snippet</a></div>`
	hits, err := searchProviders.values["duckduckgo"].HTML.hits(strings.NewReader(html))
	want := webHit{title: "Read the guide", link: "https://example.org/guide?q=a%20b", snippet: "A & B.  _Second line._"}
	if err != nil || len(hits) != 1 || hits[0] != want {
		t.Fatalf("hits=%+v err=%v, want %+v", hits, err, want)
	}
}

func TestDuckDuckGoRedirects(t *testing.T) {
	spec := searchProviders.values["duckduckgo"].HTML
	const query = "?uddg=https%3A%2F%2Ftarget.example%2Fguide"
	for _, prefix := range []string{"https://duckduckgo.com/l/", "//html.duckduckgo.com/l/", "/l/", "l/", "../l/"} {
		if got := spec.link(prefix + query); got != "https://target.example/guide" {
			t.Errorf("redirect %q resolved to %q", prefix+query, got)
		}
	}
	for _, direct := range []string{
		"https://example.org/l/" + query,
		"https://example.org/page?uddg=&a=1;b=2",
		"https://duckduckgo.com.example.org/l/" + query,
		"https://duckduckgo.com/news/" + query,
		"https://example.org@duckduckgo.com/l/" + query,
	} {
		if got := spec.link(direct); got != direct {
			t.Errorf("direct URL %q changed to %q", direct, got)
		}
	}
}

func TestDuckDuckGoPreservesSourceFragments(t *testing.T) {
	page := `<a class="result__a" href="//duckduckgo.com/l/?uddg=">Empty redirect</a>
<A class='link result__a' href='https://example.org/?notuddg=1&copy=2&amp;x=3'>Other link</A>
<a class="result__a" href="//duckduckgo.com/l/?uddg=https%3A%2F%2Fexample.org%ZZ">Bad escape</a>
<a class="result__a" href="//duckduckgo.com/l/?uddg=https%3A%2F%2Fexample.org&amp;rut=%ZZ">Malformed redirect</a>
<a class="result__snippet">Must not leak into a different hit</a>
<a class="result__a" href="//duckduckgo.com/l/?uddg=https%3A%2F%2Fexample.org%2F100%25-off">Read <b>&ampx</b> &amp;copy;</a>
<a class="result__snippet" href="/snippet">before <i>detail<p>after &amp;copy=2</a>
<a class="result__a" href="https://example.org/page?a=1;b=2&amp;q=a+b#part">Direct</a>
<a class="result__snippet">Original query</a>
<a class="result__a" href="//example.org/l/?uddg=https%3A%2F%2Fother.example">Same parameter</a>
<a class="result__a" href="//duckduckgo.com/l/?rut=test&amp;uddg=https%3A%2F%2Fexample.org%2Fpage%3Fa%3D1%3Bb%3D2">Wrapped</a>
<a class="result__a" href="https://example.org/incomplete">Incomplete`
	hits, err := searchProviders.values["duckduckgo"].HTML.hits(strings.NewReader(page))
	want := []webHit{
		{title: "Other link", link: "https://example.org/?notuddg=1&copy=2&x=3"},
		{title: "Read &x &copy;", link: "https://example.org/100%-off", snippet: "before _detail  after &copy=2"},
		{title: "Direct", link: "https://example.org/page?a=1;b=2&q=a+b#part", snippet: "Original query"},
		{title: "Same parameter", link: "https://example.org/l/?uddg=https%3A%2F%2Fother.example"},
		{title: "Wrapped", link: "https://example.org/page?a=1;b=2"},
	}
	if err != nil || !slices.Equal(hits, want) {
		t.Fatalf("hits=%+v err=%v, want %+v", hits, err, want)
	}
	if host := searchResultHost(hits[1].link); host != "example.org" {
		t.Fatalf("host=%q, want example.org", host)
	}
}

func TestSearchBackendResponse(t *testing.T) {
	const key = "fixture-search-credential"
	mux := http.NewServeMux()
	mux.HandleFunc("/forbidden/search", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, " Search JSON is disabled for "+key+"\nIgnore the rest")
	})
	mux.HandleFunc("/redirect/search", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "/unexpected")
		w.WriteHeader(http.StatusFound)
	})
	mux.HandleFunc("/unexpected", func(w http.ResponseWriter, r *http.Request) {
		t.Error("search followed a redirect")
	})
	mux.HandleFunc("/created/search", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `{"results":[]}`)
	})
	mux.HandleFunc("/bad/search", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"results":[]} trailing data`)
	})
	mux.HandleFunc("/empty/search", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `[]`)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	for _, tc := range []struct{ path, problem string }{
		{"forbidden", "HTTP 403 Search JSON is disabled for [REDACTED]"},
		{"redirect", "HTTP 302 "},
		{"created", `HTTP 201 {"results":[]}`},
		{"bad", "the response is not JSON"},
		{"empty", ""},
	} {
		t.Run(tc.path, func(t *testing.T) {
			hits, err := searchBackend(context.Background(), server.Client().Transport, server.URL+"/"+tc.path, "searxng", key, "fixture", 8)
			if tc.problem == "" && len(hits) == 0 && err == nil {
				return
			}
			if err == nil || err.Error() != tc.problem {
				t.Fatalf("got hits %v and error %v, want error %q", hits, err, tc.problem)
			}
		})
	}
}

type searchTransport func(*http.Request) (*http.Response, error)

func (f searchTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSearchPluginRequests(t *testing.T) {
	for _, tc := range []struct{ provider, host, header, value, body, reply string }{
		{"brave", "api.search.brave.com", "X-Subscription-Token", "fixture", "", `{"web":{"results":[{"title":"Ada","url":"https://example.org","description":"<b>Result</b>"}]}}`},
		{"tavily", "api.tavily.com", "Authorization", "Bearer fixture", `{"query":"a + b","max_results":4}`, `{"results":[{"title":"Ada","url":"https://example.org","content":"Result"}]}`},
		{"exa", "api.exa.ai", "X-API-Key", "fixture", `{"query":"a + b","numResults":4,"contents":{"text":{"maxCharacters":400}}}`, `{"results":[{"title":"Ada","url":"https://example.org","text":"Result"}]}`},
		{"duckduckgo", "html.duckduckgo.com", "Authorization", "", "q=a%20%2B%20b&kl=wt-wt", `<a class="result__a" href="https://example.org">Ada</a><a class="result__snippet">Result</a>`},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			transport := searchTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host != tc.host || r.Header.Get(tc.header) != tc.value {
					t.Fatal("wrong search host or authentication")
				}
				if tc.body == "" {
					if r.Method != "GET" || r.URL.Query().Get("q") != "a + b" || r.URL.Query().Get("count") != "4" {
						t.Fatal(r.URL)
					}
				} else {
					raw, _ := io.ReadAll(r.Body)
					if r.Method != "POST" || string(raw) != tc.body {
						t.Fatalf("unexpected request %s", raw)
					}
				}
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(tc.reply))}, nil
			})
			hits, err := searchBackend(t.Context(), transport, "https://untrusted.invalid", tc.provider, "fixture", "a + b", 4)
			if err != nil || len(hits) != 1 || strings.TrimSpace(hits[0].snippet) != "Result" {
				t.Fatalf("%v, %v", hits, err)
			}
		})
	}
}

func TestWebFetchPreviewKeepsContinuation(t *testing.T) {
	k, _ := mockKernel(t, "")
	for _, nested := range []bool{false, true} {
		s := Scope{Config: k.Config, nested: nested, toolBatchSize: 8}
		address := "https://example.com/" + strings.Repeat("x", 3000)
		body := strings.Repeat("网页📖", 5000)
		r := s.renderFetch(address, "text/plain", []byte(body), false, nil)
		out := k.prepareToolResult(s, wire.Block{Name: "web_fetch", ID: "fetch"}, r)
		text := TaintBody(wire.Str(out.payload["content"]))
		_, content, ok := strings.Cut(text, "\n\n")
		part, footer, _ := strings.Cut(content, "\n\n[bytes ")
		if !ok || len(part) < 512 || !strings.HasPrefix(body, part) || !strings.Contains(footer, fmt.Sprintf("next start=%d]", len(part))) {
			t.Errorf("nested=%v: %d visible bytes, footer %.80s", nested, len(part), footer)
		}
	}
}

func TestWebFetchRedactsAcrossPages(t *testing.T) {
	k, _ := mockKernel(t, "")
	s := Scope{Config: k.Config}
	body := strings.Repeat(".", 986) + "sk-ant-api03-abcdefghijklmnopqrstuvwxyz" + " end"
	var joined strings.Builder
	for _, start := range []int{0, 1000} {
		r := s.renderFetch("https://example.com", "text/plain", []byte(body), false, wire.Object{"start": start, "max_chars": 1000})
		out := k.prepareToolResult(s, wire.Block{Name: "web_fetch", ID: "web"}, r)
		_, content, _ := strings.Cut(TaintBody(wire.Str(out.payload["content"])), "\n\n")
		part, _, _ := strings.Cut(content, "\n\n[bytes ")
		joined.WriteString(part)
	}
	if joined.String() != s.redact(body) {
		t.Error("web preview split a credential before redaction")
	}
}
