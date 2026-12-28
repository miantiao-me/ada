package ada

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/miantiao-me/ada/src/wire"
)

type LLM struct {
	mu          sync.Mutex
	mock        []json.RawMessage
	used        []bool
	mockCalls   int
	record      string
	client      *http.Client
	transport   *http.Transport
	replay      *replayState
	env         environment
	secrets     trackedSecrets
	retryNotice func(string)
}

func NewLLM() (*LLM, error) {
	return newLLM(Config{})
}

func newLLM(cfg Config) (*LLM, error) {
	env := cfg.env
	transport := env.newHTTPTransport()
	l := &LLM{env: env, transport: transport, client: &http.Client{
		Transport:     newModelTransport(transport),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	if cfg.UsesMockProvider() {
		path := env.get("ADA_MOCK_SCRIPT")
		if path == "" {
			return nil, errors.New("provider=mock needs ADA_MOCK_SCRIPT")
		}
		const mockScriptLimit = (64 << 20) - 1
		data, err := readFileLimited(path, mockScriptLimit)
		if err != nil {
			return nil, fmt.Errorf("cannot read mock script %s", path)
		}
		l.mock = []json.RawMessage{}
		for raw := range bytes.SplitSeq(data, []byte{'\n'}) {
			if line := bytes.Trim(raw, " \t\r\n"); len(line) != 0 && !bytes.HasPrefix(line, []byte("//")) {
				l.mock = append(l.mock, json.RawMessage(line))
			}
		}
		l.used = make([]bool, len(l.mock))
		l.record = env.get("ADA_MOCK_RECORD")
	}
	return l, nil
}

var providers, builtinProviderOrder = func() (map[string]Provider, []string) {
	var result orderedObject[Provider]
	if err := json.Unmarshal([]byte(builtinCatalog), &result); err != nil {
		panic(err)
	}
	for name, provider := range result.values {
		for id, spec := range provider.Models {
			provider.Models[id] = spec.withInferredMedia(name, provider.API)
		}
	}
	return result.values, result.order
}()

func ResolveProvider(c Config, name string) (Provider, string) {
	p := providerConfig(c, name)
	return p, c.env.providerKey(p, name).value
}

type modelCredential struct {
	value, source string
	bearer        bool
}

func (env environment) providerKey(p Provider, name string) modelCredential {
	return env.resolveProviderKey(p, name, env.getSecret)
}

func (env environment) resolveProviderKey(p Provider, name string, getSecret func(string) (string, error)) modelCredential {
	if key := wire.Str(p.APIKey); key != "" {
		return modelCredential{value: key, source: "config"}
	}
	if ref := wire.Obj(p.APIKey); ref != nil {
		if variable := wire.Str(ref["env"]); variable != "" {
			if key := env.get(variable); key != "" {
				return modelCredential{value: key, source: variable}
			}
		} else if name := wire.Str(ref["keychain"]); name != "" {
			if key, err := getSecret(name); err == nil && key != "" {
				return modelCredential{value: key, source: "stored key"}
			}
		}
	}
	if name == "anthropic" && env.get("ANTHROPIC_API_KEY") == "" {
		if token := env.get("ANTHROPIC_AUTH_TOKEN"); token != "" {
			return modelCredential{value: token, source: "ANTHROPIC_AUTH_TOKEN", bearer: true}
		}
	}
	for _, variable := range providerEnvs(p) {
		if v := env.get(variable); v != "" {
			return modelCredential{value: v, source: variable}
		}
	}
	if key, err := getSecret(name); err == nil && key != "" {
		return modelCredential{value: key, source: "stored key"}
	}
	return modelCredential{}
}

func localModelURL(base string) bool {
	if !strings.HasPrefix(base, "http://localhost") && !strings.HasPrefix(base, "http://127.0.0.1") && !strings.HasPrefix(base, "http://[::1]") {
		return false
	}
	// Validate the hostname as well, since an external host can share a prefix.
	endpoint, err := url.Parse(base)
	if err != nil || endpoint.User != nil {
		return false
	}
	host := endpoint.Hostname()
	return host == "localhost" || net.ParseIP(host).IsLoopback()
}

func keylessModelCredential(p Provider, provider string, model ModelSpec) modelCredential {
	switch {
	case provider == "opencode" && model.Cost.Input == 0 && model.Cost.Output == 0:
		return modelCredential{value: "public", source: "none (free tier)", bearer: apiKind(p.API) != "anthropic"}
	case provider != "opencode" && localModelURL(p.BaseURL):
		return modelCredential{value: "local", source: "none (local)", bearer: true}
	default:
		return modelCredential{}
	}
}

func missingModelCredential(p Provider, provider string) error {
	keys := cmp.Or(strings.Join(providerEnvs(p), " or "), "an API key")
	return fmt.Errorf("no credentials for %s: set %s, or run `ada secret set %s`", provider, keys, provider)
}

func providerEnvs(p Provider) []string {
	switch e := p.Env.(type) {
	case string:
		return []string{e}
	case []string:
		return e
	case []any:
		var names []string
		for _, v := range e {
			if name := wire.Str(v); name != "" {
				names = append(names, name)
			}
		}
		return names
	}
	return nil
}

func providerConfig(c Config, name string) Provider {
	p := providers[name]
	if name == "typesafeai" {
		p = Provider{Name: "TypeSafe", API: "typesafe-system-one", BaseURL: "https://api.typesafe.ai/v1", Env: []string{"TYPESAFE_API_KEY"}}
	} else if _, ok := subscriptions[name]; ok {
		if cached := c.env.subscriptionModels(name); len(cached.values) > 0 {
			p.Models, p.modelOrder = cached.values, cached.order
		}
	} else if cached, ok := c.catalog[name]; ok {
		p = cached
	}
	sdkBase := c.env.sdkProviderBaseURL(name)
	if sdkBase != "" {
		p.Models = inheritedModelRoutes(p, "", true)
		p.BaseURL = sdkBase
	}
	if u, ok := c.Providers[name]; ok {
		if !supportedWireAPI(p.API) && p.API != "typesafe-system-one" && p.API != "decisions" && u.API == "" {
			p.API = "openai-completions"
		}
		if u.API != "" || u.BaseURL != "" {
			p.Models = inheritedModelRoutes(p, u.API, false)
		}
		p = mergeProvider(p, u)
	}
	p.BaseURL = strings.TrimRight(p.BaseURL, "/")
	if p.API == "" && p.BaseURL != "" {
		p.API = "openai-completions"
	}
	p.API = canonicalWireAPI(p.API)
	return p
}

func (env environment) sdkProviderBaseURL(name string) string {
	switch name {
	case "anthropic":
		base := strings.TrimRight(env.get("ANTHROPIC_BASE_URL"), "/")
		if base != "" && !strings.HasSuffix(base, "/v1") {
			base += "/v1"
		}
		return base
	case "openai":
		return strings.TrimRight(env.get("OPENAI_BASE_URL"), "/")
	case "google":
		return strings.TrimRight(env.get("GOOGLE_GEMINI_BASE_URL"), "/")
	default:
		return ""
	}
}

func inheritedModelRoutes(p Provider, api string, allEndpoints bool) map[string]ModelSpec {
	models := maps.Clone(p.Models)
	for id, model := range models {
		if api != "" {
			model.API = api
		}
		if api != "" || allEndpoints || strings.TrimRight(model.BaseURL, "/") == strings.TrimRight(p.BaseURL, "/") {
			model.BaseURL = ""
		}
		models[id] = model
	}
	return models
}

func mergeProvider(base, override Provider) Provider {
	base.Name = cmp.Or(override.Name, base.Name)
	base.API = cmp.Or(override.API, base.API)
	base.BaseURL = cmp.Or(override.BaseURL, base.BaseURL)
	if override.Env != nil {
		base.Env = override.Env
	}
	if override.APIKey != nil {
		base.APIKey = override.APIKey
	}
	base.CacheControl = base.CacheControl || override.CacheControl
	base.Headers = mergeConfigMap(base.Headers, override.Headers)
	if len(override.Models) > 0 {
		list := orderedObject[ModelSpec]{values: make(map[string]ModelSpec, len(base.Models)+len(override.Models)), order: base.orderedModelIDs()}
		maps.Copy(list.values, base.Models)
		for _, id := range override.orderedModelIDs() {
			list.set(id, override.Models[id])
		}
		base.Models, base.modelOrder = list.values, list.order
	}
	return base
}

func apiKind(api string) string {
	switch api {
	case "anthropic", "anthropic-messages", "messages":
		return "anthropic"
	case "openai", "openai-responses", "responses":
		return "responses"
	case "openai-compatible", "openai-completions", "chat-completions", "completions", "chat":
		return "completions"
	case "gemini", "google", "google-generative-ai", "generate-content":
		return "gemini"
	}
	return api
}

func canonicalWireAPI(api string) string {
	switch apiKind(api) {
	case "anthropic":
		return "anthropic-messages"
	case "responses":
		return "openai-responses"
	case "completions":
		return "openai-completions"
	case "gemini":
		return "google-generative-ai"
	}
	return api
}

func supportedWireAPI(api string) bool {
	switch apiKind(api) {
	case "anthropic", "completions", "responses", "gemini":
		return true
	}
	return false
}

const mockFallbackRef = "mock/mock"

var mockFallbackSpec = ModelSpec{
	API: "anthropic-messages", Reasoning: true, MaxOutput: 64000,
	Images: true, PDF: true, Audio: true,
}

func (c Config) usesMockFallback(ref string) bool {
	return c.mockFallbackModel != nil && ref == *c.mockFallbackModel
}

func (c Config) modelEndpoint(provider, model string, fallback bool) (Provider, ModelSpec) {
	if fallback {
		return Provider{API: mockFallbackSpec.API, BaseURL: mockFallbackSpec.BaseURL}, mockFallbackSpec
	}
	p := providerConfig(c, provider)
	spec := p.modelSpec(provider, model)
	p.API, p.BaseURL = spec.API, spec.BaseURL
	return p, spec
}

func modelSettings(c Config, ref string) ModelSpec {
	if c.usesMockFallback(ref) {
		return mockFallbackSpec
	}
	ref = canonicalModelRef(c, ref)
	provider, model := SplitModel(ref)
	return providerConfig(c, provider).modelSpec(provider, model)
}

func ModelDetails(c Config, ref string) ModelSpec {
	provider, model := SplitModel(canonicalModelRef(c, ref))
	spec := providerConfig(c, provider).modelSpec(provider, model)
	_, spec.Fast.Tier = modelFastMode(provider, spec.API, spec.Fast.Tier)
	return spec
}

type fastMode uint8

const (
	fastNone fastMode = iota
	fastSpeed
	fastServiceTier
	fastGateway
)

func modelFastMode(provider, api, tier string) (fastMode, string) {
	if tier != "fast" && tier != "priority" {
		tier = ""
	}
	kind := apiKind(api)
	switch {
	case provider == "codex" && kind == "responses":
		return fastServiceTier, cmp.Or(tier, "priority")
	case tier == "":
		return fastNone, ""
	case provider == "vercel":
		return fastGateway, tier
	case kind == "anthropic" && tier == "fast":
		return fastSpeed, tier
	case kind == "responses" || kind == "completions":
		return fastServiceTier, tier
	default:
		return fastNone, ""
	}
}

func (m ModelSpec) outputLimit(requested int) int {
	if requested <= 0 {
		if m.MaxOutput > 0 {
			return m.MaxOutput
		}
		return 64000
	}
	if m.MaxOutput > 0 {
		return min(requested, m.MaxOutput)
	}
	return requested
}

func (l *LLM) Complete(ctx context.Context, c Config, ref, agent string, r wire.Request, emit wire.Emit) (wire.Response, error) {
	return l.complete(ctx, c, ref, agent, r, emit, nil, false)
}

func (l *LLM) complete(ctx context.Context, c Config, ref, agent string, r wire.Request, emit wire.Emit, yield func(bool), hookSettled bool) (wire.Response, error) {
	if l.replay != nil {
		// Ada measures replay traffic using the configured model's request format.
		ref = l.replay.model
	}
	fallback := l.mock != nil && c.usesMockFallback(ref)
	if fallback {
		ref = mockFallbackRef
	} else {
		ref = canonicalModelRef(c, ref)
	}
	provider, model := SplitModel(ref)
	r.Model = model
	r.ModelRef = ref
	p, meta := c.modelEndpoint(provider, model, fallback)
	r.AllowReasoning = meta.Reasoning
	r.Effort = meta.ReasoningEffort(r.Effort)
	_, subscribed := subscriptions[provider]
	if subscribed {
		r.Stream = true
		r.SkipReasoningEffort = provider == "grok" && len(meta.Efforts) == 0
	}
	r.MaxTokens = meta.outputLimit(r.MaxTokens)
	if meta.Context > 0 && r.InputEstimate > 0 {
		room := meta.Context - r.InputEstimate - 2048
		if room >= 4096 {
			r.MaxTokens = min(r.MaxTokens, room)
		}
	}
	base := p.BaseURL
	kind := apiKind(p.API)
	if r.Decision != nil {
		kind = decisionAPI(ref, p.API)
		if kind == "" {
			return wire.Response{}, fmt.Errorf("unknown decision API for %s", ref)
		}
		if ref == "typesafeai/jev" {
			model = "jev-latest"
		}
		r.Decision["model"] = model
	}
	var mode fastMode
	var tier string
	if r.Fast {
		mode, tier = modelFastMode(provider, p.API, meta.Fast.Tier)
	}
	r.FastTier = ""
	if mode == fastSpeed {
		r.FastTier = tier
	}
	r.ModelAPI = cmp.Or(canonicalWireAPI(kind), "ada")
	source := r.ModelAPI + "|" + ref
	if l.mock != nil {
		r.Messages = wire.FilterMedia(r.Messages, wire.MediaCaps{Images: meta.Images, PDF: meta.PDF, Audio: wire.AudioAll})
		result, err := l.completeMock(ctx, agent, r, emit, yield, hookSettled)
		result.Source = source
		return result, err
	}
	if yield != nil && l.replay == nil {
		yield(true)
	}
	if l.replay == nil {
		switch {
		case r.Decision == nil && kind != "" && !supportedWireAPI(kind):
			return wire.Response{}, fmt.Errorf("%s has no supported wire API", ref)
		case base == "" && kind == "":
			return wire.Response{}, fmt.Errorf("unknown provider %q", provider)
		}
	}
	media := wire.MediaCaps{Images: meta.Images, PDF: meta.PDF}
	if meta.Audio {
		switch kind {
		case "completions":
			media.Audio = wire.AudioWAVMP3
		case "gemini":
			media.Audio = wire.AudioAll
		}
	}
	canonicalMessages := r.Messages
	r.Messages = wire.FilterMedia(canonicalMessages, media)
	rootCacheKey := r.CacheKey
	r.CacheKey = firstLine(r.CacheKey, 64)
	var data wire.Object
	var endpoint string
	openRouterChat := kind == "completions" && strings.Contains(base, "openrouter.ai")
	switch kind {
	case "typesafe-system-one":
		data, endpoint = r.Decision, base+"/systemone"
	case "decisions":
		data, endpoint = r.Decision, base+"/decisions"
	case "anthropic":
		data = wire.Anthropic(r)
		endpoint = base + "/messages"
	case "completions":
		r.OpenAIChat = strings.Contains(base, "api.openai.com")
		openRouterCompat := openRouterChat && !r.OpenAIChat
		data = wire.Completions(r)
		messages := data["messages"].([]wire.Object)
		if r.OpenAIChat {
			data["store"] = false
			if r.AllowReasoning {
				messages[0]["role"] = "developer"
			}
			if r.PromptCache != "off" && r.CacheKey != "" {
				data["prompt_cache_key"] = r.CacheKey
				if r.PromptCache == "1h" {
					data["prompt_cache_retention"] = "24h"
				}
			}
		} else {
			data["max_tokens"] = r.MaxTokens
			delete(data, "max_completion_tokens")
		}
		if r.PromptCache != "off" && (p.CacheControl || (openRouterCompat && strings.HasPrefix(model, "anthropic/"))) {
			wire.MarkCompletionsCache(messages, r.PromptCache)
		}
		if r.AllowReasoning && r.Effort != "" {
			switch {
			case openRouterCompat:
				data["reasoning"] = wire.Object{"effort": r.Effort}
			case r.OpenAIChat, strings.Contains(base, "opencode.ai"), strings.Contains(base, "groq.com"),
				strings.Contains(base, "api.mistral.ai"), strings.Contains(base, "cerebras.ai"):
				data["reasoning_effort"] = r.Effort
			case strings.Contains(base, "x.ai"), strings.Contains(base, "together"),
				strings.Contains(base, "moonshot"), strings.Contains(base, "z.ai"), strings.Contains(base, "bigmodel"):
				// These providers use intrinsic reasoning or a different option.
			default:
				data["reasoning_effort"] = r.Effort
			}
		}
		switch mode {
		case fastGateway:
			data["providerOptions"] = wire.Object{"gateway": wire.Object{"serviceTier": tier}}
		case fastServiceTier:
			data["service_tier"] = tier
		}
		endpoint = base + "/chat/completions"
	case "responses":
		if mode == fastServiceTier {
			r.FastTier = tier
		}
		data = wire.Responses(r)
		endpoint = base + "/responses"
		if provider == "grok" {
			delete(data, "prompt_cache_key")
		}
		if provider == "openai" && r.PromptCache == "1h" {
			data["prompt_cache_retention"] = "24h"
		}
	case "gemini":
		data = wire.Gemini(r)
		if r.AllowReasoning {
			thinking := wire.Object{"includeThoughts": true}
			if len(meta.Efforts) > 0 {
				thinking["thinkingLevel"] = strings.Map(func(ch rune) rune {
					if ch >= 'a' && ch <= 'z' {
						return ch - 'a' + 'A'
					}
					return ch
				}, r.Effort)
			} else {
				thinking["thinkingBudget"] = -1
			}
			wire.Obj(data["generationConfig"])["thinkingConfig"] = thinking
		}
		resource := base + "/models/" + geminiModelPath(model)
		endpoint = resource + ":generateContent"
		if r.Stream {
			endpoint = resource + ":streamGenerateContent?alt=sse"
		}
	default:
		data = wire.Anthropic(r)
	}
	body := wire.EscapedJSON(data)
	if l.replay != nil {
		// Compare plugin context before the model's media limits hide differences.
		r.Messages = canonicalMessages
		response, err := l.replay.complete(ctx, r, len(body))
		if yield != nil {
			yield(true)
		}
		return response, err
	}
	var credential modelCredential
	var login Login
	if subscribed {
		var err error
		login, err = c.env.subscriptionToken(ctx, provider, "")
		if err != nil {
			return wire.Response{}, loginError(provider, err)
		}
		l.secrets.addLogin(provider, login)
		credential = modelCredential{value: login.Access, bearer: true}
	} else {
		credential = c.env.providerKey(p, provider)
		l.secrets.addProvider(provider, credential)
	}
	secret := credential.value
	if credential.value == "" {
		credential = keylessModelCredential(p, provider, meta)
		if credential.value == "" {
			return wire.Response{}, missingModelCredential(p, provider)
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(body))
	if err != nil {
		return wire.Response{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "ada/"+Version)
	if r.Stream {
		req.Header.Set("Accept", "text/event-stream")
	}
	if kind == "anthropic" {
		req.Header.Set("anthropic-version", "2026-10-21")
		_, fallbacks := wire.AnthropicFeatures(r.ModelRef)
		var betas []string
		for _, msg := range data["messages"].([]wire.Object) {
			if msg["role"] == "system" {
				betas = append(betas, "inline-tools-2026-09-15")
				break
			}
		}
		if fallbacks {
			betas = append(betas, "server-side-fallback-2026-07-01")
		}
		if credential.bearer && provider == "anthropic" {
			betas = append(betas, "oauth-2025-04-20")
		}
		if len(betas) > 0 {
			req.Header.Set("anthropic-beta", strings.Join(betas, ","))
		}
	}
	switch {
	case r.Decision != nil || credential.bearer || kind == "responses" || kind == "completions":
		req.Header.Set("Authorization", "Bearer "+credential.value)
	case kind == "anthropic":
		req.Header.Set("x-api-key", credential.value)
	case kind == "gemini":
		req.Header.Set("x-goog-api-key", credential.value)
	}
	if openRouterChat && rootCacheKey != "" {
		req.Header.Set("x-session-id", rootCacheKey)
	}
	if strings.Contains(base, "opencode.ai/inference") {
		if session := cmp.Or(rootCacheKey, r.Session); session != "" {
			req.Header.Set("x-opencode-session", session)
		}
	}
	if provider == "codex" {
		if login.Account != "" {
			req.Header.Set("chatgpt-account-id", login.Account)
		}
		req.Header.Set("originator", "ada")
		req.Header.Set("OpenAI-Beta", "responses=experimental")
		if r.CacheKey != "" {
			req.Header.Set("session_id", r.CacheKey)
		}
	}
	if provider == "grok" {
		req.Header.Set("X-XAI-Token-Auth", "xai-grok-cli")
		req.Header.Set("x-grok-client-version", grokClientVersion)
		req.Header.Set("x-grok-model-override", model)
		if r.CacheKey != "" {
			req.Header.Set("x-grok-conv-id", r.CacheKey)
		}
	}
	for k, v := range p.Headers {
		switch http.CanonicalHeaderKey(k) {
		case "Host":
			req.Host = v
		case "Authorization", "Content-Type", "User-Agent":
			req.Header.Set(k, v)
		default:
			req.Header.Add(k, v)
		}
	}
	var omitOutputLimit func() string
	if subscribed && kind == "responses" {
		omitOutputLimit = func() string {
			delete(data, "max_output_tokens")
			body = wire.EscapedJSON(data)
			return body
		}
	}
	result, err := l.send(req, kind, provider, secret, p.Headers, omitOutputLimit, emit)
	result.RequestBytes = len(body)
	result.Source = source
	if err == nil && result.Model == "" {
		result.Model = model
	}
	if err == nil && result.Cost == 0 {
		cost := meta.Cost
		uncached := max(0, result.InputTokens-result.CacheRead-result.CacheWrite)
		// Match Ada's rounding on CPUs that can fuse a multiply and an addition.
		inputCost := float64(float64(uncached) * cost.Input)
		readCost := float64(float64(result.CacheRead) * cost.CacheRead)
		writeCost := float64(float64(result.CacheWrite) * cost.CacheWrite)
		outputCost := float64(float64(result.OutputTokens) * cost.Output)
		result.Cost = (inputCost + readCost + writeCost + outputCost) / 1e6
		if result.Fast {
			factor := meta.Fast.Factor
			if factor <= 0 {
				factor = 2
			}
			result.Cost *= factor
		}
	}
	return result, err
}

func (l *LLM) completeMock(ctx context.Context, agent string, r wire.Request, emit wire.Emit, yield func(bool), hookSettled bool) (wire.Response, error) {
	// Ada has already admitted a step when its model hook or compaction continuation settles.
	if err := ctx.Err(); err != nil && !r.Compaction && !hookSettled {
		return wire.Response{}, err
	}
	l.mu.Lock()
	payload := r.Decision
	if payload == nil {
		payload = wire.Anthropic(r)
	}
	req := wire.EscapedJSON(payload)
	// Recording is best-effort so filesystem failures do not change the scripted response.
	if l.record != "" {
		f, err := os.OpenFile(l.record, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err == nil {
			_, _ = fmt.Fprintln(f, req)
			_ = f.Close()
		}
	}
	var fixture wire.Object
	idx := -1
	for i, data := range l.mock {
		if l.used[i] {
			continue
		}
		var candidate wire.Object
		if err := wire.UnmarshalExact(data, &candidate); err != nil {
			candidate = nil
		}
		if wire.Str(candidate["agent"]) != agent {
			continue
		}
		idx = i
		fixture = candidate
		l.used[i] = true
		l.mockCalls++
		break
	}
	call := l.mockCalls
	l.mu.Unlock()
	if idx < 0 {
		if agent != "" {
			return wire.Response{}, fmt.Errorf("mock script exhausted (agent %s)", agent)
		}
		return wire.Response{}, errors.New("mock script exhausted")
	}
	if fixture == nil {
		return wire.Response{RequestBytes: len(req)}, fmt.Errorf("mock script line %d is not valid", idx+1)
	}
	if detail := wire.Str(fixture["error"]); detail != "" {
		status := int(min(max(wire.IntOr(fixture["status"], 400), 0), 599))
		if status == 0 {
			detail = "HTTP 0: " + detail
		}
		return wire.Response{RequestBytes: len(req)}, &modelHTTPError{
			status: status, detail: detail, overflow: overflowMessage(status, detail),
		}
	}
	if r.Decision != nil {
		return decodeDecision(l.mock[idx])
	}
	stop := wire.Str(fixture["stop_reason"])
	response := wire.Response{
		ID: fmt.Sprintf("msg_mock_%d", call), Model: "mock", Stop: cmp.Or(stop, "end_turn"),
		InputTokens: len(req) / 4, OutputTokens: len(l.mock[idx]) / 4, RequestBytes: len(req),
	}
	if text := wire.Str(fixture["text"]); text != "" {
		response.Content = append(response.Content, wire.Block{Type: "text", Text: text})
	}
	toolIndex := 0
	add := func(name string, input any) {
		b := wire.Block{Type: "tool_use", ID: fmt.Sprintf("toolu_mock_%d_%d", call, toolIndex), Name: name}
		if input == nil {
			input = wire.Object{}
		}
		b.SetToolInput(input)
		response.Content = append(response.Content, b)
		toolIndex++
	}
	if tool := wire.Str(fixture["tool"]); tool != "" {
		add(tool, fixture["input"])
	}
	for _, item := range wire.Arr(fixture["tools"]) {
		tool := wire.Obj(item)
		add(wire.Str(tool["name"]), tool["input"])
	}
	for _, item := range wire.Arr(fixture["content"]) {
		block := decodeStoredBlock([]byte(wire.JSON(item)))
		if block.Type == "" {
			raw := wire.Obj(item)
			if wire.Str(raw["type"]) != "text" {
				continue
			}
			// Ada reads fixture text as a string, keeping empty blocks between replies.
			block = wire.Block{Type: "text", Text: wire.Str(raw["text"])}
		}
		response.Content = append(response.Content, block)
	}
	if invalid := wire.Str(fixture["invalid_input"]); invalid != "" {
		response.InvalidInputs = map[string]string{}
		// The fixture can describe the failure separately from the recorded input.
		for _, block := range response.Content {
			if block.Type == "tool_use" {
				response.InvalidInputs[block.ID] = invalid
			}
		}
	}
	for _, b := range response.Content {
		if b.Type == "tool_use" && stop == "" {
			response.Stop = "tool_use"
		}
		if emit != nil && b.Type == "text" {
			for chunk := b.Text; len(chunk) > 0; {
				n := min(len(chunk), 12)
				for n < len(chunk) && !utf8.RuneStart(chunk[n]) {
					n++
				}
				emit("text", chunk[:n])
				chunk = chunk[n:]
			}
		}
	}
	delay := wire.IntOr(fixture["delay_ms"], 0)
	if yield != nil {
		// An undelayed response can continue synchronously to its tool batch.
		yield(delay > 0)
	}
	if delay > 0 && ctx.Err() == nil {
		// Check cancellation between Ada's 50 ms sleep steps so other ready responses can settle first.
		const step = 50 * time.Millisecond
		steps := 1 + (delay-1)/int64(step/time.Millisecond)
		ticks := time.NewTicker(step)
		defer ticks.Stop()
		for range steps {
			<-ticks.C
			if ctx.Err() != nil {
				break
			}
		}
	}
	return response, nil
}

const maxModelAttempts = 8

func (l *LLM) send(req *http.Request, kind, provider, key string, configuredHeaders map[string]string, omitOutputLimit func() string, emit wire.Emit) (wire.Response, error) {
	ctx := req.Context()
	if req.Header.Get("Accept-Encoding") == "" {
		req.Header.Set("Accept-Encoding", wire.DefaultAcceptEncoding)
	}
	_, subscribed := subscriptions[provider]
	reauthed := false
	for attempt := 1; ; {
		res, err := l.client.Do(req)
		if err == nil && res.StatusCode == http.StatusUnauthorized && subscribed && key != "" && !reauthed {
			res.Body.Close()
			fresh, err := l.env.subscriptionToken(ctx, provider, key)
			if err != nil {
				return wire.Response{}, loginError(provider, err)
			}
			req, err = replayModelRequest(req)
			if err != nil {
				return wire.Response{}, err
			}
			key = fresh.Access
			l.secrets.addLogin(provider, fresh)
			updateHeader := func(name, value string) {
				for configured := range configuredHeaders {
					if strings.EqualFold(configured, name) {
						return
					}
				}
				req.Header.Set(name, value)
			}
			updateHeader("Authorization", "Bearer "+key)
			if provider == "codex" && fresh.Account != "" {
				updateHeader("chatgpt-account-id", fresh.Account)
			}
			reauthed = true
			continue
		}
		var result wire.Response
		retry := true
		var after time.Duration
		if err == nil {
			result, retry, err = readModelResponse(res, kind, provider, key, subscribed, emit)
			if res.StatusCode < 200 || res.StatusCode >= 300 {
				after = modelRetryAfter(res.Header)
			}
		}
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		if problem, ok := errors.AsType[*modelHTTPError](err); ok && problem.unsupportedOutputLimit && omitOutputLimit != nil {
			// Some subscription endpoints reject the cap that Ada sends with Responses requests.
			body := omitOutputLimit()
			omitOutputLimit = nil
			req = req.Clone(ctx)
			req.Body = io.NopCloser(strings.NewReader(body))
			req.ContentLength = int64(len(body))
			req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(body)), nil }
			continue
		}
		if errors.Is(err, errProxyAuthentication) {
			return result, errProxyAuthentication
		}
		if timeout, ok := errors.AsType[modelTimeoutError](err); ok {
			err = timeout
		} else if outbound, ok := errors.AsType[*url.Error](err); ok {
			if req.URL.Scheme == "" {
				err = fmt.Errorf("invalid URL %s", req.URL)
			} else {
				err = modelRequestFailure(outbound.Err)
			}
		}
		if !retry {
			return result, err
		}
		state := recoveryState{attempts: attempt, after: after, cancelled: ctx.Err() != nil}
		switch state.next(requestFailed) {
		case stopRecovery:
			return result, err
		case retryTooLate:
			return result, fmt.Errorf("%w (the provider asked to retry after %ds)", err, after/time.Second)
		}
		delay := state.backoff(time.Duration(rand.IntN(21)))
		if l.retryNotice != nil || emit != nil {
			detail := l.env.redact(l.secrets.redact(err.Error()))
			text := fmt.Sprintf("retrying model request in %.1fs (attempt %d of %d): %s",
				delay.Seconds(), attempt+1, maxModelAttempts, firstLine(detail, 160))
			if l.retryNotice != nil {
				l.retryNotice(text)
			} else {
				emit("notice", text)
			}
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return result, ctx.Err()
		case <-timer.C:
		}
		attempt++
		req, err = replayModelRequest(req)
		if err != nil {
			return wire.Response{}, err
		}
	}
}

func replayModelRequest(req *http.Request) (*http.Request, error) {
	body, err := req.GetBody()
	if err != nil {
		return nil, err
	}
	retry := req.Clone(req.Context())
	retry.Body = body
	return retry, nil
}

func geminiModelPath(model string) string {
	// Escape each segment so an encoded slash stays inside its segment.
	segments := strings.Split(model, "/")
	for i, segment := range segments {
		decoded, err := url.PathUnescape(segment)
		if err != nil {
			segments[i] = url.PathEscape(segment)
			continue
		}
		path := url.URL{Path: decoded, RawPath: segment}
		if path.EscapedPath() != segment {
			segments[i] = url.PathEscape(decoded)
		}
	}
	return strings.Join(segments, "/")
}

func ModelTransport(c Config, ref string) (string, string) {
	_ = c.applyCatalog()
	meta := ModelDetails(c, ref)
	return meta.API, meta.BaseURL
}
