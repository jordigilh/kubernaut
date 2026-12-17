/*
Copyright 2026 Jordi Gil.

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

// FMC: Fleet Metadata Cache service.
// Writes: Polls remote clusters via MCP Gateway for resources labeled kubernaut.ai/managed=true
// and writes their metadata to Valkey.
// Reads: Serves an HTTP API for federated scope checking (ADR-068), so GW/RO
// query FMC instead of connecting to Valkey directly.
package main

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	chimiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/go-logr/logr"
	"github.com/go-logr/zapr"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/jordigilh/kubernaut/internal/version"

	"github.com/jordigilh/kubernaut/pkg/fleet/fmc"
	fmcconfig "github.com/jordigilh/kubernaut/pkg/fleet/fmc/config"
	"github.com/jordigilh/kubernaut/pkg/fleet/mcpclient"
	"github.com/jordigilh/kubernaut/pkg/fleet/readiness"
	"github.com/jordigilh/kubernaut/pkg/fleet/registry"

	"github.com/jordigilh/kubernaut/pkg/fleet/scopecache"
	kubelog "github.com/jordigilh/kubernaut/pkg/log"
	"github.com/jordigilh/kubernaut/pkg/shared/auth"
	sharedhealth "github.com/jordigilh/kubernaut/pkg/shared/health"
	"github.com/jordigilh/kubernaut/pkg/shared/hotreload"
	"github.com/jordigilh/kubernaut/pkg/shared/scope"
	sharedtls "github.com/jordigilh/kubernaut/pkg/shared/tls"
)

// fmcDeps bundles the external clients and background components wired at
// FMC startup: the resilient MCP Gateway client, the Valkey read/write
// clients, the cluster registry, and the metadata syncer.
type fmcDeps struct {
	reg               *prometheus.Registry
	metrics           *fmc.Metrics
	mcpClient         *mcpclient.ResilientClient
	mcpReadiness      *readiness.Gate
	writer            *fmc.ValkeyWriter
	cacheReader       *scopecache.ValkeyCacheReader
	statusStore       *scopecache.ValkeyStatusStore
	lease             scopecache.LeaseCoordinator
	readiness         *scopecache.FMCReadinessSnapshot
	clusterRegistry   registry.ClusterRegistry
	registrationGuard registry.CurrentRegistrationGuard
	syncer            *fmc.Syncer

	// sourceKind records which inventory collector this deployment runs
	// (DD-FLEET-017 D4.1a rule 2), fixed at wiring time from the validated
	// config. It scopes the MCP protocol readiness gate: an ACM-selected
	// deployment's membership comes from the registration CRs and its
	// collector never calls MCP, so an MCP gateway outage must not block
	// its readiness (IT-FMC-SRC-2661-006).
	sourceKind fmcconfig.Source

	// Issue #1993 (ADR-068 gap closure, IA-2/AC-3): TokenReview/SAR auth for
	// the GW/RO -> FMC scope-check API. k8sClientset backs auth.NewK8sAuthenticator
	// / auth.NewK8sAuthorizer; releaseNamespace is the SAR target namespace
	// (where the fleetmetadatacache-service Service lives).
	k8sClientset     kubernetes.Interface
	releaseNamespace string
}

// close releases the resources held by deps, in reverse dependency order.
func (d *fmcDeps) close() {
	if d.mcpReadiness != nil {
		d.mcpReadiness.Stop()
	}
	if d.clusterRegistry != nil {
		d.clusterRegistry.Stop()
	}
	if d.cacheReader != nil {
		_ = d.cacheReader.Close()
	}
	if d.writer != nil {
		_ = d.writer.Close()
	}
	if d.statusStore != nil {
		_ = d.statusStore.Close()
	}
	if d.mcpClient != nil {
		_ = d.mcpClient.Close()
	}
}

func (d *fmcDeps) Ready() bool {
	if d == nil || d.clusterRegistry == nil || d.readiness == nil {
		return false
	}
	if snapshotter, ok := d.clusterRegistry.(registry.RegistrySnapshotter); ok {
		if err := d.readiness.ReconcileRegistry(snapshotter.SnapshotAll()); err != nil {
			return false
		}
	} else {
		return false
	}
	global := d.readiness.View().Global
	// DD-FLEET-017 D1/D4.1a: the MCP protocol gate applies only when the MCP
	// collector is the selected source. An ACM-selected deployment's
	// membership comes from the registration CRs watched through the
	// Kubernetes API, and its collector never calls MCP, so an MCP gateway
	// outage must not block ACM inventory readiness (IT-FMC-SRC-2661-006).
	// For ACM the field is set true here — it records "initial collection
	// cycle prerequisite met", and with ACM there is no protocol
	// prerequisite; the cold-start state (zero registrations: nothing ever
	// runs a cycle, and the syncer's publishGlobal is never reached) has no
	// other writer.
	if d.sourceKind == fmcconfig.SourceACM {
		global.MCPInitialSync = true
	} else if d.mcpReadiness != nil {
		global.MCPInitialSync = d.mcpReadiness.Ready()
	}
	if d.clusterRegistry != nil {
		global.RegistryInitialSync = d.clusterRegistry.Ready()
		global.RegistryWatchHealthy = d.clusterRegistry.Ready()
	}
	if d.statusStore != nil {
		global.ScriptReady = d.statusStore.ScriptReady()
		global.ValkeyReady = true
	}
	if err := d.readiness.PublishGlobal(global); err != nil {
		return false
	}
	ready, err := d.readiness.ServiceReady()
	if err != nil || !ready {
		return false
	}
	return d.syncer == nil || d.syncer.Ready()
}

// wireFMCDependencies connects to the MCP Gateway (with reloadable OAuth2
// transport), the Kubernetes API (for the dynamic client used by the
// cluster registry), and Valkey (read/write), then constructs and starts
// the cluster registry and metadata syncer. The current singleton deployment
// uses a process-local writer coordinator, so Kubernetes Lease RBAC is not
// required. MCP connectivity failures are retained as a disconnected client
// so readiness and reconnect can recover.
// buildValkeyTLSConfig constructs the *tls.Config for FMC's Valkey client
// connection (DD-PLATFORM-006 Decision Area 13 follow-up, round-16 RCA): the
// chart's own Valkey is TLS-only (Decision Area 8), and unlike the
// APIFrontend replay cache, FMC's Valkey dependency has no fail-open
// fallback -- so a misconfigured TLS setup must fail fast at startup rather
// than surface as an opaque connection error later. Returns nil (plaintext)
// when TLS is disabled.
func buildValkeyTLSConfig(tlsCfg fmcconfig.ValkeyTLSConfig, logger logr.Logger) *tls.Config {
	if !tlsCfg.Enabled {
		return nil
	}
	valkeyTLSConfig, err := sharedtls.BuildTLSConfig(tlsCfg.CAFile, sharedtls.WithClientCert(tlsCfg.CertFile, tlsCfg.KeyFile))
	if err != nil {
		logger.Error(err, "Failed to configure Valkey TLS")
		os.Exit(1)
	}
	return valkeyTLSConfig
}

// buildFMCK8sClients constructs the dynamic client (for the cluster
// registry) and typed clientset (for the #1993 TokenReview/SAR auth
// middleware), tuned for the concurrency the scope-check API path needs, and
// resolves the release namespace (the SAR target namespace for the
// fleetmetadatacache-service Service). Exits the process on failure,
// matching wireFMCDependencies' fail-fast behavior.
func buildFMCK8sClients(logger logr.Logger) (dynamic.Interface, kubernetes.Interface, string) {
	k8sCfg, err := ctrl.GetConfig()
	if err != nil {
		logger.Error(err, "Failed to get Kubernetes config")
		os.Exit(1)
	}

	// Issue #1993: tune for TokenReview/SAR concurrency on the scope-check
	// API path, mirroring cmd/datastorage/main.go:409-418. A spike measured
	// during this issue's planning found client-go's raw QPS=5/Burst=10
	// default (not TokenReview/SAR itself) responsible for multi-second
	// waits under concurrent load; this also benefits dynClient below.
	k8sCfg.Timeout = 30 * time.Second
	k8sCfg.QPS = 1000.0
	k8sCfg.Burst = 2000

	// DD-FLEET-015: LIST/establishment are bounded by the registry owner.
	// An HTTP client-wide 30s timeout would also truncate established WATCHes.
	watchCfg := rest.CopyConfig(k8sCfg)
	watchCfg.Timeout = 0
	dynClient, err := dynamic.NewForConfig(watchCfg)
	if err != nil {
		logger.Error(err, "Failed to create dynamic Kubernetes client")
		os.Exit(1)
	}

	k8sClientset, err := kubernetes.NewForConfig(k8sCfg)
	if err != nil {
		logger.Error(err, "Failed to create Kubernetes clientset for auth middleware")
		os.Exit(1)
	}

	releaseNamespace, err := scope.GetControllerNamespace()
	if err != nil {
		logger.Error(err, "Failed to determine release namespace for auth middleware")
		os.Exit(1)
	}

	return dynClient, k8sClientset, releaseNamespace
}

func buildFMCMCPDependencies(ctx context.Context, cfg *fmcconfig.ServiceConfig, logger logr.Logger) (*mcpclient.ResilientClient, *readiness.Gate) {
	reloadCfg := mcpclient.ReloadableOAuth2Config{
		TokenURL:         cfg.OAuth2.TokenURL,
		ClientIDPath:     cfg.OAuth2.CredentialsDir + "/client-id",
		ClientSecretPath: cfg.OAuth2.CredentialsDir + "/client-secret",
		Scopes:           cfg.OAuth2.Scopes,
		TokenTimeout:     cfg.OAuth2.TokenTimeout,
		TlsCaFile:        cfg.OAuth2.TlsCaFile,
	}
	opts := []mcpclient.Option{
		mcpclient.WithMCPGatewayTLSCAFile(cfg.MCPGateway.TLSCAFile, logger),
		mcpclient.WithReloadableOAuth2Transport(reloadCfg, logger), //nolint:contextcheck // OAuth2 token source refresh runs as a background reload, independent of any single request
	}
	logger.Info("OAuth2 authentication configured for MCP Gateway",
		"tokenURL", cfg.OAuth2.TokenURL,
		"credentialsDir", cfg.OAuth2.CredentialsDir)

	resilienceCfg := mcpclient.ResilienceConfigFromFleet(cfg.MCPGateway.Resilience)
	mcpClient, err := mcpclient.NewResilient(ctx, cfg.MCPGateway.Endpoint, resilienceCfg, logger, opts...)
	if err != nil {
		logger.Error(err, "Failed to connect to MCP Gateway; retaining disconnected client for readiness recovery")
	}
	return mcpClient, readiness.NewGate(
		5*time.Second,
		logger,
		&readiness.MCPClientProber{Client: mcpClient, Timeout: resilienceCfg.ConnectTimeout},
	)
}

func buildFMCValkeyDependencies(ctx context.Context, cfg *fmcconfig.ServiceConfig, logger logr.Logger) (*fmc.ValkeyWriter, *scopecache.ValkeyCacheReader, *scopecache.ValkeyStatusStore) {
	valkeyTLSConfig := buildValkeyTLSConfig(cfg.Valkey.TLS, logger)
	writer := fmc.NewValkeyWriter(cfg.Valkey.Addr, fmc.WithTLSConfig(valkeyTLSConfig))
	cacheReader := scopecache.NewValkeyCacheReader(cfg.Valkey.Addr, scopecache.WithTLSConfig(valkeyTLSConfig))
	statusStore, err := scopecache.NewValkeyStatusStoreAt(cfg.Valkey.Addr, func(options *redis.Options) {
		options.TLSConfig = valkeyTLSConfig
	})
	if err != nil {
		logger.Error(err, "Failed to create FMC Valkey status store")
		os.Exit(1)
	}
	if err := statusStore.LoadScript(ctx); err != nil {
		logger.Error(err, "Failed to load FMC Valkey atomic script")
		os.Exit(1)
	}
	return writer, cacheReader, statusStore
}

func buildFMCRegistryDependencies(
	ctx context.Context,
	cfg *fmcconfig.ServiceConfig,
	dynClient dynamic.Interface,
	reg *prometheus.Registry,
	statusStore *scopecache.ValkeyStatusStore,
	logger logr.Logger,
) (registry.ClusterRegistry, registry.CurrentRegistrationGuard, *scopecache.FMCReadinessSnapshot, error) {
	clusterRegistry, err := registry.NewClusterRegistry(registry.MCPGatewayType(cfg.MCPGateway.GatewayType), dynClient, registry.RegistryConfig{
		Namespace: cfg.MCPGateway.Namespace,
	}, registry.NewMetricsWithRegistry(reg), logger)
	if err != nil {
		logger.Error(err, "Failed to create cluster registry", "gatewayType", cfg.MCPGateway.GatewayType)
		return nil, nil, nil, fmt.Errorf("create cluster registry: %w", err)
	}
	registrationGuard, ok := clusterRegistry.(registry.CurrentRegistrationGuard)
	if !ok {
		clusterRegistry.Stop()
		return nil, nil, nil, fmt.Errorf("cluster registry does not provide registration guard")
	}
	if err := clusterRegistry.Start(ctx); err != nil {
		logger.Error(err, "Failed to start cluster registry")
		clusterRegistry.Stop()
		return nil, nil, nil, fmt.Errorf("start cluster registry: %w", err)
	}
	readinessSnapshot, err := scopecache.NewFMCReadinessSnapshot(scopecache.LeasePolicyProcessWideRequired)
	if err != nil {
		logger.Error(err, "Failed to create FMC readiness snapshot")
		clusterRegistry.Stop()
		return nil, nil, nil, err
	}
	if err := readinessSnapshot.PublishGlobal(scopecache.FMCGlobalReadiness{
		RegistryInitialSync:      clusterRegistry.Ready(),
		RegistryWatchHealthy:     clusterRegistry.Ready(),
		RegisteredPartitionCount: len(clusterRegistry.List()),
		ScriptReady:              statusStore.ScriptReady(),
		ValkeyReady:              true,
		LeasePolicy:              scopecache.LeasePolicyProcessWideRequired,
		Lease: scopecache.LeaseView{
			Policy: scopecache.LeasePolicyProcessWideRequired,
		},
	}); err != nil {
		logger.Error(err, "Failed to initialize FMC readiness snapshot")
		clusterRegistry.Stop()
		return nil, nil, nil, err
	}
	return clusterRegistry, registrationGuard, readinessSnapshot, nil
}

func buildFMCWriterCoordinator() scopecache.LeaseCoordinator {
	return scopecache.NewProcessWriterCoordinator()
}

func buildFMCSyncerDependencies(deps *fmcDeps) fmc.Dependencies {
	return fmc.Dependencies{
		Registry:    deps.clusterRegistry,
		Readers:     nil,
		Writer:      deps.writer,
		StatusStore: deps.statusStore,
		Lease:       deps.lease,
		Readiness:   deps.readiness,
	}
}

func buildFMCSyncer(cfg *fmcconfig.ServiceConfig, deps *fmcDeps, logger logr.Logger) (*fmc.Syncer, error) {
	syncerConfig := fmc.Config{
		SyncInterval:       cfg.Sync.Interval,
		KeyTTL:             cfg.Sync.KeyTTL,
		ResourceKinds:      cfg.Sync.ResourceKinds,
		WaitForBrokerReady: cfg.Sync.WaitForBrokerReady,
	}
	// DD-FLEET-017 D4.1a rule 2: source selection is per deployment and is
	// decided here, once, from the validated config. The collectors are
	// interchangeable behind observation.ObservedReader, so the sync cycle
	// does not branch on the source.
	var factory fmc.ObservedReaderFactory
	switch cfg.SourceKind() {
	case fmcconfig.SourceACM:
		acmSource, err := buildACMSource(cfg)
		if err != nil {
			return nil, err
		}
		factory = acmSource
	case fmcconfig.SourceMCP:
		factory = buildMCPReaderFactory(deps)
	default:
		return nil, fmt.Errorf("unsupported fleet inventory source %q", cfg.SourceKind())
	}
	syncerDeps := buildFMCSyncerDependencies(deps)
	syncerDeps.Readers = factory
	return fmc.NewSyncer(syncerDeps, syncerConfig, logger, deps.metrics), nil
}

// buildMCPReaderFactory is the GitOps/default collector: one MCP client reader
// per registered cluster.
func buildMCPReaderFactory(deps *fmcDeps) fmc.ObservedReaderFactory {
	sessionProvider := deps.mcpClient.SessionProvider()
	return fmc.ObservedReaderFactoryFunc(func(_ context.Context, cluster registry.ClusterInfo) (mcpclient.ObservedReader, error) {
		// WithReconnect: SessionProvider() alone only re-reads whatever session
		// mcpClient currently holds; it cannot repair a session that died from a
		// protocol-level error during a startup race with broker config reload.
		opts := []mcpclient.Option{mcpclient.WithReconnect(deps.mcpClient.Reconnect)}
		if cluster.ToolPrefix != "" {
			opts = append(opts, mcpclient.WithToolPrefix(cluster.ToolPrefix))
		}
		return mcpclient.NewFromSessionProvider(sessionProvider, cluster.ID, opts...), nil
	})
}

// buildACMSource is the ACM Search collector (DD-FLEET-017 D4). Construction
// fails closed: an unreadable token or CA file stops FMC at startup rather than
// letting the first sync discover it.
func buildACMSource(cfg *fmcconfig.ServiceConfig) (*fmc.ACMSource, error) {
	acmConfig := cfg.Sources.ACM
	if acmConfig == nil {
		return nil, fmt.Errorf("fleet inventory source acm is selected but sources.acm is empty")
	}
	kinds, err := fmc.KindGVKs(cfg.Sync.ResourceKinds)
	if err != nil {
		return nil, fmt.Errorf("resolve ACM source kinds: %w", err)
	}
	search, err := fmc.NewACMHTTPSearch(acmConfig.Endpoint, acmConfig.TokenPath, acmConfig.CAFile, 0)
	if err != nil {
		return nil, fmt.Errorf("build ACM search client: %w", err)
	}
	return fmc.NewACMSource(fmc.ACMSourceConfig{Search: search, Kinds: kinds})
}

func wireFMCDependencies(ctx context.Context, cfg *fmcconfig.ServiceConfig, logger logr.Logger) (*fmcDeps, error) {
	reg := prometheus.NewRegistry()
	metrics := fmc.NewMetrics(reg)
	mcpClient, mcpReadiness := buildFMCMCPDependencies(ctx, cfg, logger)
	dynClient, k8sClientset, releaseNamespace := buildFMCK8sClients(logger)
	writer, cacheReader, statusStore := buildFMCValkeyDependencies(ctx, cfg, logger)
	writerCoordinator := buildFMCWriterCoordinator()

	deps := &fmcDeps{
		reg:              reg,
		metrics:          metrics,
		mcpClient:        mcpClient,
		mcpReadiness:     mcpReadiness,
		sourceKind:       cfg.SourceKind(),
		writer:           writer,
		cacheReader:      cacheReader,
		statusStore:      statusStore,
		lease:            writerCoordinator,
		k8sClientset:     k8sClientset,
		releaseNamespace: releaseNamespace,
	}
	clusterRegistry, registrationGuard, readinessSnapshot, err := buildFMCRegistryDependencies(ctx, cfg, dynClient, reg, statusStore, logger)
	if err != nil {
		deps.close()
		return nil, err
	}
	deps.clusterRegistry, deps.registrationGuard, deps.readiness = clusterRegistry, registrationGuard, readinessSnapshot
	syncer, err := buildFMCSyncer(cfg, deps, logger)
	if err != nil {
		// Return the error so main's dependency-wiring choreography runs
		// (bootstrap health server shutdown, "Failed to construct FMC
		// dependencies", exit code 1). An os.Exit here would skip both
		// (IT-FMC-SRC-2661-005).
		deps.close()
		return nil, fmt.Errorf("build FMC sync source: %w", err)
	}
	deps.syncer = syncer
	return deps, nil
}

// fmcServers bundles the federated scope-checking API server (ADR-068), the
// dedicated health-probe server (Issue #753), and the Prometheus metrics
// server, plus the readiness flag backing the /readyz handler's liveness
// signal and the optional TLS cert reloader for the API server (Issue #493).
type fmcServers struct {
	api          *http.Server
	health       *http.Server
	metrics      *http.Server
	certReloader *sharedtls.CertReloader
	tlsCertDir   string
}

// livenessHandler is FMC's liveness probe: a fixed 200 OK with no backend
// dependency check. Registered exclusively on the dedicated health mux
// (plain HTTP, kubelet-only) -- DD-FLEET-004: it is never registered on the
// API mux. Unlike /healthz, /readyz IS deliberately registered a second
// time on the API mux (see buildFMCServers below) -- DD-PLATFORM-010,
// Issue #2169 -- as the unauthenticated target for fmc.HTTPClient.Ping(),
// GW/RO's fail-closed readiness gate probe (Issue #1553/ADR-068).
func livenessHandler(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}

// buildFMCServers constructs the federated scope-checking API server
// (ADR-068, Issue #493 conditional TLS), the dedicated health-probe server
// (Issue #753), and the Prometheus metrics server from cfg and deps. The
// shared readiness snapshot backs both /readyz registrations.
func buildFMCServers(cfg *fmcconfig.ServiceConfig, deps *fmcDeps, logger logr.Logger) *fmcServers {
	scopeClient, err := scopecache.NewClientWithStatusStore(deps.statusStore, deps.registrationGuard, deps.readiness)
	if err != nil {
		logger.Error(err, "Failed to create FMC scope cache client")
		os.Exit(1)
	}
	// DD-FLEET-017 D2.1 / Test Plan wiring row 1: FMC serves the bounded
	// managed-resource inventory projection over the same proven cache the
	// scope lane reads, on the same authenticated mux. Without this the
	// /api/v1/inventory/managed-resources client has no server (gap G1).
	inventoryReader, err := fmc.NewInventoryReader(deps.statusStore, deps.registrationGuard, deps.readiness, fmc.InventoryReaderConfig{})
	if err != nil {
		logger.Error(err, "Failed to create FMC inventory page reader")
		os.Exit(1)
	}
	apiHandler := fmc.NewHandlerWithInventory(scopeClient, deps.clusterRegistry, inventoryReader, logger)
	apiMux := http.NewServeMux()
	apiHandler.RegisterRoutes(apiMux)

	// Issue #1993 (ADR-068 gap closure, IA-2/AC-3): every GW/RO -> FMC
	// scope-check/clusters request must carry a valid ServiceAccount bearer
	// token (TokenReview) and be authorized (SAR) against this Service --
	// mirrors DataStorage's own inbound-auth precedent (DD-AUTH-014).
	// /healthz is unaffected: DD-FLEET-004 already serves it exclusively on
	// the separate health port, never on apiMux.
	authenticator := auth.NewK8sAuthenticator(deps.k8sClientset)
	authorizer := auth.NewK8sAuthorizer(deps.k8sClientset)
	authMiddleware := auth.NewMiddleware(authenticator, authorizer, auth.MiddlewareConfig{
		Namespace:    deps.releaseNamespace,
		Resource:     "services",
		ResourceName: "fleetmetadatacache-service",
		Verb:         "get",
		// Issue #2694 (BR-SECURITY-016, FedRAMP AU-2): security_event
		// records bypass the host logger's zap sampling (FMC's host is
		// zapr around zap.NewProduction, which samples 100/100) and level
		// gate.
		SecurityEventLogger: kubelog.NewSecurityEventLogger(logger, kubelog.Options{ServiceName: kubelog.ServiceFleetMetadataCache}),
	}, logger)

	// DD-PLATFORM-010 (Issue #2169): /readyz is registered at the top level
	// of a wrapper mux, deliberately OUTSIDE authMiddleware's wrap, so
	// fmc.HTTPClient.Ping() (GW/RO's fail-closed readiness gate probe,
	// Issue #1553/ADR-068) reaches it without paying a live TokenReview/SAR
	// round-trip on every poll. This reuses the exact same ReadyzHandler
	// that already backs the kubelet probe on the dedicated health port --
	// a second *registration*, not a second *implementation*. Everything
	// else (the real scope-check/clusters API) still goes through
	// authMiddleware via the "/" delegation below.
	topMux := http.NewServeMux()
	topMux.HandleFunc(fmc.ReadyzPath, fmc.ReadyzHandler(deps.Ready, deps.cacheReader))
	// Issue #2664: initialize the request ID before auth so security_event
	// records carry a non-empty request_id (Issue #2820) even when the
	// caller sends no X-Request-ID (the shared auth middleware falls back to
	// chi's context value).
	topMux.Handle("/", chimiddleware.RequestID(authMiddleware.Handler(apiMux)))

	apiServer := &http.Server{
		Addr:              cfg.Server.APIAddr,
		Handler:           topMux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	var certReloader *sharedtls.CertReloader
	var tlsCertDir string
	isTLS, reloader, err := sharedtls.ConfigureRequiredTLS(apiServer, cfg.Server.TLS.CertDir)
	if err != nil {
		logger.Error(err, "Failed to configure TLS for FMC API server", "certDir", cfg.Server.TLS.CertDir)
		os.Exit(1)
	}
	if isTLS {
		certReloader = reloader
		tlsCertDir = cfg.Server.TLS.CertDir
		logger.Info("TLS configured for FMC API server", "certDir", cfg.Server.TLS.CertDir)
	}

	// Issue #753: dedicated health-probe server, always plain HTTP -- kubelet
	// probes never need TLS. DD-PLATFORM-010 (Issue #2169): /readyz is now
	// ALSO registered on the API port above (topMux, unauthenticated) for
	// GW/RO's cross-service Ping(); this health-port registration remains
	// for kubelet's own probe, which never crosses pod boundaries.
	// BR-PLATFORM-012, Issue #2275: pprof gating now follows cfg.Debug.PprofEnabled
	// (secure-by-default) instead of the pre-#2275 hardcoded enableProfiling=true.
	healthServer := sharedhealth.NewHealthServer(
		cfg.Server.HealthAddr,
		livenessHandler,
		fmc.ReadyzHandler(deps.Ready, deps.cacheReader),
		cfg.Debug.PprofEnabled,
	)

	metricsMux := http.NewServeMux()
	metricsMux.Handle("/metrics", promhttp.HandlerFor(deps.reg, promhttp.HandlerOpts{}))

	metricsServer := &http.Server{
		Addr:              cfg.Server.MetricsAddr,
		Handler:           metricsMux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	return &fmcServers{
		api:          apiServer,
		health:       healthServer,
		metrics:      metricsServer,
		certReloader: certReloader,
		tlsCertDir:   tlsCertDir,
	}
}

// startCertHotReload starts a hotreload.FileWatcher on the API server's TLS
// certificate (Issue #756) so a cert-manager rotation is picked up without a
// pod restart. Returns nil if TLS is not configured (servers.certReloader
// is nil). Exits the process on failure, matching DataStorage's Start()
// fail-fast behavior for a misconfigured/unreadable cert directory.
func startCertHotReload(ctx context.Context, servers *fmcServers, logger logr.Logger) *hotreload.FileWatcher {
	if servers.certReloader == nil {
		return nil
	}
	watcher, err := hotreload.NewFileWatcher(
		filepath.Join(servers.tlsCertDir, "tls.crt"),
		servers.certReloader.ReloadCallback,
		logger.WithName("cert-reloader"),
	)
	if err != nil {
		logger.Error(err, "Failed to create TLS cert file watcher")
		os.Exit(1)
	}
	if err := watcher.Start(ctx); err != nil {
		logger.Error(err, "Failed to start TLS cert file watcher")
		os.Exit(1)
	}
	return watcher
}

// serveAndReport starts srv (TLS or plain HTTP, per useTLS) and reports any
// non-graceful error on errCh. Shared by all three FMC HTTP servers so
// runFMCServers doesn't repeat the same listen/log/error-check block three
// times over (Issue #1683 REFACTOR: extracted to keep gocyclo under the
// project's threshold after the 3-port split added a second server).
func serveAndReport(name string, srv *http.Server, useTLS bool, errCh chan<- error, logger logr.Logger) {
	logger.Info(name+" server listening", "addr", srv.Addr, "tls", useTLS)
	var err error
	if useTLS {
		err = srv.ListenAndServeTLS("", "")
	} else {
		err = srv.ListenAndServe()
	}
	if err != nil && err != http.ErrServerClosed {
		errCh <- err
	}
}

// shutdownFMCServers gracefully shuts down all three FMC HTTP servers with a
// shared bounded timeout, logging (not failing) any individual shutdown
// error -- matching runFMCServers' pre-#1683 per-server shutdown behavior.
// Takes the caller's ctx per the codebase's contextcheck convention even
// though it deliberately derives its shutdown deadline from
// context.Background(), not ctx, since ctx is already cancelled by the time
// shutdown begins (see the nolint below).
func shutdownFMCServers(ctx context.Context, servers *fmcServers, logger logr.Logger) {
	_ = ctx
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	for _, s := range []struct {
		name string
		srv  *http.Server
	}{
		{"API", servers.api},
		{"Health", servers.health},
		{"Metrics", servers.metrics},
	} {
		if err := s.srv.Shutdown(shutdownCtx); err != nil { //nolint:contextcheck // shutdown uses a bounded shutdown context, deliberately independent of any request context already cancelled during teardown
			logger.Error(err, s.name+" server shutdown failed")
		}
	}
}

// runFMCServers starts the API, health, and metrics servers and the
// metadata syncer in the background, marks the service ready once the MCP
// client reports readiness, then blocks until a shutdown signal or a server
// failure is observed, gracefully shutting down all three HTTP servers
// before returning.
func runFMCServers(ctx context.Context, cancel context.CancelFunc, deps *fmcDeps, servers *fmcServers, logger logr.Logger) {
	if deps.mcpReadiness != nil {
		// The MCP protocol gate's value is consumed only by MCP-selected
		// deployments (IT-FMC-SRC-2661-006); an ACM-selected deployment
		// neither reads it nor needs its probe loop started.
		if deps.sourceKind != fmcconfig.SourceACM {
			deps.mcpReadiness.Start(ctx)
		}
		_ = deps.Ready()
		go func() {
			ticker := time.NewTicker(100 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					_ = deps.Ready()
				}
			}
		}()
	}
	certWatcher := startCertHotReload(ctx, servers, logger)
	if certWatcher != nil {
		defer certWatcher.Stop()
	}

	apiErrors := make(chan error, 1)
	go serveAndReport("API", servers.api, servers.api.TLSConfig != nil, apiErrors, logger)

	healthErrors := make(chan error, 1)
	go serveAndReport("Health", servers.health, false, healthErrors, logger)

	metricsErrors := make(chan error, 1)
	go serveAndReport("Metrics", servers.metrics, false, metricsErrors, logger)

	go func() {
		if err := deps.syncer.Run(ctx); err != nil {
			logger.Error(err, "Syncer stopped with error")
			cancel()
		}
	}()

	currentReady := deps.Ready()
	logger.Info("FMC readiness evaluated", "ready", currentReady, "mcpConnected", deps.mcpClient.Ready(), "registryReady", deps.clusterRegistry.Ready(), "syncReady", deps.syncer.Ready())

	select {
	case <-ctx.Done():
		logger.Info("Received shutdown signal")
	case err := <-apiErrors:
		logger.Error(err, "API server failed")
	case err := <-healthErrors:
		logger.Error(err, "Health server failed")
	case err := <-metricsErrors:
		logger.Error(err, "Metrics server failed")
	}
	cancel()
	shutdownFMCServers(ctx, servers, logger)
}

func main() {
	// gocritic:exitAfterDefer — run() returns an exit code instead of calling
	// os.Exit directly so deferred cleanup (zapLogger.Sync, cancel, deps.close)
	// always runs.
	os.Exit(run())
}

func run() int {
	var configPath string
	flag.StringVar(&configPath, "config", fmcconfig.DefaultConfigPath, "Path to YAML config file (ADR-030)")
	flag.Parse()

	logger := newHostLogger(nil)
	defer kubelog.Sync(logger)

	cfg, err := fmcconfig.LoadFromFile(configPath)
	if err != nil {
		logger.Error(err, "Failed to load configuration", "path", configPath)
		return 1
	}
	if err := cfg.Validate(); err != nil {
		logger.Error(err, "Invalid configuration")
		return 1
	}

	logger.Info("FMC starting",
		"syncInterval", cfg.Sync.Interval,
		"valkeyAddr", cfg.Valkey.Addr,
		"mcpEndpoint", cfg.MCPGateway.Endpoint,
		"gatewayType", cfg.MCPGateway.GatewayType,
		"apiAddr", cfg.Server.APIAddr,
		"healthAddr", cfg.Server.HealthAddr,
		"metricsAddr", cfg.Server.MetricsAddr,
		"version", version.Version,
		"gitCommit", version.GitCommit,
		"buildDate", version.BuildDate,
	)

	// Issue #748: Load OCP TLS security profile from config before any TLS
	// setup (buildFMCServers' ConfigureRequiredTLS call reads this via
	// the process-wide default set here).
	if err := sharedtls.SetDefaultSecurityProfileFromConfig(cfg.TLSProfile); err != nil {
		logger.Error(err, "Invalid TLS security profile in config, using default TLS 1.2")
	} else if cfg.TLSProfile != "" {
		logger.Info("TLS security profile active", "profile", cfg.TLSProfile)
	}

	// DD-FLEET-015: shutdown must cancel synchronous dependency startup too,
	// not wait until runFMCServers begins consuming signals.
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()

	// DD-PLATFORM-009: answer kubelet's startupProbe/livenessProbe truthfully
	// while wireFMCDependencies' blocking MCP Gateway connection
	// (mcpclient.NewResilient) and cluster registry cache sync are still in
	// progress, instead of leaving the health port unbound until they
	// complete or time out.
	bootstrapHealth := sharedhealth.NewBootstrapServer(cfg.Server.HealthAddr)
	go func() {
		if err := bootstrapHealth.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error(err, "bootstrap health server failed")
		}
	}()

	deps, dependencyErr := wireFMCDependencies(ctx, cfg, logger)

	bootstrapShutdownCtx, bootstrapShutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := bootstrapHealth.Shutdown(bootstrapShutdownCtx); err != nil {
		logger.Error(err, "bootstrap health server shutdown failed")
	}
	bootstrapShutdownCancel()
	if dependencyErr != nil {
		if ctx.Err() != nil {
			return 0
		}
		logger.Error(dependencyErr, "Failed to construct FMC dependencies")
		return 1
	}
	defer deps.close()

	servers := buildFMCServers(cfg, deps, logger)

	runFMCServers(ctx, cancel, deps, servers, logger)
	return 0
}

func newHostLogger(output io.Writer) logr.Logger {
	z, _ := kubelog.NewProductionZap(kubelog.Options{ServiceName: kubelog.ServiceFleetMetadataCache, Output: output}, zap.InfoLevel)
	return zapr.NewLogger(z)
}
