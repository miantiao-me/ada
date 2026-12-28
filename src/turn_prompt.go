package ada

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/miantiao-me/ada/src/wire"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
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
		if constraint, ok := errors.AsType[*sqlite.Error](err); ok && constraint.Code() == sqlite3.SQLITE_CONSTRAINT_FOREIGNKEY {
			// Ada reads SQLite's message after rolling back a prompt with a missing parent event.
			return errors.New("not an error")
		}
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
	s.state.mu.Lock()
	active := maps.Clone(s.state.tools)
	s.state.mu.Unlock()
	k.loadActivatedMCPTools(ctx, s, active)
	tools := make([]wire.Tool, 0, len(builtinTools)+len(active))
	for _, t := range builtinTools {
		if t.Name == "agent" && !s.offersAgent() {
			continue
		}
		// The root tool schema stays stable when the permission mode changes.
		if s.Depth == 0 && s.AllowedTools == nil || s.fork != nil || s.toolAllowed(t.Name) {
			switch t.Name {
			case "bash":
				t.Schema = wire.Parse(wire.JSON(t.Schema))
				timeout := wire.Obj(wire.Obj(t.Schema["properties"])["timeout_ms"])
				timeout["description"] = fmt.Sprintf("ms (default %d, max 1800000)", s.Config.BashTimeout)
			case "codemode":
				t.Description = fmt.Sprintf("Run async JS in an isolated sandbox (no fs/net; %d MB, %s wall clock incl. tools). Call tools via await tools.read({path}), tools.bash({command}), tools.call(name, input); returns text or throws. console.log and the return value come back. Use for loops, chaining, or filtering large outputs.", s.Config.CodemodeMemory, shortDuration(s.Config.CodemodeTimeout))
			case "agent":
				profiles := s.agentProfiles()
				names := make([]string, 0, len(profiles))
				t.Schema = wire.Parse(wire.JSON(t.Schema))
				if s.Config.Subagents == "explicit" {
					t.Description += " Only use this tool when the user explicitly asks for sub-agents or delegation."
				}
				t.Description += "\nTypes:"
				for _, profile := range profiles {
					names = append(names, profile.Name)
					if len(profiles) > 8 {
						t.Description += " " + profile.Name
					} else {
						t.Description += fmt.Sprintf("\n- %s: %s", profile.Name, firstLine(profile.Description, 160))
					}
				}
				wire.Obj(wire.Obj(t.Schema["properties"])["type"])["enum"] = names
			}
			tools = append(tools, t)
		}
	}
	eager := map[string]wire.Tool{}
	if s.host != nil {
		for name, t := range s.host.defs {
			if s.toolAllowed(name) {
				eager[name] = t
			}
		}
	}
	for _, p := range s.plugins() {
		for _, t := range p.Tools() {
			if s.fork == nil && !s.toolAllowed(t.Tool.Name) {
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
		if _, exists := eager[name]; !exists && active[name].Name != "" && (s.fork != nil || s.toolAllowed(name)) {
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
	switch b.Name {
	case "read", "write", "edit":
		return wire.Str(b.Input["path"])
	case "bash":
		return firstLine(wire.Str(b.Input["command"]), 200)
	case "grep":
		pattern, path := wire.Str(b.Input["pattern"]), wire.Str(b.Input["path"])
		if path != "" {
			pattern += " in " + path
		}
		return pattern
	case "glob":
		return wire.Str(b.Input["pattern"])
	case "web_fetch":
		return wire.Str(b.Input["url"])
	case "web_search", "tool_search":
		return wire.Str(b.Input["query"])
	case "bash_output", "bash_kill":
		return wire.Str(b.Input["id"])
	case "codemode":
		return firstLine(wire.Str(b.Input["code"]), 200)
	case "agent":
		if target := wire.Str(b.Input["to"]); target != "" {
			if b.Input["stop"] == true {
				target += " (stop)"
			}
			return "→ " + target
		}
		profile, ok := b.Input["type"].(string)
		if !ok {
			profile = "general"
		}
		if b.Input["background"] == true {
			profile += " (background)"
		}
		description := wire.Str(b.Input["description"])
		if description == "" {
			description = firstLine(wire.Str(b.Input["task"]), 80)
		}
		return profile + " · " + description
	default:
		// Match Ada's display without changing the arguments sent to the tool.
		input := wire.NormalizeJSONNumbers(b.ToolInput(), true)
		return firstLine(wire.EscapedJSON(input), 200)
	}
}

func firstLine(value string, limit int) string {
	line, _, _ := strings.Cut(value, "\n")
	return line[:utf8Cut(line, limit)]
}
