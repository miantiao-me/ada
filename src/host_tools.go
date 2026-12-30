package ada

import (
	"context"
	"errors"
	"strings"

	"github.com/miantiao-me/ada/src/wire"
	jsonschema "github.com/santhosh-tekuri/jsonschema/v6"
)

type hostTool struct {
	wire.Tool
	validator *jsonschema.Schema
}

type hostTools struct {
	defs map[string]*hostTool
	call func(context.Context, string, wire.Block) ToolResult
}

func (h *hostTools) lookup(name string) *hostTool {
	if h == nil {
		return nil
	}
	return h.defs[name]
}

func (r *rpc) initHost(meta wire.Object) error {
	r.taskEvents = meta["taskEvents"] == true
	r.questions = meta["questions"] == true
	r.autoResume = meta["autoResume"] == true
	defs := map[string]*hostTool{}
	for _, raw := range wire.Arr(meta["tools"]) {
		d := wire.Obj(raw)
		name := wire.Str(d["name"])
		schema := wire.Obj(d["inputSchema"])
		if schema == nil || name == "" || len(name) > 64 || strings.Trim(name, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-") != "" || builtinTool(name) || strings.HasPrefix(name, "mcp__") || defs[name] != nil {
			return errors.New("invalid or reserved host tool: " + name)
		}
		v, err := (TaskOptions{Schema: []byte(wire.JSON(schema))}).validate()
		if err != nil {
			return err
		}
		defs[name] = &hostTool{Tool: wire.Tool{Name: name, Description: wire.Str(d["description"]), Schema: schema}, validator: v}
	}
	if len(defs) > 0 {
		r.host = &hostTools{defs, r.callHost}
	}
	return nil
}

func (r *rpc) callHost(ctx context.Context, sid string, b wire.Block) ToolResult {
	params := wire.Object{"sessionId": sid, "executionId": b.ExecutionID, "name": b.Name, "input": b.Input}
	result, err := r.requestHost(ctx, NewID("host"), "_ada/tool", params, true)
	if err != nil {
		return failure(context.Cause(ctx))
	}
	if result == nil {
		return failure(errors.New("host tool failed"))
	}
	return ToolResult{Content: wire.Str(result["content"]), IsError: result["isError"] == true}
}
