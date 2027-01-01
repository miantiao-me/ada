package plane

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/miantiao-me/ada/src/wire"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type MCP struct {
	idleTimeout time.Duration
	mu          sync.Mutex
	connections map[string]*MCPConnection
	closed      bool
	borrowed    sync.WaitGroup
	closing     sync.WaitGroup
	transport   http.RoundTripper
	version     string
}

// MCPConnection is pinned while an operation uses it. Retiring the
// connection removes it from the pool without interrupting that operation.
type MCPConnection struct {
	eliciting        map[*activeElicitation]struct{}
	idle             *time.Timer
	pool             *MCP
	key              string
	dial             chan struct{}
	session          atomic.Pointer[mcp.ClientSession]
	stdioClosed      *atomic.Bool
	discovery        atomic.Pointer[mcp.InitializeResult]
	discoveryExpires time.Time
	users            int
	retired          bool
	toolChanges      *mcpToolChanges
	cache            mcpLocalCache
	log              mcpLog
}

func NewMCPWithTransport(transport http.RoundTripper, version string) *MCP {
	return &MCP{idleTimeout: 10 * time.Minute, connections: map[string]*MCPConnection{}, transport: transport, version: version}
}
func (m *MCP) Close() {
	m.mu.Lock()
	m.closed = true
	for _, c := range m.connections {
		m.retireLocked(c)
	}
	m.mu.Unlock()
	m.borrowed.Wait()
	m.closing.Wait()
}

type headerTransport struct {
	headers       http.Header
	version       string
	notifications mcpNotifications
	base          http.RoundTripper
}

func (t headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	req := r.Clone(r.Context())
	applyRoutingHeaders(req)
	for k, values := range t.headers {
		if !strings.EqualFold(k, "Authorization") || req.Header.Get("Authorization") == "" {
			req.Header[http.CanonicalHeaderKey(k)] = slices.Clone(values)
		}
	}
	wire.SetUserAgent(req.Header, t.version)
	if req.Header.Get("Accept-Encoding") == "" {
		req.Header.Set("Accept-Encoding", wire.DefaultAcceptEncoding)
	}
	post := trackedLegacyPost(req)
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if post != nil && resp.StatusCode == http.StatusNotFound {
		post.expired.Store(true)
		// The SDK checks JSON-RPC errors before checking the legacy session
		// status. Let the 404 retire the old session even if it includes JSON.
		_ = resp.Body.Close()
		resp.Body = http.NoBody
		resp.ContentLength = 0
		return resp, nil
	}
	if req.Header.Get("Mcp-Method") == "server/discover" {
		if probe, ok := req.Context().Value(initialDiscoveryKey{}).(*initialMCPDiscovery); ok {
			probe.httpStatus = resp.StatusCode
		}
	}
	if err := wire.DecodeHTTPBody(resp, wire.DefaultAcceptEncoding); err != nil {
		resp.Body.Close()
		return nil, err
	}
	if resp.StatusCode == http.StatusOK {
		recordMCPResponseCredentials(r)
		if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
			return adaptMCPEventStream(req, resp, t.notifications), nil
		}
		method := req.Header.Get("Mcp-Method")
		contentMethod, _ := req.Context().Value(mcpContentRequestKey{}).(string)
		if method == "tools/list" || contentMethod != "" || req.Context().Value(catalogRequestKey{}) == true {
			return adaptMCPJSONResponse(resp)
		}
	}
	return resp, nil
}

type mcpLog struct {
	slog.Handler
	mu       sync.Mutex
	rejected []string
}

func (l *mcpLog) Enabled(_ context.Context, level slog.Level) bool { return level >= slog.LevelError }

func (l *mcpLog) Handle(_ context.Context, record slog.Record) error {
	if record.Message == "excluding tool from tools/list" {
		record.Attrs(func(a slog.Attr) bool {
			if a.Key == "tool" {
				l.mu.Lock()
				l.rejected = append(l.rejected, a.Value.String())
				l.mu.Unlock()
				return false
			}
			return true
		})
	}
	return nil
}

func (c *MCPConnection) RejectedTools() []string {
	log := &c.log
	log.mu.Lock()
	defer log.mu.Unlock()
	names := log.rejected
	log.rejected = nil
	return names
}

func (m *MCP) Borrow(key string) (*MCPConnection, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, errors.New("MCP connections are closed")
	}
	c := m.connections[key]
	if c == nil {
		c = &MCPConnection{pool: m, key: key, dial: make(chan struct{}, 1), log: mcpLog{Handler: slog.DiscardHandler}}
		m.connections[key] = c
	}
	if c.idle != nil {
		c.idle.Stop()
		c.idle = nil
	}
	c.users++
	m.borrowed.Add(1)
	return c, nil
}

func (conn *MCPConnection) Connect(ctx context.Context, c ServerConfig, name, cwd string, command func() (*exec.Cmd, error), headers http.Header, oauth auth.OAuthHandler, changed func()) (*mcp.ClientSession, error) {
	return conn.connect(ctx, mcpConnectConfig{
		server: c, name: name, cwd: cwd, command: command, headers: headers, oauth: oauth, changed: changed,
	}, nil)
}

type mcpConnectConfig struct {
	server    ServerConfig
	name, cwd string
	command   func() (*exec.Cmd, error)
	headers   http.Header
	oauth     auth.OAuthHandler
	changed   func()
}

func (conn *MCPConnection) connect(ctx context.Context, config mcpConnectConfig, expired *mcp.ClientSession) (*mcp.ClientSession, error) {
	select {
	case conn.dial <- struct{}{}:
		defer func() { <-conn.dial }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	session := conn.session.Load()
	reuse := session != nil && session != expired && (conn.stdioClosed == nil || !conn.stdioClosed.Load())
	if expired != nil || (session != nil && !reuse) {
		// The failed operation has already lost its transport. Start a new
		// session for this borrower, retaining the server's TTL caches.
		conn.pool.mu.Lock()
		if expired != nil && conn.retired {
			conn.pool.mu.Unlock()
			return nil, errors.New("MCP server configuration changed")
		}
		if !reuse {
			conn.pool.closeLocked(conn)
			conn.discoveryExpires = time.Time{}
		}
		conn.pool.mu.Unlock()
	}
	if reuse {
		if expired == nil {
			conn.refreshDiscovery(ctx, config.server.URL != "")
		}
		return session, nil
	}
	c, name, cwd, changed := config.server, config.name, config.cwd, config.changed
	toolChanges := &mcpToolChanges{}
	notifications := mcpNotifications{tools: toolChanges, cache: &conn.cache}
	conn.pool.mu.Lock()
	conn.toolChanges = toolChanges
	conn.pool.mu.Unlock()
	caps := &mcp.ClientCapabilities{
		Elicitation: &mcp.ElicitationCapabilities{Form: &mcp.FormElicitationCapabilities{}, URL: &mcp.URLElicitationCapabilities{}},
		//lint:ignore SA1019 The SDK requires RootsV2 to accept roots/list from connected servers.
		RootsV2:    &mcp.RootCapabilities{},
		Extensions: map[string]any{mcpTasks: map[string]any{}},
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "ada", Version: conn.pool.version}, &mcp.ClientOptions{
		Capabilities: caps,
		ElicitationHandler: func(ctx context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			conn.pool.mu.Lock()
			var current *activeElicitation
			if conn.users == 1 && len(conn.eliciting) == 1 {
				for op := range conn.eliciting {
					current = op
				}
			}
			conn.pool.mu.Unlock()
			// A legacy server request has no parent ID. Decline if ownership is ambiguous.
			if current == nil || current.ctx.Err() != nil {
				return &mcp.ElicitResult{Action: "decline"}, nil
			}
			scope, cancel := context.WithCancel(ctx)
			defer cancel()
			stop := context.AfterFunc(current.ctx, cancel)
			defer stop()
			return current.ask(scope, name, *req.Params)
		},
		Logger:         slog.New(&conn.log),
		MultiRoundTrip: &mcp.MultiRoundTripOptions{Disabled: true},
		ToolListChangedHandler: func(_ context.Context, _ *mcp.ToolListChangedRequest) {
			if changed != nil {
				changed()
			}
			toolChanges.handled()
		},
		// Non-nil handlers opt into subscriptions/listen. The transport applies
		// invalidations before dispatch so the next operation sees the change.
		PromptListChangedHandler:   func(context.Context, *mcp.PromptListChangedRequest) {},
		ResourceListChangedHandler: func(context.Context, *mcp.ResourceListChangedRequest) {},
	})
	client.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method == "sampling/createMessage" {
				return nil, &jsonrpc.Error{Code: jsonrpc.CodeMethodNotFound, Message: "sampling is unavailable"}
			}
			return next(ctx, method, req)
		}
	})
	if err := registerMCPTasks(client); err != nil {
		return nil, err
	}
	//lint:ignore SA1019 Direct roots/list requests must see the same workspace as task inputs.
	client.AddRoots(mcpRootsResult(cwd).Roots...)
	var transport mcp.Transport
	var stdio mcpStdio
	if c.URL != "" {
		client.AddSendingMiddleware(markMCPContentRequest, routeToolOnce, captureInitialDiscovery, mcpRoundTrips(name, cwd, false), conn.recoverLegacyHTTP(config), mcpCallStreamErrors, preserveEmptyPromptArguments)
		transport = &mcp.StreamableClientTransport{Endpoint: c.URL, OAuthHandler: config.oauth, HTTPClient: &http.Client{
			Transport:     headerTransport{headers: config.headers, version: conn.pool.version, notifications: notifications, base: conn.pool.transport},
			CheckRedirect: wire.NoRedirect,
		}}
	} else {
		client.AddSendingMiddleware(captureInitialDiscovery, mcpRoundTrips(name, cwd, true), preserveEmptyPromptArguments)
		var err error
		stdio, err = startMCPStdio(config.command, notifications)
		if err != nil {
			return nil, err
		}
		transport = &stdio
	}
	handshake := func(probe *initialMCPDiscovery, opts *mcp.ClientSessionOptions) (*mcp.ClientSession, error) {
		s, err := client.Connect(context.WithValue(ctx, initialDiscoveryKey{}, probe), transport, opts)
		if stdio.stopStartup != nil {
			if !stdio.stopStartup() && s != nil {
				_ = s.Close()
				return nil, ctx.Err()
			}
		}
		return s, err
	}
	probe := &initialMCPDiscovery{name: name, http: c.URL != ""}
	s, err := handshake(probe, nil)
	if err != nil && probe.restartLegacy && ctx.Err() == nil {
		stdio, err = startMCPStdio(config.command, notifications)
		if err == nil {
			s, err = handshake(&initialMCPDiscovery{name: name}, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
		}
	}
	if err != nil {
		toolChanges.disconnected(changed)
		return nil, err
	}
	conn.pool.closing.Go(func() {
		_ = s.Wait()
		toolChanges.disconnected(changed)
	})
	conn.stdioClosed = stdio.closed
	conn.session.Store(s)
	conn.discovery.Store(s.InitializeResult())
	if probe.result != nil && s.InitializeResult().ProtocolVersion == modernMCPVersion {
		conn.recordDiscovery(probe.result)
	}
	return s, nil
}

// WaitForToolChanges orders a local catalog read after notifications already
// received by this connection. The SDK dispatches those handlers separately
// from delivering the tool call response.
func (m *MCP) WaitForToolChanges(ctx context.Context, key string) error {
	m.mu.Lock()
	var changes *mcpToolChanges
	if conn := m.connections[key]; conn != nil {
		changes = conn.toolChanges
	}
	m.mu.Unlock()
	return changes.wait(ctx)
}

func (m *MCP) Drop(key string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c := m.connections[key]; c != nil {
		m.retireLocked(c)
	}
}

func (c *MCPConnection) Release() {
	m := c.pool
	m.mu.Lock()
	defer m.mu.Unlock()
	c.users--
	if c.retired && c.users == 0 {
		m.closeLocked(c)
	} else if c.users == 0 && c.stdioClosed != nil && c.session.Load() != nil && m.idleTimeout > 0 {
		var timer *time.Timer
		timer = time.AfterFunc(m.idleTimeout, func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			if c.idle == timer && !c.retired && c.users == 0 {
				c.idle = nil
				m.closeLocked(c)
			}
		})
		c.idle = timer
	}
	m.borrowed.Done()
}

func (m *MCP) retireLocked(c *MCPConnection) {
	delete(m.connections, c.key)
	if c.idle != nil {
		c.idle.Stop()
		c.idle = nil
	}
	c.retired = true
	if c.users == 0 {
		m.closeLocked(c)
	}
}

func (m *MCP) closeLocked(c *MCPConnection) {
	if session := c.session.Swap(nil); session != nil {
		m.closing.Go(func() { session.Close() })
	}
}

func RootURI(cwd string) string {
	path := filepath.ToSlash(cwd)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return (&url.URL{Scheme: "file", Path: path}).String()
}

type activeElicitation struct {
	ctx context.Context
	ask Elicit
}

func (conn *MCPConnection) EnableElicitation(ctx context.Context, ask Elicit) func() {
	scope, cancel := context.WithCancel(ctx)
	op := &activeElicitation{scope, ask}
	conn.pool.mu.Lock()
	if conn.eliciting == nil {
		conn.eliciting = map[*activeElicitation]struct{}{}
	}
	conn.eliciting[op] = struct{}{}
	conn.pool.mu.Unlock()
	return func() { cancel(); conn.pool.mu.Lock(); delete(conn.eliciting, op); conn.pool.mu.Unlock() }
}
