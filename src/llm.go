package ada

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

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
		if err := l.loadMockScript(); err != nil {
			return nil, err
		}
	}
	return l, nil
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
