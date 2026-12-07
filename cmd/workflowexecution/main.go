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
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	zaplog "go.uber.org/zap"
	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	remediationworkflowv1 "github.com/jordigilh/kubernaut/api/remediationworkflow/v1alpha1"
	workflowexecutionv1alpha1 "github.com/jordigilh/kubernaut/api/workflowexecution/v1alpha1"
	internalconfig "github.com/jordigilh/kubernaut/internal/config"
	"github.com/jordigilh/kubernaut/internal/controller/workflowexecution"
	"github.com/jordigilh/kubernaut/internal/version"
	"github.com/jordigilh/kubernaut/pkg/audit"
	"github.com/jordigilh/kubernaut/pkg/fleet"
	fleetclient "github.com/jordigilh/kubernaut/pkg/fleet/mcpclient"
	"github.com/jordigilh/kubernaut/pkg/fleet/readiness"
	"github.com/jordigilh/kubernaut/pkg/shared/hotreload"
	scope "github.com/jordigilh/kubernaut/pkg/shared/scope"
	sharedtls "github.com/jordigilh/kubernaut/pkg/shared/tls"
	"github.com/jordigilh/kubernaut/pkg/shared/workflowidentity"
	weaudit "github.com/jordigilh/kubernaut/pkg/workflowexecution/audit"
	weconfig "github.com/jordigilh/kubernaut/pkg/workflowexecution/config"
	weexecutor "github.com/jordigilh/kubernaut/pkg/workflowexecution/executor"
	wemetrics "github.com/jordigilh/kubernaut/pkg/workflowexecution/metrics"
	wephase "github.com/jordigilh/kubernaut/pkg/workflowexecution/phase"
	westatus "github.com/jordigilh/kubernaut/pkg/workflowexecution/status"
	//+kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(workflowexecutionv1alpha1.AddToScheme(scheme))
	utilruntime.Must(remediationv1.AddToScheme(scheme))
	utilruntime.Must(remediationworkflowv1.AddToScheme(scheme))
	// Issue #868: Registering Tekton types with the scheme is safe even when
	// Tekton CRDs are absent — it only teaches the serializer about Go types.
	// Actual CRD availability is checked at startup via tektonCRDsAvailable.
	utilruntime.Must(tektonv1.AddToScheme(scheme))
	//+kubebuilder:scaffold:scheme
}

// tektonCRDsAvailable checks whether Tekton Pipelines CRDs are installed in
// the cluster by probing the REST mapper for the PipelineRun resource.
// Issue #868: Used to gate Tekton executor registration at startup.
func tektonCRDsAvailable(mapper meta.RESTMapper) bool {
	_, err := mapper.RESTMapping(
		schema.GroupKind{Group: "tekton.dev", Kind: "PipelineRun"}, "v1",
	)
	return err == nil
}

// setupWorkflowExecutionConfig loads and validates the WorkflowExecution
// config (ADR-030), applies the config-driven log level (Issue #875),
// discovers the controller namespace for CRD watch restriction (ADR-057;
// PipelineRun and Job are watched in kubernaut-workflows and are not
// restricted), and builds the controller manager. Exits the process on any
// failure, matching main()'s original fail-fast behavior.
func setupWorkflowExecutionConfig(configPath string, atomicLevel zaplog.AtomicLevel) (*weconfig.Config, ctrl.Manager, string) {
	setupLog.Info("Starting WorkflowExecution Controller",
		"version", version.Version,
		"gitCommit", version.GitCommit,
		"buildDate", version.BuildDate,
	)

	// Load configuration (file if provided, otherwise defaults)
	cfg, err := loadWorkflowExecutionConfig(configPath, atomicLevel)
	if err != nil {
		setupLog.Error(err, "Failed to load WorkflowExecution configuration")
		os.Exit(1)
	}
	if configPath != "" {
		setupLog.Info("Configuration loaded from file", "path", configPath)
	} else {
		setupLog.Info("Using default configuration (no config file provided)")
	}
	setupLog.Info("Log level configured from config file", "level", cfg.Logging.Level)

	// ADR-057: Discover controller namespace for CRD watch restriction
	// Note: PipelineRun and Job (Tekton/K8s) are watched in kubernaut-workflows - not restricted
	controllerNS, err := scope.GetControllerNamespace()
	if err != nil {
		setupLog.Error(err, "unable to determine controller namespace")
		os.Exit(1)
	}
	if err := workflowidentity.ValidateNamespace(controllerNS); err != nil {
		setupLog.Error(err, "invalid trusted workflow catalog namespace")
		os.Exit(1)
	}

	mgr, err := buildManager(cfg, controllerNS)
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	// Log configuration
	setupLog.Info("WorkflowExecution controller configuration",
		"executionNamespace", cfg.Execution.Namespace,
		"cooldownPeriod", cfg.Execution.CooldownPeriod,
		"retainFailedExecutions", cfg.Execution.RetainFailedExecutions,
		"failedExecutionRetention", cfg.Execution.FailedExecutionRetention(),
		"metricsAddr", cfg.Controller.MetricsAddr,
		"healthProbeAddr", cfg.Controller.HealthProbeAddr,
		"dataStorageURL", cfg.DataStorage.URL,
	)

	return cfg, mgr, controllerNS
}

// bootstrapAmbientCATrust injects the ambient CA trust bundle (Issue #2276)
// from the resolved config's TLSCAFile field. Extracted from run() so it is
// independently unit-testable, matching this package's existing pattern for
// other startup-wiring steps (setupWorkflowExecutionConfig).
//
// Callers MUST invoke this immediately after config load, before
// initWorkflowExecutionServices' DataStorage-backed audit store client (the
// first outbound TLS call this process makes) -- x509.SystemCertPool() is
// sync.Once-cached process-wide, so injecting after the first handshake has
// no effect (spike-verified, Issue #2276 preflight).
func bootstrapAmbientCATrust(logger logr.Logger, cfg *weconfig.Config) error {
	return sharedtls.InjectAmbientCACerts(logger, cfg.TLSCAFile)
}

// initWorkflowExecutionServices initializes the mandatory audit store
// (DD-AUDIT-003, DD-AUDIT-002, ADR-038; audit is P0/business-critical per
// ADR-032 §2/§3 — the controller MUST crash if audit is unavailable rather
// than degrade gracefully), the dependency-injected metrics (DD-METRICS-001),
// the atomic status manager (DD-PERF-001), the phase manager
// (CONTROLLER_REFACTORING_PATTERN_LIBRARY.md §1), and the audit manager
// (CONTROLLER_REFACTORING_PATTERN_LIBRARY.md §7). Exits the process if the
// audit store cannot be created.
func initWorkflowExecutionServices(cfg *weconfig.Config, mgr ctrl.Manager) (audit.AuditStore, *wemetrics.Metrics, *westatus.Manager, *wephase.Manager, *weaudit.Manager) {
	setupLog.Info("Initializing audit store (DD-AUDIT-003, DD-AUDIT-002)",
		"dataStorageURL", cfg.DataStorage.URL,
	)

	// Audit is MANDATORY per ADR-032 §2 - controller MUST crash if audit unavailable.
	// Per ADR-032 §3: WorkflowExecution is P0 (Business-Critical) - NO graceful degradation.
	// Rationale: Audit unavailability is a deployment/configuration error, not a transient
	// failure. The correct response is to crash and let Kubernetes orchestration detect the
	// misconfiguration.
	auditStore, err := buildAuditStore(cfg)
	if err != nil {
		setupLog.Error(err, "FATAL: failed to create audit store - audit is MANDATORY per ADR-032 §2")
		os.Exit(1) // Crash on init failure - NO RECOVERY ALLOWED
	}
	setupLog.Info("Audit store initialized successfully",
		"buffer_size", cfg.DataStorage.Buffer.BufferSize,
		"batch_size", cfg.DataStorage.Buffer.BatchSize,
		"flush_interval", cfg.DataStorage.Buffer.FlushInterval,
	)

	weMetrics := wemetrics.NewMetrics()
	setupLog.Info("WorkflowExecution metrics initialized and registered (DD-METRICS-001)")

	statusManager := westatus.NewManager(mgr.GetClient())
	setupLog.Info("WorkflowExecution status manager initialized (DD-PERF-001)")

	phaseManager := wephase.NewManager()
	setupLog.Info("WorkflowExecution phase manager initialized (P0: Phase State Machine)")

	auditManager := weaudit.NewManager(auditStore, ctrl.Log.WithName("audit-manager"))
	setupLog.Info("WorkflowExecution audit manager initialized (P3: Audit Manager)")

	return auditStore, weMetrics, statusManager, phaseManager, auditManager
}

func main() {
	// gocritic:exitAfterDefer — run() returns an exit code instead of calling
	// os.Exit directly so deferred cleanup (stopTLSWatcher, stopLogLevelWatcher,
	// wireShutdownHooks, fleetGate.Stop) always runs.
	os.Exit(run())
}

func run() int {
	// ========================================
	// CONFIGURATION LOADING (ADR-030)
	// Only --config flag is supported. All other settings are in the YAML config file.
	// ========================================
	var configPath string
	flag.StringVar(&configPath, "config", weconfig.DefaultConfigPath, "Path to configuration file (optional, uses defaults if not provided)")

	flag.Parse()

	// Issue #875: Bootstrap logger at INFO for config loading
	atomicLevel := internalconfig.DefaultLoggingConfig().NewAtomicLevel()
	ctrl.SetLogger(zap.New(zap.Level(atomicLevel)))

	cfg, mgr, controllerNS := setupWorkflowExecutionConfig(configPath, atomicLevel)

	// Issue #2276: inject ambient CA trust before
	// initWorkflowExecutionServices' DataStorage-backed audit store client
	// -- the first outbound TLS call this process makes.
	if err := bootstrapAmbientCATrust(setupLog, cfg); err != nil {
		setupLog.Error(err, "Failed to inject ambient CA trust")
		return 1
	}

	auditStore, weMetrics, statusManager, phaseManager, auditManager := initWorkflowExecutionServices(cfg, mgr)

	// Issue #902: Initialize signal context and TLS before executor registry,
	// so that DefaultBaseTransport() has the CA reloader ready when AWX client
	// is constructed.
	ctx := ctrl.SetupSignalHandler()

	stopTLSWatcher := wireTLS(ctx, cfg, setupLog, auditManager)
	defer stopTLSWatcher()

	// BR-FLEET-054: ClientFactory for local/remote cluster routing. If fleet
	// MCP Gateway is configured, create an mcpClientFactory that can route
	// executor operations to remote clusters. Otherwise, use
	// localClientFactory (pre-fleet behavior).
	clientFactory, fleetResilientClient := buildClientFactory(ctx, cfg, mgr.GetClient(), setupLog)

	// DD-AUDIT-002 + BR-FLEET-054: flush audit events and close the fleet
	// MCP client on any exit path (including os.Exit via mgr.Start failure).
	// Wired before the provenance pass below so the pass's early return also
	// flushes (#2792 implementation review).
	defer wireShutdownHooks(auditStore, fleetResilientClient, setupLog)()

	// #2792 (DD-AF-022) upgrade path: before the manager starts, stamp every
	// evidence-less Pending WFE whose backend cannot be proven absent, so a
	// fleet-disabled reconcile after the upgrade never terminal-marks or
	// skips cleanup for a WFE whose backend may still be running.
	if !runStartupProvenancePassOrFail(ctx, mgr, clientFactory, cfg.Execution.Namespace, controllerNS) {
		return 1
	}

	// #1553 / ADR-068 / BR-FLEET-054: fail closed on Fleet dependency
	// unreachability via readyz (pod-wide), instead of the previous
	// fail-open behavior of only logging an error.
	fleetGate := wireFleetReadinessGate(ctx, fleetResilientClient, setupLog)
	// #1553: stop the Fleet readiness gate's probe loop on shutdown.
	// wireFleetReadinessGate returns nil when no Fleet client exists
	// (standalone deployments) — (*readiness.Gate).Stop reads g.stopOnce
	// before any nil check, so guard the defer (#2792 CodeRabbit).
	defer func() {
		if fleetGate != nil {
			fleetGate.Stop()
		}
	}()

	// #1985 / BR-AUDIT-005: fail closed on DataStorage unreachability via
	// /readyz (pod-wide), unconditionally.
	dsGate := wireDataStorageReadinessGate(ctx, cfg, setupLog)
	defer dsGate.Stop()

	// BR-WE-014: Executor Registry (Strategy Pattern). Issue #868: engines
	// are registered based on availability (job always, tekton via CRD
	// auto-discovery, ansible config-gated). BR-FLEET-054: executors use
	// ClientFactory for cluster routing.
	executorRegistry := buildExecutorRegistry(cfg, mgr, controllerNS, clientFactory, setupLog)

	// Setup WorkflowExecution controller using NewReconciler constructor
	// which extracts infrastructure fields (Client, APIReader, Scheme, Recorder)
	// from the manager automatically.
	//
	// Issue #1481: DependencyValidator pre-flight/execution-time check removed.
	// Dependency existence is now validated exclusively at runtime by
	// Kubernetes when the Job/PipelineRun attempts to mount the volume
	// (BR-WORKFLOW-008 covers the resulting fail-fast/observability guarantees).
	//
	// Issue #1661 Change 11e (DD-WORKFLOW-018): no WorkflowQuerier is wired
	// here anymore -- the reconciler resolves engine/SA/resources/dependencies
	// directly from WorkflowExecution.Spec.WorkflowRef's CRD-embedded
	// execution snapshot instead of a DataStorage round-trip.
	reconciler := workflowexecution.NewReconciler(mgr, workflowexecution.ReconcilerOptions{
		ExecutionNamespace:       cfg.Execution.Namespace,
		CatalogNamespace:         controllerNS,
		CooldownPeriod:           cfg.Execution.CooldownPeriod,
		RetainFailedExecutions:   cfg.Execution.RetainFailedExecutions,
		FailedExecutionRetention: cfg.Execution.FailedExecutionRetention(),
		Metrics:                  weMetrics,
		StatusManager:            statusManager,
		AuditStore:               auditStore,
		PhaseManager:             phaseManager,
		AuditManager:             auditManager,
		ExecutorRegistry:         executorRegistry,
		ClientFactory:            clientFactory,
	})
	if err := reconciler.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "WorkflowExecution")
		return 1
	}
	//+kubebuilder:scaffold:builder

	if err := registerHealthChecks(mgr, executorRegistry, fleetGate, dsGate); err != nil {
		setupLog.Error(err, "unable to set up health checks")
		return 1
	}

	// Issue #875: Log level hot-reload via FileWatcher
	stopLogLevelWatcher := wireLogLevelHotReload(ctx, configPath, atomicLevel, setupLog)
	defer stopLogLevelWatcher()

	return startManagerWithElectedRepass(ctx, mgr, cfg, clientFactory, controllerNS, reconciler)
}

func readSecretKeyDirect(clientset kubernetes.Interface, namespace, name, key string) (string, error) {
	secret, err := clientset.CoreV1().Secrets(namespace).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("get secret %s/%s: %w", namespace, name, err)
	}
	val, ok := secret.Data[key]
	if !ok {
		return "", fmt.Errorf("key %q not found in secret %s/%s", key, namespace, name)
	}
	return string(val), nil
}

// loadWorkflowExecutionConfig loads the controller configuration from
// configPath (or defaults if empty), applies the config-driven log level
// (Issue #875) to atomicLevel, and validates the result.
func loadWorkflowExecutionConfig(configPath string, atomicLevel zaplog.AtomicLevel) (*weconfig.Config, error) {
	var cfg *weconfig.Config
	var err error
	if configPath != "" {
		cfg, err = weconfig.LoadFromFile(configPath)
		if err != nil {
			return nil, fmt.Errorf("failed to load configuration file %q: %w", configPath, err)
		}
	} else {
		cfg = weconfig.DefaultConfig()
	}

	// Issue #875: Apply config-driven log level
	atomicLevel.SetLevel(cfg.Logging.ZapLevel())

	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("configuration validation failed: %w", err)
	}
	return cfg, nil
}

// buildManager constructs the controller-runtime manager, restricting the
// WorkflowExecution CRD watch to controllerNS (ADR-057) and Secret/ConfigMap
// watches to the configured execution namespace.
func buildManager(cfg *weconfig.Config, controllerNS string) (ctrl.Manager, error) {
	execNS := cfg.Execution.Namespace

	return ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme: scheme,
		Cache: cache.Options{
			ByObject: map[client.Object]cache.ByObject{
				&workflowexecutionv1alpha1.WorkflowExecution{}: {
					Namespaces: map[string]cache.Config{
						controllerNS: {},
					},
				},
				&corev1.Secret{}: {
					Namespaces: map[string]cache.Config{
						execNS: {},
					},
				},
				&corev1.ConfigMap{}: {
					Namespaces: map[string]cache.Config{
						execNS: {},
					},
				},
			},
		},
		Metrics: metricsserver.Options{
			BindAddress: cfg.Controller.MetricsAddr,
		},
		HealthProbeBindAddress: cfg.Controller.HealthProbeAddr,
		PprofBindAddress:       internalconfig.PprofBindAddress(cfg.Debug.PprofEnabled),
		LeaderElection:         cfg.Controller.LeaderElection,
		LeaderElectionID:       cfg.Controller.LeaderElectionID,
	})
}

// buildAuditStore constructs the DD-AUDIT-002 buffered audit store backed by
// the Data Storage Service. Per ADR-032 §2/§3, audit is mandatory for
// WorkflowExecution (P0, Business-Critical) - callers MUST treat a non-nil
// error as fatal.
func buildAuditStore(cfg *weconfig.Config) (audit.AuditStore, error) {
	// Create OpenAPI client for Data Storage Service (DD-API-001 + DD-AUDIT-002 V2.0)
	// Uses generated OpenAPI client for type safety and contract validation
	dsClient, err := audit.NewOpenAPIClientAdapter(cfg.DataStorage.URL, cfg.DataStorage.Timeout)
	if err != nil {
		return nil, fmt.Errorf("failed to create data storage client (url=%s): %w", cfg.DataStorage.URL, err)
	}

	// Create buffered audit store using shared library (DD-AUDIT-002)
	// ADR-030: Audit buffer config from YAML (not RecommendedConfig)
	auditConfig := audit.Config{
		BufferSize:    cfg.DataStorage.Buffer.BufferSize,
		BatchSize:     cfg.DataStorage.Buffer.BatchSize,
		FlushInterval: cfg.DataStorage.Buffer.FlushInterval,
		MaxRetries:    cfg.DataStorage.Buffer.MaxRetries,
	}
	auditStore, err := audit.NewBufferedStore(
		dsClient,
		auditConfig,
		"workflowexecution",
		ctrl.Log.WithName("audit"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create buffered audit store: %w", err)
	}
	return auditStore, nil
}

// wireTLS applies the config-driven TLS security profile and starts the
// shared CA file watcher (Issue #902). Callers must invoke the returned stop
// function on shutdown.
func wireTLS(ctx context.Context, cfg *weconfig.Config, logger logr.Logger, auditManager *weaudit.Manager) func() {
	if err := sharedtls.SetDefaultSecurityProfileFromConfig(cfg.TLSProfile); err != nil {
		logger.Error(err, "Invalid TLS security profile in config, using default TLS 1.2")
	} else if cfg.TLSProfile != "" {
		logger.Info("TLS security profile active", "profile", cfg.TLSProfile)
	}

	// GAP-11 (Issue #2285): audit every CA-cert hot-reload attempt.
	caWatcher, caWatchErr := sharedtls.StartCAFileWatcher(ctx, logger, func(reloadErr error) {
		auditManager.RecordConfigReloaded(ctx, "ca_cert", reloadErr)
	})
	if caWatchErr != nil {
		logger.Error(caWatchErr, "Failed to start CA file watcher")
		os.Exit(1)
	}
	if caWatcher != nil {
		return caWatcher.Stop
	}
	return func() {}
}

// buildClientFactory constructs the BR-FLEET-054 ClientFactory used for
// local/remote cluster routing. When cfg.Fleet.Endpoint is configured, it
// connects to the Fleet MCP Gateway and always returns an MCP-routed
// factory built from a SessionProvider -- including when the initial
// connect attempt fails, since that factory resolves the live session on
// every ClientFor call and self-heals once fleetResilientClient reconnects
// in the background, instead of falling back to local-only forever until a
// pod restart (issue #2315). The returned *fleetclient.ResilientClient is
// nil unless Fleet is configured; on a connection failure it is still
// returned (not discarded) so wireFleetReadinessGate can attach an
// MCPClientProber that keeps retrying via the periodic probe — this is
// what allows /readyz to recover once Fleet comes back. Callers should
// Close() a non-nil client on shutdown. localClient is pre-built by the
// caller (independently testable with a fake).
// runStartupProvenancePass wires and runs the #2792 (DD-AF-022) upgrade-path
// pass. The pass gets its own UNCACHED hub probe client — the manager's
// cached client reads empty informer stores before mgr.Start, which would
// silently answer NotFound for existing hub backends. Pass-level
// infrastructure errors and stamp write failures fail startup (a WFE that
// should be stamped but cannot be is exactly the upgrade window the pass
// closes); only per-WFE resolution defects (e.g. legacy Job WFEs without a
// RemediationRequestRef UID) are skipped and logged by the pass itself.
func runStartupProvenancePass(ctx context.Context, mgr ctrl.Manager, clientFactory weexecutor.ClientFactory, executionNamespace, controllerNS string) error {
	provenanceScheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(provenanceScheme); err != nil {
		return fmt.Errorf("startup provenance pass scheme: %w", err)
	}
	if err := tektonv1.AddToScheme(provenanceScheme); err != nil {
		return fmt.Errorf("startup provenance pass tekton scheme: %w", err)
	}
	hubClient, err := client.New(mgr.GetConfig(), client.Options{Scheme: provenanceScheme})
	if err != nil {
		return fmt.Errorf("startup provenance pass client: %w", err)
	}
	return workflowexecution.RunStartupProvenancePass(ctx, mgr.GetConfig(), hubClient, clientFactory, executionNamespace, controllerNS, setupLog)
}

// runStartupProvenancePassOrFail runs the #2792 pre-start provenance pass
// and reports whether startup may proceed. Both pass failure classes return
// false (exit 1): a stamp that should exist but cannot be written is exactly
// the upgrade window the pass closes, and a shutdown-interrupted pass did
// not complete — the replacement replica re-runs it (the deferred
// audit-flush hooks run on the caller's return path either way).
func runStartupProvenancePassOrFail(ctx context.Context, mgr ctrl.Manager, clientFactory weexecutor.ClientFactory, executionNamespace, controllerNS string) bool {
	err := runStartupProvenancePass(ctx, mgr, clientFactory, executionNamespace, controllerNS)
	if err == nil {
		return true
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		setupLog.Info("Startup provenance pass interrupted by shutdown")
		return false
	}
	setupLog.Error(err, "Startup provenance pass failed; refusing to start with the #2792 upgrade window open")
	return false
}

// electedRepassOptions groups the dependencies of the #2792 elected
// provenance re-pass goroutine (see runElectedProvenanceRepass).
type electedRepassOptions struct {
	// Elected is mgr.Elected().
	Elected <-chan struct{}
	// Manager supplies the re-pass's API-server config.
	Manager ctrl.Manager
	// ClientFactory routes the re-pass's backend probes.
	ClientFactory weexecutor.ClientFactory
	// ExecutionNamespace and ControllerNS scope the re-pass.
	ExecutionNamespace string
	ControllerNS       string
	// Reconciler receives the gate-open callback on success.
	Reconciler *workflowexecution.WorkflowExecutionReconciler
	// RepassErr receives the failure atomically: the goroutine may still be
	// inside the pass when Start returns nil on an EXTERNAL shutdown
	// (SIGTERM on the parent ctx), so a plain write would race the caller's
	// read. Load()ed by the caller after mgr.Start returns.
	RepassErr *atomic.Pointer[error]
}

// runElectedProvenanceRepass starts the #2792 (DD-AF-022) elected provenance
// re-pass goroutine. See workflowexecution.RunElectedProvenanceRepass for the
// sequence contract (wait for election, re-run the pass, open the
// pending-lane gate on success). The pass runs under ctx — a cancellable
// child of the signal context that mgr.Start also runs under — so cancel
// aborts an in-flight pass. On a non-ctx pass failure it records the error
// through opts.RepassErr and calls cancel, stopping the manager.
func runElectedProvenanceRepass(ctx context.Context, cancel context.CancelFunc, opts electedRepassOptions) {
	go workflowexecution.RunElectedProvenanceRepass(
		ctx,
		opts.Elected,
		func(ctx context.Context) error {
			return runStartupProvenancePass(ctx, opts.Manager, opts.ClientFactory, opts.ExecutionNamespace, opts.ControllerNS)
		},
		opts.Reconciler.MarkElectedProvenanceRepassComplete,
		func(err error) {
			opts.RepassErr.Store(&err)
			cancel()
		},
		setupLog,
	)
}

// startManagerWithElectedRepass starts the manager with the #2792 (DD-AF-022)
// elected provenance re-pass armed: once THIS manager is elected (the old
// controller of a rolling upgrade has stopped dispatching), the pre-start
// pass's probe conclusions are re-made and the pending-lane gate opens on
// success. A non-ctx re-pass failure cancels the manager context — mgr.Start
// returns nil on graceful ctx cancel, so the captured error is checked after
// Start returns and translated into exit code 1 (a failed re-pass re-opens
// the upgrade window; the replica must not continue as leader).
func startManagerWithElectedRepass(ctx context.Context, mgr ctrl.Manager, cfg *weconfig.Config, clientFactory weexecutor.ClientFactory, controllerNS string, reconciler *workflowexecution.WorkflowExecutionReconciler) int {
	ctx2, cancelRepass := context.WithCancel(ctx)
	defer cancelRepass()
	// Arm the pending-lane gate for exactly the re-pass window: no-evidence
	// WFE decisions are deferred until the re-pass completes (or the manager
	// stops). Arming lives here, next to the re-pass itself, so no
	// production path can run the manager without the gate.
	reconciler.ArmPendingLaneGate()
	var repassErr atomic.Pointer[error]
	runElectedProvenanceRepass(ctx2, cancelRepass, electedRepassOptions{
		Elected:            mgr.Elected(),
		Manager:            mgr,
		ClientFactory:      clientFactory,
		ExecutionNamespace: cfg.Execution.Namespace,
		ControllerNS:       controllerNS,
		Reconciler:         reconciler,
		RepassErr:          &repassErr,
	})

	setupLog.Info("starting manager")
	if err := mgr.Start(ctx2); err != nil {
		setupLog.Error(err, "problem running manager")
		return 1
	}
	if err := repassErr.Load(); err != nil {
		setupLog.Error(*err, "elected provenance re-pass failed; refusing to continue")
		return 1
	}
	return 0
}

func buildClientFactory(ctx context.Context, cfg *weconfig.Config, localClient client.Client, logger logr.Logger) (weexecutor.ClientFactory, *fleetclient.ResilientClient) {
	if cfg.Fleet.Endpoint == "" {
		return weexecutor.NewLocalClientFactory(localClient), nil
	}

	logger.Info("Fleet MCP Gateway configured, connecting for remote execution...",
		"endpoint", cfg.Fleet.Endpoint,
		"oauth2Enabled", cfg.Fleet.OAuth2.Enabled)

	connectCfg := fleetclient.ConnectConfig{
		Endpoint:            cfg.Fleet.Endpoint,
		MCPGatewayTLSCAFile: cfg.Fleet.MCPGatewayTLSCAFile,
		Resilience:          cfg.Fleet.Resilience,
	}
	if cfg.Fleet.OAuth2.Enabled {
		basePath := "/etc/workflowexecution/fleet-oauth2"
		if cfg.Fleet.OAuth2.CredentialsSecretRef != "" {
			basePath = "/etc/workflowexecution/" + cfg.Fleet.OAuth2.CredentialsSecretRef
		}
		connectCfg.OAuth2 = fleet.FleetOAuth2Config{
			Enabled:   true,
			TokenURL:  cfg.Fleet.OAuth2.TokenURL,
			Scopes:    cfg.Fleet.OAuth2.Scopes,
			TLSCAFile: cfg.Fleet.OAuth2.TLSCAFile,
		}
		connectCfg.CredentialsBasePath = basePath
		logger.Info("fleet OAuth2 authentication configured (hot-reloadable)",
			"tokenURL", cfg.Fleet.OAuth2.TokenURL,
			"secretPath", basePath)
	}

	fleetResilientClient, fleetErr := fleetclient.Connect(ctx, connectCfg, ctrl.Log.WithName("fleet-client")) //nolint:contextcheck // Connect's internal reload/backoff loops are intentionally independent of any single request context
	if fleetErr != nil {
		logger.Error(fleetErr, "Fleet MCP Gateway connection failed at startup; readiness will report "+
			"NotReady and keep retrying in the background; remote execution will become available "+
			"automatically once the connection is established (self-healing, issue #2315)",
			"endpoint", cfg.Fleet.Endpoint)
	} else {
		logger.Info("Fleet MCP Gateway connected, remote execution enabled",
			"endpoint", cfg.Fleet.Endpoint)
	}

	return weexecutor.NewMCPClientFactoryWithProvider(localClient, fleetResilientClient.SessionProvider(), fleetResilientClient.Reconnect), fleetResilientClient
}

// buildExecutorRegistry wires up the BR-WE-014 executor registry (Strategy
// Pattern). Issue #868: engines are registered based on availability - job
// always, tekton via CRD auto-discovery (or explicit config), ansible
// config-gated. BR-FLEET-054: executors use clientFactory for cluster
// routing.
func buildExecutorRegistry(cfg *weconfig.Config, mgr ctrl.Manager, controllerNS string, clientFactory weexecutor.ClientFactory, logger logr.Logger) *weexecutor.Registry {
	executorRegistry := weexecutor.NewRegistry()
	executorRegistry.Register("job", weexecutor.NewJobExecutorWithFactory(clientFactory))

	knownOptionalEngines := make([]string, 0, 2)

	// Tekton: auto-discover CRDs unless explicitly disabled (Issue #868)
	knownOptionalEngines = append(knownOptionalEngines, "tekton")
	if cfg.TektonEnabled() {
		if tektonCRDsAvailable(mgr.GetRESTMapper()) {
			executorRegistry.Register("tekton", weexecutor.NewTektonExecutorWithFactory(clientFactory))
			logger.Info("Tekton executor registered (CRDs discovered)")
		} else {
			logger.Info("Tekton executor not registered (CRDs not found)",
				"group", "tekton.dev", "kind", "PipelineRun", "version", "v1")
		}
	} else {
		logger.Info("Tekton executor disabled by configuration")
	}

	// BR-WE-015: Conditionally register Ansible executor if configured.
	knownOptionalEngines = append(knownOptionalEngines, "ansible")
	registerAnsibleExecutor(cfg, mgr, controllerNS, executorRegistry, logger)

	// Issue #868: Log engine availability summary at startup
	available, unavailable := executorRegistry.EngineAvailability(knownOptionalEngines)
	logger.Info("Executor registry initialized", "available", available, "unavailable", unavailable)

	return executorRegistry
}

// registerAnsibleExecutor conditionally registers the Ansible/AWX executor.
// Uses a direct clientset (not the cached mgr.GetClient()) because the
// controller-runtime cache is not started until mgr.Start().
func registerAnsibleExecutor(cfg *weconfig.Config, mgr ctrl.Manager, controllerNS string, executorRegistry *weexecutor.Registry, logger logr.Logger) {
	if cfg.Ansible == nil || cfg.Ansible.TokenSecretRef == nil {
		if cfg.Ansible != nil {
			logger.Info("Ansible config present but tokenSecretRef not set, ansible executor will not be available")
		}
		return
	}

	ns := cfg.Ansible.TokenSecretRef.Namespace
	if ns == "" {
		ns = controllerNS
	}
	directClientset, csErr := kubernetes.NewForConfig(mgr.GetConfig())
	if csErr != nil {
		logger.Error(csErr, "Failed to create direct clientset for AWX token read")
		return
	}
	token, readErr := readSecretKeyDirect(directClientset, ns, cfg.Ansible.TokenSecretRef.Name, cfg.Ansible.TokenSecretRef.Key)
	if readErr != nil {
		logger.Error(readErr, "Failed to read AWX token secret, ansible executor not available")
		return
	}
	awxClient, awxErr := weexecutor.NewAWXHTTPClient(cfg.Ansible.APIURL, token)
	if awxErr != nil {
		logger.Error(awxErr, "Failed to create AWX client")
		return
	}
	orgID := cfg.Ansible.OrganizationID
	if orgID <= 0 {
		orgID = 1
	}
	executorRegistry.Register("ansible", weexecutor.NewAnsibleExecutor(awxClient, mgr.GetClient(), directClientset, orgID, ctrl.Log.WithName("ansible-executor")))
	logger.Info("Ansible executor registered", "awxURL", cfg.Ansible.APIURL, "organizationID", orgID)
}

// registerHealthChecks wires the standard healthz/readyz probes plus the
// Issue #868 "engines" readyz sub-check, which reports execution engine
// availability (the job engine is always registered, so this passes in
// normal operation but provides a clear signal if the registry is
// misconfigured), the #1553 Fleet readiness gate (a nil fleetGate is a
// no-op — Fleet unconfigured), and the #1985 DataStorage readiness gate
// (always non-nil).
func registerHealthChecks(mgr ctrl.Manager, executorRegistry *weexecutor.Registry, fleetGate *readiness.Gate, dsGate *readiness.Gate) error {
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return fmt.Errorf("unable to set up health check: %w", err)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return fmt.Errorf("unable to set up ready check: %w", err)
	}
	if err := mgr.AddReadyzCheck("engines", healthz.Checker(func(_ *http.Request) error {
		if len(executorRegistry.Engines()) == 0 {
			return fmt.Errorf("no execution engines available")
		}
		return nil
	})); err != nil {
		return fmt.Errorf("unable to set up engines readyz check: %w", err)
	}
	if fleetGate != nil {
		if err := mgr.AddReadyzCheck("fleet", fleetGate.Check); err != nil {
			return fmt.Errorf("unable to set up fleet readiness check: %w", err)
		}
	}
	if err := mgr.AddReadyzCheck("datastorage", dsGate.Check); err != nil {
		return fmt.Errorf("unable to set up datastorage readiness check: %w", err)
	}
	return nil
}

// fleetReadinessProbeInterval controls how often the Fleet readiness gate
// re-probes its dependencies once started (mirrors cmd/gateway/main.go,
// cmd/remediationorchestrator/main.go, cmd/effectivenessmonitor/main.go,
// cmd/signalprocessing/main.go).
const fleetReadinessProbeInterval = 15 * time.Second

// wireFleetReadinessGate builds and starts the Fleet dependency readiness
// gate (#1553, ADR-068, BR-FLEET-054): once Fleet is enabled, WE's
// pod-wide readyz must fail closed when the MCP Gateway becomes
// unreachable, instead of the previous fail-open behavior of only logging
// an error. WE has no scope-checker dependency (unlike GW/RO), so its
// gate only ever carries an MCPClientProber. Returns nil when
// fleetResilientClient is nil (buildClientFactory only returns a non-nil
// client when Fleet.Endpoint is configured). The caller registers the
// returned Gate's Check method via mgr.AddReadyzCheck and must Stop() it
// on shutdown.
func wireFleetReadinessGate(ctx context.Context, fleetResilientClient *fleetclient.ResilientClient, logger logr.Logger) *readiness.Gate {
	if fleetResilientClient == nil {
		return nil
	}

	prober := &readiness.MCPClientProber{Client: fleetResilientClient}
	gate := readiness.NewGate(fleetReadinessProbeInterval, logger.WithName("fleet-readiness"), prober)
	gate.Start(ctx)
	logger.Info("Fleet readiness gate started", "ready", gate.Ready())
	return gate
}

// wireDataStorageReadinessGate builds and starts the DataStorage
// dependency readiness gate (#1985, BR-AUDIT-005 v2.0): WE's pod-wide
// /readyz must fail closed when DataStorage is unreachable, closing the
// audit-loss window where a pod accepts traffic (and generates audit
// events) before DataStorage is confirmed reachable. Unlike
// wireFleetReadinessGate, this is unconditional -- always wired, never
// nil -- since every service writes audit. The caller registers the
// returned Gate's Check method via mgr.AddReadyzCheck and must Stop() it
// on shutdown. Delegates gate construction to audit.NewReadinessGate
// (REFACTOR, shared across all 10 services).
func wireDataStorageReadinessGate(ctx context.Context, cfg *weconfig.Config, logger logr.Logger) *readiness.Gate {
	return audit.NewReadinessGate(ctx, cfg.DataStorage.HealthURL, logger)
}

// wireShutdownHooks returns a single cleanup function that flushes the
// DD-AUDIT-002 buffered audit store and closes the BR-FLEET-054 fleet MCP
// client (when present). Callers should defer the returned function
// immediately so it runs on any exit path, including os.Exit via
// mgr.Start failure.
func wireShutdownHooks(auditStore audit.AuditStore, fleetResilientClient *fleetclient.ResilientClient, logger logr.Logger) func() {
	return func() {
		if auditStore != nil {
			logger.Info("Flushing audit events on shutdown (DD-AUDIT-002)")
			if closeErr := auditStore.Close(); closeErr != nil {
				logger.Error(closeErr, "Failed to close audit store")
			} else {
				logger.Info("Audit store closed successfully")
			}
		}
		if fleetResilientClient != nil {
			logger.Info("Closing fleet MCP Gateway connection")
			if err := fleetResilientClient.Close(); err != nil {
				logger.Error(err, "Failed to close fleet MCP client gracefully")
			}
		}
	}
}

// wireLogLevelHotReload starts the Issue #875 FileWatcher that applies
// config-driven log level changes to atomicLevel without a restart. The
// returned stop function is safe to call even if the watcher failed to
// start.
func wireLogLevelHotReload(ctx context.Context, configPath string, atomicLevel zaplog.AtomicLevel, logger logr.Logger) func() {
	logLevelWatcher, err := hotreload.NewFileWatcher(
		configPath,
		func(newContent string) error {
			var partial struct {
				Logging internalconfig.LoggingConfig `yaml:"logging"`
			}
			if err := yaml.Unmarshal([]byte(newContent), &partial); err != nil {
				return fmt.Errorf("failed to parse config for log level reload: %w", err)
			}
			return internalconfig.ParseAndSetLevel(atomicLevel, partial.Logging.Level)
		},
		logger.WithName("log-level-watcher"),
	)
	if err != nil {
		logger.Error(err, "Failed to create log level file watcher")
		return func() {}
	}
	if err := logLevelWatcher.Start(ctx); err != nil {
		logger.Info("Log level file watcher failed to start", "error", err)
		return func() {}
	}
	logger.Info("Log level hot-reload watcher started", "path", configPath)
	return logLevelWatcher.Stop
}
