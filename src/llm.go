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

	"github.com/miantiao-me/ada/plugins"
	"github.com/miantiao-me/ada/src/wire"
)

type LLM struct {
	maxAttempts int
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

func newLLM(cfg Config) (*LLM, error) {
	env := cfg.env
	transport := env.newHTTPTransport()
	l := &LLM{env: env, transport: transport, client: &http.Client{
		Transport:     newModelTransport(transport),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	if cfg.MaxRetries != nil {
		l.maxAttempts = max(1, min(*cfg.MaxRetries+1, maxModelAttempts))
	}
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

type providerDefaults struct {
	Base, BaseEnv, BaseSuffix, BearerEnv, KeyEnv, FreeKey, Review string
	Auxiliary                                                     []string
	Priority, FreeNative                                          string
	Gateway                                                       bool
	Fixed                                                         *Provider
}

var defaults = func() (d struct {
	Model, Unqualified, Compatible string
	Lookup, Diagnostics            []string
	Rank                           [][]string
	Providers                      map[string]providerDefaults
}) {
	plugins.Load("providers/defaults.json", &d)
	return
}()

var providers, builtinProviderOrder = func() (map[string]Provider, []string) {
	var result orderedObject[Provider]
	plugins.Load("providers/catalog.json", &result)
	for name, provider := range result.values {
		for id, spec := range provider.Models {
			provider.Models[id] = spec.withInferredMedia(name, provider.API)
		}
	}
	return result.values, result.order
}()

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
			if strings.HasPrefix(name, "provider:") {
				return modelCredential{}
			}
		}
	}
	if d := defaults.Providers[name]; d.BearerEnv != "" && env.get(d.KeyEnv) == "" {
		if token := env.get(d.BearerEnv); token != "" {
			return modelCredential{value: token, source: d.BearerEnv, bearer: true}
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
	d := defaults.Providers[provider]
	free := d.FreeKey
	switch {
	case free != "" && model.Cost.Input == 0 && model.Cost.Output == 0:
		return modelCredential{value: free, source: "none (free tier)", bearer: apiKind(p.API) != d.FreeNative}
	case free == "" && localModelURL(p.BaseURL):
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
	if c.extensions[name] != nil {
		return c.Providers[name]
	}
	p := providers[name]
	if fixed := defaults.Providers[name].Fixed; fixed != nil {
		p = *fixed
	} else if sub, ok := subscriptions[name]; ok {
		if cached := c.env.subscriptionModels(name); len(cached.values) > 0 {
			p.Models, p.modelOrder = cached.values, cached.order
		}
		if sub.Gateway != nil {
			// Only the endpoint saved alongside the token is trusted for a gateway.
			return p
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
		if plugins.Lookup(p.API) == nil && u.API == "" {
			p.API = defaults.Compatible
		}
		if u.API != "" || u.BaseURL != "" {
			p.Models = inheritedModelRoutes(p, u.API, false)
		}
		p = mergeProvider(p, u)
	}
	p.BaseURL = strings.TrimRight(p.BaseURL, "/")
	if p.API == "" && p.BaseURL != "" {
		p.API = defaults.Compatible
	}
	p.API = canonicalWireAPI(p.API)
	return p
}

func (env environment) sdkProviderBaseURL(name string) string {
	d := defaults.Providers[name]
	if d.BaseEnv == "" {
		return ""
	}
	base := strings.TrimRight(env.get(d.BaseEnv), "/")
	if base != "" && !strings.HasSuffix(base, d.BaseSuffix) {
		base += d.BaseSuffix
	}
	return base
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
	if p := plugins.Lookup(api); p != nil && !p.Decision {
		return p.Name
	}
	return api
}

func canonicalWireAPI(api string) string {
	if p := plugins.Lookup(api); p != nil && !p.Decision {
		return p.API
	}
	return api
}

func supportedWireAPI(api string) bool {
	p := plugins.Lookup(api)
	return p != nil && !p.Decision || strings.HasPrefix(api, "moejs:")
}

const mockFallbackRef = "mock/mock"

var mockFallbackSpec = ModelSpec{
	API: providers[defaults.Unqualified].API, Reasoning: true, MaxOutput: 64000,
	Images: true, PDF: true, Audio: true,
}

func (c Config) usesMockFallback(ref string) bool {
	return c.mockFallbackModel != nil && ref == *c.mockFallbackModel
}

func (c Config) checkProviderPlugin(name string) error {
	if enabled := c.Plugins["provider."+name].Enabled; enabled != nil && !*enabled {
		return fmt.Errorf("provider plugin %s is disabled", name)
	}
	return nil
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
	adapter := plugins.Lookup(api)
	d := defaults.Providers[provider]
	if adapter != nil && adapter.Name == d.Priority {
		return fastServiceTier, cmp.Or(tier, "priority")
	}
	if tier != "" {
		if d.Gateway {
			return fastGateway, tier
		}
		if adapter != nil {
			switch adapter.Fast {
			case "speed":
				if tier == "fast" {
					return fastSpeed, tier
				}
			case "tier":
				return fastServiceTier, tier
			}
		}
	}
	return fastNone, ""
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
	if meta.NoTools {
		r.Tools = nil
	}
	r.AllowReasoning = meta.Reasoning
	r.Effort = meta.ReasoningEffort(r.Effort)
	sub, subscribed := subscriptions[provider]
	if subscribed {
		r.Stream = true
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
		kind = plugins.DecisionAPI(ref, p.API)
		if kind == "" {
			return wire.Response{}, fmt.Errorf("unknown decision API for %s", ref)
		}
	}
	adapter := plugins.Lookup(kind)
	if custom := c.protocols[kind]; custom != nil {
		adapter = custom
		ctx = plugins.WithProtocol(ctx, custom)
	}
	if subscribed {
		if err := c.checkProviderPlugin(provider); err != nil {
			return wire.Response{}, err
		}
	}
	if adapter != nil {
		if err := c.checkProviderPlugin(adapter.Name); err != nil {
			return wire.Response{}, err
		}
	}
	var mode fastMode
	var tier string
	if r.Fast {
		mode, tier = modelFastMode(provider, p.API, meta.Fast.Tier)
	}
	r.FastTier = ""
	if mode == fastSpeed || mode == fastServiceTier {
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
	if adapter == nil {
		if l.replay == nil {
			return wire.Response{}, fmt.Errorf("unknown model protocol %q", kind)
		}
		kind = apiKind(mockFallbackSpec.API)
		adapter = plugins.Lookup(kind)
	}
	media := wire.MediaCaps{Images: meta.Images, PDF: meta.PDF}
	if meta.Audio {
		switch adapter.Audio {
		case "wav-mp3":
			media.Audio = wire.AudioWAVMP3
		case "all":
			media.Audio = wire.AudioAll
		}
	}
	canonicalMessages := r.Messages
	r.Messages = wire.FilterMedia(canonicalMessages, media)
	rootCacheKey := r.CacheKey
	r.CacheKey = firstLine(r.CacheKey, 64)
	var credential modelCredential
	var login Login
	if l.replay == nil && subscribed {
		var err error
		login, err = c.env.subscriptionToken(ctx, provider, "")
		if err != nil {
			return wire.Response{}, loginError(provider, err)
		}
		if sub.Gateway != nil {
			base = login.BaseURL
		}
		l.secrets.addLogin(provider, login)
		credential = modelCredential{value: login.Access, bearer: true}
	} else if l.replay == nil {
		credential = c.env.providerKey(p, provider)
		l.secrets.addProvider(provider, credential)
	}
	secret := credential.value
	if l.replay == nil && credential.value == "" {
		credential = keylessModelCredential(p, provider, meta)
		if credential.value == "" {
			return wire.Response{}, missingModelCredential(p, provider)
		}
	}

	input := wire.ProviderRequest{Request: r, API: kind, Provider: provider, BaseURL: base, RootKey: rootCacheKey,
		EffortLevels: len(meta.Efforts) > 0, CacheControl: p.CacheControl, Bearer: credential.bearer,
		ModelPath: modelURLPath(model)}
	if mode == fastGateway {
		input.GatewayTier = tier
	}
	plan, err := wire.EncodeProvider(ctx, input)
	if err != nil {
		return wire.Response{}, err
	}
	body := wire.EscapedJSON(plan.Body)
	if l.replay != nil {
		r.Messages = canonicalMessages
		response, err := l.replay.complete(ctx, r, len(body))
		if yield != nil {
			yield(true)
		}
		return response, err
	}
	if c.extensions[provider] != nil {
		if !strings.HasPrefix(plan.Path, "/") || strings.HasPrefix(plan.Path, "//") {
			return wire.Response{}, errors.New("expected a relative provider path")
		}
	}
	endpoint := base + plan.Path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(body))
	if err != nil {
		return wire.Response{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "ada/"+Version)
	if r.Stream {
		req.Header.Set("Accept", "text/event-stream")
	}
	for name, value := range sub.Headers {
		req.Header.Set(name, value)
	}
	for name, value := range plan.Headers {
		req.Header.Set(name, value)
	}
	if credential.bearer || plan.KeyHeader == "" {
		req.Header.Set("Authorization", "Bearer "+credential.value)
	} else {
		req.Header.Set(plan.KeyHeader, credential.value)
	}
	if sub.AccountHeader != "" && login.Account != "" {
		req.Header.Set(sub.AccountHeader, login.Account)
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
	if subscribed && plan.OutputLimit != "" {
		omitOutputLimit = func() string {
			delete(plan.Body, plan.OutputLimit)
			body = wire.EscapedJSON(plan.Body)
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
	api := apiKind(mockFallbackSpec.API)
	if r.Decision != nil {
		api = "decisions"
	}
	plan, err := wire.EncodeProvider(ctx, wire.ProviderRequest{API: api, Request: r})
	if err != nil {
		return wire.Response{}, err
	}
	req := wire.EscapedJSON(plan.Body)
	l.mu.Lock()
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
		return wire.Decode("decisions", bytes.NewReader(l.mock[idx]), false, nil)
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
	sub, subscribed := subscriptions[provider]
	reauthed := false
	limit := cmp.Or(l.maxAttempts, maxModelAttempts)
	for attempt := 1; ; {
		res, err := l.client.Do(req)
		if attempt < limit && err == nil && res.StatusCode == http.StatusUnauthorized && subscribed && sub.Gateway == nil && key != "" && !reauthed {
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
			if sub.AccountHeader != "" && fresh.Account != "" {
				updateHeader(sub.AccountHeader, fresh.Account)
			}
			reauthed = true
			attempt++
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
		if problem, ok := errors.AsType[*modelHTTPError](err); ok && attempt < limit && problem.unsupportedOutputLimit && omitOutputLimit != nil {
			// Some subscription endpoints reject the cap that Ada sends with Responses requests.
			body := omitOutputLimit()
			omitOutputLimit = nil
			req = req.Clone(ctx)
			req.Body = io.NopCloser(strings.NewReader(body))
			attempt++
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
		if !retry || attempt >= limit {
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
				delay.Seconds(), attempt+1, limit, firstLine(detail, 160))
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

func modelURLPath(model string) string {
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
