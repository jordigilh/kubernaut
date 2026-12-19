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
//     terminal-RR validation + SAR gate, request-scoped rollback when no
//     Mcp-Session-Id response header is set, reverse index (sessionID -> key)
//     populated by a ResponseWriter interception, evicted on every teardown
//     path via an EventStore wrapper observing SessionClosed.
//   - Hard lifetime cap: the go-sdk has no public close-by-session-id API,
//     so the reaper synthesizes an internal DELETE /mcp through the wrapped
//     handler (streamable.go:640-650), marked with a wrapper-internal
//     context key so the reason hint is not clobbered.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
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

// followupPlaceholder marks an in-flight initialize in the reuse registry.
const followupPlaceholder = "(initializing)"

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
// must not corrupt disposed-event attribution — AU-3/AU-9).
type followupBinding struct {
	key       string
	principal string
	rrID      string
}

// followupRegistry is the (principal, rr_id) -> session-id reuse map with
// its reverse index, bind timestamps, reason hints, and single-emission
// dispose bookkeeping. All map access is under mu.
type followupRegistry struct {
	mu sync.Mutex
	// forward maps "principal|rr_id" -> placeholder or session id.
	forward map[string]string
	// reverse maps sessionID -> binding (bound sessions only; placeholders
	// are request-scoped and rolled back).
	reverse map[string]followupBinding
	// boundAt records bind timestamps for the lifetime-cap reaper.
	boundAt map[string]time.Time
	// hints maps sessionID -> teardown reason hint.
	hints map[string]string
}

func newFollowupRegistry() *followupRegistry {
	return &followupRegistry{
		forward: make(map[string]string),
		reverse: make(map[string]followupBinding),
		boundAt: make(map[string]time.Time),
		hints:   make(map[string]string),
	}
}

func regKey(principal, rrID string) string { return principal + "|" + rrID }

// claim atomically reserves (principal, rr_id). ok=false means an active
// session (or an in-flight initialize) exists; existing is its id
// (followupPlaceholder while initializing).
func (r *followupRegistry) claim(principal, rrID string) (existing string, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := regKey(principal, rrID)
	if id, live := r.forward[key]; live {
		return id, false
	}
	r.forward[key] = followupPlaceholder
	return "", true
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

// rollback evicts a placeholder whose initialize produced no session id
// (SDK-level failure — transport 406 at the Accept check, connectStreamable
// error at streamable.go:739-742, or the initialize-failed cleanup at
// :764-769). Only the request that placed the placeholder may roll it back,
// and only while it is still a placeholder (a bound session is evicted via
// the event-store wrapper instead).
func (r *followupRegistry) rollback(principal, rrID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := regKey(principal, rrID)
	if r.forward[key] == followupPlaceholder {
		delete(r.forward, key)
	}
}

// lookupSession returns the principal bound to a session id (the ownership
// check) and whether the session is a known follow-up session.
func (r *followupRegistry) lookupSession(sessionID string) (principal string, known bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	b, ok := r.reverse[sessionID]
	if !ok {
		return "", false
	}
	return b.principal, true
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

// followupEventStore wraps the EventStore chain to observe SessionClosed
// for follow-up sessions and emit followup.session_disposed exactly once
// (eviction is the single emission point; reason from the hint map with
// the honest unknown default; principal from the index, never the
// context.TODO() the SDK passes — streamable.go:2149).
type followupEventStore struct {
	inner    mcp.EventStore
	registry *followupRegistry
	auditor  audit.Emitter
}

func (s *followupEventStore) Open(ctx context.Context, sessionID, streamID string) error {
	return s.inner.Open(ctx, sessionID, streamID)
}

func (s *followupEventStore) After(ctx context.Context, sessionID, streamID string, index int) iter.Seq2[[]byte, error] {
	return s.inner.After(ctx, sessionID, streamID, index)
}

func (s *followupEventStore) Append(ctx context.Context, sessionID, streamID string, data []byte) error {
	return s.inner.Append(ctx, sessionID, streamID, data)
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
// preserve unread bytes and the original read error handling).
type followupBodyReplay struct {
	io.Reader
	io.Closer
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
	r.Body = &followupBodyReplay{
		Reader: io.MultiReader(&buf, r.Body),
		Closer: r.Body,
	}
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
// class split, the reuse registry, the started/disposed audit events, the
// reason hints and the lifetime-cap reaper.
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

// reaper synthesizes internal DELETE /mcp requests for sessions exceeding
// the hard lifetime cap. Precondition (SPIKE.md Q3): AF populates no SDK
// auth.TokenInfo and the synthesized context carries no protocol-version
// header, so the SDK's session-hijack and version checks pass. Re-pin if
// SDK token wiring ever lands.
func (w *followupDispatchHandler) reaper() {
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

// Stop halts the reaper (test/teardown hook).
func (w *followupDispatchHandler) Stop() {
	w.stopOnce.Do(func() { close(w.stop) })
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

// followupResponseWriter intercepts the Mcp-Session-Id response header set
// by the SDK during a follow-up initialize to populate the reverse index
// (single-shot, session-scoped), and buffers the response body so the
// request-completion hook can distinguish a successful initialize from a
// JSON-RPC error response (the transport assigns the session id before the
// RPC handler decodes the params — streamable.go:1860-1862).
type followupResponseWriter struct {
	http.ResponseWriter
	onSessionID       func(sessionID string)
	capturedSessionID string
	body              bytes.Buffer
}

const followupMaxBodyCaptureBytes = 1 << 20

func (w *followupResponseWriter) WriteHeader(status int) {
	w.maybeCapture()
	w.ResponseWriter.WriteHeader(status)
}

func (w *followupResponseWriter) Write(b []byte) (int, error) {
	w.maybeCapture()
	// Bounded capture for the completion hook's error scan; the pass-through
	// is unaffected.
	if w.body.Len() < followupMaxBodyCaptureBytes {
		w.body.Write(b)
	}
	// The bytes written below are the go-sdk's JSON-RPC response envelope
	// (Content-Type: application/json, negotiated via the MCP Accept
	// header) — never an HTML context. The wrapper does not reflect raw
	// request bytes into the response; the flagged flow is the SDK's
	// protocol echo (initialize result echoing client metadata), which
	// browsers do not execute as HTML from a JSON content type.
	// codeql[go/reflected-xss]
	return w.ResponseWriter.Write(b)
}

func (w *followupResponseWriter) maybeCapture() {
	if w.onSessionID == nil {
		return
	}
	sid := w.Header().Get("Mcp-Session-Id")
	if sid != "" {
		cb := w.onSessionID
		w.onSessionID = nil // single shot
		w.capturedSessionID = sid
		cb(sid)
	}
}

// responseHasJSONRPCError reports whether a buffered response body carries
// a JSON-RPC error object — for plain JSON envelopes and for SSE bodies
// (each data: line is one JSON-RPC message).
func responseHasJSONRPCError(body []byte) bool {
	scanner := bufio.NewScanner(bytes.NewReader(body))
	scanner.Buffer(make([]byte, 0, 64*1024), followupMaxBodyCaptureBytes)
	for scanner.Scan() {
		line := scanner.Bytes()
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		line = bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
		var msg struct {
			Error json.RawMessage `json:"error"`
		}
		if json.Unmarshal(line, &msg) == nil && len(msg.Error) > 0 && !bytes.Equal(msg.Error, []byte("null")) {
			return true
		}
	}
	// Plain JSON envelope (non-SSE).
	if !bytes.Contains(body, []byte("data:")) {
		var msg struct {
			Error json.RawMessage `json:"error"`
		}
		if json.Unmarshal(body, &msg) == nil && len(msg.Error) > 0 && !bytes.Equal(msg.Error, []byte("null")) {
			return true
		}
	}
	return false
}

// followupInitializeError writes the typed JSON-RPC rejection for a failed
// follow-up initialize (non-terminal rr_id, disabled config, SAR denial,
// reuse conflict). The SDK has no initialize hook, so the wrapper owns the
// error envelope (SPIKE.md Q1 deviation note); the client's request id is
// echoed (raw bytes preserved) so a strict client can correlate the
// rejection.
func followupInitializeError(w http.ResponseWriter, reqID json.RawMessage, msg string) {
	if len(reqID) == 0 {
		reqID = json.RawMessage("0")
	}
	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      reqID,
		"error":   map[string]any{"code": -32600, "message": msg},
	})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_, _ = w.Write(body)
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

	claimed, ok := w.registry.claim(principal, class.RRID)
	if !ok {
		if claimed == followupPlaceholder {
			w.refuseInitialize(resp, req, class, "session_initializing",
				"a follow-up session for this remediation is initializing; retry shortly")
		} else {
			w.refuseInitialize(resp, req, class, "session_exists",
				fmt.Sprintf("a follow-up session already exists for this remediation (session %s); dispose it first or reuse its session id", claimed))
		}
		return
	}

	// Request-scoped rollback: if the wrapped request completes without a
	// Mcp-Session-Id response header (SDK-level failure — streamable.go
	// :739-742 or :764-769), the placeholder is evicted so the
	// (principal, rr_id) is never permanently blocked (UT-AF-2884-019).
	frw := &followupResponseWriter{ResponseWriter: resp}
	sessionBound := false
	reqCtx := req.Context()
	frw.onSessionID = func(sessionID string) { //nolint:contextcheck // request-scoped ResponseWriter interception; the wrapped request's context is the correct audit ctx
		// Bind on the assigned session id — the header proves the SDK
		// created the session, which the failed-initialize cleanup then
		// evicts via SessionClosed.
		w.registry.bind(principal, class.RRID, sessionID)
		sessionBound = true
	}
	// The started event is emitted only after the wrapped request completes
	// WITHOUT a JSON-RPC error: the transport sets Mcp-Session-Id before the
	// RPC handler decodes the params (streamable.go:1860-1862), so a typed
	// initialize failure (e.g. malformed clientInfo) would otherwise emit a
	// false started event that no cleanup can retract (CodeRabbit).
	defer func() {
		if sessionBound && !responseHasJSONRPCError(frw.body.Bytes()) {
			if w.cfg.Auditor != nil {
				w.cfg.Auditor.Emit(reqCtx, &audit.Event{
					Type:          audit.EventFollowupSessionStarted,
					CorrelationID: class.RRID,
					UserID:        principal,
					Detail: map[string]string{
						"session_class":  "followup",
						"mcp_session_id": frw.capturedSessionID,
						"rr_id":          class.RRID,
						"terminal_phase": phase,
					},
				})
			}
		}
		if !sessionBound {
			w.registry.rollback(principal, class.RRID)
		}
	}()

	// Carry the class so getServer picks the follow-up server; the body
	// was restored by the peek. The CapDeadline rides the class because
	// tool handlers observe this initialize-time context.
	if w.cfg.LifetimeCap > 0 {
		class.CapDeadline = time.Now().Add(w.cfg.LifetimeCap)
	}
	req = req.WithContext(context.WithValue(req.Context(), followupContextKey{}, class))
	w.inner.ServeHTTP(frw, req)
}

// checkSessionOwnership rejects session-bound follow-up requests whose
// authenticated principal differs from the principal that initialized the
// session (AU-3 attribution integrity: the SDK's own session-hijack check
// is inert because AF populates no auth.TokenInfo — SPIKE.md Q3 — and tool
// handlers observe the initialize-time identity, so without this check a
// different authorized principal replaying a known Mcp-Session-Id would be
// audited as the initializer). For known follow-up sessions it ALSO
// re-runs the per-tool SAR with the CURRENT request identity — the
// initialize-time groups observed by tool handlers can go stale when
// credentials are refreshed with the granting group removed (CodeRabbit:
// use the current request identity for per-call SAR); the SAR cache TTL
// bounds the cost. Unknown session ids and interactive sessions pass
// through to the SDK unchanged. Returns false when the request was
// rejected.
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
	boundPrincipal, known := w.registry.lookupSession(sid)
	if !known {
		return true
	}
	requestPrincipal := w.principalFrom(req)
	if requestPrincipal == boundPrincipal {
		// Current-identity SAR re-authorization (group revocation must take
		// effect within the SAR cache TTL, not the session lifetime).
		if user := auth.UserIdentityFromContext(req.Context()); user != nil && w.cfg.Authorizer != nil {
			allowed, err := w.cfg.Authorizer.Check(req.Context(), user.Username, user.Groups, tools.FollowupQueryToolName)
			if err != nil || !allowed {
				w.emitOwnershipRefusal(req, requestPrincipal, sid, boundPrincipal, "sar_denied")
				followupInitializeError(resp, reqIDFromRequest(req), "follow-up query not granted to this principal")
				return false
			}
		}
		return true
	}
	w.emitOwnershipRefusal(req, requestPrincipal, sid, boundPrincipal, "principal_mismatch")
	followupInitializeError(resp, reqIDFromRequest(req), "the follow-up session belongs to another principal")
	return false
}

// emitOwnershipRefusal audits a session-bound rejection with both
// principals for attribution (AU-3/AU-12).
func (w *followupDispatchHandler) emitOwnershipRefusal(req *http.Request, requestPrincipal, sid, boundPrincipal, reason string) {
	if w.cfg.Auditor == nil {
		return
	}
	w.cfg.Auditor.Emit(req.Context(), &audit.Event{
		Type: audit.EventFollowupOutOfScopeRefused,
		UserID: requestPrincipal,
		Detail: map[string]string{
			"session_class":   "followup",
			"reason":          reason,
			"mcp_session_id":  sid,
			"bound_principal": boundPrincipal,
		},
	})
}

// reqIDFromRequest extracts the client's JSON-RPC request id for typed
// error envelopes (raw bytes preserved; best-effort: unparseable bodies get
// the 0 fallback).
func reqIDFromRequest(req *http.Request) json.RawMessage {
	var buf bytes.Buffer
	n, err := io.CopyN(&buf, req.Body, maxFollowupInitializePeekBytes+1)
	req.Body = &followupBodyReplay{
		Reader: io.MultiReader(&buf, req.Body),
		Closer: req.Body,
	}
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
	if _, known := w.registry.lookupSession(sid); known {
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
	// record (AU-2/AU-3; reason identifies the gate).
	if !w.cfg.Enabled || w.cfg.Resolver == nil || !w.bridgeActive {
		w.refuseInitialize(resp, req, class, "followup_unavailable",
			"follow-up sessions are not available on this deployment")
		return "", true
	}
	user := auth.UserIdentityFromContext(req.Context())
	if user == nil || user.Username == "" {
		w.refuseInitialize(resp, req, class, "unauthenticated",
			"follow-up sessions require an authenticated principal")
		return "", true
	}
	if w.cfg.Authorizer != nil {
		allowed, err := w.cfg.Authorizer.Check(req.Context(), user.Username, user.Groups, tools.FollowupQueryToolName)
		if err != nil || !allowed {
			w.refuseInitialize(resp, req, class, "sar_denied",
				"follow-up sessions are not granted to this principal")
			return "", true
		}
	}
	if class.RRID == "" {
		w.refuseInitialize(resp, req, class, "missing_rr_id",
			"follow-up sessions require a followup_context rr_id")
		return "", true
	}
	resolvedPhase, err := w.cfg.Resolver.ResolveTerminalRR(req.Context(), class.RRID)
	if err != nil {
		w.refuseInitialize(resp, req, class, "not_terminal",
			fmt.Sprintf("follow-up session rejected: %v", err))
		return "", true
	}
	return resolvedPhase, false
}

// refuseInitialize emits the audited typed rejection for a failed
// follow-up initialize (the SDK has no initialize hook, so the wrapper owns
// the error envelope — SPIKE.md Q1 deviation note).
func (w *followupDispatchHandler) refuseInitialize(resp http.ResponseWriter, req *http.Request, class *followupRequestClass, reason, msg string) {
	if w.cfg.Auditor != nil {
		w.cfg.Auditor.Emit(req.Context(), &audit.Event{
			Type:          audit.EventFollowupOutOfScopeRefused,
			CorrelationID: class.RRID,
			UserID:        w.principalFrom(req),
			Detail:        map[string]string{"session_class": "followup", "reason": reason, "rr_id": class.RRID},
		})
	}
	followupInitializeError(resp, class.ReqID, msg)
}

// emitFollowupToolRefusal audits a per-call refusal (SAR denial, expired
// lifetime cap) with rr_id correlation and actor attribution (AU-2/AU-3,
// AU-12 — parity with the interactive path's denyRBAC auditing).
func emitFollowupToolRefusal(ctx context.Context, emitter audit.Emitter, rrID, username, reason string) {
	if emitter == nil {
		return
	}
	emitter.Emit(ctx, &audit.Event{
		Type:          audit.EventFollowupOutOfScopeRefused,
		CorrelationID: rrID,
		UserID:        username,
		Detail:        map[string]string{"session_class": "followup", "reason": reason, "rr_id": rrID},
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
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input tools.FollowupQueryArgs) (*mcp.CallToolResult, any, error) {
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
				emitFollowupToolRefusal(ctx, cfg.Auditor, followupSessionRRIDFromContext(ctx), username, "sar_denied")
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
			emitFollowupToolRefusal(ctx, cfg.Auditor, followupSessionRRIDFromContext(ctx), username, "lifetime_cap_expired")
			return toolErrorResult("the follow-up session exceeded its lifetime cap and is being disposed; re-initialize after disposal"), nil, nil
		}
		sessionRRID := followupSessionRRIDFromContext(ctx)
		result, err := tools.HandleFollowupQuery(toolCtx, cfg.QueryDeps, input, sessionRRID, username)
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

// toolTimeout resolves the follow-up tool's execution bound (bridge
// GetToolTimeoutFor parity: zero falls back to a sane default).
func (cfg *FollowupConfig) toolTimeout() time.Duration {
	if cfg.ToolTimeout > 0 {
		return cfg.ToolTimeout
	}
	return 2 * time.Minute
}
