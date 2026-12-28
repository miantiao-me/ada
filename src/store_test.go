package ada

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/miantiao-me/ada/src/plane"
	"github.com/miantiao-me/ada/src/wire"
)

func TestHeadPathRefreshFollowsSessionBranch(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenStore(filepath.Join(dir, "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	session, err := store.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	appendPrompt := func(sid, text string) Event {
		t.Helper()
		event, err := store.Append(t.Context(), sid, "user", wire.Object{"text": text}, 0, 0, false)
		if err != nil {
			t.Fatal(err)
		}
		return event
	}
	check := func(sid string, previous []Event, want ...string) []Event {
		t.Helper()
		path, err := store.headPath(sid, previous)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, event := range path {
			got = append(got, event.ID)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("branch = %q, want %q", got, want)
		}
		return path
	}
	root := appendPrompt(session.ID, "First prompt")
	path := check(session.ID, nil, root.ID)
	check(session.ID, path, root.ID)
	old := appendPrompt(session.ID, "Old branch")
	path = check(session.ID, path, root.ID, old.ID)
	if err := store.MoveHead(session.ID, root.ID); err != nil {
		t.Fatal(err)
	}
	branch := appendPrompt(session.ID, "New branch")
	path = check(session.ID, path, root.ID, branch.ID)
	child, err := store.NewChild(dir, session.ID, branch.ID, "general")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Fork(child.ID, branch.ID); err != nil {
		t.Fatal(err)
	}
	leaf := appendPrompt(child.ID, "Inherited branch")
	childPath := check(child.ID, path, root.ID, branch.ID, leaf.ID)
	if err := store.MoveHead(child.ID, ""); err != nil {
		t.Fatal(err)
	}
	check(child.ID, childPath)
}

func TestOpenReadOnlySessionStore(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "saved sessions.db")
	store, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	session, err := store.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	event, err := store.Append(t.Context(), session.ID, "user", wire.Object{"text": "Saved question."}, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0600) })
	if f, err := os.OpenFile(path, os.O_RDWR, 0); err == nil {
		_ = f.Close()
		t.Skip("file permissions allow a writable connection to the fixture")
	} else if !errors.Is(err, os.ErrPermission) {
		t.Fatal(err)
	}

	reader, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	rows, err := reader.List("", "", 30)
	if err != nil || len(rows) != 1 || rows[0].Head != event.ID {
		t.Fatalf("sessions from read-only store: %+v, %v", rows, err)
	}
	tree, err := reader.Tree(rows[0])
	if err != nil || !strings.Contains(tree, "Saved question.") {
		t.Fatalf("tree from read-only store: %q, %v", tree, err)
	}
	cp, err := reader.Checkpoint(session.ID)
	if err != nil || len(cp.Session.Events) != 1 || cp.Session.Events[0].ID != event.ID {
		t.Fatalf("checkpoint from read-only store: %+v, %v", cp, err)
	}
	if err := reader.MoveHead(session.ID, ""); err == nil {
		t.Fatal("moved the head of a read-only session")
	}
}

func TestStorePageSizeOnCreationAndReopen(t *testing.T) {
	for _, existing := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "sessions.db")
		want := 1024
		if existing {
			want = 4096
			db, err := sql.Open("sqlite3", path)
			if err != nil {
				t.Fatal(err)
			}
			_, err = db.Exec("PRAGMA page_size=4096; CREATE TABLE fixture(x)")
			if closeErr := db.Close(); err != nil || closeErr != nil {
				t.Fatal(err, closeErr)
			}
		}
		store, err := OpenStore(path)
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		var size int
		if err := store.db.QueryRow("PRAGMA page_size").Scan(&size); err != nil || size != want {
			t.Fatalf("existing=%t: page size %d, want %d: %v", existing, size, want, err)
		}
	}
}

func TestOpenStoreConcurrentInitialization(t *testing.T) {
	dir := t.TempDir()
	const workers = 12
	for trial := range 4 {
		path := filepath.Join(dir, fmt.Sprintf("shared-%d.db", trial))
		start := make(chan struct{})
		opened := make(chan error, workers)
		for range workers {
			go func() {
				<-start
				store, err := OpenStore(path)
				if err == nil {
					_, err = store.NewSession(dir)
					if closeErr := store.Close(); err == nil {
						err = closeErr
					}
				}
				opened <- err
			}()
		}
		close(start)
		for range workers {
			if err := <-opened; err != nil {
				t.Errorf("open shared database %d: %v", trial, err)
			}
		}
	}
}

func TestSessionCostUsesNumericUsageAcrossArchivedBranches(t *testing.T) {
	store, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	costEvent := func(id, parent, kind string, amount any) Event {
		return Event{ID: id, Parent: parent, Kind: kind, Payload: []byte(wire.JSON(wire.Object{
			"usage": wire.Object{"cost_usd": amount},
		}))}
	}
	cp := Checkpoint{
		Format: checkpointFormat, Version: checkpointVersion,
		Session: CheckpointSession{
			Session: Session{ID: "s_cost", Head: "e_summary"},
			Events: []Event{
				costEvent("e_reply", "", "assistant", 0.125),
				costEvent("e_text", "e_reply", "assistant", "37.5"),
				costEvent("e_summary", "e_text", "compaction", 0.25),
				costEvent("e_flag", "e_reply", "assistant", true),
				costEvent("e_old_branch", "e_reply", "assistant", 0.0625),
			},
		},
		Children: []CheckpointSession{{
			Session: Session{ID: "s_child", Head: "e_child", ParentSession: "s_cost", SpawnEvent: "e_reply"},
			Events:  []Event{costEvent("e_child", "e_reply", "assistant", 0.5)},
		}},
	}
	id, err := store.Import(t.Context(), cp)
	if err != nil {
		t.Fatal(err)
	}
	const want = 0.9375
	if got := store.sessionCost(id); got != want {
		t.Errorf("archived session cost = %v, want %v", got, want)
	}
	if _, err := store.db.ExecContext(t.Context(), "UPDATE events SET payload=? WHERE id=?", []byte(`{"usage":`), "e_flag"); err != nil {
		t.Fatal(err)
	}
	if got := store.sessionCost(id); got != want {
		t.Errorf("session cost with an unreadable branch event = %v, want %v", got, want)
	}
}

func TestImportedPromptRetryUsesOriginalMessageID(t *testing.T) {
	store, err := OpenStore(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const payload = `{"text":"Saved message","key":"fixture-digest"}`
	cp := Checkpoint{
		Format: checkpointFormat, Version: checkpointVersion,
		Session: CheckpointSession{
			Session: Session{ID: "s_fixture", Head: "e_second"},
			Events: []Event{
				{ID: "e_first", Kind: "user", Time: 100, Payload: []byte(payload)},
				{ID: "e_second", Kind: "user", Time: 2, Payload: []byte(payload)},
			},
		},
	}
	id, err := store.Import(t.Context(), cp)
	if err != nil {
		t.Fatal(err)
	}
	if mid, err := store.promptByKey(t.Context(), id, "fixture-digest"); err != nil || mid != "e_first" {
		t.Fatalf("retry resolved to %q, error %v", mid, err)
	}
}

func TestMCPCatalogPublicScopeSurvivesCredentialChange(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()
	const oldKey, newKey, otherKey = "server:old", "server:new", "other:old"
	save := func(key, scope, name string, ttl *int64) {
		t.Helper()
		catalog := plane.Catalog{Scope: scope, TTL: ttl, Tools: []wire.Tool{{
			Name: name, Schema: wire.Object{"type": "object"},
		}}}
		if err := store.SaveMCPCatalog(ctx, "fixture", key, catalog); err != nil {
			t.Fatal(err)
		}
	}
	check := func(key, name string, includeExpired bool) {
		t.Helper()
		rows, err := store.mcpTools(key, includeExpired)
		if err != nil {
			t.Fatal(err)
		}
		if name == "" && len(rows) == 0 || len(rows) == 1 && rows[0].Name == name {
			return
		}
		t.Fatalf("catalog %q = %v, want %q", key, rows, name)
	}

	save(oldKey, "public", "lookup", nil)
	save(otherKey, "public", "other", nil)
	check(newKey, "lookup", false)
	if schema := store.mcpToolSchema(ctx, newKey, "lookup"); schema["type"] != "object" {
		t.Fatalf("public tool schema = %v", schema)
	}
	check(otherKey, "other", false)

	save(newKey, "private", "lookup_private", nil)
	// A stale public batch must not expose tools hidden by a newer private batch.
	if _, err := store.db.Exec("INSERT INTO ada_mcp_catalog VALUES(?,?,?,?,?,?,?,?)",
		"fixture", oldKey, "lookup", "", `{}`, 1, 0, "public"); err != nil {
		t.Fatal(err)
	}
	check(oldKey, "", true)
	check(newKey, "lookup_private", false)
	if schema := store.mcpToolSchema(ctx, oldKey, "lookup_private"); len(schema) != 0 {
		t.Fatalf("private tool schema from another authorization context = %v", schema)
	}
	if count := store.MCPToolCount("server:"); count != 1 {
		t.Fatalf("tool count = %d, want only the current catalog", count)
	}

	expired := int64(0)
	save(newKey, "public", "lookup", &expired)
	check(oldKey, "", false)
	check(oldKey, "lookup", true)
	if err := store.DropMCPCatalog(oldKey); err != nil {
		t.Fatal(err)
	}
	check(newKey, "", true)
	check(otherKey, "other", false)
}

func TestRepeatedMCPCatalogWritesOnlyChanges(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ttl := int64(0)
	catalog := plane.Catalog{TTL: &ttl, Scope: "private", Tools: []wire.Tool{{Name: "one"}, {Name: "two"}}}
	save := func() int {
		t.Helper()
		if err := store.SaveMCPCatalog(t.Context(), "fixture", "fixture:key", catalog); err != nil {
			t.Fatal(err)
		}
		var n int
		if err := store.db.QueryRow("SELECT total_changes()").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	n := save()
	if save() != n {
		t.Fatal("unchanged zero-TTL catalog was rewritten")
	}
	catalog.Tools[0].Description = "new description"
	if save() != n+1 {
		t.Fatal("expected only one changed tool")
	}
	catalog.Tools = catalog.Tools[:1]
	if save() != n+2 {
		t.Fatal("expected only the removed tool to change")
	}
	ttl = 60000
	save()
	tools, err := store.MCPTools("fixture:key")
	if err != nil || len(tools) != 1 || tools[0].Description != "new description" {
		t.Fatal(tools, err)
	}
	catalog.Tools = nil
	save()
	if store.MCPToolCount("fixture:") != 0 {
		t.Fatal("stale catalog")
	}
}
