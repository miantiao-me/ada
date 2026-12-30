package ada

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSubscriptionPKCEBrowserExchange(t *testing.T) {
	post := make(chan url.Values, 1)
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/oauth2/token" || r.Method != http.MethodPost || r.ParseForm() != nil {
			t.Errorf("unexpected token request %s %s", r.Method, r.URL.Path)
		}
		post <- r.PostForm
		// Stop at the exchange so the test never saves a login.
		http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
	}))
	defer issuer.Close()
	cfg := Config{env: environment{
		"ADA_GROK_ISSUER":   issuer.URL,
		"ADA_NO_BROWSER":    "1",
		"ADA_KEYCHAIN_FILE": filepath.Join(t.TempDir(), "keys.json"),
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	reader, writer := io.Pipe()
	defer reader.Close()
	go func() { _ = writer.CloseWithError(SignIn(ctx, cfg, "grok", writer)) }()
	var auth url.Values
	lines := bufio.NewScanner(reader)
	for lines.Scan() {
		line := strings.TrimSpace(lines.Text())
		if !strings.HasPrefix(line, issuer.URL+"/oauth2/authorize?") {
			continue
		}
		u, err := url.Parse(line)
		if err != nil {
			t.Fatal(err)
		}
		auth = u.Query()
		callback := auth.Get("redirect_uri") + "?code=fixture&state=" + url.QueryEscape(auth.Get("state"))
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, callback, nil)
		if err != nil || req.URL.Hostname() != "127.0.0.1" {
			t.Fatal("expected a local browser redirect")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	if err := lines.Err(); err == nil || !strings.Contains(err.Error(), "token endpoint") || len(post) != 1 {
		t.Fatalf("expected a rejected token exchange, got %v", err)
	}
	form := <-post
	state, nonce, verifier := auth.Get("state"), auth.Get("nonce"), form.Get("code_verifier")
	for _, value := range []string{state, nonce, verifier} {
		if decoded, err := base64.RawURLEncoding.DecodeString(value); err != nil || len(decoded) != 32 {
			t.Fatal("expected 32 random bytes in unpadded base64url")
		}
	}
	if state == nonce || state == verifier || nonce == verifier || auth.Has("code_verifier") {
		t.Fatal("the state, nonce and verifier must be independent and the verifier private")
	}
	sum := sha256.Sum256([]byte(verifier))
	if auth.Get("code_challenge_method") != "S256" || auth.Get("code_challenge") != base64.RawURLEncoding.EncodeToString(sum[:]) || form.Get("code") != "fixture" || form.Get("redirect_uri") != auth.Get("redirect_uri") {
		t.Fatal("the token exchange did not match the browser authorization request")
	}
}
