package ada

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/textproto"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

const pluginResponseHeaderLimit = 8 << 10

var (
	errPluginTLS              = errors.New("TlsInitializationFailed")
	errPluginHeadTruncated    = errors.New("HttpRequestTruncated")
	errPluginHeadOversize     = errors.New("HttpHeadersOversize")
	errPluginProxyNegotiation = errors.New("proxy CONNECT negotiation failed")
)

type pluginProxyConnectError int

func (e pluginProxyConnectError) Error() string {
	return fmt.Sprintf("proxy CONNECT failed: HTTP %d", int(e))
}

// Ada reads response headers in HTTP/1 wire order. Keep net/http's
// connection management and response parser, and retain that header once
// at the plaintext end of the connection.
type pluginHTTPTransport struct {
	base            *http.Transport
	transport       *http.Transport
	httpForwardOnly sync.Map
}

type pluginProxyKey struct{}

type pluginProxyRoute struct {
	proxy  *url.URL
	tunnel bool
}

func newPluginHTTPTransport(base *http.Transport) *pluginHTTPTransport {
	t := base.Clone()
	p := &pluginHTTPTransport{base: base, transport: t}
	t.Protocols = new(http.Protocols)
	t.Protocols.SetHTTP1(true)
	t.ForceAttemptHTTP2 = false
	t.DisableCompression = true // The plugin owns negotiation and wire decoding.
	t.MaxResponseHeaderBytes = pluginResponseHeaderLimit
	t.Proxy = func(req *http.Request) (*url.URL, error) {
		route, _ := req.Context().Value(pluginProxyKey{}).(pluginProxyRoute)
		if route.tunnel {
			return nil, nil
		}
		return route.proxy, nil
	}
	t.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := p.dialRoute(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return &pluginHeaderConn{Conn: conn}, nil
	}
	t.DialTLSContext = p.dialTLS
	return p
}

func (p *pluginHTTPTransport) roundTrip(req *http.Request) (*http.Response, orderedObject[string], error) {
	route := pluginProxyRoute{}
	if p.base.Proxy != nil {
		var err error
		route.proxy, err = p.base.Proxy(req)
		if err != nil {
			return nil, orderedObject[string]{}, err
		}
	}
	if route.proxy == nil || (req.URL.Scheme == route.proxy.Scheme &&
		strings.EqualFold(pluginHTTPAddress(req.URL), pluginHTTPAddress(route.proxy))) {
		return p.roundTripRoute(req, pluginProxyRoute{})
	}
	if req.URL.Scheme == "https" {
		route.tunnel = true
		return p.roundTripRoute(req, route)
	}
	proxyKey := route.proxy.String()
	_, forwardOnly := p.httpForwardOnly.Load(proxyKey)
	route.tunnel = !forwardOnly
	res, headers, err := p.roundTripRoute(req, route)
	if !route.tunnel || err == nil || req.Context().Err() != nil {
		return res, headers, err
	}
	status, rejected := errors.AsType[pluginProxyConnectError](err)
	if !rejected && !errors.Is(err, errPluginProxyNegotiation) && !errors.Is(err, errProxyAuthentication) {
		return res, headers, err
	}
	// A 5xx can be specific to this target. Other CONNECT rejections switch
	// this proxy to ordinary HTTP forwarding for later requests, when reused.
	if status < 500 || status >= 600 {
		p.httpForwardOnly.Store(proxyKey, struct{}{})
	}
	if req.Body != nil && req.Body != http.NoBody {
		if req.GetBody == nil {
			return res, headers, err
		}
		body, err := req.GetBody()
		if err != nil {
			return nil, orderedObject[string]{}, err
		}
		req = req.WithContext(req.Context())
		req.Body = body
	}
	route.tunnel = false
	return p.roundTripRoute(req, route)
}

func (p *pluginHTTPTransport) roundTripRoute(req *http.Request, route pluginProxyRoute) (*http.Response, orderedObject[string], error) {
	var capture *pluginHeaderCapture
	trace := &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			capture = &pluginHeaderCapture{}
			info.Conn.(*pluginHeaderConn).capture.Store(capture)
		},
		// Reset net/http's byte limit between informational and final heads.
		Got1xxResponse: func(int, textproto.MIMEHeader) error { return nil },
	}
	ctx := context.WithValue(req.Context(), pluginProxyKey{}, route)
	res, err := p.transport.RoundTrip(req.WithContext(httptrace.WithClientTrace(ctx, trace)))
	if err != nil {
		if capture != nil && ctx.Err() == nil {
			err = capture.responseError(err)
		}
		return nil, orderedObject[string]{}, err
	}
	return res, capture.headers(), nil
}

func pluginHTTPAddress(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = "80"
		if u.Scheme == "https" {
			port = "443"
		}
	}
	return net.JoinHostPort(u.Hostname(), port)
}

func (p *pluginHTTPTransport) dial(ctx context.Context, network, address string) (net.Conn, error) {
	if p.base.DialContext != nil {
		return p.base.DialContext(ctx, network, address)
	}
	return (&net.Dialer{}).DialContext(ctx, network, address)
}

func (p *pluginHTTPTransport) dialRoute(ctx context.Context, network, target string) (net.Conn, error) {
	route, _ := ctx.Value(pluginProxyKey{}).(pluginProxyRoute)
	if !route.tunnel {
		return p.dial(ctx, network, target)
	}
	address := pluginHTTPAddress(route.proxy)
	underlying, err := p.dial(ctx, network, address)
	if err != nil {
		return nil, err
	}
	conn, err := p.connectProxy(ctx, route.proxy, underlying, address, target)
	if err != nil {
		underlying.Close()
		return nil, err
	}
	return conn, nil
}

func (p *pluginHTTPTransport) dialTLS(ctx context.Context, network, target string) (net.Conn, error) {
	underlying, err := p.dialRoute(ctx, network, target)
	if err != nil {
		return nil, err
	}
	conn, err := p.handshake(ctx, underlying, target)
	if err != nil {
		underlying.Close()
		return nil, err
	}
	return &pluginHeaderConn{Conn: conn}, nil
}

func (p *pluginHTTPTransport) handshake(ctx context.Context, conn net.Conn, address string) (net.Conn, error) {
	cfg := p.base.TLSClientConfig.Clone()
	if cfg == nil {
		cfg = &tls.Config{}
	}
	if cfg.ServerName == "" {
		cfg.ServerName, _, _ = net.SplitHostPort(address)
	}
	cfg.NextProtos = []string{"http/1.1"}
	if p.base.TLSHandshakeTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, p.base.TLSHandshakeTimeout)
		defer cancel()
	}
	client := tls.Client(conn, cfg)
	if err := client.HandshakeContext(ctx); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errPluginTLS
	}
	return client, nil
}

func (p *pluginHTTPTransport) connectProxy(ctx context.Context, proxy *url.URL, conn net.Conn, address, target string) (net.Conn, error) {
	if proxy.Scheme == "https" {
		var err error
		conn, err = p.handshake(ctx, conn, address)
		if err != nil {
			return nil, err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	headers := p.base.ProxyConnectHeader
	if p.base.GetProxyConnectHeader != nil {
		var err error
		headers, err = p.base.GetProxyConnectHeader(ctx, proxy, target)
		if err != nil {
			return nil, err
		}
	}
	req := &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: target}, Host: target, Header: headers}
	if user := proxy.User; user != nil {
		req.Header = headers.Clone()
		if req.Header == nil {
			req.Header = make(http.Header)
		}
		password, _ := user.Password()
		req.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(user.Username()+":"+password)))
	}
	if err := req.Write(conn); err != nil {
		return nil, fmt.Errorf("%w: %w", errPluginProxyNegotiation, err)
	}
	res, err := http.ReadResponse(bufio.NewReader(conn), req)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errPluginProxyNegotiation, err)
	}
	if p.base.OnProxyConnectResponse != nil {
		if err := p.base.OnProxyConnectResponse(ctx, proxy, req, res); err != nil {
			return nil, err
		}
	}
	if res.StatusCode != http.StatusOK {
		return nil, pluginProxyConnectError(res.StatusCode)
	}
	return conn, nil
}

type pluginHeaderConn struct {
	net.Conn
	capture atomic.Pointer[pluginHeaderCapture]
}

func (c *pluginHeaderConn) Read(buf []byte) (int, error) {
	n, err := c.Conn.Read(buf)
	if capture := c.capture.Load(); capture != nil {
		if n != 0 && capture.read(buf[:n]) {
			c.capture.CompareAndSwap(capture, nil)
			if capture.oversize {
				return 0, errPluginHeadOversize
			}
		} else if len(capture.buf) != 0 && errors.Is(err, io.EOF) {
			capture.truncated.Store(true)
		}
	}
	return n, err
}

type pluginHeaderCapture struct {
	buf       []byte
	oversize  bool
	truncated atomic.Bool
}

func (c *pluginHeaderCapture) read(data []byte) bool {
	start := max(0, len(c.buf)-2)
	c.buf = append(c.buf, data...)
	for {
		marker := bytes.Index(c.buf[start:], []byte("\n\r\n"))
		lf := bytes.Index(c.buf[start:], []byte("\n\n"))
		switch {
		case lf >= 0 && (marker < 0 || lf < marker):
			marker = start + lf + 2
		case marker >= 0:
			marker += start + 3
		default:
			if len(c.buf) >= pluginResponseHeaderLimit {
				c.oversize = true
				return true
			}
			return false
		}
		if marker > pluginResponseHeaderLimit {
			c.oversize = true
			return true
		}
		line, _, _ := bytes.Cut(c.buf[:marker], []byte("\n"))
		status := bytes.Fields(line)
		if len(status) < 2 || len(status[1]) != 3 || status[1][0] != '1' || bytes.Equal(status[1], []byte("101")) {
			c.buf = c.buf[:marker]
			return true
		}
		// An informational response is followed by the final response.
		c.buf = c.buf[marker:]
		start = 0
	}
}

func (c *pluginHeaderCapture) responseError(err error) error {
	if c.truncated.Load() || errors.Is(err, io.ErrUnexpectedEOF) {
		return errPluginHeadTruncated
	}
	if _, ok := errors.AsType[textproto.ProtocolError](err); ok {
		return wire.ErrHTTPHeaders
	}
	for cause := err; cause != nil; cause = errors.Unwrap(cause) {
		message := cause.Error()
		switch {
		case strings.HasPrefix(message, "net/http: server response headers exceeded "):
			return errPluginHeadOversize
		case strings.HasPrefix(message, "malformed HTTP "), strings.HasPrefix(message, "bad Content-Length"),
			strings.HasPrefix(message, "http: message cannot contain multiple Content-Length headers"),
			strings.HasPrefix(message, "unsupported transfer encoding:"):
			return wire.ErrHTTPHeaders
		}
	}
	return err
}

func (c *pluginHeaderCapture) headers() orderedObject[string] {
	result := orderedObject[string]{values: make(map[string]string)}
	_, lines, _ := strings.Cut(string(c.buf), "\n")
	for line := range strings.SplitSeq(lines, "\n") {
		if line == "" || line == "\r" {
			break
		}
		name, value, ok := strings.Cut(line, ":")
		if !ok || name == "" || name[0] == ' ' || name[0] == '\t' {
			continue
		}
		name = ASCIILower(name)
		if _, seen := result.values[name]; !seen {
			result.values[name] = strings.Trim(value, " \t\r")
			result.order = append(result.order, name)
		}
	}
	return result
}
