package ada

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/miantiao-me/ada/plugins"
	"github.com/miantiao-me/ada/src/wire"
)

type providerExtension struct {
	ModelsPath, UsagePath string
	script                *plugins.Extension
	key, path             string
}

func (c *Config) loadProviderScripts() error {
	dir := filepath.Join(c.env.configDir(), "providers")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	c.extensions = map[string]*providerExtension{}
	c.protocols = map[string]*plugins.Provider{}
	c.routers = map[string]*plugins.Extension{}
	if c.Providers == nil {
		c.Providers = map[string]Provider{}
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".js") {
			continue
		}
		file := filepath.Join(dir, entry.Name())
		src, err := readFileLimited(file, 1<<20)
		if err != nil {
			return err
		}
		ext, err := plugins.CompileExtension(file, string(src))
		if err != nil {
			return err
		}
		raw, err := ext.Call(context.Background(), "manifest", "{}")
		if err != nil {
			return err
		}
		var m struct {
			Providers          map[string]json.RawMessage
			Protocols, Routers []string
		}
		if err = json.Unmarshal([]byte(raw), &m); err != nil {
			return err
		}
		for _, id := range m.Protocols {
			p, err := ext.Protocol(id)
			if err != nil {
				return err
			}
			if c.protocols[p.API] != nil || plugins.Lookup(id) != nil {
				return fmt.Errorf("duplicate protocol %s", id)
			}
			c.protocols[p.API] = p
		}
		for id, data := range m.Providers {
			if c.checkProviderPlugin(id) != nil {
				continue
			}
			if providerInCatalog(*c, id) || id == "router" {
				return fmt.Errorf("duplicate provider %s", id)
			}
			var p Provider
			x := &providerExtension{script: ext}
			if err = json.Unmarshal(data, &p); err != nil {
				return err
			}
			if err = json.Unmarshal(data, x); err != nil {
				return err
			}
			base, err := url.Parse(p.BaseURL)
			if err != nil || base.Host == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" || base.Scheme != "https" && !localModelURL(p.BaseURL) {
				return fmt.Errorf("%s requires an HTTPS or local base_url", id)
			}
			if p.API == "" {
				p.API = defaults.Compatible
			}
			if p.APIKey != nil {
				return errors.New("provider scripts cannot declare api_key")
			}
			x.key = fmt.Sprintf("provider:%s:%x", id, sha256.Sum256([]byte(p.BaseURL)))
			x.path = filepath.Join(c.env.cacheDir(), x.keyAlias()+".json")
			p.APIKey = wire.Object{"keychain": x.key}
			if cached, err := readFileLimited(x.path, 4<<20); err == nil {
				if saved, err := decodeProviderModels(cached); err == nil && len(saved.values) > 0 {
					p.Models, p.modelOrder = saved.values, saved.order
				}
			}
			if err = checkPluginModels(p.Models); err != nil {
				return err
			}
			c.Providers[id] = p
			c.extensions[id] = x
		}
		for _, id := range m.Routers {
			if c.routers[id] != nil {
				return fmt.Errorf("duplicate router %s", id)
			}
			if len(c.routers) == 0 && providerInCatalog(*c, "router") {
				return errors.New("router provider already exists")
			}
			c.routers[id] = ext
			p := c.Providers["router"]
			if p.Models == nil {
				p = Provider{API: defaults.Compatible, BaseURL: "router://local", Models: map[string]ModelSpec{}}
			}
			p.Models[id] = ModelSpec{Name: id, Context: defaultModelContext, MaxOutput: defaultModelMaxOutput}
			c.Providers["router"] = p
		}
	}
	// Providers can refer to a protocol registered by a later file.
	for id := range c.extensions {
		p := c.Providers[id]
		if protocol := c.protocols["moejs:"+p.API]; protocol != nil {
			p.API = protocol.API
			c.Providers[id] = p
		}
	}
	return nil
}

func (x *providerExtension) keyAlias() string { return strings.ReplaceAll(x.key, ":", "-") }

func checkPluginModels(models map[string]ModelSpec) error {
	for name, m := range models {
		if m.BaseURL != "" || m.API != "" || name == "" {
			return errors.New("plugin models must use the registered endpoint and protocol")
		}
	}
	return nil
}

func (c Config) ExternalProvider(id string) bool { return c.extensions[id] != nil }

func (c Config) providerData(ctx context.Context, id, op, token string) (wire.Object, error) {
	x := c.extensions[id]
	path := x.ModelsPath
	if op == "usage" {
		path = x.UsagePath
	}
	if !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") {
		return nil, fmt.Errorf("%s has no valid %s endpoint", id, op)
	}
	if token == "" {
		token = c.env.providerKey(c.Providers[id], id).value
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(c.Providers[id].BaseURL, "/")+path, nil)
	if err != nil {
		return nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	transport := c.env.newHTTPTransport()
	defer transport.CloseIdleConnections()
	client := http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		return nil, fmt.Errorf("%s: HTTP %d", id, res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, (4<<20)+1))
	if err != nil || len(body) > 4<<20 || !json.Valid(body) {
		return nil, errors.New("invalid provider response")
	}
	if token != "" {
		body = []byte(strings.ReplaceAll(string(body), token, "[redacted]"))
	}
	raw, err := x.script.Call(ctx, op, wire.JSON(wire.Object{"id": id, "data": json.RawMessage(body)}))
	if err != nil {
		return nil, err
	}
	obj := wire.ParseExact([]byte(raw))
	if obj == nil {
		return nil, errors.New("provider decoder must return an object")
	}
	return obj, nil
}

func (c Config) RefreshExternal(ctx context.Context, id, token string) error {
	x := c.extensions[id]
	if x == nil || x.ModelsPath == "" {
		return nil
	}
	data, err := c.providerData(ctx, id, "models", token)
	if err != nil {
		return err
	}
	encoded := wire.JSON(data)
	list, err := decodeProviderModels([]byte(encoded))
	if err != nil || len(list.values) == 0 {
		return errors.New("empty or invalid provider catalog")
	}
	if err = checkPluginModels(list.values); err != nil {
		return err
	}
	p := c.Providers[id]
	p.Models, p.modelOrder = list.values, list.order
	c.Providers[id] = p
	previous, _ := readFileLimited(x.path, 4<<20)
	if wire.JSON(wire.ParseExact(previous)) == encoded {
		return nil
	}
	if err = os.MkdirAll(filepath.Dir(x.path), 0700); err != nil {
		return err
	}
	return writeConfigJSON(x.path, data)
}

func (c Config) ProviderAccount(ctx context.Context, id, op, token string, out io.Writer) error {
	x := c.extensions[id]
	if x == nil {
		return errors.New("unknown provider")
	}
	if op == "usage" {
		data, err := c.providerData(ctx, id, "usage", "")
		if err != nil {
			return err
		}
		fmt.Fprintln(out, wire.JSON(data))
		return nil
	}
	if op == "login" {
		if token == "" {
			return errors.New("API token required")
		}
		if err := c.RefreshExternal(ctx, id, token); err != nil {
			return err
		}
	} else if op == "logout" {
		if err := os.Remove(x.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	} else {
		return errors.New("unknown account operation")
	}
	if old, _ := c.env.getSecret(x.key); old != token {
		if _, err := c.env.saveSecret(x.key, token); err != nil {
			return err
		}
	}
	fmt.Fprintln(out, op, id)
	return nil
}

// Every choice made on behalf of a router, including a replacement after
// a provider error, must satisfy the same capability checks.
func (c Config) routeCandidate(ref string, images, tools bool) (ModelSpec, bool) {
	provider, _ := SplitModel(ref)
	spec := ModelDetails(c, ref)
	ok := provider != "router" && spec.BaseURL != "" && c.modelEnabled(provider, spec.API) &&
		(!images || spec.Images) && (!tools || !spec.NoTools)
	return spec, ok
}

func (c Config) route(ctx context.Context, id, previous string, req wire.Request, budget taskBudget, quotas map[string]wire.Object) (string, string, error) {
	candidates := []wire.Object{}
	allowed := []string{}
	images := hasImages(req.Messages)
	for _, ref := range c.Routes.Allowed {
		spec, ok := c.routeCandidate(ref, images, len(req.Tools) > 0)
		if !ok || slices.Contains(allowed, ref) {
			continue
		}
		provider, _ := SplitModel(ref)
		if x := c.extensions[provider]; x != nil && x.UsagePath != "" && c.Routes.CheckQuota {
			if _, known := quotas[provider]; !known {
				quotas[provider] = nil
				if report, err := c.providerData(ctx, provider, "usage", ""); err == nil {
					quota := wire.Object{}
					for _, field := range []string{"remaining", "credits", "balance", "used", "limit"} {
						if n, ok := report[field].(json.Number); ok {
							quota[field] = n
						}
					}
					quotas[provider] = quota
				}
			}
		}
		allowed = append(allowed, ref)
		candidates = append(candidates, wire.Object{"model": ref, "quota": quotas[provider], "images": spec.Images, "reasoning": spec.Reasoning, "context": spec.Context, "cost": spec.Cost})
	}
	if len(allowed) == 0 {
		return "", "", errors.New("no compatible models in model_routes.allowed")
	}
	input := wire.Object{"id": id, "previous": previous, "candidates": candidates, "images": images, "tokens": req.InputEstimate, "spent": budget, "budget_usd": c.BudgetUSD}
	raw, err := c.routers[id].Call(ctx, "route", wire.JSON(input))
	if err != nil {
		return "", "", err
	}
	v := wire.ParseExact([]byte(raw))
	model := wire.Str(v["model"])
	if !slices.Contains(allowed, model) {
		return "", "", errors.New("router selected a disallowed or incompatible model")
	}
	return model, firstLine(c.Redact(wire.Str(v["reason"])), 200), nil
}
