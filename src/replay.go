package ada

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/miantiao-me/ada/src/wire"
)

type replayReply struct {
	response wire.Response
	tools    map[string]ToolResult
	children map[string]string
}

type replayReport struct {
	afterCalls int
	child      string
	payload    wire.Object
	delivery   *replayAgentReport
}

type replayAgentReport struct {
	ready  chan struct{}
	report queuedAgentReport
}

type replayTrack struct {
	replies         []replayReply
	reports         []replayReport
	next, delivered int
	spawnedChildren map[string]string
}

type replayRecording struct {
	sessionID     string
	path          []Event
	parentSession string
	spawnCall     string
}

type replayState struct {
	mu      sync.Mutex
	tracks  map[string]*replayTrack
	bound   map[string]*replayTrack
	model   string
	deep    bool
	hashes  [][sha256.Size]byte
	total   int
	largest int
	system  int
	blocked int
	compact int
	err     error
}

func (st *replayState) bind(session string, recording *replayTrack) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.bound[session] = recording
}

func trackReplay(id string, path []Event) *replayTrack {
	track := &replayTrack{}
	for _, e := range path {
		// A fork inherits its parent's context. Only its own model calls answer this track.
		if e.Session != id {
			continue
		}
		switch e.Kind {
		case "assistant":
			reply := replayReply{tools: map[string]ToolResult{}, children: map[string]string{}}
			// Keep the call's slot even when its reply is unreadable, so later calls stay aligned.
			reply.response = recordedReplayResponse(e.Payload)
			track.replies = append(track.replies, reply)
		case "tool_result":
			if len(track.replies) == 0 {
				continue
			}
			payload, ok := decodeStoredToolResult(e.Payload)
			if !ok || payload.ID == "" || payload.Nested {
				continue
			}
			payload.replayed = true
			_, payload.Media = payload.message().ToolResultContent()
			reply := &track.replies[len(track.replies)-1]
			reply.tools[payload.ID] = payload.ToolResult
			if payload.Child != "" {
				reply.children[payload.ID] = payload.Child
			}
		case "agent_spawn":
			if len(track.replies) != 0 {
				v := wire.ParseExact(e.Payload)
				if call, child := wire.Str(v["call_id"]), wire.Str(v["child"]); call != "" && child != "" {
					track.replies[len(track.replies)-1].children[call] = child
				}
			}
		case "agent_report":
			payload := wire.ParseExact(e.Payload)
			child := cmp.Or(wire.Str(payload["agent_id"]), wire.Str(payload["child"]))
			track.reports = append(track.reports, replayReport{afterCalls: len(track.replies), child: child, payload: payload})
		}
	}
	return track
}

func recordedReplayResponse(payload []byte) wire.Response {
	fields := configObject(payload)
	return wire.Response{
		ID:           configString(fields["id"]),
		Model:        configString(fields["model"]),
		Source:       configString(fields["src"]),
		Stop:         configString(fields["stop_reason"]),
		OutputTokens: int(configInt(fields["tokens_out"], 0)),
		// The recorded results already include tool argument parse failures.
		Content: decodeStoredBlocks(fields["content"]),
	}
}

func (st *replayState) complete(ctx context.Context, req wire.Request, size int) (wire.Response, error) {
	if err := ctx.Err(); err != nil {
		return wire.Response{}, err
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if req.Compaction {
		st.compact++
		return wire.Response{
			Content: []wire.Block{{Type: "text", Text: "[replay: synthetic compaction summary]"}},
			Stop:    "end_turn",
		}, nil
	}
	messages := req.ReplayMessages
	if messages == nil {
		// Give typed messages the same JSON key order as hook results.
		_ = wire.UnmarshalExact([]byte(wire.JSON(req.Messages)), &messages)
	}
	st.hashes = append(st.hashes, sha256.Sum256([]byte(wire.JSON(messages))))
	st.total += size
	st.largest = max(st.largest, size)
	st.system = max(st.system, len(req.System))
	track := st.bound[req.Session]
	if track == nil || track.next >= len(track.replies) {
		err := errors.New("replay: the variant made more model calls than were recorded")
		if st.err == nil {
			st.err = err
		}
		return wire.Response{}, err
	}
	res := track.replies[track.next].response
	track.next++
	res.Content = slices.Clone(res.Content)
	res.InputTokens = size / 4
	return res, nil
}

func (st *replayState) tool(session, id string) (ToolResult, string, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	track := st.bound[session]
	if track == nil || track.next == 0 {
		return ToolResult{}, "", false
	}
	reply := track.replies[track.next-1]
	result, ok := reply.tools[id]
	return result, cmp.Or(reply.children[id], track.spawnedChildren[id]), ok
}

func (st *replayState) dueReports(id string, consume bool) []replayReport {
	st.mu.Lock()
	defer st.mu.Unlock()
	track := st.bound[id]
	if track == nil || (st.deep && !consume && track.next == len(track.replies)) {
		return nil
	}
	start := track.delivered
	end := start
	for end < len(track.reports) && track.reports[end].afterCalls <= track.next {
		end++
	}
	if consume {
		track.delivered = end
	}
	reports := track.reports[start:end]
	if !st.deep {
		return reports
	}
	var scheduled []replayReport
	for _, report := range reports {
		if report.delivery != nil {
			scheduled = append(scheduled, report)
		}
	}
	return scheduled
}

func (st *replayState) scheduleAgentReport(parent, recordedChild string) (delivery *replayAgentReport, due bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	track := st.bound[parent]
	if track != nil {
		for i := track.delivered; i < len(track.reports); i++ {
			r := &track.reports[i]
			if r.child == recordedChild {
				r.delivery = &replayAgentReport{ready: make(chan struct{})}
				return r.delivery, r.afterCalls <= track.next
			}
		}
	}
	return nil, false
}

func (k *Kernel) replayTool(ctx context.Context, s Scope, b wire.Block, denied ToolResult, blocked bool) ToolResult {
	st := k.llm.replay
	if blocked {
		st.mu.Lock()
		st.blocked++
		st.mu.Unlock()
		return denied
	}
	if s.nested {
		return failure(errors.New("replay: inner tool calls are not re-executed"))
	}
	if st.deep && b.Name == "agent" {
		if !s.toolAllowed(b.Name) {
			return unavailableTool(b.Name, s.Session.Agent)
		}
		if b.Input == nil {
			return toolRejected("tool input must be a JSON object")
		}
		return k.dispatch(ctx, s, b)
	}
	result, _, found := st.tool(s.Session.ID, b.ID)
	if !found {
		return toolRejected("replay: no recorded result for this call")
	}
	return result
}

func (k *Kernel) recordReplayChildren(ctx context.Context, sessionID string, recordings *[]replayRecording) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	children, err := k.Store.Children(sessionID)
	if err != nil {
		return err
	}
	for _, child := range children {
		branch, err := k.Store.eventPath(child.Head)
		if err != nil {
			return err
		}
		recording := replayRecording{sessionID: child.ID, path: branch, parentSession: sessionID}
		// A rewind can leave the child's spawn event on an archived branch.
		if child.SpawnEvent != "" {
			spawn, err := k.Store.ResolveEvent(child.SpawnEvent)
			if err != nil && !errors.Is(err, ErrNotFound) {
				return err
			}
			if err == nil && spawn.ID == child.SpawnEvent && spawn.Session == sessionID && spawn.Kind == "agent_spawn" {
				recording.spawnCall = wire.Str(wire.ParseExact(spawn.Payload)["call_id"])
			}
		}
		*recordings = append(*recordings, recording)
		if err := k.recordReplayChildren(ctx, child.ID, recordings); err != nil {
			return err
		}
	}
	return nil
}

func (k *Kernel) runReplay(ctx context.Context, recordings []replayRecording, plugins []string, deep bool) (*replayState, error) {
	st := &replayState{tracks: map[string]*replayTrack{}, bound: map[string]*replayTrack{}, model: k.Config.Model, deep: deep}
	for _, recording := range recordings {
		st.tracks[recording.sessionID] = trackReplay(recording.sessionID, recording.path)
		if parent := st.tracks[recording.parentSession]; parent != nil && recording.spawnCall != "" {
			if parent.spawnedChildren == nil {
				parent.spawnedChildren = make(map[string]string)
			}
			parent.spawnedChildren[recording.spawnCall] = recording.sessionID
		}
	}
	cfg := k.Config
	cfg.PermissionMode = "auto"
	cfg.Titles = false
	variant, err := openKernel(k.CWD, ":memory:", cfg, &LLM{replay: st}, OpenOptions{})
	if err != nil {
		return st, err
	}
	defer variant.Close()
	defer context.AfterFunc(ctx, variant.stop)()
	variant.PluginPaths = plugins
	variant.DisablePlugins = k.DisablePlugins
	root, err := variant.NewSession("")
	if err != nil {
		return st, err
	}
	recording := recordings[0]
	st.bind(root.ID, st.tracks[recording.sessionID])
	path := recording.path
	for i, e := range path {
		// A fork can inherit the prompt that led to its creation.
		if e.Session != recording.sessionID && e.Kind != "user" {
			continue
		}
		var prompt Prompt
		reportTurn := false
		switch e.Kind {
		case "user":
			var payload wire.Object
			if !decodeStoredEvent(e.Payload, &payload) || payload == nil {
				continue
			}
			prompt.Text, prompt.Blocks = wire.Str(payload["text"]), promptAttachments(payload)
			prompt.command = wire.Str(payload["command"])
			if strings.HasPrefix(prompt.command, "/mcp__") {
				for _, following := range path[i+1:] {
					if following.Session != e.Session {
						continue
					}
					if following.Kind == "user" || following.Kind == "assistant" {
						break
					}
					if following.Kind == "context" {
						data := wire.ParseExact(following.Payload)
						if data["source"] == "mcp_prompt" {
							prompt.mcpContext = data
							break
						}
					}
				}
			}
		case "agent_report":
			reportTurn = !deep && i+1 < len(path) && path[i+1].Kind == "assistant" && len(st.dueReports(root.ID, false)) > 0
			if !reportTurn {
				continue
			}
		default:
			continue
		}
		finished, err := variant.start(ctx, variant.Store, root.ID, prompt, reportTurn)
		if err != nil {
			return st, err
		}
		result := <-finished
		variant.waitIdle(ctx, root.ID)
		if result.IsError {
			return st, errors.New(result.Error)
		}
		if err := ctx.Err(); err != nil {
			return st, err
		}
	}
	variant.wg.Wait()
	return st, cmp.Or(ctx.Err(), st.err)
}

func replayLabel(paths []string) string {
	names := make([]string, 0, len(paths))
	for _, path := range paths {
		if path != "" {
			path = filepath.Base(path)
		}
		names = append(names, path)
	}
	if len(names) == 0 {
		return "no plugins"
	}
	return strings.Join(names, "+")
}

func firstReplayDivergence(a, b [][sha256.Size]byte) int {
	for i := range a[:min(len(a), len(b))] {
		if a[i] != b[i] {
			return i + 1
		}
	}
	if len(a) != len(b) {
		return min(len(a), len(b)) + 1
	}
	return 0
}

// ReplayError reports failed variants after their comparison table has been written.
type ReplayError struct {
	cause   error
	Details []string
}

func (e *ReplayError) Error() string { return e.cause.Error() }
func (e *ReplayError) Unwrap() error { return e.cause }

// ErrReplayNoUserTurns means the selected branch has no prompt to replay.
var ErrReplayNoUserTurns = errors.New("the session has no user turns on its current branch")

func (k *Kernel) Replay(ctx context.Context, id string, variantA, variantB []string, deep bool, out io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if id == "" {
		recent, err := k.Store.List("", "", 1)
		if err != nil {
			return err
		}
		if len(recent) == 0 {
			return errors.New("no such session")
		}
		id = recent[0].ID
	}
	session, err := k.Store.Session(id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return errors.New("no such session")
		}
		return err
	}
	path, err := k.Store.eventPath(session.Head)
	if err != nil {
		return err
	}
	users, assistants, tokens := 0, 0, 0
	for _, e := range path {
		switch e.Kind {
		case "user":
			users++
		case "assistant":
			assistants++
			tokens += e.TokensIn
		}
	}
	if users == 0 {
		return ErrReplayNoUserTurns
	}
	// Both variants compare against the same recordings even if live sessions advance.
	recordings := []replayRecording{{sessionID: session.ID, path: path}}
	if deep {
		if err := k.recordReplayChildren(ctx, session.ID, &recordings); err != nil {
			return err
		}
	}

	word := func(noun string, count int) string {
		if count == 1 {
			return noun
		}
		return noun + "s"
	}
	if _, err := fmt.Fprintf(out, "replaying %s: %d user %s, %d model calls on the recorded branch\n",
		session.ID, users, word("turn", users), assistants); err != nil {
		return err
	}
	if deep {
		n := len(recordings) - 1
		if _, err := fmt.Fprintf(out, "deep: sub-agents re-run from their %d recorded %s\n", n, word("session", n)); err != nil {
			return err
		}
	}
	if len(variantA) == 0 {
		variantA = k.PluginPaths
	}
	plugins := [][]string{variantA}
	labels := []string{replayLabel(variantA)}
	if variantB != nil {
		plugins = append(plugins, variantB)
		labels = append(labels, replayLabel(variantB))
	} else if len(variantA) == 0 {
		labels[0] = "configured plugins"
	}

	states := make([]*replayState, 0, len(plugins))
	problems := make([]error, 0, len(plugins))
	for _, files := range plugins {
		if err := ctx.Err(); err != nil {
			return err
		}
		state, err := k.runReplay(ctx, recordings, files, deep)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		state.tracks, state.bound = nil, nil
		states = append(states, state)
		problems = append(problems, err)
	}
	fmt.Fprintln(out)
	fmt.Fprintf(out, "%-26s", "")
	for _, label := range labels {
		fmt.Fprintf(out, "  %-24s", firstLine(label, 24))
	}
	fmt.Fprintln(out)
	rows := []struct {
		label string
		value func(*replayState) int
	}{
		{"model calls", func(s *replayState) int { return len(s.hashes) }},
		{"context sent (≈tokens)", func(s *replayState) int { return s.total / 4 }},
		{"largest request (≈tok)", func(s *replayState) int { return s.largest / 4 }},
		{"system prompt (≈tokens)", func(s *replayState) int { return s.system / 4 }},
		{"tool calls blocked", func(s *replayState) int { return s.blocked }},
		{"compactions", func(s *replayState) int { return s.compact }},
	}
	for _, row := range rows {
		fmt.Fprintf(out, "%-26s", row.label)
		for _, state := range states {
			fmt.Fprintf(out, "  %-24s", strconv.Itoa(row.value(state)))
		}
		fmt.Fprintln(out)
	}
	fmt.Fprintf(out, "%-26s", "status")
	for _, err := range problems {
		status := "ok"
		if err != nil {
			status = firstLine(err.Error(), 24)
		}
		fmt.Fprintf(out, "  %-24s", status)
	}
	fmt.Fprintln(out)
	if tokens > 0 {
		fmt.Fprintf(out, "%-26s  %d (from usage on the recorded branch)\n", "recorded input tokens", tokens)
	}
	if len(states) == 2 {
		if call := firstReplayDivergence(states[0].hashes, states[1].hashes); call != 0 {
			fmt.Fprintf(out, "\nfirst divergence: model call #%d (the two variants sent different context from there on)\n", call)
		} else {
			fmt.Fprintln(out, "\ncontexts identical at every model call")
		}
	}
	if err := errors.Join(problems...); err != nil {
		report := &ReplayError{cause: err}
		for i, problem := range problems {
			if problem != nil && firstLine(problem.Error(), 24) != problem.Error() {
				report.Details = append(report.Details, labels[i]+": "+problem.Error())
			}
		}
		return report
	}
	return nil
}
