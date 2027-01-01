package ada

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/miantiao-me/ada/src/wire"
)

func TestReviewerUsesDefaultAndPluginUsesSessionFastMode(t *testing.T) {
	requests := make(chan wire.Object, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request wire.Object
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		requests <- request
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"msg_review","stop_reason":"end_turn","content":[{"type":"text","text":"<block>no</block>"}],"usage":{"input_tokens":4,"output_tokens":1}}`)
	}))
	defer server.Close()
	var model ModelSpec
	model.Fast.Tier = "fast"
	cfg := Config{Model: "fixture/review", Providers: map[string]Provider{"fixture": {
		API: "anthropic-messages", BaseURL: server.URL, Models: map[string]ModelSpec{"review": model},
	}}}
	k, err := openKernel(t.TempDir(), ":memory:", cfg, &LLM{client: server.Client()}, OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	call := wire.Block{Type: "tool_use", Name: "bash", Input: wire.Object{"command": "printf fixture"}}
	for _, fast := range []bool{true, false} {
		k.SetReportModel(cfg.Model, cfg.Effort, fast)
		scope := Scope{Session: session, Config: cfg}
		scope.Config.Fast = new(!fast)
		if result := k.review(t.Context(), scope, call); result.outcome != reviewAllowed {
			t.Fatalf("unexpected review verdict: %+v", result)
		}
		if request := <-requests; (request["speed"] == "fast") != fast {
			t.Errorf("review speed = %v, want default fast mode %t", request["speed"], fast)
		}
		scope.state = &scopeState{}
		run, err := k.preparePluginModel(scope, wire.Object{"session_id": session.ID, "prompt": "Check the fixture."})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := run(t.Context()); err != nil {
			t.Fatal(err)
		}
		if request := <-requests; (request["speed"] == "fast") != scope.Config.FastMode() {
			t.Errorf("plugin speed = %v, want session fast mode %t", request["speed"], scope.Config.FastMode())
		}
	}
	events, err := k.Store.Events(session.ID, true)
	if err != nil || len(events) != 2 {
		t.Fatalf("session-bound plugin calls: %+v, %v", events, err)
	}
	for _, e := range events {
		if e.Kind != "model_usage" || e.TokensIn != 4 || e.TokensOut != 1 || strings.Contains(string(e.Payload), "<block>") {
			t.Errorf("unexpected plugin usage: %+v", e)
		}
	}
}

func TestPermissionReviewProtocols(t *testing.T) {
	for _, tc := range []struct {
		name, ref, api, path, model, verdict string
		want                                 reviewOutcome
		calls                                int
	}{
		{"direct allow", "typesafeai/jev", "", "/v1/systemone", "jev-latest", "allow", reviewAllowed, 1},
		{"existing TypeSafe config", "agent/rater", "typesafe-system-one", "/v1/systemone", "rater", "allow", reviewAllowed, 1},
		{"hosted Clef", "cloudflare/clef-flash", "system-one", "/v1/systemone", "clef-flash", "allow", reviewAllowed, 1},
		{"router deny", "openrouter/typesafe/jev-1.14", "openai-completions", "/v1/decisions", "typesafe/jev-1.14", "deny", reviewDenied, 1},
		{"custom undecided", "agent/rater", "decisions", "/v1/decisions", "rater", "ask", reviewUnavailable, 1},
		{"unknown choice", "agent/rater", "decisions", "/v1/decisions", "rater", "unrecognized", reviewUnavailable, 1},
		{"missing choice", "typesafeai/jev", "", "/v1/systemone", "jev-latest", "malformed", reviewUnavailable, 1},
		{"reasoning allow", "agent/general", "anthropic-messages", "/v1/messages", "general", "allow", reviewAllowed, 1},
		{"reasoning deny", "agent/general", "anthropic-messages", "/v1/messages", "general", "deny", reviewDenied, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := make(chan struct{}, 4)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls <- struct{}{}
				var body wire.Object
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || r.Method != "POST" || r.URL.Path != tc.path || body["model"] != tc.model {
					t.Errorf("unexpected request to %s for %v: %v", r.URL.Path, body["model"], err)
				}
				w.Header().Set("Content-Type", "application/json")
				if tc.api == "anthropic-messages" {
					if body["messages"] == nil || body["questions"] != nil {
						t.Error("expected a chat request")
					}
					block := map[string]string{"allow": "no", "deny": "yes"}[tc.verdict]
					fmt.Fprintf(w, `{"stop_reason":"end_turn","content":[{"type":"text","text":"<block>%s</block>"}],"usage":{"input_tokens":3}}`, block)
					return
				}
				q := wire.Obj(wire.Obj(body["questions"])["permission"])
				state := wire.Str(wire.Obj(body["state"])["transcript"])
				if r.Header.Get("Authorization") != "Bearer local-test-key" || r.Header.Get("Accept") == "text/event-stream" ||
					q["type"] != "choice" || len(wire.Obj(q["criteria"])) != 3 || !strings.Contains(state, "printf fixture") ||
					strings.Contains(wire.Str(q["instructions"]), "<block>") || body["messages"] != nil || body["stream"] != nil {
					t.Error("invalid decision request")
				}
				if tc.verdict == "malformed" {
					fmt.Fprint(w, `{"answers":{"permission":{"type":"choice"}}}`)
					return
				}
				if tc.ref == "typesafeai/jev" {
					fmt.Fprintf(w, `{"answers":{"permission":{"choice":%q}},"usage":{"input_tokens":3,"output_tokens":2,"cost":0.01}}`, tc.verdict)
					return
				}
				fmt.Fprintf(w, `{"answers":{"permission":{"type":"choice","choice":%q}},"usage":{"input_tokens":3,"output_tokens":2,"cost":0.01}}`, tc.verdict)
			}))
			defer server.Close()
			provider, _ := SplitModel(tc.ref)
			cfg := Config{Model: "anthropic/claude-opus-5-5", Routes: ModelRoutes{Decision: tc.ref, Fallback: []string{"other/task"}}, Providers: map[string]Provider{provider: {API: tc.api, BaseURL: server.URL + "/v1", APIKey: "local-test-key"}}}
			k, err := openKernel(t.TempDir(), ":memory:", cfg, &LLM{client: server.Client()}, OpenOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer k.Close()
			session, err := k.NewSession("")
			if err != nil {
				t.Fatal(err)
			}
			scope := Scope{Session: session, Config: cfg, state: &scopeState{}}
			result := k.review(t.Context(), scope, wire.Block{Type: "tool_use", Name: "bash", Input: wire.Object{"command": "printf fixture"}})
			if result.outcome != tc.want || len(calls) != tc.calls {
				t.Fatalf("review: %+v in %d calls", result, len(calls))
			}
			if tc.api != "anthropic-messages" && tc.verdict != "malformed" && (scope.state.usage.Input != 3 || scope.state.usage.Output != 2 || scope.state.cost != 0.01) {
				t.Fatalf("usage: %+v, cost %g", scope.state.usage, scope.state.cost)
			}
			if stored := k.Store.sessionCost(session.ID); stored != scope.state.cost {
				t.Fatalf("saved cost %g, charged %g", stored, scope.state.cost)
			}
		})
	}
}

func TestSystemOneDecisions(t *testing.T) {
	const workers = "/client/v4/accounts/abc/ai/run/@cf/cloudflare"
	const direct = `{"answers":{"permission":{"choice":"allow"}},"usage":{"input_tokens":8}}`
	const wrapped = `{"success":true,"result":` + direct + `}`
	for _, tc := range []struct {
		base, path, model, reply string
		want                     reviewOutcome
	}{
		{"", "/v1/systemone", "decider", direct, reviewAllowed},
		{"/v1", "/v1/systemone", "clef", direct, reviewAllowed},
		{"/custom/systemone", "/custom/systemone", "custom", direct, reviewAllowed},
		{workers, workers + "/clef-2", "clef-2", wrapped, reviewAllowed},
		{workers + "/clef-flash", workers + "/clef-flash", "clef-flash", wrapped, reviewAllowed},
		{workers, workers + "/clef-omni", "clef-omni", `{"success":false,"result":` + direct + `}`, reviewUnavailable},
		{"/v1", "/v1/systemone", "decider", `{"answers":{"permission":{"type":"score","choice":"allow"}}}`, reviewUnavailable},
		{"/v1", "/v1/systemone", "decider", `{"answers":{"permission":{"choice":"other"}}}`, reviewUnavailable},
	} {
		t.Run(tc.model, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body wire.Object
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || r.Method != "POST" || r.URL.Path != tc.path ||
					r.Header.Get("Authorization") != "Bearer test-key" || r.Header.Get("Idempotency-Key") == "" || r.UserAgent() != "ada/"+Version ||
					body["model"] != tc.model || body["state"] == nil || body["questions"] == nil || body["messages"] != nil {
					t.Errorf("unexpected request %s %s, model %v: %v", r.Method, r.URL, body["model"], err)
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, tc.reply)
			}))
			defer server.Close()
			cfg := Config{Routes: ModelRoutes{Decision: "fixture/" + tc.model}, Providers: map[string]Provider{
				"fixture": {API: "system-one", BaseURL: server.URL + tc.base, APIKey: "test-key"},
			}}
			k := Kernel{llm: &LLM{client: server.Client()}}
			scope := Scope{Config: cfg, state: &scopeState{}}
			got := k.reviewChoice(t.Context(), scope, cfg.Routes.Decision, "Review the action.", "test")
			if got.outcome != tc.want || tc.want == reviewAllowed && scope.state.usage.Input != 8 {
				t.Fatalf("review = %+v, usage = %+v", got, scope.state.usage)
			}
		})
	}
}

func TestMockReviewDoesNotSaveUsage(t *testing.T) {
	k, _ := mockKernel(t, `{"agent":"reviewer","success":true,"result":{"model":"clef-flash","answers":{"permission":{"choice":"deny"}},"usage":{"input_tokens":40,"output_tokens":1}}}`, func(cfg *Config) {
		cfg.Routes.Decision = "fixture/clef-flash"
		cfg.Providers = map[string]Provider{"fixture": {API: "system-one", BaseURL: "https://fixture.invalid"}}
	})
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	scope := Scope{Session: session, Config: k.Config, state: &scopeState{}}
	got := k.reviewChoice(t.Context(), scope, k.Config.Routes.Decision, "Review the action.", "test")
	if got.outcome != reviewDenied || scope.state.usage.Input != 40 {
		t.Fatalf("mock decision: %+v, usage: %+v", got, scope.state.usage)
	}
	if events, err := k.Store.Events(session.ID, false); err != nil || len(events) != 0 {
		t.Fatalf("mock review produced saved usage: %+v, %v", events, err)
	}
}

func TestMockScriptReadsLongLines(t *testing.T) {
	fixture := `{"text":"Loaded the long fixture.","padding":"` + strings.Repeat("x", 8<<20) + "\"}\n"
	k, _ := mockKernel(t, fixture, func(cfg *Config) { cfg.Titles = false })
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Load the fixture."})
	if err != nil || result.Text != "Loaded the long fixture." {
		t.Fatalf("prompt with a long fixture: %+v, %v", result, err)
	}
}

func TestMockFallbackKeepsTheRequestedLaunchModel(t *testing.T) {
	const requested = "missing-provider/fixture"
	k, cwd := mockKernel(t, "{\"text\":\"fixture reply\"}\n{\"text\":\"pinned reply\"}\n", func(cfg *Config) {
		cfg.Model = requested
		cfg.Titles = false
		cfg.MaxTokens = 100_000
	})
	k.llm.record = filepath.Join(cwd, "requests.jsonl")
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	image := wire.Block{Type: "image", Source: wire.Object{
		"type": "base64", "media_type": "image/png",
		"data": "iVBORw0KGgoAAAANSUhEUgAAAAIAAAACCAYAAABytg0kAAAAEUlEQVR4nGP4z8DwH4QZYAwAR8oH+WdZbrcAAAAASUVORK5CYII=",
	}}
	result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Look at the fixture.", Blocks: []wire.Block{image}})
	if err != nil || result.Model != requested || result.Text != "fixture reply" {
		t.Fatalf("mock turn: %+v, %v", result, err)
	}
	if model := k.LastModel(session.ID); model != "mock/mock" {
		t.Fatalf("recorded model = %q", model)
	}
	const pinned = "anthropic/claude-opus-5-5"
	if _, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Use the pinned model.", Model: pinned}); err != nil {
		t.Fatal(err)
	}
	if model := k.LastModel(session.ID); model != pinned {
		t.Fatalf("recorded model for pinned turn = %q", model)
	}
	data, err := os.ReadFile(k.llm.record)
	if err != nil {
		t.Fatal(err)
	}
	first, _, _ := strings.Cut(string(data), "\n")
	request := wire.Parse(first)
	if request["model"] != "mock" || wire.Int(request["max_tokens"]) != 64_000 || wire.Obj(request["output_config"])["effort"] != "high" {
		t.Fatalf("unexpected mock request: %s", first)
	}
	if !strings.Contains(first, `"type":"image"`) {
		t.Fatalf("mock request dropped the image: %s", first)
	}
}

func TestMockRecordsSupportedAnthropicFastMode(t *testing.T) {
	var fastModel ModelSpec
	fastModel.Fast.Tier = "fast"
	k, dir := mockKernel(t, strings.Repeat(`{"text":"Fixture reply."}`+"\n", 3), func(c *Config) {
		c.Titles = false
		c.Providers = map[string]Provider{"fixture": {
			API: "anthropic-messages", BaseURL: "https://example.invalid",
			Models: map[string]ModelSpec{"fast": fastModel, "standard": {}},
		}}
	})
	k.llm.record = filepath.Join(dir, "requests.jsonl")
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		model string
		fast  bool
		want  string
	}{
		{"fixture/fast", true, "fast"},
		{"fixture/fast", false, ""},
		{"fixture/standard", true, ""},
	}
	for _, tc := range cases {
		_, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Read the fixture.", Model: tc.model, Fast: new(tc.fast)})
		if err != nil {
			t.Fatalf("request for %s with fast=%t: %v", tc.model, tc.fast, err)
		}
	}
	data, err := os.ReadFile(k.llm.record)
	if err != nil {
		t.Fatal(err)
	}
	rows := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(rows) != len(cases) {
		t.Fatalf("recorded %d requests, want %d", len(rows), len(cases))
	}
	for i, row := range rows {
		if got := wire.Str(wire.Parse(row)["speed"]); got != cases[i].want {
			t.Errorf("request %d speed = %q, want %q", i+1, got, cases[i].want)
		}
	}
}

func TestMockRecordsSignedThinkingFromTheSelectedModel(t *testing.T) {
	const fixture = `{"content":[{"type":"thinking","thinking":"Check the fixture.","signature":"fixture-signature"},` +
		`{"type":"thinking","thinking":"Unsigned reasoning."},{"type":"text","text":"Done."}]}` + "\n"
	k, dir := mockKernel(t, fixture+strings.Repeat("{\"text\":\"Done.\"}\n", 2), func(c *Config) { c.Titles = false })
	k.llm.record = filepath.Join(dir, "requests.jsonl")
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	for _, model := range []string{"deepseek/deepseek-flash", "deepseek/deepseek-flash", "anthropic/claude-sonnet-4-6"} {
		if _, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Check the fixture.", Model: model}); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(k.llm.record)
	if err != nil {
		t.Fatal(err)
	}
	requests := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(requests) != 3 {
		t.Fatalf("recorded %d requests, want 3", len(requests))
	}
	if !strings.Contains(requests[1], `"signature":"fixture-signature"`) || strings.Contains(requests[1], "Unsigned reasoning.") {
		t.Fatal("second request should replay only the signed thinking block")
	}
	if strings.Contains(requests[2], `"thinking":"Check the fixture."`) || strings.Contains(requests[2], "fixture-signature") {
		t.Fatal("request to a different model should omit the thinking block")
	}
}

func TestMockReportsInvalidInputAndKeepsRecordedArguments(t *testing.T) {
	const key = "fixture-private-value"
	const raw = `{"path":"` + key
	t.Setenv("FIXTURE_API_KEY", key)
	k, dir := mockKernel(t, fmt.Sprintf(`{"tool":"write","input":{"path":"fixture.txt","content":"unexpected"},"invalid_input":%q}`, raw)+"\n"+
		`{"text":"Fixture complete."}`+"\n", func(c *Config) { c.Titles = false })
	k.llm.record = filepath.Join(dir, "requests.jsonl")
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Write the fixture.", Mode: "yolo"})
	if err != nil || result.Text != "Fixture complete." {
		t.Fatalf("turn: %+v, %v", result, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "fixture.txt")); !os.IsNotExist(err) {
		t.Fatalf("invalid tool call wrote the file, stat error: %v", err)
	}
	data, err := os.ReadFile(k.llm.record)
	if err != nil {
		t.Fatal(err)
	}
	rows := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(rows) != 2 {
		t.Fatalf("recorded %d requests, want 2", len(rows))
	}
	messages := wire.Arr(wire.Parse(rows[1])["messages"])
	if len(messages) != 3 {
		t.Fatalf("expected prompt, tool call and tool result: %s", wire.JSON(messages))
	}
	call := wire.Obj(wire.Arr(wire.Obj(messages[1])["content"])[0])
	response := wire.Obj(wire.Arr(wire.Obj(messages[2])["content"])[0])
	if args := wire.Obj(call["input"]); args["path"] != "fixture.txt" || args["content"] != "unexpected" {
		t.Fatalf("recorded tool arguments changed: %s", wire.JSON(call))
	}
	if response["is_error"] != true || !strings.Contains(wire.Str(response["content"]), fmt.Sprintf("INVALID_JSON: the tool input could not be parsed (%d bytes received)", len(raw))) {
		t.Fatalf("expected an invalid input result: %s", wire.JSON(response))
	}
	if strings.Contains(string(data), key) {
		t.Fatal("recorded model request includes the credential from malformed arguments")
	}
	events, err := k.Store.Events(session.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Kind != "assistant" {
			continue
		}
		invalid := wire.Obj(wire.ParseExact(event.Payload)["invalid_inputs"])
		if want := `{"path":"[REDACTED:FIXTURE_API_KEY]`; invalid[wire.Str(call["id"])] != want {
			t.Fatalf("saved malformed arguments = %v, want %q", invalid, want)
		}
		return
	}
	t.Fatal("session is missing the first model response")
}

func TestModelRequestsUseAdaControlEscapes(t *testing.T) {
	const (
		prompt  = "Check \b\f\x7f and literal \\b\\f."
		escaped = `"Check \u0008\u000c\u007f and literal \\b\\f."`
		ref     = "fixture/notes"
	)
	request := wire.Request{Messages: []wire.Message{{Role: "user", Content: []wire.Block{{Type: "text", Text: prompt}}}}}
	record := filepath.Join(t.TempDir(), "requests.jsonl")
	mock := &LLM{mock: []json.RawMessage{json.RawMessage(`{"text":"OK."}`)}, used: make([]bool, 1), record: record}
	result, err := mock.Complete(t.Context(), Config{}, ref, "", request, nil)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	recorded := strings.TrimSuffix(string(data), "\n")
	if !strings.Contains(recorded, escaped) || result.RequestBytes != len(recorded) || result.InputTokens != len(recorded)/4 {
		t.Fatalf("mock size %d and %d input tokens for %s", result.RequestBytes, result.InputTokens, recorded)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || !strings.Contains(string(body), escaped) {
			t.Errorf("model request = %s, error = %v", body, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		fmt.Fprint(w, `{"id":"msg_fixture","stop_reason":"end_turn","content":[{"type":"text","text":"OK."}]}`)
	}))
	defer server.Close()
	cfg := Config{Providers: map[string]Provider{"fixture": {API: "anthropic-messages", BaseURL: server.URL}}}
	llm := &LLM{client: server.Client()}
	if _, err := llm.Complete(t.Context(), cfg, ref, "", request, nil); err != nil {
		t.Fatal(err)
	}
}

func TestLocalModelURLChecksTheLoopbackPrefixAndHostname(t *testing.T) {
	for _, tc := range []struct {
		base string
		want bool
	}{
		{"http://localhost:9/v1", true},
		{"http://127.0.0.1:9/v1", true},
		{"http://127.0.0.10:9/v1", true},
		{"http://[::1]:9/v1", true},
		{"http://127.0.0.2:9/v1", false},
		{"http://LOCALHOST:9/v1", false},
		{"https://localhost:9/v1", false},
		{"http://localhost.example.invalid/v1", false},
		{"http://localhost@example.invalid/v1", false},
	} {
		if got := localModelURL(tc.base); got != tc.want {
			t.Errorf("localModelURL(%q) = %t, want %t", tc.base, got, tc.want)
		}
	}
}

func TestModelCostUsesSeparateFloatingPointRounding(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"content":"Fixture."},"finish_reason":"stop"}],"usage":{"prompt_tokens":32,"completion_tokens":12}}`)
	}))
	defer server.Close()
	model := ModelSpec{}
	model.Cost.Input, model.Cost.Output = 0.65, 13.8
	cfg := Config{Providers: map[string]Provider{
		"fixture": {API: "openai-completions", BaseURL: server.URL, Models: map[string]ModelSpec{"cost": model}},
	}}
	llm := LLM{client: server.Client()}
	result, err := llm.Complete(t.Context(), cfg, "fixture/cost", "", wire.Request{}, nil)
	if err != nil || result.Cost != 0.00018640000000000003 {
		t.Fatalf("model cost = %.20g, error = %v", result.Cost, err)
	}
}

func TestVercelFastCapabilityAndRequestEncoding(t *testing.T) {
	setupCatalogTest(t)
	t.Setenv("ADA_KEYCHAIN_FILE", t.TempDir()+"/keychain.json")
	t.Setenv("VERCEL_BASE_URL", "")
	for _, tc := range []struct {
		api, tier, gatewayTier string
	}{
		{"openai-completions", "priority", "priority"},
		{"openai-responses", "priority", ""},
		{"anthropic-messages", "fast", ""},
		{"google-generative-ai", "priority", ""},
	} {
		t.Run(tc.api, func(t *testing.T) {
			requests := make(chan wire.Object, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body wire.Object
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				requests <- body
				fmt.Fprint(w, `{"status":"completed"}`)
			}))
			defer server.Close()
			const ref = "vercel/fixture"
			model := ModelSpec{API: tc.api}
			model.Fast.Tier = tc.tier
			cfg := Config{Model: ref, Providers: map[string]Provider{
				"vercel": {API: "openai-completions", BaseURL: server.URL, Models: map[string]ModelSpec{"fixture": model}},
			}}
			choices := ModelChoices(cfg, ref, false)
			if len(choices) != 1 || choices[0].Spec.Fast.Tier != tc.tier || ModelDetails(cfg, ref).Fast.Tier != tc.tier {
				t.Fatalf("Vercel fast capability unavailable for %s: %v", tc.api, choices)
			}
			llm := LLM{client: server.Client()}
			if _, err := llm.Complete(t.Context(), cfg, ref, "", wire.Request{Fast: true}, nil); err != nil {
				t.Fatal(err)
			}
			body := <-requests
			gateway := wire.Obj(wire.Obj(body["providerOptions"])["gateway"])
			if wire.Str(gateway["serviceTier"]) != tc.gatewayTier || body["service_tier"] != nil || body["speed"] != nil {
				t.Fatalf("unexpected fast parameters: %v", body)
			}
		})
	}
}

func TestModelRequestCredentialHeaders(t *testing.T) {
	t.Setenv("ADA_KEYCHAIN_FILE", t.TempDir()+"/keychain.json")
	for _, key := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "GEMINI_API_KEY", "GOOGLE_API_KEY",
		"GOOGLE_GENERATIVE_AI_API_KEY", "OPENCODE_API_KEY", "OPENCODE_BASE_URL", "PROXY_BASE_URL"} {
		t.Setenv(key, "")
	}
	const fallbackBeta = "server-side-fallback-2026-07-01"
	cases := []struct {
		name, ref, api                string
		env                           map[string]string
		keyRef                        string
		providerEnv                   string
		authorization, key, googleKey string
		anthropicBeta                 string
	}{
		{
			name: "Anthropic OAuth fallback", ref: "anthropic/claude-opus-5-5", api: "anthropic-messages",
			env:           map[string]string{"ANTHROPIC_AUTH_TOKEN": "fixture-token"},
			authorization: "Bearer fixture-token", anthropicBeta: fallbackBeta + ",oauth-2025-04-20",
		},
		{
			name: "Anthropic key wins", ref: "anthropic/claude-opus-5-5", api: "anthropic-messages",
			env: map[string]string{"ANTHROPIC_API_KEY": "fixture-key", "ANTHROPIC_AUTH_TOKEN": "fixture-token"},
			key: "fixture-key", anthropicBeta: fallbackBeta,
		},
		{
			name: "Explicit key reference", ref: "anthropic/claude-opus-5-5", api: "anthropic-messages",
			env: map[string]string{"ANTHROPIC_AUTH_TOKEN": "fixture-token"}, keyRef: "ANTHROPIC_AUTH_TOKEN",
			key: "fixture-token", anthropicBeta: fallbackBeta,
		},
		{
			name: "Custom Messages provider key", ref: "proxy/claude", api: "anthropic-messages",
			env: map[string]string{"ANTHROPIC_AUTH_TOKEN": "fixture-token"}, providerEnv: "ANTHROPIC_AUTH_TOKEN",
			key: "fixture-token",
		},
		{
			name: "Gemini API key", ref: "google/gemini-pro-latest", api: "google-generative-ai",
			env: map[string]string{"GEMINI_API_KEY": "fixture-key"}, googleKey: "fixture-key",
		},
		{
			name: "OpenCode free Gemini", ref: "opencode/gemini-free", api: "google-generative-ai",
			authorization: "Bearer public",
		},
		{
			name: "OpenCode keyed Gemini", ref: "opencode/gemini-paid", api: "google-generative-ai",
			env: map[string]string{"OPENCODE_API_KEY": "fixture-key"}, googleKey: "fixture-key",
		},
		{
			name: "Local Gemini", ref: "proxy/gemini", api: "google-generative-ai",
			authorization: "Bearer local",
		},
		{
			name: "Local Completions", ref: "proxy/chat", api: "openai-completions",
			authorization: "Bearer local",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for key, value := range tc.env {
				t.Setenv(key, value)
			}
			headers := make(chan http.Header, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				headers <- r.Header.Clone()
				fmt.Fprint(w, `{}`)
			}))
			defer server.Close()
			provider, model := SplitModel(tc.ref)
			config := Provider{API: tc.api, BaseURL: server.URL, Models: map[string]ModelSpec{model: {}}}
			if tc.providerEnv != "" {
				config.Env = []string{tc.providerEnv}
			}
			if tc.keyRef != "" {
				config.APIKey = wire.Object{"env": tc.keyRef}
			}
			cfg := Config{Providers: map[string]Provider{provider: config}}
			llm := LLM{client: server.Client()}
			if _, err := llm.Complete(t.Context(), cfg, tc.ref, "", wire.Request{}, nil); err != nil {
				t.Fatal(err)
			}
			got := <-headers
			for name, want := range map[string]string{
				"Authorization": tc.authorization, "x-api-key": tc.key,
				"x-goog-api-key": tc.googleKey, "anthropic-beta": tc.anthropicBeta, "User-Agent": "ada/" + Version,
			} {
				if value := got.Get(name); value != want {
					t.Errorf("%s = %q, want %q", name, value, want)
				}
			}
		})
	}
}

func TestAnonymousCompletions(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Values("Authorization") != nil || r.Header.Get("Accept") != "text/event-stream" {
			t.Errorf("unexpected request headers: %v", r.Header)
		}
		var body wire.Object
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["model"] != "nested/model" || body["stream"] != true {
			t.Errorf("unexpected request: %v, %v", body, err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"O"}}]}

data: {"choices":[{"delta":{"content":"K"},"finish_reason":"stop"}]}

`)
	}))
	defer server.Close()
	home := t.TempDir()
	keys := filepath.Join(home, "keys.json")
	writeConfigFixture(t, filepath.Join(home, "ada", "config.json"), fmt.Sprintf(`{
		"model":"fixture/nested/model", "providers":{
			"fixture":{"api":"openai-completions","base_url":%q,"env":["FIXTURE_KEY"],"api_key":false},
			"ordinary":{"api":"openai-completions","base_url":%q}
		}}`, server.URL, server.URL))
	cfg, err := LoadConfigWithEnvironment(t.TempDir(), []string{
		"HOME=" + home, "XDG_CONFIG_HOME=" + home, "ADA_KEYCHAIN_FILE=" + keys, "ADA_OFFLINE=1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.CheckModelAccess(); err != nil {
		t.Fatal(err)
	}
	if info, ok := ProviderStatus(cfg, "fixture"); !ok || !info.Connected || info.Credential != "none (anonymous)" {
		t.Fatalf("provider = %+v, available = %t", info, ok)
	}
	writeConfigFixture(t, keys, `{"fixture":"stored-fixture-key"}`)
	cfg.env["FIXTURE_KEY"] = "environment-fixture-key"
	llm := LLM{client: server.Client()}
	var text strings.Builder
	_, err = llm.Complete(t.Context(), cfg, cfg.Model, "", wire.Request{Stream: true}, func(kind, delta string) {
		if kind == "text" {
			text.WriteString(delta)
		}
	})
	if err != nil || text.String() != "OK" {
		t.Fatalf("anonymous stream = %q, error = %v", text.String(), err)
	}
	cfg.Model = "ordinary/nested/model"
	if err := cfg.CheckModelAccess(); err == nil {
		t.Fatal("remote provider without explicit opt-in accepted a missing key")
	}
	if err := cfg.ApplyOptions([]byte(`{"providers":{"codex":{"api_key":false}}}`)); err == nil || !strings.Contains(err.Error(), "subscriptions require sign-in") {
		t.Fatalf("anonymous subscription override: %v", err)
	}
}

func TestModelRequestProviderHeaders(t *testing.T) {
	requests := make(chan *http.Request, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Clone(r.Context())
		fmt.Fprint(w, `{}`)
	}))
	defer server.Close()
	cfg := Config{
		env: environment{"ANTHROPIC_API_KEY": "fixture-key"},
		Providers: map[string]Provider{"anthropic": {
			BaseURL: server.URL,
			Headers: map[string]string{
				"host":              "fixture.example",
				"anthropic-beta":    "fixture-preview",
				"anthropic-version": "fixture-version",
				"User-Agent":        "fixture-client",
				"Content-Type":      "application/json; charset=utf-8",
			},
		}},
	}
	llm := LLM{client: server.Client()}
	if _, err := llm.Complete(t.Context(), cfg, "anthropic/claude-opus-5-5", "", wire.Request{}, nil); err != nil {
		t.Fatal(err)
	}
	req := <-requests
	if req.Host != "fixture.example" || req.URL.Path != "/messages" {
		t.Errorf("request = %s %s, want fixture.example /messages", req.Host, req.URL.Path)
	}
	if got := req.Header.Values("Anthropic-Beta"); !slices.Equal(got, []string{"server-side-fallback-2026-07-01", "fixture-preview"}) {
		t.Errorf("Anthropic-Beta = %q", got)
	}
	if got := req.Header.Values("Anthropic-Version"); !slices.Equal(got, []string{"2026-10-21", "fixture-version"}) {
		t.Errorf("Anthropic-Version = %q", got)
	}
	if req.UserAgent() != "fixture-client" || req.Header.Get("Content-Type") != "application/json; charset=utf-8" {
		t.Errorf("User-Agent = %q, Content-Type = %q", req.UserAgent(), req.Header.Get("Content-Type"))
	}
}

func TestAnthropicRequestMatchesInlineToolHeadersToItsBody(t *testing.T) {
	type request struct {
		body wire.Object
		beta string
	}
	requests := make(chan request, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body wire.Object
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "invalid fixture request", http.StatusBadRequest)
			return
		}
		requests <- request{body: body, beta: r.Header.Get("Anthropic-Beta")}
		fmt.Fprint(w, `{}`)
	}))
	defer server.Close()
	cfg := Config{env: environment{"ANTHROPIC_API_KEY": "fixture-key"}, Providers: map[string]Provider{"anthropic": {BaseURL: server.URL}}}
	llm := LLM{client: server.Client()}
	req := wire.Request{Messages: []wire.Message{
		{Role: "user", Content: []wire.Block{{Type: "text", Text: "Read the fixture."}}},
		{Role: "system", ToolAdditions: []string{"fixture_lookup"}},
	}}
	const fallback = "server-side-fallback-2026-07-01"
	for _, present := range []bool{true, false} {
		req.Tools = nil
		wantBeta := fallback
		if present {
			req.Tools = []wire.Tool{{Name: "fixture_lookup", Deferred: true}}
			wantBeta = "inline-tools-2026-09-15," + fallback
		}
		if _, err := llm.Complete(t.Context(), cfg, "anthropic/claude-opus-5-5", "", req, nil); err != nil {
			t.Fatal(err)
		}
		got := <-requests
		if got.beta != wantBeta {
			t.Errorf("available tool = %t: Anthropic-Beta = %q, want %q", present, got.beta, wantBeta)
		}
		messages := wire.Arr(got.body["messages"])
		if additions := strings.Contains(wire.JSON(messages), `"type":"tool_addition"`); additions != present {
			t.Errorf("available tool = %t: messages = %s", present, wire.JSON(messages))
		}
		if tools, exists := got.body["tools"]; exists != present || (present && wire.JSON(tools) != "[]") {
			t.Errorf("available tool = %t: tools = %v, present in request = %t", present, tools, exists)
		}
	}
}

func TestChatCompletionsPromptCache(t *testing.T) {
	t.Setenv("CHAT_FIXTURE_KEY", "local-fixture-key")
	t.Setenv("CHAT_FIXTURE_BASE_URL", "")
	cases := []struct {
		name, path, ttl, role, effortField string
		explicitMarkers                    bool
		wantMarkers                        bool
		wantCacheKey                       bool
		wantSessionHeader                  bool
	}{
		{"OpenAI extended cache", "api.openai.com", "1h", "developer", "reasoning_effort", false, false, true, false},
		{"OpenAI cache off", "api.openai.com", "off", "developer", "reasoning_effort", false, false, false, false},
		{"OpenRouter Claude cache", "openrouter.ai", "5m", "system", "reasoning", false, true, false, true},
		{"OpenRouter cache off", "openrouter.ai", "off", "system", "reasoning", false, false, false, true},
		{"configured proxy cache", "proxy", "1h", "system", "reasoning_effort", true, true, false, false},
		{"configured proxy cache off", "proxy", "off", "system", "reasoning_effort", true, false, false, false},
		{"OpenAI rules precede OpenRouter rules", "api.openai.com/openrouter.ai", "1h", "developer", "reasoning_effort", false, false, true, true},
		{"Groq rules precede Together rules", "groq.com/together", "5m", "system", "reasoning_effort", false, false, false, false},
		{"Together has no effort field", "together", "5m", "system", "", false, false, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			type request struct {
				body      wire.Object
				sessionID string
			}
			requests := make(chan request, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body wire.Object
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					http.Error(w, "invalid fixture request", http.StatusBadRequest)
					return
				}
				requests <- request{body: body, sessionID: r.Header.Get("x-session-id")}
				fmt.Fprint(w, `{"choices":[{"message":{"content":"reply"}}]}`)
			}))
			defer server.Close()
			const model = "anthropic/test"
			cfg := Config{Providers: map[string]Provider{"chat-fixture": {
				API: "openai-completions", BaseURL: server.URL + "/" + tc.path, Env: "CHAT_FIXTURE_KEY",
				CacheControl: tc.explicitMarkers, Models: map[string]ModelSpec{model: {Reasoning: true}},
			}}}
			llm := &LLM{client: server.Client()}
			req := wire.Request{System: "system", Session: "child-fixture", CacheKey: "root-fixture", Effort: "high", PromptCache: tc.ttl, Messages: []wire.Message{
				{Role: "user", Content: []wire.Block{{Type: "text", Text: "old"}}},
				{Role: "assistant", Content: []wire.Block{{Type: "text", Text: "reply"}}},
				{Role: "user", Content: []wire.Block{{Type: "text", Text: "new"}}},
			}}
			if _, err := llm.Complete(t.Context(), cfg, "chat-fixture/"+model, "", req, nil); err != nil {
				t.Fatal(err)
			}
			got := <-requests
			messages := wire.Arr(got.body["messages"])
			if role := wire.Obj(messages[0])["role"]; role != tc.role {
				t.Errorf("system role = %v, want %q", role, tc.role)
			}
			if tc.role == "developer" && got.body["store"] != false {
				t.Errorf("OpenAI store = %v, want false", got.body["store"])
			}
			if effort, routerEffort := wire.Str(got.body["reasoning_effort"]), wire.Str(wire.Obj(got.body["reasoning"])["effort"]); (effort != "") != (tc.effortField == "reasoning_effort") || (routerEffort != "") != (tc.effortField == "reasoning") {
				t.Errorf("reasoning_effort = %q, reasoning.effort = %q, want field %q", effort, routerEffort, tc.effortField)
			}
			if (got.sessionID == req.CacheKey) != tc.wantSessionHeader ||
				(got.body["prompt_cache_key"] == req.CacheKey) != tc.wantCacheKey ||
				(got.body["prompt_cache_retention"] == "24h") != tc.wantCacheKey {
				t.Errorf("unexpected cache routing: header=%q key=%v ttl=%v",
					got.sessionID, got.body["prompt_cache_key"], got.body["prompt_cache_retention"])
			}
			for i, msg := range messages {
				parts := wire.Arr(wire.Obj(msg)["content"])
				var marker wire.Object
				if len(parts) > 0 {
					marker = wire.Obj(wire.Obj(parts[0])["cache_control"])
				}
				want := tc.wantMarkers && (i == 0 || i == len(messages)-1)
				if (marker != nil) != want ||
					(want && (marker["type"] != "ephemeral" || (marker["ttl"] == "1h") != (tc.ttl == "1h"))) {
					t.Errorf("message %d cache marker = %v", i, marker)
				}
			}
		})
	}
}

func TestGeminiRequestPreservesModelResourcePaths(t *testing.T) {
	type request struct {
		target string
		level  string
	}
	requests := make(chan request, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body wire.Object
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "invalid fixture request", http.StatusBadRequest)
			return
		}
		thinking := wire.Obj(wire.Obj(body["generationConfig"])["thinkingConfig"])
		requests <- request{target: r.RequestURI, level: wire.Str(thinking["thinkingLevel"])}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"candidates\":[{\"finishReason\":\"STOP\",\"content\":{\"parts\":[{\"text\":\"reply\"}]}}]}\n\n")
	}))
	defer server.Close()
	cfg := Config{Providers: map[string]Provider{"fixture": {
		API: "google-generative-ai", BaseURL: server.URL, Models: map[string]ModelSpec{},
	}}}
	llm := LLM{client: server.Client()}
	for _, tc := range []struct {
		model, path string
	}{
		{"chat", "chat"},
		{"team/chat", "team/chat"},
		{"team%2Fchat", "team%2Fchat"},
		{"团队/chat model", "%E5%9B%A2%E9%98%9F/chat%20model"},
		{"团队/team%2Fchat", "%E5%9B%A2%E9%98%9F/team%2Fchat"},
		{"team%2Fchat model", "team%2Fchat%20model"},
	} {
		t.Run(tc.model, func(t *testing.T) {
			cfg.Providers["fixture"].Models[tc.model] = ModelSpec{Reasoning: true, Efforts: []string{"mäßig"}}
			if _, err := llm.Complete(t.Context(), cfg, "fixture/"+tc.model, "", wire.Request{Stream: true, Effort: "mäßig"}, nil); err != nil {
				t.Fatal(err)
			}
			got := <-requests
			want := request{target: "/models/" + tc.path + ":streamGenerateContent?alt=sse", level: "MäßIG"}
			if got != want {
				t.Errorf("request = %+v, want %+v", got, want)
			}
		})
	}
}

func TestAttachmentsForOldCatalogEntries(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "local-fixture-key")
	t.Setenv("OPENAI_BASE_URL", "")
	t.Setenv("FIXTURE_BASE_URL", "")
	requests := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "could not read fixture request", http.StatusBadRequest)
			return
		}
		requests <- string(body)
		fmt.Fprint(w, `{"status":"completed"}`)
	}))
	defer server.Close()
	var cfg Config
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	writeConfigFixture(t, ModelCatalogPath(), fmt.Sprintf(`{
		"fixture":{"base_url":%[1]q,"api":"openai-completions","models":{
			"gemini":{"images":true,"api":"google-generative-ai"},
			"disabled":{"images":true,"api":"google-generative-ai","pdf":false,"audio":false},
			"null":{"images":true,"api":"google-generative-ai","pdf":null,"audio":null},
			"anthropic":{"images":true,"api":"anthropic-messages"},
			"responses":{"images":true,"api":"openai-responses"},
			"chat":{"images":true}
		}},
		"openai":{"base_url":%[1]q,"api":"openai-responses","models":{"old":{"images":true}}}
	}`, server.URL))
	if err := cfg.applyCatalog(); err != nil {
		t.Fatal(err)
	}
	llm := &LLM{client: server.Client()}
	const pdf, audio = "cGRmLWZpeHR1cmU=", "YXVkaW8tZml4dHVyZQ=="
	request := wire.Request{Messages: []wire.Message{{Role: "user", Content: []wire.Block{
		{Type: "text", Text: "Compare these attachments."},
		{Type: "document", Title: "notes.pdf", Source: wire.Object{"type": "base64", "media_type": "application/pdf", "data": pdf}},
		{Type: "audio", Title: "clip.wav", Source: wire.Object{"type": "base64", "media_type": "audio/wav", "data": audio}},
	}}}}
	for _, tc := range []struct {
		ref        string
		pdf, audio bool
	}{
		{"fixture/disabled", false, false},
		{"fixture/gemini", true, true},
		{"fixture/null", false, false},
		{"fixture/anthropic", true, false},
		{"fixture/responses", false, false},
		{"fixture/chat", false, false},
		{"openai/old", true, false},
	} {
		t.Run(tc.ref, func(t *testing.T) {
			if details := ModelDetails(cfg, tc.ref); details.PDF != tc.pdf || details.Audio != tc.audio {
				t.Errorf("model details PDF=%t audio=%t, want PDF=%t audio=%t", details.PDF, details.Audio, tc.pdf, tc.audio)
			}
			if _, err := llm.Complete(t.Context(), cfg, tc.ref, "", request, nil); err != nil {
				t.Fatal(err)
			}
			body := <-requests
			if hasPDF, hasAudio := strings.Contains(body, pdf), strings.Contains(body, audio); hasPDF != tc.pdf || hasAudio != tc.audio {
				t.Errorf("sent PDF=%t audio=%t, want PDF=%t audio=%t", hasPDF, hasAudio, tc.pdf, tc.audio)
			}
			if !tc.pdf && !strings.Contains(body, "does not accept PDFs") || !tc.audio && !strings.Contains(body, "does not accept audio") {
				t.Error("expected an omission placeholder for each unsupported attachment")
			}
		})
	}
}
