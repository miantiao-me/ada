package ada

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

func TestDelegationKeepsOneCopyOfLongTask(t *testing.T) {
	task := strings.Repeat("Check the sample. ", 40) + "Look for evidence."
	for _, mode := range []string{"fresh", "fork"} {
		t.Run(mode, func(t *testing.T) {
			fixture := wire.JSON(wire.Object{"tool": "agent", "input": wire.Object{"task": task, "context": mode}}) + "\n" + `{"agent":"general","text":"Child done."}
{"text":"Done."}`
			k, dir := mockKernel(t, fixture, func(c *Config) { c.Titles = false; c.Model = "anthropic/claude-opus-5-5" })
			_, requests := runProfile(t, k, dir, "coding")
			if len(requests) != 3 {
				t.Fatalf("got %d model calls", len(requests))
			}
			messages := wire.JSON(requests[1]["messages"])
			if strings.Count(messages, task) != 1 || strings.Contains(messages, "Check the workspace.") != (mode == "fork") {
				t.Fatalf("unexpected inherited context in %s", mode)
			}
		})
	}
}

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
	write(filepath.Join(dir, ".ada", "agents", "custom.md"), "---\nnetwork: true\n---\n")
	write(filepath.Join(dir, ".ada", "agents", "alias.md"), "---\nname: renamed\ndescription: \u3000Renamed profile\u00a0\nmax_steps: 2\n---\n")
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
		strings.Count(own, "Agent-specific instruction.") != 1 ||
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
