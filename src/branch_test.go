package ada

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/miantiao-me/ada/src/wire"
)

func TestCloneForkedAgentConversation(t *testing.T) {
	k, dir := mockKernel(t, `{"text":"answer A"}
{"tool":"agent","input":{"profile":"general","context":"fork","description":"delegate","task":"C"}}
{"agent":"general","text":"D"}
{"text":"E"}
{"text":"answer F"}
`, func(c *Config) { c.Titles = false })
	ctx := t.Context()
	parent, err := k.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"A", "B"} {
		if _, err := k.Prompt(ctx, parent.ID, Prompt{Text: text}); err != nil {
			t.Fatal(err)
		}
	}
	children, err := k.Store.Children(parent.ID)
	if err != nil || len(children) != 1 {
		t.Fatalf("forked agents = %v, %v", children, err)
	}
	clone, err := k.Branch(ctx, children[0].ID, "", true, false)
	if err != nil {
		t.Fatal(err)
	}
	want, err := k.ExportSession(children[0].ID, "markdown")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := k.ExportSession(clone.ID, "markdown"); err != nil || got != want {
		t.Errorf("clone transcript = %q, %v, want %q", got, err, want)
	}
	k.llm.record = filepath.Join(dir, "continuation.jsonl")
	if _, err := k.Prompt(ctx, clone.ID, Prompt{Text: "F"}); err != nil {
		t.Fatal(err)
	}
	request, err := os.ReadFile(k.llm.record)
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, message := range wire.Arr(wire.ParseExact(request)["messages"]) {
		for _, block := range wire.Arr(wire.Obj(message)["content"]) {
			if part := wire.Obj(block); part["type"] == "text" {
				texts = append(texts, wire.Str(part["text"]))
			}
		}
	}
	if !slices.Equal(texts, []string{"A", "answer A", "B", "D", "F"}) {
		t.Fatalf("continuation messages = %q", texts)
	}
}

func TestCloneKeepsInheritedHeadAndAlternatePath(t *testing.T) {
	k, _ := mockKernel(t, "")
	// Both paths inherit a shared root whose ID sorts after its children.
	const fixture = `{
		"format":"ada-checkpoint","version":2,"session":{"id":"s_parent","head":"e_later"},
		"events":[
			{"id":"e_root","kind":"user","payload":{"text":"base","key":"original"}},
			{"id":"e_left","parent_id":"e_root","kind":"user","payload":{"text":"left"}},
			{"id":"e_right","parent_id":"e_root","kind":"user","payload":{"text":"right"}},
			{"id":"e_later","parent_id":"e_left","kind":"user","payload":{"text":"unrelated"}}
		],
		"children":[{
			"session":{"id":"s_child","parent_session":"s_parent","head":"e_left"},
			"events":[{"id":"e_child","parent_id":"e_right","kind":"user","payload":{"text":"child"}}]
		}]
	}`
	var cp Checkpoint
	if err := json.Unmarshal([]byte(fixture), &cp); err != nil {
		t.Fatal(err)
	}
	if _, err := k.Store.Import(t.Context(), cp); err != nil {
		t.Fatal(err)
	}
	clone, err := k.Branch(t.Context(), "s_child", "", true, false)
	if err != nil {
		t.Fatal(err)
	}
	events, err := k.Store.Events(clone.ID, false)
	if err != nil || len(events) != 4 {
		t.Fatalf("clone events = %v, %v", events, err)
	}
	byText := map[string]Event{}
	for _, e := range events {
		byText[transcript(e)] = e
		if wire.ParseExact(e.Payload)["key"] != nil {
			t.Error("clone retained the original prompt key")
		}
	}
	base := byText["base"].ID
	if base == "" || clone.Head == "" || clone.Head != byText["left"].ID || byText["left"].Parent != base ||
		byText["right"].Parent != base || byText["child"].Parent != byText["right"].ID {
		t.Fatalf("clone head %q and paths %v", clone.Head, byText)
	}
}

func TestBranchCannotUndoOriginalAgentChanges(t *testing.T) {
	k, dir := mockKernel(t, "")
	s, err := k.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	path := filepath.Join(dir, "answer")
	if err := os.WriteFile(path, []byte("42"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := k.Store.Append(ctx, s.ID, "agent_spawn", wire.Object{"child": "original-child", "agent": "general"}, 0, 0, false); err != nil {
		t.Fatal(err)
	}
	if _, err := k.Store.recordToolResult(ctx, s, "agent_report", wire.Object{"report": "done", "agent_id": "original-child"}, &Change{Path: path, After: []byte("42")}, true); err != nil {
		t.Fatal(err)
	}
	s, err = k.Store.Session(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	child, err := k.Store.NewChild(dir, s.ID, "", "general")
	if err != nil {
		t.Fatal(err)
	}
	if err := k.Store.Fork(child.ID, s.Head); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id    string
		clone bool
	}{{s.ID, false}, {s.ID, true}, {child.ID, true}} {
		b, err := k.Branch(ctx, tc.id, "", tc.clone, false)
		if err != nil {
			t.Fatal(err)
		}
		events, err := k.Store.Events(b.ID, true)
		if err != nil || len(events) != 2 {
			t.Fatal(events, err)
		}
		if wire.ParseExact(events[0].Payload)["child"] != nil {
			t.Error("branch advertised the original child")
		}
		if report := wire.ParseExact(events[1].Payload); report["report"] != "done" || report["files"] != nil {
			t.Errorf("expected report without file snapshots, got %v", report)
		}
		if _, err := k.Rewind(b.ID, "", true, false); err != nil {
			t.Fatal(err)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != "42" {
			t.Fatalf("rewind of copy from %s (clone=%v) modified the original file: %q %v", tc.id, tc.clone, data, err)
		}
	}
	if _, err := k.Rewind(s.ID, "", true, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("original session did not retain undo rights: %v", err)
	}
}
