package ada

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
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

var errSessionLocked = fmt.Errorf("%w or locked by another operation", ErrBusy)

type sessionLock struct {
	file      *flock.Flock
	refs      int
	exclusive bool
}

// A turn holds one reference through its reports and children. Standalone
// writes also take a reference, sharing the file lock only within this Store.
func (s *Store) lockSession(id string) (func(), error) {
	return s.acquireSession(id, false)
}

// A parent changing a child's ownership or restoring its files must exclude
// direct prompts to the child, even from the same Store.
func (s *Store) lockIdleSession(id string) (func(), error) {
	return s.acquireSession(id, true)
}

func sessionLockName(id string) string {
	return fmt.Sprintf("session_%x", sha256.Sum256([]byte(id)))
}

func (s *Store) cleanupLock() (*flock.Flock, error) {
	if err := os.MkdirAll(s.activityDir, 0700); err != nil {
		return nil, err
	}
	return flock.New(filepath.Join(s.activityDir, "cleanup")), nil
}

func (s *Store) acquireSession(id string, exclusive bool) (func(), error) {
	if s.readOnly {
		return func() {}, nil
	}
	s.lockMu.Lock()
	defer s.lockMu.Unlock()
	lock := s.locks[id]
	if lock != nil && (exclusive || lock.exclusive) {
		return nil, errSessionLocked
	}
	if lock == nil {
		lock = &sessionLock{exclusive: exclusive}
		if !s.ephemeral {
			// Cleanup probes session locks one at a time. An admission cannot
			// start after its probe and before the delete transaction commits.
			gate, err := s.cleanupLock()
			if err != nil {
				return nil, err
			}
			if err := gate.RLock(); err != nil {
				return nil, err
			}
			defer gate.Unlock()
			// Keep this file separate from run_* owners and never unlink it.
			// Concurrent openers must always contend on the same file.
			lock.file = flock.New(filepath.Join(s.activityDir, sessionLockName(id)))
			ok, err := lock.file.TryLock()
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, errSessionLocked
			}
		}
		s.locks[id] = lock
	}
	lock.refs++
	return func() {
		s.lockMu.Lock()
		defer s.lockMu.Unlock()
		lock.refs--
		if lock.refs == 0 {
			delete(s.locks, id)
			if lock.file != nil {
				_ = lock.file.Unlock()
			}
		}
	}, nil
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
	return s.lockHeld(owner)
}

func (s *Store) lockHeld(name string) bool {
	// A liveness probe must never recreate a lock removed by a concurrent exit.
	lock := flock.New(filepath.Join(s.activityDir, name), flock.SetFlag(os.O_RDWR))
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

// A saved root prompt can still be resumed after its owner exits.
const recoverableActivity = `(parent='' AND anchor<>'' AND state IN ('running','waiting'))`

func (s *Store) pruneActivity() {
	if s.readOnly || s.ephemeral {
		return
	}
	// Only probe published owners. A new process may still be acquiring its lock.
	rows, err := s.db.Query("SELECT owner, MAX(NOT " + recoverableActivity + ") FROM ada_activity GROUP BY owner")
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
		s.db.Exec("DELETE FROM ada_activity WHERE owner=? AND NOT "+recoverableActivity, owner)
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
