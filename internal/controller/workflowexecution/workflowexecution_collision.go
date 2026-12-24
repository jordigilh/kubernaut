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

// Execution-resource-collision handling (AlreadyExists), split out of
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
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"knative.dev/pkg/apis"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	workflowexecutionv1alpha1 "github.com/jordigilh/kubernaut/api/workflowexecution/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/fleet"
	"github.com/jordigilh/kubernaut/pkg/remediationapprovalrequest"
	"github.com/jordigilh/kubernaut/pkg/shared/events"
	"github.com/jordigilh/kubernaut/pkg/shared/workflowidentity"
	weconditions "github.com/jordigilh/kubernaut/pkg/workflowexecution"
	weexecutor "github.com/jordigilh/kubernaut/pkg/workflowexecution/executor"
	wephase "github.com/jordigilh/kubernaut/pkg/workflowexecution/phase"
)

// getOriginalWFEFromJob resolves the owning WFE and the observed Job UID
// from a colliding Job. The full WFE name is read from the
// kubernaut.ai/workflow-execution ANNOTATION first and the label only as a
// fallback (#2796, CodeRabbit 7BAR67): for WFE names longer than the
// 63-byte Kubernetes label limit the label value is sanitized to a
// 54-byte prefix plus a deterministic sha256 fingerprint (never the full
// name) while the annotation always carries the full name, so a label-only read would classify a long-named
// WFE's own Job as a foreign occupant (Deduplicated against a truncated
// name that resolves to nothing). The lookup runs through the caller's
// execution client (an uncached probe path per identity) so no second
// client acquisition is needed. An empty owner with a nil error means the
// Job carries neither owner annotation nor label; any lookup failure —
// including NotFound — is an error the caller must requeue on (#2796,
// CodeRabbit): a Job that just produced an AlreadyExists and then reads
// NotFound is cache lag or a deletion race, never evidence for a terminal
// Unknown mark; the next reconcile's existence check decides afresh.
func (r *WorkflowExecutionReconciler) getOriginalWFEFromJob(ctx context.Context, executionClient weexecutor.ExecutorClient, resourceName string) (string, types.UID, error) {
	var job batchv1.Job
	job.SetGroupVersionKind(batchv1.SchemeGroupVersion.WithKind("Job"))
	if err := executionClient.Get(ctx, client.ObjectKey{
		Name:      resourceName,
		Namespace: r.ExecutionNamespace,
	}, &job); err != nil {
		return "", "", fmt.Errorf("get colliding Job %s/%s for owner classification: %w", r.ExecutionNamespace, resourceName, err)
	}
	owner := job.Annotations["kubernaut.ai/workflow-execution"]
	if owner == "" && job.Labels != nil {
		owner = job.Labels["kubernaut.ai/workflow-execution"]
	}
	return owner, job.UID, nil
}

// ========================================
// HandleAlreadyExists handles the race condition where PipelineRun already exists
// DD-WE-003: Layer 2 - Execution-time collision handling (not routing)
// V1.0: Fails WFE if race condition detected (RO should have prevented this)
// #2806: a verification read failure (any non-NotFound Get error) is an
// UNVERIFIED collision — the create's AlreadyExists is server truth the
// PipelineRun exists, so the WFE requeues and terminal marks stay reserved
// for VERIFIED identity mismatches (Job-lane parity with #2796).
// ========================================
func (r *WorkflowExecutionReconciler) HandleAlreadyExists(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution, resourceName string, err error) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	executionClient, clientErr := r.executionClientFor(ctx, wfe.Spec.ClusterID)
	if clientErr != nil {
		logger.Error(clientErr, "Failed to get execution client for existing PipelineRun", "clusterID", wfe.Spec.ClusterID)
		// #2792 (DD-AF-022): an AlreadyExists collision means dispatch
		// happened (ConditionExecutionCreationAttempted is written before
		// exec.Create), so a backend definitively exists — the fleet-disabled
		// class requeues at the bounded cadence instead of terminal-marking
		// and orphaning the colliding resource. The recorder's EventCorrelator
		// rate-limits the repeated warning.
		if errors.Is(clientErr, fleet.ErrFleetDisabled) {
			r.Recorder.Event(wfe, corev1.EventTypeWarning, events.EventReasonFleetExecutionWait,
				fmt.Sprintf("Execution resource exists but fleet execution is disabled; requeuing: %v", clientErr))
			return ctrl.Result{RequeueAfter: configWaitFleetRestored}, nil
		}
		markErr := r.MarkFailedWithReason(ctx, wfe, "RaceConditionError", fmt.Sprintf("PipelineRun already exists but execution client could not verify ownership: %v", clientErr))
		return ctrl.Result{}, markErr
	}
	existingPR := &tektonv1.PipelineRun{}
	existingPR.SetGroupVersionKind(tektonv1.SchemeGroupVersion.WithKind("PipelineRun"))
	if getErr := executionClient.Get(ctx, client.ObjectKey{
		Name:      resourceName,
		Namespace: r.ExecutionNamespace,
	}, existingPR); getErr != nil {
		if apierrors.IsNotFound(getErr) {
			return r.resolveCacheLagCollision(ctx, wfe, resourceName, getErr, logger)
		}
		// #2806 (Job-lane parity with #2796 round 6, CodeRabbit 7A1GDJ):
		// the create just reported AlreadyExists, so ANY non-NotFound
		// verification read failure (ServiceUnavailable, timeout, Forbidden,
		// Invalid) is an UNVERIFIED collision — the create is a server write,
		// so AlreadyExists is server truth the PipelineRun exists, and a
		// failed read is absence of evidence, never grounds for the
		// RaceConditionError terminal mark. Unlike the Job lane the read
		// lives here in the controller (adoption/retention/replacement
		// classification needs the full PipelineRun), so no
		// ErrUnverifiedCollision join is needed — the WFE is already in the
		// collision lane. Emit the rate-limited CollisionUnverified warning
		// (same observability contract as the Job lane) and return the error
		// so controller-runtime requeues with backoff; a permanently failing
		// read keeps the WFE Pending and observable, and the next reconcile
		// decides afresh.
		logger.Error(getErr, "Verification read of colliding PipelineRun failed; requeueing as unverified", "execution_name", resourceName)
		r.emitCollisionUnverifiedWarning(wfe, resourceName, getErr)
		return ctrl.Result{}, fmt.Errorf("verify existing PipelineRun %s/%s after create collision: %w", r.ExecutionNamespace, resourceName, getErr)
	}
	return r.resolveCollidingPipelineRun(ctx, wfe, resourceName, existingPR, logger)
}

// resolveCacheLagCollision handles a NotFound read of a PipelineRun that
// just produced an AlreadyExists (#2796, CodeRabbit 7A1GDJ): informer-cache
// lag or a deletion race — never evidence for a terminal
// RaceConditionError. Hub identities get one authoritative re-read through
// the uncached APIReader (cache lag resolves in-reconcile and the collision
// is classified from the authoritative object); otherwise requeue and let
// the next reconcile decide afresh.
func (r *WorkflowExecutionReconciler) resolveCacheLagCollision(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution, resourceName string, getErr error, logger logr.Logger) (ctrl.Result, error) {
	if wfe.Spec.ClusterID == "" && r.APIReader != nil {
		probe := &tektonv1.PipelineRun{}
		probe.SetGroupVersionKind(tektonv1.SchemeGroupVersion.WithKind("PipelineRun"))
		if authErr := r.APIReader.Get(ctx, client.ObjectKey{
			Name:      resourceName,
			Namespace: r.ExecutionNamespace,
		}, probe); authErr == nil {
			logger.Info("Collision PipelineRun NotFound was informer-cache lag; authoritative read found it",
				"execution_name", resourceName)
			return r.resolveCollidingPipelineRun(ctx, wfe, resourceName, probe, logger)
		}
	}
	return ctrl.Result{}, fmt.Errorf("colliding PipelineRun %s/%s not found after AlreadyExists: %w", r.ExecutionNamespace, resourceName, getErr)
}

// resolveCollidingPipelineRun classifies a verified-existing colliding
// PipelineRun: adoption when it belongs to this WFE, terminal-retained
// replacement when retention is on, Deduplicated for a foreign owner, and
// Unknown for an unlabeled collision. Extracted from HandleAlreadyExists
// (#2796) so the authoritative cache-lag re-read reuses the same
// classification.
func (r *WorkflowExecutionReconciler) resolveCollidingPipelineRun(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution, resourceName string, existingPR *tektonv1.PipelineRun, logger logr.Logger) (ctrl.Result, error) {

	if pipelineRunOwnedByWFE(existingPR, wfe) {
		return r.adoptExistingPipelineRun(ctx, wfe, resourceName, logger)
	}

	retainFailedExecutions, _ := r.FailedExecutionRetentionConfig()
	if retainFailedExecutions {
		// handled=true means the collision is fully resolved here — either a
		// replacement was created or the WFE was terminally marked — so the
		// caller must return immediately and never fall through to the
		// Deduplicated classification below (#2792: a terminal
		// ConfigurationError must not be overwritten by MarkFailedAsDeduplicated).
		result, handled, replaceErr := r.replaceFailedPipelineRun(ctx, wfe, resourceName, existingPR, logger)
		if handled || replaceErr != nil {
			return result, replaceErr
		}
	}

	// Issue #190: Another WFE created this PipelineRun — classify as Deduplicated
	// when the original WFE can be identified from labels.
	originalWFE := existingPR.Labels["kubernaut.ai/workflow-execution"]
	logger.Info("Execution-time collision: PipelineRun created by another WFE",
		"prName", resourceName,
		"existingWFE", originalWFE,
		"targetResource", wfe.Spec.TargetResource,
	)

	if originalWFE != "" {
		markErr := r.MarkFailedAsDeduplicated(ctx, wfe, originalWFE)
		return ctrl.Result{}, markErr
	}

	markErr := r.MarkFailedWithReason(ctx, wfe, "Unknown",
		fmt.Sprintf("PipelineRun '%s' already exists for target resource (owner label missing)", resourceName))
	return ctrl.Result{}, markErr
}

func pipelineRunOwnedByWFE(pr *tektonv1.PipelineRun, wfe *workflowexecutionv1alpha1.WorkflowExecution) bool {
	return pr.Labels != nil &&
		pr.Labels["kubernaut.ai/workflow-execution"] == wfe.Name &&
		pr.Labels["kubernaut.ai/source-namespace"] == wfe.Namespace
}

func (r *WorkflowExecutionReconciler) adoptExistingPipelineRun(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution, resourceName string, logger logr.Logger) (ctrl.Result, error) {
	logger.Info("PipelineRun already exists and is ours, continuing", "execution_name", resourceName)
	if r.AuditManager == nil {
		return ctrl.Result{}, fmt.Errorf("audit manager is required before adopting existing PipelineRun %s", resourceName)
	}
	if auditErr := r.AuditManager.RecordExecutionWorkflowStarted(ctx, wfe, resourceName, r.ExecutionNamespace); auditErr != nil {
		return ctrl.Result{}, fmt.Errorf("record mandatory execution.workflow.started audit event for existing PipelineRun: %w", auditErr)
	}

	now := metav1.Now()
	if err := r.StatusManager.AtomicStatusUpdate(ctx, wfe, func() error {
		if err := r.PhaseManager.TransitionTo(wfe, wephase.Running); err != nil {
			return fmt.Errorf("failed to transition to Running in HandleAlreadyExists: %w", err)
		}
		// #2796 (CodeRabbit 7BAR7L): preserve the recorded start time
		// across adoption retries for the same backend.
		if wfe.Status.StartTime == nil {
			wfe.Status.StartTime = &now
		}
		wfe.Status.ExecutionRef = &corev1.LocalObjectReference{Name: resourceName}
		weconditions.SetExecutionCreated(wfe, true, weconditions.ReasonExecutionCreated,
			fmt.Sprintf("PipelineRun %s already exists (race condition)", resourceName))
		weconditions.SetAuditRecorded(wfe, true, weconditions.ReasonAuditSucceeded,
			"Audit event execution.workflow.started recorded to DataStorage")
		return nil
	}); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to update status in HandleAlreadyExists: %w", err)
	}

	r.Recorder.Event(wfe, corev1.EventTypeNormal, events.EventReasonPipelineRunCreated,
		fmt.Sprintf("PipelineRun %s/%s (already exists, ours)", r.ExecutionNamespace, resourceName))
	return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
}

func (r *WorkflowExecutionReconciler) replaceFailedPipelineRun(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution, resourceName string, existingPR *tektonv1.PipelineRun, logger logr.Logger) (ctrl.Result, bool, error) {
	// The bool is "handled": true means the collision is fully resolved here
	// (replacement created or WFE terminally marked) and the caller must
	// return immediately (#2792).
	if !pipelineRunFailed(existingPR) {
		return ctrl.Result{}, false, nil
	}
	ownerName := existingPR.Labels["kubernaut.ai/workflow-execution"]
	ownerNamespace := existingPR.Labels["kubernaut.ai/source-namespace"]
	if ownerName == "" || ownerNamespace == "" {
		return ctrl.Result{}, false, nil
	}
	var ownerWFE workflowexecutionv1alpha1.WorkflowExecution
	if err := r.Get(ctx, client.ObjectKey{Name: ownerName, Namespace: ownerNamespace}, &ownerWFE); err != nil {
		return ctrl.Result{}, false, fmt.Errorf("get owner WorkflowExecution %s/%s: %w", ownerNamespace, ownerName, err)
	}
	if ownerWFE.Status.Phase != workflowexecutionv1alpha1.PhaseFailed {
		return ctrl.Result{}, false, nil
	}

	logger.Info("Replacing terminal retained PipelineRun", "execution_name", resourceName, "owner", ownerNamespace+"/"+ownerName)
	return r.createReplacementPipelineRun(ctx, wfe, existingPR)
}

// createReplacementPipelineRun deletes the terminal retained PipelineRun and
// creates its replacement for the WFE (extracted from
// replaceFailedPipelineRun per the lint complexity threshold).
func (r *WorkflowExecutionReconciler) createReplacementPipelineRun(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution, existingPR *tektonv1.PipelineRun) (ctrl.Result, bool, error) {
	executionClient, clientErr := r.executionClientFor(ctx, wfe.Spec.ClusterID)
	if clientErr != nil {
		// #2792 (DD-AF-022): the WFE carries dispatch evidence
		// (ConditionExecutionCreationAttempted — this lane is only reached
		// after a prior create), so the fleet-disabled class requeues at the
		// bounded cadence; handled=true stops the caller before the
		// Deduplicated classification so the terminal mark is never applied.
		if errors.Is(clientErr, fleet.ErrFleetDisabled) {
			return ctrl.Result{RequeueAfter: configWaitFleetRestored}, true, nil
		}
		return ctrl.Result{}, false, fmt.Errorf("get execution client for terminal PipelineRun replacement: %w", clientErr)
	}
	if deleteErr := executionClient.Delete(ctx, existingPR); deleteErr != nil && !apierrors.IsNotFound(deleteErr) {
		return ctrl.Result{}, false, fmt.Errorf("delete terminal retained PipelineRun: %w", deleteErr)
	}
	if r.ExecutorRegistry == nil {
		return ctrl.Result{}, false, fmt.Errorf("executor registry is required to replace terminal retained PipelineRun")
	}
	createOpts, optsErr := r.replacementCreateOptions(ctx, wfe)
	if optsErr != nil {
		return ctrl.Result{}, false, optsErr
	}
	exec, execErr := r.ExecutorRegistry.Get(wfe.Spec.WorkflowRef.ExecutionEngine)
	if execErr != nil {
		return ctrl.Result{}, false, fmt.Errorf("get executor for terminal PipelineRun replacement: %w", execErr)
	}
	if _, createErr := exec.Create(ctx, wfe, r.ExecutionNamespace, createOpts); createErr != nil {
		if apierrors.IsAlreadyExists(createErr) {
			return ctrl.Result{RequeueAfter: time.Second}, true, nil
		}
		// #2792 (DD-AF-022): dispatch evidence exists (this lane follows a
		// prior create attempt), so the fleet-disabled class requeues like
		// the sibling sites — on fleet restoration the existence probe
		// resolves the collision and the WFE recovers.
		if errors.Is(createErr, fleet.ErrFleetDisabled) {
			return ctrl.Result{RequeueAfter: configWaitFleetRestored}, true, nil
		}
		return ctrl.Result{}, false, fmt.Errorf("create replacement PipelineRun: %w", createErr)
	}
	return ctrl.Result{RequeueAfter: 10 * time.Second}, true, nil
}

// markFleetDisabled terminally fails the WFE for the permanent
// fleet-disabled mismatch class (fleet.ErrFleetDisabled, #2792/DD-AF-022).
// handled=false means err is a different class the caller must handle;
// handled=true with a non-nil error means the terminal marking itself
// failed.
func (r *WorkflowExecutionReconciler) markFleetDisabled(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution, err error) (bool, error) {
	if !errors.Is(err, fleet.ErrFleetDisabled) {
		return false, nil
	}
	if markErr := r.MarkFailedWithReason(ctx, wfe, "ConfigurationError", err.Error()); markErr != nil {
		return true, fmt.Errorf("mark WFE failed for fleet-disabled execution: %w", markErr)
	}
	return true, nil
}

func (r *WorkflowExecutionReconciler) replacementCreateOptions(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution) (weexecutor.CreateOptions, error) {
	retainFailedExecutions, _ := r.FailedExecutionRetentionConfig()
	createOpts := weexecutor.CreateOptions{RetainFailedExecutions: retainFailedExecutions}
	if r.CatalogNamespace == "" {
		return createOpts, nil
	}
	workflow, err := workflowidentity.GetVerified(ctx, r.APIReader, r.CatalogNamespace, wfe.Spec.WorkflowRef.WorkflowID)
	if err != nil {
		return weexecutor.CreateOptions{}, fmt.Errorf("verify workflow before PipelineRun replacement: %w", err)
	}
	if err := remediationapprovalrequest.ValidateTypedParametersAgainstWorkflow(workflow, wfe.Spec.Parameters); err != nil {
		return weexecutor.CreateOptions{}, fmt.Errorf("validate workflow parameters before PipelineRun replacement: %w", err)
	}
	_, createOpts, err = r.resolveSchemaMetadataFromWorkflow(workflow)
	if err != nil {
		return weexecutor.CreateOptions{}, fmt.Errorf("resolve live workflow metadata before PipelineRun replacement: %w", err)
	}
	return createOpts, nil
}

func pipelineRunFailed(pr *tektonv1.PipelineRun) bool {
	for _, condition := range pr.Status.Conditions {
		if condition.Type == apis.ConditionSucceeded && condition.Status == corev1.ConditionFalse {
			return true
		}
	}
	return false
}
