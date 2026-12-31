package ada

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

// The reader and completed turns use dispatchMu to advance each session in FIFO order.
type rpcSession struct {
	wake       *time.Timer
	mode       atomic.Pointer[string]
	ctx        context.Context
	cancel     context.CancelFunc
	commandCWD string // Set by the editor when the session is activated.
	config     Prompt
	base       Config
	held       []rpcPrompt
	turn       *rpcTurn
	waiting    bool
	standalone bool // An imported agent may later rejoin its parent.
	closing    chan struct{}
}

type rpcPrompt struct {
	task    TaskOptions
	recover bool
	id      any
	version int
	key     string
	blocks  []any
	input   *Prompt
}

type rpcTurnPhase uint8

const (
	rpcTurnStarting rpcTurnPhase = iota
	rpcTurnStartingCancelled
	rpcTurnRunning
)

type rpcTurn struct {
	id            any
	version       int
	key           string
	messageID     string
	phase         rpcTurnPhase
	admissionDone chan struct{}
	// V1 approvals announce a tool call that can finish after the session is reopened.
	pendingCalls map[rpcToolRef]struct{} // guarded by rpc.mu
}

// A cancelled prompt still needs its saved event and acknowledgement.
func (turn *rpcTurn) admitting() bool {
	return turn != nil && turn.phase != rpcTurnRunning
}

func (r *rpc) activate(ctx context.Context, session Session, commandCWD string, cfg Config, resume bool) error {
	cwd := r.k.sessionWorkspace(session.CWD)
	if cwd != r.k.CWD {
		local, err := readConfig(cwd, cfg.env)
		if err != nil {
			return err
		}
		// A client-selected directory may tighten access, never grant host privileges.
		cfg.setWorkspaceWriteRoot(cwd)
		cfg.restrictAccess(local.PermissionMode, local.Sandbox, local.Network)
		cfg.Permissions.Allow = slices.DeleteFunc(slices.Clone(cfg.Permissions.Allow), func(rule string) bool {
			return !slices.Contains(local.Permissions.Allow, rule)
		})
		cfg.Permissions.Deny = slices.Concat(cfg.Permissions.Deny, local.Permissions.Deny)
		cfg.Permissions.Ask = slices.Concat(cfg.Permissions.Ask, local.Permissions.Ask)
		cfg.Task = cfg.Task.WithDefaults(local.Task)
	}
	if resume {
		if err := r.readStore().ResumeSettings(session.ID, &cfg); err != nil {
			return err
		}
	}
	cfg, _, err := r.k.EffectiveConfig(ctx, cwd, cfg.WithModelCatalog())
	if err != nil {
		return err
	}
	model := canonicalModelRef(cfg, cfg.Model)
	if resume {
		if last, ok := resolveModel(cfg, r.readStore().lastModel(session.ID)); ok {
			model = last
		}
	}
	fast := cfg.FastMode()
	ctx, cancel := context.WithCancel(ctx)
	r.k.AttachSession(session.ID)
	r.sessions[session.ID] = &rpcSession{
		ctx: ctx, cancel: cancel, commandCWD: commandCWD, base: cfg, standalone: session.SpawnEvent != "",
		config: Prompt{Model: model, Mode: cfg.PermissionMode, Effort: cfg.Effort, Fast: &fast},
	}
	if resume {
		r.scheduleWake(session.ID, r.sessions[session.ID])
	}
	return nil
}

func (r *rpc) closeSession(ctx context.Context, sid string) {
	session := r.sessions[sid]
	if session == nil {
		return
	}
	if !session.turn.admitting() {
		unlock := r.lockSessionTurn(sid)
		defer unlock()
	}
	if turn := session.turn; turn.admitting() {
		// Let the prompt callback acknowledge and close the session before dispatching another request.
		session.closing = make(chan struct{})
		r.waitForTurn(ctx, session.closing)
	}
	if r.sessions[sid] == session {
		r.deactivate(sid, session)
	}
}

func (r *rpc) isChild(sid string) (bool, error) {
	var child bool
	err := r.readStore().db.QueryRow(`SELECT COALESCE(parent_session,'')<>'' FROM sessions WHERE id=?`, sid).Scan(&child)
	return child, err
}

// An idle standalone agent can rejoin its parent through an import here or
// in another Store. Discard its editor state without cancelling its new work.
func (r *rpc) releaseRejoinedAgent(sid string) {
	active := r.sessions[sid]
	if active == nil || !active.standalone {
		return
	}
	if child, _ := r.isChild(sid); child {
		r.releaseActivation(sid, active)
		r.k.clearGrants(sid)
	}
}

func (r *rpc) deactivate(sid string, session *rpcSession) {
	r.releaseActivation(sid, session)
	r.k.DetachSession(sid)
	r.k.cancelSessionAndChildren(sid)
}

func (r *rpc) releaseActivation(sid string, session *rpcSession) {
	r.dropHeld(session, "the session was closed")
	if turn := session.turn; turn != nil {
		if turn.version == 1 {
			r.result(turn.id, wire.Object{"stopReason": "cancelled"})
		} else if turn.messageID == "" && turn.id != nil {
			r.fail(turn.id, -32800, "the session was closed", nil)
		}
	}
	if session.wake != nil {
		session.wake.Stop()
	}
	delete(r.sessions, sid)
	session.cancel()
	r.mu.Lock()
	for call := range r.agentCalls {
		if call.root == sid {
			delete(r.agentCalls, call)
		}
	}
	r.mu.Unlock()
	r.stopCommandDiscovery(sid)
	r.k.replaceRPCServers(sid, nil)
	if session.closing != nil {
		close(session.closing)
	}
}

func (r *rpc) prompt(sid string, session *rpcSession, id any, params wire.Object) {
	raw, ok := params["prompt"]
	if !ok {
		r.fail(id, -32602, "prompt is required", nil)
		return
	}
	blocks := wire.Arr(raw)
	if len(blocks) == 0 {
		r.fail(id, -32602, "prompt must be a non-empty array of content blocks", nil)
		return
	}
	for _, block := range blocks {
		switch wire.Str(wire.Obj(block)["type"]) {
		case "text", "resource_link", "image", "audio", "resource":
		default:
			r.fail(id, -32602, "unsupported content block (ada accepts text, image, audio, resource_link and resource)", nil)
			return
		}
	}
	request := rpcPrompt{id: id, version: r.protocol, blocks: blocks}
	meta := wire.Obj(params["_meta"])
	request.recover = meta["recover"] == true
	if request.recover && (len(blocks) != 1 || wire.Obj(blocks[0])["type"] != "text" || wire.Obj(blocks[0])["text"] != "") {
		r.fail(id, -32602, "recovery requires a single empty text block", nil)
		return
	}
	if raw, ok := meta["task"]; ok {
		if err := wire.UnmarshalExact([]byte(wire.JSON(raw)), &request.task); err != nil {
			r.fail(id, -32602, "invalid task options", nil)
			return
		}
	}
	if key := wire.Str(params["idempotencyKey"]); request.version == 2 && key != "" {
		if len(key) > 255 {
			r.fail(id, -32602, "idempotencyKey is longer than 255 characters", nil)
			return
		}
		digest := sha256.Sum256([]byte(sid + "\x00" + key))
		request.key = hex.EncodeToString(digest[:16])
		if r.replyToRetriedPrompt(sid, session, request) {
			return
		}
	}
	session.held = append(session.held, request)
	r.drainPrompts(sid, session, false)
}

func (r *rpc) replyToRetriedPrompt(sid string, session *rpcSession, request rpcPrompt) bool {
	// Ada looks up the saved event before it lets a later request cancel the retry.
	for turn := session.turn; turn.admitting() && turn.key == request.key; turn = session.turn {
		r.waitForTurn(session.ctx, turn.admissionDone)
		if session.ctx.Err() != nil {
			break
		}
	}
	mid, err := r.readStore().promptByKey(session.ctx, sid, request.key)
	if err != nil {
		r.fail(request.id, -32603, Redact(err.Error()), nil)
		return true
	}
	if mid == "" {
		return false
	}
	r.result(request.id, wire.Object{"messageId": mid})
	return true
}

func (r *rpc) drainPrompts(sid string, session *rpcSession, afterPrompt bool) {
	defer r.signalDrained()
	for session.turn == nil && !session.waiting && len(session.held) > 0 && session.ctx.Err() == nil {
		if done := r.k.promptWait(sid, afterPrompt); done != nil {
			session.waiting = true
			go func() {
				select {
				case <-session.ctx.Done():
					return
				case <-done:
					r.dispatchMu.Lock()
					defer r.dispatchMu.Unlock()
					session.waiting = false
					r.drainPrompts(sid, session, false)
				}
			}()
			return
		}
		if !r.startPrompt(sid, session, &session.held[0]) {
			// The kernel took the turn between the idle check and Start. Keep this request first.
			afterPrompt = false
			continue
		}
		session.held[0] = rpcPrompt{}
		session.held = session.held[1:]
	}
}

func (r *rpc) cancelHeld(id any) {
	if id == nil {
		return
	}
	// Match the protocol's numeric spelling while preserving the original reply IDs.
	want := wire.JSON(wire.NormalizeJSONNumbers(id, true))
	for _, session := range r.sessions {
		session.held = slices.DeleteFunc(session.held, func(p rpcPrompt) bool {
			if wire.JSON(wire.NormalizeJSONNumbers(p.id, true)) != want {
				return false
			}
			r.fail(p.id, -32800, "request cancelled", nil)
			return true
		})
	}
}

// cancelPendingPrompts reports whether cancellation must wait for the prompt's saved event and acknowledgement.
func (r *rpc) cancelPendingPrompts(session *rpcSession) bool {
	r.dropHeld(session, "cancelled")
	if !session.turn.admitting() {
		return false
	}
	session.turn.phase = rpcTurnStartingCancelled
	return true
}

func (r *rpc) dropHeld(session *rpcSession, reason string) {
	for _, request := range session.held {
		if request.version == 1 {
			r.result(request.id, wire.Object{"stopReason": "cancelled"})
		} else if request.id != nil {
			r.fail(request.id, -32800, reason, nil)
		}
	}
	session.held = nil
}

func rpcPromptInput(blocks []any, env environment) (Prompt, error) {
	var input Prompt
	var text strings.Builder
	images, audio, resources := 0, 0, 0
	for _, v := range blocks {
		b := wire.Obj(v)
		switch b["type"] {
		case "text":
			if text.Len() > 0 {
				text.WriteString("\n\n")
			}
			text.WriteString(wire.Str(b["text"]))
		case "resource_link":
			fmt.Fprintf(&text, "\n\n(see %s)", wire.Str(b["uri"]))
		case "image":
			images++
			part, err := imageAttachment(wire.Str(b["data"]), wire.Str(b["mimeType"]))
			if err != nil {
				return Prompt{}, fmt.Errorf("image %d: %w", images, err)
			}
			input.Blocks = append(input.Blocks, part)
		case "audio":
			audio++
			part, err := audioAttachment(wire.Str(b["data"]), wire.Str(b["mimeType"]))
			if err != nil {
				return Prompt{}, fmt.Errorf("audio %d: %w", audio, err)
			}
			input.Blocks = append(input.Blocks, part)
		case "resource":
			resource := wire.Obj(b["resource"])
			uri := wire.Str(resource["uri"])
			blob := wire.Str(resource["blob"])
			if blob == "" {
				encodedURI := wire.EscapedJSON(uri)
				fmt.Fprintf(&text, "\n\n<resource uri=%s>\n%s\n</resource>", encodedURI, wire.Str(resource["text"]))
				continue
			}
			encoded := strings.Trim(blob, " \t\r\n")
			if encoded == "" {
				continue
			}
			resources++
			data, err := decodeAttachmentData(encoded, maxUploadBytes)
			if errors.Is(err, errAttachmentTooLarge) {
				err = errors.New("file is larger than 32 MB")
			}
			if err != nil {
				return Prompt{}, fmt.Errorf("resource %d: %w", resources, err)
			}
			part, err := env.uploadAttachment(attachmentFilename(uri), wire.Str(resource["mimeType"]), data)
			if err != nil {
				return Prompt{}, fmt.Errorf("resource %d: %w", resources, err)
			}
			input.Blocks = append(input.Blocks, part)
		default:
			return Prompt{}, errors.New("unsupported content block (ada accepts text, image, audio, resource_link and resource)")
		}
	}
	input.Text = text.String()
	return input, nil
}

// startPrompt returns false only when the kernel became busy and the request can be retried.
func (r *rpc) startPrompt(sid string, session *rpcSession, request *rpcPrompt) bool {
	if session.standalone {
		// A queued prompt can outlive the original ownership check. Exclude
		// checkpoint reconnection until the turn holds its own reference.
		unlock, err := r.k.Store.lockSession(sid)
		if err != nil {
			r.fail(request.id, -32602, Redact(err.Error()), nil)
			return true
		}
		defer unlock()
		child, err := r.isChild(sid)
		if err != nil {
			r.fail(request.id, -32603, Redact(err.Error()), nil)
			return true
		}
		if child {
			r.fail(request.id, -32602, "not permitted for a sub-agent session", nil)
			return true
		}
	}
	if request.input == nil {
		parsed, err := rpcPromptInput(request.blocks, r.k.Config.env)
		if err != nil {
			r.fail(request.id, -32602, err.Error(), nil)
			return true
		}
		request.input = &parsed
	}
	input := session.config
	input.sessionBase = &session.base
	input.Task, input.Recover, input.host = request.task, request.recover, r.host
	if r.taskEvents {
		input.OnTask = func(state string) {
			r.send(wire.Object{"method": "_ada/task", "params": wire.Object{"sessionId": sid, "state": state}})
		}
	}
	if r.questions {
		input.Question = r.question
	}
	input.ActivePermissionMode = session.activePermissionMode
	input.lockReplyCommit = r.turnLocks.lock
	input.Text, input.Blocks = request.input.Text, request.input.Blocks
	blocks := request.blocks
	turn := &rpcTurn{id: request.id, version: request.version, key: request.key,
		phase: rpcTurnStarting, admissionDone: make(chan struct{})}
	input.requestKey = turn.key
	ready := make(chan struct{})
	defer close(ready)
	children, notices := r.subagents, r.notices
	available := func() bool {
		if session.ctx.Err() == nil {
			return true
		}
		// Detached work can outlive the session activation that started it.
		r.dispatchMu.Lock()
		defer r.dispatchMu.Unlock()
		active := r.sessions[sid]
		return active != nil && active.ctx.Err() == nil
	}
	input.Emit = func(u Update) {
		<-ready
		if u.BeforeTurnStart || u.RootSessionID != sid {
			return
		}
		root := u.SessionID == sid && u.ParentSessionID == ""
		if root && u.Kind == "turn_end" {
			r.promptEnded(sid, session, turn, u)
			return
		}
		if !available() {
			return
		}
		if root && u.Kind == "turn_start" && !u.BackgroundReport {
			r.promptStarted(sid, session, turn, u.Text, blocks)
			blocks = nil
			return
		}
		if root && u.Kind == "error" && !u.BackgroundReport && turn.version == 2 && turn.messageID == "" {
			return
		}
		r.emit(turn, children, notices, u)
	}
	input.Approve = func(ctx context.Context, a Ask) Answer {
		<-ready
		if !available() {
			return Deny
		}
		return r.approve(ctx, turn, children, sid, a)
	}
	input.Done = func(result Result) {
		if !result.BackgroundReport {
			r.promptDone(sid, session, turn, result)
		}
	}
	_, err := r.k.start(session.ctx, r.readStore(), sid, input, false)
	if errors.Is(err, ErrBusy) && !errors.Is(err, errSessionLocked) {
		return false
	}
	if err != nil {
		r.fail(turn.id, -32602, Redact(err.Error()), nil)
		return true
	}
	session.turn = turn
	return true
}

func (r *rpc) promptEnded(sid string, owner *rpcSession, turn *rpcTurn, u Update) {
	r.dispatchMu.Lock()
	defer r.dispatchMu.Unlock()
	// An editor can restore the session while the previous activation's turn is stopping.
	active := r.sessions[sid]
	if active == nil || active.ctx.Err() != nil {
		return
	}
	var detail string
	if active == owner && (!u.BackgroundReport || u.Text == "budget") {
		if turn.version == 2 && turn.messageID == "" {
			return
		}
		detail = u.turnError
	}
	model := ModelDetails(active.base.WithModelCatalog(), active.config.Model)
	r.sendUsage(sid, model.Context)
	r.sendState(turn.version, sid, "idle", acpStopReason(u.Text), detail)
}

func (r *rpc) promptStarted(sid string, session *rpcSession, turn *rpcTurn, eventID string, blocks []any) {
	r.dispatchMu.Lock()
	defer r.dispatchMu.Unlock()
	if session.ctx.Err() != nil || turn.phase == rpcTurnRunning {
		return
	}
	defer close(turn.admissionDone)
	cancelled := turn.phase == rpcTurnStartingCancelled
	turn.phase = rpcTurnRunning
	if turn.version == 2 {
		r.acknowledgePrompt(sid, turn, eventID, blocks)
	}
	if session.closing != nil {
		r.deactivate(sid, session)
		return
	}
	r.sendState(turn.version, sid, "running", "", "")
	if r.inputClosed {
		r.k.cancelSessionTree(sid)
	} else if cancelled {
		r.k.Cancel(sid)
	}
}

func (r *rpc) acknowledgePrompt(sid string, turn *rpcTurn, eventID string, blocks []any) {
	turn.messageID = eventID
	if eventID == "" {
		// Commands such as /compact acknowledge without inserting a user message.
		turn.messageID = NewID("c")
	}
	r.result(turn.id, wire.Object{"messageId": turn.messageID})
	if eventID != "" {
		r.update(sid, wire.Object{"sessionUpdate": "user_message", "messageId": eventID, "content": blocks})
	}
}

func (r *rpc) promptDone(sid string, session *rpcSession, turn *rpcTurn, result Result) {
	r.dispatchMu.Lock()
	defer r.dispatchMu.Unlock()
	if turn.admitting() {
		defer close(turn.admissionDone)
	}
	if session.ctx.Err() != nil {
		return
	}
	session.turn = nil
	if result.Model != "" && result.Model != session.config.Model {
		cfg := session.base.WithModelCatalog()
		if canonicalModelRef(cfg, session.config.Model) == result.Model {
			session.config.Model = result.Model
			r.update(sid, wire.Object{"sessionUpdate": "config_option_update", "configOptions": r.options(session)})
		}
	}
	switch {
	case turn.version == 1:
		if result.IsError && result.Stop != "blocked" {
			r.fail(turn.id, -32603, result.Error, nil)
		} else {
			r.result(turn.id, wire.Object{"stopReason": acpStopReasonV1(result.Stop)})
		}
	case turn.messageID == "" && turn.id != nil:
		if result.Stop == "cancelled" {
			r.fail(turn.id, -32800, "cancelled", nil)
		} else {
			r.fail(turn.id, -32603, result.Error, nil)
		}
	}
	if session.closing != nil {
		r.deactivate(sid, session)
		return
	}
	if result.Stop == "waiting" {
		r.scheduleWake(sid, session)
	}
	// A held prompt starts before the kernel schedules an automatic report turn.
	r.drainPrompts(sid, session, true)
}
