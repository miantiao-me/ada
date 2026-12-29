package ada

import (
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/gofrs/flock"
)

type LiveSession struct {
	ID     string `json:"id"`
	Parent string `json:"parent,omitempty"`
	PID    int    `json:"pid"`
	State  string `json:"state"`
	CWD    string `json:"cwd"`
}

type activityTracker struct {
	once    sync.Once
	owner   string
	lock    *flock.Flock
	err     error
	mu      sync.Mutex
	waiting map[string]int
}

// The OS releases the lock even on SIGKILL. No heartbeat or PID reuse heuristic is needed.
func (k *Kernel) activityOwner() (string, error) {
	a := &k.live
	a.once.Do(func() {
		if k.Store == nil || k.Store.ephemeral || k.Store.readOnly || k.llm != nil && k.llm.replay != nil {
			return
		}
		if a.err = os.MkdirAll(k.Store.activityDir, 0700); a.err != nil {
			return
		}
		k.Store.pruneActivity()
		owner := NewID("run")
		lock := flock.New(filepath.Join(k.Store.activityDir, owner))
		if a.err = lock.Lock(); a.err != nil {
			return
		}
		a.lock, a.owner = lock, owner
	})
	return a.owner, a.err
}

func (k *Kernel) closeActivity() {
	a := &k.live
	if a.lock == nil {
		return
	}
	k.Store.db.Exec("DELETE FROM ada_activity WHERE owner=?", a.owner)
	a.lock.Unlock()
	os.Remove(a.lock.Path())
}

func (s *Store) ownerAlive(owner string) bool {
	if !strings.HasPrefix(owner, "run_") || len(owner) != 28 {
		return true
	}
	if _, err := hex.DecodeString(owner[4:]); err != nil {
		return true
	}
	// A liveness probe must never recreate a lock removed by a concurrent exit.
	lock := flock.New(filepath.Join(s.activityDir, owner), flock.SetFlag(os.O_RDWR))
	ok, err := lock.TryLock()
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	if err != nil || !ok {
		return true
	}
	lock.Unlock()
	return false
}

func (s *Store) pruneActivity() {
	if s.readOnly || s.ephemeral {
		return
	}
	// Only probe published owners. A new process may still be acquiring its lock.
	rows, err := s.db.Query("SELECT owner, MAX(parent<>'' OR anchor='' OR state NOT IN ('running','waiting')) FROM ada_activity GROUP BY owner")
	if err != nil {
		return
	}
	var abandoned []string
	for rows.Next() {
		var owner string
		var staleRows bool
		if rows.Scan(&owner, &staleRows) != nil || s.ownerAlive(owner) {
			continue
		}
		os.Remove(filepath.Join(s.activityDir, owner))
		if staleRows {
			abandoned = append(abandoned, owner)
		}
	}
	rows.Close()
	for _, owner := range abandoned {
		// A root prompt can still explain an interruption on a saved branch.
		s.db.Exec("DELETE FROM ada_activity WHERE owner=? AND (parent<>'' OR anchor='' OR state NOT IN ('running','waiting'))", owner)
	}
}

func (k *Kernel) track(id, parent, state, anchor string) {
	if id == "" {
		return
	}
	owner, err := k.activityOwner()
	if err != nil || owner == "" {
		return
	}
	if state == "" {
		k.Store.db.Exec("DELETE FROM ada_activity WHERE owner=? AND session=?", owner, id)
		return
	}
	k.Store.db.Exec(`INSERT INTO ada_activity(owner,pid,session,parent,state,anchor) VALUES(?,?,?,?,?,?)
 ON CONFLICT(owner,session) DO UPDATE SET state=excluded.state,anchor=excluded.anchor,parent=excluded.parent
 WHERE state<>excluded.state OR anchor<>excluded.anchor OR parent<>excluded.parent`, owner, os.Getpid(), id, parent, state, anchor)
}

func (k *Kernel) finishActivity(id string) {
	owner, err := k.activityOwner()
	if err == nil && owner != "" {
		k.Store.db.Exec("UPDATE ada_activity SET state='idle',anchor='' WHERE owner=? AND session=? AND state<>'idle'", owner, id)
	}
}

func (k *Kernel) AttachSession(id string) { k.track(id, "", "idle", "") }
func (k *Kernel) DetachSession(id string) {
	k.clearGrants(id)
	k.track(id, "", "", "")
}

func (k *Kernel) waitingForPermission(id string, delta int) {
	owner, err := k.activityOwner()
	if err != nil || owner == "" {
		return
	}
	a := &k.live
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.waiting == nil {
		a.waiting = map[string]int{}
	}
	a.waiting[id] += delta
	var state string
	switch {
	case delta == 1 && a.waiting[id] == 1:
		state = "waiting"
	case a.waiting[id] == 0:
		delete(a.waiting, id)
		state = "running"
	default:
		return
	}
	k.Store.db.Exec("UPDATE ada_activity SET state=? WHERE owner=? AND session=? AND state<>?", state, owner, id, state)
}

func (k *Kernel) LiveSessions() ([]LiveSession, error) {
	k.Store.pruneActivity()
	out := []LiveSession{}
	rows, err := k.Store.db.Query(`SELECT owner,pid,session,parent,state,cwd FROM ada_activity JOIN sessions ON sessions.id=session ORDER BY session,pid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var row LiveSession
		var owner string
		if err := rows.Scan(&owner, &row.PID, &row.ID, &row.Parent, &row.State, &row.CWD); err != nil {
			return nil, err
		}
		if k.Store.ownerAlive(owner) {
			row.CWD = k.Config.Redact(row.CWD)
			out = append(out, row)
		}
	}
	return out, rows.Err()
}

// Only a prompt on the current branch can be interrupted. A normal cancel reaches idle.
func (k *Kernel) interruptedOwners(id string) []string {
	if k.Store == nil || k.Store.ephemeral || k.Store.readOnly {
		return nil
	}
	rows, err := k.Store.db.Query(`WITH RECURSIVE branch(id) AS (
 SELECT head FROM sessions WHERE id=?
 UNION SELECT e.parent_id FROM events e JOIN branch b ON b.id=e.id WHERE e.parent_id IS NOT NULL
 ) SELECT owner FROM ada_activity WHERE session=? AND state IN ('running','waiting') AND anchor<>'' AND anchor IN (SELECT id FROM branch)`, id, id)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var owners []string
	for rows.Next() {
		var owner string
		if rows.Scan(&owner) == nil && !k.Store.ownerAlive(owner) {
			owners = append(owners, owner)
		}
	}
	return owners
}
func (k *Kernel) Interrupted(id string) bool { return len(k.interruptedOwners(id)) > 0 }
