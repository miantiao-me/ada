package ada

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/miantiao-me/ada/src/plane"
	"github.com/miantiao-me/ada/src/wire"
)

type WebFetchConfig struct {
	AllowPrivateDNS bool `json:"allow_private_dns"`
}

type WebSearchConfig struct {
	Provider string        `json:"provider"`
	URL      string        `json:"url"`
	APIKey   *PluginSecret `json:"api_key"`
}

func (c *WebFetchConfig) decodeConfig(data json.RawMessage, trusted bool) error {
	const message = `web_fetch must be {"allow_private_dns": true|false}`
	fields := configObject(data)
	if fields == nil {
		return errors.New(message)
	}
	switch flag := string(fields["allow_private_dns"]); flag {
	case "true", "false":
		if trusted {
			c.AllowPrivateDNS = flag == "true"
		}
	case "":
	default:
		return errors.New(message)
	}
	return nil
}

func (c *WebSearchConfig) decodeConfig(data json.RawMessage) error {
	const message = `web_search must be {"provider": brave|tavily|exa|searxng|duckduckgo, "url", "api_key": {"env"|"keychain": ...}} (searxng needs url)`
	fields := configObject(data)
	if fields == nil {
		return errors.New(message)
	}
	next := WebSearchConfig{
		Provider: configString(fields["provider"]),
		URL:      configString(fields["url"]),
	}
	switch next.Provider {
	case "", "auto", "brave", "tavily", "exa", "duckduckgo":
	case "searxng":
		if next.URL == "" {
			return errors.New(message)
		}
	default:
		return errors.New(message)
	}
	if raw := fields["api_key"]; raw != nil {
		ref := configObject(raw)
		if ref == nil {
			return errors.New(message)
		}
		next.APIKey = &PluginSecret{
			Env:      configString(ref["env"]),
			Keychain: configString(ref["keychain"]),
		}
	}
	*c = next
	return nil
}

var webTools = []wire.Tool{
	toolFields(tool("web_fetch", "Fetch a URL (http/https) and return its content: HTML as Markdown, text and JSON as-is, images as images. Long pages are paged: pass start to continue.", []string{"url"}, map[string]string{
		"url": "string", "start": "integer", "max_chars": "integer", "raw": "boolean",
	}), map[string]wire.Object{
		"start":     {"description": "character offset to continue from"},
		"max_chars": {"description": "default 40000"},
		"raw":       {"description": "return HTML source instead of Markdown"},
	}),
	toolFields(tool("web_search", "Search the web. Returns titles, URLs and snippets; use web_fetch to read a result.", []string{"query"}, map[string]string{
		"query": "string", "max_results": "integer", "allowed_domains": "array", "blocked_domains": "array",
	}), map[string]wire.Object{
		"max_results": {"description": "default 8, at most 20"},
	}),
}

const networkOff = "network access is off (network: false / --no-net)"
const webAgent = "Mozilla/5.0 (compatible; ada-agent; +https://github.com/miantiao-me/ada)"
const webBodyLimit = 10 << 20
const webRedirectLimit = 5

func domainMatch(host, base string) bool {
	host = normalizeHost(host)
	base = normalizeHost(strings.TrimPrefix(base, "*."))
	return base != "" && (host == base || strings.HasSuffix(host, "."+base))
}

func normalizeHost(host string) string {
	return strings.ToLower(strings.TrimRight(host, "."))
}

func localName(host string) bool {
	return domainMatch(host, "localhost") || strings.HasSuffix(host, ".local") ||
		strings.HasSuffix(host, ".internal") || host == "metadata.goog"
}

func publicIP(ip net.IP) bool {
	if !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	if v4 := ip.To4(); v4 != nil {
		return v4[0] != 0 && v4[0] != 127 &&
			!(v4[0] == 100 && v4[1] >= 64 && v4[1] < 128) &&
			!(v4[0] == 192 && v4[1] == 0 && v4[2] == 0) &&
			!(v4[0] == 198 && (v4[1] == 18 || v4[1] == 19)) &&
			v4[0] < 224
	}
	if v6 := ip.To16(); v6 != nil {
		switch {
		case bytes.Equal(v6[:12], []byte{0, 0x64, 0xff, 0x9b, 0, 0, 0, 0, 0, 0, 0, 0}),
			bytes.Equal(v6[:12], make([]byte, 12)):
			return publicIP(net.IP(v6[12:]))
		case v6[0] == 0x20 && v6[1] == 0x02:
			return publicIP(net.IP(v6[2:6]))
		}
	}
	return true
}

func webURL(raw string) (*url.URL, bool) {
	u, err := url.Parse(raw)
	return u, err == nil && u.Hostname() != "" && u.User == nil && (u.Scheme == "http" || u.Scheme == "https")
}

func (k *Kernel) webFetch(ctx context.Context, s Scope, input wire.Object) ToolResult {
	rawURL := strings.TrimSpace(wire.Str(input["url"]))
	if rawURL == "" {
		return failure(errors.New("url is required"))
	}
	if !strings.Contains(rawURL, ":") {
		rawURL = "https://" + rawURL
	}
	if !s.Config.Network {
		return failure(errors.New(networkOff))
	}
	u, ok := webURL(rawURL)
	if !ok {
		return failure(fmt.Errorf("not an http(s) URL: %s", rawURL))
	}
	host := normalizeHost(u.Hostname())
	if err := k.authorize(ctx, s, "web_fetch", host, "", "", true); err != nil {
		return failure(err)
	}
	rules := k.activeRules(s)
	transport := &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		host = normalizeHost(host)
		allowed := false
		for _, rule := range rules.Allow {
			if pattern, ok := strings.CutPrefix(rule, "web_fetch(domain:"); ok {
				if pattern, ok = strings.CutSuffix(pattern, ")"); ok && domainMatch(host, pattern) {
					allowed = true
					break
				}
			}
		}
		literal := net.ParseIP(host) != nil
		if localName(host) && !allowed {
			return nil, fmt.Errorf("%s is a local or private address", host)
		}
		ips, err := net.DefaultResolver.LookupIP(ctx, "ip", host)
		if err != nil {
			return nil, err
		}
		for _, ip := range ips {
			if ip.IsLinkLocalUnicast() {
				return nil, fmt.Errorf("%s is a local or private address", host)
			}
			proxyAddress := !literal && s.Config.WebFetch.AllowPrivateDNS &&
				(ip.IsPrivate() || ip.To4() != nil && !ip.IsLoopback() && !ip.IsUnspecified() && !ip.IsMulticast())
			if !publicIP(ip) && !allowed && !proxyAddress {
				if literal {
					return nil, fmt.Errorf("%s is a local or private address", host)
				}
				return nil, fmt.Errorf("%s resolves to a private address", host)
			}
		}
		// Dial the addresses that passed the policy check so the request cannot resolve a different target.
		var dialErr error
		for _, ip := range ips {
			conn, err := (&net.Dialer{}).DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return conn, nil
			}
			dialErr = err
		}
		if dialErr != nil {
			return nil, dialErr
		}
		return nil, errors.New("no address")
	}}
	if config := k.llm.transport.TLSClientConfig; config != nil {
		transport.TLSClientConfig = &tls.Config{RootCAs: config.RootCAs}
	}
	defer transport.CloseIdleConnections()
	requestCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for hops := 0; ; hops++ {
		address := u.String()
		req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, address, nil)
		if err != nil {
			return failure(err)
		}
		req.Header.Set("User-Agent", webAgent)
		req.Header.Set("Accept", "text/html,application/xhtml+xml,text/markdown,text/plain,application/json;q=0.9,image/*;q=0.8,*/*;q=0.5")
		req.Header.Set("Accept-Encoding", wire.WebAcceptEncoding)
		resp, err := transport.RoundTrip(req)
		if err == nil {
			err = wire.DecodeHTTPBody(resp, wire.WebAcceptEncoding)
			if err != nil {
				resp.Body.Close()
			}
		}
		if err != nil {
			if ctx.Err() != nil {
				return failure(errors.New("[cancelled]"))
			}
			return failure(fmt.Errorf("fetching %s failed: %w", address, err))
		}
		if resp.StatusCode < 300 || resp.StatusCode >= 400 {
			return readWebResponse(resp, address, input)
		}
		resp.Body.Close()
		location, _ := wire.LastHTTPHeader(resp.Header, "Location")
		if location == "" {
			return renderFetch(address, webContentType(resp.Header), nil, false, input)
		}
		if hops >= webRedirectLimit {
			return failure(fmt.Errorf("too many redirects (last: %s)", address))
		}
		next, err := u.Parse(location)
		if err != nil || next.Hostname() == "" || next.User != nil || (next.Scheme != "http" && next.Scheme != "https") {
			return failure(errors.New("redirect must use a public HTTP(S) URL"))
		}
		if nextHost := normalizeHost(next.Hostname()); nextHost != normalizeHost(u.Hostname()) {
			redirect := s
			redirect.toolCall.Input = wire.Object{"url": next.String()}
			if err := k.authorize(ctx, redirect, "web_fetch", nextHost, "", "", true); err != nil {
				return failure(err)
			}
		}
		u = next
	}
}

func readWebResponse(resp *http.Response, finalURL string, input wire.Object) ToolResult {
	defer func() { resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, webBodyLimit+1))
	if err != nil {
		if errors.Is(err, wire.ErrHTTPDecode) {
			return failure(fmt.Errorf("fetching %s failed: %w", finalURL, err))
		}
		return failure(err)
	}
	truncated := len(data) > webBodyLimit
	if truncated {
		data = data[:webBodyLimit]
	}
	if resp.StatusCode >= 400 {
		_, text := htmlToMarkdown(data, "")
		snippet := firstLine(strings.Trim(text, " \t\r\n"), 300)
		if snippet != "" {
			snippet = ": " + snippet
		}
		return failure(fmt.Errorf("HTTP %d from %s%s", resp.StatusCode, finalURL, snippet))
	}
	return renderFetch(finalURL, webContentType(resp.Header), data, truncated, input)
}

func webContentType(header http.Header) string {
	value, _ := wire.LastHTTPHeader(header, "Content-Type")
	return ASCIILower(mediaTypeEssence(value))
}

func renderFetch(finalURL, contentType string, data []byte, truncated bool, input wire.Object) ToolResult {
	header := "URL: " + finalURL + "\n"
	kind := attachmentType(data)
	switch kind {
	case "image/png", "image/jpeg", "image/gif", "image/webp", "application/pdf", "audio/wave", "audio/wav",
		"audio/mpeg", "audio/ogg", "audio/flac", "audio/mp4", "audio/aac", "audio/aiff":
		base, _ := url.Parse(finalURL)
		if kind == "audio/wave" {
			kind = "audio/wav"
		}
		b, err := AttachmentBytes(path.Base(base.Path), kind, data)
		if err != nil {
			return failure(fmt.Errorf("%s: %w", finalURL, err))
		}
		if b.Type == "text" {
			return failure(fmt.Errorf("%s: unsupported media", finalURL))
		}
		return ToolResult{
			Content: fmt.Sprintf("%s[%s %s, %d bytes]", header, kind, b.Type, len(data)),
			Media:   []wire.Block{b},
		}
	}
	if strings.HasPrefix(contentType, "image/") {
		return failure(fmt.Errorf("%s: not a PNG, JPEG, GIF or WebP image", finalURL))
	}
	isHTML := contentType == "text/html" || contentType == "application/xhtml+xml" ||
		contentType == "" && looksLikeHTML(data)
	textual := isHTML || strings.HasPrefix(contentType, "text/") ||
		strings.HasSuffix(contentType, "json") || strings.HasSuffix(contentType, "xml") ||
		strings.HasSuffix(contentType, "javascript") || strings.HasSuffix(contentType, "yaml") ||
		contentType == "" && bytes.IndexByte(data[:min(len(data), 8192)], 0) < 0
	if !textual {
		if contentType == "" {
			contentType = "unknown type"
		}
		return failure(fmt.Errorf("%s[binary content (%s, %d bytes) not shown]", header, contentType, len(data)))
	}
	text := string(data)
	if isHTML && input["raw"] != true {
		var title string
		title, text = htmlToMarkdown(data, finalURL)
		if title != "" {
			header += "Title: " + title + "\n"
		}
	}
	if !utf8.ValidString(text) {
		var valid strings.Builder
		for _, ch := range text {
			if ch != 0 {
				valid.WriteRune(ch)
			}
		}
		text = valid.String()
	}
	start := int(min(max(wire.IntOr(input["start"], 0), 0), int64(len(text))))
	for start < len(text) && !utf8.RuneStart(text[start]) {
		start++
	}
	limit := int(min(max(wire.IntOr(input["max_chars"], 40000), 1000), 200000))
	end := min(start+limit, len(text))
	for end < len(text) && !utf8.RuneStart(text[end]) {
		end--
	}
	var out strings.Builder
	out.WriteString(header + "\n" + text[start:end])
	if end < len(text) || start > 0 {
		fmt.Fprintf(&out, "\n\n[characters %d-%d of %d", start, end, len(text))
		if end < len(text) {
			out.WriteString("; call web_fetch again with start to read on")
		}
		out.WriteByte(']')
	}
	if truncated {
		out.WriteString("\n[the response was larger than 10 MB and was cut off]")
	}
	return ToolResult{Content: out.String()}
}

var searchKeys = []struct{ backend, env string }{
	{"brave", "BRAVE_API_KEY"}, {"tavily", "TAVILY_API_KEY"}, {"exa", "EXA_API_KEY"},
}

type webHit struct{ title, link, snippet string }

func (k *Kernel) webSearch(ctx context.Context, s Scope, input wire.Object) ToolResult {
	query := strings.Trim(wire.Str(input["query"]), " \t\r\n")
	if query == "" {
		return failure(errors.New("query is required"))
	}
	if !s.Config.Network {
		return failure(errors.New(networkOff))
	}
	if err := k.authorize(ctx, s, "web_search", query, "", "", true); err != nil {
		return failure(err)
	}
	limit := int(min(max(wire.IntOr(input["max_results"], 8), 1), 20))
	allowed, blocked := wire.Arr(input["allowed_domains"]), wire.Arr(input["blocked_domains"])
	var sites []string
	for _, d := range allowed {
		if host, ok := d.(string); ok {
			sites = append(sites, "site:"+host)
		}
	}
	q := query
	if len(sites) > 0 {
		q += " " + strings.Join(sites, " OR ")
	}
	cfg := s.Config.WebSearch
	backend, key := cfg.Provider, ""
	if cfg.APIKey != nil {
		ref := cfg.APIKey
		source := plane.SecretRef{Env: ref.Env, Keychain: ref.Keychain, Prefix: ref.Prefix}
		if source.Keychain != "" {
			source.Env = ""
		}
		key = s.Config.env.secretRef(source)
	}
	if backend == "" || backend == "auto" {
		backend = "duckduckgo"
		for _, item := range searchKeys {
			if value := s.Config.env.get(item.env); value != "" {
				backend, key = item.backend, value
				break
			}
		}
	} else if key == "" {
		for _, item := range searchKeys {
			if backend == item.backend {
				key = s.Config.env.get(item.env)
				if key == "" {
					return failure(fmt.Errorf("web_search provider %s needs an API key (set web_search.api_key in config, or its env var)", backend))
				}
				break
			}
		}
	}

	hits, err := searchBackend(ctx, k.llm.transport, cfg.URL, backend, key, q, min(limit*2, 20))
	if err != nil {
		if ctx.Err() != nil {
			return failure(errors.New("[cancelled]"))
		}
		return failure(fmt.Errorf("web_search (%s) failed: %w", backend, err))
	}
	matches := func(host string, domains []any) bool {
		return slices.ContainsFunc(domains, func(domain any) bool { return domainMatch(host, wire.Str(domain)) })
	}
	var out strings.Builder
	fmt.Fprintf(&out, "Results for \"%s\" (via %s):\n", query, backend)
	n := 0
	for _, hit := range hits {
		host := searchResultHost(hit.link)
		if host == "" || len(sites) != 0 && !matches(host, allowed) || matches(host, blocked) {
			continue
		}
		n++
		fmt.Fprintf(&out, "\n%d. %s\n   %s\n", n, firstLine(hit.title, 200), hit.link)
		if snippet := strings.Trim(hit.snippet, " \t\r\n"); snippet != "" {
			snippet = strings.Join(strings.FieldsFunc(snippet, func(r rune) bool {
				return strings.ContainsRune(" \t\r\n\v\f", r)
			}), " ")
			fmt.Fprintf(&out, "   %s\n", snippet[:utf8Cut(snippet, 400)])
		}
		if n == limit {
			break
		}
	}
	if n == 0 {
		return ToolResult{Content: fmt.Sprintf("No results for \"%s\" (via %s)", query, backend)}
	}
	return ToolResult{Content: out.String()}
}

func searchResultHost(link string) string {
	scheme, authority, ok := strings.Cut(link, "://")
	if !ok || strings.IndexFunc(link, func(r rune) bool { return r < ' ' || r == '\x7f' }) >= 0 {
		return ""
	}
	// Search results are displayed verbatim. Only the authority is used for domain filtering.
	if end := strings.IndexAny(authority, "/?#"); end >= 0 {
		authority = authority[:end]
	}
	u, ok := webURL(scheme + "://" + authority)
	if !ok {
		return ""
	}
	return u.Hostname()
}

func searchBackend(ctx context.Context, transport http.RoundTripper, base, backend, key, q string, limit int) ([]webHit, error) {
	method, endpoint, contentType := http.MethodGet, "", "application/json"
	payload := ""
	headers := http.Header{}
	headers.Set("User-Agent", "ada/"+Version)
	headers.Set("Accept-Encoding", wire.WebAcceptEncoding)
	query := strings.ReplaceAll(url.QueryEscape(q), "+", "%20")
	switch backend {
	case "searxng":
		endpoint = strings.TrimRight(base, "/") + "/search?q=" + query + "&format=json"
	case "brave":
		endpoint = fmt.Sprintf("https://api.search.brave.com/res/v1/web/search?q=%s&count=%d", query, limit)
		headers.Set("X-Subscription-Token", key)
		headers.Set("Accept", "application/json")
	case "tavily":
		endpoint, method = "https://api.tavily.com/search", http.MethodPost
		payload = wire.JSON(wire.Object{"query": q, "max_results": limit})
		headers.Set("Authorization", "Bearer "+key)
	case "exa":
		endpoint, method = "https://api.exa.ai/search", http.MethodPost
		payload = wire.JSON(wire.Object{"query": q, "numResults": limit, "contents": wire.Object{"text": wire.Object{"maxCharacters": 400}}})
		headers.Set("X-API-Key", key)
	case "duckduckgo":
		endpoint, method, contentType = "https://html.duckduckgo.com/html/", http.MethodPost, "application/x-www-form-urlencoded"
		payload = "q=" + query + "&kl=wt-wt"
		headers.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0 Safari/537.36")
	default:
		return nil, fmt.Errorf("unknown search backend %s", backend)
	}
	if _, ok := webURL(endpoint); !ok {
		return nil, errors.New("invalid search backend URL")
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, strings.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header = headers
	if payload != "" {
		req.Header.Set("Content-Type", contentType)
	}
	client := http.Client{Transport: transport, Timeout: 30 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New("search request failed")
	}
	defer func() { resp.Body.Close() }()
	if backend == "duckduckgo" && resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return nil, fmt.Errorf("HTTP %d ", resp.StatusCode)
	}
	if err := wire.DecodeHTTPBody(resp, wire.WebAcceptEncoding); err != nil {
		return nil, err
	}
	r := io.LimitReader(resp.Body, webBodyLimit)
	if backend == "duckduckgo" {
		return duckDuckGoHits(r)
	}
	body, err := io.ReadAll(r)
	if err != nil {
		if errors.Is(err, wire.ErrHTTPDecode) {
			return nil, err
		}
		return nil, errors.New("search response could not be read")
	}
	if resp.StatusCode != http.StatusOK {
		detail, _, _ := strings.Cut(strings.Trim(string(body), " \t\r\n"), "\n")
		if key != "" {
			detail = strings.ReplaceAll(detail, key, "[REDACTED]")
		}
		return nil, fmt.Errorf("HTTP %d %s", resp.StatusCode, firstLine(Redact(detail), 200))
	}
	var response any
	if err := json.Unmarshal(body, &response); err != nil {
		return nil, errors.New("the response is not JSON")
	}
	obj := wire.Obj(response)
	rows, snippetField := wire.Arr(obj["results"]), "content"
	switch backend {
	case "brave":
		rows, snippetField = wire.Arr(wire.Obj(obj["web"])["results"]), "description"
	case "exa":
		snippetField = "text"
	}
	hits := make([]webHit, 0, len(rows))
	for _, row := range rows {
		v := wire.Obj(row)
		snippet := wire.Str(v[snippetField])
		if backend == "brave" {
			snippet = searchHTML(snippet)
		}
		hits = append(hits, webHit{title: wire.Str(v["title"]), link: wire.Str(v["url"]), snippet: snippet})
	}
	return hits, nil
}

var searchHTMLReplacer = strings.NewReplacer("**", "", "\n", " ")

func searchHTML(text string) string {
	if !strings.Contains(text, "<") {
		return text
	}
	_, markdown := htmlToMarkdown([]byte(text), "")
	return searchHTMLReplacer.Replace(markdown)
}

func duckDuckGoHits(r io.Reader) ([]webHit, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	const resultClass = `class="result__a"`
	page := string(data)
	var hits []webHit
	start, scanned := -1, 0
	for offset := 0; offset < len(page); {
		at := strings.Index(page[offset:], resultClass)
		if at < 0 {
			break
		}
		at += offset
		if anchor := strings.LastIndex(page[scanned:at], "<a"); anchor >= 0 {
			start = scanned + anchor
		}
		scanned = at
		tagTail, body, hasTagEnd := strings.Cut(page[at:], ">")
		title, following, hasClose := strings.Cut(body, "</a>")
		if start < 0 || !hasTagEnd || !hasClose {
			break
		}
		offset = len(page) - len(following)
		_, rest, hasHref := strings.Cut(page[start:at+len(tagTail)], `href="`)
		href, _, hasQuote := strings.Cut(rest, `"`)
		if !hasHref || !hasQuote {
			continue
		}
		link := duckDuckGoLink(decodeHTMLReferences([]byte(href)))
		if !strings.HasPrefix(link, "http") || strings.Contains(link, "duckduckgo.com/y.js") {
			continue
		}
		// Use the original fragments so implicit HTML end tags and entity normalization
		// cannot change the title or associate a snippet with the wrong result.
		beforeNext, _, _ := strings.Cut(following, resultClass)
		snippet := ""
		if at := strings.Index(beforeNext, "result__snippet"); at >= 0 {
			_, body, hasStart := strings.Cut(following[at:], ">")
			if text, _, hasEnd := strings.Cut(body, "</a>"); hasStart && hasEnd {
				snippet = decodeHTMLReferences([]byte(searchHTML(text)))
			}
		}
		hits = append(hits, webHit{title: decodeHTMLReferences([]byte(searchHTML(title))), link: link, snippet: snippet})
	}
	return hits, nil
}

func duckDuckGoLink(link string) string {
	if _, wrapped, ok := strings.Cut(link, "uddg="); ok {
		target, _, _ := strings.Cut(wrapped, "&")
		var decoded strings.Builder
		for i := 0; i < len(target); i++ {
			ch := target[i]
			switch {
			case ch == '%' && i+2 < len(target):
				if octet, err := strconv.ParseUint(target[i+1:i+3], 16, 8); err == nil {
					ch = byte(octet)
					i += 2
				}
			case ch == '+':
				ch = ' '
			}
			decoded.WriteByte(ch)
		}
		link = decoded.String()
	}
	if strings.HasPrefix(link, "//") {
		link = "https:" + link
	}
	return link
}
