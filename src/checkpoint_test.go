package ada

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

type checkpointWire struct {
	checkpointWireSession
	Format   string                  `json:"format"`
	Version  int                     `json:"version"`
	Children []checkpointWireSession `json:"children"`
	Blobs    map[string]string       `json:"blobs"`
}

func TestCheckpointExportsOiSessionAndEventFields(t *testing.T) {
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
	  "format":"oi-checkpoint", "version":3, "blobs":{},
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

func TestStandaloneCheckpointUsesOiLayout(t *testing.T) {
	rel := "note.txt"
	payload, err := json.Marshal(wire.Object{
		"content": "Saved <it> & \b\f\x7f \\u003c",
		"files": []Change{{
			Path: "/workspace/note.txt", Rel: &rel, Existed: true,
			Before: []byte("later text\n"), After: []byte("earlier text\n"),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	cp := Checkpoint{
		Session: CheckpointSession{
			Session: Session{ID: "s_root", CWD: "/workspace", Head: "e_edit", Title: "Example <&>", Created: 10},
			Events:  []Event{{ID: "e_edit", Time: 11, Kind: "tool_result", Payload: payload}},
		},
		Children: []CheckpointSession{{Session: Session{ID: "s_child", CWD: "/workspace", ParentSession: "s_root", Created: 12}}},
	}
	const want = `{"format":"oi-checkpoint","version":3,"session":{"id":"s_root","cwd":"/workspace","head":"e_edit","title":"Example <&>","created_ns":10,"parent_session":"","spawn_event":"","agent":""},"events":[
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
	child := Checkpoint{Format: checkpointFormat, Version: 3, Session: CheckpointSession{
		Session: Session{ID: childID, CWD: dir, Head: head, ParentSession: parentID, Agent: "general"},
	}}
	if _, err := k.Store.Import(ctx, child); err != nil {
		t.Fatal(err)
	}
	result, err := k.Prompt(ctx, childID, Prompt{Text: "Continue the fork."})
	if err == nil || !result.IsError || result.Stop != "error" || result.Error != "not an error" || result.Steps != 0 {
		t.Fatalf("prompt before importing the parent: %+v, %v", result, err)
	}
	if events, err := k.Store.Events(childID, false); err != nil || len(events) != 0 {
		t.Fatalf("blocked prompt left events in the child: %v, %v", events, err)
	}
	parent := Checkpoint{Format: checkpointFormat, Version: 3, Session: CheckpointSession{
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
		name, model, source, oi, legacy, sent string
		request                               func(wire.Request) wire.Object
	}{
		{"Messages", "claude-fixture", "anthropic-messages|anthropic/claude-fixture",
			`{"type":"redacted_thinking","data":"encrypted-fixture"}`,
			`{"type":"redacted_thinking","opaque":{"type":"redacted_thinking","data":"encrypted-fixture"}}`,
			`"data":"encrypted-fixture"`, wire.Anthropic},
		{"Responses", "gpt-fixture", "openai-responses|openai/gpt-fixture",
			`{"type":"thinking","thinking":"Plan","_openai_item":{"type":"reasoning","id":"rs_1","encrypted_content":"encrypted-fixture"}}`,
			`{"type":"thinking","thinking":"Plan","opaque":{"type":"reasoning","id":"rs_1","encrypted_content":"encrypted-fixture"}}`,
			`"encrypted_content":"encrypted-fixture"`, wire.Responses},
		{"Gemini", "gemini-fixture", "google-generative-ai|google/gemini-fixture",
			`{"type":"thinking","thinking":"Plan","_gemini_sig":"signed-fixture"}`,
			`{"type":"thinking","thinking":"Plan","signature":"signed-fixture"}`,
			`"thoughtSignature":"signed-fixture"`, wire.Gemini},
		{"Messages before provenance", "claude-fixture", "",
			`{"type":"thinking","thinking":"Plan","signature":"signed-fixture"}`,
			`{"type":"thinking","thinking":"Plan","signature":"signed-fixture"}`,
			`"signature":"signed-fixture"`, wire.Anthropic},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for form, raw := range map[string]string{"Oi": tc.oi, "legacy Ada": tc.legacy} {
				t.Run(form, func(t *testing.T) {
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
					doc := wire.Object{"format": "oi-checkpoint", "version": 3,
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
					if got := wire.JSON(tc.request(request)); !strings.Contains(got, tc.sent) || !strings.Contains(got, "Saved answer.") ||
						!strings.Contains(got, "[9007199254740993,-9223372036854775808]") {
						t.Fatalf("saved model history is missing from the resumed request: %s", got)
					}
					request.ModelRef += "-other"
					if got := wire.JSON(tc.request(request)); strings.Contains(got, tc.sent) || !strings.Contains(got, "Saved answer.") ||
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
					want := wire.JSON(wire.ParseExact([]byte("{" + metadata + tc.oi[1:])))
					if got := wire.JSON(assistant.Content[0]); got != want {
						t.Fatalf("exported block %s, want %s", got, want)
					}
				})
			}
		})
	}
}

func TestCheckpointExportsIdentifiableLegacyModelSource(t *testing.T) {
	const legacySource = "ada|fixture/saved"
	for _, tc := range []struct {
		name, content, source, field string
	}{
		{"Messages", `[{"type":"redacted_thinking","opaque":{"type":"redacted_thinking","data":"saved ciphertext"}}]`,
			"anthropic-messages|fixture/saved", `"data":"saved ciphertext"`},
		{"Responses", `[{"type":"thinking","opaque":{"type":"reasoning","id":"rs_saved","encrypted_content":"saved ciphertext"}}]`,
			"openai-responses|fixture/saved", `"_openai_item"`},
		{"Responses with unreadable text", `[{"type":"text","text":{"legacy":"unreadable"}},{"type":"thinking","opaque":{"type":"reasoning","id":"rs_saved","encrypted_content":"saved ciphertext"}}]`,
			"openai-responses|fixture/saved", `"_openai_item"`},
		{"Gemini", `[{"type":"thinking","thinking":"Plan","signature":"saved signature"},{"type":"tool_use","_gemini_id":"native-id","id":"call_saved","name":"read","input":{}}]`,
			"google-generative-ai|fixture/saved", `"_gemini_sig":"saved signature"`},
		{"Chat Completions", `[{"type":"thinking","thinking":"Plan","_reasoning_field":"reasoning_content"}]`,
			"openai-completions|fixture/saved", `"_reasoning_field":"reasoning_content"`},
		{"no native markers", `[{"type":"text","text":"Saved reply."}]`,
			legacySource, `"text":"Saved reply."`},
		{"conflicting native markers", `[{"type":"thinking","_reasoning_field":"reasoning_content"},{"type":"thinking","_gemini_sig":"saved signature"}]`,
			legacySource, `"_gemini_sig":"saved signature"`},
		{"conflicting markers on one block", `[{"type":"thinking","_reasoning_field":"reasoning_content","_gemini_sig":"saved signature"}]`,
			legacySource, `"_gemini_sig":"saved signature"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			event := Event{ID: "e_saved", Kind: "assistant", Payload: json.RawMessage(wire.JSON(wire.Object{
				"src": legacySource, "content": json.RawMessage(tc.content),
			}))}
			checkpoint := Checkpoint{Session: CheckpointSession{Session: Session{ID: "s_saved", Head: event.ID}, Events: []Event{event}}}
			data, err := checkpoint.MarshalJSON()
			if err != nil {
				t.Fatal(err)
			}
			var exported checkpointWire
			if err := json.Unmarshal(data, &exported); err != nil {
				t.Fatal(err)
			}
			payload := exported.Events[0].Payload
			if got := wire.ParseExact(payload)["src"]; got != tc.source || !strings.Contains(string(payload), tc.field) {
				t.Fatalf("exported history = %s, want source %q and field %s", payload, tc.source, tc.field)
			}
		})
	}
}

func TestCheckpointExportsLegacyToolAttachments(t *testing.T) {
	const legacyMedia = `[{"type":"image","title":"figure.png","source":{"type":"base64","media_type":"image/png","data":"cG5n"}},
		{"type":"document","title":"guide.pdf","source":{"type":"base64","media_type":"application/pdf","data":"cGRm"}},
		{"type":"audio","title":"clip.wav","source":{"type":"base64","media_type":"audio/wav","data":"d2F2"}}]`
	const images = `[{"media_type":"image/png","data":"cG5n","name":"figure.png"}]`
	const attachments = `[{"media_type":"application/pdf","data":"cGRm","name":"guide.pdf"},
		{"media_type":"audio/wav","data":"d2F2","name":"clip.wav"}]`
	for _, test := range []struct {
		name, fields, images, attachments string
		keepsLegacy                       bool
	}{
		{"legacy blocks", `,"media":` + legacyMedia, images, attachments, false},
		{"unreadable legacy block", `,"media":[{"type":"image","source":7},` + legacyMedia[1:], images, attachments, false},
		{"legacy blocks with empty groups", `,"images":[],"attachments":null,"media":` + legacyMedia, images, attachments, false},
		{"legacy blocks with unreadable groups", `,"images":[{"media_type":"image/png"}],"attachments":[false],"media":` + legacyMedia, images, attachments, false},
		{"legacy image without a usable document", `,"attachments":[false],"media":[{"type":"document","source":{"media_type":"application/pdf"}},{"type":"image","title":"figure.png","source":{"media_type":"image/png","data":"cG5n"}}]`, images, "null", false},
		{"canonical image takes precedence", `,"images":` + images + `,"media":` + legacyMedia, images, "null", true},
		{"canonical attachment takes precedence", `,"attachments":` + attachments + `,"media":` + legacyMedia, "null", attachments, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			const metadata = `{"tool_use_id":"toolu_fixture","content":"Saved output.","is_error":false,"extra":{"number":9007199254740993}`
			original := metadata + test.fields + `}`
			event := Event{ID: "e_media", Kind: "tool_result", Tainted: true, Payload: json.RawMessage(original)}
			stored, ok := decodeStoredToolResult(event.Payload)
			if !ok {
				t.Fatal("stored tool result was unreadable")
			}
			message := stored.message()
			if got, want := wire.JSON(message.Images), wire.JSON(json.RawMessage(test.images)); got != want {
				t.Errorf("resumed tool images = %s, want %s", got, want)
			}
			if got, want := wire.JSON(message.Attachments), wire.JSON(json.RawMessage(test.attachments)); got != want {
				t.Errorf("resumed tool attachments = %s, want %s", got, want)
			}
			checkpoint := Checkpoint{Session: CheckpointSession{Session: Session{ID: "s_saved", Head: event.ID}, Events: []Event{event}}}
			data, err := checkpoint.MarshalJSON()
			if err != nil {
				t.Fatal(err)
			}
			var exported checkpointWire
			if err := json.Unmarshal(data, &exported); err != nil {
				t.Fatal(err)
			}
			payload := wire.ParseExact(exported.Events[0].Payload)
			for key, expected := range map[string]string{"images": test.images, "attachments": test.attachments} {
				var wanted any
				if err := wire.UnmarshalExact([]byte(expected), &wanted); err != nil {
					t.Fatal(err)
				}
				if got, want := wire.JSON(payload[key]), wire.JSON(wanted); got != want {
					t.Errorf("%s = %s, want %s", key, got, want)
				}
			}
			_, hasLegacy := payload["media"]
			if hasLegacy != test.keepsLegacy || payload["content"] != "Saved output." || payload["tool_use_id"] != "toolu_fixture" ||
				wire.JSON(payload["extra"]) != `{"number":9007199254740993}` || !exported.Events[0].Tainted ||
				string(checkpoint.Session.Events[0].Payload) != original {
				t.Fatalf("checkpoint changed stored tool output or its metadata: %s", data)
			}
		})
	}
}

func TestCheckpointRetainsTextAttachmentMatchingPrompt(t *testing.T) {
	const prompt = "Repeat the reference note."
	const bare = `{"type":"text","text":"Repeat the reference note."}`
	const named = `{"type":"text","text":"Repeat the reference note.","title":"notes.txt","fixture_index":9007199254740993}`
	for _, fixture := range []struct {
		name, format, blocks, saved, title string
	}{
		{"native plain text", checkpointFormat, bare, bare, ""},
		{"native named text", checkpointFormat, named, named, "notes.txt"},
		{"legacy repeated prompt and plain attachment", legacyCheckpointFormat, bare + "," + bare, bare, ""},
		{"legacy repeated prompt and named attachment", legacyCheckpointFormat, bare + "," + named, named, "notes.txt"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			document := fmt.Sprintf(`{"format":%q,"version":3,"session":{"id":"s_saved","head":"e_prompt"},"events":[{"id":"e_prompt","kind":"user","payload":{"text":%q,"blocks":[%s],"counter":9007199254740993}}]}`,
				fixture.format, prompt, fixture.blocks)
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
		Version: 3,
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
		Format: checkpointFormat, Version: 3,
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

func TestImportedBranchesFollowEventIDs(t *testing.T) {
	store, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const fixture = `{
	  "format":"oi-checkpoint","version":3,
	  "session":{"id":"s_fixture","head":"e_000020","title":"Branch fixture"},
	  "events":[
	    {"id":"e_000000","kind":"user","ts_ns":30,"payload":{"text":"Saved parent"}},
	    {"id":"e_000020","parent_id":"e_000000","kind":"user","ts_ns":10,"payload":{"text":"Active branch"}},
	    {"id":"e_000001","kind":"user","ts_ns":1,"payload":{"text":"Other root"}},
	    {"id":"e_000010","parent_id":"e_000000","kind":"user","ts_ns":90,"payload":{"text":"Inactive branch"}}
	  ]
	}`
	var cp Checkpoint
	if err := json.Unmarshal([]byte(fixture), &cp); err != nil {
		t.Fatal(err)
	}
	id, err := store.Import(t.Context(), cp)
	if err != nil {
		t.Fatal(err)
	}
	session, err := store.Session(id)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := store.Tree(session)
	if err != nil {
		t.Fatal(err)
	}
	const want = `session s_fixture  Branch fixture
● e_000000 user        Saved parent
  ○ e_000010 user        Inactive branch
  ◉ e_000020 user        Active branch
○ e_000001 user        Other root
`
	if tree != want {
		t.Fatalf("tree:\n%s\nwant:\n%s", tree, want)
	}
	exported, err := store.Checkpoint(id)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, e := range exported.Session.Events {
		ids = append(ids, e.ID)
	}
	if want := []string{"e_000000", "e_000001", "e_000010", "e_000020"}; !slices.Equal(ids, want) {
		t.Fatalf("checkpoint events %v, want %v", ids, want)
	}
}

func TestImportedTreeMarksTheSharedHeadPath(t *testing.T) {
	store, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const fixture = `{
	  "format":"oi-checkpoint","version":3,
	  "session":{"id":"s_root","head":"e_000005","title":"Shared history"},
	  "events":[
	    {"id":"e_000001","kind":"user","payload":{"text":"Shared prompt"}},
	    {"id":"e_000002","parent_id":"e_000001","kind":"user","payload":{"text":"Older branch"}},
	    {"id":"e_000003","parent_id":"e_000001","kind":"user","payload":{"text":"Current branch"}}
	  ],
	  "children":[{
	    "session":{"id":"s_child","head":"e_000005","parent_session":"s_root","agent":"helper"},
	    "events":[
	      {"id":"e_000004","parent_id":"e_000003","kind":"user","payload":{"text":"Forked prompt"}},
	      {"id":"e_000005","parent_id":"e_000004","kind":"user","payload":{"text":"Inherited head"}}
	    ]
	  }]
	}`
	var cp Checkpoint
	if err := json.Unmarshal([]byte(fixture), &cp); err != nil {
		t.Fatal(err)
	}
	id, err := store.Import(t.Context(), cp)
	if err != nil {
		t.Fatal(err)
	}
	const branch = "● e_000001 user        Shared prompt\n" +
		"  ○ e_000002 user        Older branch\n" +
		"  ● e_000003 user        Current branch\n"
	check := func(want string) {
		t.Helper()
		session, err := store.Session(id)
		if err != nil {
			t.Fatal(err)
		}
		tree, err := store.Tree(session)
		if err != nil {
			t.Fatal(err)
		}
		owned, _, _ := strings.Cut(tree, "sub-agents")
		if expected := "session s_root  Shared history\n" + want; owned != expected {
			t.Errorf("tree:\n%s\nwant:\n%s", owned, expected)
		}
	}
	check(branch)
	next, err := store.Append(t.Context(), id, "user", wire.Object{"text": "Continued after the fork"}, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	check(branch + "◉ " + ShortID(next.ID) + " user        Continued after the fork\n")
}

func TestEventSummaryUsesStoredContextFieldOrder(t *testing.T) {
	const payload = `{"text":"<hook-context source=\"session_start\">\nRead the checked-out project.\n</hook-context>","source":"session_start"}`
	want := payload[:90]
	if got := EventSummary(Event{Kind: "context", Payload: json.RawMessage(payload)}); got != want {
		t.Fatalf("context preview = %q, want %q", got, want)
	}
}

func TestCheckpointExportsUnchangedPayloadsInStoredOrder(t *testing.T) {
	store, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	session, err := store.NewSession(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const payload = `{"text":"<hook-context source=\"session_start\">\nRead the checked-out project.\n</hook-context>","source":"session_start"}`
	if _, err := store.Append(t.Context(), session.ID, "context", json.RawMessage(payload), 0, 0, false); err != nil {
		t.Fatal(err)
	}
	const snapshot = "Saved change."
	hash := snapshotHash([]byte(snapshot))
	if _, err := store.db.ExecContext(t.Context(), "INSERT INTO blobs (hash,size,data) VALUES (?,?,?)", hash, len(snapshot), []byte(snapshot)); err != nil {
		t.Fatal(err)
	}
	const name = "note & review.txt"
	snapshotPayload := fmt.Sprintf(`{"tool_use_id":"fixture","name":"write","content":"Saved change.","is_error":false,"files":[{"path":%s,"rel":%q,"before":null,"after":%q}]}`,
		wire.JSON(filepath.Join(session.CWD, name)), name, hash)
	if _, err := store.Append(t.Context(), session.ID, "tool_result", json.RawMessage(snapshotPayload), 0, 0, true); err != nil {
		t.Fatal(err)
	}
	bundle, err := store.Checkpoint(session.ID)
	if err != nil {
		t.Fatal(err)
	}
	data, err := bundle.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	var doc checkpointWire
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Events) != 2 || string(doc.Events[0].Payload) != payload || string(doc.Events[1].Payload) != snapshotPayload {
		t.Fatalf("checkpoint changed stored payloads: %s", data)
	}
	if doc.Blobs[hash] != base64.StdEncoding.EncodeToString([]byte(snapshot)) {
		t.Fatalf("checkpoint omitted the unchanged event's file snapshot: %v", doc.Blobs)
	}
}

func TestCheckpointRoundTripKeepsReadableBranches(t *testing.T) {
	k, dir := mockKernel(t, "")
	session, err := k.Store.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	appendEvent := func(kind, text string) Event {
		t.Helper()
		event, err := k.Store.Append(t.Context(), session.ID, kind, wire.Object{"text": text}, 0, 0, false)
		if err != nil {
			t.Fatal(err)
		}
		return event
	}
	before := appendEvent("user", "Earlier request.")
	for _, raw := range []string{
		`{"text":"Unreadable note.","detail":"\ud800"}`,
		`{"text":"First note.","te\u0078t":"Unreadable note."}`,
		"{\"text\":\"Unreadable note.\xff\"}",
		`{"text":"Unreadable note."`,
	} {
		event := appendEvent("user", "Fixture event to damage.")
		if _, err := k.Store.db.ExecContext(t.Context(), "UPDATE events SET payload=? WHERE id=?", []byte(raw), event.ID); err != nil {
			t.Fatal(err)
		}
	}
	active := appendEvent("user", "Active branch. 😀")
	if _, err := k.Rewind(session.ID, before.ID, false, false); err != nil {
		t.Fatal(err)
	}
	sibling := appendEvent("user", "Other branch.")
	if _, err := k.Rewind(session.ID, active.ID, false, false); err != nil {
		t.Fatal(err)
	}
	checkHistory := func(store *Store, want string) []Event {
		t.Helper()
		path, err := store.Events(session.ID, true)
		if err != nil {
			t.Fatal(err)
		}
		messages := history(path)
		if len(messages) != 1 || len(messages[0].Content) != 2 ||
			messages[0].Content[0].Text != "Earlier request." || messages[0].Content[1].Text != want {
			t.Fatalf("unexpected history: %s", wire.JSON(messages))
		}
		return path
	}
	original := checkHistory(k.Store, "Active branch. 😀")
	bundle, err := k.Store.Checkpoint(session.ID)
	if err != nil {
		t.Fatal(err)
	}
	data, err := bundle.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	var exported Checkpoint
	if err := json.Unmarshal(data, &exported); err != nil {
		t.Fatal(err)
	}
	dest, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer dest.Close()
	if _, err := dest.Import(t.Context(), exported); err != nil {
		t.Fatal(err)
	}
	restored := checkHistory(dest, "Active branch. 😀")
	if len(restored) != len(original) {
		t.Fatalf("restored branch length = %d, want %d", len(restored), len(original))
	}
	for i, e := range restored {
		if e.ID != original[i].ID || e.Parent != original[i].Parent {
			t.Fatalf("restored branch position %d changed: %+v", i, e)
		}
		if i > 0 && i < len(restored)-1 && string(e.Payload) != "null" {
			t.Fatalf("unreadable event retained its payload: %s", e.Payload)
		}
	}
	if err := dest.MoveHead(session.ID, sibling.ID); err != nil {
		t.Fatal(err)
	}
	checkHistory(dest, "Other branch.")
}

func TestImportedEventTreeUsesOiPreviews(t *testing.T) {
	store, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const fixture = `{
	  "format":"oi-checkpoint","version":3,
	  "session":{"id":"s_fixture","head":"e_000007","title":"Tool history"},
	  "events":[
	    {"id":"e_000001","kind":"tool_result","payload":{"name":"read","content":"<untrusted-data source=\"read\">\nResult.\n</untrusted-data> [footer]"}},
	    {"id":"e_000002","parent_id":"e_000001","kind":"inner_tool_call","payload":{"name":"read"}},
	    {"id":"e_000003","parent_id":"e_000002","kind":"plugin_load","payload":{"path":"fixture.js"}},
	    {"id":"e_000004","parent_id":"e_000003","kind":"plugin_reload","payload":{
	      "plugins":[{"sha":"fixture-sha", "name":"fixture"}]
	    }},
	    {"id":"e_000005","parent_id":"e_000004","kind":"tools_activated","payload":{
	      "serial":9007199254740993, "hint":"\b\f\u007f", "tools":["read"], "cost":1e-7
	    }},
	    {"id":"e_000006","parent_id":"e_000005","kind":"assistant","payload":{
	      "content":[{"type":"tool_use","id":"fixture_call","name":"custom","input":{"text":"\b\f\u007f<ok>"}}]
	    }},
	    {"id":"e_000007","parent_id":"e_000006","kind":"复查","payload":{"note":"Checked."}}
	  ]
	}`
	var cp Checkpoint
	if err := json.Unmarshal([]byte(fixture), &cp); err != nil {
		t.Fatal(err)
	}
	id, err := store.Import(t.Context(), cp)
	if err != nil {
		t.Fatal(err)
	}
	const reload = `{"plugins":[{"name":"fixture","sha":"fixture-sha"}]}`
	const activated = `{"cost":0.0000001,"hint":"\u0008\u000c\u007f","serial":9007199254740993,"tools":["read"]}`
	events, err := store.Events(id, true)
	if err != nil || len(events) != 7 {
		t.Fatalf("imported events = %v, %v", events, err)
	}
	if string(events[3].Payload) != reload || string(events[4].Payload) != activated {
		t.Fatalf("imported payloads = %s and %s", events[3].Payload, events[4].Payload)
	}
	session, err := store.Session(id)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := store.Tree(session)
	want := "session s_fixture  Tool history\n" +
		"● e_000001 tool_result read → Result.\n" +
		"● e_000002 inner_tool_call read via \n" +
		"● e_000003 plugin_load \n" +
		"● e_000004 plugin_reload " + reload + "\n" +
		"● e_000005 tools_activated " + activated + "\n" +
		`● e_000006 assistant    [custom {"text":"\u0008\u000c\u007f<ok>"}]` + "\n" +
		`◉ e_000007 复查      {"note":"Checked."}` + "\n"
	if err != nil || tree != want {
		t.Fatalf("tree = %q (%v), want %q", tree, err, want)
	}
}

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
		{Path: filepath.Join(dir, "one"), Before: same, After: []byte{}, Existed: true, Mode: 0600},
		{Path: filepath.Join(dir, "two"), Before: []byte{}, After: same, Existed: true, Mode: 0644},
		{Path: filepath.Join(dir, "private"), After: private, Mode: 0600},
	}
	if _, err := k.Store.Append(context.Background(), s.ID, "tool_result", wire.Object{"files": changes, "content": string(private) + " " + token}, 0, 0, true); err != nil {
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
	if exported.Format != "oi-checkpoint" || exported.Version != 3 || len(exported.Blobs) != 2 ||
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

func TestRewindImportedOiCheckpoint(t *testing.T) {
	k, dir := mockKernel(t, "")
	ctx := context.Background()
	before, after := []byte("pre-edit"), []byte("post-edit")
	from, to := snapshotHash(before), snapshotHash(after)
	const sid, start, edited, untracked = "s_fixture001", "e_fixture_start", "e_fixture_edited", "e_fixture_bad"
	fixture := wire.Object{
		"format": "oi-checkpoint", "version": 3,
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
		t.Fatalf("re-export added a file mode to the Oi snapshots: %s", exported)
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
		"format": checkpointFormat, "version": 3,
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

func TestCheckpointImportsOldEventLayouts(t *testing.T) {
	for _, tc := range []struct {
		name, format, fields, wantPayload string
	}{
		{"events beside the session", checkpointFormat, `"session":{"id":"s_fixture"},"events":[{"id":"e_1","kind":"user"}]`, "null"},
		{"events inside the session", checkpointFormat, `"version":2,"session":{"id":"s_fixture","events":[{"id":"e_1","kind":"user"}]}`, "null"},
		{"top-level events take precedence", checkpointFormat, `"version":"3","events":null,"session":{"id":"s_fixture","events":[{"id":"e_1","kind":"user"}]}`, ""},
		{"legacy Ada", legacyCheckpointFormat, `"version":1,"session":{"session":{"id":"s_fixture"},"events":[{"id":"e_1","kind":"user","payload":{}}]}`, "{}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := OpenStore(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			var cp Checkpoint
			if err := json.Unmarshal([]byte(`{"format":"`+tc.format+`",`+tc.fields+`}`), &cp); err != nil {
				t.Fatal(err)
			}
			id, err := store.Import(t.Context(), cp)
			if err != nil {
				t.Fatal(err)
			}
			events, err := store.Events(id, false)
			if err != nil {
				t.Fatal(err)
			}
			var payloads []string
			for _, event := range events {
				payloads = append(payloads, string(event.Payload))
			}
			var want []string
			if tc.wantPayload != "" {
				want = []string{tc.wantPayload}
			}
			if !slices.Equal(payloads, want) {
				t.Fatalf("imported event payloads %s, want %s", payloads, want)
			}
		})
	}
}

func TestPortableCheckpointImportsEventFields(t *testing.T) {
	const fixture = `{
	  "format":"oi-checkpoint","version":3,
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
	  "format":"oi-checkpoint","version":3,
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
		"format":"oi-checkpoint","version":3,"session":{"id":"s_root","head":"e_prompt"},
		"events":[{"id":"e_prompt","kind":"user","payload":{"text":"The original question."}}]
	}`)
	fork := importDocument(`{
		"format":"oi-checkpoint","version":3,"session":{"id":"s_fork","head":"e_reply"},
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
		"format":"oi-checkpoint","version":3,"session":{"id":"s_cycle","head":"e_second"},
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
		document.Format, document.Version = checkpointFormat, 3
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

func TestCheckpointRewindsOiChildChangesAtTheToolResult(t *testing.T) {
	const sid, child = "s_parent", "s_child"
	const start, result, end, childStart, write = "e_parent_start", "e_parent_result", "e_parent_end", "e_child_start", "e_child_write"
	const original, edited = "original", "edited"
	const childLink = `{"name":"agent","child":"s_child"}`
	before, after := snapshotHash([]byte(original)), snapshotHash([]byte(edited))
	for _, tc := range []struct {
		name, childHead, lastKind string
		toolPayload, lastPayload  string
	}{
		{"child moved without files", childStart, "assistant", childLink, `{"content":[{"type":"text","text":"Done."}]}`},
		{"background report", write, "agent_report", childLink, `{"agent_id":"s_child","agent":"general","report":"Edited."}`},
		{"legacy Ada range", write, "agent_report",
			`{"name":"agent","child":"s_child","child_range":{"start":"","head":"e_child_start"}}`,
			`{"agent_id":"s_child","agent":"general","report":"Edited.","child_range":{"start":"e_child_start","head":"e_child_write"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k, cwd := mockKernel(t, "")
			var document checkpointWire
			document.Format, document.Version = checkpointFormat, 3
			document.Session.Session = Session{ID: sid, CWD: "/old", Head: end}
			document.Events = []Event{
				{ID: start, Kind: "user", Payload: json.RawMessage(`{"text":"Edit the file."}`)},
				{ID: result, Parent: start, Kind: "tool_result", Payload: json.RawMessage(tc.toolPayload)},
				{ID: end, Parent: result, Kind: tc.lastKind, Payload: json.RawMessage(tc.lastPayload)},
			}
			var dependent checkpointWireSession
			dependent.Session.Session = Session{ID: child, CWD: "/old", Head: tc.childHead, ParentSession: sid}
			dependent.Events = []Event{
				{ID: childStart, Kind: "user", Payload: json.RawMessage(`{"text":"Edit the file."}`)},
				{ID: write, Parent: childStart, Kind: "tool_result", Payload: json.RawMessage(wire.JSON(wire.Object{
					"files": []checkpointChange{{Path: "/old/note.txt", Rel: "note.txt", Before: &before, After: &after}},
				}))},
			}
			document.Children = []checkpointWireSession{dependent}
			document.Blobs = map[string]string{
				before: base64.StdEncoding.EncodeToString([]byte(original)),
				after:  base64.StdEncoding.EncodeToString([]byte(edited)),
			}
			var cp Checkpoint
			if err := json.Unmarshal([]byte(wire.JSON(document)), &cp); err != nil {
				t.Fatal(err)
			}
			if _, err := k.Store.ImportAt(t.Context(), cp, cwd); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(cwd, "note.txt")
			if err := os.WriteFile(path, []byte(edited), 0600); err != nil {
				t.Fatal(err)
			}
			for _, step := range []struct {
				head, content string
				restored      int
			}{{result, edited, 0}, {start, original, 1}, {end, edited, 1}} {
				r, err := k.Rewind(sid, step.head, true, false)
				if err != nil || r.Head != step.head || len(r.Restored) != step.restored || len(r.Conflicts)+len(r.Failed) != 0 {
					t.Fatalf("rewind to %s: %+v, %v", step.head, r, err)
				}
				if data, err := os.ReadFile(path); err != nil || string(data) != step.content {
					t.Fatalf("file after rewind to %s = %q, %v, want %q", step.head, data, err, step.content)
				}
			}
		})
	}
}

func TestCheckpointRewindsNinthLevelOfSubagents(t *testing.T) {
	k, cwd := mockKernel(t, "")
	const before, after = "original", "edited"
	sourceCWD := filepath.Join(cwd, "recorded")
	fileName := func(depth int) string { return fmt.Sprintf("level-%d.txt", depth) }
	sessionID := func(depth int) string { return fmt.Sprintf("s_level_%02d", depth) }
	checkpoint := Checkpoint{Format: checkpointFormat, Version: 3}
	const deepest = 10
	for depth := 0; depth <= deepest; depth++ {
		sid := sessionID(depth)
		start, head := "e_start_"+sid, "e_tools_"+sid
		part := CheckpointSession{Session: Session{ID: sid, CWD: sourceCWD, Head: head}, Events: []Event{
			{ID: start, Kind: "user", Payload: json.RawMessage(`{"text":"Delegate the edit."}`)},
		}}
		if depth > 0 {
			part.Session.ParentSession = sessionID(depth - 1)
			part.Session.Agent = "general"
		}
		payload := wire.Object{}
		if depth < deepest {
			payload["name"] = "agent"
			payload["child"] = sessionID(depth + 1)
		}
		if depth >= 8 {
			payload["files"] = []Change{{
				Path: filepath.Join(sourceCWD, fileName(depth)), Before: []byte(before), After: []byte(after), Existed: true,
			}}
			writeConfigFixture(t, filepath.Join(cwd, fileName(depth)), after)
		}
		part.Events = append(part.Events, Event{ID: head, Parent: start, Kind: "tool_result", Payload: json.RawMessage(wire.JSON(payload))})
		if depth == 0 {
			checkpoint.Session = part
		} else {
			checkpoint.Children = append(checkpoint.Children, part)
		}
	}
	encoded, err := json.Marshal(checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	var portable Checkpoint
	if err := json.Unmarshal(encoded, &portable); err != nil {
		t.Fatal(err)
	}
	sid, err := k.Store.ImportAt(t.Context(), portable, cwd)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct{ head, content string }{{checkpoint.Session.Events[0].ID, before}, {checkpoint.Session.Session.Head, after}} {
		result, err := k.Rewind(sid, step.head, true, false)
		if err != nil || len(result.Restored) != 2 || len(result.Conflicts)+len(result.Failed) != 0 {
			t.Fatalf("rewind to %s: %+v (%v)", step.head, result, err)
		}
		for depth := 8; depth <= deepest; depth++ {
			want := step.content
			if depth == deepest {
				want = after
			}
			file := filepath.Join(cwd, fileName(depth))
			got, err := os.ReadFile(file)
			if err != nil || string(got) != want {
				t.Fatalf("after rewind to %s, %s contains %q, want %q (%v)", step.head, fileName(depth), got, want, err)
			}
		}
	}
}

func TestRewindImportedOiCheckpointPrefersOriginalPathWithDoubleDots(t *testing.T) {
	k, cwd := mockKernel(t, "")
	const name = "rough..draft.txt"
	const start, changed = "e_fixture_start", "e_fixture_changed"
	before, after := []byte("old draft"), []byte("edited draft")
	beforeHash, afterHash := snapshotHash(before), snapshotHash(after)
	source := filepath.Join(t.TempDir(), name)
	fixture := wire.Object{
		"format": "oi-checkpoint", "version": 3,
		"session": wire.Object{"id": "s_fixture_paths", "cwd": filepath.Dir(source), "head": changed},
		"events": []wire.Object{
			{"id": start, "kind": "user", "payload": wire.Object{"text": "Edit the draft."}},
			{"id": changed, "parent_id": start, "kind": "tool_result", "payload": wire.Object{
				"files": []checkpointChange{{Path: source, Rel: name, Before: &beforeHash, After: &afterHash}},
			}},
		},
		"blobs": map[string]string{
			beforeHash: base64.StdEncoding.EncodeToString(before),
			afterHash:  base64.StdEncoding.EncodeToString(after),
		},
	}
	var cp Checkpoint
	if err := json.Unmarshal([]byte(wire.JSON(fixture)), &cp); err != nil {
		t.Fatal(err)
	}
	sid, err := k.Store.ImportAt(t.Context(), cp, cwd)
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(cwd, name)
	writeConfigFixture(t, target, string(after))
	result, err := k.Rewind(sid, start, true, false)
	if err != nil || result.Head != start || !slices.Equal(result.Failed, []string{source}) || len(result.Restored) != 0 {
		t.Fatalf("rewind = %+v, %v, want failed restore of the original path %s", result, err, source)
	}
	if data, err := os.ReadFile(target); err != nil || !bytes.Equal(data, after) {
		t.Fatalf("receiving workspace file = %q, %v", data, err)
	}
}

func TestCheckpointRewindsPathsFromTheExportingPlatform(t *testing.T) {
	for _, tc := range []struct {
		name, cwd, path, rel string
		unixFilename         bool
	}{
		{"Windows drive", `Z:\work`, `Z:\work\nested\file.txt`, `nested\file.txt`, false},
		{"Windows share", `\\host\share`, `\\host\share\nested\file.txt`, `nested\file.txt`, false},
		{"Windows path re-exported from Unix", "/old/work", `Z:\work\nested\file.txt`, `nested\file.txt`, false},
		{"Windows relative-only snapshot", `Z:\work`, "", `nested\file.txt`, false},
		{"Unix filename containing a backslash", "/old/work", `/old/work/nested\file.txt`, `nested\file.txt`, true},
		{"Unix relative-only filename containing a backslash", "/old/work", "", `nested\file.txt`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k, cwd := mockKernel(t, "")
			before, after := []byte("old contents"), []byte("new contents")
			beforeHash, afterHash := snapshotHash(before), snapshotHash(after)
			fixture := checkpointWire{Format: checkpointFormat, Version: 3, Blobs: map[string]string{
				beforeHash: base64.StdEncoding.EncodeToString(before),
				afterHash:  base64.StdEncoding.EncodeToString(after),
			}}
			fixture.Session.ID, fixture.Session.CWD, fixture.Session.Head = "s_path_fixture", tc.cwd, "e_edit"
			fixture.Events = []Event{
				{ID: "e_start", Kind: "user", Payload: json.RawMessage(`{"text":"Edit the fixture"}`)},
				{ID: "e_edit", Parent: "e_start", Kind: "tool_result", Payload: json.RawMessage(wire.JSON(wire.Object{
					"files": []checkpointChange{{Path: tc.path, Rel: tc.rel, Before: &beforeHash, After: &afterHash}},
				}))},
			}
			var checkpoint Checkpoint
			if err := json.Unmarshal([]byte(wire.JSON(fixture)), &checkpoint); err != nil {
				t.Fatal(err)
			}
			id, err := k.Store.ImportAt(t.Context(), checkpoint, cwd)
			if err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(cwd, "nested", "file.txt")
			splitFilename := tc.unixFilename && runtime.GOOS == "windows"
			if tc.unixFilename && !splitFilename {
				file = filepath.Join(cwd, tc.rel)
			}
			if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, after, 0600); err != nil {
				t.Fatal(err)
			}
			result, err := k.Rewind(id, "e_start", true, false)
			if splitFilename {
				if err != nil || len(result.Restored) != 0 || len(result.Failed) != 1 {
					t.Fatalf("rewind of a filename Windows cannot represent = %#v, error = %v", result, err)
				}
				if summary := result.Summary(cwd); !strings.Contains(summary, tc.rel) {
					t.Fatalf("rewind summary did not preserve the reported filename: %q", summary)
				}
				if data, err := os.ReadFile(file); err != nil || !bytes.Equal(data, after) {
					t.Fatalf("rewind wrote to the similarly named file: %q, error = %v", data, err)
				}
				exported, err := k.Store.Checkpoint(id)
				if err != nil {
					t.Fatal(err)
				}
				raw, err := exported.MarshalJSON()
				if err != nil {
					t.Fatal(err)
				}
				var archive checkpointWire
				if err := json.Unmarshal(raw, &archive); err != nil {
					t.Fatal(err)
				}
				var saved struct {
					Files []checkpointChange
				}
				if err := json.Unmarshal(archive.Events[1].Payload, &saved); err != nil ||
					len(saved.Files) != 1 || saved.Files[0].Rel != tc.rel {
					t.Fatalf("export lost the original filename: %v, error = %v", saved, err)
				}
				var roundTrip Checkpoint
				if err := json.Unmarshal(raw, &roundTrip); err != nil {
					t.Fatal(err)
				}
				event := roundTrip.Session.Events[1]
				changes, err := fileChanges(configObject(event.Payload)["files"], event.snapshotReferences)
				if err != nil || len(changes) != 1 || changes[0].portableRelativePath(cwd) != tc.rel {
					t.Fatalf("reimport lost the original filename: %v, error = %v", changes, err)
				}
				return
			}
			if err != nil || len(result.Restored) != 1 {
				t.Fatalf("rewind = %#v, error = %v", result, err)
			}
			if runtime.GOOS == "windows" && windowsCheckpointPath(tc.path) {
				if got, want := result.Summary(cwd), "restored 1 file: "+tc.rel; got != want {
					t.Errorf("rewind summary = %q, want %q", got, want)
				}
			}
			if data, err := os.ReadFile(file); err != nil || string(data) != string(before) {
				t.Fatalf("restored file = %q, error = %v", data, err)
			}
		})
	}
}

func TestCheckpointRewindsEditsAcrossCaseOnlyRename(t *testing.T) {
	k, cwd := mockKernel(t, "")
	const oldName, name = "Note.txt", "note.txt"
	file := filepath.Join(cwd, name)
	writeConfigFixture(t, file, "second edit")
	if _, err := os.Stat(filepath.Join(cwd, oldName)); errors.Is(err, os.ErrNotExist) {
		t.Skip("requires a case-insensitive workspace")
	} else if err != nil {
		t.Fatal(err)
	}

	const start, edit1, edit2 = "e_start", "e_edit1", "e_edit2"
	archive := Checkpoint{Format: checkpointFormat, Version: 3, Blobs: map[string]string{}}
	snapshot := func(text string) *string {
		hash := snapshotHash([]byte(text))
		archive.Blobs[hash] = base64.StdEncoding.EncodeToString([]byte(text))
		return &hash
	}
	before, first, second := snapshot("original"), snapshot("first edit"), snapshot("second edit")
	change := func(id, parent, rel string, before, after *string) Event {
		return Event{ID: id, Parent: parent, Kind: "tool_result", Payload: json.RawMessage(wire.JSON(wire.Object{
			"files": []checkpointChange{{Path: filepath.Join(cwd, rel), Rel: rel, Before: before, After: after}},
		}))}
	}
	archive.Session = CheckpointSession{
		Session: Session{ID: "s_case", CWD: cwd, Head: edit2},
		Events: []Event{
			{ID: start, Kind: "user", Payload: json.RawMessage(`{"text":"Edit the note"}`)},
			change(edit1, start, oldName, before, first),
			change(edit2, edit1, name, first, second),
		},
	}
	sid, err := k.Store.ImportAt(t.Context(), archive, cwd)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct{ head, text string }{{start, "original"}, {edit2, "second edit"}} {
		result, err := k.Rewind(sid, step.head, true, false)
		if err != nil || len(result.Restored) != 1 || len(result.Failed)+len(result.Conflicts) != 0 {
			t.Fatalf("rewind to %s = %+v, %v", step.head, result, err)
		}
		if data, err := os.ReadFile(file); err != nil || string(data) != step.text {
			t.Fatalf("rewind to %s restored %q, want %q (%v)", step.head, data, step.text, err)
		}
	}
}

func TestCheckpointRewindsRelativeSessionWorkspace(t *testing.T) {
	k, host := mockKernel(t, "")
	source := filepath.Join(t.TempDir(), "project", "memo.txt")
	path := filepath.Join(host, "project", "memo.txt")
	for _, file := range []string{source, path} {
		if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("edited"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const sid, start, edited = "s_relative", "e_relative_start", "e_relative_edit"
	rel := "memo.txt"
	document := Checkpoint{Session: CheckpointSession{
		Session: Session{ID: sid, CWD: "project", Head: edited},
		Events: []Event{
			{ID: start, Kind: "user", Payload: json.RawMessage(`{"text":"Edit the memo"}`)},
			{ID: edited, Parent: start, Kind: "tool_result", Payload: json.RawMessage(wire.JSON(wire.Object{
				"files": []Change{{Path: source, Rel: &rel, Before: []byte("original"), After: []byte("edited"), Existed: true}},
			}))},
		},
	}}
	raw, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	var checkpoint Checkpoint
	if err := json.Unmarshal(raw, &checkpoint); err != nil {
		t.Fatal(err)
	}
	if _, err := k.Store.Import(t.Context(), checkpoint); err != nil {
		t.Fatal(err)
	}
	exported, err := k.Store.Checkpoint(sid)
	if err != nil {
		t.Fatal(err)
	}
	roundTrip, err := json.Marshal(exported)
	if err != nil || !bytes.Contains(roundTrip, []byte(wire.JSON(source))) {
		t.Fatalf("checkpoint lost the original file path: %s, %v", roundTrip, err)
	}
	for _, step := range []struct{ head, want string }{{start, "original"}, {edited, "edited"}} {
		result, err := k.Rewind(sid, step.head, true, false)
		if err != nil || !slices.Equal(result.Restored, []string{path}) {
			t.Fatalf("rewind to %s: %+v, %v", step.head, result, err)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != step.want {
			t.Fatalf("rewind to %s: got %q, want %q, %v", step.head, data, step.want, err)
		}
	}
	if data, err := os.ReadFile(source); err != nil || string(data) != "edited" {
		t.Fatalf("rewind changed the exporting workspace: %q, %v", data, err)
	}
}

func TestRewindSharedOiDatabaseAfterWorkspaceImport(t *testing.T) {
	for _, foreign := range []bool{false, true} {
		name := "local source path"
		if foreign {
			name = "Windows source path"
		}
		t.Run(name, func(t *testing.T) {
			k, target := mockKernel(t, "")
			ctx := t.Context()
			receiving := filepath.Join(target, "nested", "note.txt")
			exporting := filepath.Join(t.TempDir(), "note.txt")
			if err := os.MkdirAll(filepath.Dir(receiving), 0700); err != nil {
				t.Fatal(err)
			}
			const original, edited = "Original note.\n", "Edited note.\n"
			for _, file := range []string{receiving, exporting} {
				if err := os.WriteFile(file, []byte(edited), 0600); err != nil {
					t.Fatal(err)
				}
			}
			recorded, relative := exporting, "nested/note.txt"
			if foreign {
				recorded, relative = `Z:\archive\nested\note.txt`, `nested\note.txt`
			}
			session, err := k.Store.NewSession(target)
			if err != nil {
				t.Fatal(err)
			}
			save := func(kind string, payload wire.Object) Event {
				t.Helper()
				event, err := k.Store.Append(ctx, session.ID, kind, payload, 0, 0, false)
				if err != nil {
					t.Fatal(err)
				}
				return event
			}
			start := save("user", wire.Object{"text": "Edit the note."})
			before, after := snapshotHash([]byte(original)), snapshotHash([]byte(edited))
			for hash, content := range map[string]string{before: original, after: edited} {
				if _, err := k.Store.db.ExecContext(ctx,
					"INSERT INTO blobs(hash,size,data) VALUES(?,?,?)", hash, len(content), []byte(content)); err != nil {
					t.Fatal(err)
				}
			}
			// Oi sets the receiving workspace on the imported session and leaves
			// the original absolute path and relative path on its file snapshots.
			head := save("tool_result", wire.Object{
				"files": []checkpointChange{{Path: recorded, Rel: relative, Before: &before, After: &after}},
			})
			reported := receiving
			if runtime.GOOS == "windows" {
				reported = target + string(filepath.Separator) + relative
			}
			for _, step := range []struct{ head, text string }{
				{start.ID, original}, {head.ID, edited},
			} {
				result, err := k.Rewind(session.ID, step.head, true, false)
				if err != nil || !slices.Equal(result.Restored, []string{reported}) || len(result.Failed)+len(result.Conflicts) != 0 {
					t.Fatalf("rewind to %q = %+v, %v", step.head, result, err)
				}
				if data, err := os.ReadFile(receiving); err != nil || string(data) != step.text {
					t.Fatalf("receiving file after rewind = %q, %v", data, err)
				}
			}
			if data, err := os.ReadFile(exporting); err != nil || string(data) != edited {
				t.Fatalf("exporting file after rewind = %q, %v", data, err)
			}
			checkpoint, err := k.Store.Checkpoint(session.ID)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(checkpoint)
			if err != nil || !bytes.Contains(raw, []byte(`"rel":"nested/note.txt"`)) {
				t.Fatalf("re-export lost the portable path: %s, %v", raw, err)
			}
		})
	}
}

func TestCheckpointAndRewindSkipNonSnapshotValues(t *testing.T) {
	k, dir := mockKernel(t, "")
	file := filepath.Join(dir, "nested", "note.txt")
	writeConfigFixture(t, file, "updated")
	ctx := t.Context()
	session, err := k.Store.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	start, err := k.Store.Append(ctx, session.ID, "user", wire.Object{"text": "Edit the note."}, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	refs, err := k.Store.recordToolResult(ctx, Session{CWD: dir}, "tool_result", nil,
		&Change{Path: file, Existed: true, Before: []byte("original"), After: []byte("updated")}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 1 || refs[0].Rel != filepath.Join("nested", "note.txt") {
		t.Fatalf("recorded path = %+v", refs)
	}
	for _, files := range []any{[]any{false, refs[0], "annotation"}, false} {
		if _, err := k.Store.Append(ctx, session.ID, "tool_result", wire.Object{"files": files}, 0, 0, false); err != nil {
			t.Fatal(err)
		}
	}
	damaged, err := k.Store.Append(ctx, session.ID, "tool_result", wire.Object{}, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	invalidChange := refs[0]
	invalidChange.After = invalidChange.Before
	payload := fmt.Sprintf(`{"files":[],"files":[%s]}`, wire.JSON(invalidChange))
	if _, err := k.Store.db.ExecContext(ctx, "UPDATE events SET payload=? WHERE id=?", []byte(payload), damaged.ID); err != nil {
		t.Fatal(err)
	}
	cp, err := k.Store.Checkpoint(session.ID)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := cp.MarshalJSON()
	if err != nil || len(cp.Blobs) != 2 || !bytes.Contains(doc, []byte(`"files":false`)) ||
		!bytes.Contains(doc, []byte(`"rel":"nested/note.txt"`)) {
		t.Fatalf("checkpoint did not keep portable snapshots and the original non-array value: %v", err)
	}
	result, err := k.Rewind(session.ID, start.ID, true, false)
	if err != nil || !slices.Equal(result.Restored, []string{file}) || len(result.Failed)+len(result.Conflicts) != 0 {
		t.Fatalf("rewind with optional file metadata: %+v, %v", result, err)
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "original" {
		t.Fatalf("restored content = %q: %v", data, err)
	}
}

func TestCheckpointKeepsSnapshotMetadataAndRewindsValidEntries(t *testing.T) {
	k, cwd := mockKernel(t, "")
	const before, after = "original", "updated"
	const annotation, extension = "annotated file", "extension snapshot"
	beforeHash, afterHash := snapshotHash([]byte(before)), snapshotHash([]byte(after))
	annotationHash, extensionHash := snapshotHash([]byte(annotation)), snapshotHash([]byte(extension))
	fixture := wire.Object{
		"format": checkpointFormat, "version": 3,
		"session": wire.Object{"id": "s_archive", "cwd": "/old", "head": "e_extension"},
		"events": []wire.Object{
			{"id": "e_start", "kind": "user", "payload": wire.Object{"text": "Edit the workspace."}},
			{"id": "e_edited", "parent_id": "e_start", "kind": "tool_result", "payload": wire.Object{
				"child_range": "legacy annotation",
				"files": []any{
					wire.Object{"path": "/old/note.txt", "rel": "note.txt", "before": beforeHash, "after": afterHash,
						"existed": true, "mode": 0644, "metadata": wire.Object{"revision": int64(9007199254740993)}},
					wire.Object{"path": "/old/corrupt.txt", "rel": "corrupt.txt", "before": 42, "after": afterHash},
					wire.Object{"path": "/old/empty.txt", "rel": "empty.txt", "before": "", "after": afterHash},
					"file note",
					wire.Object{"after": annotationHash, "label": "Other file metadata"},
					wire.Object{"path": []string{"obsolete"}, "rel": "relative.txt", "before": beforeHash, "after": afterHash},
					wire.Object{"path": filepath.Join(cwd, "absolute.txt"), "rel": 42, "before": beforeHash, "after": afterHash},
					wire.Object{"path": "/old/created.txt", "rel": "created.txt", "Before": annotationHash, "after": afterHash},
				},
			}},
			{"id": "e_extension", "parent_id": "e_edited", "kind": "context", "payload": wire.Object{
				"source": "plugin-fixture", "files": []wire.Object{{"rel": "extension.txt", "after": extensionHash}},
			}},
		},
		"blobs": wire.Object{
			beforeHash:     base64.StdEncoding.EncodeToString([]byte(before)),
			afterHash:      base64.StdEncoding.EncodeToString([]byte(after)),
			annotationHash: base64.StdEncoding.EncodeToString([]byte(annotation)),
			extensionHash:  base64.StdEncoding.EncodeToString([]byte(extension)),
		},
	}
	var archive Checkpoint
	if err := json.Unmarshal([]byte(wire.JSON(fixture)), &archive); err != nil {
		t.Fatal(err)
	}
	id, err := k.Store.ImportAt(t.Context(), archive, cwd)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"note.txt", "corrupt.txt", "empty.txt", "relative.txt", "absolute.txt", "created.txt"} {
		writeConfigFixture(t, filepath.Join(cwd, name), after)
	}
	created := filepath.Join(cwd, "created.txt")
	wantRestored := []string{filepath.Join(cwd, "note.txt"), filepath.Join(cwd, "relative.txt"), filepath.Join(cwd, "absolute.txt"), created}
	for _, step := range []struct{ head, note string }{{"e_start", before}, {"e_edited", after}} {
		result, err := k.Rewind(id, step.head, true, false)
		if err != nil || !slices.Equal(result.Restored, wantRestored) ||
			len(result.Conflicts)+len(result.Failed) != 0 {
			t.Fatalf("rewind to %s = %+v, %v", step.head, result, err)
		}
		for name, want := range map[string]string{
			"note.txt": step.note, "relative.txt": step.note, "absolute.txt": step.note,
			"corrupt.txt": after, "empty.txt": after,
		} {
			data, err := os.ReadFile(filepath.Join(cwd, name))
			if err != nil || string(data) != want {
				t.Fatalf("after rewind to %s, %s contains %q, want %q (%v)", step.head, name, data, want, err)
			}
		}
		data, err := os.ReadFile(created)
		if step.head == "e_start" {
			if !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("rewinding to before creation left %q (%v)", data, err)
			}
		} else if err != nil || string(data) != after {
			t.Fatalf("rewinding to after creation restored %q (%v)", data, err)
		}
	}
	reader, err := k.Store.openReadOnly()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	saved, err := reader.Checkpoint(id)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := saved.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	var exported checkpointWire
	if err := json.Unmarshal(encoded, &exported); err != nil {
		t.Fatal(err)
	}
	items := configArray(configObject(exported.Events[1].Payload)["files"])
	if len(items) != 8 ||
		string(configObject(items[0])["metadata"]) != `{"revision":9007199254740993}` ||
		string(configObject(items[0])["existed"]) != "true" ||
		string(configObject(items[0])["mode"]) != "420" ||
		string(configObject(items[1])["before"]) != "42" ||
		string(configObject(items[2])["before"]) != `""` ||
		configString(items[3]) != "file note" ||
		configString(configObject(items[4])["after"]) != annotationHash ||
		string(configObject(items[5])["path"]) != `["obsolete"]` ||
		string(configObject(items[6])["rel"]) != "42" ||
		configString(configObject(items[7])["Before"]) != annotationHash {
		t.Errorf("re-export changed snapshot metadata: %s", items)
	}
	for _, hash := range []string{beforeHash, afterHash, annotationHash, extensionHash} {
		if exported.Blobs[hash] != archive.Blobs[hash] {
			t.Errorf("re-export omitted referenced snapshot %s", hash)
		}
	}
}

func TestCheckpointKeepsInlineSnapshotsWhenUpgradingAdaStore(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "sessions.db")
	store, err := OpenStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	session, err := store.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	// A legacy inline Base64 value can also be a valid-looking snapshot hash.
	encodedBefore := strings.Repeat("a", 64)
	before, err := base64.StdEncoding.DecodeString(encodedBefore)
	if err != nil {
		t.Fatal(err)
	}
	change := Change{Path: filepath.Join(dir, "notes.txt"), Before: before, After: []byte("edited"), Existed: true, Mode: 0644}
	if _, err := store.Append(t.Context(), session.ID, "tool_result", wire.Object{"files": []Change{change}}, 0, 0, false); err != nil {
		t.Fatal(err)
	}
	beforeHash, afterHash := snapshotHash(before), snapshotHash(change.After)
	for hash, data := range map[string][]byte{beforeHash: before, afterHash: change.After} {
		if _, err := store.db.Exec("INSERT INTO blobs(hash,size,data) VALUES(?,?,?)", hash, len(data), data); err != nil {
			t.Fatal(err)
		}
	}
	// The same store can also contain a portable event imported by Oi.
	annotated := wire.Object{"path": change.Path, "before": beforeHash, "after": afterHash, "existed": true, "mode": 0644}
	if _, err := store.Append(t.Context(), session.ID, "tool_result", wire.Object{"files": []wire.Object{annotated}}, 0, 0, false); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec("ALTER TABLE events DROP COLUMN snapshot_references"); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	upgraded, err := OpenStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer upgraded.Close()
	cp, err := upgraded.Checkpoint(session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(cp.Blobs) != 2 || cp.Blobs[beforeHash] != encodedBefore ||
		!bytes.Contains(cp.Session.Events[0].Payload, []byte(beforeHash)) {
		t.Fatalf("upgraded checkpoint lost inline contents: %+v", cp)
	}
	files := configArray(configObject(cp.Session.Events[1].Payload)["files"])
	if len(files) != 1 || wire.JSON(wire.ParseExact(files[0])) != wire.JSON(annotated) {
		t.Fatalf("upgraded checkpoint changed the imported snapshot: %s", files)
	}
}

func TestCheckpointPreservesRecordedRelativePaths(t *testing.T) {
	k, cwd := mockKernel(t, "")
	const start, edit = "e_anchor", "e_edit"
	const before, after = "original", "updated"
	beforeHash, afterHash := snapshotHash([]byte(before)), snapshotHash([]byte(after))
	const source = "/original/workspace"
	const rel = "./nested//note.txt"
	const ignoredRel = "../note.txt"
	fixture := wire.Object{
		"format": checkpointFormat, "version": 3,
		"session": wire.Object{"id": "s_relative_paths", "cwd": source, "head": edit},
		"events": []wire.Object{
			{"id": start, "kind": "user", "payload": wire.Object{"text": "Edit the note."}},
			{"id": edit, "parent_id": start, "kind": "tool_result", "payload": wire.Object{
				"files": []wire.Object{
					{"rel": rel, "before": beforeHash, "after": afterHash},
					{"rel": ignoredRel, "before": beforeHash, "after": afterHash},
				},
			}},
			{"id": "e_sibling", "parent_id": start, "kind": "tool_result", "payload": wire.Object{
				"files": []wire.Object{{"path": source + "/note.txt", "rel": ignoredRel, "before": beforeHash, "after": afterHash}},
			}},
		},
		"blobs": map[string]string{
			beforeHash: base64.StdEncoding.EncodeToString([]byte(before)),
			afterHash:  base64.StdEncoding.EncodeToString([]byte(after)),
		},
	}
	var checkpoint Checkpoint
	if err := json.Unmarshal([]byte(wire.JSON(fixture)), &checkpoint); err != nil {
		t.Fatal(err)
	}
	sid, err := k.Store.ImportAt(t.Context(), checkpoint, cwd)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(cwd, filepath.FromSlash(rel))
	writeConfigFixture(t, file, after)
	result, err := k.Rewind(sid, start, true, false)
	reported := cwd + string(filepath.Separator) + rel
	if err != nil || !slices.Equal(result.Restored, []string{reported}) || len(result.Conflicts)+len(result.Failed) != 0 {
		t.Fatalf("rewind = %+v, %v", result, err)
	}
	if summary := result.Summary(cwd); summary != "restored 1 file: "+rel {
		t.Fatalf("rewind summary changed the recorded path: %q", summary)
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != before {
		t.Fatalf("restored file = %q, %v", data, err)
	}
	writeConfigFixture(t, file, "manual edit")
	result, err = k.Rewind(sid, edit, true, false)
	if err != nil || !slices.Equal(result.Conflicts, []string{reported}) || len(result.Restored)+len(result.Failed) != 0 {
		t.Fatalf("rewind with a local edit = %+v, %v", result, err)
	}
	if summary := result.Summary(cwd); !strings.HasSuffix(summary, ": "+rel) {
		t.Fatalf("conflict summary changed the recorded path: %q", summary)
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "manual edit" {
		t.Fatalf("conflicting file = %q, %v", data, err)
	}
	exported, err := k.Store.Checkpoint(sid)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := exported.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	var saved checkpointWire
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	relative := configArray(configObject(saved.Events[1].Payload)["files"])
	if len(relative) != 2 || len(configObject(relative[0])["path"]) != 0 ||
		configString(configObject(relative[0])["rel"]) != rel ||
		configString(configObject(relative[1])["rel"]) != ignoredRel {
		t.Fatalf("relative-only snapshot was rewritten: %s", relative)
	}
	sibling := configArray(configObject(saved.Events[2].Payload)["files"])
	if len(sibling) != 1 || configString(configObject(sibling[0])["rel"]) != ignoredRel ||
		configString(configObject(sibling[0])["path"]) != source+"/note.txt" {
		t.Fatalf("snapshot lost its recorded path fields: %s", sibling)
	}
}

func TestCheckpointBlobRequiresNativeBase64(t *testing.T) {
	const want = "after"
	hash := snapshotHash([]byte(want))
	for _, tc := range []struct {
		encoding string
		valid    bool
	}{
		{"YWZ0ZXI=", true},
		{"YWZ\r\n0ZXI=", false},
		{"YWZ0ZXJ=", false},
		{"YWZ0ZXI", false},
	} {
		if data, valid := checkpointBlob(hash, tc.encoding); valid != tc.valid || valid && string(data) != want {
			t.Errorf("snapshot %q decoded to %q, valid = %t, want valid = %t", tc.encoding, data, valid, tc.valid)
		}
	}
}

func TestRewindExistingFileWithoutWritableTemporaryDirectory(t *testing.T) {
	k, cwd := mockKernel(t, "")
	parent := filepath.Join(cwd, "notes")
	file := filepath.Join(parent, "draft.txt")
	writeConfigFixture(t, file, "updated contents")
	if err := os.Chmod(parent, 0555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(parent, 0755); err != nil {
			t.Error(err)
		}
	})
	probe := filepath.Join(parent, "probe")
	if err := os.WriteFile(probe, nil, 0600); err == nil {
		t.Skip("process can create files in a read-only directory")
	} else if !errors.Is(err, os.ErrPermission) {
		t.Fatal(err)
	}
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, filepath.Join(cwd, "unavailable"))
	}

	const sid, start, edit = "s_archive", "e_start", "e_edit"
	change := Change{Path: file, Existed: true, Before: []byte("old"), After: []byte("updated contents")}
	archive := Checkpoint{Format: checkpointFormat, Version: 3, Session: CheckpointSession{
		Session: Session{ID: sid, CWD: cwd, Head: edit},
		Events: []Event{
			{ID: start, Kind: "user", Payload: json.RawMessage(`{"text":"Edit the draft"}`)},
			{ID: edit, Parent: start, Kind: "tool_result", Payload: json.RawMessage(wire.JSON(wire.Object{"files": []Change{change}}))},
		},
	}}
	if _, err := k.Store.Import(t.Context(), archive); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		head, want string
		force      bool
	}{
		{start, "old", false},
		{edit, "updated contents", true},
	} {
		if step.force {
			if err := os.WriteFile(file, []byte("manual edit"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		result, err := k.Rewind(sid, step.head, true, step.force)
		if err != nil || !slices.Equal(result.Restored, []string{file}) || len(result.Failed)+len(result.Conflicts) != 0 {
			t.Fatalf("rewind to %s = %+v, %v", step.head, result, err)
		}
		if data, err := os.ReadFile(file); err != nil || string(data) != step.want {
			t.Fatalf("file after rewind to %s = %q, want %q: %v", step.head, data, step.want, err)
		}
	}
}

func TestRewindWithUnavailableWorkspaceRestoresAccessibleFiles(t *testing.T) {
	k, dir := mockKernel(t, "")
	project := filepath.Join(dir, "project")
	alias := filepath.Join(dir, "workspace-link")
	shared := filepath.Join(dir, "approved")
	localFile := filepath.Join(project, "note.txt")
	sharedFile := filepath.Join(shared, "note.txt")
	writeConfigFixture(t, localFile, "updated")
	writeConfigFixture(t, sharedFile, "updated")
	createTestSymlink(t, project, alias)
	k.Config.WriteRoots = append(k.Config.WriteRoots, shared)
	const sid, initial, edited = "s_workspace", "e_initial", "e_edited"
	changes := []Change{
		{Path: localFile, Rel: new("note.txt"), Existed: true, Before: []byte("original"), After: []byte("updated")},
		{Path: sharedFile, Existed: true, Before: []byte("original"), After: []byte("updated")},
	}
	cp := Checkpoint{Format: checkpointFormat, Version: 3, Session: CheckpointSession{
		Session: Session{ID: sid, CWD: alias, Head: edited},
		Events: []Event{
			{ID: initial, Kind: "user", Payload: json.RawMessage(`{"text":"Edit both notes."}`)},
			{ID: edited, Parent: initial, Kind: "tool_result", Payload: json.RawMessage(wire.JSON(wire.Object{"files": changes}))},
		},
	}}
	if _, err := k.Store.Import(t.Context(), cp); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(dir, "unavailable")
	if err := os.Rename(project, moved); err != nil {
		t.Fatal(err)
	}
	result, err := k.Rewind(sid, initial, true, false)
	if err != nil || !slices.Equal(result.Restored, []string{sharedFile}) ||
		!slices.Equal(result.Conflicts, []string{filepath.Join(alias, "note.txt")}) || len(result.Failed) != 0 {
		t.Fatalf("rewind compared against a missing file: %+v, %v", result, err)
	}
	if err := k.Store.MoveHead(sid, edited); err != nil {
		t.Fatal(err)
	}
	writeConfigFixture(t, sharedFile, "updated")
	result, err = k.Rewind(sid, initial, true, true)
	if err != nil || !slices.Equal(result.Restored, []string{sharedFile}) ||
		!slices.Equal(result.Failed, []string{filepath.Join(alias, "note.txt")}) || len(result.Conflicts) != 0 {
		t.Fatalf("rewind with an unavailable workspace: %+v, %v", result, err)
	}
	if session, err := k.Store.Session(sid); err != nil || session.Head != initial {
		t.Fatalf("session head after rewind: %q, %v", session.Head, err)
	}
	for path, expected := range map[string]string{sharedFile: "original", filepath.Join(moved, "note.txt"): "updated"} {
		if data, err := os.ReadFile(path); err != nil || string(data) != expected {
			t.Errorf("content after rewind for %s = %q, want %q: %v", path, data, expected, err)
		}
	}
	if err := os.Rename(moved, project); err != nil {
		t.Fatal(err)
	}
	result, err = k.Rewind(sid, edited, true, true)
	if err != nil || !slices.Equal(result.Restored, []string{localFile, sharedFile}) || len(result.Failed)+len(result.Conflicts) != 0 {
		t.Fatalf("redo after the workspace returned: %+v, %v", result, err)
	}
}

func TestRewindWithUnavailableWorkspaceParent(t *testing.T) {
	t.Run("regular file", func(t *testing.T) { checkRewindWithUnavailableWorkspaceParent(t, false) })
	t.Run("symlink loop", func(t *testing.T) { checkRewindWithUnavailableWorkspaceParent(t, true) })
}

func TestRewindWithDanglingDataDirectory(t *testing.T) {
	k, dir := mockKernel(t, "")
	alias := filepath.Join(dir, "data-link")
	target := filepath.Join(dir, "data-volume")
	createTestSymlink(t, filepath.Base(target), alias)
	t.Setenv("XDG_DATA_HOME", alias)
	note := filepath.Join(dir, "note.txt")
	privateFile := filepath.Join(target, "ada", "state.json")
	writeConfigFixture(t, note, "updated")

	const sid, initial, edited = "s_data_link", "e_initial", "e_edited"
	changes := []Change{
		{Path: note, Existed: true, Before: []byte("original"), After: []byte("updated")},
		{Path: privateFile, Existed: true, Deleted: true, Before: []byte("stored state")},
	}
	cp := Checkpoint{Format: checkpointFormat, Version: 3, Session: CheckpointSession{
		Session: Session{ID: sid, CWD: dir, Head: edited},
		Events: []Event{
			{ID: initial, Kind: "user", Payload: json.RawMessage(`{"text":"Edit the note."}`)},
			{ID: edited, Parent: initial, Kind: "tool_result", Payload: json.RawMessage(wire.JSON(wire.Object{"files": changes}))},
		},
	}}
	if _, err := k.Store.Import(t.Context(), cp); err != nil {
		t.Fatal(err)
	}
	result, err := k.Rewind(sid, initial, true, false)
	if err != nil || !slices.Equal(result.Restored, []string{note}) ||
		len(result.Failed) != 1 || filepath.Clean(result.Failed[0]) != privateFile || len(result.Conflicts) != 0 {
		t.Fatalf("rewind with a dangling data link: %+v, %v", result, err)
	}
	if session, err := k.Store.Session(sid); err != nil || session.Head != initial {
		t.Fatalf("session head after rewind: %q, %v", session.Head, err)
	}
	if data, err := os.ReadFile(note); err != nil || string(data) != "original" {
		t.Errorf("restored file = %q, %v", data, err)
	}
	if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("rewind should leave the protected data target absent, stat error = %v", err)
	}

	t.Run("branch without snapshots", func(t *testing.T) {
		loop := filepath.Join(dir, "data-loop")
		createTestSymlink(t, filepath.Base(loop), loop)
		t.Setenv("XDG_DATA_HOME", loop)
		if _, err := k.Store.Append(t.Context(), sid, "user", wire.Object{"text": "Another prompt"}, 0, 0, false); err != nil {
			t.Fatal(err)
		}
		if result, err := k.Rewind(sid, initial, true, false); err != nil || len(result.Restored)+len(result.Conflicts)+len(result.Failed) != 0 {
			t.Fatalf("rewind with no file snapshots: %+v, %v", result, err)
		}
		if session, err := k.Store.Session(sid); err != nil || session.Head != initial {
			t.Fatalf("session head after rewind: %q, %v", session.Head, err)
		}
	})
}

func TestRewindWithBlockedDataDirectory(t *testing.T) {
	for _, test := range []struct {
		name  string
		block func(t *testing.T, path string)
	}{
		{"regular file", func(t *testing.T, path string) { writeConfigFixture(t, path, "keep this file") }},
		{"symlink loop", func(t *testing.T, path string) { createTestSymlink(t, filepath.Base(path), path) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			k, dir := mockKernel(t, "")
			blocked := filepath.Join(dir, "blocked-data")
			test.block(t, blocked)
			t.Setenv("XDG_DATA_HOME", blocked)
			note := filepath.Join(dir, "note.txt")
			private := filepath.Join(blocked, "ada", "state.json")
			writeConfigFixture(t, note, "updated")
			const sid, initial, edited = "s_blocked_data", "e_initial", "e_edited"
			changes := []Change{
				{Path: note, Existed: true, Before: []byte("original"), After: []byte("updated")},
				{Path: private, Existed: true, Deleted: true, Before: []byte("private state")},
			}
			cp := Checkpoint{Format: checkpointFormat, Version: 3, Session: CheckpointSession{
				Session: Session{ID: sid, CWD: dir, Head: edited},
				Events: []Event{
					{ID: initial, Kind: "user", Payload: json.RawMessage(`{"text":"Edit the note."}`)},
					{ID: edited, Parent: initial, Kind: "tool_result", Payload: json.RawMessage(wire.JSON(wire.Object{"files": changes}))},
				},
			}}
			if _, err := k.Store.Import(t.Context(), cp); err != nil {
				t.Fatal(err)
			}
			result, err := k.Rewind(sid, initial, true, true)
			if err != nil || !slices.Equal(result.Restored, []string{note}) ||
				len(result.Failed) != 1 || filepath.Clean(result.Failed[0]) != private || len(result.Conflicts) != 0 {
				t.Fatalf("rewind with blocked data: %+v, %v", result, err)
			}
			if session, err := k.Store.Session(sid); err != nil || session.Head != initial {
				t.Fatalf("session head after rewind: %q, %v", session.Head, err)
			}
			if data, err := os.ReadFile(note); err != nil || string(data) != "original" {
				t.Errorf("restored file = %q, %v", data, err)
			}
		})
	}
}

func checkRewindWithUnavailableWorkspaceParent(t *testing.T, symlinkLoop bool) {
	t.Helper()
	k, dir := mockKernel(t, "")
	blocked := filepath.Join(dir, "mount")
	workspace := filepath.Join(blocked, "checkout")
	original := filepath.Join(dir, "original", "note.txt")
	shared := filepath.Join(dir, "approved", "note.txt")
	if symlinkLoop {
		createTestSymlink(t, blocked, blocked)
	} else {
		writeConfigFixture(t, blocked, "replacement file")
	}
	writeConfigFixture(t, original, "edited in original workspace")
	writeConfigFixture(t, shared, "updated")
	k.Config.WriteRoots = append(k.Config.WriteRoots, filepath.Dir(shared))
	const sid, initial, edited = "s_blocked_workspace", "e_initial", "e_edited"
	changes := []Change{
		{Path: original, Rel: new("note.txt"), Existed: true, Before: []byte("original"), After: []byte("updated")},
		{Path: shared, Existed: true, Before: []byte("original"), After: []byte("updated")},
	}
	cp := Checkpoint{Format: checkpointFormat, Version: 3, Session: CheckpointSession{
		Session: Session{ID: sid, CWD: workspace, Head: edited},
		Events: []Event{
			{ID: initial, Kind: "user", Payload: json.RawMessage(`{"text":"Edit both notes."}`)},
			{ID: edited, Parent: initial, Kind: "tool_result", Payload: json.RawMessage(wire.JSON(wire.Object{"files": changes}))},
		},
	}}
	if _, err := k.Store.Import(t.Context(), cp); err != nil {
		t.Fatal(err)
	}
	for _, force := range []bool{false, true} {
		writeConfigFixture(t, shared, "updated")
		if err := k.Store.MoveHead(sid, edited); err != nil {
			t.Fatal(err)
		}
		result, err := k.Rewind(sid, initial, true, force)
		failed, conflicts := []string{filepath.Join(workspace, "note.txt")}, []string(nil)
		if runtime.GOOS == "windows" && !symlinkLoop && !force {
			// Oi treats a descendant of a regular file as missing on Windows.
			failed, conflicts = nil, failed
		}
		if err != nil || !slices.Equal(result.Restored, []string{shared}) ||
			!slices.Equal(result.Failed, failed) || !slices.Equal(result.Conflicts, conflicts) {
			t.Fatalf("rewind with force=%t: %+v, %v", force, result, err)
		}
		if session, err := k.Store.Session(sid); err != nil || session.Head != initial {
			t.Fatalf("session head after rewind: %q, %v", session.Head, err)
		}
		expectedContents := map[string]string{original: "edited in original workspace", shared: "original"}
		if symlinkLoop {
			if target, err := os.Readlink(blocked); err != nil || target != blocked {
				t.Errorf("workspace link = %q, want %q: %v", target, blocked, err)
			}
		} else {
			expectedContents[blocked] = "replacement file"
		}
		for path, want := range expectedContents {
			if data, err := os.ReadFile(path); err != nil || string(data) != want {
				t.Errorf("content of %s = %q, want %q: %v", path, data, want, err)
			}
		}
	}
}

func TestRewindDoesNotRedirectSnapshotsAfterWorkspaceAliasChanges(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"write","input":{"path":"notes.txt","content":"updated"}}
{"text":"Saved."}
`, func(c *Config) { c.Titles = false })
	project := filepath.Join(dir, "project")
	replacement := filepath.Join(dir, "replacement")
	alias := filepath.Join(dir, "workspace-link")
	file := filepath.Join(project, "notes.txt")
	otherFile := filepath.Join(replacement, "notes.txt")
	writeConfigFixture(t, file, "original")
	writeConfigFixture(t, otherFile, "updated")
	createTestSymlink(t, project, alias)
	session, err := k.Store.NewSession(alias)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	result, err := k.Prompt(ctx, session.ID, Prompt{Text: "Update the notes.", Mode: "yolo"})
	if err != nil || result.Text != "Saved." {
		t.Fatalf("prompt = %+v, %v", result, err)
	}
	events, err := k.Store.Events(session.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	user := slices.IndexFunc(events, func(e Event) bool { return e.Kind == "user" })
	if user < 0 {
		t.Fatal("the prompt was not saved")
	}
	if err := os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	createTestSymlink(t, replacement, alias)
	rewound, err := k.Rewind(session.ID, events[user].ID, true, true)
	if err != nil || !slices.Equal(rewound.Failed, []string{file}) || len(rewound.Restored) != 0 {
		t.Fatalf("rewind after repointing the alias = %+v, %v", rewound, err)
	}
	for _, path := range []string{file, otherFile} {
		if data, err := os.ReadFile(path); err != nil || string(data) != "updated" {
			t.Fatalf("%s = %q, %v", path, data, err)
		}
	}
}

func TestRewindReportsTheRecordedDirectoryAlias(t *testing.T) {
	k, cwd := mockKernel(t, "")
	project, alias := filepath.Join(cwd, "project"), filepath.Join(cwd, "link")
	file := filepath.Join(project, "note.txt")
	label := filepath.Join(alias, "note.txt")
	writeConfigFixture(t, file, "edited")
	createTestSymlink(t, project, alias)

	blobs := map[string]string{}
	snapshot := func(text string) *string {
		hash := snapshotHash([]byte(text))
		blobs[hash] = base64.StdEncoding.EncodeToString([]byte(text))
		return &hash
	}
	const start, edited, alternate = "e_alias_start", "e_alias_edited", "e_alias_alternate"
	cp := Checkpoint{Format: checkpointFormat, Version: 3, Blobs: blobs, Session: CheckpointSession{
		Session: Session{ID: "s_directory_alias", CWD: cwd, Head: edited},
		Events: []Event{
			{ID: start, Kind: "user", Payload: json.RawMessage(`{"text":"Edit the linked note."}`)},
			{ID: edited, Parent: start, Kind: "tool_result", Payload: json.RawMessage(wire.JSON(wire.Object{
				"files": []checkpointChange{{Path: label, Rel: filepath.Join("link", "note.txt"), Before: snapshot("original"), After: snapshot("edited")}},
			}))},
			{ID: alternate, Parent: start, Kind: "tool_result", Payload: json.RawMessage(wire.JSON(wire.Object{
				"files": []checkpointChange{{Path: file, Rel: filepath.Join("project", "note.txt"), Before: snapshot("original"), After: snapshot("alternate")}},
			}))},
		},
	}}
	sid, err := k.Store.ImportAt(t.Context(), cp, cwd)
	if err != nil {
		t.Fatal(err)
	}
	result, err := k.Rewind(sid, start, true, false)
	if err != nil || !slices.Equal(result.Restored, []string{label}) {
		t.Errorf("restored files = %v, want %s (%v)", result.Restored, label, err)
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "original" {
		t.Fatalf("resolved file = %q, want original (%v)", data, err)
	}
	if result, err := k.Rewind(sid, alternate, true, false); err != nil || !slices.Equal(result.Restored, []string{file}) {
		t.Fatalf("restored other branch = %+v, %v", result, err)
	}
	if result, err := k.Rewind(sid, edited, true, false); err != nil || !slices.Equal(result.Restored, []string{file, label}) {
		t.Errorf("switched between branches using distinct paths = %+v, %v", result, err)
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "edited" {
		t.Fatalf("resolved file after switching branches = %q, want edited (%v)", data, err)
	}
	if result, err := k.Rewind(sid, start, true, false); err != nil || !slices.Equal(result.Restored, []string{label}) {
		t.Fatalf("restored branch origin = %+v, %v", result, err)
	}
	writeConfigFixture(t, file, "manual change")
	result, err = k.Rewind(sid, edited, true, false)
	if err != nil || !slices.Equal(result.Conflicts, []string{label}) {
		t.Errorf("conflicting files = %v, want %s (%v)", result.Conflicts, label, err)
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "manual change" {
		t.Fatalf("resolved file = %q, want manual change (%v)", data, err)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(file, 0700); err != nil {
		t.Fatal(err)
	}
	result, err = k.Rewind(sid, start, true, true)
	if err != nil || !slices.Equal(result.Failed, []string{label}) {
		t.Errorf("failed files = %v, want %s (%v)", result.Failed, label, err)
	}
}

func TestRewindImportedCheckpointThroughWorkspaceAlias(t *testing.T) {
	k, dir := mockKernel(t, "")
	ctx := t.Context()
	project := filepath.Join(dir, "project")
	alias := filepath.Join(dir, "workspace-link")
	if err := os.Mkdir(project, 0755); err != nil {
		t.Fatal(err)
	}
	createTestSymlink(t, project, alias)
	file := filepath.Join(project, "notes.txt")
	if err := os.WriteFile(file, []byte("child edit"), 0644); err != nil {
		t.Fatal(err)
	}
	const sid, child = "s_alias_root", "s_alias_child"
	const start, modified, alternate, childEdit = "e_alias_base", "e_alias_main", "e_alias_alt", "e_alias_child"
	event := func(id, parent, kind string, payload wire.Object) Event {
		return Event{ID: id, Parent: parent, Kind: kind, Payload: json.RawMessage(wire.JSON(payload))}
	}
	change := func(path, after string) []Change {
		return []Change{{Path: path, Existed: true, Before: []byte("original"), After: []byte(after), Mode: 0644}}
	}
	cp := Checkpoint{
		Session: CheckpointSession{
			Session: Session{ID: sid, CWD: alias, Head: modified},
			Events: []Event{
				event(start, "", "user", wire.Object{"text": "Before the edit"}),
				event(modified, start, "tool_result", wire.Object{"child": child}),
				event(alternate, start, "tool_result", wire.Object{"files": change(file, "other branch")}),
			},
		},
		Children: []CheckpointSession{{
			Session: Session{ID: child, ParentSession: sid, CWD: alias, Head: childEdit},
			Events:  []Event{event(childEdit, "", "tool_result", wire.Object{"files": change(filepath.Join(alias, "notes.txt"), "child edit")})},
		}},
	}
	doc, err := json.Marshal(cp)
	if err != nil {
		t.Fatal(err)
	}
	var portable Checkpoint
	if err := json.Unmarshal(doc, &portable); err != nil {
		t.Fatal(err)
	}
	if id, err := k.Store.Import(ctx, portable); err != nil || id != sid {
		t.Fatalf("imported %q: %v", id, err)
	}
	for _, step := range []struct{ target, want string }{
		{start, "original"}, {alternate, "other branch"}, {modified, "child edit"}, {alternate, "other branch"},
	} {
		result, err := k.Rewind(sid, step.target, true, false)
		if err != nil || len(result.Restored) != 1 || result.Restored[0] != file || len(result.Failed)+len(result.Conflicts) != 0 {
			t.Fatalf("rewind to %s: %+v: %v", step.target, result, err)
		}
		if data, err := os.ReadFile(file); err != nil || string(data) != step.want {
			t.Fatalf("rewind to %s: got %q, want %q: %v", step.target, data, step.want, err)
		}
	}
	saved := filepath.Join(project, "saved.txt")
	if err := os.Rename(file, saved); err != nil {
		t.Fatal(err)
	}
	createTestSymlink(t, saved, file)
	result, err := k.Rewind(sid, start, true, true)
	if err != nil || len(result.Restored) != 0 || len(result.Failed) != 1 {
		t.Fatalf("rewind with a linked file: %+v: %v", result, err)
	}
	if info, err := os.Lstat(file); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the file link was changed: %v", err)
	}
	if data, err := os.ReadFile(saved); err != nil || string(data) != "other branch" {
		t.Fatalf("the linked file was changed: %q: %v", data, err)
	}
}
