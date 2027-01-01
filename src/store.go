package ada

import (
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/mattn/go-sqlite3"
	"github.com/miantiao-me/ada/src/wire"
)

type Store struct {
	activityDir string
	lockMu      sync.Mutex
	locks       map[string]*sessionLock
	db          *sql.DB
	closed      atomic.Bool
	path        string
	file        os.FileInfo
	ephemeral   bool
	readOnly    bool
	secrets     *trackedSecrets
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
}

var ErrNotFound = errors.New("not found")

const storeVersion = "2"
const storeSchema = `
	PRAGMA user_version = ` + storeVersion + `;
	CREATE TABLE IF NOT EXISTS sessions (
		id TEXT PRIMARY KEY, created_ns INTEGER NOT NULL, head TEXT,
		cwd TEXT NOT NULL, title TEXT NOT NULL DEFAULT '',
		parent_session TEXT, spawn_event TEXT, agent TEXT
	);
	CREATE TABLE IF NOT EXISTS events (
		id TEXT PRIMARY KEY, parent_id TEXT REFERENCES events(id), session_id TEXT NOT NULL,
		ts_ns INTEGER NOT NULL, kind TEXT NOT NULL, plugin_id TEXT, tokens_in INTEGER DEFAULT 0,
		tokens_out INTEGER DEFAULT 0, tainted INTEGER DEFAULT 0, payload BLOB NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_sessions_parent ON sessions(parent_session);
	CREATE TABLE IF NOT EXISTS ada_state (
 space TEXT NOT NULL, plugin TEXT NOT NULL, key TEXT NOT NULL, value TEXT NOT NULL,
 PRIMARY KEY(space,plugin,key)) WITHOUT ROWID;
 CREATE TABLE IF NOT EXISTS ada_activity (
        owner TEXT NOT NULL, pid INTEGER NOT NULL, session TEXT NOT NULL, parent TEXT NOT NULL,
        state TEXT NOT NULL, anchor TEXT NOT NULL, PRIMARY KEY(owner,session)
    ) WITHOUT ROWID;
    CREATE TABLE IF NOT EXISTS ada_reports (
        id TEXT PRIMARY KEY, owner TEXT NOT NULL, parent TEXT NOT NULL, anchor TEXT NOT NULL, payload TEXT NOT NULL
    );
    CREATE INDEX IF NOT EXISTS ada_reports_parent ON ada_reports(parent);
    CREATE INDEX IF NOT EXISTS idx_events_session ON events(session_id,id);
	CREATE TABLE IF NOT EXISTS blobs (
		hash TEXT PRIMARY KEY, size INTEGER NOT NULL, data BLOB NOT NULL
	);
	CREATE TABLE IF NOT EXISTS ada_mcp_catalog ` + mcpCatalogSchema + `;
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

func (e storeSetupError) Error() string { return e.phase + ": " + e.err.Error() }
func (e storeSetupError) Unwrap() error { return e.err }

func absoluteStorePath(path string) (string, error) {
	if hasParentComponent(path) {
		return resolveWriteTarget(path)
	}
	return filepath.Abs(path)
}

func storeURI(path string) string {
	if path == "" || path == ":memory:" {
		return "file:" + path
	}
	clean := filepath.ToSlash(path)
	if !strings.HasPrefix(clean, "/") {
		clean = "/" + clean
	}
	return (&url.URL{Scheme: "file", Path: clean}).String()
}

func OpenStore(path string) (*Store, error) {
	var openErr error
	var file os.FileInfo
	ephemeral := path == "" || path == ":memory:"
	if !ephemeral {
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
			file, err = os.Stat(path)
		} else {
			file, err = f.Stat()
			if err := f.Close(); err != nil {
				return nil, err
			}
		}
		if err != nil {
			return nil, storeOpenError{requested, err}
		}
		// Every alias of the database must share the same process locks.
		path, err = ResolveExistingPath(path)
		if err != nil {
			return nil, storeOpenError{requested, err}
		}
	}
	store := &Store{activityDir: path + ".runs", path: path, file: file, ephemeral: ephemeral, locks: make(map[string]*sessionLock)}
	if openErr != nil {
		return store.openReadOnlyStore(openErr)
	}
	// Acquire the write lock before reading the head so concurrent writers can wait.
	db, err := sql.Open("sqlite3", storeURI(path)+"?_txlock=immediate&_busy_timeout=5000&_foreign_keys=on&_synchronous=FULL")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	store.db = db
	if err := enableStoreWAL(db, file != nil && file.Size() == 0); err != nil {
		db.Close()
		return store.recoverReadOnly(storeSetupError{"schema", err})
	}
	if err := store.initSchema(); err != nil {
		db.Close()
		return store.recoverReadOnly(err)
	}
	if err := store.checkFile(); err != nil {
		db.Close()
		return nil, err
	}
	return store, nil
}

func (s *Store) recoverReadOnly(err error) (*Store, error) {
	if !s.ephemeral && errors.Is(err, sqlite3.ErrReadonly) {
		return s.openReadOnlyStore(err)
	}
	return nil, err
}

func (s *Store) openReadOnlyStore(cause error) (*Store, error) {
	reader, err := s.openReadOnly()
	if err != nil {
		return nil, cause
	}
	if _, err := storeInitialized(reader.db); err != nil {
		reader.Close()
		return nil, err
	}
	// The database must already have the schema needed to read the session tree.
	if _, err := scanSession(reader.db.QueryRow("SELECT " + sessionColumns + " FROM sessions LIMIT 0")); errors.Is(err, ErrNotFound) {
		reader.readOnly = true
		return reader, nil
	}
	reader.Close()
	return nil, cause
}

// A new connection must see the original database. Its size and mtime can
// legitimately change as SQLite checkpoints the WAL.
func (s *Store) checkFile() error {
	if s.ephemeral {
		return nil
	}
	info, err := os.Stat(s.path)
	if err != nil {
		return storeOpenError{s.path, err}
	}
	if !os.SameFile(s.file, info) {
		return errors.New("session database was replaced")
	}
	return nil
}

func (s *Store) openReadOnly() (*Store, error) {
	if s.closed.Load() {
		return nil, sql.ErrConnDone
	}
	if err := s.checkFile(); err != nil {
		return nil, err
	}
	if s.ephemeral || s.readOnly {
		// An ephemeral database is connection-local, and a read-only store already has a reader.
		return s, nil
	}
	db := sql.OpenDB(readOnlyConnector{s})
	return &Store{activityDir: s.activityDir, path: s.path, file: s.file, db: db, readOnly: true, secrets: s.secrets}, nil
}

// The RPC reader opens SQLite connections lazily. Verify each new connection
// before the pool can retain a database temporarily occupying the same path.
type readOnlyConnector struct{ store *Store }

func (c readOnlyConnector) Driver() driver.Driver {
	return &sqlite3.SQLiteDriver{ConnectHook: func(*sqlite3.SQLiteConn) error { return c.store.checkFile() }}
}

func (c readOnlyConnector) Connect(ctx context.Context) (driver.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return c.Driver().Open(storeURI(c.store.path) + "?mode=ro&_busy_timeout=5000")
}

func enableStoreWAL(db *sql.DB, empty bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// Choose small pages for frequent event writes before WAL locks in the page size.
	if empty {
		if _, err := db.ExecContext(ctx, "PRAGMA page_size=1024"); err != nil {
			return err
		}
	}
	// A journal mode change can return SQLITE_BUSY without using the busy handler.
	for {
		_, err := db.ExecContext(ctx, "PRAGMA journal_mode=WAL")
		if !errors.Is(err, sqlite3.ErrBusy) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func storeInitialized(db storeReader) (bool, error) {
	var version string
	var tables int
	if err := db.QueryRow(`SELECT user_version, (
		SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('sessions','events')
	) FROM pragma_user_version`).Scan(&version, &tables); err != nil {
		return false, storeSetupError{"schema", err}
	}
	if version == "0" && tables == 0 {
		return false, nil
	}
	if version != storeVersion || tables != 2 {
		return false, errors.New("incompatible session database: select a new path with --db or ADA_DB")
	}
	return true, nil
}

func (s *Store) initSchema() error {
	tx, err := s.db.Begin()
	if err != nil {
		return storeSetupError{"schema", err}
	}
	defer tx.Rollback()
	if ready, err := storeInitialized(tx); err != nil || ready {
		return err
	}
	if _, err := tx.Exec(storeSchema); err != nil {
		return storeSetupError{"schema", err}
	}
	if err := tx.Commit(); err != nil {
		return storeSetupError{"schema", err}
	}
	return nil
}

func (s *Store) Close() error {
	s.closed.Store(true) // A checkpoint must not reopen the path after Close.
	return s.db.Close()
}

func (s *Store) NewSession(cwd string) (Session, error) {
	return s.NewChild(cwd, "", "", "")
}

func (s *Store) NewChild(cwd, parent, spawn, agent string) (Session, error) {
	v := Session{ID: newStoredID("s"), CWD: cwd, Created: time.Now().UnixNano(), ParentSession: parent, SpawnEvent: spawn, Agent: agent}
	_, err := s.insertSession(context.Background(), s.db, v, false)
	return v, err
}

type storeExecutor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func execInsert(ctx context.Context, db storeExecutor, keepExisting bool, query string, args ...any) (bool, error) {
	if keepExisting {
		query += " ON CONFLICT(id) DO NOTHING"
	}
	result, err := db.ExecContext(ctx, query, args...)
	if err != nil || !keepExisting {
		return err == nil, err
	}
	count, err := result.RowsAffected()
	return count != 0, err
}

func (s *Store) insertSession(ctx context.Context, db storeExecutor, v Session, keepExisting bool) (bool, error) {
	const query = "INSERT INTO sessions (id,cwd,title,head,created_ns,parent_session,spawn_event,agent) VALUES (?,?,?,?,?,?,?,?)"
	return execInsert(ctx, db, keepExisting, query, v.ID, v.workspacePath(), v.Title, optionalStoreText(v.Head), v.Created,
		optionalStoreText(v.ParentSession), optionalStoreText(v.SpawnEvent), optionalStoreText(v.Agent))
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

func optionalStoreText(value string) any {
	if value == "" {
		return nil
	}
	return value
}

const sessionColumns = `id,cwd,title,COALESCE(head,''),created_ns,COALESCE(parent_session,''),COALESCE(spawn_event,''),COALESCE(agent,''),
	(SELECT count(*) FROM events WHERE session_id=sessions.id),
	MAX(created_ns,COALESCE((SELECT ts_ns FROM events WHERE id=sessions.head),created_ns)) AS last_activity_ns`

type rowScanner interface{ Scan(...any) error }

func queryRows[T any](db storeReader, scan func(rowScanner) (T, error), query string, args ...any) ([]T, error) {
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]T, 0)
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func scanSession(row rowScanner) (Session, error) {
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
	rows, err := queryRows(db, scanSession, query+"substr(id,-8)=? COLLATE NOCASE LIMIT 2", id)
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
	return queryRows(s.db, scanSession, "SELECT "+sessionColumns+" FROM sessions WHERE parent_session IS ? AND (?='' OR cwd=?) ORDER BY id DESC LIMIT ?", optionalStoreText(parent), cwd, cwd, limit)
}

// Recent returns conversations with a current branch. An empty cwd spans all workspaces.
func (s *Store) Recent(cwd string, limit int) ([]Session, error) {
	return queryRows(s.db, scanSession, "SELECT "+sessionColumns+` FROM sessions
		WHERE parent_session IS NULL AND head IS NOT NULL AND (?='' OR cwd=?)
		ORDER BY last_activity_ns DESC, id DESC LIMIT ?`, cwd, cwd, limit)
}

func (s *Store) Children(id string) ([]Session, error) {
	return childSessions(s.db, id)
}

func childSessions(db storeReader, id string) ([]Session, error) {
	return queryRows(db, scanSession, "SELECT "+sessionColumns+" FROM sessions WHERE parent_session=? ORDER BY id", id)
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
	return s.appendChecked(ctx, sid, kind, payload, in, out, tainted, nil, "")
}
func (s *Store) appendChecked(ctx context.Context, sid, kind string, payload any, in, out int, tainted bool, claim *recoveryClaim, owner string) (Event, error) {
	encoded, err := wire.EncodeJSON(payload)
	if err != nil {
		return Event{}, err
	}
	if kind == "user" || kind == "assistant" {
		// Ada stores message blocks with sorted keys, including attachments and provider metadata.
		encoded, err = canonicalJSONPayload(encoded)
		if err != nil {
			return Event{}, err
		}
	} else {
		encoded = []byte(wire.EscapeJSONControls(string(encoded)))
	}
	unlock, err := s.lockSession(sid)
	if err != nil {
		return Event{}, err
	}
	defer unlock()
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
	if claim != nil {
		if e.Parent != claim.head {
			return Event{}, errors.New("session changed during recovery")
		}
		if claim.waiting {
			return e, tx.Commit()
		}
		result, err := tx.ExecContext(ctx, "DELETE FROM ada_activity WHERE owner=? AND session=? AND anchor=?", claim.owner, sid, claim.anchor)
		if err != nil {
			return Event{}, err
		}
		if n, _ := result.RowsAffected(); n != 1 {
			return Event{}, errors.New("interrupted task already resumed")
		}
		if _, err = tx.ExecContext(ctx, "INSERT OR REPLACE INTO ada_activity(owner,pid,session,parent,state,anchor) VALUES(?,?,?,'','running',?)", owner, os.Getpid(), sid, e.ID); err != nil {
			return Event{}, err
		}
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
		UNION ALL SELECT e.parent_id FROM events e JOIN branch b ON e.id=b.id WHERE e.parent_id IS NOT NULL
	) UPDATE sessions SET head=? WHERE id=? AND ? IN (SELECT id FROM branch)`,
		prompt.Session, optionalStoreText(prompt.Parent), prompt.Session, prompt.ID)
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
		FROM events e JOIN tree t ON e.session_id=t.id WHERE e.kind IN ('assistant','compaction','model_usage')`, id).Scan(&cost)
	return cost
}

func (s *Store) appendEvent(ctx context.Context, tx *sql.Tx, e *Event) error {
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(head,'') FROM sessions WHERE id=?", e.Session).Scan(&e.Parent); err != nil {
		return err
	}
	if _, err := s.insertEvent(ctx, tx, *e, false); err != nil {
		if errors.Is(err, sqlite3.ErrConstraintForeignKey) {
			return errors.New("missing parent event: import the parent checkpoint first")
		}
		return err
	}
	_, err := tx.ExecContext(ctx, "UPDATE sessions SET head=? WHERE id=?", e.ID, e.Session)
	return err
}

const insertEventSQL = `INSERT INTO events (id,parent_id,session_id,ts_ns,kind,tokens_in,tokens_out,tainted,payload,plugin_id)
	VALUES (?,?,?,?,?,?,?,?,?,?)`

func (e Event) insertArgs() []any {
	return []any{e.ID, optionalStoreText(e.Parent), e.Session, e.Time, e.Kind,
		e.TokensIn, e.TokensOut, e.Tainted, []byte(e.Payload), optionalStoreText(e.PluginID)}
}

func (s *Store) insertEvent(ctx context.Context, tx *sql.Tx, e Event, keepExisting bool) (bool, error) {
	return execInsert(ctx, tx, keepExisting, insertEventSQL, e.insertArgs()...)
}

const eventColumns = `e.id,COALESCE(e.parent_id,''),e.session_id,e.ts_ns,e.kind,
	COALESCE(e.tokens_in,0),COALESCE(e.tokens_out,0),COALESCE(e.tainted,0),e.payload,COALESCE(e.plugin_id,'')`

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
	return queryRows(db, scanEvent, "SELECT "+eventColumns+" FROM events e WHERE session_id=? ORDER BY id", sid)
}

func (s *Store) eventPath(head string) ([]Event, error) {
	return s.eventBranch("SELECT ?,0", head, nil)
}

func (s *Store) eventPathIDs(head string) (map[string]bool, error) {
	rows, err := s.db.Query(`WITH RECURSIVE branch(id) AS (
		SELECT id FROM events WHERE id=?
		UNION SELECT e.parent_id FROM events e JOIN branch b ON e.id=b.id WHERE e.parent_id IS NOT NULL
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

// Follow parent IDs across forked sessions, nearest ancestor first.
const headEventsByKind = `WITH RECURSIVE branch(id,depth) AS (
	SELECT head,0 FROM sessions WHERE id=?
	UNION ALL SELECT e.parent_id,b.depth+1 FROM events e JOIN branch b ON e.id=b.id
	WHERE e.parent_id IS NOT NULL
) SELECT ` + eventColumns + `
	FROM branch b JOIN events e ON b.id=e.id
	WHERE e.kind=? ORDER BY b.depth`

func (s *Store) latestEventOnHeadPath(sid, kind string) (Event, error) {
	return scanEvent(s.db.QueryRow(headEventsByKind+" LIMIT 1", sid, kind))
}

func (s *Store) eventBranch(anchor, id string, previous []Event) ([]Event, error) {
	var previousHead any
	if len(previous) != 0 {
		previousHead = previous[len(previous)-1].ID
	}
	path, err := queryRows(s.db, scanEvent, `WITH RECURSIVE branch(id,depth) AS (`+anchor+`
		UNION ALL SELECT e.parent_id,b.depth+1 FROM events e JOIN branch b ON e.id=b.id
		WHERE e.parent_id IS NOT NULL AND b.id IS NOT ?
	) SELECT `+eventColumns+`
		FROM branch b JOIN events e ON b.id=e.id ORDER BY b.depth DESC`, id, previousHead)
	if err == nil && len(path) != 0 && path[0].ID == previousHead {
		// Reuse the prefix only if the current head descends from it.
		return append(previous, path[1:]...), nil
	}
	return path, err
}

func (s *Store) MoveHead(sid, id string) error {
	unlock, err := s.lockSession(sid)
	if err != nil {
		return err
	}
	defer unlock()
	if id != "" {
		var owner string
		if err := s.db.QueryRow("SELECT session_id FROM events WHERE id=?", id).Scan(&owner); err != nil || owner != sid {
			return ErrNotFound
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	head := optionalStoreText(id)
	changed, err := tx.Exec("UPDATE sessions SET head=? WHERE id=? AND head IS NOT ?", head, sid, head)
	if err != nil {
		return err
	}
	if n, err := changed.RowsAffected(); err != nil {
		return err
	} else if n > 0 {
		// Moving the branch can hide completed actions even if the prompt stays reachable.
		if _, err := tx.Exec("UPDATE ada_activity SET anchor='' WHERE session=? AND anchor<>''", sid); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ResolveEvent accepts a full identifier, a prefix or the suffix printed by log.
func (s *Store) ResolveEvent(id string) (Event, error) {
	if len(id) < 4 {
		return Event{}, ErrNotFound
	}
	query := "SELECT " + eventColumns + " FROM events e WHERE "
	event, err := scanEvent(s.db.QueryRow(query+"id=?", id))
	if !errors.Is(err, ErrNotFound) {
		return event, err
	}
	return scanEvent(s.db.QueryRow(query+"substr(id,1,length(?))=? COLLATE NOCASE OR substr(id,-length(?))=? COLLATE NOCASE ORDER BY id DESC LIMIT 1", id, id, id, id))
}

func scanEvent(row rowScanner) (Event, error) {
	var e Event
	var payload []byte
	err := row.Scan(&e.ID, &e.Parent, &e.Session, &e.Time, &e.Kind, &e.TokensIn, &e.TokensOut, &e.Tainted, &payload, &e.PluginID)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	e.Payload = payload
	return e, err
}

func (s *Store) Fork(child, parentEvent string) error {
	unlock, err := s.lockIdleSession(child)
	if err != nil {
		return err
	}
	defer unlock()
	var parent string
	if err := s.db.QueryRow("SELECT session_id FROM events WHERE id=?", parentEvent).Scan(&parent); err != nil {
		return err
	}
	_, err = s.db.Exec("UPDATE sessions SET head=? WHERE id=? AND parent_session=?", parentEvent, child, parent)
	return err
}
