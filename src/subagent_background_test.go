package ada

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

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
		if strings.Contains(request, "You are an Ada sub-agent") {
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
	if state := k.agentState(child); state != "done" || k.StopAgents(parent.ID, child) != 0 {
		t.Fatalf("finished child with a pending report is still active, state = %q", state)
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
