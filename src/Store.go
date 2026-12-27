package ada

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/miantiao-me/ada/src/plane"
	"github.com/miantiao-me/ada/src/wire"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

type Store struct {
	activityDir     string
	db              *sql.DB
	uri             string
	ephemeral       bool
	readOnly        bool
	mcpCatalog      string
	hasSnapshotRefs bool
	secrets         *trackedSecrets
	nullable        struct {
		head, parentSession, spawnEvent, agent, parentEvent, pluginID bool
	}
}

type storeReader interface {
	Query(string, ...any) (*sql.Rows, error)
	QueryRow(string, ...any) *sql.Row
}

type Session struct {
	ID            string `json:"id"`
	CWD           string `json:"cwd"`
	Title         string `json:"title"`
	Head          string `json:"head"`
	Created       int64  `json:"created_ns"`
	LastActivity  int64  `json:"-"`
	Events        int    `json:"events"`
	Running       bool   `json:"running"`
	ParentSession string `json:"parent_session,omitempty"`
	SpawnEvent    string `json:"spawn_event,omitempty"`
	Agent         string `json:"agent,omitempty"`
	originalCWD   *string
}

func (s Session) workspacePath() string {
	if s.originalCWD != nil {
		return *s.originalCWD
	}
	return s.CWD
}

func (s Session) relativeWorkspacePath() string {
	if s.originalCWD != nil && !filepath.IsAbs(*s.originalCWD) {
		return *s.originalCWD
	}
	return ""
}

func (s Session) approvalCWD() string {
	if cwd := s.workspacePath(); cwd != "" {
		return cwd
	}
	return s.CWD
}

type Event struct {
	ID        string          `json:"id"`
	Parent    string          `json:"parent_id"`
	Session   string          `json:"session_id"`
	Time      int64           `json:"ts_ns"`
	Kind      string          `json:"kind"`
	PluginID  string          `json:"plugin_id"`
	TokensIn  int             `json:"tokens_in"`
	TokensOut int             `json:"tokens_out"`
	Tainted   bool            `json:"tainted"`
	Payload   json.RawMessage `json:"payload"`

	// A portable archive may use legacy inline field names as annotations.
	snapshotReferences bool
}

var ErrNotFound = errors.New("not found")

const mcpCatalogSchema = `(
	server TEXT NOT NULL, scope_key TEXT NOT NULL, name TEXT NOT NULL,
	description TEXT NOT NULL, schema TEXT NOT NULL,
	fetched_ns INTEGER NOT NULL, expires_ns INTEGER NOT NULL, cache_scope TEXT NOT NULL,
	PRIMARY KEY(scope_key,name)
)`

// The session tables follow Oi v0.1.22's schema so both CLIs can write the same sessions.
const storeSchema = `
	CREATE TABLE IF NOT EXISTS sessions (
		id TEXT PRIMARY KEY, created_ns INTEGER NOT NULL, head TEXT,
		cwd TEXT NOT NULL, title TEXT NOT NULL DEFAULT '',
		parent_session TEXT, spawn_event TEXT, agent TEXT
	);
	CREATE TABLE IF NOT EXISTS events (
		id TEXT PRIMARY KEY, parent_id TEXT REFERENCES events(id), session_id TEXT NOT NULL,
		ts_ns INTEGER NOT NULL, kind TEXT NOT NULL, plugin_id TEXT, tokens_in INTEGER DEFAULT 0,
		tokens_out INTEGER DEFAULT 0, tainted INTEGER DEFAULT 0, payload BLOB NOT NULL,
		snapshot_references INTEGER NOT NULL DEFAULT 1
	);
	CREATE INDEX IF NOT EXISTS idx_session_parent ON events(session_id,parent_id);
	CREATE TABLE IF NOT EXISTS ada_activity (
        owner TEXT NOT NULL, pid INTEGER NOT NULL, session TEXT NOT NULL, parent TEXT NOT NULL,
        state TEXT NOT NULL, anchor TEXT NOT NULL, PRIMARY KEY(owner,session)
    );
    CREATE TABLE IF NOT EXISTS ada_reports (
        id TEXT PRIMARY KEY, owner TEXT NOT NULL, parent TEXT NOT NULL, anchor TEXT NOT NULL, payload TEXT NOT NULL
    );
    CREATE INDEX IF NOT EXISTS ada_reports_parent ON ada_reports(parent);
    CREATE INDEX IF NOT EXISTS idx_events_session ON events(session_id,id);
	CREATE TABLE IF NOT EXISTS blobs (
		hash TEXT PRIMARY KEY, size INTEGER NOT NULL, data BLOB NOT NULL
	);
	CREATE TABLE IF NOT EXISTS projects (
		path TEXT PRIMARY KEY, added_ns INTEGER NOT NULL, removed INTEGER NOT NULL DEFAULT 0
	);
	CREATE TABLE IF NOT EXISTS mcp_catalog (
		server TEXT NOT NULL, name TEXT NOT NULL, description TEXT NOT NULL, schema TEXT NOT NULL,
		fetched_ns INTEGER NOT NULL, expires_ns INTEGER NOT NULL DEFAULT 0,
		cache_scope TEXT NOT NULL DEFAULT '', auth_hash TEXT NOT NULL DEFAULT '', PRIMARY KEY(server,name)
	);
`

func NewID(prefix string) string {
	var b [12]byte
	rand.Read(b[:])
	return prefix + "_" + hex.EncodeToString(b[:])
}

func newStoredID(prefix string) string {
	var b [12]byte
	binary.BigEndian.PutUint64(b[:8], uint64(time.Now().UnixNano()))
	rand.Read(b[8:])
	return prefix + "_" + hex.EncodeToString(b[:])
}

type storeOpenError struct {
	path string
	err  error
}

func (e storeOpenError) Error() string { return "cannot open " + e.path }
func (e storeOpenError) Unwrap() error { return e.err }

type storeSetupError struct {
	phase string
	err   error
}

func (e storeSetupError) Error() string { return e.phase + ": " + storeErrorMessage(e.err) }
func (e storeSetupError) Unwrap() error { return e.err }

func absoluteStorePath(path string) (string, error) {
	if hasParentComponent(path) {
		return resolveWriteTarget(path)
	}
	return filepath.Abs(path)
}

func OpenStore(path string) (*Store, error) {
	dsn := "file::memory:"
	var openErr error
	switch path {
	case "":
		dsn = "file:"
	case ":memory:":
	default:
		requested := path
		var err error
		path, err = absoluteStorePath(path)
		if err != nil {
			return nil, storeOpenError{requested, err}
		}
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return nil, storeOpenError{requested, err}
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			openErr = storeOpenError{requested, err}
			if !errors.Is(err, os.ErrPermission) && !errors.Is(err, syscall.EROFS) {
				return nil, openErr
			}
		} else if err := f.Close(); err != nil {
			return nil, err
		}
		// Every alias of the database must share the same process locks.
		path, err = ResolveExistingPath(path)
		if err != nil {
			return nil, storeOpenError{requested, err}
		}
		clean := filepath.ToSlash(path)
		if !strings.HasPrefix(clean, "/") {
			clean = "/" + clean
		}
		dsn = (&url.URL{Scheme: "file", Path: clean}).String()
	}
	store := &Store{activityDir: path + ".runs", uri: dsn, ephemeral: path == "" || path == ":memory:"}
	if openErr != nil {
		return store.openReadOnlyStore(openErr)
	}
	// Acquire the write lock before reading the head so concurrent writers can wait.
	db, err := sql.Open("sqlite", dsn+"?_txlock=immediate&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	store.db = db
	if err := enableStoreWAL(db); err != nil {
		db.Close()
		return store.recoverReadOnly(storeSetupError{"schema", err})
	}
	if err := store.initSchema(); err != nil {
		db.Close()
		return store.recoverReadOnly(err)
	}
	return store, nil
}

func (s *Store) recoverReadOnly(err error) (*Store, error) {
	if sqliteErr, ok := errors.AsType[*sqlite.Error](err); ok && sqliteErr.Code()&0xff == sqlite3.SQLITE_READONLY && !s.ephemeral {
		return s.openReadOnlyStore(err)
	}
	return nil, err
}

func (s *Store) openReadOnlyStore(cause error) (*Store, error) {
	reader, err := s.openReadOnly()
	if err != nil {
		return nil, cause
	}
	// The database must already have the schema needed to read the session tree.
	if _, err := scanSession(reader.db.QueryRow("SELECT " + sessionColumns + " FROM sessions LIMIT 0")); errors.Is(err, ErrNotFound) {
		if _, _, err := reader.readSchema(reader.db); err == nil {
			reader.readOnly = true
			return reader, nil
		}
	}
	reader.Close()
	return nil, cause
}

func (s *Store) openReadOnly() (*Store, error) {
	if s.ephemeral || s.readOnly {
		// An ephemeral database is connection-local, and a read-only store already has a reader.
		return s, nil
	}
	db, err := sql.Open("sqlite", s.uri+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	reader := *s
	reader.db = db
	return &reader, nil
}

func enableStoreWAL(db *sql.DB) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// A journal mode change can return SQLITE_BUSY without using the busy handler.
	for {
		_, err := db.ExecContext(ctx, "PRAGMA journal_mode=WAL")
		sqliteErr, ok := errors.AsType[*sqlite.Error](err)
		if !ok || sqliteErr.Code()&0xff != sqlite3.SQLITE_BUSY {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func (s *Store) initSchema() error {
	tx, err := s.db.Begin()
	if err != nil {
		return storeSetupError{"schema", err}
	}
	defer tx.Rollback()
	if _, err := tx.Exec(storeSchema); err != nil {
		return storeSetupError{"schema", err}
	}
	if err := s.migrateSchema(tx); err != nil {
		return storeSetupError{"migration", err}
	}
	if err := tx.Commit(); err != nil {
		return storeSetupError{"migration", err}
	}
	return nil
}

func (s *Store) readSchema(db interface{ QueryRow(string, ...any) *sql.Row }) (int, bool, error) {
	var version int
	var oiProjects, oiCatalog bool
	// Defaults for absent columns match the declarations added by migrateSchema.
	err := db.QueryRow(`SELECT user_version,
		(SELECT "notnull"=0 FROM pragma_table_info('sessions') WHERE name='head'),
		COALESCE((SELECT "notnull"=0 FROM pragma_table_info('sessions') WHERE name='parent_session'),1),
		COALESCE((SELECT "notnull"=0 FROM pragma_table_info('sessions') WHERE name='spawn_event'),1),
		COALESCE((SELECT "notnull"=0 FROM pragma_table_info('sessions') WHERE name='agent'),1),
		(SELECT "notnull"=0 FROM pragma_table_info('events') WHERE name='parent_id'),
		COALESCE((SELECT "notnull"=0 FROM pragma_table_info('events') WHERE name='plugin_id'),0),
		EXISTS (SELECT 1 FROM pragma_table_info('projects') WHERE name='added_ns'),
		NOT EXISTS (SELECT 1 FROM pragma_table_info('mcp_catalog') WHERE name='scope_key'),
		EXISTS (SELECT 1 FROM pragma_table_info('events') WHERE name='snapshot_references')
		FROM pragma_user_version`).Scan(&version, &s.nullable.head, &s.nullable.parentSession, &s.nullable.spawnEvent,
		&s.nullable.agent, &s.nullable.parentEvent, &s.nullable.pluginID, &oiProjects, &oiCatalog, &s.hasSnapshotRefs)
	s.mcpCatalog = "mcp_catalog"
	if oiCatalog {
		s.mcpCatalog = "ada_mcp_catalog"
	}
	return version, oiProjects, err
}

func (s *Store) migrateSchema(tx *sql.Tx) error {
	version, oiProjects, err := s.readSchema(tx)
	if err != nil {
		return err
	}
	oiCatalog := s.mcpCatalog == "ada_mcp_catalog"
	type columnMigration struct{ table, column, declaration string }
	migrations := []columnMigration{
		{"sessions", "parent_session", "TEXT"},
		{"sessions", "spawn_event", "TEXT"},
		{"sessions", "agent", "TEXT"},
		{"events", "plugin_id", "TEXT NOT NULL DEFAULT ''"},
		{"events", "snapshot_references", "INTEGER NOT NULL DEFAULT 1"},
		{"projects", "removed", "INTEGER NOT NULL DEFAULT 0"},
	}
	if oiCatalog && version < 4 {
		migrations = append(migrations,
			columnMigration{"mcp_catalog", "expires_ns", "INTEGER NOT NULL DEFAULT 0"},
			columnMigration{"mcp_catalog", "cache_scope", "TEXT NOT NULL DEFAULT ''"},
			columnMigration{"mcp_catalog", "auth_hash", "TEXT NOT NULL DEFAULT ''"},
		)
	}
	for _, m := range migrations {
		var present bool
		if err := tx.QueryRow("SELECT EXISTS (SELECT 1 FROM pragma_table_info(?) WHERE name=?)", m.table, m.column).Scan(&present); err != nil {
			return err
		}
		if !present {
			if _, err := tx.Exec("ALTER TABLE " + m.table + " ADD COLUMN " + m.column + " " + m.declaration); err != nil {
				return err
			}
		}
	}
	if !s.hasSnapshotRefs {
		if _, err := tx.Exec("UPDATE events AS e SET snapshot_references=0 WHERE " + inlineSnapshotEvent); err != nil {
			return err
		}
	}
	s.hasSnapshotRefs = true
	if _, err := tx.Exec("CREATE INDEX IF NOT EXISTS idx_sessions_parent ON sessions(parent_session)"); err != nil {
		return err
	}
	if oiCatalog {
		// Ada and Oi cache MCP schemas under different authorization scopes.
		if _, err := tx.Exec("CREATE TABLE IF NOT EXISTS ada_mcp_catalog " + mcpCatalogSchema); err != nil {
			return err
		}
		// Oi reads this version before deciding whether to run its own migrations.
		if version < 4 && s.nullable.parentSession && s.nullable.parentEvent && oiProjects {
			if _, err := tx.Exec("PRAGMA user_version=4"); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) Close() error { return s.db.Close() }

func storeErrorMessage(err error) string {
	sqliteErr, ok := errors.AsType[*sqlite.Error](err)
	if !ok {
		return err.Error()
	}
	// The driver adds the SQLite result label and numeric code to the database message.
	message := strings.TrimSuffix(sqliteErr.Error(), " (SQLITE_BUSY)")
	message = strings.TrimSuffix(message, " ("+strconv.Itoa(sqliteErr.Code())+")")
	if _, detail, ok := strings.Cut(message, ": "); ok {
		return detail
	}
	return message
}

func (s *Store) NewSession(cwd string) (Session, error) {
	return s.NewChild(cwd, "", "", "")
}

func (s *Store) NewChild(cwd, parent, spawn, agent string) (Session, error) {
	v := Session{ID: newStoredID("s"), CWD: cwd, Created: time.Now().UnixNano(), ParentSession: parent, SpawnEvent: spawn, Agent: agent}
	_, err := s.insertSession(context.Background(), s.db, v, false)
	return v, err
}

func (s *Store) insertSession(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, v Session, keepExisting bool) (bool, error) {
	query := "INSERT INTO sessions (id,cwd,title,head,created_ns,parent_session,spawn_event,agent) VALUES (?,?,?,?,?,?,?,?)"
	if keepExisting {
		query += " ON CONFLICT(id) DO NOTHING"
	}
	result, err := db.ExecContext(ctx, query, v.ID, v.workspacePath(), v.Title, optionalStoreText(v.Head, s.nullable.head), v.Created,
		optionalStoreText(v.ParentSession, s.nullable.parentSession), optionalStoreText(v.SpawnEvent, s.nullable.spawnEvent),
		optionalStoreText(v.Agent, s.nullable.agent))
	if err != nil || !keepExisting {
		return err == nil, err
	}
	count, err := result.RowsAffected()
	return count != 0, err
}

func (s *Store) spawnChild(ctx context.Context, child Session, payload any, initialEvents []Event) (Session, error) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return child, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return child, err
	}
	defer tx.Rollback()
	e := Event{ID: newStoredID("e"), Session: child.ParentSession, Time: time.Now().UnixNano(), Kind: "agent_spawn", Payload: encoded}
	if err = s.appendEvent(ctx, tx, &e); err != nil {
		return child, err
	}
	child.SpawnEvent = e.ID
	if _, err = s.insertSession(ctx, tx, child, false); err != nil {
		return child, err
	}
	for _, event := range initialEvents {
		event.ID, event.Session, event.Time = newStoredID("e"), child.ID, time.Now().UnixNano()
		if err := s.appendEvent(ctx, tx, &event); err != nil {
			return child, err
		}
		child.Head = event.ID
	}
	return child, tx.Commit()
}

func optionalStoreText(value string, nullable bool) any {
	if value == "" && nullable {
		return nil
	}
	return value
}

const sessionColumns = `id,cwd,title,COALESCE(head,''),created_ns,COALESCE(parent_session,''),COALESCE(spawn_event,''),COALESCE(agent,''),
	(SELECT count(*) FROM events WHERE session_id=sessions.id),
	COALESCE((SELECT ts_ns FROM events WHERE id=sessions.head),created_ns)`

func scanSession(row interface{ Scan(...any) error }) (Session, error) {
	var v Session
	err := row.Scan(&v.ID, &v.CWD, &v.Title, &v.Head, &v.Created, &v.ParentSession, &v.SpawnEvent, &v.Agent, &v.Events, &v.LastActivity)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return v, err
}
func (s *Store) Session(id string) (Session, error) {
	return lookupSession(s.db, id)
}

func lookupSession(db storeReader, id string) (Session, error) {
	if id == "" {
		return Session{}, ErrNotFound
	}
	query := "SELECT " + sessionColumns + " FROM sessions WHERE "
	session, err := scanSession(db.QueryRow(query+"id=?", id))
	if !errors.Is(err, ErrNotFound) {
		return session, err
	}
	session, err = scanSession(db.QueryRow(query+"substr(id,1,length(?))=? COLLATE NOCASE ORDER BY id DESC LIMIT 1", id, id))
	if !errors.Is(err, ErrNotFound) || !isShortSessionID(id) {
		return session, err
	}
	rows, err := querySessions(db, query+"substr(id,-8)=? COLLATE NOCASE LIMIT 2", id)
	if err != nil {
		return Session{}, err
	}
	if len(rows) != 1 {
		return Session{}, ErrNotFound
	}
	return rows[0], nil
}

func isShortSessionID(id string) bool {
	if len(id) != 8 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

func (s *Store) List(cwd, parent string, limit int) ([]Session, error) {
	if limit <= 0 {
		limit = 1000
	}
	limit = min(limit, 2000)
	return querySessions(s.db, "SELECT "+sessionColumns+" FROM sessions WHERE COALESCE(parent_session,'')=? AND (?='' OR cwd=?) ORDER BY id DESC LIMIT ?", parent, cwd, cwd, limit)
}

func (s *Store) Children(id string) ([]Session, error) {
	return childSessions(s.db, id)
}

func childSessions(db storeReader, id string) ([]Session, error) {
	return querySessions(db, "SELECT "+sessionColumns+" FROM sessions WHERE parent_session=? ORDER BY id", id)
}

func querySessions(db storeReader, query string, args ...any) ([]Session, error) {
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Session, 0)
	for rows.Next() {
		v, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *Store) Title(id, title string) error {
	_, err := s.db.Exec("UPDATE sessions SET title=? WHERE id=?", title, id)
	return err
}

func (s *Store) replaceTitle(id, previous, title string) (bool, error) {
	res, err := s.db.Exec("UPDATE sessions SET title=? WHERE id=? AND title=?", title, id, previous)
	if err != nil {
		return false, err
	}
	changed, err := res.RowsAffected()
	return changed == 1, err
}

func (s *Store) Append(ctx context.Context, sid, kind string, payload any, in, out int, tainted bool) (Event, error) {
	encoded, err := wire.EncodeJSON(payload)
	if err != nil {
		return Event{}, err
	}
	if kind == "user" || kind == "assistant" {
		// Oi stores message blocks with sorted keys, including attachments and provider metadata.
		encoded, err = canonicalJSONPayload(encoded)
		if err != nil {
			return Event{}, err
		}
	} else {
		encoded = []byte(wire.EscapeJSONControls(string(encoded)))
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Event{}, err
	}
	defer tx.Rollback()
	e := Event{
		ID: newStoredID("e"), Session: sid, Kind: kind, Time: time.Now().UnixNano(),
		TokensIn: in, TokensOut: out, Tainted: tainted, Payload: encoded,
	}
	if err = s.appendEvent(ctx, tx, &e); err != nil {
		return Event{}, err
	}
	return e, tx.Commit()
}

func (s *Store) promptByKey(ctx context.Context, sid, key string) (string, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT id FROM events WHERE session_id=? AND kind='user'
		AND CASE WHEN json_valid(payload) THEN json_extract(payload, '$.key') END=? ORDER BY id LIMIT 1`, sid, key).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return id, err
}

func (s *Store) abandonPrompt(ctx context.Context, prompt Event) error {
	// Prompt hooks may have added tool events since the user message was saved.
	_, err := s.db.ExecContext(ctx, `WITH RECURSIVE branch(id) AS (
		SELECT head FROM sessions WHERE id=?
		UNION ALL SELECT e.parent_id FROM events e JOIN branch b ON e.id=b.id WHERE e.parent_id<>''
	) UPDATE sessions SET head=? WHERE id=? AND ? IN (SELECT id FROM branch)`,
		prompt.Session, optionalStoreText(prompt.Parent, s.nullable.head), prompt.Session, prompt.ID)
	return err
}

func (s *Store) sessionCost(id string) float64 {
	var cost float64
	_ = s.db.QueryRow(`WITH RECURSIVE tree(id) AS (
		SELECT ? UNION ALL SELECT s.id FROM sessions s JOIN tree t ON s.parent_session=t.id
	) SELECT COALESCE(SUM(CASE WHEN json_valid(e.payload) THEN
		CASE WHEN json_type(e.payload, '$.usage.cost_usd') IN ('integer', 'real')
			THEN CAST(json_extract(e.payload, '$.usage.cost_usd') AS REAL)
		END
	END), 0)
		FROM events e JOIN tree t ON e.session_id=t.id WHERE e.kind IN ('assistant','compaction')`, id).Scan(&cost)
	return cost
}

func (s *Store) recordToolResult(ctx context.Context, session Session, kind string, payload wire.Object, change *Change, tainted bool) ([]checkpointChange, error) {
	if change == nil {
		if session.ID == "" {
			return nil, nil
		}
		_, err := s.Append(ctx, session.ID, kind, payload, 0, 0, tainted)
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	// Use the saved workspace spelling so a retargeted symlink cannot redirect the snapshot.
	file, err := checkpointFileReference(session.workspacePath(), *change, storeSnapshotReference(ctx, tx))
	if err != nil {
		return nil, err
	}
	// Save the local spelling. Checkpoint export converts separators for other hosts.
	file.Rel = filepath.FromSlash(file.Rel)
	files := []checkpointChange{file}
	if session.ID != "" {
		payload["files"] = files
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		e := Event{ID: newStoredID("e"), Session: session.ID, Time: time.Now().UnixNano(), Kind: kind, Tainted: tainted, Payload: encoded}
		if err := s.appendEvent(ctx, tx, &e); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return files, nil
}

type snapshotReference func(exists bool, missing string, data []byte) (*string, error)

func storeSnapshotReference(ctx context.Context, tx *sql.Tx) snapshotReference {
	return func(exists bool, missing string, data []byte) (*string, error) {
		if !exists {
			return nil, nil
		}
		if missing != "" {
			return &missing, nil
		}
		hash := snapshotHash(data)
		return &hash, putSnapshot(ctx, tx, hash, data)
	}
}

func checkpointFileReference(cwd string, change Change, reference snapshotReference) (checkpointChange, error) {
	before, err := reference(change.Existed, change.MissingBefore, change.Before)
	if err != nil {
		return checkpointChange{}, err
	}
	after, err := reference(!change.Deleted, change.MissingAfter, change.After)
	if err != nil {
		return checkpointChange{}, err
	}
	return checkpointChange{Path: change.Path, Rel: change.portableRelativePath(cwd), Before: before, After: after}, nil
}

func putSnapshot(ctx context.Context, tx *sql.Tx, hash string, data []byte) error {
	if data == nil {
		data = []byte{}
	}
	_, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO blobs (hash,size,data) VALUES (?,?,?)", hash, len(data), data)
	return err
}

func (s *Store) snapshot(hash string) ([]byte, error) {
	return readSnapshot(s.db, hash)
}

func readSnapshot(db storeReader, hash string) ([]byte, error) {
	var data []byte
	err := db.QueryRow("SELECT data FROM blobs WHERE hash=?", hash).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) || err == nil && snapshotHash(data) != hash {
		return nil, ErrNotFound
	}
	return data, err
}

func fileChanges(raw json.RawMessage, snapshotReferences bool) ([]Change, error) {
	files := configArray(raw)
	changes := make([]Change, 0, len(files))
	for _, item := range files {
		fields := configObject(item)
		path, rel := configString(fields["path"]), configString(fields["rel"])
		if path == "" && rel == "" {
			continue
		}
		// Older Ada databases recorded the bytes directly on each event.
		if !snapshotReferences && legacySnapshot(fields) {
			var change Change
			if err := json.Unmarshal(item, &change); err != nil {
				return nil, err
			}
			changes = append(changes, change)
			continue
		}
		before, beforeOK := snapshotField(fields["before"])
		after, afterOK := snapshotField(fields["after"])
		if !beforeOK || !afterOK {
			// Treating a corrupt hash as a missing file could turn a restore into a deletion.
			continue
		}
		changes = append(changes, checkpointChange{Path: path, Rel: rel, Before: before, After: after}.change())
	}
	return changes, nil
}

func snapshotField(raw json.RawMessage) (*string, bool) {
	var hash *string
	if len(raw) > 0 && json.Unmarshal(raw, &hash) != nil {
		return nil, false
	}
	return hash, hash == nil || *hash != ""
}

func legacySnapshot(fields map[string]json.RawMessage) bool {
	// Old Ada always serialized mode and both contents, even for a created or deleted file.
	existed := string(fields["existed"])
	return (existed == "true" || existed == "false") && configInt(fields["mode"], -1) >= 0 &&
		len(fields["before"]) > 0 && len(fields["after"]) > 0
}

func (s *Store) appendEvent(ctx context.Context, tx *sql.Tx, e *Event) error {
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(head,'') FROM sessions WHERE id=?", e.Session).Scan(&e.Parent); err != nil {
		return err
	}
	if _, err := s.insertEvent(ctx, tx, *e, false); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "UPDATE sessions SET head=? WHERE id=?", e.ID, e.Session)
	return err
}

func (s *Store) insertEvent(ctx context.Context, tx *sql.Tx, e Event, keepExisting bool) (bool, error) {
	query := `INSERT INTO events (id,parent_id,session_id,ts_ns,kind,tokens_in,tokens_out,tainted,payload,plugin_id,snapshot_references)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)`
	if keepExisting {
		query += " ON CONFLICT(id) DO NOTHING"
	}
	result, err := tx.ExecContext(ctx, query, e.ID, optionalStoreText(e.Parent, s.nullable.parentEvent), e.Session, e.Time, e.Kind,
		e.TokensIn, e.TokensOut, e.Tainted, []byte(e.Payload), optionalStoreText(e.PluginID, s.nullable.pluginID), e.snapshotReferences)
	if err != nil || !keepExisting {
		return err == nil, err
	}
	count, err := result.RowsAffected()
	return count != 0, err
}

const eventColumns = `e.id,COALESCE(e.parent_id,''),e.session_id,e.ts_ns,e.kind,
	COALESCE(e.tokens_in,0),COALESCE(e.tokens_out,0),COALESCE(e.tainted,0),e.payload,COALESCE(e.plugin_id,'')`

// Old Ada wrote the Change struct's field order. Oi stores sorted JSON keys.
const inlineSnapshotEvent = `e.kind IN ('tool_result','inner_tool_call','agent_report')
	AND instr(e.payload, '"existed"')>0 AND EXISTS (
		SELECT 1 FROM json_each(
			CASE WHEN json_valid(CAST(e.payload AS TEXT)) THEN CAST(e.payload AS TEXT) ELSE '{}' END, '$.files'
		) f WHERE f.type='object' AND f.value GLOB '{"path":*"before":*"after":*"existed":*"mode":*'
	)`

func (s *Store) eventColumns() string {
	if s.hasSnapshotRefs {
		return eventColumns + ",e.snapshot_references"
	}
	// An unmodified store can still be opened in read-only mode.
	return eventColumns + ",NOT (" + inlineSnapshotEvent + ")"
}

func (s *Store) Events(sid string, branch bool) ([]Event, error) {
	if branch {
		return s.headPath(sid, nil)
	}
	return s.sessionEvents(s.db, sid)
}

func (s *Store) headPath(sid string, previous []Event) ([]Event, error) {
	return s.eventBranch("SELECT head,0 FROM sessions WHERE id=?", sid, previous)
}

func (s *Store) sessionEvents(db storeReader, sid string) ([]Event, error) {
	return queryEvents(db, "SELECT "+s.eventColumns()+" FROM events e WHERE session_id=? ORDER BY id", sid)
}

func (s *Store) eventPath(head string) ([]Event, error) {
	return s.eventBranch("SELECT ?,0", head, nil)
}

func (s *Store) eventPathIDs(head string) (map[string]bool, error) {
	rows, err := s.db.Query(`WITH RECURSIVE branch(id) AS (
		SELECT id FROM events WHERE id=?
		UNION SELECT e.parent_id FROM events e JOIN branch b ON e.id=b.id WHERE e.parent_id<>''
	) SELECT id FROM branch`, head)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	onHead := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		onHead[id] = true
	}
	return onHead, rows.Err()
}

func (s *Store) latestEventOnHeadPath(sid, kind string) (Event, error) {
	return scanEvent(s.db.QueryRow(`WITH RECURSIVE branch(id,depth) AS (
		SELECT head,0 FROM sessions WHERE id=?
		UNION ALL SELECT e.parent_id,b.depth+1 FROM events e JOIN branch b ON e.id=b.id
		WHERE e.parent_id<>''
	) SELECT `+s.eventColumns()+`
		FROM branch b JOIN events e ON b.id=e.id
		WHERE e.kind=? ORDER BY b.depth LIMIT 1`, sid, kind))
}

func (s *Store) eventBranch(anchor, id string, previous []Event) ([]Event, error) {
	var previousHead any
	if len(previous) != 0 {
		previousHead = previous[len(previous)-1].ID
	}
	path, err := queryEvents(s.db, `WITH RECURSIVE branch(id,depth) AS (`+anchor+`
		UNION ALL SELECT e.parent_id,b.depth+1 FROM events e JOIN branch b ON e.id=b.id
		WHERE e.parent_id<>'' AND b.id IS NOT ?
	) SELECT `+s.eventColumns()+`
		FROM branch b JOIN events e ON b.id=e.id ORDER BY b.depth DESC`, id, previousHead)
	if err == nil && len(path) != 0 && path[0].ID == previousHead {
		// Reuse the prefix only if the current head descends from it.
		return append(previous, path[1:]...), nil
	}
	return path, err
}

func queryEvents(db storeReader, q string, args ...any) ([]Event, error) {
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Event, 0)
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Store) MoveHead(sid, id string) error {
	if id != "" {
		var owner string
		if err := s.db.QueryRow("SELECT session_id FROM events WHERE id=?", id).Scan(&owner); err != nil || owner != sid {
			return ErrNotFound
		}
	}
	_, err := s.db.Exec("UPDATE sessions SET head=? WHERE id=?", optionalStoreText(id, s.nullable.head), sid)
	return err
}

// ResolveEvent accepts a full identifier, a prefix or the suffix printed by log.
func (s *Store) ResolveEvent(id string) (Event, error) {
	if len(id) < 4 {
		return Event{}, ErrNotFound
	}
	query := "SELECT " + s.eventColumns() + " FROM events e WHERE "
	event, err := scanEvent(s.db.QueryRow(query+"id=?", id))
	if !errors.Is(err, ErrNotFound) {
		return event, err
	}
	return scanEvent(s.db.QueryRow(query+"substr(id,1,length(?))=? COLLATE NOCASE OR substr(id,-length(?))=? COLLATE NOCASE ORDER BY id DESC LIMIT 1", id, id, id, id))
}

func scanEvent(row interface{ Scan(...any) error }) (Event, error) {
	var e Event
	var payload string
	err := row.Scan(&e.ID, &e.Parent, &e.Session, &e.Time, &e.Kind, &e.TokensIn, &e.TokensOut, &e.Tainted, &payload, &e.PluginID, &e.snapshotReferences)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	e.Payload = json.RawMessage(payload)
	return e, err
}

func (s *Store) Fork(child, parentEvent string) error {
	var parent string
	if err := s.db.QueryRow("SELECT session_id FROM events WHERE id=?", parentEvent).Scan(&parent); err != nil {
		return err
	}
	_, err := s.db.Exec("UPDATE sessions SET head=? WHERE id=? AND parent_session=?", parentEvent, child, parent)
	return err
}

func (s *Store) MCPTools(key string) ([]wire.Tool, error) {
	return s.mcpTools(key, false)
}

// Server catalog keys share a digest prefix before the colon. The range also
// accepts an unscoped key used by callers of the standalone store.
func mcpCatalogRange(key string) (first, end string) {
	if prefix, _, ok := strings.Cut(key, ":"); ok {
		return prefix + ":", prefix + ";"
	}
	return key, key + "\x00"
}

func (s *Store) latestMCPCatalog() string {
	// Earlier Ada builds kept one batch per credential. Select the newest
	// batch before checking its scope so old public rows cannot resurface.
	return " FROM " + s.mcpCatalog + ` WHERE scope_key=(
		SELECT scope_key FROM ` + s.mcpCatalog + ` WHERE scope_key>=? AND scope_key<?
		ORDER BY fetched_ns DESC, scope_key LIMIT 1)`
}

func (s *Store) mcpTools(key string, includeExpired bool) ([]wire.Tool, error) {
	first, end := mcpCatalogRange(key)
	rows, err := s.db.Query("SELECT name,description,schema"+s.latestMCPCatalog()+`
		AND (scope_key=? OR cache_scope='public') AND (? OR expires_ns=0 OR expires_ns>?) ORDER BY name`,
		first, end, key, includeExpired, time.Now().UnixNano())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tools []wire.Tool
	for rows.Next() {
		var t wire.Tool
		var schema string
		if err := rows.Scan(&t.Name, &t.Description, &schema); err != nil {
			return nil, err
		}
		t.Schema = wire.ParseExact([]byte(schema))
		tools = append(tools, t)
	}
	return tools, rows.Err()
}

func (s *Store) mcpToolSchema(ctx context.Context, key, name string) wire.Object {
	// Expiry controls discovery. A known tool can still use its cached routing schema.
	first, end := mcpCatalogRange(key)
	var schema string
	_ = s.db.QueryRowContext(ctx, "SELECT schema"+s.latestMCPCatalog()+" AND (scope_key=? OR cache_scope='public') AND name=?",
		first, end, key, name).Scan(&schema)
	return wire.ParseExact([]byte(schema))
}

func (s *Store) DropMCPCatalog(key string) error {
	first, end := mcpCatalogRange(key)
	_, err := s.db.Exec("DELETE FROM "+s.mcpCatalog+" WHERE scope_key>=? AND scope_key<?", first, end)
	return err
}

func (s *Store) MCPToolCount(prefix string) (count int) {
	first, end := mcpCatalogRange(prefix)
	_ = s.db.QueryRow("SELECT COUNT(*)"+s.latestMCPCatalog(), first, end).Scan(&count)
	return count
}

func (s *Store) SaveMCPCatalog(ctx context.Context, name, key string, c plane.Catalog) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	first, end := mcpCatalogRange(key)
	if _, err = tx.ExecContext(ctx, "DELETE FROM "+s.mcpCatalog+" WHERE scope_key>=? AND scope_key<?", first, end); err != nil {
		return err
	}
	now := time.Now().UnixNano()
	var expires int64
	if c.TTL != nil {
		ttl := max(0, *c.TTL)
		if ttl > (math.MaxInt64-now)/int64(time.Millisecond) {
			expires = math.MaxInt64
		} else {
			expires = now + ttl*int64(time.Millisecond)
		}
	}
	for _, t := range c.Tools {
		_, err = tx.ExecContext(ctx, "INSERT INTO "+s.mcpCatalog+" VALUES(?,?,?,?,?,?,?,?)", name, key, t.Name, t.Description, wire.JSON(t.Schema), now, expires, c.Scope)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}
