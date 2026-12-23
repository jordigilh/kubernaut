package handler

import (
	"context"
	"fmt"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/metrics"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/requestid"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/streaming"
)

// RouterConfig holds all dependencies needed to construct the HTTP router.
type RouterConfig struct {
	MetricsRegistry    *metrics.Registry
	Logger             logr.Logger
	A2AHandler         http.Handler
	MCPHandler         http.Handler
	PublicRoutes       PublicRouteConfig
	AuthMiddleware     func(http.Handler) http.Handler
	PreAuthMiddleware  func(http.Handler) http.Handler
	PostAuthMiddleware func(http.Handler) http.Handler
	ReadyChecker       func() bool
	MaxPayloadBytes    int64
	SSETracker         *streaming.ConnectionTracker
	StatusHandler      http.Handler
	// ConsoleAccessHandler serves GET /a2a/access (#1919), an advisory
	// pre-flight check for the console/chat client. Registered only when
	// non-nil, same authenticated middleware tier as StatusHandler.
	ConsoleAccessHandler http.Handler
	// ConsolePolicyReadHandler serves the authenticated policy/scope and
	// managed-resource projections. Registered only when non-nil.
	ConsolePolicyReadHandler http.Handler
	// ConsoleWorkflowReadHandler serves the authenticated workflow-catalog
	// list and exact-version detail reads (#2751). Registered only when
	// non-nil, same authenticated middleware tier as the policy reads.
	ConsoleWorkflowReadHandler http.Handler
	// ConsoleAuditLifecycleHandler serves the authenticated, read-only
	// correlation-ID lifecycle audit read (#2749). Registered only when
	// non-nil.
	ConsoleAuditLifecycleHandler http.Handler
	// ConsoleClusterReadHandler serves the authenticated fleet-registry
	// cluster identity/classification projection (DD-AF-020, #2750).
	// Registered only when non-nil.
	ConsoleClusterReadHandler http.Handler
	// ConsoleRemediationCaseHandler serves the authenticated
	// remediation-case list, exact case and workspace-relationship reads
	// (#2757). Registered only when non-nil, same authenticated middleware
	// tier as the other Console reads.
	ConsoleRemediationCaseHandler http.Handler
	// ConsoleInvestigationCancelHandler serves the authenticated,
	// browser-safe, idempotent interactive-investigation cancellation
	// (#2370, BR-API-022). Registered only when non-nil, same
	// authenticated middleware tier as the other Console routes.
	ConsoleInvestigationCancelHandler http.Handler
	// ConsoleExecutionReadHandler serves the authenticated
	// execution-history list, exact execution and verification/outcome
	// reads (#2766). Registered only when non-nil, same authenticated
	// middleware tier as the other Console reads.
	ConsoleExecutionReadHandler http.Handler
	// ConsoleExecutionHistoryHandler serves the authenticated
	// audit-reconstructed execution-HISTORY sibling reads (#2833
	// Milestone C). Registered only when non-nil, same authenticated
	// middleware tier as the other Console reads.
	ConsoleExecutionHistoryHandler http.Handler
	// ConsoleSessionTranscriptHandler serves the authenticated
	// session-transcript as-of read (#2903, BR-INTERACTIVE-013).
	// Registered only when non-nil, same authenticated middleware tier
	// as the other Console reads.
	ConsoleSessionTranscriptHandler http.Handler
	Draining                        *atomic.Bool
}

// PublicRouteConfig groups the unauthenticated agent card and Console
// backend-incarnation contract configuration.
type PublicRouteConfig struct {
	AgentCardHandler http.Handler
	BackendContract  BackendContractConfig
}

// BackendContractConfig contains the process-scoped value exposed to the
// Console and authenticated lifecycle responses.
type BackendContractConfig struct {
	Incarnation string
}

// validate checks required dependencies and the public backend contract value.
func (c *RouterConfig) validate() error {
	if c.MetricsRegistry == nil {
		return fmt.Errorf("MetricsRegistry is required")
	}
	if c.A2AHandler == nil {
		return fmt.Errorf("A2AHandler is required")
	}
	if c.MCPHandler == nil {
		return fmt.Errorf("MCPHandler is required")
	}
	if c.PublicRoutes.AgentCardHandler == nil {
		return fmt.Errorf("agent card handler is required")
	}
	if err := validateBackendIncarnation(c.PublicRoutes.BackendContract.Incarnation); err != nil {
		return fmt.Errorf("backend contract incarnation is invalid: %w", err)
	}
	if c.AuthMiddleware == nil {
		return fmt.Errorf("AuthMiddleware is required")
	}
	if c.ReadyChecker == nil {
		return fmt.Errorf("ReadyChecker is required")
	}
	return nil
}

const defaultMaxPayloadBytes int64 = 1 << 20 // 1MB

// registerDebugEndpoints is overridden by debug_e2e.go (//go:build e2e) to
// register /debug/panic for deterministic panic recovery testing (G17) and
// /debug/slow-sse, an LLM-free connection-cap test double (issue #1544) that
// lets TC-E2E-SSE-CAP-01 occupy real ConnectionTracker slots without driving
// concurrent LLM/agent traffic. tracker is passed through so the debug SSE
// endpoint can be wired via the same trackSSEConnection middleware as the
// production streaming endpoints, exercising identical cap-enforcement logic.
var registerDebugEndpoints = func(_ *http.ServeMux, _ *streaming.ConnectionTracker) {}

// NewRouter creates an HTTP handler with all routes registered.
// Routes are organized into two tiers:
//   - Public (no auth): /healthz, /readyz, /metrics, agent card, Console contract
//   - Authenticated: /a2a/invoke, /mcp, /a2a/status
func NewRouter(cfg RouterConfig) (http.Handler, error) { //nolint:gocritic // hugeParam: called once at startup
	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("invalid router config: %w", err)
	}

	maxBytes := cfg.MaxPayloadBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxPayloadBytes
	}

	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", handleHealthz)
	mux.HandleFunc("GET /readyz", ReadyzHandlerFunc(cfg.ReadyChecker, cfg.Draining))
	mux.Handle("GET /metrics", cfg.MetricsRegistry.Handler())
	mux.Handle("GET /.well-known/agent-card.json", cfg.PublicRoutes.AgentCardHandler)
	mux.Handle("GET "+backendContractPath, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeBackendContract(w, cfg.PublicRoutes.BackendContract.Incarnation)
	}))

	registerDebugEndpoints(mux, cfg.SSETracker)

	incarnation := cfg.PublicRoutes.BackendContract.Incarnation
	innerA2A := writeDeadlineMiddleware(maxBodyMiddleware(maxBytes, trackSSEConnection(cfg.SSETracker, cfg.A2AHandler)))
	innerMCP := writeDeadlineMiddleware(maxBodyMiddleware(maxBytes, trackSSEConnection(cfg.SSETracker, cfg.MCPHandler)))

	if cfg.PostAuthMiddleware != nil {
		innerA2A = cfg.PostAuthMiddleware(innerA2A)
		innerMCP = cfg.PostAuthMiddleware(innerMCP)
	}
	innerA2A = backendIncarnationMiddleware(incarnation, innerA2A)
	innerMCP = backendIncarnationMiddleware(incarnation, innerMCP)

	a2aChain := cfg.AuthMiddleware(innerA2A)
	mcpChain := cfg.AuthMiddleware(innerMCP)

	if cfg.PreAuthMiddleware != nil {
		a2aChain = cfg.PreAuthMiddleware(a2aChain)
		mcpChain = cfg.PreAuthMiddleware(mcpChain)
	}

	mux.Handle("POST /a2a/invoke", a2aChain)
	mux.Handle("POST /{$}", a2aChain)
	mux.Handle("POST /mcp", mcpChain)
	// #2884 (BR-INTERACTIVE-012 SC5, and the console's eager-dispose on the
	// interactive class): explicit MCP session disposal goes through
	// DELETE /mcp on the same authenticated chain — without this the Go 1.22
	// method-pattern mux answers 405 before the MCP handler (and the
	// follow-up dispatcher) ever sees the request, leaving the (principal,
	// rr_id) registry bound until an idle/cap teardown.
	mux.Handle("DELETE /mcp", mcpChain)

	if cfg.StatusHandler != nil {
		innerStatus := writeDeadlineMiddleware(maxBodyMiddleware(maxBytes, trackSSEConnection(cfg.SSETracker, cfg.StatusHandler)))
		if cfg.PostAuthMiddleware != nil {
			innerStatus = cfg.PostAuthMiddleware(innerStatus)
		}
		innerStatus = backendIncarnationMiddleware(incarnation, innerStatus)
		statusChain := cfg.AuthMiddleware(innerStatus)
		if cfg.PreAuthMiddleware != nil {
			statusChain = cfg.PreAuthMiddleware(statusChain)
		}
		mux.Handle("POST /a2a/status", statusChain)
	}

	if cfg.ConsoleAccessHandler != nil {
		innerConsoleAccess := writeDeadlineMiddleware(cfg.ConsoleAccessHandler)
		if cfg.PostAuthMiddleware != nil {
			innerConsoleAccess = cfg.PostAuthMiddleware(innerConsoleAccess)
		}
		consoleAccessChain := cfg.AuthMiddleware(innerConsoleAccess)
		if cfg.PreAuthMiddleware != nil {
			consoleAccessChain = cfg.PreAuthMiddleware(consoleAccessChain)
		}
		mux.Handle("GET /a2a/access", consoleAccessChain)
	}

	registerConsoleReadRoutes(mux, &cfg, maxBytes)

	recoverLogger := cfg.Logger
	if recoverLogger.GetSink() == nil {
		recoverLogger = logr.Discard()
	}
	return RecoverMiddleware(cfg.MetricsRegistry, recoverLogger.WithName("panic-recovery"))(
		requestid.Middleware(metricsMiddleware(cfg.MetricsRegistry, securityHeadersMiddleware(mux)))), nil
}

// registerConsoleReadRoutes registers every Console read route family on
// the shared authenticated middleware tier.
func registerConsoleReadRoutes(mux *http.ServeMux, cfg *RouterConfig, maxBytes int64) {
	registerConsolePolicyReadRoutes(mux, cfg, maxBytes)
	registerConsoleWorkflowReadRoutes(mux, cfg, maxBytes)
	registerConsoleAuditLifecycleRoute(mux, cfg, maxBytes)
	registerConsoleClusterReadRoutes(mux, cfg, maxBytes)
	registerConsoleRemediationCaseRoutes(mux, cfg, maxBytes)
	registerConsoleInvestigationCancelRoute(mux, cfg, maxBytes)
	registerConsoleExecutionReadRoutes(mux, cfg, maxBytes)
	registerConsoleSessionTranscriptRoute(mux, cfg, maxBytes)
}

// registerConsoleSessionTranscriptRoute registers the #2903 Console
// session-transcript as-of read on the same middleware tier (auth, optional
// pre/post auth, body and deadline bounds) as the other Console reads.
// GET only (AU-9): the method-pattern mux rejects POST/PUT/DELETE with its
// automatic 405; HEAD matches "GET" and gets the in-handler 405 with an
// Allow header (ocr-gate round-9).
func registerConsoleSessionTranscriptRoute(mux *http.ServeMux, cfg *RouterConfig, maxBytes int64) {
	if cfg.ConsoleSessionTranscriptHandler == nil {
		return
	}
	inner := writeDeadlineMiddleware(maxBodyMiddleware(maxBytes, cfg.ConsoleSessionTranscriptHandler))
	if cfg.PostAuthMiddleware != nil {
		inner = cfg.PostAuthMiddleware(inner)
	}
	chain := cfg.AuthMiddleware(inner)
	if cfg.PreAuthMiddleware != nil {
		chain = cfg.PreAuthMiddleware(chain)
	}
	mux.Handle("GET "+consoleSessionTranscriptPathPattern, chain)
}

// registerConsoleInvestigationCancelRoute registers the #2370 browser-safe
// investigation cancellation on the same middleware tier (auth, optional
// pre/post auth, body and deadline bounds) as the other Console routes.
// POST only: the Go 1.22 method-pattern mux rejects every other method with
// 405 before the handler runs.
func registerConsoleInvestigationCancelRoute(mux *http.ServeMux, cfg *RouterConfig, maxBytes int64) {
	if cfg.ConsoleInvestigationCancelHandler == nil {
		return
	}
	inner := writeDeadlineMiddleware(maxBodyMiddleware(maxBytes, cfg.ConsoleInvestigationCancelHandler))
	if cfg.PostAuthMiddleware != nil {
		inner = cfg.PostAuthMiddleware(inner)
	}
	chain := cfg.AuthMiddleware(inner)
	if cfg.PreAuthMiddleware != nil {
		chain = cfg.PreAuthMiddleware(chain)
	}
	mux.Handle("POST "+consoleInvestigationCancelPathPattern, chain)
}

func registerConsolePolicyReadRoutes(mux *http.ServeMux, cfg *RouterConfig, maxBytes int64) {
	if cfg.ConsolePolicyReadHandler == nil {
		return
	}
	innerConsoleRead := writeDeadlineMiddleware(maxBodyMiddleware(maxBytes, cfg.ConsolePolicyReadHandler))
	if cfg.PostAuthMiddleware != nil {
		innerConsoleRead = cfg.PostAuthMiddleware(innerConsoleRead)
	}
	consoleReadChain := cfg.AuthMiddleware(innerConsoleRead)
	if cfg.PreAuthMiddleware != nil {
		consoleReadChain = cfg.PreAuthMiddleware(consoleReadChain)
	}
	mux.Handle("GET /api/v1/console/policies/scope", consoleReadChain)
	mux.Handle("GET /api/v1/console/policies/context", consoleReadChain)
	mux.Handle("GET /api/v1/console/inventory/managed-resources", consoleReadChain)
	mux.Handle("GET /api/v1/console/inventory/managed-resources/{resourceID}", consoleReadChain)
}

func registerConsoleWorkflowReadRoutes(mux *http.ServeMux, cfg *RouterConfig, maxBytes int64) {
	if cfg.ConsoleWorkflowReadHandler == nil {
		return
	}
	innerConsoleRead := writeDeadlineMiddleware(maxBodyMiddleware(maxBytes, cfg.ConsoleWorkflowReadHandler))
	if cfg.PostAuthMiddleware != nil {
		innerConsoleRead = cfg.PostAuthMiddleware(innerConsoleRead)
	}
	consoleReadChain := cfg.AuthMiddleware(innerConsoleRead)
	if cfg.PreAuthMiddleware != nil {
		consoleReadChain = cfg.PreAuthMiddleware(consoleReadChain)
	}
	mux.Handle("GET "+consoleWorkflowListPath, consoleReadChain)
	mux.Handle("GET "+consoleWorkflowDetailPattern, consoleReadChain)
}

// registerConsoleAuditLifecycleRoute registers the #2749 Console correlation-
// ID lifecycle audit read on the same authenticated chain as the other
// Console reads. GET only (AU-9): the Go 1.22 method-pattern mux rejects
// every other method with 405 before the handler runs.
func registerConsoleAuditLifecycleRoute(mux *http.ServeMux, cfg *RouterConfig, maxBytes int64) {
	if cfg.ConsoleAuditLifecycleHandler == nil {
		return
	}
	inner := writeDeadlineMiddleware(maxBodyMiddleware(maxBytes, cfg.ConsoleAuditLifecycleHandler))
	if cfg.PostAuthMiddleware != nil {
		inner = cfg.PostAuthMiddleware(inner)
	}
	chain := cfg.AuthMiddleware(inner)
	if cfg.PreAuthMiddleware != nil {
		chain = cfg.PreAuthMiddleware(chain)
	}
	mux.Handle("GET "+consoleAuditLifecyclePath, chain)
}

// registerConsoleClusterReadRoutes registers the DD-AF-020 (#2750) Console
// fleet-registry cluster reads on the same middleware tier (auth, optional
// pre/post auth, body and deadline bounds) as the other Console reads.
func registerConsoleClusterReadRoutes(mux *http.ServeMux, cfg *RouterConfig, maxBytes int64) {
	if cfg.ConsoleClusterReadHandler == nil {
		return
	}
	innerConsoleRead := writeDeadlineMiddleware(maxBodyMiddleware(maxBytes, cfg.ConsoleClusterReadHandler))
	if cfg.PostAuthMiddleware != nil {
		innerConsoleRead = cfg.PostAuthMiddleware(innerConsoleRead)
	}
	consoleReadChain := cfg.AuthMiddleware(innerConsoleRead)
	if cfg.PreAuthMiddleware != nil {
		consoleReadChain = cfg.PreAuthMiddleware(consoleReadChain)
	}
	mux.Handle("GET /api/v1/console/clusters", consoleReadChain)
	mux.Handle("GET /api/v1/console/clusters/{clusterID}", consoleReadChain)
}

// registerConsoleRemediationCaseRoutes registers the #2757 Console
// remediation-case reads on the same middleware tier (auth, optional
// pre/post auth, body and deadline bounds) as the other Console reads.
// GET only: the Go 1.22 method-pattern mux rejects every other method with
// 405 before the handler runs.
func registerConsoleRemediationCaseRoutes(mux *http.ServeMux, cfg *RouterConfig, maxBytes int64) {
	if cfg.ConsoleRemediationCaseHandler == nil {
		return
	}
	innerConsoleRead := writeDeadlineMiddleware(maxBodyMiddleware(maxBytes, cfg.ConsoleRemediationCaseHandler))
	if cfg.PostAuthMiddleware != nil {
		innerConsoleRead = cfg.PostAuthMiddleware(innerConsoleRead)
	}
	consoleReadChain := cfg.AuthMiddleware(innerConsoleRead)
	if cfg.PreAuthMiddleware != nil {
		consoleReadChain = cfg.PreAuthMiddleware(consoleReadChain)
	}
	mux.Handle("GET /api/v1/console/remediation-cases", consoleReadChain)
	mux.Handle("GET /api/v1/console/remediation-cases/{rrID}", consoleReadChain)
	mux.Handle("GET /api/v1/console/remediation-cases/{rrID}/workspace", consoleReadChain)
}

// registerConsoleExecutionReadRoutes registers the #2766 Console
// execution-history reads and the #2833 audit-reconstructed history
// sibling reads on the same middleware tier (auth, optional pre/post
// auth, body and deadline bounds) as the other Console reads. GET only:
// the Go 1.22 method-pattern mux rejects every other method with 405
// before the handler runs (AU-9).
//
// Route-shape note (C7, CodeRabbit router.go:377): the history routes use
// their own prefix — /api/v1/console/execution-history (list) and
// /api/v1/console/execution-history/{executionID} (detail) — which never
// overlaps the live /api/v1/console/executions/{executionID} route
// space. The earlier C5 shape (/executions/history and the three-segment
// value dispatcher) put a literal segment inside the live wildcard route
// space: Go's ServeMux preferred the literal /executions/history over
// {executionID}, so a live execution literally named "history" lost BOTH
// its live URLs (detail served the history list; its verification
// sub-resource served a reconstruction of an execution named
// "verification"). The dedicated prefix restores the live routes
// verbatim and needs no dispatcher; the path change carries no
// compatibility cost (no deployment, #2833 waiver).
func registerConsoleExecutionReadRoutes(mux *http.ServeMux, cfg *RouterConfig, maxBytes int64) {
	consoleChain := func(inner http.Handler) http.Handler {
		chain := writeDeadlineMiddleware(maxBodyMiddleware(maxBytes, inner))
		if cfg.PostAuthMiddleware != nil {
			chain = cfg.PostAuthMiddleware(chain)
		}
		chain = cfg.AuthMiddleware(chain)
		if cfg.PreAuthMiddleware != nil {
			chain = cfg.PreAuthMiddleware(chain)
		}
		return chain
	}

	if cfg.ConsoleExecutionReadHandler != nil {
		liveInner := cfg.ConsoleExecutionReadHandler
		mux.Handle("GET /api/v1/console/executions", consoleChain(liveInner))
		mux.Handle("GET /api/v1/console/executions/{executionID}", consoleChain(liveInner))
		mux.Handle("GET /api/v1/console/executions/{executionID}/verification", consoleChain(liveInner))
	}
	if cfg.ConsoleExecutionHistoryHandler != nil {
		historyInner := cfg.ConsoleExecutionHistoryHandler
		mux.Handle("GET /api/v1/console/execution-history", consoleChain(historyInner))
		mux.Handle("GET /api/v1/console/execution-history/{executionID}", consoleChain(historyInner))
	}
}

// maxBodyMiddleware limits request body size to prevent resource exhaustion.
func maxBodyMiddleware(maxBytes int64, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
		next.ServeHTTP(w, r)
	})
}

const defaultWriteDeadline = 60 * time.Second

// writeDeadlineMiddleware sets a per-request write deadline via
// http.ResponseController. This is the sole write deadline authority — the
// http.Server has no WriteTimeout set. SSE/streaming handlers clear this
// deadline via trackSSEConnection which calls SetWriteDeadline(time.Time{}).
func writeDeadlineMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		_ = rc.SetWriteDeadline(time.Now().Add(defaultWriteDeadline))
		next.ServeHTTP(w, r)
	})
}

// trackSSEConnection registers active streaming connections with the tracker
// for graceful shutdown. Each connection is tracked from start to completion.
// It also clears the write deadline set by writeDeadlineMiddleware, since
// streaming connections are long-lived and should not be killed by a fixed timeout.
func trackSSEConnection(tracker *streaming.ConnectionTracker, next http.Handler) http.Handler {
	if tracker == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithCancel(r.Context())
		connID := requestid.FromContext(r.Context())
		if connID == "" {
			connID = r.RemoteAddr
		}
		if !tracker.Add(&streaming.TrackedConnection{
			ID:     connID,
			Writer: w,
			Cancel: cancel,
		}) {
			cancel()
			http.Error(w, "too many concurrent connections", http.StatusServiceUnavailable)
			return
		}

		// Watch for client disconnect independently of handler completion.
		// a2a-go runs executors under context.WithoutCancel, so the handler
		// can outlive the HTTP connection. This goroutine frees the tracker
		// slot as soon as the client disconnects, keeping the connection cap
		// accurate. The defer below is a no-op if Remove already ran.
		handlerDone := make(chan struct{})
		go func() {
			select {
			case <-r.Context().Done():
				tracker.Remove(connID)
			case <-handlerDone:
			}
		}()
		defer func() {
			close(handlerDone)
			tracker.Remove(connID)
		}()

		// Clear the write deadline for streaming — these are long-lived
		// connections whose lifetime is managed by token expiry and graceful shutdown.
		rc := http.NewResponseController(w)
		_ = rc.SetWriteDeadline(time.Time{})

		next.ServeHTTP(w, r.WithContext(ctx))
	})
}
