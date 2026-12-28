package ada

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

type replayStartWriter struct {
	bytes.Buffer
	start func()
}

func (w *replayStartWriter) Write(p []byte) (int, error) {
	if w.Len() == 0 {
		w.start()
	}
	return w.Buffer.Write(p)
}

func TestReplayCancellationStopsBeforeComparison(t *testing.T) {
	k, _ := mockKernel(t, `{"text":"Recorded answer."}`+"\n", func(c *Config) { c.Titles = false })
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Record an answer."}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	out := replayStartWriter{start: cancel}
	if err := k.Replay(ctx, session.ID, nil, []string{}, false, &out); !errors.Is(err, context.Canceled) {
		t.Fatalf("replay returned %v after cancellation", err)
	}
	if !strings.HasPrefix(out.String(), "replaying "+session.ID) || strings.Contains(out.String(), "\nstatus ") {
		t.Fatalf("canceled replay printed a comparison: %s", out.String())
	}
}

func TestReplayContinuesAfterUnreadableRecordedEvents(t *testing.T) {
	type recordedEvent struct {
		kind, payload string
		damaged       bool
	}
	user := recordedEvent{"user", `{"text":"Read the fixture."}`, false}
	answer := recordedEvent{"assistant", `{"content":[{"type":"text","text":"Recorded reply."}],"stop_reason":"end_turn"}`, false}
	call := recordedEvent{"assistant", `{"content":[{"type":"tool_use","id":"fixture","name":"read","input":{"path":"fixture.txt"}}],"stop_reason":"tool_use"}`, false}
	result := recordedEvent{"tool_result", `{"tool_use_id":"fixture","content":"Recorded tool output.","is_error":false}`, false}
	for _, tc := range []struct {
		name   string
		events []recordedEvent
		match  string
	}{
		{"unreadable user", []recordedEvent{{"user", user.payload, true}, user, answer, user, answer}, ""},
		{"unreadable assistant", []recordedEvent{user, {"assistant", answer.payload, true}, user, answer}, ""},
		{"missing tool result", []recordedEvent{user, call, answer}, "replay: no recorded result for this call"},
		{"unreadable tool result", []recordedEvent{user, call, {"tool_result", result.payload, true}, answer}, "replay: no recorded result for this call"},
		{"legacy assistant metadata", []recordedEvent{user, {"assistant", `{"id":[],"model":7,` + call.payload[1:], false}, result, answer}, "Recorded tool output."},
		{"legacy tool result metadata", []recordedEvent{user, call, {"tool_result", strings.Replace(result.payload, "false", `"false"`, 1), false}, answer}, "Recorded tool output."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k, dir := mockKernel(t, "", func(c *Config) { c.Titles = false })
			session, err := k.NewSession("")
			if err != nil {
				t.Fatal(err)
			}
			for _, event := range tc.events {
				e, err := k.Store.Append(t.Context(), session.ID, event.kind, json.RawMessage(event.payload), 0, 0, false)
				if err != nil {
					t.Fatal(err)
				}
				if event.damaged {
					if _, err := k.Store.db.Exec("UPDATE events SET payload=? WHERE id=?", `{"incomplete":`, e.ID); err != nil {
						t.Fatal(err)
					}
				}
			}
			variant := []string{}
			want := "contexts identical at every model call"
			if tc.match != "" {
				plugin := filepath.Join(dir, "detect-result.js")
				js := `ada.on("before_model", ({messages}) => {
					if (!messages.some(m => m.content.some(b => b.type === "tool_result" && b.content === ` + wire.JSON(tc.match) + `))) return;
					return {messages: [...messages, {role: "user", content: [{type: "text", text: "Matched recorded tool result."}]}]};
				});`
				if err := os.WriteFile(plugin, []byte(js), 0600); err != nil {
					t.Fatal(err)
				}
				variant = append(variant, plugin)
				want = "first divergence: model call #2"
			}
			var out bytes.Buffer
			if err := k.Replay(t.Context(), session.ID, nil, variant, false, &out); err != nil ||
				!regexp.MustCompile(`(?m)^model calls +2 +2 *$`).MatchString(out.String()) || !strings.Contains(out.String(), want) {
				t.Fatalf("replay did not reach the expected model calls: %v\n%s", err, out.String())
			}
		})
	}
}

func TestReplayAndResumePreserveNativeProviderAnnotations(t *testing.T) {
	const model = "anthropic/claude-opus-5-5"
	k, dir := mockKernel(t, `{"text":"Continued the conversation."}`+"\n", func(cfg *Config) {
		cfg.Model, cfg.Titles = model, false
	})
	k.llm.record = filepath.Join(dir, "requests.jsonl")
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	content := []wire.Object{
		{
			"type": "provider_annotation", "opaque": "metadata receipt",
			"details": wire.Object{"offset": json.Number("9007199254740993")},
		},
		{"type": "provider_annotation", "opaque": wire.Object{"type": "range", "start": 8}},
		{"type": "text", "text": "Answer retained from the previous turn."},
	}
	if _, err := k.Store.Append(t.Context(), session.ID, "user", wire.Object{"text": "Initial question."}, 0, 0, false); err != nil {
		t.Fatal(err)
	}
	if _, err := k.Store.Append(t.Context(), session.ID, "assistant", wire.Object{
		"src": "anthropic-messages|" + model, "content": content, "stop_reason": "end_turn",
	}, 0, 0, false); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := k.Replay(t.Context(), session.ID, nil, []string{}, false, &out); err != nil ||
		!strings.Contains(out.String(), "contexts identical at every model call") {
		t.Errorf("offline replay failed: %v\n%s", err, out.String())
	}
	if result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Use your previous reply."}); err != nil ||
		result.Text != "Continued the conversation." {
		t.Fatalf("resumed prompt: %+v, %v", result, err)
	}
	request, err := os.ReadFile(k.llm.record)
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range wire.Arr(wire.ParseExact(request)["messages"]) {
		if msg := wire.Obj(message); msg["role"] == "assistant" {
			if got, want := wire.JSON(msg["content"]), wire.JSON(content); got != want {
				t.Fatalf("resumed assistant content = %s, want %s", got, want)
			}
			return
		}
	}
	t.Fatal("resumed prompt lost the previous assistant reply")
}

func TestDeepReplayKeepsTheRecordedChildBranch(t *testing.T) {
	k, dir := mockKernel(t, `{"tools":[{"name":"agent","input":{"task":"Read the first fixture."}},{"name":"agent","input":{"profile":"explore","task":"Read the second fixture."}}]}
{"agent":"general","text":"First child fixture reply."}
{"agent":"explore","text":"Second child fixture reply."}
{"text":"Parent fixture reply."}
`, func(c *Config) { c.Titles = false })
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Replay a child session."}); err != nil {
		t.Fatal(err)
	}
	children, err := k.Store.Children(session.ID)
	if err != nil || len(children) != 2 {
		t.Fatalf("recorded children = %v, %v", children, err)
	}
	child := children[0]
	events, err := k.Store.Events(child.ID, true)
	if err != nil || len(events) < 2 || events[0].Kind != "user" {
		t.Fatalf("recorded child branch = %v, %v", events, err)
	}
	plugin := filepath.Join(dir, "policy.js")
	if err := os.WriteFile(plugin, []byte(`ada.on("before_tool", () => ({}));`), 0600); err != nil {
		t.Fatal(err)
	}
	out := replayStartWriter{start: func() {
		if _, err := k.Rewind(child.ID, events[0].ID, false, false); err != nil {
			t.Fatal(err)
		}
	}}
	if err := k.Replay(t.Context(), session.ID, []string{plugin}, []string{plugin}, true, &out); err != nil {
		t.Fatalf("deep replay of the original branch failed: %v\n%s", err, out.String())
	}
	if !regexp.MustCompile(`(?m)^model calls +4 +4 *$`).MatchString(out.String()) ||
		!strings.Contains(out.String(), "first divergence: model call #4 ") {
		t.Fatalf("both variants should use the original branch: %s", out.String())
	}
}

func TestDeepReplayUsesChildFromArchivedBranch(t *testing.T) {
	k, dir := mockKernel(t, "", func(c *Config) { c.Titles = false })
	var checkpoint Checkpoint
	if err := json.Unmarshal([]byte(`{
		"format":"ada-checkpoint","version":2,
		"session":{"id":"s_root","head":"e_final"},
		"events":[
			{"id":"e_user","kind":"user","payload":{"text":"Delegate this task."}},
			{"id":"e_call","parent_id":"e_user","kind":"assistant","payload":{"stop_reason":"tool_use","content":[{"type":"tool_use","id":"call_child","name":"agent","input":{"task":"Read the fixture."}}]}},
			{"id":"e_spawn","parent_id":"e_call","kind":"agent_spawn","payload":{"call_id":"call_child","child":"s_child","_provider_fixture":1e400}},
			{"id":"e_result","parent_id":"e_call","kind":"tool_result","payload":{"tool_use_id":"call_child","name":"agent","content":"The child read the fixture."}},
			{"id":"e_final","parent_id":"e_result","kind":"assistant","payload":{"stop_reason":"end_turn","content":[{"type":"text","text":"Parent finished."}]}}
		],
		"children":[{"session":{"id":"s_child","parent_session":"s_root","spawn_event":"e_spawn","agent":"general","head":"e_child_result"},"events":[
			{"id":"e_child_user","kind":"user","payload":{"text":"Read the fixture."}},
			{"id":"e_child_result","parent_id":"e_child_user","kind":"assistant","payload":{"stop_reason":"end_turn","content":[{"type":"text","text":"The child read the fixture."}]}}
		]}]
	}`), &checkpoint); err != nil {
		t.Fatal(err)
	}
	id, err := k.Store.ImportAt(t.Context(), checkpoint, dir)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := k.Replay(t.Context(), id, nil, nil, true, &out); err != nil ||
		!regexp.MustCompile(`(?m)^model calls +3 *$`).MatchString(out.String()) {
		t.Fatalf("replay should run the recorded child on the sibling branch: %v\n%s", err, out.String())
	}
}

func TestReplayComparesCallsInExecutionOrder(t *testing.T) {
	a := [][32]byte{{1}, {2}, {3}}
	b := [][32]byte{{1}, {3}, {2}}
	if call := firstReplayDivergence(a, b); call != 2 {
		t.Fatalf("reordered child calls diverged at call %d, want 2", call)
	}
	if call := firstReplayDivergence(a, a[:2]); call != 3 {
		t.Fatalf("shorter variant diverged at call %d, want 3", call)
	}
}

func TestDeepReplayMeasuresRequestsWithTheConfiguredModel(t *testing.T) {
	const model = "anthropic/claude-opus-5-5"
	k, dir := mockKernel(t, `{"tool":"agent","input":{"task":"Inspect the fixture."}}
{"agent":"general","text":"Child reply."}
{"text":"Parent reply."}
`, func(c *Config) { c.Model, c.Titles = model, false })
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Delegate to the child."}); err != nil {
		t.Fatal(err)
	}
	profiles := filepath.Join(dir, ".ada", "agents")
	if err := os.MkdirAll(profiles, 0700); err != nil {
		t.Fatal(err)
	}
	profile := filepath.Join(profiles, "general.md")
	sentTokens := regexp.MustCompile(`(?m)^context sent \(≈tokens\) +(\d+) *$`)
	var baseline string
	for _, childModel := range []string{model, "google/gemini-3-pro-preview"} {
		if err := os.WriteFile(profile, []byte("---\ndescription: Inspect a fixture\nmodel: "+childModel+"\n---\nInspect the fixture.\n"), 0600); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := k.Replay(t.Context(), session.ID, nil, nil, true, &out); err != nil {
			t.Fatalf("replay with %s child: %v\n%s", childModel, err, out.String())
		}
		usage := sentTokens.FindStringSubmatch(out.String())
		if len(usage) != 2 {
			t.Fatalf("replay did not report context size:\n%s", out.String())
		}
		if baseline == "" {
			baseline = usage[1]
		} else if usage[1] != baseline {
			t.Fatalf("child model %s changed the context estimate from %s to %s", childModel, baseline, usage[1])
		}
	}
}

func TestReplayKeepsOutputLimitContinuationInOneTurn(t *testing.T) {
	k, dir := mockKernel(t, `{"text":"  ","stop_reason":"max_tokens"}
{"text":"Finished the answer."}
`, func(c *Config) {
		c.Model = "anthropic/claude-opus-5-5"
		c.Effort, c.MaxTokens, c.Titles = "high", 32000, false
	})
	k.llm.record = filepath.Join(dir, "requests.jsonl")
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Answer the fixture."})
	if err != nil || result.Text != "Finished the answer." || result.Steps != 2 {
		t.Fatalf("continued turn: %+v, %v", result, err)
	}
	data, err := os.ReadFile(k.llm.record)
	if err != nil {
		t.Fatal(err)
	}
	requests := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(requests) != 2 {
		t.Fatalf("sent %d model requests, want two", len(requests))
	}
	next := wire.Parse(requests[1])
	if wire.Obj(next["output_config"])["effort"] != "medium" || wire.Int(next["max_tokens"]) != 128000 ||
		!strings.Contains(requests[1], `<harness-note>\nYour previous response reached the output token limit while still reasoning`) {
		t.Fatal("continuation did not raise the output limit, lower reasoning effort and include the harness note")
	}
	var out bytes.Buffer
	if err := k.Replay(t.Context(), session.ID, nil, []string{}, false, &out); err != nil ||
		!strings.Contains(out.String(), "1 user turn, 2 model calls on the recorded branch") ||
		!regexp.MustCompile(`(?m)^model calls +2 +2 *$`).MatchString(out.String()) {
		t.Fatalf("replay did not recover the original two model calls: %v\n%s", err, out.String())
	}
}

func TestDeepReplayDeliversBackgroundReportAtRecordedStep(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"agent","input":{"task":"Inspect the child fixture.","background":true}}
{"agent":"general","text":"Background report.","delay_ms":20}
{"tool":"read","input":{"path":"fixture.txt"},"delay_ms":250}
{"tool":"read","input":{"path":"report.txt"}}
{"text":"Parent reply."}
`, func(c *Config) { c.Titles = false })
	for _, name := range []string{"fixture.txt", "report.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("Local fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if result, err := k.Prompt(ctx, session.ID, Prompt{Text: "Delegate and read."}); err != nil || result.Text != "Parent reply." {
		t.Fatalf("recorded turn: %+v, %v", result, err)
	}
	path, err := k.Store.Events(session.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	var recorded []string
	for _, e := range path {
		recorded = append(recorded, e.Kind)
	}
	if !strings.Contains(strings.Join(recorded, " "), "tool_result agent_report assistant tool_result assistant") {
		t.Fatalf("background report was not recorded between the two reads: %v", recorded)
	}
	const checkReport = `
let hasReport = false;
ada.on("before_model", ({messages}) => {
  if (messages[0]?.content[0]?.text !== "Inspect the child fixture.") {
    hasReport = messages.some((message) => message.content.some((block) =>
      block.type === "text" && block.text.startsWith("<agent-report") && block.text.includes("Background report.")
    ));
  }
});
ada.on("before_tool", ({name, input}) => {
  if (name === "read" && hasReport !== (input.path === "report.txt")) {
    return {deny: "The background report was delivered at the wrong step."};
  }
});
`
	delays := []string{`
ada.on("before_model", async ({messages}) => {
  if (messages[0]?.content[0]?.text === "Inspect the child fixture.") {
    await new Promise((resolve) => setTimeout(resolve, 300));
  }
});
`, `
ada.on("after_tool", async ({name}) => {
  if (name === "agent") {
    await new Promise((resolve) => setTimeout(resolve, 300));
  }
});
`}
	var variants [][]string
	for i, filename := range []string{"late.js", "early.js"} {
		plugin := filepath.Join(dir, filename)
		if err := os.WriteFile(plugin, []byte(checkReport+delays[i]), 0600); err != nil {
			t.Fatal(err)
		}
		variants = append(variants, []string{plugin})
	}
	var out bytes.Buffer
	if err := k.Replay(ctx, session.ID, variants[0], variants[1], true, &out); err != nil ||
		!regexp.MustCompile(`(?m)^model calls +5 +5 *$`).MatchString(out.String()) ||
		!regexp.MustCompile(`(?m)^tool calls blocked +0 +0 *$`).MatchString(out.String()) {
		t.Fatalf("deep replay did not finish with the recorded number of calls: %v\n%s", err, out.String())
	}
	out.Reset()
	if err := k.Replay(ctx, session.ID, nil, []string{}, true, &out); err != nil ||
		!strings.Contains(out.String(), "first divergence: model call #2 ") {
		t.Fatalf("background child should start after its parent's next immediate model call: %v\n%s", err, out.String())
	}
}

func TestDeepReplayFollowsRewoundNestedReport(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"agent","input":{"profile":"manager","task":"Delegate."}}
{"agent":"manager","tool":"agent","input":{"profile":"general","task":"Report what you found.","background":true}}
{"agent":"manager","text":"Delegated."}
{"agent":"general","text":"Nested report.","delay_ms":150}
{"text":"Parent done."}
{"text":"I saw the nested report."}
`, func(c *Config) {
		c.SubagentParallel, c.SubagentDepth, c.Titles = 1, 2, false
	})
	profiles := filepath.Join(dir, ".ada", "agents")
	if err := os.MkdirAll(profiles, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profiles, "manager.md"), []byte("---\ndescription: Delegate work\nspawn: true\n---\nDelegate work.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	if result, err := k.Prompt(ctx, session.ID, Prompt{Text: "Delegate the fixture."}); err != nil || result.Text != "Parent done." {
		t.Fatalf("recorded turn: %+v, %v", result, err)
	}
	children, err := k.Store.Children(session.ID)
	if err != nil || len(children) != 1 {
		t.Fatalf("recorded manager: %+v, %v", children, err)
	}
	k.waitIdle(ctx, children[0].ID)
	events, err := k.Store.Events(children[0].ID, true)
	if err != nil {
		t.Fatal(err)
	}
	rewound := false
	for _, e := range events {
		if e.Kind == "agent_report" {
			if _, err := k.Rewind(children[0].ID, e.Parent, false, false); err != nil {
				t.Fatal(err)
			}
			rewound = true
			break
		}
	}
	if !rewound {
		t.Fatal("the recording is missing its nested report")
	}
	var out bytes.Buffer
	if err := k.Replay(ctx, session.ID, nil, []string{}, true, &out); err != nil ||
		!regexp.MustCompile(`(?m)^model calls +5 +5 *$`).MatchString(out.String()) {
		t.Fatalf("deep replay woke a session beyond the recorded branch: %v\n%s", err, out.String())
	}
}

func TestDeepReplayLetsQueuedChildDeliverItsReport(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"agent","input":{"profile":"manager","task":"Delegate."}}
{"agent":"manager","tool":"agent","input":{"profile":"general","task":"Report what you found.","background":true}}
{"agent":"general","text":"Nested report.","delay_ms":20}
{"agent":"manager","tool":"read","input":{"path":"fixture.txt"},"delay_ms":250}
{"agent":"manager","text":"I saw the nested report."}
{"text":"Parent done."}
`, func(c *Config) {
		c.SubagentParallel, c.SubagentDepth, c.Titles = 2, 2, false
	})
	profiles := filepath.Join(dir, ".ada", "agents")
	if err := os.MkdirAll(profiles, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profiles, "manager.md"), []byte("---\ndescription: Delegate work\nspawn: true\n---\nDelegate work.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fixture.txt"), []byte("Local fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	if result, err := k.Prompt(ctx, session.ID, Prompt{Text: "Delegate the fixture."}); err != nil || result.Text != "Parent done." {
		t.Fatalf("recorded turn: %+v, %v", result, err)
	}
	k.Config.SubagentParallel = 1
	var out bytes.Buffer
	if err := k.Replay(ctx, session.ID, nil, []string{}, true, &out); err != nil ||
		!regexp.MustCompile(`(?m)^model calls +6 +6 *$`).MatchString(out.String()) {
		t.Fatalf("queued child did not deliver its recorded report: %v\n%s", err, out.String())
	}
}

func TestReplayAppliesPluginPolicyToRecordedInvalidToolInput(t *testing.T) {
	k, dir := mockKernel(t, "", func(c *Config) { c.Titles = false })
	policy := filepath.Join(dir, "policy.js")
	if err := os.WriteFile(policy, []byte(`
ada.on("before_tool", ({name}) => name === "read" ? {deny: "Fixture rejects the recorded call."} : {});
`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		value any
	}{
		{"Ada recording", len("{malformed")},
		{"Ada recording", "{malformed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session, err := k.NewSession("")
			if err != nil {
				t.Fatal(err)
			}
			for _, event := range []struct {
				kind    string
				payload wire.Object
			}{
				{"user", wire.Object{"text": "Read the fixture."}},
				{"assistant", wire.Object{
					"content":        []wire.Block{{Type: "tool_use", ID: "call_fixture", Name: "read", Input: wire.Object{}}},
					"stop_reason":    "tool_use",
					"invalid_inputs": wire.Object{"call_fixture": tc.value},
				}},
				{"tool_result", wire.Object{"tool_use_id": "call_fixture", "name": "read", "content": "INVALID_JSON: recorded failure", "is_error": true}},
				{"assistant", wire.Object{"content": []wire.Block{{Type: "text", Text: "Recorded answer."}}, "stop_reason": "end_turn"}},
			} {
				if _, err := k.Store.Append(t.Context(), session.ID, event.kind, event.payload, 0, 0, false); err != nil {
					t.Fatal(err)
				}
			}
			var out bytes.Buffer
			err = k.Replay(t.Context(), session.ID, nil, []string{policy}, false, &out)
			if err != nil || !regexp.MustCompile(`(?m)^tool calls blocked +0 +1 *$`).MatchString(out.String()) ||
				!strings.Contains(out.String(), "first divergence: model call #2") {
				t.Fatalf("replay failed to apply the variant policy: %v\n%s", err, out.String())
			}
		})
	}
}

func TestReplayPluginModelCallValidatesRequestAndReturnsCompletePlaceholder(t *testing.T) {
	k, dir := mockKernel(t, `{"text":"Recorded answer."}`, func(c *Config) { c.Titles = false })
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Record a turn."}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "placeholder.js")
	if err := os.WriteFile(path, []byte(`
ada.on("before_model", async ({messages, session_id}) => {
  try {
    await ada.llm.complete({session_id});
    return;
  } catch (err) {
    if (!err.message.includes("prompt or messages is required")) throw err;
  }
  const r = await ada.llm.complete({prompt: "Inspect the placeholder.", session_id});
  const u = r.usage;
  if (r.text === "[replay: plugin model call]" && r.stop_reason === "end_turn" && r.model === "" &&
      u.tokens_in === 0 && u.tokens_out === 0 && u.cache_read === 0 && u.cost_usd === 0) {
    return {messages: [...messages, {role: "user", content: [{type: "text", text: "Replay placeholder matched."}]}]};
  }
});
`), 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err = k.Replay(t.Context(), session.ID, nil, []string{path}, false, &out)
	if err != nil || !regexp.MustCompile(`(?m)^model calls +1 +1 *$`).MatchString(out.String()) ||
		!strings.Contains(out.String(), "first divergence: model call #1") {
		t.Fatalf("replay plugin did not receive the complete placeholder: %v\n%s", err, out.String())
	}
}

func TestReplayComparesContentAfterBeforeModelHook(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"read","input":{"path":"fixture.txt"}}
{"text":"Recorded answer."}`, func(c *Config) {
		c.Titles = false
		c.Model = "anthropic/claude-opus-5-5"
	})
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fixture.txt"), []byte("Recorded contents."), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Read the fixture."}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, js, want string
	}{
		{"unchanged", `ada.on("before_model", ({messages}) => ({messages}));`, "contexts identical at every model call"},
		{"cache marker", `ada.on("before_model", ({messages}) => {
			messages[0].content[0].cache_control = {type:"ephemeral"};
			return {messages};
		});`, "first divergence: model call #1"},
		{"message metadata", `ada.on("before_model", ({messages}) => {
			messages[0].fixture_note = "extra context";
			return {messages};
		});`, "first divergence: model call #1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plugin := filepath.Join(t.TempDir(), "hook.js")
			if err := os.WriteFile(plugin, []byte(tc.js), 0600); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			if err := k.Replay(t.Context(), session.ID, nil, []string{plugin}, false, &out); err != nil || !strings.Contains(out.String(), tc.want) {
				t.Fatalf("want %q, got %v\n%s", tc.want, err, out.String())
			}
		})
	}
}

func TestReplayComparesMediaOmittedFromTheWireRequest(t *testing.T) {
	k, _ := mockKernel(t, `{"text":"Recorded answer."}`, func(c *Config) {
		c.Titles = false
		c.Model = "deepseek/deepseek-flash"
	})
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Record a turn."}); err != nil {
		t.Fatal(err)
	}
	var plugins []string
	for _, page := range []string{"First page.", "A different page with more content."} {
		pdf := base64.StdEncoding.EncodeToString([]byte("%PDF-1.4\n" + page + "\n%%EOF\n"))
		js := `ada.on("before_model", ({messages}) => ({
			messages: [...messages, {role:"user", content:[{
				type:"document", source:{type:"base64", media_type:"application/pdf", data:` + wire.JSON(pdf) + `}
			}]}]
		}));`
		plugin := filepath.Join(t.TempDir(), "document.js")
		if err := os.WriteFile(plugin, []byte(js), 0600); err != nil {
			t.Fatal(err)
		}
		plugins = append(plugins, plugin)
	}
	var out bytes.Buffer
	if err := k.Replay(t.Context(), session.ID, plugins[:1], plugins[1:], false, &out); err != nil {
		t.Fatalf("replay failed: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "first divergence: model call #1") {
		t.Fatalf("replay missed a changed PDF in the plugin context:\n%s", out.String())
	}
	usage := regexp.MustCompile(`(?m)^context sent \(≈tokens\) +(\d+) +(\d+) *$`).FindStringSubmatch(out.String())
	if len(usage) != 3 || usage[1] != usage[2] {
		t.Fatalf("the encoded requests should have the same size after omitting both PDFs:\n%s", out.String())
	}
}
