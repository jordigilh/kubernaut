package ka

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// PoolSession represents an MCP session managed by the pool.
// *mcp.ClientSession satisfies this interface.
type PoolSession interface {
	CallTool(ctx context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, error)
	Ping(ctx context.Context, params *mcp.PingParams) error
	Close() error
}

// SessionFactory creates new MCP sessions for the pool.
type SessionFactory func(ctx context.Context) (PoolSession, error)

type poolKey struct {
	rrID     string
	username string
}

// SessionIdentifier is an optional interface that PoolSession implementations
// can satisfy to provide a transport-level session ID for audit logging.
type SessionIdentifier interface {
	SessionID() string
}

type poolEntry struct {
	session   PoolSession
	sessionID string
	lastUsed  time.Time
	onRelease func()
	// router is non-nil only for entries created via InjectVerified (the
	// kubernaut_investigate handoff path, #1637/DD-AF-015). It lets pooled
	// calls and kubernaut_watch explicitly subscribe to the one background
	// event watcher without competing for the session's event channel.
	router *EventRouter
}

func extractSessionID(s PoolSession) string {
	if si, ok := s.(SessionIdentifier); ok {
		return si.SessionID()
	}
	return "unknown"
}

// closeSessionBoundedTimeout bounds how long closeSessionBounded waits for
// PoolSession.Close() before abandoning it. A var (not const) so tests can
// shrink it, mirroring PooledToolCallTimeout's test-override pattern
// (pkg/apifrontend/tools/ka_tools.go).
var closeSessionBoundedTimeout = 5 * time.Second

// closeSessionBounded fires session.Close() and its bounding timer entirely
// in a background goroutine, so this call returns immediately regardless of
// how long (or whether) Close() ever completes (#1995). go-sdk@v1.7.0's
// streamableClientConn.Close() sends an HTTP DELETE that can block
// indefinitely if the server-side session has an in-flight tool handler
// that never returns (confirmed via a time-boxed spike) -- without this,
// a single poisoned session wedges EvictIdle's shared ticker (and, via
// this same helper, DrainAll/injectEntry) for every other (rr_id,
// username) pool entry forever. If Close() never returns, its innermost
// goroutine is abandoned (leaked until the underlying transport eventually
// errors out or the process exits); this is a deliberate, bounded
// trade-off versus an unbounded pool-wide stall.
func closeSessionBounded(session PoolSession, logger logr.Logger, sessionID string) {
	if session == nil {
		return
	}
	go func() {
		done := make(chan error, 1)
		go func() {
			done <- session.Close()
		}()
		select {
		case err := <-done:
			if err != nil {
				logger.Info("pooled session close returned error", "mcp_session_id", sessionID, "error", err.Error())
			}
		case <-time.After(closeSessionBoundedTimeout):
			logger.Info("pooled session close did not complete within bound, abandoning wait",
				"mcp_session_id", sessionID, "timeout", closeSessionBoundedTimeout.String())
		}
	}()
}

// PoolConfig configures the KASessionPool.
type PoolConfig struct {
	Factory    SessionFactory
	MaxEntries int
	IdleTTL    time.Duration
	Logger     logr.Logger
}

// KASessionPool manages persistent MCP sessions keyed by (rr_id, username).
// Each interactive investigation gets a dedicated session that persists across
// multiple tool calls (G2), with strict user isolation via composite keys (G9).
type KASessionPool struct {
	factory    SessionFactory
	mu         sync.RWMutex
	entries    map[poolKey]*poolEntry
	maxEntries int
	idleTTL    time.Duration
	logger     logr.Logger
}

// NewKASessionPool creates a new session pool.
func NewKASessionPool(cfg PoolConfig) *KASessionPool {
	maxEntries := cfg.MaxEntries
	if maxEntries <= 0 {
		maxEntries = 100
	}
	idleTTL := cfg.IdleTTL
	if idleTTL <= 0 {
		idleTTL = 10 * time.Minute
	}
	return &KASessionPool{
		factory:    cfg.Factory,
		entries:    make(map[poolKey]*poolEntry),
		maxEntries: maxEntries,
		idleTTL:    idleTTL,
		logger:     cfg.Logger,
	}
}

const pingTimeout = 2 * time.Second

// Acquire gets or creates a pooled session for the given (rrID, username).
// Sessions are keyed by composite (rrID, username) to enforce user isolation (G9).
// Cached sessions are proactively health-checked via Ping before reuse (#1387).
func (p *KASessionPool) Acquire(ctx context.Context, rrID, username string) (PoolSession, error) {
	key := poolKey{rrID: rrID, username: username}

	if reused, ok := p.tryReuseCachedSession(ctx, key, rrID, username); ok {
		return reused, nil
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if entry, ok := p.entries[key]; ok && entry != nil {
		entry.lastUsed = time.Now()
		return entry.session, nil
	}

	if len(p.entries) >= p.maxEntries {
		return nil, fmt.Errorf("session pool at max capacity (%d entries)", p.maxEntries)
	}

	session, err := p.factory(ctx)
	if err != nil {
		return nil, fmt.Errorf("create MCP session: %w", err)
	}

	sid := extractSessionID(session)
	p.entries[key] = &poolEntry{
		session:   session,
		sessionID: sid,
		lastUsed:  time.Now(),
	}

	return session, nil
}

// tryReuseCachedSession checks for an existing pooled entry for key and, if
// found, health-checks it via Ping before reuse. A failed health check
// evicts and closes the stale session and reports (nil, false) so the
// caller falls through to creating a fresh one.
func (p *KASessionPool) tryReuseCachedSession(ctx context.Context, key poolKey, rrID, username string) (PoolSession, bool) {
	p.mu.Lock()
	entry, exists := p.entries[key]
	if !exists || entry == nil {
		p.mu.Unlock()
		return nil, false
	}
	session := entry.session
	sid := entry.sessionID
	entry.lastUsed = time.Now()
	p.mu.Unlock()

	pingCtx, cancel := context.WithTimeout(ctx, pingTimeout)
	defer cancel()
	if err := session.Ping(pingCtx, nil); err != nil {
		p.logger.Info("cached session failed health check, evicting",
			"rr_id", rrID, "username", username, "mcp_session_id", sid, "error", err.Error())
		p.mu.Lock()
		var evictedEntry *poolEntry
		if cur, ok := p.entries[key]; ok && cur.session == session {
			evictedEntry = cur
			delete(p.entries, key)
		}
		p.mu.Unlock()
		if evictedEntry != nil && evictedEntry.onRelease != nil {
			evictedEntry.onRelease()
		}
		_ = session.Close()
		return nil, false
	}

	p.logger.Info("pool session reused (cache hit)",
		"rr_id", rrID, "username", username, "mcp_session_id", sid)
	return session, true
}

// Inject places an externally-created session into the pool under the given
// key. If a session already exists for the key, the old one is closed and
// replaced. Used to hand off the investigation MCP session so that subsequent
// tool calls (discover_workflows, select_workflow) reuse the same connection
// and driver lease without requiring a separate takeover.
func (p *KASessionPool) Inject(rrID, username string, session PoolSession) {
	p.injectEntry(rrID, username, session, nil, nil)
	p.logger.Info("session injected into pool",
		"rr_id", rrID, "username", username, "mcp_session_id", extractSessionID(session))
}

// InjectWithCleanup is like Inject but additionally stores an onRelease
// callback that is invoked when the entry is removed from the pool (by
// Release, EvictIdle, DrainAll, Acquire stale-eviction, or replacement).
// This enables deterministic cleanup of resources tied to the pooled session,
// such as the watchTerminalEvents goroutine (#1438).
func (p *KASessionPool) InjectWithCleanup(rrID, username string, session PoolSession, onRelease func()) {
	p.injectEntry(rrID, username, session, onRelease, nil)
	p.logger.Info("session injected into pool (with cleanup)",
		"rr_id", rrID, "username", username, "mcp_session_id", extractSessionID(session))
}

// InjectVerified pings the session before injecting it into the pool. If the
// session is dead (Ping fails), it is closed and an error is returned. This
// avoids inserting sessions that died between creation and injection (#1442).
// An optional onRelease callback is forwarded to InjectWithCleanup.
//
// InjectVerified always constructs and stores an EventRouter for the entry,
// returned alongside the (nil) error on success (#1637/DD-AF-009). This is
// the sole handoff path used after a blocking kubernaut_investigate, so the
// injected session is guaranteed to still be receiving KA's live
// notifications; RouterFor later exposes the same router to
// PooledMCPClient.callPooledTool. Callers that don't need it (most existing
// callers) can discard it: `_, err := pool.InjectVerified(...)`.
func (p *KASessionPool) InjectVerified(ctx context.Context, rrID, username string, session PoolSession, onRelease ...func()) (*EventRouter, error) {
	pingCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := session.Ping(pingCtx, nil); err != nil {
		p.logger.Info("session dead on inject, skipping",
			"rr_id", rrID, "username", username, "error", err.Error())
		_ = session.Close()
		return nil, fmt.Errorf("session dead on inject: %w", err)
	}
	var release func()
	if len(onRelease) > 0 && onRelease[0] != nil {
		release = onRelease[0]
	}
	router := NewEventRouter()
	p.injectEntry(rrID, username, session, release, router)
	return router, nil
}

// injectEntry is the shared low-level entry-construction/replacement logic
// used by Inject, InjectWithCleanup, and InjectVerified. router may be nil
// (Inject/InjectWithCleanup entries have no event router).
func (p *KASessionPool) injectEntry(rrID, username string, session PoolSession, onRelease func(), router *EventRouter) {
	key := poolKey{rrID: rrID, username: username}
	sid := extractSessionID(session)

	p.mu.Lock()
	old, exists := p.entries[key]
	p.entries[key] = &poolEntry{
		session:   session,
		sessionID: sid,
		lastUsed:  time.Now(),
		onRelease: onRelease,
		router:    router,
	}
	p.mu.Unlock()

	if exists {
		if old.onRelease != nil {
			old.onRelease()
		}
		if old.session != nil {
			closeSessionBounded(old.session, p.logger, old.sessionID)
		}
	}
}

// RouterFor returns the EventRouter for the pooled entry keyed by
// (rrID, username), or nil if no entry exists or the entry has no router
// (e.g. it was created via Inject/InjectWithCleanup rather than
// InjectVerified). #1637/DD-AF-015.
func (p *KASessionPool) RouterFor(rrID, username string) *EventRouter {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if e, ok := p.entries[poolKey{rrID: rrID, username: username}]; ok {
		return e.router
	}
	return nil
}

// Release closes and removes the session for the given (rrID, username).
func (p *KASessionPool) Release(rrID, username string) {
	key := poolKey{rrID: rrID, username: username}

	p.mu.Lock()
	entry, exists := p.entries[key]
	if exists {
		delete(p.entries, key)
	}
	p.mu.Unlock()

	if exists {
		if entry.onRelease != nil {
			entry.onRelease()
		}
		if entry.session != nil {
			p.logger.Info("pool session released",
				"rr_id", rrID, "username", username, "mcp_session_id", entry.sessionID)
			_ = entry.session.Close()
		}
	}
}

// ReleaseIfOwner closes and removes the (rrID, username) entry only when it
// still holds the given session (pointer identity, the same comparison
// tryReuseCachedSession uses for stale eviction). #2370 CodeRabbit F1: a
// delayed cancel that errored must not release a replacement session a
// concurrent call parked in the pool after a stale eviction — the caller
// only owns the session it actually used. Returns whether the entry was
// released.
func (p *KASessionPool) ReleaseIfOwner(rrID, username string, session PoolSession) bool {
	key := poolKey{rrID: rrID, username: username}

	p.mu.Lock()
	entry, exists := p.entries[key]
	if !exists || entry == nil || entry.session != session {
		p.mu.Unlock()
		return false
	}
	delete(p.entries, key)
	p.mu.Unlock()

	if entry.onRelease != nil {
		entry.onRelease()
	}
	if entry.session != nil {
		p.logger.Info("pool session released (owner-checked)",
			"rr_id", rrID, "username", username, "mcp_session_id", entry.sessionID)
		// closeSessionBounded, not a synchronous Close: the go-sdk's
		// Close can wait up to 5s on the session-termination DELETE, and
		// this runs in the failed-cancel response path (#2370 CodeRabbit
		// round 2).
		closeSessionBounded(entry.session, p.logger, entry.sessionID)
	}
	return true
}

// DrainAll closes all pooled sessions. Used during graceful shutdown (G14).
func (p *KASessionPool) DrainAll(ctx context.Context) error {
	p.mu.Lock()
	snapshot := make(map[poolKey]*poolEntry, len(p.entries))
	for k, v := range p.entries {
		snapshot[k] = v
	}
	p.entries = make(map[poolKey]*poolEntry)
	p.mu.Unlock()

	for _, entry := range snapshot {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("drain interrupted: %w", err)
		}
		if entry.onRelease != nil {
			entry.onRelease()
		}
		if entry.session != nil {
			closeSessionBounded(entry.session, p.logger, entry.sessionID)
		}
	}
	return nil
}

// EvictIdle removes pool entries that have been idle longer than the configured TTL.
// Returns the number of evicted entries. Safe for concurrent use.
func (p *KASessionPool) EvictIdle() int {
	cutoff := time.Now().Add(-p.idleTTL)

	p.mu.Lock()
	toEvict := make([]*poolEntry, 0, len(p.entries))
	var evicted int
	for key, entry := range p.entries {
		if entry.lastUsed.Before(cutoff) {
			toEvict = append(toEvict, entry)
			delete(p.entries, key)
			evicted++
		}
	}
	p.mu.Unlock()

	for _, e := range toEvict {
		if e.onRelease != nil {
			e.onRelease()
		}
		if e.session != nil {
			closeSessionBounded(e.session, p.logger, e.sessionID)
		}
	}
	return evicted
}

// Size returns the number of active pool entries.
func (p *KASessionPool) Size() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.entries)
}
