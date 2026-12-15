package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/go-logr/logr"
	zap2 "go.uber.org/zap"
	"gopkg.in/yaml.v3"

	actiontypev1 "github.com/jordigilh/kubernaut/api/actiontype/v1alpha1"
	agentsessionv1alpha1 "github.com/jordigilh/kubernaut/api/agentsession/v1alpha1"
	notificationv1 "github.com/jordigilh/kubernaut/api/notification/v1alpha1"
	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	remediationworkflowv1 "github.com/jordigilh/kubernaut/api/remediationworkflow/v1alpha1"
	workflowexecutionv1 "github.com/jordigilh/kubernaut/api/workflowexecution/v1alpha1"
	internalconfig "github.com/jordigilh/kubernaut/internal/config"
	"github.com/jordigilh/kubernaut/internal/version"
	"github.com/jordigilh/kubernaut/pkg/audit"
	"github.com/jordigilh/kubernaut/pkg/authwebhook"
	awconfig "github.com/jordigilh/kubernaut/pkg/authwebhook/config"
	"github.com/jordigilh/kubernaut/pkg/fleet/readiness"
	"github.com/jordigilh/kubernaut/pkg/shared/hotreload"
	"github.com/jordigilh/kubernaut/pkg/shared/scope"
	sharedtls "github.com/jordigilh/kubernaut/pkg/shared/tls"
	"github.com/jordigilh/kubernaut/pkg/shared/workflowidentity"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(workflowexecutionv1.AddToScheme(scheme))
	utilruntime.Must(remediationv1.AddToScheme(scheme))
	utilruntime.Must(notificationv1.AddToScheme(scheme))
	utilruntime.Must(remediationworkflowv1.AddToScheme(scheme))
	utilruntime.Must(actiontypev1.AddToScheme(scheme))
	utilruntime.Must(agentsessionv1alpha1.AddToScheme(scheme))
}

// loadAuthWebhookConfig loads the YAML config (or defaults, ADR-030),
// validates it, and applies the config-driven log level (Issue #876).
// Exits the process on any failure, matching main()'s original fail-fast
// behavior.
func loadAuthWebhookConfig(configPath string, atomicLevel zap2.AtomicLevel) *awconfig.Config {
	setupLog.Info("Starting AuthWebhook",
		"version", version.Version,
		"gitCommit", version.GitCommit,
		"buildDate", version.BuildDate,
	)

	var cfg *awconfig.Config
	if configPath != "" {
		var err error
		cfg, err = awconfig.LoadFromFile(configPath)
		if err != nil {
			setupLog.Error(err, "Failed to load configuration file", "path", configPath)
			os.Exit(1)
		}
		setupLog.Info("Configuration loaded from file", "path", configPath)
	} else {
		cfg = awconfig.DefaultConfig()
		setupLog.Info("Using default configuration (no -config flag provided)")
	}

	if err := cfg.Validate(); err != nil {
		setupLog.Error(err, "Configuration validation failed")
		os.Exit(1)
	}

	atomicLevel.SetLevel(cfg.Logging.ZapLevel())
	setupLog.Info("Log level configured from config file", "level", cfg.Logging.Level)

	setupLog.Info("Webhook server configuration",
		"webhook_port", cfg.Webhook.Port,
		"cert_dir", cfg.Webhook.CertDir,
		"data_storage_url", cfg.DataStorage.URL)

	return cfg
}

// bootstrapAmbientCATrust injects the ambient CA trust bundle (Issue #2276)
// from the resolved config's TLSCAFile field. Extracted from run() so it is
// independently unit-testable, matching this package's existing pattern for
// other startup-wiring steps (loadAuthWebhookConfig, buildAuthWebhookManager).
//
// Callers MUST invoke this immediately after config load, before
// wireAuthWebhookAuditStore's DataStorage HTTP client (the first outbound
// TLS call this process makes) -- x509.SystemCertPool() is sync.Once-cached
// process-wide, so injecting after the first handshake has no effect
// (spike-verified, Issue #2276 preflight).
func bootstrapAmbientCATrust(logger logr.Logger, cfg *awconfig.Config) error {
	return sharedtls.InjectAmbientCACerts(logger, cfg.TLSCAFile)
}

// buildAuthWebhookManager creates the controller-runtime manager with the
// webhook server and health-probe bind address from cfg (metrics disabled
// per WEBHOOK_METRICS_TRIAGE.md), then registers the BR-WORKFLOW-007 field
// index used by the RemediationWorkflow handler to look up ActionType CRDs
// by spec.name. Exits the process on any failure, matching main()'s
// original fail-fast behavior.
func buildAuthWebhookManager(cfg *awconfig.Config) ctrl.Manager {
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme: scheme,
		Metrics: metricsserver.Options{
			BindAddress: "0", // Disable metrics endpoint
		},
		HealthProbeBindAddress: cfg.Webhook.HealthProbeAddr,
		PprofBindAddress:       internalconfig.PprofBindAddress(cfg.Debug.PprofEnabled),
		WebhookServer: webhook.NewServer(webhook.Options{
			Port:    cfg.Webhook.Port,
			CertDir: cfg.Webhook.CertDir,
		}),
	})
	if err != nil {
		setupLog.Error(err, "unable to create manager")
		os.Exit(1)
	}

	if err := mgr.GetFieldIndexer().IndexField(
		context.Background(),
		&actiontypev1.ActionType{},
		".spec.name",
		func(obj client.Object) []string {
			at, ok := obj.(*actiontypev1.ActionType)
			if !ok || at.Spec.Name == "" {
				return nil
			}
			return []string{at.Spec.Name}
		},
	); err != nil {
		setupLog.Error(err, "failed to create field index on .spec.name for ActionType")
		os.Exit(1)
	}

	return mgr
}

// wireAuthWebhookAuditStore creates the real, buffered audit store
// (DD-WEBHOOK-003, ADR-030) and starts a background goroutine that flushes
// it when ctx is cancelled during graceful shutdown. Exits the process on
// any failure, matching main()'s original fail-fast behavior.
func wireAuthWebhookAuditStore(ctx context.Context, cfg *awconfig.Config) audit.AuditStore {
	setupLog.Info("Initializing audit store", "data_storage_url", cfg.DataStorage.URL)
	dsClient, err := audit.NewOpenAPIClientAdapter(cfg.DataStorage.URL, cfg.DataStorage.Timeout)
	if err != nil {
		setupLog.Error(err, "failed to create Data Storage client adapter")
		os.Exit(1)
	}

	auditConfig := audit.Config{
		BufferSize:    cfg.DataStorage.Buffer.BufferSize,
		BatchSize:     cfg.DataStorage.Buffer.BatchSize,
		FlushInterval: cfg.DataStorage.Buffer.FlushInterval,
		MaxRetries:    cfg.DataStorage.Buffer.MaxRetries,
	}

	// Issue #2844 (adversarial review finding 4): the admission backpressure
	// bound must never outlive the apiserver's admission-webhook deadline
	// (config/webhook/manifests.yaml, timeoutSeconds: 10) that wraps every
	// StoreAudit call in the admission handlers. The default (5s) holds with
	// 2x headroom; fail fast at construction if a future configurable knob
	// breaks that, instead of silently converting buffer-full admissions
	// into webhook timeouts (#2769 wedge precedent).
	//
	// CodeRabbit #2851 (4922874532): the audit-store portion of an admission
	// request is additionally bounded by admissionAuditCtx (pkg/authwebhook/
	// audit_helpers.go) = AdmissionWebhookDeadline - responseMargin, applied
	// at the storeAuditBestEffort choke point and every direct admission-path
	// StoreAudit site — so handler work that precedes the audit emit plus the
	// response write can never be starved by a buffer-full admission wait,
	// and the wait itself is doubly bounded (budget AND the apiserver's
	// request-ctx cancellation at the deadline). With the default 5s
	// AdmissionWaitLimit the 8s budget is defense-in-depth, not a behavior
	// change; this guard is defense-in-depth against a misconfigured bound.
	effectiveAdmissionWait := auditConfig.AdmissionWaitLimit
	if effectiveAdmissionWait <= 0 {
		effectiveAdmissionWait = audit.DefaultAdmissionWaitLimit
	}
	if effectiveAdmissionWait >= audit.AdmissionWebhookDeadline {
		setupLog.Error(nil, "audit admission wait limit would exceed the admission webhook deadline",
			"admission_wait_limit", effectiveAdmissionWait,
			"webhook_deadline", audit.AdmissionWebhookDeadline,
		)
		os.Exit(1)
	}

	auditStore, err := audit.NewBufferedStore( //nolint:contextcheck // background audit writer goroutine is fire-and-forget by design; not tied to any single request
		dsClient,
		auditConfig,
		"authwebhook",
		ctrl.Log.WithName("audit"),
	)
	if err != nil {
		setupLog.Error(err, "failed to create audit store")
		os.Exit(1)
	}
	setupLog.Info("Audit store initialized", "service", "authwebhook", "buffer_size", auditConfig.BufferSize)

	go func() {
		<-ctx.Done()
		setupLog.Info("Flushing audit store before shutdown...")
		flushCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := auditStore.Flush(flushCtx); err != nil { //nolint:contextcheck // flush uses a bounded shutdown context, deliberately independent of any request context already cancelled during teardown
			setupLog.Error(err, "failed to flush audit store during shutdown")
		} else {
			setupLog.Info("Audit store flushed successfully")
		}
	}()

	return auditStore
}

// wireDataStorageReadinessGate builds and starts the DataStorage
// dependency readiness gate (#1985, BR-AUDIT-005 v2.0): AuthWebhook's
// pod-wide /readyz must fail closed when DataStorage is unreachable,
// closing the audit-loss window where a pod accepts traffic (and
// generates audit events) before DataStorage is confirmed reachable.
// Unlike EM/WE/RO/SP, AuthWebhook has no pre-existing Fleet-conditional
// gate to extend by analogy -- this is a net-new, always-on readiness
// check. The caller registers the returned Gate's Check method via
// mgr.AddReadyzCheck and must Stop() it on shutdown. Delegates gate
// construction to audit.NewReadinessGate (REFACTOR, shared across all 10
// services).
func wireDataStorageReadinessGate(ctx context.Context, cfg *awconfig.Config, logger logr.Logger) *readiness.Gate {
	return audit.NewReadinessGate(ctx, cfg.DataStorage.HealthURL, logger)
}

// registerAuthWebhookHandlers wires the webhook admission handlers
// (WorkflowExecution, RemediationApprovalRequest, RemediationRequest,
// NotificationRequest DELETE, RemediationWorkflow, ActionType), the
// RemediationWorkflow finalizer reconciler (Issue #418), the startup
// reconciler (Issue #548, #1246), and the healthz/readyz checks
// (including the #1985 DataStorage readiness gate). Exits the process on
// any failure, matching main()'s original fail-fast behavior.
func registerAuthWebhookHandlers(mgr ctrl.Manager, cfg *awconfig.Config, auditStore audit.AuditStore, dsGate *readiness.Gate) {
	registerAuthWebhookCRUDHandlers(mgr, auditStore)
	registerAuthWebhookWorkflowHandlers(mgr, cfg, auditStore)

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("datastorage", dsGate.Check); err != nil {
		setupLog.Error(err, "unable to set up datastorage readiness check")
		os.Exit(1)
	}
	setupLog.Info("Registered health check endpoints", "liveness", "/healthz", "readiness", "/readyz")
}

// apiReaderSource is the minimal ctrl.Manager surface the AgentSession
// existence gate needs in order to choose its reader (#2674). It is a named
// seam so the choice is testable without a live manager. Both methods are
// declared because the regression specs pass a manager whose cache-backed
// client reproduces the two cache windows -- which is exactly what a silent
// revert to GetClient would pick up.
type apiReaderSource interface {
	GetAPIReader() client.Reader
	GetClient() client.Client
}

// agentSessionGateReader returns the reader the AgentSession CREATE existence
// gate uses (#2674, BR-AA-KA-065.13). It must be the manager's direct API
// reader, never the manager's cache-backed client:
//
//   - controller-runtime starts webhook listeners before caches
//     (pkg/manager/internal.go:429-446), and /readyz does not gate on cache
//     sync, so an admission request can arrive while the cache-backed client
//     still returns &cache.ErrCacheNotStarted{};
//   - once the cache is up, a lagging informer reports a just-created
//     RemediationRequest as NotFound, which the gate reports as "does not
//     exist" -- identical to a genuinely dangling reference.
//
// Both windows deny a legitimate AgentSession and misattribute the denial in
// the audit trail. The sibling RemediationApprovalRequest handler already uses
// mgr.GetAPIReader() for the same reason. Proven by IT-AS-2674-001/002.
func agentSessionGateReader(src apiReaderSource) client.Reader {
	return src.GetAPIReader()
}

// registerAuthWebhookCRUDHandlers wires the WorkflowExecution,
// RemediationApprovalRequest, RemediationRequest, and NotificationRequest
// DELETE admission handlers (DD-WEBHOOK-003, Gap #8). Exits the process on
// any failure, matching main()'s original fail-fast behavior.
func registerAuthWebhookCRUDHandlers(mgr ctrl.Manager, auditStore audit.AuditStore) {
	webhookServer := mgr.GetWebhookServer()
	decoder := admission.NewDecoder(scheme)

	wfeHandler := authwebhook.NewWorkflowExecutionAuthHandler(auditStore)
	if err := wfeHandler.InjectDecoder(decoder); err != nil {
		setupLog.Error(err, "failed to inject decoder into WorkflowExecution handler")
		os.Exit(1)
	}
	webhookServer.Register("/mutate-workflowexecution", &webhook.Admission{Handler: wfeHandler})
	setupLog.Info("Registered WorkflowExecution webhook handler with audit store")

	// I1: Use mgr.GetClient() (cached) for consistency with other webhook handlers
	// DD-AUTH-MCP-001 v3.0: Derive trusted AF SA from POD_NAMESPACE (K8s downward API)
	podNamespace := os.Getenv("POD_NAMESPACE")
	if podNamespace == "" {
		var err error
		podNamespace, err = scope.GetControllerNamespace()
		if err != nil {
			setupLog.Error(err, "unable to determine trusted workflow catalog namespace")
			os.Exit(1)
		}
	}
	if err := workflowidentity.ValidateNamespace(podNamespace); err != nil {
		setupLog.Error(err, "invalid trusted workflow catalog namespace")
		os.Exit(1)
	}
	setupLog.Info("Trusted intermediary configured",
		"afSA", authwebhook.BuildTrustedAFSA(podNamespace),
		"derivedFrom", "POD_NAMESPACE",
	)
	rarHandler := authwebhook.NewRemediationApprovalRequestAuthHandler(auditStore, mgr.GetAPIReader(), podNamespace)
	if err := rarHandler.InjectDecoder(decoder); err != nil {
		setupLog.Error(err, "failed to inject decoder into RemediationApprovalRequest handler")
		os.Exit(1)
	}
	webhookServer.Register("/mutate-remediationapprovalrequest", &webhook.Admission{Handler: rarHandler})
	setupLog.Info("Registered RemediationApprovalRequest webhook handler with audit store")

	// Gap #8: TimeoutConfig mutation audit.
	rrHandler := authwebhook.NewRemediationRequestStatusHandler(auditStore)
	if err := rrHandler.InjectDecoder(decoder); err != nil {
		setupLog.Error(err, "failed to inject decoder into RemediationRequest handler")
		os.Exit(1)
	}
	webhookServer.Register("/mutate-remediationrequest", &webhook.Admission{Handler: rrHandler})
	setupLog.Info("Registered RemediationRequest webhook handler with audit store (Gap #8)")

	// Note: This handler writes audit traces for DELETE attribution (K8s prevents object mutation during DELETE)
	nrHandler := authwebhook.NewNotificationRequestDeleteHandler(auditStore)
	if err := nrHandler.InjectDecoder(decoder); err != nil {
		setupLog.Error(err, "failed to inject decoder into NotificationRequest handler")
		os.Exit(1)
	}
	webhookServer.Register("/validate-notificationrequest-delete", &webhook.Admission{Handler: nrHandler})
	setupLog.Info("Registered NotificationRequest DELETE webhook handler with audit store")
}

// registerAuthWebhookWorkflowHandlers wires the RemediationWorkflow,
// ActionType (ADR-058, ADR-059), and AgentSession (Issue #2244) admission
// handlers, the RemediationWorkflow finalizer reconciler (Issue #418), and
// the startup reconciler that syncs existing CRDs with DataStorage on boot
// (Issue #548, #1246). Exits the process on any failure, matching main()'s
// original fail-fast behavior.
func registerAuthWebhookWorkflowHandlers(mgr ctrl.Manager, cfg *awconfig.Config, auditStore audit.AuditStore) {
	webhookServer := mgr.GetWebhookServer()

	// #1715: no DS client -- RemediationWorkflow admission, the finalizer
	// reconciler, and the startup reconciler are all fully local since #1661
	// (DD-WORKFLOW-018).
	rwHandler := authwebhook.NewRemediationWorkflowHandler(auditStore, mgr.GetClient())
	webhookServer.Register("/validate-remediationworkflow", &webhook.Admission{Handler: rwHandler})
	setupLog.Info("Registered RemediationWorkflow webhook handler with audit store")

	// Issue #418: Finalizer-based reconciler guarantees the parent ActionType's
	// activeWorkflowCount refresh on RW deletion (replaces fire-and-forget
	// goroutines for the DELETE path).
	rwReconciler := &authwebhook.RemediationWorkflowReconciler{
		Client: mgr.GetClient(),
		Log:    ctrl.Log.WithName("rw-reconciler"),
	}
	if err := rwReconciler.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create RemediationWorkflow reconciler")
		os.Exit(1)
	}
	setupLog.Info("Registered RemediationWorkflow finalizer reconciler")

	// ADR-059: CRD-based action type lifecycle. #1661 Phase 55c: no longer
	// takes a DS client -- CREATE/UPDATE/DELETE are computed and patched
	// entirely locally (DD-WORKFLOW-018).
	atHandler := authwebhook.NewActionTypeHandler(auditStore, mgr.GetClient())
	webhookServer.Register("/validate-actiontype", &webhook.Admission{Handler: atHandler})
	setupLog.Info("Registered ActionType webhook handler with audit store")

	// Issue #2244, BR-AA-KA-065.13: AgentSession CREATE existence gate
	// (RemediationRequestRef must resolve to a real RemediationRequest).
	// #2674: the gate reads through the direct API reader -- see
	// agentSessionGateReader.
	asHandler := authwebhook.NewAgentSessionHandler(auditStore, agentSessionGateReader(mgr))
	webhookServer.Register("/validate-agentsession", &webhook.Admission{Handler: asHandler})
	setupLog.Info("Registered AgentSession webhook handler with audit store")

	// Issue #548: Startup reconciler syncs existing CRDs with DataStorage on boot.
	// Issue #1246: Graceful degradation — individual RW failures don't crash the pod.
	startupReconciler := &authwebhook.StartupReconciler{
		K8sClient:     mgr.GetClient(),
		Logger:        ctrl.Log.WithName("startup-reconciler"),
		Timeout:       cfg.DataStorage.Timeout,
		EventRecorder: mgr.GetEventRecorderFor("authwebhook-startup"),
		AuditStore:    auditStore,
	}
	if err := mgr.Add(startupReconciler); err != nil {
		setupLog.Error(err, "unable to add startup reconciler")
		os.Exit(1)
	}
	setupLog.Info("Registered startup reconciler (Issue #548: PVC-wipe resilience)")
}

// configureAuthWebhookTLSAndHotReload applies the OCP TLS security profile
// from config (Issue #748), starts the CA file watcher for client-side TLS
// hot-reload (Issue #756), and starts the log-level hot-reload watcher
// (Issue #876). Exits the process if the CA watcher fails to start,
// matching main()'s original fail-fast behavior. Returns a cleanup function
// that stops any watchers that were successfully started; callers should
// defer the returned function.
func configureAuthWebhookTLSAndHotReload(ctx context.Context, cfg *awconfig.Config, configPath string, atomicLevel zap2.AtomicLevel, auditStore audit.AuditStore) func() {
	if err := sharedtls.SetDefaultSecurityProfileFromConfig(cfg.TLSProfile); err != nil {
		setupLog.Error(err, "Invalid TLS security profile in config, using default TLS 1.2")
	} else if cfg.TLSProfile != "" {
		setupLog.Info("TLS security profile active", "profile", cfg.TLSProfile)
	}

	var cleanups []func()

	// GAP-11 (Issue #2285): audit every CA-cert hot-reload attempt.
	caWatcher, caWatchErr := sharedtls.StartCAFileWatcher(ctx, setupLog, func(reloadErr error) {
		authwebhook.RecordConfigReloaded(ctx, auditStore, "ca_cert", reloadErr)
	})
	if caWatchErr != nil {
		setupLog.Error(caWatchErr, "Failed to start CA file watcher")
		os.Exit(1)
	}
	if caWatcher != nil {
		cleanups = append(cleanups, caWatcher.Stop)
	}

	logLevelWatcher, logWatchErr := hotreload.NewFileWatcher(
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
		setupLog.WithName("log-level-watcher"),
	)
	if logWatchErr != nil {
		setupLog.Error(logWatchErr, "Failed to create log level file watcher")
	} else if err := logLevelWatcher.Start(ctx); err != nil {
		setupLog.Info("Log level file watcher failed to start", "error", err)
	} else {
		setupLog.Info("Log level hot-reload watcher started", "path", configPath)
		cleanups = append(cleanups, logLevelWatcher.Stop)
	}

	return func() {
		for _, c := range cleanups {
			c()
		}
	}
}

func main() {
	// gocritic:exitAfterDefer — run() returns an exit code instead of calling
	// os.Exit directly so deferred cleanup (cleanupHotReload) always runs.
	os.Exit(run())
}

func run() int {
	// ADR-030: YAML-based configuration via -config flag
	var configPath string
	flag.StringVar(&configPath, "config", awconfig.DefaultConfigPath, "Path to YAML configuration file (ADR-030)")
	flag.Parse()

	// Issue #876: Bootstrap logger at INFO for config loading
	atomicLevel := internalconfig.DefaultLoggingConfig().NewAtomicLevel()
	ctrl.SetLogger(zap.New(zap.Level(atomicLevel)))

	cfg := loadAuthWebhookConfig(configPath, atomicLevel)

	// Issue #2276: inject ambient CA trust before wireAuthWebhookAuditStore's
	// DataStorage HTTP client -- the first outbound TLS call this process
	// makes.
	if err := bootstrapAmbientCATrust(setupLog, cfg); err != nil {
		setupLog.Error(err, "Failed to inject ambient CA trust")
		os.Exit(1)
	}

	mgr := buildAuthWebhookManager(cfg)

	// Graceful shutdown: Flush audit store before exit
	ctx := ctrl.SetupSignalHandler()
	auditStore := wireAuthWebhookAuditStore(ctx, cfg)

	// #1985 / BR-AUDIT-005: fail closed on DataStorage unreachability via
	// /readyz (pod-wide), unconditionally.
	dsGate := wireDataStorageReadinessGate(ctx, cfg, setupLog)
	defer dsGate.Stop()

	registerAuthWebhookHandlers(mgr, cfg, auditStore, dsGate)

	cleanupHotReload := configureAuthWebhookTLSAndHotReload(ctx, cfg, configPath, atomicLevel, auditStore)
	defer cleanupHotReload()

	setupLog.Info("Starting webhook server", "port", cfg.Webhook.Port)
	if err := mgr.Start(ctx); err != nil {
		setupLog.Error(err, "problem running manager")
		return 1
	}
	return 0
}
