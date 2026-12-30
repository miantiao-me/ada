package ada

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/miantiao-me/ada/src/wire"
)

func TestRecoveryTracksOnlyLiveCallIDsInOrder(t *testing.T) {
	store, session := storeSessionFixture(t, filepath.Join(t.TempDir(), "sessions.db"))
	k := &Kernel{Store: store}
	anchor, err := store.Append(t.Context(), session.ID, "user", wire.Object{"text": "start"}, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec("INSERT INTO ada_activity(owner,pid,session,parent,state,anchor) VALUES(?,1,?,'','running',?)", NewID("run"), session.ID, anchor.ID); err != nil {
		t.Fatal(err)
	}
	call := func(event, id, tool string) Event {
		calls := []wire.Block{{Type: "tool_use", Name: tool, ID: id}}
		return Event{ID: event, Kind: "assistant", Payload: []byte(wire.JSON(wire.Object{"content": calls}))}
	}
	first, second := call("a", "x", "read"), call("b", "y", "read")
	third, reuse := call("c", "z", "read"), call("d", "x", "read")
	x := Event{Kind: "tool_result", Payload: []byte(`{"tool_use_id":"x"}`)}
	z := Event{Kind: "tool_result", Payload: []byte(`{"tool_use_id":"z"}`)}
	nested := Event{Kind: "tool_result", Payload: []byte(`{"tool_use_id":"y","nested":true}`)}
	claim, err := k.recoveryPoint(session.ID, []Event{anchor, first, second, third, z, nested, x, x, reuse})
	if err != nil {
		t.Fatal(err)
	}
	if len(claim.replay) != 2 || claim.replay[0].ExecutionID != "b.y" || claim.replay[1].ExecutionID != "d.x" ||
		len(claim.executions) != 2 || claim.executions["x"] != "d.x" || claim.executions["y"] != "b.y" {
		t.Fatalf("replay = %+v, executions = %v", claim.replay, claim.executions)
	}
	if _, err := k.recoveryPoint(session.ID, []Event{anchor, first, second, reuse}); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("duplicate live ID at index zero = %v", err)
	}
	if _, err := k.recoveryPoint(session.ID, []Event{anchor, first, x, call("e", "x", "write")}); err == nil || !strings.Contains(err.Error(), "unknown") {
		t.Fatalf("unconfirmed write = %v", err)
	}
}
