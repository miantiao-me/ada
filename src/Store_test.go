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
	// A database created by Oi gets Ada's extra tables when Ada first opens it for writing.
	if _, err := store.db.Exec("DROP TABLE ada_mcp_catalog"); err != nil {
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
					var version int
					err = store.db.QueryRow("PRAGMA user_version").Scan(&version)
					if err == nil && version != 4 {
						err = fmt.Errorf("schema version = %d, want 4 for Oi v0.1.22", version)
					}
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
		Format: checkpointFormat, Version: 3,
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
		Format: checkpointFormat, Version: 3,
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

func TestOpenEarlierOiStores(t *testing.T) {
	const original = `
		CREATE TABLE sessions (id TEXT PRIMARY KEY, created_ns INTEGER NOT NULL, head TEXT,
			cwd TEXT NOT NULL, title TEXT NOT NULL DEFAULT '');
		CREATE TABLE events (id TEXT PRIMARY KEY, parent_id TEXT REFERENCES events(id), session_id TEXT NOT NULL,
			ts_ns INTEGER NOT NULL, kind TEXT NOT NULL, plugin_id TEXT, tokens_in INTEGER DEFAULT 0,
			tokens_out INTEGER DEFAULT 0, tainted INTEGER DEFAULT 0, payload BLOB NOT NULL);
		CREATE TABLE mcp_catalog (server TEXT NOT NULL, name TEXT NOT NULL, description TEXT NOT NULL,
			schema TEXT NOT NULL, fetched_ns INTEGER NOT NULL, PRIMARY KEY(server,name));
		INSERT INTO sessions (id,created_ns,head,cwd,title) VALUES ('s_saved',10,'e_saved',?,'Saved session');
		INSERT INTO events (id,session_id,ts_ns,kind,payload) VALUES ('e_saved','s_saved',10,'user','{"text":"Saved prompt"}');
		INSERT INTO mcp_catalog VALUES ('example','saved_tool','Saved tool','{}',10);
	`
	migrations := []string{
		`ALTER TABLE sessions ADD COLUMN parent_session TEXT;
		 ALTER TABLE sessions ADD COLUMN spawn_event TEXT;
		 ALTER TABLE sessions ADD COLUMN agent TEXT;
		 CREATE INDEX idx_sessions_parent ON sessions(parent_session);`,
		`CREATE TABLE blobs (hash TEXT PRIMARY KEY, size INTEGER NOT NULL, data BLOB NOT NULL);`,
		`CREATE TABLE projects (path TEXT PRIMARY KEY, added_ns INTEGER NOT NULL, removed INTEGER NOT NULL DEFAULT 0);`,
	}
	for version := range len(migrations) + 1 {
		t.Run(fmt.Sprintf("v%d", version), func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "oi.db")
			fixture, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer fixture.Close()
			if _, err := fixture.Exec(original+strings.Join(migrations[:version], "")+fmt.Sprintf("PRAGMA user_version=%d", version), dir); err != nil {
				t.Fatal(err)
			}
			store, err := OpenStore(path)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()

			var upgraded int
			if err := store.db.QueryRow("PRAGMA user_version").Scan(&upgraded); err != nil || upgraded != 4 {
				t.Fatalf("schema version = %d, error = %v, want 4", upgraded, err)
			}
			cp, err := store.Checkpoint("s_saved")
			if err != nil || cp.Session.Session.Head != "e_saved" || len(cp.Session.Events) != 1 ||
				wire.Parse(string(cp.Session.Events[0].Payload))["text"] != "Saved prompt" {
				t.Fatalf("migrated checkpoint = %+v, %v", cp, err)
			}
			var tool, scope, authHash string
			var expires int
			if err := fixture.QueryRow(`SELECT name,expires_ns,cache_scope,auth_hash FROM mcp_catalog`).Scan(&tool, &expires, &scope, &authHash); err != nil ||
				tool != "saved_tool" || expires != 0 || scope != "" || authHash != "" {
				t.Fatalf("migrated catalog = %q, %d, %q, %q, %v", tool, expires, scope, authHash, err)
			}
			child, err := store.NewChild(dir, "s_saved", "e_saved", "explore")
			if err != nil {
				t.Fatal(err)
			}
			children, err := store.Children("s_saved")
			if err != nil || len(children) != 1 || children[0].ID != child.ID || children[0].SpawnEvent != "e_saved" || children[0].Agent != "explore" {
				t.Fatalf("children after migration = %+v, %v", children, err)
			}
		})
	}
}

func TestOpenOiStore(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "oi.db")
	fixture, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fixture.Close() })
	_, err = fixture.Exec(`
		PRAGMA user_version = 4;
		CREATE TABLE sessions (
			id TEXT PRIMARY KEY, created_ns INTEGER NOT NULL, head TEXT,
			cwd TEXT NOT NULL, title TEXT NOT NULL DEFAULT '',
			parent_session TEXT, spawn_event TEXT, agent TEXT
		);
		CREATE TABLE events (
			id TEXT PRIMARY KEY, parent_id TEXT REFERENCES events(id), session_id TEXT NOT NULL,
			ts_ns INTEGER NOT NULL, kind TEXT NOT NULL, plugin_id TEXT, tokens_in INTEGER DEFAULT 0,
			tokens_out INTEGER DEFAULT 0, tainted INTEGER DEFAULT 0, payload BLOB NOT NULL
		);
		CREATE TABLE projects (path TEXT PRIMARY KEY, added_ns INTEGER NOT NULL, removed INTEGER NOT NULL DEFAULT 0);
		CREATE TABLE mcp_catalog (
			server TEXT NOT NULL, name TEXT NOT NULL, description TEXT NOT NULL, schema TEXT NOT NULL,
			fetched_ns INTEGER NOT NULL, expires_ns INTEGER NOT NULL DEFAULT 0,
			cache_scope TEXT NOT NULL DEFAULT '', auth_hash TEXT NOT NULL DEFAULT '', PRIMARY KEY(server,name)
		);
		INSERT INTO sessions (id, created_ns, head, cwd) VALUES ('s_old', 10, 'e_old', ?), ('s_empty', 20, NULL, ?);
		INSERT INTO events (id, session_id, ts_ns, kind, payload) VALUES ('e_old', 's_old', 10, 'user', '{"text":"An Oi prompt"}');
		INSERT INTO projects (path, added_ns) VALUES (?, 40);
		INSERT INTO mcp_catalog (server,name,description,schema,fetched_ns,cache_scope,auth_hash)
			VALUES ('example','old_tool','Fixture tool','{}',10,'private','fixture-hash');`, dir, dir, dir)
	if err != nil {
		t.Fatal(err)
	}
	store, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()
	const payload = `{"text":"An Ada prompt"}`
	sessions, err := store.List(dir, "", 10)
	if err != nil || len(sessions) != 2 || sessions[0].ID != "s_old" || sessions[0].Head != "e_old" || sessions[1].Head != "" {
		t.Fatalf("Oi sessions = %+v, %v", sessions, err)
	}
	continued, err := store.Append(ctx, "s_old", "user", wire.Parse(payload), 0, 0, false)
	if err != nil || continued.Parent != "e_old" {
		t.Fatalf("continue Oi session = %+v, %v", continued, err)
	}
	var noPlugin bool
	if err := fixture.QueryRow("SELECT plugin_id IS NULL FROM events WHERE id=?", continued.ID).Scan(&noPlugin); err != nil || !noPlugin {
		t.Fatalf("absent plugin in the shared store = %v, error %v", noPlugin, err)
	}
	if events, err := store.Events("s_old", true); err != nil || len(events) != 2 || events[0].ID != "e_old" || events[1].ID != continued.ID {
		t.Fatalf("Oi branch = %+v, %v", events, err)
	}
	if _, err := store.Append(ctx, "s_empty", "user", wire.Parse(payload), 0, 0, false); err != nil {
		t.Fatalf("continue empty Oi session: %v", err)
	}
	checkEmptySessionFields := func(id string) {
		t.Helper()
		var empty bool
		if err := fixture.QueryRow(`SELECT head IS NULL AND parent_session IS NULL AND spawn_event IS NULL AND agent IS NULL
			FROM sessions WHERE id=?`, id).Scan(&empty); err != nil || !empty {
			t.Fatalf("absent session fields for %s = %v, error %v", id, empty, err)
		}
	}
	if err := store.MoveHead("s_empty", ""); err != nil {
		t.Fatal(err)
	}
	checkEmptySessionFields("s_empty")
	if _, err := store.Import(ctx, Checkpoint{Format: checkpointFormat, Version: 3, Session: CheckpointSession{
		Session: Session{ID: "s_import_empty", CWD: dir},
	}}); err != nil {
		t.Fatal(err)
	}
	checkEmptySessionFields("s_import_empty")
	newSession, err := store.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	checkEmptySessionFields(newSession.ID)
	abandoned, err := store.Append(ctx, newSession.ID, "user", wire.Parse(payload), 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.abandonPrompt(ctx, abandoned); err != nil {
		t.Fatal(err)
	}
	checkEmptySessionFields(newSession.ID)
	cp := Checkpoint{Format: checkpointFormat, Version: 3, Session: CheckpointSession{
		Session: Session{ID: "s_import", CWD: dir, Head: "e_import_leaf"},
		Events: []Event{
			{ID: "e_import_leaf", Parent: "e_import_root", Kind: "user", Payload: []byte(payload)},
			{ID: "e_import_root", Kind: "user", Payload: []byte(payload)},
		},
	}}
	if _, err := store.Import(ctx, cp); err != nil {
		t.Fatalf("import a checkpoint into the Oi store: %v", err)
	}
	if events, err := store.Events("s_import", true); err != nil || len(events) != 2 || events[0].ID != "e_import_root" || events[1].ID != "e_import_leaf" {
		t.Fatalf("imported branch = %+v, %v", events, err)
	}
	if err := store.SaveMCPCatalog(ctx, "example", "scope", plane.Catalog{Tools: []wire.Tool{{Name: "new_tool"}}}); err != nil {
		t.Fatal(err)
	}
	if tools, err := store.MCPTools("scope"); err != nil || len(tools) != 1 || tools[0].Name != "new_tool" {
		t.Fatalf("Ada cache in Oi store = %+v, %v", tools, err)
	}
	var oldTool, authHash string
	if err := fixture.QueryRow("SELECT name,auth_hash FROM mcp_catalog WHERE server='example'").Scan(&oldTool, &authHash); err != nil || oldTool != "old_tool" || authHash != "fixture-hash" {
		t.Fatalf("Oi cache = %q, %q, %v", oldTool, authHash, err)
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
	// Simulate an older cache that kept its earlier public batch after a refresh.
	if _, err := store.db.Exec("INSERT INTO "+store.mcpCatalog+" VALUES(?,?,?,?,?,?,?,?)",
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

func TestStoreWritesRequiredFieldsInEarlierAdaDatabases(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "legacy.db")
	fixture, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer fixture.Close()
	if _, err := fixture.Exec(`
		CREATE TABLE sessions (id TEXT PRIMARY KEY, created_ns INTEGER NOT NULL, head TEXT NOT NULL,
			cwd TEXT NOT NULL, title TEXT NOT NULL, parent_session TEXT NOT NULL, spawn_event TEXT NOT NULL, agent TEXT NOT NULL);
		CREATE TABLE events (id TEXT PRIMARY KEY, parent_id TEXT NOT NULL, session_id TEXT NOT NULL,
			ts_ns INTEGER NOT NULL, kind TEXT NOT NULL, plugin_id TEXT NOT NULL,
			tokens_in INTEGER, tokens_out INTEGER, tainted INTEGER, payload BLOB NOT NULL);`); err != nil {
		t.Fatal(err)
	}
	store, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	session, err := store.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Append(t.Context(), session.ID, "user", wire.Object{"text": "Continue"}, 0, 0, false); err != nil {
		t.Fatal(err)
	}
	if err := store.MoveHead(session.ID, ""); err != nil {
		t.Fatal(err)
	}
}
