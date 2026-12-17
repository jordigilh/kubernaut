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

// Running/Terminal/Delete lifecycle reconciliation logic, split out of
// workflowexecution_controller.go per GO-ANTIPATTERN-AUDIT-2026-07-01 Wave 2
// (issue #1520) to keep the file under the 700-line convention threshold.
// Pure structural move — no behavior change.
package workflowexecution

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	workflowexecutionv1alpha1 "github.com/jordigilh/kubernaut/api/workflowexecution/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/shared/cancellation"
	"github.com/jordigilh/kubernaut/pkg/shared/events"
	weconditions "github.com/jordigilh/kubernaut/pkg/workflowexecution"
	weexecutor "github.com/jordigilh/kubernaut/pkg/workflowexecution/executor"
)

// ========================================
// reconcileRunning - Handle Running phase
// Day 5: Status synchronization
// ========================================
func (r *WorkflowExecutionReconciler) reconcileRunning(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// Issue #518/#1661 Change 11f: defensive guard against WFEs whose
	// spec.workflowRef lacks an execution engine (should be unreachable --
	// RO validates this before WFE creation).
	if engineErr := r.validateExecutionEngineResolved(wfe); engineErr != nil {
		logger.Error(engineErr, "Failed to resolve execution engine during Running phase")
		return r.MarkFailed(ctx, wfe, nil)
	}
	logger.Info("Reconciling Running phase", "engine", wfe.Spec.WorkflowRef.ExecutionEngine)

	// ========================================
	// Step 1: Get execution status via executor dispatch (BR-WE-014)
	// ========================================
	exec, err := r.ExecutorRegistry.Get(wfe.Spec.WorkflowRef.ExecutionEngine)
	if err != nil {
		logger.Error(err, "Unsupported execution engine during Running phase")
		return r.MarkFailed(ctx, wfe, nil)
	}

	result, getErr := exec.GetStatus(ctx, wfe, r.ExecutionNamespace)
	if getErr != nil {
		if apierrors.IsNotFound(getErr) {
			logger.Error(getErr, "Execution resource not found - deleted externally",
				"engine", wfe.Spec.WorkflowRef.ExecutionEngine)
			return r.MarkFailed(ctx, wfe, nil)
		}
		if errors.Is(getErr, weexecutor.ErrExecutionIdentityMismatch) {
			logger.Error(getErr, "Execution resource identity mismatch - failing closed")
			return r.MarkFailed(ctx, wfe, nil, &workflowexecutionv1alpha1.ExecutionStatusSummary{
				Status:  corev1.ConditionFalse,
				Reason:  workflowexecutionv1alpha1.FailureReasonConfigurationError,
				Message: getErr.Error(),
			})
		}
		return ctrl.Result{}, getErr
	}

	// ========================================
	// Step 2: Map execution result to WFE phase
	// ExecutionStatus is passed into Mark* methods to survive AtomicStatusUpdate refetch
	// ========================================
	if res, err, handled := r.handleRunningExecutionResult(ctx, wfe, result, logger); handled {
		return res, err
	}

	// ========================================
	// Step 4: Update status with current progress
	// ========================================
	if err := r.updateStatus(ctx, wfe, "current progress"); err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
}

// handleRunningExecutionResult maps a Running-phase executor result to the
// WFE's terminal Mark* transition (BR-WE-014): Completed/Failed results are
// dispatched to MarkCompleted/MarkFailed (with a best-effort Tekton
// PipelineRun fetch for annotation purposes), while any other phase is left
// unhandled (handled=false) so the caller continues the still-running path.
// Extracted from reconcileRunning (Wave 6 6e-ii GREEN: funlen remediation) —
// pure code motion, no behavior change.
func (r *WorkflowExecutionReconciler) handleRunningExecutionResult(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution, result *weexecutor.ExecutionResult, logger logr.Logger) (ctrl.Result, error, bool) {
	switch result.Phase {
	case workflowexecutionv1alpha1.PhaseCompleted:
		logger.Info("Execution succeeded", "engine", wfe.Spec.WorkflowRef.ExecutionEngine)
		pr := r.fetchTektonPipelineRunForMark(ctx, wfe)
		res, err := r.MarkCompleted(ctx, wfe, pr, result.Summary)
		return res, err, true

	case workflowexecutionv1alpha1.PhaseFailed:
		logger.Info("Execution failed", "engine", wfe.Spec.WorkflowRef.ExecutionEngine, "reason", result.Reason)
		r.cleanupEphemeralExecutionResources(ctx, wfe, logger)
		pr := r.fetchTektonPipelineRunForMark(ctx, wfe)
		res, err := r.MarkFailed(ctx, wfe, pr, result.Summary)
		return res, err, true

	default:
		// Still running - update conditions and requeue
		logger.V(1).Info("Execution still running", "reason", result.Reason, "engine", wfe.Spec.WorkflowRef.ExecutionEngine)
		weconditions.SetExecutionRunning(wfe, true,
			weconditions.ReasonExecutionStarted,
			fmt.Sprintf("Execution running (%s: %s)", wfe.Spec.WorkflowRef.ExecutionEngine, result.Reason))
		return ctrl.Result{}, nil, false
	}
}

func (r *WorkflowExecutionReconciler) cleanupEphemeralExecutionResources(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution, logger logr.Logger) {
	if r.ExecutorRegistry == nil {
		return
	}
	exec, err := r.ExecutorRegistry.Get(wfe.Spec.WorkflowRef.ExecutionEngine)
	if err != nil || exec == nil {
		return
	}
	cleaner, ok := exec.(weexecutor.EphemeralResourceCleaner)
	if !ok {
		return
	}
	if err := cleaner.CleanupEphemeralResources(ctx, wfe, r.ExecutionNamespace); err != nil {
		logger.Error(err, "Failed to cleanup ephemeral execution resources after terminal failure", "engine", exec.Engine())
	}
}

// fetchTektonPipelineRunForMark best-effort fetches the Tekton PipelineRun
// backing wfe (when the execution engine is tekton) for inclusion in the
// terminal Mark* audit/status payload; returns nil when the engine isn't
// tekton or the fetch fails (Mark* methods gracefully handle a nil
// PipelineRun). Extracted from reconcileRunning (Wave 6 6e-ii GREEN: funlen
// remediation) — pure code motion, no behavior change.
func (r *WorkflowExecutionReconciler) fetchTektonPipelineRunForMark(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution) *tektonv1.PipelineRun {
	if wfe.Spec.WorkflowRef.ExecutionEngine != workflowexecutionv1alpha1.ExecutionEngineTekton {
		return nil
	}
	executionClient, clientErr := r.executionClientFor(ctx, wfe.Spec.ClusterID)
	if clientErr != nil {
		return nil
	}
	var pr tektonv1.PipelineRun
	pr.SetGroupVersionKind(tektonv1.SchemeGroupVersion.WithKind("PipelineRun"))
	if err := executionClient.Get(ctx, client.ObjectKey{
		Name:      wfe.Status.ExecutionRef.Name,
		Namespace: r.ExecutionNamespace,
	}, &pr); err != nil {
		return nil
	}
	return &pr
}

// ========================================
// ReconcileTerminal - Handle Completed/Failed phases
// Day 6: Cooldown enforcement and cleanup
// DD-WE-003: Lock Persistence (Deterministic Name)
// ========================================
func (r *WorkflowExecutionReconciler) ReconcileTerminal(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// Issue #518: Lazy resolution for pre-migration WFEs (non-fatal for terminal phase).
	if engineErr := r.validateExecutionEngineResolved(wfe); engineErr != nil {
		logger.V(1).Info("Could not resolve execution engine in terminal phase (non-fatal)", "error", engineErr)
	}
	logger.Info("Reconciling Terminal phase", "phase", wfe.Status.Phase)

	// A terminal transition persists the phase before emitting its audit event.
	// If the audit write fails, the error causes a retry, but the next reconcile
	// enters this terminal path rather than MarkCompleted/MarkFailed again. Retry
	// the missing terminal audit here until AuditRecorded is true (ADR-032,
	// BR-AUDIT-005). Minimal unit reconcilers without status/audit managers retain
	// their cleanup-only behavior; production wiring supplies both managers.
	if r.AuditManager != nil && r.StatusManager != nil &&
		!weconditions.IsConditionTrue(wfe, weconditions.ConditionAuditRecorded) {
		var auditFn func(context.Context, *workflowexecutionv1alpha1.WorkflowExecution) error
		eventName := "workflow.failed"
		if wfe.Status.Phase == workflowexecutionv1alpha1.PhaseCompleted {
			eventName = "workflow.completed"
			auditFn = r.AuditManager.RecordWorkflowCompleted
		} else {
			auditFn = r.AuditManager.RecordWorkflowFailed
		}
		if err := r.recordTerminalAudit(ctx, wfe, eventName, auditFn, logger); err != nil {
			return ctrl.Result{}, err
		}
	}

	// WE-H3: No completion time in terminal phase means we can't calculate cooldown,
	// but we must still release execution resources. Set completionTime now so cleanup proceeds.
	if wfe.Status.CompletionTime == nil {
		logger.Info("No completion time set in terminal phase — setting now to unblock cleanup")
		now := metav1.Now()
		wfe.Status.CompletionTime = &now
	}

	if remaining, retain := r.failedExecutionRetentionRemaining(wfe); retain && remaining > 0 {
		logger.V(1).Info("Retaining failed execution resource",
			"remaining", remaining,
			"targetResource", wfe.Spec.TargetResource,
		)
		return ctrl.Result{RequeueAfter: remaining}, nil
	}

	// Get cooldown period (use default if not set)
	cooldown := r.CooldownPeriod
	if cooldown == 0 {
		cooldown = DefaultCooldownPeriod
	}

	// Calculate elapsed time since completion
	elapsed := time.Since(wfe.Status.CompletionTime.Time)

	// Wait for cooldown before releasing lock
	if elapsed < cooldown {
		remaining := cooldown - elapsed
		logger.V(1).Info("Waiting for cooldown",
			"remaining", remaining,
			"targetResource", wfe.Spec.TargetResource,
		)
		return ctrl.Result{RequeueAfter: remaining}, nil
	}

	// Cooldown expired - delete execution resource to release lock
	// DD-WE-003: Use deterministic name for atomic locking
	if err := r.releaseExecutionLock(ctx, wfe, cooldown, logger); err != nil {
		return ctrl.Result{}, err
	}

	// Emit LockReleased event
	r.Recorder.Event(wfe, corev1.EventTypeNormal, events.EventReasonLockReleased,
		fmt.Sprintf("Lock released for %s after cooldown", wfe.Spec.TargetResource))

	return ctrl.Result{}, nil
}

// failedExecutionRetentionRemaining reports whether a failed WFE is within the
// configured retention window and how long remains (BR-WE-019, AU-11).
func (r *WorkflowExecutionReconciler) failedExecutionRetentionRemaining(wfe *workflowexecutionv1alpha1.WorkflowExecution) (time.Duration, bool) {
	retainFailedExecutions, failedExecutionRetention := r.FailedExecutionRetentionConfig()
	if !retainFailedExecutions || failedExecutionRetention <= 0 || wfe.Status.Phase != workflowexecutionv1alpha1.PhaseFailed {
		return 0, false
	}
	var anchor time.Time
	switch {
	case wfe.Status.CompletionTime != nil:
		anchor = wfe.Status.CompletionTime.Time
	case !wfe.DeletionTimestamp.IsZero():
		anchor = wfe.DeletionTimestamp.Time
	default:
		return 0, false
	}
	remaining := failedExecutionRetention - time.Since(anchor)
	if remaining <= 0 {
		return 0, true
	}
	return remaining, true
}

// releaseExecutionLock deletes the execution resource to release the
// DD-WE-003 deterministic-name lock once cooldown has expired, dispatching
// to the ExecutorRegistry when configured, or falling back to inline Tekton
// PipelineRun cleanup otherwise. Extracted from ReconcileTerminal (Wave 6
// 6e-ii GREEN: funlen/nestif remediation) — pure code motion, no behavior
// change.
func (r *WorkflowExecutionReconciler) releaseExecutionLock(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution, cooldown time.Duration, logger logr.Logger) error {
	if r.ExecutorRegistry == nil {
		return r.releaseExecutionLockFallback(ctx, wfe, cooldown, logger)
	}
	return r.releaseExecutionLockViaExecutor(ctx, wfe, cooldown, logger)
}

// releaseExecutionLockViaExecutor dispatches lock release through the
// ExecutorRegistry (BR-WE-014). Extracted from ReconcileTerminal (Wave 6
// 6e-ii GREEN: funlen/nestif remediation) — pure code motion, no behavior
// change.
func (r *WorkflowExecutionReconciler) releaseExecutionLockViaExecutor(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution, cooldown time.Duration, logger logr.Logger) error {
	exec, execErr := r.ExecutorRegistry.Get(wfe.Spec.WorkflowRef.ExecutionEngine)
	if execErr != nil {
		logger.Error(execErr, "Unknown engine during cooldown cleanup, skipping",
			"engine", wfe.Spec.WorkflowRef.ExecutionEngine)
		return nil
	}
	if exec == nil {
		return nil
	}

	if err := exec.Cleanup(ctx, wfe, r.ExecutionNamespace); err != nil {
		logger.Error(err, "Failed to cleanup execution resource after cooldown",
			"engine", exec.Engine())
		// DD-EVENT-001 v1.1: Emit CleanupFailed event (P4: Error Path)
		r.Recorder.Event(wfe, corev1.EventTypeWarning, events.EventReasonCleanupFailed,
			fmt.Sprintf("Cleanup failed after cooldown: %v", err))
		return err
	}
	logger.Info("Lock released after cooldown",
		"targetResource", wfe.Spec.TargetResource,
		"engine", exec.Engine(),
		"cooldownPeriod", cooldown,
	)
	return nil
}

// releaseExecutionLockFallback performs inline Tekton PipelineRun cleanup
// when the ExecutorRegistry is not configured. Extracted from
// ReconcileTerminal (Wave 6 6e-ii GREEN: funlen/nestif remediation) — pure
// code motion, no behavior change.
func (r *WorkflowExecutionReconciler) releaseExecutionLockFallback(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution, cooldown time.Duration, logger logr.Logger) error {
	prName := weexecutor.ExecutionResourceName(wfe.Spec.TargetResource)
	executionClient, clientErr := r.executionClientFor(ctx, wfe.Spec.ClusterID)
	if clientErr != nil {
		return fmt.Errorf("get execution client for PipelineRun cleanup: %w", clientErr)
	}
	var existing tektonv1.PipelineRun
	existing.SetGroupVersionKind(tektonv1.SchemeGroupVersion.WithKind("PipelineRun"))
	err := executionClient.Get(ctx, client.ObjectKey{Name: prName, Namespace: r.ExecutionNamespace}, &existing)
	if err != nil && !apierrors.IsNotFound(err) {
		logger.Error(err, "Failed to get PipelineRun for ownership check")
		return err
	}
	if err == nil && existing.Labels["kubernaut.ai/workflow-execution"] == wfe.Name {
		if delErr := executionClient.Delete(ctx, &existing); delErr != nil && !apierrors.IsNotFound(delErr) {
			logger.Error(delErr, "Failed to delete PipelineRun after cooldown")
			return delErr
		}
	}
	logger.Info("Lock released after cooldown",
		"targetResource", wfe.Spec.TargetResource,
		"cooldownPeriod", cooldown,
	)
	return nil
}

// ========================================
// CheckCooldownActive checks if cooldown is active for a workflow/target pair
// in a specific execution cluster (BR-WE-010, BR-FLEET-004).
// Returns (remaining duration, is active)
// currentWFEName format: "namespace/name" to uniquely identify the current WFE
// ========================================
func (r *WorkflowExecutionReconciler) CheckCooldownActive(ctx context.Context, targetResource, workflowID, clusterID, currentWFEKey string) (time.Duration, bool) {
	logger := log.FromContext(ctx)

	// Get cooldown period (use default if not set)
	cooldown := r.CooldownPeriod
	if cooldown == 0 {
		cooldown = DefaultCooldownPeriod
	}

	// Query all WorkflowExecutions with the same targetResource, then scope the
	// defense-in-depth cooldown to the same workflow ID below.
	// Retry up to 3 times with short backoff to tolerate transient informer/API
	// pressure in resource-constrained environments (e.g., Kind CI clusters).
	// Only fail-closed if ALL attempts fail (DD-WE-001 compliance).
	wfeList := &workflowexecutionv1alpha1.WorkflowExecutionList{}
	const maxAttempts = 3
	var listErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		listErr = r.List(ctx, wfeList, client.MatchingFields{"spec.targetResource": targetResource})
		if listErr == nil {
			break
		}
		if attempt < maxAttempts {
			time.Sleep(50 * time.Millisecond)
		}
	}
	if listErr != nil {
		logger.Error(listErr, "Failed to list WorkflowExecutions for cooldown check after retries — failing closed",
			"targetResource", targetResource, "clusterID", clusterID, "attempts", maxAttempts)
		return cooldown, true
	}

	// Find any completed/failed WFE still within cooldown period
	now := time.Now()
	for i := range wfeList.Items {
		otherWFE := &wfeList.Items[i]

		// Skip the current WFE (don't check cooldown against ourselves)
		otherKey := fmt.Sprintf("%s/%s", otherWFE.Namespace, otherWFE.Name)
		if otherKey == currentWFEKey {
			continue
		}

		if !isCooldownCandidate(otherWFE, workflowID, clusterID) {
			continue
		}

		// Calculate elapsed time since completion
		elapsed := now.Sub(otherWFE.Status.CompletionTime.Time)

		// Check if still within cooldown period
		if elapsed < cooldown {
			remaining := cooldown - elapsed
			logger.V(1).Info("Cooldown active for target resource",
				"targetResource", targetResource,
				"clusterID", clusterID,
				"blockingWFE", otherKey,
				"remaining", remaining,
			)
			return remaining, true
		}
	}

	// No active cooldown found
	return 0, false
}

func isCooldownCandidate(wfe *workflowexecutionv1alpha1.WorkflowExecution, workflowID, clusterID string) bool {
	// Target resource names can collide across registered hub/spoke clusters. A
	// completed WFE on another execution cluster must not impose this cluster's
	// cooldown (BR-FLEET-004).
	if wfe.Spec.ClusterID != clusterID || wfe.Spec.WorkflowRef.WorkflowID != workflowID {
		return false
	}
	if wfe.Status.Phase != workflowexecutionv1alpha1.PhaseCompleted &&
		wfe.Status.Phase != workflowexecutionv1alpha1.PhaseFailed {
		return false
	}
	return wfe.Status.CompletionTime != nil
}

// ========================================
// ReconcileDelete - Handle deletion with finalizer
// DD-WE-003: Use deterministic PipelineRun name
// finalizers-lifecycle.md: Event emission
// ========================================
func (r *WorkflowExecutionReconciler) ReconcileDelete(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution) (ctrl.Result, error) {
	return r.reconcileDelete(ctx, wfe, false)
}

func (r *WorkflowExecutionReconciler) reconcileDelete(
	ctx context.Context,
	wfe *workflowexecutionv1alpha1.WorkflowExecution,
	backendStopVerified bool,
) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// Issue #518: Lazy resolution for pre-migration WFEs (non-fatal for delete).
	if engineErr := r.validateExecutionEngineResolved(wfe); engineErr != nil {
		logger.V(1).Info("Could not resolve execution engine during delete (non-fatal, will try fallback)", "error", engineErr)
	}
	logger.Info("Reconciling Delete")

	// Check if finalizer is present
	if !controllerutil.ContainsFinalizer(wfe, FinalizerName) {
		return ctrl.Result{}, nil
	}
	if remaining, retain := r.failedExecutionRetentionRemaining(wfe); retain && remaining > 0 {
		logger.V(1).Info("Deferring failed execution finalization until retention expires", "remaining", remaining)
		return ctrl.Result{RequeueAfter: remaining}, nil
	}

	// Issue #2588: a Kubernetes deletion finalizer must not be removed while an
	// external execution backend may still be running. The parent-cancellation
	// path calls this method only after observing DeletionTimestamp; keeping the
	// gate tied to that API signal also preserves direct cleanup calls used by
	// legacy callers that do not represent an active deletion request.
	if !backendStopVerified {
		if result, handled, err := r.reconcileDeleteExecutionStop(ctx, wfe, logger); handled || err != nil {
			return result, err
		}
	}

	// ========================================
	// Cleanup: Delete execution resource via executor dispatch (BR-WE-014, DD-WE-003)
	// This ensures cleanup even if ExecutionRef was never set
	// ========================================
	if err := r.cleanupExecutionResourceForDelete(ctx, wfe, logger); err != nil {
		return ctrl.Result{}, err
	}

	// ========================================
	// Emit deletion event (finalizers-lifecycle.md)
	// ========================================
	r.Recorder.Event(wfe, corev1.EventTypeNormal, events.EventReasonWorkflowExecutionDeleted,
		fmt.Sprintf("WorkflowExecution cleanup completed (phase: %s)", wfe.Status.Phase))

	// ========================================
	// Issue #2837 C3 G1 (CodeRabbit thread #4906316282): gate the finalizer
	// removal on the pending transition audit. Must run AFTER cleanup so the
	// hold keeps re-attempting the flush on every requeue.
	// ========================================
	if err := r.holdDeletionForPendingTransitionAudit(ctx, wfe, logger); err != nil {
		return ctrl.Result{}, err
	}

	// ========================================
	// Remove Finalizer
	// ========================================
	logger.Info("Removing finalizer", "finalizer", FinalizerName)
	controllerutil.RemoveFinalizer(wfe, FinalizerName)
	if err := r.Update(ctx, wfe); err != nil {
		logger.Error(err, "Failed to remove finalizer")
		return ctrl.Result{}, err
	}

	logger.Info("WorkflowExecution cleanup complete")
	return ctrl.Result{}, nil
}

// holdDeletionForPendingTransitionAudit implements the C3 G1 finalizer-removal
// gate (Issue #2837, CodeRabbit thread #4906316282): reconcileDelete hosts the
// lane's SINGLE finalizer-removal site, and removing the finalizer deletes the
// WFE — destroying the only durable recovery record for a still-pending
// mandatory Cancelling/Cancelled transition audit (BR-AUDIT-005, ADR-032,
// SOC2 CC7.2 reconstruction completeness, FedRAMP AU-2/AU-3).
//
// State space (hold ONLY on the recoverable pending pair):
//   - nil condition: no transition was ever committed under the A1/A2
//     protocol — only the cancel lane creates this condition, so
//     terminal-preserved WFEs (C3 A4 compose) carry none — proceed.
//   - condition True: the transition audit is durably recorded — proceed.
//   - Reason ReasonTransitionAuditUnrecoverable: unrecoverable by definition
//     (empty message, nothing to flush); passing through is the round 2
//     finding 5 adjudication — the persistent condition reason and the
//     warning K8s event survive object deletion as the alarm — proceed.
//   - Reason ReasonTransitionAuditFailed (False): HOLD. Attempt a
//     belt-and-braces flush via the A3 explicit-phase mechanism — pair
//     (cond.Message -> wfe.Status.Phase), the same deterministic event id the
//     hoisted retry (retryUnrecordedTransitionAudit) already keyed earlier in
//     this reconcile, so the DS idempotency registry dedups the re-flush
//     harmlessly. On flush failure return an error: withTransitionAuditRequeue
//     passes errors through untouched, so controller-runtime's exponential
//     backoff drives the retry and the finalizer — with the recovery record —
//     survives. Trade-off (ADR-032-consistent, recorded in the C3 plan):
//     during a DS outage a pending-audit WFE's deletion is delayed until
//     audit delivery recovers — preferable to silently permanently dropping a
//     mandatory event.
//
// Accepted consequence (C3 plan-review note): the held state re-enters
// reconcileDelete, where cleanup re-invokes and the "cleanup completed"
// recorder event re-fires per held requeue — cosmetic.
func (r *WorkflowExecutionReconciler) holdDeletionForPendingTransitionAudit(
	ctx context.Context,
	wfe *workflowexecutionv1alpha1.WorkflowExecution,
	logger logr.Logger,
) error {
	cond := weconditions.GetCondition(wfe, weconditions.ConditionTransitionAuditRecorded)
	if cond == nil {
		// A1/A2: nil condition means no transition ever committed (and the
		// A4 terminal-preserved shape never carries one).
		return nil
	}
	if cond.Status == metav1.ConditionTrue {
		// Durably recorded.
		return nil
	}
	if cond.Reason != weconditions.ReasonTransitionAuditFailed {
		// ReasonTransitionAuditUnrecoverable: the round 2 finding 5
		// adjudication — the warning K8s event survives deletion as the
		// alarm; nothing is flushable. ReasonTransitionAuditQuarantined:
		// additionally, the separate persistent
		// ConditionTransitionAuditQuarantined alarm condition (CodeRabbit
		// #2851, 4923531822) survives this slot's replacement by later
		// transitions; nothing is flushable.
		return nil
	}
	// Recoverable pending pair: previous = the predecessor recorded in the
	// condition message, current = the durable committed phase.
	logger.Info("Holding finalizer removal: pending phase-transition audit unresolved",
		"previous", cond.Message, "phase", wfe.Status.Phase, "wfe", wfe.Name)
	if r.AuditManager == nil {
		return fmt.Errorf("flush pending phase-transition audit (%q -> %s) before finalizer removal: AuditManager is nil",
			cond.Message, wfe.Status.Phase)
	}
	if err := r.AuditManager.RecordPhaseTransitionedFor(ctx, wfe, cond.Message, wfe.Status.Phase); err != nil {
		return fmt.Errorf("flush pending phase-transition audit (%q -> %s) before finalizer removal: %w",
			cond.Message, wfe.Status.Phase, err)
	}
	return nil
}

func (r *WorkflowExecutionReconciler) reconcileDeleteExecutionStop(
	ctx context.Context,
	wfe *workflowexecutionv1alpha1.WorkflowExecution,
	logger logr.Logger,
) (ctrl.Result, bool, error) {
	if wfe.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, false, nil
	}
	// #2792 (CodeRabbit CR-D): a WFE with durable evidence that it failed
	// before any execution backend was created has nothing to stop — skip
	// stop verification so deletion does not retry the (fleet-disabled)
	// execution client forever and retain the finalizer.
	if executionNeverCreatedBackend(wfe) {
		logger.Info("Skipping backend stop verification: WFE failed before any execution backend was created")
		return ctrl.Result{}, false, nil
	}
	if wfe.Status.CancellationRetryCount >= workflowExecutionCancellationMaxRetries && !cancellation.IsAcknowledged(wfe.Status.Conditions) {
		return r.finalizeCancellationRetryExhaustion(ctx, wfe, logger)
	}
	stopped, stopErr := r.ensureExecutionStoppedForDelete(ctx, wfe, logger)
	if stopErr != nil {
		logger.Error(stopErr, "WorkflowExecution backend cancellation is not verified before finalizer removal")
		return r.persistDeleteExecutionStopRetry(ctx, wfe, stopErr)
	}
	if stopped {
		return ctrl.Result{}, false, nil
	}
	logger.Info("Retaining WorkflowExecution finalizer until backend stop is verified")
	return r.persistDeleteExecutionStopRetry(ctx, wfe, nil)
}

func (r *WorkflowExecutionReconciler) persistDeleteExecutionStopRetry(
	ctx context.Context,
	wfe *workflowexecutionv1alpha1.WorkflowExecution,
	stopErr error,
) (ctrl.Result, bool, error) {
	if stopErr != nil {
		wfe.Status.FailureReason = stopErr.Error()
		cancellation.SetFailed(&wfe.Status.Conditions, wfe.Generation, stopErr.Error())
	} else {
		cancellation.SetRequested(&wfe.Status.Conditions, wfe.Generation, "backend termination is not yet verified")
	}
	delay, statusErr := r.persistDeletionCancellationRetry(ctx, wfe)
	if statusErr != nil {
		return ctrl.Result{}, true, fmt.Errorf("persist deletion cancellation retry: %w", statusErr)
	}
	if wfe.Status.CancellationRetryCount >= workflowExecutionCancellationMaxRetries {
		// Issue #2833 review finding #2: this raw Status().Update bypassed
		// updateCancellationStatus, so the Running → Cancelling commit on the
		// direct-delete retry-exhaustion path had no transition-audit emitter.
		// Routing through the choke point restores exactly-once-per-committed-
		// transition coverage for every reachable cancel commit.
		before := wfe.DeepCopy().Status
		finalizeCancellationFailure(wfe, "cancellation retry budget exhausted before backend termination was verified")
		if statusErr := r.updateCancellationStatus(ctx, wfe, before); statusErr != nil {
			return ctrl.Result{}, true, fmt.Errorf("persist exhausted deletion cancellation: %w", statusErr)
		}
		return ctrl.Result{}, true, nil
	}
	// Stop failures are durable in status; return the explicit backoff without
	// an error so controller-runtime does not discard the retry schedule.
	return ctrl.Result{RequeueAfter: delay}, true, nil
}

func (r *WorkflowExecutionReconciler) persistDeletionCancellationRetry(
	ctx context.Context,
	wfe *workflowexecutionv1alpha1.WorkflowExecution,
) (time.Duration, error) {
	wfe.Status.CancellationRetryCount++
	if err := r.Status().Update(ctx, wfe); err != nil {
		return 0, err
	}
	return cancellation.RetryBackoff(wfe.Status.CancellationRetryCount), nil
}

// cleanupExecutionResourceForDelete deletes the execution resource during
// finalization (BR-WE-014, DD-WE-003), ensuring cleanup even if ExecutionRef
// was never set, dispatching to the ExecutorRegistry when configured, or
// falling back to inline Tekton PipelineRun deletion otherwise. Extracted
// from ReconcileDelete (Wave 6 6e-ii GREEN: funlen/nestif remediation) —
// pure code motion, no behavior change.
func (r *WorkflowExecutionReconciler) cleanupExecutionResourceForDelete(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution, logger logr.Logger) error {
	// #2792 (CodeRabbit CR-D): nothing to clean when the WFE durably records
	// that it failed before any execution backend was created.
	if executionNeverCreatedBackend(wfe) {
		logger.Info("Skipping executor cleanup: WFE failed before any execution backend was created")
		return nil
	}
	if r.ExecutorRegistry == nil {
		return r.cleanupExecutionResourceForDeleteFallback(ctx, wfe, logger)
	}
	return r.cleanupExecutionResourceForDeleteViaExecutor(ctx, wfe, logger)
}

// executionNeverCreatedBackend reports durable status evidence that the WFE
// failed before any execution backend was created (#2792, CodeRabbit): a
// terminal pre-execution failure (FailureDetails.WasExecutionFailure=false)
// with neither an ExecutionRef nor creation-attempt evidence (the
// ExecutionCreationAttempted condition is set durably before executor
// Create, so a backend that was created but whose ExecutionRef write failed
// keeps both deletion safeguards in force). Stop verification and executor
// cleanup are unnecessary for such WFEs — and would retry a fleet-disabled
// execution client forever, retaining the finalizer.
func executionNeverCreatedBackend(wfe *workflowexecutionv1alpha1.WorkflowExecution) bool {
	if executionBackendMayExist(wfe) {
		return false
	}
	return wfe.Status.FailureDetails != nil &&
		!wfe.Status.FailureDetails.WasExecutionFailure
}

// cleanupExecutionResourceForDeleteViaExecutor dispatches finalization
// cleanup through the ExecutorRegistry. Extracted from ReconcileDelete
// (Wave 6 6e-ii GREEN: funlen/nestif remediation) — pure code motion, no
// behavior change.
func (r *WorkflowExecutionReconciler) cleanupExecutionResourceForDeleteViaExecutor(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution, logger logr.Logger) error {
	exec, execErr := r.ExecutorRegistry.Get(wfe.Spec.WorkflowRef.ExecutionEngine)
	if execErr != nil {
		logger.Error(execErr, "Unknown engine during finalization cleanup, skipping executor cleanup",
			"engine", wfe.Spec.WorkflowRef.ExecutionEngine)
		return nil
	}
	if exec == nil {
		return nil
	}

	logger.Info("Cleaning up execution resource",
		"engine", exec.Engine(),
		"execution_namespace", r.ExecutionNamespace,
	)
	if err := exec.Cleanup(ctx, wfe, r.ExecutionNamespace); err != nil {
		logger.Error(err, "Failed to cleanup execution resource during finalization",
			"engine", exec.Engine())
		// DD-EVENT-001 v1.1: Emit CleanupFailed event (P4: Error Path)
		r.Recorder.Event(wfe, corev1.EventTypeWarning, events.EventReasonCleanupFailed,
			fmt.Sprintf("Cleanup failed during finalization: %v", err))
		return err
	}
	logger.Info("Finalizer: cleaned up execution resource", "engine", exec.Engine())
	return nil
}

// cleanupExecutionResourceForDeleteFallback performs inline Tekton
// PipelineRun cleanup when the ExecutorRegistry is not configured. Extracted
// from ReconcileDelete (Wave 6 6e-ii GREEN: funlen/nestif remediation) —
// pure code motion, no behavior change.
func (r *WorkflowExecutionReconciler) cleanupExecutionResourceForDeleteFallback(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution, logger logr.Logger) error {
	prName := weexecutor.ExecutionResourceName(wfe.Spec.TargetResource)
	executionClient, clientErr := r.executionClientFor(ctx, wfe.Spec.ClusterID)
	if clientErr != nil {
		return fmt.Errorf("get execution client for PipelineRun finalization cleanup: %w", clientErr)
	}
	pr := &tektonv1.PipelineRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      prName,
			Namespace: r.ExecutionNamespace,
		},
	}
	pr.SetGroupVersionKind(tektonv1.SchemeGroupVersion.WithKind("PipelineRun"))
	if err := executionClient.Delete(ctx, pr); err != nil {
		if !apierrors.IsNotFound(err) {
			logger.Error(err, "Failed to delete PipelineRun during finalization")
			return err
		}
		return nil
	}
	logger.Info("Finalizer: deleted associated PipelineRun", "pipelineRun", prName)
	return nil
}
