package plane

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type legacyPostKey struct{}

type legacyPost struct {
	sent    atomic.Bool
	expired atomic.Bool
}

func (conn *MCPConnection) recoverLegacyHTTP(config mcpConnectConfig) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			session := req.GetSession().(*mcp.ClientSession)
			if session.InitializeResult() == nil || strings.HasPrefix(method, "notifications/") {
				return next(ctx, method, req)
			}
			if active := conn.session.Load(); active != nil && active != session {
				session = active
				req = &mcp.ClientRequest[mcp.Params]{Session: session, Params: req.GetParams(), ID: req.GetID()}
			}
			if session.ID() == "" || session.InitializeResult().ProtocolVersion >= modernMCPVersion {
				return next(ctx, method, req)
			}
			post := new(legacyPost)
			result, err := next(context.WithValue(ctx, legacyPostKey{}, post), method, req)
			if ctx.Err() != nil || !retryLegacyPost(post, err) {
				return result, err
			}
			replacement, err := conn.connect(ctx, config, session)
			if err != nil {
				return nil, err
			}
			retry := new(legacyPost)
			request := &mcp.ClientRequest[mcp.Params]{Session: replacement, Params: req.GetParams(), ID: req.GetID()}
			result, err = next(context.WithValue(ctx, legacyPostKey{}, retry), method, request)
			if ctx.Err() == nil && retryLegacyPost(retry, err) {
				return nil, errors.New("MCP session expired")
			}
			return result, err
		}
	}
}

// An accepted POST may have side effects even if the associated SSE stream
// fails later. Only retry a rejected POST or one the SDK never got to send.
func retryLegacyPost(post *legacyPost, err error) bool {
	return err != nil && (post.expired.Load() || (!post.sent.Load() && errors.Is(err, mcp.ErrSessionMissing)))
}

func trackedLegacyPost(req *http.Request) *legacyPost {
	if req.Method != http.MethodPost || req.Header.Get("Mcp-Session-Id") == "" {
		return nil
	}
	post, _ := req.Context().Value(legacyPostKey{}).(*legacyPost)
	if post != nil {
		post.sent.Store(true)
	}
	return post
}
