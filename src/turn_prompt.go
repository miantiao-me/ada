package ada

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/miantiao-me/ada/src/wire"
)

type promptBlocked string

func (reason promptBlocked) Error() string { return string(reason) }

type mcpPromptFailure struct{ error }

func (e mcpPromptFailure) Unwrap() error { return e.error }

func (k *Kernel) userPromptHook(ctx context.Context, s Scope, text string) (string, error) {
	result := k.runHooks(ctx, s, "user_prompt", wire.Object{"text": text, "agent": s.Session.Agent})
	if blocked := wire.Str(result["block"]); blocked != "" {
		return "", promptBlocked(blocked)
	}
	return wire.Str(result["context"]), nil
}

func (k *Kernel) appendHookContext(ctx context.Context, s Scope, source, content string) error {
	if content == "" {
		return nil
	}
	text := s.redact("<hook-context source=\"" + source + "\">\n" + content + "\n</hook-context>")
	_, err := k.Store.Append(ctx, s.Session.ID, "context", turnContext{Text: text, Source: source}, 0, 0, false)
	return err
}

func (k *Kernel) appendPrompt(ctx context.Context, s Scope, p Prompt, typed string, expand bool) error {
	attachments := p.Blocks
	payload := wire.Object{"text": p.Text}
	if s.Depth == 0 {
		if p.Task.Profile != "" || p.Task.MaxTokens > 0 || p.Task.MaxTools > 0 || p.Task.TimeoutMS > 0 || p.Task.MaxSteps > 0 || p.Task.BudgetUSD > 0 || len(p.Task.Schema) > 0 {
			payload["task_options"] = p.Task
		}
		payload["task_policy"] = s.taskPolicy()
		payload["session_effort"] = s.Config.Effort
		payload["session_fast"] = s.Config.FastMode()
		if s.task != nil {
			payload["budget"] = s.task.snapshot()
		}
		if p.claim != nil && len(p.claim.notes) > 0 {
			payload["queued_input"] = p.claim.notes
		}
		if p.claim != nil && len(p.claim.replay) > 0 {
			payload["retry_calls"] = p.claim.replay
			payload["executions"] = p.claim.executions
		}
	}
	if s.Depth > 0 || s.Session.SpawnEvent != "" {
		// Admission captured the head before turn_start and agent_start ran.
		if s.Session.Head != "" {
			payload["turn_start"] = s.Session.Head
		}
		if s.Depth == 0 {
			call, err := k.Store.parentAgentCall(ctx, s.Session.ID)
			if err != nil {
				return err
			}
			payload["parent_call"] = call
		}
	}
	if p.requestKey != "" {
		payload["key"] = p.requestKey
	}
	command, args, slash := splitAgentCommand(p.Text)
	fetchPrompt := expand && p.command == "" && slash && strings.HasPrefix(command, "mcp__")
	if fetchPrompt {
		p.command = strings.Trim(p.Text, " \t\r\n")
	}
	notes := ""
	if expand {
		attachments, notes = mentions(s, p.Text)
		attachments = append(attachments, p.Blocks...)
	}
	if len(attachments) > 0 {
		payload["blocks"] = attachments
	}
	if p.command != "" {
		payload["command"] = p.command
	}
	storeContext := ctx
	if s.Depth > 0 {
		// The task belongs to the child as soon as it announces its start.
		storeContext = context.WithoutCancel(ctx)
	}
	event, err := k.appendUserEvent(storeContext, s.Session.ID, payload, p.claim)
	if err != nil {
		return err
	}
	k.announcePlugins(storeContext, s)
	generateTitle := k.nameSession(s, typed, p.command)
	if s.Depth == 0 {
		for _, owner := range k.interruptedOwners(s.Session.ID) {
			k.Store.db.Exec("DELETE FROM ada_activity WHERE owner=? AND session=?", owner, s.Session.ID)
		}
	}
	k.emitTurnStart(s, event.ID, p.Text)
	if generateTitle != nil {
		generateTitle()
	}
	if notes != "" {
		s.Update(Update{Kind: "notice", Text: notes})
	}
	if err := k.appendHookContext(storeContext, s, "session_start", k.sessionStartHook(ctx, s)); err != nil {
		return err
	}
	if p.Text != "" {
		content, err := k.userPromptHook(ctx, s, p.Text)
		if err != nil {
			if abandonErr := k.Store.abandonPrompt(storeContext, event); abandonErr != nil {
				return abandonErr
			}
			return err
		}
		if err := k.appendHookContext(storeContext, s, "user_prompt", content); err != nil {
			return err
		}
	}
	if fetchPrompt {
		p.mcpContext, err = k.expandMCPPrompt(ctx, s, command, args)
		if err != nil {
			return mcpPromptFailure{err}
		}
		if p.mcpContext == nil {
			s.Update(Update{Kind: "notice", Text: s.redact(command) + " is not an MCP prompt"})
		}
	}
	if p.mcpContext != nil {
		_, err := k.Store.Append(ctx, s.Session.ID, "context", p.mcpContext, 0, 0, true)
		return err
	}
	return nil
}

func (k *Kernel) tools(ctx context.Context, s Scope) []wire.Tool {
	// A fork reuses the parent's prompt prefix. Execution still checks the child's scope.
	if s.fork != nil {
		s.AllowedTools = s.fork.AllowedTools
		s.toolLimits = s.fork.toolLimits
	}
	if s.AllowedTools != nil && len(s.AllowedTools) == 0 {
		return nil
	}
	if s.codeOnly() {
		if !s.toolAllowed("codemode") {
			return nil
		}
		return []wire.Tool{k.describeTool(s, official().byName["codemode"].Tool)}
	}
	// Only the unfiltered root prefix is stable across permission changes.
	// Dynamic user plugins and newly activated tools always use live definitions.
	s = s.withPluginSnapshot()
	live := s.plugins()
	stable := len(live) == 0 && s.host == nil && s.turnDepth() == 0 && s.AllowedTools == nil
	set := s.pluginSet()
	s.state.mu.Lock()
	if stable && len(s.state.tools) == 0 && s.state.promptTools != nil && s.state.promptPlugins == set {
		tools := s.state.promptTools
		s.state.mu.Unlock()
		return tools
	}
	active := maps.Clone(s.state.tools)
	s.state.mu.Unlock()
	k.loadActivatedMCPTools(ctx, s, active)
	catalog := official()
	tools := make([]wire.Tool, 0, len(catalog.eager)+len(active))
	for _, t := range catalog.eager {
		if !s.enabledTool(t.Name) || catalog.byName[t.Name].Access.Key == "agent" && !s.offersAgent() {
			continue
		}
		// The root tool schema stays stable when the permission mode changes.
		if s.turnDepth() == 0 && s.AllowedTools == nil || s.toolAllowed(t.Name) {
			tools = append(tools, k.describeTool(s, t))
		}
	}
	if stable && len(active) == 0 {
		s.state.mu.Lock()
		s.state.promptTools, s.state.promptPlugins = tools, set
		s.state.mu.Unlock()
		return tools
	}
	eager := map[string]wire.Tool{}
	if s.host != nil {
		for name, t := range s.host.defs {
			if s.toolAllowed(name) {
				eager[name] = t.Tool
			}
		}
	}
	for _, p := range live {
		for _, t := range p.Tools() {
			if !s.toolAllowed(t.Tool.Name) {
				continue
			}
			if t.Deferred {
				if _, ok := active[t.Tool.Name]; ok {
					t.Tool.Deferred = true
					active[t.Tool.Name] = t.Tool
				}
			} else {
				eager[t.Tool.Name] = t.Tool
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(eager)) {
		tools = append(tools, eager[name])
	}
	for _, name := range slices.Sorted(maps.Keys(active)) {
		if _, exists := eager[name]; !exists && active[name].Name != "" && k.discoverable(*s.promptScope(), name) {
			tools = append(tools, active[name])
		}
	}
	return tools
}

func appendUser(messages []wire.Message, blocks ...wire.Block) []wire.Message {
	if len(blocks) == 0 {
		return messages
	}
	at := len(messages)
	for at > 0 && messages[at-1].Role == "system" && len(messages[at-1].ToolAdditions) > 0 {
		at--
	}
	if at > 0 && messages[at-1].Role == "user" {
		messages[at-1].Content = append(slices.Clone(messages[at-1].Content), blocks...)
		return messages
	}
	return slices.Insert(messages, at, wire.Message{Role: "user", Content: blocks})
}

func appendAssistant(messages []wire.Message, source string, blocks []wire.Block) []wire.Message {
	if len(blocks) == 0 {
		return messages
	}
	if n := len(messages); n > 0 && messages[n-1].Role == "assistant" {
		last := &messages[n-1]
		content := append(slices.Clone(last.Content), blocks...)
		// A merged reply can contain signatures and item IDs from different models.
		if source != last.Source {
			for i := len(last.Content); i < len(content); i++ {
				content[i].ModelSource = &source
			}
		}
		last.Content = content
		return messages
	}
	return append(messages, wire.Message{Role: "assistant", Source: source, Content: blocks})
}

func (s Scope) addToolMessages(messages []wire.Message) []wire.Message {
	announced := map[string]bool{}
	for _, msg := range messages {
		for _, name := range msg.ToolAdditions {
			announced[name] = true
		}
	}
	s.state.mu.Lock()
	defer s.state.mu.Unlock()
	var names []string
	for _, name := range s.state.toolOrder {
		if !announced[name] {
			names = append(names, name)
		}
	}
	if len(names) > 0 {
		return append(messages, wire.Message{Role: "system", ToolAdditions: names})
	}
	return messages
}

func promptAttachments(payload wire.Object) []wire.Block {
	var blocks []wire.Block
	for _, raw := range wire.Arr(payload["blocks"]) {
		// Reuse the already decoded base64 string for plain media blocks.
		fields := wire.Obj(raw)
		kind := wire.Str(fields["type"])
		if kind == "image" || kind == "audio" || kind == "document" {
			source := wire.Obj(fields["source"])
			title, hasTitle := fields["title"].(string)
			if source != nil && (len(fields) == 2 || len(fields) == 3 && hasTitle) {
				blocks = append(blocks, wire.Block{Type: kind, Title: title, Source: source})
				continue
			}
		}
		block := decodeStoredBlock([]byte(wire.JSON(raw)))
		if block.Type != "" {
			blocks = append(blocks, block)
		}
	}
	return blocks
}

func withPromptText(text string, attachments []wire.Block) []wire.Block {
	if text == "" {
		return attachments
	}
	return append([]wire.Block{{Type: "text", Text: text}}, attachments...)
}

func promptBlocks(payload wire.Object) []wire.Block {
	return withPromptText(wire.Str(payload["text"]), promptAttachments(payload))
}

func ToolPreview(b wire.Block) string {
	entry := official().byName[b.Name]
	switch field := entry.Access.Preview; field {
	case "":
	case "custom":
		raw, err := entry.module.Call("preview", wire.JSON(b.Input))
		var label string
		if err == nil && json.Unmarshal([]byte(raw), &label) == nil {
			return firstLine(label, 200)
		}
	default:
		return firstLine(wire.Str(b.Input[field]), 200)
	}
	input := wire.NormalizeJSONNumbers(b.ToolInput(), true)
	return firstLine(wire.EscapedJSON(input), 200)
}

func firstLine(value string, limit int) string {
	line, _, _ := strings.Cut(value, "\n")
	return line[:utf8Cut(line, limit)]
}

// Report turns read history after the first batch of reports has been delivered.
func (k *Kernel) restoreTurnHistory(ctx context.Context, s Scope, p *Prompt, manualCompaction bool) ([]Event, error) {
	if s.reportTurn && !manualCompaction {
		return nil, nil
	}
	if !manualCompaction {
		if err := k.recoverReports(ctx, s.Session.ID); err != nil {
			return nil, err
		}
	}
	path, err := k.Store.Events(s.Session.ID, true)
	if err != nil {
		return nil, err
	}
	k.restoreTools(s, path)
	if p.Recover {
		// Saved child reports may have advanced the head. Never adopt a new user turn.
		newer, err := k.recoveryPoint(s.Session.ID, path)
		if err != nil {
			return nil, err
		}
		if newer.anchor != p.claim.anchor {
			return nil, errors.New("task changed during recovery")
		}
		if len(newer.replay) > 0 && (s.hasHook("before_tool") || s.hasHook("after_tool")) {
			return nil, errors.New("cannot safely replay a tool with active tool hooks")
		}
		p.claim = newer
	}
	return path, nil
}
