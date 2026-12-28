package ada

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

func TestTerminalAgentsListsTheEntireSession(t *testing.T) {
	k, dir := mockKernel(t, "")
	root := Session{ID: "s_root_fixture", CWD: dir}
	cp := Checkpoint{Format: "ada-checkpoint", Version: checkpointVersion, Session: CheckpointSession{Session: root}}
	var want []string
	for i := range 1001 {
		id := fmt.Sprintf("s_%024x", i+1)
		want = append(want, id)
		cp.Children = append(cp.Children, CheckpointSession{Session: Session{
			ID: id, CWD: dir, ParentSession: root.ID, Agent: "explore",
		}})
	}
	if _, err := k.Store.Import(t.Context(), cp); err != nil {
		t.Fatal(err)
	}
	var output strings.Builder
	if err := k.DescribeTerminalSession(t.Context(), root.ID, "agents", &output); err != nil {
		t.Fatal(err)
	}
	_, children, ok := strings.Cut(output.String(), "this session's sub-agents:\n")
	if !ok {
		t.Fatal("missing child session list")
	}
	var ids []string
	for line := range strings.SplitSeq(strings.TrimSpace(children), "\n") {
		if fields := strings.Fields(line); len(fields) > 0 {
			ids = append(ids, fields[0])
		}
	}
	if !slices.Equal(ids, want) {
		t.Fatalf("got %d child sessions in the listing, want %d in order", len(ids), len(want))
	}
}

func TestLastReportSkipsUnreadableAssistantEvents(t *testing.T) {
	k, _ := mockKernel(t, "")
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	appendAssistant := func(text string) Event {
		t.Helper()
		content := []wire.Object{{"type": "text", "text": text}}
		event, err := k.Store.Append(t.Context(), session.ID, "assistant", wire.Object{"content": content}, 0, 0, false)
		if err != nil {
			t.Fatal(err)
		}
		return event
	}
	appendAssistant("Earlier reply. 😀")
	for _, payload := range []string{
		`{"content":[{"type":"text","text":"Unreadable reply."}],"detail":"\ud800"}`,
		`{"content":[],"\u0063ontent":[{"type":"text","text":"Duplicate reply."}]}`,
		"{\"content\":[{\"type\":\"text\",\"text\":\"Invalid byte \xff\"}]}",
	} {
		event := appendAssistant("Placeholder")
		if _, err := k.Store.db.ExecContext(t.Context(), "UPDATE events SET payload=? WHERE id=?", []byte(payload), event.ID); err != nil {
			t.Fatal(err)
		}
		appendAssistant(" \t\n")
		if got := k.LastReport(session.ID); got != "Earlier reply. 😀" {
			t.Fatalf("last report after %q = %q, want the latest readable reply", payload, got)
		}
	}
}

func TestTurnCostBudgetMatchesWorkAlreadyDone(t *testing.T) {
	type answer struct {
		model, tool string
		cost        float64
	}
	for _, tc := range []struct {
		name, stop   string
		maxSteps     int
		steps        int
		cost         float64
		answers      []answer
		childStopped bool
		warning      string
	}{
		{"warn before the next model call", "end_turn", 3, 2, .90,
			[]answer{{"root", "read", .85}, {"root", "", .05}}, false, "Cost budget: $0.85 of $1.00 used"},
		{"parent and child share the cost limit", "budget", 5, 2, 1.05,
			[]answer{{"root", "agent", .70}, {"child", "read", .35}}, true, ""},
		{"child stops before its first model call", "budget", 5, 2, 1.20,
			[]answer{{"root", "agent", 1.20}}, true, ""},
		{"cost limit takes precedence over step limit", "budget", 1, 1, 1.20,
			[]answer{{"root", "read", 1.20}}, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			answers := make(chan answer, len(tc.answers))
			requests := make(chan wire.Object, len(tc.answers))
			for _, a := range tc.answers {
				answers <- a
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request wire.Object
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				var a answer
				select {
				case a = <-answers:
				default:
					t.Errorf("unexpected model request for %v", request["model"])
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if request["model"] != a.model {
					t.Errorf("model = %v, want %s", request["model"], a.model)
				}
				requests <- request
				message := wire.Object{"content": "Finished the fixture."}
				stop := "stop"
				if a.tool != "" {
					input := wire.Object{"path": "note.txt"}
					if a.tool == "agent" {
						input = wire.Object{"profile": "budget-child", "task": "Read the local fixture."}
					}
					message = wire.Object{"tool_calls": []wire.Object{{
						"id": "fixture", "function": wire.Object{"name": a.tool, "arguments": wire.JSON(input)},
					}}}
					stop = "tool_calls"
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(wire.Object{
					"model": a.model, "choices": []wire.Object{{"message": message, "finish_reason": stop}},
					"usage": wire.Object{"prompt_tokens": 10, "completion_tokens": 10, "cost": a.cost},
				})
			}))
			defer server.Close()
			k, dir := mockKernel(t, "", func(c *Config) {
				c.Model, c.Titles, c.PermissionMode = "fixture/root", false, "yolo"
				c.BudgetUSD, c.MaxSteps = 1, tc.maxSteps
				c.Skills.Shared = new(false)
				c.Providers = map[string]Provider{"fixture": {API: "openai-completions", BaseURL: server.URL}}
			})
			profiles := filepath.Join(dir, ".ada", "agents")
			if err := os.MkdirAll(profiles, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(profiles, "budget-child.md"), []byte("---\ndescription: Budget fixture\nmodel: fixture/child\n---\nRead the file.\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "note.txt"), []byte("Fixture"), 0600); err != nil {
				t.Fatal(err)
			}
			session, err := k.NewSession("")
			if err != nil {
				t.Fatal(err)
			}
			childEnd := make(chan Update, 1)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			r, err := k.Prompt(ctx, session.ID, Prompt{Text: "Run the budget fixture.", Emit: func(u Update) {
				if u.Kind == "agent_end" {
					childEnd <- u
				}
			}})
			if r.Stop != tc.stop || r.Steps != tc.steps || math.Abs(r.Cost-tc.cost) > 1e-9 || (err != nil) != (tc.stop == "budget") {
				t.Fatalf("unexpected result: %+v, %v", r, err)
			}
			if len(requests) != len(tc.answers) {
				t.Fatalf("sent %d requests, want %d", len(requests), len(tc.answers))
			}
			if tc.childStopped {
				select {
				case u := <-childEnd:
					if u.Text != "budget" || !u.IsError {
						t.Fatalf("child closed with %+v", u)
					}
				default:
					t.Fatal("missing agent_end update")
				}
			}
			if tc.warning != "" {
				<-requests
				next := <-requests
				if !strings.Contains(wire.JSON(next["messages"]), tc.warning) {
					t.Fatalf("the next request did not include %q", tc.warning)
				}
			}
		})
	}
}

func TestAgentWorktreeGitSeparatesOutputAndDiagnostics(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Git wrapper fixture uses a POSIX shell")
	}
	dir := t.TempDir()
	const script = `#!/bin/sh
printf 'Local Git notice\n' >&2
if [ "$1" = 'status' ]; then exit 2; fi
printf 'Fixture repository\n'
`
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	env := environment{"PATH": dir}
	out, err := env.worktreeGit(t.Context(), dir, "rev-parse")
	if err != nil || out != "Fixture repository" {
		t.Fatalf("Git result = %q, error = %v", out, err)
	}
	_, err = env.worktreeGit(t.Context(), dir, "status")
	if err == nil || !strings.Contains(err.Error(), "Local Git notice") {
		t.Errorf("Git failure lost its diagnostic: %v", err)
	}
}

func TestAgentWorktreeLifecycle(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required")
	}
	k, dir := mockKernel(t, `{"tool":"agent","input":{"task":"Read the checkout.","isolation":"worktree"}}
{"agent":"general","text":"Inspected."}
{"text":"Done."}
`)
	ctx := context.Background()
	git := func(dir string, args ...string) string {
		t.Helper()
		out, err := environment(nil).worktreeGit(ctx, dir, args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	repo := filepath.Join(dir, "project")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	git(repo, "init", "-q")
	write := func(dir, name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(dir, message string) {
		t.Helper()
		git(dir, "add", ".")
		git(dir, "-c", "user.name=test", "-c", "user.email=test@example.invalid", "commit", "-qm", message)
	}
	write(repo, ".gitignore", "local.txt\n")
	write(repo, "tracked.txt", "base\n")
	commit(repo, "initial")

	s, err := k.NewSession(repo)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := k.Prompt(ctx, s.ID, Prompt{Mode: "yolo", Text: "Review"}); err != nil || r.Text != "Done." {
		t.Fatalf("%#v: %v", r, err)
	}
	children, err := k.Store.List("", s.ID, 10)
	if err != nil || len(children) != 1 {
		t.Fatalf("children: %#v: %v", children, err)
	}
	child := children[0]
	spawn, err := k.Store.ResolveEvent(child.SpawnEvent)
	if err != nil || spawn.Kind != "agent_spawn" || spawn.Session != s.ID {
		t.Fatalf("spawn: %#v: %v", spawn, err)
	}
	info := wire.Parse(string(spawn.Payload))
	if _, hasBase := info["worktree_base"]; filepath.Base(child.CWD) != child.ID || info["child"] != child.ID || info["worktree"] != child.CWD || hasBase {
		t.Fatalf("child: %#v, spawn: %#v", child, info)
	}
	if _, err := os.Stat(child.CWD); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("untouched worktree still exists: %v", err)
	}
	if branch := git(repo, "branch", "--list", "ada/"+child.ID); branch != "" {
		t.Fatalf("untouched worktree branch still exists: %s", branch)
	}

	w, err := environment(nil).makeAgentWorktree(ctx, repo, NewID("s"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = environment(nil).worktreeGit(ctx, repo, "worktree", "remove", "--force", w.path)
	})
	retained := "[worktree " + w.path + " (branch ada/" + w.id + ")]"
	write(w.path, "draft.txt", "untracked work\n")
	if summary := w.summary(ctx); summary != retained {
		t.Fatalf("untracked worktree report: %q, want %q", summary, retained)
	}
	if err := os.Remove(filepath.Join(w.path, "draft.txt")); err != nil {
		t.Fatal(err)
	}
	write(w.path, "local.txt", "keep local data\n")
	if summary := w.summary(ctx); summary != retained {
		t.Fatalf("worktree with ignored files: %q, want %q", summary, retained)
	}
	if b, err := os.ReadFile(filepath.Join(w.path, "local.txt")); err != nil || string(b) != "keep local data\n" {
		t.Fatalf("ignored file: %q: %v", b, err)
	}
	write(w.path, "tracked.txt", "changed\n")
	commit(w.path, "child change")
	summary := w.summary(ctx)
	if !strings.Contains(summary, "child change") || !strings.Contains(summary, "tracked.txt") {
		t.Fatalf("commit or diffstat missing: %s", summary)
	}
}

func TestBackgroundAgentProfileDeliversReport(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"agent","input":{"profile":"survey","task":"Check the workspace."}}
{"text":"Launch acknowledged.","delay_ms":150}
{"agent":"survey","tool":"write","input":{"path":"survey.txt","content":"changed"}}
{"agent":"survey","text":"Report: all clear.","delay_ms":50}
{"text":"Survey complete."}
`)
	profiles := filepath.Join(dir, ".ada", "agents")
	if err := os.MkdirAll(profiles, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profiles, "survey.md"), []byte("---\ndescription: Survey the workspace\nbackground: true\n---\nCheck the workspace.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "survey.txt")
	if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	k.llm.record = filepath.Join(dir, "requests.jsonl")
	s, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	if r, err := k.Prompt(t.Context(), s.ID, Prompt{Mode: "yolo", Text: "Run a survey"}); err != nil || r.Text != "Survey complete." {
		t.Fatalf("%#v: %v", r, err)
	}
	events, err := k.Store.Events(s.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	acknowledged, childID, delivered := "", "", false
	for _, e := range events {
		if e.Kind == "tool_result" {
			payload := wire.Parse(string(e.Payload))
			if payload["name"] == "agent" {
				usage := wire.Obj(payload["usage"])
				if usage == nil || len(usage) != 0 || payload["background"] != nil {
					t.Fatalf("unexpected background agent acknowledgement: %v", payload)
				}
				acknowledged = e.ID
				childID = wire.Str(payload["child"])
			}
		}
		if e.Kind == "agent_report" {
			if acknowledged == "" || delivered {
				t.Fatal("expected one report after the acknowledgement")
			}
			payload := wire.Parse(string(e.Payload))
			if childID == "" || payload["agent_id"] != childID || payload["child"] != nil || payload["child_range"] != nil {
				t.Fatalf("unexpected background agent report: %v", payload)
			}
			delivered = true
		}
	}
	log, err := os.ReadFile(k.llm.record)
	if err != nil || !delivered || !strings.Contains(string(log), "Report: all clear.") {
		t.Fatalf("background report did not reach the parent model: %v", err)
	}
	rewind := func(head, content string, restored int) {
		t.Helper()
		r, err := k.Rewind(s.ID, head, true, false)
		if err != nil || len(r.Restored) != restored || len(r.Conflicts)+len(r.Failed) != 0 {
			t.Fatalf("rewind past background agent to %s: %+v, %v", head, r, err)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != content {
			t.Fatalf("file after rewind to %s = %q, %v, want %q", head, data, err, content)
		}
	}
	rewind(acknowledged, "changed", 0)
	rewind(events[0].ID, "original", 1)
	rewind(events[len(events)-1].ID, "changed", 1)

	children, err := k.Store.Children(s.ID)
	if err != nil || len(children) != 1 {
		t.Fatalf("children = %+v, %v", children, err)
	}
	appendResult := func(id string, payload wire.Object) string {
		t.Helper()
		e, err := k.Store.Append(t.Context(), id, "tool_result", payload, 0, 0, false)
		if err != nil {
			t.Fatal(err)
		}
		return e.ID
	}
	appendResult(s.ID, wire.Object{"files": storedFilesFixture(t, k.Store, s.CWD, Change{Path: path, Before: []byte("changed"), After: []byte("parent edit"), Existed: true})})
	child := children[0]
	childHead := appendResult(child.ID, wire.Object{"files": storedFilesFixture(t, k.Store, s.CWD, Change{Path: path, Before: []byte("parent edit"), After: []byte("follow-up"), Existed: true})})
	head := appendResult(s.ID, wire.Object{"child": child.ID, "child_range": wire.Object{"start": child.Head, "head": childHead}})
	if err := os.WriteFile(path, []byte("follow-up"), 0600); err != nil {
		t.Fatal(err)
	}
	rewind(events[0].ID, "original", 1)
	rewind(head, "follow-up", 1)
}

func TestParallelBackgroundReportsFollowSpawnOrder(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required")
	}
	k, dir := mockKernel(t, `{"tools":[{"name":"agent","input":{"description":"First launched","task":"Run in a worktree.","background":true,"isolation":"worktree"}},{"name":"agent","input":{"description":"Second launched","task":"Run in the current workspace.","profile":"explore","background":true}}]}
{"text":"Parent waits"}
{"agent":"general","text":"First report"}
{"agent":"explore","text":"Fast report"}
{"text":"Both reports received."}
`, func(c *Config) {
		c.Titles = false
		c.SubagentParallel = 2
	})
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	repo := filepath.Join(dir, "project")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-q"},
		{"-c", "user.name=Agili", "-c", "user.email=git@agili.app", "commit", "--allow-empty", "-qm", "test fixture"},
	} {
		if _, err := environment(nil).worktreeGit(ctx, repo, args...); err != nil {
			t.Fatal(err)
		}
	}
	session, err := k.NewSession(repo)
	if err != nil {
		t.Fatal(err)
	}
	parentReady, releaseParent := make(chan struct{}), make(chan struct{})
	releaseFirst, releaseSecond := make(chan struct{}), make(chan struct{})
	started := make(chan string, 2)
	wait := func(gate <-chan struct{}) {
		select {
		case <-gate:
		case <-ctx.Done():
		}
	}
	turn, err := k.Start(ctx, session.ID, Prompt{Mode: "yolo", Text: "Start both agents.", Emit: func(u Update) {
		if u.Kind == "agent_start" {
			started <- u.Text
		}
		if u.Kind != "text" {
			return
		}
		switch u.Text {
		case "Parent waits":
			close(parentReady)
			wait(releaseParent)
		case "First report":
			wait(releaseFirst)
		case "Fast report":
			wait(releaseSecond)
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	wait(parentReady)
	if ctx.Err() != nil {
		t.Fatal("the parent did not reach its next model call")
	}
	waitForReports := func(want int) {
		t.Helper()
		tick := time.NewTicker(5 * time.Millisecond)
		defer tick.Stop()
		for {
			k.mu.Lock()
			a := k.sessionActivity[session.ID]
			ready := a != nil && len(a.reports) == want
			k.mu.Unlock()
			if ready {
				return
			}
			select {
			case <-tick.C:
			case <-ctx.Done():
				t.Fatalf("did not receive %d queued reports", want)
			}
		}
	}
	close(releaseSecond)
	waitForReports(1)
	close(releaseFirst)
	waitForReports(2)
	close(releaseParent)
	select {
	case result := <-turn:
		if result.IsError {
			t.Fatal(result.Error)
		}
	case <-ctx.Done():
		t.Fatal("the parent turn did not finish")
	}
	k.waitIdle(ctx, session.ID)
	if got := k.LastReport(session.ID); got != "Both reports received." {
		t.Fatalf("follow-up answer = %q", got)
	}
	var launches, reports []string
	close(started)
	for launch := range started {
		launches = append(launches, launch)
	}
	events, err := k.Store.Events(session.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Kind == "agent_report" {
			reports = append(reports, wire.Str(wire.ParseExact(event.Payload)["description"]))
		}
	}
	want := []string{"First launched", "Second launched"}
	if !slices.Equal(launches, want) || !slices.Equal(reports, want) {
		t.Fatalf("launch order = %q, report order = %q", launches, reports)
	}
}

func TestReportArrivingDuringTurnStartWaitsForTheNextTurn(t *testing.T) {
	k, dir := mockKernel(t, `{"tools":[{"name":"agent","input":{"task":"Read the fixture.","background":true}},{"name":"agent","input":{"profile":"explore","task":"Check the fixture.","background":true}}]}
{"text":"Started both checks."}
{"agent":"general","text":"First background report."}
{"agent":"explore","text":"Second background report."}
{"text":"First report received."}
{"text":"Second report received."}
`, func(c *Config) { c.Titles = false })
	k.llm.record = filepath.Join(dir, "report-requests.jsonl")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	releaseFirst, releaseSecond := make(chan struct{}), make(chan struct{})
	firstFinished, secondFinished := make(chan struct{}), make(chan struct{})
	reportStarting, releaseReportStart := make(chan struct{}), make(chan struct{})
	wait := func(ready <-chan struct{}) {
		select {
		case <-ready:
		case <-ctx.Done():
		}
	}
	turn, err := k.Start(ctx, session.ID, Prompt{Text: "Run two local checks.", Emit: func(u Update) {
		switch {
		case u.Kind == "agent_end" && u.ToolName == "general":
			close(firstFinished)
			wait(releaseFirst)
		case u.Kind == "agent_end" && u.ToolName == "explore":
			close(secondFinished)
			wait(releaseSecond)
		case u.Kind == "turn_start" && u.BackgroundReport:
			select {
			case <-reportStarting:
			default:
				close(reportStarting)
				wait(releaseReportStart)
			}
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-turn:
	case <-ctx.Done():
		t.Fatal("initial turn did not finish")
	}
	wait(firstFinished)
	wait(secondFinished)
	if ctx.Err() != nil {
		t.Fatal("both agents must finish before releasing their reports")
	}
	close(releaseFirst)
	select {
	case <-reportStarting:
	case <-ctx.Done():
		t.Fatal("first report turn did not start")
	}
	close(releaseSecond)
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		k.mu.Lock()
		activity := k.sessionActivity[session.ID]
		queued := activity != nil && len(activity.reports) != 0
		k.mu.Unlock()
		if queued {
			break
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatal("second report did not arrive during turn_start")
		}
	}
	close(releaseReportStart)
	k.waitIdle(ctx, session.ID)
	record, err := os.ReadFile(k.llm.record)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSpace(record), []byte("\n"))
	if len(lines) != 6 || !bytes.Contains(lines[4], []byte("First background report.")) ||
		bytes.Contains(lines[4], []byte("Second background report.")) ||
		!bytes.Contains(lines[5], []byte("Second background report.")) {
		t.Fatalf("expected the reports in successive model requests, got %d requests", len(lines))
	}
}

func TestTerminalChargesTheChildReportedBeforeTurnEnd(t *testing.T) {
	const spawn = `{"tool":"agent","input":{"task":"Read the fixture","background":true}}`
	const parentReply = `{"text":"Parent done.","delay_ms":100}`
	const childReply = `{"agent":"general","text":"Child done."}`
	k, _ := mockKernel(t, strings.Join([]string{spawn, parentReply, childReply, `{"text":"Report read."}`}, "\n"), func(c *Config) { c.Titles = false })
	k.orderedTurnEvents = true
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	childEnding, releaseChild, parentEnding := make(chan struct{}), make(chan struct{}), make(chan struct{})
	await := func(ready <-chan struct{}) {
		select {
		case <-ready:
		case <-ctx.Done():
		}
	}
	turn, err := k.Start(ctx, session.ID, Prompt{Text: "Read a fixture.", Emit: func(u Update) {
		switch {
		case u.Kind == "agent_end":
			close(childEnding)
			await(releaseChild)
		case u.Kind == "turn_end" && !u.BackgroundReport:
			close(parentEnding)
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	await(childEnding)
	if ctx.Err() != nil {
		t.Fatal("child did not finish")
	}
	select {
	case <-parentEnding:
		t.Fatal("parent finished while the child completion was still being delivered")
	case <-time.After(150 * time.Millisecond):
		close(releaseChild)
	}
	select {
	case result := <-turn:
		if want := len(spawn)/4 + len(parentReply)/4 + len(childReply)/4; result.Usage.Output != want {
			t.Fatalf("parent output usage = %d, want %d including the child", result.Usage.Output, want)
		}
	case <-ctx.Done():
		t.Fatal("parent did not finish")
	}
}

func TestTerminalOrdersAnImmediateBackgroundReply(t *testing.T) {
	for _, tc := range []struct {
		name, child string
		want        []string
	}{
		{"success", `{"agent":"general","text":"Child done."}`, []string{"tool_result", "parent text", "child text", "turn_end", "agent_end"}},
		{"failure", `{"agent":"general","error":"Fixture refused"}`, []string{"tool_result", "parent text", "turn_end", "error", "agent_end"}},
		{"tool", `{"agent":"general","tool":"read","input":{"path":"fixture.txt"}}
{"agent":"general","text":"Child done."}`, []string{"tool_result", "parent text", "turn_end", "tool_result", "child text", "agent_end"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k, dir := mockKernel(t, `{"tool":"agent","input":{"task":"Read the fixture","background":true}}
{"text":"Parent done."}
`+tc.child+`
{"text":"Report read."}
`, func(c *Config) { c.Titles = false })
			writeConfigFixture(t, filepath.Join(dir, "fixture.txt"), "Fixture contents.\n")
			k.orderedTurnEvents = true
			parent, err := k.NewSession("")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var mu sync.Mutex
			var events []string
			result, err := k.Prompt(ctx, parent.ID, Prompt{Text: "Read the fixture.", Emit: func(u Update) {
				if u.BackgroundReport {
					return
				}
				mu.Lock()
				defer mu.Unlock()
				switch u.Kind {
				case "text":
					if u.SessionID == parent.ID {
						events = append(events, "parent text")
					} else {
						events = append(events, "child text")
					}
				case "tool_result", "turn_end", "error", "agent_end":
					events = append(events, u.Kind)
				}
			}})
			if err != nil || ctx.Err() != nil || result.Text != "Report read." {
				t.Fatalf("report turn = %+v, %v, %v", result, err, ctx.Err())
			}
			if !slices.Equal(events, tc.want) {
				t.Fatalf("events = %q, want %q", events, tc.want)
			}
		})
	}
}

const queuedAgentReportFixture = `{"tools":[{"name":"agent","input":{"task":"Read the fixture.","background":true}},{"name":"agent","input":{"profile":"explore","task":"Check the fixture.","background":true}}]}
{"text":"Parent done."}
{"agent":"general","text":"First done.","delay_ms":200}
{"agent":"explore","text":"Second done."}
{"text":"Report one."}
{"text":"Report two."}
`

func TestTerminalReportQueueKeepsTheFirstStepBoundary(t *testing.T) {
	t.Run("queued before report start", func(t *testing.T) { testTerminalReportQueue(t, false) })
	t.Run("queued during report start", func(t *testing.T) { testTerminalReportQueue(t, true) })
}

func testTerminalReportQueue(t *testing.T, late bool) {
	t.Helper()
	// Let the parent proceed while the second child is waiting on a model response.
	fixture := strings.Replace(queuedAgentReportFixture, `{"agent":"explore","text":"Second done."}`, `{"agent":"explore","stop_reason":"pause_turn","delay_ms":50}
{"agent":"explore","text":"Second done."}`, 1)
	k, dir := mockKernel(t, fixture, func(c *Config) { c.Titles = false })
	k.orderedTurnEvents = true
	k.llm.record = filepath.Join(dir, "report-requests.jsonl")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	background := func(state string) []string {
		var reply bytes.Buffer
		r := rpc{k: k, out: json.NewEncoder(&reply)}
		r.sendState(2, session.ID, state, "", "")
		update := wire.Obj(wire.Obj(wire.Parse(reply.String())["params"])["update"])
		var ids []string
		for _, item := range wire.Arr(update["background"]) {
			ids = append(ids, wire.Str(wire.Obj(item)["sessionId"]))
		}
		return ids
	}
	var reportChildren [][]string
	held, releaseTurnEvents, releaseChild := make(chan struct{}), make(chan struct{}), make(chan struct{})
	output := make(chan string, 2)
	await := func(ready <-chan struct{}) {
		select {
		case <-ready:
		case <-ctx.Done():
		}
	}
	hold := sync.OnceFunc(func() {
		close(held)
		await(releaseTurnEvents)
	})
	_, err = k.Start(ctx, session.ID, Prompt{Text: "Run two local checks.", Emit: func(u Update) {
		switch {
		case u.Kind == "text" && u.Text == "Second done.":
			await(releaseChild)
		case !late && u.Kind == "agent_end" && u.Agent == "general":
			hold()
		case u.Kind == "turn_start" && u.BackgroundReport:
			reportChildren = append(reportChildren, background("running"))
			if late {
				hold()
			}
		case u.Kind == "text" && u.Text == "Report one.":
			output <- "report reply"
		case u.Kind == "agent_end" && u.Agent == "explore":
			output <- "second child completion"
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	await(held)
	if ctx.Err() != nil {
		t.Fatal("first child did not reach the report boundary")
	}
	k.mu.Lock()
	events := k.sessionActivity[session.ID].scope.turnEvents
	k.mu.Unlock()
	close(releaseChild)
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		events.mu.Lock()
		queued := len(events.waiting) != 0
		events.mu.Unlock()
		if queued {
			break
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatal("the second completion was not queued")
		}
	}
	queuedChildren := background("idle")
	close(releaseTurnEvents)
	k.waitIdle(ctx, session.ID)
	if ctx.Err() != nil {
		t.Fatal("the report turns did not finish")
	}
	children, err := k.Store.Children(session.ID)
	if err != nil {
		t.Fatal(err)
	}
	var waiting []string
	for _, child := range children {
		if child.Agent == "explore" {
			waiting = append(waiting, child.ID)
		}
	}
	if len(waiting) != 1 || !slices.Equal(queuedChildren, waiting) {
		t.Errorf("ACP background while the second completion is queued = %q, want %q", queuedChildren, waiting)
	}
	if len(reportChildren) == 0 || !slices.Equal(reportChildren[0], waiting) {
		t.Errorf("ACP background at report starts = %q, want %q at the first start", reportChildren, waiting)
	}
	if got := background("idle"); len(got) != 0 {
		t.Errorf("ACP background after report delivery = %q, want empty", got)
	}
	record, err := os.ReadFile(k.llm.record)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSpace(record), []byte("\n"))
	want := 6
	if late {
		want = 7
	}
	if len(lines) != want {
		t.Fatalf("got %d model requests, want %d", len(lines), want)
	}
	first, second := []byte("First done."), []byte("Second done.")
	if !bytes.Contains(lines[5], first) || bytes.Contains(lines[5], second) == late ||
		late && !bytes.Contains(lines[6], second) {
		t.Fatal("a report reached the wrong model request")
	}
	close(output)
	var printed []string
	for event := range output {
		printed = append(printed, event)
	}
	wantOutput := []string{"second child completion", "report reply"}
	if late {
		slices.Reverse(wantOutput)
	}
	if !slices.Equal(printed, wantOutput) {
		t.Fatalf("output order = %q, want %q", printed, wantOutput)
	}
}

func TestParallelAgentCompletesAfterSynchronousReport(t *testing.T) {
	k, _ := mockKernel(t, queuedAgentReportFixture, func(c *Config) { c.Titles = false })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	reportReply, releaseReport := make(chan struct{}), make(chan struct{})
	releaseChild := make(chan struct{})
	completions := make(chan string, 3)
	await := func(ready <-chan struct{}) {
		select {
		case <-ready:
		case <-ctx.Done():
		}
	}
	_, err = k.Start(ctx, session.ID, Prompt{Text: "Run two local checks.", Emit: func(u Update) {
		switch {
		case u.Kind == "text" && u.Text == "Report one.":
			close(reportReply)
			await(releaseReport)
		case u.Kind == "text" && u.Text == "Second done.":
			await(releaseChild)
		case u.Kind == "turn_end" && u.BackgroundReport:
			completions <- u.Kind
		case u.Kind == "agent_end" && u.Agent == "explore":
			completions <- u.Kind
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	await(reportReply)
	if ctx.Err() != nil {
		t.Fatal("the first report did not begin its reply")
	}
	close(releaseChild)
	select {
	case update := <-completions:
		t.Fatalf("%q arrived while the report reply was still being emitted", update)
	case <-time.After(75 * time.Millisecond):
		close(releaseReport)
	}
	k.waitIdle(ctx, session.ID)
	if ctx.Err() != nil {
		t.Fatal("the parallel agent and reports did not finish")
	}
	close(completions)
	var order []string
	for completion := range completions {
		order = append(order, completion)
	}
	if want := []string{"turn_end", "agent_end", "turn_end"}; !slices.Equal(order, want) {
		t.Fatalf("got completions %q, want %q", order, want)
	}
}

func TestQueuedAgentLetsTheReportTurnStartFirst(t *testing.T) {
	k, _ := mockKernel(t, queuedAgentReportFixture, func(c *Config) {
		c.Titles = false
		c.SubagentParallel = 1
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	reportStarting, childStarting, releaseReport := make(chan struct{}), make(chan struct{}), make(chan struct{})
	updates := make(chan string, 5)
	_, err = k.Start(ctx, session.ID, Prompt{Text: "Run two local checks.", Emit: func(u Update) {
		switch {
		case u.Kind == "agent_start" && u.Agent == "explore":
			close(childStarting)
		case u.Kind == "turn_start" && u.BackgroundReport:
			select {
			case <-reportStarting:
			default:
				close(reportStarting)
				select {
				case <-releaseReport:
				case <-ctx.Done():
				}
			}
		case u.Kind == "text" && (u.Text == "Report one." || u.Text == "Second done."):
			updates <- u.Text
		case u.Kind == "turn_end" && u.BackgroundReport:
			updates <- u.Kind
		case u.Kind == "agent_end" && u.Agent == "explore":
			updates <- u.Kind
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	for _, started := range []<-chan struct{}{childStarting, reportStarting} {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("the report turn and the queued child must both announce their start")
		}
	}
	select {
	case update := <-updates:
		t.Fatalf("%q arrived while the report turn was still starting", update)
	case <-time.After(75 * time.Millisecond):
		close(releaseReport)
	}
	k.waitIdle(ctx, session.ID)
	if ctx.Err() != nil {
		t.Fatal("the queued child and report turns did not finish")
	}
	close(updates)
	var order []string
	for update := range updates {
		order = append(order, update)
	}
	if want := []string{"Report one.", "Second done.", "turn_end", "agent_end", "turn_end"}; !slices.Equal(order, want) {
		t.Fatalf("got updates %q, want %q", order, want)
	}
}

func TestSharedReportHookResumesModelsInSettlementOrder(t *testing.T) {
	k, dir := mockKernel(t, queuedAgentReportFixture, func(c *Config) {
		c.Titles = false
		c.SubagentParallel = 1
	})
	writeConfigFixture(t, filepath.Join(dir, ".ada", "plugins", "report.js"), `
let open;
const gate = new Promise(resolve => { open = resolve; });
ada.on("before_model", async ({messages}) => {
  const content = messages.at(-1)?.content;
  if (content?.[0]?.text === "Check the fixture.") {
    open();
    await gate;
  } else if (content?.some(part => part.text?.startsWith("<agent-report "))) {
    await gate;
  }
});
`)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	reportReply, childReply, releaseReport := make(chan struct{}), make(chan struct{}), make(chan struct{})
	completions := make(chan string, 3)
	_, err = k.Start(ctx, session.ID, Prompt{Text: "Run two local checks.", Emit: func(u Update) {
		switch {
		case u.Kind == "text" && u.Text == "Report one.":
			close(reportReply)
			select {
			case <-releaseReport:
			case <-ctx.Done():
			}
		case u.Kind == "text" && u.Text == "Second done.":
			close(childReply)
		case u.Kind == "turn_end" && u.BackgroundReport:
			completions <- u.Kind
		case u.Kind == "agent_end" && u.Agent == "explore":
			completions <- u.Kind
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-reportReply:
	case <-ctx.Done():
		t.Fatal("the report hook did not resume")
	}
	select {
	case <-childReply:
		t.Fatal("the queued child replied while the report was still being emitted")
	case <-time.After(75 * time.Millisecond):
		close(releaseReport)
	}
	k.waitIdle(ctx, session.ID)
	if last := k.LastReport(session.ID); ctx.Err() != nil || last != "Report two." {
		t.Fatalf("queued agent and report hook did not both finish: %q, context error %v", last, ctx.Err())
	}
	close(completions)
	var order []string
	for completion := range completions {
		order = append(order, completion)
	}
	if want := []string{"turn_end", "agent_end", "turn_end"}; !slices.Equal(order, want) {
		t.Fatalf("got completions %q, want %q", order, want)
	}
}

func TestBackgroundAgentOutlivesParentTurn(t *testing.T) {
	k, _ := mockKernel(t, `{"tool":"agent","input":{"profile":"explore","task":"Report an answer.","background":true}}
{"text":"First answer."}
{"agent":"explore","text":"Ready."}
{"text":"Wait.","tool":"read","input":{"path":"fixture.txt"}}
{"text":"Received."}
`)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	childStarted := make(chan string, 1)
	releaseChild := make(chan struct{})
	busyAtEnd := make(chan bool, 1)
	emit := func(u Update) {
		if u.Kind == "turn_end" && u.ParentSessionID == "" {
			busyAtEnd <- k.Running(u.SessionID)
		}
		if u.Kind == "text" && u.Agent == "explore" && u.Text == "Ready." {
			childStarted <- u.SessionID
			select {
			case <-releaseChild:
			case <-ctx.Done():
			}
		}
	}
	await := func(res <-chan Result) Result {
		t.Helper()
		select {
		case r := <-res:
			return r
		case <-ctx.Done():
			t.Fatal("turn did not finish")
			return Result{}
		}
	}
	first, err := k.Start(ctx, session.ID, Prompt{Text: "Start a background agent", Emit: emit})
	if err != nil {
		t.Fatal(err)
	}
	var child string
	select {
	case child = <-childStarted:
	case <-ctx.Done():
		t.Fatal("child did not start")
	}
	if r := await(first); r.Text != "First answer." || r.Steps != 2 || k.Running(session.ID) || !k.Running(child) {
		t.Fatalf("parent did not finish while the child remained active: %+v", r)
	}
	select {
	case busy := <-busyAtEnd:
		if busy {
			t.Fatal("the parent was still busy when its turn ended")
		}
	default:
		t.Fatal("the parent did not announce the end of its turn")
	}
	secondStarted := make(chan struct{})
	releaseSecond := make(chan struct{})
	second, err := k.Start(ctx, session.ID, Prompt{Text: "Continue while the agent runs", Emit: func(u Update) {
		if u.Kind == "text" && u.ParentSessionID == "" && u.Text == "Wait." {
			close(secondStarted)
			select {
			case <-releaseSecond:
			case <-ctx.Done():
			}
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-secondStarted:
	case <-ctx.Done():
		t.Fatal("the next prompt did not start")
	}
	if !k.Cancel(session.ID) || !k.Running(child) {
		t.Fatal("cancelling the next prompt interrupted the background agent")
	}
	close(releaseSecond)
	if r := await(second); r.Stop != "cancelled" || !k.Running(child) {
		t.Fatalf("second prompt did not cancel independently: %+v", r)
	}
	close(releaseChild)
	k.waitIdle(ctx, session.ID)
	if text := k.LastReport(session.ID); text != "Received." {
		t.Fatalf("parent did not react to the report: %q", text)
	}
	events, err := k.Store.Events(session.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	users, reports := 0, 0
	for _, event := range events {
		switch event.Kind {
		case "user":
			users++
		case "agent_report":
			reports++
			if payload := wire.Parse(string(event.Payload)); payload["agent_id"] != child || payload["status"] != "end_turn" {
				t.Fatalf("unexpected report: %v", payload)
			}
		}
	}
	if users != 2 || reports != 1 {
		t.Fatalf("saved %d prompts and %d reports", users, reports)
	}
}

func TestBackgroundAgentUsesReloadedPlugins(t *testing.T) {
	t.Setenv("ADA_TRUST_PROJECT", "1")
	k, launch := mockKernel(t, `{"tool":"agent","input":{"profile":"general","task":"Read the local fixture.","background":true}}
{"agent":"general","tool":"tool_search","input":{"query":"fixture_deferred"}}
{"agent":"general","tool":"old_probe","input":{}}
{"agent":"general","text":"Ready.","tool":"read","input":{"path":"missing.txt"}}
{"text":"Parent is ready."}
{"agent":"general","tool":"new_probe","input":{}}
{"agent":"general","text":"Child finished."}
{"text":"Report received."}
`, func(c *Config) {
		c.Model = "anthropic/claude-opus-5-5"
		c.Titles = new(false)
	})
	project := filepath.Join(launch, "project")
	plugins := filepath.Join(launch, ".ada", "plugins")
	for _, dir := range []string{project, plugins} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for path, contents := range map[string]string{
		filepath.Join(project, "hook.txt"): "Result from the new hook.",
		filepath.Join(project, "tool.txt"): "Result from the child's workspace.",
		filepath.Join(launch, "tool.txt"):  "Result from the launch workspace.",
	} {
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	plugin := filepath.Join(plugins, "reload.js")
	writePlugin := func(code string) {
		t.Helper()
		if err := os.WriteFile(plugin, []byte(code), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writePlugin(`
ada.registerPrompt("fixture", "Old plugin prompt.");
ada.registerTool({name: "old_probe", description: "Old plugin tool."}, () => {
	const pending = new Promise(resolve => setTimeout(() => resolve("Old result."), 60000));
	Promise.resolve().then(() => ada.log("Old plugin callback is waiting"));
	return pending;
});
ada.registerTool({name: "fixture_deferred", description: "Old deferred definition.", deferred: true}, () => "Old deferred result.");
ada.registerTool({name: "fixture_deferred_removed", deferred: true}, () => "Removed result.");
`)
	k.llm.record = filepath.Join(launch, "requests.jsonl")
	session, err := k.NewSession(project)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started := make(chan string, 1)
	waiting := make(chan struct{}, 1)
	unsubscribe := k.SubscribeNotices(func(u Update) {
		if u.Text == "reload: Old plugin callback is waiting" {
			waiting <- struct{}{}
		}
	})
	defer unsubscribe()
	first, err := k.Start(ctx, session.ID, Prompt{Text: "Start a background agent", Mode: "yolo", Emit: func(u Update) {
		if u.Agent == "general" && u.Kind == "tool_call" && u.ToolName == "old_probe" {
			started <- u.SessionID
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	var child string
	select {
	case child = <-started:
	case <-ctx.Done():
		t.Fatal("child did not start")
	}
	select {
	case <-waiting:
	case <-ctx.Done():
		t.Fatal("the child did not await the old plugin")
	}
	select {
	case r := <-first:
		if r.Text != "Parent is ready." || !k.Running(child) {
			t.Fatalf("parent did not finish while the child was running: %+v", r)
		}
	case <-ctx.Done():
		t.Fatal("parent did not finish")
	}
	writePlugin(`
ada.registerPrompt("fixture", "New plugin prompt.");
ada.registerTool({name: "fixture_deferred", description: "New deferred definition.", deferred: true}, () => "New deferred result.");
ada.on("before_tool", ({name, input}) => {
	if (name === "read" && input.path === "missing.txt") return {input: {path: "hook.txt"}};
});
ada.registerTool({name: "new_probe", description: "New plugin tool."}, async (_, ctx) =>
	(await ada.tools.call("read", {path: "tool.txt"}, {session_id: ctx.session_id})).content);
`)
	if err := k.ReloadPlugins(ctx, session.ID, io.Discard); err != nil {
		t.Fatal(err)
	}
	k.waitIdle(ctx, session.ID)
	if text := k.LastReport(session.ID); text != "Report received." {
		t.Fatalf("parent did not receive the report: %q", text)
	}
	records, err := os.ReadFile(k.llm.record)
	if err != nil {
		t.Fatal(err)
	}
	var before, after string
	for _, request := range strings.Split(string(records), "\n") {
		if strings.Contains(request, "You are an Ada sub-agent:") {
			if strings.Contains(request, "Result from the child's workspace.") {
				after = request
			} else if strings.Contains(request, "Old plugin prompt.") {
				before = request
			}
		}
	}
	if !strings.Contains(before, "Old plugin prompt.") || !strings.Contains(before, "Old plugin tool.") {
		t.Fatal("the child did not start with the original plugin registrations")
	}
	if !strings.Contains(after, "New plugin prompt.") || !strings.Contains(after, "New plugin tool.") ||
		!strings.Contains(after, "Result from the new hook.") ||
		strings.Contains(after, "Old plugin prompt.") || strings.Contains(after, "Old plugin tool.") {
		t.Fatal("the child did not use the replacement plugin registrations")
	}
	const unloaded = "plugin tool threw: the call can never finish (its promise was dropped, or the plugin was unloaded)"
	if !strings.Contains(after, unloaded) {
		t.Fatal("the child did not receive the unload diagnostic for its pending tool")
	}
	additions := func(request string) map[string]string {
		definitions := map[string]string{}
		for _, message := range wire.Arr(wire.Parse(request)["messages"]) {
			for _, item := range wire.Arr(wire.Obj(message)["content"]) {
				block := wire.Obj(item)
				if block["type"] == "tool_addition" {
					def := wire.Obj(wire.Obj(block["tool"])["definition"])
					definitions[wire.Str(def["name"])] = wire.Str(def["description"])
				}
			}
		}
		return definitions
	}
	old, current := additions(before), additions(after)
	if _, removed := old["fixture_deferred_removed"]; !removed || old["fixture_deferred"] != "Old deferred definition." {
		t.Fatalf("expected both original deferred tools, got %v", old)
	}
	if _, removed := current["fixture_deferred_removed"]; removed || current["fixture_deferred"] != "New deferred definition." {
		t.Fatalf("expected only the updated deferred tool, got %v", current)
	}
}

func TestInteractivePromptOverlapsBackgroundReport(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"agent","input":{"task":"Find the result.","background":true}}
{"text":"Initial answer."}
{"agent":"general","text":"Child found."}
{"text":"Report read.","tool":"read","input":{"path":"fixture.txt"}}
{"text":"Follow-up answer."}
{"text":"Report answer."}
`)
	if err := os.WriteFile(filepath.Join(dir, "fixture.txt"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	k.llm.record = filepath.Join(dir, "requests.jsonl")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	releaseChild := make(chan struct{})
	releaseReport := make(chan struct{})
	reportStarted := make(chan struct{})
	results := make(chan Result, 2)
	initial, err := k.Start(ctx, session.ID, Prompt{
		Text: "Start a child", Done: func(r Result) { results <- r },
		Emit: func(u Update) {
			if u.Kind != "text" {
				return
			}
			switch u.Text {
			case "Child found.":
				select {
				case <-releaseChild:
				case <-ctx.Done():
				}
			case "Report read.":
				close(reportStarted)
				select {
				case <-releaseReport:
				case <-ctx.Done():
				}
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if r := <-initial; r.Text != "Initial answer." || r.BackgroundReport {
		t.Fatalf("unexpected initial reply: %+v", r)
	}
	<-results
	close(releaseChild)
	select {
	case <-reportStarted:
	case <-ctx.Done():
		t.Fatal("background report did not start")
	}
	if _, err = k.Start(ctx, session.ID, Prompt{Text: "Non-interactive prompt"}); !errors.Is(err, ErrBusy) {
		t.Fatalf("non-interactive prompt while delivering a report: %v", err)
	}
	next, err := k.Start(ctx, session.ID, Prompt{Text: "Follow up now", AllowDuringReport: true})
	if err != nil {
		t.Fatal(err)
	}
	if r := <-next; r.Text != "Follow-up answer." || r.BackgroundReport || !k.Running(session.ID) {
		t.Fatalf("follow-up did not finish while the report was still running: %+v", r)
	}
	close(releaseReport)
	k.waitIdle(ctx, session.ID)
	select {
	case r := <-results:
		if r.Text != "Report answer." || !r.BackgroundReport {
			t.Fatalf("unexpected background reply: %+v", r)
		}
	default:
		t.Fatal("the report turn did not finish")
	}
	data, err := os.ReadFile(k.llm.record)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	if last := lines[len(lines)-1]; !bytes.Contains(last, []byte("Follow-up answer.")) {
		t.Fatalf("the report's next step did not see the follow-up: %s", last)
	}
}

func TestBackgroundReportUsesModelDefaults(t *testing.T) {
	for _, changeModel := range []bool{false, true} {
		name := "launch defaults"
		if changeModel {
			name = "updated defaults"
		}
		t.Run(name, func(t *testing.T) {
			k, dir := mockKernel(t, `{"tool":"agent","input":{"task":"Report an answer.","background":true}}
{"text":"First answer."}
{"agent":"general","text":"Child answer."}
{"text":"Report received."}
`, func(c *Config) {
				c.Model, c.Effort = "anthropic/claude-opus-5-5", "high"
			})
			k.llm.record = filepath.Join(dir, "requests.jsonl")
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			s, err := k.NewSession("")
			if err != nil {
				t.Fatal(err)
			}
			releaseChild := make(chan struct{})
			results := make(chan Result, 2)
			first, err := k.Start(ctx, s.ID, Prompt{
				Text: "Start a background agent", Model: "openai/gpt-6.2-sol", Effort: "low",
				Emit: func(u Update) {
					if u.Kind == "text" && u.ParentSessionID == s.ID {
						select {
						case <-releaseChild:
						case <-ctx.Done():
						}
					}
				},
				Done: func(r Result) { results <- r },
			})
			if err != nil {
				t.Fatal(err)
			}
			if r := <-first; r.Model != "openai/gpt-6.2-sol" || r.Text != "First answer." {
				t.Fatalf("unexpected initial turn: %+v", r)
			}
			<-results
			wantModel, wantEffort := "anthropic/claude-opus-5-5", "high"
			if changeModel {
				wantModel, wantEffort = "openai/gpt-6.2-sol", "medium"
				k.SetReportModel(wantModel, wantEffort, false)
			}
			close(releaseChild)
			k.waitIdle(ctx, s.ID)
			select {
			case r := <-results:
				if r.Text != "Report received." || r.Model != wantModel {
					t.Fatalf("unexpected report turn: %+v", r)
				}
			default:
				t.Fatal("report turn did not finish")
			}
			data, err := os.ReadFile(k.llm.record)
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(strings.TrimSpace(string(data)), "\n")
			last := wire.Parse(lines[len(lines)-1])
			if got := wire.Str(wire.Obj(last["output_config"])["effort"]); got != wantEffort {
				t.Fatalf("report effort = %q, want %q", got, wantEffort)
			}
		})
	}
}

func TestAgentSteeringUsesTheNextStep(t *testing.T) {
	for _, tc := range []struct {
		name, tool string
		nextStep   bool
	}{
		{name: "while working", tool: `,"tool":"glob","input":{"pattern":"*"}`, nextStep: true},
		{name: "final step"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k, _ := mockKernel(t, `{"tool":"agent","input":{"task":"Start the child.","background":true}}
{"agent":"general","text":"Ready."`+tc.tool+`}
{"text":"Parent ready."}
{"agent":"general","text":"Second child reply."}
{"text":"Report received."}
`, func(c *Config) { c.Titles = false })
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			parent, err := k.NewSession("")
			if err != nil {
				t.Fatal(err)
			}
			ready := make(chan string, 1)
			release := make(chan struct{})
			_, err = k.Start(ctx, parent.ID, Prompt{Text: "Start a background agent", Emit: func(u Update) {
				if u.Agent == "general" && u.Kind == "text" && u.Text == "Ready." {
					ready <- u.SessionID
					select {
					case <-release:
					case <-ctx.Done():
					}
				}
			}})
			if err != nil {
				t.Fatal(err)
			}
			var child string
			select {
			case child = <-ready:
			case <-ctx.Done():
				t.Fatal("the child did not reach its first step")
			}
			follow := k.agent(ctx, Scope{Session: parent}, wire.Block{Input: wire.Object{"to": child, "task": "Follow up."}})
			if follow.IsError || !strings.Contains(follow.Content, "at its next step") {
				t.Fatalf("unexpected follow-up result: %+v", follow)
			}
			close(release)
			k.waitIdle(ctx, parent.ID)
			if ctx.Err() != nil {
				t.Fatal(ctx.Err())
			}
			events, err := k.Store.Events(child, true)
			if err != nil {
				t.Fatal(err)
			}
			var users, steering, replies int
			for _, event := range events {
				switch event.Kind {
				case "user":
					users++
				case "assistant":
					replies++
				case "steer":
					steering++
					if p := wire.Parse(string(event.Payload)); p["from"] != "parent" || p["text"] != "Follow up." {
						t.Errorf("steering payload = %v", p)
					}
				}
			}
			wantSteering := 0
			if tc.nextStep {
				wantSteering = 1
			}
			if users != 1 || steering != wantSteering || replies != 1+wantSteering {
				t.Fatalf("child recorded %d user prompts, %d steering events and %d replies", users, steering, replies)
			}
		})
	}
}

func TestFollowUpWhileBackgroundReportIsWaiting(t *testing.T) {
	k, _ := mockKernel(t, `{"tool":"agent","input":{"task":"Run a quick check.","background":true}}
{"text":"Parent waits"}
{"agent":"general","text":"Child done."}
{"text":"Report received."}
`, func(c *Config) { c.Titles = false })
	parent, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	other, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started := make(chan string, 1)
	parentWorking := make(chan struct{})
	releaseParent := make(chan struct{})
	turn, err := k.Start(ctx, parent.ID, Prompt{Text: "Start the check.", Emit: func(u Update) {
		switch {
		case u.Kind == "agent_start":
			started <- u.SessionID
		case u.Kind == "text" && u.Text == "Parent waits":
			close(parentWorking)
			select {
			case <-releaseParent:
			case <-ctx.Done():
			}
		case u.Kind == "text" && u.Text == "Child done.":
			select {
			case <-parentWorking:
			case <-ctx.Done():
			}
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	var child string
	select {
	case child = <-started:
	case <-ctx.Done():
		t.Fatal("the background check did not start")
	}
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		k.mu.Lock()
		activity := k.sessionActivity[parent.ID]
		ready := activity != nil && len(activity.reports) == 1
		k.mu.Unlock()
		if ready {
			break
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatal("the check did not finish while its parent was still working")
		}
	}
	background := func() []any {
		var output bytes.Buffer
		client := rpc{k: k, out: json.NewEncoder(&output)}
		client.sendState(2, parent.ID, "idle", "end_turn", "")
		update := wire.Obj(wire.Obj(wire.Parse(output.String())["params"])["update"])
		return wire.Arr(update["background"])
	}
	if entries := background(); len(entries) != 1 || wire.Obj(entries[0])["sessionId"] != child {
		t.Fatalf("ACP lost the background agent before its report arrived: %s", wire.JSON(entries))
	}
	follow := wire.Block{Input: wire.Object{"to": child, "task": "Check one more thing."}}
	if result := k.agent(ctx, Scope{Session: other}, follow); !result.IsError || result.Content != "that agent was not started by this session" {
		t.Fatalf("another session attempted the follow-up: %+v", result)
	}
	if result := k.agent(ctx, Scope{Session: parent}, follow); !result.IsError || result.Content != "that agent has finished; its report is on its way" {
		t.Fatalf("unexpected follow-up result: %+v", result)
	}
	stop := wire.Block{Input: wire.Object{"to": child, "stop": true}}
	if result := k.agent(ctx, Scope{Session: parent}, stop); result.IsError || !strings.Contains(result.Content, "its partial report will follow") {
		t.Fatalf("unexpected stop result: %+v", result)
	}
	close(releaseParent)
	select {
	case result := <-turn:
		if result.IsError {
			t.Fatal(result.Error)
		}
	case <-ctx.Done():
		t.Fatal("the parent turn did not finish")
	}
	k.waitIdle(ctx, parent.ID)
	events, err := k.Store.Events(parent.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	var reports int
	for _, event := range events {
		if event.Kind == "agent_report" {
			reports++
			payload := wire.ParseExact(event.Payload)
			if payload["report"] != "Child done." || payload["status"] != "end_turn" {
				t.Fatalf("unexpected background report: %s", event.Payload)
			}
		}
	}
	if reports != 1 || k.LastReport(parent.ID) != "Report received." {
		t.Fatalf("parent completed without responding to the report, reports=%d", reports)
	}
	if entries := background(); len(entries) != 0 {
		t.Fatalf("ACP still reports background work after delivery: %s", wire.JSON(entries))
	}
}

func TestKernelCancelLeavesReadyBackgroundReportForNextPrompt(t *testing.T) {
	t.Run("kernel interrupt", func(t *testing.T) { checkReportAfterCancel(t, false) })
	t.Run("cancelled blocking prompt", func(t *testing.T) { checkReportAfterCancel(t, true) })
}

func TestKernelCancelDeliversReportAfterParentTurnEnds(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"agent","input":{"task":"Run a background check.","background":true}}
{"agent":"general","tool":"write","input":{"path":"child.txt","content":"child write"}}
{"text":"Parent reply."}
{"text":"Follow-up reply."}
`, func(c *Config) {
		c.Titles = false
		c.PermissionMode = "ask"
	})
	k.llm.record = filepath.Join(dir, "requests.jsonl")
	parent, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	parentEnded, releaseParent := make(chan struct{}), make(chan struct{})
	childWaiting := make(chan string, 1)
	turn, err := k.Start(ctx, parent.ID, Prompt{
		Text: "Start the check.",
		Approve: func(ctx context.Context, ask Ask) Answer {
			childWaiting <- ask.Session
			<-ctx.Done()
			return Deny
		},
		Done: func(r Result) {
			if !r.BackgroundReport {
				close(parentEnded)
				select {
				case <-releaseParent:
				case <-ctx.Done():
				}
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-parentEnded:
	case <-ctx.Done():
		t.Fatal("the parent turn did not end")
	}
	var child string
	select {
	case child = <-childWaiting:
	case <-ctx.Done():
		t.Fatal("the child did not ask to write")
	}
	settled := k.RequestCancel()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		k.mu.Lock()
		activity := k.sessionActivity[parent.ID]
		ready := activity != nil && len(activity.reports) != 0
		k.mu.Unlock()
		if ready {
			break
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatal("the child's report did not reach the parent")
		}
	}
	close(releaseParent)
	select {
	case <-settled:
	case <-ctx.Done():
		t.Fatal("cancellation did not settle")
	}
	if r := <-turn; r.Stop != "end_turn" || r.Text != "Parent reply." {
		t.Fatalf("initial reply: %+v", r)
	}
	events, err := k.Store.Events(parent.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	head := events[len(events)-1]
	report := wire.ParseExact(head.Payload)
	if head.Kind != "agent_report" || report["agent_id"] != child || report["status"] != "cancelled" {
		t.Fatalf("expected the cancelled child's report at the session head: %s", head.Payload)
	}
	result, err := k.Prompt(ctx, parent.ID, Prompt{Text: "Continue with the report."})
	if err != nil || result.Text != "Follow-up reply." {
		t.Fatalf("follow-up reply: %+v, %v", result, err)
	}
	record, err := os.ReadFile(k.llm.record)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSpace(record), []byte("\n"))
	if count := bytes.Count(lines[len(lines)-1], []byte("<agent-report ")); count != 1 {
		t.Fatalf("follow-up request contains %d background reports, want 1", count)
	}
}

func checkReportAfterCancel(t *testing.T, blocking bool) {
	t.Helper()
	k, _ := mockKernel(t, `{"tool":"agent","input":{"task":"Run a background check.","background":true}}
{"text":"Parent waits"}
{"agent":"general","text":"Child done."}
{"text":"Child session reopened."}
{"text":"Report received."}
`, func(c *Config) { c.Titles = false })
	parent, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	turnContext, interrupt := context.WithCancel(ctx)
	defer interrupt()
	parentWorking, releaseParent := make(chan struct{}), make(chan struct{})
	prompt := Prompt{Text: "Start the check.", Emit: func(u Update) {
		switch {
		case u.Kind == "text" && u.Text == "Parent waits":
			close(parentWorking)
			select {
			case <-releaseParent:
			case <-ctx.Done():
			}
		case u.Kind == "text" && u.Text == "Child done.":
			select {
			case <-parentWorking:
			case <-ctx.Done():
			}
		}
	}}
	var turn <-chan Result
	if blocking {
		done := make(chan Result, 1)
		go func() {
			result, _ := k.Prompt(turnContext, parent.ID, prompt)
			done <- result
		}()
		turn = done
	} else {
		turn, err = k.Start(turnContext, parent.ID, prompt)
		if err != nil {
			t.Fatal(err)
		}
	}
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		k.mu.Lock()
		activity := k.sessionActivity[parent.ID]
		ready := activity != nil && len(activity.reports) == 1
		k.mu.Unlock()
		if ready {
			break
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatal("the report did not arrive before cancellation")
		}
	}
	if blocking {
		interrupt()
	} else {
		k.RequestCancel()
	}
	close(releaseParent)
	select {
	case <-turn:
	case <-ctx.Done():
		t.Fatal("cancellation did not settle")
	}
	k.waitIdle(ctx, parent.ID)
	path := func() []Event {
		t.Helper()
		events, err := k.Store.Events(parent.ID, true)
		if err != nil {
			t.Fatal(err)
		}
		return events
	}
	if slices.ContainsFunc(path(), func(e Event) bool { return e.Kind == "agent_report" }) {
		t.Fatal("the report was delivered during cancellation")
	}
	children, err := k.Store.Children(parent.ID)
	if err != nil || len(children) != 1 {
		t.Fatalf("child sessions: %v, %v", children, err)
	}
	child, err := k.Prompt(ctx, children[0].ID, Prompt{Text: "Reopen the finished child."})
	if err != nil || child.Text != "Child session reopened." {
		t.Fatalf("reopened child: %+v, %v", child, err)
	}
	result, err := k.Prompt(ctx, parent.ID, Prompt{Text: "Continue with the report."})
	if err != nil || result.Text != "Report received." {
		t.Fatalf("resume after cancellation: %+v, %v", result, err)
	}
	events := path()
	report := slices.IndexFunc(events, func(e Event) bool { return e.Kind == "agent_report" })
	if report < 1 || events[report-1].Kind != "user" ||
		wire.ParseExact(events[report-1].Payload)["text"] != "Continue with the report." ||
		wire.ParseExact(events[report].Payload)["report"] != "Child done." ||
		slices.ContainsFunc(events[report+1:], func(e Event) bool { return e.Kind == "agent_report" }) {
		t.Fatalf("expected one report after the resumed user message: %+v", events)
	}
}

func TestFreshAgentTaskIsPassedThrough(t *testing.T) {
	for _, tc := range []struct{ name, task, description string }{
		{"compact command", "/compact Keep the fixture", ""},
		{"local command", "/fixture check", ""},
		{"MCP command", "/mcp__missing__review", ""},
		{"file mention", "Consider @note.txt during the check.", ""},
		{"Unicode spacing", "\u3000确认内容\u00a0", "\u00a0检查目录\u3000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := tc.task
			call := wire.JSON(wire.Object{"tool": "agent", "input": wire.Object{"task": task, "description": tc.description}})
			k, dir := mockKernel(t, call+`
{"agent":"general","text":"Child report."}
{"text":"Parent done."}
`, func(c *Config) {
				c.Titles = false
				c.Skills.Shared = new(false)
			})
			commands := filepath.Join(dir, ".ada", "commands")
			if err := os.MkdirAll(commands, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(commands, "fixture.md"), []byte("Expanded command."), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "note.txt"), []byte("Fixture attachment."), 0600); err != nil {
				t.Fatal(err)
			}
			k.llm.record = filepath.Join(dir, "requests.jsonl")
			parent, err := k.NewSession("")
			if err != nil {
				t.Fatal(err)
			}
			if result, err := k.Prompt(t.Context(), parent.ID, Prompt{Text: "Delegate the fixture."}); err != nil || result.Text != "Parent done." {
				t.Fatalf("parent turn: %+v, %v", result, err)
			}
			children, err := k.Store.Children(parent.ID)
			if err != nil || len(children) != 1 {
				t.Fatalf("saved children: %+v, %v", children, err)
			}
			if tc.description != "" && children[0].Title != tc.description {
				t.Errorf("saved child title = %q, want %q", children[0].Title, tc.description)
			}
			path, err := k.Store.Events(children[0].ID, true)
			if err != nil {
				t.Fatal(err)
			}
			user := slices.IndexFunc(path, func(e Event) bool { return e.Kind == "user" })
			if user < 0 {
				t.Fatal("child task was not saved")
			}
			payload := wire.ParseExact(path[user].Payload)
			if payload["text"] != task || payload["command"] != nil || payload["blocks"] != nil {
				t.Fatalf("saved child task = %v, want only %q", payload, task)
			}
			data, err := os.ReadFile(k.llm.record)
			if err != nil {
				t.Fatal(err)
			}
			requests := strings.Split(strings.TrimSpace(string(data)), "\n")
			if len(requests) != 3 {
				t.Fatalf("got %d model requests, want a parent request, a child request and the parent's reply", len(requests))
			}
			messages := wire.Arr(wire.Parse(requests[1])["messages"])
			if len(messages) == 0 {
				t.Fatal("child model request contained no messages")
			}
			blocks := wire.Arr(wire.Obj(messages[len(messages)-1])["content"])
			if len(blocks) != 1 || wire.Obj(blocks[0])["type"] != "text" || wire.Obj(blocks[0])["text"] != task {
				t.Fatalf("child prompt = %v, want a single text block with %q", blocks, task)
			}
		})
	}
}

func TestFinishedAgentFollowUpUsesItsCurrentProfile(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"agent","input":{"profile":"auditor","task":"First check.","description":"Saved child"}}
{"agent":"auditor","text":"First report."}
{"text":"Parent done."}
`, func(c *Config) {
		c.Titles = false
		c.Model = "anthropic/claude-opus-5-5"
	})
	profile := filepath.Join(dir, ".ada", "agents", "auditor.md")
	if err := os.MkdirAll(filepath.Dir(profile), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(profile, []byte("---\ndescription: Initial profile\neffort: low\n---\nInitial instruction"), 0600); err != nil {
		t.Fatal(err)
	}
	parent, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	if result, err := k.Prompt(t.Context(), parent.ID, Prompt{Text: "Start an auditor"}); err != nil || result.Text != "Parent done." {
		t.Fatalf("initial turn: %+v, %v", result, err)
	}
	children, err := k.Store.List("", parent.ID, 2)
	if err != nil || len(children) != 1 {
		t.Fatalf("saved children: %+v, %v", children, err)
	}
	if err := os.WriteFile(profile, []byte("---\ndescription: Current profile\neffort: medium\ntools: [glob]\n---\nCurrent instruction"), 0600); err != nil {
		t.Fatal(err)
	}
	task := "\u3000/compact Retain the original report\u00a0"
	call, err := json.Marshal(wire.Object{"tool": "agent", "input": wire.Object{
		"to": children[0].ID, "task": task, "context": "invalid", "effort": "invalid",
		"description": "unused name", "type": "missing", "background": true, "isolation": "worktree",
		"output_schema": wire.Object{"type": "object"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	mock := filepath.Join(dir, "followup.jsonl")
	fixture := strings.Join([]string{
		string(call),
		`{"agent":"auditor","text":"Follow-up report."}`,
		`{"text":"Follow-up done."}`,
		string(call),
		`{"agent":"auditor","error":"fixture unavailable","status":400}`,
		`{"text":"Handled the failure."}`,
	}, "\n") + "\n"
	if err := os.WriteFile(mock, []byte(fixture), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ADA_MOCK_SCRIPT", mock)
	cfg := k.Config
	cfg.Subagents = false
	reopened, err := Open(dir, filepath.Join(dir, "session.db"), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	reopened.llm.record = filepath.Join(dir, "followup-requests.jsonl")
	started := make(chan Update, 2)
	result, err := reopened.Prompt(t.Context(), parent.ID, Prompt{Text: "Follow up", Emit: func(u Update) {
		if u.Kind == "agent_start" {
			started <- u
		}
	}})
	if err != nil || result.Text != "Follow-up done." {
		t.Fatalf("follow-up turn: %+v, %v", result, err)
	}
	select {
	case u := <-started:
		if u.SessionID != children[0].ID || u.Text != "Saved child" || u.ParentToolID != "" {
			t.Fatalf("unexpected resumed child: %+v", u)
		}
	default:
		t.Fatal("the saved child did not resume")
	}
	data, err := os.ReadFile(reopened.llm.record)
	if err != nil {
		t.Fatal(err)
	}
	requests := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(requests) != 3 {
		t.Fatalf("got %d model requests during follow-up", len(requests))
	}
	req := wire.Parse(requests[1])
	tools := wire.Arr(req["tools"])
	if wire.Str(wire.Obj(req["output_config"])["effort"]) != "medium" || len(tools) != 1 ||
		wire.Str(wire.Obj(tools[0])["name"]) != "glob" || !strings.Contains(requests[1], "Current instruction") ||
		!strings.Contains(requests[1], task) ||
		!strings.Contains(requests[1], "First report.") || !strings.Contains(requests[2], "Follow-up report.") ||
		strings.Contains(requests[2], "not valid JSON") {
		t.Fatalf("follow-up requests did not preserve the child and its current profile: %v", requests)
	}
	if result, err := reopened.Prompt(t.Context(), parent.ID, Prompt{Text: "Try another follow-up"}); err != nil || result.Text != "Handled the failure." {
		t.Fatalf("parent turn after provider error: %+v, %v", result, err)
	}
	events, err := reopened.Store.Events(parent.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range slices.Backward(events) {
		if event.Kind != "tool_result" {
			continue
		}
		payload := wire.Parse(string(event.Payload))
		if payload["is_error"] != true || !strings.Contains(wire.Str(payload["content"]), "Follow-up report.") {
			t.Fatalf("failed follow-up lost the last report: %v", payload)
		}
		return
	}
	t.Fatal("the failed follow-up did not record a result")
}

func TestAgentProfilesMatchAdvertisedTypes(t *testing.T) {
	t.Setenv("ADA_TRUST_PROJECT", "1")
	k, dir := mockKernel(t, `{"tools":[{"name":"agent","input":{"profile":"","task":"Check the profile name."}},{"name":"agent","input":{"profile":"custom","task":"Answer with no tools."}}]}
{"agent":"custom","tool":"bash","input":{"command":"printf 'unexpected'"}}
{"agent":"custom","text":"Child report."}
{"text":"Parent answer."}
`)
	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(ConfigDir(), "agents", "custom.md"), "---\ndescription: User profile\n---\n")
	write(filepath.Join(dir, ".ada", "agents", "custom.md"), "---\nnetwork: yes\n---\n")
	write(filepath.Join(dir, ".ada", "agents", "alias.md"), "---\nname: renamed\ndescription: \u3000Renamed profile\u00a0\nsteps: 2\n---\n")
	write(filepath.Join(dir, ".ada", "plugins", "agents.js"), `
try {
	ada.registerAgent({name: "broken", description: "Bad plugin", context: "parallel"});
} catch {
	ada.registerAgent({name: "custom", description: "Plugin winner", tools: []});
}
`)
	var list bytes.Buffer
	if err := k.DescribeSession(t.Context(), "", "agents", &list); err != nil {
		t.Fatal(err)
	}
	printed := list.String()
	if strings.Contains(printed, "description is required") || !strings.Contains(printed, "\u3000Renamed profile\u00a0") ||
		!strings.Contains(printed, "Plugin winner") || strings.Contains(printed, "Bad plugin") || strings.Contains(printed, "User profile") {
		t.Fatalf("unexpected profile list:\n%s", printed)
	}
	var reload bytes.Buffer
	defer k.SubscribeNotices(func(update Update) {
		if strings.Contains(update.Text, "agent profile") {
			t.Errorf("profile diagnostic was published as a notice: %+v", update)
		}
	})()
	if err := k.ReloadPlugins(t.Context(), "", &reload); err != nil {
		t.Fatal(err)
	}
	if diagnostic := "custom.md: description is required"; strings.Count(reload.String(), diagnostic) != 1 {
		t.Fatalf("expected one %q in reload output:\n%s", diagnostic, reload.String())
	}
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	k.llm.record = filepath.Join(dir, "requests.jsonl")
	result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Use the registered profile", Mode: "yolo"})
	if err != nil || result.Text != "Parent answer." {
		t.Fatalf("dispatch did not complete: %+v, %v", result, err)
	}
	children, err := k.Store.List("", session.ID, 2)
	if err != nil || len(children) != 1 || children[0].Agent != "custom" {
		t.Fatalf("unexpected children: %+v, %v", children, err)
	}
	records, err := os.ReadFile(k.llm.record)
	if err != nil {
		t.Fatal(err)
	}
	root, next, _ := strings.Cut(string(records), "\n")
	child, _, _ := strings.Cut(next, "\n")
	advertised := ""
	for _, tool := range wire.Arr(wire.Parse(root)["tools"]) {
		meta := wire.Obj(tool)
		if meta["name"] == "agent" {
			schema := wire.Obj(meta["input_schema"])
			advertised = wire.JSON(wire.Obj(wire.Obj(schema["properties"])["profile"])["enum"])
		}
	}
	if advertised != `["tiny","coding","research","general","explore","custom","renamed"]` || len(wire.Arr(wire.Parse(child)["tools"])) != 0 {
		t.Fatalf("unexpected advertised profiles %s or child tool list", advertised)
	}
	events, err := k.Store.Events(children[0].ID, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Kind == "tool_result" && strings.HasPrefix(wire.Str(wire.ParseExact(event.Payload)["content"]), `"bash" is not available`) {
			return
		}
	}
	t.Fatal("an empty tool allowlist did not block a direct tool call")
}

func TestAgentProfileRegistrationOrderAndUnload(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"agent","input":{"profile":"auditor","task":"First check."}}
{"agent":"auditor","text":"First child."}
{"text":"First turn."}
{"tool":"update_profile","input":{}}
{"text":"Updated."}
{"tool":"agent","input":{"profile":"auditor","task":"Second check."}}
{"agent":"auditor","text":"Second child."}
{"text":"Second turn."}
`)
	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	work := filepath.Join(dir, "work [profiles]")
	write(filepath.Join(ConfigDir(), "config.json"), `{"titles":false}`)
	profileFile := filepath.Join(dir, ".ada", "agents", "file.md")
	write(profileFile, "---\ndescription: Original file profile\n---\n")
	write(filepath.Join(work, ".ada", "agents", "file.md"), "---\ndescription: Selected workspace profile\n---\n")
	first, second, broken := filepath.Join(work, "first.js"), filepath.Join(work, "second.js"), filepath.Join(work, "broken.js")
	write(first, `
ada.registerAgent({name:"auditor", description:"First definition"});
ada.registerAgent({name:"removed", description:"Previous owner"});
ada.registerAgent({name:"survivor", description:"Surviving profile"});
ada.registerTool({name:"update_profile"}, () => {
  ada.registerAgent({name:"auditor", description:"Updated definition", prompt:"UPDATED-PROFILE", tools:["read"]});
  return "updated";
});
`)
	write(second, `ada.registerAgent({name:"auditor", description:"Second definition", prompt:"SECOND-PROFILE", tools:["glob"]});`)
	write(broken, `
ada.registerAgent({name:"file", description:"Failed file override"});
ada.registerAgent({name:"removed", description:"Failed plugin override"});
ada.log("reload profiles fixture");
throw Error("fixture profile load failed");
`)
	defer k.SubscribeNotices(func(u Update) {
		if u.Text == "broken: reload profiles fixture" {
			if err := os.WriteFile(profileFile, []byte("---\ndescription: Reloaded file profile\n---\n"), 0600); err != nil {
				t.Errorf("updating profile on disk: %v", err)
			}
		}
	})()
	k.PluginPaths = []string{first, second, broken}
	k.llm.record = filepath.Join(dir, "requests.jsonl")
	session, err := k.NewSession(work)
	if err != nil {
		t.Fatal(err)
	}
	list := func(auditor string) string {
		t.Helper()
		var out bytes.Buffer
		if err := k.DescribeSession(t.Context(), session.ID, "agents", &out); err != nil {
			t.Fatal(err)
		}
		listed := out.String()
		if !strings.Contains(listed, auditor) || !strings.Contains(listed, "Reloaded file profile") ||
			!strings.Contains(listed, "Surviving profile") || strings.Contains(listed, "Previous owner") ||
			strings.Contains(listed, "Failed file override") || strings.Contains(listed, "Failed plugin override") ||
			strings.Contains(listed, "Selected workspace profile") {
			t.Fatalf("unexpected profiles:\n%s", listed)
		}
		return listed
	}
	if initial := list("Second definition"); !strings.Contains(initial, "fixture profile load failed") {
		t.Fatalf("missing load error: %s", initial)
	}
	for _, prompt := range []string{"Start a child", "Update the profile", "Start the next child"} {
		if result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: prompt}); err != nil || result.Stop != "end_turn" {
			t.Fatalf("prompt %q returned %+v, %v", prompt, result, err)
		}
	}
	list("Updated definition")
	records, err := os.ReadFile(k.llm.record)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"SECOND-PROFILE:glob", "UPDATED-PROFILE:read"}
	var actual []string
	for line := range strings.SplitSeq(string(records), "\n") {
		for _, marker := range []string{"SECOND-PROFILE", "UPDATED-PROFILE"} {
			if !strings.Contains(line, marker) {
				continue
			}
			var names []string
			for _, tool := range wire.Arr(wire.Parse(line)["tools"]) {
				names = append(names, wire.Str(wire.Obj(tool)["name"]))
			}
			actual = append(actual, marker+":"+strings.Join(names, ","))
		}
	}
	if !slices.Equal(actual, want) {
		t.Fatalf("child profiles and tools = %v, want %v", actual, want)
	}
}

func TestAgentQueueAcrossSessions(t *testing.T) {
	k, _ := mockKernel(t, `{"tool":"agent","input":{"description":"A","task":"Hold.","profile":"explore","background":true}}
{"text":"A acknowledged."}
{"tool":"agent","input":{"description":"B","task":"Skip.","profile":"explore","background":true}}
{"text":"B acknowledged."}
{"tool":"agent","input":{"description":"C","task":"Wait in front.","profile":"explore"}}
{"tool":"agent","input":{"description":"D","task":"Wait in back.","profile":"explore","background":true}}
{"text":"D acknowledged."}
{"agent":"explore","text":"Holding."}
{"agent":"explore","text":"C report."}
{"agent":"explore","text":"D report."}
{"text":"Report accepted."}
{"text":"Report accepted."}
{"text":"Report accepted."}
{"text":"Report accepted."}
`, func(c *Config) { c.SubagentParallel = 1 })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	admissions := make(chan Update, 4)
	started := make(chan string, 4)
	release := make(chan struct{})
	defer k.Subscribe(func(u Update) {
		if u.Kind == "agent_start" {
			started <- u.Text
			if u.Text == "A" {
				admissions <- u
			}
		}
		if u.Kind == "agent_status" {
			admissions <- u
		}
		if u.Kind == "text" && u.Agent == "explore" && u.Text == "Holding." {
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
	})()
	children := map[string]string{}
	parents := map[string]Session{}
	var foreground <-chan Result
	for _, title := range []string{"A", "B", "C", "D"} {
		session, err := k.NewSession("")
		if err != nil {
			t.Fatal(err)
		}
		parents[title] = session
		results, err := k.Start(ctx, session.ID, Prompt{Text: "Start " + title})
		if err != nil {
			t.Fatal(err)
		}
		select {
		case update := <-admissions:
			children[title] = update.SessionID
			want := "queued"
			if title == "A" {
				want = "running"
			}
			if state := k.agentState(update.SessionID); state != want || update.ParentSessionID != session.ID {
				t.Fatalf("agent %s has state %q, want %q", title, state, want)
			}
		case <-ctx.Done():
			t.Fatalf("agent %s was not admitted or queued", title)
		}
		if title == "C" {
			foreground = results
			if !k.Running(session.ID) {
				t.Fatal("foreground tool call finished while its child was queued")
			}
		} else {
			select {
			case r := <-results:
				if r.IsError {
					t.Fatalf("parent %s: %+v", title, r)
				}
			case <-ctx.Done():
				t.Fatalf("parent %s waited for a background child", title)
			}
		}
	}
	if k.Cancel(children["B"]) {
		t.Fatal("the running-turn cancellation API accepted a queued child")
	}
	if count := k.StopAgents(parents["A"].ID, children["B"]); count != 0 {
		t.Fatalf("stopped %d agents from a different session", count)
	}
	stop := wire.Block{Input: wire.Object{"to": children["B"], "stop": true}}
	if r := k.agent(ctx, Scope{Session: parents["B"]}, stop); r.IsError {
		t.Fatalf("the parent could not stop its queued child: %+v", r)
	}
	k.waitIdle(ctx, parents["B"].ID)
	events, err := k.Store.Events(parents["B"].ID, true)
	if err != nil {
		t.Fatal(err)
	}
	cancelledReports := 0
	for _, e := range events {
		if e.Kind == "agent_report" && wire.Parse(string(e.Payload))["status"] == "cancelled" {
			cancelledReports++
		}
	}
	if cancelledReports != 1 {
		t.Fatalf("saved %d cancellation reports, want one", cancelledReports)
	}
	close(release)
	select {
	case r := <-foreground:
		if r.IsError {
			t.Fatalf("foreground parent: %+v", r)
		}
	case <-ctx.Done():
		t.Fatal("foreground child did not run")
	}
	for _, parent := range parents {
		k.waitIdle(ctx, parent.ID)
	}
	var order []string
	for len(started) > 0 {
		order = append(order, <-started)
	}
	if got := strings.Join(order, ","); got != "A,C,D" {
		t.Fatalf("started %s, want A,C,D", got)
	}
}

func TestQueuedAgentPublishesStartAndPreviousResultBeforeWorking(t *testing.T) {
	k, _ := mockKernel(t, `{"tools":[{"name":"agent","input":{"description":"First child","task":"Hold."}},{"name":"agent","input":{"description":"Second child","task":"Finish."}}]}
{"agent":"general","text":"Holding"}
{"agent":"general","text":"Fast"}
{"text":"Parent done."}
`, func(c *Config) {
		c.SubagentParallel = 1
		c.Titles = false
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	parent, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	queued, allowFirst := make(chan struct{}), make(chan struct{})
	announcing, allowAnnouncement := make(chan struct{}), make(chan struct{})
	publishingResult, allowResult := make(chan struct{}), make(chan struct{})
	nextReply := make(chan struct{})
	toolResults := make(chan Update, 2)
	unsubscribe := k.Subscribe(func(u Update) {
		switch {
		case u.Kind == "text" && u.Agent == "general" && u.Text == "Holding":
			select {
			case <-allowFirst:
			case <-ctx.Done():
			}
		case u.Kind == "agent_status" && u.ParentSessionID == parent.ID:
			close(queued)
		case u.Kind == "agent_start" && u.Text == "Second child":
			close(announcing)
			select {
			case <-allowAnnouncement:
			case <-ctx.Done():
			}
		case u.Kind == "tool_result" && u.SessionID == parent.ID && u.ToolName == "agent":
			toolResults <- u
			if strings.Contains(u.Text, "Holding") {
				close(publishingResult)
				select {
				case <-allowResult:
				case <-ctx.Done():
				}
			}
		case u.Kind == "text" && u.Agent == "general" && u.Text == "Fast":
			close(nextReply)
		}
	})
	defer unsubscribe()
	results, err := k.Start(ctx, parent.ID, Prompt{Text: "Start both children."})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-queued:
		close(allowFirst)
	case <-ctx.Done():
		t.Fatal("second child was not queued")
	}
	select {
	case <-announcing:
	case <-ctx.Done():
		t.Fatal("queued child did not start")
	}
	select {
	case update := <-toolResults:
		t.Fatalf("parent received a result during the start announcement: %s", update.Text)
	case <-time.After(75 * time.Millisecond):
		close(allowAnnouncement)
	}
	select {
	case <-publishingResult:
	case <-ctx.Done():
		t.Fatal("first tool result was not published")
	}
	select {
	case <-nextReply:
		t.Fatal("second child replied before the first tool result was published")
	case <-time.After(75 * time.Millisecond):
		close(allowResult)
	}
	select {
	case result := <-results:
		if result.Stop != "end_turn" || len(toolResults) != 2 {
			t.Fatalf("turn stopped with %q and %d tool results", result.Stop, len(toolResults))
		}
	case <-ctx.Done():
		t.Fatal("parent did not finish")
	}
}

func TestQueuedFollowUpOnlyAnnouncesItsStartAndEnd(t *testing.T) {
	const childID = "s_000000000000000000000001"
	k, dir := mockKernel(t, `{"tools":[{"name":"agent","input":{"profile":"explore","task":"Hold the slot."}},{"name":"agent","input":{"profile":"explore","task":"Start another child."}},{"name":"agent","input":{"to":"`+childID+`","task":"Continue the check."}}]}
{"agent":"explore","text":"Holding","delay_ms":250}
{"agent":"explore","text":"New check complete."}
{"agent":"general","text":"Continued check complete."}
{"text":"All checks finished."}
`, func(c *Config) {
		c.SubagentParallel = 1
		c.Titles = false
	})
	parent, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	child := Session{ID: childID, ParentSession: parent.ID, CWD: dir, Agent: "general", Title: "Earlier check"}
	if _, err := k.Store.spawnChild(t.Context(), child, wire.Object{"child": childID, "agent": child.Agent}, nil); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	updates := make(chan Update, 10)
	result, err := k.Prompt(ctx, parent.ID, Prompt{Text: "Run the checks.", Emit: func(u Update) {
		if u.Kind == "agent_status" || u.SessionID == childID && (u.Kind == "agent_start" || u.Kind == "agent_end") {
			updates <- u
		}
	}})
	if err != nil || result.Text != "All checks finished." || k.LastReport(childID) != "Continued check complete." {
		t.Fatalf("follow-up did not finish: %+v, %v", result, err)
	}
	close(updates)
	var events []string
	for u := range updates {
		if u.Kind == "agent_status" && u.SessionID != childID && u.Agent == "explore" {
			events = append(events, "new child queued")
		} else {
			events = append(events, u.Kind)
		}
	}
	if want := []string{"new child queued", "agent_start", "agent_end"}; !slices.Equal(events, want) {
		t.Fatalf("agent events = %q, want %q", events, want)
	}
}

func TestNestedBackgroundAgentReleasesQueueSlot(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"agent","input":{"profile":"manager","task":"Delegate."}}
{"agent":"manager","tool":"agent","input":{"profile":"explore","task":"Look around.","background":true}}
{"agent":"manager","text":"Delegated."}
{"agent":"explore","tool":"read","input":{"path":"README.md"}}
{"agent":"explore","text":"All clear.","delay_ms":200}
{"text":"Manager acknowledged."}
{"text":"Nested report received."}
`, func(c *Config) {
		c.SubagentParallel = 1
		c.SubagentDepth = 2
	})
	profiles := filepath.Join(dir, ".ada", "agents")
	if err := os.MkdirAll(profiles, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profiles, "manager.md"), []byte("---\ndescription: Delegates work\nspawn: true\ntools: [agent]\n---\nDelegate work.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	result, err := k.Prompt(ctx, session.ID, Prompt{Text: "Delegate"})
	if err != nil || result.Text != "Manager acknowledged." {
		t.Fatalf("parent did not finish: %+v, %v", result, err)
	}
	children, err := k.Store.List("", session.ID, 2)
	if err != nil || len(children) != 1 {
		t.Fatalf("expected one manager: %+v, %v", children, err)
	}
	if got := k.LastReport(children[0].ID); got != "Nested report received." {
		t.Fatalf("the parent returned before its nested agent reported back: %q", got)
	}
	nested, err := k.Store.List("", children[0].ID, 2)
	if err != nil || len(nested) != 1 {
		t.Fatalf("expected one nested agent: %+v, %v", nested, err)
	}
	events, err := k.Store.Events(nested[0].ID, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Kind == "tool_result" && strings.HasPrefix(wire.Str(wire.ParseExact(event.Payload)["content"]), `"read" is not available`) {
			return
		}
	}
	t.Fatal("nested agent did not inherit the manager's tool allowlist")
}

func TestBlockingPromptResumesDetachedReportOnTheNextCall(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"agent","input":{"profile":"manager","task":"Delegate the check."}}
{"agent":"manager","tool":"agent","input":{"task":"Write a local note.","background":true}}
{"agent":"manager","text":"Delegated."}
{"agent":"general","tool":"write","input":{"path":"note.txt","content":"Checked."},"delay_ms":100}
{"agent":"general","text":"Note written."}
{"text":"First reply."}
{"text":"Second reply.","delay_ms":500}
{"text":"Nested report received."}
`, func(c *Config) {
		c.Titles = false
		c.SubagentParallel, c.SubagentDepth = 1, 2
	})
	writeConfigFixture(t, filepath.Join(dir, ".ada", "agents", "manager.md"), "---\ndescription: Delegate a check\nspawn: true\n---\nDelegate the check.\n")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	parent, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	first, err := k.Prompt(ctx, parent.ID, Prompt{Text: "Start the check.", Mode: "ask", DirectReportsOnly: true})
	if err != nil || first.Text != "First reply." {
		t.Fatalf("first prompt: %+v, %v", first, err)
	}
	children, err := k.Store.Children(parent.ID)
	if err != nil || len(children) != 1 {
		t.Fatalf("manager session: %+v, %v", children, err)
	}
	manager := children[0]
	select {
	case <-time.After(250 * time.Millisecond):
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if text := k.LastReport(manager.ID); text != "Delegated." || !k.HasBackgroundWork() {
		t.Fatalf("detached work advanced between prompts: %q", text)
	}
	var writes atomic.Int32
	second, err := k.Prompt(ctx, parent.ID, Prompt{Text: "Check progress.", Mode: "ask", DirectReportsOnly: true, Approve: func(_ context.Context, ask Ask) Answer {
		if ask.Tool == "write" {
			writes.Add(1)
		}
		return Allow
	}})
	if err != nil || second.Text != "Second reply." || writes.Load() != 1 {
		t.Fatalf("second prompt: %+v, %v, write approvals %d", second, err, writes.Load())
	}
	content, err := os.ReadFile(filepath.Join(dir, "note.txt"))
	if err != nil || string(content) != "Checked." || k.LastReport(manager.ID) != "Nested report received." {
		t.Fatalf("resumed nested work: note %q, %v, report %q", content, err, k.LastReport(manager.ID))
	}
}

func TestBlockingPromptSavesReadyNestedReportBeforeReturning(t *testing.T) {
	for _, client := range []string{"full-id", "prefix"} {
		t.Run(client, func(t *testing.T) {
			k, dir := mockKernel(t, `{"tool":"agent","input":{"profile":"manager","task":"Delegate the check."}}
{"agent":"manager","tool":"agent","input":{"task":"Check the note.","background":true}}
{"agent":"manager","text":"Delegated."}
{"agent":"general","text":"Note checked."}
{"text":"First reply."}
{"text":"Nested report received."}
{"text":"Second reply.","delay_ms":150}
`, func(c *Config) {
				c.Titles = false
				c.SubagentParallel, c.SubagentDepth = 1, 2
			})
			k.orderedTurnEvents = true
			writeConfigFixture(t, filepath.Join(dir, ".ada", "agents", "manager.md"), "---\ndescription: Delegate a check\nspawn: true\n---\nDelegate the check.\n")
			parent, err := k.NewSession("")
			if err != nil {
				t.Fatal(err)
			}
			sessionID := parent.ID
			if client == "prefix" {
				sessionID = sessionID[:len(sessionID)-8]
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var mu sync.Mutex
			var activity []string
			first, err := k.Prompt(ctx, sessionID, Prompt{Text: "Start the check.", DirectReportsOnly: true, Emit: func(u Update) {
				mu.Lock()
				defer mu.Unlock()
				switch {
				case u.SessionID == parent.ID && u.Kind == "turn_end":
					activity = append(activity, "parent finished")
				case u.Agent == "general" && u.Kind == "agent_end":
					activity = append(activity, "worker finished")
				case u.BackgroundReport && u.Kind == "turn_start":
					activity = append(activity, "report turn started")
				}
			}})
			if err != nil || first.Text != "First reply." {
				t.Fatalf("first prompt: %+v, %v", first, err)
			}
			mu.Lock()
			observed := slices.Clone(activity)
			mu.Unlock()
			if want := []string{"parent finished", "worker finished"}; !slices.Equal(observed, want) {
				t.Fatalf("before returning: %q, want %q", observed, want)
			}
			children, err := k.Store.Children(parent.ID)
			if err != nil || len(children) != 1 {
				t.Fatalf("manager session: %+v, %v", children, err)
			}
			manager := children[0].ID
			events, err := k.Store.Events(manager, true)
			if err != nil || len(events) == 0 {
				t.Fatalf("manager events: %+v, %v", events, err)
			}
			last := events[len(events)-1]
			if last.Kind != "agent_report" || wire.ParseExact(last.Payload)["report"] != "Note checked." {
				t.Fatalf("last event before returning = %s %s", last.Kind, last.Payload)
			}
			second, err := k.Prompt(ctx, sessionID, Prompt{Text: "Check progress.", DirectReportsOnly: true})
			if err != nil || second.Text != "Second reply." || k.LastReport(manager) != "Nested report received." {
				t.Fatalf("second prompt: %+v, %v, report %q", second, err, k.LastReport(manager))
			}
		})
	}
}

func TestNestedAgentWithZeroStepsUsesConfiguredBudget(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"agent","input":{"profile":"manager","task":"Delegate the fixture."}}
{"agent":"manager","tool":"agent","input":{"profile":"worker","task":"Read the fixtures."}}
{"agent":"worker","tool":"read","input":{"path":"a.txt"}}
{"agent":"worker","tool":"read","input":{"path":"b.txt"}}
{"agent":"worker","tool":"read","input":{"path":"c.txt"}}
{"agent":"manager","text":"Manager finished."}
{"text":"Parent finished."}
`, func(c *Config) {
		c.Titles = false
		c.MaxSteps, c.SubagentDepth = 2, 2
	})
	profiles := filepath.Join(dir, ".ada", "agents")
	writeConfigFixture(t, filepath.Join(profiles, "manager.md"), "---\ndescription: Delegate the fixture\nspawn: true\nmax_steps: 1\ntools: [agent, read]\n---\n")
	writeConfigFixture(t, filepath.Join(profiles, "worker.md"), "---\ndescription: Read files\nmax_steps: 0\ntools: [read]\n---\n")
	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		writeConfigFixture(t, filepath.Join(dir, name), "Contents of "+name)
	}
	parent, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	if result, err := k.Prompt(t.Context(), parent.ID, Prompt{Text: "Delegate the fixture."}); err != nil || result.Text != "Parent finished." {
		t.Fatalf("parent prompt: %+v, %v", result, err)
	}
	oneChild := func(id string) Session {
		t.Helper()
		children, err := k.Store.Children(id)
		if err != nil || len(children) != 1 {
			t.Fatalf("expected a child of %s: %v, %v", id, children, err)
		}
		return children[0]
	}
	worker := oneChild(oneChild(parent.ID).ID)
	events, err := k.Store.Events(worker.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	var reads []string
	for _, event := range events {
		if event.Kind == "tool_result" {
			payload := wire.ParseExact(event.Payload)
			if payload["is_error"] != true {
				reads = append(reads, wire.Str(payload["content"]))
			}
		}
	}
	if len(reads) != 2 || !strings.Contains(reads[0], "Contents of a.txt") || !strings.Contains(reads[1], "Contents of b.txt") {
		t.Fatalf("worker should use the two-step process budget: %v", reads)
	}
}

func TestAgentReportJSONValidation(t *testing.T) {
	for _, tc := range []struct {
		name, report string
		valid        bool
	}{
		{"fenced report", "```json\n{\"finding\":\"ready\"}\n```", true},
		{"escaped duplicate key", `{"result":{"detail":1,"de\u0074ail":2}}`, false},
		{"unpaired surrogate", `{"message":"\ud800"}`, false},
		{"paired surrogate", `{"message":"\ud83d\ude80"}`, true},
		{"null", "null", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := validAgentReportJSON(tc.report); got != tc.valid {
				t.Errorf("report %q validity = %t, want %t", tc.report, got, tc.valid)
			}
		})
	}
}

func TestAgentStructuredReportAndUsage(t *testing.T) {
	k, dir := mockKernel(t, `{"content":[{"type":"tool_use","name":"glob","id":"sibling","input":{"pattern":"*"},"_provider_fixture":1e400},{"type":"tool_use","name":"agent","id":"fork-call","input":{"task":"/compact","profile":"auditor","output_schema":true}}]}
{"agent":"auditor","tool":"write","input":{"path":"blocked.txt","content":"fixture"}}
{"agent":"auditor","content":[{"type":"text","text":"Found","_provider_fixture":1e400},{"type":"text","text":"seven."}]}
{"text":"Done."}
`, func(c *Config) { c.Titles = false })
	dirname := filepath.Join(dir, ".ada", "agents")
	if err := os.MkdirAll(dirname, 0700); err != nil {
		t.Fatal(err)
	}
	profile := "---\ndescription: Count the items\ncontext: fork\ntools: [read]\n---\nAgent-specific instruction.\n"
	if err := os.WriteFile(filepath.Join(dirname, "auditor.md"), []byte(profile), 0600); err != nil {
		t.Fatal(err)
	}
	plugin := filepath.Join(dir, "prompts.js")
	if err := os.WriteFile(plugin, []byte(`
ada.on("user_prompt", ({agent}) => agent === "auditor" ? {block:"unexpected fork prompt"} : undefined);
`), 0600); err != nil {
		t.Fatal(err)
	}
	k.PluginPaths = []string{plugin}
	k.llm.record = filepath.Join(dir, "requests.jsonl")
	s, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	r, err := k.Prompt(context.Background(), s.ID, Prompt{Text: "Count items"})
	if err != nil {
		t.Fatal(err)
	}
	children, err := k.Store.List("", s.ID, 10)
	if err != nil || len(children) != 1 {
		t.Fatalf("children: %#v: %v", children, err)
	}
	path, err := k.Store.Events(children[0].ID, true)
	if err != nil {
		t.Fatal(err)
	}
	start := slices.IndexFunc(path, func(e Event) bool { return e.Session == children[0].ID })
	if start < 1 || start+1 >= len(path) || path[start-1].Kind != "assistant" {
		t.Fatalf("the child's startup history does not branch at the parent's assistant event: %+v", path)
	}
	for i, want := range [][2]string{{"fork-call", "agent"}, {"sibling", "glob"}} {
		event := path[start+i]
		payload := wire.Parse(string(event.Payload))
		if event.Kind != "tool_result" || event.Tainted || event.Parent != path[start+i-1].ID ||
			payload["tool_use_id"] != want[0] || payload["name"] != want[1] || payload["is_error"] != false {
			t.Fatalf("fork startup result %d = %+v, %v", i, event, payload)
		}
	}
	if slices.ContainsFunc(path[start:], func(e Event) bool { return e.Kind == "user" }) {
		t.Fatal("the fork stored its startup task as a user prompt")
	}
	var total Usage
	for _, id := range []string{s.ID, children[0].ID} {
		events, err := k.Store.Events(id, false)
		if err != nil {
			t.Fatal(err)
		}
		for _, event := range events {
			total.Input += event.TokensIn
			total.Output += event.TokensOut
		}
	}
	if r.Usage != total || total.Input == 0 || total.Output == 0 {
		t.Fatalf("result usage %#v, stored usage %#v", r.Usage, total)
	}
	requests, err := os.ReadFile(k.llm.record)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(requests)), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected four model requests, got %d", len(lines))
	}
	parent, child := wire.ParseExact([]byte(lines[0])), wire.ParseExact([]byte(lines[1]))
	if wire.JSON(parent["tools"]) != wire.JSON(child["tools"]) || wire.JSON(parent["system"]) != wire.JSON(child["system"]) {
		t.Fatal("the fork lost its parent's system prompt or tool catalog")
	}
	messages := wire.Arr(child["messages"])
	last := wire.Arr(wire.Obj(messages[len(messages)-1])["content"])
	if len(last) != 2 {
		t.Fatalf("expected two inherited call results, got %v", last)
	}
	own := wire.Str(wire.Obj(last[0])["content"])
	if !strings.HasPrefix(own, "You are now a forked sub-agent (auditor)") ||
		!strings.Contains(own, "Your task:\n\n/compact") ||
		!strings.Contains(own, "Instructions for this agent type:\nAgent-specific instruction.") ||
		!strings.Contains(own, "matching this JSON Schema:\ntrue") ||
		wire.Obj(last[1])["content"] != "(handled by the parent agent; not visible to you)" {
		t.Fatalf("fork task and sibling result = %v", last)
	}
	if _, err := os.Stat(filepath.Join(dir, "blocked.txt")); !errors.Is(err, os.ErrNotExist) ||
		!strings.Contains(lines[2], `\"write\" is not available to the auditor agent`) {
		t.Fatal("the fork ran a tool outside its profile's allowlist")
	}
	if !strings.Contains(lines[3], "Found\\nseven.\\n(note: the report is not valid JSON for the requested output_schema)") {
		t.Fatal("the child report lost the line break or invalid JSON note")
	}
}

func TestForkReadsUpdatedParentInstructions(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"agent","input":{"profile":"fixture","task":"Update the local instruction fixture."}}
{"agent":"fixture","tool":"write","input":{"path":"AGENTS.md","content":"Current fork instructions.\n"}}
{"agent":"fixture","text":"Child finished."}
{"text":"Parent finished."}
`, func(c *Config) { c.Titles, c.Skills.Shared = false, new(false) })
	profiles := filepath.Join(dir, ".ada", "agents")
	if err := os.MkdirAll(profiles, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profiles, "fixture.md"), []byte("---\ndescription: Update the local instructions\ncontext: fork\ntools: [write]\n---\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("Original fork instructions.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	k.llm.record = filepath.Join(dir, "requests.jsonl")
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Run the fork fixture.", Mode: "yolo"})
	if err != nil || result.Text != "Parent finished." {
		t.Fatalf("fork fixture: %+v, %v", result, err)
	}
	requests, err := os.ReadFile(k.llm.record)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(requests), "\n"), "\n")
	if len(lines) != 4 {
		t.Fatalf("recorded %d requests, want 4", len(lines))
	}
	for i, want := range []string{"Original", "Original", "Current", "Current"} {
		system := wire.JSON(wire.Parse(lines[i])["system"])
		if !strings.Contains(system, want+" fork instructions.") || !strings.Contains(system, "You are Ada, an agent") {
			t.Errorf("request %d did not use the parent's %s instruction file", i+1, strings.ToLower(want))
		}
	}
}

func TestRewindAgentEditsAcrossDirectTurns(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"agent","input":{"task":"Edit the file twice."}}
{"agent":"general","tool":"write","input":{"path":"note.txt","content":"one"}}
{"agent":"general","tool":"edit","input":{"path":"note.txt","old_string":"one","new_string":"two"}}
{"agent":"general","text":"Edited."}
{"text":"Done."}
{"tool":"agent","input":{"task":"Edit the note and create another file."}}
{"agent":"general","tool":"write","input":{"path":"note.txt","content":"three"}}
{"agent":"general","tool":"write","input":{"path":"new.txt","content":"new file"}}
{"agent":"general","text":"Both files updated."}
{"text":"Follow-up done."}
`)
	ctx := t.Context()
	s, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "note.txt")
	write := func(text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("base")
	if r, err := k.Prompt(ctx, s.ID, Prompt{Mode: "yolo", Text: "Delegate"}); err != nil || r.Text != "Done." {
		t.Fatalf("%#v: %v", r, err)
	}
	parent, err := k.Store.Events(s.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	children, err := k.Store.List("", s.ID, 10)
	if err != nil || len(children) != 1 {
		t.Fatalf("children: %#v: %v", children, err)
	}
	if r, err := k.Prompt(ctx, children[0].ID, Prompt{Mode: "yolo", Text: "Continue the child session"}); err != nil || r.Text != "Follow-up done." {
		t.Fatalf("direct child prompt: %#v: %v", r, err)
	}
	newPath := filepath.Join(dir, "new.txt")
	rewind := func(target, content string, created bool) {
		t.Helper()
		result, err := k.Rewind(s.ID, target, true, false)
		if err != nil || !slices.Equal(result.Restored, []string{path, newPath}) || len(result.Conflicts)+len(result.Failed) != 0 {
			t.Fatalf("rewind %s: %#v: %v", target, result, err)
		}
		if b, err := os.ReadFile(path); err != nil || string(b) != content {
			t.Fatalf("rewind %s: file %q, want %q: %v", target, b, content, err)
		}
		b, err := os.ReadFile(newPath)
		if created && (err != nil || string(b) != "new file") || !created && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("rewind %s: created file %q: %v", target, b, err)
		}
	}
	start, end := parent[0].ID, parent[len(parent)-1].ID
	rewind(start, "base", false)
	rewind(end, "three", true)
	write("manual")
	result, err := k.Rewind(s.ID, start, true, false)
	if err != nil || !slices.Equal(result.Conflicts, []string{path}) || !slices.Equal(result.Restored, []string{newPath}) || len(result.Failed) != 0 {
		t.Fatalf("manual edit: %#v: %v", result, err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "manual" {
		t.Fatalf("manual file: %q: %v", b, err)
	}
	if err = os.Remove(path); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(dir, "other.txt")
	if err = os.WriteFile(other, []byte("safe"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(other, path); err != nil {
		t.Fatal(err)
	}
	result, err = k.Rewind(s.ID, end, true, true)
	if err != nil || !slices.Equal(result.Failed, []string{path}) || !slices.Equal(result.Restored, []string{newPath}) || len(result.Conflicts) != 0 {
		t.Fatalf("symlink: %#v: %v", result, err)
	}
	if b, err := os.ReadFile(other); err != nil || string(b) != "safe" {
		t.Fatalf("symlink target: %q: %v", b, err)
	}
}
