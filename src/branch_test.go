package ada

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/miantiao-me/ada/src/wire"
)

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
	for _, clone := range []bool{false, true} {
		b, err := k.Branch(ctx, s.ID, "", clone, false)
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
		if wire.ParseExact(events[1].Payload)["report"] != "done" {
			t.Error("lost the original report")
		}
		if _, err := k.Rewind(b.ID, "", true, false); err != nil {
			t.Fatal(err)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != "42" {
			t.Fatalf("rewind of clone=%v modified the original file: %q %v", clone, data, err)
		}
	}
	if _, err := k.Rewind(s.ID, "", true, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("original session did not retain undo rights: %v", err)
	}
}
