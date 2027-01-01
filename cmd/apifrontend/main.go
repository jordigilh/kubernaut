package main

import (
	"context"
	"fmt"
	kubelog "github.com/jordigilh/kubernaut/pkg/log"
	"io"
	"net/http"
	"net/http/pprof"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"k8s.io/client-go/kubernetes"
	ctrl "sigs.k8s.io/controller-runtime"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/jordigilh/kubernaut/internal/version"
	agentpkg "github.com/jordigilh/kubernaut/pkg/apifrontend/agent"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auditlifecycle"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/clusterread"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/config"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/executionread"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/handler"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ka"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/launcher"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/metrics"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/policyread"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ratelimit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/remediationcase"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/streaming"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/tlswiring"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/tools"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/workflowread"
	sharedaudit "github.com/jordigilh/kubernaut/pkg/audit"
	sharedtls "github.com/jordigilh/kubernaut/pkg/shared/tls"
)

const configPath = "/etc/apifrontend/config.yaml"

func main() { os.Exit(run()) }

func run() int {
	cfg, logger, zapLogger, err := setupConfigAndLogger(configPath, nil)
	if err != nil {
		if zapLogger != nil {
			_ = zapLogger.Sync()
		}
		return 1
	}
	defer func() { _ = zapLogger.Sync() }()

	// Issue #2276: defense-in-depth ambient CA trust injection, before any
	// outbound TLS call in this process (buildSARClient below onward). AF
	// does NOT get a new canonical TLSCAFile config field -- it already
	// sources inter-service CA trust via explicit, purpose-scoped fields
	// (kaTlsCaFile, dsTlsCaFile, prometheusTlsCaFile, etc.), each wired into
	// its own explicit http.Client/transport. This call only backstops any
	// code path NOT covered by one of those explicit fields; it reuses
	// dsTlsCaFile's already-resolved value (both kaTlsCaFile and dsTlsCaFile
	// default to the same kubernaut.interServiceTLS.caFile chart value) and
	// does not change any existing explicit wiring.
	if err := bootstrapAmbientCATrust(logger, cfg); err != nil {
		logger.Error(err, "Failed to inject ambient CA trust")
		return 1
	}

	sarChecker, err := buildSARClient(logger, cfg.RBAC.SARCacheTTL, cfg.RBAC.ConsoleAccessAuthorizationCheckEnabled)
	if err != nil {
		return 1
	}

	metricsReg := metrics.NewRegistry()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	auditor, stopAuditWiring, err := buildAuditWiring(ctx, cfg, metricsReg, logger)
	if err != nil {
		return 1
	}
	defer stopAuditWiring()

	ipLimiter, userLimiter := buildRateLimiters(cfg)

	sessInfra, err := buildSessionInfra(cfg, metricsReg, auditor, logger)
	if err != nil {
		logger.Error(err, "session infrastructure failed to initialize")
		return 1
	}

	deps, err := buildBackendDeps(ctx, cfg, metricsReg, auditor, logger)
	if err != nil {
		logger.Error(err, "failed to create backend dependencies")
		return 1
	}
	defer stopBackendDeps(deps, logger)

	// AF-HIGH-2: Schedule periodic idle session eviction to prevent pool growth.
	evictStop := startIdleSessionEviction(deps.Pool, logger)

	hDeps := buildHandlerDeps(buildHandlerDepsParams{
		Cfg: cfg, Deps: deps, SessInfra: sessInfra, MetricsReg: metricsReg,
		SARChecker: sarChecker, Auditor: auditor, UserLimiter: userLimiter, Logger: logger,
	})

	mcpHandler, depsReady, agentCardHandler, a2aHandler, stopConfigWatcher, err := buildMCPAndAgentHandlers(ctx, cfg, hDeps, auditor, logger)
	if err != nil {
		return 1
	}
	defer stopConfigWatcher()

	rs, draining, stopTLSWatchers, err := buildAndStartRouter(ctx, buildAndStartRouterParams{
		Cfg: cfg, HDeps: hDeps, MCPHandler: mcpHandler, DepsReady: depsReady,
		AgentCardHandler: agentCardHandler, A2AHandler: a2aHandler,
		MetricsReg: metricsReg, Auditor: auditor,
		IPLimiter: ipLimiter, UserLimiter: userLimiter, Logger: logger,
	})
	if err != nil {
		// startRouterAndServers already logged the specific failure.
		return 1
	}
	defer stopTLSWatchers()

	<-ctx.Done()
	draining.Store(true)
	sessInfra.StopFunc()
	runShutdown(runShutdownParams{
		RS: rs, Cfg: cfg, Deps: deps, Auditor: auditor, EvictStop: evictStop,
		IPLimiter: ipLimiter, UserLimiter: userLimiter, Logger: logger,
	})
	return 0
}

// buildAndStartRouterParams bundles the inputs needed to wire the auth/rate-limit
// middlewares and build+start the router and its HTTP servers.
type buildAndStartRouterParams struct {
	Cfg              *config.Config
	HDeps            *handlerDeps
	MCPHandler       http.Handler
	DepsReady        func() bool
	AgentCardHandler http.Handler
	A2AHandler       http.Handler
	MetricsReg       *metrics.Registry
	Auditor          audit.Emitter
	IPLimiter        *ratelimit.IPLimiter
	UserLimiter      *ratelimit.UserLimiter
	Logger           logr.Logger
}

// buildAndStartRouter wires the JWT auth middleware (F-001, fall back to noop
// only when auth is unconfigured) and rate-limit middlewares, then builds and
// starts the router and its HTTP servers.
func buildAndStartRouter(ctx context.Context, p buildAndStartRouterParams) (*routerAndServers, *atomic.Bool, func(), error) {
	authMiddleware, authReady := buildAuthMiddleware(p.Cfg, p.MetricsReg, p.Auditor, p.Logger) //nolint:contextcheck // buildAuthMiddleware wires the OIDC replay cache once at startup; no parent request context exists yet
	preAuthMW, postAuthMW := buildRateLimitMiddlewares(p.MetricsReg, p.Auditor, p.IPLimiter, p.UserLimiter)

	return startRouterAndServers(ctx, startRouterParams{
		HDeps: p.HDeps, MCPHandler: p.MCPHandler, DepsReady: p.DepsReady,
		AgentCardHandler: p.AgentCardHandler, A2AHandler: p.A2AHandler,
		AuthMiddleware: authMiddleware, AuthReady: authReady,
		PreAuthMW: preAuthMW, PostAuthMW: postAuthMW,
	}, p.Cfg, p.Logger)
}

// startRouterParams bundles the handler/middleware inputs needed to build
// and start the router and its HTTP servers.
type startRouterParams struct {
	HDeps            *handlerDeps
	MCPHandler       http.Handler
	DepsReady        func() bool
	AgentCardHandler http.Handler
	A2AHandler       http.Handler
	AuthMiddleware   func(http.Handler) http.Handler
	AuthReady        handler.ReadyChecker
	PreAuthMW        func(http.Handler) http.Handler
	PostAuthMW       func(http.Handler) http.Handler
}

// startRouterAndServers builds the router/HTTP servers and starts them in
// background goroutines. The returned atomic.Bool is the draining flag that
// the caller must set to true before initiating graceful shutdown.
func startRouterAndServers(ctx context.Context, p startRouterParams, cfg *config.Config, logger logr.Logger) (*routerAndServers, *atomic.Bool, func(), error) {
	draining := &atomic.Bool{}
	rs, stopTLSWatchers, err := buildRouterAndServers(ctx, routerBuildParams{
		HDeps:            p.HDeps,
		MCPHandler:       p.MCPHandler,
		DepsReady:        p.DepsReady,
		AgentCardHandler: p.AgentCardHandler,
		A2AHandler:       p.A2AHandler,
		AuthMiddleware:   p.AuthMiddleware,
		AuthReady:        p.AuthReady,
		PreAuthMW:        p.PreAuthMW,
		PostAuthMW:       p.PostAuthMW,
		Draining:         draining,
	})
	if err != nil {
		return nil, nil, nil, err
	}
	startServers(rs, cfg, logger)
	return rs, draining, stopTLSWatchers, nil
}

// runShutdownParams bundles the running server/backend state runShutdown
// needs to assemble shutdownDeps.
type runShutdownParams struct {
	RS          *routerAndServers
	Cfg         *config.Config
	Deps        *backendDeps
	Auditor     audit.ClosableEmitter
	EvictStop   chan struct{}
	IPLimiter   *ratelimit.IPLimiter
	UserLimiter *ratelimit.UserLimiter
	Logger      logr.Logger
}

// runShutdown assembles shutdownDeps from the running server/backend state
// and drives graceful shutdown.
func runShutdown(p runShutdownParams) {
	gracefulShutdown(shutdownDeps{
		Cfg:           p.Cfg,
		Logger:        p.Logger,
		Deps:          p.Deps,
		SSETracker:    p.RS.RouterCfg.SSETracker,
		HTTPServer:    p.RS.HTTPServer,
		HealthServer:  p.RS.HealthServer,
		MetricsServer: p.RS.MetricsServer,
		Auditor:       p.Auditor,
		EvictStop:     p.EvictStop,
		IPLimiter:     p.IPLimiter,
		UserLimiter:   p.UserLimiter,
	})
}

// stopBackendDeps stops the CA file watchers, the #1985 DataStorage
// readiness gate, the fleet cluster registry's background watcher (#2313),
// and closes the Fleet resilient MCP client, logging any close error. Safe
// to call via defer unconditionally.
func stopBackendDeps(deps *backendDeps, logger logr.Logger) {
	for _, w := range deps.CAWatchers {
		w.watcher.Stop()
	}
	if deps.fleetReadinessGate != nil {
		deps.fleetReadinessGate.Stop()
	}
	if deps.dataStorageReadinessGate != nil {
		deps.dataStorageReadinessGate.Stop()
	}
	if deps.FleetClusterRegistry != nil {
		// #2313: without this, the registry's background K8s dynamic
		// informer goroutine and its eventCh/stopCh channels leak on every
		// AF shutdown -- FleetMetadataCache and SignalProcessing already
		// Stop() their own ClusterRegistry instances; AF was the outlier.
		deps.FleetClusterRegistry.Stop()
	}
	if fc := deps.FleetResilientClient(); fc != nil {
		logger.Info("Closing fleet MCP Gateway connection")
		if err := fc.Close(); err != nil {
			logger.Error(err, "failed to close fleet MCP client gracefully")
		}
	}
}

// startServers launches the API, health, and metrics HTTP servers in
// background goroutines and logs the started-up banner.
func startServers(rs *routerAndServers, cfg *config.Config, logger logr.Logger) {
	go startServerTLS(rs.HTTPServer, rs.TLSEnabled, "API", logger)
	go startServer(rs.HealthServer, "health", logger)
	go startServer(rs.MetricsServer, "metrics", logger)

	logger.Info("kubernaut-apifrontend started",
		"addr", rs.Addr, "tls", rs.TLSEnabled, "mcp_enabled", cfg.MCP.Enabled, "tools", 20,
		"version", version.Version, "gitCommit", version.GitCommit, "buildDate", version.BuildDate)
}

// buildHandlerDepsParams bundles the inputs buildHandlerDeps needs to
// assemble the shared handlerDeps bundle.
type buildHandlerDepsParams struct {
	Cfg         *config.Config
	Deps        *backendDeps
	SessInfra   *sessionInfra
	MetricsReg  *metrics.Registry
	SARChecker  auth.ToolAuthorizer
	Auditor     audit.Emitter
	UserLimiter *ratelimit.UserLimiter
	Logger      logr.Logger
}

// buildHandlerDeps assembles the shared handlerDeps bundle passed to the MCP,
// A2A, and router builders.
func buildHandlerDeps(p buildHandlerDepsParams) *handlerDeps {
	return &handlerDeps{
		Cfg:               p.Cfg,
		Backends:          p.Deps,
		SessInfra:         p.SessInfra,
		MetricsReg:        p.MetricsReg,
		Authorizer:        p.SARChecker,
		Auditor:           p.Auditor,
		Logger:            p.Logger,
		UserLimiter:       p.UserLimiter,
		ActiveCtxRegistry: launcher.NewActiveContextRegistry(launcher.DefaultRegistryTTL, launcher.DefaultRegistryIdleTimeout),
	}
}

// buildMCPAndAgentHandlers wires the MCP handler, the config file watcher
// (CM-02: drift detection + audit trail), and the agent-card/A2A handlers.
// On error, the caller should return without deferring stopConfigWatcher.
func buildMCPAndAgentHandlers(ctx context.Context, cfg *config.Config, hDeps *handlerDeps, auditor audit.Emitter, logger logr.Logger) (mcpHandler http.Handler, depsReady func() bool, agentCardHandler, a2aHandler http.Handler, stopConfigWatcher func(), err error) {
	mcpHandler, depsReady, err = buildMCPHandler(ctx, hDeps)
	if err != nil {
		logger.Error(err, "failed to create MCP handler")
		return nil, nil, nil, nil, nil, err
	}

	stopConfigWatcher = startConfigWatcher(ctx, cfg, auditor, logger)

	agentCardHandler, a2aHandler, err = buildCardAndA2AHandler(ctx, cfg, hDeps, auditor)
	if err != nil {
		logger.Error(err, "failed to create agent card/A2A handler")
		stopConfigWatcher()
		return nil, nil, nil, nil, nil, err
	}

	return mcpHandler, depsReady, agentCardHandler, a2aHandler, stopConfigWatcher, nil
}

// buildCardAndA2AHandler wires the audited agent-card handler and the A2A
// (Agent-to-Agent) handler used by the router.
func buildCardAndA2AHandler(ctx context.Context, cfg *config.Config, hDeps *handlerDeps, auditor audit.Emitter) (http.Handler, http.Handler, error) {
	agentCardBase, err := handler.NewAgentCardHandler(handler.AgentCardConfig{
		Name:        "Kubernaut Agent",
		Description: "Kubernaut AI-driven remediation agent",
		URL:         cfg.AgentCard.URL,
		Version:     version.Version,
		Skills:      handler.DefaultAgentSkills(cfg.Interactive.Enabled),
	})
	if err != nil {
		return nil, nil, err
	}
	agentCardHandler := handler.WithAgentCardAudit(agentCardBase, auditor)

	a2aHandler, err := buildA2AHandler(ctx, hDeps)
	if err != nil {
		return nil, nil, err
	}
	return agentCardHandler, a2aHandler, nil
}

// buildRateLimitMiddlewares constructs the pre-auth (per-IP) and post-auth
// (per-user) rate-limiting middlewares (F-005 / SM-01 / SM-02).
func buildRateLimitMiddlewares(metricsReg *metrics.Registry, auditor audit.Emitter, ipLimiter *ratelimit.IPLimiter, userLimiter *ratelimit.UserLimiter) (func(http.Handler) http.Handler, func(http.Handler) http.Handler) {
	preAuthMW := ratelimit.PreAuthMiddlewareWithConfig(ratelimit.PreAuthMiddlewareConfig{
		Limiter: ipLimiter,
		Auditor: auditor,
		Metrics: metricsReg.RateLimitDenied,
	})
	postAuthMW := ratelimit.PostAuthMiddlewareWithConfig(ratelimit.PostAuthMiddlewareConfig{
		Limiter: userLimiter,
		Auditor: auditor,
		Metrics: metricsReg.RateLimitDenied,
	})
	return preAuthMW, postAuthMW
}

// setupConfigAndLogger loads and validates the AF config, resolves the
// operational namespace and interactive timeouts, and constructs the
// zap-backed logr.Logger. On failure, the returned error has already been
// logged with a best-effort logger (the real one may not exist yet); the
// returned *zap.Logger is non-nil as soon as it has been constructed, so
// callers can still flush it (Sync) even on a later failure (e.g. Validate).
// bootstrapAmbientCATrust injects the ambient CA trust bundle (Issue #2276)
// as defense-in-depth, sourced from the already-resolved DSTLSCaFile value
// (dsTlsCaFile config field). Extracted from run() so it is independently
// unit-testable, matching this package's existing pattern for other
// startup-wiring steps.
//
// Callers MUST invoke this immediately after config load, before any client
// construction in run() -- x509.SystemCertPool() is sync.Once-cached
// process-wide, so injecting after the first handshake has no effect
// (spike-verified, Issue #2276 preflight).
func bootstrapAmbientCATrust(logger logr.Logger, cfg *config.Config) error {
	return sharedtls.InjectAmbientCACerts(logger, cfg.Agent.DSTLSCaFile)
}

func setupConfigAndLogger(path string, output io.Writer) (*config.Config, logr.Logger, *zap.Logger, error) {
	cfg, err := loadConfig(path)
	if err != nil {
		kubelog.NewLogger(kubelog.Options{ServiceName: kubelog.ServiceAPIFrontend, Output: output}).Error(err, "failed to load config")
		return nil, logr.Logger{}, nil, err
	}
	origPort := cfg.Server.Port
	config.ApplyPortEnvOverride(cfg)
	if err := cfg.ResolveDefaults(); err != nil {
		kubelog.NewLogger(kubelog.Options{ServiceName: kubelog.ServiceAPIFrontend, Output: output}).Error(err, "failed to resolve config defaults")
		return nil, logr.Logger{}, nil, err
	}

	logLevel, err := parseLogLevel(cfg.Logging.Level)
	if err != nil {
		err = fmt.Errorf("logging.level: %w", err)
		kubelog.NewLogger(kubelog.Options{ServiceName: kubelog.ServiceAPIFrontend, Output: output}).Error(err, "invalid logging.level")
		return nil, logr.Logger{}, nil, err
	}
	// Keep the level fixed at startup while sharing the stderr fallback.
	logger := kubelog.NewLoggerWithAtomicLevel(kubelog.Options{
		ServiceName: kubelog.ServiceAPIFrontend, Output: output,
	}, zap.NewAtomicLevelAt(logLevel))
	zapLogger := kubelog.GetZapLogger(logger)

	if cfg.Server.Port != origPort {
		logger.Info("PORT env override applied", "original", origPort, "effective", cfg.Server.Port)
	} else if p := os.Getenv("PORT"); p != "" {
		logger.Info("PORT env var ignored (invalid or out-of-range)", "value", p)
	}

	if err := cfg.Validate(); err != nil {
		logger.Error(err, "invalid config")
		return nil, logr.Logger{}, zapLogger, err
	}

	cfg.Session.Namespace = agentpkg.ResolveNamespace(cfg.Session.Namespace, agentpkg.DefaultNamespaceFile)
	logger.Info("operational namespace resolved", "namespace", cfg.Session.Namespace)

	if cfg.Interactive.AwaitSessionTimeout > 0 {
		tools.AwaitSessionTimeout = cfg.Interactive.AwaitSessionTimeout
	}
	if cfg.Interactive.BridgeInactivityTimeout > 0 {
		tools.BridgeInactivityTimeout = cfg.Interactive.BridgeInactivityTimeout
	}

	ctrl.SetLogger(logger.WithName("controller-runtime"))
	return cfg, logger, zapLogger, nil
}

// buildSARClient wires the SelfSubjectAccessReview-based authorizer used for
// K8s-tool RBAC gating. When consoleAccessAuthorizationCheckEnabled is false
// (the default), the coarse-grained console gate (kubernaut.ai/console) is
// made authentication-only -- see auth.ConsoleAccessAuthorizationCheckGate
// (#2148); per-tool authorization is unaffected either way. The decision is
// made exactly once, here, at process startup: no per-request branching is
// introduced anywhere in the request-handling hot path.
func buildSARClient(logger logr.Logger, sarCacheTTL time.Duration, consoleAccessAuthorizationCheckEnabled bool) (auth.ToolAuthorizer, error) {
	restCfg, err := ctrl.GetConfig()
	if err != nil {
		logger.Error(err, "failed to get in-cluster config for SAR client")
		return nil, err
	}
	k8sClient, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		logger.Error(err, "failed to create kubernetes client for SAR")
		return nil, err
	}
	checker := auth.NewSARChecker(k8sClient, sarCacheTTL, logger.WithName("sar"))
	if !consoleAccessAuthorizationCheckEnabled {
		logger.Info("console access gate running in auth-only mode: no console RBAC configured (#2148)")
		return auth.NewConsoleAccessAuthorizationCheckGate(checker), nil
	}
	return checker, nil
}

// Compile-time contract: the AF Registry must satisfy the audit adapter's
// fallback-observer interface. The satisfaction is structural, so without
// this assertion a Registry method rename would surface only at the
// WithEnumFallbackObserver call in buildAuditWiring — dropping that call
// would silently degrade the metric to log-only.
var _ audit.EnumFallbackObserver = (*metrics.Registry)(nil)

// buildAuditWiring wires AF's audit trail to the shared BufferedAuditStore
// (#1156), including the optional CA-reloadable DS audit transport. Always
// returns a non-nil cleanup func (a no-op if no watcher was started);
// callers should defer it unconditionally. metricsReg feeds the StoreAdapter
// the containment-fallback observer so an enum fallback is counted on the
// AF registry, never silent.
func buildAuditWiring(ctx context.Context, cfg *config.Config, metricsReg *metrics.Registry, logger logr.Logger) (audit.ClosableEmitter, func(), error) {
	auditDSTransport, cleanup, err := buildAuditDSTransport(ctx, cfg, logger)
	if err != nil {
		return nil, cleanup, err
	}
	dsAuditClient, err := sharedaudit.NewOpenAPIClientAdapterWithTransport(
		cfg.Agent.DSBaseURL, cfg.Resilience.DS.RequestTimeout, auditDSTransport)
	if err != nil {
		logger.Error(err, "DS audit client creation failed — refusing to start")
		return nil, cleanup, err
	}
	auditStore, err := sharedaudit.NewBufferedStore(dsAuditClient, sharedaudit.DefaultConfig(), "apifrontend", logger) //nolint:contextcheck // background audit writer goroutine is fire-and-forget by design; not tied to any single request
	if err != nil {
		logger.Error(err, "failed to create buffered audit store")
		return nil, cleanup, err
	}
	auditor := audit.NewStoreAdapter(auditStore, logger, audit.WithEnumFallbackObserver(metricsReg))
	logger.Info("audit trail wired to shared BufferedAuditStore", "dsURL", cfg.Agent.DSBaseURL)
	return auditor, cleanup, nil
}

// buildAuditDSTransport constructs the (optional) CA-reloadable, optionally
// bearer-token-wrapped HTTP transport used by the DS audit client. Returns a
// nil transport (and a no-op cleanup) when no DS base URL is configured.
func buildAuditDSTransport(ctx context.Context, cfg *config.Config, logger logr.Logger) (http.RoundTripper, func(), error) {
	noopCleanup := func() {}
	if cfg.Agent.DSBaseURL == "" {
		return nil, noopCleanup, nil
	}

	transport, auditDSWatcher, err := tlswiring.CAReloadableTransport(cfg.Agent.DSTLSCaFile, logger.WithName("ds-audit-ca"))
	if err != nil {
		logger.Error(err, "DS audit CA transport failed — refusing to start with broken TLS")
		return nil, noopCleanup, err
	}
	cleanup := noopCleanup
	if auditDSWatcher != nil {
		if err := auditDSWatcher.Start(ctx); err != nil {
			logger.Error(err, "DS audit CA watcher failed to start")
			return nil, noopCleanup, err
		}
		cleanup = auditDSWatcher.Stop
	}
	if cfg.Agent.DSBearerTokenFile == "" {
		return transport, cleanup, nil
	}
	return &bearerTokenTransport{base: transport, tokenFile: cfg.Agent.DSBearerTokenFile}, cleanup, nil
}

// buildRateLimiters constructs the per-IP and per-user rate limiters from
// cfg.RateLimit (F-005 + SM-01/SM-02/CFG-01).
func buildRateLimiters(cfg *config.Config) (*ratelimit.IPLimiter, *ratelimit.UserLimiter) {
	rlCfg := ratelimit.DefaultConfig()
	rlCfg.PerIP.RequestsPerSecond = float64(cfg.RateLimit.IPRequestsPerSec)
	rlCfg.PerIP.Burst = cfg.RateLimit.IPRequestsPerSec * 2
	if cfg.RateLimit.UserRequestsPerSec > 0 {
		rlCfg.PerUser.RequestsPerMinute = cfg.RateLimit.UserRequestsPerSec * 60
	}
	if cfg.RateLimit.MaxConcurrentSessions > 0 {
		rlCfg.PerUser.MaxConcurrentSessions = cfg.RateLimit.MaxConcurrentSessions
	}
	if cfg.RateLimit.ToolCallsPerMinute > 0 {
		rlCfg.PerUser.ToolCallsPerMinute = cfg.RateLimit.ToolCallsPerMinute
	}
	return ratelimit.NewIPLimiter(rlCfg.PerIP), ratelimit.NewUserLimiter(rlCfg.PerUser)
}

// startIdleSessionEviction schedules periodic idle KA session eviction
// (AF-HIGH-2) to prevent unbounded pool growth. No-op (returns an unused,
// never-closed-by-anyone-but-caller channel) when pool is nil.
func startIdleSessionEviction(pool *ka.KASessionPool, logger logr.Logger) chan struct{} {
	evictStop := make(chan struct{})
	if pool == nil {
		return evictStop
	}
	go func() {
		ticker := time.NewTicker(2 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if n := pool.EvictIdle(); n > 0 {
					logger.V(1).Info("evicted idle KA sessions", "count", n)
				}
			case <-evictStop:
				return
			}
		}
	}()
	return evictStop
}

// configReloadCallback returns the CM-02 config-drift-detection callback used
// by startConfigWatcher's file watcher. It parses and validates the candidate
// content for audit/drift-detection purposes only. By design (#1599 /
// DD-LLM-008: LLM provider/model changes must require a restart, and — since
// AF has no live-swap mechanism for any config field — every field is
// effectively restart-only today), the parsed result is never assigned back
// into cfg or any other live state; a restart is required to actually apply
// any change, including LLM Provider/Model. See the
// "configReloadCallback — restart-required LLM identity" Describe block in
// reload_identity_test.go for the regression coverage proving this.
// Reject log-level changes so the watcher reports that a restart is needed.
func configReloadCallback(cfg *config.Config) func(newContent []byte) error {
	return func(newContent []byte) error {
		// Use startup defaults so omitting logging.level means INFO.
		newCfg, err := config.Load(newContent)
		if err != nil {
			return fmt.Errorf("parse config: %w", err)
		}
		if err := newCfg.ResolveDefaults(); err != nil {
			return fmt.Errorf("resolve defaults: %w", err)
		}
		if err := newCfg.Validate(); err != nil {
			return err
		}
		if !strings.EqualFold(newCfg.Logging.Level, cfg.Logging.Level) {
			return fmt.Errorf("%w (current: %s)", config.ErrLogLevelRestartRequired, cfg.Logging.Level)
		}
		return nil
	}
}

// startConfigWatcher wires CM-02 config file drift detection + audit trail.
// Returns a cleanup func to stop the watcher; safe to call unconditionally
// even if the watcher was never started.
func startConfigWatcher(ctx context.Context, cfg *config.Config, auditor audit.Emitter, logger logr.Logger) func() {
	cfgWatcher, err := config.NewFileWatcher(configPath, configReloadCallback(cfg),
		config.WithLogger(logger.WithName("config-watcher")), config.WithAuditor(auditor))
	if err != nil {
		logger.Info("config file watcher unavailable", "error", err)
		return func() {}
	}
	if err := cfgWatcher.Start(ctx); err != nil {
		logger.Info("config file watcher start failed", "error", err)
		return func() {}
	}
	return cfgWatcher.Stop
}

// shutdownDeps groups the dependencies needed by gracefulShutdown. Extracted
// per AGENTS.md's 8+-param Options-pattern rule (GO-ANTIPATTERN-AUDIT-2026-07-01
// Phase 4g), same pattern as routerBuildParams/handlerDeps in this file.
type shutdownDeps struct {
	Cfg           *config.Config
	Logger        logr.Logger
	Deps          *backendDeps
	SSETracker    *streaming.ConnectionTracker
	HTTPServer    *http.Server
	HealthServer  *http.Server
	MetricsServer *http.Server
	Auditor       audit.ClosableEmitter
	EvictStop     chan struct{}
	IPLimiter     *ratelimit.IPLimiter
	UserLimiter   *ratelimit.UserLimiter
}

// gracefulShutdown runs AF's shutdown sequence: drain in-flight SSE/investigation/
// pool sessions, stop the HTTP/health/metrics servers, flush the audit store,
// and stop rate-limiter background goroutines (WIRE-16).
func gracefulShutdown(d shutdownDeps) {
	d.Logger.Info("shutting down...")

	shutCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout(d.Cfg))
	defer cancel()

	if d.SSETracker != nil {
		d.SSETracker.DrainAll(shutCtx)
	}
	if d.Deps.InvestigationRegistry != nil {
		d.Deps.InvestigationRegistry.StopAll()
		d.Logger.Info("stopped active investigation sessions")
	}
	if d.Deps.Pool != nil {
		if err := d.Deps.Pool.DrainAll(shutCtx); err != nil {
			d.Logger.Error(err, "failed to drain KA session pool on shutdown")
		}
	}
	shutdownServer(shutCtx, d.HTTPServer, "API", d.Logger)
	shutdownServer(shutCtx, d.HealthServer, "health", d.Logger)
	shutdownServer(shutCtx, d.MetricsServer, "metrics", d.Logger)

	// Issue #1156: Drain shared audit store before exit to prevent event loss.
	if err := d.Auditor.Close(shutCtx); err != nil {
		d.Logger.Error(err, "failed to flush audit store on shutdown")
	}

	// WIRE-16: Stop background goroutines in limiters to prevent leaks.
	close(d.EvictStop)
	d.IPLimiter.Stop()
	d.UserLimiter.Stop()

	d.Logger.Info("shutdown complete")
}

// routerBuildParams groups the dependencies needed to build the router and
// the three HTTP servers (API/health/metrics). Extracted per AGENTS.md's
// 8+-param Options-pattern rule (GO-ANTIPATTERN-AUDIT-2026-07-01 Phase 4g).
type routerBuildParams struct {
	HDeps                       *handlerDeps
	MCPHandler                  http.Handler
	DepsReady                   func() bool
	AgentCardHandler            http.Handler
	A2AHandler                  http.Handler
	AuthMiddleware              func(http.Handler) http.Handler
	AuthReady                   func() bool
	PreAuthMW                   func(http.Handler) http.Handler
	PostAuthMW                  func(http.Handler) http.Handler
	Draining                    *atomic.Bool
	BackendIncarnationGenerator BackendIncarnationGenerator
	BackendIncarnation          string
}

// BackendIncarnationGenerator supplies the process-scoped AF identity. A nil
// value selects the production UUIDv4 generator.
type BackendIncarnationGenerator func() (string, error)

// newBackendIncarnation generates the process-scoped canonical UUIDv4.
func newBackendIncarnation() (string, error) {
	value, err := uuid.NewRandom()
	if err != nil {
		return "", err
	}
	return value.String(), nil
}

// resolveBackendIncarnation invokes the configured generator and validates its wire value.
func resolveBackendIncarnation(generator BackendIncarnationGenerator) (string, error) {
	if generator == nil {
		generator = newBackendIncarnation
	}
	value, err := generator()
	if err != nil {
		return "", fmt.Errorf("backend incarnation generator failed: %w", err)
	}
	if err := handler.ValidateBackendIncarnation(value); err != nil {
		return "", fmt.Errorf("invalid backend incarnation: %w", err)
	}
	return value, nil
}

// routerAndServers groups the router config and the three HTTP servers
// (API/health/metrics) constructed by buildRouterAndServers. run() keeps
// RouterCfg.SSETracker to drain in-flight SSE connections at shutdown.
type routerAndServers struct {
	RouterCfg     handler.RouterConfig
	HTTPServer    *http.Server
	HealthServer  *http.Server
	MetricsServer *http.Server
	TLSEnabled    bool
	Addr          string
}

// buildRouterAndServers constructs the chi router, wires TLS (with
// hot-reloadable certs), and builds the API/health/metrics *http.Server
// instances. On any wiring failure it logs the specific cause itself
// (identical messages to the original inline run() code) and returns a
// non-nil error; callers should simply `return 1` without re-logging.
//
// Returns a cleanup function that stops the cert and CA file watchers, if
// started. The caller must defer it in run()'s own scope so the watchers
// live for the server's lifetime, not just this function's call
// (GO-ANTIPATTERN-AUDIT-2026-07-01 Phase 4g — same pattern as
// watchLoopState.stopEAWatcher in Phase 4e / wireHotReload in KA's Phase 4f).
func buildRouterAndServers(ctx context.Context, p routerBuildParams) (*routerAndServers, func(), error) {
	cfg := p.HDeps.Cfg
	logger := p.HDeps.Logger

	incarnation, err := resolveBackendIncarnation(p.BackendIncarnationGenerator)
	if err != nil {
		wrappedErr := fmt.Errorf("failed to resolve backend incarnation: %w", err)
		logger.Error(wrappedErr, "failed to resolve backend incarnation")
		return nil, nil, wrappedErr
	}
	p.BackendIncarnation = incarnation

	routerCfg, router, err := buildRouterConfig(p)
	if err != nil {
		logger.Error(err, "failed to create router")
		return nil, nil, err
	}

	addr, httpServer, healthServer, metricsServer := buildHTTPServers(p, router)

	tlsEnabled, certReloader, err := configureServerTLS(httpServer, cfg, logger)
	if err != nil {
		return nil, nil, err
	}

	stopWatchers, err := startTLSWatchers(ctx, cfg.Server.TLS.CertDir, certReloader, p.HDeps.Auditor, logger)
	if err != nil {
		return nil, nil, err
	}

	return &routerAndServers{
		RouterCfg:     routerCfg,
		HTTPServer:    httpServer,
		HealthServer:  healthServer,
		MetricsServer: metricsServer,
		TLSEnabled:    tlsEnabled,
		Addr:          addr,
	}, stopWatchers, nil
}

// buildRouterConfig assembles handler.RouterConfig from routerBuildParams and
// constructs the chi router.
func buildRouterConfig(p routerBuildParams) (handler.RouterConfig, http.Handler, error) {
	cfg := p.HDeps.Cfg
	logger := p.HDeps.Logger
	metricsReg := p.HDeps.MetricsReg
	sessInfra := p.HDeps.SessInfra

	var statusHandler http.Handler
	if p.HDeps.Backends.TypedClient() != nil {
		statusHandler = handler.NewStatusHandler(p.HDeps.Backends.TypedClient(), cfg.Session.Namespace, logger)
	}
	// #1919: GET /a2a/access is only registered when the configured
	// Authorizer also implements ConsoleAuthorizer. Production always
	// constructs either *auth.SARChecker or, in auth-only mode (#2148),
	// *auth.ConsoleAccessAuthorizationCheckGate (see buildSARClient) --
	// both satisfy ConsoleAuthorizer at compile time (sar.go's `var _
	// auth.ConsoleAuthorizer = ...`); the assertion only ever fails for a
	// ToolAuthorizer-only test double.
	var consoleAccessHandler http.Handler
	if ca, ok := p.HDeps.Authorizer.(auth.ConsoleAuthorizer); ok {
		consoleAccessHandler = handler.NewConsoleAccessHandler(ca, p.HDeps.Auditor, logger)
	}

	consolePolicyReadHandler, err := newConsolePolicyReadHandler(p, cfg, logger)
	if err != nil {
		return handler.RouterConfig{}, nil, err
	}

	consoleWorkflowReadHandler, err := newConsoleWorkflowReadHandler(p, logger)
	if err != nil {
		return handler.RouterConfig{}, nil, err
	}

	// #2749: Console correlation-ID lifecycle audit read. Built from the
	// production DS client and the per-tool SAR authorizer (narrow
	// kubernaut_get_audit_trail grant, AC-6); degrades to a nil handler
	// (route not registered, state-only unavailable) when the DS client is
	// unavailable.
	consoleAuditLifecycleHandler, err := buildConsoleAuditLifecycleHandler(p, logger)
	if err != nil {
		return handler.RouterConfig{}, nil, err
	}

	// #2750 (DD-AF-020): the Console fleet-registry cluster projection
	// reuses the same authorizer/auditor seams. A nil registry (fleet
	// disabled or gateway endpoint unconfigured) is a valid construction —
	// reads fail closed state-only unavailable, never a local fallback.
	consoleClusterReadHandler, err := buildConsoleClusterReadHandler(p, logger)
	if err != nil {
		return handler.RouterConfig{}, nil, err
	}

	// #2757: Console remediation-case projection. Nil sources (bounded
	// client unavailable, session infra unwired, DS-less deployment) are
	// valid constructions — the affected reads fail closed state-only
	// unavailable, never a local fallback.
	consoleRemediationCaseHandler, err := buildConsoleRemediationCaseHandler(p, logger)
	if err != nil {
		return handler.RouterConfig{}, nil, err
	}

	// #2370: browser-safe, idempotent interactive-investigation
	// cancellation. A nil KA client or K8s reader is a valid construction —
	// the route stays registered and fails closed unavailable.
	consoleInvestigationCancelHandler := buildConsoleInvestigationCancelHandler(p, logger)

	// #2766 + #2833 Milestone C: Console execution reads — the live CR
	// projection family AND the audit-reconstructed history siblings (one
	// wiring seam, distinct capabilities and envelopes). Nil sources
	// (bounded client unavailable, DS-less deployment) are valid
	// constructions — the affected reads fail closed state-only
	// unavailable, never a local fallback.
	consoleExecutionReadHandler, consoleExecutionHistoryHandler, err := buildConsoleExecutionHandlers(p, logger)
	if err != nil {
		return handler.RouterConfig{}, nil, err
	}

	consoleSessionTranscriptHandler := buildConsoleSessionTranscriptHandler(p, logger)

	routerCfg := handler.RouterConfig{
		MetricsRegistry: metricsReg,
		Logger:          logger,
		A2AHandler:      p.A2AHandler,
		MCPHandler:      p.MCPHandler,
		PublicRoutes: handler.PublicRouteConfig{
			AgentCardHandler: p.AgentCardHandler,
			BackendContract:  handler.BackendContractConfig{Incarnation: p.BackendIncarnation},
		},
		AuthMiddleware:                    p.AuthMiddleware,
		PreAuthMiddleware:                 p.PreAuthMW,
		PostAuthMiddleware:                p.PostAuthMW,
		ReadyChecker:                      handler.AllReady(func() bool { return !p.Draining.Load() }, p.DepsReady, p.AuthReady, func() bool { return sessInfra.Healthy.isReady() }),
		SSETracker:                        buildSSETracker(cfg, metricsReg),
		StatusHandler:                     statusHandler,
		ConsoleAccessHandler:              consoleAccessHandler,
		ConsolePolicyReadHandler:          consolePolicyReadHandler,
		ConsoleWorkflowReadHandler:        consoleWorkflowReadHandler,
		ConsoleAuditLifecycleHandler:      consoleAuditLifecycleHandler,
		ConsoleClusterReadHandler:         consoleClusterReadHandler,
		ConsoleRemediationCaseHandler:     consoleRemediationCaseHandler,
		ConsoleInvestigationCancelHandler: consoleInvestigationCancelHandler,
		ConsoleExecutionReadHandler:       consoleExecutionReadHandler,
		ConsoleExecutionHistoryHandler:    consoleExecutionHistoryHandler,
		ConsoleSessionTranscriptHandler:   consoleSessionTranscriptHandler,
		Draining:                          p.Draining,
	}
	router, err := handler.NewRouter(routerCfg)
	if err != nil {
		return routerCfg, nil, err
	}
	return routerCfg, router, nil
}

// newConsolePolicyReadHandler constructs the #2584/#2604 Console policy and
// managed-resource projection handler from the wired projection sources.
// Extracted from buildRouterConfig during the #2751/#2753 merge to keep the
// funlen budget; semantics unchanged.
func newConsolePolicyReadHandler(p routerBuildParams, cfg *config.Config, logger logr.Logger) (http.Handler, error) {
	var projectionDeps policyread.Dependencies
	if p.HDeps.Backends != nil {
		projectionDeps = policyread.Dependencies{
			LocalInventory:  p.HDeps.Backends.LocalInventory,
			RemoteInventory: p.HDeps.Backends.RemoteInventory,
			Policies:        p.HDeps.Backends.PolicySource,
			CurrentPolicies: p.HDeps.Backends.CurrentPolicySource,
			PolicyContext:   p.HDeps.Backends.PolicyContextSource,
			History:         p.HDeps.Backends.HistorySource,
			ScopeChecker:    p.HDeps.Backends.ScopeChecker,
			ReadGuard:       p.HDeps.Backends.ReadGuard,
			Auditor:         p.HDeps.Auditor,
			Logger:          logger,
		}
		if readAuthorizer, ok := p.HDeps.Authorizer.(policyread.Authorizer); ok {
			projectionDeps.Authorizer = readAuthorizer
		}
	}
	projectionService, err := policyread.NewService(policyread.Config{
		Namespace: cfg.Session.Namespace,
		BasePath:  "/api/v1/console",
		// The #2749 audit-lifecycle route is not registered without a DS
		// client; do not issue links to a route that cannot exist.
		DisableCaseLinks: p.HDeps.Backends == nil || p.HDeps.Backends.DSClient == nil,
	}, projectionDeps)
	if err != nil {
		return nil, fmt.Errorf("create Console policy-read service: %w", err)
	}
	return handler.NewConsolePolicyReadHandler(projectionService, logger), nil
}

// newConsoleWorkflowReadHandler constructs the #2751 Console workflow-catalog
// read handler. The service is always constructed; a nil source or missing
// authorizer fails every read closed (unavailable/forbidden) rather than
// widening the projection.
func newConsoleWorkflowReadHandler(p routerBuildParams, logger logr.Logger) (http.Handler, error) {
	var deps workflowread.Dependencies
	if p.HDeps.Backends != nil {
		deps = workflowread.Dependencies{
			Auditor: p.HDeps.Auditor,
			Logger:  logger,
		}
		// Assign the Source interface only for a non-nil concrete pointer:
		// a nil *KubernetesSource boxed in the interface defeats the
		// service's nil-source guard and panics on the first read instead of
		// failing closed unavailable (CodeRabbit #2752).
		if p.HDeps.Backends.WorkflowCatalogSource != nil {
			deps.Source = p.HDeps.Backends.WorkflowCatalogSource
		}
		if readAuthorizer, ok := p.HDeps.Authorizer.(workflowread.Authorizer); ok {
			deps.Authorizer = readAuthorizer
		}
	}
	workflowService, err := workflowread.NewService(workflowread.Config{}, deps)
	if err != nil {
		return nil, fmt.Errorf("create Console workflow-read service: %w", err)
	}
	return handler.NewConsoleWorkflowReadHandler(workflowService, logger), nil
}

// buildConsoleAuditLifecycleHandler constructs the #2749 Console
// correlation-ID lifecycle audit read handler, or nil (route not
// registered, state-only unavailable) when the DS client is unavailable.
func buildConsoleAuditLifecycleHandler(p routerBuildParams, logger logr.Logger) (http.Handler, error) {
	if p.HDeps.Backends == nil || p.HDeps.Backends.DSClient == nil {
		// A nil handler is the deliberate "route not registered, state-only
		// unavailable" degradation for a DS-less deployment (#2749), not an
		// error.
		return nil, nil //nolint:nilnil // nil handler is a valid construction, see comment
	}
	auditLifecycleService, err := auditlifecycle.NewService(auditlifecycle.Dependencies{
		Source:     p.HDeps.Backends.DSClient,
		Authorizer: p.HDeps.Authorizer,
		Auditor:    p.HDeps.Auditor,
		Logger:     logger,
	})
	if err != nil {
		return nil, fmt.Errorf("create Console audit lifecycle service: %w", err)
	}
	return handler.NewConsoleAuditLifecycleHandler(auditLifecycleService, logger), nil
}

// buildConsoleClusterReadHandler constructs the Console fleet-registry
// cluster projection handler (#2750, DD-AF-020). The capability assertion is
// clusterread.Authorizer (Check only) rather than policyread.Authorizer
// (Check+CheckTarget): cluster reads carry no local target surface, and a
// Check-only production authorizer must still reach the service instead of
// silently degrading to fail-closed unavailable.
func buildConsoleClusterReadHandler(p routerBuildParams, logger logr.Logger) (http.Handler, error) {
	var clusterAuthorizer clusterread.Authorizer
	if capabilityAuthorizer, ok := p.HDeps.Authorizer.(clusterread.Authorizer); ok {
		clusterAuthorizer = capabilityAuthorizer
	}
	clusterService, err := clusterread.NewService(clusterread.Dependencies{
		Registry:   clusterreadRegistry(p.HDeps.Backends),
		Authorizer: clusterAuthorizer,
		Auditor:    p.HDeps.Auditor,
		Logger:     logger,
	})
	if err != nil {
		return nil, fmt.Errorf("create Console cluster-read service: %w", err)
	}
	return handler.NewConsoleClusterReadHandler(clusterService, logger), nil
}

// clusterreadRegistry narrows the AF-owned fleet cluster registry into the
// Console cluster projection seam (#2750). A nil backend or nil registry
// (fleet disabled, or gateway endpoint unconfigured) deliberately returns
// nil so every Console cluster read fails closed state-only unavailable —
// never a local fallback (DD-AF-020).
func clusterreadRegistry(backends *backendDeps) clusterread.RegistrySource {
	if backends == nil || backends.FleetClusterRegistry == nil {
		return nil
	}
	return backends.FleetClusterRegistry
}

// buildConsoleRemediationCaseHandler constructs the #2757 Console
// remediation-case projection handler from the wired seams: the bounded
// typed client RR source, the session-controller manager's cached client
// (workspace relationship, FieldIndexRRName index) and the production DS
// client (degraded-optional attribution enrichment; nil-DS keeps the route
// registered serving RR-recorded attribution only). Every nil source fails
// the corresponding read closed unavailable.
func buildConsoleRemediationCaseHandler(p routerBuildParams, logger logr.Logger) (http.Handler, error) {
	var rcAuthorizer remediationcase.Authorizer
	if capabilityAuthorizer, ok := p.HDeps.Authorizer.(remediationcase.Authorizer); ok {
		rcAuthorizer = capabilityAuthorizer
	}
	deps := remediationcase.Dependencies{
		Authorizer: rcAuthorizer,
		Auditor:    p.HDeps.Auditor,
		Logger:     logger,
		Namespace:  p.HDeps.Cfg.Session.Namespace,
	}
	if p.HDeps.Backends != nil {
		// Assign the source interfaces only for non-nil concrete values: a
		// nil pointer boxed in the interface defeats the service's
		// nil-source guard and panics on the first read instead of failing
		// closed unavailable (CodeRabbit #2752 pattern). Note the asymmetry:
		// the RR request source is REQUIRED (nil fails every list/case read
		// closed unavailable), while the DS audit source is deliberately
		// OPTIONAL (nil is the valid nil-DS deployment — case reads stay
		// success with an audit_recorded not-recorded marker; only runtime
		// DS failures degrade to partial).
		if p.HDeps.Backends.RemediationCaseRequestSource != nil {
			deps.Requests = p.HDeps.Backends.RemediationCaseRequestSource
		}
		if p.HDeps.Backends.DSClient != nil {
			deps.Audit = p.HDeps.Backends.DSClient
		}
	}
	if sessInfra := p.HDeps.SessInfra; sessInfra != nil && sessInfra.CacheReader != nil && sessInfra.Healthy != nil && sessInfra.CacheSync != nil {
		sessionSource, err := remediationcase.NewManagerSessionSource(sessInfra.CacheReader, sessInfra.Healthy.isReady, sessInfra.CacheSync, remediationcase.DefaultSessionSyncTimeout, func() { sessInfra.Healthy.markHealthyIfRunning() })
		if err != nil {
			return nil, fmt.Errorf("create Console remediation-case session source: %w", err)
		}
		deps.Sessions = sessionSource
	}
	remediationCaseService, err := remediationcase.NewService(deps)
	if err != nil {
		return nil, fmt.Errorf("create Console remediation-case service: %w", err)
	}
	return handler.NewConsoleRemediationCaseHandler(remediationCaseService, logger), nil
}

// buildConsoleInvestigationCancelHandler constructs the #2370 browser-safe
// investigation-cancellation handler from the wired seams: the pooled KA MCP
// client (active-driver authorization stays KA-side, SEC-CRIT-01) and the
// typed K8s client (RemediationRequest existence check; the cancel itself
// always proceeds to KA so a terminal RR's still-active driver is
// cancelled). Nil sources are valid constructions — the route stays
// registered and fails closed unavailable, never a local fallback.
func buildConsoleInvestigationCancelHandler(p routerBuildParams, logger logr.Logger) http.Handler {
	var client ka.MCPClient
	var reader crclient.Client
	var finalizer handler.ISPhaseFinalizer
	if p.HDeps.Backends != nil {
		if p.HDeps.Backends.MCPClient != nil {
			client = p.HDeps.Backends.MCPClient
		}
		if typed := p.HDeps.Backends.TypedClient(); typed != nil {
			reader = typed
		}
	}
	// #2370 CodeRabbit F4: same finalizer seam the MCP bridge uses —
	// nil-guarded exactly like buildMCPHandler (mcp_a2a_handlers.go); the
	// concrete *CRDSessionService implements the force variant.
	if p.HDeps.SessInfra != nil && p.HDeps.SessInfra.SessionService != nil {
		finalizer = p.HDeps.SessInfra.SessionService
	}
	return handler.NewConsoleInvestigationCancelHandler(
		client,
		reader,
		p.HDeps.Cfg.Session.Namespace,
		p.HDeps.Authorizer,
		finalizer,
		p.HDeps.Auditor,
		logger,
	)
}

// buildConsoleExecutionReadHandler constructs the #2766 Console
// execution-history projection handler from the wired seams: the bounded
// typed client CRD source (WorkflowExecution / RemediationRequest /
// EffectivenessAssessment) and the production DS client
// (degraded-optional per-correlation effectiveness enrichment; nil-DS
// keeps the route registered serving the K8s-recorded states only with an
// explicit missing_fields marker). Every nil source fails the
// corresponding read closed unavailable.
func buildConsoleExecutionReadHandler(p routerBuildParams, logger logr.Logger) (http.Handler, error) {
	executionService, err := buildConsoleExecutionService(p, logger)
	if err != nil {
		return nil, err
	}
	return handler.NewConsoleExecutionReadHandler(executionService, logger), nil
}

// buildConsoleExecutionHandlers constructs both Console execution read
// families from the one wired service: the #2766 live CR projection
// handler and the #2833 audit-reconstructed history sibling handler (the
// distinct capability/envelope split is enforced inside the service and
// handlers; the backend wiring is shared).
func buildConsoleExecutionHandlers(p routerBuildParams, logger logr.Logger) (readHandler, historyHandler http.Handler, err error) {
	executionService, err := buildConsoleExecutionService(p, logger)
	if err != nil {
		return nil, nil, err
	}
	return handler.NewConsoleExecutionReadHandler(executionService, logger),
		handler.NewConsoleExecutionHistoryHandler(executionService, logger), nil
}

// buildConsoleExecutionService builds the shared executionread service:
// one construction seam for the live #2766 reads and the #2833 history
// sibling reads, so both route families see identical backend wiring.
func buildConsoleExecutionService(p routerBuildParams, logger logr.Logger) (*executionread.Service, error) {
	var execAuthorizer executionread.Authorizer
	if capabilityAuthorizer, ok := p.HDeps.Authorizer.(executionread.Authorizer); ok {
		execAuthorizer = capabilityAuthorizer
	}
	deps := executionread.Dependencies{
		Authorizer: execAuthorizer,
		Auditor:    p.HDeps.Auditor,
		Logger:     logger,
		Namespace:  p.HDeps.Cfg.Session.Namespace,
	}
	if p.HDeps.Backends != nil {
		// Assign the source interfaces only for non-nil concrete values: a
		// nil pointer boxed in the interface defeats the service's
		// nil-source guard and panics on the first read instead of failing
		// closed unavailable (CodeRabbit #2752 pattern). Note the asymmetry:
		// the K8s sources are REQUIRED (nil fails every read closed
		// unavailable), while the DS sources are deliberately OPTIONAL
		// (nil is the valid nil-DS deployment — verification reads stay
		// success with an effectiveness missing-fields marker and history
		// reads fail closed unavailable; only runtime DS failures degrade
		// to partial).
		if p.HDeps.Backends.ExecutionHistorySource != nil {
			deps.Executions = p.HDeps.Backends.ExecutionHistorySource
			deps.Cases = p.HDeps.Backends.ExecutionHistorySource
			deps.Assessments = p.HDeps.Backends.ExecutionHistorySource
		}
		if effectivenessSource, ok := p.HDeps.Backends.DSClient.(executionread.EffectivenessSource); ok {
			deps.Effectiveness = effectivenessSource
		}
		if historySource, ok := p.HDeps.Backends.DSClient.(executionread.ExecutionHistorySource); ok {
			deps.ExecutionHistory = historySource
		}
	}
	return executionread.NewService(deps)
}

// buildHTTPServers constructs the three *http.Server instances (API/health/
// metrics) sharing the router built by buildRouterConfig.
func buildHTTPServers(p routerBuildParams, router http.Handler) (addr string, httpServer, healthServer, metricsServer *http.Server) {
	cfg := p.HDeps.Cfg
	metricsReg := p.HDeps.MetricsReg
	sessInfra := p.HDeps.SessInfra

	addr = fmt.Sprintf(":%d", cfg.Server.Port)
	httpServer = &http.Server{
		Addr:              addr,
		Handler:           router,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	healthMux := buildHealthMux(handler.AllReady(p.DepsReady, p.AuthReady, func() bool { return sessInfra.Healthy.isReady() }), p.Draining, cfg.Debug.PprofEnabled)
	healthServer = &http.Server{
		Addr:              fmt.Sprintf(":%d", cfg.Server.HealthPort),
		Handler:           healthMux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	metricsMux := http.NewServeMux()
	metricsMux.Handle("/metrics", metricsReg.Handler())
	metricsServer = &http.Server{
		Addr:              fmt.Sprintf(":%d", cfg.Server.MetricsPort),
		Handler:           metricsMux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	return addr, httpServer, healthServer, metricsServer
}

// configureServerTLS wires required hot-reloadable TLS certs onto httpServer.
// Missing certificate material is fatal so the API cannot downgrade to HTTP.
func configureServerTLS(httpServer *http.Server, cfg *config.Config, logger logr.Logger) (tlsEnabled bool, certReloader *sharedtls.CertReloader, err error) {
	tlsEnabled, certReloader, err = tlswiring.ConfigureServer(httpServer, cfg.Server.TLS.CertDir)
	if err != nil {
		logger.Error(err, "failed to configure TLS")
		return false, nil, err
	}
	logger.Info("TLS enabled with hot-reloadable certificates", "certDir", cfg.Server.TLS.CertDir)
	return tlsEnabled, certReloader, nil
}

// startTLSWatchers starts the cert and CA file watchers (if configured) and
// returns a single cleanup func that stops whichever ones were started.
func startTLSWatchers(ctx context.Context, certDir string, certReloader *sharedtls.CertReloader, auditor audit.Emitter, logger logr.Logger) (func(), error) {
	var stoppers []func()

	certWatcher, err := tlswiring.StartCertFileWatcher(ctx, certDir, certReloader, logger)
	if err != nil {
		logger.Error(err, "failed to start certificate file watcher")
		return nil, err
	}
	if certWatcher != nil {
		stoppers = append(stoppers, certWatcher.Stop)
	}

	// GAP-11 (Issue #2285): audit every CA-cert hot-reload attempt.
	caWatcher, err := tlswiring.StartCAFileWatcher(ctx, logger, func(reloadErr error) {
		recordCAConfigReload(ctx, auditor, reloadErr)
	})
	if err != nil {
		logger.Error(err, "failed to start CA file watcher")
		return nil, err
	}
	if caWatcher != nil {
		stoppers = append(stoppers, caWatcher.Stop)
	}

	return func() {
		for _, stop := range stoppers {
			stop()
		}
	}, nil
}

// recordCAConfigReload emits apifrontend's existing config.reloaded/
// config.rejected audit events for a CA-cert hot-reload attempt (GAP-11,
// Issue #2285), reusing the #1450 policy-config watcher's event types and
// ApifrontendConfigReloadedPayload/ApifrontendConfigRejectedPayload schemas
// rather than adding new ones: ChangedKeys=["ca_cert"] on success, and a
// component-prefixed RejectionReason on failure. Best effort; never blocks
// or fails the reload itself. No-op when auditor is nil.
func recordCAConfigReload(ctx context.Context, auditor audit.Emitter, reloadErr error) {
	if auditor == nil {
		return
	}
	if reloadErr != nil {
		auditor.Emit(ctx, &audit.Event{
			Type: audit.EventConfigRejected,
			Detail: map[string]string{
				"rejection_reason": "ca_cert: " + reloadErr.Error(),
			},
		})
		return
	}
	auditor.Emit(ctx, &audit.Event{
		Type: audit.EventConfigReloaded,
		Detail: map[string]string{
			"changed_keys": "ca_cert",
		},
	})
}

func startServer(srv *http.Server, name string, logger logr.Logger) {
	logger.Info("server listening", "name", name, "addr", srv.Addr)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		logger.Error(err, "server error", "name", name)
		os.Exit(1)
	}
}

func startServerTLS(srv *http.Server, tlsEnabled bool, name string, logger logr.Logger) {
	if !tlsEnabled {
		startServer(srv, name, logger)
		return
	}
	logger.Info("server listening (TLS)", "name", name, "addr", srv.Addr)
	if err := srv.ListenAndServeTLS("", ""); err != nil && err != http.ErrServerClosed {
		logger.Error(err, "server TLS error", "name", name)
		os.Exit(1)
	}
}

func shutdownServer(ctx context.Context, srv *http.Server, name string, logger logr.Logger) {
	if err := srv.Shutdown(ctx); err != nil {
		logger.Error(err, "shutdown error", "name", name)
	}
}

func loadConfig(path string) (*config.Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			// CFG-02: Fail when config file is missing — prevent unsafe defaults in production.
			return nil, fmt.Errorf("config file not found at %s — explicit configuration required", path)
		}
		return nil, err
	}
	return config.Load(data)
}

// handlerDeps groups the shared dependencies consumed by both buildMCPHandler
// and buildA2AHandler. Constructed once in run() to avoid excessive positional
// parameters on the builder functions.
type handlerDeps struct {
	Cfg               *config.Config
	Backends          *backendDeps
	SessInfra         *sessionInfra
	MetricsReg        *metrics.Registry
	Authorizer        auth.ToolAuthorizer
	Auditor           audit.Emitter
	Logger            logr.Logger
	UserLimiter       *ratelimit.UserLimiter
	ActiveCtxRegistry *launcher.ActiveContextRegistry
}

// Build-time metadata set via -ldflags.

// bearerTokenTransport wraps an http.RoundTripper to inject an Authorization
// header with a bearer token read from a file (e.g. ServiceAccount token).
type bearerTokenTransport struct {
	base      http.RoundTripper
	tokenFile string
}

func (t *bearerTokenTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	token, err := os.ReadFile(t.tokenFile) //nolint:gosec // G304/G703 -- path from operator-controlled config
	if err != nil {
		return nil, fmt.Errorf("reading bearer token: %w", err)
	}
	r := req.Clone(req.Context())
	r.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(r)
}

// buildHealthMux constructs the health server mux with dependency-aware readyz.
// WIRE-01: /readyz must check depsReady, not just draining.
// #2275 (supersedes #1995): pprof handlers are gated on pprofEnabled and
// registered only on this internal health mux (never the
// externally-reachable API router), mirroring kubernautagent's
// cmd/kubernautagent/health.go pattern -- this adds zero new network
// exposure since the health port already carries /healthz and /readyz
// behind the same NetworkPolicy boundary.
func buildHealthMux(depsReady handler.ReadyChecker, draining *atomic.Bool, pprofEnabled bool) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, `{"status":"healthy"}`)
	})
	checker := depsReady
	if checker == nil {
		checker = func() bool { return true }
	}
	mux.Handle("/readyz", handler.ReadyzHandlerFunc(checker, draining))
	if pprofEnabled {
		mux.HandleFunc("/debug/pprof/", pprof.Index)
		mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
		mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
		mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
		mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	}
	return mux
}

// shutdownTimeout returns the configured drain timeout or a sensible default.
// WIRE-07: must honour cfg.Shutdown.DrainSeconds instead of hardcoded 15s.
func shutdownTimeout(cfg *config.Config) time.Duration {
	if cfg.Shutdown.DrainSeconds > 0 {
		return time.Duration(cfg.Shutdown.DrainSeconds) * time.Second
	}
	return 15 * time.Second
}

func buildSSETracker(cfg *config.Config, metricsReg *metrics.Registry) *streaming.ConnectionTracker {
	tracker := streaming.NewConnectionTracker(metricsReg.SSEActiveConnections, 5*time.Second)
	if cfg.Server.MaxSSEConnections > 0 {
		tracker.MaxConnections = cfg.Server.MaxSSEConnections
	}
	return tracker
}
