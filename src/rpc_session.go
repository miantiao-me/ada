package ada

import (
	"context"
	"strings"

	"github.com/miantiao-me/ada/src/wire"
)

type rpcCommandJob struct{ cancel context.CancelFunc }

func (r *rpc) commands(ctx context.Context) []wire.Object {
	commands := make([]wire.Object, 0)
	names := make(map[string]bool)
	for _, c := range r.k.availableAgentCommands(ctx) {
		if c.skill != nil {
			if names[c.Name] {
				continue
			}
			c.Description = firstLine(c.Description, 200)
		}
		names[c.Name] = true
		commands = append(commands, rpcCommand(c))
	}
	return commands
}

func rpcCommand(c Command) wire.Object {
	return wire.Object{"name": c.Name, "description": c.Description, "input": wire.Object{"hint": c.ArgumentHint}}
}

func (r *rpc) stopCommandDiscovery(sid string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if job := r.commandJobs[sid]; job != nil {
		job.cancel()
		delete(r.commandJobs, sid)
	}
}

func (r *rpc) available(ctx context.Context, sid string, base []wire.Object) {
	r.stopCommandDiscovery(sid)
	update := func(commands []wire.Object) wire.Object {
		return wire.Object{"sessionUpdate": "available_commands_update", "availableCommands": commands}
	}
	if r.protocol == 1 {
		r.update(sid, update(base))
	}
	cwd := r.k.sessionWorkspace(r.sessions[sid].commandCWD)
	scope := Scope{Session: Session{ID: sid, CWD: cwd}, Config: r.k.sessionConfig(cwd)}
	ctx, cancel := context.WithCancel(ctx)
	job := &rpcCommandJob{cancel: cancel}
	r.mu.Lock()
	r.commandJobs[sid] = job
	r.mu.Unlock()
	r.asyncWG.Go(func() {
		defer cancel()
		prompts := r.k.mcpPromptCommands(ctx, scope)
		var commands []wire.Object
		if len(prompts) > 0 {
			commands = r.commands(ctx)
			for _, prompt := range prompts {
				commands = append(commands, rpcCommand(prompt))
			}
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.commandJobs[sid] == job {
			delete(r.commandJobs, sid)
			if ctx.Err() == nil && len(commands) > 0 {
				r.writeUpdate(sid, update(commands))
			}
		}
	})
}

func (r *rpc) replyToSessionOpen(id any, sid, method, replayFrom string, commands []wire.Object) {
	info := r.sessionInfo(sid)
	if r.protocol == 2 {
		info["availableCommands"] = commands
	}

	if method == "session/new" {
		r.result(id, info)
		return
	}
	delete(info, "sessionId")
	// Snapshot and replay the session before live output can reach the editor.
	r.mu.Lock()
	defer r.mu.Unlock()
	var updates []wire.Object
	if method == "session/resume" {
		if r.subagents {
			updates = r.childUpdates(sid)
		}
		if r.protocol == 2 {
			state := "idle"
			if r.k.Running(sid) {
				state = "running"
			}
			updates = append(updates, r.stateUpdate(sid, state, "", ""))
		}
	}
	if method == "session/load" || r.protocol == 2 && replayFrom == "start" {
		r.writeHistory(sid)
	}
	for _, update := range updates {
		r.writeUpdate(sid, update)
	}
	if id != nil {
		r.write(wire.Object{"id": id, "result": info})
	}
}

func (r *rpc) writeHistory(sid string) {
	path, _ := r.readStore().Events(sid, true)
	for _, event := range path {
		var v wire.Object
		if !decodeStoredEvent(event.Payload, &v) || v == nil {
			continue
		}
		switch event.Kind {
		case "steer":
			if v["from"] != "user" {
				continue
			}
			fallthrough
		case "user":
			r.replayMessage(sid, "user_message", event.ID, wire.Str(v["text"]))
		case "assistant":
			mid, ok := v["message_id"].(string)
			if !ok {
				mid = event.ID
			}
			r.replayAssistant(sid, mid, wire.Arr(v["content"]))
		case "agent_spawn":
			if child := wire.Str(v["child"]); r.subagents && child != "" {
				r.writeUpdate(sid, wire.Object{"sessionUpdate": "subagent_update", "sessionId": child, "title": wire.Str(v["description"]), "description": wire.Str(v["agent"]), "state": wire.Object{"state": "idle"}})
			}
		case "tool_result":
			child := ""
			if r.subagents {
				child = wire.Str(v["child"])
			}
			r.writeUpdate(sid, rpcToolResult(wire.Str(v["tool_use_id"]), wire.Str(v["content"]), child, v["is_error"] == true))
		}
	}
	if r.protocol == 2 {
		r.writeUpdate(sid, wire.Object{"sessionUpdate": "replay_complete"})
	}
}

func (r *rpc) childUpdates(sid string) []wire.Object {
	children, _ := r.readStore().Children(sid)
	updates := make([]wire.Object, 0, len(children))
	for _, child := range children {
		state := "idle"
		if r.k.agentState(child.ID) != agentDone {
			state = "running"
		}
		updates = append(updates, wire.Object{"sessionUpdate": "subagent_update", "sessionId": child.ID,
			"title": child.Title, "description": child.Agent, "capabilities": wire.Object{"cancel": wire.Object{}},
			"state": wire.Object{"state": state}, "cwd": child.CWD})
	}
	return updates
}

func (r *rpc) replayAssistant(sid, mid string, blocks []any) {
	var thought, text strings.Builder
	for _, block := range blocks {
		b := wire.Obj(block)
		switch b["type"] {
		case "text":
			text.WriteString(wire.Str(b["text"]))
		case "thinking":
			thought.WriteString(wire.Str(b["thinking"]))
		}
	}
	if thought.Len() > 0 {
		r.replayMessage(sid, "agent_thought", mid, thought.String())
	}
	if text.Len() > 0 {
		r.replayMessage(sid, "agent_message", mid, text.String())
	}
	for _, block := range blocks {
		b := wire.Obj(block)
		if b["type"] != "tool_use" {
			continue
		}
		input, ok := b["input"]
		if !ok {
			input = wire.Object{}
		}
		tool := wire.Block{ID: wire.Str(b["id"]), Name: wire.Str(b["name"])}
		tool.SetToolInput(input)
		r.writeUpdate(sid, rpcToolCall(r.protocol, tool.ID, tool.Name, ToolPreview(tool), "pending", input))
	}
}

func (r *rpc) replayMessage(sid, kind, mid, text string) {
	block := wire.Object{"type": "text", "text": text}
	if r.protocol == 1 {
		r.writeUpdate(sid, wire.Object{"sessionUpdate": kind + "_chunk", "messageId": mid, "content": block})
		return
	}
	r.writeUpdate(sid, wire.Object{"sessionUpdate": kind, "messageId": mid, "content": []wire.Object{block}})
}
