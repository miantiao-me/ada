package ada

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/miantiao-me/ada/src/wire"
)

const (
	maxPluginFetchBody    = 8 << 20
	maxPluginFetchTimeout = 120 * time.Second
	pluginSecretStart     = "{{secret:"
)

type pluginFetchResult struct {
	URL      string                `json:"url"`
	Status   int                   `json:"status"`
	OK       bool                  `json:"ok"`
	Headers  orderedObject[string] `json:"headers"`
	Body     string                `json:"body"`
	Encoding string                `json:"encoding,omitempty"`
}

type pluginFetchRequest struct {
	raw, method, body string
	hasBody           bool
	target            *url.URL
	headers           []pluginFetchHeader
	timeout           time.Duration
}

type pluginFetchHeader struct{ name, value string }

func preparePluginFetch(network bool, cfg PluginConfig, raw string, opts wire.Object) (*pluginFetchRequest, error) {
	if !network {
		return nil, errors.New("network access is off (config: network)")
	}
	_, authority, _ := strings.Cut(raw, "://")
	if i := strings.IndexAny(authority, "/?#"); i >= 0 {
		authority = authority[:i]
	}
	if strings.Contains(authority, pluginSecretStart) {
		return nil, errors.New("a secret cannot change the URL's host")
	}
	target, ok := webURL(raw)
	if !ok {
		return nil, errors.New("ada.fetch takes an http(s) URL")
	}
	host := strings.ToLower(target.Hostname())
	allowed := false
	for _, pattern := range cfg.Net {
		pattern = strings.ToLower(strings.TrimPrefix(pattern, "*."))
		if host == pattern || strings.HasSuffix(host, "."+pattern) {
			allowed = true
			break
		}
	}
	if !allowed {
		return nil, fmt.Errorf("plugin %s may not fetch %s: add it to plugins.%s.net in your config.json", cfg.name, host, cfg.name)
	}

	method, hasMethod := opts["method"].(string)
	if !hasMethod {
		method = http.MethodGet
	}
	body, hasBody := opts["body"].(string)
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, "QUERY":
	case http.MethodGet, http.MethodHead, http.MethodDelete, http.MethodOptions:
		if hasBody {
			return nil, fmt.Errorf("a %s request cannot have a body", method)
		}
	case http.MethodConnect, http.MethodTrace:
		return nil, errors.New("unsupported method")
	default:
		return nil, fmt.Errorf("unsupported method %q", method)
	}
	var headers []pluginFetchHeader
	for _, entry := range wire.Arr(opts["headers"]) {
		pair := wire.Arr(entry)
		if len(pair) != 2 {
			continue
		}
		name, nameOK := pair[0].(string)
		text, ok := pair[1].(string)
		if !nameOK || !ok {
			continue
		}
		if strings.ContainsAny(name, "\r\n:") || strings.ContainsAny(text, "\r\n") {
			return nil, errors.New("header names and values cannot contain line breaks")
		}
		name = http.CanonicalHeaderKey(name)
		switch name {
		case "Host", "Content-Length", "Transfer-Encoding", "Connection":
			continue
		case "Content-Type":
			if !hasBody {
				continue
			}
		}
		headers = append(headers, pluginFetchHeader{name, text})
	}
	ms, ok := wire.Float(opts["timeout_ms"])
	if !ok {
		ms = 30_000
	}
	return &pluginFetchRequest{
		raw: raw, target: target, method: method, body: body, hasBody: hasBody, headers: headers,
		timeout: time.Duration(min(max(ms, 1000), float64(maxPluginFetchTimeout.Milliseconds()))) * time.Millisecond,
	}, nil
}

func (env environment) pluginFetch(ctx context.Context, transport *pluginHTTPTransport, cfg PluginConfig, request *pluginFetchRequest) (*pluginFetchResult, error) {
	secrets := pluginFetchSecrets{env: env, config: cfg, values: map[string]string{}}
	address, err := secrets.fill(request.raw)
	if err != nil {
		return nil, err
	}
	resolved, ok := webURL(address)
	if !ok || resolved.Scheme != request.target.Scheme || resolved.Host != request.target.Host {
		return nil, errors.New("invalid plugin URL after expanding a secret")
	}
	var payload io.Reader
	if request.hasBody {
		body, err := secrets.fill(request.body)
		if err != nil {
			return nil, err
		}
		payload = strings.NewReader(body)
	}

	ctx, cancel := context.WithTimeout(ctx, request.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, request.method, resolved.String(), payload)
	if err != nil {
		return nil, errors.New("invalid plugin request")
	}
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Encoding", wire.DefaultAcceptEncoding)
	req.Header.Set("Connection", "keep-alive")
	req.Header.Set("User-Agent", "ada/"+Version)
	if request.hasBody {
		req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	}
	for _, header := range request.headers {
		text, err := secrets.fill(header.value)
		if err != nil {
			return nil, err
		}
		if strings.ContainsAny(text, "\r\n") {
			return nil, errors.New("a secret value contains a line break")
		}
		switch header.name {
		case "Accept", "Authorization", "Content-Type":
			req.Header.Set(header.name, text)
		case "User-Agent":
			// Request.Write handles the canonical key itself and emits only its
			// first value. Additional fields follow it in the regular headers.
			req.Header["user-agent"] = append(req.Header["user-agent"], text)
		default:
			req.Header.Add(header.name, text)
		}
	}

	res, headers, err := transport.roundTrip(req)
	if err != nil {
		return nil, pluginFetchError(err, request.timeout)
	}
	defer func() { res.Body.Close() }()
	if res.StatusCode == http.StatusNoContent {
		// A 204 ends at the response head, even if it declares an encoding.
		_, err = wire.HTTPContentEncoding(res.Header)
	} else {
		err = wire.DecodeModelHTTPBody(res)
	}
	if err != nil {
		return nil, pluginFetchError(err, request.timeout)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, maxPluginFetchBody+1))
	if err != nil && !(res.ContentLength >= 0 && errors.Is(err, io.ErrUnexpectedEOF)) {
		return nil, pluginFetchError(err, request.timeout)
	}
	if len(data) > maxPluginFetchBody {
		return nil, errors.New("response body too large")
	}
	redact := strings.NewReplacer(secrets.replacements...).Replace
	for name, value := range headers.values {
		headers.values[name] = redact(value)
	}
	text := redact(string(data))
	result := &pluginFetchResult{
		URL: request.raw, Status: res.StatusCode, OK: res.StatusCode >= 200 && res.StatusCode < 300,
		Headers: headers, Body: text,
	}
	if !utf8.ValidString(text) {
		result.Body = base64.StdEncoding.EncodeToString([]byte(text))
		result.Encoding = "base64"
	}
	return result, nil
}

func pluginFetchError(err error, timeout time.Duration) error {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("timed out after %ds", (timeout+time.Second-1)/time.Second)
	case errors.Is(err, context.Canceled):
		return errors.New("cancelled")
	case errors.Is(err, wire.ErrHTTPDecode), errors.Is(err, wire.ErrHTTPEncoding), errors.Is(err, wire.ErrHTTPHeaders):
		return fmt.Errorf("network error: %w", err)
	case errors.Is(err, errProxyAuthentication):
		return errProxyAuthentication
	default:
		for _, failure := range []error{errPluginTLS, errPluginHeadTruncated, errPluginHeadOversize} {
			if errors.Is(err, failure) {
				return fmt.Errorf("network error: %w", failure)
			}
		}
		if proxy, ok := errors.AsType[pluginProxyConnectError](err); ok {
			return proxy
		}
		if name := wire.DNSNotFoundErrorName(err); name != "" {
			return errors.New("network error: " + name)
		}
		if name := wire.NetworkErrorName(err); name != "" {
			return errors.New("network error: " + name)
		}
		return errors.New("plugin request failed")
	}
}

type pluginFetchSecrets struct {
	env          environment
	config       PluginConfig
	values       map[string]string
	replacements []string
}

func (s *pluginFetchSecrets) fill(text string) (string, error) {
	prefix, rest, found := strings.Cut(text, pluginSecretStart)
	if !found {
		return text, nil
	}
	var filled strings.Builder
	for found {
		filled.WriteString(prefix)
		name, tail, closed := strings.Cut(rest, "}}")
		if !closed {
			return "", errors.New("unterminated {{secret:...}} placeholder")
		}
		ref, ok := s.config.Secrets[name]
		if !ok {
			return "", fmt.Errorf("plugin %s has no secret %q (set plugins.%s.secrets.%s in your config.json)", s.config.name, name, s.config.name, name)
		}
		value, loaded := s.values[name]
		if !loaded {
			if ref.Env != "" {
				value = s.env.get(ref.Env)
				if value == "" {
					return "", fmt.Errorf("secret %s: environment variable %s is not set", name, ref.Env)
				}
			} else {
				value, _ = s.env.getSecret(ref.Keychain)
				if value == "" {
					return "", fmt.Errorf("secret %s: keychain item %q not found", name, ref.Keychain)
				}
			}
			s.values[name] = value
			s.replacements = append(s.replacements, value, "[REDACTED:"+s.config.name+"."+name+"]")
		}
		filled.WriteString(ref.Prefix)
		filled.WriteString(value)
		prefix, rest, found = strings.Cut(tail, pluginSecretStart)
	}
	filled.WriteString(prefix)
	return filled.String(), nil
}
