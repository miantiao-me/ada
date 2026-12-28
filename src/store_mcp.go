package ada

import (
	"context"
	"math"
	"strings"
	"time"

	"github.com/miantiao-me/ada/src/plane"
	"github.com/miantiao-me/ada/src/wire"
)

const mcpCatalogSchema = `(
	server TEXT NOT NULL, scope_key TEXT NOT NULL, name TEXT NOT NULL,
	description TEXT NOT NULL, schema TEXT NOT NULL,
	fetched_ns INTEGER NOT NULL, expires_ns INTEGER NOT NULL, cache_scope TEXT NOT NULL,
	PRIMARY KEY(scope_key,name)
)`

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

const latestMCPCatalog = ` FROM ada_mcp_catalog WHERE scope_key=(
		SELECT scope_key FROM ada_mcp_catalog WHERE scope_key>=? AND scope_key<?
		ORDER BY fetched_ns DESC, scope_key LIMIT 1)`

func (s *Store) mcpTools(key string, includeExpired bool) ([]wire.Tool, error) {
	first, end := mcpCatalogRange(key)
	rows, err := s.db.Query("SELECT name,description,schema"+latestMCPCatalog+`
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
	_ = s.db.QueryRowContext(ctx, "SELECT schema"+latestMCPCatalog+" AND (scope_key=? OR cache_scope='public') AND name=?",
		first, end, key, name).Scan(&schema)
	return wire.ParseExact([]byte(schema))
}

func (s *Store) DropMCPCatalog(key string) error {
	first, end := mcpCatalogRange(key)
	_, err := s.db.Exec("DELETE FROM ada_mcp_catalog WHERE scope_key>=? AND scope_key<?", first, end)
	return err
}

func (s *Store) MCPToolCount(prefix string) (count int) {
	first, end := mcpCatalogRange(prefix)
	_ = s.db.QueryRow("SELECT COUNT(*)"+latestMCPCatalog, first, end).Scan(&count)
	return count
}

func (s *Store) SaveMCPCatalog(ctx context.Context, name, key string, c plane.Catalog) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	first, end := mcpCatalogRange(key)
	names := make([]string, len(c.Tools))
	for i, t := range c.Tools {
		names[i] = t.Name
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM ada_mcp_catalog WHERE scope_key>=? AND scope_key<?
        AND (scope_key<>? OR name NOT IN (SELECT value FROM json_each(?)))`, first, end, key, wire.JSON(names)); err != nil {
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
	if len(c.Tools) == 0 {
		return tx.Commit()
	}
	// A zero TTL forces rediscovery, but an identical expired row needs no new timestamp.
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO ada_mcp_catalog VALUES(?,?,?,?,?,?,?,?)
    ON CONFLICT(scope_key,name) DO UPDATE SET server=excluded.server,description=excluded.description,
        schema=excluded.schema, fetched_ns=excluded.fetched_ns, expires_ns=excluded.expires_ns, cache_scope=excluded.cache_scope
    WHERE server<>excluded.server OR description<>excluded.description OR schema<>excluded.schema
        OR cache_scope<>excluded.cache_scope OR (expires_ns<>excluded.expires_ns
        AND NOT (excluded.expires_ns=excluded.fetched_ns AND expires_ns BETWEEN 1 AND excluded.fetched_ns))`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, t := range c.Tools {
		_, err = stmt.ExecContext(ctx, name, key, t.Name, t.Description, wire.JSON(t.Schema), now, expires, c.Scope)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}
