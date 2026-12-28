package ada

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/miantiao-me/ada/src/wire"
)

type callState uint8

const (
	callWaiting callState = iota
	callRunning
	callDone
)

type fileAccess uint8

const (
	accessNone fileAccess = iota
	accessRead
	accessWrite
	accessWorkspace
)

type toolAccess struct {
	files fileAccess
	path  string
	key   string
	info  os.FileInfo
}

func (a toolAccess) conflicts(b toolAccess) bool {
	return a.key != "" && a.key == b.key ||
		a.files == accessWrite && b.touches(a) ||
		b.files == accessWrite && a.touches(b)
}

func (a toolAccess) touches(other toolAccess) bool {
	if a.files == accessNone {
		return false
	}
	return a.files == accessWorkspace || a.path == "" || other.path == "" ||
		a.path == other.path || runtime.GOOS == "windows" && strings.EqualFold(a.path, other.path) ||
		a.info != nil && other.info != nil && os.SameFile(a.info, other.info)
}

func (k *Kernel) accessOf(s Scope, b wire.Block) toolAccess {
	access := toolAccess{}
	switch b.Name {
	case "read", "write", "edit":
		access.files = accessWrite
		if b.Name == "read" {
			access.files = accessRead
		}
		file, _ := s.Config.env.resolveFileToolPath(s.Session.CWD, wire.Str(b.Input["path"]), b.Name)
		access.path = file.resolved
		if access.path != "" {
			access.info, _ = os.Stat(access.path)
		}
	case "grep", "glob", "bash", "codemode":
		access.files = accessWorkspace
	case "agent":
		access.files = accessWorkspace
		if target := wire.Str(b.Input["to"]); target != "" {
			access.key = "agent:" + target
		}
	case "bash_output", "bash_kill":
		if id := wire.Str(b.Input["id"]); id != "" {
			access.key = "shell:" + id
		}
	case "read_mcp_resource", "list_mcp_resources":
		if server := wire.Str(b.Input["server"]); server != "" && k.plugin(s, b.Name) == nil {
			access.key = "mcp:" + server
		}
	default:
		if server, _, ok := splitMCPName(b.Name); ok && k.plugin(s, b.Name) == nil {
			access.key = "mcp:" + server
		}
	}
	return access
}

type callSlot struct {
	call       wire.Block
	access     toolAccess
	state      callState
	dispatched bool
	published  chan struct{}
	output     finishedTool
}

type toolPreflight struct {
	release func()
	claims  *toolAccessClaims
	index   int
}

// Hooks can run concurrently for independent calls. Recheck access when a hook
// changes the target so two tools cannot prepare conflicting file operations.
type toolAccessClaims struct {
	mu      sync.Mutex
	active  []toolAccess
	changed chan struct{}
}

func (c *toolAccessClaims) acquire(ctx context.Context, index int, access toolAccess, waiting func()) bool {
	c.mu.Lock()
	for slices.ContainsFunc(c.active, access.conflicts) {
		changed := c.changed
		c.mu.Unlock()
		waiting()
		select {
		case <-changed:
			if ctx.Err() != nil {
				return false
			}
		case <-ctx.Done():
			return false
		}
		c.mu.Lock()
	}
	c.active[index] = access
	c.mu.Unlock()
	return true
}

func (c *toolAccessClaims) release(index int) {
	c.mu.Lock()
	c.active[index] = toolAccess{}
	close(c.changed)
	c.changed = make(chan struct{})
	c.mu.Unlock()
}

type toolEvents struct {
	mu      sync.Mutex
	waiting []func()
	wake    chan struct{}
}

func (e *toolEvents) enqueue(run func()) {
	e.mu.Lock()
	e.waiting = append(e.waiting, run)
	e.mu.Unlock()
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

func (e *toolEvents) run(idle <-chan struct{}) {
	for e.step(idle) {
	}
}

func (e *toolEvents) step(idle <-chan struct{}) bool {
	for {
		e.mu.Lock()
		batch := e.waiting
		e.waiting = nil
		e.mu.Unlock()
		if len(batch) != 0 {
			for _, run := range batch {
				run()
			}
			return true
		}
		select {
		case <-e.wake:
		case <-idle:
			return false
		}
	}
}

func callReady(slots []callSlot, index int) bool {
	for _, prior := range slots[:index] {
		if prior.state != callDone && prior.access.conflicts(slots[index].access) {
			return false
		}
	}
	return true
}

func (k *Kernel) executeCalls(ctx context.Context, s Scope, calls []wire.Block, invalid map[string]string, failures map[string]int, yield func()) (int, backgroundStart, error) {
	slots := make([]callSlot, len(calls))
	pending := len(calls)
	var claims *toolAccessClaims
	if s.hasHook("before_tool") {
		claims = &toolAccessClaims{active: make([]toolAccess, len(calls)), changed: make(chan struct{})}
	}
	for i, b := range calls {
		slot := &slots[i]
		slot.call = b
		if raw, malformed := invalid[b.ID]; malformed {
			slot.state = callDone
			slot.output = k.prepareToolResult(s, b, invalidToolInput(len(raw)))
			pending--
			continue
		}
		b = k.coerceToolCall(s, b)
		slot.call = b
		slot.access = k.accessOf(s, b)
	}
	queue := &toolEvents{wake: make(chan struct{}, 1)}
	cancelled := toolRejected("not executed: the turn was cancelled")
	var startBackground backgroundStart
	var launchReadyCalls func()
	launchReadyCalls = func() {
		for i := range slots {
			b := slots[i].call
			if slots[i].state != callWaiting {
				continue
			}
			if ctx.Err() != nil {
				slots[i].state = callDone
				slots[i].output = k.prepareToolResult(s, b, cancelled)
				pending--
			} else if callReady(slots, i) {
				slots[i].state = callRunning
				slots[i].dispatched = true
				ready := make(chan struct{})
				preflight := &toolPreflight{
					release: sync.OnceFunc(func() { close(ready) }),
					claims:  claims, index: i,
				}
				callScope := s
				callScope.toolPreflight = preflight
				// An after-tool hook can start another agent before the result is published.
				if b.Name == "agent" && !s.hasHook("after_tool") {
					slots[i].published = make(chan struct{})
					callScope.toolResultPublished = slots[i].published
				}
				s.turnWork.work(1)
				go func() {
					defer callScope.releaseToolPreflight()
					result := cancelled
					if ctx.Err() == nil {
						result = k.executeTool(ctx, callScope, &b, b.ToolInput())
					}
					finish := func() {
						defer k.wakeDaemonPluginTimers()
						defer s.turnWork.work(-1)
						publishing := k.canAdvancePrompt(ctx, s)
						slot := &slots[i]
						slot.state = callDone
						slot.call = b
						slot.output = k.prepareToolResult(s, b, result)
						if publishing {
							slot.output.emit(s, b)
						}
						if slot.published != nil {
							close(slot.published)
						}
						pending--
						start := result.startBackground
						if start != nil && pending == 0 {
							// A final tool result resumes its parent in this completion.
							startBackground = start
							start = nil
						}
						launchReadyCalls()
						if start != nil {
							yielded := make(chan struct{})
							start(func() { close(yielded) })
							<-yielded
						}
					}
					queue.enqueue(finish)
				}()
				// Preserve model order for immediate calls without holding back calls behind a pending approval or hook.
				<-ready
			}
		}
	}
	if yield != nil {
		yield()
	}
	launchReadyCalls()
	s.turnWork.work(-1)
	for pending > 0 {
		queue.step(nil)
	}
	s.turnWork.work(1)
	stuck := 0
	for i, b := range calls {
		output := slots[i].output
		if slots[i].dispatched {
			key := b.Name + "\x00" + wire.JSON(wire.NormalizeJSONNumbers(b.ToolInput(), true))
			if output.result.IsError {
				failures[key]++
				n := failures[key]
				stuck = max(stuck, n)
				if n >= 2 {
					output.payload["content"] = wire.Str(output.payload["content"]) + fmt.Sprintf("\n\n[ada] This exact call (same tool, same input) has now failed %d times this turn. Do not run it again unchanged: read the error, check your assumptions, and change approach.", n)
				}
			} else {
				delete(failures, key)
			}
		}
		if err := output.record(ctx, k, s, b); err != nil {
			return 0, startBackground, err
		}
	}
	if err := k.flushInstructions(ctx, s); err != nil {
		return 0, startBackground, err
	}
	return stuck, startBackground, ctx.Err()
}

func invalidToolInput(size int) ToolResult {
	return toolRejected(fmt.Sprintf("INVALID_JSON: the tool input could not be parsed (%d bytes received). Re-issue the call with valid JSON.", size))
}

func (k *Kernel) coerceToolCall(s Scope, call wire.Block) wire.Block {
	if len(call.Input) != 0 {
		call.Input = wire.CoerceToolInput(call.Input, k.toolInputSchema(s, call.Name))
	}
	return call
}

func (k *Kernel) toolInputSchema(s Scope, name string) wire.Object {
	if s.host != nil && s.host.defs[name].Name != "" {
		return s.host.defs[name].Schema
	}
	if isMCPResourceTool(name) {
		if p := k.plugin(s, name); p != nil {
			tool, _ := p.Tool(name)
			return tool.Tool.Schema
		}
	}
	for _, list := range [][]wire.Tool{builtinTools, deferredTools} {
		for _, t := range list {
			if t.Name == name {
				return t.Schema
			}
		}
	}
	if plugin := k.plugin(s, name); plugin != nil {
		tool, _ := plugin.Tool(name)
		return tool.Tool.Schema
	}
	if prefix, tool, ok := splitMCPName(name); ok {
		if server, found := k.mcpSource(s, prefix); found {
			return k.Store.mcpToolSchema(k.ctx, server.catalogKey(s.Config.env, s.Session.CWD), tool)
		}
	}
	return nil
}

func (k *Kernel) executeTool(ctx context.Context, s Scope, b *wire.Block, input any) ToolResult {
	s.toolStarted = nil
	admitted := false
	s.toolAdmitted = func() { admitted = true }
	result, blocked := k.beforeTool(ctx, s, b, input)
	s.toolCall = *b
	if !s.replay {
		if !strings.HasPrefix(b.Name, "mcp__") && k.toolInputSchema(s, b.Name) == nil {
			return unknownTool(b.Name)
		}
		if !s.toolAllowed(b.Name) {
			if b.Name == "bash" && s.Depth == 0 && s.permissionMode() == "read-only" {
				return toolRejected("permission denied: the session is read-only")
			}
			return unavailableTool(b.Name, s.Session.Agent)
		}
		if b.Input == nil {
			return toolRejected("tool input must be a JSON object")
		}
		if p := s.toolPreflight; !blocked && p != nil && p.claims != nil {
			if !p.claims.acquire(ctx, p.index, k.accessOf(s, *b), s.releaseToolPreflight) {
				return toolRejected("not executed: the turn was cancelled")
			}
			defer p.claims.release(p.index)
		}
	}
	// The gate announces the resolved call after approval, before work starts.
	s.toolStarted = sync.OnceFunc(func() {
		s.Update(Update{Kind: "tool_call", ToolID: b.ID, ToolName: b.Name, Text: ToolPreview(*b), Raw: wire.JSON(b.Input)})
		if b.Name != "agent" {
			s.releaseToolPreflight()
		}
	})
	defer s.toolReady()
	if s.replay {
		result = k.replayTool(ctx, s, *b, result, blocked)
	} else if !blocked {
		if !s.reserveTool() {
			return toolRejected("task tool budget exhausted")
		}
		result = k.dispatch(ctx, s, *b)
	}
	if admitted && s.hasHook("after_tool") {
		result = k.afterTool(ctx, s, *b, result)
	}
	return result
}

func unavailableTool(name, agent string) ToolResult {
	if agent == "" {
		agent = "current"
	}
	return toolRejected(fmt.Sprintf("%q is not available to the %s agent", name, agent))
}

func unknownTool(name string) ToolResult {
	return toolRejected(fmt.Sprintf("unknown tool %q. Built-in tools: read, write, edit, bash, grep, glob; use tool_search to discover more", name))
}
func (k *Kernel) runTool(ctx context.Context, s Scope, b wire.Block, input any) (ToolResult, error) {
	if err := ctx.Err(); err != nil {
		return ToolResult{}, err
	}
	if _, ok := input.(wire.Object); ok {
		b = k.coerceToolCall(s, b)
		input = b.Input
	}
	s.toolPreflight = nil
	s.toolResultPublished = nil
	result := k.executeTool(ctx, s, &b, input)
	return k.finishTool(ctx, s, b, result)
}
func (k *Kernel) finishTool(ctx context.Context, s Scope, b wire.Block, result ToolResult) (ToolResult, error) {
	output := k.prepareToolResult(s, b, result)
	err := output.record(ctx, k, s, b)
	output.emit(s, b)
	return output.result, err
}

type finishedTool struct {
	result  ToolResult
	payload wire.Object
}

func (k *Kernel) prepareToolResult(s Scope, b wire.Block, result ToolResult) finishedTool {
	result.Content = s.redact(result.Content)
	if !s.replay {
		result.spill(s.Config.env, s.Session.ID, b.ID, b.Name, !k.Store.ephemeral && !s.nested)
	}
	payload := wire.Object{"name": b.Name, "is_error": result.IsError}
	if s.nested {
		payload["origin"] = s.toolOrigin()
		payload["content"] = result.withNote(result.Content)
	} else {
		message := result.message(b.ID, b.Name)
		payload["tool_use_id"] = b.ID
		payload["content"] = message.Content
		if len(message.Images) > 0 {
			payload["images"] = message.Images
		}
		if len(message.Attachments) > 0 {
			payload["attachments"] = message.Attachments
		}
	}
	if result.Child != "" {
		payload["child"] = result.Child
	}
	if result.usage != nil {
		payload["usage"] = result.usage
	}
	return finishedTool{result: result, payload: payload}
}

func (tool finishedTool) emit(s Scope, b wire.Block) {
	s.Update(Update{Kind: "tool_result", ToolID: b.ID, ToolName: b.Name,
		Text: wire.Str(tool.payload["content"]), IsError: tool.result.IsError, Raw: wire.JSON(tool.payload)})
}

func (tool *finishedTool) record(ctx context.Context, k *Kernel, s Scope, b wire.Block) error {
	kind := "tool_result"
	if s.nested {
		kind = "inner_tool_call"
	}
	files, err := k.Store.recordToolResult(context.WithoutCancel(ctx), s.Session, kind, tool.payload, tool.result.Change, !s.nested || tool.result.tainted(b.Name))
	tool.result.files = files
	return err
}
