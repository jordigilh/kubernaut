/*
Copyright 2025 Jordi Gil.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/go-logr/logr"
	"go.uber.org/zap"
	"gopkg.in/yaml.v3"

	internalconfig "github.com/jordigilh/kubernaut/internal/config"
	"github.com/jordigilh/kubernaut/internal/version"
	"github.com/jordigilh/kubernaut/pkg/audit"
	"github.com/jordigilh/kubernaut/pkg/fleet"
	fleetclient "github.com/jordigilh/kubernaut/pkg/fleet/mcpclient"
	"github.com/jordigilh/kubernaut/pkg/fleet/readiness"
	"github.com/jordigilh/kubernaut/pkg/gateway"
	"github.com/jordigilh/kubernaut/pkg/gateway/adapters"
	"github.com/jordigilh/kubernaut/pkg/gateway/config"
	kubelog "github.com/jordigilh/kubernaut/pkg/log"
	sharedhealth "github.com/jordigilh/kubernaut/pkg/shared/health"
	"github.com/jordigilh/kubernaut/pkg/shared/hotreload"
	"github.com/jordigilh/kubernaut/pkg/shared/k8s/ownerchain"
	"github.com/jordigilh/kubernaut/pkg/shared/telemetry"
	sharedtls "github.com/jordigilh/kubernaut/pkg/shared/tls"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	ctrl "sigs.k8s.io/controller-runtime"
)

// loadGatewayConfig loads and validates the gateway ServerConfig (ADR-030:
// single --config flag, all functional config in YAML ConfigMap; secrets via
// env per LoadFromEnv), and reconfigures the logger at the config-driven log
// level (Issue #877). Exits the process on load or validation failure,
// matching main()'s original fail-fast behavior. logOutput receives the
// configured logger's lines; main passes nil (stderr), tests pass a buffer
// to assert what the production logger writes (Issue #2820).
func loadGatewayConfig(configPath string, bootstrapLogger logr.Logger, logOutput io.Writer) (*config.ServerConfig, logr.Logger, zap.AtomicLevel) {
	bootstrapLogger.Info("Starting Gateway Service",
		"version", version.Version,
		"gitCommit", version.GitCommit,
		"buildDate", version.BuildDate,
		"config_path", configPath)

	var serverCfg *config.ServerConfig
	if configPath != "" {
		var err error
		serverCfg, err = config.LoadFromFile(configPath)
		if err != nil {
			bootstrapLogger.Error(err, "Failed to load configuration",
				"config_path", configPath)
			os.Exit(1)
		}
		bootstrapLogger.Info("Configuration loaded successfully", "config_path", configPath)
	} else {
		bootstrapLogger.Info("No config file specified, using defaults")
		serverCfg = config.DefaultServerConfig()
	}

	// Issue #877: Apply config-driven log level
	atomicLevel := serverCfg.Logging.NewAtomicLevel()
	logger := kubelog.NewLoggerWithAtomicLevel(kubelog.Options{
		ServiceName: kubelog.ServiceGateway,
		Output:      logOutput,
	}, atomicLevel)
	ctrl.SetLogger(logger)
	logger.Info("Log level configured from config file", "log_level", serverCfg.Logging.Level)

	// Override configuration with environment variables (e.g., secrets only per ADR-030)
	serverCfg.LoadFromEnv()

	if err := serverCfg.Validate(); err != nil {
		logger.Error(err, "Invalid configuration")
		os.Exit(1)
	}

	logger.Info("Configuration validated",
		"listen_addr", serverCfg.Server.ListenAddr,
		"data_storage_url", serverCfg.DataStorage.URL)

	return serverCfg, logger, atomicLevel
}

// bootstrapAmbientCATrust injects the ambient CA trust bundle (Issue #2276)
// from the resolved config's TLSCAFile field. Extracted from run() so it is
// independently unit-testable, matching this package's existing pattern for
// other startup-wiring steps (loadGatewayConfig).
//
// Callers MUST invoke this immediately after config load, before
// telemetry.Bootstrap's OTel exporter (the first outbound TLS call this
// process makes) -- x509.SystemCertPool() is sync.Once-cached process-wide,
// so injecting after the first handshake has no effect (spike-verified,
// Issue #2276 preflight).
func bootstrapAmbientCATrust(logger logr.Logger, cfg *config.ServerConfig) error {
	return sharedtls.InjectAmbientCACerts(logger, cfg.TLSCAFile)
}

// bootstrapAmbientCATrustStep runs bootstrapAmbientCATrust and logs on
// failure, returning false so run() can abort with a single call.
// Extracted to keep run() under the funlen budget (Issue #2276/#2285 wiring).
// parseFlagsAndBootstrapLogger parses the --config flag (ADR-030) and
// bootstraps the logger at INFO for config loading, registering it with
// controller-runtime. Extracted from run() to keep it under the funlen
// budget after Issue #2276/#2285 wiring -- pure code motion, no behavior
// change.
func parseFlagsAndBootstrapLogger() (string, logr.Logger) {
	// ADR-030: Single --config flag; all functional config in YAML ConfigMap
	var configPath string
	flag.StringVar(&configPath, "config", config.DefaultConfigPath, "Path to YAML configuration file (optional, falls back to defaults)")
	flag.Parse()

	// Bootstrap logger at INFO for config loading
	bootstrapLevel := internalconfig.DefaultLoggingConfig().NewAtomicLevel()
	bootstrapLogger := kubelog.NewLoggerWithAtomicLevel(kubelog.Options{
		ServiceName: kubelog.ServiceGateway,
	}, bootstrapLevel)
	ctrl.SetLogger(bootstrapLogger)
	return configPath, bootstrapLogger
}

func bootstrapAmbientCATrustStep(logger logr.Logger, cfg *config.ServerConfig) bool {
	if err := bootstrapAmbientCATrust(logger, cfg); err != nil {
		logger.Error(err, "Failed to inject ambient CA trust")
		return false
	}
	return true
}

// startBootstrapHealthServer answers kubelet's startupProbe/livenessProbe
// truthfully (/healthz=200, /readyz=503) while registerAdapters' blocking
// wireFleetOwnerResolution -> mcpclient.NewResilient MCP Gateway connection
// is still in progress, instead of leaving addr unbound until it completes
// -- the exact "blocks before listening" shape DD-PLATFORM-009 already
// fixed once for FMC and explicitly anticipated recurring elsewhere.
// Confirmed live during #1755 DD-TEST-015 Fleet E2E re-validation: under
// Kind-cluster CPU contention from four services restarting
// simultaneously, Gateway's MCP Gateway connection attempts took ~40s
// each, spending startupProbe's failureThreshold budget against
// "connection refused" instead of an honest 503 for that whole window.
// Caller must pair this with stopBootstrapHealthServer once the blocking
// wiring completes, before srv.Start() binds the real health server on the
// same address.
func startBootstrapHealthServer(addr string, logger logr.Logger) *http.Server {
	srv := sharedhealth.NewBootstrapServer(addr)
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error(err, "bootstrap health server failed")
		}
	}()
	return srv
}

// stopBootstrapHealthServer hands off from the bootstrap health server
// (see startBootstrapHealthServer) to the real one, bound on the same
// address inside srv.Start(). Bounded 5s shutdown context, matching
// cmd/fleetmetadatacache/main.go's identical hand-off (DD-PLATFORM-009).
func stopBootstrapHealthServer(srv *http.Server, logger logr.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		logger.Error(err, "bootstrap health server shutdown failed")
	}
}

func main() {
	// gocritic:exitAfterDefer — run() returns an exit code instead of calling
	// os.Exit directly so deferred cleanup (kubelog.Sync, serverCancel,
	// fleetReadinessGate.Stop, stopHotReload, shutdownCancel) always runs.
	os.Exit(run())
}

func run() int {
	configPath, bootstrapLogger := parseFlagsAndBootstrapLogger()
	defer kubelog.Sync(bootstrapLogger)

	serverCfg, logger, atomicLevel := loadGatewayConfig(configPath, bootstrapLogger, nil)

	if !bootstrapAmbientCATrustStep(logger, serverCfg) {
		return 1
	}

	// GAP-14 / Issue #1519: OTel tracing bootstrap. Gateway is the trace root
	// for the whole system -- it's the entry point that receives the signal
	// and creates the RemediationRequest, so its span becomes the causal
	// origin every downstream service can link back to (see
	// pkg/gateway/processing/crd_creator.go). Endpoint (real collector) and
	// LogSink (span summaries via this logger, no collector needed) are
	// independent and opt-in; neither costs anything when left off.
	tracerShutdown, ok := telemetry.Bootstrap(context.Background(), telemetry.Config{
		ServiceName: "gateway",
		Endpoint:    serverCfg.Telemetry.Endpoint,
		TLS:         serverCfg.Telemetry.TLS,
		LogSink:     serverCfg.Telemetry.LogSink,
		Logger:      logger.WithName("otel"),
	})
	if !ok {
		return 1
	}
	defer tracerShutdown()

	// Create Gateway server
	srv, err := gateway.NewServer(serverCfg, logger.WithName("server"))
	if err != nil {
		logger.Error(err, "Failed to create Gateway server")
		return 1
	}

	// Server lifecycle context — created early so the discovery refresh loop
	// can be started before the HTTP server goroutine.
	serverCtx, serverCancel := context.WithCancel(context.Background())
	defer serverCancel()

	// DD-PLATFORM-009 follow-up -- see startBootstrapHealthServer's doc comment.
	bootstrapHealth := startBootstrapHealthServer(serverCfg.Server.HealthAddr, logger)

	// Issue #1029: Dynamic API resource registry — replaces static kindToGroup +
	// resourceCandidates + LabelFilter with fully dynamic discovery.
	apiRegistry, err := buildAPIRegistry(serverCtx, srv, logger)
	if err == nil {
		// #2592: the scope gate determines a Kind-only signal's GVK from the
		// same discovery snapshot the adapters use.
		srv.SetAPIResourceRegistry(apiRegistry)
	}
	if err != nil {
		logger.Error(err, "Failed to initialize API resource registry")
		return 1
	}

	// Register adapters (BR-GATEWAY-001, BR-GATEWAY-002) and optionally wire the
	// Fleet MCP Gateway for remote owner chain resolution (BR-INTEGRATION-065).
	fleetResilientClient, err := registerAdapters(serverCtx, srv, apiRegistry, serverCfg, logger)
	if err != nil {
		logger.Error(err, "Failed to register adapters")
		return 1
	}

	// #1553/#1985: fail closed on Fleet and DataStorage dependency
	// unreachability via /readyz (pod-wide). Must be wired before the HTTP
	// server starts accepting readiness probes.
	stopReadinessGates := wireReadinessGates(serverCtx, srv, fleetResilientClient, serverCfg, logger)
	defer stopReadinessGates()

	// DD-PLATFORM-009: hand off to the real health server bound below.
	stopBootstrapHealthServer(bootstrapHealth, logger)

	// Start server in goroutine
	errChan := make(chan error, 1)

	// Issue #748/#877/#756: TLS security profile + log-level and CA-cert hot-reload watchers.
	stopHotReload := wireHotReload(serverCtx, serverCfg, configPath, atomicLevel, srv, logger)
	defer stopHotReload()

	go func() {
		logger.Info("Gateway server starting", "address", serverCfg.Server.ListenAddr)
		if err := srv.Start(serverCtx); err != nil {
			errChan <- err
		}
	}()

	// Setup signal handling for graceful shutdown
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)

	// Wait for shutdown signal or server error
	select {
	case err := <-errChan:
		logger.Error(err, "Gateway server failed")
		return 1
	case sig := <-sigChan:
		logger.Info("Shutdown signal received", "signal", sig.String())
	}

	return gracefulShutdown(srv, fleetResilientClient, logger)
}

// gracefulShutdown closes the fleet MCP client (if wired, BR-INTEGRATION-054)
// and stops the Gateway HTTP server within a 30s timeout (DD-GATEWAY-012:
// Redis close removed -- Gateway is now Redis-free).
func gracefulShutdown(srv *gateway.Server, fleetResilientClient *fleetclient.ResilientClient, logger logr.Logger) int {
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer shutdownCancel()

	if fleetResilientClient != nil {
		logger.Info("Closing fleet MCP Gateway connection")
		if err := fleetResilientClient.Close(); err != nil {
			logger.Error(err, "Failed to close fleet MCP client gracefully")
		}
	}

	logger.Info("Initiating graceful shutdown...")
	if err := srv.Stop(shutdownCtx); err != nil {
		logger.Error(err, "Graceful shutdown failed")
		return 1
	}

	logger.Info("Gateway server shutdown complete")
	return 0
}

// buildAPIRegistry builds the dynamic API resource registry (Issue #1029)
// used for discovery-driven owner-chain resolution, and starts its
// background refresh loop. Extracted from main() (GO-ANTIPATTERN-AUDIT-2026-07-01
// Wave 0a) — pure code motion, no behavior change.
func buildAPIRegistry(ctx context.Context, srv *gateway.Server, logger logr.Logger) (*adapters.APIResourceRegistry, error) {
	kubeConfig, err := ctrl.GetConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to get kubernetes config for API discovery: %w", err)
	}
	k8sClientset, err := kubernetes.NewForConfig(kubeConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create kubernetes clientset for API discovery: %w", err)
	}
	dynClient, err := dynamic.NewForConfig(kubeConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create dynamic kubernetes client for existence checks: %w", err)
	}
	apiRegistry, err := adapters.NewAPIResourceRegistry(
		k8sClientset.Discovery(),
		adapters.WithRefreshInterval(5*time.Minute),
		adapters.WithCacheTTL(30*time.Second),
		adapters.WithDynamicClient(dynClient),
		adapters.WithRegistryLogger(logger.WithName("api-registry")),
		adapters.WithRefreshErrorCounter(srv.GetMetrics().DiscoveryRefreshErrorsTotal),
	)
	if err != nil {
		return nil, fmt.Errorf("dynamic resource discovery is unavailable; verify ServiceAccount RBAC for "+
			"system:discovery: %w", err)
	}
	apiRegistry.StartRefreshLoop(ctx)
	return apiRegistry, nil
}

// registerAdapters builds and registers the Prometheus and Kubernetes-Event
// signal adapters (BR-GATEWAY-001, BR-GATEWAY-002), including owner-chain
// resolution (BR-GATEWAY-004) and the optional Fleet MCP Gateway wiring for
// remote owner resolution (BR-INTEGRATION-065). Returns the Fleet resilient
// client (nil if Fleet isn't configured) so the caller can close it on
// shutdown. Extracted from main() (GO-ANTIPATTERN-AUDIT-2026-07-01 Wave 0a)
// — pure code motion, no behavior change.
func registerAdapters(
	ctx context.Context,
	srv *gateway.Server,
	apiRegistry *adapters.APIResourceRegistry,
	serverCfg *config.ServerConfig,
	logger logr.Logger,
) (*fleetclient.ResilientClient, error) {
	ownerResolver := ownerchain.NewK8sOwnerResolver(
		srv.GetCachedClient(),
		logger.WithName("owner-resolver"),
		ownerchain.WithFallbackReader(srv.GetAPIReader()),
		ownerchain.WithRegistry(apiRegistry),
	)

	// Prometheus AlertManager webhook adapter
	// Issue #63: alertname excluded from fingerprint; OwnerResolver resolves Pod→Deployment
	// Issue #1029: Dynamic API resource registry for multi-candidate scoring
	prometheusAdapter := adapters.NewPrometheusAdapter(ownerResolver, apiRegistry, logger)
	prometheusAdapter.SetOwnerResolutionMetric(srv.GetMetrics().OwnerResolutionTotal)
	prometheusAdapter.SetParseDroppedMetric(srv.GetMetrics().SignalsParseDroppedTotal)
	// #2863 (BR-SCOPE-002): reject prefilter-verified unmanaged alerts before
	// the owner-chain traversal — the gateway SA holds no kubernauts CRD read
	// (least privilege) and unmanaged chains terminate at the Kubernaut CR,
	// whose #2649 CRD-gate existence read would fail closed and poison the
	// whole AlertManager batch. nil checker = pre-#2863 behavior.
	prometheusAdapter.SetScopePrefilter(srv.ScopeChecker())

	// BR-INTEGRATION-065: Fleet MCP Gateway for remote owner chain resolution.
	// When mcpGatewayEndpoint is configured, GW constructs a ReaderFactory that
	// dispatches owner resolution to the remote cluster's K8s API via MCP.
	fleetResilientClient := wireFleetOwnerResolution(ctx, srv, prometheusAdapter, serverCfg, logger)

	if err := srv.RegisterAdapter(prometheusAdapter); err != nil {
		return fleetResilientClient, fmt.Errorf("failed to register prometheus adapter: %w", err)
	}

	// Kubernetes Event webhook adapter
	k8sEventAdapter := adapters.NewKubernetesEventAdapter(ownerResolver)
	k8sEventAdapter.SetLogger(logger)
	k8sEventAdapter.SetRegistry(apiRegistry)
	if err := srv.RegisterAdapter(k8sEventAdapter); err != nil {
		return fleetResilientClient, fmt.Errorf("failed to register k8s event adapter: %w", err)
	}

	logger.Info("Registered all adapters",
		"adapter_count", 2,
		"adapters", []string{"prometheus", "kubernetes-event"})

	return fleetResilientClient, nil
}

// wireFleetOwnerResolution wires the Fleet MCP Gateway for remote owner
// chain resolution (BR-INTEGRATION-065) when configured, setting the
// Prometheus adapter's ReaderFactory on success. Returns the resilient
// client (nil if Fleet isn't configured or the connection fails) so the
// caller can close it on shutdown.
func wireFleetOwnerResolution(
	ctx context.Context,
	srv *gateway.Server,
	prometheusAdapter *adapters.PrometheusAdapter,
	serverCfg *config.ServerConfig,
	logger logr.Logger,
) *fleetclient.ResilientClient {
	if !serverCfg.Fleet.Enabled || serverCfg.Fleet.MCPGatewayEndpoint == "" {
		return nil
	}

	logger.Info("Fleet MCP Gateway configured for remote owner chain resolution",
		"endpoint", serverCfg.Fleet.MCPGatewayEndpoint,
		"oauth2Enabled", serverCfg.Fleet.OAuth2.Enabled)

	connectCfg := fleetclient.ConnectConfig{
		Endpoint:            serverCfg.Fleet.MCPGatewayEndpoint,
		MCPGatewayTLSCAFile: serverCfg.Fleet.MCPGatewayTLSCAFile,
		OAuth2:              serverCfg.Fleet.OAuth2,
		Resilience:          serverCfg.Fleet.Resilience,
		CredentialsBasePath: fleetOAuth2CredentialsBasePath(serverCfg),
	}
	fleetResilientClient, fleetErr := fleetclient.Connect(ctx, connectCfg, logger.WithName("fleet-client")) //nolint:contextcheck // Connect's internal reload/backoff loops are intentionally independent of any single request context
	if fleetErr != nil {
		// #1553/#2315: keep the (disconnected) client instead of discarding
		// it -- wireFleetReadinessGate attaches an MCPClientProber to it so
		// the periodic readiness probe keeps retrying and /readyz
		// correctly fails closed until the Gateway becomes reachable. The
		// reader factory below is still wired from a SessionProvider, so
		// remote owner resolution self-heals automatically once
		// fleetResilientClient reconnects in the background, instead of
		// staying disabled until a pod restart.
		logger.Error(fleetErr, "Fleet MCP Gateway connection failed at startup; readiness will report "+
			"NotReady and keep retrying in the background; remote owner resolution will become available "+
			"automatically once the connection is established (self-healing, issue #2315)",
			"endpoint", serverCfg.Fleet.MCPGatewayEndpoint)
	} else {
		logger.Info("Fleet MCP Gateway connected, remote owner chain resolution enabled",
			"endpoint", serverCfg.Fleet.MCPGatewayEndpoint)
	}

	readerFactory := fleetclient.NewMCPReaderFactoryWithProvider(srv.GetCachedClient(), fleetResilientClient.SessionProvider(), fleetResilientClient.Reconnect)
	prometheusAdapter.SetReaderFactory(readerFactory)
	return fleetResilientClient
}

// fleetOAuth2CredentialsBasePath returns the on-disk directory GW's fleet
// OAuth2 client-id/client-secret files are mounted at, matching the
// previous buildFleetOAuth2Option's basePath derivation.
func fleetOAuth2CredentialsBasePath(serverCfg *config.ServerConfig) string {
	if serverCfg.Fleet.OAuth2.CredentialsSecretRef != "" {
		return "/etc/gateway/" + serverCfg.Fleet.OAuth2.CredentialsSecretRef
	}
	return "/etc/gateway/fleet-oauth2"
}

// fleetReadinessProbeInterval controls how often the Fleet readiness gate
// re-probes its dependencies once started. Independent of any single
// prober's own internal retry/backoff bound (see readiness.DefaultProbeTimeout).
const fleetReadinessProbeInterval = 15 * time.Second

// wireFleetReadinessGate builds and starts the Fleet dependency readiness
// gate (#1553, ADR-068, BR-INTEGRATION-065): once Fleet is enabled, GW's
// pod-wide /readyz must fail closed when the MCP Gateway or the
// scope-check backend becomes unreachable, instead of the previous
// fail-open behavior of only logging an error. Returns nil when Fleet is
// disabled, in which case readinessHandler skips the fleet check entirely
// (fleet was never part of the readiness contract when disabled). Wires
// the gate onto srv and starts its background probe loop; callers must
// Stop() it on shutdown.
func wireFleetReadinessGate(
	ctx context.Context,
	srv *gateway.Server,
	fleetResilientClient *fleetclient.ResilientClient,
	serverCfg *config.ServerConfig,
	logger logr.Logger,
) *readiness.Gate {
	if !serverCfg.Fleet.Enabled {
		return nil
	}

	var probers []readiness.Prober
	if fleetResilientClient != nil {
		probers = append(probers, &readiness.MCPClientProber{Client: fleetResilientClient})
	}
	if fed, ok := srv.ScopeChecker().(*fleet.FederatedScopeChecker); ok {
		if pinger, ok := fed.Remote().(readiness.Pinger); ok {
			probers = append(probers, &readiness.ScopeCheckerProber{Pinger: pinger})
		}
	}

	if len(probers) == 0 {
		logger.Info("Fleet is enabled but no readiness probers could be constructed " +
			"(no MCP Gateway client and no federated scope-checker backend); readiness gate skipped")
		return nil
	}

	gate := readiness.NewGate(fleetReadinessProbeInterval, logger.WithName("fleet-readiness"), probers...)
	gate.Start(ctx)
	srv.SetFleetReadinessGate(gate)
	logger.Info("Fleet readiness gate started", "prober_count", len(probers), "ready", gate.Ready())
	return gate
}

// wireDataStorageReadinessGate builds and starts the DataStorage
// dependency readiness gate (#1985, BR-AUDIT-005 v2.0): GW's pod-wide
// /readyz must fail closed when DataStorage is unreachable, closing the
// audit-loss window where a pod accepts traffic (and generates audit
// events, DD-AUDIT-003) before DataStorage is confirmed reachable.
// Unlike wireFleetReadinessGate, this is unconditional -- always wired,
// never nil -- since every service writes audit. Wires the gate onto srv;
// callers must Stop() it on shutdown. Delegates gate construction to
// audit.NewReadinessGate (REFACTOR, shared across all 10 services).
func wireDataStorageReadinessGate(
	ctx context.Context,
	srv *gateway.Server,
	serverCfg *config.ServerConfig,
	logger logr.Logger,
) *readiness.Gate {
	gate := audit.NewReadinessGate(ctx, serverCfg.DataStorage.HealthURL, logger)
	srv.SetDataStorageReadinessGate(gate)
	return gate
}

// wireReadinessGates wires the Fleet dependency readiness gate (#1553 /
// ADR-068 / BR-INTEGRATION-065, conditional on Fleet being enabled) and the
// DataStorage readiness gate (#1985 / BR-AUDIT-005, unconditional -- every
// service writes audit) and returns a single stop function for both.
// Extracted from run() to keep it under the funlen limit -- pure code
// motion, no behavior change.
func wireReadinessGates(
	ctx context.Context,
	srv *gateway.Server,
	fleetResilientClient *fleetclient.ResilientClient,
	serverCfg *config.ServerConfig,
	logger logr.Logger,
) func() {
	fleetReadinessGate := wireFleetReadinessGate(ctx, srv, fleetResilientClient, serverCfg, logger)
	dataStorageReadinessGate := wireDataStorageReadinessGate(ctx, srv, serverCfg, logger)
	return func() {
		if fleetReadinessGate != nil {
			fleetReadinessGate.Stop()
		}
		dataStorageReadinessGate.Stop()
	}
}

// startLogLevelWatcher starts the config-file log-level hot-reload watcher
// (Issue #877) when a configPath is set. Returns the watcher's stop function
// and true on success; ok is false when no watcher was started (no
// configPath, or the watcher failed to create/start).
func startLogLevelWatcher(
	ctx context.Context,
	configPath string,
	atomicLevel zap.AtomicLevel,
	srv *gateway.Server,
	logger logr.Logger,
) (stop func(), ok bool) {
	if configPath == "" {
		return nil, false
	}

	logLevelWatcher, watchErr := hotreload.NewFileWatcher(
		configPath,
		func(newContent string) error {
			var partial struct {
				Logging internalconfig.LoggingConfig `yaml:"logging"`
			}
			reloadErr := func() error {
				if err := yaml.Unmarshal([]byte(newContent), &partial); err != nil {
					return fmt.Errorf("failed to parse config for log level reload: %w", err)
				}
				return internalconfig.ParseAndSetLevel(atomicLevel, partial.Logging.Level)
			}()
			// GAP-11 (Issue #1505): audit every log-level hot-reload attempt,
			// success or rejection (SOC2 CC7.2 change management).
			srv.EmitConfigReloadAudit(ctx, "log_level", reloadErr)
			return reloadErr
		},
		logger.WithName("log-level-watcher"),
	)
	if watchErr != nil {
		logger.Error(watchErr, "Failed to create log level file watcher")
		return nil, false
	}

	if err := logLevelWatcher.Start(ctx); err != nil {
		logger.Info("Log level file watcher failed to start", "error", err)
		return nil, false
	}

	logger.Info("Log level hot-reload watcher started", "path", configPath)
	return logLevelWatcher.Stop, true
}

// wireHotReload sets the initial TLS security profile and starts the
// log-level and CA-cert hot-reload file watchers (Issues #748, #877, #756).
// Returns a combined stop function the caller should defer. Exits the
// process on an invalid TLS profile or CA-watcher startup failure, matching
// main()'s original fail-fast behavior. Extracted from main()
// (GO-ANTIPATTERN-AUDIT-2026-07-01 Wave 0a) — pure code motion, no behavior
// change.
func wireHotReload(
	ctx context.Context,
	serverCfg *config.ServerConfig,
	configPath string,
	atomicLevel zap.AtomicLevel,
	srv *gateway.Server,
	logger logr.Logger,
) func() {
	// Issue #748: Load OCP TLS security profile from config before any TLS setup
	if err := sharedtls.SetDefaultSecurityProfileFromConfig(serverCfg.TLSProfile); err != nil {
		logger.Error(err, "Invalid TLS security profile in config — refusing to start with wrong TLS posture")
		os.Exit(1)
	} else if serverCfg.TLSProfile != "" {
		logger.Info("TLS security profile active", "profile", serverCfg.TLSProfile)
	}

	stopFns := make([]func(), 0, 2)

	// Issue #877: Log level hot-reload via FileWatcher
	if stop, ok := startLogLevelWatcher(ctx, configPath, atomicLevel, srv, logger); ok {
		stopFns = append(stopFns, stop)
	}

	// Issue #756: Start CA file watcher for client-side TLS hot-reload
	// GAP-11 (Issue #1505): audit every CA-cert hot-reload attempt.
	caWatcher, caWatchErr := sharedtls.StartCAFileWatcher(ctx, logger, func(reloadErr error) {
		srv.EmitConfigReloadAudit(ctx, "ca_cert", reloadErr)
	})
	if caWatchErr != nil {
		logger.Error(caWatchErr, "Failed to start CA file watcher")
		os.Exit(1)
	}
	if caWatcher != nil {
		stopFns = append(stopFns, caWatcher.Stop)
	}

	return func() {
		for _, stop := range stopFns {
			stop()
		}
	}
}
