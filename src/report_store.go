package ada

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

// Until a result is saved, an abandoned job can only report an unknown outcome.
func (k *Kernel) queueReport(parent, child, profile, description string) (string, error) {
	owner, err := k.activityOwner()
	if err != nil || owner == "" {
		return "", err
	}
	id := newStoredID("report")
	payload := wire.Object{"agent_id": child, "agent": profile, "description": description, "status": "interrupted", "report": "The agent was interrupted. Verify its work before explicitly resuming it. No actions have been retried."}
	_, err = k.Store.db.Exec(`INSERT INTO ada_reports(id,owner,parent,anchor,payload)
 SELECT ?,?,id,COALESCE(head,''),? FROM sessions WHERE id=?`, id, owner, wire.JSON(payload), parent)
	return id, err
}

func (s *Store) finishReport(id string, payload wire.Object) error {
	result, err := s.db.Exec("UPDATE ada_reports SET payload=? WHERE id=?", wire.JSON(payload), id)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (k *Kernel) recoverReports(ctx context.Context, parent string) error {
	if k.Store.ephemeral || k.Store.readOnly || k.llm.replay != nil {
		return nil
	}
	rows, err := k.Store.db.QueryContext(ctx, "SELECT id,owner FROM ada_reports WHERE parent=? ORDER BY id", parent)
	if err != nil {
		return err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id, owner string
		if err := rows.Scan(&id, &owner); err != nil {
			return err
		}
		if !k.Store.ownerAlive(owner) {
			ids = append(ids, id)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		if err := k.Store.deliverReport(ctx, parent, id, nil); err != nil {
			return err
		}
	}
	return nil
}

// Claim and append in one write transaction so concurrent resumes cannot double-deliver.
// A rewind keeps the report available on its original branch.
func (s *Store) deliverReport(ctx context.Context, parent, id string, current wire.Object) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var payload string
	err = tx.QueryRowContext(ctx, `WITH RECURSIVE branch(id) AS (
 SELECT head FROM sessions WHERE id=?
 UNION SELECT e.parent_id FROM events e JOIN branch b ON b.id=e.id WHERE e.parent_id IS NOT NULL
 ) DELETE FROM ada_reports WHERE id=? AND parent=? AND anchor IN (SELECT id FROM branch) RETURNING payload`, parent, id, parent).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if current != nil {
		payload = wire.JSON(current)
	}
	e := Event{ID: newStoredID("e"), Session: parent, Kind: "agent_report", Time: time.Now().UnixNano(), Tainted: true, Payload: []byte(wire.EscapeJSONControls(payload))}
	if err = s.appendEvent(ctx, tx, &e); err != nil {
		return err
	}
	return tx.Commit()
}
