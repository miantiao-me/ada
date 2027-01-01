package ada

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

type CleanOptions struct {
	Days, Keep int
	Confirm    bool
}

func (o CleanOptions) Validate() error {
	if !(o.Days > 0 && o.Keep == 0 || o.Keep > 0 && o.Days == 0) {
		return errors.New("clean requires either --days N or --keep N with a positive integer")
	}
	if int64(o.Days) > math.MaxInt64/int64(24*time.Hour) {
		return errors.New("--days is too large")
	}
	return nil
}

type CleanResult struct {
	Preview  bool     `json:"preview"`
	Sessions []string `json:"sessions"`
	Children int      `json:"children"`
	Skipped  int      `json:"skipped"`
}

// A rewind can move head behind recent work. Count every branch and descendant
// before ranking roots, including agents with a separate working directory.
const cleanCandidates = `WITH RECURSIVE tree(root,id) AS (
	SELECT id,id FROM sessions WHERE parent_session IS NULL AND (?='' OR cwd=?)
		AND (?=0 OR head IS NOT NULL)
	UNION ALL SELECT t.root,s.id FROM tree t JOIN sessions s ON s.parent_session=t.id
), candidates AS (
	SELECT t.root, MAX(MAX(s.created_ns, COALESCE(
		(SELECT MAX(ts_ns) FROM events WHERE session_id=t.id), s.created_ns))) AS latest
	FROM tree t JOIN sessions s ON s.id=t.id GROUP BY t.root
	HAVING ?=0 OR latest<? ORDER BY latest DESC,t.root DESC LIMIT -1 OFFSET ?
), heads(sid,id) AS (
	SELECT s.id,s.head FROM candidates c JOIN tree t ON c.root=t.root JOIN sessions s ON s.id=t.id
	UNION SELECT h.sid,e.parent_id FROM heads h JOIN events e ON h.id=e.id WHERE e.kind IN ` + waitMetadata + `
)
SELECT t.root,t.id, t.id IN (
	SELECT h.sid FROM heads h JOIN events e ON e.id=h.id WHERE e.kind='waiting'
	UNION SELECT session FROM ada_activity WHERE ` + recoverableActivity + `
		OR owner IN (SELECT value FROM json_each(?))
) FROM candidates c JOIN tree t ON c.root=t.root
ORDER BY c.latest DESC,t.root DESC,t.id`

func (s *Store) Clean(ctx context.Context, cwd string, opt CleanOptions) (CleanResult, error) {
	result := CleanResult{Preview: !opt.Confirm, Sessions: []string{}}
	if err := opt.Validate(); err != nil {
		return result, err
	}
	if s.readOnly && opt.Confirm {
		return result, errors.New("cannot clean a read-only session database")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	owners, err := queryRows(tx, func(row rowScanner) (string, error) {
		var owner string
		err := row.Scan(&owner)
		return owner, err
	}, "SELECT DISTINCT owner FROM ada_activity")
	if err != nil {
		return result, err
	}
	live := slices.DeleteFunc(owners, func(owner string) bool { return !s.ownerAlive(owner) })
	s.lockMu.Lock()
	defer s.lockMu.Unlock()
	if opt.Confirm && !s.ephemeral {
		gate, err := s.cleanupLock()
		if err != nil {
			return result, err
		}
		if err := gate.Lock(); err != nil {
			return result, err
		}
		defer gate.Unlock()
	}
	cutoff := time.Now().Add(-time.Duration(opt.Days) * 24 * time.Hour).UnixNano()
	rows, err := tx.QueryContext(ctx, cleanCandidates, cwd, cwd, opt.Keep, opt.Days, cutoff, opt.Keep, wire.JSON(live))
	if err != nil {
		return result, err
	}
	defer rows.Close()
	roots := make(map[string]string)
	keep := map[string]bool{"": true} // An unselected session has no candidate root.
	for rows.Next() {
		var root, id string
		var protected bool
		if err := rows.Scan(&root, &id, &protected); err != nil {
			return result, err
		}
		roots[id] = root
		if root == id {
			result.Sessions = append(result.Sessions, root)
		}
		if protected || s.locks[id] != nil || !s.ephemeral && s.lockHeld(sessionLockName(id)) {
			keep[root] = true
		}
	}
	if err := rows.Err(); err != nil || len(roots) == 0 {
		return result, err
	}
	if err := keepInherited(ctx, tx, roots, keep); err != nil {
		return result, err
	}
	total := len(result.Sessions)
	result.Sessions = slices.DeleteFunc(result.Sessions, func(root string) bool { return keep[root] })
	result.Skipped = total - len(result.Sessions)
	var ids []string
	for id, root := range roots {
		if !keep[root] {
			ids = append(ids, id)
		}
	}
	result.Children = len(ids) - len(result.Sessions)
	if result.Preview || len(ids) == 0 {
		return result, nil
	}
	if err := deleteSessions(ctx, tx, wire.JSON(ids)); err != nil {
		return result, err
	}
	return result, tx.Commit()
}

// An imported checkpoint may inherit another session's head or an ancestor
// on any branch. Follow these links only from trees that will survive.
func keepInherited(ctx context.Context, tx *sql.Tx, roots map[string]string, keep map[string]bool) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT s.id,e.session_id FROM sessions s JOIN events e ON e.id=s.head WHERE s.id<>e.session_id
		UNION
		SELECT e.session_id,p.session_id FROM events e JOIN events p ON p.id=e.parent_id
		WHERE e.session_id<>p.session_id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	links := map[string][]string{}
	for rows.Next() {
		var from, to string
		if err := rows.Scan(&from, &to); err != nil {
			return err
		}
		a, b := roots[from], roots[to]
		if a != b && !keep[b] {
			links[a] = append(links[a], b)
		}
	}
	queue := slices.Collect(maps.Keys(keep))
	for i := 0; i < len(queue); i++ {
		for _, required := range links[queue[i]] {
			if !keep[required] {
				keep[required] = true
				queue = append(queue, required)
			}
		}
	}
	return rows.Err()
}

const selectedSessions = `(SELECT value FROM json_each(?1))`

// Only reclaim snapshots whose last reference disappears in this transaction.
const deleteSnapshots = `WITH files AS (
	SELECT e.session_id IN ` + selectedSessions + ` AS removed,
		json_extract(f.value,'$.before') AS previous, json_extract(f.value,'$.after') AS current
	FROM events e, json_each(CASE WHEN json_valid(CAST(e.payload AS TEXT))
		THEN CAST(e.payload AS TEXT) END, '$.files') f WHERE f.type='object'
), refs AS (
	SELECT removed,previous AS hash FROM files UNION ALL SELECT removed,current FROM files
)
DELETE FROM blobs WHERE hash IN (SELECT hash FROM refs GROUP BY hash HAVING MIN(removed)=1)`

func deleteSessions(ctx context.Context, tx *sql.Tx, ids string) error {
	// Without this index SQLite scans all events for each parent it deletes.
	// Build it on the first confirmed cleanup, including for existing stores.
	if _, err := tx.ExecContext(ctx, "CREATE INDEX IF NOT EXISTS idx_events_parent ON events(parent_id)"); err != nil {
		return err
	}
	for _, query := range []string{
		deleteSnapshots,
		"DELETE FROM ada_activity WHERE session IN " + selectedSessions,
		"DELETE FROM ada_state WHERE space IN " + selectedSessions,
		"DELETE FROM ada_reports WHERE parent IN " + selectedSessions,
		"DELETE FROM events WHERE session_id IN " + selectedSessions,
		"DELETE FROM sessions WHERE id IN " + selectedSessions,
	} {
		if _, err := tx.ExecContext(ctx, query, ids); err != nil {
			return err
		}
	}
	return nil
}
