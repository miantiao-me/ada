package ada

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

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

func fileChanges(raw json.RawMessage) []Change {
	files := configArray(raw)
	changes := make([]Change, 0, len(files))
	for _, item := range files {
		fields := configObject(item)
		path, rel := configString(fields["path"]), configString(fields["rel"])
		if path == "" && rel == "" {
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
	return changes
}

func snapshotField(raw json.RawMessage) (*string, bool) {
	var hash *string
	if len(raw) > 0 && json.Unmarshal(raw, &hash) != nil {
		return nil, false
	}
	return hash, hash == nil || *hash != ""
}
