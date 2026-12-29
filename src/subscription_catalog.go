package ada

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/miantiao-me/ada/src/wire"
)

func subscriptionCatalogPath(name string) string {
	return environment(nil).subscriptionCatalogPath(name)
}

func (env environment) subscriptionCatalogPath(name string) string {
	return filepath.Join(env.cacheDir(), name+"-catalog.json")
}

type subscriptionCatalog struct {
	Models json.RawMessage `json:"models"`
}

func (env environment) readSubscriptionCatalog(name string) subscriptionCatalog {
	data, err := readFileLimited(env.subscriptionCatalogPath(name), (4<<20)-1)
	if err != nil || !wire.ValidJSONDocument(data) {
		return subscriptionCatalog{}
	}
	var catalog map[string]subscriptionCatalog
	if err := json.Unmarshal(data, &catalog); err != nil {
		return subscriptionCatalog{}
	}
	return catalog[name]
}

func (env environment) subscriptionModels(name string) orderedObject[ModelSpec] {
	catalog := env.readSubscriptionCatalog(name)
	if len(catalog.Models) == 0 {
		return orderedObject[ModelSpec]{}
	}
	models, err := decodeProviderModels(catalog.Models)
	if err != nil {
		return orderedObject[ModelSpec]{}
	}
	return models
}

func fetchSubscriptionModels(ctx context.Context, c Config, name string) ([]string, error) {
	return updateSubscriptionCatalog(ctx, c, name, nil)
}

func updateSubscriptionCatalog(ctx context.Context, c Config, name string, candidate *Login) ([]string, error) {
	if err := c.checkProviderPlugin(name); err != nil {
		return nil, err
	}
	sub, ok := subscriptions[name]
	if !ok {
		return nil, fmt.Errorf("unknown subscription %q", name)
	}
	p := providerConfig(c, name)
	var login Login
	if candidate != nil {
		login = *candidate
	} else {
		var err error
		login, err = c.env.subscriptionToken(ctx, name, "")
		if err != nil {
			return nil, loginError(name, err)
		}
	}
	base := strings.TrimRight(p.BaseURL, "/")
	if sub.Gateway != nil {
		base = login.BaseURL
	}
	v, login, err := c.env.subscriptionGet(ctx, name, base+sub.Models, false, login)
	if err != nil {
		return nil, err
	}
	raw, err := sub.Call("models", wire.JSON(wire.Object{"response": v, "efforts": effortLevels}))
	if err != nil {
		return nil, err
	}
	models := wire.ParseExact([]byte(raw))
	if len(models) == 0 {
		return nil, errors.New("no models in the response")
	}
	unlock, err := c.env.lockLogin(ctx, name)
	if err != nil {
		return nil, err
	}
	defer unlock()
	current, err := c.env.loadLogin(name)
	if candidate != nil {
		// Validate the new gateway before replacing a working sign-in.
		if current != login {
			if _, err := c.env.saveSecret("login:"+name, wire.JSON(login)); err != nil {
				return nil, err
			}
		}
	} else {
		if err != nil {
			return nil, loginError(name, err)
		}
		// A token refresh leaves the account's model list valid. Without an account
		// ID, the original credentials are the only way to identify the sign-in.
		sameTokens := current.Access == login.Access && current.Refresh == login.Refresh
		if !current.sameAccountPlan(login) || (current.Account == "" && !sameTokens) {
			return nil, errors.New("the sign-in changed while refreshing models")
		}
	}
	entry := wire.Object{"models": models}
	doc := wire.Object{name: entry}
	ids := slices.Sorted(maps.Keys(models))
	path, body := c.env.subscriptionCatalogPath(name), []byte(wire.JSON(doc))
	if catalogFileMatches(path, body) {
		return ids, nil
	}
	return ids, atomicWrite(path, body, 0600)
}

func RefreshSubscriptionModels(ctx context.Context, c Config) error {
	var errs []error
	for _, name := range subscriptionNames {
		// A registry refresh must not send account credentials to a project-supplied gateway.
		configured := c.Providers[name]
		if c.checkProviderPlugin(name) != nil || configured.repositoryConfig && configured.BaseURL != "" && strings.TrimRight(configured.BaseURL, "/") != providers[name].BaseURL {
			continue
		}
		if _, err := RefreshSignedInModels(ctx, c, name); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func RefreshSignedInModels(ctx context.Context, c Config, name string) (bool, error) {
	if c.env.get("ADA_OFFLINE") != "" {
		return false, nil
	}
	if _, err := c.env.loadLogin(name); err != nil {
		if errors.Is(err, errKeychainInteraction) {
			return false, loginError(name, err)
		}
		return false, nil
	}
	_, err := fetchSubscriptionModels(ctx, c, name)
	return true, err
}
