package ada

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/miantiao-me/ada/src/wire"
	"golang.org/x/oauth2"
)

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
	state, verifier := oauth2.GenerateVerifier(), oauth2.GenerateVerifier()
	a := url.Values{
		"client_id": {s.Client}, "redirect_uri": {redirect}, "response_type": {"code"}, "scope": {s.Scope},
		"state": {state}, "code_challenge": {oauth2.S256ChallengeFromVerifier(verifier)}, "code_challenge_method": {"S256"},
	}
	for k, v := range s.Params {
		a.Set(k, v)
	}
	if s.Nonce {
		a.Set("nonce", oauth2.GenerateVerifier())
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
