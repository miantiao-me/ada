package ada

import (
	"context"
	"errors"
	"strings"

	"github.com/miantiao-me/ada/src/wire"
	jsonschema "github.com/santhosh-tekuri/jsonschema/v6"
)

type hostTools struct {
	defs       map[string]wire.Tool
	validators map[string]*jsonschema.Schema
	call       func(context.Context, string, wire.Block) ToolResult
}

func (r *rpc) initHost(meta wire.Object) error {
	r.taskEvents = meta["taskEvents"] == true
	r.questions = meta["questions"] == true
	r.autoResume = meta["autoResume"] == true
	defs := map[string]wire.Tool{}
	validators := map[string]*jsonschema.Schema{}
	for _, raw := range wire.Arr(meta["tools"]) {
		d := wire.Obj(raw)
		name := wire.Str(d["name"])
		schema := wire.Obj(d["inputSchema"])
		if schema == nil || name == "" || len(name) > 64 || strings.Trim(name, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-") != "" || builtinTool(name) || strings.HasPrefix(name, "mcp__") || defs[name].Name != "" {
			return errors.New("invalid or reserved host tool: " + name)
		}
		v, err := (TaskOptions{Schema: []byte(wire.JSON(schema))}).validate()
		if err != nil {
			return err
		}
		validators[name] = v
		defs[name] = wire.Tool{Name: name, Description: wire.Str(d["description"]), Schema: schema}
	}
	if len(defs) > 0 {
		r.host = &hostTools{defs, validators, r.callHost}
		r.toolReplies = map[string]chan wire.Object{}
	}
	return nil
}

func (r *rpc) callHost(ctx context.Context, sid string, b wire.Block) ToolResult {
	id := NewID("host")
	reply := make(chan wire.Object, 1)
	r.mu.Lock()
	r.toolReplies[id] = reply
	r.mu.Unlock()
	defer func() { r.mu.Lock(); delete(r.toolReplies, id); r.mu.Unlock() }()
	if ctx.Err() != nil {
		return failure(context.Cause(ctx))
	}
	r.send(wire.Object{"method": "_ada/tool", "id": id, "params": wire.Object{"sessionId": sid, "executionId": b.ExecutionID, "name": b.Name, "input": b.Input}})
	select {
	case <-ctx.Done():
		r.send(wire.Object{"method": "$/cancel_request", "params": wire.Object{"requestId": id}})
		return failure(context.Cause(ctx))
	case result := <-reply:
		if result == nil {
			return failure(errors.New("host tool failed"))
		}
		return ToolResult{Content: wire.Str(result["content"]), IsError: result["isError"] == true}
	}
}
