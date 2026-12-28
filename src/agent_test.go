package ada

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

func TestHistoryReconcilesInterruptedToolCalls(t *testing.T) {
	event := func(kind string, payload wire.Object) Event {
		return Event{Kind: kind, Payload: json.RawMessage(wire.JSON(payload))}
	}
	path := []Event{
		event("user", wire.Object{"text": "start"}),
		event("assistant", wire.Object{"src": "ada|fixture/model", "content": []wire.Block{
			{Type: "tool_use", ID: "first", Name: "read"},
			{Type: "tool_use", ID: "second", Name: "read"},
		}}),
		event("tool_result", wire.Object{"tool_use_id": "orphan", "content": "not on this branch"}),
		{Kind: "agent_report", Payload: json.RawMessage(`{"agent":"Unfinished`)},
		event("tool_result", wire.Object{"tool_use_id": "first", "content": "recorded"}),
		event("tool_result", wire.Object{"tool_use_id": "first", "content": "duplicate"}),
		event("tools_activated", wire.Object{"names": []string{"lookup"}}),
		event("user", wire.Object{"text": "resume"}),
		event("assistant", wire.Object{"stop_reason": "refusal", "content": []wire.Block{{Type: "text", Text: "discarded"}}}),
	}
	messages := history(path)
	if len(messages) != 4 || messages[2].Role != "user" || messages[3].Role != "system" {
		t.Fatalf("unexpected history: %s", wire.JSON(messages))
	}
	blocks := messages[2].Content
	if len(blocks) != 3 || blocks[0].ToolID != "first" || blocks[0].Content != "recorded" ||
		blocks[1].ToolID != "second" || !blocks[1].IsError || blocks[2].Text != "resume" {
		t.Fatalf("unexpected recovery blocks: %s", wire.JSON(blocks))
	}

	task := []wire.Block{
		{Type: "tool_result", ToolID: "second", Content: "do the delegated task"},
		{Type: "tool_result", ToolID: "first", Content: "(handled by the parent agent; not visible to you)"},
	}
	childPath := append(path[:2:2], event("user", wire.Object{"text": "do the delegated task", "blocks": task}))
	child := history(childPath)
	if len(child) != 3 || len(child[2].Content) != 3 || child[2].Content[0].IsError ||
		child[2].Content[0].Content != task[0].Content {
		t.Fatalf("fork recovery lost its stored tool result: %s", wire.JSON(child))
	}
}

func TestHistoryMergesConsecutiveAssistantRepliesAcrossModels(t *testing.T) {
	path := []Event{
		{Kind: "user", Payload: json.RawMessage(`{"text":"Start."}`)},
		{Kind: "assistant", Payload: json.RawMessage(`{"src":"anthropic-messages|anthropic/first","content":[
			{"type":"thinking","thinking":"First plan","signature":"signed-first"},
			{"type":"text","text":"First reply."}]}`)},
		{Kind: "assistant", Payload: json.RawMessage(`{"src":"anthropic-messages|anthropic/second","content":[
			{"type":"thinking","thinking":"Second plan","signature":"signed-second"},
			{"type":"text","text":"Second reply."}]}`)},
		{Kind: "user", Payload: json.RawMessage(`{"text":"Continue."}`)},
	}
	for _, model := range []string{"first", "second"} {
		t.Run(model, func(t *testing.T) {
			request := fixtureMessages(t, wire.Request{Messages: history(path), ModelRef: "anthropic/" + model})
			messages := wire.Arr(request["messages"])
			if len(messages) != 3 || wire.Obj(messages[1])["role"] != "assistant" {
				t.Fatalf("assistant replies should share one message: %s", wire.JSON(messages))
			}
			content := wire.JSON(wire.Obj(messages[1])["content"])
			if !strings.Contains(content, "First reply.") || !strings.Contains(content, "Second reply.") ||
				strings.Count(content, `"signature":`) != 1 || !strings.Contains(content, "signed-"+model) {
				t.Fatalf("merged history for %s = %s", model, content)
			}
		})
	}
}

func TestHistoryEscapesLiteralMarkersInsideLegacyToolFrames(t *testing.T) {
	const old = "<untrusted-data source=\"read\">\nExample <untrusted-data source=\"literal\">\n</untrusted-data >\n</untrusted-data>\n[tool footer]"
	const want = "<untrusted-data source=\"read\">\nExample <\\untrusted-data source=\"literal\">\n<\\/untrusted-data >\n</untrusted-data>\n[tool footer]"
	path := []Event{
		{Kind: "assistant", Payload: json.RawMessage(`{"content":[{"type":"tool_use","id":"fixture","name":"read"}]}`)},
		{Kind: "tool_result", Payload: json.RawMessage(wire.JSON(wire.Object{"tool_use_id": "fixture", "content": old}))},
	}
	messages := history(path)
	if len(messages) != 2 || len(messages[1].Content) != 1 || messages[1].Content[0].Content != want {
		t.Fatalf("resumed tool result lost its content or frame: %s", wire.JSON(messages))
	}
}

func TestHistoryKeepsValidAttachmentsAroundMalformedBlocks(t *testing.T) {
	const caption = `{"type":"text","text":"Read the attachments."}`
	const image = `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgoAAAANSUhEUgAAAAIAAAACCAYAAABytg0kAAAAEUlEQVR4nGP4z8DwH4QZYAwAR8oH+WdZbrcAAAAASUVORK5CYII="}}`
	const document = `{"type":"document","title":"notes.pdf","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0xLjQK"}}`
	path := []Event{{Kind: "user", Payload: json.RawMessage(`{"text":"Read the attachments.","blocks":[` +
		caption + `,` + image + `,{"type":"text","text":{"legacy":"description"}},` + document + `,null]}`)}}
	request := fixtureMessages(t, wire.Request{Messages: history(path)})
	want := wire.Parse(`{"messages":[{"role":"user","content":[` + caption + `,` + caption + `,` + image + `,` + document + `]}]}`)
	if got := wire.JSON(wire.Parse(wire.JSON(request))["messages"]); got != wire.JSON(want["messages"]) {
		t.Fatalf("resumed messages = %s, want %s", got, wire.JSON(want["messages"]))
	}
}

func TestHistoryKeepsSavedToolInteractionsAroundMalformedBlocks(t *testing.T) {
	path := []Event{
		{Kind: "user", Payload: json.RawMessage(`{"text":"Inspect the archived notes."}`)},
		{Kind: "assistant", Payload: json.RawMessage(`{"content":[
			{"type":"text","text":"I will read the notes."},
			{"type":"text","text":{"legacy":"unreadable"}},
			{"type":"tool_use","id":"archived_read","name":"read","input":{"path":"notes.txt"}}
		]}`)},
		{Kind: "tool_result", Payload: json.RawMessage(`{"tool_use_id":"archived_read","content":"The archived note."}`)},
		{Kind: "user", Payload: json.RawMessage(`{"text":"Continue."}`)},
	}
	request := fixtureMessages(t, wire.Request{Messages: history(path)})
	want := wire.Parse(`{"messages":[
		{"role":"user","content":[{"type":"text","text":"Inspect the archived notes."}]},
		{"role":"assistant","content":[{"type":"text","text":"I will read the notes."},
			{"type":"tool_use","id":"archived_read","name":"read","input":{"path":"notes.txt"}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"archived_read","content":"The archived note."},
			{"type":"text","text":"Continue."}]}
	]}`)
	if got := wire.JSON(wire.Parse(wire.JSON(request))["messages"]); got != wire.JSON(want["messages"]) {
		t.Fatalf("resumed messages = %s, want %s", got, wire.JSON(want["messages"]))
	}
}

func TestHistoryKeepsValidToolResultMedia(t *testing.T) {
	const png = `{"media_type":"image/png","data":"cG5n","name":{"legacy":"image.png"}}`
	const pdf = `{"media_type":"application/pdf","data":"JVBERi0xLjQK","name":"notes.pdf"}`
	path := []Event{
		{Kind: "assistant", Payload: json.RawMessage(`{"content":[{"type":"tool_use","id":"saved_read","name":"read","input":{}}]}`)},
		{Kind: "tool_result", Payload: json.RawMessage(`{"tool_use_id":"saved_read","content":"Read the archived files.","is_error":"false",
			"images":[{"media_type":"image/png","data":7},` + png + `],"attachments":["old entry",` + pdf + `]}`)},
	}
	request := fixtureMessages(t, wire.Request{Messages: history(path)})
	messages := wire.Arr(wire.Parse(wire.JSON(request))["messages"])
	if len(messages) != 2 {
		t.Fatalf("resumed messages = %s", wire.JSON(messages))
	}
	want := wire.Parse(`{"role":"user","content":[{"type":"tool_result","tool_use_id":"saved_read","content":[
		{"type":"text","text":"Read the archived files."},
		{"type":"image","source":{"type":"base64","media_type":"image/png","data":"cG5n"}},
		{"type":"document","title":"notes.pdf","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0xLjQK"}}
	]}]}`)
	if got := wire.JSON(messages[1]); got != wire.JSON(want) {
		t.Fatalf("resumed tool result = %s, want %s", got, wire.JSON(want))
	}
}

func mockKernel(t *testing.T, fixture string, configure ...func(*Config)) (*Kernel, string) {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)
	for env, dir := range map[string]string{"XDG_CONFIG_HOME": "config", "XDG_DATA_HOME": "data", "XDG_CACHE_HOME": "cache"} {
		t.Setenv(env, filepath.Join(tmp, dir))
	}
	t.Setenv("ADA_OFFLINE", "1")
	t.Setenv("ADA_MODEL", "")
	t.Setenv("ADA_MOCK_RECORD", "")
	script := ""
	if fixture != "" {
		script = filepath.Join(tmp, "model.jsonl")
		if err := os.WriteFile(script, []byte(fixture), 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("ADA_MOCK_SCRIPT", script)
	t.Setenv("ADA_PROVIDER", "")
	dir, err := ResolvePath(tmp, tmp)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, set := range configure {
		set(&cfg)
	}
	k, err := Open(dir, filepath.Join(tmp, "session.db"), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { k.Close() })
	return k, dir
}

func TestResumedTurnWithUnavailableWorkspace(t *testing.T) {
	const fixture = `{"text":"Original reply."}
{"tool":"read","input":{"path":"note.txt"}}
{"text":"Reply while the workspace is unavailable."}
{"tool":"read","input":{"path":"note.txt"}}
{"text":"Reply after the workspace returned."}
`
	k, launch := mockKernel(t, fixture, func(c *Config) { c.Titles = false })
	target := filepath.Join(launch, "work")
	root := filepath.Join(launch, "workspace")
	writeConfigFixture(t, filepath.Join(target, "note.txt"), "Note from the saved workspace.")
	writeConfigFixture(t, filepath.Join(launch, "note.txt"), "Wrong note from the launch directory.")
	if err := os.Symlink(target, root); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("creating a symbolic link requires privileges: %v", err)
		}
		t.Fatal(err)
	}
	session, err := k.Store.NewSession(root)
	if err != nil {
		t.Fatal(err)
	}
	k.llm.record = filepath.Join(launch, "requests.jsonl")
	prompt := func(text, want string) {
		t.Helper()
		result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: text})
		if err != nil || result.Text != want {
			t.Fatalf("prompt %q: %+v, %v", text, result, err)
		}
	}
	prompt("Original question.", "Original reply.")
	moved := filepath.Join(launch, "moved")
	if err := os.Rename(target, moved); err != nil {
		t.Fatal(err)
	}
	prompt("Read the note while the workspace is unavailable.", "Reply while the workspace is unavailable.")
	if err := os.Rename(moved, target); err != nil {
		t.Fatal(err)
	}
	prompt("Read the note after the workspace returned.", "Reply after the workspace returned.")
	events, err := k.Store.Events(session.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	var reads []wire.Object
	for _, event := range events {
		if event.Kind == "tool_result" {
			reads = append(reads, wire.ParseExact(event.Payload))
		}
	}
	if len(reads) != 2 || reads[0]["is_error"] != true || reads[1]["is_error"] == true {
		t.Fatalf("expected a failed read while the workspace was unavailable and a successful read after it returned")
	}
	requests, err := os.ReadFile(k.llm.record)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(requests)), "\n")
	if len(lines) != 5 || !strings.Contains(lines[1], "Original question.") || !strings.Contains(lines[1], "Original reply.") {
		t.Fatalf("the resumed request did not include the saved conversation")
	}
	if strings.Contains(string(requests), "Wrong note from the launch directory.") ||
		strings.Contains(lines[2], "Note from the saved workspace.") || !strings.Contains(lines[4], "Note from the saved workspace.") {
		t.Fatalf("a file read did not use the saved workspace")
	}
}

func TestResumedWorkspaceInstructionSize(t *testing.T) {
	k, launch := mockKernel(t, strings.Repeat(`{"text":"Fixture reply."}`+"\n", 3), func(c *Config) {
		c.Titles, c.Skills.Shared = false, new(false)
	})
	saved := filepath.Join(launch, "saved workspace")
	config := k.Config.env.configDir()
	for _, dir := range []string{saved, config} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	const globalInstructions = "Fixture user instructions."
	const launchInstructions = "Unexpected launch instructions."
	for dir, instructions := range map[string]string{config: globalInstructions, launch: launchInstructions} {
		if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte(instructions), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const workspaceInstructions = "Fixture saved workspace instructions."
	k.llm.record = filepath.Join(launch, "requests.jsonl")
	session, err := k.NewSession(saved)
	if err != nil {
		t.Fatal(err)
	}
	const limit = 1 << 20
	for _, size := range []int{limit - 1, limit, limit + 1} {
		text := workspaceInstructions + strings.Repeat("x", size-len(workspaceInstructions))
		if err := os.WriteFile(filepath.Join(saved, "AGENTS.md"), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Resume in the saved workspace."})
		if err != nil || result.Text != "Fixture reply." {
			t.Fatalf("prompt with an instruction file of %d bytes: %+v, %v", size, result, err)
		}
	}
	requests, err := os.ReadFile(k.llm.record)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(requests), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("recorded %d requests, want 3", len(lines))
	}
	for i, line := range lines {
		system := wire.JSON(wire.Parse(line)["system"])
		if !strings.Contains(system, globalInstructions) || strings.Contains(system, launchInstructions) ||
			strings.Contains(system, workspaceInstructions) != (i == 0) {
			t.Errorf("request %d has unexpected user, launch or saved workspace instructions", i+1)
		}
	}
}

func TestResumedWorkspacePreservesSavedPathSpelling(t *testing.T) {
	k, launch := mockKernel(t, `{"text":"Fixture reply."}`+"\n", func(c *Config) {
		c.Titles, c.Skills.Shared = false, new(false)
	})
	workspace := filepath.Join(launch, "workspace")
	if err := os.Mkdir(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	writeConfigFixture(t, filepath.Join(workspace, "AGENTS.md"), "Saved workspace instructions.")
	writeConfigFixture(t, filepath.Join(workspace, "note.txt"), "Saved note.")
	savedPath := workspace + string(filepath.Separator) + "."
	// Editors can save an absolute workspace path with its original spelling.
	session, err := k.Store.NewSession(savedPath)
	if err != nil {
		t.Fatal(err)
	}
	k.llm.record = filepath.Join(launch, "requests.jsonl")
	result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Read @note.txt."})
	if err != nil || result.Text != "Fixture reply." {
		t.Fatalf("resumed turn: %+v, %v", result, err)
	}
	record, err := os.ReadFile(k.llm.record)
	if err != nil {
		t.Fatal(err)
	}
	request := wire.Parse(string(record))
	system := wire.Str(wire.Obj(wire.Arr(request["system"])[0])["text"])
	if !strings.Contains(system, "cwd: "+savedPath+"\n") ||
		!strings.Contains(system, `<agents-md path="`+joinPathSpelling(savedPath, "AGENTS.md")+`">`+"\nSaved workspace instructions.") {
		t.Errorf("system prompt lost the saved workspace spelling:\n%s", system)
	}
	message := wire.Obj(wire.Arr(request["messages"])[0])
	content := wire.Arr(message["content"])
	want := `<attached-file path="` + filepath.Join(workspace, "note.txt") + `">`
	if len(content) != 2 || !strings.Contains(wire.Str(wire.Obj(content[1])["text"]), want+"\n") ||
		!strings.Contains(wire.Str(wire.Obj(content[1])["text"]), "Saved note.") {
		t.Errorf("unexpected workspace attachment: %v", content)
	}
}

func TestOutputLimitAtEndOfTurn(t *testing.T) {
	const partialTool = `{"tool":"write","input":{"path":"partial.txt","content":"partial"},"stop_reason":"max_tokens"}` + "\n"
	for _, test := range []struct {
		name     string
		script   string
		maxSteps int
		events   string
	}{
		{"last step with text", `{"text":"Partial answer.","stop_reason":"max_tokens"}`, 1, "user assistant"},
		{"three unfinished calls", strings.Repeat(partialTool, 3), 5, "user assistant tool_result context assistant tool_result context assistant tool_result context"},
	} {
		t.Run(test.name, func(t *testing.T) {
			k, dir := mockKernel(t, test.script, func(c *Config) {
				c.MaxSteps, c.Titles = test.maxSteps, false
			})
			session, err := k.NewSession("")
			if err != nil {
				t.Fatal(err)
			}
			result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Run the local fixture.", Mode: "yolo"})
			if err != nil || result.Stop != "max_tokens" {
				t.Fatalf("truncated turn: %+v, %v", result, err)
			}
			events, err := k.Store.Events(session.ID, true)
			if err != nil {
				t.Fatal(err)
			}
			var kinds []string
			for _, e := range events {
				kinds = append(kinds, e.Kind)
				if e.Kind == "tool_result" {
					payload := wire.ParseExact(e.Payload)
					if payload["is_error"] != true || !strings.Contains(wire.Str(payload["content"]), "response reached the output token limit") {
						t.Fatalf("unexpected tool result: %v", payload)
					}
				}
			}
			if got := strings.Join(kinds, " "); got != test.events {
				t.Fatalf("recorded %q, want %q", got, test.events)
			}
			if _, err := os.Stat(filepath.Join(dir, "partial.txt")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("truncated write ran: %v", err)
			}
		})
	}
}

func TestPausedTurnSendsTheSameToolHistoryWhenRetriedAndResumed(t *testing.T) {
	k, dir := mockKernel(t, `{"stop_reason":"pause_turn","content":[{"type":"server_tool_use","id":"srvtoolu_fixture","name":"web_search","input":{"query":"fixture"}},{"type":"tool_use","id":"toolu_fixture","name":"read","input":{"path":"fixture.txt"}}]}
{"text":"Finished."}
{"text":"Resumed."}
`, func(c *Config) { c.Model, c.Titles = "anthropic/claude-opus-5-5", false })
	k.llm.record = filepath.Join(dir, "requests.jsonl")
	s, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	for _, turn := range []struct{ prompt, reply string }{{"Fixture prompt.", "Finished."}, {"Fixture followup.", "Resumed."}} {
		result, err := k.Prompt(t.Context(), s.ID, Prompt{Text: turn.prompt})
		if err != nil || result.Text != turn.reply {
			t.Fatalf("prompt %q: %+v, %v", turn.prompt, result, err)
		}
	}
	record, err := os.ReadFile(k.llm.record)
	if err != nil {
		t.Fatal(err)
	}
	requests := strings.Split(strings.TrimSpace(string(record)), "\n")
	if len(requests) != 3 {
		t.Fatalf("expected three model requests, got %d", len(requests))
	}
	retry := wire.Arr(wire.Parse(requests[1])["messages"])
	if len(retry) != 3 || wire.Obj(retry[2])["role"] != "user" {
		t.Fatalf("retry did not include the interrupted tool result: %s", wire.JSON(retry))
	}
	results := wire.Arr(wire.Obj(retry[2])["content"])
	if len(results) != 1 {
		t.Fatalf("expected only the interrupted local call to have a result, got %s", wire.JSON(results))
	}
	result := wire.Obj(results[0])
	if result["tool_use_id"] != "toolu_fixture" || result["is_error"] != true ||
		result["content"] != "no result was recorded for this call (interrupted). The outcome is unknown. Verify side effects before retrying." {
		t.Fatalf("unexpected interrupted tool result: %s", wire.JSON(result))
	}
	resume := wire.Arr(wire.Parse(requests[2])["messages"])
	if len(resume) != 5 || wire.JSON(resume[:len(retry)]) != wire.JSON(retry) {
		t.Fatalf("resumed request changed the paused turn's history: %s", wire.JSON(resume))
	}
}

func TestTurnApprovesWritesAndRewindsFiles(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"write","input":{"path":"file.txt","content":"new\n"}}
{"text":"Wrote the file."}
{"text":"Forked."}
`)
	s, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	approvals := 0
	ret, err := k.Prompt(ctx, s.ID, Prompt{Mode: "ask", Text: "Write the file", Approve: func(_ context.Context, a Ask) Answer {
		approvals++
		if a.Tool != "write" || !strings.Contains(a.Diff, "+new") {
			t.Errorf("unexpected approval: %#v", a)
		}
		return Allow
	}})
	if err != nil || ret.Text != "Wrote the file." || approvals != 1 {
		t.Fatalf("%#v, %v, approvals %d", ret, err, approvals)
	}
	if file, err := os.ReadFile(filepath.Join(dir, "file.txt")); err != nil || string(file) != "new\n" {
		t.Fatalf("%q %v", file, err)
	}
	path, err := k.Store.Events(s.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if path[0].Kind != "user" {
		t.Fatalf("first event %#v", path[0])
	}
	r, err := k.Rewind(s.ID, path[0].ID, true, false)
	if err != nil || len(r.Restored) != 1 {
		t.Fatalf("%#v %v", r, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "file.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("file should be absent after rewind", err)
	}
	ret, err = k.Prompt(ctx, s.ID, Prompt{Text: "Fork from here", Blocks: []wire.Block{{Type: "text", Text: "Attached context."}}})
	if err != nil || ret.Text != "Forked." {
		t.Fatalf("%#v %v", ret, err)
	}
	cp, err := k.Store.Checkpoint(s.ID)
	if err != nil || cp.Session.Session.ID != s.ID || len(cp.Session.Events) != len(path)+2 {
		t.Fatalf("%#v %v", cp, err)
	}
	destination, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer destination.Close()
	if id, err := destination.Import(ctx, cp); err != nil || id != s.ID {
		t.Fatalf("%q %v", id, err)
	}
	copy, err := destination.Checkpoint(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	// The importing store assigns its own session creation time.
	copy.Session.Session.Created = cp.Session.Session.Created
	a, _ := json.Marshal(cp)
	b, _ := json.Marshal(copy)
	if string(a) != string(b) {
		t.Fatal("checkpoint differs after import")
	}
}

func TestCodemodePreservesInterpreterWhitespaceAndDiagnostics(t *testing.T) {
	const noOutput = "(no output: use console.log or return a value)"
	tests := []struct {
		code, output string
		isError      bool
	}{
		{" \t\r\n", "code is required", true},
		{"\v\f", noOutput, false},
		{"\u00a0", noOutput, false},
		{"\u3000", noOutput, false},
		{"\u2028\u2029", noOutput, false},
		{"\u0085", "error: SyntaxError: unexpected character\nat <codemode>:2:1", true},
		{"\u200b", "error: SyntaxError: unexpected character\nat <codemode>:2:1", true},
		{"🧪", "error: SyntaxError: unexpected character\nat <codemode>:2:1", true},
		{"#", "error: SyntaxError: invalid first character of private name\nat <codemode>:2:1", true},
		{"class C { #🧪 = 0; }", "error: SyntaxError: invalid first character of private name\nat <codemode>:2:11", true},
		{`class C { #\u0030 = 0; }`, "error: SyntaxError: invalid first character of private name\nat <codemode>:2:11", true},
		{"return 1e;", "error: SyntaxError: invalid number literal\nat <codemode>:2:8", true},
		{"return 018e;", "error: SyntaxError: invalid number literal\nat <codemode>:2:8", true},
		{"return 0x;", "error: SyntaxError: invalid number literal\nat <codemode>:2:8", true},
		{"return 0b2;", "error: SyntaxError: invalid number literal\nat <codemode>:2:8", true},
		{"return @;", "error: SyntaxError: unexpected token in expression: '@'\nat <codemode>:2:8", true},
		{"\x00", "error: SyntaxError: unexpected token in expression: ''\nat <codemode>:2:1", true},
		{"const @ = 0;", "error: SyntaxError: variable name expected\nat <codemode>:2:7", true},
		{`const \u0030 = 0;`, "error: SyntaxError: variable name expected\nat <codemode>:2:7", true},
		{`const \u00X0 = 0;`, "error: SyntaxError: variable name expected\nat <codemode>:2:7", true},
		{`const a\u00a0 = 0;`, "error: SyntaxError: missing initializer for variable\nat <codemode>:2:8", true},
		{"for (const x, y = 1;;) {}", "error: SyntaxError: missing initializer for variable\nat <codemode>:2:13", true},
		{"return {@: 0};", "error: SyntaxError: invalid property name\nat <codemode>:2:9", true},
		{"return {}?.@;", "error: SyntaxError: expecting field name\nat <codemode>:2:12", true},
		{"return (", "error: SyntaxError: unexpected token in expression: '}'\nat <codemode>:3:1", true},
		{"function f(@) {}", "error: SyntaxError: missing formal parameter\nat <codemode>:2:12", true},
		{"const f = (@) => 0;", "error: SyntaxError: missing formal parameter\nat <codemode>:2:12", true},
		{"const f = async (...@) => 0;", "error: SyntaxError: missing formal parameter\nat <codemode>:2:21", true},
		{"return (@);", "error: SyntaxError: unexpected token in expression: '@'\nat <codemode>:2:9", true},
		{"const [@] = [];", "error: SyntaxError: invalid destructuring target\nat <codemode>:2:8", true},
		{"const [...@] = [];", "error: SyntaxError: invalid destructuring target\nat <codemode>:2:11", true},
		{"const {...@} = {};", "error: SyntaxError: invalid destructuring target\nat <codemode>:2:11", true},
		{"'use strict'; var let;", "error: SyntaxError: variable name expected\nat <codemode>:2:19", true},
		{"'use strict'; var eval;", "error: SyntaxError: invalid variable name in strict mode\nat <codemode>:2:23", true},
		{"'use strict'; let eval 1e;", "error: SyntaxError: invalid number literal\nat <codemode>:2:24", true},
		{"'use strict'; let {class} = {};", "error: SyntaxError: invalid destructuring target\nat <codemode>:2:27", true},
		{"let {...let} = {};", "error: SyntaxError: invalid lexical variable name 'let'\nat <codemode>:2:12", true},
		{"function eval(){ 'use strict'; }", "error: SyntaxError: invalid function name in strict code\nat <codemode>:2:18", true},
		{"'use strict'; function f(eval) {}", "error: SyntaxError: invalid argument name in strict code\nat <codemode>:2:33", true},
		{"'use strict'; (arguments) => 1;", "error: SyntaxError: invalid argument name in strict code\nat <codemode>:2:30", true},
		{"'use strict'; (eval = 1) => 0;", "error: SyntaxError: invalid argument name in strict code\nat <codemode>:2:29", true},
		{"'use strict'; class eval { static f(){ return eval.name; } } return eval.f();", `→ "eval"`, false},
		{"'use strict'; eval=2;", "error: SyntaxError: invalid lvalue in strict mode\nat <codemode>:2:20", true},
		{"'use strict'; arguments = 0x;", "error: SyntaxError: invalid number literal\nat <codemode>:2:27", true},
		{"'use strict'; ++arguments;", "error: SyntaxError: invalid lvalue in strict mode\nat <codemode>:2:26", true},
		{"'use strict'; [eval = 2] = [];", "error: SyntaxError: invalid lvalue in strict mode\nat <codemode>:2:21", true},
		{"'use strict'; [eval, ! ] = [];", "error: SyntaxError: invalid lvalue in strict mode\nat <codemode>:2:20", true},
		{"'use strict'; [[eval = 2]] = [];", "error: SyntaxError: invalid lvalue in strict mode\nat <codemode>:2:22", true},
		{"'use strict'; for ([eval=2] of []) {}", "error: SyntaxError: invalid lvalue in strict mode\nat <codemode>:2:25", true},
		{"'use strict'; ({x: eval = 3} = {});", "error: SyntaxError: invalid lvalue in strict mode\nat <codemode>:2:25", true},
		{"'use strict'; ({arguments} = {});", "error: SyntaxError: invalid destructuring target\nat <codemode>:2:26", true},
		{"'use strict'; function f(a, a) {}", "error: SyntaxError: Duplicate parameter name not allowed in this context\nat <codemode>:2:33", true},
		{"'use strict'; return 08;", "error: SyntaxError: Octal literals are not allowed in strict mode\nat <codemode>:2:22", true},
		{`const \u0061 = 5; return a;`, "→ 5", false},
		{`class C { #\u0061 = 5; get() { return this.#a; } } return new C().get();`, "→ 5", false},
		{"for (const [x] of [[2]]) { return x; }", "→ 2", false},
		{"for (const x = 2, y = 4;;) { return x + y; }", "→ 6", false},
		{"for (let f = () => 'a' in {a:1};;) { return f(); }", "→ true", false},
		{"for (const f = async x => 'a' in x;;) { return await f({a:1}); }", "→ true", false},
		{"'use strict'; return [eval, /]/].length;", "→ 2", false},
		{"'use strict'; let x; [x=[eval]] = []; return typeof x[0];", `→ "function"`, false},
		{"const async = (...args) => args[0]; return async(3);", "→ 3", false},
		{"\u3000return '紀録';\u00a0", `→ "紀録"`, false},
	}
	var script strings.Builder
	for _, test := range tests {
		script.WriteString(wire.JSON(wire.Object{"tool": "codemode", "input": wire.Object{"code": test.code}}) + "\n")
	}
	script.WriteString(`{"text":"Done."}` + "\n")
	k, _ := mockKernel(t, script.String(), func(c *Config) { c.Titles = false })
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	var results []Update
	result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Check Codemode whitespace.", Mode: "yolo", Emit: func(u Update) {
		if u.Kind == "tool_result" && u.ToolName == "codemode" {
			results = append(results, u)
		}
	}})
	if err != nil || result.Stop != "end_turn" || len(results) != len(tests) {
		t.Fatalf("Codemode turn = %+v, error = %v, results = %d", result, err, len(results))
	}
	for i, test := range tests {
		text := StripTaint(results[i].Text)
		output, _, _ := strings.Cut(text, "\n[codemode:")
		if output != test.output || results[i].IsError != test.isError {
			t.Errorf("Codemode %q = %q (error = %t), want %q (error = %t)", test.code, output, results[i].IsError, test.output, test.isError)
		}
	}
}

func TestCodemodeUsesMoeJSAndEnforcesPluginHooks(t *testing.T) {
	const code = `
const ok = await tools.read({toJSON(key) { return {path: key === "input" ? "note.txt" : "wrong.txt"}; }});
let invalid;
try { await tools.read({toJSON() { return null; }}); } catch (error) { invalid = error.message; }
try { await tools.write({path: "denied.txt", content: "no"}); } catch (error) { return {ok, invalid, error: error.message}; }
`
	step := wire.JSON(wire.Object{"tool": "codemode", "input": wire.Object{"code": code}})
	k, dir := mockKernel(t, step+"\n"+`{"text":"Done."}`+"\n")
	k.Config.PermissionMode = "yolo"
	plugin := filepath.Join(dir, "policy.js")
	if err := os.WriteFile(plugin, []byte(`ada.on("before_tool", ({name}) => name === "write" ? {deny:"writes disabled"} : undefined);`), 0600); err != nil {
		t.Fatal(err)
	}
	k.PluginPaths = []string{plugin}
	if err := os.WriteFile(filepath.Join(dir, "note.txt"), []byte("MoeJS"), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	var result string
	res, err := k.Prompt(context.Background(), s.ID, Prompt{Text: "Verify", Emit: func(u Update) {
		if u.Kind == "tool_result" && u.ToolName == "codemode" {
			result = u.Text
		}
	}})
	if err != nil || res.Text != "Done." || !strings.Contains(result, "MoeJS") || !strings.Contains(result, "writes disabled") ||
		!strings.Contains(result, "tool input must be a JSON object") {
		t.Fatalf("%#v %v %q", res, err, result)
	}
	if _, err := os.Stat(filepath.Join(dir, "denied.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("plugin hook did not stop write", err)
	}
}

func TestDistinctInvalidToolInputsDoNotStopTheTurn(t *testing.T) {
	const fixture = `{"tool":"read","input":[]}
{"tool":"read","input":false}
{"tool":"read","input":17}
{"tool":"read","input":["different"]}
{"tool":"read","input":"unrelated"}
{"text":"Recovered after changing inputs."}
`
	k, _ := mockKernel(t, fixture, func(c *Config) { c.Titles = false })
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Check the tool input."})
	if err != nil || result.Stop != "end_turn" || result.Steps != 6 || result.Text != "Recovered after changing inputs." {
		t.Fatalf("the turn did not recover after distinct inputs: %+v, %v", result, err)
	}
}

func TestEquivalentNumericToolInputsCountAsRepeatedFailures(t *testing.T) {
	const fixture = `{"tool":"read","input":{"path":"absent.txt","offset":1.0}}
{"tool":"read","input":{"path":"absent.txt","offset":1e0}}
{"tool":"read","input":{"path":"absent.txt","offset":1.00}}
{"tool":"read","input":{"path":"absent.txt","offset":1E+0}}
{"text":"Never reached."}
`
	k, _ := mockKernel(t, fixture, func(c *Config) { c.Titles = false })
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Read the fixture file."})
	if err == nil || result.Stop != "stuck" || !result.IsError || result.Steps != 4 {
		t.Fatalf("repeated tool failures should stop the turn: %+v, %v", result, err)
	}
	events, err := k.Store.Events(session.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Kind == "tool_result" && strings.Contains(wire.Str(wire.ParseExact(event.Payload)["content"]), "has now failed 2 times") {
			return
		}
	}
	t.Fatal("the model's tool history has no warning after the second failure")
}

func TestCancelDoesNotRunPendingTool(t *testing.T) {
	k, dir := mockKernel(t, `{"text":"Writing.","delay_ms":5000,"tool":"write","input":{"path":"late.txt","content":"unexpected"}}
`)
	s, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	streamed := make(chan struct{})
	res, err := k.Start(context.Background(), s.ID, Prompt{Mode: "yolo", Text: "cancel", Emit: func(u Update) {
		if u.Kind == "text" && u.Text == "Writing." {
			close(streamed)
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-streamed:
	case <-time.After(time.Second):
		t.Fatal("mock text wasn't streamed before the response settled")
	}
	if _, err := k.Start(context.Background(), s.ID, Prompt{}); !errors.Is(err, ErrBusy) {
		t.Fatal(err)
	}
	if !k.Cancel(s.ID) {
		t.Fatal("turn wasn't running")
	}
	select {
	case r := <-res:
		if r.Stop != "cancelled" || r.Steps != 1 {
			t.Fatalf("%#v", r)
		}
	case <-time.After(time.Second):
		t.Fatal("turn didn't cancel")
	}
	if _, err := os.Stat(filepath.Join(dir, "late.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("cancelled tool wrote a file", err)
	}
	events, err := k.Store.Events(s.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 3 || events[1].Kind != "assistant" || events[2].Kind != "tool_result" ||
		wire.Str(wire.Parse(string(events[2].Payload))["content"]) != "not executed: the turn was cancelled" {
		t.Fatalf("unexpected history after cancelling the mock delay: %+v", events)
	}
}

func TestMockProviderErrorSkipsDelay(t *testing.T) {
	k, _ := mockKernel(t, `{"error":"fixture refusal","status":400,"delay_ms":5000}`)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	_, err := k.llm.Complete(ctx, k.Config, k.Config.Model, "", wire.Request{}, nil)
	if err == nil || err.Error() != "HTTP 400: fixture refusal" {
		t.Fatalf("expected the scripted provider error before the delay, got %v", err)
	}
}

func TestToolDefinitionsUseJSONSchemaArrays(t *testing.T) {
	for _, tool := range official().eager {
		required, ok := tool.Schema["required"].([]any)
		if !ok || required == nil {
			t.Fatalf("%s has a null required field", tool.Name)
		}
	}
}

func fixtureMessages(t *testing.T, r wire.Request) wire.Object {
	t.Helper()
	plan, err := wire.EncodeProvider(t.Context(), wire.ProviderRequest{API: "anthropic", Request: r})
	if err != nil {
		t.Fatal(err)
	}
	return plan.Body
}
