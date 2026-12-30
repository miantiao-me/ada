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
	"strings"
	"time"
	"unicode/utf8"

	"github.com/miantiao-me/ada/plugins"
	"github.com/miantiao-me/ada/src/plane"
	"github.com/miantiao-me/ada/src/wire"
	"golang.org/x/net/html"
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
	message := "web_search must be {\"provider\": " + strings.Join(searchProviders.order, "|") + ", \"url\", \"api_key\": {\"env\"|\"keychain\": ...}}"
	for _, id := range searchProviders.order {
		if searchProviders.values[id].URL == "" {
			message += " (" + id + " needs url)"
		}
	}
	fields := configObject(data)
	if fields == nil {
		return errors.New(message)
	}
	next := WebSearchConfig{
		Provider: configString(fields["provider"]),
		URL:      configString(fields["url"]),
	}
	if next.Provider != "" && next.Provider != "auto" {
		spec, ok := searchProviders.values[next.Provider]
		if !ok || (spec.URL == "" && next.URL == "") {
			return errors.New(message)
		}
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
			return s.readWebResponse(resp, address, input)
		}
		resp.Body.Close()
		location, _ := wire.LastHTTPHeader(resp.Header, "Location")
		if location == "" {
			return s.renderFetch(address, webContentType(resp.Header), nil, false, input)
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

func (s Scope) readWebResponse(resp *http.Response, finalURL string, input wire.Object) ToolResult {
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
	return s.renderFetch(finalURL, webContentType(resp.Header), data, truncated, input)
}

func webContentType(header http.Header) string {
	value, _ := wire.LastHTTPHeader(header, "Content-Type")
	return ASCIILower(mediaTypeEssence(value))
}

func (s Scope) renderFetch(finalURL, contentType string, data []byte, truncated bool, input wire.Object) ToolResult {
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
	var text string
	if isHTML && input["raw"] != true {
		var title string
		if input["article"] == true && !truncated {
			title, text = articleMarkdown(data, finalURL)
		}
		if text == "" {
			title, text = htmlToMarkdown(data, finalURL)
		}
		if title != "" {
			header += "Title: " + title + "\n"
		}
	} else {
		text = string(data)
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
	// Page the redacted text so credentials cannot straddle two previews.
	header, text = s.redact(header), s.redact(text)
	start := int(min(max(wire.IntOr(input["start"], 0), 0), int64(len(text))))
	for start < len(text) && !utf8.RuneStart(text[start]) {
		start++
	}
	limit := int(min(max(wire.IntOr(input["max_chars"], 40000), 1000), 200000))
	// Keep room for the body and continuation even with long URLs or HTML titles.
	budget := s.previewLimit()
	const cutoff = "\n[the response was larger than 10 MB and was cut off]"
	available := budget - 64
	if truncated {
		available -= len(cutoff)
	}
	if cap := min(budget/3, available/2); len(header) > cap {
		header = header[:utf8Cut(header, cap-4)] + "…\n"
	}
	limit = min(limit, available-len(header))
	end := min(start+limit, len(text))
	for end < len(text) && !utf8.RuneStart(text[end]) {
		end--
	}
	var out strings.Builder
	out.WriteString(header + "\n" + text[start:end])
	if end < len(text) || start > 0 {
		fmt.Fprintf(&out, "\n\n[bytes %d-%d of %d", start, end, len(text))
		if end < len(text) {
			fmt.Fprintf(&out, ", next start=%d", end)
		}
		out.WriteByte(']')
	}
	if truncated {
		out.WriteString(cutoff)
	}
	return ToolResult{Content: out.String()}
}

type htmlResults struct {
	Anchor, Snippet, Exclude             string
	Redirect, RedirectHost, RedirectPath string
}

type searchProvider struct {
	URL, Env, KeyHeader, Prefix, Wrapper, Snippet string
	Headers                                       map[string]string
	Markup                                        bool
	HTML                                          *htmlResults
}

var searchProviders = func() (backends orderedObject[searchProvider]) {
	plugins.Load("tools/web.json", &backends)
	return
}()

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
	limit := wire.Int(input["max_results"])
	q := wire.Str(input["search_query"])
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
		for _, id := range searchProviders.order {
			spec := searchProviders.values[id]
			if spec.Env == "" {
				if spec.URL != "" {
					backend, key = id, ""
					break
				}
				continue
			}
			if value := s.Config.env.get(spec.Env); value != "" {
				backend, key = id, value
				break
			}
		}
	} else if variable := searchProviders.values[backend].Env; key == "" && variable != "" {
		key = s.Config.env.get(variable)
		if key == "" {
			return failure(fmt.Errorf("web_search provider %s needs an API key (set web_search.api_key in config, or its env var)", backend))
		}
	}

	hits, err := searchBackend(ctx, k.llm.transport, cfg.URL, backend, key, q, min(limit*2, 20))
	if err != nil {
		if ctx.Err() != nil {
			return failure(errors.New("[cancelled]"))
		}
		return failure(fmt.Errorf("web_search (%s) failed: %w", backend, err))
	}
	results := make([]wire.Object, 0, len(hits))
	for _, hit := range hits {
		host := searchResultHost(hit.link)
		if host == "" {
			continue
		}
		results = append(results, wire.Object{"host": normalizeHost(host), "title": firstLine(hit.title, 200), "link": hit.link, "snippet": firstLine(strings.Join(strings.FieldsFunc(hit.snippet, func(r rune) bool { return strings.ContainsRune(" \t\r\n\v\f", r) }), " "), 400)})
	}
	raw, err := official().byName["web_search"].module.Call("http.results", wire.JSON(wire.Object{"query": query, "backend": backend, "hits": results, "input": input}))
	if err != nil {
		return failure(err)
	}
	var content string
	if err := json.Unmarshal([]byte(raw), &content); err != nil {
		return failure(err)
	}
	return ToolResult{Content: content}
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
	spec, ok := searchProviders.values[backend]
	if !ok {
		return nil, fmt.Errorf("unknown search backend %s", backend)
	}
	raw, err := official().byName["web_search"].module.Call("http.query", wire.JSON(wire.Object{
		"backend": backend, "query": q, "escaped": strings.ReplaceAll(url.QueryEscape(q), "+", "%20"), "limit": limit,
	}))
	if err != nil {
		return nil, err
	}
	var plan struct {
		Path, Form string
		Body       json.RawMessage
	}
	if err := json.Unmarshal([]byte(raw), &plan); err != nil {
		return nil, err
	}
	endpoint := spec.URL
	if endpoint == "" {
		endpoint = strings.TrimRight(base, "/")
	}
	endpoint += plan.Path
	headers := http.Header{}
	headers.Set("User-Agent", "ada/"+Version)
	headers.Set("Accept-Encoding", wire.WebAcceptEncoding)
	for k, v := range spec.Headers {
		headers.Set(k, v)
	}
	if spec.KeyHeader != "" {
		headers.Set(spec.KeyHeader, spec.Prefix+key)
	}
	method, payload, contentType := http.MethodGet, "", "application/json"
	if plan.Form != "" {
		method, payload, contentType = http.MethodPost, plan.Form, "application/x-www-form-urlencoded"
	}
	if len(plan.Body) > 0 {
		method, payload = http.MethodPost, string(plan.Body)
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
	if spec.HTML != nil && resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return nil, fmt.Errorf("HTTP %d ", resp.StatusCode)
	}
	if err := wire.DecodeHTTPBody(resp, wire.WebAcceptEncoding); err != nil {
		return nil, err
	}
	r := io.LimitReader(resp.Body, webBodyLimit)
	if spec.HTML != nil {
		return spec.HTML.hits(r)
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
	if spec.Wrapper != "" {
		obj = wire.Obj(obj[spec.Wrapper])
	}
	rows := wire.Arr(obj["results"])
	hits := make([]webHit, 0, len(rows))
	for _, row := range rows {
		v := wire.Obj(row)
		snippet := wire.Str(v[spec.Snippet])
		if spec.Markup {
			snippet = searchHTML(snippet)
		}
		hits = append(hits, webHit{title: wire.Str(v["title"]), link: wire.Str(v["url"]), snippet: snippet})
	}
	return hits, nil
}

var searchHTMLReplacer = strings.NewReplacer("**", "", "\n", " ")

func searchHTML(text string) string {
	if !strings.ContainsAny(text, "<&") {
		return text
	}
	_, markdown := htmlToMarkdown([]byte(text), "")
	return searchHTMLReplacer.Replace(markdown)
}

func (spec htmlResults) hits(r io.Reader) ([]webHit, error) {
	tokens := html.NewTokenizer(r)
	var hits []webHit
	var pending *webHit
	for kind := tokens.Next(); kind != html.ErrorToken; kind = tokens.Next() {
		if kind != html.StartTagToken {
			continue
		}
		name, more := tokens.TagName()
		if string(name) != "a" {
			continue
		}
		attrs := readHTMLAttrs(tokens, more)
		classes := strings.Fields(attrs["class"])
		switch {
		case slices.Contains(classes, spec.Anchor):
			pending = nil
			link := spec.link(attrs["href"])
			if !strings.HasPrefix(link, "http") || spec.Exclude != "" && strings.Contains(link, spec.Exclude) {
				continue
			}
			if title, ok := searchAnchorText(tokens); ok {
				hits = append(hits, webHit{title: title, link: link})
				pending = &hits[len(hits)-1]
			}
		case pending != nil && slices.Contains(classes, spec.Snippet):
			pending.snippet, _ = searchAnchorText(tokens)
			pending = nil
		}
	}
	if err := tokens.Err(); err != io.EOF {
		return nil, err
	}
	return hits, nil
}

func searchAnchorText(tokens *html.Tokenizer) (string, bool) {
	var body strings.Builder
	for kind := tokens.Next(); kind != html.ErrorToken; kind = tokens.Next() {
		if kind == html.EndTagToken {
			if name, _ := tokens.TagName(); string(name) == "a" {
				return searchHTML(body.String()), true
			}
		}
		body.Write(tokens.Raw())
	}
	return "", false
}

func (spec htmlResults) isRedirect(u *url.URL) bool {
	if u.User != nil || u.Scheme != "" && u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	if u.Host == "" {
		return !u.IsAbs() && path.Clean("/"+u.EscapedPath()) == spec.RedirectPath
	}
	return domainMatch(u.Hostname(), spec.RedirectHost) && strings.TrimSuffix(u.EscapedPath(), "/") == spec.RedirectPath
}

func (spec htmlResults) link(link string) string {
	u, err := url.Parse(link)
	if err != nil {
		return ""
	}
	// A direct result's query is opaque. It can contain semicolons or a
	// parameter with the same name as the search engine's redirect target.
	if spec.Redirect != "" && spec.isRedirect(u) {
		query, err := url.ParseQuery(u.RawQuery)
		if err != nil {
			return ""
		}
		if query.Has(spec.Redirect) {
			link = query.Get(spec.Redirect)
		}
	}
	if strings.HasPrefix(link, "//") {
		link = "https:" + link
	}
	return link
}
