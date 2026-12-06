package ada

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

const catalogFixture = `{"fixture":{"api":"openai-completions","base_url":"https://example.test/v1","models":{"model":{}}}}`

func TestModelDetailsOmitUnusedEffort(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	cfg := Config{Providers: map[string]Provider{
		"fixture": {Models: map[string]ModelSpec{"plain": {}, "reasoning": {Reasoning: true}}},
	}}
	for model, want := range map[string]string{"fixture/plain": "", "fixture/reasoning": "medium"} {
		if got := ModelDetails(cfg, model).ReasoningEffort("medium"); got != want {
			t.Fatalf("%s: selected %q, want %q", model, got, want)
		}
	}
}

func setupCatalogTest(t *testing.T) string {
	t.Helper()
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("ADA_OFFLINE", "")
	t.Setenv("ADA_MOCK_SCRIPT", "")
	return filepath.Join(CacheDir(), "catalog.meta.json")
}

func expireCatalog(t *testing.T, path string) {
	t.Helper()
	var meta catalogMeta
	if err := decodeFile(path, &meta); err != nil {
		t.Fatal(err)
	}
	meta.Checked = time.Now().Add(-2 * catalogFreshness).Unix()
	if err := writeJSONFile(path, meta); err != nil {
		t.Fatal(err)
	}
}

func catalogRequestTag(t *testing.T, requests <-chan string) string {
	t.Helper()
	select {
	case tag := <-requests:
		return tag
	default:
		t.Fatal("refresh did not reach the catalog server")
		return ""
	}
}

func TestCatalogRevalidation(t *testing.T) {
	metadata := setupCatalogTest(t)
	requests := make(chan string, 10)
	badBody := make(chan string, 1)
	encoder, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	compressed := encoder.EncodeAll([]byte(catalogFixture), nil)
	encoder.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Accept-Encoding"); got != "gzip, deflate, zstd" {
			t.Errorf("Accept-Encoding = %q", got)
		}
		tag := r.Header.Get("If-None-Match")
		requests <- tag
		if tag == `"fixture-v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"fixture-v1"`)
		select {
		case body := <-badBody:
			_, _ = io.WriteString(w, body)
		default:
			w.Header().Set("Content-Encoding", "zstd")
			_, _ = w.Write(compressed)
		}
	}))
	defer server.Close()
	t.Setenv("ADA_MODELS_URL", server.URL)
	if err := RefreshModels(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := catalogRequestTag(t, requests); got != "" {
		t.Fatalf("explicit refresh sent If-None-Match %q", got)
	}
	before, err := os.Stat(ModelCatalogPath())
	if err != nil {
		t.Fatal(err)
	}
	if res, err := refreshCatalog(t.Context(), true); err != nil || res.updated || len(requests) != 0 {
		t.Fatalf("fresh cache made a request or changed: %+v, %v", res, err)
	}
	expireCatalog(t, metadata)
	res, err := refreshCatalog(t.Context(), true)
	if err != nil || res.updated || !res.next.After(time.Now()) {
		t.Fatalf("revalidation did not extend planned recheck: %+v, %v", res, err)
	}
	if got := catalogRequestTag(t, requests); got != `"fixture-v1"` {
		t.Fatalf("conditional request sent If-None-Match %q", got)
	}
	after, err := os.Stat(ModelCatalogPath())
	if err != nil || !os.SameFile(before, after) || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("304 rewrote the catalog: %v", err)
	}
	beforeMeta, err := os.ReadFile(metadata)
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{
		`{}`,
		strings.TrimSuffix(catalogFixture, "}"),
		`{"error":{"message":"The registry is temporarily unavailable"}}`,
		`{"openai":{"name":"OpenAI"}}`,
		`{"fixture":{"models":{"invalid":3}}}`,
	} {
		badBody <- body
		if err := RefreshModels(t.Context()); err == nil {
			t.Fatalf("accepted an invalid catalog: %q", body)
		}
		if got := catalogRequestTag(t, requests); got != "" {
			t.Fatalf("explicit refresh sent If-None-Match %q", got)
		}
		if got, err := os.ReadFile(ModelCatalogPath()); err != nil || string(got) != catalogFixture {
			t.Fatalf("failed refresh lost the working cache: %q, %v", got, err)
		}
		if got, err := os.ReadFile(metadata); err != nil || string(got) != string(beforeMeta) {
			t.Fatalf("failed refresh changed the cache validators: %q, %v", got, err)
		}
	}
}

func TestCatalogUsesUpstreamUntilReleaseCatalogIsAvailable(t *testing.T) {
	metadata := setupCatalogTest(t)
	var releaseStatus atomic.Int32
	releaseStatus.Store(http.StatusNotFound)
	requests := make(chan string, 16)
	releaseBody := strings.Replace(catalogFixture, `"model"`, `"release-model"`, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tag := r.Header.Get("If-None-Match")
		requests <- r.URL.Path + " " + tag
		switch r.URL.Path {
		case "/release":
			status := releaseStatus.Load()
			if status == 0 {
				conn, _, err := http.NewResponseController(w).Hijack()
				if err != nil {
					t.Errorf("close the fixture connection: %v", err)
					return
				}
				_ = conn.Close()
				return
			}
			if status != http.StatusOK {
				w.WriteHeader(int(status))
				return
			}
			w.Header().Set("ETag", `"release"`)
			_, _ = io.WriteString(w, releaseBody)
		case "/upstream":
			w.Header().Set("ETag", `"upstream"`)
			if tag == `"upstream"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			_, _ = io.WriteString(w, catalogFixture)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	refresh := func(t *testing.T, revalidate, updated bool, want ...string) {
		t.Helper()
		result, err := environment(nil).refreshCatalogFrom(t.Context(), revalidate, server.URL+"/release", server.URL+"/upstream")
		if err != nil || result.updated != updated {
			t.Fatalf("catalog refresh = %+v, %v, want updated=%t", result, err, updated)
		}
		for _, request := range want {
			if got := catalogRequestTag(t, requests); got != request {
				t.Fatalf("request = %q, want %q", got, request)
			}
		}
		if len(requests) != 0 {
			t.Fatalf("made %d unexpected requests", len(requests))
		}
	}
	refresh(t, false, true, "/release ", "/upstream ")
	refresh(t, true, false)
	expireCatalog(t, metadata)
	refresh(t, true, false, "/release ", `/upstream "upstream"`)
	for _, status := range []int32{http.StatusForbidden, http.StatusTooManyRequests, http.StatusServiceUnavailable, 0} {
		t.Run(strconv.Itoa(int(status)), func(t *testing.T) {
			releaseStatus.Store(status)
			expireCatalog(t, metadata)
			refresh(t, true, false, "/release ", `/upstream "upstream"`)
		})
	}
	releaseStatus.Store(http.StatusOK)
	expireCatalog(t, metadata)
	refresh(t, true, true, "/release ")
	t.Setenv("ADA_MODELS_URL", server.URL+"/missing")
	if err := RefreshModels(t.Context()); err == nil {
		t.Fatal("accepted a missing custom catalog")
	}
	if got := catalogRequestTag(t, requests); got != "/missing " || len(requests) != 0 {
		t.Fatalf("custom refresh routed to %q with %d additional requests", got, len(requests))
	}
	if got, err := os.ReadFile(ModelCatalogPath()); err != nil || string(got) != releaseBody {
		t.Fatalf("cached release catalog = %q, %v", got, err)
	}
}

func TestCatalogRetainsValidEntriesAndModelOrder(t *testing.T) {
	setupCatalogTest(t)
	const body = `{
		"unsupported-entry": 13,
		"anthropic": {
			"models": {"fixture": {"images": true}},
			"api": "chat",
			"base_url": "https://fixture.test/v1"
		},
		"duplicate": {
			"api": "anthropic", "base_url": "https://first.example.test",
			"models": {"z": {"images": true}, "m": {"max_output": 50}},
			"api": "chat", "base_url": "https://second.example.test",
			"models": {"m": {"max_output": 100}}
		},
		"ignored": null,
		"duplicate": {"models":{"a":{}}}
	}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, body)
	}))
	defer server.Close()
	t.Setenv("ADA_MODELS_URL", server.URL)
	if err := RefreshModels(t.Context()); err != nil {
		t.Fatal(err)
	}
	cfg := (Config{}).WithModelCatalog()
	if !cfg.HasModelCatalog() || !slices.Equal(cfg.catalogOrder, []string{"anthropic", "duplicate"}) {
		t.Fatalf("catalog status: loaded=%t, order=%v", cfg.HasModelCatalog(), cfg.catalogOrder)
	}
	model := ModelDetails(cfg, "anthropic/fixture")
	if model.API != "openai-completions" || model.BaseURL != "https://fixture.test/v1" || !model.PDF {
		t.Fatalf("model routing and media support = %+v", model)
	}
	first := ModelDetails(cfg, "duplicate/z")
	if first.API != "anthropic-messages" || first.BaseURL != "https://first.example.test" || !first.PDF {
		t.Fatalf("first models object was lost or rerouted: %+v", first)
	}
	replacement := ModelDetails(cfg, "duplicate/m")
	if replacement.API != "openai-completions" || replacement.BaseURL != "https://second.example.test" || replacement.MaxOutput != 100 {
		t.Fatalf("replacement model did not inherit the current defaults: %+v", replacement)
	}
	var ids []string
	for _, row := range rpcModels(cfg) {
		if id, _ := row["modelId"].(string); strings.HasPrefix(id, "duplicate/") {
			ids = append(ids, id)
		}
	}
	if !slices.Equal(ids, []string{"duplicate/z", "duplicate/m", "duplicate/a"}) {
		t.Fatalf("ACP model order = %v", ids)
	}
}

func TestCatalogKeepsCompleteModelsBeforeBrokenTail(t *testing.T) {
	for name, body := range map[string]string{
		"between providers": strings.TrimSuffix(catalogFixture, "}") + `,"unfinished":`,
		"inside provider":   strings.TrimSuffix(catalogFixture, "}}}") + `,"unfinished":`,
	} {
		t.Run(name, func(t *testing.T) {
			setupCatalogTest(t)
			writeConfigFixture(t, ModelCatalogPath(), body)
			cfg := (Config{}).WithModelCatalog()
			if cfg.HasModelCatalog() {
				t.Fatal("the incomplete registry should still be eligible for refresh")
			}
			var ids []string
			for _, row := range rpcModels(cfg) {
				if id, _ := row["modelId"].(string); strings.HasPrefix(id, "fixture/") {
					ids = append(ids, id)
				}
			}
			if !slices.Equal(ids, []string{"fixture/model"}) {
				t.Fatalf("models retained before the broken tail = %v", ids)
			}
		})
	}
}

func TestCatalogAppliesRepeatedModelFieldsInOrder(t *testing.T) {
	setupCatalogTest(t)
	writeConfigFixture(t, ModelCatalogPath(), `{
		"fixture": {
			"api": "chat", "base_url": "https://provider.example.test",
			"models": {"entry": {
				"name": "Fixture", "name": null,
				"api": "openai-responses", "api": null,
				"base_url": "https://model.example.test/", "base_url": false,
				"efforts": ["low", "high"], "efforts": false,
				"cost": {"input": 0.5, "cache_read": 0.1},
				"cost": {"input": null, "output": 1.2}, "cost": null,
				"fast": {"tier": "priority", "factor": 3},
				"fast": {"tier": false, "factor": 0}, "fast": null
			}}
		}
	}`)
	cfg := (Config{}).WithModelCatalog()
	spec := ModelDetails(cfg, "fixture/entry")
	if spec.Name != "Fixture" || spec.API != "openai-responses" || spec.BaseURL != "https://model.example.test" {
		t.Fatalf("model lost its valid metadata: %+v", spec)
	}
	if !spec.Reasoning || !slices.Equal(spec.Efforts, []string{"low", "high"}) {
		t.Fatalf("reasoning and efforts = %t, %v", spec.Reasoning, spec.Efforts)
	}
	if spec.Cost.Input != 0 || spec.Cost.Output != 1.2 || spec.Cost.CacheRead != 0.1 ||
		spec.Fast.Tier != "priority" || spec.Fast.Factor != 3 {
		t.Fatalf("cost and fast pricing = %+v, %+v", spec.Cost, spec.Fast)
	}
}

func TestCatalogRefreshFollowsUpToThreeAbsoluteRedirects(t *testing.T) {
	setupCatalogTest(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/registry":
			_, _ = io.WriteString(w, catalogFixture)
		case "/relative":
			w.Header().Set("Location", "/registry")
			w.WriteHeader(http.StatusFound)
		default:
			hops, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/hop/"))
			if err != nil || hops < 1 {
				http.NotFound(w, r)
				return
			}
			next := "/registry"
			if hops > 1 {
				next = fmt.Sprintf("/hop/%d", hops-1)
			}
			w.Header().Set("Location", "http://"+r.Host+next)
			w.WriteHeader(http.StatusFound)
		}
	}))
	defer server.Close()
	for _, test := range []struct {
		path string
		ok   bool
	}{{"/hop/3", true}, {"/hop/4", false}, {"/relative", false}} {
		t.Setenv("ADA_MODELS_URL", server.URL+test.path)
		err := RefreshModels(t.Context())
		if (err == nil) != test.ok {
			t.Errorf("%s: refresh error = %v, want success = %t", test.path, err, test.ok)
		}
		if got, err := os.ReadFile(ModelCatalogPath()); err != nil || string(got) != catalogFixture {
			t.Fatalf("%s: cache = %q, %v", test.path, got, err)
		}
	}
}

func TestCatalogValidatorsAreBoundToSourceAndCache(t *testing.T) {
	metadata := setupCatalogTest(t)
	requests := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Header.Get("If-None-Match")
		w.Header().Set("ETag", fmt.Sprintf("%q", r.URL.Path))
		_, _ = io.WriteString(w, catalogFixture)
	}))
	defer server.Close()
	refresh := func(path, wantTag string, wantUpdated bool) {
		t.Helper()
		t.Setenv("ADA_MODELS_URL", server.URL+path)
		result, err := refreshCatalog(t.Context(), true)
		if err != nil || result.updated != wantUpdated {
			t.Fatalf("refreshing %s: %+v, %v, want updated=%t", path, result, err, wantUpdated)
		}
		if got := catalogRequestTag(t, requests); got != wantTag {
			t.Fatalf("request to %s sent If-None-Match %q, want %q", path, got, wantTag)
		}
	}
	refresh("/first", "", true)
	before, err := os.Stat(ModelCatalogPath())
	if err != nil {
		t.Fatal(err)
	}
	refresh("/second", "", false)
	expireCatalog(t, metadata)
	refresh("/second", `"/second"`, false)
	after, err := os.Stat(ModelCatalogPath())
	if err != nil || !os.SameFile(before, after) || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("200 with unchanged content rewrote the catalog: %v", err)
	}
	if err := os.Remove(ModelCatalogPath()); err != nil {
		t.Fatal(err)
	}
	refresh("/second", "", true)
}

func TestCatalogBackgroundDeduplicatesConcurrentRequests(t *testing.T) {
	setupCatalogTest(t)
	requests := make(chan struct{}, 3)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- struct{}{}
		select {
		case <-release:
			_, _ = io.WriteString(w, catalogFixture)
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	t.Setenv("ADA_MODELS_URL", server.URL)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	first, other := &Kernel{ctx: ctx}, &Kernel{ctx: ctx}
	finished := make(chan struct{}, 3)
	onReady := func() { finished <- struct{}{} }
	first.RefreshCatalogInBackground(onReady)
	select {
	case <-requests:
	case <-ctx.Done():
		t.Fatal("background request did not start")
	}
	first.RefreshCatalogInBackground(onReady)
	other.RefreshCatalogInBackground(onReady)
	close(release)
	for range 2 {
		select {
		case <-finished:
		case <-ctx.Done():
			t.Fatal("no notification after the catalog became available")
		}
	}
	first.RefreshCatalogInBackground(onReady)
	select {
	case <-requests:
		t.Fatal("catalog lookup caused a repeated catalog request")
	case <-finished:
		t.Fatal("catalog lookup repeated a fresh check")
	case <-time.After(100 * time.Millisecond):
	}
	if got, err := os.ReadFile(ModelCatalogPath()); err != nil || string(got) != catalogFixture {
		t.Fatalf("publication = %q, %v", got, err)
	}
}

func TestLiveCatalogMergesRefreshUntilKernelReopens(t *testing.T) {
	setupCatalogTest(t)
	cache := ModelCatalogPath()
	writeConfigFixture(t, cache, `{"fixture":{
		"base_url":"http://127.0.0.1:1/before","api":"chat",
		"models":{"old":{},"shared":{"max_output":8}}
	}}`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"fixture":{
			"base_url":"http://127.0.0.1:1/after","api":"chat",
			"models":{"shared":{"max_output":17},"new":{}}
		}}`)
	}))
	defer server.Close()
	t.Setenv("ADA_MODELS_URL", server.URL)
	dir := t.TempDir()
	k, err := OpenWithOptions(dir, ":memory:", Config{Model: "fixture/old"}, OpenOptions{SkipMCPConfig: true})
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()
	before := k.Config.WithModelCatalog()
	ready := make(chan struct{}, 1)
	k.RefreshCatalogInBackground(func() { ready <- struct{}{} })
	select {
	case <-ready:
	case <-time.After(3 * time.Second):
		t.Fatal("background catalog refresh did not finish")
	}
	after := k.Config.WithModelCatalog()
	if old := ModelDetails(after, "fixture/old"); old.BaseURL != "http://127.0.0.1:1/before" {
		t.Fatalf("retained model lost its route: %+v", old)
	}
	if shared := ModelDetails(after, "fixture/shared"); shared.BaseURL != "http://127.0.0.1:1/after" || shared.MaxOutput != 17 {
		t.Fatalf("updated model did not get its new metadata: %+v", shared)
	}
	if shared := ModelDetails(before, "fixture/shared"); shared.BaseURL != "http://127.0.0.1:1/before" || shared.MaxOutput != 8 {
		t.Fatalf("refresh changed a snapshot already in use: %+v", shared)
	}
	list := func(cfg Config) []string {
		var ids []string
		for _, row := range rpcModels(cfg) {
			if id, _ := row["modelId"].(string); strings.HasPrefix(id, "fixture/") {
				ids = append(ids, id)
			}
		}
		return ids
	}
	if got := list(k.Config); !slices.Equal(got, []string{"fixture/old", "fixture/shared", "fixture/new"}) {
		t.Fatalf("live ACP catalog = %v", got)
	}
	reopened, err := OpenWithOptions(dir, ":memory:", after, OpenOptions{SkipMCPConfig: true})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if got := list(reopened.Config); !slices.Equal(got, []string{"fixture/shared", "fixture/new"}) {
		t.Fatalf("new kernel kept models absent from its disk cache: %v", got)
	}
}

func TestLiveCatalogKeepsConfiguredRoutes(t *testing.T) {
	setupCatalogTest(t)
	cache := ModelCatalogPath()
	writeConfigFixture(t, cache, `{"fixture":{
		"base_url":"https://before.example.test","api":"chat","models":{"old":{}}
	}}`)
	cfg := Config{Providers: map[string]Provider{"fixture": {BaseURL: "https://configured.example.test"}}}
	k, err := OpenWithOptions(t.TempDir(), ":memory:", cfg, OpenOptions{SkipMCPConfig: true})
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()
	if err := atomicWrite(cache, []byte(`{"fixture":{
		"base_url":"https://after.example.test","api":"anthropic",
		"models":{"new":{},"separate":{"base_url":"https://model.example.test"}}
	}}`), 0600); err != nil {
		t.Fatal(err)
	}
	loaded := k.Config.WithModelCatalog()
	for ref, want := range map[string]string{
		"fixture/old":      "https://configured.example.test",
		"fixture/new":      "https://configured.example.test",
		"fixture/separate": "https://model.example.test",
	} {
		if model := ModelDetails(loaded, ref); model.BaseURL != want || model.API != "openai-completions" {
			t.Errorf("%s route = %s %s, want openai-completions %s", ref, model.API, model.BaseURL, want)
		}
	}
}

func TestSetModelResolvesColdCatalogAndKeepsPreviousSelectionOnError(t *testing.T) {
	setupCatalogTest(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{
			"fixture":{"api":"chat","base_url":"https://example.test/v1","models":{"pick-me":{}}},
			"openai":{"models":{"unusable":{"api":"unsupported"}}},
			"retired":{"api":"unsupported","base_url":"https://example.test/retired","models":{"old":{}}}
		}`)
	}))
	defer server.Close()
	t.Setenv("ADA_MODELS_URL", server.URL)
	cfg := Config{Model: DefaultModel}
	details, err := cfg.SetModel(t.Context(), "pick-me")
	if err != nil || cfg.Model != "fixture/pick-me" || details.API != "openai-completions" {
		t.Fatalf("selection = %q, API %q, err %v", cfg.Model, details.API, err)
	}
	if _, err = cfg.SetModel(t.Context(), "unusable"); err == nil || !strings.Contains(err.Error(), "unusable uses an API ada does not speak yet") {
		t.Fatalf("unsupported model alias yielded %v", err)
	}
	if _, err = cfg.SetModel(t.Context(), "retired/unlisted"); err == nil || !strings.Contains(err.Error(), `unknown model "retired/unlisted"`) {
		t.Fatalf("unlisted model on an unsupported provider yielded %v", err)
	}
	if cfg.Model != "fixture/pick-me" {
		t.Fatalf("failed selection changed the model to %q", cfg.Model)
	}
	details, err = cfg.SetModel(t.Context(), "fixture/")
	if err != nil || cfg.Model != "fixture/" || details.API != "openai-completions" ||
		details.Context != defaultModelContext || details.MaxOutput != defaultModelMaxOutput {
		t.Fatalf("provider default selection = %q, %+v, %v", cfg.Model, details, err)
	}
}

func TestResumeModelRefreshesColdCatalogAndFallsBackWhenUnavailable(t *testing.T) {
	setupCatalogTest(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{
			"fixture":{"api":"openai-completions","base_url":"https://example.test/v1","models":{"model":{}}},
			"openai":{"models":{"retired":{"api":"unsupported"}}}
		}`)
	}))
	defer server.Close()
	t.Setenv("ADA_MODELS_URL", server.URL)
	workspace := t.TempDir()
	cfg := Config{Model: DefaultModel}
	k, err := Open(workspace, ":memory:", cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	saveModel := func(ref string) {
		t.Helper()
		if _, err := k.Store.Append(t.Context(), session.ID, "assistant", map[string]string{"src": "openai-completions|" + ref}, 0, 0, false); err != nil {
			t.Fatal(err)
		}
	}
	saveModel("fixture/model")
	if unavailable := k.ResumeModel(t.Context(), session.ID, &cfg); unavailable != "" || cfg.Model != "fixture/model" {
		t.Fatalf("restored %q, unavailable %q", cfg.Model, unavailable)
	}
	for _, ref := range []string{"openai/retired", "withdrawn/model"} {
		saveModel(ref)
		if unavailable := k.ResumeModel(t.Context(), session.ID, &cfg); unavailable != ref || cfg.Model != "fixture/model" {
			t.Fatalf("saved %q, retained %q, unavailable %q", ref, cfg.Model, unavailable)
		}
	}
}

func TestRegistryModelRoutingKeepsExistingAndExplicitRoutes(t *testing.T) {
	setupCatalogTest(t)
	t.Setenv("ADA_OFFLINE", "1")
	t.Setenv("OPENAI_BASE_URL", "")
	t.Setenv("FRESH_BASE_URL", "")
	if err := atomicWrite(ModelCatalogPath(), []byte(`{
		"openai": {
			"models": {"gpt-6.1-terra": {}, "chat": {}, "empty-endpoint": {"base_url":"///"}},
			"api": "chat", "base_url": "https://example.test/openai"
		},
		"fresh": {
			"api": "chat", "base_url": "https://example.test/fresh",
			"models": {
				"inherited": {"api": "unsupported"},
				"pinned": {"api": "anthropic", "base_url": "https://example.test/pinned"},
				"empty-endpoint": {"base_url":"///"}
			}
		},
		"bare": {"base_url": "https://example.test/bare", "models": {"unavailable": {}}}
	}`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Model: DefaultModel}
	for _, route := range []struct{ ref, api, endpoint string }{
		{"openai/gpt-6.2-sol", "openai-responses", "https://api.openai.com/v1"},
		{"openai/gpt-6.1-terra", "openai-responses", "https://api.openai.com/v1"},
		{"openai/chat", "openai-completions", "https://example.test/openai"},
		{"openai/empty-endpoint", "openai-completions", ""},
		{"fresh/inherited", "openai-completions", "https://example.test/fresh"},
		{"fresh/pinned", "anthropic-messages", "https://example.test/pinned"},
		{"fresh/empty-endpoint", "openai-completions", "https://example.test/fresh"},
	} {
		got, err := cfg.SetModel(t.Context(), route.ref)
		if err != nil || got.API != route.api || got.BaseURL != route.endpoint {
			t.Errorf("%s routed to %s %s, want %s %s: %v", route.ref, got.API, got.BaseURL, route.api, route.endpoint, err)
		}
	}
	if _, err := cfg.SetModel(t.Context(), "bare/unavailable"); err == nil {
		t.Fatal("selected a catalog entry without a supported API")
	}
}
