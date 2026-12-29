package ada

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/miantiao-me/ada/src/wire"
)

type rpcToolRef struct {
	root    string
	session string
	id      string
}

func (r *rpc) approve(ctx context.Context, turn *rpcTurn, children bool, root string, a Ask) Answer {
	version := turn.version
	target := a.Session
	if !children {
		target = root
	}
	id := a.ToolID
	if a.nested || a.Tool == "hook" {
		id = ""
	}
	synthetic := id == "" || target != a.Session
	ch := make(chan Answer, 1)
	r.mu.Lock()
	if ctx.Err() != nil {
		r.mu.Unlock()
		return Deny
	}
	r.nextApproval++
	seq := strconv.FormatUint(r.nextApproval, 10)
	requestID := "ada-" + seq
	if id == "" {
		id = "perm-" + seq
	}
	r.asks[requestID] = ch
	if version == 1 && !synthetic {
		if turn.pendingCalls == nil {
			turn.pendingCalls = make(map[rpcToolRef]struct{})
		}
		turn.pendingCalls[rpcToolRef{root, target, id}] = struct{}{}
	}
	r.mu.Unlock()
	defer func() { r.mu.Lock(); delete(r.asks, requestID); r.mu.Unlock() }()
	options := []wire.Object{{"optionId": "allow", "name": "Allow", "kind": "allow_once"}}
	if len(a.Rules) > 0 {
		options = append(options, wire.Object{"optionId": "session", "kind": "allow_once", "name": "Allow this action for this session"}, wire.Object{"optionId": "always", "name": "Always allow " + strings.Join(a.Rules, ", "), "kind": "allow_always"})
	}
	options = append(options, wire.Object{"optionId": "reject", "name": "Reject", "kind": "reject_once"})
	summary, command := a.Summary+a.WritePathSummary(), ""
	spec := official().byName[a.Tool].Access
	switch {
	case spec.Policy == "process":
		command = a.Summary
		summary = a.ApprovalSummary()
	case a.Tool == "hook":
		command = a.command
	case spec.Files == "read" || spec.Files == "write" || spec.Policy == "web" || (spec.Files == "workspace" && spec.Policy == "read"):
		summary = a.ApprovalSummary() + a.WritePathSummary()
	case strings.HasPrefix(a.Tool, "mcp__"):
		summary = a.ApprovalSummary()
	}
	title := firstLine(summary, 200)
	tool := wire.Object{"toolCallId": id, "name": a.Tool, "title": summary, "kind": rpcToolKind(a.Tool)}
	if a.Diff != "" {
		tool["content"] = []wire.Object{{"type": "content", "content": wire.Object{
			"type": "text", "text": "```diff\n" + strings.TrimRight(a.Diff, "\n") + "\n```",
		}}}
	}
	params := wire.Object{"sessionId": target, "options": options}
	if version == 1 {
		tool["sessionUpdate"], tool["status"], tool["title"] = "tool_call", "pending", title
		if target != a.Session && a.Label != "" {
			tool["title"] = a.Label + ": " + title
		}
		if command != "" {
			tool["rawInput"] = wire.Object{"command": command, "cwd": a.cwd}
		}
		r.update(target, tool)
		params["toolCall"] = wire.Object{"toolCallId": id}
	} else {
		r.sendState(version, target, "requires_action", "", "")
		params["title"], params["description"] = title, a.Label
		if command != "" {
			subject := wire.Object{"type": "command", "command": command, "cwd": a.cwd}
			if !synthetic {
				subject["toolCallId"] = id
			}
			params["subject"] = subject
		} else {
			params["subject"] = wire.Object{"type": "tool_call", "toolCall": tool}
		}
	}
	r.send(wire.Object{"id": requestID, "method": "session/request_permission", "params": params})
	answer := Deny
	withdrawn := false
	select {
	case answer = <-ch:
		r.sendState(version, target, "running", "", "")
	case <-ctx.Done():
		withdrawn = true
	}
	if version == 1 && synthetic {
		status := "failed"
		if answer != Deny {
			status = "completed"
		}
		r.update(target, wire.Object{"sessionUpdate": "tool_call_update", "toolCallId": id, "status": status})
	}
	if withdrawn {
		r.send(wire.Object{"method": "$/cancel_request", "params": wire.Object{"requestId": requestID}})
	}
	return answer
}

func (r *rpc) emit(turn *rpcTurn, children, notices bool, u Update) {
	version := turn.version
	sid := u.SessionID
	if u.ParentSessionID != "" && !children {
		return
	}
	var msg wire.Object
	switch u.Kind {
	case "turn_start":
		if u.ParentSessionID == "" {
			r.sendState(version, sid, "running", "", "")
		}
		return
	case "text", "thinking":
		kind := "agent_message_chunk"
		if u.Kind == "thinking" {
			kind = "agent_thought_chunk"
		}
		msg = wire.Object{"sessionUpdate": kind, "messageId": u.MessageID, "content": wire.Object{"type": "text", "text": u.Text}}
	case "tool_call":
		if u.ToolID == "" || u.innerTool {
			return
		}
		msg = rpcToolCall(version, u.ToolID, u.ToolName, firstLine(u.Text, 120), "in_progress", wire.ParseExact([]byte(u.Raw)))
		if version == 1 && r.takePendingCall(turn, u) {
			msg["sessionUpdate"] = "tool_call_update"
		}
		if children && u.ToolName == "agent" {
			r.mu.Lock()
			r.agentCalls[rpcToolRef{u.RootSessionID, sid, u.ToolID}] = ""
			r.mu.Unlock()
		}
	case "tool_result":
		if u.ToolID == "" || u.innerTool {
			return
		}
		if version == 1 {
			r.takePendingCall(turn, u)
		}
		ref := rpcToolRef{u.RootSessionID, sid, u.ToolID}
		r.mu.Lock()
		child := r.agentCalls[ref]
		delete(r.agentCalls, ref)
		r.writeUpdate(sid, rpcToolResult(u.ToolID, u.Text, child, u.IsError))
		r.mu.Unlock()
		return
	case "notice", "error", "agent_status":
		if !notices {
			return
		}
		severity := "info"
		if u.Kind == "error" {
			severity = "error"
		}
		msg = wire.Object{"sessionUpdate": "notice", "severity": severity, "title": firstLine(u.Text, 300)}
	case "title":
		msg = wire.Object{"sessionUpdate": "session_info_update", "title": u.Text}
	case "agent_start":
		parent := u.ParentSessionID
		r.mu.Lock()
		r.writeUpdate(parent, wire.Object{"sessionUpdate": "subagent_update", "sessionId": sid,
			"title": firstLine(u.Text, 120), "description": u.Agent, "capabilities": wire.Object{"cancel": wire.Object{}},
			"state": wire.Object{"state": "running"}})
		if u.ParentToolID != "" {
			// A queued child can start after its parent's tool result was sent.
			ref := rpcToolRef{u.RootSessionID, parent, u.ParentToolID}
			if _, pending := r.agentCalls[ref]; pending {
				r.agentCalls[ref] = sid
			}
			r.writeUpdate(parent, wire.Object{"sessionUpdate": "tool_call_update", "toolCallId": u.ParentToolID,
				"content": []wire.Object{{"type": "session", "sessionId": sid}}})
		}
		r.mu.Unlock()
		r.sendState(version, sid, "running", "", "")
		if u.Raw != "" {
			r.update(sid, wire.Object{"sessionUpdate": "session_message", "messageId": NewID("m"), "senderSessionId": parent,
				"content": []wire.Object{{"type": "text", "text": u.Raw}}})
		}
		return
	case "agent_end":
		stop := acpStopReason(u.Text)
		r.sendState(version, sid, "idle", stop, "")
		r.update(u.ParentSessionID, wire.Object{"sessionUpdate": "subagent_update", "sessionId": sid,
			"state": wire.Object{"state": "idle", "stopReason": stop}})
		return
	default:
		return
	}
	r.update(sid, msg)
}

func (r *rpc) takePendingCall(turn *rpcTurn, u Update) bool {
	ref := rpcToolRef{u.RootSessionID, u.SessionID, u.ToolID}
	r.mu.Lock()
	defer r.mu.Unlock()
	_, pending := turn.pendingCalls[ref]
	delete(turn.pendingCalls, ref)
	return pending
}

func (r *rpc) sendState(version int, sid, state, stop, problem string) {
	if version == 2 {
		r.update(sid, r.stateUpdate(sid, state, stop, problem))
	}
}

func (r *rpc) stateUpdate(sid, state, stop, problem string) wire.Object {
	var ids []string
	r.k.mu.Lock()
	for id, job := range r.k.agentJobs {
		// A completed child remains listed until the parent consumes its report.
		if job.background && job.parentSession == sid && (job.state != agentDone || job.reportPending) {
			ids = append(ids, id)
		}
	}
	r.k.mu.Unlock()
	slices.Sort(ids)
	background := make([]wire.Object, 0, len(ids))
	for _, id := range ids {
		background = append(background, wire.Object{"type": "subagent", "sessionId": id})
	}
	msg := wire.Object{"sessionUpdate": "state_update", "state": state, "background": background}
	if stop != "" {
		msg["stopReason"] = stop
	}
	if problem != "" && (stop == "error" || stop == "_budget" || stop == "_stuck") {
		msg["error"] = wire.Object{"code": -32603, "message": problem}
	}
	return msg
}

func (r *rpc) sendUsage(sid string, window int) {
	store := r.readStore()
	path, err := store.Events(sid, true)
	if err != nil {
		return
	}
	used, ok := anchoredContext(path, nil, true, window)
	if !ok {
		used = contextSize(buildHistory(path, true, window))
	}
	r.update(sid, wire.Object{"sessionUpdate": "usage_update", "used": used, "size": window,
		"cost": wire.Object{"amount": store.sessionCost(sid), "currency": "USD"}})
}

func acpStopReason(value string) string {
	switch value {
	case "end_turn", "max_tokens", "refusal", "cancelled", "error":
		return value
	case "max_steps":
		return "max_turn_requests"
	case "budget", "stuck", "blocked", "waiting":
		return "_" + value
	default:
		return "end_turn"
	}
}

func acpStopReasonV1(value string) string {
	switch value {
	case "blocked":
		return "refusal"
	case "budget", "stuck", "error", "waiting":
		return "end_turn"
	default:
		return acpStopReason(value)
	}
}
