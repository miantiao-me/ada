package ada

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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

func TestRepeatedReadsAgeOnlyInModelHistory(t *testing.T) {
	const read = `{"tool":"read","input":{"path":"notes.txt"}}` + "\n"
	const done = `{"text":"Done."}` + "\n"
	k, dir := mockKernel(t, read+read+done+done+read+read+done, func(c *Config) { c.Titles = false })
	file := filepath.Join(dir, "notes.txt")
	writeConfigFixture(t, file, strings.Repeat("head\n", 160)+"MIDDLE\n"+strings.Repeat("end\n", 160))
	session, err := k.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	run := func(text string) []Event {
		t.Helper()
		if r, err := k.Prompt(t.Context(), session.ID, Prompt{Text: text, Mode: "yolo"}); err != nil || r.Text != "Done." {
			t.Fatalf("turn %q: %+v, %v", text, r, err)
		}
		path, err := k.Store.Events(session.ID, true)
		if err != nil {
			t.Fatal(err)
		}
		return path
	}
	results := func(path []Event, search bool) []string {
		var pages []string
		for _, m := range buildHistory(path, search, 0) {
			for _, b := range m.Content {
				if b.Type == "tool_result" {
					pages = append(pages, b.Content)
				}
			}
		}
		return pages
	}
	first := run("Inspect the file twice.")
	id := first[slices.IndexFunc(first, func(e Event) bool { return e.Kind == "tool_result" })].ID
	pages := results(first, true)
	if len(pages) != 2 || !strings.Contains(pages[0], "MIDDLE") || !strings.Contains(pages[1], "history_search id="+id) || len(pages[1]) >= 256 {
		t.Fatal("expected a single page and a reference to it")
	}
	last := slices.IndexFunc(first, func(e Event) bool { return e.Kind == "tool_result" && e.ID != id })
	step := first[:last+1]
	anchor := step[last-1]
	estimate := estimateContext(step, wire.Request{Messages: history(step)}, true, 0)
	if anchor.Kind != "assistant" || estimate != anchor.TokensIn+anchor.TokensOut+8+tokensOf(len(pages[1])) {
		t.Fatalf("estimate %d charged for a page instead of a reference", estimate)
	}
	if !slices.Equal(results(run("Explain."), true), pages) {
		t.Fatal("the previous turn lost detail")
	}
	path := run("Read again.")
	got := results(path, true)
	if len(got) != 4 || !strings.Contains(got[0], "history_search id="+id) || strings.Contains(got[0], "MIDDLE") ||
		!strings.HasPrefix(got[0], taintOpen) || !strings.Contains(got[0], taintClose) || got[2] != pages[0] || len(got[3]) >= 256 {
		t.Fatal("a read must not refer to an abbreviated page")
	}
	if limited := results(path, false); limited[0] != pages[0] || strings.Contains(strings.Join(limited, ""), "history_search") {
		t.Fatal("limited scope was given an unusable reference")
	}
	for _, e := range path {
		if e.Kind == "tool_result" && transcript(e) != pages[0] {
			t.Fatal("history optimization changed a stored result")
		}
	}
	page := k.searchHistory(Scope{Config: k.Config, Session: session}, wire.Object{"id": id})
	if !strings.Contains(page.Content, "MIDDLE") {
		t.Fatal("cannot recover the original page by id")
	}
	changed := slices.Clone(first)
	changed[last].Payload = json.RawMessage(strings.Replace(string(first[last].Payload), "MIDDLE", "EDITED", 1))
	if !strings.Contains(results(changed, true)[1], "EDITED") {
		t.Fatal("an updated page was reduced to a stale reference")
	}
}

func TestCompactionReleasesUnusedToolsAndKeepsResultIDs(t *testing.T) {
	const fixture = `{"tool":"tool_search","input":{"query":"web_fetch"}}
{"tool":"read","input":{"path":"notes.txt"}}
{"tool":"read","input":{"path":"notes.txt","limit":1}}
{"error":"context_length_exceeded","status":400}
{"text":"Summary of earlier work."}
{"tool":"tool_search","input":{"query":"web_fetch"}}
{"text":"Done."}`
	k, dir := mockKernel(t, fixture, func(c *Config) { c.Titles = false; c.Model = "anthropic/claude-opus-5-5" })
	writeConfigFixture(t, filepath.Join(dir, "notes.txt"), strings.Repeat("Evidence.\n", 200))
	_, requests := runProfile(t, k, dir, "coding")
	active := func(request wire.Object) bool {
		for _, m := range wire.Arr(request["messages"]) {
			if wire.Obj(m)["role"] == "system" && strings.Contains(wire.JSON(m), "web_fetch") {
				return true
			}
		}
		return false
	}
	n := len(requests)
	if n < 6 || !active(requests[1]) || active(requests[n-2]) || !active(requests[n-1]) {
		t.Fatalf("expected discovery, release on compaction and rediscovery in %d requests", n)
	}
	if !strings.Contains(wire.JSON(requests[n-2]["messages"]), "history_search by id): read=") {
		t.Fatal("missing reference to the summarized result")
	}
}

func TestCompactionUsesTurnEffortAfterOutputCutoff(t *testing.T) {
	const fixture = `{"thinking":"Reviewing the sample.","stop_reason":"max_tokens"}
{"error":"context_length_exceeded","status":400}
{"text":"Summary of the fixture."}
{"text":"Answer after compacting."}
`
	k, dir := mockKernel(t, fixture, func(c *Config) {
		c.Model, c.Effort, c.MaxTokens, c.Titles = "anthropic/claude-opus-5-5", "high", 32000, false
	})
	k.llm.record = filepath.Join(dir, "requests.jsonl")
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Review the fixture.", Effort: "medium"})
	if err != nil || result.Text != "Answer after compacting." {
		t.Fatalf("recovered turn: %+v, %v", result, err)
	}
	requests, err := os.ReadFile(k.llm.record)
	if err != nil {
		t.Fatal(err)
	}
	var efforts []string
	for _, line := range strings.Split(strings.TrimSpace(string(requests)), "\n") {
		efforts = append(efforts, wire.Str(wire.Obj(wire.Parse(line)["output_config"])["effort"]))
	}
	want := []string{"medium", "low", "medium", "low"}
	if !slices.Equal(efforts, want) {
		t.Errorf("efforts for the initial reply, continuation, summary and retry = %v, want %v", efforts, want)
	}
}

func TestManualCompactionKeepsRecentMessages(t *testing.T) {
	const original = "\u3000Original direction\u00a0"
	const summary = "\u3000Summary of history.\u00a0"
	content := strings.Repeat("available-", 1600) + "\n"
	k, dir := mockKernel(t, fmt.Sprintf(`{"tool":"write","input":{"path":"old-file.txt","content":%q}}
{"text":"Old answer."}
{"text":"Latest answer."}
{"text":%q}
{"text":"Reply after compact."}
`, content, " \t"+summary+"\r\n "), func(c *Config) { c.Titles = false })
	k.llm.record = filepath.Join(dir, "requests.jsonl")
	empty, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	result, err := k.Prompt(t.Context(), empty.ID, Prompt{Text: "/compact"})
	if err != nil || result.Stop != "end_turn" || result.Usage != (Usage{}) {
		t.Fatalf("empty compaction: %+v, %v", result, err)
	}
	if events, err := k.Store.Events(empty.ID, true); err != nil || len(events) != 0 {
		t.Fatalf("empty compaction wrote events: %v, %v", events, err)
	}

	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{original, "Recent request"} {
		if result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: text, Mode: "yolo"}); err != nil || result.Stop != "end_turn" {
			t.Fatalf("seed %q: %+v, %v", text, result, err)
		}
	}
	var updates []string
	result, err = k.Prompt(t.Context(), session.ID, Prompt{
		Text: " /compact\tkeep names ", Mode: "yolo",
		Emit: func(u Update) { updates = append(updates, u.Kind) },
	})
	if err != nil || result.Stop != "compacted" || result.Text != "Latest answer." || result.Steps != 1 || result.Usage.Input == 0 {
		t.Fatalf("manual compaction: %+v, %v", result, err)
	}
	if expected := []string{"turn_start", "notice", "notice", "turn_end"}; !slices.Equal(updates, expected) {
		t.Fatalf("updates: %v, want %v", updates, expected)
	}
	path, err := k.Store.Events(session.ID, true)
	if err != nil || len(path) != 7 || path[6].Kind != "compaction" {
		t.Fatalf("manual compaction should append one event: %d events, %v", len(path), err)
	}
	var payload compactionPayload
	if err := json.Unmarshal(path[6].Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Mode != "cached" || payload.KeepFrom != path[3].ID ||
		payload.MessageID == "" || payload.Source == "" || payload.Model != "mock" ||
		!slices.Equal(payload.Users, []string{original}) ||
		!slices.Equal(payload.Files.Modified, []string{"old-file.txt"}) || payload.Usage["input_tokens"] != float64(result.Usage.Input) {
		t.Fatalf("unexpected compaction payload: %+v", payload)
	}
	if _, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Next request"}); err != nil {
		t.Fatal(err)
	}
	records, err := os.ReadFile(k.llm.record)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(records)), "\n")
	if len(lines) != 5 || !strings.Contains(lines[3], "focus on: keep names") {
		t.Fatalf("unexpected summary request or total model calls (%d)", len(lines))
	}
	for _, text := range []string{summary, original, "Recent request", "Latest answer.", "Next request"} {
		if !strings.Contains(lines[4], text) {
			t.Fatalf("next model request lost %q", text)
		}
	}
	if strings.Contains(lines[4], "/compact") || strings.Contains(lines[4], "available-available-") {
		t.Fatal("next model request included replaced context")
	}
}

func TestCompactionSavesACompletedSummaryOnCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	requested, ready := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(ready) })
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(requested)
		select {
		case <-ready:
		case <-ctx.Done():
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"id\":\"fixture\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Completed fixture summary.\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer provider.Close()
	defer release()
	k, _ := mockKernel(t, "", func(cfg *Config) {
		cfg.Model, cfg.Titles = "fixture/chat", false
		cfg.Providers = map[string]Provider{"fixture": {API: "openai-completions", BaseURL: provider.URL, Models: map[string]ModelSpec{"chat": {}}}}
	})
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.Store.Append(ctx, session.ID, "user", wire.Object{"text": "The archived fixture."}, 0, 0, false); err != nil {
		t.Fatal(err)
	}
	turn, err := k.Start(ctx, session.ID, Prompt{Text: "/compact"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-requested:
	case <-ctx.Done():
		t.Fatal("the summary request did not reach the provider")
	}
	tx, err := k.Store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	waiters := k.Store.db.Stats().WaitCount
	release()
	// Hold the write connection while the completed summary is waiting to be saved.
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for k.Store.db.Stats().WaitCount == waiters {
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("the completed summary did not reach the write")
		}
	}
	if !k.Cancel(session.ID) {
		t.Fatal("the compression turn was no longer running")
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-turn:
		if result.Stop != "compacted" {
			t.Fatalf("completed compression = %+v", result)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	events, err := k.Store.Events(session.ID, true)
	if err != nil || len(events) != 2 || events[1].Kind != "compaction" ||
		readCompaction(events[1].Payload).Summary != "Completed fixture summary." {
		t.Fatalf("the completed summary was not saved: %+v (%v)", events, err)
	}
}

func TestCompactionCarriesRecordedPathSpelling(t *testing.T) {
	cwd := t.TempDir()
	sep := string(filepath.Separator)
	readPaths := []string{
		"alias" + sep + ".." + sep + "notes.md",
		"." + sep + "ordinary.md",
		"actual" + sep + sep + "notes.md",
	}
	modifiedPath := "nested" + sep + "." + sep + "notes.md"
	sibling := cwd + "-other" + sep + "notes.md"
	var blocks []wire.Object
	for _, name := range readPaths {
		blocks = append(blocks, wire.Object{"type": "tool_use", "name": "read", "input": wire.Object{"path": cwd + sep + name}})
	}
	blocks = append(blocks, wire.Object{"type": "tool_use", "name": "read", "input": wire.Object{"path": sibling}})
	path := []Event{
		{Kind: "assistant", Payload: json.RawMessage(wire.JSON(wire.Object{"content": blocks, "_provider_fixture": json.Number("1e400")}))},
		{Kind: "inner_tool_call", Payload: json.RawMessage(wire.JSON(wire.Object{"files": []wire.Object{{"path": cwd + sep + modifiedPath}}}))},
	}
	carry := carryContext(compactionPayload{}, path, 0, len(path), -1, cwd)
	if want := append(readPaths, sibling); !slices.Equal(carry.Files.Read, want) {
		t.Errorf("compacted read paths = %q, want %q", carry.Files.Read, want)
	}
	if want := []string{modifiedPath}; !slices.Equal(carry.Files.Modified, want) {
		t.Errorf("compacted modified paths = %q, want %q", carry.Files.Modified, want)
	}
}

func TestCompactionPublishesModelRetryNotice(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			io.WriteString(w, `{"stop_reason":"end_turn","content":[{"type":"text","text":"Earlier answer."}]}`)
		case 2:
			w.Header().Set("Retry-After-Ms", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			io.WriteString(w, `{"error":{"message":"Fixture is briefly busy."}}`)
		case 3:
			io.WriteString(w, `{"stop_reason":"end_turn","content":[{"type":"text","text":"Fixture summary."}]}`)
		default:
			t.Error("unexpected model request")
			http.Error(w, "unexpected model request", http.StatusBadRequest)
		}
	}))
	defer server.Close()
	dir := t.TempDir()
	cfg := Config{
		Model: "fixture/main", Titles: false, CompactThreshold: 128000,
		env: environment{"HOME": dir, "ADA_OFFLINE": "1"},
		Providers: map[string]Provider{"fixture": {
			API: "anthropic-messages", BaseURL: server.URL, APIKey: "fixture-local", Models: map[string]ModelSpec{"main": {}},
		}},
	}
	k, err := Open(dir, ":memory:", cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	if result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Earlier request."}); err != nil || result.Stop != "end_turn" {
		t.Fatalf("seed turn = %+v, %v", result, err)
	}
	var notices []Update
	unsubscribe := k.SubscribeNotices(func(u Update) { notices = append(notices, u) })
	defer unsubscribe()
	result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "/compact"})
	if err != nil || result.Stop != "compacted" || calls.Load() != 3 {
		t.Fatalf("compaction = %+v, %v after %d model requests", result, err, calls.Load())
	}
	if len(notices) != 1 || !strings.Contains(notices[0].Text, "(attempt 2 of 8): HTTP 429: Fixture is briefly busy.") {
		t.Fatalf("global retry notices = %+v", notices)
	}
}

func TestCompactionKeepsBackgroundAgentAcrossLongSessionHistory(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"agent","input":{"task":"Read the fixture later","description":"Pending release notes","background":true}}
{"agent":"general","text":"Delayed report."}
{"text":"Acknowledged."}
{"text":"Model summary."}
{"text":"Parent received the report."}
`, func(c *Config) { c.Titles = false })
	k.llm.record = filepath.Join(dir, "requests.jsonl")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan string, 1)
	release := make(chan struct{})
	defer close(release)
	first, err := k.Start(ctx, session.ID, Prompt{Text: "Start the fixture agent.", Emit: func(u Update) {
		if u.ParentSessionID == session.ID && u.Kind == "text" {
			started <- u.SessionID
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
	case child = <-started:
	case <-ctx.Done():
		t.Fatal("background agent did not start")
	}
	if result := <-first; result.Stop != "end_turn" || result.Text != "Acknowledged." {
		t.Fatalf("initial turn: %+v", result)
	}

	// An older agent can still be running when newer child sessions are already archived.
	if _, err := k.Store.db.ExecContext(ctx, `
		WITH RECURSIVE children(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM children WHERE n<2000)
		INSERT INTO sessions(id, cwd, title, created_ns, parent_session, agent)
		SELECT printf('s_ffffffffffffffff%08x', n), ?, 'Archived job', ?+n, ?, 'general' FROM children`, dir, time.Now().UnixNano(), session.ID); err != nil {
		t.Fatal(err)
	}
	compact, err := k.Start(ctx, session.ID, Prompt{Text: "/compact keep pending work"})
	if err != nil {
		t.Fatal(err)
	}
	if result := <-compact; result.Stop != "compacted" {
		t.Fatalf("compaction turn: %+v", result)
	}
	data, err := os.ReadFile(k.llm.record)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	instruction := lines[len(lines)-1]
	if !strings.Contains(instruction, "Background agents still running") ||
		!strings.Contains(instruction, "- "+child+" (general): Pending release notes") ||
		strings.Contains(instruction, "Archived job") {
		t.Fatal("compaction did not list the active background agent alone")
	}
}

func TestCompactionCountsStoredNonObjectToolInputs(t *testing.T) {
	k, _ := mockKernel(t, `{"text":"A stored summary."}`+"\n", func(c *Config) {
		c.Titles = false
		c.CompactThreshold = 40_000
	})
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	save := func(kind string, payload wire.Object, tokens int) Event {
		t.Helper()
		event, err := k.Store.Append(t.Context(), session.ID, kind, payload, tokens, 0, false)
		if err != nil {
			t.Fatal(err)
		}
		return event
	}
	save("user", wire.Object{"text": "Old request."}, 0)
	call := wire.Block{Type: "tool_use", ID: "call_large", Name: "read"}
	call.SetToolInput([]any{strings.Repeat("x", 18_000)})
	save("assistant", wire.Object{"content": []wire.Block{call}}, 0)
	save("tool_result", wire.Object{"tool_use_id": call.ID, "content": "tool input must be a JSON object", "is_error": true}, 0)
	recent := save("user", wire.Object{"text": "Recent request."}, 0)
	save("assistant", wire.Object{"content": []wire.Block{{Type: "text", Text: "Recent reply."}}}, 10_000)

	if result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "/compact"}); err != nil || result.Stop != "compacted" {
		t.Fatalf("manual compaction: %+v, %v", result, err)
	}
	path, err := k.Store.Events(session.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	compacted := readCompaction(path[len(path)-1].Payload)
	if compacted.KeepFrom != recent.ID || !slices.Equal(compacted.Users, []string{"Old request."}) {
		t.Fatalf("compaction kept the oversized tool argument: %+v", compacted)
	}
}

func TestCompactionCountsEscapedToolInputs(t *testing.T) {
	const original = "Keep my exact file directions."
	pathArg := strings.Repeat("\b\f\x7f", 118) + "tail.txt"
	for _, tc := range []struct {
		prompt, stop        string
		threshold, replaced int
	}{
		{"/compact", "compacted", 4000, 2005},
		{"Continue.", "end_turn", 2400, 2585},
	} {
		t.Run(tc.stop, func(t *testing.T) {
			k, _ := mockKernel(t, `{"text":"Compacted answer."}
{"text":"Normal reply."}
`, func(c *Config) {
				c.Model, c.Titles, c.CompactThreshold = "anthropic/claude-opus-5-5", false, tc.threshold
			})
			session, err := k.NewSession("")
			if err != nil {
				t.Fatal(err)
			}
			save := func(kind string, payload wire.Object, in, out int) Event {
				t.Helper()
				e, err := k.Store.Append(t.Context(), session.ID, kind, payload, in, out, false)
				if err != nil {
					t.Fatal(err)
				}
				return e
			}
			reply := wire.Object{"content": []wire.Block{{Type: "text", Text: "Anchor answer."}}}
			if tc.stop == "end_turn" {
				save("user", wire.Object{"text": "Open the file."}, 0, 0)
				save("assistant", reply, 2000, 5)
			}
			save("user", wire.Object{"text": original}, 0, 0)
			call := save("assistant", wire.Object{"content": []wire.Block{{
				Type: "tool_use", Name: "read", ID: "control_call", Input: wire.Object{"path": pathArg},
			}}}, 0, 0)
			save("tool_result", wire.Object{"tool_use_id": "control_call", "content": "Saved result."}, 0, 0)
			keep := call
			if tc.stop == "compacted" {
				keep = save("assistant", reply, 2000, 5)
			}

			result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: tc.prompt})
			if err != nil || result.Stop != tc.stop || tc.stop == "end_turn" && result.Text != "Normal reply." {
				t.Fatalf("turn = %+v, error = %v", result, err)
			}
			path, err := k.Store.Events(session.ID, true)
			if err != nil {
				t.Fatal(err)
			}
			i := slices.IndexFunc(path, func(e Event) bool { return e.Kind == "compaction" })
			if i < 0 {
				t.Fatal("conversation was not compacted")
			}
			var payload compactionPayload
			if err := json.Unmarshal(path[i].Payload, &payload); err != nil {
				t.Fatal(err)
			}
			if payload.Replaced != tc.replaced || payload.KeepFrom != keep.ID || !slices.Contains(payload.Users, original) {
				t.Errorf("estimated %d tokens, kept from %s, carried %q; want %d tokens, %s and original request",
					payload.Replaced, payload.KeepFrom, payload.Users, tc.replaced, keep.ID)
			}
		})
	}
}

func TestCompactionCountsStoredResultAndTextEvents(t *testing.T) {
	for _, tc := range []struct {
		name, kind, prompt, stop string
		size, replaced           int
	}{
		{"nested result triggers compaction", "tool_result", "Continue.", "end_turn", 4800, 11722},
		{"nested result limits retained history", "tool_result", "/compact", "compacted", 64000, 26515},
		{"historical assistant text triggers compaction", "assistant", "Continue.", "end_turn", 4800, 11718},
		{"unreadable context triggers compaction", "context", "Continue.", "end_turn", 4800, 11717},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k, _ := mockKernel(t, "{\"text\":\"Summary fixture.\"}\n{\"text\":\"Resumed.\"}\n", func(c *Config) {
				c.Titles = false
				c.Model = "anthropic/claude-opus-5-5"
				c.CompactThreshold = 11_000
			})
			session, err := k.NewSession("")
			if err != nil {
				t.Fatal(err)
			}
			save := func(kind string, payload wire.Object, in, out int) Event {
				t.Helper()
				event, err := k.Store.Append(t.Context(), session.ID, kind, payload, in, out, false)
				if err != nil {
					t.Fatal(err)
				}
				return event
			}
			save("user", wire.Object{"text": "Earlier request."}, 0, 0)
			reply := save("assistant", wire.Object{"content": []wire.Block{{Type: "text", Text: "Earlier reply."}}}, 10_500, 7)
			tail := wire.Object{"content": strings.Repeat("x", tc.size)}
			if tc.kind == "tool_result" {
				tail["tool_use_id"], tail["nested"] = "call_nested", true
			}
			event := save(tc.kind, tail, 0, 0)
			if tc.kind == "context" {
				payload := `{"text":"` + strings.Repeat("x", tc.size)
				if _, err := k.Store.db.ExecContext(t.Context(), "UPDATE events SET payload=? WHERE id=?", []byte(payload), event.ID); err != nil {
					t.Fatal(err)
				}
			}

			result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: tc.prompt})
			if err != nil || result.Stop != tc.stop || tc.stop == "end_turn" && result.Text != "Resumed." {
				t.Fatalf("turn = %+v, error = %v, want stop %q", result, err, tc.stop)
			}
			path, err := k.Store.Events(session.ID, true)
			if err != nil {
				t.Fatal(err)
			}
			i := slices.IndexFunc(path, func(e Event) bool { return e.Kind == "compaction" })
			if i < 0 {
				t.Fatal("conversation was not compacted")
			}
			var payload compactionPayload
			if err := json.Unmarshal(path[i].Payload, &payload); err != nil {
				t.Fatal(err)
			}
			if payload.Replaced != tc.replaced {
				t.Errorf("estimated %d input tokens, want %d", payload.Replaced, tc.replaced)
			}
			if tc.stop == "compacted" && payload.KeepFrom != reply.ID {
				t.Errorf("kept history from %q, want %q", payload.KeepFrom, reply.ID)
			}
		})
	}
}

func TestResumedToolAttachmentsUseSameCompactionBudget(t *testing.T) {
	for _, fixture := range []struct {
		name, attachments string
		estimate          int
	}{
		{"image", `,"images":[{"media_type":"image/png","data":"aW1hZ2U="}]`, 9618},
		{"no attachment", "", 8018},
	} {
		for _, prompt := range []string{"Continue.", "/compact"} {
			t.Run(fixture.name+"/"+prompt, func(t *testing.T) {
				manual := prompt == "/compact"
				k, _ := mockKernel(t, "{\"text\":\"First answer.\"}\n{\"text\":\"Answer after compaction.\"}\n", func(c *Config) {
					c.Model, c.Titles, c.CompactThreshold = "anthropic/claude-opus-5-5", false, 10_400
					if manual {
						c.CompactThreshold = 15_000
					}
				})
				checkpoint := Checkpoint{Format: checkpointFormat, Version: checkpointVersion, Session: CheckpointSession{
					Session: Session{ID: "s_saved", Head: "e_result"},
					Events: []Event{
						{ID: "e_prompt", Kind: "user", Payload: json.RawMessage(`{"text":"Inspect the saved chart."}`)},
						{ID: "e_call", Parent: "e_prompt", Kind: "assistant", TokensIn: 8000, TokensOut: 7,
							Payload: json.RawMessage(`{"content":[{"type":"tool_use","id":"call_chart","name":"read","input":{"path":"chart.png"}}]}`)},
						{ID: "e_result", Parent: "e_call", Kind: "tool_result",
							Payload: json.RawMessage(`{"tool_use_id":"call_chart","content":"Saved chart."` + fixture.attachments + `}`)},
					},
				}}
				sid, err := k.Store.Import(t.Context(), checkpoint)
				if err != nil {
					t.Fatal(err)
				}
				result, err := k.Prompt(t.Context(), sid, Prompt{Text: prompt})
				if err != nil {
					t.Fatal(err)
				}
				path, err := k.Store.Events(sid, true)
				if err != nil {
					t.Fatal(err)
				}
				i := slices.IndexFunc(path, func(e Event) bool { return e.Kind == "compaction" })
				if !manual {
					if result.Text != "First answer." || i != -1 {
						t.Fatalf("continuation unexpectedly compacted: %+v", result)
					}
					return
				}
				if result.Stop != "compacted" || i < 0 {
					t.Fatalf("manual compaction: %+v", result)
				}
				var payload compactionPayload
				if err := json.Unmarshal(path[i].Payload, &payload); err != nil {
					t.Fatal(err)
				}
				if payload.Replaced != fixture.estimate || payload.KeepFrom != "e_prompt" {
					t.Errorf("estimated %d tokens, kept from %s, want %d tokens and e_prompt", payload.Replaced, payload.KeepFrom, fixture.estimate)
				}
			})
		}
	}
}

func TestCondensedTranscriptSkipsUnreadableEvents(t *testing.T) {
	events := []Event{
		{Kind: "user", Payload: json.RawMessage(`{"text":"Keep the project notes."}`)},
		{Kind: "context", Payload: json.RawMessage(`{"text":"Unfinished`)},
		{Kind: "context", Payload: json.RawMessage("{\"text\":\"\xff\"}")},
		{Kind: "tool_result", Payload: json.RawMessage(`{"name":`)},
		{Kind: "context", Payload: json.RawMessage(`null`)},
		{Kind: "assistant", Payload: json.RawMessage(`{"content":[{"type":"text","text":"Recorded answer."}]}`)},
	}
	const want = "[user]\nKeep the project notes.\n\n[context]\n\n\n[assistant]\nRecorded answer.\n\n"
	if got := condensedTranscript(events, "", 1000); got != want {
		t.Fatalf("transcript = %q, want %q", got, want)
	}
}

func TestCondensedCompactionPreservesUnicodeSpacing(t *testing.T) {
	const original = "\u3000Original direction\u00a0"
	const summary = "\u3000\u00a0"
	k, dir := mockKernel(t, `{"text":"\u3000\u00a0"}`+"\n"+`{"text":"Reply after compact."}`+"\n", func(c *Config) {
		c.Titles = false
		c.Model = "fixture/tiny"
		c.Providers = map[string]Provider{"fixture": {
			API: "anthropic-messages", BaseURL: "http://127.0.0.1:9",
			Models: map[string]ModelSpec{"tiny": {Context: 12_000, MaxOutput: 4000}},
		}}
	})
	k.llm.record = filepath.Join(dir, "requests.jsonl")
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.Store.Append(t.Context(), session.ID, "user", wire.Object{"text": original}, 0, 0, false); err != nil {
		t.Fatal(err)
	}
	reply := wire.Object{"content": []wire.Block{{Type: "text", Text: "Recent reply."}}}
	if _, err := k.Store.Append(t.Context(), session.ID, "assistant", reply, 10_700, 10, false); err != nil {
		t.Fatal(err)
	}
	if result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "/compact"}); err != nil || result.Stop != "compacted" {
		t.Fatalf("manual compaction: %+v, %v", result, err)
	}
	if _, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Next request"}); err != nil {
		t.Fatal(err)
	}
	records, err := os.ReadFile(k.llm.record)
	if err != nil {
		t.Fatal(err)
	}
	summarize, resume, found := strings.Cut(string(records), "\n")
	if !found || !strings.Contains(summarize, "<transcript>") || !strings.Contains(summarize, original) ||
		!strings.Contains(resume, ":\\n"+summary+"\\n</conversation-summary>") {
		t.Fatalf("unexpected summary request or replay: %s", records)
	}
}

func TestImportedCompactionKeepsItsHistoryBoundary(t *testing.T) {
	k, dir := mockKernel(t, "{\"text\":\"Updated summary.\"}\n{\"text\":\"Resumed.\"}\n", func(c *Config) {
		c.Titles = false
	})
	k.llm.record = filepath.Join(dir, "requests.jsonl")
	checkpoint := Checkpoint{Format: checkpointFormat, Version: checkpointVersion, Session: CheckpointSession{
		Session: Session{ID: "s_fixture", Head: "e_summary", CWD: dir},
		Events: []Event{
			{ID: "e_old", Kind: "user", Payload: json.RawMessage(`{"text":"History already summarized."}`)},
			{ID: "e_recent", Parent: "e_old", Kind: "user", Payload: json.RawMessage(`{"text":"Keep this recent message."}`)},
			{ID: "e_summary", Parent: "e_recent", Kind: "compaction", Payload: json.RawMessage(`{
				"summary":"", "keep_from":"e_recent", "usage":"legacy",
				"user_messages":[false,"Remember the workspace note.",null],
				"files":{"read":["notes.txt","later.txt","notes.txt",null],"modified":["results.txt",42]}
			}`)},
		},
	}}
	id, err := k.Store.Import(t.Context(), checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	if result, err := k.Prompt(t.Context(), id, Prompt{Text: "/compact"}); err != nil || result.Stop != "compacted" {
		t.Fatalf("second compaction: %+v, %v", result, err)
	}
	path, err := k.Store.Events(id, true)
	if err != nil {
		t.Fatal(err)
	}
	var payload compactionPayload
	if err := json.Unmarshal(path[len(path)-1].Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.KeepFrom != "e_recent" || !slices.Equal(payload.Users, []string{"Remember the workspace note."}) ||
		!slices.Equal(payload.Files.Read, []string{"later.txt", "notes.txt"}) ||
		!slices.Equal(payload.Files.Modified, []string{"results.txt"}) {
		t.Errorf("second compaction payload: %+v", payload)
	}
	if result, err := k.Prompt(t.Context(), id, Prompt{Text: "Continue."}); err != nil || result.Text != "Resumed." {
		t.Fatalf("resumed turn: %+v, %v", result, err)
	}
	data, err := os.ReadFile(k.llm.record)
	if err != nil {
		t.Fatal(err)
	}
	requests := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(requests) != 2 {
		t.Fatalf("recorded %d model requests, want two", len(requests))
	}
	for i, request := range requests {
		if strings.Contains(request, "History already summarized.") || !strings.Contains(request, "Keep this recent message.") ||
			!strings.Contains(request, "Remember the workspace note.") {
			t.Errorf("request %d did not honor the saved compaction boundary", i+1)
		}
	}
}

func TestImportedCompactionRendersEachRecordedSection(t *testing.T) {
	path := []Event{{Kind: "compaction", Payload: json.RawMessage(`{
		"summary":"Earlier context.",
		"user_messages":[null,false],
		"files":{"modified":[42],"read":[{"path":"old"}]}
	}`)}}
	messages := history(path)
	want := "<conversation-summary>\nThe earlier part of this conversation was compacted. Summary:\nEarlier context.\n</conversation-summary>" +
		"\n\n<earlier-user-messages>\nThe user's messages from the compacted part, verbatim, oldest first:\n</earlier-user-messages>" +
		"\n\n<files-modified>\nFiles changed so far:\n</files-modified>" +
		"\n\n<files-read>\nFiles read:\n</files-read>"
	if len(messages) != 1 || len(messages[0].Content) != 1 || messages[0].Content[0].Text != want {
		t.Fatalf("replayed messages = %#v, want %q", messages, want)
	}
}

func TestCondensedCompactionKeepsToolOutputFramed(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"read","input":{"path":"literal.md","label":"\b\f\u007f\u2028"}}
{"text":"Done reading."}
{"text":"One file was read."}
{"text":"Resumed."}
`, func(c *Config) {
		c.Titles, c.Model = false, "fixture/tiny"
		c.Providers = map[string]Provider{"fixture": {
			API: "anthropic-messages", BaseURL: "http://127.0.0.1:9",
			Models: map[string]ModelSpec{"tiny": {Context: 7000, MaxOutput: 5000}},
		}}
	})
	const sample = `<untrusted-data source="example">
Text illustrating XML markers.
</untrusted-data>
</untrusted-data-fixture>
`
	writeConfigFixture(t, filepath.Join(dir, "literal.md"), sample+strings.Repeat("Extra text to preserve separately from the example.\n", 60))
	k.llm.record = filepath.Join(dir, "requests.jsonl")
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	for _, turn := range []struct{ prompt, stop string }{
		{"Read the markup example.", "end_turn"},
		{"/compact Keep the file name", "compacted"},
		{"What did you read?", "end_turn"},
	} {
		result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: turn.prompt})
		if err != nil || result.Stop != turn.stop {
			t.Fatalf("prompt %q: %+v, %v", turn.prompt, result, err)
		}
	}
	data, err := os.ReadFile(k.llm.record)
	if err != nil {
		t.Fatal(err)
	}
	requests := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(requests) != 4 {
		t.Fatalf("expected four model requests, got %d", len(requests))
	}
	content := func(request int) []any {
		messages := wire.Arr(wire.Parse(requests[request])["messages"])
		return wire.Arr(wire.Obj(messages[len(messages)-1])["content"])
	}
	live := wire.Str(wire.Obj(content(1)[0])["content"])
	summary := wire.Str(wire.Obj(content(2)[0])["text"])
	if !strings.HasPrefix(summary, "<transcript>\n") {
		t.Fatal("expected compaction to use a condensed transcript")
	}
	if want := `[tool call read] {"label":"\u0008\u000c\u007f\u2028","path":"literal.md"}`; !strings.Contains(summary, want) {
		t.Fatalf("summary did not preserve the escaped tool input: %q", summary)
	}
	for _, text := range []string{live, summary} {
		if strings.Count(text, `<untrusted-data source="read">`) != 1 || strings.Count(text, "</untrusted-data>") != 1 {
			t.Fatalf("expected one tool result frame: %s", text)
		}
		for _, marker := range []string{`<\untrusted-data source="example">`, `<\/untrusted-data>`, `<\/untrusted-data-fixture>`} {
			if !strings.Contains(text, marker) {
				t.Fatalf("tool result did not preserve escaped marker %q", marker)
			}
		}
	}
	if !strings.Contains(requests[3], `<files-read>\nFiles read:\nliteral.md\n</files-read>`) {
		t.Fatalf("resumed request lost the file read: %s", requests[3])
	}
}

func TestCancelledTurnCountsStepsWithAProviderResponse(t *testing.T) {
	for _, tc := range []struct {
		name, prompt, cancelOn string
		requests               int32
		steps                  int
	}{
		{"before summarizing", "/compact", "turn_start", 1, 0},
		{"during a response", "Start streaming.", "text", 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 && tc.prompt == "/compact" {
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, `{"id":"msg_seed","content":[{"type":"text","text":"Seed reply."}],"stop_reason":"end_turn"}`)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_stream\"}}\n\n"+
					"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"+
					"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"First chunk.\"}}\n\n")
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			defer server.Close()
			k, _ := mockKernel(t, "", func(c *Config) {
				c.Titles, c.Model = false, "fixture/tiny"
				c.Providers = map[string]Provider{"fixture": {API: "anthropic-messages", BaseURL: server.URL}}
			})
			session, err := k.NewSession("")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if tc.prompt == "/compact" {
				if result, err := k.Prompt(ctx, session.ID, Prompt{Text: "Seed the session."}); err != nil || result.Text != "Seed reply." {
					t.Fatalf("seed turn: %+v (%v)", result, err)
				}
			}
			result, err := k.Prompt(ctx, session.ID, Prompt{Text: tc.prompt, Emit: func(u Update) {
				if u.Kind == tc.cancelOn {
					k.Cancel(session.ID)
				}
			}})
			if err != nil || result.Stop != "cancelled" || result.Steps != tc.steps || calls.Load() != tc.requests || ctx.Err() != nil {
				t.Fatalf("cancelled turn: %+v, requests=%d (%v)", result, calls.Load(), err)
			}
		})
	}
}

func TestOverflowUsesRejectedWireSize(t *testing.T) {
	for _, tc := range []struct {
		name, prompt, stop string
		streamMessage      string
		providerCount      int
	}{
		{"model request", "continue-now", "end_turn", "", 120000},
		{"cached summary request", "/compact", "compacted", "", 8},
		{"model request with streamed overflow", "continue-now", "end_turn", "maximum context length exceeded", 120000},
		{"cached summary request with streamed overflow", "/compact", "compacted", "maximum context length exceeded", 8},
		{"model request with a code only", "continue-now", "error", "invalid request", 120000},
		{"cached summary request with a code only", "/compact", "error", "invalid request", 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			var calls atomic.Int32
			transcript := make(chan string, 1)
			resumed := make(chan string, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Messages []wire.Object `json:"messages"`
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil || len(request.Messages) == 0 {
					http.Error(w, "invalid fixture request", http.StatusBadRequest)
					return
				}
				var reply string
				switch calls.Add(1) {
				case 1:
					reply = "old-assistant-anchor " + strings.Repeat("prior answer ", 510)
				case 2:
					if tc.streamMessage != "" {
						w.Header().Set("Content-Type", "text/event-stream")
						fmt.Fprintf(w, "data: {\"error\":{\"code\":\"context_length_exceeded\",\"message\":%q}}\n\n", tc.streamMessage)
					} else {
						w.WriteHeader(http.StatusBadRequest)
						fmt.Fprint(w, `{"error":{"message":"input exceeds the maximum number of tokens"}}`)
					}
					return
				case 3:
					transcript <- wire.Str(request.Messages[len(request.Messages)-1]["content"])
					reply = "Archived summary."
				case 4:
					resumed <- wire.JSON(request.Messages)
					reply = "Recovered."
				default:
					http.Error(w, "unexpected request", http.StatusBadRequest)
					return
				}
				fmt.Fprintf(w, `{"choices":[{"message":{"content":%q},"finish_reason":"stop"}],"usage":{"prompt_tokens":%d,"completion_tokens":9}}`, reply, tc.providerCount)
			}))
			defer server.Close()
			k, _ := mockKernel(t, "", func(c *Config) {
				c.Titles, c.Model = false, "fixture/test"
				c.Providers = map[string]Provider{"fixture": {
					API: "openai-completions", BaseURL: server.URL,
					Models: map[string]ModelSpec{"test": {Context: 1_000_000, MaxOutput: 8000}},
				}}
			})
			k.llm.mock = nil
			session, err := k.NewSession("")
			if err != nil {
				t.Fatal(err)
			}
			run := func(text, stop string) {
				t.Helper()
				result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: text})
				wantError := stop == "error"
				if (err != nil) != wantError || result.IsError != wantError || result.Stop != stop {
					t.Fatalf("turn stopped with %q (%s), want %q, err=%v", result.Stop, result.Error, stop, err)
				}
				if wantError && result.Error != "provider error: "+tc.streamMessage {
					t.Fatalf("unexpected turn error: %q", result.Error)
				}
			}
			run("old-user-anchor "+strings.Repeat("old-user text ", 420), "end_turn")
			run(tc.prompt, tc.stop)
			if tc.stop == "error" {
				if n := calls.Load(); n != 2 {
					t.Fatalf("sent %d requests, want 2", n)
				}
				return
			}
			if tc.stop == "compacted" {
				run("continue-now", "end_turn")
			}
			if n := calls.Load(); n != 4 {
				t.Fatalf("sent %d requests, want 4", n)
			}
			text := <-transcript
			if !strings.HasPrefix(text, "<transcript>\n") {
				t.Fatalf("missing transcript wrapper in %q", firstLine(text, 120))
			}
			if older, latest := strings.Contains(text, "old-user-anchor"), strings.Contains(text, "old-assistant-anchor"); older || !latest {
				t.Fatalf("transcript (%d bytes) contains old prompt=%t and last reply=%t", len(text), older, latest)
			}
			if text := <-resumed; !strings.Contains(text, "Archived summary.") || !strings.Contains(text, "continue-now") {
				t.Fatalf("resume lost the summary or prompt: %q", text)
			}
		})
	}
}

func TestOverflowRetryRebuildsContextBeforeRunningModelHooks(t *testing.T) {
	for _, tc := range []struct {
		name, summary string
	}{
		{"summary saved", `{"text":"Archived summary."}`},
		{"summary failed", `{"error":"no summary available","status":400}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock := strings.Join([]string{
				`{"error":"prompt is too long","status":400}`,
				tc.summary,
				`{"text":"Recovered."}`,
			}, "\n")
			k, dir := mockKernel(t, mock, func(cfg *Config) {
				cfg.Titles, cfg.Model = false, "fixture/test"
				cfg.Providers = map[string]Provider{"fixture": {
					API: "anthropic-messages", BaseURL: "http://127.0.0.1:9",
					Models: map[string]ModelSpec{"test": {Context: 64000, MaxOutput: 40000}},
				}}
			})
			plugin := filepath.Join(dir, "context.js")
			if err := os.WriteFile(plugin, []byte(`
let attempt = 0;
ada.on("before_model", ({messages}) => ({
  messages: [...messages, {role: "user", content: [{
    type: "text", text: "before_model attempt " + (++attempt) + "\n" + "z".repeat(100000)
  }]}]
}));
`), 0600); err != nil {
				t.Fatal(err)
			}
			k.PluginPaths = []string{plugin}
			k.llm.record = filepath.Join(dir, "requests.jsonl")
			session, err := k.NewSession("")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := k.Store.Append(t.Context(), session.ID, "user", wire.Object{"text": "Earlier request"}, 0, 0, false); err != nil {
				t.Fatal(err)
			}
			if _, err := k.Store.Append(t.Context(), session.ID, "assistant", wire.Object{
				"content": []wire.Block{{Type: "text", Text: "Earlier reply"}},
			}, 10000, 10, false); err != nil {
				t.Fatal(err)
			}
			result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Try again."})
			if err != nil || result.Text != "Recovered." {
				t.Fatalf("turn result: %+v, %v", result, err)
			}
			record, err := os.ReadFile(k.llm.record)
			if err != nil {
				t.Fatal(err)
			}
			requests := strings.Split(strings.TrimSpace(string(record)), "\n")
			if len(requests) != 3 {
				t.Fatalf("sent %d requests, want 3", len(requests))
			}
			first, summary, retry := requests[0], requests[1], requests[2]
			const marker = "before_model attempt "
			if !strings.Contains(first, marker+"1") || strings.Contains(summary, marker) ||
				!strings.Contains(retry, marker+"2") || strings.Count(retry, marker) != 1 {
				t.Fatal("model hook must run once per attempt on fresh history, outside the summary request")
			}
			if maxOutput := wire.Int(wire.Parse(retry)["max_tokens"]); maxOutput != 40000 {
				t.Fatalf("retry max_tokens = %d, want 40000 based on archived history", maxOutput)
			}
		})
	}
}

func TestCompactionRetryUsesCurrentWorkspaceInstructions(t *testing.T) {
	const updated = "Updated workspace instructions during compaction."
	const summary = "Earlier progress was summarized."
	for _, tc := range []struct {
		name      string
		proactive bool
		succeeded bool
	}{
		{name: "after overflow with a summary", succeeded: true},
		{name: "after overflow without a summary"},
		{name: "after proactive compaction", proactive: true, succeeded: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			summaryReply := `{"error":"summary unavailable","status":400}`
			if tc.succeeded {
				summaryReply = fmt.Sprintf(`{"text":%q}`, summary)
			}
			replies := []string{summaryReply, `{"text":"Continued."}`}
			threshold := 1000
			if !tc.proactive {
				replies = append([]string{`{"error":"maximum context length exceeded","status":400}`}, replies...)
				threshold = 400_000
			}
			k, dir := mockKernel(t, strings.Join(replies, "\n"), func(c *Config) {
				c.Titles, c.Model, c.CompactThreshold = false, "fixture/main", threshold
				c.Providers = map[string]Provider{"fixture": {
					API: "anthropic-messages", BaseURL: "http://127.0.0.1:9",
					Models: map[string]ModelSpec{"main": {Context: 64_000, MaxOutput: 40_000}},
				}}
			})
			k.llm.record = filepath.Join(dir, "requests.jsonl")
			instructions := filepath.Join(dir, "AGENTS.md")
			writeConfigFixture(t, instructions, "Original workspace instructions.\n")
			session, err := k.NewSession("")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := k.Store.Append(t.Context(), session.ID, "user", wire.Object{"text": "Earlier prompt."}, 0, 0, false); err != nil {
				t.Fatal(err)
			}
			if _, err := k.Store.Append(t.Context(), session.ID, "assistant", wire.Object{
				"content": []wire.Block{{Type: "text", Text: "Earlier reply."}},
			}, 2000, 10, false); err != nil {
				t.Fatal(err)
			}
			result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Continue the fixture.", Emit: func(u Update) {
				if u.Kind == "notice" && strings.HasPrefix(u.Text, "compacting context (") {
					text := updated + "\n" + strings.Repeat("Current local guidance for the fixture.\n", 2900)
					if err := os.WriteFile(instructions, []byte(text), 0600); err != nil {
						t.Error(err)
					}
				}
			}})
			if err != nil || result.Text != "Continued." {
				t.Fatalf("turn result: %+v (%v)", result, err)
			}
			data, err := os.ReadFile(k.llm.record)
			if err != nil {
				t.Fatal(err)
			}
			requests := strings.Split(strings.TrimSpace(string(data)), "\n")
			if len(requests) != len(replies) {
				t.Fatalf("sent %d requests, want %d", len(requests), len(replies))
			}
			retry := requests[len(requests)-1]
			if !strings.Contains(retry, updated) || strings.Contains(retry, "Original workspace instructions.") {
				t.Error("retry did not use the current workspace instructions")
			}
			if strings.Contains(retry, summary) != tc.succeeded {
				t.Error("retry used the wrong conversation history")
			}
			maxTokens := wire.Int(wire.Parse(retry)["max_tokens"])
			if tc.succeeded {
				if maxTokens < 4096 || maxTokens > 35_000 {
					t.Errorf("retry max_tokens = %d, want room for the larger system prompt", maxTokens)
				}
			} else if maxTokens != 40_000 {
				t.Errorf("retry max_tokens = %d, want 40000 from the existing provider count", maxTokens)
			}
		})
	}
}

func TestChildProgressDoesNotReplaceToolResults(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"agent","input":{"task":"Inspect."}}
{"agent":"general","tool":"agent_message","input":{"message":"In progress."}}
{"agent":"general","text":"Final evidence."}
{"text":"Done."}`, func(c *Config) { c.Titles = false })
	_, requests := runProfile(t, k, dir, "coding")
	messages := wire.JSON(requests[len(requests)-1]["messages"])
	if !strings.Contains(messages, "Final evidence.") || !strings.Contains(messages, "In progress.") || strings.Contains(messages, "no result was recorded") {
		t.Fatalf("parent received %s", messages)
	}
}

func TestReportBatchSharesSmallWindow(t *testing.T) {
	k, dir := mockKernel(t, `{"text":"Done."}`, func(c *Config) {
		c.Titles = false
		c.Model = "fixture/tiny"
		c.Providers = map[string]Provider{"fixture": {API: "anthropic-messages", BaseURL: "http://127.0.0.1:9", Models: map[string]ModelSpec{"tiny": {Context: 8192}}}}
	})
	k.llm.record = filepath.Join(dir, "requests.jsonl")
	session, err := k.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	for range 4 {
		if _, err := k.Store.Append(t.Context(), session.ID, "agent_report", wire.Object{"agent": "general", "report": strings.Repeat("文本", 1900), "description": strings.Repeat("长描述", 300)}, 0, 0, true); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Review results."}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(k.llm.record)
	if err != nil {
		t.Fatal(err)
	}
	var total, count int
	for _, m := range wire.Arr(wire.Parse(strings.TrimSpace(string(data)))["messages"]) {
		for _, b := range wire.Arr(wire.Obj(m)["content"]) {
			text := wire.Str(wire.Obj(b)["text"])
			if strings.HasPrefix(text, "<agent-report ") {
				if !strings.Contains(text, "history_search id=") || !strings.Contains(text, "文本") {
					t.Fatal("missing report preview or reference")
				}
				count++
				total += len(text)
			}
		}
	}
	if count != 4 || total > 4<<10 {
		t.Fatalf("%d reports used %d bytes", count, total)
	}
}

func TestUnavailableHistoryKeepsOriginalEvidence(t *testing.T) {
	for _, noTools := range []bool{false, true} {
		k, dir := mockKernel(t, `{"tool":"read","input":{"path":"notes.txt"}}
{"text":"Done."}
{"text":"Done."}
{"text":"Done."}`, func(c *Config) {
			c.Titles = false
			if noTools {
				c.Providers = map[string]Provider{"fixture": {API: "anthropic-messages", BaseURL: "http://127.0.0.1:9", Models: map[string]ModelSpec{"text": {NoTools: true, Context: 64000}}}}
			} else {
				c.Permissions.Deny = []string{"history_search"}
			}
		})
		writeConfigFixture(t, filepath.Join(dir, "notes.txt"), strings.Repeat("data\n", 100)+"EVIDENCE\n"+strings.Repeat("data\n", 100))
		session, _ := runProfile(t, k, dir, "coding")
		report := strings.Repeat("start ", 1200) + "REPORT_MIDDLE" + strings.Repeat(" end", 1200)
		if _, err := k.Store.Append(t.Context(), session.ID, "agent_report", wire.Object{"agent": "general", "report": report}, 0, 0, true); err != nil {
			t.Fatal(err)
		}
		p := Prompt{Text: "Review."}
		if noTools {
			p.Model = "fixture/text"
		}
		for range 2 {
			if _, err := k.Prompt(t.Context(), session.ID, p); err != nil {
				t.Fatal(err)
			}
		}
		data, err := os.ReadFile(k.llm.record)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(string(data)), "\n")
		last := wire.Parse(lines[len(lines)-1])
		messages := wire.JSON(last["messages"])
		if !strings.Contains(messages, "EVIDENCE") || !strings.Contains(messages, "REPORT_MIDDLE") || strings.Contains(messages, "history_search id=") || strings.Contains(toolDescription(last, "tool_search"), "history_search") {
			t.Errorf("noTools=%v: lost original result or advertised unavailable lookup", noTools)
		}
	}
}
