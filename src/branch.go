package ada

import (
	"context"
	"errors"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

func (s *Store) cloneEvents(session Session) ([]Event, error) {
	// A fork can inherit its head or an alternate branch's ancestors from another session.
	events, err := queryRows(s.db, scanEvent, `WITH RECURSIVE tree(id) AS (
		SELECT id FROM events WHERE session_id=?
		UNION SELECT ?
		UNION SELECT e.parent_id FROM events e JOIN tree t ON e.id=t.id WHERE e.parent_id IS NOT NULL
	) SELECT `+eventColumns+` FROM tree t JOIN events e ON e.id=t.id ORDER BY e.id`, session.ID, session.Head)
	if err != nil {
		return nil, err
	}
	return checkpointEventOrder(events)
}

// Fork copies a path. Clone retains the alternate paths too. Neither operation
// transfers live clients, approvals, child ownership or file undo rights.
func (k *Kernel) Branch(ctx context.Context, id, target string, clone, summary bool) (Session, error) {
	st := k.Store
	original, err := st.Session(id)
	if err != nil {
		return Session{}, err
	}
	if clone && target != "" {
		return Session{}, errors.New("clone copies the full tree")
	}
	head := original.Head
	if target != "" {
		e, err := st.ResolveEvent(target)
		if err != nil || e.Session != original.ID {
			return Session{}, errors.New("event is not in this session")
		}
		head = e.ID
	}
	var events []Event
	if clone {
		events, err = st.cloneEvents(original)
	} else {
		events, err = st.eventPath(head)
	}
	if err != nil {
		return Session{}, err
	}
	ids := map[string]string{}
	for _, e := range events {
		ids[e.ID] = newStoredID("e")
	}
	dest := Session{ID: newStoredID("s"), CWD: original.CWD, Title: original.Title, Created: time.Now().UnixNano(), Head: ids[head]}
	var old []Event
	if summary && head != original.Head {
		old, err = st.eventPath(original.Head)
		if err != nil {
			return Session{}, err
		}
	}
	tx, err := st.db.BeginTx(ctx, nil)
	if err != nil {
		return Session{}, err
	}
	defer tx.Rollback()
	if _, err = st.insertSession(ctx, tx, dest, false); err != nil {
		return Session{}, err
	}
	stmt, err := tx.PrepareContext(ctx, insertEventSQL)
	if err != nil {
		return Session{}, err
	}
	defer stmt.Close()
	for _, e := range events {
		e.Session, e.Parent, e.ID = dest.ID, ids[e.Parent], ids[e.ID]
		if snapshotChangeEvent(e.Kind) || e.Kind == "compaction" || e.Kind == "user" || e.Kind == "agent_spawn" {
			v := wire.ParseExact(e.Payload)
			if v == nil {
				return Session{}, errors.New("invalid event")
			}
			if snapshotChangeEvent(e.Kind) {
				delete(v, "files")
			}
			delete(v, "child")
			if e.Kind == "user" {
				delete(v, "key")
			}
			if v["keep_from"] != nil {
				v["keep_from"] = ids[wire.Str(v["keep_from"])]
			}
			for i, ref := range wire.Arr(v["references"]) {
				wire.Arr(v["references"])[i] = ids[wire.Str(ref)]
			}
			e.Payload = []byte(wire.JSON(v))
		}
		if _, err = stmt.ExecContext(ctx, e.insertArgs()...); err != nil {
			return Session{}, err
		}
	}
	if summary && head != original.Head {
		for len(old) > 0 && ids[old[0].ID] != "" {
			old = old[1:]
		}
		if len(old) > 0 {
			note := turnContext{Source: "branch", Text: taint("branch", condensedTranscript(old, "", 4096))}
			e := Event{ID: newStoredID("e"), Session: dest.ID, Time: time.Now().UnixNano(), Kind: "context", Payload: []byte(wire.JSON(note)), Tainted: true}
			if err = st.appendEvent(ctx, tx, &e); err != nil {
				return Session{}, err
			}
			dest.Head = e.ID
		}
	}
	if err = tx.Commit(); err != nil {
		return Session{}, err
	}
	action := "fork"
	if clone {
		action = "clone"
	}
	k.branchChanged(ctx, dest, action, original.ID)
	return dest, nil
}

func (k *Kernel) branchChanged(ctx context.Context, dest Session, op, source string) {
	set := k.pluginSet.Load()
	if set == nil {
		return
	}
	scope := set.base
	scope.Session = dest
	scope.state = &scopeState{tools: map[string]wire.Tool{}}
	k.lifecycle(ctx, scope, "branch_changed", wire.Object{"action": op, "source_session": source, "head": dest.Head})
}

func (k *Kernel) moveBranch(s Session, id string) error {
	if err := k.Store.MoveHead(s.ID, id); err != nil {
		return err
	}
	s.Head = id
	k.branchChanged(k.ctx, s, "rewind", s.ID)
	return nil
}
