package ada

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

func TestSubscriptionRequestsUseConfiguredEndpointAndLogin(t *testing.T) {
	previous := systemKeychain
	t.Cleanup(func() { systemKeychain = previous })
	for _, provider := range []string{"codex", "grok"} {
		t.Run(provider, func(t *testing.T) {
			service, account := nativeSecretKey("login:" + provider)
			systemKeychain.get = func(s, a string) (string, error) {
				if s == service && a == account {
					return `{"access_token":"fixture-login","account_id":"fixture-account"}`, nil
				}
				t.Errorf("unexpected keychain lookup %s/%s for %s subscription", s, a, provider)
				return "unrelated-api-key", nil
			}
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && (r.Header.Get("Accept") != "application/json" || r.Header.Get("User-Agent") != "ada/"+Version) {
					t.Errorf("%s did not identify an Ada JSON request", r.URL.Path)
				}
				if r.Header.Get("Authorization") != "Bearer fixture-login" {
					t.Errorf("%s did not use the subscription login", r.URL.Path)
					w.WriteHeader(http.StatusForbidden)
					return
				}
				switch r.URL.Path {
				case "/models":
					io.WriteString(w, `{"models":[{"slug":"fixture"}],"data":[{"id":"fixture"}]}`)
				case "/wham/usage":
					io.WriteString(w, `{"plan_type":"pro"}`)
				case "/responses":
					w.Header().Set("Content-Type", "text/event-stream")
					io.WriteString(w, `data: {"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"msg_fixture","content":[{"type":"output_text","text":"Answered."}]}}

data: {"type":"response.completed","response":{"status":"completed"}}

`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer backend.Close()
			cfg := Config{
				env: environment{
					"XDG_DATA_HOME": t.TempDir(), "XDG_CACHE_HOME": t.TempDir(),
					strings.ToUpper(provider) + "_BASE_URL": backend.URL + "/legacy-env",
				},
				Providers: map[string]Provider{provider: {
					BaseURL: backend.URL,
					APIKey:  wire.Object{"keychain": "fixture-unused-provider-key"},
				}},
			}
			if endpoint := ModelDetails((Config{env: cfg.env}).WithModelCatalog(), provider+"/fixture").BaseURL; endpoint != providers[provider].BaseURL {
				t.Errorf("subscription endpoint without config = %q, want %q", endpoint, providers[provider].BaseURL)
			}
			llm, err := newLLM(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer llm.transport.CloseIdleConnections()
			prompt := wire.Message{Role: "user", Content: []wire.Block{{Type: "text", Text: "Send a subscription reply."}}}
			result, err := llm.Complete(t.Context(), cfg, provider+"/fixture", "", wire.Request{Messages: []wire.Message{prompt}}, nil)
			if err != nil || len(result.Content) != 1 || result.Content[0].Text != "Answered." {
				t.Fatalf("subscription prompt = %+v, %v", result, err)
			}
			if models, err := fetchSubscriptionModels(t.Context(), cfg, provider); err != nil || !slices.Equal(models, []string{"fixture"}) {
				t.Fatalf("subscription models = %v, %v", models, err)
			}
			if provider == "codex" {
				if usage, _, err := subscriptionUsage(t.Context(), cfg, provider); err != nil || usage["plan_type"] != "pro" {
					t.Fatalf("subscription usage = %v, %v", usage, err)
				}
			}
		})
	}
}

func TestSubscriptionReportsUnavailableBackend(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	baseURL := "http://" + listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	env := environment{
		"ADA_KEYCHAIN_FILE": filepath.Join(t.TempDir(), "keys.json"),
		"ADA_CODEX_ISSUER":  baseURL,
		"ADA_GROK_ISSUER":   baseURL,
		"XDG_CACHE_HOME":    t.TempDir(),
		"NO_PROXY":          "127.0.0.1",
	}
	cfg := Config{env: env, Providers: map[string]Provider{
		"codex": {BaseURL: baseURL + "/codex"},
		"grok":  {BaseURL: baseURL + "/grok"},
	}}
	client, err := newLLM(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer client.transport.CloseIdleConnections()

	const refused = "network error: ConnectionRefused"
	saveLogin := func(t *testing.T, name string, expires int64) {
		t.Helper()
		login := Login{Access: "fixture-access", Refresh: "fixture-refresh", Account: "fixture-account", Expires: expires}
		if _, err := env.saveSecret("login:"+name, wire.JSON(login)); err != nil {
			t.Fatal(err)
		}
	}
	saveLogin(t, "codex", 0)
	if _, _, err := subscriptionUsage(t.Context(), cfg, "codex"); err == nil || err.Error() != refused {
		t.Errorf("usage error = %v, want %q", err, refused)
	}

	for _, name := range subscriptionNames {
		t.Run(name, func(t *testing.T) {
			if IsGatewayLogin(name) {
				if err := SignInGateway(t.Context(), cfg, name, baseURL, "fixture", io.Discard); err == nil || err.Error() != refused {
					t.Errorf("gateway sign-in error = %v, want %q", err, refused)
				}
				return
			}
			endpoint := "token endpoint"
			if name == "codex" {
				endpoint = "device authorization endpoint"
			}
			want := endpoint + ": " + refused
			if err := SignInDevice(t.Context(), cfg, name, io.Discard); err == nil || err.Error() != want {
				t.Errorf("device sign-in error = %v, want %q", err, want)
			}
			saveLogin(t, name, 1)
			want = "token endpoint: " + refused
			if _, err := client.Complete(t.Context(), cfg, name+"/fixture", "", wire.Request{}, nil); err == nil || err.Error() != want {
				t.Errorf("refresh error = %v, want %q", err, want)
			}
		})
	}
}

func TestSubscriptionEndpointFailureReportsBackendDetail(t *testing.T) {
	const token = "fixture-subscription-access"
	env := environment{
		"ADA_KEYCHAIN_FILE": filepath.Join(t.TempDir(), "keys.json"),
		"XDG_DATA_HOME":     t.TempDir(),
	}
	for _, name := range subscriptionNames {
		if _, err := env.saveSecret("login:"+name, `{"access_token":"`+token+`","account_id":"fixture-account"}`); err != nil {
			t.Fatal(err)
		}
	}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			t.Error("subscription request did not use the saved login")
		}
		switch r.URL.Path {
		case "/wham/usage":
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, "\n  {\"detail\":\"Workspace access denied\"}\nServer trace\n")
		case "/codex/models":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/grok/models":
			w.WriteHeader(http.StatusBadGateway)
			io.WriteString(w, "Cannot load plan for "+token+"\r\n"+strings.Repeat("trace", 80))
		default:
			http.NotFound(w, r)
		}
	}))
	defer backend.Close()
	cfg := Config{env: env, Providers: map[string]Provider{
		"codex": {BaseURL: backend.URL + "/codex"},
		"grok":  {BaseURL: backend.URL + "/grok"},
	}}
	if _, _, err := subscriptionUsage(t.Context(), cfg, "codex"); err == nil || err.Error() != `HTTP 403: {"detail":"Workspace access denied"}` {
		t.Errorf("usage diagnostic = %v", err)
	}
	for name, want := range map[string]string{
		"codex": "HTTP 503",
		"grok":  "HTTP 502: Cannot load plan for [REDACTED:login:grok]",
	} {
		if _, err := fetchSubscriptionModels(t.Context(), cfg, name); err == nil || err.Error() != want {
			t.Errorf("%s model catalog diagnostic = %v, want %q", name, err, want)
		}
	}
}

func TestSignInKeepsAccountModelsWhenCatalogIsUnavailable(t *testing.T) {
	for _, provider := range []string{"codex", "grok"} {
		t.Run(provider, func(t *testing.T) {
			env := environment{
				"ADA_KEYCHAIN_FILE": filepath.Join(t.TempDir(), "keys.json"),
				"XDG_CACHE_HOME":    t.TempDir(),
			}
			const saved = `{"access_token":"old-token","account_id":"first-account"}`
			if _, err := env.saveSecret("login:"+provider, saved); err != nil {
				t.Fatal(err)
			}
			path := env.subscriptionCatalogPath(provider)
			catalog := `{"` + provider + `":{"models":{"plan-model":{"name":"Plan model"}}}}`
			if err := atomicWrite(path, []byte(catalog), 0600); err != nil {
				t.Fatal(err)
			}
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if requests.Add(1) == 1 && r.Header.Get("Authorization") != "Bearer new-token" {
					t.Error("catalog refresh did not use the new login")
				}
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			defer server.Close()
			cfg := Config{env: env, Providers: map[string]Provider{provider: {BaseURL: server.URL}}}
			var output bytes.Buffer
			login := Login{Account: "first-account", Access: "new-token"}
			if err := finishSignIn(t.Context(), cfg, provider, login, &output, nil); err != nil {
				t.Fatal(err)
			}
			ref := provider + "/plan-model"
			if !strings.Contains(output.String(), "Models: "+ref+"\n") {
				t.Errorf("re-login did not show the cached account model: %q", output.String())
			}
			if got, ok := resolveModel(cfg, "plan-model"); !ok || got != ref {
				t.Errorf("re-login resolved the account model as %q, %t", got, ok)
			}
			if data, err := os.ReadFile(path); err != nil || string(data) != catalog {
				t.Errorf("re-login changed the saved catalog: %q, %v", data, err)
			}

			output.Reset()
			if provider == "codex" {
				login.Plan = "plus"
			} else {
				login.Account = "second-account"
			}
			login.Access = "another-token"
			if err := finishSignIn(t.Context(), cfg, provider, login, &output, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) ||
				strings.Contains(output.String(), ref) {
				t.Fatalf("switching plans or accounts kept the previous catalog: %q, %v", output.String(), err)
			}
			if requests.Load() != 2 {
				t.Fatalf("model refresh requests = %d, want 2", requests.Load())
			}
		})
	}
}

func TestCodexChatRefreshKeepsOnlyCurrentPlanModels(t *testing.T) {
	for _, plan := range []string{"pro", "plus"} {
		t.Run(plan, func(t *testing.T) {
			env := environment{
				"ADA_KEYCHAIN_FILE": filepath.Join(t.TempDir(), "keys.json"),
				"XDG_CACHE_HOME":    t.TempDir(),
			}
			const account = "fixture-account"
			const initial = `{"access_token":"old-token","refresh_token":"fixture-refresh","account_id":"` + account + `","plan":"pro"}`
			if _, err := env.saveSecret("login:codex", initial); err != nil {
				t.Fatal(err)
			}
			const catalog = `{"codex":{"models":{"old-plan-model":{"name":"Old plan model"}}}}`
			if err := atomicWrite(env.subscriptionCatalogPath("codex"), []byte(catalog), 0600); err != nil {
				t.Fatal(err)
			}
			claims := `{"https://api.openai.com/auth":{"chatgpt_account_id":"` + account + `","chatgpt_plan_type":"` + plan + `"}}`
			fresh := "header." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".signature"
			var calls atomic.Int32
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/oauth/token":
					if r.FormValue("refresh_token") != "fixture-refresh" {
						t.Error("token refresh did not use the saved login")
					}
					io.WriteString(w, `{"access_token":"`+fresh+`","expires_in":3600}`)
				case "/responses":
					if calls.Add(1) == 1 && r.Header.Get("Authorization") == "Bearer old-token" {
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					if r.Header.Get("Authorization") != "Bearer "+fresh || r.Header.Get("ChatGPT-Account-Id") != account {
						t.Error("retried conversation did not use the refreshed login")
					}
					w.Header().Set("Content-Type", "text/event-stream")
					io.WriteString(w, `data: {"type":"response.output_item.done","item":{"type":"message","content":[{"text":"Answered."}]}}

data: {"type":"response.completed","response":{"status":"completed"}}

`)
				default:
					t.Errorf("unexpected subscription request %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer backend.Close()
			env["ADA_CODEX_ISSUER"] = backend.URL
			cfg := Config{env: env, Providers: map[string]Provider{"codex": {BaseURL: backend.URL}}}
			llm, err := newLLM(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer llm.transport.CloseIdleConnections()
			result, err := llm.Complete(t.Context(), cfg, "codex/fixture", "", wire.Request{}, nil)
			if err != nil || calls.Load() != 2 || len(result.Content) != 1 || result.Content[0].Text != "Answered." {
				t.Fatalf("conversation after reauthentication = %+v, %d calls, %v", result, calls.Load(), err)
			}
			if login, err := env.loadLogin("codex"); err != nil || login.Plan != plan {
				t.Fatalf("saved plan = %q, error = %v, want %q", login.Plan, err, plan)
			}
			_, listed := providerConfig(cfg, "codex").Models["old-plan-model"]
			if keep := plan == "pro"; listed != keep {
				t.Fatalf("previous plan's model listed = %t, want %t", listed, keep)
			}
		})
	}
}

func TestSubscriptionCatalogRefreshKeepsTheLastValidAccountList(t *testing.T) {
	for _, tc := range []struct {
		provider string
		list     string
		payload  string
		cache    string
	}{
		{
			provider: "codex",
			list:     "models",
			payload:  `{"models":[{"slug":"z-model","input_modalities":["image/png","audio/wav"],"supported_reasoning_levels":[{"effort":"low"},{"effort":"unknown"}]},{"slug":"a-model","context_window":0},{"slug":"hidden","visibility":"hide"},{"slug":"empty-visibility","visibility":""}]}`,
			cache:    `{"codex":{"models":{"a-model":{"context":0,"efforts":[],"images":false,"max_output":128000,"name":"a-model","pdf":false,"temperature":false},"z-model":{"context":272000,"efforts":["low"],"images":true,"max_output":128000,"name":"z-model","pdf":true,"temperature":false}}}}`,
		},
		{
			provider: "grok",
			list:     "data",
			payload:  `{"data":[{"id":"z-model","input_modalities":["audio/wav","application/pdf"],"context_window":0,"context_length":80000},{"id":"a-model","max_context_length":64000}]}`,
			cache:    `{"grok":{"models":{"a-model":{"audio":false,"context":64000,"images":false,"max_output":64000,"name":"a-model","pdf":false,"reasoning":true},"z-model":{"audio":true,"context":80000,"images":false,"max_output":64000,"name":"z-model","pdf":true,"reasoning":true}}}}`,
		},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			t.Setenv("ADA_KEYCHAIN_FILE", filepath.Join(t.TempDir(), "unrelated-keys.json"))
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			env := environment{
				"ADA_KEYCHAIN_FILE": filepath.Join(t.TempDir(), "account-keys.json"),
				"XDG_CACHE_HOME":    t.TempDir(),
			}
			if _, err := env.saveSecret("login:"+tc.provider, `{"access_token":"fixture-access","account_id":"fixture-account"}`); err != nil {
				t.Fatal(err)
			}
			responses := []string{
				tc.payload,
				tc.payload,
				tc.payload + ` {}`,
				`{"` + tc.list + `":[],` + tc.payload[1:],
				strings.Replace(tc.payload, `"z-model"`, `"b-model"`, 1),
			}
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer fixture-access" {
					t.Error("model request lacked its configured account credential")
				}
				index := int(calls.Add(1) - 1)
				if index >= len(responses) {
					t.Error("unexpected extra model request")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if index == 0 {
					w.WriteHeader(http.StatusNonAuthoritativeInfo)
				}
				_, _ = io.WriteString(w, responses[index])
			}))
			defer server.Close()
			cfg := Config{env: env, Providers: map[string]Provider{tc.provider: {BaseURL: server.URL}}}
			refresh := func(want ...string) {
				t.Helper()
				if ids, err := fetchSubscriptionModels(t.Context(), cfg, tc.provider); err != nil || !slices.Equal(ids, want) {
					t.Fatalf("account models = %v, %v, want %v", ids, err, want)
				}
			}
			refresh("a-model", "z-model")
			path := env.subscriptionCatalogPath(tc.provider)
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			refresh("a-model", "z-model")
			after, err := os.Stat(path)
			if err != nil || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
				t.Fatalf("refresh rewrote the unchanged subscription catalog: %v", err)
			}
			for range responses[2 : len(responses)-1] {
				if _, err := fetchSubscriptionModels(t.Context(), cfg, tc.provider); err == nil {
					t.Fatal("accepted a malformed catalog response")
				}
			}
			data, err := os.ReadFile(path)
			if err != nil || string(data) != tc.cache {
				t.Fatalf("cached account models = %s, %v", data, err)
			}
			refresh("a-model", "b-model")
			if cached := env.subscriptionModels(tc.provider); !slices.Equal(cached.order, []string{"a-model", "b-model"}) {
				t.Fatalf("cache did not pick up the model change: %v", cached.order)
			}
		})
	}
}

func TestModelChoicesReadBothSubscriptionCacheFormats(t *testing.T) {
	t.Setenv("ADA_KEYCHAIN_FILE", filepath.Join(t.TempDir(), "keys.json"))
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	for name, data := range map[string]string{
		"codex": `{"codex":{"models":{"plan-only":{"name":"Codex Plan","context":312000,"efforts":["low","high"]}}}}`,
		"grok":  `{"plan-only":{"name":"Grok Plan","context":321000,"reasoning":true}}`,
	} {
		if err := atomicWrite(subscriptionCatalogPath(name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := SetSecret("login:codex", `{"access_token":"fixture","account_id":"test-account"}`); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Model: "deepseek/deepseek-flash"}
	for _, test := range []struct {
		provider  string
		connected bool
		context   int
	}{
		{"codex", true, 312000},
		{"grok", false, 321000},
	} {
		rows := ModelChoices(cfg, strings.ToUpper(test.provider)+"/", false)
		if len(rows) != 1 || rows[0].ID != test.provider+"/plan-only" || rows[0].Connected != test.connected || rows[0].Spec.Context != test.context {
			t.Fatalf("%s catalog = %+v", test.provider, rows)
		}
		visible := slices.ContainsFunc(ModelChoices(cfg, "", false), func(model Model) bool { return model.Provider == test.provider })
		if visible != test.connected {
			t.Fatalf("%s visibility = %t, want %t", test.provider, visible, test.connected)
		}
	}
}

func TestGrokBuildResolutionUsesTheDiscoveredAccountModel(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("GROK_BASE_URL", "")
	const legacy = "grok/grok-build"
	const current = "grok/grok-4.7"
	var cfg Config
	for _, ref := range []string{legacy, "grok-build"} {
		if got, ok := ResolveModel(cfg, ref); !ok || got != legacy {
			t.Fatalf("%s with the bundled catalog = %q, %t", ref, got, ok)
		}
	}
	if model := ModelDetails(cfg, legacy); model.Name != "Grok Build" || model.Context != 256000 {
		t.Fatalf("bundled Grok Build metadata = %+v", model)
	}
	const discovered = `{"grok":{"models":{"grok-4.7":{"name":"Grok 4.7"}}}}`
	if err := atomicWrite(subscriptionCatalogPath("grok"), []byte(discovered), 0600); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{legacy, "grok-build"} {
		if got, ok := ResolveModel(cfg, ref); !ok || got != current {
			t.Fatalf("%s with the discovered account catalog = %q, %t", ref, got, ok)
		}
	}
	cfg.Providers = map[string]Provider{"fixture": {Models: map[string]ModelSpec{"grok-build": {}}}}
	if got, ok := ResolveModel(cfg, "grok-build"); !ok || got != "fixture/grok-build" {
		t.Fatalf("exact model on another provider = %q, %t", got, ok)
	}
	cfg.Providers = map[string]Provider{"grok": {BaseURL: "http://localhost:8080"}}
	if got, ok := ResolveModel(cfg, legacy); !ok || got != legacy {
		t.Fatalf("legacy model on a custom endpoint = %q, %t", got, ok)
	}
	cfg.Providers = nil
	const catalog = `{"grok-build":{"name":"Grok Build"},"grok-4.7":{"name":"Grok 4.7"}}`
	if err := atomicWrite(subscriptionCatalogPath("grok"), []byte(catalog), 0600); err != nil {
		t.Fatal(err)
	}
	if got, ok := ResolveModel(cfg, legacy); !ok || got != legacy {
		t.Fatalf("legacy model listed for the account = %q, %t", got, ok)
	}
}

func TestGrokBuildDiscoversAndRefreshesAccountModels(t *testing.T) {
	const modelError = `{"code":"model_not_found","message":"The account no longer has this model."}`
	const failedResponse = `{"object":"response","status":"failed","error":` + modelError + `}`
	for _, tc := range []struct {
		name, contentType, body string
		status                  int
	}{
		{"HTTP model error", "", "", http.StatusNotFound},
		{"HTTP model code", "application/json", `{"error":` + modelError + `}`, http.StatusBadRequest},
		{"streamed model error", "text/event-stream", "event: response.failed\ndata: " + `{"response":{"error":` + modelError + `}}` + "\n\n", http.StatusOK},
		{"JSON model error", "application/json", failedResponse, http.StatusOK},
		{"JSON gateway model error", "application/json", `{"error":` + modelError + `}`, http.StatusOK},
		{"failed terminal event", "text/event-stream", "event: response.done\ndata: " + `{"response":` + failedResponse + `}` + "\n\n", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) { testGrokBuildRecovery(t, tc.contentType, tc.body, tc.status) })
	}
}

func testGrokBuildRecovery(t *testing.T, rejectionType, rejectionBody string, rejectionStatus int) {
	t.Helper()
	var modelLists, prompts, otherPrompts, retiredPrompts atomic.Int32
	catalogRequested, catalogReady := make(chan struct{}), make(chan struct{})
	releaseCatalog := sync.OnceFunc(func() { close(catalogReady) })
	provider := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer grok-fixture" {
			t.Error("the request did not use the saved Grok sign-in")
		}
		switch r.URL.Path {
		case "/v1/models":
			first := modelLists.Add(1) == 1
			if first {
				close(catalogRequested)
			}
			select {
			case <-catalogReady:
			case <-r.Context().Done():
				return
			}
			catalog := `{"data":[{"id":"grok-4.7","name":"Grok 4.7"}]}`
			if !first {
				catalog = `{"data":[{"id":"grok-build","name":"Grok Build"},{"id":"grok-4.7","name":"Grok 4.7"},{"id":"fixture-other"}]}`
			}
			_, _ = io.WriteString(w, catalog)
		case "/v1/responses":
			var body struct{ Model string }
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("invalid model request: %v", err)
				return
			}
			if body.Model == "grok-build" || body.Model == "fixture-missing" {
				retiredPrompts.Add(1)
				if rejectionBody != "" && body.Model == "grok-build" {
					w.Header().Set("Content-Type", rejectionType)
					w.WriteHeader(rejectionStatus)
					_, _ = io.WriteString(w, rejectionBody)
					return
				}
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"error":{"message":"The model does not exist or your team does not have access to it."}}`)
				return
			}
			switch body.Model {
			case "fixture-other":
				otherPrompts.Add(1)
			case "grok-4.7":
				prompts.Add(1)
			default:
				t.Errorf("unexpected model %q", body.Model)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: "+`{"type":"response.output_item.done","item":{"type":"message","content":[{"text":"Ready."}]}}`+"\n\n"+
				"data: "+`{"type":"response.completed","response":{"status":"completed"}}`+"\n\n")
		default:
			t.Errorf("unexpected Grok route %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer provider.Close()
	// Route the bundled endpoint to the fixture without changing model resolution.
	dialer := net.Dialer{}
	transport := provider.Client().Transport.(*http.Transport).Clone()
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != "cli-chat-proxy.grok.com:443" {
			t.Errorf("unexpected model destination %s", address)
			return nil, errors.New("unexpected model destination")
		}
		return dialer.DialContext(ctx, network, provider.Listener.Addr().String())
	}
	transport.TLSClientConfig.ServerName = "127.0.0.1"
	savedTransport := http.DefaultTransport
	http.DefaultTransport = transport
	t.Cleanup(func() { http.DefaultTransport = savedTransport })

	dir := t.TempDir()
	env := environment{
		"ADA_KEYCHAIN_FILE": filepath.Join(dir, "keys.json"),
		"XDG_CACHE_HOME":    filepath.Join(dir, "cache"),
		"XDG_CONFIG_HOME":   filepath.Join(dir, "config"),
		"XDG_DATA_HOME":     filepath.Join(dir, "data"),
	}
	if _, err := env.saveSecret("login:grok", `{"access_token":"grok-fixture"}`); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(dir, env)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Model, cfg.Titles = "grok/grok-build", false
	k, err := Open(dir, ":memory:", cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()
	defer releaseCatalog()
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	other, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	prompt := func(id, text, model string) <-chan Result {
		results := make(chan Result, 1)
		go func() {
			result, _ := k.Prompt(ctx, id, Prompt{Text: text, Model: model})
			results <- result
		}()
		return results
	}
	first := prompt(session.ID, "Start the conversation.", "")
	select {
	case <-catalogRequested:
	case <-ctx.Done():
		t.Fatal("the first prompt never reached model discovery")
	}
	select {
	case out := <-prompt(other.ID, "Continue the other conversation.", "grok/fixture-other"):
		if out.IsError || otherPrompts.Load() != 1 {
			t.Fatalf("prompt in the other session: %s %s, provider calls: %d", out.Stop, out.Error, otherPrompts.Load())
		}
	case <-ctx.Done():
		t.Fatal("model discovery delayed the prompt in a different session")
	}
	releaseCatalog()
	select {
	case out := <-first:
		if out.IsError || k.LastReport(session.ID) != "Ready." || out.Model != "grok/grok-4.7" {
			t.Fatalf("first prompt: %s %s", out.Stop, out.Error)
		}
	case <-ctx.Done():
		t.Fatal("the first prompt did not finish after model discovery")
	}
	result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Continue the conversation."})
	if err != nil || result.Model != "grok/grok-4.7" || result.Text != "Ready." {
		t.Fatalf("follow-up result = %+v, %v", result, err)
	}
	if modelLists.Load() != 1 || prompts.Load() != 2 || k.LastModel(session.ID) != "grok/grok-4.7" {
		t.Fatalf("catalog requests = %d, prompts = %d, saved model = %q", modelLists.Load(), prompts.Load(), k.LastModel(session.ID))
	}
	const staleCatalog = `{"grok":{"models":{"grok-build":{"name":"Grok Build"}}}}`
	if err := atomicWrite(env.subscriptionCatalogPath("grok"), []byte(staleCatalog), 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case out := <-prompt(other.ID, "Use the saved legacy model.", "grok/grok-build"):
		if out.IsError || k.LastReport(other.ID) != "Ready." || out.Model != "grok/grok-4.7" ||
			k.LastModel(other.ID) != "grok/grok-4.7" {
			t.Fatalf("prompt with the stale account catalog: %s %s", out.Stop, out.Error)
		}
	case <-ctx.Done():
		t.Fatal("the prompt with the stale account catalog did not finish")
	}
	if modelLists.Load() != 2 || retiredPrompts.Load() != 1 || prompts.Load() != 3 {
		t.Fatalf("catalog requests = %d, retired requests = %d, successful requests = %d", modelLists.Load(), retiredPrompts.Load(), prompts.Load())
	}
	if id, ok := ResolveModel(k.Config, "grok/grok-build"); !ok || id != "grok/grok-4.7" {
		t.Fatalf("resolved model = %q, found = %t", id, ok)
	}
	models := env.subscriptionModels("grok").values
	if _, ok := models["fixture-other"]; !ok || len(models) != 2 {
		t.Fatalf("account catalog after recovery = %v", slices.Sorted(maps.Keys(models)))
	}
	if err := RefreshSubscriptionModels(ctx, k.Config); err != nil {
		t.Fatal(err)
	}
	if ids := providerConfig(Config{env: env}, "grok").orderedModelIDs(); !slices.Equal(ids, []string{"fixture-other", "grok-4.7"}) {
		t.Fatalf("refresh reintroduced a model rejected by the account: %v", ids)
	}
	select {
	case out := <-prompt(other.ID, "Continue with the previously selected model.", "grok/grok-build"):
		if out.IsError || out.Model != "grok/grok-4.7" ||
			modelLists.Load() != 3 || retiredPrompts.Load() != 1 || prompts.Load() != 4 {
			t.Fatalf("follow-up with the previous model: %s %s, catalog requests = %d, retired requests = %d, successful requests = %d",
				out.Stop, out.Error, modelLists.Load(), retiredPrompts.Load(), prompts.Load())
		}
	case <-ctx.Done():
		t.Fatal("the follow-up with the previously selected model did not finish")
	}
	result, err = k.Prompt(t.Context(), other.ID, Prompt{Text: "Use a different model.", Model: "grok/fixture-missing"})
	if err == nil || !strings.Contains(err.Error(), "HTTP 404") || result.Model != "grok/fixture-missing" || modelLists.Load() != 3 {
		t.Fatalf("request for a different unavailable model = %+v, %v, catalog requests = %d", result, err, modelLists.Load())
	}
}

func TestModelsRecoverAfterTheSignInCatalogRequestFails(t *testing.T) {
	for _, provider := range subscriptionNames {
		if IsGatewayLogin(provider) {
			continue
		} // Gateway sign-in requires a valid catalog.
		t.Run(provider, func(t *testing.T) {
			var requests atomic.Int32
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/models" || r.Header.Get("Authorization") != "Bearer fixture-access" {
					t.Errorf("unexpected request to the subscription service: %s", r.URL.Path)
					http.NotFound(w, r)
					return
				}
				if requests.Add(1) == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				io.WriteString(w, `{"models":[{"slug":"account-model"}],"data":[{"id":"account-model"}]}`)
			}))
			defer backend.Close()
			keychain, cache := filepath.Join(t.TempDir(), "keys.json"), t.TempDir()
			k, _ := mockKernel(t, "{\"text\":\"Fixture\"}\n", func(cfg *Config) {
				cfg.env = environment{"ADA_KEYCHAIN_FILE": keychain, "XDG_CACHE_HOME": cache, "ADA_MOCK_SCRIPT": os.Getenv("ADA_MOCK_SCRIPT")}
				cfg.Providers = map[string]Provider{provider: {BaseURL: backend.URL}}
			})
			login := Login{Access: "fixture-access", Account: "fixture-account"}
			if err := finishSignIn(t.Context(), k.Config, provider, login, io.Discard, nil); err != nil {
				t.Fatal(err)
			}
			modelListed := func() bool {
				return slices.ContainsFunc(ModelChoices(k.Config, provider, true), func(model Model) bool {
					return model.ID == provider+"/account-model" && model.Connected
				})
			}
			if modelListed() || requests.Load() != 1 {
				t.Fatalf("background catalog read should use the cache, backend requests: %d", requests.Load())
			}
			if ok, err := RefreshSignedInModels(t.Context(), k.Config, provider); err != nil || !ok {
				t.Fatalf("refresh account models: %v, %v", ok, err)
			}
			if !modelListed() || requests.Load() != 2 {
				t.Fatalf("model discovery did not recover the account model, backend requests: %d", requests.Load())
			}
			if !modelListed() || requests.Load() != 2 {
				t.Fatalf("listing models again should reuse the recovered list, backend requests: %d", requests.Load())
			}
		})
	}
}

func TestRegistryRefreshUsesTrustedSubscriptionEndpoints(t *testing.T) {
	env := environment{
		"ADA_KEYCHAIN_FILE": filepath.Join(t.TempDir(), "keys.json"),
		"XDG_CACHE_HOME":    t.TempDir(),
	}
	if _, err := env.saveSecret("login:codex", `{"access_token":"fixture-access","account_id":"fixture-account"}`); err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		io.WriteString(w, `{"models":[{"slug":"fixture-model"}]}`)
	}))
	defer backend.Close()
	config := []byte(`{"providers":{"codex":{"base_url":"` + backend.URL + `"}}}`)
	cfg := Config{env: env}
	if err := cfg.decodeDocument(config, false, ""); err != nil {
		t.Fatal(err)
	}
	if err := RefreshSubscriptionModels(t.Context(), cfg); err != nil || requests.Load() != 0 {
		t.Fatal("model recovery used a gateway supplied by the repository")
	}
	if err := cfg.applyTrustedConfig(config, ""); err != nil {
		t.Fatal(err)
	}
	if err := RefreshSubscriptionModels(t.Context(), cfg); err != nil || requests.Load() != 1 {
		t.Fatal("model recovery did not use the user's configured gateway")
	}
}

func TestSubscriptionModelListDuringCredentialRotation(t *testing.T) {
	for _, tc := range []struct {
		name, provider, account, newAccount, plan, newPlan, reply string
		keep                                                      bool
	}{
		{"same Codex account", "codex", "fixture", "fixture", "pro", "pro", `{"models":[{"slug":"account-model"}]}`, true},
		{"same Grok account", "grok", "fixture", "fixture", "", "", `{"data":[{"id":"account-model"}]}`, true},
		{"different account", "codex", "fixture", "another", "pro", "pro", `{"models":[{"slug":"account-model"}]}`, false},
		{"different plan", "codex", "fixture", "fixture", "pro", "plus", `{"models":[{"slug":"account-model"}]}`, false},
		{"missing account identity", "grok", "", "", "", "", `{"data":[{"id":"account-model"}]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := environment{
				"ADA_KEYCHAIN_FILE": filepath.Join(t.TempDir(), "account-keys.json"),
				"XDG_CACHE_HOME":    t.TempDir(),
			}
			save := func(login Login) {
				t.Helper()
				if _, err := env.saveSecret("login:"+tc.provider, wire.JSON(login)); err != nil {
					t.Fatal(err)
				}
			}
			save(Login{Access: "old-access", Refresh: "old-refresh", Account: tc.account, Plan: tc.plan})
			started, release := make(chan struct{}, 1), make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer old-access" {
					t.Error("model list did not start with the original credential")
				}
				started <- struct{}{}
				select {
				case <-release:
					_, _ = io.WriteString(w, tc.reply)
				case <-r.Context().Done():
				}
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			cfg := Config{env: env, Providers: map[string]Provider{tc.provider: {BaseURL: server.URL}}}
			done := make(chan error, 1)
			go func() {
				_, err := fetchSubscriptionModels(ctx, cfg, tc.provider)
				done <- err
			}()
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("model request did not start", ctx.Err())
			}
			save(Login{Access: "new-access", Refresh: "new-refresh", Account: tc.newAccount, Plan: tc.newPlan})
			close(release)
			err := <-done
			models := env.subscriptionModels(tc.provider).values
			if tc.keep {
				if _, ok := models["account-model"]; err != nil || !ok {
					t.Fatalf("catalog for the original account = %v, %v", models, err)
				}
			} else if err == nil || len(models) != 0 {
				t.Fatalf("saved models from a previous sign-in = %v, %v", models, err)
			}
		})
	}
}

func TestSubscriptionLogoutDiscardsInFlightCatalog(t *testing.T) {
	t.Setenv("ADA_KEYCHAIN_FILE", filepath.Join(t.TempDir(), "keys.json"))
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := SetSecret("login:codex", `{"access_token":"first-token","account_id":"first-account"}`); err != nil {
		t.Fatal(err)
	}
	requested, release := make(chan struct{}, 1), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requested <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		io.WriteString(w, `{"models":[{"slug":"fixture-model","display_name":"Fixture Catalog","context_window":64000,"input_modalities":["image"]}]}`)
	}))
	defer server.Close()
	cfg := Config{Providers: map[string]Provider{"codex": {BaseURL: server.URL}}}
	done := make(chan error, 1)
	go func() {
		_, err := fetchSubscriptionModels(ctx, cfg, "codex")
		done <- err
	}()
	select {
	case <-requested:
	case <-ctx.Done():
		t.Fatal("model request did not start", ctx.Err())
	}
	if err := SignOut(ctx, "codex"); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; err == nil || !strings.Contains(err.Error(), "not signed in") {
		t.Fatalf("refresh after logout = %v", err)
	}
	if _, err := os.Stat(subscriptionCatalogPath("codex")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refresh restored the cache after logout: %v", err)
	}
	if err := SetSecret("login:codex", `{"access_token":"second-token","account_id":"second-account"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := fetchSubscriptionModels(ctx, cfg, "codex"); err != nil {
		t.Fatal(err)
	}
	var doc map[string]Provider
	if err := decodeFile(subscriptionCatalogPath("codex"), &doc); err != nil {
		t.Fatal(err)
	}
	if model := doc["codex"].Models["fixture-model"]; model.Name != "Fixture Catalog" || model.Context != 64000 || !model.Images || !model.PDF {
		payload, _ := json.Marshal(doc)
		t.Fatalf("subscription cache has the wrong schema or values: %s", payload)
	}
}

func TestGrokUsage(t *testing.T) {
	dir := t.TempDir()
	env := environment{"ADA_KEYCHAIN_FILE": filepath.Join(dir, "keys.json"), "XDG_CACHE_HOME": dir}
	if _, err := env.saveSecret("login:grok", `{"access_token":"fixture","account_id":"account"}`); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	response := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.RequestURI() != "/v1/billing?format=credits" || r.Header.Get("x-userid") != "account" || r.Header.Get("Authorization") != "Bearer fixture" {
			t.Errorf("invalid usage request %s", r.URL)
		}
		select {
		case body := <-response:
			io.WriteString(w, body)
		default:
			t.Error("unexpected usage request")
		}
	}))
	defer server.Close()
	cfg := Config{env: env, Providers: map[string]Provider{"grok": {BaseURL: server.URL + "/v1/"}}}
	for _, tc := range []struct{ body, want string }{
		{`{"config":{"creditUsagePercent":0,"used":{"val":9},"monthlyLimit":{"val":10}}}`, "  0% used"},
		{`{"config":{"creditUsagePercent":100,"currentPeriod":{"type":"USAGE_PERIOD_TYPE_WEEKLY"}}}`, "the limit is reached"},
		{`{"config":{"used":{"val":"1234"},"monthlyLimit":{"val":2000},"billingPeriodEnd":"2030-05-01T00:00:00Z"}}`, "61.7% used · resets at 2030-05-01T00:00:00Z"},
		{`{"config":{"used":{},"monthlyLimit":{"val":100}}}`, "  0% used"},
		{`{"config":{"creditUsagePercent":101}}`, ""},
		{`{"config":{"creditUsagePercent":false}}`, ""},
		{`{"config":{"monthlyLimit":{"val":0},"used":{"val":99}}}`, ""},
		{`{"config":null}`, ""},
	} {
		response <- tc.body
		var out bytes.Buffer
		err := PrintSubscriptionUsage(t.Context(), cfg, "grok", false, &out)
		if tc.want == "" {
			if err == nil || out.Len() > 0 {
				t.Errorf("invented usage for %s: %q", tc.body, out.String())
			}
		} else if err != nil || !strings.Contains(out.String(), tc.want) {
			t.Errorf("usage for %s = %q, %v", tc.body, out.String(), err)
		}
	}
	count := calls.Load()
	cfg.Plugins = map[string]PluginConfig{"provider.grok": {Enabled: new(false)}}
	if err := PrintSubscriptionUsage(t.Context(), cfg, "grok", true, io.Discard); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Fatal(err)
	}
	cfg.Plugins = nil
	cfg.Providers["grok"] = Provider{BaseURL: server.URL, repositoryConfig: true}
	if err := PrintSubscriptionUsage(t.Context(), cfg, "grok", false, io.Discard); err == nil {
		t.Fatal("accepted a project billing gateway")
	}
	cfg.Providers["grok"] = Provider{BaseURL: server.URL}
	if _, err := env.saveSecret("login:grok", `{"access_token":"fixture"}`); err != nil {
		t.Fatal(err)
	}
	if err := PrintSubscriptionUsage(t.Context(), cfg, "grok", false, io.Discard); err == nil || !strings.Contains(err.Error(), "ada login grok") {
		t.Fatal(err)
	}
	if calls.Load() != count {
		t.Fatal("credential sent despite missing identity, disabled plugin, or project gateway")
	}
}

func TestGrokUsageRefreshesOnceAndRebindsIdentity(t *testing.T) {
	dir := t.TempDir()
	env := environment{"ADA_KEYCHAIN_FILE": filepath.Join(dir, "keys.json"), "XDG_CACHE_HOME": dir}
	if _, err := env.saveSecret("login:grok", `{"access_token":"old","refresh_token":"refresh","account_id":"first"}`); err != nil {
		t.Fatal(err)
	}
	var bills, refreshes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth2/token":
			if refreshes.Add(1) != 1 || r.FormValue("refresh_token") != "refresh" {
				t.Error("invalid refresh")
			}
			idToken := "h." + base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"second"}`)) + ".s"
			io.WriteString(w, wire.JSON(wire.Object{"access_token": "new", "id_token": idToken}))
		case "/billing":
			if bills.Add(1) == 1 {
				if r.Header.Get("x-userid") != "first" {
					t.Error("missing original account")
				}
				w.WriteHeader(401)
				return
			}
			if r.Header.Get("Authorization") != "Bearer new" || r.Header.Get("x-userid") != "second" {
				t.Error("retried with stale credentials")
			}
			io.WriteString(w, `{"config":{"creditUsagePercent":15}}`)
		default:
			t.Errorf("unexpected request %s", r.URL)
		}
	}))
	defer server.Close()
	env["ADA_GROK_ISSUER"] = server.URL
	cfg := Config{env: env, Providers: map[string]Provider{"grok": {BaseURL: server.URL}}}
	var out bytes.Buffer
	if err := PrintSubscriptionUsage(t.Context(), cfg, "", false, &out); err != nil || bills.Load() != 2 || !strings.Contains(out.String(), "15% used") {
		t.Fatalf("%s, %v", out.String(), err)
	}
}
