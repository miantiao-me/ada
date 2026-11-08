package ada

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/miantiao-me/ada/src/wire"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"github.com/zalando/go-keyring"
	"golang.org/x/oauth2"
)

type oauthRecord struct {
	Resource  string
	Config    oauth2.Config
	Token     oauth2.Token
	ExpiresAt int64  `json:"expires_at,omitempty"`
	Issuer    string `json:"issuer,omitempty"`
	// The advertised OAuth audience can differ from the configured MCP endpoint.
	Audience string `json:"audience,omitempty"`
}

func (r oauthRecord) tokenExpired(now time.Time) bool {
	token := r.Token
	return token.AccessToken == "" || !token.Expiry.IsZero() && token.Expiry.Unix()-now.Unix() <= 30
}

func (r oauthRecord) save(name string) (key, path string, err error) {
	r.ExpiresAt = 0
	if !r.Token.Expiry.IsZero() {
		r.ExpiresAt = r.Token.Expiry.Unix()
	}
	key = "mcp-oauth:" + name
	if raw, err := GetSecret(key); err == nil {
		var old oauthRecord
		if json.Unmarshal([]byte(raw), &old) == nil && old.Resource != r.Resource {
			key = mcpOAuthSecret(name, r.Resource)
		}
	}
	path, err = SaveSecret(key, wire.JSON(r))
	return key, path, err
}

func (r *oauthRecord) updateToken(token *oauth2.Token) (bool, error) {
	if !strings.EqualFold(token.Type(), "Bearer") {
		return false, errors.New("token endpoint returned a non-Bearer token")
	}
	changed := token.AccessToken != r.Token.AccessToken || token.RefreshToken != r.Token.RefreshToken || !token.Expiry.Equal(r.Token.Expiry)
	r.Token = *token
	scope, _ := token.Extra("scope").(string)
	if granted := strings.Fields(scope); len(granted) > 0 && !slices.Equal(granted, r.Config.Scopes) {
		r.Config.Scopes = granted
		changed = true
	}
	return changed, nil
}

func mcpOAuthSecret(name, resource string) string {
	return fmt.Sprintf("mcp-oauth:%s:%x", name, sha256.Sum256([]byte(resource)))
}

type savingOAuthToken struct {
	source oauth2.TokenSource
	record oauthRecord
	name   string
}

func (s *savingOAuthToken) Token() (*oauth2.Token, error) {
	token, err := s.source.Token()
	if err != nil {
		return nil, err
	}
	changed, err := s.record.updateToken(token)
	if err != nil {
		return nil, err
	}
	if changed {
		if _, _, err = s.record.save(s.name); err != nil {
			return nil, err
		}
	}
	return token, nil
}
func loadMCPOAuth(name, resource string) (oauthRecord, error) {
	var record oauthRecord
	if resource == "" {
		return record, keyring.ErrNotFound
	}
	for _, key := range []string{"mcp-oauth:" + name, mcpOAuthSecret(name, resource)} {
		raw, err := GetSecret(key)
		if errors.Is(err, keyring.ErrNotFound) {
			continue
		}
		if err != nil {
			return record, err
		}
		if err = json.Unmarshal([]byte(raw), &record); err != nil {
			return record, err
		}
		if record.Resource == resource {
			if !validMCPURL(record.Config.Endpoint.TokenURL) {
				return record, errors.New("stored MCP OAuth endpoint is invalid")
			}
			if record.ExpiresAt > 0 {
				record.Token.Expiry = time.Unix(record.ExpiresAt, 0)
			}
			return record, nil
		}
	}
	return oauthRecord{}, keyring.ErrNotFound
}

type mcpOAuthHandler struct {
	name, resource    string
	transport         http.RoundTripper
	redact            func(string) string
	proactive         atomic.Bool
	clientManaged     bool
	credentialHeaders bool
}

func (a *mcpOAuthHandler) TokenSource(ctx context.Context) (oauth2.TokenSource, error) {
	if a.clientManaged {
		return nil, nil
	}
	record, err := loadMCPOAuth(a.name, a.resource)
	if errors.Is(err, keyring.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if record.tokenExpired(time.Now()) && record.Token.RefreshToken != "" && a.proactive.CompareAndSwap(false, true) {
		if token, err := a.refresh(ctx, "", nil); err == nil {
			return oauth2.StaticTokenSource(token), nil
		}
	}
	// The resource server may still accept the existing access token.
	if record.Token.AccessToken != "" {
		return oauth2.StaticTokenSource(&record.Token), nil
	}
	return nil, nil
}

func (a *mcpOAuthHandler) refresh(ctx context.Context, rejected string, challenges []string) (*oauth2.Token, error) {
	unlock, err := lockLogin(ctx, fmt.Sprintf("mcp-%x", sha256.Sum256([]byte(a.name+"\x00"+a.resource))))
	if err != nil {
		return nil, err
	}
	defer unlock()
	record, err := loadMCPOAuth(a.name, a.resource)
	if err != nil {
		return nil, err
	}
	if record.Issuer != "" && len(challenges) != 0 {
		if issuer := a.discoverIssuer(ctx, challenges); issuer != "" && issuer != record.Issuer {
			return nil, mcpIssuerChanged{a.name, record.Issuer, issuer}
		}
	}
	prior := record.Token
	if rejected != "" && prior.AccessToken == rejected || record.tokenExpired(time.Now()) {
		prior.Expiry = time.Unix(1, 0)
	}
	client := &http.Client{Timeout: 30 * time.Second, Transport: mcpTokenTransport{resource: cmp.Or(record.Audience, a.resource), base: a.transport}, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	ctx = context.WithValue(ctx, oauth2.HTTPClient, client)
	source := savingOAuthToken{record.Config.TokenSource(ctx, &prior), record, a.name}
	return source.Token()
}

func (a *mcpOAuthHandler) discoverIssuer(ctx context.Context, challenges []string) string {
	resource, err := url.Parse(a.resource)
	if err != nil {
		return ""
	}
	const wellKnown = "/.well-known/oauth-protected-resource"
	client := &http.Client{
		Transport:     wire.HTTPTransport{Base: a.transport},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	lookup := func(metadataURL, expectedResource string) string {
		m, err := oauthex.GetProtectedResourceMetadata(ctx, metadataURL, expectedResource, client)
		if err == nil && len(m.AuthorizationServers) != 0 && validMCPURL(m.AuthorizationServers[0]) {
			return m.AuthorizationServers[0]
		}
		return ""
	}
	parsed, _ := oauthex.ParseWWWAuthenticate(challenges)
	for _, challenge := range parsed {
		hint := challenge.Params["resource_metadata"]
		if challenge.Scheme != "bearer" || hint == "" {
			continue
		}
		metadata, err := url.Parse(hint)
		// A background refresh should only contact the configured server for metadata.
		if err == nil && validMCPURL(hint) && metadata.Scheme == resource.Scheme && strings.EqualFold(metadata.Host, resource.Host) {
			if issuer := lookup(hint, a.resource); issuer != "" {
				return issuer
			}
		}
	}
	metadata := *resource
	metadata.Path = wellKnown + strings.TrimRight(resource.Path, "/")
	metadata.RawPath, metadata.Fragment = "", ""
	if issuer := lookup(metadata.String(), a.resource); issuer != "" {
		return issuer
	}
	metadata.Path = wellKnown
	resource.Path, resource.RawPath, resource.Fragment = "", "", ""
	return lookup(metadata.String(), resource.String())
}

func (a *mcpOAuthHandler) Authorize(ctx context.Context, req *http.Request, res *http.Response) error {
	defer res.Body.Close()
	login := mcpLoginRequired{a.name}
	if res.StatusCode == http.StatusForbidden {
		challenges, _ := oauthex.ParseWWWAuthenticate(res.Header.Values("WWW-Authenticate"))
		for _, challenge := range challenges {
			if challenge.Scheme == "bearer" && challenge.Params["error"] == "insufficient_scope" {
				scope := challenge.Params["scope"]
				record, _ := loadMCPOAuth(a.name, a.resource)
				merged := mergeScopes(record.Config.Scopes, strings.Fields(scope))
				if len(merged) == 0 {
					return mcpForbidden(fmt.Sprintf("MCP server %s requires additional OAuth permissions (HTTP 403 insufficient_scope): run `ada mcp login %s`", a.name, a.name))
				}
				detail := ""
				description := challenge.Params["error_description"]
				if a.redact != nil {
					description = a.redact(description)
				}
				if description = firstLine(description, 200); description != "" {
					detail = " (" + description + ")"
				}
				return mcpForbidden(fmt.Sprintf("MCP server %s requires additional OAuth scope %q%s: run `ada mcp login %s --scope %q`", a.name, scope, detail, a.name, strings.Join(merged, " ")))
			}
		}
		body, _ := io.ReadAll(io.LimitReader(res.Body, 32<<10))
		detail := strings.Trim(string(body), " \t\r\n")
		if a.redact != nil {
			detail = a.redact(detail)
		}
		detail, _, _ = strings.Cut(detail, "\n")
		if detail == "" {
			return mcpForbidden("HTTP 403")
		}
		return mcpForbidden("HTTP 403: " + detail[:min(len(detail), 300)])
	}
	rejected, _ := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
	if a.clientManaged || rejected == "" {
		if a.credentialHeaders {
			return mcpHeadersRejected{a.name}
		}
		return login
	}
	if _, err := a.refresh(ctx, rejected, res.Header.Values("WWW-Authenticate")); err != nil {
		if changed, ok := errors.AsType[mcpIssuerChanged](err); ok {
			return changed
		}
		return login
	}
	return nil
}

type mcpLoginRequired struct{ name string }

func (e mcpLoginRequired) Error() string {
	return fmt.Sprintf("MCP server %s needs authorization: run `ada mcp login %s`", e.name, e.name)
}

type mcpHeadersRejected struct{ name string }

func (e mcpHeadersRejected) Error() string {
	return fmt.Sprintf("MCP server %s rejected its credentials (HTTP 401); check the headers in mcp.json", e.name)
}

type mcpIssuerChanged struct{ name, previous, current string }

func (e mcpIssuerChanged) Error() string {
	return fmt.Sprintf("MCP server %s switched authorization server to %s (was %s); run `ada mcp login %s`", e.name, e.current, e.previous, e.name)
}

type mcpForbidden string

func (e mcpForbidden) Error() string { return string(e) }

func mergeScopes(groups ...[]string) []string {
	var scopes []string
	for _, group := range groups {
		for _, scope := range group {
			if !slices.Contains(scopes, scope) {
				scopes = append(scopes, scope)
			}
		}
	}
	return scopes
}

// CIMD clients are public clients. Send the client ID in the form before the
// first token exchange, since an authorization code can only be used once.
type mcpTokenTransport struct {
	resource, publicID string
	base               http.RoundTripper
}

type mcpLoginOAuthTransport struct {
	mcpTokenTransport
	metadata atomic.Pointer[oauthex.AuthServerMeta]
	issuer   string
	abort    context.CancelCauseFunc
}

func (t *mcpLoginOAuthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	res, err := t.mcpTokenTransport.RoundTrip(req)
	if err != nil || req.Method != http.MethodGet || res.StatusCode != http.StatusOK {
		return res, err
	}
	path := req.URL.Path
	if !strings.HasPrefix(path, "/.well-known/oauth-authorization-server") &&
		!strings.HasPrefix(path, "/.well-known/openid-configuration") && !strings.HasSuffix(path, "/.well-known/openid-configuration") {
		return res, nil
	}
	if contentType, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type")); contentType != "application/json" {
		return res, nil
	}
	// The SDK validates this document before using its authorization and token endpoints.
	data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		_ = res.Body.Close()
		return nil, err
	}
	res.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(data), res.Body), res.Body}
	var metadata oauthex.AuthServerMeta
	if json.NewDecoder(bytes.NewReader(data)).Decode(&metadata) == nil && validMCPURL(metadata.Issuer) &&
		metadata.AuthorizationEndpoint != "" && metadata.TokenEndpoint != "" {
		if err := t.checkIssuer(metadata.Issuer); err != nil {
			_ = res.Body.Close()
			return nil, err
		}
		t.metadata.Store(&metadata)
	}
	return res, nil
}

func (t *mcpLoginOAuthTransport) checkIssuer(issuer string) error {
	if t.issuer == "" || issuer == t.issuer {
		return nil
	}
	err := fmt.Errorf("authorization server issuer changed to %s, expected %s; update oauth.issuer before logging in", issuer, t.issuer)
	t.abort(err)
	return err
}

type mcpLoginTransport struct {
	endpoint string
	headers  http.Header
	base     http.RoundTripper
}

func (t mcpLoginTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// Resource credentials belong on the MCP request, including its initial probe.
	if req.URL.String() == t.endpoint && len(t.headers) != 0 {
		req = req.Clone(req.Context())
		for name, values := range t.headers {
			if !strings.EqualFold(name, "Authorization") || req.Header.Get("Authorization") == "" {
				req.Header[http.CanonicalHeaderKey(name)] = slices.Clone(values)
			}
		}
	}
	return (wire.HTTPTransport{Base: t.base}).RoundTrip(req)
}

func (t mcpTokenTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	id, secret, ok := req.BasicAuth()
	id, _ = url.QueryUnescape(id)
	cimd := ok && id != "" && id == t.publicID && secret == ""
	if (!cimd && t.resource == "") || req.Method != http.MethodPost ||
		req.GetBody == nil || req.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
		return (wire.HTTPTransport{Base: t.base}).RoundTrip(req)
	}
	defer req.Body.Close()
	b, err := io.ReadAll(io.LimitReader(req.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	form, err := url.ParseQuery(string(b))
	if err != nil {
		return nil, err
	}
	if cimd {
		form.Set("client_id", id)
	}
	if t.resource != "" && form.Get("grant_type") == "refresh_token" {
		form.Set("resource", t.resource)
	}
	body := form.Encode()
	retry := req.Clone(req.Context())
	if cimd {
		retry.Header.Del("Authorization")
	}
	retry.Body = io.NopCloser(strings.NewReader(body))
	retry.ContentLength = int64(len(body))
	retry.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(body)), nil }
	return (wire.HTTPTransport{Base: t.base}).RoundTrip(retry)
}

func authorizationCallbackError(query url.Values, state, issuer string, requireIssuer bool) error {
	switch {
	case subtle.ConstantTimeCompare([]byte(query.Get("state")), []byte(state)) != 1:
		return errors.New("the authorization redirect carried the wrong state (possible CSRF); try again")
	case issuer != "" && query.Get("iss") != "" && query.Get("iss") != issuer:
		return errors.New("the authorization response issuer (iss) did not match the expected authorization server")
	case requireIssuer && query.Get("iss") == "":
		return errors.New("the authorization response omitted the required iss parameter (RFC 9207)")
	case query.Get("error") != "" || query.Get("code") == "":
		reason := cmp.Or(query.Get("error"), "no code")
		if description := query.Get("error_description"); description != "" {
			reason += ": " + description
		}
		return fmt.Errorf("authorization denied: %s", reason)
	}
	return nil
}

func writeAuthorizationPage(w http.ResponseWriter, err error) {
	status, body := http.StatusOK, "<!doctype html><title>ada</title><p>ada is authorized. You can close this window.</p>\n"
	if err != nil {
		status, body = http.StatusBadRequest, "<!doctype html><title>ada</title><p>Authorization failed. See the terminal.</p>\n"
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.Header().Set("Connection", "close")
	w.WriteHeader(status)
	fmt.Fprint(w, body)
	// The terminal can close the listener as soon as it receives the outcome.
	_ = http.NewResponseController(w).Flush()
}

func (k *Kernel) MCPLogin(ctx context.Context, name string, scopes []string, out io.Writer) error {
	server, ok := k.mcpSource(Scope{Session: Session{CWD: k.CWD}}, name)
	if !ok {
		return fmt.Errorf("no MCP server named %q", name)
	}
	c := server.Config
	if c.URL == "" {
		return fmt.Errorf("%s is a stdio server; only HTTP servers use OAuth", name)
	}
	if !validMCPURL(c.URL) {
		return errors.New("MCP requires HTTPS outside loopback")
	}
	if !k.Config.Network {
		return errors.New("network disabled")
	}
	env := k.Config.env
	headers, err := server.resolveHeaders(env)
	if err != nil {
		return err
	}
	var clientSecret string
	if c.OAuth.ClientSecret != nil {
		clientSecret, err = env.resolveMCPRef(name, *c.OAuth.ClientSecret)
		if err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Minute)
	defer cancel()
	loginCtx, finishLogin := context.WithCancelCause(ctx)
	defer finishLogin(nil)
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(c.OAuth.RedirectPort)))
	if err != nil {
		return err
	}
	defer ln.Close()
	redirect := "http://" + ln.Addr().String() + "/callback"
	type response struct {
		result auth.AuthorizationResult
		err    error
	}
	type redirectRequest struct {
		state, issuer string
		requireIssuer bool
		replies       chan response
	}
	var pending atomic.Pointer[redirectRequest]
	mux := http.NewServeMux()
	mux.HandleFunc("GET /callback", func(w http.ResponseWriter, r *http.Request) {
		request := pending.Swap(nil)
		if request == nil {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		reply := response{
			result: auth.AuthorizationResult{Code: q.Get("code"), State: q.Get("state"), Iss: q.Get("iss")},
			err:    authorizationCallbackError(q, request.state, request.issuer, request.requireIssuer),
		}
		writeAuthorizationPage(w, reply.err)
		request.replies <- reply
	})
	callbackServer := http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	defer callbackServer.Close()
	go func() { _ = callbackServer.Serve(ln) }()
	prior, _ := loadMCPOAuth(name, c.URL)
	var storedKey, storedPath string
	var audience atomic.Pointer[string]
	oauthTransport := &mcpLoginOAuthTransport{
		mcpTokenTransport: mcpTokenTransport{base: k.llm.transport},
		issuer:            c.OAuth.Issuer,
		abort:             finishLogin,
	}
	httpClient := &http.Client{Timeout: 30 * time.Second, Transport: oauthTransport}
	cfg := auth.AuthorizationCodeHandlerConfig{
		Client:                httpClient,
		RedirectURL:           redirect,
		RequestRefreshToken:   true,
		AcceptUnadvertisedIss: true,
		ScopeFilter: func(discovered []string) []string {
			if len(c.OAuth.Scopes) != 0 {
				discovered = c.OAuth.Scopes
			}
			if len(scopes) == 0 {
				return discovered
			}
			if m := oauthTransport.metadata.Load(); prior.Issuer == "" || m != nil && prior.Issuer == m.Issuer {
				return mergeScopes(prior.Config.Scopes, discovered, scopes)
			}
			return mergeScopes(discovered, scopes)
		},
		AuthorizationCodeFetcher: func(ctx context.Context, a *auth.AuthorizationArgs) (*auth.AuthorizationResult, error) {
			u, err := url.Parse(a.URL)
			if err != nil || !validMCPURL(a.URL) {
				return nil, errors.New("invalid MCP authorization URL")
			}
			query := u.Query()
			if resources := query["resource"]; len(resources) != 0 {
				audience.Store(&resources[len(resources)-1])
			}
			request := &redirectRequest{state: query.Get("state"), replies: make(chan response, 1)}
			if m := oauthTransport.metadata.Load(); m != nil {
				request.issuer = m.Issuer
				request.requireIssuer = m.AuthorizationResponseIssParameterSupported
			} else {
				endpoint := *u
				endpoint.RawQuery, endpoint.ForceQuery = "", false
				request.issuer, _ = strings.CutSuffix(endpoint.String(), "/authorize")
				if err := oauthTransport.checkIssuer(request.issuer); err != nil {
					return nil, err
				}
			}
			pending.Store(request)
			defer pending.CompareAndSwap(request, nil)
			fmt.Fprintf(out, "Open this URL to authorize ada for MCP server %s:\n\n  %s\n\nWaiting for the browser to redirect to %s ...\n", name, u, redirect)
			if env.get("ADA_NO_BROWSER") == "" {
				openBrowser(u.String())
			}
			timer := time.NewTimer(5 * time.Minute)
			defer timer.Stop()
			var failure error
			select {
			case reply := <-request.replies:
				if reply.err == nil {
					return &reply.result, nil
				}
				failure = reply.err
			case <-timer.C:
				failure = errors.New("timed out waiting for the authorization redirect")
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			// Stop the SDK from trying legacy initialize after the user has answered.
			finishLogin(failure)
			return nil, failure
		},
		NewTokenSource: func(ctx context.Context, cfg *oauth2.Config, token *oauth2.Token) (oauth2.TokenSource, error) {
			if !validMCPURL(cfg.Endpoint.TokenURL) {
				return nil, errors.New("invalid MCP token endpoint")
			}
			if cfg.ClientID == c.OAuth.ClientMetadataURL {
				cfg.Endpoint.AuthStyle = oauth2.AuthStyleInParams
			}
			record := oauthRecord{Resource: c.URL, Config: *cfg}
			if m := oauthTransport.metadata.Load(); m != nil && m.AuthorizationEndpoint == cfg.Endpoint.AuthURL && m.TokenEndpoint == cfg.Endpoint.TokenURL {
				record.Issuer = m.Issuer
			} else if issuer, ok := strings.CutSuffix(cfg.Endpoint.AuthURL, "/authorize"); ok && cfg.Endpoint.TokenURL == issuer+"/token" {
				record.Issuer = issuer
			}
			if resource := audience.Load(); resource != nil && *resource != c.URL {
				record.Audience = *resource
			}
			if _, err := record.updateToken(token); err != nil {
				finishLogin(err)
				return nil, err
			}
			key, path, err := record.save(name)
			if err != nil {
				return nil, err
			}
			storedKey, storedPath = key, path
			return &savingOAuthToken{cfg.TokenSource(ctx, token), record, name}, nil
		},
	}
	if c.OAuth.ClientID != "" {
		cfg.PreregisteredClient = &oauthex.ClientCredentials{ClientID: c.OAuth.ClientID, Issuer: c.OAuth.Issuer}
		if clientSecret != "" {
			cfg.PreregisteredClient.ClientSecretAuth = &oauthex.ClientSecretAuth{ClientSecret: clientSecret}
		}
	} else if strings.HasPrefix(c.OAuth.ClientMetadataURL, "https://") {
		cfg.ClientIDMetadataDocumentConfig = &auth.ClientIDMetadataDocumentConfig{URL: c.OAuth.ClientMetadataURL}
		oauthTransport.publicID = c.OAuth.ClientMetadataURL
	}
	cfg.DynamicClientRegistrationConfig = &auth.DynamicClientRegistrationConfig{Metadata: &oauthex.ClientRegistrationMetadata{
		ClientName: "Ada", RedirectURIs: []string{redirect}, TokenEndpointAuthMethod: "none", GrantTypes: []string{"authorization_code", "refresh_token"}, ResponseTypes: []string{"code"}, ApplicationType: "native",
	}}
	handler, err := auth.NewAuthorizationCodeHandler(&cfg)
	if err != nil {
		return err
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "ada", Version: Version}, nil)
	probeClient := &http.Client{Transport: mcpLoginTransport{endpoint: c.URL, headers: headers, base: k.llm.transport}}
	session, err := client.Connect(loginCtx, &mcp.StreamableClientTransport{
		Endpoint: c.URL, OAuthHandler: handler, HTTPClient: probeClient,
	}, nil)
	if err != nil {
		cause := context.Cause(loginCtx)
		callbackFailed := cause != nil && ctx.Err() == nil
		if callbackFailed {
			err = cause
		}
		message := env.mcpRedactor(name, server.rpcServer)(err.Error())
		if clientSecret != "" {
			message = strings.ReplaceAll(message, clientSecret, "[REDACTED:client_secret]")
		}
		message = Redact(message)
		if callbackFailed {
			return errors.New(message)
		}
		if message != err.Error() {
			return fmt.Errorf("MCP authorization failed: %s", message)
		}
		return fmt.Errorf("MCP authorization failed: %w", err)
	}
	defer session.Close()
	if storedKey == "" {
		return errors.New("the MCP server did not request OAuth authorization")
	}
	_ = k.Store.DropMCPCatalog(server.catalogPrefix(k.CWD))
	fmt.Fprintf(out, "Logged in to %s; tokens are stored in %s as %s.\n", name, cmp.Or(storedPath, "the OS keychain"), storedKey)
	return nil
}

func (k *Kernel) MCPLogout(name string) (bool, error) {
	server, ok := k.mcpSource(Scope{Session: Session{CWD: k.CWD}}, name)
	resource := server.Config.URL
	key := "mcp-oauth:" + name
	keys := []string{key}
	if resource != "" {
		keys = append(keys, mcpOAuthSecret(name, resource))
	}
	var removed bool
	for _, item := range keys {
		raw, err := GetSecret(item)
		if errors.Is(err, keyring.ErrNotFound) {
			continue
		}
		if err != nil {
			return removed, err
		}
		var r oauthRecord
		if ok && item == key && json.Unmarshal([]byte(raw), &r) == nil && r.Resource != resource {
			continue
		}
		if err := SetSecret(item, ""); err != nil {
			return removed, err
		}
		removed = true
	}
	if removed && ok {
		_ = k.Store.DropMCPCatalog(server.catalogPrefix(k.CWD))
	}
	return removed, nil
}
