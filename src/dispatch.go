package ada

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/miantiao-me/ada/kernel"
	"github.com/miantiao-me/ada/src/wire"
	"golang.org/x/text/unicode/norm"
)

type fileAccess uint8

const (
	accessNone fileAccess = iota
	accessRead
	accessWrite
	accessWorkspace
	accessExecute
)

type toolAccess struct {
	files fileAccess
	path  string
	group string
	key   string
	info  os.FileInfo
}

func (a toolAccess) conflicts(b toolAccess) bool {
	if a.group != "" && a.group == b.group && (a.key == b.key || a.key == "" || b.key == "") {
		return true
	}
	// Shells, agents and scripts may change unknown files. Order them with
	// explicit file operations while allowing independent executions to overlap.
	if a.files == accessExecute || b.files == accessExecute {
		return a.files != b.files && a.files != accessNone && b.files != accessNone
	}
	return a.files == accessWrite && b.touches(a) || b.files == accessWrite && a.touches(b)
}

func (a toolAccess) touches(other toolAccess) bool {
	if a.files == accessNone {
		return false
	}
	return a.files == accessWorkspace || a.path == "" || other.path == "" ||
		contained(a.path, other.path) || contained(other.path, a.path) ||
		a.info != nil && other.info != nil && os.SameFile(a.info, other.info)
}

func (k *Kernel) accessOf(s Scope, b wire.Block) toolAccess {
	if plugin := k.plugin(s, b.Name); plugin != nil {
		tool, _ := plugin.Tool(b.Name)
		return s.fileAccess(b, tool.Files)
	}
	meta, known := official().byName[b.Name]
	if !known {
		if server, _, ok := splitMCPName(b.Name); ok {
			return toolAccess{group: "mcp", key: server}
		}
		return toolAccess{}
	}
	spec := meta.Access
	access := s.fileAccess(b, spec.Files)
	if access.files == accessWorkspace && spec.Policy != "read" {
		access.files = accessExecute
	}
	if spec.Key != "" {
		if id := wire.Str(b.Input[spec.Field]); id != "" {
			access.group, access.key = spec.Key, id
		}
	}
	return access
}

func (s Scope) fileAccess(b wire.Block, files string) toolAccess {
	var access toolAccess
	switch files {
	case "read", "write":
		access.files = accessRead
		if files == "write" {
			access.files = accessWrite
		}
		label := wire.Str(b.Input["path"])
		if label == "" {
			return access
		}
		file, _ := s.Config.env.resolveFileToolPath(s.Session.CWD, label, "fs."+files)
		access.path = file.resolved
		if access.path != "" {
			access.info, _ = os.Stat(access.path)
			// A new name does not have a file identity yet. Compare a conservative
			// spelling for scheduling only, including on case-sensitive volumes.
			if runtime.GOOS == "darwin" {
				access.path = norm.NFC.String(access.path)
			}
			if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
				access.path = strings.ToUpper(access.path)
			}
		}
	case "workspace":
		access.files = accessWorkspace
	}
	return access
}

type callSlot struct {
	call       wire.Block
	access     toolAccess
	dispatched bool
	published  chan struct{}
	output     finishedTool
}

type toolPreflight struct {
	release func()
	claims  *kernel.Claims[toolAccess]
	index   int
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

func (k *Kernel) executeCalls(ctx context.Context, s Scope, calls []wire.Block, invalid map[string]string, failures map[string]int, yield func()) (int, backgroundStart, error) {
	s.toolBatchSize = len(calls)
	slots := make([]callSlot, len(calls))
	batch := kernel.NewBatch(len(calls), func(i, j int) bool { return slots[i].access.conflicts(slots[j].access) })
	var claims *kernel.Claims[toolAccess]
	if s.hasHook("before_tool") {
		claims = kernel.NewClaims(toolAccess.conflicts)
	}
	for i, b := range calls {
		slot := &slots[i]
		slot.call = b
		if raw, malformed := invalid[b.ID]; malformed {
			batch.Complete(i)
			slot.output = k.prepareToolResult(s, b, invalidToolInput(len(raw)))
			continue
		}
		b = k.coerceToolCall(s, b)
		slot.call = b
		slot.access = k.accessOf(s, b)
		if claims != nil {
			// A hook can supply a missing handle as well as replace an existing one.
			group := slot.access.group
			if group == "" {
				group = official().byName[b.Name].Access.Key
			}
			if slot.access.files != accessNone || group != "" {
				claims.Reserve(i, toolAccess{files: slot.access.files, group: group})
			}
		}
	}
	queue := &toolEvents{wake: make(chan struct{}, 1)}
	cancelled := toolRejected(skipCancelled.message())
	var startBackground backgroundStart
	var launchReadyCalls func()
	launchReadyCalls = func() {
		for i := range batch.Ready {
			b := slots[i].call
			if ctx.Err() != nil {
				if claims != nil {
					claims.Release(i)
				}
				batch.Complete(i)
				slots[i].output = k.prepareToolResult(s, b, cancelled)
			} else {
				slots[i].dispatched = true
				ready := make(chan struct{})
				preflight := &toolPreflight{
					release: sync.OnceFunc(func() { close(ready) }),
					claims:  claims, index: i,
				}
				callScope := s
				callScope.toolPreflight = preflight
				// An after-tool hook can start another agent before the result is published.
				if official().byName[b.Name].Access.Key == "agent" && !s.hasHook("after_tool") {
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
					if claims != nil {
						claims.Release(i)
					}
					finish := func() {
						defer k.wakeDaemonPluginTimers()
						defer s.turnWork.work(-1)
						publishing := k.canAdvancePrompt(ctx, s)
						slot := &slots[i]
						batch.Complete(i)
						slot.call = b
						slot.output = k.prepareToolResult(s, b, result)
						if publishing {
							slot.output.emit(s, b)
						}
						if slot.published != nil {
							close(slot.published)
						}
						start := result.startBackground
						if start != nil && batch.Pending() == 0 {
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
	for batch.Pending() > 0 {
		queue.step(nil)
	}
	s.turnWork.work(1)
	stuck := 0
	directoryShown := false
	for i, b := range calls {
		output := slots[i].output
		// Live events stand alone. The model receives the whole batch in call order.
		if path := output.batchFile; path != "" {
			text := wire.Str(output.payload["content"]) + "\n[ada] " + filepath.Base(path)
			if !directoryShown {
				text += batchDirectoryNote + filepath.Dir(path)
				directoryShown = true
			} else {
				// A history lookup can return this event without the rest of the batch.
				output.payload["output_directory"] = filepath.Dir(path)
			}
			output.payload["content"] = text
		}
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
	if t, ok := official().byName[name]; ok && s.enabledTool(name) {
		return t.Schema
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
	if err := ctx.Err(); err != nil {
		return failure(err)
	}
	s.toolCall = *b
	if !s.replay {
		if !strings.HasPrefix(b.Name, "mcp__") && k.toolInputSchema(s, b.Name) == nil {
			return unknownTool(b.Name)
		}
		if !s.toolAllowed(b.Name) || (!s.nested && s.codeOnly() && b.Name != "codemode") {
			if official().byName[b.Name].Access.Policy == "process" && s.Depth == 0 && s.permissionMode() == "read-only" {
				return toolRejected("permission denied: the session is read-only")
			}
			return unavailableTool(b.Name, s.Session.Agent)
		}
		if b.Input == nil {
			return toolRejected("tool input must be a JSON object")
		}
		if p := s.toolPreflight; !blocked && p != nil && p.claims != nil {
			if !p.claims.Acquire(ctx, p.index, k.accessOf(s, *b), s.releaseToolPreflight) {
				return toolRejected(skipCancelled.message())
			}
		}
	}
	// The gate announces the resolved call after approval, before work starts.
	s.toolStarted = sync.OnceFunc(func() {
		s.Update(Update{Kind: "tool_call", ToolID: b.ID, ToolName: b.Name, Text: ToolPreview(*b), Raw: wire.JSON(b.Input)})
		if official().byName[b.Name].Access.Key != "agent" {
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
	return toolRejected(fmt.Sprintf("unknown tool %q", name))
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
	batchFile string
	result    ToolResult
	payload   wire.Object
}

func (k *Kernel) prepareToolResult(s Scope, b wire.Block, result ToolResult) finishedTool {
	result.Content = s.redact(result.Content)
	var batchFile string
	if !s.replay && !result.structured {
		if s.nested {
			result.Content = truncateMiddle(result.Content, maxToolOutput)
		} else {
			batchFile = result.spill(s, b.ID, b.Name, !k.Store.ephemeral)
		}
	}
	payload := wire.Object{"name": b.Name, "is_error": result.IsError}
	if s.nested {
		payload["origin"] = s.toolOrigin()
		preview := result.Content
		if result.structured {
			// Keep the audit preview bounded without truncating JSON passed to the isolate.
			preview = truncateMiddle(preview, maxToolOutput)
		}
		payload["content"] = result.withNote(preview)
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
	return finishedTool{result: result, payload: payload, batchFile: batchFile}
}

func (tool finishedTool) emit(s Scope, b wire.Block) {
	if tool.batchFile != "" {
		tool.payload = maps.Clone(tool.payload)
		tool.payload["content"] = wire.Str(tool.payload["content"]) + "\n[ada] " + tool.batchFile
	}
	s.Update(Update{Kind: "tool_result", ToolID: b.ID, ToolName: b.Name,
		Text: wire.Str(tool.payload["content"]), IsError: tool.result.IsError, Raw: wire.JSON(tool.payload)})
}

func (tool *finishedTool) record(ctx context.Context, k *Kernel, s Scope, b wire.Block) error {
	if s.task != nil {
		tool.payload["budget"] = wire.ParseExact([]byte(wire.JSON(s.task.snapshot())))
	}
	if b.ExecutionID != "" {
		tool.payload["execution_id"] = b.ExecutionID
	}
	kind := "tool_result"
	if s.nested {
		kind = "inner_tool_call"
	}
	files, err := k.Store.recordToolResult(context.WithoutCancel(ctx), s.Session, kind, tool.payload, tool.result.Change, !s.nested || tool.result.tainted(b.Name))
	tool.result.files = files
	return err
}
