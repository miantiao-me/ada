package ada

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"

	"github.com/miantiao-me/ada/src/wire"
)

var effortLevels = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

func ValidEffort(level string) bool { return slices.Contains(effortLevels, level) }

func (m ModelSpec) ReasoningEffort(want string) string {
	if !m.Reasoning && len(m.Efforts) == 0 {
		return ""
	}
	return m.effort(want)
}

func (m ModelSpec) effort(want string) string {
	if len(m.Efforts) == 0 || slices.Contains(m.Efforts, want) {
		return want
	}
	rank := slices.Index(effortLevels, want)
	best := m.Efforts[0]
	bestRank := -1
	for _, level := range m.Efforts {
		i := slices.Index(effortLevels, level)
		if i <= rank && i > bestRank {
			best, bestRank = level, i
		}
	}
	return best
}

const (
	catalogFreshness   = time.Hour
	catalogRetryDelay  = 5 * time.Minute
	catalogDownloadMax = 64 << 20
)

const defaultCatalogURL = "https://ada.agi.li/v1/models.json"
const upstreamCatalogURL = "https://oi.egoist.dev/v1/models.json"

type catalogMeta struct {
	Source  string `json:"source"`
	ETag    string `json:"etag"`
	Checked int64  `json:"checked"`
}

type catalogRefresh struct {
	updated bool
	next    time.Time
}

type catalogRefreshError struct {
	message string
	cause   error
}

func (e catalogRefreshError) Error() string { return e.message }
func (e catalogRefreshError) Unwrap() error { return e.cause }

const (
	catalogDownloadFailed = "download failed"
	catalogWriteFailed    = "cannot write the cache"
)

type liveCatalog struct {
	mu      sync.Mutex
	path    string
	file    os.FileInfo
	entries orderedObject[Provider]
	config  Config
	opened  bool
	loaded  bool
	err     error
}

func ModelCatalogPath() string { return environment(nil).modelCatalogPath() }

func (env environment) modelCatalogPath() string {
	return filepath.Join(env.cacheDir(), "catalog.json")
}

func RefreshModels(ctx context.Context) error {
	if os.Getenv("ADA_OFFLINE") != "" {
		return errors.New("ADA_OFFLINE is set")
	}
	_, err := refreshCatalog(ctx, false)
	return err
}

func refreshCatalog(ctx context.Context, revalidate bool) (catalogRefresh, error) {
	return environment(nil).refreshCatalog(ctx, revalidate)
}

func (env environment) refreshCatalog(ctx context.Context, revalidate bool) (catalogRefresh, error) {
	if override := env.get("ADA_MODELS_URL"); override != "" {
		return env.refreshCatalogFrom(ctx, revalidate, override)
	}
	return env.refreshCatalogFrom(ctx, revalidate, defaultCatalogURL, upstreamCatalogURL)
}

func (env environment) refreshCatalogFrom(ctx context.Context, revalidate bool, target string, fallbacks ...string) (catalogRefresh, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cache := env.modelCatalogPath()
	dir := filepath.Dir(cache)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return catalogRefresh{}, catalogRefreshError{catalogWriteFailed, err}
	}
	lock := flock.New(cache + ".lock")
	if _, err := lock.TryLockContext(ctx, 25*time.Millisecond); err != nil {
		return catalogRefresh{}, catalogRefreshError{catalogWriteFailed, err}
	}
	defer lock.Close()

	targets := append([]string{target}, fallbacks...)
	metadata := filepath.Join(dir, "catalog.meta.json")
	var meta catalogMeta
	if _, err := os.Stat(cache); err == nil {
		if err := decodeFile(metadata, &meta); err != nil {
			meta = catalogMeta{}
		}
		due := time.Unix(meta.Checked, 0).Add(catalogFreshness)
		if revalidate && due.After(time.Now()) && slices.ContainsFunc(targets, func(url string) bool {
			return catalogSourceKey(url) == meta.Source
		}) {
			return catalogRefresh{next: due}, nil
		}
	}

	base := env.newHTTPTransport()
	defer base.CloseIdleConnections()
	var res *http.Response
	var err error
	var source, etag string
	for i, url := range targets {
		source, etag = catalogSourceKey(url), ""
		if revalidate && source == meta.Source {
			etag = meta.ETag
		}
		res, err = fetchCatalog(ctx, base, url, etag)
		if i == len(targets)-1 || ctx.Err() != nil {
			break
		}
		if err != nil {
			continue
		}
		status := res.StatusCode
		if status != http.StatusNotFound && status != http.StatusForbidden && status != http.StatusTooManyRequests && status/100 != 5 {
			break
		}
		res.Body.Close()
	}
	if err != nil {
		return catalogRefresh{}, catalogRefreshError{catalogDownloadFailed, err}
	}
	defer func() { res.Body.Close() }()
	if res.StatusCode == http.StatusNotModified && etag != "" {
		meta.Checked = time.Now().Unix()
		_ = writeJSONFile(metadata, meta)
		return catalogRefresh{next: time.Unix(meta.Checked, 0).Add(catalogFreshness)}, nil
	}
	if res.StatusCode != http.StatusOK {
		return catalogRefresh{}, catalogRefreshError{catalogDownloadFailed, fmt.Errorf("HTTP %d", res.StatusCode)}
	}
	if err := wire.DecodeHTTPBody(res, wire.WebAcceptEncoding); err != nil {
		return catalogRefresh{}, catalogRefreshError{catalogDownloadFailed, err}
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, catalogDownloadMax+1))
	if err != nil {
		return catalogRefresh{}, catalogRefreshError{catalogDownloadFailed, err}
	}
	if len(b) > catalogDownloadMax {
		return catalogRefresh{}, catalogRefreshError{catalogDownloadFailed, errors.New("model catalog exceeds 64 MiB")}
	}
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) == 0 || trimmed[0] != '{' || !wire.ValidJSONText(b) {
		return catalogRefresh{}, errors.New("the registry is not valid JSON")
	}
	if _, err := decodeCachedRegistry(b, orderedObject[Provider]{}, nil, true); err != nil {
		return catalogRefresh{}, err
	}
	updated := !catalogFileMatches(cache, b)
	if updated {
		// An interruption between the writes must leave no old validator for the new body.
		if err := os.Remove(metadata); err != nil && !errors.Is(err, os.ErrNotExist) {
			return catalogRefresh{}, catalogRefreshError{catalogWriteFailed, err}
		}
		if err := atomicWrite(cache, b, 0600); err != nil {
			return catalogRefresh{}, catalogRefreshError{catalogWriteFailed, err}
		}
	}
	checked := catalogMeta{Source: source, ETag: res.Header.Get("ETag"), Checked: time.Now().Unix()}
	if updated || checked != meta {
		_ = writeJSONFile(metadata, checked)
	}
	return catalogRefresh{updated: updated, next: time.Unix(checked.Checked, 0).Add(catalogFreshness)}, nil
}

func catalogFileMatches(path string, body []byte) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(body)) {
		return false
	}
	current, err := readFileLimited(path, int64(len(body)))
	return err == nil && bytes.Equal(current, body)
}

func catalogSourceKey(url string) string {
	// Bind validators to their source without storing URLs that may contain credentials.
	return fmt.Sprintf("%x", sha256.Sum256([]byte(url)))
}

func fetchCatalog(ctx context.Context, transport http.RoundTripper, target, etag string) (*http.Response, error) {
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	for hops := 0; ; hops++ {
		req, err := http.NewRequestWithContext(ctx, "GET", target, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "ada")
		req.Header.Set("Accept-Encoding", wire.WebAcceptEncoding)
		if etag != "" {
			req.Header.Set("If-None-Match", etag)
		}
		res, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		location := res.Header.Get("Location")
		if res.StatusCode < 300 || res.StatusCode >= 400 || res.StatusCode == http.StatusNotModified ||
			hops == 3 || !(strings.HasPrefix(location, "http://") || strings.HasPrefix(location, "https://")) {
			return res, nil
		}
		res.Body.Close()
		target = location
	}
}

func (c *Config) applyCatalog() error {
	catalog := c.liveCatalog
	if catalog == nil {
		catalog = &liveCatalog{}
	}
	entries, loaded, err := catalog.read(c.env.modelCatalogPath())
	if c.liveCatalog != nil || err == nil || c.catalog == nil && len(entries.values) > 0 {
		c.catalog, c.catalogOrder, c.catalogLoaded = entries.values, entries.order, loaded
	}
	return err
}

func (c *liveCatalog) read(path string) (orderedObject[Provider], bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	err := c.load(path)
	c.opened = true
	return c.entries, c.loaded, err
}

func (c *liveCatalog) load(path string) error {
	if path != c.path {
		c.path, c.file = path, nil
		c.entries, c.loaded, c.err = orderedObject[Provider]{}, false, nil
		c.opened = false
	}
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if c.file != nil && os.SameFile(c.file, info) &&
		c.file.Size() == info.Size() && c.file.ModTime().Equal(info.ModTime()) {
		return c.err
	}
	data, err := io.ReadAll(io.LimitReader(file, catalogDownloadMax+1))
	if err != nil {
		return err
	}
	if len(data) > catalogDownloadMax {
		return errors.New("model catalog exceeds 64 MiB")
	}
	var config *Config
	if c.opened {
		config = &c.config
	}
	c.entries, err = decodeCachedRegistry(data, c.entries, config, false)
	c.file, c.err = info, err
	c.loaded = c.loaded || err == nil
	return err
}

type registryReader struct {
	*json.Decoder
	hasModels bool
}

func decodeCachedRegistry(data []byte, previous orderedObject[Provider], config *Config, requireModels bool) (orderedObject[Provider], error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		if !wire.ValidJSONText(data) {
			return previous, errors.New("invalid model catalog JSON")
		}
		return previous, nil
	}
	decoder := registryReader{Decoder: json.NewDecoder(bytes.NewReader(data))}
	decoder.UseNumber()
	if _, err := decoder.Token(); err != nil {
		return previous, err
	}
	// In-flight turns keep reading their original snapshot.
	out := orderedObject[Provider]{
		values: maps.Clone(previous.values),
		order:  slices.Clone(previous.order),
	}
	if out.values == nil {
		out.values = make(map[string]Provider)
	}
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return out, err
		}
		object, err := decoder.readObject()
		if err != nil {
			return out, err
		}
		if !object {
			continue
		}
		name := key.(string)
		provider, exists := out.values[name]
		if !exists {
			provider = providers[name]
		}
		var configured bool
		if config != nil {
			_, configured = config.Providers[name]
			configured = configured || config.env.sdkProviderBaseURL(name) != ""
			if configured {
				// Refreshes keep the defaults already selected by the user.
				active := *config
				active.catalog = map[string]Provider{name: provider}
				provider = providerConfig(active, name)
			}
		}
		err = decoder.readProvider(name, &provider, configured)
		out.set(name, provider)
		if err != nil {
			return out, err
		}
	}
	if _, err := decoder.Token(); err != nil {
		return out, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return out, errors.New("invalid model catalog JSON")
	}
	if requireModels && !decoder.hasModels {
		return out, errors.New("the registry does not contain models")
	}
	return out, nil
}

// Consume an opening object token or skip a value that cannot contain entries.
func (decoder *registryReader) readObject() (bool, error) {
	token, err := decoder.Token()
	if err != nil {
		return false, err
	}
	if token == json.Delim('{') {
		return true, nil
	}
	if token == json.Delim('[') {
		var ignored json.RawMessage
		for decoder.More() {
			if err := decoder.Decode(&ignored); err != nil {
				return false, err
			}
		}
		_, err = decoder.Token()
	}
	return false, err
}

func (decoder *registryReader) readProvider(name string, provider *Provider, configured bool) error {
	oldAPI, oldBaseURL := registryAPI(provider.API), provider.BaseURL
	provider.API = oldAPI
	list := orderedObject[ModelSpec]{values: make(map[string]ModelSpec, len(provider.Models)), order: provider.orderedModelIDs()}
	for id, spec := range provider.Models {
		spec.API = registryAPI(cmp.Or(spec.API, oldAPI))
		spec.BaseURL = cmp.Or(spec.BaseURL, oldBaseURL)
		list.values[id] = spec
	}
	defer func() { provider.Models, provider.modelOrder = list.values, list.order }()

	var newAPI, newBaseURL string
	modelsStart := len(list.order)
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		field := token.(string)
		if field == "models" {
			provider.BaseURL = cmp.Or(provider.BaseURL, registryDefaultBaseURL(name))
			object, err := decoder.readObject()
			if err != nil {
				return err
			}
			if object {
				modelsStart = len(list.order)
				if err := decoder.readModels(name, *provider, &list); err != nil {
					return err
				}
			}
			continue
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return err
		}
		if field == "name" {
			provider.Name = cmp.Or(configString(value), provider.Name)
		}
		if configured {
			continue
		}
		switch field {
		case "api":
			if api := configString(value); api != "" {
				newAPI = registryAPI(api)
				provider.API = newAPI
			}
		case "base_url":
			if endpoint := configString(value); endpoint != "" {
				newBaseURL = strings.TrimRight(endpoint, "/")
				provider.BaseURL = newBaseURL
			}
		case "env":
			if env := configStrings(configArray(value)); len(env) > 0 {
				provider.Env = env
			}
		}
	}
	if _, err := decoder.Token(); err != nil {
		return err
	}
	provider.BaseURL = cmp.Or(provider.BaseURL, registryDefaultBaseURL(name))
	// Late defaults can change the routes of newly added models in the last
	// models object. Attachment support was decided when each model was read.
	for _, id := range list.order[modelsStart:] {
		spec := list.values[id]
		if newAPI != "" && spec.API == oldAPI {
			spec.API = newAPI
		}
		if newBaseURL != "" && strings.TrimRight(spec.BaseURL, "/") == oldBaseURL {
			spec.BaseURL = newBaseURL
		}
		list.values[id] = spec
	}
	return nil
}

func (decoder *registryReader) readModels(provider string, defaults Provider, list *orderedObject[ModelSpec]) error {
	var raw json.RawMessage
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return err
		}
		if err := decoder.Decode(&raw); err != nil {
			return err
		}
		var spec ModelSpec
		if err := spec.UnmarshalJSON(raw); err != nil {
			return err
		}
		id := key.(string)
		if provider != "" && id != "" && configKind(raw) == '{' {
			decoder.hasModels = true
		}
		spec.Name = cmp.Or(spec.Name, id)
		spec.API = cmp.Or(spec.API, defaults.API)
		// Keep explicit overrides until selection, even if trimming their slashes leaves an empty address.
		spec.BaseURL = cmp.Or(spec.BaseURL, defaults.BaseURL)
		list.set(id, spec.withInferredMedia(provider, spec.API))
	}
	_, err := decoder.Token()
	return err
}

func registryAPI(api string) string {
	switch api {
	case "anthropic-messages", "openai-responses", "openai-completions", "google-generative-ai",
		"anthropic", "openai", "responses", "openai-compatible", "chat", "google", "gemini":
		return canonicalWireAPI(api)
	default:
		return "unsupported"
	}
}

func registryDefaultBaseURL(name string) string {
	switch name {
	case "xai":
		return "https://api.x.ai/v1"
	case "groq":
		return "https://api.groq.com/openai/v1"
	case "mistral":
		return "https://api.mistral.ai/v1"
	case "cerebras":
		return "https://api.cerebras.ai/v1"
	case "vercel":
		return "https://ai-gateway.vercel.sh/v1"
	}
	return providers[name].BaseURL
}

func (c Config) HasModelCatalog() bool { return c.catalogLoaded }

func (c Config) WithModelCatalog() Config {
	_ = c.applyCatalog()
	return c
}

func (env environment) modelCatalogAge() (time.Duration, bool) {
	info, err := os.Stat(env.modelCatalogPath())
	if err != nil {
		return 0, false
	}
	return time.Since(info.ModTime()), true
}

func canonicalModelRef(c Config, ref string) string {
	if ref != "" && !strings.Contains(ref, "/") {
		for _, id := range []string{"anthropic", "openai", "google", "xai", "mistral", "deepseek"} {
			if _, ok := providerConfig(c, id).Models[ref]; ok {
				return id + "/" + ref
			}
		}
		for _, id := range providerIDs(c) {
			if _, ok := providerConfig(c, id).Models[ref]; ok {
				return id + "/" + ref
			}
		}
	}
	if ref == legacyGrokBuildRef || ref == "grok-build" {
		// An account catalog can replace the bundled model with a current one.
		p := providerConfig(c, "grok")
		_, legacy := p.Models["grok-build"]
		_, current := p.Models[grokBuildReplacement]
		if !legacy && current && p.BaseURL == providers["grok"].BaseURL {
			return "grok/" + grokBuildReplacement
		}
	}
	return ref
}

func ResolveModel(c Config, ref string) (string, bool) {
	_ = c.applyCatalog()
	return resolveModel(c, ref)
}

func (c *Config) SetModel(ctx context.Context, requested string) (ModelSpec, error) {
	return c.setModel(ctx, requested, false)
}

func (c *Config) CheckLocalModel() error {
	if c.usesMockFallback(c.Model) {
		return nil
	}
	ref, ok := ResolveModel(*c, c.Model)
	_, err := c.selectModel(c.Model, ref, ok)
	return err
}

func (c *Config) setModel(ctx context.Context, requested string, lazyCatalog bool) (ModelSpec, error) {
	if !lazyCatalog || !c.hasExactModel(requested) {
		_ = c.applyCatalog()
	}
	ref, ok := resolveModel(*c, requested)
	if !ok && !c.HasModelCatalog() && c.env.get("ADA_OFFLINE") == "" {
		if _, err := c.env.refreshCatalog(ctx, false); err == nil && c.applyCatalog() == nil {
			ref, ok = resolveModel(*c, requested)
		}
	}
	return c.selectModel(requested, ref, ok)
}

func (c *Config) selectModel(requested, ref string, ok bool) (ModelSpec, error) {
	if !ok {
		return ModelSpec{}, fmt.Errorf("unknown model %q (try `ada models`, or use provider/model)", requested)
	}
	details := ModelDetails(*c, ref)
	if !supportedWireAPI(details.API) {
		return ModelSpec{}, fmt.Errorf("%s uses an API ada does not speak yet", requested)
	}
	c.Model = ref
	return details, nil
}

func (c Config) hasExactModel(ref string) bool {
	provider, id, qualified := strings.Cut(canonicalModelRef(c, ref), "/")
	if !qualified || provider == "" {
		return false
	}
	_, ok := providerConfig(c, provider).Models[id]
	return ok
}

func resolveModel(c Config, ref string) (string, bool) {
	ref = canonicalModelRef(c, ref)
	provider, id, qualified := strings.Cut(ref, "/")
	if !qualified || provider == "" {
		return "", false
	}
	p := providerConfig(c, provider)
	if _, listed := p.Models[id]; listed || p.BaseURL != "" && supportedWireAPI(p.API) {
		return ref, true
	}
	return "", false
}

func (k *Kernel) RefreshCatalogInBackground(ready func()) {
	env, catalog := k.Config.env, k.Config.liveCatalog
	if env.get("ADA_OFFLINE") != "" || env.get("ADA_MOCK_SCRIPT") != "" || k.ctx.Err() != nil {
		return
	}
	now := time.Now()
	k.mu.Lock()
	if now.Before(k.catalogNextCheck) {
		k.mu.Unlock()
		return
	}
	k.catalogNextCheck = now.Add(catalogRetryDelay)
	k.mu.Unlock()
	go func() {
		result, err := env.refreshCatalog(k.ctx, true)
		if catalog != nil && (result.updated || err == nil) {
			_, _, _ = catalog.read(env.modelCatalogPath())
		}
		k.mu.Lock()
		k.catalogNextCheck = result.next
		if err != nil {
			k.catalogNextCheck = time.Now().Add(catalogRetryDelay)
		}
		k.mu.Unlock()
		// Another process may have published the catalog while this one was waiting for the lock.
		if ready != nil && (result.updated || err == nil) {
			ready()
		}
	}()
}

func (env environment) releaseURL(override, def string) string {
	if v := env.get(override); v != "" {
		return strings.TrimRight(v, "/")
	}
	return def
}

// Built-in model metadata from the Oi v0.1.22 baseline.
const builtinCatalog = `{
 "anthropic": {"name":"Anthropic","api":"anthropic-messages","base_url":"https://api.anthropic.com/v1","env":["ANTHROPIC_API_KEY"],"models":{
   "claude-opus-5-5":   {"name":"Claude Opus 5.5","context":1000000,"max_output":128000,"efforts":["low","medium","high","xhigh","max"],"temperature":false,"images":true,"pdf":true,"cost":{"input":4,"output":20,"cache_read":0.2,"cache_write":5},"fast":{"tier":"fast","factor":2}},
   "claude-fable-5-2":  {"name":"Claude Fable 5.2","context":1000000,"max_output":128000,"efforts":["low","medium","high","xhigh","max"],"temperature":false,"images":true,"pdf":true,"cost":{"input":8,"output":40,"cache_read":0.2,"cache_write":10},"fast":{"tier":"fast","factor":2}},
   "claude-sonnet-5-5": {"name":"Claude Sonnet 5.5","context":1000000,"max_output":128000,"efforts":["low","medium","high","xhigh","max"],"temperature":false,"images":true,"pdf":true,"cost":{"input":2,"output":10,"cache_read":0.1,"cache_write":2.5}},
   "claude-haiku-5-5":  {"name":"Claude Haiku 5.5","context":1000000,"max_output":128000,"efforts":["low","medium","high","xhigh","max"],"temperature":false,"images":true,"pdf":true,"cost":{"input":0.1,"output":0.5,"cache_read":0.01,"cache_write":0.125}}}},
 "openai": {"name":"OpenAI","api":"openai-responses","base_url":"https://api.openai.com/v1","env":["OPENAI_API_KEY"],"models":{
   "gpt-6.2-sol":   {"name":"GPT-6.2 Sol","context":1050000,"max_output":128000,"efforts":["none","low","medium","high","xhigh","max"],"images":true,"pdf":true,"fast":{"tier":"priority","factor":2}},
   "gpt-6.1-terra": {"name":"GPT-6.1 Terra","context":400000,"max_output":128000,"efforts":["none","low","medium","high","xhigh"],"images":true,"pdf":true,"fast":{"tier":"priority","factor":2}}}},
 "google": {"name":"Google","api":"google-generative-ai","base_url":"https://generativelanguage.googleapis.com/v1beta","env":["GEMINI_API_KEY","GOOGLE_API_KEY","GOOGLE_GENERATIVE_AI_API_KEY"],"models":{
   "gemini-pro-latest":   {"name":"Gemini Pro (latest)","context":1048576,"max_output":65536,"efforts":["low","medium","high"],"images":true,"pdf":true,"audio":true},
   "gemini-flash-latest": {"name":"Gemini Flash (latest)","context":1048576,"max_output":65536,"efforts":["minimal","low","medium","high"],"images":true,"pdf":true,"audio":true}}},
 "opencode": {"name":"OpenCode Zen","api":"openai-responses","base_url":"https://opencode.ai/inference/openai/v1","env":["OPENCODE_API_KEY"],"models":{
   "claude-opus-5-5": {"name":"Claude Opus 5.5","context":1000000,"max_output":128000,"efforts":["low","medium","high","xhigh","max"],"temperature":false,"images":true,"pdf":true,"cost":{"input":4,"output":20,"cache_read":0.2,"cache_write":5},"fast":{"tier":"fast","factor":2},"api":"anthropic-messages","base_url":"https://opencode.ai/inference/anthropic/v1"}}},
 "deepseek": {"name":"DeepSeek","api":"openai-completions","base_url":"https://api.deepseek.com","env":["DEEPSEEK_API_KEY"],"models":{
   "deepseek-flash":  {"name":"DeepSeek V4.1 Flash","context":1000000,"max_output":384000,"efforts":["low","high","max"],"temperature":false,"images":true,"cost":{"input":0.3,"output":1.2,"cache_read":0.006}},
   "deepseek-v4-pro": {"name":"DeepSeek V4 Pro","context":1000000,"max_output":384000,"efforts":["low","high","max"],"temperature":false,"cost":{"input":1.32,"output":3.96,"cache_read":0.044}}}},
 "codex": {"name":"ChatGPT subscription (Codex)","api":"openai-responses","base_url":"https://chatgpt.com/backend-api/codex","models":{
   "gpt-6.2-sol":   {"name":"GPT-6.2-Sol","context":500000,"max_output":128000,"efforts":["low","medium","high","xhigh","max"],"temperature":false,"images":true},
   "gpt-6.2-astra": {"name":"GPT-6.2-Astra","context":272000,"max_output":128000,"efforts":["low","medium","high","xhigh","max"],"temperature":false,"images":true},
   "gpt-6.1-terra": {"name":"GPT-6.1 Terra","context":500000,"max_output":128000,"efforts":["low","medium","high","xhigh","max"],"temperature":false,"images":true}}},
 "grok": {"name":"Grok subscription","api":"openai-responses","base_url":"https://cli-chat-proxy.grok.com/v1","models":{
   "grok-build": {"name":"Grok Build","context":256000,"max_output":64000,"reasoning":true,"images":true}}},
 "openrouter": {"name":"OpenRouter","api":"openai-completions","base_url":"https://openrouter.ai/api/v1","env":["OPENROUTER_API_KEY"],"models":{}},
 "ollama": {"name":"Ollama (local)","api":"openai-completions","base_url":"http://127.0.0.1:11434/v1","env":["OLLAMA_API_KEY"],"models":{}},
 "lmstudio": {"name":"LM Studio (local)","api":"openai-completions","base_url":"http://127.0.0.1:1234/v1","env":["LMSTUDIO_API_KEY"],"models":{}}
}`
