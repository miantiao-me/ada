package ada

import (
	"context"
	"database/sql"
	"errors"

	"github.com/miantiao-me/ada/src/wire"
)

func (k *Kernel) stateValue(ctx context.Context, s Scope, plugin string, in wire.Object) (any, error) {
	key, scope, sid := wire.Str(in["key"]), wire.Str(in["scope"]), wire.Str(in["session_id"])
	if s.state == nil || s.Session.ID == "" || sid != "" && sid != s.Session.ID {
		return nil, errors.New("state requires the active session")
	}
	if len(key) == 0 || len(key) > 128 {
		return nil, errors.New("state key must be 1–128 bytes")
	}
	val, write := in["value"]
	raw := wire.JSON(val)
	if len(raw) > 65536 {
		return nil, errors.New("state exceeds 64 KiB")
	}
	read := func(data string) (any, error) {
		if data == "" {
			return nil, nil
		}
		var result any
		err := wire.UnmarshalExact([]byte(data), &result)
		return result, err
	}
	space := s.Session.ID
	switch scope {
	case "turn":
		st := s.state
		st.mu.Lock()
		defer st.mu.Unlock()
		if st.pluginState == nil {
			st.pluginState = map[string]string{}
		}
		id := plugin + "\x00" + key
		if write {
			st.pluginState[id] = raw
		}
		return read(st.pluginState[id])
	case "branch":
		state, err := k.Store.branchState(ctx, space, plugin, key)
		if err != nil {
			return nil, err
		}
		if !write || state != nil && wire.JSON(state["value"]) == raw {
			return state["value"], nil
		}
		_, err = k.Store.Append(ctx, space, "plugin_state", wire.Object{"plugin": plugin, "key": key, "value": val}, 0, 0, false)
		return val, err
	case "project":
		space = "project:" + s.Session.CWD
	case "", "session":
	default:
		return nil, errors.New("unknown state scope")
	}
	db := k.Store.db
	var saved string
	err := db.QueryRowContext(ctx, "SELECT value FROM ada_state WHERE space=? AND plugin=? AND key=?", space, plugin, key).Scan(&saved)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if !write || saved == raw {
		return read(saved)
	}
	_, err = db.ExecContext(ctx, "INSERT INTO ada_state VALUES (?,?,?,?) ON CONFLICT(space,plugin,key) DO UPDATE SET value=excluded.value WHERE value<>excluded.value", space, plugin, key, raw)
	return val, err
}

// Close rows before stateValue appends on the store's single writer connection.
func (s *Store) branchState(ctx context.Context, sid, plugin, key string) (wire.Object, error) {
	rows, err := s.db.QueryContext(ctx, headEventsByKind, sid, "plugin_state")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		state := wire.ParseExact(e.Payload)
		if state["plugin"] == plugin && state["key"] == key {
			return state, nil
		}
	}
	return nil, rows.Err()
}

func (k *Kernel) lifecycle(ctx context.Context, s Scope, event string, data wire.Object) {
	if !s.replay && s.hasPluginHook(event) {
		k.runHooks(ctx, s, event, data)
	}
}
