package plane

import (
	"context"
	"encoding/base64"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// MCPCacheKey identifies the current credentials and can identify those used
// on the wire if an HTTP request refreshes its OAuth token.
type MCPCacheKey struct {
	Current         string
	FromAccessToken func(string) string
}

type mcpResponseCredentials struct {
	fromAccessToken func(string) string
	mu              sync.Mutex
	key             string
	mixed           bool
}

func (key MCPCacheKey) Track(ctx context.Context) (context.Context, func() (string, bool)) {
	if key.FromAccessToken == nil {
		return ctx, func() (string, bool) { return key.Current, true }
	}
	credentials := &mcpResponseCredentials{fromAccessToken: key.FromAccessToken}
	return context.WithValue(ctx, mcpResponseCredentialsKey{}, credentials), func() (string, bool) {
		credentials.mu.Lock()
		defer credentials.mu.Unlock()
		if credentials.key == "" {
			return key.Current, true
		}
		return credentials.key, !credentials.mixed
	}
}

type mcpResponseCredentialsKey struct{}

func recordMCPResponseCredentials(req *http.Request) {
	tracker, _ := req.Context().Value(mcpResponseCredentialsKey{}).(*mcpResponseCredentials)
	if tracker == nil || req.Method != http.MethodPost {
		return
	}
	switch req.Context().Value(mcpContentRequestKey{}) {
	case "tools/list", "resources/read", "resources/list", "prompts/list":
		token, ok := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
		if !ok {
			token = ""
		}
		key := tracker.fromAccessToken(token)
		tracker.mu.Lock()
		defer tracker.mu.Unlock()
		// A paginated result assembled under different credentials has no single
		// authorization context for reuse.
		tracker.mixed = tracker.mixed || tracker.key != "" && tracker.key != key
		tracker.key = key
	}
}

type mcpCacheEntry[T any] struct {
	value      T
	expires    time.Time
	credential string
}

func cacheMCPValue[T any](value T, ttl int64, scope, credential string) mcpCacheEntry[T] {
	if scope != "private" {
		credential = ""
	}
	return mcpCacheEntry[T]{value: value, expires: mcpExpires(ttl), credential: credential}
}

func mcpExpires(ttl int64) time.Time {
	ttl = min(ttl, math.MaxInt64/int64(time.Millisecond))
	return time.Now().Add(time.Duration(ttl) * time.Millisecond)
}

func (e mcpCacheEntry[T]) valid(credential string, now time.Time) bool {
	return now.Before(e.expires) && (e.credential == "" || e.credential == credential)
}

type mcpCachedList[T any] struct {
	entry      mcpCacheEntry[[]T]
	generation uint64
}

// A combined list inherits the shortest TTL and the strictest scope of any page.
type mcpListPolicy struct {
	ttl       *int64
	scope     string
	usedInput bool
}

func (p *mcpListPolicy) include(meta mcp.Meta, scope string) {
	if p.usedInput || meta[mcpInputUsedMeta] == true {
		*p = mcpListPolicy{usedInput: true}
		return
	}
	if ttl, ok := mcpTTL(meta); ok && (p.ttl == nil || ttl < *p.ttl) {
		p.ttl = &ttl
	}
	if p.scope == "" || scope == "private" {
		p.scope = scope
	}
}

type mcpCachedRead struct {
	mcpCacheEntry[*mcp.ReadResourceResult]
	size int
}

type mcpLocalCache struct {
	mu        sync.Mutex
	prompts   mcpCachedList[*mcp.Prompt]
	resources mcpCachedList[*mcp.Resource]
	reads     map[string]mcpCachedRead
}

func (c *mcpLocalCache) received(req *jsonrpc.Request) {
	if c == nil || req.IsCall() {
		return
	}
	switch req.Method {
	case "notifications/prompts/list_changed":
		c.mu.Lock()
		c.prompts.generation++
		c.prompts.entry = mcpCacheEntry[[]*mcp.Prompt]{}
		c.mu.Unlock()
	case "notifications/resources/list_changed", "notifications/resources/updated":
		c.mu.Lock()
		c.resources.generation++
		c.resources.entry = mcpCacheEntry[[]*mcp.Resource]{}
		clear(c.reads)
		c.mu.Unlock()
	}
}

func (conn *MCPConnection) Prompts(ctx context.Context, session *mcp.ClientSession, credential MCPCacheKey) ([]*mcp.Prompt, error) {
	return listMCPItems(ctx, &conn.cache, &conn.cache.prompts, credential, func(ctx context.Context, cursor string) ([]*mcp.Prompt, string, mcp.Meta, string, error) {
		result, err := session.ListPrompts(ctx, &mcp.ListPromptsParams{Cursor: cursor})
		if err != nil {
			return nil, "", nil, "", err
		}
		return result.Prompts, result.NextCursor, result.Meta, result.CacheScope, nil
	})
}

func (conn *MCPConnection) Resources(ctx context.Context, session *mcp.ClientSession, credential MCPCacheKey) ([]*mcp.Resource, error) {
	return listMCPItems(ctx, &conn.cache, &conn.cache.resources, credential, func(ctx context.Context, cursor string) ([]*mcp.Resource, string, mcp.Meta, string, error) {
		result, err := session.ListResources(ctx, &mcp.ListResourcesParams{Cursor: cursor})
		if err != nil {
			return nil, "", nil, "", err
		}
		return result.Resources, result.NextCursor, result.Meta, result.CacheScope, nil
	})
}

func listMCPItems[T any](ctx context.Context, c *mcpLocalCache, table *mcpCachedList[T], credential MCPCacheKey, page func(context.Context, string) ([]T, string, mcp.Meta, string, error)) ([]T, error) {
	c.mu.Lock()
	entry, generation := table.entry, table.generation
	c.mu.Unlock()
	if entry.valid(credential.Current, time.Now()) {
		return entry.value, nil
	}
	var items []T
	var policy mcpListPolicy
	ctx, responseKey := credential.Track(ctx)
	cursor := ""
	for range 20 {
		rows, next, meta, pageScope, err := page(ctx, cursor)
		if err != nil {
			return nil, err
		}
		items = append(items, rows...)
		policy.include(meta, pageScope)
		if next == "" {
			break
		}
		cursor = next
	}
	if key, ok := responseKey(); ok && policy.ttl != nil && *policy.ttl > 0 {
		c.mu.Lock()
		if generation == table.generation {
			table.entry = cacheMCPValue(items, *policy.ttl, policy.scope, key)
		}
		c.mu.Unlock()
	}
	return items, nil
}

func (conn *MCPConnection) ReadResource(ctx context.Context, session *mcp.ClientSession, uri string, credential MCPCacheKey) (*mcp.ReadResourceResult, error) {
	c := &conn.cache
	c.mu.Lock()
	entry, generation := c.reads[uri], c.resources.generation
	c.mu.Unlock()
	if entry.valid(credential.Current, time.Now()) {
		return entry.value, nil
	}
	ctx, responseKey := credential.Track(ctx)
	result, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri})
	if err != nil {
		return nil, err
	}
	if ttl, set := mcpTTL(result.Meta); set && ttl > 0 && result.Meta[mcpInputUsedMeta] != true {
		if key, ok := responseKey(); ok {
			c.cacheRead(uri, cacheMCPValue(result, ttl, result.CacheScope, key), generation)
		}
	}
	return result, nil
}

func (c *mcpLocalCache) cacheRead(uri string, entry mcpCacheEntry[*mcp.ReadResourceResult], generation uint64) {
	const maxReads, maxBytes, maxEntryBytes = 64, 16 << 20, 8 << 20
	size := 0
	for _, content := range entry.value.Contents {
		encoded, _ := content.Meta[mcpImageSourceMeta].(string)
		size += len(content.URI) + len(content.Text) + max(len(encoded), base64.StdEncoding.EncodedLen(len(content.Blob)))
	}
	if size > maxEntryBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if generation != c.resources.generation {
		return
	}
	if c.reads == nil {
		c.reads = make(map[string]mcpCachedRead)
	}
	delete(c.reads, uri)
	now, total := time.Now(), size
	for key, cached := range c.reads {
		if now.Before(cached.expires) {
			total += cached.size
		} else {
			delete(c.reads, key)
		}
	}
	for len(c.reads) >= maxReads || total > maxBytes {
		var earliest time.Time
		var victim string
		for key, cached := range c.reads {
			if earliest.IsZero() || cached.expires.Before(earliest) {
				victim, earliest = key, cached.expires
			}
		}
		total -= c.reads[victim].size
		delete(c.reads, victim)
	}
	c.reads[uri] = mcpCachedRead{mcpCacheEntry: entry, size: size}
}
