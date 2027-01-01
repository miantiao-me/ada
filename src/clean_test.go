package ada

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

func TestCleanSessionTrees(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	db := filepath.Join(dir, "ada.db")
	store, err := OpenStore(db)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	newSession := func(parent, kind string) Session {
		t.Helper()
		s, err := store.NewChild(dir, parent, "", "")
		if err != nil {
			t.Fatal(err)
		}
		event, err := store.Append(ctx, s.ID, kind, wire.Object{}, 0, 0, false)
		if err != nil {
			t.Fatal(err)
		}
		s.Head = event.ID
		return s
	}
	remove := newSession("", "user")
	child := newSession(remove.ID, "assistant")
	if _, err := store.db.Exec("INSERT INTO ada_activity VALUES (?,1,?,'','idle','')", NewID("run"), child.ID); err != nil {
		t.Fatal(err)
	}
	keep := newSession("", "user")
	active := newSession("", "user")
	busy := newSession(active.ID, "user")
	wait := newSession("", "waiting")
	if _, err := store.Append(ctx, wait.ID, "model_usage", wire.Object{}, 4, 1, false); err != nil {
		t.Fatal(err)
	}
	interrupted := newSession("", "user")
	if _, err := store.db.Exec("INSERT INTO ada_activity VALUES (?,1,?,'','running',?)", NewID("run"), interrupted.ID, interrupted.Head); err != nil {
		t.Fatal(err)
	}
	for _, pair := range []struct {
		session Session
		after   string
	}{{child, "discard"}, {keep, "keep"}} {
		change := Change{Path: filepath.Join(dir, "file"), Existed: true, Before: []byte("shared"), After: []byte(pair.after)}
		if _, err := store.recordToolResult(ctx, pair.session, "tool_result", wire.Object{}, &change, false); err != nil {
			t.Fatal(err)
		}
	}
	for _, space := range []string{remove.ID, child.ID, "project:" + dir} {
		if _, err := store.db.Exec(`INSERT INTO ada_state VALUES (?,'plugin','key','value')`, space); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-31 * 24 * time.Hour).UnixNano()
	if _, err := store.db.Exec("UPDATE sessions SET created_ns=?", old); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec("UPDATE events SET ts_ns=?", old); err != nil {
		t.Fatal(err)
	}
	recent := newSession(keep.ID, "user")
	if _, err := store.Append(ctx, recent.ID, "assistant", wire.Object{}, 42, 9, false); err != nil {
		t.Fatal(err)
	}
	other, err := OpenStore(db)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	unlock, err := other.lockSession(busy.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if _, err := store.db.Exec(`CREATE TRIGGER fail_delete BEFORE DELETE ON sessions BEGIN SELECT RAISE(ABORT, 'fixture'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Clean(ctx, dir, CleanOptions{Days: 30, Confirm: true}); err == nil {
		t.Fatal("clean unexpectedly succeeded")
	}
	if _, err := store.snapshot(snapshotHash([]byte("discard"))); err != nil {
		t.Fatalf("failed deletion lost a snapshot: %v", err)
	}
	if _, err := store.db.Exec("DROP TRIGGER fail_delete"); err != nil {
		t.Fatal(err)
	}
	for _, confirm := range []bool{false, true} {
		result, err := store.Clean(ctx, dir, CleanOptions{Days: 30, Confirm: confirm})
		if err != nil || !slices.Equal(result.Sessions, []string{remove.ID}) || result.Children != 1 || result.Skipped != 3 {
			t.Fatalf("confirm=%t: %+v, %v", confirm, result, err)
		}
		for _, s := range []Session{remove, child, keep, recent, active, busy, wait, interrupted} {
			deleted := confirm && (s.ID == remove.ID || s.ID == child.ID)
			_, err := store.Session(s.ID)
			if deleted && !errors.Is(err, ErrNotFound) || !deleted && err != nil {
				t.Errorf("session %s, deleted=%t: %v", s.ID, deleted, err)
			}
		}
	}
	for _, text := range []string{"shared", "keep", "discard"} {
		data, err := store.snapshot(snapshotHash([]byte(text)))
		if text == "discard" && !errors.Is(err, ErrNotFound) || text != "discard" && string(data) != text {
			t.Errorf("snapshot %s: %q, %v", text, data, err)
		}
	}
	var states int
	if err := store.db.QueryRow("SELECT count(*) FROM ada_state").Scan(&states); err != nil || states != 1 {
		t.Fatalf("remaining states: %d, %v", states, err)
	}
	if events, err := store.Events(child.ID, false); err != nil || len(events) != 0 {
		t.Fatalf("deleted child history = %v, %v", events, err)
	}
	var stale int
	if err := store.db.QueryRow("SELECT count(*) FROM ada_activity WHERE session=?", child.ID).Scan(&stale); err != nil || stale != 0 {
		t.Fatalf("stale activity = %d, %v", stale, err)
	}
}

func TestCleanInheritedHistory(t *testing.T) {
	ctx := t.Context()
	store, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	importRoot := func(id, head, parent string, own bool) {
		t.Helper()
		session := CheckpointSession{Session: Session{ID: id, Head: head}}
		if own {
			session.Events = []Event{{ID: head, Parent: parent, Kind: "user", Payload: json.RawMessage(`{}`)}}
		}
		if _, err := store.Import(ctx, Checkpoint{Format: checkpointFormat, Version: checkpointVersion, Session: session}); err != nil {
			t.Fatal(err)
		}
	}
	importRoot("s_a", "e_a", "", true)
	importRoot("s_b", "e_b", "e_a", true)
	importRoot("s_c", "e_c", "", true)
	importRoot("s_d", "e_b", "", false)
	for _, confirm := range []bool{false, true} {
		result, err := store.Clean(ctx, "", CleanOptions{Keep: 1, Confirm: confirm})
		if err != nil || !slices.Equal(result.Sessions, []string{"s_c"}) || result.Skipped != 2 {
			t.Fatalf("confirm=%t: %+v, %v", confirm, result, err)
		}
	}
	if path, err := store.Events("s_d", true); err != nil || len(path) != 2 {
		t.Fatalf("inherited history: %+v, %v", path, err)
	}
	importRoot("s_e", "e_e", "", true)
	result, err := store.Clean(ctx, "", CleanOptions{Keep: 1, Confirm: true})
	if err != nil || len(result.Sessions) != 3 || result.Skipped != 0 {
		t.Fatalf("removing the entire chain: %+v, %v", result, err)
	}
}
