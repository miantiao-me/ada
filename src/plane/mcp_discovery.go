package plane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/miantiao-me/ada/src/wire"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const modernMCPVersion = "2026-07-28"

type initialDiscoveryKey struct{}

type initialMCPDiscovery struct {
	name          string
	http          bool
	httpStatus    int
	result        *mcp.DiscoverResult
	failure       error
	restartLegacy bool
}

// Retain the discovery TTL and distinguish an explicitly incompatible server
// from a legacy server while the SDK performs the handshake.
func captureInitialDiscovery(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		probe, _ := ctx.Value(initialDiscoveryKey{}).(*initialMCPDiscovery)
		if probe != nil && method == "initialize" {
			if probe.failure != nil {
				return nil, probe.failure
			}
			// The legacy handshake advertises fixed roots. Tasks are negotiated
			// through discovery metadata in the modern protocol.
			body := &struct {
				*mcp.InitializeParams
				Capabilities map[string]any `json:"capabilities"`
			}{
				InitializeParams: req.GetParams().(*mcp.InitializeParams),
				Capabilities:     map[string]any{"roots": map[string]bool{"listChanged": false}, "elicitation": map[string]any{"form": struct{}{}, "url": struct{}{}}},
			}
			req = &mcp.ClientRequest[mcp.Params]{Session: req.GetSession().(*mcp.ClientSession), Params: body, ID: req.GetID()}
			result, err := next(ctx, method, req)
			if err != nil && ctx.Err() == nil && !strings.HasPrefix(err.Error(), "MCP server ") {
				if remote, ok := errors.AsType[*jsonrpc.Error](err); ok {
					err = mcpRPCError{method: method, remote: remote}
				}
				err = fmt.Errorf("MCP server %s failed to initialize: %w", probe.name, err)
			}
			return result, err
		}
		result, err := next(ctx, method, req)
		if probe != nil && method == "server/discover" {
			probe.result, _ = result.(*mcp.DiscoverResult)
			probe.failure = probe.discoveryFailure(err)
		}
		return result, err
	}
}

func (p *initialMCPDiscovery) discoveryFailure(err error) error {
	if p.result != nil {
		versions := p.result.SupportedVersions
		if len(versions) == 0 || slices.Contains(versions, modernMCPVersion) || allowsLegacyMCP(versions) {
			return nil
		}
		return fmt.Errorf("MCP server %s does not support a compatible protocol version", p.name)
	}
	if p.http {
		if outbound, ok := errors.AsType[*url.Error](err); ok {
			return mcpOperationError{message: fmt.Sprintf("MCP server %s failed to connect: %s", p.name, wire.NetworkErrorMessage(outbound.Err)), cause: err}
		}
		if p.httpStatus == http.StatusUnauthorized || p.httpStatus == http.StatusForbidden {
			return err
		}
	} else if isMCPStdioClosed(err) {
		p.restartLegacy = true
		return err
	}
	remote, ok := errors.AsType[*jsonrpc.Error](err)
	if !ok {
		return nil
	}
	rejection := mcpRPCError{method: "server/discover", remote: remote}
	if remote.Code == mcp.CodeUnsupportedProtocolVersion {
		var data mcp.UnsupportedProtocolVersionData
		_ = json.Unmarshal(remote.Data, &data)
		if slices.Contains(data.Supported, modernMCPVersion) {
			// The SDK can still retry discovery once. Reject initialize only if
			// that negotiation ends with another compatible-version rejection.
			return fmt.Errorf("MCP server %s failed protocol version negotiation", p.name)
		}
		if allowsLegacyMCP(data.Supported) {
			return nil
		}
		return fmt.Errorf("MCP server %s does not support a compatible protocol version (%w)", p.name, rejection)
	}
	if p.http && (remote.Code == mcp.CodeHeaderMismatch || remote.Code == mcp.CodeMissingRequiredClientCapabilities) {
		return fmt.Errorf("MCP server %s failed discovery: %w", p.name, rejection)
	}
	return nil
}

func allowsLegacyMCP(versions []string) bool {
	for _, version := range versions {
		switch version {
		case "2025-11-25", "2025-06-18", "2025-03-26":
			return true
		}
	}
	return false
}

func (conn *MCPConnection) InitializeResult() *mcp.InitializeResult {
	return conn.discovery.Load()
}

func (conn *MCPConnection) recordDiscovery(result *mcp.DiscoverResult) {
	current := *conn.InitializeResult()
	current.Capabilities = result.Capabilities
	current.Instructions = result.Instructions
	if info := result.Meta[mcp.MetaKeyServerInfo]; info != nil {
		if raw, err := json.Marshal(info); err == nil {
			var serverInfo mcp.Implementation
			if json.Unmarshal(raw, &serverInfo) == nil {
				current.ServerInfo = &serverInfo
			}
		}
	}
	conn.discovery.Store(&current)
	conn.discoveryExpires = time.Time{}
	if ttl, _ := mcpTTL(result.Meta); ttl > 0 {
		conn.discoveryExpires = mcpExpires(ttl)
	}
}

// Connect holds dial while refreshing so every borrower sees one snapshot.
// Retain the last successful discovery when a refresh fails.
func (conn *MCPConnection) refreshDiscovery(ctx context.Context, http bool) {
	if conn.discoveryExpires.IsZero() || time.Now().Before(conn.discoveryExpires) {
		return
	}
	timeout := 5 * time.Second
	if http {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if result, err := conn.session.Load().Discover(ctx, nil); err == nil {
		conn.recordDiscovery(result)
	}
}

func (m *MCP) KnownCapabilities(key string) (*mcp.ServerCapabilities, bool) {
	m.mu.Lock()
	conn := m.connections[key]
	m.mu.Unlock()
	if conn != nil {
		if result := conn.InitializeResult(); result != nil {
			return result.Capabilities, true
		}
	}
	return nil, false
}

type mcpRPCError struct {
	method string
	remote *jsonrpc.Error
}

func (e mcpRPCError) Error() string {
	return fmt.Sprintf("%s error %d: %s", e.method, e.remote.Code, e.remote.Message)
}

func (e mcpRPCError) Unwrap() error { return e.remote }

func mcpVersionRejection(method string, req mcp.Request, err error) (error, bool) {
	remote, ok := errors.AsType[*jsonrpc.Error](err)
	if !ok || remote.Code != mcp.CodeUnsupportedProtocolVersion {
		return err, false
	}
	session := req.GetSession().(*mcp.ClientSession)
	if session.InitializeResult() == nil {
		return err, false // Connect owns version negotiation during the handshake.
	}
	rejected := mcpRPCError{method: method, remote: remote}
	if session.InitializeResult().ProtocolVersion != modernMCPVersion {
		return rejected, false
	}
	var data mcp.UnsupportedProtocolVersionData
	if json.Unmarshal(remote.Data, &data) != nil {
		return rejected, false
	}
	return rejected, slices.Contains(data.Supported, modernMCPVersion)
}
