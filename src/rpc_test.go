package ada

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

func TestInputStateUsesLastMatchingEvent(t *testing.T) {
	events := []Event{
		{Kind: "steer_queued", Payload: []byte(`{"message_id":"a"}`)},
		{Kind: "steer_queued", Payload: []byte(`{"message_id":"b"}`)},
		{Kind: "steer_withdrawn", Payload: []byte(`{"message_id":"a"}`)},
		{Kind: "steer", Payload: []byte(`{"message_id":"a"} broken`)},
		{Kind: "user", Payload: []byte(`{"message_id":"a"}`)},
		{Kind: "steer", Payload: []byte(`{"message_id":"c"}`)},
		{Kind: "steer_undelivered", Payload: []byte(`{"message_id":"d"}`)},
	}
	for key, want := range map[string]string{"a": "withdrawn", "b": "accepted", "c": "applied", "d": "undelivered", "": "unknown"} {
		if got := inputState(events, key); got != want {
			t.Errorf("input %q = %q, want %q", key, got, want)
		}
	}
}

func TestRPCListsRecentSessionsWithinWorkspace(t *testing.T) {
	k, dir := mockKernel(t, "")
	wanted, err := k.Store.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	for range 200 {
		if _, err := k.Store.NewSession(filepath.Join(dir, "other")); err != nil {
			t.Fatal(err)
		}
	}
	var output bytes.Buffer
	r := rpc{k: k, protocol: 2, out: json.NewEncoder(&output)}
	r.call(t.Context(), 1, "session/list", json.RawMessage(wire.JSON(wire.Object{"cwd": dir})))
	result := wire.Obj(wire.Parse(output.String())["result"])
	rows := wire.Arr(result["sessions"])
	if len(rows) != 1 || wire.Obj(rows[0])["sessionId"] != wanted.ID {
		t.Fatalf("workspace sessions = %v, want only %s", rows, wanted.ID)
	}
}

func TestRPCSessionTreeAndCheckpointResults(t *testing.T) {
	k, dir := mockKernel(t, "")
	session, err := k.Store.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	event, err := k.Store.Append(t.Context(), session.ID, "user", wire.Object{"text": "Inspect the saved session."}, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.Store.db.Exec(`CREATE TRIGGER reject_session BEFORE INSERT ON sessions
		BEGIN SELECT RAISE(ABORT, 'fixture storage failure'); END`); err != nil {
		t.Fatal(err)
	}

	for _, protocol := range []int{1, 2} {
		requests := []struct {
			method string
			params wire.Object
		}{
			{"initialize", wire.Object{"protocolVersion": protocol}},
			{"_ada/tree", wire.Object{"sessionId": session.ID[:len(session.ID)-1]}},
			{"_ada/tree", wire.Object{"sessionId": "s_missing"}},
			{"_ada/checkpoint/export", wire.Object{"sessionId": "s_missing"}},
			{"session/resume", wire.Object{"sessionId": "s_missing"}},
			{"session/new", wire.Object{"cwd": ""}},
			{"session/new", wire.Object{"cwd": dir}},
		}
		var input, output bytes.Buffer
		encoder := json.NewEncoder(&input)
		for i, request := range requests {
			if err := encoder.Encode(wire.Object{"jsonrpc": "2.0", "id": i + 1, "method": request.method, "params": request.params}); err != nil {
				t.Fatal(err)
			}
		}
		if err := k.RPC(t.Context(), &input, &output); err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSuffix(output.String(), "\n"), "\n")
		if len(lines) != len(requests) {
			t.Fatalf("ACP v%d sent %d replies, want %d", protocol, len(lines), len(requests))
		}
		tree := wire.Obj(wire.Parse(lines[1])["result"])
		if len(tree) != 1 || !strings.Contains(wire.Str(tree["tree"]), "◉ "+ShortID(event.ID)) {
			t.Fatalf("ACP v%d tree result = %v", protocol, tree)
		}
		for i, want := range []struct {
			code    int
			message string
		}{
			{-32602, "no such session"},
			{-32602, "no such session"},
			{-32002, "unknown or inactive session"},
			{-32602, "cwd must be an absolute path"},
			{-32603, "fixture storage failure"},
		} {
			reply := wire.Obj(wire.Parse(lines[i+2])["error"])
			if wire.Int(reply["code"]) != want.code || wire.Str(reply["message"]) != want.message {
				t.Fatalf("ACP v%d %s error = %v, want %d %q", protocol, requests[i+2].method, reply, want.code, want.message)
			}
		}
	}
}

func TestRPCMCPRegistrationUsesTransportFieldsAndAdaNames(t *testing.T) {
	k, dir := mockKernel(t, "")
	command := filepath.Join(dir, "fixture")
	stdio := wire.Object{"name": "天气", "command": command, "headers": wire.Object{}}
	http := wire.Object{"name": "remote", "type": "http", "url": "http://127.0.0.1:9/mcp", "env": wire.Object{}}
	servers, err := k.rpcServers(dir, 1, []any{stdio, http})
	if err != nil || len(servers) != 2 {
		t.Fatalf("could not register ACP servers: %v, %v", servers, err)
	}
	if s := servers["------"]; s.Config.Command != command || s.CWD != dir {
		t.Fatalf("stdio registration has unexpected name or config: %v", servers)
	}
	if s := servers["remote"]; s.Config.URL != http["url"] || s.CWD != "" {
		t.Fatalf("HTTP registration has unexpected config: %v", s)
	}
	stdio["type"] = ""
	_, err = k.rpcServers(dir, 1, []any{stdio})
	if want := "MCP server 天气: type is required (stdio or http)"; err == nil || err.Error() != want {
		t.Errorf("error for an explicit empty type = %v, want %q", err, want)
	}
	http["headers"] = wire.Object{}
	_, err = k.rpcServers(dir, 2, []any{http})
	if want := `MCP server remote: headers must be an array of {"name", "value"}`; err == nil || err.Error() != want {
		t.Errorf("error for invalid headers = %v, want %q", err, want)
	}
}

func TestRPCCheckpointRoundTripKeepsProviderAnnotations(t *testing.T) {
	k, dir := mockKernel(t, "")
	content := []wire.Object{
		{"type": "text", "text": "Saved answer."},
		{
			"type": "provider_annotation", "opaque": "fixture annotation",
			"details": wire.Object{"offset": json.Number("9007199254740993")},
		},
		{
			"type": "provider_annotation", "opaque": wire.Object{"type": "range", "start": 8},
			"details": wire.Object{"label": "review"},
		},
	}
	checkpoint := wire.Object{
		"format": "ada-checkpoint", "version": 2,
		"session": wire.Object{"id": "s_fixture", "cwd": dir, "head": "e_reply"},
		"events": []wire.Object{{
			"id": "e_reply", "kind": "assistant", "payload": wire.Object{"content": content},
		}},
	}
	var input, output bytes.Buffer
	encoder := json.NewEncoder(&input)
	for _, request := range []wire.Object{
		{"id": 1, "method": "initialize", "params": wire.Object{"protocolVersion": 2}},
		{"id": 2, "method": "_ada/checkpoint/import", "params": checkpoint},
		{"id": 3, "method": "_ada/checkpoint/import", "params": wire.Object{"checkpoint": nil, "format": checkpoint["format"], "session": checkpoint["session"]}},
		{"id": 4, "method": "_ada/checkpoint/import", "params": wire.Object{"checkpoint": checkpoint}},
		{"id": 5, "method": "_ada/checkpoint/export", "params": wire.Object{"sessionId": "s_fixture"}},
	} {
		request["jsonrpc"] = "2.0"
		if err := encoder.Encode(request); err != nil {
			t.Fatal(err)
		}
	}
	if err := k.RPC(t.Context(), &input, &output); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(output.String(), "\n"), "\n")
	if len(lines) != 5 {
		t.Fatalf("received %d replies, want 5", len(lines))
	}
	for _, line := range lines[1:3] {
		reply := wire.Obj(wire.Parse(line)["error"])
		if wire.Int(reply["code"]) != -32602 || wire.Str(reply["message"]) != ErrInvalidCheckpoint.Error() {
			t.Fatalf("unwrapped checkpoint reply: %s", line)
		}
	}
	if got := wire.Obj(wire.Parse(lines[3])["result"])["sessionId"]; got != "s_fixture" {
		t.Fatalf("import reply: %s", lines[3])
	}
	result := wire.Obj(wire.ParseExact([]byte(lines[4]))["result"])
	events := wire.Arr(result["events"])
	if len(events) != 1 {
		t.Fatalf("export reply: %s", lines[4])
	}
	payload := wire.Obj(wire.Obj(events[0])["payload"])
	if got, want := wire.JSON(payload["content"]), wire.JSON(content); got != want {
		t.Fatalf("exported content = %s, want %s", got, want)
	}
}

func TestRPCReplaysArchivedMessageIDsAndToolResults(t *testing.T) {
	k, dir := mockKernel(t, "")
	session, err := k.Store.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	save := func(kind string, payload wire.Object) Event {
		t.Helper()
		event, err := k.Store.Append(t.Context(), session.ID, kind, payload, 0, 0, false)
		if err != nil {
			t.Fatal(err)
		}
		return event
	}
	save("assistant", wire.Object{"message_id": "", "content": []wire.Object{
		{"type": "text", "text": "Archived reply."},
		{"type": "tool_use", "name": "read", "input": wire.Object{"path": "fixture.txt"}},
		{"type": "tool_use", "name": "agent", "id": "known"},
	}})
	save("tool_result", wire.Object{"name": "read", "content": "Stored failure.", "is_error": true})
	save("tool_result", wire.Object{"tool_use_id": "known", "content": "Stored report.", "child": "s_child"})
	save("tool_result", wire.Object{"tool_use_id": "nested", "content": "Archived tool result.", "nested": true})
	save("inner_tool_call", wire.Object{"tool_use_id": "inner", "content": "Internal result."})
	recent := save("assistant", wire.Object{"content": []wire.Object{{"type": "text", "text": "Recent reply."}}})
	save("compaction", wire.Object{"summary": "Summary for the model.", "keep_from": recent.ID})

	for _, version := range []struct {
		number int
		method string
	}{{1, "session/load"}, {2, "session/resume"}} {
		initialize := wire.JSON(wire.Object{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": wire.Object{"protocolVersion": version.number}})
		load := wire.JSON(wire.Object{"jsonrpc": "2.0", "id": 2, "method": version.method, "params": wire.Object{
			"sessionId": session.ID, "cwd": dir, "replayFrom": wire.Object{"type": "start"},
		}})
		var output bytes.Buffer
		if err := k.RPC(t.Context(), strings.NewReader(initialize+"\n"+load+"\n"), &output); err != nil {
			t.Fatal(err)
		}
		var statuses []string
		var messages []any
		rec := json.NewDecoder(&output)
		for rec.More() {
			var frame wire.Object
			if err := rec.Decode(&frame); err != nil {
				t.Fatal(err)
			}
			update := wire.Obj(wire.Obj(frame["params"])["update"])
			switch update["sessionUpdate"] {
			case "agent_message", "agent_message_chunk":
				messages = append(messages, update["messageId"])
			}
			if status := wire.Str(update["status"]); status != "" {
				statuses = append(statuses, status+" "+wire.Str(update["toolCallId"]))
			}
			if update["status"] == "failed" && update["toolCallId"] == "" &&
				wire.JSON(update["content"]) != `[{"content":{"text":"Stored failure.","type":"text"},"type":"content"}]` {
				t.Fatalf("ACP v%d lost the result content: %v", version.number, update)
			}
			if update["toolCallId"] == "nested" &&
				wire.JSON(update["content"]) != `[{"content":{"text":"Archived tool result.","type":"text"},"type":"content"}]` {
				t.Fatalf("ACP v%d lost the archived tool result: %v", version.number, update)
			}
		}
		if want := []string{"pending ", "pending known", "failed ", "completed known", "completed nested"}; !slices.Equal(statuses, want) {
			t.Errorf("ACP v%d replay statuses = %q, want %q", version.number, statuses, want)
		}
		if want := []any{"", recent.ID}; !slices.Equal(messages, want) {
			t.Errorf("ACP v%d replay message IDs = %v, want %v", version.number, messages, want)
		}
	}
}

func TestRPCOpensSessionsWithUnavailableWorkspace(t *testing.T) {
	for _, problem := range []string{"dangling link", "symlink loop", "non-directory parent"} {
		t.Run(problem, func(t *testing.T) {
			checkRPCUnavailableWorkspace(t, problem)
		})
	}
}

func checkRPCUnavailableWorkspace(t *testing.T, problem string) {
	t.Helper()
	k, dir := mockKernel(t, strings.Repeat(`{"tool":"read","input":{"path":"note.txt"}}
{"text":"I checked the note."}
`, 2), func(c *Config) { c.Titles = false })
	blocker := filepath.Join(dir, "workspace")
	workspace, readFailure := blocker, "FileNotFound"
	if problem == "non-directory parent" {
		writeConfigFixture(t, blocker, "regular file")
		workspace = filepath.Join(blocker, "checkout")
		if runtime.GOOS != "windows" {
			readFailure = "NotDir"
		}
	} else {
		target := filepath.Join(dir, "unavailable")
		if problem == "symlink loop" {
			target, readFailure = blocker, "SymLinkLoop"
		}
		if err := os.Symlink(target, blocker); err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("creating a symbolic link requires privileges: %v", err)
			}
			t.Fatal(err)
		}
	}
	session, err := k.Store.NewSession(workspace)
	if err != nil {
		t.Fatal(err)
	}
	const model = "openai/gpt-6.2-sol"
	const question, answer = "Saved question.", "Saved answer."
	if _, err := k.Store.Append(t.Context(), session.ID, "user", wire.Object{"text": question}, 0, 0, false); err != nil {
		t.Fatal(err)
	}
	if _, err := k.Store.Append(t.Context(), session.ID, "assistant", wire.Object{
		"src":     "openai-responses|" + model,
		"content": []wire.Object{{"type": "text", "text": answer}},
	}, 0, 0, false); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		version int
		method  string
	}{{1, "session/load"}, {2, "session/resume"}} {
		init := wire.JSON(wire.Object{"jsonrpc": "2.0", "id": 1, "method": "initialize",
			"params": wire.Object{"protocolVersion": tc.version}})
		mcpServers := []wire.Object{{"type": "http", "name": "fixture", "url": "http://127.0.0.1:9/mcp"}}
		resume := wire.JSON(wire.Object{"jsonrpc": "2.0", "id": 2, "method": tc.method,
			"params": wire.Object{"sessionId": session.ID, "mcpServers": mcpServers, "replayFrom": wire.Object{"type": "start"}}})
		create := wire.JSON(wire.Object{"jsonrpc": "2.0", "id": 3, "method": "session/new",
			"params": wire.Object{"cwd": workspace, "mcpServers": mcpServers}})
		var output bytes.Buffer
		if err := k.RPC(t.Context(), strings.NewReader(init+"\n"+resume+"\n"+create+"\n"), &output); err != nil {
			t.Fatal(err)
		}
		var recoveredModel string
		var newSession string
		for _, line := range strings.Split(output.String(), "\n") {
			frame := wire.Parse(line)
			id := wire.Int(frame["id"])
			if id != 2 && id != 3 {
				continue
			}
			if frame["error"] != nil {
				t.Fatalf("ACP v%d could not open the session: %s", tc.version, line)
			}
			result := wire.Obj(frame["result"])
			if id == 3 {
				newSession = wire.Str(result["sessionId"])
				continue
			}
			for _, entry := range wire.Arr(result["configOptions"]) {
				option := wire.Obj(entry)
				if option["id"] == "model" || option["configId"] == "model" {
					recoveredModel = wire.Str(option["currentValue"])
				}
			}
		}
		if recoveredModel != model || !strings.Contains(output.String(), question) || !strings.Contains(output.String(), answer) {
			t.Errorf("ACP v%d did not recover the saved conversation and model", tc.version)
		}
		if saved, err := k.Store.Session(newSession); newSession == "" || err != nil || saved.CWD != workspace {
			t.Errorf("ACP v%d did not create a session with the requested workspace: %v", tc.version, err)
		}
	}
	prompt := func(failed bool, resultText string) {
		t.Helper()
		result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Read note.txt"})
		if err != nil || result.Stop != "end_turn" || result.Text != "I checked the note." {
			t.Fatalf("prompt in the original session: %+v, %v", result, err)
		}
		path, err := k.Store.Events(session.ID, true)
		if err != nil {
			t.Fatal(err)
		}
		for _, event := range slices.Backward(path) {
			if event.Kind == "tool_result" {
				payload := wire.ParseExact(event.Payload)
				if (payload["is_error"] == true) != failed || !strings.Contains(wire.Str(payload["content"]), resultText) {
					t.Fatalf("relative read result: %s", event.Payload)
				}
				return
			}
		}
		t.Fatal("missing read result")
	}
	prompt(true, "cannot read note.txt: "+readFailure)
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	writeConfigFixture(t, filepath.Join(workspace, "note.txt"), "Recovered workspace")
	prompt(false, "Recovered workspace")
}

func TestRPCReplaysUserTextWithSavedAttachments(t *testing.T) {
	k, dir := mockKernel(t, "")
	session, err := k.Store.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	const png = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAACklEQVR4nGNgAAAAAgABSK+kcQAAAABJRU5ErkJggg=="
	const wav = "UklGRiYAAABXQVZFZm10IBAAAAABAAEARKwAAIhYAQACABAAZGF0YQIAAAAAAA=="
	const pdf = "JVBERi0xLjQKJSVFT0YK"
	attachment := func(kind, mime, data string) wire.Block {
		return wire.Block{Type: kind, Source: wire.Object{"type": "base64", "media_type": mime, "data": data}}
	}
	blocks := []wire.Block{attachment("image", "image/png", png),
		attachment("audio", "audio/wav", wav), attachment("document", "application/pdf", pdf),
		binaryAttachment(filepath.Join(dir, "fixture.bin"), "application/octet-stream", 3)}
	userText := []string{"Review these attachments.\n\n(see mem://fixture/manual)", ""}
	var messageIDs []string
	for _, text := range userText {
		event, err := k.Store.Append(t.Context(), session.ID, "user", wire.Object{"text": text, "blocks": blocks}, 0, 0, false)
		if err != nil {
			t.Fatal(err)
		}
		messageIDs = append(messageIDs, event.ID)
	}
	for _, source := range []string{"user", "parent", ""} {
		e, err := k.Store.Append(t.Context(), session.ID, "steer", wire.Object{"from": source, "text": "follow-up"}, 0, 0, false)
		if err != nil {
			t.Fatal(err)
		}
		if source == "user" {
			messageIDs = append(messageIDs, e.ID)
			userText = append(userText, "follow-up")
		}
	}
	for _, tc := range []struct {
		version int
		method  string
		kind    string
	}{{1, "session/load", "user_message_chunk"}, {2, "session/resume", "user_message"}} {
		init := wire.JSON(wire.Object{"jsonrpc": "2.0", "id": 1, "method": "initialize",
			"params": wire.Object{"protocolVersion": tc.version}})
		resume := wire.JSON(wire.Object{"jsonrpc": "2.0", "id": 2, "method": tc.method,
			"params": wire.Object{"sessionId": session.ID, "replayFrom": wire.Object{"type": "start"}}})
		var output bytes.Buffer
		if err := k.RPC(t.Context(), strings.NewReader(init+"\n"+resume+"\n"), &output); err != nil {
			t.Fatal(err)
		}
		var want []wire.Object
		for i, id := range messageIDs {
			block := wire.Object{"type": "text", "text": userText[i]}
			var content any = block
			if tc.version == 2 {
				content = []wire.Object{block}
			}
			want = append(want, wire.Object{"sessionUpdate": tc.kind, "messageId": id, "content": content})
		}
		var got []wire.Object
		for _, line := range strings.Split(output.String(), "\n") {
			update := wire.Obj(wire.Obj(wire.Parse(line)["params"])["update"])
			if update["sessionUpdate"] == tc.kind {
				got = append(got, update)
			}
		}
		if wire.JSON(got) != wire.JSON(want) {
			t.Errorf("ACP v%d replayed messages = %v, want %v", tc.version, got, want)
		}
	}
}

func TestRPCReplaysAndRetriesReadablePromptsInDamagedHistory(t *testing.T) {
	k, dir := mockKernel(t, "")
	session, err := k.Store.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	older, err := k.Store.Append(t.Context(), session.ID, "user", wire.Object{"text": "Older prompt."}, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	const key = "saved-request"
	digest := sha256.Sum256([]byte(session.ID + "\x00" + key))
	saved, err := k.Store.Append(t.Context(), session.ID, "user", wire.Object{
		"text": "Saved prompt.", "key": hex.EncodeToString(digest[:16]),
	}, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.Store.db.Exec(`UPDATE events SET payload=? WHERE id=?`, []byte(`{"text":`), older.ID); err != nil {
		t.Fatal(err)
	}

	var input, output bytes.Buffer
	encoder := json.NewEncoder(&input)
	request := func(id int, method string, params wire.Object) {
		t.Helper()
		if err := encoder.Encode(wire.Object{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
			t.Fatal(err)
		}
	}
	request(1, "initialize", wire.Object{"protocolVersion": 2})
	request(2, "session/resume", wire.Object{"sessionId": session.ID, "replayFrom": wire.Object{"type": "start"}})
	request(3, "session/prompt", wire.Object{"sessionId": session.ID, "idempotencyKey": key,
		"prompt": []wire.Object{{"type": "text", "text": "Saved prompt."}},
	})
	if err := k.RPC(t.Context(), &input, &output); err != nil {
		t.Fatal(err)
	}
	var replayed []string
	var retry wire.Object
	for line := range strings.SplitSeq(output.String(), "\n") {
		frame := wire.Parse(line)
		if wire.Int(frame["id"]) == 3 {
			retry = frame
		}
		u := wire.Obj(wire.Obj(frame["params"])["update"])
		if u["sessionUpdate"] == "user_message" {
			replayed = append(replayed, wire.Str(u["messageId"]))
		}
	}
	if !slices.Equal(replayed, []string{saved.ID}) {
		t.Errorf("replayed prompts = %q, want only %s", replayed, saved.ID)
	}
	if wire.Obj(retry["result"])["messageId"] != saved.ID {
		t.Errorf("retry did not return the original message ID %s: %v", saved.ID, retry)
	}
}

func TestRPCEndsAcceptedPromptsWhenInputCloses(t *testing.T) {
	for _, version := range []struct {
		name   string
		number int
	}{{"v1", 1}, {"v2", 2}} {
		t.Run(version.name, func(t *testing.T) {
			k, dir := mockKernel(t, `{"text":"Reply", "delay_ms":30000}`+"\n")
			session, err := k.Store.NewSession(dir)
			if err != nil {
				t.Fatal(err)
			}
			var input, output bytes.Buffer
			encoder := json.NewEncoder(&input)
			appendRequest := func(id int, method string, params wire.Object) {
				t.Helper()
				if err := encoder.Encode(wire.Object{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
					t.Fatal(err)
				}
			}
			appendRequest(1, "initialize", wire.Object{"protocolVersion": version.number})
			appendRequest(2, "session/resume", wire.Object{"sessionId": session.ID})
			for i, text := range []string{"First question", "Queued question"} {
				appendRequest(3+i, "session/prompt", wire.Object{"sessionId": session.ID,
					"prompt": []wire.Object{{"type": "text", "text": text}}})
			}
			if err := k.RPC(t.Context(), &input, &output); err != nil {
				t.Fatal(err)
			}
			events, err := k.Store.Events(session.ID, true)
			if err != nil {
				t.Fatal(err)
			}
			var saved []string
			for _, event := range events {
				if event.Kind == "user" {
					saved = append(saved, event.ID)
				}
			}
			if len(saved) != 2 {
				t.Fatalf("stored %d user messages, want 2", len(saved))
			}
			replies := map[int]any{}
			var stops []string
			decoder := json.NewDecoder(&output)
			for decoder.More() {
				var frame wire.Object
				if err := decoder.Decode(&frame); err != nil {
					t.Fatal(err)
				}
				if id := wire.Int(frame["id"]); id == 3 || id == 4 {
					replies[id] = frame["result"]
				}
				update := wire.Obj(wire.Obj(frame["params"])["update"])
				if stop := wire.Str(update["stopReason"]); stop != "" {
					stops = append(stops, stop)
				}
			}
			for i, id := range saved {
				want := wire.Object{"stopReason": "cancelled"}
				if version.number == 2 {
					want = wire.Object{"messageId": id}
				}
				if got := replies[3+i]; wire.JSON(got) != wire.JSON(want) {
					t.Errorf("request %d reply = %v, want %v", 3+i, got, want)
				}
			}
			if version.number == 2 && !slices.Equal(stops, []string{"cancelled", "cancelled"}) {
				t.Errorf("v2 stop reasons = %v, want two cancellations", stops)
			}
		})
	}
}

func TestRPCCancelsQueuedPromptWhileTheWriterIsBusy(t *testing.T) {
	k, dir := mockKernel(t, `{"text":"Reply","delay_ms":1000}`+"\n", func(cfg *Config) {
		cfg.Titles = false
	})
	session, err := k.Store.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()
	if err := client.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- k.RPC(t.Context(), server, server) }()
	in, out := json.NewEncoder(client), json.NewDecoder(client)
	send := func(id any, method string, params wire.Object) {
		t.Helper()
		message := wire.Object{"jsonrpc": "2.0", "method": method, "params": params}
		if id != nil {
			message["id"] = id
		}
		if err := in.Encode(message); err != nil {
			t.Fatalf("send %s: %v", method, err)
		}
	}
	reply := func(id int) wire.Object {
		t.Helper()
		for {
			var message wire.Object
			if err := out.Decode(&message); err != nil {
				t.Fatalf("read reply %d: %v", id, err)
			}
			if wire.Int(message["id"]) == id {
				return message
			}
		}
	}

	params := wire.Object{"sessionId": session.ID}
	send(1, "initialize", wire.Object{"protocolVersion": 2})
	if message := reply(1); message["result"] == nil {
		t.Fatal(message)
	}
	send(2, "session/resume", params)
	if message := reply(2); message["result"] == nil {
		t.Fatal(message)
	}

	// Borrow the only writer connection so prompt admission cannot save its event yet.
	writer, err := k.Store.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	prompt := func(key, text string) wire.Object {
		return wire.Object{"sessionId": session.ID, "idempotencyKey": key,
			"prompt": []wire.Object{{"type": "text", "text": text}}}
	}
	first := prompt("first", "Save this prompt.")
	send(3, "session/prompt", first)
	send(4, "session/prompt", prompt("queued", "Drop this prompt."))
	send(json.Number("7.000"), "session/prompt", prompt("decimal", "Drop this request by ID."))
	send(nil, "$/cancel_request", wire.Object{"requestId": json.Number("7e0")})
	if message := reply(7); wire.Int(wire.Obj(message["error"])["code"]) != -32800 {
		t.Fatalf("queued prompt with a decimal ID was not cancelled: %v", message)
	}
	send(nil, "session/cancel", params)
	if message := reply(4); wire.Int(wire.Obj(message["error"])["code"]) != -32800 {
		t.Fatalf("queued prompt was not cancelled: %v", message)
	}
	send(5, "session/list", wire.Object{})
	if message := reply(5); len(wire.Arr(wire.Obj(message["result"])["sessions"])) != 1 {
		t.Fatalf("session listing failed while the writer was busy: %v", message)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	saved := reply(3)
	id := wire.Str(wire.Obj(saved["result"])["messageId"])
	if id == "" {
		t.Fatalf("admitted prompt lost its acknowledgement: %v", saved)
	}
	send(6, "session/prompt", first)
	if message := reply(6); wire.Obj(message["result"])["messageId"] != id {
		t.Fatalf("retry did not return saved message %s: %v", id, message)
	}
	client.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	events, err := k.Store.Events(session.ID, true)
	if err != nil || len(events) != 1 || events[0].Kind != "user" || events[0].ID != id {
		t.Fatalf("saved events = %+v, error = %v", events, err)
	}
}

func TestRPCResumedSessionReceivesPendingTurnEnd(t *testing.T) {
	k, dir := mockKernel(t, "")
	session, err := k.Store.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	unsubscribe := k.Subscribe(func(u Update) {
		if u.SessionID == session.ID && u.Kind == "turn_start" {
			<-release
		}
	})
	defer unsubscribe()
	defer unblock()

	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()
	if err := client.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- k.RPC(t.Context(), server, server) }()
	in, out := json.NewEncoder(client), json.NewDecoder(client)
	send := func(id int, method string, params wire.Object) {
		t.Helper()
		if err := in.Encode(wire.Object{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
			t.Fatal(err)
		}
	}
	read := func() wire.Object {
		t.Helper()
		var message wire.Object
		if err := out.Decode(&message); err != nil {
			t.Fatal(err)
		}
		return message
	}
	reply := func(id int) []wire.Object {
		t.Helper()
		var updates []wire.Object
		for {
			message := read()
			if wire.Int(message["id"]) == id {
				if message["result"] == nil {
					t.Fatalf("request %d failed: %v", id, message)
				}
				return updates
			}
			updates = append(updates, wire.Obj(wire.Obj(message["params"])["update"]))
		}
	}

	params := wire.Object{"sessionId": session.ID}
	send(1, "initialize", wire.Object{"protocolVersion": 2})
	reply(1)
	send(2, "session/resume", params)
	reply(2)
	send(3, "session/prompt", wire.Object{"sessionId": session.ID,
		"prompt": []wire.Object{{"type": "text", "text": "Pause at the start of this turn."}}})
	reply(3)
	send(4, "session/close", params)
	reply(4)
	send(5, "session/resume", params)
	updates := reply(5)
	if !slices.ContainsFunc(updates, func(update wire.Object) bool { return update["state"] == "running" }) {
		t.Fatalf("resume did not advertise the in-flight turn: %v", updates)
	}

	unblock()
	sentUsage := false
	for {
		message := read()
		update := wire.Obj(wire.Obj(message["params"])["update"])
		switch update["sessionUpdate"] {
		case "usage_update":
			sentUsage = true
		case "state_update":
			if !sentUsage || update["state"] != "idle" || update["stopReason"] != "cancelled" {
				t.Fatalf("unexpected turn end after resume: %v (usage sent: %v)", update, sentUsage)
			}
			client.Close()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			return
		}
	}
}

func TestRPCSessionCommandsWaitForCompletedReply(t *testing.T) {
	const savedReply = "Saved reply."
	for _, protocol := range []struct {
		version int
		open    string
	}{{1, "session/load"}, {2, "session/resume"}} {
		for _, method := range []string{protocol.open, "_ada/checkpoint/export", "session/close", "session/cancel"} {
			t.Run(protocol.open+"/"+method, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				fixture := `{"text":"Saved reply."}`
				if method == "session/cancel" {
					fixture = `{"text":"Saved reply.","stop_reason":"max_tokens"}
{"text":"Continuation.","delay_ms":5000}`
				}
				k, dir := mockKernel(t, fixture, func(cfg *Config) { cfg.Titles = false })
				session, err := k.NewSession(dir)
				if err != nil {
					t.Fatal(err)
				}
				started, ready := make(chan struct{}), make(chan struct{})
				release := sync.OnceFunc(func() { close(ready) })
				defer release()
				defer k.Subscribe(func(u Update) {
					if u.SessionID == session.ID && u.Kind == "text" && u.Text == savedReply {
						close(started)
						<-ready
					}
				})()
				server, client := net.Pipe()
				defer server.Close()
				defer client.Close()
				if err := client.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				go func() { done <- k.RPC(ctx, server, server) }()
				input := json.NewEncoder(client)
				send := func(id int, method string, params wire.Object) {
					t.Helper()
					if err := input.Encode(wire.Object{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
						t.Fatal(err)
					}
				}
				frames := make(chan wire.Object, 24)
				go func() {
					defer close(frames)
					decoder := json.NewDecoder(client)
					for {
						var frame wire.Object
						if decoder.Decode(&frame) != nil {
							return
						}
						select {
						case frames <- frame:
						case <-ctx.Done():
							return
						}
					}
				}()
				next := func() wire.Object {
					t.Helper()
					select {
					case frame, ok := <-frames:
						if !ok || frame["error"] != nil {
							t.Fatalf("unexpected ACP output: %v", frame)
						}
						return frame
					case <-ctx.Done():
						t.Fatal(ctx.Err())
						return nil
					}
				}
				update := func(frame wire.Object) wire.Object {
					return wire.Obj(wire.Obj(frame["params"])["update"])
				}

				send(1, "initialize", wire.Object{"protocolVersion": protocol.version})
				for wire.Int(next()["id"]) != 1 {
				}
				params := wire.Object{"sessionId": session.ID, "replayFrom": wire.Object{"type": "start"}}
				send(2, "session/resume", wire.Object{"sessionId": session.ID})
				for wire.Int(next()["id"]) != 2 {
				}
				send(3, "session/prompt", wire.Object{"sessionId": session.ID,
					"prompt": []wire.Object{{"type": "text", "text": "Inspect the fixture."}}})
				select {
				case <-started:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				tx, err := k.Store.db.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				waiters := k.Store.db.Stats().WaitCount
				release()
				for wire.Obj(update(next())["content"])["text"] != savedReply {
				}
				// The accepted reply is now trying to acquire the write connection.
				ticker := time.NewTicker(time.Millisecond)
				defer ticker.Stop()
				for k.Store.db.Stats().WaitCount == waiters {
					select {
					case <-ticker.C:
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					}
				}
				if method == "session/cancel" {
					// The notification has no reply. Send a list request in the same batch.
					notify := wire.Object{"jsonrpc": "2.0", "method": method, "params": params}
					barrier := wire.Object{"jsonrpc": "2.0", "id": 4, "method": "session/list", "params": wire.Object{}}
					if _, err := client.Write([]byte(wire.JSON(notify) + "\n" + wire.JSON(barrier) + "\n")); err != nil {
						t.Fatal(err)
					}
				} else {
					send(4, method, params)
				}
				select {
				case frame := <-frames:
					t.Fatalf("%s produced output before the reply was written: %v", method, frame)
				case <-time.After(20 * time.Millisecond):
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				if err := tx.Rollback(); err != nil {
					t.Fatal(err)
				}
				replayed := false
				stop := ""
				for frame := next(); ; frame = next() {
					replayed = replayed || strings.Contains(wire.JSON(update(frame)), savedReply)
					id := wire.Int(frame["id"])
					if reason := wire.Str(update(frame)["stopReason"]); reason != "" {
						stop = reason
					}
					if id == 3 && protocol.version == 1 {
						stop = wire.Str(wire.Obj(frame["result"])["stopReason"])
					}
					if id != 4 {
						continue
					}
					switch method {
					case protocol.open:
						if !replayed {
							t.Fatalf("%s omitted the completed reply: %v", method, frame)
						}
					case "_ada/checkpoint/export":
						if !strings.Contains(wire.JSON(frame["result"]), savedReply) {
							t.Fatalf("checkpoint omitted the completed reply: %v", frame)
						}
					case "session/close":
						if stop != "end_turn" {
							t.Fatalf("completed turn ended as %q before close, want end_turn", stop)
						}
					}
					break
				}
				if method == "session/cancel" {
					k.waitIdle(ctx, session.ID)
					events, err := k.Store.Events(session.ID, true)
					if err != nil || !slices.ContainsFunc(events, func(event Event) bool {
						return event.Kind == "context" && strings.Contains(string(event.Payload), "Continue exactly where it stopped")
					}) {
						t.Fatalf("cancelling dropped the continuation context: %v (%v)", events, err)
					}
				}
				client.Close()
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

func TestRPCReplaysReplySavedWhileOpeningSession(t *testing.T) {
	for _, version := range []struct {
		number int
		method string
	}{{1, "session/load"}, {2, "session/resume"}} {
		t.Run(version.method, func(t *testing.T) {
			k, dir := mockKernel(t, "")
			session, err := k.NewSession(dir)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := k.Store.Append(t.Context(), session.ID, "user", wire.Object{"text": "Saved prompt."}, 0, 0, false); err != nil {
				t.Fatal(err)
			}
			opening, err := k.Store.Session(session.ID)
			if err != nil {
				t.Fatal(err)
			}
			var output bytes.Buffer
			r := &rpc{k: k, out: json.NewEncoder(&output), protocol: version.number, sessions: map[string]*rpcSession{}}
			if err := r.activate(t.Context(), opening, dir, k.Config, true); err != nil {
				t.Fatal(err)
			}
			defer r.sessions[session.ID].cancel()

			// A model can save its reply while the open request is collecting commands.
			if _, err := k.Store.Append(t.Context(), session.ID, "assistant", wire.Object{
				"message_id": "m_just_saved",
				"content":    []wire.Object{{"type": "text", "text": "Reply saved during the open request."}},
			}, 0, 0, false); err != nil {
				t.Fatal(err)
			}
			r.replyToSessionOpen(2, opening.ID, version.method, "start", nil)

			replayed := false
			for line := range strings.SplitSeq(output.String(), "\n") {
				frame := wire.Parse(line)
				update := wire.Obj(wire.Obj(frame["params"])["update"])
				replayed = replayed || update["messageId"] == "m_just_saved"
				if wire.Int(frame["id"]) == 2 && replayed {
					return
				}
				if !replayed && (wire.Int(frame["id"]) == 2 || update["sessionUpdate"] == "replay_complete") {
					break
				}
			}
			t.Fatalf("ACP v%d finished opening before replaying the saved reply", version.number)
		})
	}
}

func TestRPCReplaysBeforeSendingLiveReply(t *testing.T) {
	for _, version := range []struct {
		number int
		method string
	}{{1, "session/load"}, {2, "session/resume"}} {
		t.Run(version.method, func(t *testing.T) {
			k, dir := mockKernel(t, `{"text":"Live reply."}`, func(c *Config) { c.Titles = false })
			session, err := k.NewSession(dir)
			if err != nil {
				t.Fatal(err)
			}
			if err := k.Store.Title(session.ID, "Replay fixture"); err != nil {
				t.Fatal(err)
			}
			for range 96 {
				if _, err := k.Store.Append(t.Context(), session.ID, "user", wire.Object{"text": "Saved message."}, 0, 0, false); err != nil {
					t.Fatal(err)
				}
			}
			started, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer k.Subscribe(func(u Update) {
				if u.SessionID == session.ID && u.Kind == "turn_start" {
					close(started)
					<-release
				}
			})()
			defer unblock()

			server, client := net.Pipe()
			defer server.Close()
			defer client.Close()
			if err := client.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- k.RPC(t.Context(), server, server) }()
			in, out := json.NewEncoder(client), json.NewDecoder(client)
			send := func(id int, method string, params wire.Object) {
				t.Helper()
				if err := in.Encode(wire.Object{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
					t.Fatal(err)
				}
			}
			read := func() (int, wire.Object) {
				t.Helper()
				var msg wire.Object
				if err := out.Decode(&msg); err != nil {
					t.Fatal(err)
				}
				if msg["error"] != nil {
					t.Fatalf("ACP request failed: %v", msg)
				}
				return wire.Int(msg["id"]), wire.Obj(wire.Obj(msg["params"])["update"])
			}
			wait := func(test func(int, wire.Object) bool) {
				for !test(read()) {
				}
			}

			params := wire.Object{"sessionId": session.ID}
			send(1, "initialize", wire.Object{"protocolVersion": version.number})
			wait(func(id int, _ wire.Object) bool { return id == 1 })
			send(2, "session/resume", params)
			wait(func(id int, _ wire.Object) bool { return id == 2 })
			if version.number == 1 {
				wait(func(_ int, update wire.Object) bool { return update["sessionUpdate"] == "available_commands_update" })
			}
			send(3, "session/prompt", wire.Object{"sessionId": session.ID,
				"prompt": []wire.Object{{"type": "text", "text": "Continue."}}})
			if version.number == 2 {
				wait(func(_ int, update wire.Object) bool { return update["state"] == "running" })
			}
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("prompt did not start")
			}
			send(4, version.method, wire.Object{"sessionId": session.ID, "replayFrom": wire.Object{"type": "start"}})
			wait(func(_ int, update wire.Object) bool {
				return strings.HasPrefix(wire.Str(update["sessionUpdate"]), "user_message")
			})
			unblock()
			replayed, replied := false, false
			wait(func(id int, update wire.Object) bool {
				replayed = replayed || id == 4
				if update["sessionUpdate"] == "agent_message_chunk" && wire.Obj(update["content"])["text"] == "Live reply." {
					if !replayed {
						t.Error("live reply interrupted history replay")
					}
					replied = true
				}
				return replied && (id == 3 || update["state"] == "idle")
			})
			client.Close()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRPCResumedSessionReceivesBackgroundReport(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"agent","input":{"task":"Read the fixture.","background":true}}
{"text":"Check started."}
{"agent":"general","stop_reason":"pause_turn","delay_ms":50}
{"agent":"general","text":"Child done."}
{"text":"Report read."}
`, func(c *Config) { c.Titles = false })
	k.orderedTurnEvents = true
	session, err := k.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	defer k.Subscribe(func(u Update) {
		if u.ParentSessionID == session.ID && u.Kind == "text" {
			<-release
		}
	})()

	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()
	if err := client.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- k.RPC(t.Context(), server, server) }()
	in, out := json.NewEncoder(client), json.NewDecoder(client)
	read := func() wire.Object {
		t.Helper()
		var msg wire.Object
		if err := out.Decode(&msg); err != nil {
			t.Fatal(err)
		}
		return msg
	}
	request := func(id int, method string, params wire.Object) []wire.Object {
		t.Helper()
		if err := in.Encode(wire.Object{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
			t.Fatal(err)
		}
		var updates []wire.Object
		for {
			msg := read()
			if wire.Int(msg["id"]) == id {
				if msg["result"] == nil {
					t.Fatalf("%s failed: %v", method, msg)
				}
				return updates
			}
			updates = append(updates, wire.Obj(wire.Obj(msg["params"])["update"]))
		}
	}
	params := wire.Object{"sessionId": session.ID}
	request(1, "initialize", wire.Object{"protocolVersion": 2,
		"clientCapabilities": wire.Object{"subagents": wire.Object{}}})
	request(2, "session/resume", params)
	request(3, "session/prompt", wire.Object{"sessionId": session.ID,
		"prompt": []wire.Object{{"type": "text", "text": "Start the check."}}})
	var child string
	for child == "" {
		p := wire.Obj(read()["params"])
		u := wire.Obj(p["update"])
		if p["sessionId"] == session.ID && u["state"] == "idle" {
			pending := wire.Arr(u["background"])
			if len(pending) != 1 {
				t.Fatalf("background work at prompt completion = %v", pending)
			}
			child = wire.Str(wire.Obj(pending[0])["sessionId"])
		}
	}
	request(4, "session/close", params)
	request(5, "session/resume", params)
	unblock()

	var events []string
	for {
		p := wire.Obj(read()["params"])
		u := wire.Obj(p["update"])
		switch {
		case p["sessionId"] == child && u["state"] == "idle":
			events = append(events, "child idle")
		case p["sessionId"] != session.ID:
		case u["sessionUpdate"] == "subagent_update" && u["sessionId"] == child && wire.Obj(u["state"])["state"] == "idle":
			events = append(events, "subagent idle")
		case u["sessionUpdate"] == "agent_message_chunk":
			events = append(events, wire.Str(wire.Obj(u["content"])["text"]))
		case u["state"] == "running":
			events = append(events, "report running")
		case u["sessionUpdate"] == "usage_update":
			events = append(events, "report usage")
		case u["state"] == "idle":
			events = append(events, wire.Str(u["stopReason"]))
			want := []string{"child idle", "subagent idle", "report running", "Report read.", "report usage", "end_turn"}
			if !slices.Equal(events, want) || len(wire.Arr(u["background"])) != 0 {
				t.Fatalf("events = %q, want %q; final state = %v", events, want, u)
			}
			client.Close()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			return
		}
	}
}

func TestRPCBackgroundReportFailureUsesNotice(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"agent","input":{"task":"Read the fixture.","background":true}}
{"text":"The fixture check is running."}
{"agent":"general","text":"The fixture is ready."}
{"error":"fixture report failed"}
`, func(c *Config) { c.Titles = false })
	session, err := k.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	releaseChild := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(releaseChild) })
	defer unblock()
	defer k.Subscribe(func(u Update) {
		if u.ParentSessionID == session.ID && u.Kind == "text" {
			<-releaseChild
		}
	})()

	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()
	if err := client.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- k.RPC(t.Context(), server, server) }()
	in, out := json.NewEncoder(client), json.NewDecoder(client)
	params := wire.Object{"sessionId": session.ID}
	for i, request := range []struct {
		method string
		params wire.Object
	}{
		{"initialize", wire.Object{"protocolVersion": 2}},
		{"session/resume", params},
		{"session/prompt", wire.Object{"sessionId": session.ID,
			"prompt": []wire.Object{{"type": "text", "text": "Start the fixture check."}}}},
	} {
		if err := in.Encode(wire.Object{"jsonrpc": "2.0", "id": i + 1, "method": request.method, "params": request.params}); err != nil {
			t.Fatal(err)
		}
		for {
			var message wire.Object
			if err := out.Decode(&message); err != nil {
				t.Fatal(err)
			}
			if wire.Int(message["id"]) == i+1 {
				if message["result"] == nil {
					t.Fatalf("%s failed: %v", request.method, message)
				}
				break
			}
		}
	}

	var notices int
	for {
		var message wire.Object
		if err := out.Decode(&message); err != nil {
			t.Fatal(err)
		}
		p := wire.Obj(message["params"])
		if p["sessionId"] != session.ID {
			continue
		}
		update := wire.Obj(p["update"])
		if update["sessionUpdate"] == "notice" && update["severity"] == "error" &&
			strings.Contains(wire.Str(update["title"]), "fixture report failed") {
			notices++
		}
		if update["state"] == "idle" && update["stopReason"] == "end_turn" {
			unblock()
		}
		if update["state"] == "idle" && update["stopReason"] == "error" {
			if _, repeated := update["error"]; repeated || notices != 1 {
				t.Fatalf("background failure sent %d notices and state %v, want one notice and the stop reason", notices, update)
			}
			client.Close()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			return
		}
	}
}

func TestRPCV1ResumedSessionUpdatesPendingToolCall(t *testing.T) {
	k, dir := mockKernel(t, "")
	session, err := k.Store.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()
	if err := client.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	r := rpc{
		k: k, out: json.NewEncoder(server), protocol: 1, sessions: map[string]*rpcSession{},
		asks: map[string]chan Answer{},
	}
	decoder := json.NewDecoder(client)
	read := func() wire.Object {
		t.Helper()
		var message wire.Object
		if err := decoder.Decode(&message); err != nil {
			t.Fatal(err)
		}
		return message
	}
	sid := session.ID
	if err := r.activate(t.Context(), session, dir, k.Config, false); err != nil {
		t.Fatal(err)
	}
	original := r.sessions[sid]
	turn := &rpcTurn{id: "original", version: 1, phase: rpcTurnRunning}
	original.turn = turn
	const toolID = "fixture-write"
	answer := make(chan Answer, 1)
	go func() {
		answer <- r.approve(original.ctx, turn, false, sid, Ask{Session: sid, Tool: "write", ToolID: toolID, Summary: "note.txt"})
	}()
	pending := wire.Obj(wire.Obj(read()["params"])["update"])
	if pending["sessionUpdate"] != "tool_call" || pending["status"] != "pending" || pending["toolCallId"] != toolID {
		t.Fatalf("pending tool call = %v", pending)
	}
	request := read()
	if request["method"] != "session/request_permission" {
		t.Fatalf("permission request = %v", request)
	}
	reopened := make(chan error, 1)
	go func() {
		r.dispatchMu.Lock()
		defer r.dispatchMu.Unlock()
		r.closeSession(t.Context(), sid)
		reopened <- r.activate(t.Context(), session, dir, k.Config, true)
	}()
	finished := read()
	if finished["id"] != "original" || wire.Obj(finished["result"])["stopReason"] != "cancelled" {
		t.Fatalf("closed prompt reply = %v", finished)
	}
	withdrawn := read()
	if withdrawn["method"] != "$/cancel_request" || wire.Obj(withdrawn["params"])["requestId"] != request["id"] {
		t.Fatalf("permission withdrawal = %v", withdrawn)
	}
	if err := <-reopened; err != nil {
		t.Fatal(err)
	}
	if got := <-answer; got != Deny {
		t.Fatalf("cancelled approval = %v", got)
	}

	// A cancelled turn can finish its tool dispatch after the session has reopened.
	call := Update{Kind: "tool_call", SessionID: sid, RootSessionID: sid, ToolID: toolID, ToolName: "write", Text: "note.txt"}
	go r.emit(turn, false, false, call)
	update := wire.Obj(wire.Obj(read()["params"])["update"])
	if update["sessionUpdate"] != "tool_call_update" || update["status"] != "in_progress" || update["toolCallId"] != toolID {
		t.Fatalf("reopened session emitted another tool call: %v", update)
	}
}

func TestRPCApprovalAnswerUsesOptionID(t *testing.T) {
	for _, test := range []struct {
		option string
		want   Answer
	}{{"allow", Allow}, {"always", Always}, {"reject", Deny}, {"allow_once", Deny}, {"allow_always", Deny}} {
		t.Run(test.option, func(t *testing.T) {
			replies := make(chan Answer, 1)
			r := rpc{asks: map[string]chan Answer{"request": replies}}
			r.answer("request", wire.Object{"outcome": wire.Object{"outcome": "selected", "optionId": test.option}})
			select {
			case answer := <-replies:
				if answer != test.want {
					t.Errorf("answer = %v, want %v", answer, test.want)
				}
			default:
				t.Fatal("the request was not answered")
			}
			r.answer("request", wire.Object{"outcome": wire.Object{"outcome": "selected", "optionId": "allow"}})
			if len(replies) != 0 {
				t.Fatal("a second response reached the settled request")
			}
		})
	}
}

func TestRPCOptionsFollowCatalogAndCredentials(t *testing.T) {
	dir := t.TempDir()
	keys := filepath.Join(dir, "keys.json")
	cfg := Config{Model: "deepseek/deepseek-flash", env: environment{"XDG_CACHE_HOME": dir, "ADA_KEYCHAIN_FILE": keys}}
	session := &rpcSession{base: cfg, config: Prompt{Model: cfg.Model, Fast: new(false)}}
	r := rpc{protocol: 2}
	options := func() string { return wire.JSON(r.options(session)[0]["options"]) }
	if before := options(); strings.Contains(before, "deepseek/added") || strings.Contains(before, "openai/") {
		t.Fatal(before)
	}
	writeConfigFixture(t, cfg.env.modelCatalogPath(), `{"deepseek":{"api":"openai-completions","base_url":"https://fixture.invalid","models":{"added":{}}}}`)
	writeConfigFixture(t, keys, `{"openai":"fixture"}`)
	if after := options(); !strings.Contains(after, "deepseek/added") || !strings.Contains(after, "openai/") {
		t.Fatal(after)
	}
}

func TestRPCConfiguredModelNames(t *testing.T) {
	k, dir := mockKernel(t, "", func(cfg *Config) {
		cfg.env = environment{"XDG_CACHE_HOME": t.TempDir(), "ADA_KEYCHAIN_FILE": filepath.Join(t.TempDir(), "keys.json"), "ADA_OFFLINE": "1"}
		cfg.Model = "fixture/plain"
		if err := json.Unmarshal([]byte(`{"fixture":{
			"api":"openai-completions","base_url":"http://127.0.0.1:9/v1",
			"models":{"plain":{},"blank":{"name":""},"named":{"name":"Named model"}}
		}}`), &cfg.Providers); err != nil {
			t.Fatal(err)
		}
	})
	for _, protocol := range []int{1, 2} {
		var input, output bytes.Buffer
		encoder := json.NewEncoder(&input)
		for _, request := range []wire.Object{
			{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": wire.Object{"protocolVersion": protocol}},
			{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": wire.Object{"cwd": dir}},
			{"jsonrpc": "2.0", "id": 3, "method": "_ada/models"},
		} {
			if err := encoder.Encode(request); err != nil {
				t.Fatal(err)
			}
		}
		if err := k.RPC(t.Context(), &input, &output); err != nil {
			t.Fatal(err)
		}
		var options, catalog []string
		decoder := json.NewDecoder(&output)
		for decoder.More() {
			var frame wire.Object
			if err := decoder.Decode(&frame); err != nil {
				t.Fatal(err)
			}
			result := wire.Obj(frame["result"])
			switch wire.Int(frame["id"]) {
			case 2:
				model := wire.Obj(wire.Arr(result["configOptions"])[0])
				for _, choice := range wire.Arr(model["options"]) {
					options = append(options, wire.Str(wire.Obj(choice)["name"]))
				}
			case 3:
				for _, entry := range wire.Arr(result["models"]) {
					model := wire.Obj(entry)
					if strings.HasPrefix(wire.Str(model["modelId"]), "fixture/") {
						catalog = append(catalog, wire.Str(model["name"]))
					}
				}
			}
		}
		if want := []string{"plain", "blank", "Named model"}; !slices.Equal(options, want) {
			t.Errorf("ACP v%d model options = %q, want %q", protocol, options, want)
		}
		if want := []string{"plain", "", "Named model"}; !slices.Equal(catalog, want) {
			t.Errorf("ACP v%d catalog names = %q, want %q", protocol, catalog, want)
		}
	}
}

func TestRPCReadOnlyHostModes(t *testing.T) {
	k, dir := mockKernel(t, "", func(c *Config) { c.PermissionMode = "read-only" })
	s, err := k.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, protocol := range []int{1, 2} {
		var out bytes.Buffer
		r := rpc{k: k, protocol: protocol, out: json.NewEncoder(&out), sessions: map[string]*rpcSession{}}
		if err := r.activate(t.Context(), s, dir, k.Config, false); err != nil {
			t.Fatal(err)
		}
		session := r.sessions[s.ID]
		opts := session.permissionOptions("value")
		if len(opts) != 1 || opts[0]["value"] != "read-only" {
			t.Errorf("unexpected modes %v", opts)
		}
		method, params := "session/set_config_option", wire.Object{"sessionId": s.ID, "configId": "mode", "value": "yolo"}
		if protocol == 1 {
			method = "session/set_mode"
			params["modeId"] = "auto"
		}
		r.call(t.Context(), 1, method, json.RawMessage(wire.JSON(params)))
		if wire.Obj(wire.Parse(out.String())["error"])["code"] == nil || session.activePermissionMode() != "" {
			t.Fatal(out.String())
		}
		r.deactivate(s.ID, session)
	}
}

func TestHostToolDeadline(t *testing.T) {
	k, dir := mockKernel(t, "")
	if err := k.Config.ApplyOptions([]byte(`{"host_tool_timeout_ms":100}`)); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	r := rpc{k: k, out: json.NewEncoder(&out)}
	if err := r.initHost(wire.Object{"tools": []any{wire.Object{"name": "fixture", "inputSchema": wire.Object{"type": "object"}}}}); err != nil {
		t.Fatal(err)
	}
	scope := Scope{Config: k.Config, Session: Session{CWD: dir}, host: r.host}
	scope.Config.PermissionMode = "yolo"
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	got := k.dispatch(ctx, scope, wire.Block{Name: "fixture", Input: wire.Object{}})
	if !got.IsError || !strings.Contains(got.Content, "timed out") || ctx.Err() != nil {
		t.Fatalf("tool result: %+v, task: %v", got, ctx.Err())
	}
	var call, stop wire.Object
	dec := json.NewDecoder(&out)
	if dec.Decode(&call) != nil || dec.Decode(&stop) != nil || call["method"] != "_ada/tool" || stop["method"] != "$/cancel_request" || wire.Obj(stop["params"])["requestId"] != call["id"] || len(r.toolReplies) != 0 {
		t.Fatalf("call %v, cancel %v, pending %d", call, stop, len(r.toolReplies))
	}
}
