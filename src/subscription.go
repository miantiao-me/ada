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
	"maps"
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
	"github.com/miantiao-me/ada/src/wire"
	"github.com/zalando/go-keyring"
)

const codexClientVersion = "0.172.0"
const grokClientVersion = "1.0.106"
const legacyGrokBuildModel = "grok-build"
const legacyGrokBuildRef = "grok/" + legacyGrokBuildModel
const grokBuildReplacement = "grok-4.7"

func subscriptionCatalogPath(name string) string {
	return environment(nil).subscriptionCatalogPath(name)
}

func (env environment) subscriptionCatalogPath(name string) string {
	return filepath.Join(env.cacheDir(), name+"-catalog.json")
}

type subscriptionCatalog struct {
	Models            json.RawMessage `json:"models"`
	GrokBuildRejected bool            `json:"grok_build_rejected"`
}

func (env environment) readSubscriptionCatalog(name string) subscriptionCatalog {
	data, err := readFileLimited(env.subscriptionCatalogPath(name), (4<<20)-1)
	if err != nil || !wire.ValidJSONDocument(data) {
		return subscriptionCatalog{}
	}
	var catalog map[string]json.RawMessage
	if err := json.Unmarshal(data, &catalog); err != nil {
		return subscriptionCatalog{}
	}
	// Earlier Ada versions wrote the model map directly. Ada wraps it in the provider document.
	if entry := catalog[name]; len(entry) != 0 {
		var wrapped subscriptionCatalog
		if err := json.Unmarshal(entry, &wrapped); err != nil {
			return subscriptionCatalog{}
		}
		if len(wrapped.Models) != 0 {
			return wrapped
		}
	}
	return subscriptionCatalog{Models: data}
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

func (c Config) discoverGrokBuildModel(ctx context.Context, ref string) string {
	if ref != legacyGrokBuildRef || len(c.env.subscriptionModels("grok").values) != 0 {
		return ref
	}
	// The bundled Ada snapshot predates the current model on some Grok plans.
	if len(c.refreshGrokBuildModels(ctx, false)) == 0 {
		return ref
	}
	return canonicalModelRef(c, ref)
}

func (c Config) recoverGrokBuildModel(ctx context.Context, ref string, err error) string {
	problem, ok := errors.AsType[*modelHTTPError](err)
	if ref == legacyGrokBuildRef && ok && (problem.status == http.StatusNotFound || problem.modelNotFound) &&
		slices.Contains(c.refreshGrokBuildModels(ctx, true), grokBuildReplacement) {
		return "grok/" + grokBuildReplacement
	}
	return ref
}

func (c Config) refreshGrokBuildModels(ctx context.Context, rejected bool) []string {
	if c.env.get("ADA_OFFLINE") != "" || ctx.Err() != nil {
		return nil
	}
	provider := providerConfig(c, "grok")
	baseURL := providers["grok"].BaseURL
	if provider.BaseURL != baseURL {
		return nil
	}
	for _, model := range []string{legacyGrokBuildModel, grokBuildReplacement} {
		if provider.modelSpec("grok", model).BaseURL != baseURL {
			return nil
		}
	}
	models, err := updateSubscriptionCatalog(ctx, c, "grok", rejected)
	if err != nil {
		return nil
	}
	return models
}

func (env environment) subscriptionGet(ctx context.Context, name, endpoint string) (wire.Object, Login, error) {
	login, err := env.subscriptionToken(ctx, name, "")
	if err != nil {
		return nil, Login{}, loginError(name, err)
	}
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
		if name == "codex" {
			req.Header.Set("originator", "ada")
			if login.Account != "" {
				req.Header.Set("ChatGPT-Account-Id", login.Account)
			}
		} else {
			req.Header.Set("X-XAI-Token-Auth", "xai-grok-cli")
			req.Header.Set("x-grok-client-version", grokClientVersion)
		}
		return sendSubscriptionRequest(&client, req)
	}
	resp, err := get(login)
	if err != nil {
		return nil, Login{}, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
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
		if len(data) > limit {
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

func fetchSubscriptionModels(ctx context.Context, c Config, name string) ([]string, error) {
	return updateSubscriptionCatalog(ctx, c, name, false)
}

func updateSubscriptionCatalog(ctx context.Context, c Config, name string, grokBuildRejected bool) ([]string, error) {
	p := providerConfig(c, name)
	endpoint := strings.TrimRight(p.BaseURL, "/") + "/models"
	list := "data"
	if name == "codex" {
		list = "models"
		endpoint += "?client_version=" + codexClientVersion
	}
	v, login, err := c.env.subscriptionGet(ctx, name, endpoint)
	if err != nil {
		return nil, err
	}
	models := make(map[string]wire.Object)
	for _, row := range wire.Arr(v[list]) {
		m := wire.Obj(row)
		id := wire.Str(m["id"])
		var images, pdf, audio bool
		for _, item := range wire.Arr(m["input_modalities"]) {
			modality := wire.Str(item)
			images = images || strings.HasPrefix(modality, "image")
			pdf = pdf || modality == "pdf" || modality == "application/pdf"
			audio = audio || strings.HasPrefix(modality, "audio")
		}
		spec := wire.Object{"images": images, "pdf": pdf}
		if name == "codex" {
			id = wire.Str(m["slug"])
			if visibility, ok := m["visibility"].(string); ok && visibility != "list" {
				continue
			}
			efforts := []string{}
			for _, level := range wire.Arr(m["supported_reasoning_levels"]) {
				effort := wire.Str(wire.Obj(level)["effort"])
				if slices.Contains(effortLevels, effort) {
					efforts = append(efforts, effort)
				}
			}
			spec["context"] = subscriptionModelInt(m["context_window"], 272000)
			spec["name"] = cmp.Or(wire.Str(m["display_name"]), id)
			spec["max_output"] = 128000
			spec["efforts"] = efforts
			spec["temperature"] = false
			spec["pdf"] = images || pdf
		} else {
			spec["context"] = cmp.Or(subscriptionModelInt(m["context_window"], 0),
				subscriptionModelInt(m["context_length"], 0), subscriptionModelInt(m["max_context_length"], 0), 256000)
			spec["name"] = cmp.Or(wire.Str(m["name"]), wire.Str(m["display_name"]), id)
			spec["max_output"] = cmp.Or(subscriptionModelInt(m["max_output_tokens"], 0), 64000)
			spec["reasoning"] = true
			spec["audio"] = audio
		}
		if id != "" {
			models[id] = spec
		}
	}
	if len(models) == 0 {
		return nil, errors.New("no models in the response")
	}
	unlock, err := c.env.lockLogin(ctx, name)
	if err != nil {
		return nil, err
	}
	defer unlock()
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
	entry := wire.Object{"models": models}
	if name == "grok" && p.BaseURL == providers["grok"].BaseURL {
		_, replacementAvailable := models[grokBuildReplacement]
		if grokBuildRejected && replacementAvailable || c.env.readSubscriptionCatalog(name).GrokBuildRejected {
			// The model list can keep advertising Grok Build after chat rejects it.
			entry["grok_build_rejected"] = true
			if replacementAvailable {
				delete(models, legacyGrokBuildModel)
			}
		}
	}
	doc := wire.Object{name: entry}
	ids := slices.Sorted(maps.Keys(models))
	path, body := c.env.subscriptionCatalogPath(name), []byte(wire.JSON(doc))
	if catalogFileMatches(path, body) {
		return ids, nil
	}
	return ids, atomicWrite(path, body, 0600)
}

func subscriptionModelInt(value any, fallback int64) int64 {
	number, _ := value.(json.Number)
	return configInt(json.RawMessage(number), fallback)
}

func RefreshSubscriptionModels(ctx context.Context, c Config) error {
	var errs []error
	for _, name := range subscriptionNames {
		// A registry refresh must not send account credentials to a project-supplied gateway.
		configured := c.Providers[name]
		if configured.repositoryConfig && configured.BaseURL != "" && strings.TrimRight(configured.BaseURL, "/") != providers[name].BaseURL {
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

type subscription struct{ label, plans, issuer, auth, token, client, scope, host, listen, callback string }

var subscriptions = map[string]subscription{
	"codex": {"ChatGPT", "ChatGPT Plus, Pro, Business, Enterprise or Edu", "https://auth.openai.com", "/oauth/authorize", "/oauth/token", "app_EMoamEEZ73f0CkXaXp7hrann", "openid profile email offline_access", "localhost", "127.0.0.1:1455", "/auth/callback"},
	"grok":  {"Grok", "SuperGrok or X Premium", "https://auth.x.ai", "/oauth2/authorize", "/oauth2/token", "b1a00492-073a-47ea-816f-4c329264a828", "openid profile email offline_access grok-cli:access api:access", "127.0.0.1", "127.0.0.1:0", "/callback"},
}

type Login struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
	Expires int64  `json:"expires_at"`
	Account string `json:"account_id"`
	Plan    string `json:"plan"`
	Email   string `json:"email,omitempty"`
}

func (login Login) sameAccountPlan(other Login) bool {
	return login.Account == other.Account && login.Plan == other.Plan
}

var subscriptionNames = []string{"codex", "grok"}

func subscriptionKeyNames() []string {
	names := make([]string, len(subscriptionNames))
	for i, id := range subscriptionNames {
		names[i] = "login:" + id
	}
	return names
}

func SubscriptionLabel(name string) string { return subscriptions[name].label }

func SubscriptionPlans(name string) string { return subscriptions[name].plans }

func subscriptionUsageLimit(body string) bool {
	return strings.Contains(body, "usage_limit_reached") || strings.Contains(body, "usage_not_included")
}

func (login Login) description() string {
	if login.Plan == "" {
		return login.Email
	}
	s := login.Plan + " plan"
	if login.Email != "" {
		s += ", " + login.Email
	}
	return s
}

func (env environment) providerSubscription(name string) (subscription, error) {
	s, ok := subscriptions[name]
	if !ok {
		return s, fmt.Errorf("unknown subscription %q", name)
	}
	s.issuer = env.releaseURL("ADA_"+strings.ToUpper(name)+"_ISSUER", s.issuer)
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
	s, err := c.env.providerSubscription(name)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", s.listen)
	if err != nil {
		if name == "codex" {
			return errors.New("cannot listen on 127.0.0.1:1455 for the redirect: is another ada or Codex login running?")
		}
		return errors.New("cannot listen on 127.0.0.1 for the redirect")
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	redirect := fmt.Sprintf("http://%s:%d%s", s.host, port, s.callback)
	state, verifier := randomToken(), randomToken()
	challenge := sha256.Sum256([]byte(verifier))
	a := url.Values{"client_id": {s.client}, "redirect_uri": {redirect}, "response_type": {"code"}, "scope": {s.scope}, "state": {state}, "code_challenge": {base64.RawURLEncoding.EncodeToString(challenge[:])}, "code_challenge_method": {"S256"}}
	if name == "codex" {
		a.Set("id_token_add_organizations", "true")
		a.Set("codex_cli_simplified_flow", "true")
		a.Set("originator", "ada")
	} else {
		a.Set("nonce", randomToken())
	}
	authorize := s.issuer + s.auth + "?" + a.Encode()
	type response struct {
		code string
		err  error
	}
	replies := make(chan response, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+s.callback, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		v := response{code: q.Get("code"), err: authorizationCallbackError(q, state, s.issuer, false)}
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
		fmt.Fprintf(out, "Sign in to %s in the browser (%s plan). If it did not open, visit:\n\n  %s\n\n", s.label, s.plans, authorize)
	} else {
		fmt.Fprintf(out, "Open this URL to sign in to %s:\n\n  %s\n\nWaiting for the browser to redirect to %s ...\n", s.label, authorize, redirect)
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
		login, err := c.env.tokenExchange(ctx, name, s, url.Values{"grant_type": {"authorization_code"}, "client_id": {s.client}, "code": {v.code}, "redirect_uri": {redirect}, "code_verifier": {verifier}}, Login{})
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
func (env environment) tokenExchange(ctx context.Context, name string, s subscription, form url.Values, prior Login) (Login, error) {
	data, status, err := env.subscriptionPost(ctx, s.issuer+s.token, "application/x-www-form-urlencoded", form.Encode())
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
	if name == "codex" && login.Account == "" {
		return prior, errCodexAccount
	}
	return login, nil
}

func (l *Login) applyClaims(name, idToken string) {
	id, access := jwtClaims(idToken), jwtClaims(l.Access)
	if l.Expires == 0 {
		l.Expires = configInt(access["exp"], 0)
	}
	l.Email = cmp.Or(configString(id["email"]), l.Email)
	if name == "grok" {
		if id == nil {
			id = access
		}
		l.Account = cmp.Or(configString(id["sub"]), l.Account)
		return
	}
	for _, v := range []map[string]json.RawMessage{id, access} {
		claims := configObject(v["https://api.openai.com/auth"])
		if id := configString(claims["chatgpt_account_id"]); id != "" {
			l.Account = id
		}
		if plan := configString(claims["chatgpt_plan_type"]); plan != "" {
			l.Plan = plan
		}
	}
}

var (
	errExpiredLogin              = errors.New("subscription login has expired")
	errCodexAccount              = errors.New("the ChatGPT token names no account (is this a ChatGPT plan login?)")
	errNoSubscriptionAccessToken = errors.New("the token endpoint returned no access_token")
)

func loginError(name string, err error) error {
	label := SubscriptionLabel(name)
	switch {
	case errors.Is(err, keyring.ErrNotFound):
		return fmt.Errorf("not signed in to %s: run `ada login %s` (needs a %s subscription)", label, name, SubscriptionPlans(name))
	case errors.Is(err, errExpiredLogin):
		return fmt.Errorf("the %s sign-in has expired: run `ada login %s`", label, name)
	case errors.Is(err, errCodexAccount):
		return fmt.Errorf("%w. Run `ada login codex` to sign in again", err)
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
	// Older records can lack the account claim needed to make Codex requests.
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
		(name != "codex" || login.Account != "") &&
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
		if name == "codex" && login.Account == "" {
			return login, errCodexAccount
		}
		return login, errExpiredLogin
	}
	form := url.Values{"grant_type": {"refresh_token"}, "client_id": {s.client}, "refresh_token": {login.Refresh}}
	if name == "codex" {
		form.Set("scope", "openid profile email")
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
		form := url.Values{"token": {login.Refresh}, "token_type_hint": {"refresh_token"}, "client_id": {s.client}}
		_, _, _ = env.subscriptionPost(ctx, s.issuer+strings.TrimSuffix(s.token, "token")+"revoke", "application/x-www-form-urlencoded", form.Encode())
	}
	if err := SetSecret("login:"+name, ""); err != nil {
		return err
	}
	_ = os.Remove(subscriptionCatalogPath(name))
	return nil
}

type SubscriptionSignedOutError string

func (e SubscriptionSignedOutError) Error() string { return "not signed in to " + string(e) }

func SubscriptionUsage(ctx context.Context, c Config, name string) (wire.Object, error) {
	usage, _, err := subscriptionUsage(ctx, c, name)
	return usage, err
}

func subscriptionUsage(ctx context.Context, c Config, name string) (wire.Object, Login, error) {
	if name == "" {
		provider, _ := SplitModel(c.Model)
		if _, ok := subscriptions[provider]; ok {
			name = provider
		} else {
			for _, candidate := range subscriptionNames {
				if _, err := c.env.loadLogin(candidate); err == nil {
					name = candidate
					break
				}
			}
		}
		if name == "" {
			return nil, Login{}, errors.New("not signed in to a subscription (`ada login codex` or `ada login grok`)")
		}
	}
	if name == "grok" {
		if _, err := c.env.subscriptionToken(ctx, name, ""); err != nil {
			return nil, Login{}, loginError(name, err)
		}
		return nil, Login{}, errors.New("plan usage is unavailable in Ada for Grok. Check grok.com")
	}
	if name != "codex" {
		return nil, Login{}, errors.New("usage is available for ChatGPT subscriptions")
	}
	p := providerConfig(c, name)
	base := strings.TrimSuffix(strings.TrimRight(p.BaseURL, "/"), "/codex")
	return c.env.subscriptionGet(ctx, name, base+"/wham/usage")
}

func PrintSubscriptionUsage(ctx context.Context, c Config, name string, raw bool, out io.Writer) error {
	usage, login, err := subscriptionUsage(ctx, c, name)
	if err != nil {
		return err
	}
	if raw {
		encoder := json.NewEncoder(out)
		encoder.SetEscapeHTML(false)
		return encoder.Encode(usage)
	}
	plan, ok := usage["plan_type"].(string)
	if !ok {
		plan = login.Plan
	}
	fmt.Fprintf(out, "ChatGPT %s plan", plan)
	if login.Email != "" {
		fmt.Fprint(out, " · ", login.Email)
	}
	fmt.Fprintln(out)
	rate := wire.Obj(usage["rate_limit"])
	for _, window := range []struct{ key, label string }{
		{"primary_window", "short window"},
		{"secondary_window", "weekly"},
	} {
		rawWindow := rate[window.key]
		if rawWindow == nil {
			continue
		}
		value := wire.Obj(rawWindow)
		label := window.label
		if span := wire.Int(value["limit_window_seconds"]); span > 0 {
			label = humanSpan(span)
		}
		used := min(100, max(0, wire.Int(value["used_percent"])))
		reset := humanSpan(wire.Int(value["reset_after_seconds"]))
		fmt.Fprintf(out, "  %-8s %3d%% used · resets in %s\n", label, used, reset)
	}
	if rate["limit_reached"] == true {
		fmt.Fprintln(out, "  the limit is reached")
	}
	credits := wire.Obj(usage["credits"])
	if credits["unlimited"] == true {
		fmt.Fprintln(out, "  credits  unlimited")
	} else if balance := wire.Str(credits["balance"]); balance != "" {
		amount, _ := strconv.ParseFloat(balance, 64)
		fmt.Fprintf(out, "  credits  %s\n", FormatDecimal(amount, 0))
	}
	return nil
}

func humanSpan(seconds int) string {
	seconds = max(0, seconds)
	days, hours, minutes := seconds/86400, seconds%86400/3600, seconds%3600/60
	switch {
	case days > 0 && hours > 0:
		return fmt.Sprintf("%dd%dh", days, hours)
	case days > 0:
		return fmt.Sprintf("%dd", days)
	case hours > 0 && minutes > 0:
		return fmt.Sprintf("%dh%dm", hours, minutes)
	case hours > 0:
		return fmt.Sprintf("%dh", hours)
	case minutes > 0:
		return fmt.Sprintf("%dm", minutes)
	default:
		return fmt.Sprintf("%ds", seconds)
	}
}

func SubscriptionStatus(out io.Writer) {
	now := time.Now().Unix()
	reader := environment(nil).readSecrets()
	for _, name := range subscriptionNames {
		login, _, err := reader.subscriptionRecord(name)
		switch {
		case errors.Is(err, keyring.ErrNotFound):
			fmt.Fprintf(out, "%-5s  not signed in · `ada login %s` (%s)\n", name, name, subscriptions[name].plans)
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
	cfg, err := c.env.providerSubscription(name)
	if err != nil {
		return err
	}
	codex := name == "codex"
	path, contentType, request := "/oauth2/device/code", "application/x-www-form-urlencoded", url.Values{"client_id": {cfg.client}, "scope": {cfg.scope}}.Encode()
	label := "token endpoint"
	if codex {
		path = "/api/accounts/deviceauth/usercode"
		contentType = "application/json"
		request = wire.JSON(wire.Object{"client_id": cfg.client})
		label = "device authorization endpoint"
	}
	start, status, err := c.env.subscriptionPost(ctx, cfg.issuer+path, contentType, request)
	if err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	obj := subscriptionReply(start)
	if status < 200 || status >= 300 {
		if codex && status == http.StatusNotFound {
			return errors.New("device code login is not enabled for this ChatGPT server; run `ada login codex` or enable device code sign-in in ChatGPT security settings")
		}
		reason, description := subscriptionErrorParts(obj)
		return c.env.subscriptionEndpointError(label, status, start, reason, description)
	}
	code := wire.Str(obj["user_code"])
	id := wire.Str(obj["device_code"])
	verify, complete := obj["verification_uri_complete"].(string)
	if !complete {
		verify = wire.Str(obj["verification_uri"])
	}
	if codex {
		id = wire.Str(obj["device_auth_id"])
		if _, ok := obj["user_code"].(string); !ok {
			code = wire.Str(obj["usercode"])
		}
		verify = cfg.issuer + "/codex/device"
		if id == "" || code == "" {
			return errors.New("the device authorization endpoint returned no device_auth_id or user_code")
		}
	} else if id == "" {
		return errors.New("the device authorization endpoint returned no device_code")
	}
	fmt.Fprintf(out, "To sign in to %s, open\n\n  %s\n\nand enter the code %s\n\nWaiting for the sign-in ...\n", cfg.label, verify, code)
	interval := deviceDuration(obj["interval"], 5, 1, codex)
	lifetime := deviceDuration(obj["expires_in"], 900, 60, codex)
	pollCtx, cancel := context.WithTimeout(ctx, lifetime)
	defer cancel()

	path, contentType, request = cfg.token, "application/x-www-form-urlencoded", url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:device_code"}, "device_code": {id}, "client_id": {cfg.client}}.Encode()
	delay := interval
	if codex {
		path = "/api/accounts/deviceauth/token"
		contentType = "application/json"
		request = wire.JSON(wire.Object{"device_auth_id": id, "user_code": code})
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
		data, status, err := c.env.subscriptionPost(ctx, cfg.issuer+path, contentType, request)
		if err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		body := subscriptionReply(data)
		if status >= 200 && status < 300 {
			var login Login
			if codex {
				authCode, verifier := wire.Str(body["authorization_code"]), wire.Str(body["code_verifier"])
				if authCode == "" || verifier == "" {
					return errors.New("the device authorization endpoint returned no authorization_code or code_verifier")
				}
				login, err = c.env.tokenExchange(ctx, name, cfg, url.Values{"grant_type": {"authorization_code"}, "code": {authCode}, "redirect_uri": {cfg.issuer + "/deviceauth/callback"}, "client_id": {cfg.client}, "code_verifier": {verifier}}, Login{})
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
		case !codex && strings.Contains(detail, "authorization_pending"):
		case !codex && strings.Contains(detail, "slow_down") || codex && (reason == "slow_down" || status == http.StatusTooManyRequests):
			interval = min(interval, lifetime-5*time.Second) + 5*time.Second
		case codex && reason == "expired_token":
			return errDeviceCodeExpired
		case codex && reason == "access_denied":
			if description != "" {
				return c.env.subscriptionEndpointError("authorization denied", status, data, "", description, id, code)
			}
			return errors.New("authorization denied")
		case codex && (reason == "authorization_pending" || status == http.StatusForbidden || status == http.StatusNotFound):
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
