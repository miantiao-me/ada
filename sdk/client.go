// Package sdk runs a local Ada process over ACP v2.
package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type Object = map[string]any
type Tool struct {
	Description string
	InputSchema Object
	Execute     func(context.Context, string, Object) (any, error)
}

type Options struct {
	OnQuestion               func(context.Context, Object) Object
	Binary, CWD, Mode, Model string
	Env                      map[string]string
	NoSave                   bool
	Workspaces               []string
	Tools                    map[string]Tool
	OnPermission             func(context.Context, Object) bool
}

type SessionOptions struct{ CWD, Model string }
type Result struct {
	SessionID, Text, StopReason string
	Usage                       Object
}

type Client struct {
	opts        Options
	cmd         *exec.Cmd
	input       io.WriteCloser
	ctx         context.Context
	stop        context.CancelCauseFunc
	closed      chan struct{}
	writeMu, mu sync.Mutex
	next        int
	calls       map[int]pendingCall
	sessions    map[string]*Session
	listeners   map[int]*inbox
}

type pendingCall struct {
	reply  chan Object
	prompt *inbox
}

type Session struct {
	ID          string
	Interrupted bool
	c           *Client
	stream      *inbox
}

// A slow stream consumer must not prevent the reader from handling approvals.
type inbox struct {
	mu           sync.Mutex
	queue        []Object
	ready        chan struct{}
	acknowledged bool // Prompt updates start at the ACP reply. Guarded by Client.mu.
}

func (q *inbox) push(event Object) {
	q.mu.Lock()
	q.queue = append(q.queue, event)
	q.mu.Unlock()
	select {
	case q.ready <- struct{}{}:
	default:
	}
}

func (q *inbox) drain() []Object {
	q.mu.Lock()
	defer q.mu.Unlock()
	batch := q.queue
	q.queue = nil
	return batch
}

func New(ctx context.Context, o Options) (*Client, error) {
	if o.Binary == "" {
		o.Binary = "ada"
	}
	cwd, err := filepath.Abs(o.CWD)
	if err != nil {
		return nil, err
	}
	o.CWD = cwd
	args := []string{}
	if o.NoSave {
		args = append(args, "--no-save")
	}
	for _, path := range o.Workspaces {
		args = append(args, "--workspace", path)
	}
	var defs []Object
	for name, t := range o.Tools {
		if t.Execute == nil {
			return nil, fmt.Errorf("tool %s needs a handler", name)
		}
		if t.InputSchema == nil {
			t.InputSchema = Object{"type": "object"}
		}
		defs = append(defs, Object{"name": name, "description": t.Description, "inputSchema": t.InputSchema})
	}
	cmd := exec.Command(o.Binary, append(args, "acp")...)
	cmd.Dir = cwd
	cmd.Stderr = os.Stderr
	cmd.Env = cmd.Environ()
	for name, value := range o.Env {
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	cmd.Env = append(cmd.Env, "ADA_NO_UPDATE=1")
	input, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	life, cancel := context.WithCancelCause(context.Background())
	c := &Client{opts: o, cmd: cmd, input: input, ctx: life, stop: cancel, closed: make(chan struct{}), calls: map[int]pendingCall{}, sessions: map[string]*Session{}, listeners: map[int]*inbox{}}
	go c.read(out)
	_, err = c.call(ctx, "initialize", Object{"protocolVersion": 2, "capabilities": Object{}, "_meta": Object{"taskEvents": true, "questions": o.OnQuestion != nil, "tools": defs}})
	if err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

func (c *Client) send(msg Object) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	msg["jsonrpc"] = "2.0"
	return json.NewEncoder(c.input).Encode(msg)
}

func (c *Client) call(ctx context.Context, method string, params Object) (Object, error) {
	return c.callWithStream(ctx, method, params, nil)
}

func (c *Client) callWithStream(ctx context.Context, method string, params Object, prompt *inbox) (Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	reply := make(chan Object, 1)
	c.mu.Lock()
	c.next++
	id := c.next
	c.calls[id] = pendingCall{reply: reply, prompt: prompt}
	c.mu.Unlock()
	defer func() { c.mu.Lock(); delete(c.calls, id); c.mu.Unlock() }()
	if err := c.send(Object{"method": method, "params": params, "id": id}); err != nil {
		return nil, err
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.ctx.Done():
		return nil, context.Cause(c.ctx)
	case frame := <-reply:
		if e, ok := frame["error"].(Object); ok {
			return nil, fmt.Errorf("ada: %v", e["message"])
		}
		result, _ := frame["result"].(Object)
		return result, nil
	}
}

func (c *Client) read(out io.Reader) {
	defer close(c.closed)
	var handlers sync.Map
	decoder := json.NewDecoder(out)
	decoder.UseNumber()
	for {
		var f Object
		if err := decoder.Decode(&f); err != nil {
			c.stop(err)
			break
		}
		method, _ := f["method"].(string)
		p, _ := f["params"].(Object)
		// A reply without an ID cannot be attributed to a pending request.
		if method == "" && f["id"] == nil {
			if problem, ok := f["error"].(Object); ok {
				c.stop(fmt.Errorf("ada: %v", problem["message"]))
			} else {
				c.stop(errors.New("ada: invalid ACP frame"))
			}
			break
		}
		if (method == "session/update" || method == "_ada/task") && p == nil {
			c.stop(errors.New("ada: invalid ACP params"))
			break
		}
		switch method {
		case "":
			n, _ := f["id"].(json.Number)
			id, _ := n.Int64()
			c.mu.Lock()
			call := c.calls[int(id)]
			delete(c.calls, int(id))
			// Accept updates in wire order even if the prompt goroutine has not resumed.
			if call.prompt != nil && f["error"] == nil {
				call.prompt.acknowledged = true
			}
			c.mu.Unlock()
			if call.reply != nil {
				call.reply <- f
			}
		case "_ada/question", "_ada/tool", "session/request_permission":
			id, _ := f["id"].(string)
			ctx, cancel := context.WithCancel(c.ctx)
			handlers.Store(id, cancel)
			go func() {
				defer handlers.Delete(id)
				defer cancel()
				c.handle(ctx, id, method, p)
			}()
		case "$/cancel_request":
			id, _ := p["requestId"].(string)
			if cancel, ok := handlers.Load(id); ok {
				cancel.(context.CancelFunc)()
			}
		case "_ada/task", "session/update":
			sid, _ := p["sessionId"].(string)
			if method == "session/update" {
				p["type"] = "update"
			} else {
				p["type"] = "task"
			}
			c.mu.Lock()
			// Copy before the prompt callback can mutate the original update.
			for _, q := range c.listeners {
				q.push(cloneJSON(p).(Object))
			}
			if s := c.sessions[sid]; method == "session/update" && s != nil && s.stream != nil && s.stream.acknowledged {
				u, _ := p["update"].(Object)
				s.stream.push(u)
			}
			c.mu.Unlock()
		}
	}
	_ = c.input.Close()
	_ = c.cmd.Wait()
}

func cloneJSON(v any) any {
	switch v := v.(type) {
	case Object:
		out := make(Object, len(v))
		for k, elem := range v {
			out[k] = cloneJSON(elem)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, elem := range v {
			out[i] = cloneJSON(elem)
		}
		return out
	default:
		return v
	}
}

func (c *Client) handle(ctx context.Context, id, method string, p Object) {
	var result any
	if method == "_ada/question" {
		if c.opts.OnQuestion != nil {
			// Encode once so an invalid answer still gets a cancellation reply.
			if answer := c.opts.OnQuestion(ctx, p); answer != nil {
				if data, err := json.Marshal(answer); err == nil {
					result = json.RawMessage(data)
				}
			}
		}
		if result == nil {
			result = Object{"cancelled": true}
		}
	} else if method == "session/request_permission" {
		choice := "reject"
		if c.opts.OnPermission != nil && c.opts.OnPermission(ctx, p) {
			choice = "allow"
		}
		result = Object{"outcome": Object{"outcome": "selected", "optionId": choice}}
	} else {
		name, _ := p["name"].(string)
		sid, _ := p["sessionId"].(string)
		args, _ := p["input"].(Object)
		result = Object{"content": "Host tool failed", "isError": true}
		if t, ok := c.opts.Tools[name]; ok {
			value, err := t.Execute(context.WithValue(ctx, executionIDKey{}, p["executionId"]), sid, args)
			if err == nil {
				if text, ok := value.(string); ok {
					result = Object{"content": text}
				} else if data, err := json.Marshal(value); err == nil {
					result = Object{"content": string(data)}
				}
			}
		}
	}
	if ctx.Err() == nil {
		_ = c.send(Object{"id": id, "result": result})
	}
}

// Subscribe delivers events in order on a separate goroutine. Handlers may
// call session methods. Unsubscribe stops delivery after an in-flight handler.
func (c *Client) Subscribe(fn func(Object)) func() {
	ctx, cancel := context.WithCancel(c.ctx)
	q := &inbox{ready: make(chan struct{}, 1)}
	c.mu.Lock()
	c.next++
	key := c.next
	c.listeners[key] = q
	c.mu.Unlock()
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-q.ready:
				for _, event := range q.drain() {
					if ctx.Err() != nil {
						return
					}
					fn(event)
				}
			}
		}
	}()
	return func() {
		cancel()
		c.mu.Lock()
		delete(c.listeners, key)
		c.mu.Unlock()
	}
}

func (c *Client) dir(path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(c.opts.CWD, path)
}

func (c *Client) ListSessions(ctx context.Context, cwd string) ([]Object, error) {
	r, err := c.call(ctx, "session/list", Object{"cwd": c.dir(cwd)})
	if err != nil {
		return nil, err
	}
	rows, _ := r["sessions"].([]any)
	sessions := make([]Object, 0, len(rows))
	for _, v := range rows {
		if o, ok := v.(Object); ok {
			sessions = append(sessions, o)
		}
	}
	return sessions, nil
}

func (c *Client) CreateSession(ctx context.Context, o SessionOptions) (*Session, error) {
	return c.open(ctx, "", o)
}

func (c *Client) ResumeSession(ctx context.Context, id, model string) (*Session, error) {
	if id == "" {
		return nil, errors.New("session ID required")
	}
	return c.open(ctx, id, SessionOptions{Model: model})
}

func (c *Client) open(ctx context.Context, id string, o SessionOptions) (*Session, error) {
	var info Object
	var err error
	s := &Session{c: c, ID: id}
	if id != "" {
		c.mu.Lock()
		if _, exists := c.sessions[id]; exists {
			c.mu.Unlock()
			return nil, errors.New("session already open")
		}
		c.sessions[id] = s
		c.mu.Unlock()
		info, err = c.call(ctx, "session/resume", Object{"sessionId": id})
		if err != nil {
			c.mu.Lock()
			delete(c.sessions, id)
			c.mu.Unlock()
			return nil, err
		}
	} else {
		info, err = c.call(ctx, "session/new", Object{"cwd": c.dir(o.CWD)})
		if err != nil {
			return nil, err
		}
		id, _ = info["sessionId"].(string)
		s.ID = id
		c.mu.Lock()
		c.sessions[id] = s
		c.mu.Unlock()
	}
	meta, _ := info["_meta"].(Object)
	s.Interrupted = meta["interrupted"] == true
	if o.Model == "" {
		o.Model = c.opts.Model
	}
	for _, kv := range [][2]string{{"mode", c.opts.Mode}, {"model", o.Model}} {
		if kv[1] == "" {
			continue
		}
		if _, err = c.call(ctx, "session/set_config_option", Object{"sessionId": id, "configId": kv[0], "value": kv[1]}); err != nil {
			s.Close()
			return nil, err
		}
	}
	return s, nil
}

func (s *Session) request(ctx context.Context, method string, p Object) (Object, error) {
	s.c.mu.Lock()
	open := s.c.sessions[s.ID] == s
	s.c.mu.Unlock()
	if !open {
		return nil, errors.New("session closed")
	}
	p["sessionId"] = s.ID
	return s.c.call(ctx, method, p)
}

type executionIDKey struct{}

func ExecutionID(ctx context.Context) string {
	id, _ := ctx.Value(executionIDKey{}).(string)
	return id
}

func (s *Session) SendInput(ctx context.Context, mode, text string) (string, error) {
	switch mode {
	case "steer", "interrupt", "follow_up":
	default:
		return "", errors.New("unknown input mode")
	}
	r, err := s.request(ctx, "_ada/"+mode, Object{"text": text})
	id, _ := r["messageId"].(string)
	return id, err
}
func (s *Session) Withdraw(ctx context.Context, id string) error {
	_, err := s.request(ctx, "_ada/withdraw", Object{"messageId": id})
	return err
}
func (s *Session) InputStatus(ctx context.Context, id string) (string, error) {
	r, err := s.request(ctx, "_ada/input_status", Object{"messageId": id})
	state, _ := r["state"].(string)
	return state, err
}
func (s *Session) Fork(ctx context.Context, event string, summary bool) (*Session, error) {
	return s.branch(ctx, "_ada/fork", Object{"eventId": event, "summary": summary})
}
func (s *Session) Clone(ctx context.Context) (*Session, error) {
	return s.branch(ctx, "_ada/clone", Object{})
}
func (s *Session) branch(ctx context.Context, method string, p Object) (*Session, error) {
	r, err := s.request(ctx, method, p)
	if err != nil {
		return nil, err
	}
	id, _ := r["sessionId"].(string)
	return s.c.ResumeSession(ctx, id, "")
}
func (s *Session) Steer(ctx context.Context, text string) error {
	_, err := s.SendInput(ctx, "steer", text)
	return err
}

func (s *Session) Export(ctx context.Context, format string) (string, error) {
	r, err := s.request(ctx, "_ada/export", Object{"format": format})
	text, _ := r["text"].(string)
	return text, err
}

func (s *Session) Cancel(ctx context.Context) error {
	s.c.mu.Lock()
	q := s.stream
	s.c.mu.Unlock()
	if q == nil {
		return nil
	}
	_, err := s.request(ctx, "_ada/cancel_tree", Object{})
	if err == nil {
		q.push(Object{"sessionUpdate": "state_update", "state": "idle", "stopReason": "cancelled"})
	}
	return err
}

func (s *Session) Prompt(ctx context.Context, text string, task Object, emit func(Object)) (Result, error) {
	return s.prompt(ctx, text, task, false, emit)
}

func (s *Session) Recover(ctx context.Context, task Object, emit func(Object)) (Result, error) {
	return s.prompt(ctx, "", task, true, emit)
}

func (s *Session) prompt(ctx context.Context, text string, task Object, recoverTask bool, emit func(Object)) (Result, error) {
	result := Result{SessionID: s.ID}
	c := s.c
	c.mu.Lock()
	if s.stream != nil || c.sessions[s.ID] != s {
		c.mu.Unlock()
		return result, errors.New("session closed or busy")
	}
	q := &inbox{ready: make(chan struct{}, 1)}
	s.stream = q
	c.mu.Unlock()
	defer func() {
		if ctx.Err() != nil {
			_ = s.Cancel(context.Background())
		}
		c.mu.Lock()
		s.stream = nil
		c.mu.Unlock()
	}()
	_, err := c.callWithStream(ctx, "session/prompt", Object{"sessionId": s.ID, "prompt": []Object{{"type": "text", "text": text}}, "_meta": Object{"task": task, "recover": recoverTask}}, q)
	if err != nil {
		return result, err
	}
	var body strings.Builder
	for {
		select {
		case <-ctx.Done():
			return result, ctx.Err()
		case <-c.ctx.Done():
			return result, context.Cause(c.ctx)
		case <-q.ready:
			for _, u := range q.drain() {
				var event Object
				switch u["sessionUpdate"] {
				case "agent_message_chunk":
					content, _ := u["content"].(Object)
					part, _ := content["text"].(string)
					body.WriteString(part)
					event = Object{"type": "text", "text": part}
				case "tool_call", "tool_call_update":
					event = Object{"type": "tool", "tool": u}
				case "usage_update":
					result.Usage = Object{"type": "usage", "used": u["used"], "size": u["size"], "cost": u["cost"]}
					event = result.Usage
				case "state_update":
					stop, _ := u["stopReason"].(string)
					bg, _ := u["background"].([]any)
					if u["state"] != "idle" || stop == "" || stop == "end_turn" && len(bg) > 0 {
						continue
					}
					if problem, ok := u["error"].(Object); ok {
						return result, fmt.Errorf("ada: %v", problem["message"])
					}
					result.StopReason = stop
					result.Text = body.String()
					if emit != nil {
						emit(Object{"type": "done", "stopReason": stop})
					}
					return result, nil
				}
				if event != nil && emit != nil {
					emit(event)
				}
			}
		}
	}
}

func (c *Client) Run(ctx context.Context, text string, task Object) (Result, error) {
	s, err := c.CreateSession(ctx, SessionOptions{})
	if err != nil {
		return Result{}, err
	}
	defer s.Close()
	return s.Prompt(ctx, text, task, nil)
}

func (s *Session) Close() error {
	c := s.c
	c.mu.Lock()
	if c.sessions[s.ID] != s {
		c.mu.Unlock()
		return nil
	}
	delete(c.sessions, s.ID)
	if s.stream != nil {
		s.stream.push(Object{"sessionUpdate": "state_update", "state": "idle", "stopReason": "cancelled"})
	}
	c.mu.Unlock()
	_, err := c.call(context.Background(), "session/close", Object{"sessionId": s.ID})
	return err
}

func (c *Client) Close() error {
	c.stop(io.EOF)
	_ = c.input.Close()
	select {
	case <-c.closed:
	case <-time.After(2 * time.Second):
		_ = c.cmd.Process.Kill()
		<-c.closed
	}
	return nil
}
