package ada

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/miantiao-me/ada/src/wire"
)

func TestBranchStateFollowsCrossSessionAncestors(t *testing.T) {
	store, parent := storeSessionFixture(t, ":memory:")
	k := &Kernel{Store: store}
	ctx := t.Context()
	const plugin = "fixture"
	value := json.Number("9007199254740993")
	base, err := store.Append(ctx, parent.ID, "plugin_state", wire.Object{"plugin": plugin, "key": "k", "value": value}, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Append(ctx, parent.ID, "plugin_state", wire.Object{"plugin": plugin, "key": "k", "value": "later"}, 0, 0, false); err != nil {
		t.Fatal(err)
	}
	child, err := store.NewChild(parent.CWD, parent.ID, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Fork(child.ID, base.ID); err != nil {
		t.Fatal(err)
	}
	scope := Scope{Session: child, state: &scopeState{}}
	state := func(name, key string, want any, set ...any) {
		t.Helper()
		in := wire.Object{"scope": "branch", "key": key}
		if len(set) != 0 {
			in["value"] = set[0]
		}
		got, err := k.stateValue(ctx, scope, name, in)
		if err != nil || got != want {
			t.Fatalf("state(%s, %s) = %#v, %v, want %#v", name, key, got, err, want)
		}
	}
	state(plugin, "k", value)
	state(plugin, "k", value, value)
	state(plugin, "missing", nil)
	state("other", "k", "different plugin", "different plugin")
	state(plugin, "other", "different key", "different key")
	fork, err := store.Append(ctx, child.ID, "context", wire.Object{}, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	state(plugin, "k", value)
	state(plugin, "k", "left", "left")
	left, err := store.Session(child.ID)
	if err != nil || left.Events != 4 {
		t.Fatalf("same-value write changed the branch: %+v, %v", left, err)
	}
	if err := store.MoveHead(child.ID, fork.ID); err != nil {
		t.Fatal(err)
	}
	state(plugin, "k", value)
	state(plugin, "k", nil, nil)
	state(plugin, "k", nil)
	if err := store.MoveHead(child.ID, left.Head); err != nil {
		t.Fatal(err)
	}
	state(plugin, "k", "left")
	clone, err := k.Branch(ctx, child.ID, "", true, false)
	if err != nil {
		t.Fatal(err)
	}
	scope.Session = clone
	state(plugin, "k", "left")
	if _, err := k.stateValue(ctx, scope, plugin, wire.Object{"scope": "branch", "session_id": parent.ID, "key": "k"}); err == nil {
		t.Fatal("allowed another session's state")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := k.stateValue(canceled, scope, plugin, wire.Object{"scope": "branch", "key": "k"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled read = %v", err)
	}
}

func TestCloneKeepsEventFieldsAndRollsBackOnConflict(t *testing.T) {
	store, source := storeSessionFixture(t, ":memory:")
	k := &Kernel{Store: store}
	ctx := t.Context()
	first, err := store.Append(ctx, source.ID, "context", wire.Object{"text": "root"}, 11, 17, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec("UPDATE events SET plugin_id='fixture' WHERE id=?", first.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Append(ctx, source.ID, "context", wire.Object{"text": "child"}, 0, 0, false); err != nil {
		t.Fatal(err)
	}
	clone, err := k.Branch(ctx, source.ID, "", true, false)
	if err != nil {
		t.Fatal(err)
	}
	events, err := store.Events(clone.ID, true)
	if err != nil || len(events) != 2 {
		t.Fatalf("clone events = %v, %v", events, err)
	}
	root := events[0]
	if root.ID == first.ID || root.Parent != "" || events[1].Parent != root.ID || events[1].ID != clone.Head ||
		root.Session != clone.ID || root.Time != first.Time || root.PluginID != "fixture" || !root.Tainted ||
		root.TokensIn != 11 || root.TokensOut != 17 || string(root.Payload) != string(first.Payload) {
		t.Fatalf("copied fields: %+v", events)
	}
	// Force a duplicate event ID on the second insert. The new session and first event must roll back.
	if _, err := store.db.Exec(`CREATE TEMP TRIGGER duplicate_event AFTER INSERT ON events WHEN NEW.parent_id IS NOT NULL
		BEGIN INSERT INTO events SELECT * FROM events WHERE id=NEW.id; END`); err != nil {
		t.Fatal(err)
	}
	if _, err := k.Branch(ctx, source.ID, "", true, false); err == nil {
		t.Fatal("clone accepted a duplicate event ID")
	}
	var sessions, count int
	if err := store.db.QueryRow(`SELECT (SELECT COUNT(*) FROM sessions), COUNT(*) FROM events`).Scan(&sessions, &count); err != nil || sessions != 2 || count != 4 {
		t.Fatalf("after failed clone: %d sessions, %d events, %v", sessions, count, err)
	}
}
