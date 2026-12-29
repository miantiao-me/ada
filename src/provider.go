package ada

import (
	"cmp"
	"fmt"
	"maps"
	"net"
	"net/url"
	"strings"

	"github.com/miantiao-me/ada/plugins"
	"github.com/miantiao-me/ada/src/wire"
)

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
	value, source     string
	bearer, anonymous bool
}

func (c modelCredential) available() bool { return c.value != "" || c.anonymous }

func (env environment) providerKey(p Provider, name string) modelCredential {
	return env.resolveProviderKey(p, name, env.getSecret)
}

func (env environment) resolveProviderKey(p Provider, name string, getSecret func(string) (string, error)) modelCredential {
	return env.selectProviderKey(p, name, func(name string) (string, bool) {
		value, err := getSecret(name)
		return value, err == nil && value != ""
	})
}

// Model lists can report a stored key's presence without reading the secret.
func (env environment) selectProviderKey(p Provider, name string, stored func(string) (string, bool)) modelCredential {
	if p.APIKey == false {
		return modelCredential{source: "none (anonymous)", anonymous: true}
	}
	if key := wire.Str(p.APIKey); key != "" {
		return modelCredential{value: key, source: "config"}
	}
	if ref := wire.Obj(p.APIKey); ref != nil {
		if variable := wire.Str(ref["env"]); variable != "" {
			if key := env.get(variable); key != "" {
				return modelCredential{value: key, source: variable}
			}
		} else if name := wire.Str(ref["keychain"]); name != "" {
			if key, ok := stored(name); ok {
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
	if key, ok := stored(name); ok {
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

// CheckPromptAccess checks the first route before persisting a session.
func (c Config) CheckPromptAccess(cwd string, p Prompt) error {
	if c.Routes.Vision != "" && !strings.HasPrefix(c.Model, "router/") {
		blocks := p.Blocks
		if strings.Contains(p.Text, "@") {
			files, _ := mentions(Scope{Session: Session{CWD: cwd}, Config: c}, p.Text)
			blocks = append(files, blocks...)
		}
		if hasImages([]wire.Message{{Content: blocks}}) {
			c.Model = c.Routes.Vision
		}
	}
	return c.CheckModelAccess()
}

// CheckModelAccess checks local credential availability without making a model request.
func (c Config) CheckModelAccess() error {
	if c.HasMockScript() {
		return nil
	}
	ref := canonicalModelRef(c, c.Model)
	id, name := SplitModel(ref)
	if id == "router" {
		return nil
	}
	if _, ok := subscriptions[id]; ok {
		if _, err := c.env.loadLogin(id); err != nil {
			return loginError(id, err)
		}
		return nil
	}
	p, spec := c.modelEndpoint(id, name, false)
	if keylessModelCredential(p, id, spec).available() || c.env.providerKey(p, id).available() {
		return nil
	}
	return c.missingModelCredential(p, id)
}

func (c Config) missingModelCredential(p Provider, provider string) error {
	if c.ExternalProvider(provider) {
		return fmt.Errorf("no credentials for %s: run `ada login %s`", provider, provider)
	}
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

func (c Config) checkModelPlugins(provider string, adapter *plugins.Provider) error {
	if _, subscribed := subscriptions[provider]; subscribed {
		if err := c.checkProviderPlugin(provider); err != nil {
			return err
		}
	}
	if adapter != nil {
		return c.checkProviderPlugin(adapter.Name)
	}
	return nil
}

func (c Config) modelEnabled(provider, api string) bool {
	if provider == "router" && len(c.routers) > 0 {
		return true
	}
	adapter := cmp.Or(c.protocols[api], plugins.Lookup(api))
	return adapter != nil && !adapter.Decision && c.checkModelPlugins(provider, adapter) == nil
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
