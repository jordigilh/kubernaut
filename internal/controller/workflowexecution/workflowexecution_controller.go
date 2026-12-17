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

// Package workflowexecution provides the WorkflowExecution CRD controller.
//
// Business Purpose (BR-WE-003):
// WorkflowExecution orchestrates Tekton PipelineRuns for workflow execution,
// providing resource locking, exponential backoff, and comprehensive failure reporting.
//
// Key Responsibilities:
// - BR-WE-003: Monitor execution status and sync with PipelineRun
// - BR-WE-005: Generate audit trail for execution lifecycle
// - BR-WE-006: Expose Kubernetes Conditions for status tracking
// - BR-WE-008: Emit Prometheus metrics for execution outcomes
// - BR-WE-012: Apply exponential backoff for failed executions
//
// Architecture:
// - Pure Executor: Only executes workflows (routing handled by RemediationOrchestrator)
// - Status Sync: Continuously syncs WFE status with PipelineRun status
// - Failure Analysis: Detects Tekton task failures and reports detailed reasons
//
// Design Decisions:
// - DD-WE-001: Resource locking safety (prevents concurrent execution on same target)
// - DD-WE-002: Dedicated execution namespace (isolates PipelineRuns)
// - DD-WE-003: Deterministic lock names (enables resource lock persistence)
// - DD-WE-004: Exponential backoff for pre-execution failures
//
// See: docs/services/crd-controllers/03-workflowexecution/ for detailed documentation
package workflowexecution

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	workflowexecutionv1alpha1 "github.com/jordigilh/kubernaut/api/workflowexecution/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/audit"
	"github.com/jordigilh/kubernaut/pkg/shared/events"
	"github.com/jordigilh/kubernaut/pkg/shared/k8serrors"
	"github.com/jordigilh/kubernaut/pkg/shared/scope"
	"github.com/jordigilh/kubernaut/pkg/shared/workflowidentity"
	weaudit "github.com/jordigilh/kubernaut/pkg/workflowexecution/audit"
	weexecutor "github.com/jordigilh/kubernaut/pkg/workflowexecution/executor"
	"github.com/jordigilh/kubernaut/pkg/workflowexecution/metrics"
	wephase "github.com/jordigilh/kubernaut/pkg/workflowexecution/phase"
	"github.com/jordigilh/kubernaut/pkg/workflowexecution/status"
)

// ========================================
// WorkflowExecution Controller
// ADR-044: Tekton PipelineRun Delegation
// DD-WE-001: Resource Locking Safety
// DD-WE-002: Dedicated Execution Namespace
// DD-WE-003: Lock Persistence (Deterministic Name)
// ========================================

const (
	// FinalizerName is the finalizer for WorkflowExecution cleanup
	// Per finalizers-lifecycle.md: domain/resource-cleanup pattern
	FinalizerName = "workflowexecution.kubernaut.ai/workflowexecution-cleanup"

	// DefaultCooldownPeriod is the default time between executions of the same
	// workflow on the same target (BR-WE-010). RemediationOrchestrator owns the
	// active-target lock for different workflows (DD-RO-002).
	DefaultCooldownPeriod = 5 * time.Minute

	workflowExecutionUIDLabel = "kubernaut.ai/workflow-execution-uid"
)

// WorkflowExecutionReconciler reconciles a WorkflowExecution object
type WorkflowExecutionReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder

	// DD-STATUS-001: APIReader bypasses informer cache for direct API server reads.
	// Used in reconcilePending to prevent race conditions from stale cache data:
	// - Prevents duplicate audit events (cache lag between concurrent reconciles)
	// - Ensures ExecutionRef is fresh for external deletion detection
	APIReader client.Reader

	// CatalogNamespace is the trusted controller namespace for workflow-ID lookups.
	CatalogNamespace string

	// ========================================
	// V1.0 MATURITY REQUIREMENTS (SERVICE_MATURITY_REQUIREMENTS.md)
	// ========================================

	// Metrics for observability (DD-005, DD-METRICS-001)
	// Per DD-METRICS-001: Metrics MUST be dependency-injected, not global variables
	// Initialized in main.go and injected via SetupWithManager()
	Metrics *metrics.Metrics

	// ========================================
	// STATUS MANAGER (DD-PERF-001)
	// 📋 Design Decision: DD-PERF-001 | ✅ Atomic Status Updates Pattern
	// See: docs/architecture/decisions/DD-PERF-001-atomic-status-updates-mandate.md
	// ========================================
	//
	// StatusManager manages atomic status updates to reduce K8s API calls
	// Consolidates multiple status field updates into single atomic operations
	//
	// BENEFITS:
	// - 50%+ API call reduction (2 updates → 1 atomic update)
	// - Eliminates race conditions from sequential updates
	// - Reduces etcd write load and watch events
	//
	// WIRED IN: cmd/workflowexecution/main.go
	// USAGE: r.StatusManager.AtomicStatusUpdate(ctx, wfe, func() { ... })
	StatusManager *status.Manager

	// ========================================
	// WORKFLOW EXECUTION CONFIGURATION
	// ========================================

	// ExecutionNamespace is where PipelineRuns are created (DD-WE-002)
	// Default: "kubernaut-workflows"
	ExecutionNamespace string

	// CooldownPeriod prevents redundant sequential workflows (DD-WE-001)
	// Default: 5 minutes
	CooldownPeriod time.Duration

	// Failed-execution retention configuration is guarded because integration
	// tests reconfigure the live reconciler while its workers are running.
	retentionMu              sync.RWMutex
	retainFailedExecutions   bool
	failedExecutionRetention time.Duration

	// AuditStore for writing audit events (BR-WE-005, ADR-032)
	// Uses pkg/audit buffered store via Data Storage Service
	// Optional: nil disables audit (graceful degradation)
	AuditStore audit.AuditStore

	// ========================================
	// REFACTORING PATTERNS (CONTROLLER_REFACTORING_PATTERN_LIBRARY.md)
	// ========================================

	// PhaseManager manages phase state machine logic (P0: Phase State Machine)
	// Per CONTROLLER_REFACTORING_PATTERN_LIBRARY.md §1
	// Provides validated phase transitions and terminal state checking
	PhaseManager *wephase.Manager

	// AuditManager manages audit event emission (P3: Audit Manager)
	// Per CONTROLLER_REFACTORING_PATTERN_LIBRARY.md §7
	// Provides typed audit methods for better testability
	AuditManager *weaudit.Manager

	// ExecutorRegistry dispatches to the correct execution backend (BR-WE-014)
	// Maps execution engine names ("tekton", "job") to Executor implementations.
	// When nil, falls back to inline Tekton-only code path.
	ExecutorRegistry *weexecutor.Registry

	// ClientFactory routes controller-side execution-resource reads to the same
	// local/remote cluster as the selected executor (BR-FLEET-054).
	ClientFactory weexecutor.ClientFactory
}

// ReconcilerOptions groups the business-specific dependencies for the
// WorkflowExecution reconciler. Fields extracted from ctrl.Manager (Client,
// APIReader, Scheme, Recorder) are populated automatically by NewReconciler.
type ReconcilerOptions struct {
	ExecutionNamespace       string
	CatalogNamespace         string
	CooldownPeriod           time.Duration
	RetainFailedExecutions   bool
	FailedExecutionRetention time.Duration
	Metrics                  *metrics.Metrics
	StatusManager            *status.Manager
	AuditStore               audit.AuditStore
	PhaseManager             *wephase.Manager
	AuditManager             *weaudit.Manager
	ExecutorRegistry         *weexecutor.Registry
	ClientFactory            weexecutor.ClientFactory
}

// NewReconciler creates a WorkflowExecutionReconciler, extracting
// infrastructure fields (Client, APIReader, Scheme, Recorder) from the manager
// and business fields from opts. This reduces the parameter count at the call
// site from ~13 fields to 2 (mgr + opts).
func NewReconciler(mgr ctrl.Manager, opts ReconcilerOptions) *WorkflowExecutionReconciler {
	if opts.AuditManager != nil {
		opts.AuditManager.SetExecutionNamespace(opts.ExecutionNamespace)
	}
	return &WorkflowExecutionReconciler{
		Client:                   mgr.GetClient(),
		APIReader:                mgr.GetAPIReader(),
		Scheme:                   mgr.GetScheme(),
		Recorder:                 mgr.GetEventRecorderFor("workflowexecution-controller"),
		Metrics:                  opts.Metrics,
		StatusManager:            opts.StatusManager,
		ExecutionNamespace:       opts.ExecutionNamespace,
		CatalogNamespace:         opts.CatalogNamespace,
		CooldownPeriod:           opts.CooldownPeriod,
		retainFailedExecutions:   opts.RetainFailedExecutions,
		failedExecutionRetention: opts.FailedExecutionRetention,
		AuditStore:               opts.AuditStore,
		PhaseManager:             opts.PhaseManager,
		AuditManager:             opts.AuditManager,
		ExecutorRegistry:         opts.ExecutorRegistry,
		ClientFactory:            opts.ClientFactory,
	}
}

// FailedExecutionRetentionConfig returns a consistent snapshot of the
// failed-execution retention configuration.
func (r *WorkflowExecutionReconciler) FailedExecutionRetentionConfig() (bool, time.Duration) {
	r.retentionMu.RLock()
	defer r.retentionMu.RUnlock()
	return r.retainFailedExecutions, r.failedExecutionRetention
}

// SetFailedExecutionRetention updates the failed-execution retention
// configuration atomically for subsequent reconciles.
func (r *WorkflowExecutionReconciler) SetFailedExecutionRetention(retain bool, retention time.Duration) {
	r.retentionMu.Lock()
	defer r.retentionMu.Unlock()
	r.retainFailedExecutions = retain
	r.failedExecutionRetention = retention
}

// executionClientFor returns the cluster-aware execution-resource client used
// by controller-side existence and collision checks. Direct unit/integration
// reconcilers without a factory retain the local client fallback.
func (r *WorkflowExecutionReconciler) executionClientFor(ctx context.Context, clusterID string) (weexecutor.ExecutorClient, error) {
	if r.ClientFactory != nil {
		return r.ClientFactory.ClientFor(ctx, clusterID)
	}
	if r.Client == nil {
		return nil, fmt.Errorf("execution client is not configured")
	}
	return r.Client, nil
}

// ========================================
// RBAC Markers
// ========================================

//+kubebuilder:rbac:groups=kubernaut.ai,resources=workflowexecutions,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=kubernaut.ai,resources=workflowexecutions/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=kubernaut.ai,resources=workflowexecutions/finalizers,verbs=update
//+kubebuilder:rbac:groups=tekton.dev,resources=pipelineruns,verbs=get;list;watch;create;delete
//+kubebuilder:rbac:groups=tekton.dev,resources=taskruns,verbs=get;list;watch
//+kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=kubernaut.ai,resources=remediationrequests,verbs=get;list;watch
// BR-WORKFLOW-008 (Issue #1481): "watch" is required even though the
// reconciler only calls List() -- the manager's cached client establishes
// an Informer for any type it reads, and that Informer needs list+watch to
// sync, regardless of which verb application code exercises directly.
//+kubebuilder:rbac:groups="",resources=events,verbs=create;patch;get;list;watch

// Reconcile handles WorkflowExecution reconciliation
// Phase-based reconciliation per implementation plan
func (r *WorkflowExecutionReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// Fetch the WorkflowExecution instance
	var wfe workflowexecutionv1alpha1.WorkflowExecution
	if err := r.Get(ctx, req.NamespacedName, &wfe); err != nil {
		// Ignore not-found errors (deleted before reconcile)
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	logger.Info("Reconciling WorkflowExecution",
		"workflow_execution_name", wfe.Name,
		"workflow_execution_namespace", wfe.Namespace,
		"phase", wfe.Status.Phase,
	)

	// Issue #2833 review round 2, finding 4: recover an unrecorded mandatory
	// transition audit BEFORE the parent-cancellation gate — a parent that
	// stops looking cancelled (or a lost controller ownerRef on a NotFound
	// parent) must not strand the unrecorded event: BR-AUDIT-005's recovery
	// contract is "retried until true" for EVERY Cancelling/Cancelled WFE,
	// independent of why the reconcile happened.
	//
	// Issue #2833 remediation A3 (CodeRabbit #4905414488): the hoisted retry
	// is NON-FATAL — a fatal return here aborted the reconcile and stalled
	// backend stop-verification during a DS outage. A failed retry is logged
	// and the reconcile continues; the F-04 bounded requeue (applied at the
	// exit points below via withTransitionAuditRequeue) guarantees the
	// pending condition cannot stall at False: an exhausted-budget Cancelling
	// WFE has no other requeue source (GenerationChangedPredicate filters
	// status-only updates; exhaustion returns handled without error).
	auditRetryErr := r.retryUnrecordedTransitionAudit(ctx, &wfe, logger)
	if auditRetryErr != nil {
		logger.Error(auditRetryErr, "Retrying unrecorded phase-transition audit failed; continuing reconcile (non-fatal)",
			"phase", wfe.Status.Phase, "wfe", wfe.Name)
	}

	if result, handled, err := r.reconcileParentCancellation(ctx, &wfe, logger); err != nil || handled {
		return withTransitionAuditRequeue(result, err, auditRetryErr)
	}

	// ========================================
	// Handle Deletion
	// ========================================
	if !wfe.DeletionTimestamp.IsZero() {
		result, err := r.ReconcileDelete(ctx, &wfe)
		return withTransitionAuditRequeue(result, err, auditRetryErr)
	}

	if err := r.verifyPendingWorkflowIdentity(ctx, &wfe); err != nil {
		logger.Error(err, "Workflow identity verification failed before reconciliation")
		return ctrl.Result{}, err
	}

	// ========================================
	// DD-CONTROLLER-001 v4.0: Pending-phase ObservedGeneration skip REMOVED.
	// Cooldown (BR-WE-009) uses RequeueAfter during Pending; the skip was
	// blocking those retries and permanently stalling WFEs (#374, #375).
	// GenerationChangedPredicate already filters status-only watch duplicates.
	// ========================================

	// ========================================
	// Add Finalizer (if not present)
	// ========================================
	if !controllerutil.ContainsFinalizer(&wfe, FinalizerName) {
		logger.Info("Adding finalizer", "finalizer", FinalizerName)
		controllerutil.AddFinalizer(&wfe, FinalizerName)
		if err := r.Update(ctx, &wfe); err != nil {
			logger.Error(err, "Failed to add finalizer")
			return ctrl.Result{}, err
		}
		// Requeue after adding finalizer
		return ctrl.Result{Requeue: true}, nil
	}

	// ========================================
	// Phase-Based Reconciliation
	// Per Controller Refactoring Pattern Library:
	// - P1: Terminal State Logic (phase.IsTerminal)
	// - P0: Phase State Machine (phase.ValidTransitions)
	// ========================================

	// Terminal states are processed by ReconcileTerminal for cooldown tracking,
	// then no further reconciliation occurs
	switch wfe.Status.Phase {
	case "", workflowexecutionv1alpha1.PhasePending:
		return r.reconcilePending(ctx, &wfe)
	case workflowexecutionv1alpha1.PhaseRunning:
		return r.reconcileRunning(ctx, &wfe)
	case workflowexecutionv1alpha1.PhaseCancelling,
		workflowexecutionv1alpha1.PhaseCancelled:
		// Cancellation is handled before phase dispatch so backend termination
		// is verified before the child reaches Cancelled. Keep these explicit
		// cases total for status-only events and restarts. A failed hoisted
		// audit retry carries its bounded requeue here (A3 [F-04]): this
		// dispatch is the only exit a Cancelling WFE reaches when its parent
		// no longer reports a stop request.
		return withTransitionAuditRequeue(ctrl.Result{}, nil, auditRetryErr)
	case workflowexecutionv1alpha1.PhaseCompleted, workflowexecutionv1alpha1.PhaseFailed:
		// P1: Terminal State Logic - ReconcileTerminal handles cooldown, then returns
		// This prevents unnecessary reconciliation of terminal resources
		if wephase.IsTerminal(wephase.Phase(wfe.Status.Phase)) {
			return r.ReconcileTerminal(ctx, &wfe)
		}
	// V1.0: PhaseSkipped removed - RO handles routing (DD-RO-002)
	default:
		logger.Error(nil, "Unknown phase", "phase", wfe.Status.Phase)
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}

	// Should never reach here
	return ctrl.Result{}, nil
}

// transitionAuditRequeueInterval bounds the requeue carried by a failed
// hoisted transition-audit retry (Issue #2833 remediation A3, plan F-04):
// long enough not to hot-loop against a DS outage, short enough that the
// pending PhaseTransitionAuditRecorded condition's "retried until true"
// contract stays responsive.
const transitionAuditRequeueInterval = 2 * time.Minute

// withTransitionAuditRequeue applies the F-04 bounded requeue to an otherwise
// requeue-less successful result when the hoisted transition-audit retry
// failed: without it, an exhausted-budget Cancelling WFE (whose status-only
// updates GenerationChangedPredicate filters, and whose exhaustion path
// returns handled without error) would never reconcile again and the pending
// condition would stall at False forever. Errors keep controller-runtime's
// own exponential backoff; an existing Requeue/RequeueAfter is never
// downgraded.
func withTransitionAuditRequeue(result ctrl.Result, reconcileErr, auditRetryErr error) (ctrl.Result, error) {
	if auditRetryErr == nil || reconcileErr != nil || result.Requeue || result.RequeueAfter > 0 {
		return result, reconcileErr
	}
	result.RequeueAfter = transitionAuditRequeueInterval
	return result, nil
}

// verifyPendingWorkflowIdentity protects the first reconciliation of an
// unfinalized WFE from a stale or missing catalog object. Once the finalizer is
// present, reconcilePending performs the full verified lookup on each retry.
func (r *WorkflowExecutionReconciler) verifyPendingWorkflowIdentity(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution) error {
	if wfe.Status.Phase != "" && wfe.Status.Phase != workflowexecutionv1alpha1.PhasePending {
		return nil
	}
	if controllerutil.ContainsFinalizer(wfe, FinalizerName) {
		return nil
	}
	if err := workflowidentity.Verify(ctx, r.APIReader, r.CatalogNamespace, wfe.Spec.WorkflowRef.WorkflowID); err != nil {
		return fmt.Errorf("verify workflow before reconciliation: %w", err)
	}
	return nil
}

// ========================================
// SetupWithManager sets up the controller with the Manager
// ========================================
func (r *WorkflowExecutionReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := registerTargetResourceIndex(mgr); err != nil {
		return err
	}
	if err := registerWorkflowExecutionUIDIndex(mgr); err != nil {
		return err
	}

	ctrlBuilder := ctrl.NewControllerManagedBy(mgr).
		For(&workflowexecutionv1alpha1.WorkflowExecution{}).
		// WE-BUG-001: Prevent duplicate reconciles from status-only updates
		// Use GenerationChangedPredicate to only reconcile on spec changes
		// Status updates (PipelineRunStatus) are informational and don't require reconciliation
		// Rationale: Controller only needs to act on spec changes, not status updates
		WithEventFilter(workflowExecutionEventPredicate())

	ctrlBuilder = ctrlBuilder.WatchesRawSource(source.Kind(mgr.GetCache(), &remediationv1.RemediationRequest{},
		handler.TypedEnqueueRequestsFromMapFunc(mapRemediationRequestToWorkflowExecution),
	))

	// BR-WE-014: Only watch PipelineRuns if Tekton CRDs are installed.
	// This is a runtime optimization - if Tekton is not installed, the controller
	// still works for "job" engine workflows via polling (RequeueAfter).
	// If a workflow uses executionEngine: "tekton", the operator must ensure Tekton is installed.
	_, tektonDiscoveryErr := mgr.GetRESTMapper().RESTMapping(
		schema.GroupKind{Group: "tekton.dev", Kind: "PipelineRun"}, "v1",
	)
	if tektonDiscoveryErr == nil {
		// Watch PipelineRuns in execution namespace (cross-namespace via label)
		// Only watch PipelineRuns with our label to avoid unnecessary reconciles
		// Watch for status updates (not just metadata changes)
		ctrlBuilder = ctrlBuilder.Watches(
			&tektonv1.PipelineRun{},
			handler.EnqueueRequestsFromMapFunc(r.FindWFEForOwnedResource),
			builder.WithPredicates(ownedResourceLabelPredicate()),
		)
	}

	// BR-WE-014: Watch Jobs for immediate completion detection.
	// Without this, the Job engine relies on RequeueAfter polling (10s),
	// causing slow completion detection and flaky integration tests.
	// Jobs use the same labeling convention as PipelineRuns, so the
	// same mapper function (FindWFEForOwnedResource) works for both.
	ctrlBuilder = ctrlBuilder.Watches(
		&batchv1.Job{},
		handler.EnqueueRequestsFromMapFunc(r.FindWFEForOwnedResource),
		builder.WithPredicates(ownedResourceLabelPredicate()),
	)

	return ctrlBuilder.Complete(r)
}

// registerTargetResourceIndex creates the index on spec.targetResource used
// for O(1) lock checks (DD-WE-003). Extracted from SetupWithManager (Wave 6
// 6e-ii GREEN: funlen remediation) — pure code motion, no behavior change.
func registerTargetResourceIndex(mgr ctrl.Manager) error {
	// NOTE: This index may already exist if RO controller was set up first.
	// Both controllers need this index for routing/locking, so if it exists, we're good.
	if err := mgr.GetFieldIndexer().IndexField(
		context.Background(),
		&workflowexecutionv1alpha1.WorkflowExecution{},
		"spec.targetResource",
		func(obj client.Object) []string {
			wfe, ok := obj.(*workflowexecutionv1alpha1.WorkflowExecution)
			if !ok {
				return nil
			}
			return []string{wfe.Spec.TargetResource}
		},
	); err != nil {
		// Ignore "indexer conflict" error - if RO controller created this index first, we're good
		// Both controllers need this index anyway (WE for locking, RO for routing)
		if !k8serrors.IsIndexerConflict(err) {
			return fmt.Errorf("failed to create field index on spec.targetResource: %w", err)
		}
		// Index already exists - safe to continue
	}
	return nil
}

func registerWorkflowExecutionUIDIndex(mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(
		context.Background(),
		&workflowexecutionv1alpha1.WorkflowExecution{},
		"metadata.uid",
		func(obj client.Object) []string {
			wfe, ok := obj.(*workflowexecutionv1alpha1.WorkflowExecution)
			if !ok || wfe.UID == "" {
				return nil
			}
			return []string{string(wfe.UID)}
		},
	); err != nil && !k8serrors.IsIndexerConflict(err) {
		return fmt.Errorf("failed to create field index on metadata.uid: %w", err)
	}
	return nil
}

// hasWorkflowExecutionLabel reports whether the given labels carry the
// kubernaut.ai/workflow-execution marker used by owned PipelineRuns/Jobs.
func hasWorkflowExecutionLabel(labels map[string]string) bool {
	if labels == nil {
		return false
	}
	_, hasLabel := labels["kubernaut.ai/workflow-execution"]
	return hasLabel
}

// ownedResourceLabelPredicate builds the predicate used to filter PipelineRun
// and Job watch events down to those owned by a WorkflowExecution. Both
// executors label their owned resources identically (see
// hasWorkflowExecutionLabel), so one predicate serves both watches.
// Extracted from SetupWithManager (Wave 6 6e-ii GREEN: funlen remediation)
// — pure code motion, no behavior change. Issue #1530 (dupl): previously
// duplicated as workflowExecutionLabelPredicate (PipelineRun) and
// jobLabelPredicate (Job), which were byte-identical.
func ownedResourceLabelPredicate() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			return hasWorkflowExecutionLabel(e.Object.GetLabels())
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			// Watch for status updates on labeled PipelineRuns/Jobs
			return hasWorkflowExecutionLabel(e.ObjectNew.GetLabels())
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			return hasWorkflowExecutionLabel(e.Object.GetLabels())
		},
		GenericFunc: func(e event.GenericEvent) bool {
			return hasWorkflowExecutionLabel(e.Object.GetLabels())
		},
	}
}

// ========================================
// FindWFEForOwnedResource maps owned resource events (PipelineRun, Job) to WorkflowExecution reconcile requests.
// Both executors label their resources with kubernaut.ai/workflow-execution and kubernaut.ai/source-namespace.
// ========================================
func (r *WorkflowExecutionReconciler) FindWFEForOwnedResource(ctx context.Context, obj client.Object) []reconcile.Request {
	labels := obj.GetLabels()
	if labels == nil {
		return nil
	}

	wfeName := labels["kubernaut.ai/workflow-execution"]
	sourceNS := labels["kubernaut.ai/source-namespace"]
	wfeUID := labels[workflowExecutionUIDLabel]
	if wfeUID != "" {
		if r.Client == nil {
			return nil
		}
		wfeList := &workflowexecutionv1alpha1.WorkflowExecutionList{}
		listOpts := []client.ListOption{client.MatchingFields{"metadata.uid": wfeUID}}
		if sourceNS != "" {
			listOpts = append(listOpts, client.InNamespace(sourceNS))
		}
		if err := r.List(ctx, wfeList, listOpts...); err == nil && len(wfeList.Items) == 1 {
			wfe := &wfeList.Items[0]
			return []reconcile.Request{{
				NamespacedName: types.NamespacedName{Name: wfe.Name, Namespace: wfe.Namespace},
			}}
		}
		// A present UID label that cannot resolve uniquely must fail closed;
		// mutable/truncated name metadata cannot safely select a different WFE.
		return nil
	}

	if annotationName := obj.GetAnnotations()["kubernaut.ai/workflow-execution"]; annotationName != "" {
		wfeName = annotationName
	}

	if wfeName == "" || sourceNS == "" {
		return nil
	}

	return []reconcile.Request{{
		NamespacedName: types.NamespacedName{
			Name:      wfeName,
			Namespace: sourceNS,
		},
	}}
}

// ========================================
// Day 8: Spec Validation
// Per controller-implementation.md
// ========================================

// ValidateSpec validates the WorkflowExecution spec
// Returns error if validation fails (ConfigurationError reason)
func (r *WorkflowExecutionReconciler) ValidateSpec(wfe *workflowexecutionv1alpha1.WorkflowExecution) error {
	// Validate container image is required
	if wfe.Spec.WorkflowRef.ExecutionBundle == "" {
		return fmt.Errorf("workflowRef.executionBundle is required")
	}
	if wfe.Spec.WorkflowRef.ExecutionEngine != executionEngineAnsible {
		if _, err := name.ParseReference(wfe.Spec.WorkflowRef.ExecutionBundle); err != nil {
			return fmt.Errorf("workflowRef.executionBundle must be a valid OCI image reference: %w", err)
		}
	}

	// Validate target resource is required
	if wfe.Spec.TargetResource == "" {
		return fmt.Errorf("targetResource is required")
	}

	// DD-WE-010: New Job-backed WFEs require both immutable RR identity fields.
	// The Job name is derived from the RR name, while the UID remains available
	// in labels/annotations and audit correlation. Existing WFEs with a recorded
	// ExecutionRef are allowed through for migration and may use the UID fallback.
	if wfe.Spec.WorkflowRef.ExecutionEngine == executionEngineJob &&
		wfe.Status.ExecutionRef == nil {
		if wfe.Spec.RemediationRequestRef.Name == "" {
			return fmt.Errorf("remediationRequestRef.name is required for new Job execution")
		}
		if wfe.Spec.RemediationRequestRef.UID == "" {
			return fmt.Errorf("remediationRequestRef.uid is required for new Job execution")
		}
	}

	// Validate targetResource as the canonical resource identity (#2658):
	//   namespaced:      namespace/group/version/Kind/name
	//   cluster-scoped:  group/version/Kind/name
	// The core group renders as "core"; an unestablished apiVersion renders
	// "unresolved/unresolved". scope.ParseTargetIdentity validates every slot
	// (kind shape, DNS1123 name, DNS1123 group, version shape), so a
	// mis-split or legacy string can never be accepted as a target.
	if _, _, _, _, err := scope.ParseTargetIdentity(wfe.Spec.TargetResource); err != nil {
		return fmt.Errorf("targetResource must be in format {namespace}/{group}/{version}/{Kind}/{Name} (namespaced) or {group}/{version}/{Kind}/{Name} (cluster-scoped): %w", err)
	}

	return nil
}

// ========================================
// DD-EVENT-001 v1.1: K8s Event Emission Helpers
// BR-WE-095: K8s Event Observability for WorkflowExecution Controller
// ========================================

// emitPhaseTransition emits a PhaseTransition breadcrumb event for WFE phase changes.
func (r *WorkflowExecutionReconciler) emitPhaseTransition(wfe *workflowexecutionv1alpha1.WorkflowExecution, from, to string) {
	r.Recorder.Event(wfe, corev1.EventTypeNormal, events.EventReasonPhaseTransition,
		fmt.Sprintf("Phase transition: %s → %s", from, to))
}

// engineGuidance returns a human-readable remediation hint for a missing engine (Issue #868).
func engineGuidance(engine string) string {
	switch engine {
	case workflowexecutionv1alpha1.ExecutionEngineTekton:
		return `install Tekton Pipelines CRDs or use executionEngine: "job"`
	case executionEngineAnsible:
		return "configure ansible section in workflowexecution config"
	default:
		return "check controller configuration and logs"
	}
}

// mapExecutorReasonToCRDEnum maps engine-specific failure reasons (e.g., AWXJobFailed)
// to the CRD-validated FailureReason enum values.
func mapExecutorReasonToCRDEnum(reason string) string {
	switch reason {
	case "AWXJobFailed", "AWXJobError":
		return workflowexecutionv1alpha1.FailureReasonTaskFailed
	case "AWXJobCanceled":
		return workflowexecutionv1alpha1.FailureReasonTaskFailed
	case "JobFailed":
		return workflowexecutionv1alpha1.FailureReasonTaskFailed
	case "DeadlineExceeded":
		// BR-WORKFLOW-008: a Job's ActiveDeadlineSeconds elapsing (e.g. because
		// a Pod could never mount a missing Secret/ConfigMap dependency, #1481)
		// surfaces here as the Job condition reason.
		return workflowexecutionv1alpha1.FailureReasonDeadlineExceeded
	default:
		return workflowexecutionv1alpha1.FailureReasonUnknown
	}
}
