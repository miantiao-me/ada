package ada

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

func TestPluginHTTPKeepsHeadersThroughTLSAndProxies(t *testing.T) {
	respond := func(w http.ResponseWriter) {
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		fmt.Fprint(rw, "HTTP/1.1 200 OK\r\nZ-First: one\r\nA-Second: two\r\nContent-Length: 7\r\nConnection: close\r\n\r\nfixture")
		if err := rw.Flush(); err != nil {
			t.Error(err)
		}
	}
	httpOriginHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Authorization") != "" {
			t.Error("origin received proxy credentials")
		}
		if r.URL.IsAbs() {
			t.Error("tunneled request used absolute form")
		}
		respond(w)
	})
	plainOrigin := httptest.NewServer(httpOriginHandler)
	t.Cleanup(plainOrigin.Close)
	origin := httptest.NewTLSServer(httpOriginHandler)
	t.Cleanup(origin.Close)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Authorization") != "Basic Zml4dHVyZTpwYXNzd29yZA==" {
			t.Error("proxy did not receive fixture authentication")
		}
		if r.Method != http.MethodConnect {
			if !r.URL.IsAbs() {
				t.Error("proxy request did not use absolute form")
			}
			respond(w)
			return
		}
		if r.Host == "fixture.invalid:80" {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.Host != origin.Listener.Addr().String() && r.Host != plainOrigin.Listener.Addr().String() {
			t.Errorf("unexpected CONNECT target %q", r.Host)
			return
		}
		backend, err := net.DialTimeout("tcp", r.Host, time.Second)
		if err != nil {
			t.Error(err)
			return
		}
		defer backend.Close()
		client, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer client.Close()
		fmt.Fprint(rw, "HTTP/1.1 200 Connection Established\r\n\r\n")
		if err := rw.Flush(); err != nil {
			t.Error(err)
			return
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer backend.Close()
			io.Copy(backend, rw)
		}()
		io.Copy(client, backend)
		client.Close()
		<-done
	})
	proxy := httptest.NewServer(handler)
	t.Cleanup(proxy.Close)
	secureProxy := httptest.NewTLSServer(handler)
	t.Cleanup(secureProxy.Close)
	for _, test := range []struct{ name, url, proxy string }{
		{"direct HTTPS", origin.URL, ""},
		{"forwarded HTTP through HTTP proxy", "http://fixture.invalid", proxy.URL},
		{"forwarded HTTP through HTTPS proxy", "http://fixture.invalid", secureProxy.URL},
		{"tunneled HTTP through HTTP proxy", plainOrigin.URL, proxy.URL},
		{"tunneled HTTP through HTTPS proxy", plainOrigin.URL, secureProxy.URL},
		{"HTTPS over HTTP proxy", origin.URL, proxy.URL},
		{"HTTPS over HTTPS proxy", origin.URL, secureProxy.URL},
	} {
		t.Run(test.name, func(t *testing.T) {
			base := origin.Client().Transport.(*http.Transport).Clone()
			if test.proxy != "" {
				proxyURL, err := url.Parse(test.proxy)
				if err != nil {
					t.Fatal(err)
				}
				proxyURL.User = url.UserPassword("fixture", "password")
				base.Proxy = http.ProxyURL(proxyURL)
			}
			client := newPluginHTTPTransport(base)
			defer client.transport.CloseIdleConnections()
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, test.url, nil)
			if err != nil {
				t.Fatal(err)
			}
			res, headers, err := client.roundTrip(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			body, err := io.ReadAll(res.Body)
			want := []string{"z-first", "a-second", "content-length", "connection"}
			if err != nil || string(body) != "fixture" || !slices.Equal(headers.order, want) {
				t.Fatalf("body %q, headers %v, err %v", body, headers.order, err)
			}
		})
	}
}

func TestPluginHTTPFallsBackToForwardingAfterConnectRejection(t *testing.T) {
	for _, test := range []struct {
		status, connectAttempts int
	}{
		{http.StatusMethodNotAllowed, 1},
		{http.StatusBadGateway, 2},
	} {
		t.Run(http.StatusText(test.status), func(t *testing.T) {
			var connects, forwarded atomic.Int32
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodConnect {
					connects.Add(1)
					w.WriteHeader(test.status)
					return
				}
				forwarded.Add(1)
				if !r.URL.IsAbs() || r.Method != http.MethodPost {
					t.Errorf("forwarded request = %s %s", r.Method, r.URL)
				}
				_, _ = io.Copy(w, r.Body)
			}))
			defer proxy.Close()
			env := environment{"HTTP_PROXY": proxy.URL}
			cfg := PluginConfig{Net: []string{"fixture.invalid"}}
			transport := newPluginHTTPTransport(env.newHTTPTransport())
			defer transport.transport.CloseIdleConnections()
			for _, body := range []string{"first upload", "second upload"} {
				request, err := preparePluginFetch(true, cfg, "http://fixture.invalid/upload", wire.Object{"method": http.MethodPost, "body": body})
				if err != nil {
					t.Fatal(err)
				}
				reply, err := env.pluginFetch(t.Context(), transport, cfg, request)
				if err != nil || reply.Status != http.StatusOK || reply.Body != body {
					t.Fatalf("forwarded response = %+v, error = %v", reply, err)
				}
			}
			if int(connects.Load()) != test.connectAttempts || forwarded.Load() != 2 {
				t.Fatalf("CONNECT attempts = %d, forwarded requests = %d", connects.Load(), forwarded.Load())
			}
		})
	}
}

func TestPluginHTTPConnectsDirectlyWhenProxyIsTheOrigin(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.IsAbs() || r.Header.Get("Proxy-Authorization") != "" {
			t.Errorf("expected a direct request, got %s %s", r.Method, r.URL)
		}
		_, _ = io.Copy(w, r.Body)
	}))
	defer server.Close()
	env := environment{"HTTP_PROXY": strings.Replace(server.URL, "http://", "http://fixture:password@", 1)}
	transport := newPluginHTTPTransport(env.newHTTPTransport())
	defer transport.transport.CloseIdleConnections()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL, strings.NewReader("direct"))
	if err != nil {
		t.Fatal(err)
	}
	res, _, err := transport.roundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil || string(body) != "direct" {
		t.Fatalf("direct response = %q, error = %v", body, err)
	}
}

func TestPluginHTTPReusedConnectionKeepsCurrentHeaders(t *testing.T) {
	addresses := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		addresses <- r.RemoteAddr
		w.Header().Set("X-Request-Path", r.URL.Path)
		fmt.Fprint(w, "fixture")
	}))
	t.Cleanup(server.Close)
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.Proxy = nil
	client := newPluginHTTPTransport(base)
	defer client.transport.CloseIdleConnections()
	for _, path := range []string{"/first", "/second"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		res, headers, err := client.roundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		_, err = io.Copy(io.Discard, res.Body)
		res.Body.Close()
		if err != nil || headers.values["x-request-path"] != path {
			t.Fatalf("request %s returned %v, %v", path, headers.values, err)
		}
	}
	if first, second := <-addresses, <-addresses; first != second {
		t.Fatalf("requests used different connections: %s and %s", first, second)
	}
}

func TestPluginFetchReportsTLSAndProxyFailures(t *testing.T) {
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("untrusted TLS origin received a request")
	}))
	defer origin.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Header.Get("Authorization") != "" {
			t.Errorf("HTTPS origin request reached the proxy outside a tunnel: %s", r.Method)
		}
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxy.Close()
	for _, test := range []struct {
		name string
		env  environment
		want string
	}{
		{"untrusted TLS", environment{}, "network error: TlsInitializationFailed"},
		{"proxy rejects CONNECT", environment{"HTTPS_PROXY": proxy.URL}, "proxy CONNECT failed: HTTP 502"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := PluginConfig{Net: []string{"127.0.0.1"}}
			request, err := preparePluginFetch(true, cfg, origin.URL, wire.Object{
				"headers": []any{[]any{"Authorization", "Bearer fixture"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			transport := newPluginHTTPTransport(test.env.newHTTPTransport())
			defer transport.transport.CloseIdleConnections()
			if _, err := test.env.pluginFetch(t.Context(), transport, cfg, request); err == nil || err.Error() != test.want {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestProxyRouting(t *testing.T) {
	for _, tc := range []struct {
		name, url, want string
		env             environment
	}{
		{"lowercase wins", "http://127.0.0.1/", "http://lower.test:3128", environment{"http_proxy": " lower.test:3128 ", "HTTP_PROXY": "upper.test:8080"}},
		{"all proxy fallback", "https://127.0.0.1/", "http://fallback.test:8080", environment{"ALL_PROXY": "fallback.test:8080"}},
		{"HTTPS proxy overrides fallback", "https://127.0.0.1/", "https://secure.test:8443", environment{"HTTPS_PROXY": "https://secure.test:8443", "all_proxy": "fallback.test:8080"}},
		{"invalid primary URL", "http://127.0.0.1/", "", environment{"http_proxy": "bad://invalid", "ALL_PROXY": "fallback.test:8080"}},
		{"invalid proxy port", "http://127.0.0.1/", "", environment{"HTTP_PROXY": "invalid.test:65536"}},
		{"different bypass port", "http://127.0.0.1:8080/", "http://p.test:1234", environment{"all_proxy": "p.test:1234", "NO_PROXY": "127.0.0.1:8000"}},
		{"explicit bypass port", "http://127.0.0.1:08080/", "", environment{"all_proxy": "p.test:1234", "NO_PROXY": "127.0.0.1:8080"}},
		{"default HTTPS port", "https://example.test/", "", environment{"all_proxy": "p.test:1234", "NO_PROXY": "example.test:443"}},
		{"lowercase no_proxy wins", "http://UPPER.test./", "http://p.test:1234", environment{"ALL_PROXY": "p.test:1234", "no_proxy": "lower.test", "NO_PROXY": "upper.test"}},
		{"wildcard", "http://127.0.0.1/", "", environment{"ALL_PROXY": "p.test:1234", "NO_PROXY": "*"}},
		{"leading dot matches base", "https://Example.test./", "", environment{"ALL_PROXY": "p.test:1234", "NO_PROXY": ".example.test"}},
		{"wildcard prefix matches subdomain", "https://sub.example.test/", "", environment{"ALL_PROXY": "p.test:1234", "NO_PROXY": "*.example.test"}},
		{"domain boundary", "https://notexample.test/", "http://p.test:1234", environment{"ALL_PROXY": "p.test:1234", "NO_PROXY": ".example.test"}},
		{"IPv4 CIDR", "http://10.22.1.9/", "", environment{"ALL_PROXY": "p.test:1234", "NO_PROXY": "10.0.0.0/8"}},
		{"IPv6 CIDR", "http://[fd42::5]/", "", environment{"ALL_PROXY": "p.test:1234", "NO_PROXY": "[fd00::]/8"}},
		{"IPv6 port", "http://[::1]:8000/", "", environment{"ALL_PROXY": "p.test:1234", "NO_PROXY": "[0:0:0:0:0:0:0:1]:8000"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, tc.url, nil)
			if err != nil {
				t.Fatal(err)
			}
			proxy, err := tc.env.proxyFunc()(req)
			if err != nil {
				t.Fatal(err)
			}
			got := ""
			if proxy != nil {
				got = proxy.String()
			}
			if got != tc.want {
				t.Fatalf("proxy = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestEmbeddedModelsUseTheirOwnProxy(t *testing.T) {
	fixture := func(reply string, proxied bool) *httptest.Server {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.IsAbs() != proxied || (r.Header.Get("Proxy-Authorization") != "") != proxied {
				t.Errorf("unexpected proxy routing or auth for %q", reply)
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"id":"fixture","content":[{"type":"text","text":%q}],"stop_reason":"end_turn","usage":{}}`, reply)
		}))
		t.Cleanup(server.Close)
		return server
	}
	origin := fixture("direct", false)
	proxy := fixture("through proxy", true)
	for _, direct := range []bool{false, true} {
		env := environment{
			"ANTHROPIC_BASE_URL": origin.URL,
			"http_proxy":         "http://fixture:password@" + proxy.Listener.Addr().String(),
		}
		want := "through proxy"
		if direct {
			env["NO_PROXY"] = origin.Listener.Addr().String()
			want = "direct"
		}
		cfg := Config{Model: "anthropic/claude-opus-5-5", env: env}
		llm, err := newLLM(Config{env: env})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(llm.transport.CloseIdleConnections)
		res, err := llm.Complete(t.Context(), cfg, cfg.Model, "", wire.Request{Stream: true}, nil)
		if err != nil || len(res.Content) != 1 || res.Content[0].Text != want {
			t.Fatalf("model response = %+v, err = %v, want %q", res, err, want)
		}
	}
}

func TestHTTPSProxyAuthenticationFailureStopsTheModelRequest(t *testing.T) {
	var attempts atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		if r.Method != http.MethodConnect || r.Header.Get("Proxy-Authorization") == "" {
			t.Errorf("expected an authenticated CONNECT, got %s", r.Method)
		}
		if got := r.UserAgent(); got != "ada/"+Version {
			t.Errorf("CONNECT User-Agent = %q", got)
		}
		w.Header().Set("Proxy-Authenticate", `Basic realm="fixture"`)
		w.WriteHeader(http.StatusProxyAuthRequired)
	}))
	t.Cleanup(proxy.Close)
	env := environment{
		"ANTHROPIC_BASE_URL": "https://127.0.0.1:1",
		"ANTHROPIC_API_KEY":  "fixture-model-key",
		"HTTPS_PROXY":        "http://fixture:wrong-password@" + proxy.Listener.Addr().String(),
	}
	cfg := Config{Model: "anthropic/claude-opus-5-5", env: env}
	llm, err := newLLM(Config{env: env})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(llm.transport.CloseIdleConnections)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	_, err = llm.Complete(ctx, cfg, cfg.Model, "", wire.Request{Stream: true}, nil)
	if !errors.Is(err, errProxyAuthentication) || attempts.Load() != 1 {
		t.Fatalf("model request made %d proxy attempts and returned %v", attempts.Load(), err)
	}
}
