package ada

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

type rpc struct {
	host         *hostTools
	toolReplies  map[string]chan wire.Object
	taskEvents   bool
	questions    bool
	autoResume   bool
	k            *Kernel
	reader       *Store
	out          *json.Encoder
	mu           sync.Mutex
	dispatchMu   sync.Mutex
	turnLocks    sessionTurnLocks
	protocol     int
	subagents    bool
	notices      bool
	sessions     map[string]*rpcSession
	asks         map[string]chan Answer
	nextApproval uint64
	agentCalls   map[rpcToolRef]string
	commandJobs  map[string]*rpcCommandJob
	asyncWG      sync.WaitGroup
	inputClosed  bool
	drained      chan struct{}
}

func (k *Kernel) RPC(ctx context.Context, in io.Reader, out io.Writer) error {
	// Cancellation and prompt retries must be dispatchable while a write is pending.
	readerStore, err := k.Store.openReadOnly()
	if err != nil {
		return err
	}
	if readerStore != k.Store {
		defer readerStore.Close()
	}
	ctx, cancel := context.WithCancel(ctx)
	r := &rpc{
		k: k, reader: readerStore, out: json.NewEncoder(out),
		sessions: map[string]*rpcSession{}, asks: map[string]chan Answer{},
		agentCalls:  map[rpcToolRef]string{},
		commandJobs: map[string]*rpcCommandJob{},
	}
	defer func() {
		cancel()
		r.asyncWG.Wait()
	}()
	k.RefreshCatalogInBackground(nil)
	reader := bufio.NewReader(in)
	// Attachments are limited after decoding, and a checkpoint can hold many blobs.
	var readErr error
	for readErr == nil {
		var line []byte
		line, readErr = reader.ReadBytes('\n')
		line = bytes.Trim(line, " \t\r\n")
		if len(line) == 0 {
			continue
		}
		if !ValidJSONDocument(line) {
			r.fail(json.RawMessage("null"), -32700, "parse error", nil)
			continue
		}
		switch line[0] {
		case '[':
			r.fail(json.RawMessage("null"), -32600, "batches are not supported", nil)
			continue
		case '{':
		default:
			continue
		}
		fields := configObject(line)
		var id any
		if raw := fields["id"]; raw != nil {
			_ = wire.UnmarshalExact(raw, &id)
		}
		if method := configString(fields["method"]); method != "" {
			r.dispatchMu.Lock()
			r.call(ctx, id, method, fields["params"])
			r.dispatchMu.Unlock()
		} else {
			r.answer(id, wire.ParseExact(fields["result"]))
		}
	}
	if errors.Is(readErr, io.EOF) {
		r.finishInput(ctx)
		return nil
	}
	return readErr
}

func (r *rpc) readStore() *Store {
	return cmp.Or(r.reader, r.k.Store)
}

func (r *rpc) finishInput(ctx context.Context) {
	drained := make(chan struct{})
	r.dispatchMu.Lock()
	r.inputClosed, r.drained = true, drained
	// Let admitted prompts reach their saved event before cancelling their turns.
	for sid, session := range r.sessions {
		if !session.turn.admitting() {
			r.k.cancelSessionTree(sid)
		}
	}
	r.signalDrained()
	r.dispatchMu.Unlock()

	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	select {
	case <-drained:
	case <-wait.Done():
	}
}

// Called with dispatchMu held, after sending any remaining prompt replies.
func (r *rpc) signalDrained() {
	if r.drained == nil {
		return
	}
	for _, session := range r.sessions {
		if session.turn != nil || len(session.held) != 0 {
			return
		}
	}
	close(r.drained)
	r.drained = nil
}

func (r *rpc) send(v wire.Object) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.write(v)
}

func (r *rpc) write(v wire.Object) {
	v["jsonrpc"] = "2.0"
	_ = r.out.Encode(v)
}
func (r *rpc) result(id, v any) {
	if id != nil {
		r.send(wire.Object{"id": id, "result": v})
	}
}
func (r *rpc) fail(id any, code int, msg string, data any) {
	if id == nil {
		return
	}
	e := wire.Object{"code": code, "message": msg}
	if data != nil {
		e["data"] = data
	}
	r.send(wire.Object{"id": id, "error": e})
}
func (r *rpc) update(sid string, u wire.Object) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.writeUpdate(sid, u)
}

func (r *rpc) writeUpdate(sid string, u wire.Object) {
	r.write(wire.Object{"method": "session/update", "params": wire.Object{"sessionId": sid, "update": u}})
}
func (r *rpc) answer(id, result any) {
	key := wire.Str(id)
	r.mu.Lock()
	if c := r.toolReplies[key]; c != nil {
		delete(r.toolReplies, key)
		r.mu.Unlock()
		c <- wire.Obj(result)
		return
	}
	ch := r.asks[key]
	delete(r.asks, key)
	r.mu.Unlock()
	if ch == nil {
		return
	}
	v := wire.Obj(wire.Obj(result)["outcome"])
	a := Deny
	if v["outcome"] == "selected" {
		switch v["optionId"] {
		case "allow":
			a = Allow
		case "session":
			a = AllowSession
		case "always":
			a = Always
		}
	}
	select {
	case ch <- a:
	default:
	}
}

func (r *rpc) call(ctx context.Context, id any, m string, params json.RawMessage) {
	var p wire.Object
	// The import handler decodes the checkpoint directly from params.
	if m != "_ada/checkpoint/import" {
		p = wire.ParseExact(params)
	}
	if m == "initialize" {
		if r.protocol != 0 {
			r.fail(id, -32600, "initialize must come before any other request", nil)
			return
		}
		raw, exists := p["protocolVersion"]
		if !exists {
			r.fail(id, -32602, "protocolVersion is required", nil)
			return
		}
		number, ok := raw.(json.Number)
		requested, err := number.Int64()
		if !ok || err != nil || requested < 0 || requested > 65535 {
			r.fail(id, -32602, "protocolVersion must be an integer in 0..65535", nil)
			return
		}
		if requested == 0 {
			r.fail(id, -32022, "Unsupported protocol version", wire.Object{"requested": 0, "supported": []int{1, 2}})
			return
		}
		version := min(int(requested), 2)
		if err := r.initHost(wire.Obj(p["_meta"])); err != nil {
			r.fail(id, -32602, err.Error(), nil)
			return
		}
		r.protocol = version
		caps := wire.Obj(p["clientCapabilities"])
		_, sub := caps["subagents"].(wire.Object)
		r.subagents = version == 2 || sub
		info := wire.Object{"name": "ada", "title": "Ada", "version": Version}
		_, sessionNotices := wire.Obj(caps["session"])["notices"].(wire.Object)
		r.notices = version == 2 || sessionNotices
		if version == 1 {
			command := cmp.Or(r.k.Config.env.get("ADA_SANDBOX_HELPER"), r.k.terminalAuthPath)
			r.result(id, wire.Object{"protocolVersion": 1, "agentInfo": info, "authMethods": rpcAuthMethods(caps, command), "agentCapabilities": wire.Object{
				"loadSession": true, "promptCapabilities": wire.Object{"image": true, "audio": true, "embeddedContext": true},
				"mcpCapabilities": wire.Object{"http": true, "sse": false}, "sessionCapabilities": wire.Object{"list": wire.Object{}, "resume": wire.Object{}, "close": wire.Object{}},
			}})
		} else {
			mcp := struct {
				Stdio wire.Object `json:"stdio"`
				HTTP  wire.Object `json:"http"`
			}{wire.Object{}, wire.Object{}}
			prompt := wire.Object{"image": wire.Object{}, "audio": wire.Object{}, "embeddedContext": wire.Object{}}
			r.result(id, wire.Object{"protocolVersion": 2, "info": info, "capabilities": wire.Object{"session": wire.Object{"mcp": mcp, "prompt": prompt}}})
		}
		return
	}
	switch m {
	case "authenticate", "session/load", "session/set_mode", "session/new", "session/list",
		"session/resume", "session/close", "session/prompt", "session/cancel", "session/set_config_option",
		"$/cancel_request", "_ada/cancel_tree", "_ada/models", "_ada/input_status", "_ada/fork", "_ada/clone", "_ada/withdraw", "_ada/interrupt", "_ada/follow_up", "_ada/steer", "_ada/export", "_ada/tree", "_ada/rewind", "_ada/checkpoint/export", "_ada/checkpoint/import":
	default:
		r.fail(id, -32601, "method not found: "+m, nil)
		return
	}
	if r.protocol == 0 {
		r.fail(id, -32600, "initialize first", nil)
		return
	}
	if r.protocol == 2 && (m == "authenticate" || m == "session/load" || m == "session/set_mode") {
		r.fail(id, -32601, "method not found: "+m, nil)
		return
	}
	sid := wire.Str(p["sessionId"])
	r.releaseRejoinedAgent(sid)
	notFound := func() {
		r.fail(id, -32002, "unknown or inactive session", wire.Object{"sessionId": sid})
	}
	switch m {
	case "authenticate":
		if message := rpcAuthenticateError(p); message != "" {
			r.fail(id, -32602, message, nil)
			return
		}
		r.result(id, wire.Object{})
	case "session/new":
		cwd, supplied := p["cwd"].(string)
		if !supplied {
			cwd = r.k.CWD
		}
		if !filepath.IsAbs(cwd) {
			r.fail(id, -32602, "cwd must be an absolute path", nil)
			return
		}
		workspace := r.k.sessionWorkspace(cwd)
		servers, serverErr := r.k.rpcServers(cwd, r.protocol, p["mcpServers"])
		if serverErr != nil {
			r.fail(id, -32602, serverErr.Error(), nil)
			return
		}
		// Editors list sessions by the exact workspace path they supplied.
		s, err := r.k.Store.NewSession(cwd)
		if err != nil {
			r.fail(id, -32603, err.Error(), nil)
			return
		}
		if err := r.activate(ctx, s, workspace, r.k.Config, false); err != nil {
			r.fail(id, -32602, err.Error(), nil)
			return
		}
		r.k.replaceRPCServers(s.ID, servers)
		commands := r.commands(ctx)
		r.replyToSessionOpen(id, s.ID, m, "", commands)
		r.available(ctx, s.ID, commands)
	case "session/list":
		rows, err := r.readStore().List(wire.Str(p["cwd"]), "", 200)
		if err != nil {
			r.fail(id, -32603, err.Error(), nil)
			return
		}
		out := make([]wire.Object, 0, len(rows))
		for _, s := range rows {
			updated := time.Unix(0, max(0, s.LastActivity)).UTC().Format(time.RFC3339)
			out = append(out, wire.Object{"sessionId": s.ID, "cwd": s.CWD, "title": s.Title, "updatedAt": updated})
		}
		r.result(id, wire.Object{"sessions": out})
	case "session/resume", "session/load":
		val, err := r.readStore().Session(sid)
		if err != nil || val.ID != sid {
			notFound()
			return
		}
		if val.ParentSession != "" {
			r.fail(id, -32602, "a sub-agent session cannot be resumed", nil)
			return
		}
		incoming := p["mcpServers"]
		// Session history is available even if the saved workspace cannot be resolved.
		workspace, supplied := p["cwd"].(string)
		if !supplied {
			workspace = val.CWD
		}
		var servers map[string]rpcServer
		if incoming != nil {
			servers, err = r.k.rpcServers(workspace, r.protocol, incoming)
			if err != nil {
				r.fail(id, -32602, err.Error(), nil)
				return
			}
		}
		unlock := r.lockHistory(ctx, sid)
		defer unlock()
		if r.sessions[sid] == nil {
			if supplied {
				workspace = AbsoluteFilePath(r.k.CWD, workspace)
			}
			if err := r.activate(ctx, val, workspace, r.k.Config, true); err != nil {
				r.fail(id, -32602, err.Error(), nil)
				return
			}
		}
		if incoming != nil {
			r.stopCommandDiscovery(sid)
			r.k.replaceRPCServers(sid, servers)
		}
		commands := r.commands(ctx)
		r.replyToSessionOpen(id, sid, m, wire.Str(wire.Obj(p["replayFrom"])["type"]), commands)
		r.available(ctx, sid, commands)
	case "session/close":
		r.closeSession(ctx, sid)
		r.result(id, wire.Object{})
	case "_ada/cancel_tree":
		session := r.sessions[sid]
		if session == nil {
			notFound()
			return
		}
		r.dropHeld(session, "cancelled")
		if turn := session.turn; turn.admitting() {
			// Stop at admission even when the client cancelled before receiving the prompt ID.
			turn.phase = rpcTurnStartingCancelled
		}
		unlock := r.lockHistory(ctx, sid)
		idle := r.k.cancelSessionTree(sid)
		unlock()
		// The SDK can start a new prompt as soon as it receives the reply.
		// Keep reading permission responses for other sessions while this one drains.
		if idle == nil {
			r.result(id, wire.Object{})
			return
		}
		r.asyncWG.Go(func() {
			select {
			case <-idle:
				r.result(id, wire.Object{})
			case <-ctx.Done():
			}
		})
	case "session/cancel":
		session := r.sessions[sid]
		if session == nil {
			if child, _ := r.isChild(sid); !child {
				return
			}
		}
		if session == nil || !session.turn.admitting() {
			unlock := r.lockSessionTurn(sid)
			defer unlock()
		}
		if session := r.sessions[sid]; session != nil {
			r.dropHeld(session, "cancelled")
			if turn := session.turn; turn.admitting() {
				// An admitted prompt still needs to reach its saved event.
				turn.phase = rpcTurnStartingCancelled
				return
			}
		}
		r.k.Cancel(sid)
	case "$/cancel_request":
		r.cancelHeld(p["requestId"])
	case "session/set_config_option", "session/set_mode", "session/prompt":
		session := r.sessions[sid]
		if session == nil {
			if child, _ := r.isChild(sid); child {
				r.fail(id, -32602, "not permitted for a sub-agent session", nil)
			} else {
				notFound()
			}
			return
		}
		if m == "session/prompt" {
			r.prompt(sid, session, id, p)
		} else {
			r.setConfigOption(id, sid, session, m, p)
		}
	case "_ada/steer", "_ada/follow_up", "_ada/interrupt", "_ada/withdraw", "_ada/export":
		if r.sessions[sid] == nil {
			notFound()
			return
		}
		if m != "_ada/export" {
			key, err := r.k.control(sid, m, wire.Str(p["text"]), wire.Str(p["messageId"]))
			if err != nil {
				r.fail(id, -32600, err.Error(), nil)
				return
			}
			r.result(id, wire.Object{"accepted": true, "messageId": key})
		} else {
			text, err := r.k.ExportSession(sid, wire.Str(p["format"]))
			if err != nil {
				r.fail(id, -32602, err.Error(), nil)
				return
			}
			r.result(id, wire.Object{"text": text})
		}
	case "_ada/input_status":
		if r.sessions[sid] == nil {
			notFound()
			return
		}
		events, err := r.readStore().Events(sid, true)
		if err != nil {
			r.fail(id, -32603, err.Error(), nil)
			return
		}
		r.result(id, wire.Object{"state": inputState(events, wire.Str(p["messageId"]))})
	case "_ada/fork", "_ada/clone":
		if r.sessions[sid] == nil {
			notFound()
			return
		}
		next, err := r.k.Branch(ctx, sid, wire.Str(p["eventId"]), m == "_ada/clone", p["summary"] == true)
		if err != nil {
			r.fail(id, -32602, err.Error(), nil)
			return
		}
		r.result(id, wire.Object{"sessionId": next.ID, "head": next.Head})
	case "_ada/tree":
		val, err := r.readStore().Session(sid)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				r.fail(id, -32602, "no such session", nil)
			} else {
				r.fail(id, -32603, err.Error(), nil)
			}
			return
		}
		tree, err := r.readStore().Tree(val)
		if err != nil {
			r.fail(id, -32603, err.Error(), nil)
			return
		}
		r.result(id, wire.Object{"tree": tree})
	case "_ada/rewind":
		event, err := r.readStore().ResolveEvent(wire.Str(p["eventId"]))
		if err != nil {
			r.fail(id, -32602, "unknown eventId", nil)
			return
		}
		ret, err := r.k.Rewind(event.Session, event.ID, p["files"] != false, p["force"] == true)
		if errors.Is(err, ErrBusy) {
			r.fail(id, -32602, "the session is busy", nil)
			return
		}
		if err != nil {
			r.fail(id, -32603, err.Error(), nil)
			return
		}
		r.result(id, struct {
			SessionID string `json:"sessionId"`
			RewindResult
		}{event.Session, ret})
	case "_ada/models":
		r.k.RefreshCatalogInBackground(nil)
		r.result(id, wire.Object{"current": r.k.Config.Model, "models": rpcModels(r.k.Config)})
	case "_ada/checkpoint/export":
		val, err := r.readStore().Session(sid)
		var res Checkpoint
		if err == nil {
			unlock := r.lockHistory(ctx, val.ID)
			res, err = r.readStore().checkpoint(ctx, val.ID)
			unlock()
		}
		if errors.Is(err, ErrNotFound) {
			r.fail(id, -32602, "no such session", nil)
			return
		}
		if err != nil {
			r.fail(id, -32602, err.Error(), nil)
			return
		}
		data, err := res.MarshalJSON()
		if err != nil {
			r.fail(id, -32602, err.Error(), nil)
			return
		}
		r.result(id, json.RawMessage(data))
	case "_ada/checkpoint/import":
		fields := configObject(params)
		document := fields["checkpoint"]
		if len(document) == 0 {
			r.fail(id, -32602, ErrInvalidCheckpoint.Error(), nil)
			return
		}
		var cp Checkpoint
		if err := json.Unmarshal(document, &cp); err != nil {
			r.fail(id, -32602, err.Error(), nil)
			return
		}
		sid, err := r.k.Store.ImportAt(ctx, cp, configString(fields["cwd"]))
		if err != nil {
			r.fail(id, -32602, err.Error(), nil)
			return
		}
		for _, child := range cp.Children {
			r.releaseRejoinedAgent(child.Session.ID)
		}
		r.result(id, wire.Object{"sessionId": sid})
	}
}

func inputState(events []Event, key string) string {
	if key == "" {
		return "unknown"
	}
	states := map[string]string{"steer_queued": "accepted", "steer": "applied", "steer_withdrawn": "withdrawn", "steer_undelivered": "undelivered"}
	for _, e := range slices.Backward(events) {
		if state, ok := states[e.Kind]; ok && wire.ParseExact(e.Payload)["message_id"] == key {
			return state
		}
	}
	return "unknown"
}

// Prompt callbacks need dispatchMu to acknowledge admission or finish closing.
func (r *rpc) waitForTurn(ctx context.Context, done <-chan struct{}) {
	r.dispatchMu.Unlock()
	select {
	case <-done:
	case <-ctx.Done():
	}
	r.dispatchMu.Lock()
}

func (r *rpc) lockHistory(ctx context.Context, sid string) func() {
	if session := r.sessions[sid]; session != nil {
		if turn := session.turn; turn.admitting() {
			r.waitForTurn(ctx, turn.admissionDone)
		}
	}
	return r.lockSessionTurn(sid)
}

func (r *rpc) lockSessionTurn(sid string) func() {
	r.dispatchMu.Unlock()
	unlock := r.turnLocks.lock(sid)
	r.dispatchMu.Lock()
	return unlock
}

const rpcCredentials = "ada"

func rpcAuthenticateError(params wire.Object) string {
	raw, exists := params["methodId"]
	if !exists {
		return "methodId is required"
	}
	id, ok := raw.(string)
	if !ok {
		return "methodId must be a string"
	}
	if id == "" {
		return "methodId is required"
	}
	if id == rpcCredentials {
		return ""
	}
	for _, name := range subscriptionNames {
		if id == "login-"+name {
			return "terminal auth methods must be run in a terminal, not via authenticate"
		}
	}
	return "unknown auth methodId"
}

func rpcAuthMethods(caps wire.Object, path string) []wire.Object {
	methods := []wire.Object{{"id": rpcCredentials, "name": "Configured credentials", "description": "Use API keys from environment variables, config, or OS keychain (`ada secret set`), or an existing `ada login` account"}}
	terminal := wire.Obj(caps["auth"])["terminal"] == true
	registry := wire.Obj(caps["_meta"])["terminal-auth"] == true
	if !terminal && !registry {
		return methods
	}
	command := "ada"
	if registry {
		if path != "" {
			command = path
		} else if exe, err := os.Executable(); err == nil {
			name := filepath.Base(exe)
			if name == "ada" || strings.HasPrefix(name, "ada-") || strings.HasPrefix(name, "ada.") {
				command = exe
			}
		}
	}
	for _, provider := range subscriptionNames {
		name := SubscriptionLabel(provider) + " subscription"
		description := fmt.Sprintf("Sign in with a %s plan (`ada login %s`)", SubscriptionPlans(provider), provider)
		if IsGatewayLogin(provider) {
			name = SubscriptionLabel(provider) + " gateway"
			description = fmt.Sprintf("Enter a base URL and API token (`ada login %s`)", provider)
		}
		args := []string{"login", provider}
		method := wire.Object{"id": "login-" + provider, "name": name, "description": description, "type": "terminal", "args": args}
		if registry {
			method["_meta"] = wire.Object{"terminal-auth": wire.Object{"command": command, "args": args, "label": name}}
		}
		methods = append(methods, method)
	}
	return methods
}

func rpcToolCall(version int, id, name, preview, status string, input any) wire.Object {
	update := "tool_call_update"
	if version == 1 {
		update = "tool_call"
	}
	return wire.Object{"sessionUpdate": update, "toolCallId": id, "name": name, "kind": rpcToolKind(name), "title": name + " " + preview, "status": status, "rawInput": input}
}

func rpcToolResult(id, text, child string, failed bool) wire.Object {
	status := "completed"
	if failed {
		status = "failed"
	}
	content := make([]wire.Object, 0, 2)
	if child != "" {
		content = append(content, wire.Object{"type": "session", "sessionId": child})
	}
	content = append(content, wire.Object{"type": "content", "content": wire.Object{"type": "text", "text": text}})
	return wire.Object{"sessionUpdate": "tool_call_update", "toolCallId": id, "status": status, "content": content}
}

func rpcToolKind(name string) string {
	return cmp.Or(official().byName[name].Access.Kind, "other")
}
