package ada

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

type checkpointWireSession struct {
	Session struct{ Session } `json:"session"`
	Events  []Event           `json:"events"`
}

func snapshotFixture(t *testing.T, cwd string, blobs map[string]string, changes ...Change) []checkpointChange {
	t.Helper()
	save := func(exists bool, missing string, data []byte) (*string, error) {
		if !exists {
			return nil, nil
		}
		hash := snapshotHash(data)
		blobs[hash] = base64.StdEncoding.EncodeToString(data)
		return &hash, nil
	}
	var files []checkpointChange
	for _, change := range changes {
		file, err := checkpointFileReference(cwd, change, save)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, file)
	}
	return files
}

func storedFilesFixture(t *testing.T, store *Store, cwd string, changes ...Change) []checkpointChange {
	t.Helper()
	tx, err := store.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var files []checkpointChange
	for _, change := range changes {
		file, err := checkpointFileReference(cwd, change, storeSnapshotReference(t.Context(), tx))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, file)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return files
}

type checkpointWire struct {
	checkpointWireSession
	Format   string                  `json:"format"`
	Version  int                     `json:"version"`
	Children []checkpointWireSession `json:"children"`
	Blobs    map[string]string       `json:"blobs"`
}

func TestCheckpointExportsAdaSessionAndEventFields(t *testing.T) {
	cp := Checkpoint{
		Session: CheckpointSession{
			Session: Session{ID: "s_root", CWD: "/workspace", Head: "e_start", Title: "Example", Created: 10, Events: 1, Running: true},
			Events:  []Event{{ID: "e_start", Session: "s_root", Time: 11, Kind: "user", Payload: json.RawMessage(`{"text":"Hello"}`)}},
		},
		Children: []CheckpointSession{{
			Session: Session{ID: "s_child", CWD: "/workspace", Head: "e_reply", Created: 12, ParentSession: "s_root", SpawnEvent: "e_start", Agent: "general"},
			Events:  []Event{{ID: "e_reply", Parent: "e_start", Session: "s_child", Time: 13, Kind: "assistant", TokensIn: 6, TokensOut: 2, Payload: json.RawMessage(`{"content":[{"type":"text","text":"Hi"}]}`)}},
		}},
	}
	exported, err := json.Marshal(cp)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{
	  "format":"ada-checkpoint", "version":2, "blobs":{},
	  "session":{"id":"s_root","cwd":"/workspace","head":"e_start","title":"Example","created_ns":10,"parent_session":"","spawn_event":"","agent":""},
	  "events":[{"id":"e_start","parent_id":"","ts_ns":11,"kind":"user","plugin_id":"","tokens_in":0,"tokens_out":0,"tainted":false,"payload":{"text":"Hello"}}],
	  "children":[{
	    "session":{"id":"s_child","cwd":"/workspace","head":"e_reply","title":"","created_ns":12,"parent_session":"s_root","spawn_event":"e_start","agent":"general"},
	    "events":[{"id":"e_reply","parent_id":"e_start","ts_ns":13,"kind":"assistant","plugin_id":"","tokens_in":6,"tokens_out":2,"tainted":false,"payload":{"content":[{"type":"text","text":"Hi"}]}}]
	  }]
	}`
	if got := wire.JSON(wire.ParseExact(exported)); got != wire.JSON(wire.Parse(want)) {
		t.Fatalf("unexpected checkpoint: %s", exported)
	}
}

func TestStandaloneCheckpointUsesAdaLayout(t *testing.T) {
	rel := "note.txt"
	blobs := map[string]string{}
	payload, err := json.Marshal(wire.Object{
		"content": "Saved <it> & \b\f\x7f \\u003c",
		"files": snapshotFixture(t, "/workspace", blobs, Change{
			Path: "/workspace/note.txt", Rel: &rel, Existed: true,
			Before: []byte("later text\n"), After: []byte("earlier text\n"),
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	cp := Checkpoint{Blobs: blobs,
		Session: CheckpointSession{
			Session: Session{ID: "s_root", CWD: "/workspace", Head: "e_edit", Title: "Example <&>", Created: 10},
			Events:  []Event{{ID: "e_edit", Time: 11, Kind: "tool_result", Payload: payload}},
		},
		Children: []CheckpointSession{{Session: Session{ID: "s_child", CWD: "/workspace", ParentSession: "s_root", Created: 12}}},
	}
	const want = `{"format":"ada-checkpoint","version":2,"session":{"id":"s_root","cwd":"/workspace","head":"e_edit","title":"Example <&>","created_ns":10,"parent_session":"","spawn_event":"","agent":""},"events":[
{"id":"e_edit","parent_id":"","ts_ns":11,"kind":"tool_result","plugin_id":"","tokens_in":0,"tokens_out":0,"tainted":false,"payload":{"content":"Saved <it> & \u0008\u000c\u007f \\u003c","files":[{"after":"ddbd2bbb361e92d1450a4a77f6311f08c06bc66d3c2e1547bddc8bf4e693a20c","before":"f1777abc1964eb2d716b5c91fc508a80d9e7a329c4d1a54d02999f518ab35caf","path":"/workspace/note.txt","rel":"note.txt"}]}}
],"children":[
{"session":{"id":"s_child","cwd":"/workspace","head":"","title":"","created_ns":12,"parent_session":"s_root","spawn_event":"","agent":""},"events":[
]}],"blobs":{
"f1777abc1964eb2d716b5c91fc508a80d9e7a329c4d1a54d02999f518ab35caf":"bGF0ZXIgdGV4dAo=",
"ddbd2bbb361e92d1450a4a77f6311f08c06bc66d3c2e1547bddc8bf4e693a20c":"ZWFybGllciB0ZXh0Cg=="}}
`
	exported, err := cp.MarshalJSON()
	if err != nil || string(exported) != want {
		t.Fatalf("standalone export = %s\nwant = %s\nerror = %v", exported, want, err)
	}
}

func TestStandaloneCheckpointRedactsEscapedCredentials(t *testing.T) {
	store, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const key = "fixture<&>credential"
	store.secrets = &trackedSecrets{}
	store.secrets.add("fixture", key)
	session, err := store.NewSession(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Append(t.Context(), session.ID, "context", wire.Object{"text": key}, 0, 0, false); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Append(t.Context(), session.ID, "context", json.RawMessage(`{"text":"\u0066ixture<&>credential"}`), 0, 0, false); err != nil {
		t.Fatal(err)
	}
	checkpoint, err := store.Checkpoint(session.ID)
	if err != nil {
		t.Fatal(err)
	}
	data, err := checkpoint.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	var exported checkpointWire
	if err := json.Unmarshal(data, &exported); err != nil {
		t.Fatal(err)
	}
	if len(exported.Events) != 2 {
		t.Fatalf("checkpoint has %d events, want 2", len(exported.Events))
	}
	for _, event := range exported.Events {
		if wire.Str(wire.ParseExact(event.Payload)["text"]) != "[REDACTED:fixture]" {
			t.Fatal("checkpoint did not redact the stored fixture credential")
		}
	}
}

func TestCheckpointExportsOneCommittedSessionState(t *testing.T) {
	store, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	session, err := store.NewSession(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	writer := make(chan error, 1)
	go func() {
		for range 20 {
			if _, err := store.Append(ctx, session.ID, "user", wire.Object{"text": "Next prompt"}, 0, 0, false); err != nil {
				writer <- err
				return
			}
		}
		writer <- nil
	}()
	defer func() {
		if err := <-writer; err != nil {
			t.Error(err)
		}
	}()
	for range 20 {
		cp, err := store.Checkpoint(session.ID)
		if err != nil {
			t.Fatal(err)
		}
		events := cp.Session.Events
		parents := make(map[string]string, len(events))
		for _, event := range events {
			parents[event.ID] = event.Parent
		}
		for id := cp.Session.Session.Head; id != ""; {
			parent, ok := parents[id]
			if !ok {
				t.Fatalf("checkpoint is missing event %q on the head path", id)
			}
			delete(parents, id)
			id = parent
		}
		if len(parents) != 0 || cp.Session.Session.Events != len(events) {
			t.Fatalf("checkpoint count %d, with %d events and %d outside the head path",
				cp.Session.Session.Events, len(events), len(parents))
		}
	}
}

func TestCheckpointImportWithInheritedEvents(t *testing.T) {
	source, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	ctx, cwd := t.Context(), t.TempDir()
	parent, err := source.NewSession(cwd)
	if err != nil {
		t.Fatal(err)
	}
	inherited, err := source.Append(ctx, parent.ID, "user", wire.Object{"text": "Inherited prompt"}, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	parentCheckpoint, err := source.Checkpoint(parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	child, err := source.NewChild(cwd, parent.ID, inherited.ID, "general")
	if err != nil {
		t.Fatal(err)
	}
	if err := source.Fork(child.ID, inherited.ID); err != nil {
		t.Fatal(err)
	}
	emptyFork, err := source.Checkpoint(child.ID)
	if err != nil {
		t.Fatal(err)
	}
	reply, err := source.Append(ctx, child.ID, "assistant", wire.Object{"content": []wire.Block{{Type: "text", Text: "Fork reply"}}}, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	repliedFork, err := source.Checkpoint(child.ID)
	if err != nil {
		t.Fatal(err)
	}
	blob := []byte("fork snapshot")
	hash := snapshotHash(blob)
	repliedFork.Blobs[hash] = base64.StdEncoding.EncodeToString(blob)
	for _, tc := range []struct {
		name       string
		checkpoint Checkpoint
		hasEvents  bool
		path       []string
	}{
		{"inherited head", emptyFork, false, []string{inherited.ID}},
		{"inherited parent", repliedFork, true, []string{inherited.ID, reply.ID}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target, err := OpenStore(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer target.Close()
			id, err := target.Import(ctx, tc.checkpoint)
			if tc.hasEvents {
				if err == nil || err.Error() != "checkpoint event references a missing parent" {
					t.Fatalf("import with an event whose parent is absent: %v", err)
				}
				if _, err := target.Session(child.ID); !errors.Is(err, ErrNotFound) {
					t.Fatalf("failed import left a session in the store: %v", err)
				}
				if _, err := target.snapshot(hash); !errors.Is(err, ErrNotFound) {
					t.Fatalf("failed import left a snapshot in the store: %v", err)
				}
			} else {
				if err != nil || id != child.ID {
					t.Fatalf("import with an inherited head: %q, %v", id, err)
				}
				if session, err := target.Session(child.ID); err != nil || session.Head != inherited.ID {
					t.Fatalf("imported head: %q, %v", session.Head, err)
				}
				if events, err := target.Events(child.ID, true); err != nil || len(events) != 0 {
					t.Fatalf("history before the parent is imported: %v, %v", events, err)
				}
			}
			if _, err := target.Import(ctx, parentCheckpoint); err != nil {
				t.Fatal(err)
			}
			if tc.hasEvents {
				if _, err := target.Import(ctx, tc.checkpoint); err != nil {
					t.Fatal(err)
				}
			}
			events, err := target.Events(child.ID, true)
			var ids []string
			for _, event := range events {
				ids = append(ids, event.ID)
			}
			if err != nil || !slices.Equal(ids, tc.path) {
				t.Fatalf("imported child path = %v (%v), want %v", ids, err, tc.path)
			}
		})
	}
}

func TestCheckpointPromptBeforeInheritedHistoryIsImported(t *testing.T) {
	k, dir := mockKernel(t, `{"text":"Continued the fork."}`+"\n")
	ctx := t.Context()
	const parentID, head, childID = "s_parent", "e_inherited", "s_child"
	child := Checkpoint{Format: checkpointFormat, Version: checkpointVersion, Session: CheckpointSession{
		Session: Session{ID: childID, CWD: dir, Head: head, ParentSession: parentID, Agent: "general"},
	}}
	if _, err := k.Store.Import(ctx, child); err != nil {
		t.Fatal(err)
	}
	result, err := k.Prompt(ctx, childID, Prompt{Text: "Continue the fork."})
	if err == nil || !result.IsError || result.Stop != "error" || result.Error != "missing parent event: import the parent checkpoint first" || result.Steps != 0 {
		t.Fatalf("prompt before importing the parent: %+v, %v", result, err)
	}
	if events, err := k.Store.Events(childID, false); err != nil || len(events) != 0 {
		t.Fatalf("blocked prompt left events in the child: %v, %v", events, err)
	}
	parent := Checkpoint{Format: checkpointFormat, Version: checkpointVersion, Session: CheckpointSession{
		Session: Session{ID: parentID, CWD: dir, Head: head},
		Events:  []Event{{ID: head, Kind: "user", Payload: json.RawMessage(`{"text":"Inherited prompt."}`)}},
	}}
	if _, err := k.Store.Import(ctx, parent); err != nil {
		t.Fatal(err)
	}
	result, err = k.Prompt(ctx, childID, Prompt{Text: "Continue the fork."})
	if err != nil || result.Text != "Continued the fork." {
		t.Fatalf("prompt after importing the parent: %+v, %v", result, err)
	}
}

func TestCheckpointContinuesWithNativeModelHistory(t *testing.T) {
	for _, tc := range []struct {
		name, model, source, portable, sent string
		api                                 string
	}{
		{"Messages", "claude-fixture", "anthropic-messages|anthropic/claude-fixture",
			`{"type":"redacted_thinking","data":"encrypted-fixture"}`,
			`"data":"encrypted-fixture"`, "anthropic"},
		{"Responses", "gpt-fixture", "openai-responses|openai/gpt-fixture",
			`{"type":"thinking","thinking":"Plan","_openai_item":{"type":"reasoning","id":"rs_1","encrypted_content":"encrypted-fixture"}}`,
			`"encrypted_content":"encrypted-fixture"`, "responses"},
		{"Gemini", "gemini-fixture", "google-generative-ai|google/gemini-fixture",
			`{"type":"thinking","thinking":"Plan","_gemini_sig":"signed-fixture"}`,
			`"thoughtSignature":"signed-fixture"`, "gemini"},
		{"Messages before provenance", "claude-fixture", "",
			`{"type":"thinking","thinking":"Plan","signature":"signed-fixture"}`,
			`"signature":"signed-fixture"`, "anthropic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := tc.portable
			const metadata = `"_provider_fixture":{"index":9007199254740993,"magnitude":1e400},"is_error":false,`
			store, err := OpenStore(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			payload := wire.Object{"model": tc.model, "src": tc.source, "content": []json.RawMessage{
				json.RawMessage("{" + metadata + raw[1:]), json.RawMessage(`{"type":"text","text":"Saved answer."}`),
				json.RawMessage(`{"type":"tool_use","id":"toolu_fixture","name":"lookup","input":{"ids":[9007199254740993,-9223372036854775808]}}`),
			}}
			doc := wire.Object{"format": "ada-checkpoint", "version": 2,
				"session": wire.Object{"id": "s_fixture", "cwd": t.TempDir(), "head": "e_reply"},
				"events":  []wire.Object{{"id": "e_reply", "kind": "assistant", "payload": payload}},
			}
			var cp Checkpoint
			if err := json.Unmarshal([]byte(wire.JSON(doc)), &cp); err != nil {
				t.Fatal(err)
			}
			id, err := store.Import(t.Context(), cp)
			if err != nil {
				t.Fatal(err)
			}
			path, err := store.Events(id, true)
			if err != nil {
				t.Fatal(err)
			}
			_, savedModel, _ := strings.Cut(tc.source, "|")
			ref := store.lastModel(id)
			if ref != savedModel {
				t.Fatalf("resumed model = %q, want %q", ref, savedModel)
			}
			if ref == "" {
				ref = "anthropic/" + tc.model
			}
			request := wire.Request{Model: tc.model, ModelRef: ref, Messages: history(path)}
			encode := func() string {
				plan, err := wire.EncodeProvider(t.Context(), wire.ProviderRequest{Request: request, API: tc.api})
				if err != nil {
					t.Fatal(err)
				}
				return wire.JSON(plan.Body)
			}
			if got := encode(); !strings.Contains(got, tc.sent) || !strings.Contains(got, "Saved answer.") ||
				!strings.Contains(got, "[9007199254740993,-9223372036854775808]") {
				t.Fatalf("saved model history is missing from the resumed request: %s", got)
			}
			request.ModelRef += "-other"
			if got := encode(); strings.Contains(got, tc.sent) || !strings.Contains(got, "Saved answer.") ||
				!strings.Contains(got, "[9007199254740993,-9223372036854775808]") {
				t.Fatalf("the model switch did not preserve only portable history: %s", got)
			}
			exported, err := store.Checkpoint(id)
			if err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(exported)
			if err != nil {
				t.Fatal(err)
			}
			var checked checkpointWire
			if err := json.Unmarshal(data, &checked); err != nil {
				t.Fatal(err)
			}
			var assistant struct{ Content []wire.Object }
			if err := wire.UnmarshalExact(checked.Events[0].Payload, &assistant); err != nil {
				t.Fatal(err)
			}
			want := wire.JSON(wire.ParseExact([]byte("{" + metadata + tc.portable[1:])))
			if got := wire.JSON(assistant.Content[0]); got != want {
				t.Fatalf("exported block %s, want %s", got, want)
			}
		})
	}
}

func TestCheckpointRetainsTextAttachmentMatchingPrompt(t *testing.T) {
	const prompt = "Repeat the reference note."
	const bare = `{"type":"text","text":"Repeat the reference note."}`
	const named = `{"type":"text","text":"Repeat the reference note.","title":"notes.txt","fixture_index":9007199254740993}`
	for _, fixture := range []struct {
		name, blocks, saved, title string
	}{
		{"native plain text", bare, bare, ""},
		{"native named text", named, named, "notes.txt"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			document := fmt.Sprintf(`{"format":"ada-checkpoint","version":%d,"session":{"id":"s_saved","head":"e_prompt"},"events":[{"id":"e_prompt","kind":"user","payload":{"text":%q,"blocks":[%s],"counter":9007199254740993}}]}`,
				checkpointVersion, prompt, fixture.blocks)
			store, err := OpenStore(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			var incoming Checkpoint
			if err := json.Unmarshal([]byte(document), &incoming); err != nil {
				t.Fatal(err)
			}
			sid, err := store.Import(t.Context(), incoming)
			if err != nil {
				t.Fatal(err)
			}
			events, err := store.Events(sid, true)
			if err != nil {
				t.Fatal(err)
			}
			messages := history(events)
			if len(messages) != 1 || len(messages[0].Content) != 2 {
				t.Fatalf("resumed history dropped the attachment: %+v", messages)
			}
			if blocks := messages[0].Content; blocks[0].Text != prompt || blocks[1].Text != prompt || blocks[1].Title != fixture.title {
				t.Fatalf("resumed prompt and attachment: %+v", blocks)
			}
			checkpoint, err := store.Checkpoint(sid)
			if err != nil {
				t.Fatal(err)
			}
			data, err := checkpoint.MarshalJSON()
			if err != nil {
				t.Fatal(err)
			}
			var exported checkpointWire
			if err := json.Unmarshal(data, &exported); err != nil {
				t.Fatal(err)
			}
			payload := wire.ParseExact(exported.Events[0].Payload)
			blocks := wire.Arr(payload["blocks"])
			want := wire.JSON(wire.ParseExact([]byte(fixture.saved)))
			if len(blocks) != 1 || wire.JSON(blocks[0]) != want {
				t.Fatalf("exported attachments = %s, want [%s]", wire.JSON(blocks), want)
			}
			if wire.JSON(payload["counter"]) != "9007199254740993" {
				t.Fatalf("exported prompt metadata changed: %s", wire.JSON(payload))
			}
		})
	}
}

func TestCheckpointKeepsPromptTextSeparateFromAttachments(t *testing.T) {
	k, _ := mockKernel(t, "{\"text\":\"First reply.\"}\n{\"text\":\"Second reply.\"}\n")
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	data, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAIAAAACCAYAAABytg0kAAAAEUlEQVR4nGP4z8DwH4QZYAwAR8oH+WdZbrcAAAAASUVORK5CYII=")
	if err != nil {
		t.Fatal(err)
	}
	image, err := Image(data)
	if err != nil {
		t.Fatal(err)
	}
	const newText = "A caption for the image."
	for _, caption := range []string{newText, ""} {
		if _, err := k.Prompt(t.Context(), session.ID, Prompt{Text: caption, Blocks: []wire.Block{image}}); err != nil {
			t.Fatal(err)
		}
	}
	cp, err := k.Store.Checkpoint(session.ID)
	if err != nil {
		t.Fatal(err)
	}
	exported, err := json.Marshal(cp)
	if err != nil {
		t.Fatal(err)
	}
	var decoded checkpointWire
	if err := json.Unmarshal(exported, &decoded); err != nil {
		t.Fatal(err)
	}
	for _, version := range []struct {
		name   string
		events []Event
	}{{"stored", cp.Session.Events}, {"exported", decoded.Events}} {
		t.Run(version.name, func(t *testing.T) {
			var captions []string
			for _, event := range version.events {
				if event.Kind != "user" {
					continue
				}
				var payload struct {
					Text   string
					Blocks []wire.Block
				}
				if err := json.Unmarshal(event.Payload, &payload); err != nil {
					t.Fatal(err)
				}
				captions = append(captions, payload.Text)
				if len(payload.Blocks) != 1 || wire.JSON(payload.Blocks[0]) != wire.JSON(image) {
					t.Fatalf("stored attachments for %q: %s", payload.Text, wire.JSON(payload.Blocks))
				}
				want := []wire.Block{image}
				if payload.Text != "" {
					want = []wire.Block{{Type: "text", Text: payload.Text}, image}
				}
				if got := wire.JSON(promptBlocks(wire.Parse(string(event.Payload)))); got != wire.JSON(want) {
					t.Fatalf("resumed blocks for %q: %s", payload.Text, got)
				}
			}
			if !slices.Equal(captions, []string{newText, ""}) {
				t.Fatalf("unexpected prompts: %q", captions)
			}
		})
	}
}

func TestCheckpointPrefixExportsLatestSessionAndItsDescendantsInOrder(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenStore(filepath.Join(dir, "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const older = "s_archive_00000000"
	const root = "s_archive_ffffffff"
	const child = "s_child_ffffffff"
	const grandchild = "s_grandchild"
	const sibling = "s_child_00000000"
	for _, session := range []Session{
		{ID: older, CWD: dir, Created: 2},
		{ID: root, CWD: dir, Created: 1},
		{ID: child, CWD: dir, Created: 3, ParentSession: root},
		{ID: sibling, CWD: dir, Created: 4, ParentSession: root},
		{ID: grandchild, CWD: dir, Created: 5, ParentSession: child},
	} {
		if _, err := store.insertSession(t.Context(), store.db, session, false); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Append(t.Context(), session.ID, "user", wire.Object{"text": session.ID}, 0, 0, false); err != nil {
			t.Fatal(err)
		}
	}
	cp, err := store.Checkpoint("s_archive_")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, node := range append([]CheckpointSession{cp.Session}, cp.Children...) {
		ids = append(ids, node.Session.ID)
		if len(node.Events) != 1 || node.Events[0].ID != node.Session.Head || node.Events[0].Session != node.Session.ID {
			t.Fatalf("incomplete checkpoint history for %s: %v", node.Session.ID, node.Events)
		}
	}
	if want := []string{root, sibling, child, grandchild}; !slices.Equal(ids, want) {
		t.Fatalf("checkpoint order = %v, want %v", ids, want)
	}
}

func TestPortableCheckpointImportDatesAndChildTree(t *testing.T) {
	store, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const rootID, childID, eventID = "s_root", "s_child", "e_reply"
	original := time.Date(2023, time.November, 14, 0, 0, 0, 0, time.UTC).UnixNano()
	cp := Checkpoint{
		Format:  checkpointFormat,
		Version: checkpointVersion,
		Session: CheckpointSession{Session: Session{ID: rootID, Created: original}},
		Children: []CheckpointSession{{
			Session: Session{ID: childID, Created: original, ParentSession: rootID, Head: eventID, Agent: "子代理", Title: "旁支\n详情"},
			Events:  []Event{{ID: eventID, Time: original + 1, Kind: "assistant", Payload: json.RawMessage(`{"content":[{"type":"text","text":"Saved reply"}]}`)}},
		}},
	}
	start := time.Now().UnixNano()
	if _, err := store.Import(t.Context(), cp); err != nil {
		t.Fatal(err)
	}
	stop := time.Now().UnixNano()
	exported, err := store.Checkpoint(rootID)
	if err != nil {
		t.Fatal(err)
	}
	if len(exported.Children) != 1 {
		t.Fatalf("checkpoint children: %+v", exported.Children)
	}
	for _, record := range []CheckpointSession{exported.Session, exported.Children[0]} {
		if created := record.Session.Created; created < start || created > stop {
			t.Fatalf("session %s creation time %d is outside the import interval", record.Session.ID, created)
		}
	}
	if events := exported.Children[0].Events; len(events) != 1 || events[0].Time != original+1 {
		t.Fatalf("import changed the stored event time: %+v", events)
	}
	tree, err := store.Tree(exported.Session.Session)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(tree, "  s_child  子代理   +1 events  旁支\n") {
		t.Fatalf("child row has unexpected column padding: %s", tree)
	}
}

func TestCheckpointExportsParentsBeforeChildrenWithEqualTimestamps(t *testing.T) {
	store, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const sid, prompt, reply, summary = "s_old", "e_z_prompt", "e_b_reply", "e_a_summary"
	cp := Checkpoint{
		Format: checkpointFormat, Version: checkpointVersion,
		Session: CheckpointSession{
			Session: Session{ID: sid, Head: summary},
			Events: []Event{
				{ID: prompt, Kind: "user", Payload: json.RawMessage(`{"text":"Earlier request"}`)},
				{ID: reply, Parent: prompt, Kind: "assistant", Payload: json.RawMessage(`{"content":[{"type":"text","text":"Earlier reply"}]}`)},
				{ID: summary, Parent: reply, Kind: "compaction", Payload: json.RawMessage(`{"summary":"Archived summary"}`)},
			},
		},
	}
	if _, err := store.Import(t.Context(), cp); err != nil {
		t.Fatal(err)
	}
	exported, err := store.Checkpoint(sid)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(exported)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Checkpoint
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, event := range decoded.Session.Events {
		ids = append(ids, event.ID)
	}
	if want := []string{prompt, reply, summary}; !slices.Equal(ids, want) {
		t.Fatalf("exported events %v, want %v", ids, want)
	}
}
