package ada

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/gofrs/flock"
	"github.com/miantiao-me/ada/plugins"
	"github.com/miantiao-me/ada/src/wire"
	"github.com/zalando/go-keyring"
)

var subscriptions = plugins.Subscriptions
var subscriptionNames = plugins.SubscriptionNames

func SubscriptionNames() []string { return slices.Clone(subscriptionNames) }

func SubscriptionID(name string) string {
	if _, ok := subscriptions[name]; ok {
		return name
	}
	return ""
}

type Login struct {
	BaseURL string `json:"base_url,omitempty"`
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
	Expires int64  `json:"expires_at"`
	Account string `json:"account_id"`
	Plan    string `json:"plan"`
	Email   string `json:"email,omitempty"`
}

func (login Login) sameAccountPlan(other Login) bool {
	return login.BaseURL == other.BaseURL && login.Account == other.Account && login.Plan == other.Plan
}

func subscriptionKeyNames() []string {
	names := make([]string, len(subscriptionNames))
	for i, id := range subscriptionNames {
		names[i] = "login:" + id
	}
	return names
}

func SubscriptionLabel(name string) string { return subscriptions[name].Label }

func SubscriptionPlans(name string) string { return subscriptions[name].Plans }

func (login Login) description() string {
	if login.BaseURL != "" {
		return diagnosticModelURL(login.BaseURL)
	}
	if login.Plan == "" {
		return login.Email
	}
	s := login.Plan + " plan"
	if login.Email != "" {
		s += ", " + login.Email
	}
	return s
}

func (env environment) providerSubscription(name string) (plugins.Subscription, error) {
	s, ok := subscriptions[name]
	if !ok {
		return s, fmt.Errorf("unknown subscription %q", name)
	}
	s.Issuer = env.releaseURL("ADA_"+strings.ToUpper(name)+"_ISSUER", s.Issuer)
	return s, nil
}

func (env environment) tokenExchange(ctx context.Context, name string, s plugins.Subscription, form url.Values, prior Login) (Login, error) {
	data, status, err := env.subscriptionPost(ctx, s.Issuer+s.Token, "application/x-www-form-urlencoded", form.Encode())
	if err != nil {
		return prior, fmt.Errorf("token endpoint: %w", err)
	}
	if status < 200 || status >= 300 {
		reason, description := subscriptionErrorParts(subscriptionReply(data))
		if form.Get("grant_type") == "refresh_token" {
			detail := subscriptionErrorText(data, reason, description)
			for _, code := range []string{"invalid_grant", "refresh_token_expired", "refresh_token_reused", "refresh_token_invalidated", "invalid_token"} {
				if strings.Contains(detail, code) {
					return prior, errExpiredLogin
				}
			}
		}
		return prior, env.subscriptionEndpointError("token endpoint", status, data, reason, description,
			form.Get("code"), form.Get("code_verifier"), form.Get("refresh_token"), prior.Access)
	}
	return decodeLogin(name, data, prior)
}

func jwtClaims(token string) map[string]json.RawMessage {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil || !wire.ValidJSONDocument(raw) {
		return nil
	}
	return configObject(raw)
}

func decodeLogin(name string, data []byte, prior Login) (Login, error) {
	if !wire.ValidJSONDocument(data) {
		return prior, errNoSubscriptionAccessToken
	}
	fields := configObject(data)
	access := configString(fields["access_token"])
	if access == "" {
		return prior, errNoSubscriptionAccessToken
	}
	login := prior
	login.Access = access
	login.Refresh = cmp.Or(configString(fields["refresh_token"]), prior.Refresh)
	login.Expires = 0
	if ttl := configInt(fields["expires_in"], 0); ttl > 0 {
		now := time.Now().Unix()
		login.Expires = now + min(ttl, math.MaxInt64-now)
	}
	login.applyClaims(name, configString(fields["id_token"]))
	if subscriptions[name].AccountHeader != "" && login.Account == "" {
		return prior, errors.New(subscriptions[name].AccountError)
	}
	return login, nil
}

func (l *Login) applyClaims(name, idToken string) {
	id, access := jwtClaims(idToken), jwtClaims(l.Access)
	if l.Expires == 0 {
		l.Expires = configInt(access["exp"], 0)
	}
	l.Email = cmp.Or(configString(id["email"]), l.Email)
	sub := subscriptions[name]
	for _, claims := range []map[string]json.RawMessage{id, access} {
		if sub.Claims != "" {
			claims = configObject(claims[sub.Claims])
		}
		account := configString(claims[sub.Account])
		if account != "" {
			l.Account = account
		}
		if sub.Plan != "" {
			l.Plan = cmp.Or(configString(claims[sub.Plan]), l.Plan)
		}
		if sub.Claims == "" && account != "" {
			break
		}
	}
}

var (
	errExpiredLogin              = errors.New("subscription login has expired")
	errMissingAccount            = errors.New("missing subscription account ID")
	errNoSubscriptionAccessToken = errors.New("the token endpoint returned no access_token")
)

func loginError(name string, err error) error {
	label := SubscriptionLabel(name)
	switch {
	case errors.Is(err, keyring.ErrNotFound):
		if IsGatewayLogin(name) {
			return fmt.Errorf("not signed in to %s: run `ada login %s`", label, name)
		}
		return fmt.Errorf("not signed in to %s: run `ada login %s` (needs a %s subscription)", label, name, SubscriptionPlans(name))
	case errors.Is(err, errExpiredLogin):
		return fmt.Errorf("the %s sign-in has expired: run `ada login %s`", label, name)
	case errors.Is(err, errMissingAccount):
		return fmt.Errorf("%s. Run `ada login %s` to sign in again", subscriptions[name].AccountError, name)
	case errors.Is(err, errKeychainInteraction):
		return fmt.Errorf("%s sign-in: %w. Run Ada in a local terminal and allow access if prompted", label, err)
	default:
		return err
	}
}

func (env environment) loadLogin(name string) (Login, error) {
	return env.readSecrets().loadLogin(name)
}

func (r secretReader) loadLogin(name string) (Login, error) {
	login, _, err := r.subscriptionRecord(name)
	if err != nil {
		return Login{}, err
	}
	return login, nil
}

func (r secretReader) subscriptionRecord(name string) (login Login, saved bool, err error) {
	item := "login:" + name
	_, saved = r.items[item]
	data, err := r.get(item)
	if err != nil {
		return Login{}, saved, err
	}
	login, err = parseStoredLogin(data)
	if err == nil {
		switch {
		case IsGatewayLogin(name) && (login.BaseURL == "" || login.Access == ""):
			err = keyring.ErrNotFound
		case subscriptions[name].AccountHeader != "" && login.Account == "":
			err = errMissingAccount
		}
	}
	// File and enumerable OS keychains can list the item even if it is unusable.
	return login, saved || err == nil || runtime.GOOS != "darwin", err
}

func parseStoredLogin(data string) (Login, error) {
	raw := []byte(data)
	if !wire.ValidJSONDocument(raw) {
		return Login{}, keyring.ErrNotFound
	}
	fields := configObject(raw)
	login := Login{
		BaseURL: configString(fields["base_url"]),
		Access:  configString(fields["access_token"]),
		Refresh: configString(fields["refresh_token"]),
		Expires: configInt(fields["expires_at"], 0),
		Account: configString(fields["account_id"]),
		Plan:    configString(fields["plan"]),
		Email:   configString(fields["email"]),
	}
	if login.Access == "" && login.Refresh == "" {
		return Login{}, keyring.ErrNotFound
	}
	return login, nil
}

func lockLogin(ctx context.Context, name string) (func() error, error) {
	return environment(nil).lockLogin(ctx, name)
}

func (env environment) lockLogin(ctx context.Context, name string) (func() error, error) {
	if _, subscription := subscriptions[name]; subscription {
		// The model cache is optional, and processes can share credentials across caches.
		unlock, err := lockLoginFile(ctx, env.secretFile()+".login-"+name+".lock")
		if err == nil || env.get("ADA_KEYCHAIN_FILE") != "" || ctx.Err() != nil {
			return unlock, err
		}
		// The OS keychain can still work when the fallback credential directory is unavailable.
	}
	return lockLoginFile(ctx, filepath.Join(env.cacheDir(), "login-"+name+".lock"))
}

func lockLoginFile(ctx context.Context, path string) (func() error, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	lock := flock.New(path)
	ok, err := lock.TryLockContext(ctx, 25*time.Millisecond)
	if !ok {
		return nil, err
	}
	return lock.Close, nil
}

func loginValid(login Login, failedToken string) bool {
	return login.Access != "" && login.Access != failedToken &&
		(login.Expires == 0 || time.Now().Unix()+120 < login.Expires)
}

func (env environment) subscriptionToken(ctx context.Context, name, failedToken string) (Login, error) {
	s, err := env.providerSubscription(name)
	if err != nil {
		return Login{}, err
	}
	login, err := env.loadLogin(name)
	if err != nil || loginValid(login, failedToken) {
		return login, err
	}
	unlock, err := env.lockLogin(ctx, name)
	if err != nil {
		return login, err
	}
	defer unlock()
	login, err = env.loadLogin(name)
	if err != nil || loginValid(login, failedToken) {
		return login, err
	}
	if login.Refresh == "" {
		return login, errExpiredLogin
	}
	form := url.Values{"grant_type": {"refresh_token"}, "client_id": {s.Client}, "refresh_token": {login.Refresh}}
	if s.RefreshScope != "" {
		form.Set("scope", s.RefreshScope)
	}
	refreshed, err := env.tokenExchange(ctx, name, s, form, login)
	if err != nil {
		return login, err
	}
	_, err = env.saveSecret("login:"+name, wire.JSON(refreshed))
	if err == nil && !refreshed.sameAccountPlan(login) {
		_ = os.Remove(env.subscriptionCatalogPath(name))
	}
	return refreshed, err
}
func SignOut(ctx context.Context, name string) error {
	env := environment(nil)
	s, err := env.providerSubscription(name)
	if err != nil {
		return err
	}
	unlock, err := lockLogin(ctx, name)
	if err != nil {
		return err
	}
	defer unlock()
	login, _, err := env.readSecrets().subscriptionRecord(name)
	if errors.Is(err, keyring.ErrNotFound) {
		return SubscriptionSignedOutError(SubscriptionLabel(name))
	}
	if err != nil && !errors.Is(err, errMissingAccount) {
		return loginError(name, err)
	}
	if login.Refresh != "" {
		form := url.Values{"token": {login.Refresh}, "token_type_hint": {"refresh_token"}, "client_id": {s.Client}}
		_, _, _ = env.subscriptionPost(ctx, s.Issuer+strings.TrimSuffix(s.Token, "token")+"revoke", "application/x-www-form-urlencoded", form.Encode())
	}
	if err := SetSecret("login:"+name, ""); err != nil {
		return err
	}
	_ = os.Remove(subscriptionCatalogPath(name))
	return nil
}

type SubscriptionSignedOutError string

func (e SubscriptionSignedOutError) Error() string { return "not signed in to " + string(e) }

func SubscriptionStatus(out io.Writer) {
	now := time.Now().Unix()
	reader := environment(nil).readSecrets()
	for _, name := range subscriptionNames {
		login, err := reader.loadLogin(name)
		switch {
		case errors.Is(err, keyring.ErrNotFound):
			fmt.Fprintf(out, "%-5s  not signed in · `ada login %s` (%s)\n", name, name, subscriptions[name].Plans)
		case err != nil:
			fmt.Fprintf(out, "%-5s  %s\n", name, Redact(loginError(name, err).Error()))
		default:
			fmt.Fprintf(out, "%-5s  signed in to %s", name, SubscriptionLabel(name))
			if identity := login.description(); identity != "" {
				fmt.Fprint(out, " · ", identity)
			}
			if login.Expires != 0 {
				if login.Expires <= now {
					fmt.Fprint(out, " · token expired, refreshes on use")
				} else {
					fmt.Fprint(out, " · token valid for ", formatAge(login.Expires-now))
				}
			}
			fmt.Fprintln(out)
		}
	}
}
