package ada

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

const checkpointFormat = "ada-checkpoint"
const checkpointVersion = 2

type CheckpointSession struct {
	Session Session `json:"session"`
	Events  []Event `json:"events"`
}
type Checkpoint struct {
	Format   string              `json:"format"`
	Version  int                 `json:"version"`
	Session  CheckpointSession   `json:"session"`
	Children []CheckpointSession `json:"children"`
	Blobs    map[string]string   `json:"blobs"`
	secrets  *trackedSecrets
}

func (s *Store) Checkpoint(id string) (Checkpoint, error) {
	return s.checkpoint(context.Background(), id)
}

func (s *Store) checkpoint(ctx context.Context, id string) (Checkpoint, error) {
	cp := Checkpoint{Format: checkpointFormat, Version: checkpointVersion, Children: []CheckpointSession{}, Blobs: map[string]string{}, secrets: s.secrets}
	// ReadOnly alone does not override the writer connection's BEGIN IMMEDIATE.
	reader, err := s.openReadOnly()
	if err != nil {
		return cp, err
	}
	if reader != s {
		defer reader.Close()
	}
	// The head, descendants, events and snapshots must come from the same committed state.
	tx, err := reader.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return cp, err
	}
	defer tx.Rollback()
	// sql.Open is lazy. Check again once the transaction has its connection.
	if err := reader.checkFile(); err != nil {
		return cp, err
	}
	root, err := lookupSession(tx, id)
	if err != nil {
		return cp, err
	}
	readHashes := make(map[string]bool)
	collectSnapshot := func(hash string) error {
		if readHashes[hash] {
			return nil
		}
		readHashes[hash] = true
		data, err := readSnapshot(tx, hash)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if text := string(data); cp.redact(text) == text {
			cp.Blobs[hash] = base64.StdEncoding.EncodeToString(data)
		}
		return nil
	}
	seen := make(map[string]bool)
	var collect func(Session) error
	collect = func(info Session) error {
		if seen[info.ID] {
			return errors.New("checkpoint contains a session cycle")
		}
		seen[info.ID] = true
		events, err := s.sessionEvents(tx, info.ID)
		if err != nil {
			return err
		}
		for i, e := range events {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !wire.ValidJSONDocument(e.Payload) {
				// Keep the event as a branch anchor even if its contents are unreadable.
				events[i].Payload = json.RawMessage("null")
				continue
			}
			// Keep references in the events so repeated edits share one blob in the bundle.
			if err := rewriteSnapshotReferences(&e, collectSnapshot); err != nil {
				return err
			}
			// Decode JSON escapes before looking for credentials that export would otherwise reveal.
			payload, _ := canonicalJSONPayload(e.Payload)
			canonical := string(payload)
			text := cp.redact(canonical)
			if text == "" || text != canonical && !wire.ValidJSONDocument([]byte(text)) {
				text = "null"
			} else if stored := string(e.Payload); text == canonical && stored != canonical && cp.redact(stored) == stored {
				text = stored
			}
			events[i].Payload = json.RawMessage(text)
		}
		data := CheckpointSession{info, events}
		if info.ID == root.ID {
			cp.Session = data
		} else {
			cp.Children = append(cp.Children, data)
		}
		children, err := childSessions(tx, info.ID)
		if err != nil {
			return err
		}
		for _, child := range children {
			if err := collect(child); err != nil {
				return err
			}
		}
		return nil
	}
	err = collect(root)
	return cp, err
}

func (c Checkpoint) redact(text string) string {
	return Redact(c.secrets.redact(text))
}

func (s *Store) Import(ctx context.Context, cp Checkpoint) (string, error) {
	return s.ImportAt(ctx, cp, "")
}

var (
	ErrInvalidCheckpoint   = errors.New("not an Ada checkpoint")
	ErrCheckpointSessionID = errors.New("checkpoint has no session id")
)

func (s *Store) ImportAt(ctx context.Context, cp Checkpoint, cwd string) (string, error) {
	if cp.Format != checkpointFormat || cp.Version != checkpointVersion {
		return "", ErrInvalidCheckpoint
	}
	if cp.Session.Session.ID == "" {
		return "", ErrCheckpointSessionID
	}
	data := append([]CheckpointSession{cp.Session}, cp.Children...)
	if err := checkCheckpointSessions(data); err != nil {
		return "", err
	}
	// The exported session may have been a child in a different store.
	data[0].Session.ParentSession = ""
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	// Ada's store has an event-parent foreign key. A checkpoint can list a child first.
	if _, err := tx.ExecContext(ctx, "PRAGMA defer_foreign_keys=ON"); err != nil {
		return "", err
	}
	imported := make([]CheckpointSession, 0, len(data))
	existing := make(map[string]CheckpointSession)
	for i, d := range data {
		v := d.Session
		v.originalCWD = nil
		if cwd != "" {
			v.CWD = cwd
		}
		// Ada creates local session records when it imports a checkpoint.
		v.Created = time.Now().UnixNano()
		inserted, err := s.insertSession(ctx, tx, v, true)
		if err != nil {
			return "", err
		}
		if !inserted {
			if i == 0 {
				return "", errors.New("that session already exists in this store")
			}
			existing[v.ID] = CheckpointSession{Session: v, Events: d.Events}
			continue
		}
		imported = append(imported, d)
	}
	// The bundle can supply snapshots for sub-agents already in this store.
	for hash, encoded := range cp.Blobs {
		if raw, valid := checkpointBlob(hash, encoded); valid {
			if err := putSnapshot(ctx, tx, hash, raw); err != nil {
				return "", err
			}
		}
	}
	eventParents := make(map[string]string)
	var candidates []Session
	for _, d := range imported {
		for _, e := range d.Events {
			if e.Session == "" {
				e.Session = d.Session.ID
			}
			if e.ID == "" {
				return "", errors.New("missing checkpoint event ID")
			}
			if e.Session != d.Session.ID || !json.Valid(e.Payload) {
				return "", errors.New("invalid checkpoint event")
			}
			e.Payload, err = canonicalJSONPayload(e.Payload)
			if err != nil {
				return "", err
			}
			inserted, err := s.insertEvent(ctx, tx, e, true)
			if err != nil {
				return "", err
			}
			// A repeated ID keeps its stored parent. Only newly inserted events can introduce a cycle.
			if !inserted {
				continue
			}
			eventParents[e.ID] = e.Parent
			// Only a spawn actually added by this import can claim a standalone child.
			if e.Kind == "agent_spawn" && len(existing) != 0 {
				child := existing[configString(configObject(e.Payload)["child"])].Session
				if child.ParentSession == e.Session && child.SpawnEvent == e.ID {
					candidates = append(candidates, child)
				}
			}
		}
	}
	if err := checkCheckpointCycles(eventParents); err != nil {
		return "", err
	}
	// A fork's head can refer to a later import. Its stored events must already have their parents.
	for _, d := range imported {
		var orphaned bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM events AS child
			WHERE child.session_id=? AND child.parent_id IS NOT NULL
				AND NOT EXISTS (SELECT 1 FROM events AS parent WHERE parent.id=child.parent_id)
		)`, d.Session.ID).Scan(&orphaned)
		if err != nil {
			return "", err
		}
		if orphaned {
			return "", errors.New("checkpoint event references a missing parent")
		}
	}
	if len(candidates) != 0 {
		children := make(map[string][]string)
		for _, d := range data {
			parent := d.Session.ParentSession
			children[parent] = append(children[parent], d.Session.ID)
		}
	reconnect:
		for _, v := range candidates {
			// Rewind traverses every descendant. Hold the whole unchanged tree
			// idle through commit, including turns that haven't written an event yet.
			pending := []string{v.ID}
			for len(pending) > 0 {
				id := pending[0]
				pending = pending[1:]
				part, ok := existing[id]
				if !ok {
					continue reconnect
				}
				unlock, err := s.lockIdleSession(id)
				if errors.Is(err, ErrBusy) {
					continue reconnect
				}
				if err != nil {
					return "", err
				}
				defer unlock()
				if id == v.ID {
					part.Session.ParentSession = ""
				}
				match, err := s.matchesAgent(ctx, tx, part, len(children[id]))
				if err != nil {
					return "", err
				}
				if !match {
					continue reconnect
				}
				pending = append(pending, children[id]...)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE sessions SET parent_session=? WHERE id=?`, v.ParentSession, v.ID); err != nil {
				return "", err
			}
			// An ACP client can no longer resume this session as a root.
			if _, err := tx.ExecContext(ctx, `DELETE FROM ada_activity WHERE session=? AND parent='' AND state='idle'`, v.ID); err != nil {
				return "", err
			}
		}
	}
	if err := checkMergedSessionCycles(ctx, tx, imported); err != nil {
		return "", err
	}
	return cp.Session.Session.ID, tx.Commit()
}

// Checking the count as well as each expected parent rules out extra local descendants.
func (s *Store) matchesAgent(ctx context.Context, tx *sql.Tx, child CheckpointSession, children int) (bool, error) {
	v := child.Session
	stored, err := scanSession(tx.QueryRowContext(ctx, `SELECT `+sessionColumns+` FROM sessions
		WHERE id=? AND parent_session IS ? AND (SELECT count(*) FROM sessions WHERE parent_session=?)=?
		AND NOT EXISTS (SELECT 1 FROM ada_activity WHERE session=? AND state<>'idle')`,
		v.ID, optionalStoreText(v.ParentSession), v.ID, children, v.ID))
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if stored.SpawnEvent != v.SpawnEvent || stored.Agent != v.Agent || stored.CWD != v.CWD ||
		stored.Head != v.Head || stored.Events != len(child.Events) {
		return false, nil
	}
	events, err := s.sessionEvents(tx, v.ID)
	if err != nil {
		return false, err
	}
	byID := make(map[string]Event, len(events))
	for _, e := range events {
		byID[e.ID] = e
	}
	for _, e := range child.Events {
		old, ok := byID[e.ID]
		payload, err := canonicalJSONPayload(e.Payload)
		if !ok || err != nil || e.Session != "" && e.Session != v.ID || old.Parent != e.Parent || old.Time != e.Time ||
			old.Kind != e.Kind || old.PluginID != e.PluginID || old.Tainted != e.Tainted ||
			old.TokensIn != e.TokensIn || old.TokensOut != e.TokensOut || !bytes.Equal(old.Payload, payload) {
			return false, nil
		}
		delete(byID, e.ID)
	}
	return true, nil
}

// Existing IDs retain their stored parents, which may refer to a previously
// missing session. Every new edge either starts or ends at an imported session.
func checkMergedSessionCycles(ctx context.Context, tx *sql.Tx, imported []CheckpointSession) error {
	parents := make(map[string]string, len(imported))
	for _, d := range imported {
		parents[d.Session.ID] = d.Session.ParentSession
	}
	for _, d := range imported {
		for id := d.Session.ParentSession; id != ""; {
			if _, seen := parents[id]; seen {
				break
			}
			var parent string
			err := tx.QueryRowContext(ctx, "SELECT COALESCE(parent_session,'') FROM sessions WHERE id=?", id).Scan(&parent)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			parents[id] = parent
			id = parent
		}
	}
	return checkCheckpointCycles(parents)
}

func checkCheckpointSessions(data []CheckpointSession) error {
	sessions := make(map[string]string, len(data))
	for _, d := range data {
		if _, ok := sessions[d.Session.ID]; ok || d.Session.ID == "" {
			return errors.New("duplicate or missing checkpoint session ID")
		}
		sessions[d.Session.ID] = d.Session.ParentSession
	}
	return checkCheckpointCycles(sessions)
}

func checkCheckpointCycles(parents map[string]string) error {
	// Reaching the same ID from a different walk joins an already checked path.
	visitedBy := make(map[string]string, len(parents))
	for start := range parents {
		for id := start; id != ""; id = parents[id] {
			if previous, seen := visitedBy[id]; seen {
				if previous == start {
					return errors.New("checkpoint contains a session or event cycle")
				}
				break
			}
			visitedBy[id] = start
		}
	}
	return nil
}

func writeJSONFile(name string, v any) error {
	p, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return atomicWrite(name, append(p, '\n'), os.FileMode(0600))
}
