package ada

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

type QuestionHandler func(context.Context, wire.Object) (wire.Object, error)

func (s Scope) ask(ctx context.Context, req wire.Object) (wire.Object, error) {
	if s.Question == nil {
		return nil, errors.New("client input unavailable")
	}
	if s.task != nil {
		s.task.pendingAction(0, 1)
		defer s.task.pendingAction(0, -1)
	}
	req["sessionId"] = s.Session.ID
	return s.Question(ctx, req)
}

func (k *Kernel) interact(ctx context.Context, s Scope, op string, a wire.Object) ToolResult {
	if s.nested || s.Session.ID == "" {
		return failure(errors.New("interaction requires a direct tool call"))
	}
	if op == "agent.message" || s.Depth > 0 && op == "user.ask" {
		parent := s.Session.ParentSession
		if parent == "" {
			return failure(errors.New("only a child can message its parent"))
		}
		msg := wire.Str(a["message"])
		status := "progress"
		if op == "user.ask" {
			msg = wire.JSON(a)
		}
		if op == "user.ask" || a["question"] == true {
			status = "question"
		}
		if strings.TrimSpace(msg) == "" || len(msg) > 16384 {
			return failure(errors.New("expected a message up to 16 KiB"))
		}
		msg = s.redact(msg)
		_, err := k.Store.Append(ctx, parent, "agent_report", wire.Object{"agent": s.Session.Agent, "agent_id": s.Session.ID, "status": status, "report": msg}, 0, 0, true)
		if err != nil {
			return failure(err)
		}
		k.lifecycle(ctx, s, "agent_message", wire.Object{"parent": parent, "status": status, "message": msg})
		s.Update(Update{Kind: "agent_status", Text: status + ": " + msg})
		return ToolResult{Content: "Delivered to parent. Continue independent work or finish with your question pending."}
	}
	if s.Depth != 0 || s.reportTurn {
		return failure(errors.New("only the main task can pause"))
	}
	if op == "user.ask" {
		questions := wire.Arr(a["questions"])
		if len(questions) == 0 {
			questions = []any{a}
		}
		if len(questions) > 12 || len(wire.JSON(questions)) > 65536 {
			return failure(errors.New("questions exceed 12 items or 64 KiB"))
		}
		for _, item := range questions {
			q := wire.Obj(item)
			for _, option := range wire.Arr(q["options"]) {
				if strings.TrimSpace(wire.Str(option)) == "" {
					return failure(errors.New("options must be non-empty text"))
				}
			}
			if strings.TrimSpace(wire.Str(q["question"])) == "" {
				return failure(errors.New("question required"))
			}
		}
		req := wire.Object{"questions": questions}
		if s.Question != nil {
			answer, err := s.ask(ctx, req)
			if err != nil {
				return failure(err)
			}
			if answer == nil || answer["cancelled"] == true || len(wire.Arr(answer["answers"])) != len(questions) {
				return failure(errors.New("question cancelled"))
			}
			return ToolResult{Content: s.redact(wire.JSON(answer))}
		}
		a = wire.Object{"reason": "User input required", "questions": questions}
	}
	if k.Store.ephemeral {
		return failure(errors.New("a saved session is required to wait without a client"))
	}
	if strings.TrimSpace(wire.Str(a["reason"])) == "" {
		return failure(errors.New("a wait reason is required"))
	}
	if until := wire.Str(a["until"]); until != "" {
		at, err := time.Parse(time.RFC3339, until)
		if err != nil {
			return failure(errors.New("until must be RFC3339"))
		}
		if !at.After(time.Now()) {
			return ToolResult{Content: "Time reached"}
		}
	}
	s.state.mu.Lock()
	defer s.state.mu.Unlock()
	if s.state.park != nil {
		return failure(errors.New("a pause is already pending"))
	}
	saved := wire.Object{"reason": s.redact(wire.Str(a["reason"])), "until": wire.Str(a["until"])}
	if op == "user.ask" {
		saved["questions"] = a["questions"]
	}
	s.state.park = wire.ParseExact([]byte(s.redact(wire.JSON(saved))))
	if s.state.park == nil {
		return failure(errors.New("invalid pause details"))
	}
	return ToolResult{Content: "Paused. Continue when the user replies or the requested time arrives."}
}

func (r *rpc) question(ctx context.Context, params wire.Object) (wire.Object, error) {
	return r.requestHost(ctx, NewID("question"), "_ada/question", params, false)
}

func (r *rpc) requestHost(ctx context.Context, id, method string, params wire.Object, skipCanceled bool) (wire.Object, error) {
	r.mu.Lock()
	// Questions are sent and withdrawn even if canceled before dispatch.
	// A canceled tool must never be started by the client.
	if skipCanceled && ctx.Err() != nil {
		r.mu.Unlock()
		return nil, ctx.Err()
	}
	if r.toolReplies == nil {
		r.toolReplies = map[string]chan wire.Object{}
	}
	ch := make(chan wire.Object, 1)
	r.toolReplies[id] = ch
	r.write(wire.Object{"method": method, "id": id, "params": params})
	r.mu.Unlock()
	defer func() { r.mu.Lock(); delete(r.toolReplies, id); r.mu.Unlock() }()
	select {
	case result := <-ch:
		return result, nil
	case <-ctx.Done():
		r.send(wire.Object{"method": "$/cancel_request", "params": wire.Object{"requestId": id}})
		return nil, ctx.Err()
	}
}

func (k *Kernel) park(ctx context.Context, s Scope, r *Result) (bool, error) {
	s.state.mu.Lock()
	p := s.state.park
	s.state.park = nil
	s.state.mu.Unlock()
	if p == nil {
		return false, nil
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	k.lifecycle(ctx, s, "task_wait", wire.Object{"reason": p["reason"], "until": p["until"]})
	p["policy"] = s.taskPolicy()
	p["task"] = s.task.options
	p["budget"] = s.task.snapshot()
	e, err := k.Store.Append(ctx, s.Session.ID, "waiting", p, 0, 0, false)
	if err != nil {
		return false, err
	}
	r.Stop = "waiting"
	r.Text = wire.Str(p["reason"])
	if p["questions"] != nil {
		r.Text += " " + wire.JSON(p["questions"])
	}
	if t := wire.Str(p["until"]); t != "" {
		r.Text += fmt.Sprintf(" (until %s)", t)
	}
	s.Update(Update{Kind: "notice", MessageID: e.ID, Text: r.Text})
	return true, nil
}

type taskBudget struct {
	Tokens, Tools, Steps int
	Cost                 float64
	Deadline             time.Time
}

func (t *taskRun) snapshot() taskBudget {
	if t == nil {
		return taskBudget{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return taskBudget{t.tokens, t.tools, t.steps, t.cost, t.deadline}
}

func (k *Kernel) resumeWait(s Scope, p *Prompt) error {
	if s.Session.Head == "" {
		return nil
	}
	event, err := k.Store.waitEvent(s.Session.Head)
	if err != nil || event.Kind != "waiting" {
		return err
	}
	var saved struct {
		Until  string
		Policy taskPolicy
		Task   TaskOptions
		Budget taskBudget
	}
	if !decodeStoredEvent(event.Payload, &saved) || saved.Policy.Sandbox == "" {
		return errors.New("invalid saved wait")
	}
	if p.Recover {
		at, err := time.Parse(time.RFC3339, saved.Until)
		if err != nil {
			return errors.New("this task needs an answer; send a prompt to resume")
		}
		if time.Now().Before(at) {
			return fmt.Errorf("task waiting until %s", saved.Until)
		}
		p.Text = "The requested time has arrived. Continue the paused task."
		p.Recover = false
	}
	if strings.TrimSpace(p.Text) == "" {
		return errors.New("answer required")
	}
	if p.Task.Profile != "" && saved.Task.Profile != p.Task.Profile {
		return errors.New("cannot change profile while resuming a wait")
	}
	p.Task = saved.Task.WithDefaults(p.Task)
	p.claim = &recoveryClaim{head: s.Session.Head, anchor: event.ID, policy: saved.Policy, budget: saved.Budget, waiting: true}
	return nil
}

// Only applied input advances a wait. Unsent or withdrawn input can be
// recorded between saving the wait and closing the turn.
const waitMetadata = `('plugin_state','plugin_load','plugin_reload','plugin_unload','model_usage',
 'steer_queued','steer_withdrawn','steer_undelivered','agent_report')`

func (st *Store) waitEvent(head string) (Event, error) {
	if head == "" {
		return Event{}, nil
	}
	row := st.db.QueryRow(`WITH RECURSIVE path(id) AS (
		SELECT ? UNION SELECT e.parent_id FROM path JOIN events e ON path.id=e.id
		WHERE e.kind IN `+waitMetadata+`
	) SELECT e.id, e.payload FROM path JOIN events e ON path.id=e.id WHERE e.kind='waiting' LIMIT 1`, head)
	var event Event
	var payload []byte
	err := row.Scan(&event.ID, &payload)
	if errors.Is(err, sql.ErrNoRows) {
		return Event{}, nil
	}
	if err != nil {
		return Event{}, err
	}
	event.Kind, event.Payload = "waiting", payload
	return event, nil
}

func (r *rpc) scheduleWake(sid string, session *rpcSession) {
	if !r.autoResume || r.inputClosed || session.ctx.Err() != nil {
		return
	}
	if session.wake != nil {
		session.wake.Stop()
		session.wake = nil
	}
	current, err := r.readStore().Session(sid)
	if err != nil {
		return
	}
	e, err := r.readStore().waitEvent(current.Head)
	if err != nil || e.Kind != "waiting" {
		return
	}
	at, err := time.Parse(time.RFC3339, wire.Str(wire.ParseExact(e.Payload)["until"]))
	if err != nil {
		return
	}
	const retry = 200 * time.Millisecond
	var timer *time.Timer
	timer = time.AfterFunc(time.Until(at), func() {
		r.dispatchMu.Lock()
		defer r.dispatchMu.Unlock()
		if session.wake != timer || r.inputClosed || session.ctx.Err() != nil || r.sessions[sid] != session || session.turn != nil || len(session.held) != 0 {
			return
		}
		// Another host may still be finishing the turn that saved the wait.
		// Check the original wait under the same lock the new turn will hold.
		unlock, err := r.k.Store.lockSession(sid)
		if errors.Is(err, errSessionLocked) {
			timer.Reset(retry)
			return
		}
		if err != nil {
			return
		}
		defer unlock()
		fresh, err := r.readStore().Session(sid)
		if err != nil || fresh.ParentSession != "" {
			return
		}
		latest, err := r.readStore().waitEvent(fresh.Head)
		if err != nil || latest.ID != e.ID {
			return
		}
		// Don't queue a timer behind a local turn. Retry from the ownership
		// and wait-event checks if that turn has not finished yet.
		request := rpcPrompt{version: r.protocol, recover: true, blocks: []any{wire.Object{"type": "text", "text": ""}}}
		if r.k.promptWait(sid, false) != nil || !r.startPrompt(sid, session, &request) {
			timer.Reset(retry)
		}
	})
	session.wake = timer
}

func (st *Store) Waiting(ctx context.Context) ([]wire.Object, error) {
	rows, err := st.db.QueryContext(ctx, `WITH RECURSIVE heads(sid,id) AS (
 SELECT id,head FROM sessions WHERE head IS NOT NULL AND parent_session IS NULL
 UNION SELECT h.sid,e.parent_id FROM heads h JOIN events e ON h.id=e.id WHERE e.kind IN `+waitMetadata+`
 ) SELECT h.sid,e.payload FROM heads h JOIN events e ON e.id=h.id WHERE e.kind='waiting' ORDER BY e.id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	waits := []wire.Object{}
	for rows.Next() {
		var sid string
		var raw []byte
		if err := rows.Scan(&sid, &raw); err != nil {
			return nil, err
		}
		v := wire.ParseExact(raw)
		waits = append(waits, wire.Object{"sessionId": sid, "until": v["until"], "reason": v["reason"], "questions": v["questions"]})
	}
	return waits, rows.Err()
}
