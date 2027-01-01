package ada

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"github.com/miantiao-me/ada/src/wire"
)

var errProxyAuthentication = errors.New("HTTP 407: proxy authentication required")

// NewHTTPTransport reads the current proxy and certificate environment for a standalone client.
func NewHTTPTransport() *http.Transport { return environment(nil).newHTTPTransport() }

func (env environment) newHTTPTransport() *http.Transport {
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.Proxy = env.proxyFunc()
	if base.ProxyConnectHeader == nil {
		base.ProxyConnectHeader = make(http.Header)
	}
	wire.SetUserAgent(base.ProxyConnectHeader, Version)
	env.configureCertificateRoots(base)
	onConnect := base.OnProxyConnectResponse
	base.OnProxyConnectResponse = func(ctx context.Context, proxy *url.URL, req *http.Request, res *http.Response) error {
		if res.StatusCode == http.StatusProxyAuthRequired {
			return errProxyAuthentication
		}
		if onConnect != nil {
			return onConnect(ctx, proxy, req, res)
		}
		return nil
	}
	return base
}

func (env environment) firstProxyEnv(names ...string) string {
	for _, name := range names {
		if value := strings.Trim(env.get(name), " \t\r\n"); value != "" {
			return value
		}
	}
	return ""
}

func proxyURL(value string) *url.URL {
	if value == "" {
		return nil
	}
	if !strings.Contains(value, "://") {
		value = "http://" + value
	}
	u, err := url.Parse(value)
	if err != nil || u.Hostname() == "" || u.Scheme != "http" && u.Scheme != "https" {
		return nil
	}
	if port := u.Port(); port != "" {
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			return nil
		}
	}
	return u
}

func (env environment) proxyFunc() func(*http.Request) (*url.URL, error) {
	plain := proxyURL(env.firstProxyEnv("http_proxy", "HTTP_PROXY", "all_proxy", "ALL_PROXY"))
	secure := proxyURL(env.firstProxyEnv("https_proxy", "HTTPS_PROXY", "all_proxy", "ALL_PROXY"))
	bypass := env.firstProxyEnv("no_proxy", "NO_PROXY")
	cgi := env.get("REQUEST_METHOD") != ""
	return func(req *http.Request) (*url.URL, error) {
		proxy, port := plain, "80"
		switch req.URL.Scheme {
		case "http":
			if cgi && plain != nil {
				return nil, errors.New("refusing to use HTTP_PROXY in CGI environment")
			}
		case "https":
			proxy, port = secure, "443"
		default:
			return nil, nil
		}
		if explicit, err := strconv.ParseUint(req.URL.Port(), 10, 16); err == nil {
			port = strconv.FormatUint(explicit, 10)
		}
		if proxy == nil || matchesNoProxy(bypass, req.URL.Hostname(), port) {
			return nil, nil
		}
		return proxy, nil
	}
}

func matchesNoProxy(list, host, port string) bool {
	host = proxyHostname(host)
	if host == "" {
		return false
	}
	ip, _ := netip.ParseAddr(host)
	if ip.Is6() {
		ip = ip.WithZone("")
	}
	for entry := range strings.SplitSeq(list, ",") {
		entry = strings.Trim(entry, " \t\r\n")
		if entry == "*" {
			return true
		}
		if name, bits, cidr := strings.Cut(entry, "/"); cidr {
			if prefix, err := netip.ParsePrefix(proxyHostname(name) + "/" + bits); err == nil && prefix.Contains(ip) {
				return true
			}
			continue
		}
		name, rulePort, ok := splitProxyHost(entry)
		if !ok || rulePort != "" && rulePort != port {
			continue
		}
		name = proxyHostname(name)
		if address, err := netip.ParseAddr(name); ip.IsValid() && err == nil {
			if address.Is6() {
				address = address.WithZone("")
			}
			if ip == address {
				return true
			}
			continue
		}
		if suffix, wildcard := strings.CutPrefix(name, "*."); wildcard {
			name = suffix
		} else {
			name = strings.TrimPrefix(name, ".")
		}
		if name != "" && (host == name || strings.HasSuffix(host, "."+name)) {
			return true
		}
	}
	return false
}

func proxyHostname(host string) string {
	host = strings.TrimRight(host, ".")
	if value, ok := strings.CutPrefix(host, "["); ok {
		if value, ok := strings.CutSuffix(value, "]"); ok {
			host = value
		}
	}
	return ASCIILower(host)
}

func splitProxyHost(entry string) (host, port string, ok bool) {
	bracketed := strings.HasPrefix(entry, "[")
	if bracketed && strings.HasSuffix(entry, "]") || !bracketed && strings.Count(entry, ":") != 1 {
		return entry, "", true
	}
	host, rawPort, err := net.SplitHostPort(entry)
	if err != nil {
		return "", "", false
	}
	n, err := strconv.ParseUint(rawPort, 10, 16)
	return host, strconv.FormatUint(n, 10), err == nil
}
