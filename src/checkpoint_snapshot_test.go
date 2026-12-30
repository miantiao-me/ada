package ada

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/miantiao-me/ada/src/wire"
)

func TestCheckpointUsesPortableSnapshots(t *testing.T) {
	k, dir := mockKernel(t, "")
	s, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	same := []byte("shared\n")
	private := []byte("fixture-cookie-not-a-real-credential")
	const token = "sk-proj-fixture-not-a-real-credential"
	t.Setenv("ADA_CHECKPOINT_TEST_COOKIE", string(private))
	changes := []Change{
		{Path: filepath.Join(dir, "one"), Before: same, After: []byte{}, Existed: true},
		{Path: filepath.Join(dir, "two"), Before: []byte{}, After: same, Existed: true},
		{Path: filepath.Join(dir, "private"), After: private},
	}
	if _, err := k.Store.Append(context.Background(), s.ID, "tool_result", wire.Object{"files": storedFilesFixture(t, k.Store, dir, changes...), "content": string(private) + " " + token}, 0, 0, true); err != nil {
		t.Fatal(err)
	}
	cp, err := k.Store.Checkpoint(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cp.Blobs[snapshotHash(same)] != base64.StdEncoding.EncodeToString(same) || len(cp.Blobs) != 2 {
		t.Fatal("checkpoint should collect each portable snapshot once")
	}
	copyStore, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer copyStore.Close()
	if _, err := copyStore.Import(t.Context(), cp); err != nil {
		t.Fatal(err)
	}
	if data, err := copyStore.snapshot(snapshotHash(same)); err != nil || !bytes.Equal(data, same) {
		t.Fatalf("snapshot after direct checkpoint import = %q, error = %v", data, err)
	}
	if _, err := copyStore.snapshot(snapshotHash(private)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("private snapshot should be absent after import, got %v", err)
	}
	copied, err := copyStore.Events(s.ID, false)
	if err != nil || len(copied) != 1 {
		t.Fatalf("events after direct checkpoint import = %v, error = %v", copied, err)
	}
	var saved struct{ Files []checkpointChange }
	if err := json.Unmarshal(copied[0].Payload, &saved); err != nil || len(saved.Files) != 3 ||
		saved.Files[0].Before == nil || *saved.Files[0].Before != snapshotHash(same) {
		t.Fatalf("snapshot references after direct checkpoint import = %v, error = %v", saved.Files, err)
	}
	encoded, err := json.Marshal(cp)
	if err != nil {
		t.Fatal(err)
	}
	var exported checkpointWire
	if err := json.Unmarshal(encoded, &exported); err != nil {
		t.Fatal(err)
	}
	if exported.Format != "ada-checkpoint" || exported.Version != checkpointVersion || len(exported.Blobs) != 2 ||
		exported.Blobs[snapshotHash(same)] != base64.StdEncoding.EncodeToString(same) {
		t.Fatalf("format %s, version %d, snapshots %d", exported.Format, exported.Version, len(exported.Blobs))
	}
	if _, found := exported.Blobs[snapshotHash(private)]; found {
		t.Fatal("sensitive snapshot was exported")
	}
	if strings.Contains(string(exported.Events[0].Payload), `"mode":`) {
		t.Fatalf("portable snapshots contain legacy mode metadata: %s", exported.Events[0].Payload)
	}
	if text := wire.Str(wire.Parse(string(exported.Events[0].Payload))["content"]); text != "[REDACTED:ADA_CHECKPOINT_TEST_COOKIE] [REDACTED:sk-proj]" {
		t.Fatalf("checkpoint content was not redacted: %q", text)
	}
	var payload struct {
		Files []checkpointChange `json:"files"`
	}
	if err := json.Unmarshal(exported.Events[0].Payload, &payload); err != nil {
		t.Fatal(err)
	}
	first, second := payload.Files[0], payload.Files[1]
	if first.Rel != "one" || *first.Before != *second.After || *first.After != snapshotHash(nil) {
		t.Fatal("portable snapshots should use relative paths and share equal contents by hash")
	}
	var decoded Checkpoint
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if roundTrip, err := json.Marshal(decoded); err != nil || string(roundTrip) != string(encoded) {
		t.Fatalf("checkpoint changed during JSON round trip: %s, error = %v", roundTrip, err)
	}
}

func TestCheckpointTracksResolvedModelKeys(t *testing.T) {
	const oldKey = "fixture-model-credential"
	const newKey = oldKey + "-rotated"
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("x-api-key")
		if key != oldKey && key != newKey {
			t.Error("model request did not use the keychain credential")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var request wire.Object
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		readResult := false
		for _, message := range wire.Arr(request["messages"]) {
			for _, item := range wire.Arr(wire.Obj(message)["content"]) {
				block := wire.Obj(item)
				if block["type"] != "tool_result" || block["tool_use_id"] != "read-fixture" {
					continue
				}
				readResult = true
				if text := wire.JSON(block["content"]); strings.Contains(text, oldKey) || !strings.Contains(text, "[REDACTED:FIXTURE]") {
					t.Error("model received an unredacted tool result")
				}
			}
		}
		result := wire.Object{"id": "msg_fixture", "model": "chat", "stop_reason": "tool_use", "content": []wire.Block{
			{Type: "tool_use", ID: "read-fixture", Name: "read", Input: wire.Object{"path": "fixture.txt"}},
			{Type: "tool_use", ID: "write-fixture", Name: "write", Input: wire.Object{"path": "snapshot.txt", "content": key}},
		}}
		if readResult {
			result["stop_reason"] = "end_turn"
			result["content"] = []wire.Block{{Type: "text", Text: "Finished the fixture."}}
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(result); err != nil {
			t.Error(err)
		}
	}))
	defer model.Close()
	t.Setenv("ADA_KEYCHAIN_FILE", filepath.Join(t.TempDir(), "keys.json"))
	k, dir := mockKernel(t, "", func(cfg *Config) {
		cfg.Model, cfg.Titles, cfg.PermissionMode = "fixture/chat", false, "yolo"
		cfg.Providers = map[string]Provider{"fixture": {
			API: "anthropic-messages", BaseURL: model.URL, APIKey: wire.Object{"keychain": "fixture-key"},
		}}
	})
	var sessions []string
	for _, key := range []string{oldKey, newKey} {
		if err := SetSecret("fixture-key", key); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "fixture.txt"), []byte(key), 0600); err != nil {
			t.Fatal(err)
		}
		session, err := k.NewSession("")
		if err != nil {
			t.Fatal(err)
		}
		sessions = append(sessions, session.ID)
		result, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Exercise the local model fixture."})
		if err != nil || result.Text != "Finished the fixture." {
			t.Fatalf("local model turn failed: %v", err)
		}
		if data, err := os.ReadFile(filepath.Join(dir, "snapshot.txt")); err != nil || string(data) != key {
			t.Fatalf("tool did not write the fixture: %v", err)
		}
	}
	for _, id := range sessions {
		cp, err := k.Store.Checkpoint(id)
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := json.Marshal(cp)
		if err != nil {
			t.Fatal(err)
		}
		export := string(encoded)
		if strings.Contains(export, oldKey) || !strings.Contains(export, "[REDACTED:FIXTURE]") {
			t.Fatal("checkpoint events did not redact the original and rotated credentials")
		}
		var doc checkpointWire
		if err := json.Unmarshal(encoded, &doc); err != nil {
			t.Fatal(err)
		}
		if len(doc.Blobs) != 0 {
			t.Fatal("checkpoint included a credential from a file snapshot")
		}
	}
}

func TestRewindImportedAdaCheckpoint(t *testing.T) {
	k, dir := mockKernel(t, "")
	ctx := context.Background()
	before, after := []byte("pre-edit"), []byte("post-edit")
	from, to := snapshotHash(before), snapshotHash(after)
	const sid, start, edited, untracked = "s_fixture001", "e_fixture_start", "e_fixture_edited", "e_fixture_bad"
	fixture := wire.Object{
		"format": "ada-checkpoint", "version": 2,
		"session": wire.Object{"id": sid, "cwd": "/old/project", "head": edited},
		"events": []wire.Object{
			{"id": start, "kind": "user", "payload": wire.Object{"text": "Edit a file"}},
			{"id": edited, "parent_id": start, "kind": "tool_result", "plugin_id": "fixture-plugin", "payload": wire.Object{
				"counter": int64(9007199254740993),
				"files": []any{
					false,
					wire.Object{"before": 12},
					wire.Object{"path": "/old/project/file.txt", "rel": "file.txt", "before": from, "after": to},
				},
			}},
			{"id": "e_fixture_note", "parent_id": edited, "kind": "tool_result", "payload": wire.Object{"content": "No file changes", "files": false}},
			{"id": untracked, "parent_id": edited, "kind": "tool_result", "payload": wire.Object{
				"files": []wire.Object{{"path": "/old/project/file.txt", "rel": "file.txt", "before": to, "after": snapshotHash([]byte("tampered"))}},
			}},
		},
		"blobs": wire.Object{
			from: base64.StdEncoding.EncodeToString(before), to: base64.StdEncoding.EncodeToString(after),
			snapshotHash([]byte("tampered")): base64.StdEncoding.EncodeToString([]byte("invalid hash")),
			"invalid blob entry":             42,
		},
	}
	var cp Checkpoint
	if err := json.Unmarshal([]byte(wire.JSON(fixture)), &cp); err != nil {
		t.Fatal(err)
	}
	id, err := k.Store.ImportAt(ctx, cp, dir)
	if err != nil || id != sid {
		t.Fatalf("imported %q: %v", id, err)
	}
	event, err := k.Store.ResolveEvent(edited)
	if err != nil || event.PluginID != "fixture-plugin" {
		t.Fatalf("plugin metadata: %#v: %v", event, err)
	}
	var payload struct{ Counter int64 }
	if err := json.Unmarshal(event.Payload, &payload); err != nil || payload.Counter != 9007199254740993 {
		t.Fatalf("checkpoint payload after relocation = %s, error = %v", event.Payload, err)
	}
	saved, err := k.Store.Checkpoint(id)
	if err != nil {
		t.Fatal(err)
	}
	exported, err := json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(exported), `"mode":`) {
		t.Fatalf("re-export added a file mode to the snapshots: %s", exported)
	}
	var archive checkpointWire
	if err := json.Unmarshal(exported, &archive); err != nil {
		t.Fatal(err)
	}
	if archive.Session.CWD != dir {
		t.Fatalf("imported session workspace = %q, want %q", archive.Session.CWD, dir)
	}
	index := slices.IndexFunc(archive.Events, func(e Event) bool { return e.ID == edited })
	if index < 0 {
		t.Fatal("the re-export omitted the edit event")
	}
	files := configArray(configObject(archive.Events[index].Payload)["files"])
	if len(files) != 3 || string(files[0]) != "false" || string(files[1]) != `{"before":12}` {
		t.Fatalf("re-exported edit files did not keep their metadata: %s", files)
	}
	var file checkpointChange
	if err := json.Unmarshal(files[2], &file); err != nil || file.Path != "/old/project/file.txt" || file.Rel != "file.txt" {
		t.Fatalf("re-exported edit changed the recorded path: %+v, error = %v", file, err)
	}
	path := filepath.Join(dir, "file.txt")
	if err := os.WriteFile(path, after, 0600); err != nil {
		t.Fatal(err)
	}
	beforeRewind, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		event, content string
	}{{"e_fixture_sta", "pre-edit"}, {ShortID(edited), "post-edit"}} {
		r, err := k.Rewind(id, step.event, true, false)
		if err != nil || len(r.Restored) != 1 {
			t.Fatalf("rewind to %s: %#v: %v", step.event, r, err)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != step.content {
			t.Fatalf("restored file: %q: %v", data, err)
		}
		restored, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := restored.Mode().Perm(), beforeRewind.Mode().Perm(); got != want {
			t.Fatalf("rewind to %s: file permissions = %04o, want %04o", step.event, got, want)
		}
	}
	r, err := k.Rewind(id, untracked, true, true)
	if err != nil || len(r.Failed) != 1 || len(r.Restored) != 0 {
		t.Fatalf("corrupt snapshot: %#v: %v", r, err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "post-edit" {
		t.Fatalf("corrupt snapshot changed the file: %q: %v", data, err)
	}
	t.Run("read-only file", func(t *testing.T) {
		if err := os.Chmod(path, 0444); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0600) })
		if file, err := os.OpenFile(path, os.O_WRONLY, 0); err == nil {
			file.Close()
			t.Skip("the current user can write read-only files")
		} else if !errors.Is(err, os.ErrPermission) {
			t.Fatal(err)
		}
		result, err := k.Rewind(id, start, true, true)
		if err != nil || !slices.Equal(result.Failed, []string{path}) || len(result.Restored) != 0 {
			t.Fatalf("rewind a read-only file: %+v: %v", result, err)
		}
		session, err := k.Store.Session(id)
		if err != nil || session.Head != start {
			t.Fatalf("rewind head: %q: %v", session.Head, err)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != "post-edit" {
			t.Fatalf("rewind changed the read-only file: %q: %v", data, err)
		}
	})
}

func TestCheckpointKeepsAbsoluteSnapshotsDuringImport(t *testing.T) {
	k, target := mockKernel(t, "")
	source, err := ResolvePath("", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const sid, start, head = "s_absolute", "e_absolute_start", "e_absolute_head"
	before, after := snapshotHash([]byte("original")), snapshotHash([]byte("updated"))
	path := filepath.Join(source, "file.txt")
	fixture := wire.Object{
		"format": checkpointFormat, "version": 2,
		"session": wire.Object{"id": sid, "cwd": source, "head": head},
		"events": []wire.Object{
			{"id": start, "kind": "user", "payload": wire.Object{"text": "Edit file.txt"}},
			{"id": head, "parent_id": start, "kind": "tool_result", "payload": wire.Object{
				"files": []checkpointChange{{Path: path, Before: &before, After: &after}},
			}},
		},
		"blobs": wire.Object{
			before: base64.StdEncoding.EncodeToString([]byte("original")),
			after:  base64.StdEncoding.EncodeToString([]byte("updated")),
		},
	}
	var cp Checkpoint
	if err := json.Unmarshal([]byte(wire.JSON(fixture)), &cp); err != nil {
		t.Fatal(err)
	}
	store, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.Import(t.Context(), cp); err != nil {
		t.Fatal(err)
	}
	cp, err = store.Checkpoint(sid)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(cp)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(encoded, &cp); err != nil {
		t.Fatal(err)
	}
	if _, err := k.Store.ImportAt(t.Context(), cp, target); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(target, "file.txt")
	for _, name := range []string{path, local} {
		if err := os.WriteFile(name, []byte("updated"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	result, err := k.Rewind(sid, start, true, false)
	if err != nil || !slices.Equal(result.Failed, []string{path}) || len(result.Restored) != 0 {
		t.Fatalf("rewind absolute snapshot: %+v, %v", result, err)
	}
	for _, name := range []string{path, local} {
		if data, err := os.ReadFile(name); err != nil || string(data) != "updated" {
			t.Fatalf("%s = %q, %v", name, data, err)
		}
	}
}

func TestPortableCheckpointImportsEventFields(t *testing.T) {
	const fixture = `{
	  "format":"ada-checkpoint","version":2,
	  "session":{"id":"s_fixture","head":"e_reply"},
	  "events":[
	    {"id":"e_start","ID":"e_other","kind":"user","KIND":"assistant",
	     "ts_ns":9007199254740993,"TS_NS":3,"plugin_id":"demo","PLUGIN_ID":"other",
	     "tokens_in":"12","tokens_out":5.9,"tainted":1,"TAINTED":true,
	     "session_id":"s_other","payload":{"text":"Saved question"},"PAYLOAD":{"text":"Other question"}},
	    {"id":"e_reply","parent_id":"e_start","PARENT_ID":"e_other","kind":"assistant",
	     "PAYLOAD":{"content":[{"type":"text","text":"Other answer"}]}}
	  ]
	}`
	var cp Checkpoint
	if err := json.Unmarshal([]byte(fixture), &cp); err != nil {
		t.Fatal(err)
	}
	store, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	id, err := store.Import(t.Context(), cp)
	if err != nil {
		t.Fatal(err)
	}
	events, err := store.Events(id, true)
	if err != nil {
		t.Fatal(err)
	}
	want := []Event{
		{ID: "e_start", Session: id, Kind: "user", Time: 9007199254740993, PluginID: "demo", TokensOut: 5, Payload: json.RawMessage(`{"text":"Saved question"}`)},
		{ID: "e_reply", Parent: "e_start", Session: id, Kind: "assistant", Payload: json.RawMessage("null")},
	}
	if got := wire.JSON(events); got != wire.JSON(want) {
		t.Fatalf("imported branch = %s, want %s", got, wire.JSON(want))
	}
}

func TestPortableCheckpointRetainsFirstChildRecord(t *testing.T) {
	const fixture = `{
	  "format":"ada-checkpoint","version":2,
	  "session":{"id":"s_root"},
	  "children":[
	    null,
	    {},
	    {"session":null},
	    {"session":{"parent_session":"s_root"}},
	    {"session":{"id":"s_child","parent_session":"s_root","head":"e_first"},
	     "events":[{"id":"e_first","kind":"assistant","payload":{"content":[{"type":"text","text":"Saved reply"}]}}]},
	    {"session":{"id":"s_child","parent_session":"s_root","head":"e_second"},
	     "events":[{"id":"e_second","kind":"assistant","payload":{"content":[{"type":"text","text":"Duplicate reply"}]}}]}
	  ]
	}`
	var cp Checkpoint
	if err := json.Unmarshal([]byte(fixture), &cp); err != nil {
		t.Fatal(err)
	}
	store, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	id, err := store.Import(t.Context(), cp)
	if err != nil {
		t.Fatal(err)
	}
	exported, err := store.Checkpoint(id)
	if err != nil {
		t.Fatal(err)
	}
	if children := exported.Children; len(children) != 1 || children[0].Session.Head != "e_first" ||
		len(children[0].Events) != 1 || children[0].Events[0].ID != "e_first" {
		t.Fatalf("imported children: %+v", children)
	}
}

func TestPortableCheckpointKeepsExistingEventsWhenIDsOverlap(t *testing.T) {
	k, _ := mockKernel(t, "")
	ctx := t.Context()
	importDocument := func(raw string) string {
		t.Helper()
		var cp Checkpoint
		if err := json.Unmarshal([]byte(raw), &cp); err != nil {
			t.Fatal(err)
		}
		id, err := k.Store.Import(ctx, cp)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	root := importDocument(`{
		"format":"ada-checkpoint","version":2,"session":{"id":"s_root","head":"e_prompt"},
		"events":[{"id":"e_prompt","kind":"user","payload":{"text":"The original question."}}]
	}`)
	fork := importDocument(`{
		"format":"ada-checkpoint","version":2,"session":{"id":"s_fork","head":"e_reply"},
		"events":[
			{"id":"e_prompt","parent_id":"e_reply","kind":"user","payload":{"text":"A conflicting question."}},
			{"id":"e_reply","parent_id":"e_prompt","kind":"assistant","payload":{"text":"The first reply."}},
			{"id":"e_reply","parent_id":"e_missing","kind":"assistant","payload":{"text":"A conflicting reply."}}
		]
	}`)
	branch, err := k.Store.Events(fork, true)
	if err != nil || len(branch) != 2 {
		t.Fatalf("fork history = %+v, %v", branch, err)
	}
	for i, want := range []struct{ id, session, text string }{
		{"e_prompt", root, "The original question."},
		{"e_reply", fork, "The first reply."},
	} {
		event := branch[i]
		if event.ID != want.id || event.Session != want.session || wire.Str(wire.ParseExact(event.Payload)["text"]) != want.text {
			t.Fatalf("fork history event %d = %+v (%s)", i, event, event.Payload)
		}
	}
}

func TestPortableCheckpointRollsBackCyclicHistory(t *testing.T) {
	k, _ := mockKernel(t, "")
	var cp Checkpoint
	if err := json.Unmarshal([]byte(`{
		"format":"ada-checkpoint","version":2,"session":{"id":"s_cycle","head":"e_second"},
		"events":[
			{"id":"e_first","parent_id":"e_second","kind":"user"},
			{"id":"e_second","parent_id":"e_first","kind":"assistant"}
		]
	}`), &cp); err != nil {
		t.Fatal(err)
	}
	if _, err := k.Store.Import(t.Context(), cp); err == nil {
		t.Fatal("imported cyclic history")
	}
	if _, err := k.Store.Session("s_cycle"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("failed import left a session: %v", err)
	}
}

func TestCheckpointReunitesUnchangedStandaloneAgent(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"agent","input":{"task":"Create a file"}}
{"agent":"general","tool":"write","input":{"path":"note","content":"created"}}
{"agent":"general","text":"Created."}
{"text":"Done."}`, func(c *Config) { c.Titles = false })
	ctx := t.Context()
	parent, err := k.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.Prompt(ctx, parent.ID, Prompt{Text: "Delegate", Mode: "yolo"}); err != nil {
		t.Fatal(err)
	}
	bundle := checkpointRoundTrip(t, k.Store, parent.ID)
	if len(bundle.Children) != 1 {
		t.Fatal("missing child")
	}
	child := bundle.Children[0].Session.ID
	for _, scenario := range []string{"matching", "busy", "continued", "different content", "different usage", "different workspace"} {
		t.Run(scenario, func(t *testing.T) {
			target, workspace := mockKernel(t, `{"text":"Done."}`)
			standalone := checkpointRoundTrip(t, k.Store, child)
			location := workspace
			switch scenario {
			case "different usage":
				standalone.Session.Events[0].TokensIn++
			case "different workspace":
				location = t.TempDir()
			case "different content":
				standalone.Session.Events[0].Payload = json.RawMessage(`{"text":"unrelated"}`)
			}
			if _, err := target.Store.ImportAt(ctx, standalone, location); err != nil {
				t.Fatal(err)
			}
			if _, err := target.Store.db.Exec(`INSERT INTO ada_activity(owner,pid,session,parent,state,anchor) VALUES
				('client',1,?,'','idle',''), ('agent',2,?,?,'idle',''), ('other',3,'s_other','','idle','')`, child, child, parent.ID); err != nil {
				t.Fatal(err)
			}
			if scenario == "continued" {
				if _, err := target.Store.Append(ctx, child, "user", wire.Object{"text": "another task"}, 0, 0, false); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "busy" {
				// Re-import while the turn holds its lock but before its first event.
				var imported bool
				_, err := target.Prompt(ctx, child, Prompt{Text: "Continue directly", OnTask: func(phase string) {
					if phase == "running" && !imported {
						_, err := target.Store.ImportAt(ctx, bundle, workspace)
						if err != nil {
							t.Errorf("import during prompt: %v", err)
						}
						imported = true
					}
				}})
				if err != nil || !imported {
					t.Fatalf("prompt: %v, imported: %v", err, imported)
				}
			} else if _, err := target.Store.ImportAt(ctx, bundle, workspace); err != nil {
				t.Fatal(err)
			}
			children, err := target.Store.Children(parent.ID)
			if err != nil || (len(children) == 1) != (scenario == "matching") {
				t.Fatalf("children = %v, %v", children, err)
			}
			var client, others int
			if err := target.Store.db.QueryRow(`SELECT count(*) FILTER (WHERE owner='client'),
				count(*) FILTER (WHERE owner IN ('agent','other')) FROM ada_activity`).Scan(&client, &others); err != nil {
				t.Fatal(err)
			}
			if (client == 0) != (scenario == "matching") || others != 2 {
				t.Fatalf("idle rows after import: client = %d, others = %d", client, others)
			}
			file := filepath.Join(workspace, "note")
			writeConfigFixture(t, file, "created")
			result, err := target.Rewind(parent.ID, bundle.Session.Events[0].ID, true, false)
			if err != nil || (len(result.Restored) == 1) != (scenario == "matching") {
				t.Fatalf("rewind = %+v, %v", result, err)
			}
		})
	}
}

func TestRewindDirectEditWithoutActiveDelegation(t *testing.T) {
	k, dir := mockKernel(t, checkpointDelegate+`{"tool":"write","input":{"path":"local","content":"keep"}}
{"text":"Edited directly"}`, func(c *Config) { c.Titles = false })
	parent, err := k.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	end := checkpointPrompt(t, k, parent.ID, "Delegate")
	child := checkpointOnlyChild(t, k, parent.ID)
	events, err := k.Store.Events(parent.ID, true)
	if err != nil || len(events) == 0 {
		t.Fatal(events, err)
	}
	start := events[0].ID
	if _, err := k.Rewind(parent.ID, start, true, false); err != nil {
		t.Fatal(err)
	}
	checkpointPrompt(t, k, child, "Write a local file")
	for _, head := range []string{end, start} {
		r, err := k.Rewind(parent.ID, head, true, false)
		if err != nil || len(r.Restored)+len(r.Failed)+len(r.Conflicts) != 0 {
			t.Fatalf("rewind to %s = %+v, %v", head, r, err)
		}
		if data, err := os.ReadFile(filepath.Join(dir, "local")); err != nil || string(data) != "keep" {
			t.Fatalf("local file after parent rewind = %q, %v", data, err)
		}
	}
}

func TestCheckpointMakesSnapshotsAvailableToExistingChildren(t *testing.T) {
	k, cwd := mockKernel(t, "")
	before, after := []byte("before"), []byte("after")
	beforeHash, afterHash := snapshotHash(before), snapshotHash(after)
	child := checkpointWireSession{}
	child.Session.ID, child.Session.CWD, child.Session.Head = "s_child", "/original", "e_change"
	child.Session.ParentSession = "s_parent"
	child.Events = []Event{
		{ID: "e_start", Kind: "user", Payload: json.RawMessage(`{"text":"Edit the file"}`)},
		{ID: "e_change", Parent: "e_start", Kind: "tool_result", Payload: json.RawMessage(wire.JSON(wire.Object{
			"files": []checkpointChange{{Path: "/original/value.txt", Rel: "value.txt", Before: &beforeHash, After: &afterHash}},
		}))},
	}
	importWire := func(document checkpointWire) {
		t.Helper()
		document.Format, document.Version = checkpointFormat, checkpointVersion
		var cp Checkpoint
		if err := json.Unmarshal([]byte(wire.JSON(document)), &cp); err != nil {
			t.Fatal(err)
		}
		if _, err := k.Store.ImportAt(t.Context(), cp, cwd); err != nil {
			t.Fatal(err)
		}
	}
	importWire(checkpointWire{checkpointWireSession: child})
	parent := checkpointWireSession{}
	parent.Session.ID, parent.Session.CWD = "s_parent", "/original"
	importWire(checkpointWire{
		checkpointWireSession: parent,
		Children:              []checkpointWireSession{child},
		Blobs:                 map[string]string{beforeHash: base64.StdEncoding.EncodeToString(before), afterHash: base64.StdEncoding.EncodeToString(after)},
	})
	path := filepath.Join(cwd, "value.txt")
	if err := os.WriteFile(path, after, 0600); err != nil {
		t.Fatal(err)
	}
	result, err := k.Rewind("s_child", "e_start", true, false)
	if err != nil || len(result.Restored) != 1 {
		t.Fatalf("rewind = %#v, error = %v", result, err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != string(before) {
		t.Fatalf("restored file = %q, error = %v", data, err)
	}
}
