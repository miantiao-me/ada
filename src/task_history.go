package ada

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"os"
	"slices"
	"strings"

	"github.com/miantiao-me/ada/src/wire"
)

type recoveryClaim struct {
	replay              []wire.Block
	executions          map[string]string
	notes               []steeringNote
	waiting             bool
	budget              taskBudget
	owner, head, anchor string
	policy              taskPolicy
}

type taskPolicy struct {
	Mode       string     `json:"mode"`
	Sandbox    string     `json:"sandbox"`
	Network    bool       `json:"network"`
	Tools      []string   `json:"tools"`
	ToolLimits [][]string `json:"tool_limits,omitempty"`
	DenySpawn  bool       `json:"deny_spawn,omitempty"`
	Roots      []string   `json:"roots,omitempty"`
	MaxSteps   int        `json:"max_steps,omitempty"`
}

// ResumeSettings only restores restrictions from the active branch. A past
// approval must never grant more access than today's workspace settings.
func (store *Store) ResumeSettings(id string, cfg *Config) error {
	e, err := store.latestEventOnHeadPath(id, "user")
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	var saved struct {
		Task   TaskOptions `json:"task_options"`
		Effort string      `json:"session_effort"`
		Fast   *bool       `json:"session_fast"`
		Policy *taskPolicy `json:"task_policy"`
	}
	if !decodeStoredEvent(e.Payload, &saved) {
		return errors.New("cannot read saved task settings")
	}
	if saved.Fast != nil {
		cfg.Fast = saved.Fast
	}
	if saved.Effort != "" {
		cfg.Effort = saved.Effort
	}
	if cfg.Task.Profile == "" {
		cfg.Task.Profile = saved.Task.Profile
	}
	if p := saved.Policy; p != nil {
		cfg.restrictAccess(p.Mode, p.Sandbox, p.Network)
		cfg.resumePolicy = p
	}
	return nil
}

func (s Scope) taskPolicy() taskPolicy {
	return taskPolicy{
		Mode: s.permissionMode(), Sandbox: s.Config.Sandbox, Network: s.Config.Network,
		Tools: s.AllowedTools, ToolLimits: s.toolLimits, DenySpawn: s.denyAgentSpawn, MaxSteps: s.Config.MaxSteps,
		Roots: canonicalFileRoots(s.Session.CWD, s.Config.configuredWriteRoots()),
	}
}

func (p taskPolicy) limitTools(s *Scope) {
	s.denyAgentSpawn = s.denyAgentSpawn || p.DenySpawn
	// All lists must match. Keep glob patterns intact across subsequent resumes.
	for _, tools := range append(slices.Clone(p.ToolLimits), p.Tools) {
		if tools == nil {
			continue
		}
		if s.AllowedTools == nil {
			s.AllowedTools = tools
		} else if !slices.Equal(s.AllowedTools, tools) && !slices.ContainsFunc(s.toolLimits, func(limit []string) bool {
			return slices.Equal(limit, tools)
		}) {
			s.toolLimits = append(s.toolLimits, tools)
		}
	}
}

func (p taskPolicy) restrict(s *Scope, cfg *Config) error {
	if p.Tools != nil && s.AllowedTools != nil && !slices.Equal(s.AllowedTools, p.Tools) {
		return errors.New("cannot recover with a changed tool allowlist")
	}
	p.limitTools(s)
	s.permissionCeiling = stricterPermissionMode(s.permissionCeiling, p.Mode)
	cfg.MaxSteps = tighter(cfg.MaxSteps, p.MaxSteps)
	cfg.Network = cfg.Network && p.Network
	if p.Sandbox == "require" || (p.Sandbox == "on" && cfg.Sandbox == "off") {
		cfg.Sandbox = p.Sandbox
	}
	for _, root := range canonicalFileRoots(s.Session.CWD, cfg.configuredWriteRoots()) {
		if !slices.Contains(p.Roots, root) {
			return errors.New("cannot add writable workspaces during recovery")
		}
	}
	_, err := cfg.sandboxPolicy()
	return err
}

func (k *Kernel) recoveryPoint(id string, events []Event) (*recoveryClaim, error) {
	owners := k.interruptedOwners(id)
	if len(owners) != 1 || len(events) == 0 {
		return nil, errors.New("no unique interrupted task on this branch")
	}
	claim := &recoveryClaim{owner: owners[0], head: events[len(events)-1].ID}
	if err := k.Store.db.QueryRow("SELECT anchor FROM ada_activity WHERE session=? AND owner=?", id, claim.owner).Scan(&claim.anchor); err != nil {
		return nil, err
	}
	// Results can arrive out of order. Index only live calls so completed IDs can be reused.
	pending := map[string]int{}
	var ordered []wire.Block
	claim.executions = map[string]string{}
	found := false
	for _, e := range events {
		if e.ID == claim.anchor {
			found = true
		} else if !found {
			continue
		} else if e.Kind == "user" {
			return nil, errors.New("a later prompt superseded this task")
		}
		var a struct {
			Queued     []steeringNote `json:"queued_input"`
			Budget     *taskBudget
			Content    []wire.Block
			Retry      []wire.Block      `json:"retry_calls"`
			Invalid    map[string]string `json:"invalid_inputs"`
			Executions map[string]string
		}
		switch e.Kind {
		case "tool_result":
			var result struct{ Budget *taskBudget }
			if err := json.Unmarshal(e.Payload, &result); err != nil {
				return nil, err
			}
			if result.Budget != nil {
				claim.budget = *result.Budget
			}
		case "assistant", "user":
			if err := json.Unmarshal(e.Payload, &a); err != nil {
				return nil, err
			}
			if a.Budget != nil {
				claim.budget = *a.Budget
			}
		case "steer_queued", "steer_withdrawn", "steer_undelivered", "steer":
			claim.restoreNote(e)
		}
		switch e.Kind {
		case "assistant", "user":
			if e.Kind == "user" {
				a.Content = a.Retry
				claim.notes = a.Queued
			}
			for _, b := range effectiveContent(a.Content) {
				if b.Type != "tool_use" {
					continue
				}
				if _, active := pending[b.ID]; b.ID == "" || active {
					return nil, errors.New("ambiguous interrupted call")
				}
				if _, bad := a.Invalid[b.ID]; bad {
					b.Name = ""
				}
				b.ExecutionID = a.Executions[b.ID]
				if b.ExecutionID == "" {
					b.ExecutionID = e.ID + "." + b.ID
				}
				pending[b.ID] = len(ordered)
				ordered = append(ordered, b)
			}
		case "tool_result":
			if result, ok := decodeStoredToolResult(e.Payload); ok && !result.Nested {
				if i, active := pending[result.ID]; active {
					ordered[i] = wire.Block{}
					delete(pending, result.ID)
				}
			}
		}
	}
	for _, b := range ordered {
		if b.ID == "" {
			continue
		}
		access := official().byName[b.Name].Access
		if access.Replay != "safe" || access.Writes {
			continue
		}
		claim.replay = append(claim.replay, b)
		claim.executions[b.ID] = b.ExecutionID
		delete(pending, b.ID)
	}
	if !found || len(pending) != 0 {
		return nil, errors.New("cannot resume safely: a tool outcome is unknown; inspect its effects first")
	}
	return claim, nil
}

func (k *Kernel) prepareRecovery(s *Scope, p *Prompt) error {
	events, err := k.Store.Events(s.Session.ID, true)
	if err != nil {
		return err
	}
	claim, err := k.recoveryPoint(s.Session.ID, events)
	if err != nil {
		return err
	}
	for _, event := range events {
		if event.ID != claim.anchor {
			continue
		}
		var saved struct {
			Task   TaskOptions `json:"task_options"`
			Policy taskPolicy  `json:"task_policy"`
		}
		if err := json.Unmarshal(event.Payload, &saved); err != nil {
			return err
		}
		if saved.Task.Profile != "" && p.Task.Profile != "" && saved.Task.Profile != p.Task.Profile {
			return errors.New("cannot change profile during recovery")
		}
		if saved.Policy.Sandbox == "" {
			return errors.New("missing task execution policy")
		}
		claim.policy = saved.Policy
		p.claim = claim
		p.Task = saved.Task.WithDefaults(p.Task)
		return nil
	}
	return errors.New("missing interrupted prompt")
}

type transcriptLine struct {
	ID   string `json:"id"`
	Role string `json:"role"`
	Text string `json:"text"`
}

func transcript(e Event) string {
	p := wire.ParseExact(e.Payload)
	switch e.Kind {
	case "user", "steer", "context":
		return wire.Str(p["text"])
	case "tool_result":
		text := wire.Str(p["content"])
		if dir := wire.Str(p["output_directory"]); dir != "" {
			text += batchDirectoryNote + dir
		}
		return text
	case "agent_report":
		return wire.Str(p["report"])
	case "assistant":
		if text, ok := p["content"].(string); ok {
			return text
		}
		var text strings.Builder
		for _, part := range wire.Arr(p["content"]) {
			b := wire.Obj(part)
			if b["type"] == "text" {
				text.WriteString(wire.Str(b["text"]))
			}
		}
		return text.String()
	}
	return ""
}

func (k *Kernel) searchHistory(s Scope, args wire.Object) ToolResult {
	events, err := k.Store.Events(s.Session.ID, true)
	if err != nil {
		return failure(err)
	}
	query := strings.ToLower(strings.TrimSpace(wire.Str(args["query"])))
	id := wire.Str(args["id"])
	if query == "" && id == "" {
		return failure(errors.New("provide query or id"))
	}
	const maxMatches = 8
	budget := s.previewLimit()
	var matches []transcriptLine
	var positions [maxMatches]int
	for i := len(events) - 1; i >= 0 && len(matches) < maxMatches; i-- {
		e := events[i]
		if id != "" && e.ID != id {
			continue
		}
		text := s.redact(transcript(e))
		if text == "" {
			continue
		}
		at := strings.Index(strings.ToLower(text), query)
		if at < 0 {
			continue
		}
		if id != "" {
			start := max(0, wire.Int(args["offset"]))
			if start >= len(text) {
				break
			}
			return historyPage(e, text, start, budget)
		}
		positions[len(matches)] = at
		matches = append(matches, transcriptLine{e.ID, e.Kind, text})
	}
	// Shrink excerpts around each hit, never the serialized JSON or its event IDs.
	for size := min(3000, budget/max(1, len(matches))); len(matches) > 0; size /= 2 {
		page := slices.Clone(matches)
		for i, hit := range matches {
			start := utf8Cut(hit.Text, max(0, positions[i]-min(500, size/4)))
			end := utf8Cut(hit.Text, start+size)
			page[i].Text = hit.Text[start:end]
		}
		data, _ := json.Marshal(page)
		if len(data) <= budget {
			return ToolResult{Content: string(data)}
		}
		if size <= 32 {
			matches = matches[:len(matches)-1]
			size = 64
		}
	}
	return ToolResult{Content: "[]"}
}

func historyPage(e Event, text string, start, budget int) ToolResult {
	// The offset counts original bytes. Escaping quotes or newlines can enlarge the JSON.
	page := wire.Object{"id": e.ID, "role": e.Kind}
	for size := budget - 128; ; size /= 2 {
		end := start + utf8Cut(text[start:], size)
		page["text"] = strings.ToValidUTF8(text[start:end], "")
		if end < len(text) {
			page["next_offset"] = end
		}
		// Escape '<' before framing so nested untrusted-data tags stay valid JSON.
		content, _ := json.Marshal([]wire.Object{page})
		if len(content) <= budget || size <= 8 {
			return ToolResult{Content: string(content)}
		}
	}
}

func (k *Kernel) ExportSession(id, format string) (string, error) {
	session, err := k.Store.Session(id)
	if err != nil {
		return "", err
	}
	events, err := k.Store.Events(session.ID, true)
	if err != nil {
		return "", err
	}
	lines := []transcriptLine{}
	for _, e := range events {
		if e.Kind != "user" && e.Kind != "steer" && e.Kind != "assistant" {
			continue
		}
		if text := transcript(e); text != "" {
			lines = append(lines, transcriptLine{e.ID, e.Kind, k.Config.Redact(text)})
		}
	}
	var out strings.Builder
	switch format {
	case "json":
		return wire.JSON(lines), nil
	case "html":
		out.WriteString("<!doctype html><meta charset=utf-8><title>Ada</title>")
		for _, line := range lines {
			fmt.Fprintf(&out, "<h2>%s</h2><pre>%s</pre>\n", line.Role, html.EscapeString(line.Text))
		}
	case "", "markdown":
		for _, line := range lines {
			fmt.Fprintf(&out, "## %s\n\n%s\n\n", line.Role, line.Text)
		}
	default:
		return "", errors.New("export format must be markdown, html or json")
	}
	return out.String(), nil
}

type cachedRead struct {
	info   os.FileInfo
	result ToolResult
}

func (s Scope) readFile(ctx context.Context, path, label string, args wire.Object) ToolResult {
	budget := s.previewLimit()
	read := func() ToolResult {
		return s.readPage(ctx, path, label, wire.Int(args["offset"]), wire.Int(args["limit"]), budget)
	}
	if !s.Config.CacheReads || s.state == nil {
		return read()
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return read()
	}
	key := wire.JSON([]any{path, args, budget})
	st := s.state
	st.mu.Lock()
	cached, ok := st.reads[key]
	st.mu.Unlock()
	if ok && os.SameFile(info, cached.info) && info.Size() == cached.info.Size() && info.ModTime() == cached.info.ModTime() && info.Mode() == cached.info.Mode() {
		return cached.result
	}
	result := read()
	if !result.IsError && len(result.Media) == 0 && len(result.Content) <= 32768 {
		st.mu.Lock()
		if st.reads == nil || len(st.reads) >= 32 {
			st.reads = map[string]cachedRead{}
		}
		st.reads[key] = cachedRead{info, result}
		st.mu.Unlock()
	}
	return result
}

func (k *Kernel) appendUserEvent(ctx context.Context, sid string, payload wire.Object, claim *recoveryClaim) (Event, error) {
	if claim == nil {
		return k.Store.Append(ctx, sid, "user", payload, 0, 0, false)
	}
	owner, err := k.activityOwner()
	if err != nil {
		return Event{}, err
	}
	return k.Store.appendChecked(ctx, sid, "user", payload, 0, 0, false, claim, owner)
}
