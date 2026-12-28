package ada

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

func IsGatewayLogin(name string) bool { return subscriptions[name].Gateway != nil }

func (c Config) GatewayDefaults(name string) (string, string) {
	g := subscriptions[name].Gateway
	if g == nil {
		return "", ""
	}
	base := providers[name].BaseURL
	if g.PortFile != "" {
		path := filepath.Join(filepath.Dir(c.env.configDir()), g.PortFile)
		data, err := readFileLimited(path, 1<<20)
		var settings struct{ Port uint16 }
		if err == nil && json.Unmarshal(data, &settings) == nil && settings.Port != 0 {
			u, _ := url.Parse(base)
			u.Host = net.JoinHostPort(u.Hostname(), strconv.Itoa(int(settings.Port)))
			base = u.String()
		}
	}
	return base, g.DefaultToken
}

func SignInGateway(ctx context.Context, c Config, name, base, token string, out io.Writer) error {
	if !IsGatewayLogin(name) {
		return fmt.Errorf("%s is not a gateway", name)
	}
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(base), "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return errors.New("enter an HTTP(S) base URL without credentials, query or fragment")
	}
	if u.Path == "" {
		endpoint, _ := url.Parse(providers[name].BaseURL)
		u.Path = endpoint.Path
	}
	if token == "" || strings.ContainsAny(token, "\r\n") {
		return errors.New("invalid API token")
	}
	login := Login{BaseURL: u.String(), Access: token}
	ids, err := updateSubscriptionCatalog(ctx, c, name, "", &login)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Signed in to %s. Found %d models. List them with `ada models %s`.\n", SubscriptionLabel(name), len(ids), name)
	fmt.Fprintf(out, "Select a model with `/model %s/%s`.\n", name, ids[0])
	summary, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	usage, err := c.env.gatewayUsage(summary, name, login, true)
	if err != nil || writeAccountUsage(name, login, usage, out) != nil {
		fmt.Fprintf(out, "Usage unavailable. Try `ada usage %s`.\n", name)
	}
	return nil
}

// Gateway keys can grant separate access to usage, balances and budgets.
func (env environment) gatewayUsage(ctx context.Context, name string, login Login, onLogin bool) (wire.Object, error) {
	endpoints := subscriptions[name].Gateway.Reports
	type result struct {
		key  string
		data wire.Object
		err  error
	}
	results := make(chan result, len(endpoints))
	fetch := func(key, path string) {
		data, _, err := env.subscriptionGet(ctx, name, login.BaseURL+path, true, login)
		results <- result{key, data, err}
	}
	for key, endpoint := range endpoints {
		path := endpoint.Path
		if onLogin && endpoint.OnLogin != "" {
			path = endpoint.OnLogin
		}
		go fetch(key, path)
	}
	reports := wire.Object{}
	var unavailable []string
	var firstErr error
	for range endpoints {
		r := <-results
		if r.err != nil || len(r.data) == 0 {
			if firstErr == nil {
				firstErr = r.err
			}
			unavailable = append(unavailable, r.key)
		} else {
			reports[r.key] = r.data
		}
	}
	if len(reports) == 0 {
		if firstErr != nil {
			return nil, firstErr
		}
		return nil, errors.New("gateway returned no usage information")
	}
	if len(unavailable) > 0 {
		slices.Sort(unavailable)
		reports["unavailable"] = unavailable
	}
	return reports, nil
}
