package plane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const mcpInputRequestMeta = "app.agili.ada/input-request"
const mcpInputUsedMeta = "app.agili.ada/input-used"

func mcpRoundTrips(server, cwd string, stdio bool) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			versionRetried := false
			base := req.GetParams()
			for round := 0; ; {
				result, err := next(ctx, method, req)
				if err != nil {
					if stdio && ctx.Err() == nil && isMCPStdioClosed(err) {
						message := fmt.Sprintf("no response to %s (server exited or timed out)", method)
						return result, mcpOperationError{message: message, cause: err}
					}
					rejected, retry := mcpVersionRejection(method, req, err)
					if retry && !versionRetried && ctx.Err() == nil {
						versionRetried = true
						continue
					}
					switch method {
					case "tools/list", "tools/call", "resources/list", "resources/read", "prompts/list", "prompts/get":
						// The SDK joins transport failures with a JSON-RPC sentinel.
						// Only reformat a reply error, preserving the transport diagnostic.
						if remote, ok := errors.Unwrap(rejected).(*jsonrpc.Error); ok {
							return result, mcpRPCError{method: method, remote: remote}
						}
					}
					return result, rejected
				}
				var task bool
				if result != nil {
					if state, ok := result.GetMeta()[taskMeta].(string); ok {
						switch method {
						case "tools/list", "tools/call", "resources/list", "resources/read", "prompts/list", "prompts/get":
						default:
							return nil, fmt.Errorf("%s returned unrecognized resultType %q", method, "task")
						}
						if err := completeMCPTask(ctx, req.GetSession().(*mcp.ClientSession), method, server, cwd, state, result); err != nil {
							return nil, err
						}
						task = true
					}
				}
				var pending string
				if result != nil {
					pending, _ = result.GetMeta()[mcpInputRequestMeta].(string)
				}
				if task || pending == "" {
					if result != nil && round > 0 {
						meta := result.GetMeta()
						if meta == nil {
							meta = mcp.Meta{}
						}
						meta[mcpInputUsedMeta] = true
						result.SetMeta(meta)
					}
					return result, nil
				}
				if round >= 8 {
					return nil, fmt.Errorf("%s exceeded maximum multi round-trip retries (8)", method)
				}
				input, err := resolveMCPRoundTrip(ctx, pending, method, server, cwd)
				if err != nil {
					return nil, err
				}
				params := mcpRetryParams(base, input)
				if params == nil {
					return nil, fmt.Errorf("%s returned unrecognized resultType %q", method, "input_required")
				}
				req = &mcp.ClientRequest[mcp.Params]{Session: req.GetSession().(*mcp.ClientSession), Params: params}
				round++
			}
		}
	}
}

//lint:ignore SA1019 ListRootsResult is the SDK's typed input response for roots/list.
func mcpRootsResult(cwd string) *mcp.ListRootsResult {
	//lint:ignore SA1019 Existing servers request this response in both tasks and multi-round trips.
	return &mcp.ListRootsResult{Roots: []*mcp.Root{{URI: RootURI(cwd), Name: filepath.Base(cwd)}}}
}

type mcpRoundTripInput struct {
	Responses *mcp.InputResponseMap `json:"inputResponses,omitempty"`
	State     *string               `json:"requestState,omitempty"`
}

func resolveMCPRoundTrip(ctx context.Context, raw, method, server, cwd string) (mcpRoundTripInput, error) {
	var input mcpRoundTripInput
	var pending struct {
		Requests json.RawMessage `json:"inputRequests"`
		State    json.RawMessage `json:"requestState"`
	}
	if err := json.Unmarshal([]byte(raw), &pending); err != nil {
		return input, err
	}
	if pending.Requests == nil && pending.State == nil {
		return input, fmt.Errorf("%s returned invalid input_required result (missing inputRequests and requestState)", method)
	}
	if pending.Requests != nil {
		responses, err := fulfillMCPInputs(ctx, pending.Requests, server, cwd)
		if err != nil {
			return input, err
		}
		input.Responses = &responses
	}
	if pending.State != nil {
		if err := json.Unmarshal(pending.State, &input.State); err != nil || input.State == nil {
			return input, errors.New("invalid requestState (expected string)")
		}
	}
	return input, nil
}

func mcpRetryParams(params mcp.Params, input mcpRoundTripInput) mcp.Params {
	var responses mcp.InputResponseMap
	var state, cursor string
	if input.Responses != nil {
		responses = *input.Responses
	}
	if input.State != nil {
		state = *input.State
	}
	switch params := params.(type) {
	case *mcp.CallToolParams:
		retry := *params
		retry.InputResponses, retry.RequestState = responses, state
		return &retry
	case *mcp.GetPromptParams:
		retry := *params
		retry.InputResponses, retry.RequestState = responses, state
		return &retry
	case *mcp.ReadResourceParams:
		retry := *params
		retry.InputResponses, retry.RequestState = responses, state
		return &retry
	case *mcp.ListToolsParams:
		cursor = params.Cursor
	case *mcp.ListResourcesParams:
		cursor = params.Cursor
	case *mcp.ListPromptsParams:
		cursor = params.Cursor
	default:
		return nil
	}
	return &struct {
		mcp.ParamsBase
		Cursor string `json:"cursor,omitempty"`
		mcpRoundTripInput
	}{ParamsBase: mcp.ParamsBase{Meta: params.GetMeta()}, Cursor: cursor, mcpRoundTripInput: input}
}
