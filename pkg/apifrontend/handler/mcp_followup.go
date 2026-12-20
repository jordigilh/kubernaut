package handler

// mcp_followup.go implements the AF-managed terminal-remediation follow-up
// session class (#2884, BR-INTERACTIVE-012) on top of the single
// StreamableHTTPHandler owned by NewMCPHandler. Design record (receipts
// against modelcontextprotocol/go-sdk v1.9.1): docs/tests/2884/SPIKE.md.
//
//   - Class discriminator: initialize `params._meta["kubernaut_session_type"]`
//     = "followup" (+ `_meta["kubernaut_followup_context"]={"rr_id":...}`).
//     The closed typed InitializeParams drops unknown top-level fields, but
//     `Meta map[string]any` (`_meta`) survives (shared.go:572).
//   - Two mcp.Server instances: the existing interactive server and a
//     follow-up server registering ONLY kubernaut_followup_query. getServer
//     is consulted only for session-creating requests (streamable.go:686);
//     session-bound traffic routes via the SDK's own session->server binding.
//   - The wrapper peeks the initialize body once, carries the resolved class
//     in the request context, and restores a re-readable body.
//   - Reuse registry: (principal, rr_id) -> session id, atomic claim AFTER
//     terminal-RR validation + SAR gate, token-scoped rollback (a failed
//     initialize evicts only its own reservation), reverse index
//     (sessionID -> key) populated by the EventStore wrapper's Open hook
//     (the ResponseWriter is passed through unchanged — no Write override,
//     the CodeQL reflected-xss sink), evicted on every teardown path via
//     the same wrapper observing SessionClosed.
//   - Hard lifetime cap: the go-sdk has no public close-by-session-id API,
//     so the reaper synthesizes an internal DELETE /mcp through the wrapped
//     handler (streamable.go:640-650), marked with a wrapper-internal
//     context key so the reason hint is not clobbered.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/sync/semaphore"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ratelimit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/tools"
)

// followupMetaSessionType is the _meta key carrying the session class.
const followupMetaSessionType = "kubernaut_session_type"

// followupMetaContext is the _meta key carrying the follow-up context block.
const followupMetaContext = "kubernaut_followup_context"

// followupClassFollowup is the only recognized non-interactive class value.
const followupClassFollowup = "followup"

// followupPlaceholderPrefix marks an in-flight initialize's reservation in
// the reuse registry. The remainder is a per-claim random token: rollback
// deletes the entry only while it still holds the CLAIMING request's token,
// so a failed initialize's deferred cleanup can never evict another
// request's reservation (CodeRabbit round-4, thread 4991002437).
const followupPlaceholderPrefix = "initializing:"

// isPlaceholder reports whether a forward-map entry is an in-flight
// initialize's reservation rather than a bound session id.
func isPlaceholder(id string) bool { return strings.HasPrefix(id, followupPlaceholderPrefix) }

// newPlaceholderToken mints a claim-scoped reservation token.
func newPlaceholderToken() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// Deterministic fallback: uniqueness within the process holds via
		// the nanosecond clock; the crypto source failing is a platform
		// defect, not a collision risk we can worsen.
		return followupPlaceholderPrefix + fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return followupPlaceholderPrefix + hex.EncodeToString(b[:])
}

// maxFollowupInitializePeekBytes bounds the body peek (SI-10).
const maxFollowupInitializePeekBytes = 1 << 20

// followupContextKey is the wrapper-internal context key for the resolved
// session class (and the reaper-origin marker on synthesized DELETEs).
type followupContextKey struct{}

// followupRequestClass is stashed on the request context by the dispatch
// wrapper before delegation; getServer reads it and never touches the body.
type followupRequestClass struct {
	IsFollowup bool
	RRID       string
	// ReqID is the client's JSON-RPC request id (raw bytes preserved —
	// integers must not round-trip through float64), echoed on typed
	// initialize rejections (JSON-RPC 2.0 §5.1).
	ReqID json.RawMessage
	// Principal and Phase are stashed at initialize so the EventStore
	// wrapper (which sees the same request context) can bind the session
	// and emit the started event — the SDK never calls our WriteHeader on
	// success paths (it sets the header map directly), so the bind cannot
	// live on a ResponseWriter wrapper without a Write override (the
	// CodeQL reflected-xss sink, PR #2887).
	Principal string
	Phase     string
	// CapDeadline is the hard lifetime-cap deadline, evaluated lazily at
	// tool-call time. The go-sdk runs tool handlers on the initialize-time
	// connection context (verified: session-bound tool calls observe the
	// class stashed at initialize, not the per-request one), so a
	// per-request "expired" flag would never be seen — a deadline
	// timestamp evaluated at call time is the only mechanism that works.
	CapDeadline time.Time
	// Reaper marks the reaper's synthesized DELETE so the DELETE-observer
	// skips reason-hint recording (the lifetime_cap hint is pre-recorded).
	Reaper bool
}

// followupSessionRRIDFromContext resolves the session's bound rr_id for a
// follow-up tool call (AC-4: the query rr_id must match the binding).
func followupSessionRRIDFromContext(ctx context.Context) string {
	if c, ok := ctx.Value(followupContextKey{}).(*followupRequestClass); ok && c != nil {
		return c.RRID
	}
	return ""
}

// FollowupConfig configures the follow-up session class. When nil or
// disabled, follow-up initializes are rejected fail-closed and the handler
// behaves byte-identically to the pre-#2884 interactive path.
type FollowupConfig struct {
	// Enabled gates the follow-up class. When false, follow-up initialize
	// is rejected fail-closed with a typed error.
	Enabled bool
	// LifetimeCap is the hard session lifetime; expiry triggers the
	// synthesized-DELETE reaper. Zero disables the cap (idle TTL still
	// applies through the SDK's SessionTimeout).
	LifetimeCap time.Duration
	// Resolver validates the rr_id is terminal at initialize (fail-closed).
	Resolver FollowupRRResolver
	// Authorizer is the existing per-tool SAR gate; the follow-up class
	// authorizes the kubernaut_followup_query verb at initialize AND at
	// every tool call (fail-closed, AC-6).
	Authorizer auth.ToolAuthorizer
	// Auditor emits followup.* events.
	Auditor audit.Emitter
	// Logger
	Logger logr.Logger
	// QueryDeps carries the follow-up query tool dependencies.
	QueryDeps tools.FollowupConfig
	// ToolTimeout bounds the follow-up query execution (mirrors the
	// bridge's per-tool timeout; CodeRabbit: apply MCP tool limits).
	ToolTimeout time.Duration
	// UserLimiter applies the per-user tool-call rate limit (mirrors the
	// bridge's UserLimiter).
	UserLimiter *ratelimit.UserLimiter
	// MaxConcurrentTools bounds concurrent follow-up query executions
	// (mirrors the bridge's semaphore; default 1).
	MaxConcurrentTools int
}

// FollowupRRResolver validates a follow-up initialize request's rr_id: it
// must resolve to a RemediationRequest in a terminal phase. Returning an
// error fails the initialize closed with a typed rejection.
type FollowupRRResolver interface {
	ResolveTerminalRR(ctx context.Context, rrID string) (phase string, err error)
}

// followupBinding is the reverse-index entry: the composite forward key is
// stored alongside its parsed parts so teardown attribution never re-parses
// a delimiter-ambiguous flattened key (a `|` in an IdP-sourced principal
// must not corrupt disposed-event attribution — AU-3/AU-9). started holds
// the session_started emission marker: it is released with the binding at
// evict, so the marker never outlives the session (CodeRabbit round-4,
// thread 4991002361).
type followupBinding struct {
	key       string
	principal string
	rrID      string
	started   bool
}

// followupRegistry is the session-ownership registry: the follow-up
// (principal, rr_id) -> session-id reuse map plus the interactive sessions'
// owner map, with the reverse index, bind timestamps, reason hints, and
// single-emission dispose bookkeeping. All map access is under mu.
type followupRegistry struct {
	mu sync.Mutex
	// forward maps "principal|rr_id" -> placeholder or session id
	// (follow-up sessions only).
	forward map[string]string
	// reverse maps sessionID -> binding (bound follow-up sessions only;
	// placeholders are request-scoped and rolled back).
	reverse map[string]followupBinding
	// interactiveOwners maps sessionID -> initializing principal for
	// interactive-class sessions (I6/A6: the shared DELETE route must not
	// let one authenticated principal terminate another's interactive
	// transport session — first-writer-wins, never rebound).
	interactiveOwners map[string]string
	// boundAt records bind timestamps for the lifetime-cap reaper.
	boundAt map[string]time.Time
	// hints maps sessionID -> teardown reason hint.
	hints map[string]string
}

func newFollowupRegistry() *followupRegistry {
	return &followupRegistry{
		forward:           make(map[string]string),
		reverse:           make(map[string]followupBinding),
		interactiveOwners: make(map[string]string),
		boundAt:           make(map[string]time.Time),
		hints:             make(map[string]string),
	}
}

func regKey(principal, rrID string) string { return principal + "|" + rrID }

// claim atomically reserves (principal, rr_id). ok=false means an active
// session (or an in-flight initialize) exists; existing is its id
// (placeholder-prefixed while initializing). On success, token is the
// claim-scoped reservation the deferred rollback must match (CodeRabbit
// round-4, thread 4991002437).
func (r *followupRegistry) claim(principal, rrID string) (existing, token string, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := regKey(principal, rrID)
	if id, live := r.forward[key]; live {
		return id, "", false
	}
	token = newPlaceholderToken()
	r.forward[key] = token
	return "", token, true
}

// bind records the session id after the initialize response header was seen
// (reverse index + bind timestamp).
func (r *followupRegistry) bind(principal, rrID, sessionID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := regKey(principal, rrID)
	r.forward[key] = sessionID
	r.reverse[sessionID] = followupBinding{key: key, principal: principal, rrID: rrID}
	r.boundAt[sessionID] = time.Now()
}

// boundSession reports the forward-map entry for (principal, rr_id): the
// bound session id, or the placeholder while an initialize is in flight.
// found=false means no entry exists.
func (r *followupRegistry) boundSession(principal, rrID string) (sessionID string, found bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	sessionID, found = r.forward[regKey(principal, rrID)]
	return sessionID, found
}

// rollback evicts the reservation only while it still holds the claiming
// request's token (SDK-level failure — transport 406 at the Accept check,
// connectStreamable error at streamable.go:739-742, or the initialize-failed
// cleanup at :764-769). A bound session is evicted via the event-store
// wrapper instead; another request's placeholder is never touched
// (CodeRabbit round-4, thread 4991002437).
func (r *followupRegistry) rollback(principal, rrID, token string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := regKey(principal, rrID)
	if r.forward[key] == token {
		delete(r.forward, key)
	}
}

// markStarted records the started-event emission on the session binding and
// reports whether this call is the first for the session (exactly-once
// emission). The marker is released with the binding at evict — a late
// Append after SessionClosed finds no binding and re-creates nothing
// (CodeRabbit round-4, thread 4991002361).
func (r *followupRegistry) markStarted(sessionID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	b, ok := r.reverse[sessionID]
	if !ok || b.started {
		return false
	}
	b.started = true
	r.reverse[sessionID] = b
	return true
}

// bindInteractive records the initializing principal for an interactive
// session, first-writer-wins (a later stream on the same session never
// rebinds — I6 plan-review r1 finding 4). Follow-up sessions are excluded:
// they carry their own binding.
func (r *followupRegistry) bindInteractive(sessionID, principal string) {
	if sessionID == "" || principal == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, isFollowup := r.reverse[sessionID]; isFollowup {
		return
	}
	if _, exists := r.interactiveOwners[sessionID]; exists {
		return
	}
	r.interactiveOwners[sessionID] = principal
}

// lookupSession returns the principal and rr_id bound to a follow-up
// session id (found=false when the session is not a follow-up session).
func (r *followupRegistry) lookupSession(sessionID string) (principal, rrID string, found bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	b, ok := r.reverse[sessionID]
	if !ok {
		return "", "", false
	}
	return b.principal, b.rrID, true
}

// lookupInteractiveOwner returns the initializing principal of an
// interactive session (found=false when unknown).
func (r *followupRegistry) lookupInteractiveOwner(sessionID string) (principal string, found bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.interactiveOwners[sessionID]
	return p, ok
}

// setHint records a teardown reason hint for a known follow-up session.
// First-writer-wins: a pre-recorded hint (the reaper's lifetime_cap) cannot
// be clobbered by a racing client DELETE observation, and vice versa
// (review finding 10).
func (r *followupRegistry) setHint(sessionID, reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, known := r.reverse[sessionID]; !known {
		return
	}
	if _, exists := r.hints[sessionID]; exists {
		return
	}
	r.hints[sessionID] = reason
}

// evict removes every entry for a sessionID — reverse index, forward key,
// bind timestamp and the hint — in one critical section, returning the
// binding and the reason hint. Single-emission guarantee: the deleted
// entries mean a second call finds nothing.
func (r *followupRegistry) evict(sessionID string) (principal, rrID, reason string, found bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	b, ok := r.reverse[sessionID]
	if ok {
		delete(r.reverse, sessionID)
		delete(r.forward, b.key)
		delete(r.boundAt, sessionID)
		principal, rrID = b.principal, b.rrID
	}
	delete(r.interactiveOwners, sessionID)
	reason = r.hints[sessionID]
	delete(r.hints, sessionID)
	return principal, rrID, reason, ok
}

// sessionsOlderThan lists session ids bound before the cutoff (reaper).
func (r *followupRegistry) sessionsOlderThan(cutoff time.Time) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var expired []string
	for sessionID, ts := range r.boundAt {
		if ts.Before(cutoff) {
			expired = append(expired, sessionID)
		}
	}
	return expired
}

// followupDisposeReasonUnknown is the honest default teardown reason when
// no hint was recorded (idle timer, initialize-failure cleanup, or any
// un-hinted close) — the wrapper cannot verify a specific cause.
const followupDisposeReasonUnknown = "unknown"

// followupEventStore wraps the EventStore chain to observe the follow-up
// initialize lifecycle (the SDK's per-request contexts flow into these
// hooks — connectStreamable passes req.Context() through, streamable.go:733):
//
//   - Open (fires when the initialize stream opens, AFTER the session id is
//     assigned): binds the (principal, rr_id) -> session id reverse index.
//   - Append (fires for successful in-stream responses AND for the SDK's
//     empty-data SSE priming event — streamable.go:1903-1910, excluded by
//     the non-empty guard) emits followup.session_started exactly once, on
//     the initialize's successful response. A typed initialize failure
//     therefore never emits a false started event; the marker rides the
//     registry binding and dies with it at evict.
//   - SessionClosed: evicts every registry entry in one critical section
//     and emits followup.session_disposed exactly once (single-emission
//     guarantee; honest unknown reason default; principal from the index,
//     never the context.TODO() the SDK passes — streamable.go:2149).
type followupEventStore struct {
	inner    mcp.EventStore
	registry *followupRegistry
	auditor  audit.Emitter
}

func (s *followupEventStore) Open(ctx context.Context, sessionID, streamID string) error {
	err := s.inner.Open(ctx, sessionID, streamID)
	if c, ok := ctx.Value(followupContextKey{}).(*followupRequestClass); ok && c != nil &&
		c.IsFollowup && c.Principal != "" && sessionID != "" {
		s.registry.bind(c.Principal, c.RRID, sessionID)
		return err
	}
	// Interactive sessions are bound to their initializing principal too
	// (I6/A6): the shared DELETE route enforces ownership for BOTH classes.
	// Interactive requests carry no class — read the identity directly.
	if sessionID != "" {
		if user := auth.UserIdentityFromContext(ctx); user != nil && user.Username != "" {
			s.registry.bindInteractive(sessionID, user.Username)
		}
	}
	return err
}

func (s *followupEventStore) Append(ctx context.Context, sessionID, streamID string, data []byte) error {
	err := s.inner.Append(ctx, sessionID, streamID, data)
	// len(data) > 0 excludes the SDK's SSE priming append (nil data before
	// the initialize parameters decode — CodeRabbit round-4, thread
	// 4991002363); jsonrpcMessageIsError excludes typed failures.
	if c, ok := ctx.Value(followupContextKey{}).(*followupRequestClass); ok && c != nil &&
		c.IsFollowup && sessionID != "" && len(data) > 0 && !jsonrpcMessageIsError(data) {
		if s.registry.markStarted(sessionID) && s.auditor != nil {
			s.auditor.Emit(ctx, &audit.Event{
				Type:          audit.EventFollowupSessionStarted,
				CorrelationID: c.RRID,
				UserID:        c.Principal,
				Detail: map[string]string{
					"session_class":  "followup",
					"mcp_session_id": sessionID,
					"rr_id":          c.RRID,
					"terminal_phase": c.Phase,
				},
			})
		}
	}
	return err
}

// jsonrpcMessageIsError reports whether a raw JSON-RPC message carries an
// error object. jsonrpc-level failures (e.g. typed initialize param decode
// errors) ride the stream through Append just like successes — only the
// successful initialize response may emit the started event.
func jsonrpcMessageIsError(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	var msg struct {
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(data, &msg); err != nil {
		return false
	}
	return len(msg.Error) > 0 && !bytes.Equal(bytes.TrimSpace(msg.Error), []byte("null"))
}

func (s *followupEventStore) After(ctx context.Context, sessionID, streamID string, index int) iter.Seq2[[]byte, error] {
	return s.inner.After(ctx, sessionID, streamID, index)
}

func (s *followupEventStore) SessionClosed(ctx context.Context, sessionID string) error {
	err := s.inner.SessionClosed(ctx, sessionID)
	principal, rrID, reason, found := s.registry.evict(sessionID)
	if found && s.auditor != nil {
		if reason == "" {
			// Honest default: no hint means the teardown was not
			// client-attributed (idle timer, initialize-failure cleanup, or
			// any un-hinted close) — labeling it idle_timeout would be a
			// factual claim the wrapper cannot make (review finding 4).
			reason = followupDisposeReasonUnknown
		}
		s.auditor.Emit(ctx, &audit.Event{
			Type:          audit.EventFollowupSessionDisposed,
			CorrelationID: rrID,
			UserID:        principal,
			Detail: map[string]string{
				"session_class":  "followup",
				"mcp_session_id": sessionID,
				"reason":         reason,
				"rr_id":          rrID,
			},
		})
	}
	return err
}

// jsonrpcRequest is the minimal JSON-RPC shape for the initialize peek.
type jsonrpcRequest struct {
	Method string          `json:"method"`
	ID     json.RawMessage `json:"id"`
	Params struct {
		Meta map[string]any `json:"_meta"`
	} `json:"params"`
}

// followupBodyReplay replays the bytes consumed by the peek and streams the
// unread tail through, keeping the original body's closer (CodeRabbit:
// preserve unread bytes and the original read error handling). A non-EOF
// read error captured during the peek is replayed after the buffered bytes
// drain: one-shot body errors do not repeat on re-read, so without the
// captured error the SDK would see a clean EOF instead of the failure it
// would have received without the wrapper (CodeRabbit round-7, thread
// 4989813359).
type followupBodyReplay struct {
	io.Reader
	io.Closer
	replayErr error
}

// Read streams the buffered bytes and unread tail, then surfaces the
// captured read error in place of the synthetic EOF.
func (b *followupBodyReplay) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err == io.EOF && b.replayErr != nil {
		return n, b.replayErr
	}
	return n, err
}

// peekFollowupInitialize parses a bounded body to detect a follow-up
// initialize request and restores a re-readable body that preserves the
// unread tail. Returns nil for every request it cannot classify as
// follow-up (interactive class; byte-identical behavior): malformed,
// unreadable or oversized bodies pass through to the SDK/router, which own
// protocol and limit errors — the wrapper never rejects what it cannot
// classify.
func peekFollowupInitialize(r *http.Request) *followupRequestClass {
	if r.Method != http.MethodPost || r.Header.Get("Mcp-Session-Id") != "" {
		return nil
	}
	var buf bytes.Buffer
	n, err := io.CopyN(&buf, r.Body, maxFollowupInitializePeekBytes+1)
	replay := &followupBodyReplay{
		Reader: io.MultiReader(&buf, r.Body),
		Closer: r.Body,
	}
	if err != nil && !errors.Is(err, io.EOF) {
		// The peek consumed a read error the original body will not
		// repeat — replay it after the buffered bytes so the SDK sees
		// the same failure it would have seen unwrapped.
		replay.replayErr = err
	}
	r.Body = replay
	if err != nil && !errors.Is(err, io.EOF) {
		return nil
	}
	if n > maxFollowupInitializePeekBytes {
		// Oversized: the router's own body limit owns the rejection; the
		// replay preserves everything so the SDK sees the full body.
		return nil
	}
	body := buf.Bytes()
	if len(body) == 0 {
		return nil
	}
	var req jsonrpcRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil
	}
	if req.Method != "initialize" {
		return nil
	}
	if sType, _ := req.Params.Meta[followupMetaSessionType].(string); sType != followupClassFollowup {
		return nil
	}
	rrID := ""
	if ctxMap, ok := req.Params.Meta[followupMetaContext].(map[string]any); ok {
		if v, ok := ctxMap["rr_id"].(string); ok {
			rrID = strings.TrimSpace(v)
		}
	}
	return &followupRequestClass{IsFollowup: true, RRID: rrID, ReqID: req.ID}
}

// followupDispatchHandler wraps the SDK StreamableHTTPHandler and owns the
// class split, the session-ownership registry (both classes), the reuse
// registry, the started/disposed audit events, the reason hints and the
// lifetime-cap reaper.
type followupDispatchHandler struct {
	inner    http.Handler
	followup *mcp.Server
	cfg      *FollowupConfig
	registry *followupRegistry
	// bridgeActive records whether the interactive server dispatches real
	// tool handlers (Bridge != nil). The follow-up class is fail-closed on
	// the stub path: answering requires the real backend (UT-AF-2884-015).
	bridgeActive bool
	stop         chan struct{}
	stopOnce     sync.Once
	// reaperStarted guards reaperDone (N1: Stop must not deadlock when the
	// reaper never started — LifetimeCap == 0).
	reaperStarted bool
	reaperDone    chan struct{}
}

// followupServerFor builds the follow-up mcp.Server with the single-tool
// grant (all lifecycle/write tools absent — unknown-tool rejection).
func followupServerFor(cfg *FollowupConfig) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "kubernaut-apifrontend",
		Version: "0.0.0",
	}, nil)
	maxConcurrent := cfg.MaxConcurrentTools
	if maxConcurrent < 1 {
		maxConcurrent = 1
	}
	registerFollowupTools(srv, cfg, semaphore.NewWeighted(int64(maxConcurrent)))
	return srv
}

// getServerClosure returns the getServer callback the SDK consults only
// for session-creating requests (streamable.go:686): the class travels in
// the request context; the body is never touched here.
func (w *followupDispatchHandler) getServerClosure(interactive *mcp.Server) func(*http.Request) *mcp.Server {
	return func(r *http.Request) *mcp.Server {
		if c, ok := r.Context().Value(followupContextKey{}).(*followupRequestClass); ok && c != nil && c.IsFollowup {
			return w.followup
		}
		return interactive
	}
}

// startReaper launches the lifetime-cap reaper exactly once; the done
// channel is created here so Stop never waits on a channel no goroutine
// will close (N1).
func (w *followupDispatchHandler) startReaper() {
	w.reaperDone = make(chan struct{})
	w.reaperStarted = true
	go w.reaper()
}

// reaper synthesizes internal DELETE /mcp requests for sessions exceeding
// the hard lifetime cap. Precondition (SPIKE.md Q3): AF populates no SDK
// auth.TokenInfo and the synthesized context carries no protocol-version
// header, so the SDK's session-hijack and version checks pass. Re-pin if
// SDK token wiring ever lands.
func (w *followupDispatchHandler) reaper() {
	defer close(w.reaperDone)
	interval := w.cfg.LifetimeCap / 12
	if interval < time.Second {
		interval = time.Second
	}
	if interval > time.Minute {
		interval = time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-w.stop:
			return
		case <-ticker.C:
			// Panic isolation (review finding 9): a panic inside the SDK on
			// a synthesized DELETE must not kill the process — log and
			// continue with the next tick.
			func() {
				defer func() {
					if r := recover(); r != nil {
						if w.cfg.Logger.GetSink() != nil {
							w.cfg.Logger.Error(fmt.Errorf("panic: %v", r), "follow-up lifetime-cap reaper iteration panicked")
						}
					}
				}()
				for _, sessionID := range w.registry.sessionsOlderThan(time.Now().Add(-w.cfg.LifetimeCap)) {
					w.registry.setHint(sessionID, "lifetime_cap")
					req, _ := http.NewRequestWithContext(
						context.WithValue(context.Background(), followupContextKey{}, &followupRequestClass{Reaper: true}),
						http.MethodDelete, "/mcp", nil)
					req.Header.Set("Mcp-Session-Id", sessionID)
					w.ServeHTTP(&throwawayResponseRecorder{}, req)
				}
			}()
		}
	}
}

// Stop halts the reaper and waits for it to exit (test/teardown hook).
// When the reaper never started (LifetimeCap == 0) there is nothing to
// wait on — guarded by reaperStarted so Stop cannot deadlock (N1).
func (w *followupDispatchHandler) Stop() {
	w.stopOnce.Do(func() { close(w.stop) })
	if w.reaperStarted {
		<-w.reaperDone
	}
}

// StopFollowupReaper halts the follow-up lifetime-cap reaper. NewMCPHandler
// returns the dispatcher as its http.Handler; callers that rebuild handlers
// (tests) should type-assert this interface and stop the reaper goroutine
// instead of leaking it.
func (w *followupDispatchHandler) StopFollowupReaper() { w.Stop() }

// StoppableFollowupReaper is the teardown hook NewMCPHandler's handler
// implements when the follow-up class is wired.
type StoppableFollowupReaper interface {
	StopFollowupReaper()
}

// throwawayResponseRecorder discards the synthesized DELETE response.
type throwawayResponseRecorder struct{}

func (*throwawayResponseRecorder) Header() http.Header       { return http.Header{} }
func (*throwawayResponseRecorder) Write([]byte) (int, error) { return 0, nil }
func (*throwawayResponseRecorder) WriteHeader(int)           {}

// followupInitializeError writes the typed JSON-RPC rejection for a failed
// follow-up initialize (non-terminal rr_id, disabled config, SAR denial,
// reuse conflict). The SDK has no initialize hook, so the wrapper owns the
// error envelope (SPIKE.md Q1 deviation note); the client's request id is
// echoed (raw bytes preserved) so a strict client can correlate the
// rejection. The encoder disables HTML escaping (json.Marshal would rewrite
// "<" to "\u003c" inside the echoed token — round-trip-identical JSON, but
// not byte-for-byte; CodeRabbit round-7, thread 4989813354).
func followupInitializeError(w http.ResponseWriter, reqID json.RawMessage, msg string) {
	if len(reqID) == 0 {
		reqID = json.RawMessage("0")
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(map[string]any{
		"jsonrpc": "2.0",
		"id":      reqID,
		"error":   map[string]any{"code": -32600, "message": msg},
	})
}

// ServeHTTP implements the class dispatch.
func (w *followupDispatchHandler) ServeHTTP(resp http.ResponseWriter, req *http.Request) {
	class := peekFollowupInitialize(req)

	if class == nil || !class.IsFollowup {
		// Interactive class (or session-bound follow-up traffic). Session-
		// bound follow-up traffic first passes the ownership check (a
		// rejected principal must not leave a client_delete hint on a
		// session it was refused to delete); the tool-level rr_id binding
		// and the lazy lifetime-cap deadline ride the initialize-time
		// connection context (see followupRequestClass.CapDeadline's field
		// comment for the SDK receipt) and are NOT re-derived here.
		if !w.checkSessionOwnership(resp, req) {
			return
		}
		w.recordClientDeleteHint(req)
		w.inner.ServeHTTP(resp, req)
		return
	}

	phase, rejected := w.gateFollowupInitialize(resp, req, class)
	if rejected {
		return
	}
	principal := w.principalFrom(req)

	claimed, myToken, ok := w.registry.claim(principal, class.RRID)
	if !ok {
		if isPlaceholder(claimed) {
			w.refuseInitialize(resp, req, class, class.RRID, "session_initializing",
				"a follow-up session for this remediation is initializing; retry shortly")
		} else {
			w.refuseInitialize(resp, req, class, class.RRID, "session_exists",
				fmt.Sprintf("a follow-up session already exists for this remediation (session %s); dispose it first or reuse its session id", claimed))
		}
		return
	}

	// Stash the resolved principal and terminal phase on the class: the
	// EventStore wrapper reads them from the same request context to bind
	// the session (Open) and emit the started event on the successful
	// initialize response (Append) — RPC-error responses bypass Append, so
	// a typed initialize failure never emits a false started event
	// (CodeRabbit). The ResponseWriter is passed through unchanged: the
	// SDK's success paths never call WriteHeader (implicit 200) and a
	// Write override is the CodeQL reflected-xss sink (PR #2887).
	class.Principal = principal
	class.Phase = phase
	// Request-scoped rollback: the reservation is evicted only while it
	// still holds THIS request's token — a failed initialize (SDK-level
	// failure, streamable.go:739-742 or :764-769, leaving no Mcp-Session-Id
	// response header) never permanently blocks the (principal, rr_id) pair
	// (UT-AF-2884-019), and its deferred cleanup can never remove another
	// request's placeholder for the same pair (CodeRabbit round-4, thread
	// 4991002437).
	defer w.registry.rollback(principal, class.RRID, myToken)

	// Carry the class so getServer picks the follow-up server; the body
	// was restored by the peek. The CapDeadline rides the class because
	// tool handlers observe this initialize-time context.
	if w.cfg.LifetimeCap > 0 {
		class.CapDeadline = time.Now().Add(w.cfg.LifetimeCap)
	}
	req = req.WithContext(context.WithValue(req.Context(), followupContextKey{}, class))
	w.inner.ServeHTTP(resp, req)
}

// checkSessionOwnership rejects session-bound requests whose authenticated
// principal differs from the principal that initialized the session, for
// BOTH session classes (I6/A6: the shared DELETE route must not let one
// authenticated principal terminate another's interactive transport
// session; the SDK's own session-hijack check is inert because AF populates
// no auth.TokenInfo — SPIKE.md Q3). For known follow-up sessions it also
// re-runs the per-tool SAR with the CURRENT request identity (revoked
// groups take effect within the SAR cache TTL, not the session lifetime).
// Unknown session ids pass through to the SDK (404). The reaper's
// synthesized DELETE is exempt via its marker. Returns false when the
// request was rejected.
func (w *followupDispatchHandler) checkSessionOwnership(resp http.ResponseWriter, req *http.Request) bool {
	// The reaper's synthesized DELETE carries its own marker and no
	// authenticated principal; it is exempt from the ownership check.
	if c, ok := req.Context().Value(followupContextKey{}).(*followupRequestClass); ok && c != nil && c.Reaper {
		return true
	}
	sid := req.Header.Get("Mcp-Session-Id")
	if sid == "" {
		return true
	}
	requestPrincipal := w.principalFrom(req)
	if boundPrincipal, rrID, known := w.registry.lookupSession(sid); known {
		return w.checkFollowupSessionAccess(resp, req, sid, rrID, boundPrincipal, requestPrincipal)
	}
	// Interactive sessions: enforce the initializing principal (the
	// registry binds every session at Open; pre-restart sessions are
	// unknown and pass to the SDK's 404).
	if owner, known := w.registry.lookupInteractiveOwner(sid); known && requestPrincipal != owner {
		// Fresh-eyes edge 1: without a stable correlation key, a
		// session-hijack attempt persists under a random UUID and can
		// never be found by correlation-scoped queries — use the session
		// id itself as the correlation so the denial is reconstructable.
		w.emitOwnershipRefusal(req, sid, "", requestPrincipal, sid, owner, "principal_mismatch")
		followupInitializeError(resp, reqIDFromRequest(req), "the MCP session belongs to another principal")
		return false
	}
	return true
}

// checkFollowupSessionAccess enforces ownership and current-identity SAR
// for a known follow-up session.
func (w *followupDispatchHandler) checkFollowupSessionAccess(resp http.ResponseWriter, req *http.Request, sid, rrID, boundPrincipal, requestPrincipal string) bool {
	if requestPrincipal != boundPrincipal {
		w.emitOwnershipRefusal(req, rrID, rrID, requestPrincipal, sid, boundPrincipal, "principal_mismatch")
		followupInitializeError(resp, reqIDFromRequest(req), "the follow-up session belongs to another principal")
		return false
	}
	// Current-identity SAR re-authorization (group revocation must take
	// effect within the SAR cache TTL, not the session lifetime).
	user := auth.UserIdentityFromContext(req.Context())
	if user == nil || w.cfg.Authorizer == nil {
		return true
	}
	allowed, err := w.cfg.Authorizer.Check(req.Context(), user.Username, user.Groups, tools.FollowupQueryToolName)
	if err == nil && allowed {
		return true
	}
	w.emitOwnershipRefusal(req, rrID, rrID, requestPrincipal, sid, boundPrincipal, "sar_denied")
	followupInitializeError(resp, reqIDFromRequest(req), "follow-up query not granted to this principal")
	return false
}

// emitOwnershipRefusal audits a session-bound rejection with both
// principals for attribution (AU-3/AU-12). correlationID is the rr_id for
// follow-up sessions (empty-rr_id callers pass the session id — fresh-eyes
// edge 1: session-bound denials must remain queryable by a stable key).
func (w *followupDispatchHandler) emitOwnershipRefusal(req *http.Request, correlationID, rrID, requestPrincipal, sid, boundPrincipal, reason string) {
	if w.cfg.Auditor == nil {
		return
	}
	sessionClass := "interactive"
	if rrID != "" {
		sessionClass = "followup"
	}
	w.cfg.Auditor.Emit(req.Context(), &audit.Event{
		Type:          audit.EventFollowupOutOfScopeRefused,
		CorrelationID: correlationID,
		UserID:        requestPrincipal,
		Detail: map[string]string{
			"session_class":   sessionClass,
			"reason":          reason,
			"mcp_session_id":  sid,
			"bound_principal": boundPrincipal,
			"rr_id":           rrID,
		},
	})
}

// reqIDFromRequest extracts the client's JSON-RPC request id for typed
// error envelopes (raw bytes preserved; best-effort: unparseable bodies get
// the 0 fallback).
func reqIDFromRequest(req *http.Request) json.RawMessage {
	var buf bytes.Buffer
	n, err := io.CopyN(&buf, req.Body, maxFollowupInitializePeekBytes+1)
	replay := &followupBodyReplay{
		Reader: io.MultiReader(&buf, req.Body),
		Closer: req.Body,
	}
	if err != nil && !errors.Is(err, io.EOF) {
		// Same one-shot-error discipline as the initialize peek (the body
		// never repeats a read error; the rejection path does not re-read
		// it, but the replay must still be faithful).
		replay.replayErr = err
	}
	req.Body = replay
	if (err != nil && !errors.Is(err, io.EOF)) || n == 0 || n > maxFollowupInitializePeekBytes {
		return json.RawMessage("0")
	}
	var rpc struct {
		ID json.RawMessage `json:"id"`
	}
	if err := json.Unmarshal(buf.Bytes(), &rpc); err != nil {
		return json.RawMessage("0")
	}
	return rpc.ID
}

// recordClientDeleteHint records the client_delete reason hint for client
// DELETEs of known follow-up sessions; reaper-origin DELETEs carry the
// wrapper-internal marker and are skipped (their lifetime_cap hint was
// pre-recorded, so it cannot be clobbered).
func (w *followupDispatchHandler) recordClientDeleteHint(req *http.Request) {
	if req.Method != http.MethodDelete {
		return
	}
	sid := req.Header.Get("Mcp-Session-Id")
	if sid == "" {
		return
	}
	if c, ok := req.Context().Value(followupContextKey{}).(*followupRequestClass); ok && c != nil && c.Reaper {
		return
	}
	if _, _, known := w.registry.lookupSession(sid); known {
		w.registry.setHint(sid, "client_delete")
	}
}

// principalFrom extracts the authenticated principal (empty when missing).
func (w *followupDispatchHandler) principalFrom(req *http.Request) string {
	if user := auth.UserIdentityFromContext(req.Context()); user != nil {
		return user.Username
	}
	return ""
}

// gateFollowupInitialize runs the fail-closed gate chain before the SDK
// sees a follow-up initialize: availability, authentication, the per-tool
// SAR verb, the required rr_id, and the terminal-RR check. It returns the
// resolved terminal phase and whether the request was rejected.
func (w *followupDispatchHandler) gateFollowupInitialize(resp http.ResponseWriter, req *http.Request, class *followupRequestClass) (phase string, rejected bool) {
	// Audited refusal: the rejection is part of the follow-up lifecycle
	// record (AU-2/AU-3; reason identifies the gate). These five gates fire
	// BEFORE the rr_id is verified, so the denial correlates under the
	// request-scoped namespace — never the unverified caller-supplied
	// rr_id, which must not receive denial rows into its remediation
	// evidence history (round-4 AB1, thread 4991002437's review).
	gateCorrelation := followupInitCorrelation(class.ReqID)
	if !w.cfg.Enabled || w.cfg.Resolver == nil || !w.bridgeActive {
		w.refuseInitialize(resp, req, class, gateCorrelation, "followup_unavailable",
			"follow-up sessions are not available on this deployment")
		return "", true
	}
	user := auth.UserIdentityFromContext(req.Context())
	if user == nil || user.Username == "" {
		w.refuseInitialize(resp, req, class, gateCorrelation, "unauthenticated",
			"follow-up sessions require an authenticated principal")
		return "", true
	}
	if w.cfg.Authorizer != nil {
		allowed, err := w.cfg.Authorizer.Check(req.Context(), user.Username, user.Groups, tools.FollowupQueryToolName)
		if err != nil || !allowed {
			w.refuseInitialize(resp, req, class, gateCorrelation, "sar_denied",
				"follow-up sessions are not granted to this principal")
			return "", true
		}
	}
	if class.RRID == "" {
		w.refuseInitialize(resp, req, class, gateCorrelation, "missing_rr_id",
			"follow-up sessions require a followup_context rr_id")
		return "", true
	}
	resolvedPhase, err := w.cfg.Resolver.ResolveTerminalRR(req.Context(), class.RRID)
	if err != nil {
		w.refuseInitialize(resp, req, class, gateCorrelation, "not_terminal",
			fmt.Sprintf("follow-up session rejected: %v", err))
		return "", true
	}
	return resolvedPhase, false
}

// followupInitCorrelationPrefix namespaces the request-scoped correlation
// for pre-verification gate refusals (round-4 AB1): the target rr_id was
// never verified, so the denial must not write into the remediation's
// evidence history. The namespace also makes a client-chosen id unable to
// collide with a real rr_id correlation (K8s names cannot contain ':').
const followupInitCorrelationPrefix = "followup_init:"

// followupInitCorrelation derives the request-scoped correlation for a gate
// refusal from the client's JSON-RPC id. A string id is unquoted; raw null
// or absent ids fall back to a random UUID; ids whose namespaced form would
// exceed the audit store's correlation_id column (VARCHAR(255)) fall back
// too — the denial row must always be queryable, never lost to a failed
// insert (plan-review round-4 r3 finding 2).
func followupInitCorrelation(reqID json.RawMessage) string {
	var b [8]byte
	uuid := func() string {
		if _, err := rand.Read(b[:]); err != nil {
			return fmt.Sprintf("req-%d", time.Now().UnixNano())
		}
		return hex.EncodeToString(b[:])
	}
	id := strings.TrimSpace(string(reqID))
	if id == "" || id == "null" {
		id = uuid()
	} else if unquoted, err := strconv.Unquote(id); err == nil {
		id = unquoted
	}
	if id == "" {
		id = uuid()
	}
	corr := followupInitCorrelationPrefix + id
	if len(corr) > 255 {
		corr = followupInitCorrelationPrefix + uuid()
	}
	return corr
}

// refuseInitialize emits the audited typed rejection for a failed
// follow-up initialize (the SDK has no initialize hook, so the wrapper owns
// the error envelope — SPIKE.md Q1 deviation note). correlation is the
// event's correlation id: the request-scoped namespace for pre-verification
// gate refusals, or the verified class.RRID for claim-conflict refusals
// (round-4 AB1). The detail map keeps the requested rr_id and the
// correlation used, so the denial row stays self-describing and
// queryable (AU-2/AU-3).
func (w *followupDispatchHandler) refuseInitialize(resp http.ResponseWriter, req *http.Request, class *followupRequestClass, correlation, reason, msg string) {
	if w.cfg.Auditor != nil {
		w.cfg.Auditor.Emit(req.Context(), &audit.Event{
			Type:          audit.EventFollowupOutOfScopeRefused,
			CorrelationID: correlation,
			UserID:        w.principalFrom(req),
			Detail: map[string]string{
				"session_class":       "followup",
				"reason":              reason,
				"rr_id":               class.RRID,
				"refusal_correlation": correlation,
			},
		})
	}
	followupInitializeError(resp, class.ReqID, msg)
}

// emitFollowupToolRefusal audits a per-call refusal (SAR denial, expired
// lifetime cap) with rr_id correlation, the session id, and actor
// attribution (AU-2/AU-3, AU-12 — parity with the interactive path's
// denyRBAC auditing; A1: every follow-up record is session-linkable).
func emitFollowupToolRefusal(ctx context.Context, emitter audit.Emitter, rrID, sessionID, username, reason string) {
	if emitter == nil {
		return
	}
	emitter.Emit(ctx, &audit.Event{
		Type:          audit.EventFollowupOutOfScopeRefused,
		CorrelationID: rrID,
		UserID:        username,
		Detail: map[string]string{
			"session_class":  "followup",
			"reason":         reason,
			"rr_id":          rrID,
			"mcp_session_id": sessionID,
		},
	})
}

// registerFollowupTools registers the single follow-up tool on the
// follow-up server. Every excluded tool is simply absent (unknown-tool
// rejection at the surface, AC-6 fail-closed). The execution limits mirror
// the interactive bridge's wrapTool contract (CodeRabbit: apply MCP tool
// limits): per-user rate limiting, a per-call timeout, and a concurrency
// semaphore.
func registerFollowupTools(srv *mcp.Server, cfg *FollowupConfig, sem *semaphore.Weighted) {
	// The name literal (not the const) keeps the rbacdocs registry scanner
	// (ProductionAuthorizableTools) able to discover the tool; UT-AF-2884-008
	// pins the literal to tools.FollowupQueryToolName (tools/list must
	// expose exactly the const name).
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "kubernaut_followup_query",
		Description: "Ask a question about a completed (terminal) remediation, answered strictly from the recorded as-of-terminal context",
	}, func(ctx context.Context, req *mcp.CallToolRequest, input tools.FollowupQueryArgs) (*mcp.CallToolResult, any, error) {
		user := auth.UserIdentityFromContext(ctx)
		username, groups := "", []string{}
		if user != nil {
			username, groups = user.Username, user.Groups
		}
		// Per-call SAR gate: fail-closed (AC-6, AU-12 on denial — every
		// denial is audited, matching the interactive path's denyRBAC).
		// The typed error rides the tool result envelope (bridge
		// convention): the JSON-RPC layer must not surface an internal
		// error string.
		if cfg.Authorizer != nil {
			allowed, err := cfg.Authorizer.Check(ctx, username, groups, tools.FollowupQueryToolName)
			if err != nil || !allowed {
				emitFollowupToolRefusal(ctx, cfg.Auditor, followupSessionRRIDFromContext(ctx), mcpSessionIDFromRequest(req), username, "sar_denied")
				return toolErrorResult("follow-up query not granted to this principal"), nil, nil //nolint:nilerr // typed denial envelope, see wrapTool
			}
		}
		// Per-user tool-call rate limiting (bridge parity).
		if cfg.UserLimiter != nil && !cfg.UserLimiter.AllowToolCall(username) {
			return toolErrorResult("rate limit exceeded for follow-up queries; retry later"), nil, nil
		}
		// Per-call timeout + concurrency semaphore (bridge parity).
		toolCtx, cancel := context.WithTimeout(ctx, cfg.toolTimeout())
		defer cancel()
		if err := sem.Acquire(toolCtx, 1); err != nil {
			return toolErrorResult("follow-up query throttled; retry later"), nil, nil
		}
		defer sem.Release(1)
		// Lazy lifetime-cap backstop (review finding 8): refuse queries on
		// sessions past their CapDeadline even before the reaper's next
		// tick. Evaluated here (call time) because tool handlers see the
		// initialize-time context (see CapDeadline's field comment).
		if c, ok := ctx.Value(followupContextKey{}).(*followupRequestClass); ok && c != nil &&
			!c.CapDeadline.IsZero() && time.Now().After(c.CapDeadline) {
			emitFollowupToolRefusal(ctx, cfg.Auditor, followupSessionRRIDFromContext(ctx), mcpSessionIDFromRequest(req), username, "lifetime_cap_expired")
			return toolErrorResult("the follow-up session exceeded its lifetime cap and is being disposed; re-initialize after disposal"), nil, nil
		}
		sessionRRID := followupSessionRRIDFromContext(ctx)
		result, err := tools.HandleFollowupQuery(toolCtx, cfg.QueryDeps, input, sessionRRID, mcpSessionIDFromRequest(req), username)
		if err != nil {
			return toolErrorResult(err.Error()), nil, nil //nolint:nilerr // typed error envelope, see wrapTool
		}
		payload, err := json.Marshal(result)
		if err != nil {
			return toolErrorResult("internal error"), nil, nil //nolint:nilerr // typed error envelope, see wrapTool
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: string(payload)}},
		}, nil, nil
	})
}

// mcpSessionIDFromRequest extracts the MCP session id from a tool request
// (carried on the Q&A audit events per #2887 A1).
func mcpSessionIDFromRequest(req *mcp.CallToolRequest) string {
	if req == nil || req.Session == nil {
		return ""
	}
	return req.Session.ID()
}

// toolTimeout resolves the follow-up tool's execution bound (bridge
// GetToolTimeoutFor parity: zero falls back to a sane default).
func (cfg *FollowupConfig) toolTimeout() time.Duration {
	if cfg.ToolTimeout > 0 {
		return cfg.ToolTimeout
	}
	return 2 * time.Minute
}
