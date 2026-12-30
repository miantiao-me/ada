package ada

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/miantiao-me/ada/src/wire"
	"github.com/zalando/go-keyring"
)

const subscriptionCatalogLimit = (4 << 20) - 1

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
	data, err := readFileLimited(env.subscriptionCatalogPath(name), subscriptionCatalogLimit)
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
	base := login.BaseURL
	if sub.Gateway == nil {
		base = strings.TrimRight(providerConfig(c, name).BaseURL, "/")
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
	// Provider defaults and display names can expand a valid response beyond the cache limit.
	body := []byte(wire.JSON(wire.Object{name: wire.Object{"models": models}}))
	if len(body) > subscriptionCatalogLimit {
		return nil, errors.New("the subscription model catalog is too large to cache")
	}
	ids := slices.Sorted(maps.Keys(models))
	unlock, err := c.env.lockLogin(ctx, name)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if candidate == nil {
		current, err := c.env.loadLogin(name)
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
	return ids, c.env.saveSubscriptionCatalog(name, body, candidate)
}

// Called with the login lock held. Only a gateway sign-in supplies a new login.
func (env environment) saveSubscriptionCatalog(name string, body []byte, candidate *Login) error {
	path := env.subscriptionCatalogPath(name)
	key := "login:" + name
	var previous string
	if candidate != nil {
		var err error
		previous, err = env.getSecret(key)
		if err != nil && !errors.Is(err, keyring.ErrNotFound) {
			return loginError(name, err)
		}
		if current, err := parseStoredLogin(previous); err == nil && current == *candidate {
			candidate = nil
		}
	}
	save := func() error {
		if candidate == nil {
			return nil
		}
		_, err := env.saveSecret(key, wire.JSON(candidate))
		return err
	}
	if catalogFileMatches(path, body) {
		return save()
	}
	// Stage the cache before changing the gateway login. Restore the original
	// entry verbatim if the staged file cannot replace the old catalog.
	return writeAtomicFile(path, body, 0600, func(temp, path string) error {
		if err := save(); err != nil {
			return err
		}
		err := os.Rename(temp, path)
		if err != nil && candidate != nil {
			_, restoreErr := env.saveSecret(key, previous)
			return errors.Join(err, restoreErr)
		}
		return err
	})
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
