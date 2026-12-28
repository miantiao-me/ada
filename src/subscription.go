package ada

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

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
	for id, sub := range subscriptions {
		if name != "" && sub.Alias == name {
			return id
		}
	}
	return ""
}

func (env environment) subscriptionGet(ctx context.Context, name, endpoint string, usage bool, login Login) (wire.Object, Login, error) {
	sub := subscriptions[name]
	initialLogin := login
	base := env.newHTTPTransport()
	defer base.CloseIdleConnections()
	client := http.Client{Transport: wire.HTTPTransport{Base: base}, Timeout: 20 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	get := func(login Login) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+login.Access)
		req.Header.Set("Accept", "application/json")
		for k, v := range sub.Headers {
			req.Header.Set(k, v)
		}
		if sub.AccountHeader != "" {
			req.Header.Set(sub.AccountHeader, login.Account)
		}
		if usage {
			for k, v := range sub.UsageHeaders {
				req.Header.Set(k, v)
			}
			if sub.UsageAccountHeader != "" {
				if login.Account == "" {
					return nil, fmt.Errorf("missing account ID for %s usage. Run `ada login %s` to sign in again", sub.Label, name)
				}
				req.Header.Set(sub.UsageAccountHeader, login.Account)
			}
		}
		return sendSubscriptionRequest(&client, req)
	}
	resp, err := get(login)
	if err != nil {
		return nil, Login{}, err
	}
	if resp.StatusCode == http.StatusUnauthorized && sub.Gateway == nil {
		resp.Body.Close()
		login, err = env.subscriptionToken(ctx, name, login.Access)
		if err != nil {
			return nil, Login{}, loginError(name, err)
		}
		resp, err = get(login)
		if err != nil {
			return nil, Login{}, err
		}
	}
	defer resp.Body.Close()
	const limit = 4 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, Login{}, subscriptionRequestFailure(err)
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		if sub.Gateway != nil || len(data) > limit {
			data = nil
		}
		var secrets trackedSecrets
		secrets.addLogin(name, initialLogin)
		secrets.addLogin(name, login)
		return nil, Login{}, env.subscriptionHTTPError(resp.StatusCode, data, &secrets)
	}
	if len(data) > limit || !wire.ValidJSONDocument(data) {
		return nil, Login{}, errors.New("the response is not JSON")
	}
	return wire.ParseExact(data), login, nil
}

func finishSignIn(ctx context.Context, c Config, name string, login Login, out io.Writer, notice func(string)) error {
	unlock, err := c.env.lockLogin(ctx, name)
	if err != nil {
		return err
	}
	previous, _ := c.env.loadLogin(name)
	_, err = c.env.saveSecret("login:"+name, wire.JSON(login))
	// Only the same account and plan can reuse the catalog if discovery is unavailable.
	if err == nil && (login.Account == "" || !login.sameAccountPlan(previous)) {
		_ = os.Remove(c.env.subscriptionCatalogPath(name))
	}
	_ = unlock()
	if err != nil {
		return err
	}
	identity := login.description()
	if identity != "" {
		identity = " (" + identity + ")"
	}
	ids, err := fetchSubscriptionModels(ctx, c, name)
	if notice != nil {
		notice(fmt.Sprintf("signed in to %s%s · /model %s/ picks a model", SubscriptionLabel(name), identity, name))
		return nil
	}
	fmt.Fprintf(out, "Signed in to %s%s.\n", SubscriptionLabel(name), identity)
	if err != nil {
		ids = providerConfig(c, name).orderedModelIDs()
	}
	if len(ids) > 0 {
		fmt.Fprintln(out, "Models:", name+"/"+strings.Join(ids, " "+name+"/"))
		fmt.Fprintf(out, "Use one with `ada -m %s/%s`, or /model %s/ in the UI.\n", name, ids[0], name)
	}
	return nil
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

func randomToken() string {
	b := make([]byte, 32)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func SignIn(ctx context.Context, c Config, name string, out io.Writer) error {
	return signIn(ctx, c, name, out, nil)
}

// SignInInteractive uses the REPL's browser instructions and completion message.
func SignInInteractive(ctx context.Context, c Config, name string, out io.Writer, notice func(string)) error {
	return signIn(ctx, c, name, out, notice)
}

func signIn(ctx context.Context, c Config, name string, out io.Writer, notice func(string)) error {
	if err := c.checkProviderPlugin(name); err != nil {
		return err
	}
	s, err := c.env.providerSubscription(name)
	if err != nil {
		return err
	}
	if s.Gateway != nil {
		return fmt.Errorf("run `ada login %s` to enter the gateway URL and token", name)
	}
	ln, err := net.Listen("tcp", s.Listen)
	if err != nil {
		return fmt.Errorf("cannot listen on %s for the redirect: is another login running?", s.Listen)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	redirect := fmt.Sprintf("http://%s:%d%s", s.Host, port, s.Callback)
	state, verifier := randomToken(), randomToken()
	challenge := sha256.Sum256([]byte(verifier))
	a := url.Values{"client_id": {s.Client}, "redirect_uri": {redirect}, "response_type": {"code"}, "scope": {s.Scope}, "state": {state}, "code_challenge": {base64.RawURLEncoding.EncodeToString(challenge[:])}, "code_challenge_method": {"S256"}}
	for k, v := range s.Params {
		a.Set(k, v)
	}
	if s.Nonce {
		a.Set("nonce", randomToken())
	}
	authorize := s.Issuer + s.Auth + "?" + a.Encode()
	type response struct {
		code string
		err  error
	}
	replies := make(chan response, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+s.Callback, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		v := response{code: q.Get("code"), err: authorizationCallbackError(q, state, s.Issuer, false)}
		writeAuthorizationPage(w, v.err)
		select {
		case replies <- v:
		default:
		}
	})
	srv := http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	defer srv.Close()
	go func() { _ = srv.Serve(ln) }()
	if notice != nil {
		fmt.Fprintf(out, "Sign in to %s in the browser (%s plan). If it did not open, visit:\n\n  %s\n\n", s.Label, s.Plans, authorize)
	} else {
		fmt.Fprintf(out, "Open this URL to sign in to %s:\n\n  %s\n\nWaiting for the browser to redirect to %s ...\n", s.Label, authorize, redirect)
	}
	if c.env.get("ADA_NO_BROWSER") == "" {
		openBrowser(authorize)
	}
	timer := time.NewTimer(5 * time.Minute)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return errors.New("timed out waiting for the authorization redirect")
	case v := <-replies:
		if v.err != nil {
			return v.err
		}
		login, err := c.env.tokenExchange(ctx, name, s, url.Values{"grant_type": {"authorization_code"}, "client_id": {s.Client}, "code": {v.code}, "redirect_uri": {redirect}, "code_verifier": {verifier}}, Login{})
		if err != nil {
			return err
		}
		return finishSignIn(ctx, c, name, login, out, notice)
	}
}

func openBrowser(u string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", u)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", u)
	default:
		cmd = exec.Command("xdg-open", u)
	}
	if cmd.Start() == nil {
		go func() { _ = cmd.Wait() }()
	}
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

func loadLogin(name string) (Login, error) {
	return environment(nil).loadLogin(name)
}

func (env environment) loadLogin(name string) (Login, error) {
	return env.readSecrets().loadLogin(name)
}

func (r secretReader) loadLogin(name string) (Login, error) {
	login, _, err := r.subscriptionRecord(name)
	if err != nil {
		return Login{}, err
	}
	if IsGatewayLogin(name) {
		if login.BaseURL == "" || login.Access == "" {
			return Login{}, keyring.ErrNotFound
		}
		return login, nil
	}
	// Older records can lack the account claim needed for authenticated requests.
	inferred := login
	inferred.applyClaims(name, "")
	login.Account = cmp.Or(login.Account, inferred.Account)
	login.Plan = cmp.Or(login.Plan, inferred.Plan)
	login.Expires = cmp.Or(login.Expires, inferred.Expires)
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

func loginValid(name string, login Login, failedToken string) bool {
	return login.Access != "" && login.Access != failedToken &&
		(subscriptions[name].AccountHeader == "" || login.Account != "") &&
		(login.Expires == 0 || time.Now().Unix()+120 < login.Expires)
}

func (env environment) subscriptionToken(ctx context.Context, name, failedToken string) (Login, error) {
	s, err := env.providerSubscription(name)
	if err != nil {
		return Login{}, err
	}
	login, err := env.loadLogin(name)
	if err != nil || loginValid(name, login, failedToken) {
		return login, err
	}
	unlock, err := env.lockLogin(ctx, name)
	if err != nil {
		return login, err
	}
	defer unlock()
	login, err = env.loadLogin(name)
	if err != nil || loginValid(name, login, failedToken) {
		return login, err
	}
	if login.Refresh == "" {
		if subscriptions[name].AccountHeader != "" && login.Account == "" {
			return login, errMissingAccount
		}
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
	login, err := loadLogin(name)
	if errors.Is(err, keyring.ErrNotFound) {
		return SubscriptionSignedOutError(SubscriptionLabel(name))
	}
	if err != nil {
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
		login, _, err := reader.subscriptionRecord(name)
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
					fmt.Fprint(out, " · token valid for ", loginAge(login.Expires-now))
				}
			}
			fmt.Fprintln(out)
		}
	}
}

func loginAge(seconds int64) string {
	days, hours, minutes := seconds/86400, seconds%86400/3600, seconds%3600/60
	switch {
	case days > 0:
		return fmt.Sprintf("%dd%dh", days, hours)
	case hours > 0:
		return fmt.Sprintf("%dh%dm", hours, minutes)
	case minutes > 0:
		return fmt.Sprintf("%dm%ds", minutes, seconds%60)
	default:
		return fmt.Sprintf("%ds", seconds)
	}
}

func SignInDevice(ctx context.Context, c Config, name string, out io.Writer) error {
	if err := c.checkProviderPlugin(name); err != nil {
		return err
	}
	cfg, err := c.env.providerSubscription(name)
	if err != nil {
		return err
	}
	if cfg.Gateway != nil {
		return fmt.Errorf("%s does not support device login", name)
	}
	exchange := cfg.Device.Poll != ""
	path, contentType, request := cfg.Device.Start, "application/x-www-form-urlencoded", url.Values{"client_id": {cfg.Client}, "scope": {cfg.Scope}}.Encode()
	label := "token endpoint"
	if exchange {
		contentType = "application/json"
		request = wire.JSON(wire.Object{"client_id": cfg.Client})
		label = "device authorization endpoint"
	}
	start, status, err := c.env.subscriptionPost(ctx, cfg.Issuer+path, contentType, request)
	if err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	obj := subscriptionReply(start)
	if status < 200 || status >= 300 {
		if cfg.Device.Unavailable != "" && status == http.StatusNotFound {
			return errors.New(cfg.Device.Unavailable)
		}
		reason, description := subscriptionErrorParts(obj)
		return c.env.subscriptionEndpointError(label, status, start, reason, description)
	}
	code := wire.Str(obj["user_code"])
	id := wire.Str(obj[cfg.Device.ID])
	verify, complete := obj["verification_uri_complete"].(string)
	if !complete {
		verify = wire.Str(obj["verification_uri"])
	}
	if exchange {
		if _, ok := obj["user_code"].(string); !ok {
			code = wire.Str(obj[cfg.Device.AlternateCode])
		}
		verify = cfg.Issuer + cfg.Device.Verify
		if id == "" || code == "" {
			return fmt.Errorf("the device authorization endpoint returned no %s or user_code", cfg.Device.ID)
		}
	} else if id == "" {
		return fmt.Errorf("the device authorization endpoint returned no %s", cfg.Device.ID)
	}
	fmt.Fprintf(out, "To sign in to %s, open\n\n  %s\n\nand enter the code %s\n\nWaiting for the sign-in ...\n", cfg.Label, verify, code)
	interval := deviceDuration(obj["interval"], 5, 1, exchange)
	lifetime := deviceDuration(obj["expires_in"], 900, 60, exchange)
	pollCtx, cancel := context.WithTimeout(ctx, lifetime)
	defer cancel()

	path, contentType, request = cfg.Token, "application/x-www-form-urlencoded", url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:device_code"}, "device_code": {id}, "client_id": {cfg.Client}}.Encode()
	delay := interval
	if exchange {
		path = cfg.Device.Poll
		contentType = "application/json"
		request = wire.JSON(wire.Object{cfg.Device.ID: id, "user_code": code})
		delay = 0
	}
	for ; ; delay = interval {
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-pollCtx.Done():
				timer.Stop()
			case <-timer.C:
			}
		}
		if pollCtx.Err() != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
			return errDeviceCodeExpired
		}
		// The server can accept the code before expiry and return the grant after it.
		data, status, err := c.env.subscriptionPost(ctx, cfg.Issuer+path, contentType, request)
		if err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		body := subscriptionReply(data)
		if status >= 200 && status < 300 {
			var login Login
			if exchange {
				authCode, verifier := wire.Str(body["authorization_code"]), wire.Str(body["code_verifier"])
				if authCode == "" || verifier == "" {
					return errors.New("the device authorization endpoint returned no authorization_code or code_verifier")
				}
				login, err = c.env.tokenExchange(ctx, name, cfg, url.Values{"grant_type": {"authorization_code"}, "code": {authCode}, "redirect_uri": {cfg.Issuer + cfg.Device.Callback}, "client_id": {cfg.Client}, "code_verifier": {verifier}}, Login{})
			} else {
				login, err = decodeLogin(name, data, Login{})
			}
			if err != nil {
				return err
			}
			return finishSignIn(ctx, c, name, login, out, nil)
		}
		reason, description := subscriptionErrorParts(body)
		detail := subscriptionErrorText(data, reason, description)
		switch {
		case !exchange && strings.Contains(detail, "authorization_pending"):
		case !exchange && strings.Contains(detail, "slow_down") || exchange && (reason == "slow_down" || status == http.StatusTooManyRequests):
			interval = min(interval, lifetime-5*time.Second) + 5*time.Second
		case exchange && reason == "expired_token":
			return errDeviceCodeExpired
		case exchange && reason == "access_denied":
			if description != "" {
				return c.env.subscriptionEndpointError("authorization denied", status, data, "", description, id, code)
			}
			return errors.New("authorization denied")
		case exchange && (reason == "authorization_pending" || slices.Contains(cfg.Device.Pending, status)):
		default:
			return c.env.subscriptionEndpointError(label, status, data, reason, description, id, code)
		}
	}
}

var errDeviceCodeExpired = errors.New("the device code expired before the sign-in finished")

func deviceDuration(value any, fallback, minimum int64, allowString bool) time.Duration {
	const maxSeconds = int64((1<<63 - 1) / time.Second)
	seconds := fallback
	if n, ok := wire.Float(value); ok {
		seconds = int64(min(max(n, float64(minimum)), float64(maxSeconds)))
	} else if allowString {
		if n, err := strconv.ParseInt(strings.Trim(wire.Str(value), " \t\r\n"), 10, 64); err == nil {
			seconds = n
		}
	}
	return time.Duration(min(max(seconds, minimum), maxSeconds)) * time.Second
}

func subscriptionReply(data []byte) wire.Object {
	if !wire.ValidJSONDocument(data) {
		return nil
	}
	return wire.ParseExact(data)
}

func subscriptionErrorParts(body wire.Object) (reason, description string) {
	nested := wire.Obj(body["error"])
	reason = cmp.Or(wire.Str(body["error"]), wire.Str(nested["code"]))
	description = cmp.Or(wire.Str(body["error_description"]), wire.Str(nested["message"]), wire.Str(body["detail"]))
	return
}

func subscriptionErrorText(data []byte, reason, description string) string {
	if reason == "" && description == "" {
		return firstLine(strings.Trim(string(data), " \t\r\n"), 300)
	}
	return reason + "\n" + description
}

func (env environment) subscriptionEndpointError(label string, status int, body []byte, reason, description string, credentials ...string) error {
	var secrets trackedSecrets
	for _, value := range credentials {
		secrets.add("oauth", value)
	}
	reason = env.redact(secrets.redact(reason))
	description = env.redact(secrets.redact(description))
	switch {
	case reason != "" && description != "":
		return fmt.Errorf("%s: %s: %s", label, reason, description)
	case reason != "" || description != "":
		return fmt.Errorf("%s: %s", label, cmp.Or(reason, description))
	default:
		return fmt.Errorf("%s: %w", label, env.subscriptionHTTPError(status, body, &secrets))
	}
}

func (env environment) subscriptionHTTPError(status int, body []byte, secrets *trackedSecrets) error {
	line, _, _ := strings.Cut(strings.Trim(string(body), " \t\r\n"), "\n")
	line = env.redact(secrets.redact(line))
	line = strings.Map(func(r rune) rune {
		if r != '\t' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, line[:utf8Cut(line, 300)])
	if line == "" {
		return fmt.Errorf("HTTP %d", status)
	}
	return fmt.Errorf("HTTP %d: %s", status, line)
}

func (env environment) subscriptionPost(ctx context.Context, target, contentType, input string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", target, strings.NewReader(input))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", contentType)
	base := env.newHTTPTransport()
	defer base.CloseIdleConnections()
	client := http.Client{Transport: wire.HTTPTransport{Base: base}, Timeout: 30 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := sendSubscriptionRequest(&client, req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	const limit = 1 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, resp.StatusCode, subscriptionRequestFailure(err)
	}
	if len(data) > limit {
		return nil, resp.StatusCode, errors.New("response exceeds 1 MiB")
	}
	return data, resp.StatusCode, nil
}

func sendSubscriptionRequest(client *http.Client, req *http.Request) (*http.Response, error) {
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "ada/"+Version)
	resp, err := client.Do(req)
	if err != nil {
		return nil, subscriptionRequestFailure(err)
	}
	return resp, nil
}

func subscriptionRequestFailure(err error) error {
	if errors.Is(err, context.Canceled) {
		return networkRequestError{message: "cancelled", cause: err}
	}
	// The outer URL error can include credentials from a configured endpoint.
	if outbound, ok := errors.AsType[*url.Error](err); ok {
		err = outbound.Err
	}
	if timeout, ok := errors.AsType[net.Error](err); ok && timeout.Timeout() {
		return networkRequestError{message: "network error: Timeout", cause: err}
	}
	if name := wire.DNSNotFoundErrorName(err); name != "" {
		return networkRequestError{message: "network error: " + name, cause: err}
	}
	return modelRequestFailure(err)
}
