package ada

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/miantiao-me/ada/src/wire"
	jsonschema "github.com/santhosh-tekuri/jsonschema/v6"
)

type ModelRoutes struct {
	CheckQuota bool     `json:"check_quota"`
	Allowed    []string `json:"allowed"`
	Main       string   `json:"main"`
	Auxiliary  string   `json:"auxiliary"`
	Vision     string   `json:"vision"`
	Decision   string   `json:"decision"`
	Fallback   []string `json:"fallback"`
}

type TaskOptions struct {
	Profile   string          `json:"profile,omitempty"`
	Schema    json.RawMessage `json:"schema,omitempty"`
	MaxTokens int             `json:"max_tokens,omitempty"`
	MaxTools  int             `json:"max_tools,omitempty"`
	TimeoutMS int             `json:"timeout_ms,omitempty"`
	MaxSteps  int             `json:"max_steps,omitempty"`
	BudgetUSD float64         `json:"budget_usd,omitempty"`
}

func tighter[T int | float64](a, b T) T {
	if a == 0 {
		return b
	}
	if b == 0 {
		return a
	}
	return min(a, b)
}

// WithDefaults fills missing task options and preserves the tighter budget.
func (t TaskOptions) WithDefaults(defaults TaskOptions) TaskOptions {
	if t.Profile == "" {
		t.Profile = defaults.Profile
	}
	if len(t.Schema) == 0 {
		t.Schema = defaults.Schema
	}
	t.MaxTokens = tighter(t.MaxTokens, defaults.MaxTokens)
	t.MaxTools = tighter(t.MaxTools, defaults.MaxTools)
	t.MaxSteps = tighter(t.MaxSteps, defaults.MaxSteps)
	t.TimeoutMS = tighter(t.TimeoutMS, defaults.TimeoutMS)
	t.BudgetUSD = tighter(t.BudgetUSD, defaults.BudgetUSD)
	return t
}

func (t TaskOptions) validate() (*jsonschema.Schema, error) {
	if t.TimeoutMS < 0 || int64(t.TimeoutMS) > int64((1<<63-1)/time.Millisecond) || t.MaxTokens < 0 || t.MaxTools < 0 || t.MaxSteps < 0 || t.BudgetUSD < 0 {
		return nil, errors.New("invalid task budget")
	}
	if len(t.Schema) == 0 {
		return nil, nil
	}
	var schema any
	if !wire.ValidJSONDocument(t.Schema) || string(t.Schema) == "null" {
		return nil, errors.New("invalid output schema")
	}
	if err := wire.UnmarshalExact(t.Schema, &schema); err != nil {
		return nil, err
	}
	compiler := jsonschema.NewCompiler()
	// Only in-document references may be resolved, including for SDK-provided schemas.
	compiler.UseLoader(jsonschema.SchemeURLLoader{})
	const resource = "https://ada.invalid/schema"
	if err := compiler.AddResource(resource, schema); err != nil {
		return nil, err
	}
	return compiler.Compile(resource)
}

func checkOutput(schema *jsonschema.Schema, text string) error {
	var v any
	if !wire.ValidJSONDocument([]byte(text)) || wire.UnmarshalExact([]byte(text), &v) != nil {
		return errors.New("expected a JSON document")
	}
	return schema.Validate(v)
}

type taskRun struct {
	reportScope          *Scope
	background           int // Pending root reports, guarded by Kernel.mu.
	options              TaskOptions
	last                 Result
	deadline             time.Time
	tokens, tools, steps int
	cost                 float64
	mu                   sync.Mutex
	phase                string
	waiting, questions   int
	pending              []steeringNote
	interrupt            context.CancelFunc
	sealed               bool
	notify               func(string)
	onSteer              func(string)
}

func (p *Prompt) newTaskRun() *taskRun {
	return &taskRun{phase: "queued", notify: p.OnTask, onSteer: p.OnSteer}
}

func (t *taskRun) transition(phase string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.publishChange(t.phase)
	switch t.phase {
	case "queued":
		if phase != "running" {
			return
		}
	case "running", "waiting_permission", "waiting_input":
		switch phase {
		case "completed", "cancelled", "budget", "failed", "waiting":
			t.sealed = true
		default:
			return
		}
	default:
		return
	}
	t.phase = phase
}

// Release the state lock before calling a client that may steer the task.
func (t *taskRun) publishChange(previous string) {
	phase := t.phase
	t.mu.Unlock()
	if previous != phase && t.notify != nil {
		t.notify(phase)
	}
}

func (t *taskRun) wait(delta int) { t.pendingAction(delta, 0) }
func (t *taskRun) pendingAction(permissions, questions int) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.publishChange(t.phase)
	switch t.phase {
	case "running", "waiting_permission", "waiting_input":
	default:
		return
	}
	t.waiting += permissions
	t.questions += questions
	switch {
	case t.waiting > 0:
		t.phase = "waiting_permission"
	case t.questions > 0:
		t.phase = "waiting_input"
	default:
		t.phase = "running"
	}
}

func (t *taskRun) finish(r Result) {
	if t == nil {
		return
	}
	state := "completed"
	switch {
	case r.Stop == "waiting":
		state = "waiting"
	case r.Stop == "cancelled":
		state = "cancelled"
	case r.Stop == "budget" || r.Stop == "max_steps":
		state = "budget"
	case r.IsError || r.Stop == "refusal":
		state = "failed"
	}
	t.transition(state)
}

// Take pending input and close the last admission window atomically.
func (t *taskRun) take(final bool) []steeringNote {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	var notes, held []steeringNote
	for _, m := range t.pending {
		if m.Follow && !final {
			held = append(held, m)
		} else {
			notes = append(notes, m)
		}
	}
	t.pending = held
	if final && len(notes) == 0 {
		t.sealed = true
	}
	return notes
}

func (t *taskRun) seal() {
	if t != nil {
		t.mu.Lock()
		t.sealed = true
		t.mu.Unlock()
	}
}

func (t *taskRun) hasInput() bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, m := range t.pending {
		if !m.Follow {
			return true
		}
	}
	return false
}

type steeringNote struct {
	ID, Text string
	Follow   bool
}

func (c *recoveryClaim) restoreNote(e Event) {
	v := wire.ParseExact(e.Payload)
	id := wire.Str(v["message_id"])
	if id == "" {
		return
	}
	if e.Kind == "steer_queued" {
		c.notes = append(c.notes, steeringNote{id, wire.Str(v["text"]), v["follow_up"] == true})
		return
	}
	for i, m := range c.notes {
		if m.ID == id {
			c.notes = append(c.notes[:i], c.notes[i+1:]...)
			return
		}
	}
}
func (t *taskRun) restore(notes []steeringNote) {
	if len(notes) > 0 {
		t.mu.Lock()
		t.pending = append(notes, t.pending...)
		t.mu.Unlock()
	}
}
func (t *taskRun) modelContext(ctx context.Context) (context.Context, func()) {
	c, cancel := context.WithCancel(ctx)
	t.mu.Lock()
	t.interrupt = cancel
	t.mu.Unlock()
	return c, func() { t.mu.Lock(); t.interrupt = nil; t.mu.Unlock(); cancel() }
}

// MaxSteerBytes is the size limit for one instruction to a running task.
const MaxSteerBytes = 65536

// ErrNoActiveTask means the session can no longer take input for this turn.
var ErrNoActiveTask = errors.New("session has no active task")

func (k *Kernel) Steer(id, text string) error {
	_, err := k.control(id, "_ada/steer", text, "")
	return err
}
func (k *Kernel) control(id, op, text, key string) (string, error) {
	if op != "_ada/withdraw" && (strings.TrimSpace(text) == "" || len(text) > MaxSteerBytes) {
		return "", errors.New("steering requires 1–65536 bytes of text")
	}
	k.mu.Lock()
	var t *taskRun
	if a := k.sessionActivity[id]; a != nil && k.turns[id] != nil {
		t = a.task
	}
	k.mu.Unlock()
	if t == nil {
		return "", ErrNoActiveTask
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.sealed {
		return "", fmt.Errorf("%w accepting input", ErrNoActiveTask)
	}
	if op == "_ada/withdraw" {
		for i, m := range t.pending {
			if m.ID == key {
				if _, err := k.Store.Append(context.Background(), id, "steer_withdrawn", wire.Object{"message_id": key}, 0, 0, false); err != nil {
					return "", err
				}
				t.pending = slices.Delete(t.pending, i, i+1)
				return key, nil
			}
		}
		return "", errors.New("message already taken or unknown")
	}
	key = NewID("input")
	if _, err := k.Store.Append(context.Background(), id, "steer_queued", wire.Object{"message_id": key, "text": k.Config.Redact(text), "from": "user", "interrupt": op == "_ada/interrupt", "follow_up": op == "_ada/follow_up"}, 0, 0, false); err != nil {
		return "", err
	}
	t.pending = append(t.pending, steeringNote{key, text, op == "_ada/follow_up"})
	if op == "_ada/interrupt" && t.interrupt != nil {
		t.interrupt()
	}
	return key, nil
}

func (k *Kernel) applySteering(ctx context.Context, s Scope, final bool) (bool, error) {
	if s.reportTurn || s.Depth != 0 {
		return false, nil
	}
	notes := s.task.take(final)
	for i, note := range notes {
		contextText, err := k.userPromptHook(ctx, s, note.Text)
		if err != nil {
			s.task.restore(notes[i:])
			return false, err
		}
		text := s.redact(note.Text)
		if _, err := k.Store.Append(ctx, s.Session.ID, "steer", wire.Object{"text": text, "message_id": note.ID, "from": "user", "follow_up": note.Follow}, 0, 0, false); err != nil {
			s.task.restore(notes[i:])
			return false, err
		}
		if err := k.appendHookContext(ctx, s, "user_prompt", contextText); err != nil {
			s.task.restore(notes[i+1:])
			return false, err
		}
		if s.task.onSteer != nil {
			s.task.onSteer(text)
		}
	}
	return len(notes) > 0, nil
}

// EffectiveConfig resolves a profile with the same registry and restrictions used for a turn.
func (k *Kernel) EffectiveConfig(ctx context.Context, cwd string, cfg Config) (Config, []string, error) {
	if cfg.Task.Profile == "" && cfg.resumePolicy == nil {
		return cfg, nil, nil
	}
	s := Scope{Session: Session{CWD: cwd}, Config: cfg, state: &scopeState{tools: map[string]wire.Tool{}}}
	k.loadPlugins(ctx, &s)
	if err := s.applyProfile(cfg.Task.Profile); err != nil {
		return cfg, nil, err
	}
	tools := slices.Clone(s.AllowedTools)
	tools = slices.DeleteFunc(tools, func(name string) bool { return !s.toolAllowed(name) })
	slices.Sort(tools)
	return s.Config, slices.Compact(tools), nil
}

func (s *Scope) applyProfile(name string) error {
	if err := s.configureProfile(name); err != nil {
		return err
	}
	if p := s.Config.resumePolicy; s.Depth == 0 && p != nil {
		p.limitTools(s)
	}
	return nil
}

func (s *Scope) configureProfile(name string) error {
	if name == "" {
		return nil
	}
	for _, a := range s.agentProfiles() {
		if a.Name != name {
			continue
		}
		steps := s.Config.MaxSteps
		s.Config = restrictAgent(a, s.Config)
		s.Config.MaxSteps = tighter(steps, s.Config.MaxSteps)
		s.permissionCeiling = stricterPermissionMode(s.permissionCeiling, a.Mode)
		s.Instructions = a.Prompt
		s.profileName = name
		s.minimalPrompt = a.Minimal
		s.AllowedTools = s.profileTools(a)
		s.denyAgentSpawn = !a.Spawn
		if a.Effort != "" {
			s.Config.Effort = a.Effort
		}
		if a.Model != "" {
			ref, ok := resolveModel(s.Config, a.Model)
			if !ok {
				return fmt.Errorf("unknown profile model %q", a.Model)
			}
			s.Config.Model = ref
		}
		return nil
	}
	return fmt.Errorf("unknown agent profile %q", name)
}

func (t *taskRun) exhausted() bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.spent() || (t.options.MaxTools > 0 && t.tools > t.options.MaxTools)
}

func (t *taskRun) spent() bool {
	return (t.options.MaxTokens > 0 && t.tokens >= t.options.MaxTokens) ||
		(t.options.BudgetUSD > 0 && t.cost >= t.options.BudgetUSD)
}

func (t *taskRun) reserveStep() bool {
	if t == nil {
		return true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.options.MaxSteps > 0 && t.steps >= t.options.MaxSteps {
		return false
	}
	t.steps++
	if t.steps == t.options.MaxSteps {
		t.sealed = true
	}
	return true
}

func (s Scope) reserveTool() bool {
	t := s.task
	if t == nil {
		return true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.spent() {
		return false
	}
	// The last permitted call may still need a model step to summarize its result.
	t.tools++
	return t.options.MaxTools == 0 || t.tools <= t.options.MaxTools
}

func transientFailure(err error) bool {
	if httpErr, ok := errors.AsType[*modelHTTPError](err); ok {
		return httpErr.status == 408 || httpErr.status == 429 || httpErr.status >= 500
	}
	_, network := errors.AsType[networkRequestError](err)
	_, timeout := errors.AsType[modelTimeoutError](err)
	return network || timeout
}

func hasImages(messages []wire.Message) bool {
	for _, m := range messages {
		for _, b := range m.Content {
			if b.Type == "image" || len(b.Images) > 0 {
				return true
			}
		}
	}
	return false
}
