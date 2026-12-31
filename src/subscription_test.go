package ada

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zalando/go-keyring"
)

func TestGrokDeviceSignInFinishesThePollStartedBeforeExpiry(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		wantErr error
	}{
		{"authorized", http.StatusOK, `{"access_token":"fixture-access","expires_in":3600}`, nil},
		{"still pending", http.StatusBadRequest, `{"error":"authorization_pending"}`, errDeviceCodeExpired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const origin = "http://127.0.0.1:1"
				dir := t.TempDir()
				env := environment{
					"ADA_KEYCHAIN_FILE": filepath.Join(dir, "keys.json"),
					"ADA_GROK_ISSUER":   origin,
					"XDG_CACHE_HOME":    dir,
				}
				var polls atomic.Int32
				var replies sync.WaitGroup
				defer replies.Wait()
				started := time.Now()
				transport := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
					client, server := net.Pipe()
					replies.Go(func() {
						defer server.Close()
						req, err := http.ReadRequest(bufio.NewReader(server))
						if err != nil {
							t.Errorf("read request: %v", err)
							return
						}
						_, _ = io.Copy(io.Discard, req.Body)
						_ = req.Body.Close()
						status := http.StatusOK
						var body string
						switch req.URL.Path {
						case "/oauth2/device/code":
							body = `{"device_code":"fixture-device","user_code":"FIXTURE","interval":59,"expires_in":60}`
						case "/oauth2/token":
							if polls.Add(1) != 1 || time.Since(started) >= time.Minute {
								t.Error("poll started after the device code expired")
							}
							time.Sleep(2 * time.Second)
							status, body = tc.status, tc.body
						case "/models":
							body = `{"data":[{"id":"fixture-model"}]}`
						default:
							t.Errorf("unexpected fixture request: %s", req.URL.Path)
							status = http.StatusNotFound
						}
						response := http.Response{StatusCode: status, ProtoMajor: 1, ProtoMinor: 1,
							Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)), Close: true}
						_ = response.Write(server)
					})
					return client, nil
				}}
				previous := http.DefaultTransport
				http.DefaultTransport = transport
				t.Cleanup(func() { http.DefaultTransport = previous })
				cfg := Config{env: env, Providers: map[string]Provider{"grok": {BaseURL: origin}}}
				if err := SignInDevice(t.Context(), cfg, "grok", io.Discard); !errors.Is(err, tc.wantErr) {
					t.Fatalf("sign-in error = %v, want %v", err, tc.wantErr)
				}
				login, err := env.loadLogin("grok")
				if tc.wantErr == nil && (err != nil || login.Access != "fixture-access") ||
					tc.wantErr != nil && !errors.Is(err, keyring.ErrNotFound) {
					t.Fatalf("unexpected login state, read error: %v", err)
				}
			})
		})
	}
}

func TestDeviceSignInPreservesSavedLoginOnInvalidReplies(t *testing.T) {
	const prior = `{"access_token":"saved-access","refresh_token":"saved-refresh","account_id":"fixture-account"}`
	const start = `{"device_auth_id":"fixture-device","user_code":"FIXTURE","interval":1}`
	const poll = `{"authorization_code":"fixture-auth-code","code_verifier":"fixture-auth-verifier"}`
	for _, tc := range []struct {
		name, provider, start, poll, exchange, message string
		polls, exchanges                               int32
		startStatus                                    int
	}{
		{
			name: "duplicate Codex device ID", provider: "codex",
			start:   `{"device_auth_id":"first","device_auth_id":"second","user_code":"FIXTURE"}`,
			message: "the device authorization endpoint returned no device_auth_id or user_code",
		},
		{
			name: "empty primary Codex code", provider: "codex",
			start:   `{"device_auth_id":"fixture-device","user_code":"","usercode":"FIXTURE"}`,
			message: "the device authorization endpoint returned no device_auth_id or user_code",
		},
		{
			name: "duplicate Codex authorization code", provider: "codex", start: start, polls: 1,
			poll:    `{"authorization_code":"first","authorization_code":"second","code_verifier":"fixture-auth-verifier"}`,
			message: "the device authorization endpoint returned no authorization_code or code_verifier",
		},
		{
			name: "duplicate Grok device code", provider: "grok",
			start:   `{"device_code":"first","device_code":"second","user_code":"FIXTURE"}`,
			message: "the device authorization endpoint returned no device_code",
		},
		{
			name: "rejected code exchange", provider: "codex", start: start, poll: poll, polls: 1, exchanges: 1,
			exchange: `{"error":{"code":"invalid_grant","message":"Fixture rejected fixture-auth-verifier"}}`,
			message:  "token endpoint: invalid_grant: Fixture rejected [REDACTED:oauth]",
		},
		{
			name: "plain text code exchange failure", provider: "codex", start: start, poll: poll, polls: 1, exchanges: 1,
			exchange: "\nGateway rejected fixture-auth-verifier\r\nBackend trace\n",
			message:  "token endpoint: HTTP 400: Gateway rejected [REDACTED:oauth]",
		},
		{
			name: "plain text device start failure", provider: "grok", startStatus: http.StatusBadGateway,
			start:   "Gateway unavailable in this workspace.\nBackend trace\n",
			message: "token endpoint: HTTP 502: Gateway unavailable in this workspace.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := environment{
				"ADA_KEYCHAIN_FILE": filepath.Join(t.TempDir(), "keys.json"),
				"XDG_CACHE_HOME":    t.TempDir(),
			}
			if _, err := env.saveSecret("login:"+tc.provider, prior); err != nil {
				t.Fatal(err)
			}
			var polls, exchanges atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Accept") != "application/json" || r.Header.Get("User-Agent") != "ada/"+Version {
					t.Errorf("%s did not identify an Ada JSON request", r.URL.Path)
				}
				switch r.URL.Path {
				case "/api/accounts/deviceauth/usercode", "/oauth2/device/code":
					if tc.startStatus != 0 {
						w.WriteHeader(tc.startStatus)
					}
					_, _ = w.Write([]byte(tc.start))
				case "/api/accounts/deviceauth/token", "/oauth2/token":
					polls.Add(1)
					_, _ = w.Write([]byte(tc.poll))
				case "/oauth/token":
					exchanges.Add(1)
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(tc.exchange))
				default:
					t.Errorf("unexpected device sign-in request %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			env["ADA_"+strings.ToUpper(tc.provider)+"_ISSUER"] = server.URL
			var out bytes.Buffer
			err := SignInDevice(t.Context(), Config{env: env}, tc.provider, &out)
			if err == nil || err.Error() != tc.message {
				t.Fatalf("device sign-in error = %v, want %q", err, tc.message)
			}
			if polls.Load() != tc.polls || exchanges.Load() != tc.exchanges {
				t.Fatalf("device sign-in sent %d polls and %d token exchanges", polls.Load(), exchanges.Load())
			}
			if saved, err := env.getSecret("login:" + tc.provider); err != nil || saved != prior {
				t.Fatalf("failed device sign-in changed the stored login, read error: %v", err)
			}
		})
	}
}

func TestStoredSubscriptionLoginUsesUsableFields(t *testing.T) {
	claims := []byte(`{"https://api.openai.com/auth":{"chatgpt_account_id":"from-claim","chatgpt_plan_type":"pro"}}`)
	access := "header." + base64.RawURLEncoding.EncodeToString(claims) + ".signature"
	for _, tc := range []struct {
		name, data string
		account    string
		err        error
	}{
		{"missing account", `{"access_token":"` + access + `","refresh_token":[],"email":false,"expires_at":1.9}`, "", errMissingAccount},
		{"stored account", `{"access_token":"` + access + `","account_id":"stored","expires_at":1.9}`, "stored", nil},
		{"wrong key case", `{"ACCESS_TOKEN":"` + access + `"}`, "", keyring.ErrNotFound},
		{"malformed JSON", `{broken`, "", keyring.ErrNotFound},
		{"non-object JSON", `["fixture-token"]`, "", keyring.ErrNotFound},
		{"duplicate key", `{"access_token":"fixture-one","access_token":"fixture-two"}`, "", keyring.ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, _ := json.Marshal(tc.data)
			reader := secretReader{items: map[string]json.RawMessage{"login:codex": data}, fileOnly: true}
			login, err := reader.loadLogin("codex")
			if !errors.Is(err, tc.err) {
				t.Fatalf("load login: %v, want %v", err, tc.err)
			}
			if tc.err == nil && (login.Access != access || login.Refresh != "" || login.Email != "" || login.Account != tc.account || login.Plan != "" || login.Expires != 1) {
				t.Fatalf("unexpected login fields: %+v", login)
			}
		})
	}
}

func TestSubscriptionRefreshSavesOnlyAValidTokenResponse(t *testing.T) {
	const prior = `{"access_token":"old-access","refresh_token":"old-refresh","account_id":"fixture-account","expires_at":1}`
	const refreshed = `{"access_token":"new-access","expires_in":600.9,"refresh_token":[],"id_token":42}`
	for _, tc := range []struct {
		name, response string
		valid          bool
	}{
		{"mixed optional fields", refreshed, true},
		{"trailing data", refreshed + ` {}`, false},
		{"duplicate access token", `{"access_token":"first","access_token":"second"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/oauth/token" || r.FormValue("refresh_token") != "old-refresh" {
					t.Errorf("unexpected refresh request %s %s", r.Method, r.URL.Path)
				}
				_, _ = w.Write([]byte(tc.response))
			}))
			defer srv.Close()
			t.Setenv("ADA_CODEX_ISSUER", srv.URL)
			t.Setenv("ADA_KEYCHAIN_FILE", filepath.Join(t.TempDir(), "keys.json"))
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			if err := SetSecret("login:codex", prior); err != nil {
				t.Fatal(err)
			}
			start := time.Now().Unix()
			login, err := environment(nil).subscriptionToken(t.Context(), "codex", "")
			if !tc.valid {
				if !errors.Is(err, errNoSubscriptionAccessToken) {
					t.Fatalf("refresh error = %v", err)
				}
				if saved, err := GetSecret("login:codex"); err != nil || saved != prior {
					t.Fatalf("an invalid response replaced the previous login, read error: %v", err)
				}
				return
			}
			if err != nil || login.Access != "new-access" || login.Refresh != "old-refresh" || login.Account != "fixture-account" || login.Expires < start+600 || login.Expires > time.Now().Unix()+600 {
				t.Fatalf("unexpected refreshed login: %+v, %v", login, err)
			}
			if saved, err := environment(nil).loadLogin("codex"); err != nil || saved != login {
				t.Fatalf("refreshed login was not saved, read error: %v", err)
			}
		})
	}
}

func TestSubscriptionSignInAndRefreshWithoutCatalogDirectory(t *testing.T) {
	previous := systemKeychain
	systemKeychain.get = func(string, string) (string, error) { return "", keyring.ErrNotFound }
	systemKeychain.set = func(string, string, string) error { return keyring.ErrNotFound }
	t.Cleanup(func() { systemKeychain = previous })
	dir := t.TempDir()
	cache := filepath.Join(dir, "blocked-cache")
	if err := os.WriteFile(cache, []byte("cache unavailable"), 0600); err != nil {
		t.Fatal(err)
	}
	var refreshes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			io.WriteString(w, `{"models":[{"slug":"fixture-model"}]}`)
		case "/oauth/token":
			if r.FormValue("refresh_token") != "old-refresh" {
				t.Error("refresh did not use the saved credentials")
			}
			refreshes.Add(1)
			io.WriteString(w, `{"access_token":"new-access","refresh_token":"new-refresh","expires_in":3600}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	env := environment{"XDG_DATA_HOME": dir, "XDG_CACHE_HOME": cache, "ADA_CODEX_ISSUER": server.URL}
	cfg := Config{env: env, Providers: map[string]Provider{"codex": {BaseURL: server.URL}}}
	initial := Login{Access: "old-access", Refresh: "old-refresh", Account: "fixture-account"}
	if err := finishSignIn(t.Context(), cfg, "codex", initial, io.Discard, nil); err != nil {
		t.Fatalf("sign-in with a blocked cache: %v", err)
	}
	if login, err := env.loadLogin("codex"); err != nil || login != initial {
		t.Fatalf("sign-in was not saved: %v", err)
	}
	login, err := env.subscriptionToken(t.Context(), "codex", initial.Access)
	if err != nil || login.Access != "new-access" || login.Refresh != "new-refresh" || refreshes.Load() != 1 {
		t.Fatalf("refresh with a blocked cache: %v (%d refreshes)", err, refreshes.Load())
	}
	if saved, err := env.loadLogin("codex"); err != nil || saved != login {
		t.Fatalf("refreshed sign-in was not saved: %v", err)
	}
}

func TestSubscriptionRefreshSharesExplicitCredentialFileAcrossCaches(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var grants atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("refresh_token") != "old-refresh" {
			t.Error("unexpected refresh token")
		}
		if grants.Add(1) != 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		close(started)
		<-release
		_, _ = w.Write([]byte(`{"access_token":"fresh-access","refresh_token":"fresh-refresh","expires_in":3600}`))
	}))
	defer srv.Close()
	keychain := filepath.Join(t.TempDir(), "keys.json")
	first := environment{"ADA_KEYCHAIN_FILE": keychain, "ADA_CODEX_ISSUER": srv.URL, "XDG_CACHE_HOME": t.TempDir()}
	second := environment{"ADA_KEYCHAIN_FILE": keychain, "ADA_CODEX_ISSUER": srv.URL, "XDG_CACHE_HOME": t.TempDir()}
	if _, err := first.saveSecret("login:codex", `{"access_token":"old-access","refresh_token":"old-refresh","account_id":"fixture-account","expires_at":1}`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	firstResult := make(chan error, 1)
	go func() {
		_, err := first.subscriptionToken(ctx, "codex", "")
		firstResult <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		close(release)
		t.Fatal("the first request did not start")
	}
	wait, stop := context.WithTimeout(ctx, 200*time.Millisecond)
	_, pendingErr := second.subscriptionToken(wait, "codex", "")
	stop()
	close(release)
	if err := <-firstResult; err != nil {
		t.Fatal(err)
	}
	if !errors.Is(pendingErr, context.DeadlineExceeded) || grants.Load() != 1 {
		t.Fatalf("a second caller refreshed before the first finished: %d requests, error %v", grants.Load(), pendingErr)
	}
	if login, err := second.subscriptionToken(ctx, "codex", ""); err != nil || login.Access != "fresh-access" || login.Refresh != "fresh-refresh" || grants.Load() != 1 {
		t.Fatalf("second caller did not reuse the refreshed sign-in: %d requests, error %v", grants.Load(), err)
	}
}
