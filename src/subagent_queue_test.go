package ada

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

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
			if state := k.agentState(update.SessionID); string(state) != want || update.ParentSessionID != session.ID {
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
