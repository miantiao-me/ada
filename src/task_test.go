package ada

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

func TestTaskPromptJSON(t *testing.T) {
	p := Prompt{Text: "review", Task: TaskOptions{MaxSteps: 3}, OnTask: func(string) {}, OnSteer: func(string) {}}
	data, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	var saved Prompt
	if err := json.Unmarshal(data, &saved); err != nil || saved.Task.MaxSteps != 3 || saved.Text != p.Text {
		t.Fatal(saved, err)
	}
}

func TestTaskBudgets(t *testing.T) {
	for _, test := range []struct {
		name, script string
		task         TaskOptions
	}{
		{"token limit blocks side effects", "{\"tool\":\"write\",\"input\":{\"path\":\"bad\",\"content\":\"bad\"}}", TaskOptions{MaxTokens: 1}},
		{"tool limit", "{\"tool\":\"read\",\"input\":{\"path\":\"model.jsonl\"}}\n{\"tool\":\"write\",\"input\":{\"path\":\"bad\",\"content\":\"bad\"}}", TaskOptions{MaxTools: 1}},
		{"deadline", "{\"text\":\"late\",\"delay_ms\":500}", TaskOptions{TimeoutMS: 50}},
	} {
		t.Run(test.name, func(t *testing.T) {
			k, dir := mockKernel(t, test.script)
			s, err := k.NewSession(dir)
			if err != nil {
				t.Fatal(err)
			}
			r, err := k.Prompt(t.Context(), s.ID, Prompt{Text: "task", Task: test.task, Mode: "yolo"})
			if err == nil || r.Stop != "budget" {
				t.Fatal(r, err)
			}
			if _, err := os.Stat(filepath.Join(dir, "bad")); !os.IsNotExist(err) {
				t.Fatal("unexpected write", err)
			}
		})
	}
}

func TestTaskTimeBudgetInModelRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		k, dir := mockKernel(t, `{"tool":"read","input":{"path":"model.jsonl"},"delay_ms":7000}
{"tool":"read","input":{"path":"model.jsonl"},"delay_ms":500}
{"tool":"read","input":{"path":"model.jsonl"},"delay_ms":1500}
{"tool":"read","input":{"path":"model.jsonl"}}
{"text":"done"}`)
		k.llm.record = filepath.Join(dir, "requests.jsonl")
		s, err := k.NewSession(dir)
		if err != nil {
			t.Fatal(err)
		}
		r, err := k.Prompt(t.Context(), s.ID, Prompt{Text: "inspect", Task: TaskOptions{TimeoutMS: 10000}})
		if err != nil || r.Text != "done" {
			t.Fatal(r, err)
		}
		data, err := os.ReadFile(k.llm.record)
		if err != nil {
			t.Fatal(err)
		}
		rows := strings.Split(strings.TrimSpace(string(data)), "\n")
		if len(rows) != 5 {
			t.Fatalf("recorded %d requests", len(rows))
		}
		system := wire.JSON(wire.Parse(rows[0])["system"])
		if !strings.Contains(system, "task_timeout=10s") {
			t.Fatal("missing time limit in initial request")
		}
		for i, count := range []int{0, 1, 1, 2, 2} {
			req := wire.Parse(rows[i])
			if wire.JSON(req["system"]) != system {
				t.Errorf("system prompt changed at step %d", i+1)
			}
			messages := wire.JSON(req["messages"])
			if strings.Count(messages, "Time budget:") != count ||
				strings.Contains(messages, "3.0s remaining") != (count >= 1) ||
				strings.Contains(messages, "1.0s remaining") != (count == 2) {
				t.Errorf("step %d messages = %s", i+1, messages)
			}
		}
	})
}

func TestTaskTimeBudgetAfterRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := Scope{task: &taskRun{}}
		claim := &recoveryClaim{budget: taskBudget{Deadline: time.Now().Add(50 * time.Millisecond)}}
		s.initTaskBudget(TaskOptions{TimeoutMS: 1000}, claim)
		b := newTurnBudget(s, claim, time.Now())
		if note := b.timeNote(s.task); !strings.Contains(note, "50ms remaining. Save") {
			t.Fatalf("expected only the urgent reminder, got %q", note)
		}
		if note := b.timeNote(s.task); note != "" {
			t.Fatalf("repeated reminder: %s", note)
		}
		s.replay = true
		b = newTurnBudget(s, claim, time.Now())
		if note := b.timeNote(s.task); note != "" {
			t.Fatalf("wall-clock reminder during replay: %s", note)
		}
	})
}

func TestToolBudgetAllowsFinalAnswer(t *testing.T) {
	k, dir := mockKernel(t, "{\"tool\":\"read\",\"input\":{\"path\":\"model.jsonl\"}}\n{\"text\":\"done\"}")
	s, _ := k.NewSession(dir)
	r, err := k.Prompt(t.Context(), s.ID, Prompt{Text: "read once", Task: TaskOptions{MaxTools: 1}})
	if err != nil || r.Text != "done" {
		t.Fatal(r, err)
	}
}

func TestFallbackRequiresModelList(t *testing.T) {
	for _, raw := range []string{`"openai/model"`, `[""]`, `[null]`} {
		var cfg Config
		if cfg.ApplyOptions([]byte(`{"model_routes":{"fallback":`+raw+`}}`)) == nil {
			t.Fatalf("accepted invalid fallback %s", raw)
		}
	}
}

func TestRoutesAndFailurePolicy(t *testing.T) {
	for _, status := range []string{"401", "503"} {
		t.Run(status, func(t *testing.T) {
			k, dir := mockKernel(t, "{\"status\":"+status+",\"error\":\"provider error\"}\n{\"text\":\"ok\"}", func(c *Config) {
				if err := c.ApplyOptions([]byte("{\"model_routes\":{\"main\":\"deepseek/deepseek-flash\",\"auxiliary\":\"aux\",\"decision\":\"review\",\"vision\":\"vision\",\"fallback\":[\"openai/gpt-6.2-sol\"]}}")); err != nil {
					t.Fatal(err)
				}
			})
			s, _ := k.NewSession(dir)
			r, err := k.Prompt(t.Context(), s.ID, Prompt{Text: "task"})
			if status == "401" {
				if err == nil || r.Model != k.Config.Model {
					t.Fatal(r, err)
				}
			} else if err != nil || r.Text != "ok" || r.Model != k.Config.Routes.Fallback[0] {
				t.Fatal(r, err)
			}
			if status == "503" && k.LastModel(s.ID) != k.Config.Model {
				t.Fatalf("fallback replaced session model with %q", k.LastModel(s.ID))
			}
			if smallModel(k.Config, k.Config.Model) != "aux" || k.Config.Routes.Decision != "review" {
				t.Fatal(k.Config.Routes)
			}
		})
	}
}

func TestFallbackSkipsDuplicatesAndPersistsAcrossToolSteps(t *testing.T) {
	const primary, first, second = "deepseek/deepseek-flash", "openai/gpt-6.2-sol", "anthropic/claude-opus-5-5"
	k, dir := mockKernel(t, `{"status":503,"error":"busy"}
{"status":429,"error":"slow down"}
{"tool":"read","input":{"path":"model.jsonl"}}
{"text":"done"}`, func(c *Config) {
		c.Titles, c.Model = false, primary
		c.Routes.Fallback = []string{primary, first, primary, first, second}
	})
	s, err := k.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	result, err := k.Prompt(t.Context(), s.ID, Prompt{Text: "read the script"})
	if err != nil || result.Model != second || result.Text != "done" || result.Steps != 2 || k.LastModel(s.ID) != primary {
		t.Fatal(result, err, k.LastModel(s.ID))
	}
	events, err := k.Store.Events(s.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if e.Kind == "assistant" {
			reply := wire.ParseExact(e.Payload)
			if reply["selected_model"] != second || reply["session_model"] != primary || reply["route_reason"] != "fallback" {
				t.Fatalf("unexpected routing metadata: %s", e.Payload)
			}
		}
	}
}

func TestTaskProfileAndHistory(t *testing.T) {
	k, dir := mockKernel(t, "{\"tool\":\"write\",\"input\":{\"path\":\"bad\",\"content\":\"bad\"}}\n{\"text\":\"final\"}")
	writeConfigFixture(t, filepath.Join(dir, ".ada", "agents", "research.md"), "---\ndescription: Research questions\ntools: [read, history_search]\nmode: read-only\n---\nFind sources.")
	s, _ := k.NewSession(dir)
	r, err := k.Prompt(t.Context(), s.ID, Prompt{Text: "gather sources", Task: TaskOptions{Profile: "research"}, Mode: "yolo"})
	if err != nil || r.Text != "final" {
		t.Fatal(r, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "bad")); !os.IsNotExist(err) {
		t.Fatal("profile allowed write")
	}
	e, err := k.Store.Append(t.Context(), s.ID, "user", wire.Object{"text": "first target"}, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.Store.Append(t.Context(), s.ID, "user", wire.Object{"text": "discarded target"}, 0, 0, false); err != nil {
		t.Fatal(err)
	}
	if err := k.Store.MoveHead(s.ID, e.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := k.Store.Append(t.Context(), s.ID, "compaction", wire.Object{"summary": "condensed"}, 0, 0, false); err != nil {
		t.Fatal(err)
	}
	found := k.searchHistory(Scope{Session: s, Config: k.Config}, wire.Object{"query": "TARGET"})
	if !strings.Contains(found.Content, "first target") || strings.Contains(found.Content, "discarded") {
		t.Fatal(found)
	}
}

func TestReadCacheTracksFileIdentity(t *testing.T) {
	k, dir := mockKernel(t, "")
	s, _ := k.NewSession(dir)
	scope := Scope{Config: k.Config, Session: s, state: &scopeState{}}
	scope.Config.CacheReads = true
	path := filepath.Join(dir, "data.txt")
	for _, text := range []string{"one", "two"} {
		next := path + ".tmp"
		writeConfigFixture(t, next, text)
		if err := os.Rename(next, path); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if r := scope.readFile(t.Context(), path, "data.txt", nil); !strings.Contains(r.Content, text) {
				t.Fatal(r)
			}
		}
	}
}

func TestRecoverInterruptedPrompt(t *testing.T) {
	for _, unsettled := range []bool{false, true} {
		k, dir := mockKernel(t, "{\"text\":\"safe\"}")
		s, _ := k.NewSession(dir)
		e, err := k.Store.Append(t.Context(), s.ID, "user", wire.Object{"text": "start", "task_policy": taskPolicy{Sandbox: "off", Network: true}}, 0, 0, false)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = k.Store.Append(t.Context(), s.ID, "assistant", wire.Object{"content": []wire.Block{{Type: "tool_use", Name: "write", ID: "call", Input: wire.Object{}}}}, 0, 0, false); err != nil {
			t.Fatal(err)
		}
		if !unsettled {
			if _, err := k.Store.Append(t.Context(), s.ID, "tool_result", wire.Object{"tool_use_id": "call", "content": "done"}, 0, 0, true); err != nil {
				t.Fatal(err)
			}
		}
		if _, err = k.Store.db.Exec("INSERT INTO ada_activity(owner,pid,session,parent,state,anchor) VALUES(?,1,?,'','running',?)", NewID("run"), s.ID, e.ID); err != nil {
			t.Fatal(err)
		}
		r, err := k.Prompt(t.Context(), s.ID, Prompt{Recover: true})
		if unsettled {
			if err == nil || !strings.Contains(err.Error(), "unknown") || !k.Interrupted(s.ID) {
				t.Fatal(r, err)
			}
		} else {
			if err != nil || r.Text != "safe" || k.Interrupted(s.ID) {
				t.Fatal(r, err)
			}
			if _, err = k.Prompt(t.Context(), s.ID, Prompt{Recover: true}); err == nil {
				t.Fatal("recovered twice")
			}
		}
	}
}

func TestImportOnlyCurrentCheckpointFormat(t *testing.T) {
	for _, raw := range []string{
		`{"format":"foreign-checkpoint","version":2,"session":{"id":"s"}}`,
		`{"format":"ada-checkpoint","version":3,"session":{"id":"s"}}`,
		`{"format":"ada-checkpoint","version":4,"session":{"id":"s"}}`,
		`{"format":"ada-checkpoint","version":2,"session":{"session":{"id":"s"}}}`,
		`{"format":"ada-checkpoint","session":{"id":"s"}}`,
	} {
		var cp Checkpoint
		if err := json.Unmarshal([]byte(raw), &cp); err == nil {
			t.Fatal("accepted unsupported archive", raw)
		}
	}
}

func TestTaskTreeLimits(t *testing.T) {
	const script = `{"tool":"agent","input":{"task":"Research","background":true}}
{"text":"Starting"}
{"agent":"general","text":"Result","delay_ms":300}
{"tool":"write","input":{"path":"unexpected","content":"bad"}}
{"text":"Done"}`
	for _, tc := range []struct {
		name    string
		options TaskOptions
		state   string
	}{
		{"profile", TaskOptions{Profile: "research"}, "completed"},
		{"tools", TaskOptions{MaxTools: 1}, "budget"},
		{"deadline", TaskOptions{TimeoutMS: 150}, "budget"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k, dir := mockKernel(t, script)
			writeConfigFixture(t, filepath.Join(dir, ".ada", "agents", "research.md"), "---\ndescription: Research\nmode: read-only\ntools: [agent, read]\nspawn: true\n---\nResearch only.")
			session, err := k.NewSession(dir)
			if err != nil {
				t.Fatal(err)
			}
			var states []string
			result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "research", Mode: "yolo", Task: tc.options, OnTask: func(state string) { states = append(states, state) }})
			if (err != nil) != (tc.state == "budget") || strings.Join(states, ",") != "running,"+tc.state {
				t.Fatal(result, states, err)
			}
			if _, err := os.Stat(filepath.Join(dir, "unexpected")); !os.IsNotExist(err) {
				t.Fatal("background report wrote a file", err)
			}
		})
	}
}

func TestTaskChildTokenLimit(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"agent","input":{"task":"Read something"}}
{"agent":"general","tool":"read","input":{"path":"large.txt"}}
{"agent":"general","tool":"read","input":{"path":"large.txt","offset":55}}
{"agent":"general","tool":"write","input":{"path":"unexpected","content":"bad"}}
{"agent":"general","text":"finished"}
{"text":"finished"}`)
	writeConfigFixture(t, filepath.Join(dir, "large.txt"), strings.Repeat("evidence from the fixture.\n", 600))
	s, err := k.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := k.Prompt(t.Context(), s.ID, Prompt{Text: "delegate", Mode: "yolo", Task: TaskOptions{MaxTokens: 6000}})
	if err == nil || r.Stop != "budget" || r.Usage.Input < 6000 {
		t.Fatal(r, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "unexpected")); !os.IsNotExist(err) {
		t.Fatal("child exceeded token budget", err)
	}
}

func TestTaskSchemaSurvivesModelHooks(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"agent","input":{"task":"inspect"}}
{"agent":"general","text":"done"}
{"text":"{}"}
{"text":"{}"}`, func(c *Config) { c.Titles = false })
	plugin := filepath.Join(dir, "model.js")
	writeConfigFixture(t, plugin, `ada.on("before_model", () => ({}))`)
	k.PluginPaths = []string{plugin}
	k.llm.record = filepath.Join(dir, "requests.jsonl")
	session, err := k.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	const schema = `{"type":"object","title":"RootReport"}`
	for _, profile := range []string{"coding", "tiny"} {
		r, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Inspect.", Mode: "yolo", Task: TaskOptions{Profile: profile, Schema: json.RawMessage(schema)}})
		if err != nil || r.Text != "{}" {
			t.Fatal(r, err)
		}
	}
	data, err := os.ReadFile(k.llm.record)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected four model requests, got %d", len(lines))
	}
	for i, line := range lines {
		system := wire.JSON(wire.Parse(line)["system"])
		want := 1
		if i == 1 {
			want = 0 // The child has its own report format.
		}
		if strings.Count(system, "RootReport") != want {
			t.Errorf("request %d: %s", i, system)
		}
	}
}

func TestTaskSchemaNumbers(t *testing.T) {
	for _, constraint := range []string{
		`{"const":9007199254740992}`, `{"enum":[9007199254740992]}`,
		`{"maximum":9007199254740992}`, `{"exclusiveMaximum":9007199254740993}`,
		`{"$defs":{"n":{"type":"integer","maximum":9007199254740992}},"$ref":"#/$defs/n"}`,
	} {
		schema, err := (TaskOptions{Schema: json.RawMessage(constraint)}).validate()
		if err != nil {
			t.Fatal(err)
		}
		if err := checkOutput(schema, "9007199254740992"); err != nil {
			t.Fatal(constraint, err)
		}
		if err := checkOutput(schema, "9007199254740993"); err == nil {
			t.Fatal("rounded input", constraint)
		}
	}
	if _, err := (TaskOptions{Schema: json.RawMessage(`{"$ref":"file:///schema.json"}`)}).validate(); err == nil {
		t.Fatal("accepted external reference")
	}
}

func TestRecoveryAfterMovingHead(t *testing.T) {
	k, dir := mockKernel(t, `{"text":"unexpected"}`)
	s, err := k.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	anchor, err := k.Store.Append(t.Context(), s.ID, "user", wire.Object{"text": "do work", "task_policy": taskPolicy{Sandbox: "off", Network: true}}, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	head, err := k.Store.Append(t.Context(), s.ID, "assistant", wire.Object{"content": []wire.Block{{Type: "text", Text: "already done"}}}, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.Store.db.Exec("INSERT INTO ada_activity(owner,pid,session,parent,state,anchor) VALUES(?,1,?,'','running',?)", NewID("run"), s.ID, anchor.ID); err != nil {
		t.Fatal(err)
	}
	if err := k.Store.MoveHead(s.ID, head.ID); err != nil || !k.Interrupted(s.ID) {
		t.Fatal("lost unchanged recovery point", err)
	}
	if _, err := k.Rewind(s.ID, anchor.ID, false, false); err != nil {
		t.Fatal(err)
	}
	if _, err := k.Prompt(t.Context(), s.ID, Prompt{Recover: true}); err == nil || k.Interrupted(s.ID) {
		t.Fatal("rewound task resumed", err)
	}
}

func TestSteeringPromptHook(t *testing.T) {
	for _, note := range []string{"allowed", "blocked"} {
		t.Run(note, func(t *testing.T) {
			k, dir := mockKernel(t, `{"text":"first"}
{"text":"next"}`, func(c *Config) { c.Titles = false })
			plugin := filepath.Join(dir, "hooks.js")
			writeConfigFixture(t, plugin, `ada.on("user_prompt",({text})=>text==="blocked"?{block:"declined"}:{context:"context-"+text});`)
			k.PluginPaths = []string{plugin}
			k.llm.record = filepath.Join(dir, "calls")
			session, err := k.NewSession("")
			if err != nil {
				t.Fatal(err)
			}
			var applied []string
			p := Prompt{Text: "first", OnSteer: func(text string) { applied = append(applied, text) }}
			p.Emit = func(u Update) {
				if u.Kind == "text" && u.Text == "first" {
					if err := k.Steer(session.ID, note); err != nil {
						t.Error(err)
					}
				} else if u.Kind == "text" && u.Text == "next" && len(applied) != 1 {
					t.Error("next response started before guidance was acknowledged")
				}
			}
			r, err := k.Prompt(t.Context(), session.ID, p)
			data, readErr := os.ReadFile(k.llm.record)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if note == "blocked" {
				if len(applied) != 0 || err == nil || !strings.Contains(r.Error, "declined") || strings.Count(string(data), "\n") != 1 {
					t.Fatal(r, err)
				}
			} else if len(applied) != 1 || applied[0] != note || err != nil || !strings.Contains(string(data), "context-allowed") {
				t.Fatal(r, err)
			}
		})
	}
}

func TestReportKeepsOriginatingProfileAcrossPrompts(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"agent","input":{"task":"Read","background":true}}
{"text":"started"}
{"agent":"general","text":"child"}
{"text":"unrelated"}
{"tool":"write","input":{"path":"unexpected","content":"bad"}}
{"text":"done"}`)
	writeConfigFixture(t, filepath.Join(dir, ".ada", "agents", "research.md"), "---\ndescription: Research\nmode: read-only\ntools: [agent, read]\nspawn: true\n---\nResearch.")
	session, err := k.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	release := make(chan struct{})
	first, err := k.Start(ctx, session.ID, Prompt{Text: "research", Mode: "yolo", Task: TaskOptions{Profile: "research"}, Emit: func(u Update) {
		if u.Kind == "text" && u.Text == "child" {
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	if r := <-first; r.Text != "started" {
		t.Fatal(r)
	}
	second, err := k.Start(ctx, session.ID, Prompt{Text: "new request", Mode: "yolo"})
	if err != nil {
		t.Fatal(err)
	}
	if r := <-second; r.Text != "unrelated" {
		t.Fatal(r)
	}
	close(release)
	k.waitIdle(ctx, session.ID)
	if ctx.Err() != nil || k.LastReport(session.ID) != "done" {
		t.Fatal("missing automatic report", ctx.Err())
	}
	if _, err := os.Stat(filepath.Join(dir, "unexpected")); !os.IsNotExist(err) {
		t.Fatal("later prompt changed the report's privileges", err)
	}
}

func TestRecoveryReplaysOnlyPendingRead(t *testing.T) {
	k, dir := mockKernel(t, `{"text":"continued"}`)
	s, _ := k.NewSession(dir)
	if err := os.WriteFile(filepath.Join(dir, "recover.txt"), []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	anchor, err := k.Store.Append(ctx, s.ID, "user", wire.Object{"text": "start", "task_policy": taskPolicy{Sandbox: "off", Network: true}, "task_options": TaskOptions{MaxSteps: 3}}, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	_, err = k.Store.Append(ctx, s.ID, "assistant", wire.Object{"budget": taskBudget{Steps: 1, Tools: 1, Tokens: 123}, "executions": wire.Object{"read": "stable"}, "content": []wire.Block{
		{Type: "tool_use", ID: "write", Name: "write", Input: wire.Object{"path": "no", "content": "never"}},
		{Type: "tool_use", ID: "read", Name: "read", Input: wire.Object{"path": "recover.txt"}}}}, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = k.Store.Append(ctx, s.ID, "tool_result", wire.Object{"tool_use_id": "write", "content": "done"}, 0, 0, true); err != nil {
		t.Fatal(err)
	}
	if _, err = k.Store.Append(ctx, s.ID, "steer_queued", wire.Object{"message_id": "pending", "text": "inspect more"}, 0, 0, false); err != nil {
		t.Fatal(err)
	}
	if _, err = k.Store.db.Exec("INSERT INTO ada_activity(owner,pid,session,parent,state,anchor) VALUES(?,1,?,'','running',?)", NewID("run"), s.ID, anchor.ID); err != nil {
		t.Fatal(err)
	}
	r, err := k.Prompt(ctx, s.ID, Prompt{Recover: true})
	if err != nil || r.Text != "continued" {
		t.Fatal(r, err)
	}
	events, err := k.Store.Events(s.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(wire.JSON(history(events)), "outcome is unknown") {
		t.Fatal("recovered read still has a missing result")
	}
	var count, notes int
	for _, e := range events {
		p := wire.ParseExact(e.Payload)
		if e.Kind == "steer" && p["message_id"] == "pending" {
			notes++
		}
		if e.Kind == "tool_result" && p["execution_id"] == "stable" && strings.Contains(wire.Str(p["content"]), "data") {
			if wire.Int(wire.Obj(p["budget"])["Tokens"]) != 123 {
				t.Fatal("lost usage", p)
			}
			count++
		}
	}
	if count != 1 || notes != 1 {
		t.Fatalf("replays %d notes %d", count, notes)
	}
	if _, err = os.Stat(filepath.Join(dir, "no")); !os.IsNotExist(err) {
		t.Fatal("repeated a completed write")
	}
}
func TestCompactionCarriesUserCorrectionsAndIDs(t *testing.T) {
	events := []Event{{ID: "original", Kind: "user", Payload: json.RawMessage(`{"text":"first"}`)}, {ID: "change", Kind: "steer", Payload: json.RawMessage(`{"text":"corrected","from":"user"}`)}, {ID: "system", Kind: "steer", Payload: json.RawMessage(`{"text":"runtime"}`)}}
	first := carryContext(compactionPayload{}, events, 0, 1, -1, "")
	next := carryContext(first, events, 1, 3, -1, "")
	if strings.Join(next.Users, ",") != "first,corrected" || strings.Join(next.References, ",") != "original,change" {
		t.Fatal(next)
	}
	path := []Event{{Kind: "compaction", Payload: json.RawMessage(wire.JSON(next))}}
	for _, available := range []bool{true, false} {
		text := buildHistory(path, available, 0)[0].Content[0].Text
		if !strings.Contains(text, "corrected") || strings.Contains(text, "history_search by id") != available {
			t.Fatal(text)
		}
	}
}

func TestWaitSurvivesUndeliveredInput(t *testing.T) {
	k, dir := mockKernel(t, "{\"text\":\"done\"}")
	s, err := k.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	for _, kind := range []string{"waiting", "steer_queued", "steer_undelivered", "plugin_state"} {
		payload := wire.Object{"message_id": "late"}
		if kind == "waiting" {
			payload = wire.Object{"reason": "pick a file", "policy": taskPolicy{Sandbox: "off", Network: true}}
		}
		if _, err := k.Store.Append(ctx, s.ID, kind, payload, 0, 0, false); err != nil {
			t.Fatal(err)
		}
	}
	waits, err := k.Store.Waiting(ctx)
	if err != nil || len(waits) != 1 || waits[0]["reason"] != "pick a file" {
		t.Errorf("lost wait: %v %v", waits, err)
	}
	if _, err := k.Prompt(ctx, s.ID, Prompt{Recover: true}); err == nil || !strings.Contains(err.Error(), "needs an answer") {
		t.Errorf("unexpected recovery: %v", err)
	}
	if r, err := k.Prompt(ctx, s.ID, Prompt{Text: "README.md"}); err != nil || r.Text != "done" {
		t.Fatal(r, err)
	}
	if waits, err := k.Store.Waiting(ctx); err != nil || len(waits) != 0 {
		t.Fatal(waits, err)
	}
}

func TestReadOnlyHostLimitsLiveMode(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"write","input":{"path":"limited.txt","content":"not allowed"}}
{"text":"done"}`, func(c *Config) { c.PermissionMode = "read-only" })
	s, err := k.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	_, err = k.Prompt(t.Context(), s.ID, Prompt{Text: "create file", ActivePermissionMode: func() string { return "yolo" }})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "limited.txt")); !os.IsNotExist(err) {
		t.Fatal("a live mode relaxed the host's read-only policy")
	}
}

func TestFallbackRefreshesToolInstructions(t *testing.T) {
	k, dir := mockKernel(t, `{"status":503,"error":"busy"}
{"text":"Done."}`, func(c *Config) {
		c.Model, c.Titles = "fixture/main", false
		c.Routes.Fallback = []string{"fixture/text"}
		c.Providers = map[string]Provider{"fixture": {API: "anthropic-messages", BaseURL: "http://127.0.0.1:9", Models: map[string]ModelSpec{"main": {Context: 64000}, "text": {NoTools: true, Context: 8192}}}}
	})
	_, requests := runProfile(t, k, dir, "coding")
	if len(requests) != 2 || !strings.Contains(wire.JSON(requests[0]["system"]), "edit/write") || strings.Contains(wire.JSON(requests[1]["system"]), "edit/write") || len(advertised(requests[1])) != 0 {
		t.Fatal("fallback retained tool instructions for a model without tools")
	}
}

func TestCompactionOmitsFinalAnswerSchema(t *testing.T) {
	k, dir := mockKernel(t, `{"text":"Summary."}
{"text":"{}"}`, func(c *Config) { c.Titles = false; c.CompactThreshold = 11000; c.Model = "anthropic/claude-opus-5-5" })
	k.llm.record = filepath.Join(dir, "requests.jsonl")
	session, err := k.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = k.Store.Append(t.Context(), session.ID, "user", wire.Object{"text": "Earlier."}, 0, 0, false); err != nil {
		t.Fatal(err)
	}
	if _, err = k.Store.Append(t.Context(), session.ID, "assistant", wire.Object{"content": []wire.Block{{Type: "text", Text: "Done."}}}, 11000, 20, false); err != nil {
		t.Fatal(err)
	}
	_, err = k.Prompt(t.Context(), session.ID, Prompt{Text: "Review.", Task: TaskOptions{Schema: json.RawMessage(`{"type":"object","title":"FinalOnly"}`)}})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(k.llm.record)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 || strings.Contains(lines[0], "FinalOnly") || strings.Count(lines[1], "FinalOnly") != 1 {
		t.Fatal("schema should only constrain the final answer")
	}
}
