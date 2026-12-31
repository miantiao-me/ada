package ada

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/miantiao-me/ada/src/wire"
)

func (env environment) subscriptionGet(ctx context.Context, name, endpoint string, usage bool, login Login) (wire.Object, Login, error) {
	sub := subscriptions[name]
	initialLogin := login
	base := env.newHTTPTransport()
	defer base.CloseIdleConnections()
	client := http.Client{Transport: wire.HTTPTransport{Base: base}, Timeout: 20 * time.Second, CheckRedirect: wire.NoRedirect}
	get := func(login Login) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+login.Access)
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
	client := http.Client{Transport: wire.HTTPTransport{Base: base}, Timeout: 30 * time.Second, CheckRedirect: wire.NoRedirect}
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
