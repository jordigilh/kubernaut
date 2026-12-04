package main

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	authorizationv1 "k8s.io/api/authorization/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	agentsessionv1 "github.com/jordigilh/kubernaut/api/agentsession/v1alpha1"
	isv1alpha1 "github.com/jordigilh/kubernaut/api/investigationsession/v1alpha1"
	controller "github.com/jordigilh/kubernaut/internal/controller/apifrontend"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/config"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/metrics"
	adksession "google.golang.org/adk/v2/session"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/session"
)

// sessionInfra bundles the session-management components that buildSessionInfra
// produces. All fields are safe to use from multiple goroutines once built.
type sessionInfra struct {
	SessionService *session.CRDSessionService
	Reconciler     *controller.SessionCleanupReconciler
	Scheme         *k8sruntime.Scheme
	Healthy        *sessionReadiness
	StopFunc       func()
	// CacheReader is the manager's cached client (#2757): reads
	// InvestigationSessions through the informer cache and the
	// FieldIndexRRName index. Nil only when the manager could not be built.
	CacheReader client.Reader
	// CacheSync is the manager cache's WaitForCacheSync, used for the
	// bounded fresh-readiness attempt the Console workspace read makes
	// when the one-shot Healthy flag is false.
	CacheSync func(ctx context.Context) bool
}

// buildSessionInfra creates the CRDSessionService, registers the
// InvestigationSession scheme, and instantiates the TTL reconciler.
// It creates a real ctrl.Manager, registers field indexes and reconcilers,
// and starts the manager in a goroutine.
func buildSessionInfra(cfg *config.Config, reg *metrics.Registry, auditor audit.Emitter, logger logr.Logger) (*sessionInfra, error) {
	scheme, err := buildSessionScheme()
	if err != nil {
		return nil, err
	}
	registerSessionMetricLabels(reg)

	restCfg, err := ctrl.GetConfig()
	if err != nil {
		return nil, fmt.Errorf("get kubeconfig: %w", err)
	}
	preflightSessionChecks(restCfg, cfg.Session.Namespace, auditor, logger)

	mgr, err := newSessionControllerManager(restCfg, scheme, cfg.Session.Namespace)
	if err != nil {
		return nil, err
	}

	svc, reconciler, err := registerSessionReconcilers(mgr, scheme, cfg, reg, auditor, logger)
	if err != nil {
		return nil, err
	}

	healthy, stopFunc := startSessionManager(mgr, logger)

	logger.Info("session controller manager started",
		"namespace", cfg.Session.Namespace,
		"disconnectTTL", cfg.Session.DisconnectTTL.String(),
		"retentionTTL", cfg.Session.RetentionTTL.String(),
	)

	return newSessionInfra(mgr, newSessionInfraParams{
		SessionService: svc,
		Reconciler:     reconciler,
		Scheme:         scheme,
		Healthy:        healthy,
		StopFunc:       stopFunc,
	}), nil
}

// newSessionInfraParams bundles the session-infrastructure components
// built around the controller manager.
type newSessionInfraParams struct {
	SessionService *session.CRDSessionService
	Reconciler     *controller.SessionCleanupReconciler
	Scheme         *k8sruntime.Scheme
	Healthy        *sessionReadiness
	StopFunc       func()
}

// sessionReadiness is the single combined-state readiness flag for the
// session controller manager (#2763 round-4 G1/G2 closure): one atomic
// holds starting -> ready -> stopped, so the guard and the write are a
// single atomic transition with no check-to-act window. stateStarting is
// the zero value, so an un-initialized sessionReadiness is validly
// "starting". The ready-idempotence branch of markHealthyIfRunning is for
// caller-visible semantics only (a second success writer after ready), not
// for race closure — the CAS itself is the closure.
type sessionReadiness struct{ state atomic.Int32 }

const (
	sessionStateStarting int32 = iota
	sessionStateReady
	sessionStateStopped
)

func newSessionReadiness() *sessionReadiness { return &sessionReadiness{} }

// markHealthyIfRunning atomically transitions starting -> ready and reports
// whether the flag is ready now. It can never mark a stopped manager
// healthy: the CAS fails on the terminal value.
func (r *sessionReadiness) markHealthyIfRunning() bool {
	if r.state.CompareAndSwap(sessionStateStarting, sessionStateReady) {
		return true
	}
	return r.state.Load() == sessionStateReady
}

// stop terminal-writes the stopped state; the sole writer is the manager
// exit goroutine. Idempotent.
func (r *sessionReadiness) stop() { r.state.Store(sessionStateStopped) }

func (r *sessionReadiness) isReady() bool { return r.state.Load() == sessionStateReady }

// newSessionInfra assembles the sessionInfra bundle from a constructed
// manager, exposing the manager's cached client (client.Reader) and
// WaitForCacheSync as the #2757 Console workspace-read seams. Extracted
// from buildSessionInfra so the manager→seam population is itself
// unit-testable without a live apiserver.
func newSessionInfra(mgr ctrl.Manager, p newSessionInfraParams) *sessionInfra {
	return &sessionInfra{
		SessionService: p.SessionService,
		Reconciler:     p.Reconciler,
		Scheme:         p.Scheme,
		Healthy:        p.Healthy,
		StopFunc:       p.StopFunc,
		CacheReader:    mgr.GetClient(),
		CacheSync:      mgr.GetCache().WaitForCacheSync,
	}
}

// buildSessionScheme constructs the runtime scheme used by the session
// controller manager, registering the coordination (Lease), InvestigationSession,
// and AgentSession API groups. AgentSession registration (#2214) is required
// for AgentSessionTerminalCloseReconciler to watch it -- the manager's cache
// can only watch/list types present in its own scheme.
func buildSessionScheme() (*k8sruntime.Scheme, error) {
	scheme := k8sruntime.NewScheme()
	if err := coordinationv1.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("register coordination scheme: %w", err)
	}
	if err := isv1alpha1.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("register InvestigationSession scheme: %w", err)
	}
	if err := agentsessionv1.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("register AgentSession scheme: %w", err)
	}
	return scheme, nil
}

// registerSessionMetricLabels pre-registers the label combinations for the
// session-lifecycle metrics so they report zero (rather than being absent)
// before the first transition of each kind occurs.
func registerSessionMetricLabels(reg *metrics.Registry) {
	for _, phase := range []string{"Active", "Disconnected", "Completed", "Cancelled", "Failed"} {
		reg.SessionsActive.WithLabelValues(phase)
	}
	for _, action := range []string{"cancel", "delete"} {
		reg.SessionTTLActions.WithLabelValues(action)
	}
}

// newSessionControllerManager creates the controller-runtime Manager used to
// run the session cleanup and lease-sync reconcilers, scoped to namespace.
func newSessionControllerManager(restCfg *rest.Config, scheme *k8sruntime.Scheme, namespace string) (ctrl.Manager, error) {
	mgr, err := ctrl.NewManager(restCfg, ctrl.Options{
		Scheme: scheme,
		Cache: cache.Options{
			DefaultNamespaces: map[string]cache.Config{
				namespace: {},
			},
		},
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "",
		LeaderElection:         false,
		// CacheSyncTimeout override (default is 2 minutes): CI RCA, PR
		// #2222, run 32497709499, E2E apifrontend must-gather. This
		// manager runs three sibling controllers (session-cleanup,
		// lease-sync, agentsession-terminal-close) that together start
		// informers for both InvestigationSession and AgentSession against
		// the same apiserver at manager startup. Under a fully-loaded Kind
		// E2E apiserver (dozens of parallel Ginkgo procs hammering it with
		// CRD churn), adding the AgentSession informer (#2214) pushed the
		// pre-existing InvestigationSession informer shared by
		// session-cleanup/lease-sync over the 2-minute default too --
		// it's shared apiserver/informer-goroutine contention across all
		// three controllers, not a single controller's own cost. Set at
		// the manager level (config.Controller default) so every
		// controller registered here inherits the same generous timeout,
		// rather than special-casing one. A cache-sync failure on any one
		// of them is fatal to the whole manager (session_infra.go's shared
		// Healthy flag flips false, /readyz returns 503, kube-proxy drops
		// the pod from Service endpoints -- breaking every other AF
		// request in flight, unrelated to session/IS closure).
		Controller: ctrlconfig.Controller{CacheSyncTimeout: 5 * time.Minute},
	})
	if err != nil {
		return nil, fmt.Errorf("create session controller manager: %w", err)
	}
	if err := session.RegisterFieldIndexes(context.Background(), mgr.GetFieldIndexer()); err != nil {
		return nil, fmt.Errorf("register InvestigationSession field index: %w", err)
	}
	return mgr, nil
}

// registerSessionReconcilers builds the CRDSessionService and registers the
// session-cleanup and lease-sync reconcilers with mgr.
func registerSessionReconcilers(mgr ctrl.Manager, scheme *k8sruntime.Scheme, cfg *config.Config, reg *metrics.Registry, auditor audit.Emitter, logger logr.Logger) (*session.CRDSessionService, *controller.SessionCleanupReconciler, error) {
	k8sClient := mgr.GetClient()

	svc := session.NewCRDSessionService(
		adksession.InMemoryService(),
		k8sClient,
		scheme,
		cfg.Session.Namespace,
		session.WithAuditor(auditor),
		session.WithSessionsActive(reg.SessionsActive),
		session.WithAPIReader(mgr.GetAPIReader()),
		session.WithLogger(logger.WithName("session-service")),
	)

	reconciler := controller.NewSessionCleanupReconciler(
		k8sClient,
		cfg.Session.DisconnectTTL,
		cfg.Session.RetentionTTL,
		logger.WithName("session-cleanup"),
		auditor,
		reg.SessionTTLActions,
		svc,
	)

	leaseSync := controller.NewLeaseSyncReconciler(
		k8sClient,
		cfg.Session.Namespace,
		logger.WithName("lease-sync"),
	)

	// #2214 / DD-AA-KA-001 Amendment: AF, not AA, closes IS to a terminal
	// phase in response to the correlated AgentSession's terminal state.
	agentSessionClose := controller.NewAgentSessionTerminalCloseReconciler(
		k8sClient,
		svc,
		logger.WithName("agentsession-terminal-close"),
	)

	if err := reconciler.SetupWithManager(mgr); err != nil {
		return nil, nil, fmt.Errorf("register session reconciler: %w", err)
	}
	if err := leaseSync.SetupWithManager(mgr); err != nil {
		return nil, nil, fmt.Errorf("register lease-sync reconciler: %w", err)
	}
	if err := agentSessionClose.SetupWithManager(mgr); err != nil {
		return nil, nil, fmt.Errorf("register agentsession-terminal-close reconciler: %w", err)
	}
	return svc, reconciler, nil
}

// startSessionManager starts mgr in a background goroutine and tracks its
// cache-sync health in the returned atomic.Bool. The returned stop func
// cancels the manager's context.
func startSessionManager(mgr ctrl.Manager, logger logr.Logger) (*sessionReadiness, func()) {
	healthy := newSessionReadiness()
	mgrCtx, mgrCancel := context.WithCancel(context.Background()) //nolint:gosec // G118 false positive: mgrCancel is assigned to stopFunc below
	go func() {
		// Cancel the manager context on ANY exit - including a self-exit
		// on error - so the one-shot sync and the retry loop's
		// ctx.Err()-ordered writes can never mark a dead manager healthy
		// (#2763 round-4: readiness set after the session manager exits).
		// mgrCancel is idempotent with the returned stop func.
		defer mgrCancel()
		defer healthy.stop()
		if startErr := mgr.Start(mgrCtx); startErr != nil {
			logger.Error(startErr, "session controller manager exited with error — health degraded")
		}
	}()
	go func() {
		syncCtx, syncCancel := context.WithTimeout(mgrCtx, 60*time.Second)
		defer syncCancel()
		if mgr.GetCache().WaitForCacheSync(syncCtx) {
			// The CAS setter closes the exit race: a sync racing a
			// self-exiting manager cannot mark a stopped manager healthy
			// (and the success log is gated on the CAS result, mirroring
			// the retry loop, so it never claims a sync on a dead
			// manager).
			if healthy.markHealthyIfRunning() {
				logger.Info("session controller cache synced")
			}
		} else {
			logger.Error(nil, "session controller cache sync failed — session health degraded")
		}
	}()
	// #2763 round-3 finding 1: recovery must not depend on any request.
	// The in-read fallback sync (remediationcase.ManagerSessionSource.Ready)
	// only fires when a Console workspace read arrives — but a not-ready
	// pod is removed from Service endpoints by /readyz and receives no
	// traffic, so that fallback can never run. This background retry loop
	// re-admits the pod without traffic: it periodically retries the
	// bounded cache sync until it succeeds, then flips the shared healthy
	// flag (the same one /readyz reads). It exits immediately once healthy
	// (the fast path: the one-shot 60s startup sync above succeeded) and
	// on manager shutdown.
	go sessionCacheSyncRetry(mgrCtx, mgr, healthy, logger)
	return healthy, mgrCancel
}

// sessionCacheSyncRetryInterval is the bounded retry cadence; the timeout
// bounds each individual sync attempt.
const (
	sessionCacheSyncRetryInterval = 30 * time.Second
	sessionCacheSyncRetryTimeout  = 10 * time.Second
)

// sessionCacheSyncRetry periodically retries the session cache sync until
// it succeeds, flipping the shared readiness flag so /readyz re-admits
// the pod (no request-path coupling). It stops as soon as the flag is
// healthy (startup sync succeeded — the fast path) or the manager context
// is cancelled.
func sessionCacheSyncRetry(ctx context.Context, mgr ctrl.Manager, healthy *sessionReadiness, logger logr.Logger) {
	sessionCacheSyncRetryEvery(ctx, mgr.GetCache(), healthy, sessionCacheSyncRetryInterval, sessionCacheSyncRetryTimeout, logger)
}

// sessionCacheSyncRetryEvery is the injectable-cadence core of the retry
// loop, so the recovery behavior is unit-testable without waiting 30s.
func sessionCacheSyncRetryEvery(ctx context.Context, cache cache.Cache, healthy *sessionReadiness, interval, timeout time.Duration, logger logr.Logger) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if healthy.isReady() {
				// Fast path preserved: the one-shot startup sync completed
				// within its 60s window; no retries are needed.
				return
			}
			syncCtx, syncCancel := context.WithTimeout(ctx, timeout)
			synced := cache.WaitForCacheSync(syncCtx)
			syncCancel()
			if synced {
				// The CAS setter closes the exit race: a sync returning
				// true in the same instant the manager exited cannot mark
				// a stopped manager healthy.
				if healthy.markHealthyIfRunning() {
					logger.Info("session controller cache synced (background retry) — readiness recovered without traffic")
				}
				return
			}
		}
	}
}

// preflightSessionChecks runs diagnostic checks before starting the session
// controller manager. These are non-blocking so a misconfigured cluster still
// boots the AF; SREs can diagnose from the log output and audit trail.
func preflightSessionChecks(restCfg *rest.Config, namespace string, auditor audit.Emitter, logger logr.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if !checkInvestigationSessionCRD(ctx, restCfg, auditor, logger) {
		return
	}
	checkInvestigationSessionRBAC(ctx, restCfg, namespace, auditor, logger)
}

// checkInvestigationSessionCRD verifies the InvestigationSession CRD is
// registered on the cluster, logging and auditing the result. Returns false
// (skip the RBAC check) only when the discovery client itself could not be
// created — an absent CRD is logged as a warning but does not block startup.
func checkInvestigationSessionCRD(ctx context.Context, restCfg *rest.Config, auditor audit.Emitter, logger logr.Logger) bool {
	gvr := "investigationsessions.kubernaut.ai/v1alpha1"

	dc, err := discovery.NewDiscoveryClientForConfig(restCfg)
	if err != nil {
		logger.Error(err, "pre-flight: failed to create discovery client")
		return false
	}
	resources, err := dc.ServerResourcesForGroupVersion("kubernaut.ai/v1alpha1")
	crdFound := false
	if err == nil {
		for _, r := range resources.APIResources {
			if r.Name == "investigationsessions" {
				crdFound = true
				break
			}
		}
	}
	logger.Info("pre-flight CRD discovery", "gvr", gvr, "available", crdFound)
	if !crdFound {
		logger.Info("WARNING: InvestigationSession CRD not found — session controller may fail to start")
	}
	if auditor != nil {
		auditor.Emit(ctx, &audit.Event{
			Type: audit.EventPreflightCRDCheck,
			Detail: map[string]string{
				"gvr":       gvr,
				"available": fmt.Sprintf("%t", crdFound),
			},
		})
	}
	return true
}

// checkInvestigationSessionRBAC verifies (via SelfSubjectAccessReview) that
// the current ServiceAccount can perform all verbs the session controller
// and CRDSessionService need on investigationsessions (AC-6), logging and
// auditing the result.
func checkInvestigationSessionRBAC(ctx context.Context, restCfg *rest.Config, namespace string, auditor audit.Emitter, logger logr.Logger) {
	k8s, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		logger.Error(err, "pre-flight: failed to create kubernetes client for SSAR")
		return
	}

	requiredVerbs := []string{"get", "list", "watch", "create", "update", "delete"}
	allAllowed := true
	var deniedVerbs []string
	for _, verb := range requiredVerbs {
		allowed, err := checkSSARVerb(ctx, k8s, namespace, verb, logger)
		if err != nil {
			allAllowed = false
			deniedVerbs = append(deniedVerbs, verb+"(error)")
			continue
		}
		if !allowed {
			allAllowed = false
			deniedVerbs = append(deniedVerbs, verb)
		}
	}
	if !allAllowed {
		logger.Info("WARNING: ServiceAccount lacks permissions on investigationsessions — session controller may fail",
			"denied_verbs", strings.Join(deniedVerbs, ","),
		)
	}
	if auditor != nil {
		auditor.Emit(ctx, &audit.Event{
			Type: audit.EventPreflightRBACCheck,
			Detail: map[string]string{
				"resource":     "investigationsessions",
				"namespace":    namespace,
				"all_allowed":  fmt.Sprintf("%t", allAllowed),
				"denied_verbs": strings.Join(deniedVerbs, ","),
			},
		})
	}
}

// checkSSARVerb runs a single SelfSubjectAccessReview for verb against the
// investigationsessions resource, logging the outcome.
func checkSSARVerb(ctx context.Context, k8s kubernetes.Interface, namespace, verb string, logger logr.Logger) (bool, error) {
	ssar := &authorizationv1.SelfSubjectAccessReview{
		Spec: authorizationv1.SelfSubjectAccessReviewSpec{
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Namespace: namespace,
				Verb:      verb,
				Group:     "kubernaut.ai",
				Resource:  "investigationsessions",
			},
		},
	}
	result, err := k8s.AuthorizationV1().SelfSubjectAccessReviews().Create(
		ctx, ssar, metav1.CreateOptions{},
	)
	if err != nil {
		logger.Error(err, "pre-flight RBAC check failed", "verb", verb)
		return false, err
	}
	logger.Info("pre-flight RBAC check",
		"verb", verb,
		"resource", "investigationsessions",
		"namespace", namespace,
		"allowed", result.Status.Allowed,
	)
	return result.Status.Allowed, nil
}
