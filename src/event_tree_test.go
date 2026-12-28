package ada

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/miantiao-me/ada/src/wire"
)

func TestImportedBranchesFollowEventIDs(t *testing.T) {
	store, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const fixture = `{
	  "format":"ada-checkpoint","version":2,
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
	  "format":"ada-checkpoint","version":2,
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

func TestImportedEventTreeUsesAdaPreviews(t *testing.T) {
	store, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const fixture = `{
	  "format":"ada-checkpoint","version":2,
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
