package ada

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

func storeSessionFixture(t *testing.T, path string) (*Store, Session) {
	t.Helper()
	store, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	session, err := store.NewSession(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return store, session
}

func TestCheckpointReadsCommittedWALDuringWrite(t *testing.T) {
	store, session := storeSessionFixture(t, filepath.Join(t.TempDir(), "saved #100%.db"))
	ctx := t.Context()
	first, err := store.Append(ctx, session.ID, "user", wire.Object{"text": "first"}, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	// Keep the sole writer busy with a newer head throughout the export.
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	second := Event{ID: newStoredID("e"), Session: session.ID, Kind: "user", Payload: []byte(`{"text":"second"}`)}
	if err := store.appendEvent(ctx, tx, &second); err != nil {
		t.Fatal(err)
	}
	export, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cp, err := store.checkpoint(export, session.ID)
	if err != nil || cp.Session.Session.Head != first.ID || len(cp.Session.Events) != 1 || cp.Session.Events[0].ID != first.ID {
		t.Fatalf("checkpoint during write = %+v, %v", cp.Session, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	cp, err = store.Checkpoint(session.ID)
	if err != nil || cp.Session.Session.Head != second.ID || len(cp.Session.Events) != 2 {
		t.Fatalf("checkpoint after commit = %+v, %v", cp.Session, err)
	}
}

func TestCheckpointRejectsReplacedDatabase(t *testing.T) {
	dir := t.TempDir()
	live := filepath.Join(dir, "live")
	path := filepath.Join(live, "sessions.db")
	store, session := storeSessionFixture(t, path)
	reader, err := store.openReadOnly()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	// Move the WAL and shared memory with the database. Leave the reader lazy.
	if err := os.Rename(live, filepath.Join(dir, "old")); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("cannot move an open database: %v", err)
		}
		t.Fatal(err)
	}
	if _, err := store.Checkpoint(session.ID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing database: %v", err)
	}
	replacement, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer replacement.Close()
	session.Title = "different database"
	if _, err := replacement.insertSession(t.Context(), replacement.db, session, false); err != nil {
		t.Fatal(err)
	}
	for _, s := range []*Store{store, reader} {
		if cp, err := s.Checkpoint(session.ID); err == nil || cp.Session.Session.ID != "" {
			t.Fatalf("exported from a replaced path: %+v, %v", cp.Session, err)
		}
	}
	// RPC can look up a session before exporting it. A lazy connection opened
	// during a swap must not retain the replacement when the path is restored.
	if got, err := reader.Session(session.ID); err == nil {
		t.Errorf("read session from replacement: %+v", got)
	}
	if err := os.Rename(live, filepath.Join(dir, "replacement")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, "old"), live); err != nil {
		t.Fatal(err)
	}
	if cp, err := reader.Checkpoint(session.ID); err != nil || cp.Session.Session.ID != session.ID || cp.Session.Session.Title != "" {
		t.Fatalf("export after restoring the original database: %+v, %v", cp.Session, err)
	}
}

func TestCheckpointHonorsCancellationAndClose(t *testing.T) {
	store, session := storeSessionFixture(t, filepath.Join(t.TempDir(), "sessions.db"))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := store.checkpoint(ctx, session.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled checkpoint = %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Checkpoint(session.ID); err == nil {
		t.Fatal("checkpoint reopened a closed store")
	}
}

func TestCheckpointReusesLocalAndReadOnlyStores(t *testing.T) {
	for _, path := range []string{"", ":memory:", filepath.Join(t.TempDir(), "readonly.db")} {
		store, session := storeSessionFixture(t, path)
		reader, err := store.openReadOnly()
		if err != nil {
			t.Fatal(err)
		}
		if reader != store {
			defer reader.Close()
		}
		for range 2 {
			if cp, err := reader.Checkpoint(session.ID); err != nil || cp.Session.Session.ID != session.ID {
				t.Fatalf("checkpoint from %q = %+v, %v", path, cp.Session, err)
			}
		}
	}
}
