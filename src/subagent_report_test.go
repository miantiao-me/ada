package ada

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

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

func TestBackgroundAgentStartsOnceAtParentStepLimit(t *testing.T) {
	k, _ := mockKernel(t, `{"tool":"agent","input":{"task":"Check once","background":true}}
{"agent":"general","text":"Checked."}
{"text":"Report read."}`, func(c *Config) { c.Titles, c.MaxSteps = false, 1 })
	k.orderedTurnEvents = true
	parent, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var completed atomic.Int32
	result, err := k.Prompt(ctx, parent.ID, Prompt{Text: "Delegate.", Emit: func(u Update) {
		if u.Kind == "agent_end" {
			completed.Add(1)
		}
	}})
	if err != nil || ctx.Err() != nil || completed.Load() != 1 || result.Stop != "max_steps" {
		t.Fatalf("result = %+v, completed = %d, err = %v, ctx = %v", result, completed.Load(), err, ctx.Err())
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
