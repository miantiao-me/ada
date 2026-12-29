package plane

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const mcpTasks = "io.modelcontextprotocol/tasks"
const taskMeta = "app.agili.ada/task"

type taskParams struct {
	mcp.ParamsBase
	ID             string                `json:"taskId"`
	InputResponses *mcp.InputResponseMap `json:"inputResponses,omitempty"`
}

type taskStatus struct {
	mcp.ResultBase
	ResultType     string          `json:"resultType"`
	ID             string          `json:"taskId"`
	Status         string          `json:"status"`
	Message        string          `json:"statusMessage"`
	PollIntervalMS json.RawMessage `json:"pollIntervalMs"`
	InputRequests  json.RawMessage `json:"inputRequests"`
	Result         json.RawMessage `json:"result"`
	Error          *jsonrpc.Error  `json:"error"`
}

func callMCPTask(ctx context.Context, c *mcp.ClientSession, method string, params *taskParams) (*taskStatus, error) {
	result, err := mcp.CallCustomMethod[*taskParams, *taskStatus](ctx, c, method, params)
	if err == nil && result.ResultType != "" && result.ResultType != "complete" {
		return nil, fmt.Errorf("%s returned unrecognized resultType %q", method, result.ResultType)
	}
	return result, err
}

func registerMCPTasks(c *mcp.Client) error {
	for _, method := range []string{"tasks/get", "tasks/update", "tasks/cancel"} {
		if err := mcp.AddSendingCustomMethod[*taskParams, *taskStatus](c, method); err != nil {
			return err
		}
	}
	return nil
}

func completeMCPTask(ctx context.Context, c *mcp.ClientSession, method, server, cwd, state string, reply mcp.Result) error {
	var task taskStatus
	if err := json.Unmarshal([]byte(state), &task); err != nil {
		return err
	}
	if task.ID == "" {
		return errors.New("MCP task result missing taskId")
	}
	result, err := pollMCPTask(ctx, c, method, server, cwd, task)
	if err != nil {
		return err
	}
	if len(result) == 0 || bytes.Equal(result, []byte("null")) {
		result = json.RawMessage(`{}`)
	}
	// The transport supplies an empty result of the original method's type
	// with the task state in metadata. Decode the completed payload into it.
	reply.SetMeta(nil)
	if err := json.Unmarshal(adaptMCPResult(result), reply); err != nil {
		return fmt.Errorf("MCP task result: %w", err)
	}
	return nil
}

type mcpOperationError struct {
	message string
	cause   error
}

func (e mcpOperationError) Error() string { return e.message }
func (e mcpOperationError) Unwrap() error { return e.cause }

func pollMCPTask(ctx context.Context, c *mcp.ClientSession, method, server, cwd string, task taskStatus) (result json.RawMessage, err error) {
	timeout := 30 * time.Second
	if method == "tools/call" {
		timeout = 2 * time.Minute
	}
	ctx, stop := context.WithTimeout(ctx, timeout)
	defer stop()
	id := task.ID
	defer func() {
		if err != nil && errors.Is(err, ctx.Err()) {
			cancelMCPTask(ctx, c, id)
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				err = mcpOperationError{message: method + " task timed out", cause: context.DeadlineExceeded}
			}
		}
	}()
	for {
		switch task.Status {
		case "completed":
			return task.Result, nil
		case "failed":
			if task.Error != nil {
				message := fmt.Sprintf("%s task failed (%d): %s", method, task.Error.Code, task.Error.Message)
				return nil, mcpOperationError{message: message, cause: task.Error}
			}
			return nil, errors.New(cmp.Or(task.Message, "MCP task failed"))
		case "cancelled":
			return nil, errors.New(cmp.Or(task.Message, "MCP task cancelled"))
		case "input_required":
			responses, err := fulfillMCPInputs(ctx, task.InputRequests, server, cwd)
			if err != nil {
				if !errors.Is(err, ctx.Err()) {
					cancelMCPTask(ctx, c, id)
				}
				return nil, err
			}
			_, err = callMCPTask(ctx, c, "tasks/update", &taskParams{ID: id, InputResponses: &responses})
			if err != nil {
				return nil, err
			}
		}
		interval := 500.0
		if len(task.PollIntervalMS) > 0 {
			_ = json.Unmarshal(task.PollIntervalMS, &interval)
		}
		timer := time.NewTimer(time.Duration(min(5000, max(20, interval))) * time.Millisecond)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		}
		current, err := callMCPTask(ctx, c, "tasks/get", &taskParams{ID: id})
		if err != nil {
			return nil, err
		}
		task = *current
	}
}

type elicitationKey struct{}
type Elicit func(context.Context, string, mcp.ElicitParams) (*mcp.ElicitResult, error)

func WithElicitation(ctx context.Context, callback Elicit) context.Context {
	return context.WithValue(ctx, elicitationKey{}, callback)
}
func fulfillMCPInputs(ctx context.Context, raw json.RawMessage, server, cwd string) (mcp.InputResponseMap, error) {
	var requests map[string]struct {
		Params mcp.ElicitParams
		Method string `json:"method"`
	}
	if err := json.Unmarshal(raw, &requests); err != nil || requests == nil {
		return nil, errors.New("invalid inputRequests (expected object)")
	}
	responses := make(mcp.InputResponseMap, len(requests))
	for id, request := range requests {
		if ask, _ := ctx.Value(elicitationKey{}).(Elicit); ask != nil && request.Method == "elicitation/create" {
			answer, err := ask(ctx, server, request.Params)
			if err != nil {
				return nil, err
			}
			responses[id] = answer
			continue
		}
		if request.Method == "elicitation/create" {
			responses[id] = &mcp.ElicitResult{Action: "decline"}
			continue
		}
		if request.Method != "roots/list" {
			return nil, fmt.Errorf("MCP server %s requested unsupported client input %q", server, request.Method)
		}
		responses[id] = mcpRootsResult(cwd)
	}
	return responses, nil
}

func cancelMCPTask(ctx context.Context, c *mcp.ClientSession, id string) {
	// Give the peer a chance to stop without holding up the cancelled turn.
	cancelCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 250*time.Millisecond)
	defer cancel()
	_, _ = callMCPTask(cancelCtx, c, "tasks/cancel", &taskParams{ID: id})
}

// Keep continuation payloads when the SDK decodes a reply as a catalog page.
func preserveMCPContinuation(raw json.RawMessage) json.RawMessage {
	if !bytes.Contains(raw, []byte(`"resultType"`)) {
		return raw
	}
	var result struct {
		Type string                     `json:"resultType"`
		Meta map[string]json.RawMessage `json:"_meta"`
	}
	if json.Unmarshal(raw, &result) != nil {
		return raw
	}
	var key string
	switch result.Type {
	case "task":
		key = taskMeta
	case "input_required":
		key = mcpInputRequestMeta
	default:
		return raw
	}
	meta := result.Meta
	if meta == nil {
		meta = make(map[string]json.RawMessage)
	}
	meta[key], _ = json.Marshal(string(raw))
	payload := map[string]any{"_meta": meta}
	if result.Type == "input_required" {
		payload["resultType"] = result.Type
	}
	data, _ := json.Marshal(payload)
	return data
}

type mcpNotifications struct {
	tools *mcpToolChanges
	cache *mcpLocalCache
}

func adaptMCPResult(raw json.RawMessage) json.RawMessage {
	return preserveMCPCatalog(preserveMCPContent(raw))
}

func adaptMCPMessage(msg jsonrpc.Message, notifications mcpNotifications) {
	switch v := msg.(type) {
	case *jsonrpc.Response:
		if v.Error == nil {
			v.Result = adaptMCPResult(preserveMCPContinuation(v.Result))
		}
	case *jsonrpc.Request:
		notifications.tools.received(v)
		notifications.cache.received(v)
		// Older servers may omit params. Normalize the empty request so that
		// the SDK can return method-not-found for disabled sampling.
		if v.Method == "sampling/createMessage" && len(v.Params) == 0 {
			v.Params = json.RawMessage("{}")
		}
	}
}

func adaptMCPJSONResponse(resp *http.Response) (*http.Response, error) {
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		return resp, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, mcp.DefaultMaxLineLength+1))
	if err != nil {
		resp.Body.Close()
		return nil, err
	}
	if len(body) > mcp.DefaultMaxLineLength {
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(body), resp.Body), resp.Body}
		return resp, nil
	}
	resp.Body.Close()
	if message, err := jsonrpc.DecodeMessage(body); err == nil {
		adaptMCPMessage(message, mcpNotifications{})
		body, err = jsonrpc.EncodeMessage(message)
		if err != nil {
			return nil, err
		}
	}
	resp.ContentLength = int64(len(body))
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return resp, nil
}
