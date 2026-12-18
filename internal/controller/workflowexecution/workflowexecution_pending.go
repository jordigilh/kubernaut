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

// Pending-phase reconciliation logic, split out of workflowexecution_controller.go
// per GO-ANTIPATTERN-AUDIT-2026-07-01 Wave 2 (issue #1520) to keep the file under
// the 700-line convention threshold. Pure structural move — no behavior change.
package workflowexecution

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-logr/logr"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	remediationworkflowv1 "github.com/jordigilh/kubernaut/api/remediationworkflow/v1alpha1"
	workflowexecutionv1alpha1 "github.com/jordigilh/kubernaut/api/workflowexecution/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/datastorage/models"
	"github.com/jordigilh/kubernaut/pkg/fleet"
	"github.com/jordigilh/kubernaut/pkg/remediationapprovalrequest"
	"github.com/jordigilh/kubernaut/pkg/shared/events"
	"github.com/jordigilh/kubernaut/pkg/shared/workflowidentity"
	weconditions "github.com/jordigilh/kubernaut/pkg/workflowexecution"
	weclient "github.com/jordigilh/kubernaut/pkg/workflowexecution/client"
	weexecutor "github.com/jordigilh/kubernaut/pkg/workflowexecution/executor"
	wephase "github.com/jordigilh/kubernaut/pkg/workflowexecution/phase"
)

const (
	executionEngineAnsible      = "ansible"
	executionEngineJob          = "job"
	awxLaunchRecoveryMaxRetries = 5
	awxLaunchRecoveryRequeue    = 10 * time.Second
	// configWaitFleetRestored bounds the requeue cadence for a Pending WFE
	// whose execution backend may exist while fleet execution is disabled
	// (#2792, CodeRabbit CR-C): the WFE stays nonterminal so the backend can
	// be adopted or cleaned up once fleet returns.
	configWaitFleetRestored = time.Minute
)

// resolveSchemaMetadataFromWorkflow builds executor.CreateOptions from the
// verified live Workflow. Parameter declarations and dependencies are not read
// from the persisted WorkflowRef compatibility fields.
//
// Issue #1481: dependency existence is no longer validated here (or anywhere
// pre-execution) — a schema-declared Secret/ConfigMap dependency is mounted
// as-is and Kubernetes validates its existence at runtime when the Job/
// PipelineRun attempts to mount the volume (BR-WORKFLOW-008 covers the
// resulting fail-fast/observability guarantees).
//
//nolint:unparam // see doc comment above -- error kept for call-site signature stability (Issue #1546 Tier 4)
func (r *WorkflowExecutionReconciler) resolveSchemaMetadataFromWorkflow(workflow *remediationworkflowv1.RemediationWorkflow) (*weclient.SchemaMetadata, weexecutor.CreateOptions, error) {
	if workflow == nil {
		return nil, weexecutor.CreateOptions{}, fmt.Errorf("verified workflow is missing")
	}
	declared := make(map[string]bool, len(workflow.Spec.Parameters))
	for _, parameter := range workflow.Spec.Parameters {
		declared[parameter.Name] = true
	}
	retainFailedExecutions, _ := r.FailedExecutionRetentionConfig()
	opts := weexecutor.CreateOptions{
		Dependencies:           convertCatalogWorkflowDependencies(workflow.Spec.Dependencies),
		DeclaredParameterNames: declared,
		RetainFailedExecutions: retainFailedExecutions,
	}
	return nil, opts, nil
}

func convertCatalogWorkflowDependencies(deps *remediationworkflowv1.RemediationWorkflowDependencies) *models.WorkflowDependencies {
	if deps == nil {
		return nil
	}
	converted := &models.WorkflowDependencies{}
	if len(deps.Secrets) > 0 {
		converted.Secrets = make([]models.ResourceDependency, len(deps.Secrets))
		for i, secret := range deps.Secrets {
			converted.Secrets[i] = models.ResourceDependency{Name: secret.Name}
		}
	}
	if len(deps.ConfigMaps) > 0 {
		converted.ConfigMaps = make([]models.ResourceDependency, len(deps.ConfigMaps))
		for i, configMap := range deps.ConfigMaps {
			converted.ConfigMaps[i] = models.ResourceDependency{Name: configMap.Name}
		}
	}
	return converted
}

// ========================================
// reconcilePending - Handle Pending phase
// V1.0: Pure execution logic, RO handles all routing (DD-RO-002)
// ========================================
func (r *WorkflowExecutionReconciler) reconcilePending(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling Pending phase")

	if result, err, shouldReturn := r.refetchFreshPendingWFE(ctx, wfe, logger); shouldReturn {
		return result, err
	}

	// V1.0: No routing logic - RO makes ALL routing decisions before creating WFE
	// If WFE exists, execute it. RO already checked routing.

	if result, err, shouldReturn := r.validateAndAnnouncePendingSpec(ctx, wfe, logger); shouldReturn {
		return result, err
	}
	verifiedWorkflow, err := workflowidentity.GetVerified(ctx, r.APIReader, r.CatalogNamespace, wfe.Spec.WorkflowRef.WorkflowID)
	if err != nil {
		if ctx.Err() != nil {
			return ctrl.Result{}, ctx.Err()
		}
		logger.Error(err, "Workflow identity verification failed before dispatch")
		r.Recorder.Event(wfe, corev1.EventTypeWarning, events.EventReasonWorkflowValidationFailed, err.Error())
		// Verify owns the complete bounded retry budget. An exhausted transient
		// lookup is terminal here so the controller cannot start an unbounded
		// second retry loop across reconciliations.
		if markErr := r.MarkFailedWithReason(ctx, wfe, "ConfigurationError", err.Error()); markErr != nil {
			return ctrl.Result{}, markErr
		}
		return ctrl.Result{}, nil
	}
	if err := remediationapprovalrequest.ValidateTypedParametersAgainstWorkflow(verifiedWorkflow, wfe.Spec.Parameters); err != nil {
		logger.Error(err, "Workflow parameters failed live schema validation")
		r.Recorder.Event(wfe, corev1.EventTypeWarning, events.EventReasonWorkflowValidationFailed, err.Error())
		if markErr := r.MarkFailedWithReason(ctx, wfe, "ConfigurationError", err.Error()); markErr != nil {
			return ctrl.Result{}, markErr
		}
		return ctrl.Result{}, nil
	}

	createOpts, schemaResult, schemaErr, shouldReturn := r.resolvePendingSchemaAndEngine(ctx, wfe, verifiedWorkflow, logger)
	if shouldReturn {
		return schemaResult, schemaErr
	}

	if cooldownResult, cooldownErr, blocked := r.checkPendingCooldownOrBlock(ctx, wfe, logger); blocked {
		return cooldownResult, cooldownErr
	}

	resourceName, auditResult, auditErr, shouldReturn := r.recordPendingSelectionAudit(ctx, wfe, logger)
	if shouldReturn {
		return auditResult, auditErr
	}

	createResult, createResourceResult, createResourceErr, shouldReturn := r.createPendingExecutionResource(ctx, wfe, resourceName, createOpts, logger)
	if shouldReturn {
		return createResourceResult, createResourceErr
	}

	return r.finalizePendingToRunning(ctx, wfe, createResult, logger)
}

// refetchFreshPendingWFE re-reads wfe from the API server via APIReader to
// bypass the informer cache (DD-STATUS-001), preventing race conditions where
// concurrent reconciles observe stale data (F1: stale ExecutionRef, F2: stale
// Phase causing duplicate audit events). On success, wfe is overwritten in
// place with the fresh data. shouldReturn is true when the caller must
// immediately return (result, err) — WFE deleted, read failure, or already
// progressed past Pending. Extracted from reconcilePending per
// GO-ANTIPATTERN-AUDIT-2026-07-01 Wave 2 (issue #1520).
func (r *WorkflowExecutionReconciler) refetchFreshPendingWFE(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution, logger logr.Logger) (ctrl.Result, error, bool) {
	freshWFE := &workflowexecutionv1alpha1.WorkflowExecution{}
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(wfe), freshWFE); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil, true // WFE was deleted
		}
		return ctrl.Result{}, fmt.Errorf("failed to re-read WFE from API server: %w", err), true
	}
	// If the fresh WFE has already progressed past Pending, requeue to let the
	// main Reconcile re-route based on the updated phase.
	if freshWFE.Status.Phase != "" && freshWFE.Status.Phase != workflowexecutionv1alpha1.PhasePending {
		logger.Info("WFE already progressed past Pending (informer cache was stale), requeueing",
			"freshPhase", freshWFE.Status.Phase)
		return ctrl.Result{Requeue: true}, nil, true
	}
	// Use fresh data for the remainder of this reconcile
	*wfe = *freshWFE
	return ctrl.Result{}, nil, false
}

// validateAndAnnouncePendingSpec validates wfe's spec (BR-WE-014 guard
// against malformed PipelineRuns), emitting the WorkflowValidated/
// WorkflowValidationFailed events (DD-EVENT-001 v1.1) and marking the WFE
// Failed with ConfigurationError on validation failure (pre-execution
// failure, wasExecutionFailure: false). Extracted from reconcilePending per
// GO-ANTIPATTERN-AUDIT-2026-07-01 Wave 2 (issue #1520).
//
//nolint:unparam // ctrl.Result is always the zero value here; signature matches the shared (ctrl.Result, error, shouldReturn) contract of sibling reconcilePending step helpers, called uniformly as `if result, err, shouldReturn := r.xxx(...); shouldReturn { return result, err }` (Issue #1546 Tier 4)
func (r *WorkflowExecutionReconciler) validateAndAnnouncePendingSpec(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution, logger logr.Logger) (ctrl.Result, error, bool) {
	if err := r.ValidateSpec(wfe); err != nil {
		logger.Error(err, "Spec validation failed")
		// DD-EVENT-001 v1.1: Emit WorkflowValidationFailed event (P2: Decision Point)
		r.Recorder.Event(wfe, corev1.EventTypeWarning, events.EventReasonWorkflowValidationFailed,
			fmt.Sprintf("Spec validation failed: %v", err))
		if markErr := r.MarkFailedWithReason(ctx, wfe, "ConfigurationError", err.Error()); markErr != nil {
			return ctrl.Result{}, markErr, true
		}
		return ctrl.Result{}, nil, true
	}

	// DD-EVENT-001 v1.1: Emit WorkflowValidated event (P2: Decision Point)
	r.Recorder.Event(wfe, corev1.EventTypeNormal, events.EventReasonWorkflowValidated,
		fmt.Sprintf("Workflow spec validated: %s (target: %s)", wfe.Spec.WorkflowRef.WorkflowID, wfe.Spec.TargetResource))
	return ctrl.Result{}, nil, false
}

// resolvePendingSchemaAndEngine builds executor.CreateOptions from
// wfe.Spec.WorkflowRef and validates the execution engine is declared there
// (Issue #1661 Change 11e/11f). shouldReturn is true when the caller must
// immediately return (result, err) — no engine defined. Extracted from
// reconcilePending per GO-ANTIPATTERN-AUDIT-2026-07-01 Wave 2 (issue #1520).
//
//nolint:unparam // ctrl.Result is always the zero value here; signature matches the shared reconcilePending step-helper contract (see validateAndAnnouncePendingSpec) (Issue #1546 Tier 4)
func (r *WorkflowExecutionReconciler) resolvePendingSchemaAndEngine(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution, workflow *remediationworkflowv1.RemediationWorkflow, logger logr.Logger) (weexecutor.CreateOptions, ctrl.Result, error, bool) {
	// ========================================
	// Step 1.2: Build CreateOptions (dependencies, declared parameter names)
	// from the CRD-embedded WorkflowRef snapshot (#243, DD-WE-006).
	// ========================================
	_, createOpts, schemaErr := r.resolveSchemaMetadataFromWorkflow(workflow)
	if schemaErr != nil {
		logger.Error(schemaErr, "Workflow schema metadata validation failed")
		r.Recorder.Event(wfe, corev1.EventTypeWarning, events.EventReasonWorkflowValidationFailed,
			fmt.Sprintf("Workflow dependency validation failed: %v", schemaErr))
		markErr := r.MarkFailedWithReason(ctx, wfe, "ConfigurationError", schemaErr.Error())
		return weexecutor.CreateOptions{}, ctrl.Result{}, markErr, true
	}

	// Step 1.3: Validate execution engine is declared on WorkflowRef (Issue
	// #650/#518). Issue #1661 Change 11f: WorkflowRef is RO's immutable,
	// CRD-embedded snapshot -- there is nothing to resolve at runtime, only
	// a defensive check that it was populated (see validateExecutionEngineResolved).
	if engineErr := r.validateExecutionEngineResolved(wfe); engineErr != nil {
		logger.Error(engineErr, "Execution engine not declared on WorkflowRef")
		r.Recorder.Event(wfe, corev1.EventTypeWarning, events.EventReasonWorkflowValidationFailed,
			fmt.Sprintf("Workflow catalog resolution failed: %v", engineErr))
		if markErr := r.MarkFailedWithReason(ctx, wfe, "ConfigurationError", engineErr.Error()); markErr != nil {
			return createOpts, ctrl.Result{}, markErr, true
		}
		return createOpts, ctrl.Result{}, nil, true
	}

	logger.Info("Resolved execution engine from WorkflowRef", "engine", wfe.Spec.WorkflowRef.ExecutionEngine, "workflowID", wfe.Spec.WorkflowRef.WorkflowID)

	return createOpts, ctrl.Result{}, nil, false
}

// checkPendingCooldownOrBlock enforces the target-resource cooldown
// (BR-WE-009) during the Pending phase (previously only enforced in the
// terminal phase). If active, ensures the phase remains Pending, emits the
// CooldownActive event (DD-EVENT-001 v1.1), and requeues after the
// remaining cooldown. shouldReturn is true when the caller must immediately
// return (result, err). Extracted from reconcilePending per
// GO-ANTIPATTERN-AUDIT-2026-07-01 Wave 2 (issue #1520).
func (r *WorkflowExecutionReconciler) checkPendingCooldownOrBlock(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution, logger logr.Logger) (ctrl.Result, error, bool) {
	currentWFEKey := fmt.Sprintf("%s/%s", wfe.Namespace, wfe.Name)
	remaining, active := r.CheckCooldownActive(ctx, wfe.Spec.TargetResource, wfe.Spec.WorkflowRef.WorkflowID, wfe.Spec.ClusterID, currentWFEKey)
	if !active {
		return ctrl.Result{}, nil, false
	}

	logger.Info("Blocking execution due to active cooldown",
		"targetResource", wfe.Spec.TargetResource,
		"remaining", remaining,
	)
	// Ensure phase is set to Pending if not already set (P0: Phase State Machine)
	if wfe.Status.Phase == "" || wfe.Status.Phase != workflowexecutionv1alpha1.PhasePending {
		if err := r.PhaseManager.TransitionTo(wfe, wephase.Pending); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to transition to Pending during cooldown: %w", err), true
		}
		if err := r.Status().Update(ctx, wfe); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to update phase to Pending during cooldown: %w", err), true
		}
	}
	// DD-EVENT-001 v1.1: Emit CooldownActive event (P2: Decision Point)
	r.Recorder.Event(wfe, corev1.EventTypeNormal, events.EventReasonCooldownActive,
		fmt.Sprintf("Execution deferred: cooldown active for %s (remaining: %s)", wfe.Spec.TargetResource, remaining.Round(time.Second)))

	// Stay in Pending, requeue after cooldown expires
	return ctrl.Result{RequeueAfter: remaining}, nil, true
}

// recordPendingSelectionAudit checks (via the non-cached APIReader,
// DD-STATUS-001) whether the execution resource already exists, and records
// the workflow.selection.completed audit event (Gap #5, BR-AUDIT-005)
// exactly once — skipping it when the resource already exists to preserve
// idempotency across reconciles. shouldReturn is true when the execution
// resource was deleted externally during Pending and the WFE was marked
// Failed. Extracted from reconcilePending per
// GO-ANTIPATTERN-AUDIT-2026-07-01 Wave 2 (issue #1520).
func (r *WorkflowExecutionReconciler) recordPendingSelectionAudit(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution, logger logr.Logger) (string, ctrl.Result, error, bool) {
	resourceName := weexecutor.ExecutionResourceName(wfe.Spec.TargetResource)
	if wfe.Spec.WorkflowRef.ExecutionEngine == executionEngineJob {
		resolvedName, resolveErr := weexecutor.ResolveJobExecutionResourceName(wfe)
		if resolveErr != nil {
			logger.Error(resolveErr, "Failed to resolve Job execution identity",
				"workflow_execution_name", wfe.Name,
				"workflow_execution_namespace", wfe.Namespace,
			)
			return resourceName, ctrl.Result{}, fmt.Errorf("resolve Job execution identity: %w", resolveErr), true
		}
		resourceName = resolvedName
	}
	resourceExists := false
	switch wfe.Spec.WorkflowRef.ExecutionEngine {
	case executionEngineJob:
		var auditResult ctrl.Result
		var auditErr error
		var shouldReturn bool
		resourceExists, auditResult, auditErr, shouldReturn = r.checkPendingJobResource(ctx, wfe, resourceName, logger)
		if shouldReturn {
			return resourceName, auditResult, auditErr, true
		}
	case workflowexecutionv1alpha1.ExecutionEngineTekton:
		var tekResult ctrl.Result
		var tekErr error
		var tekReturn bool
		resourceExists, tekResult, tekErr, tekReturn = r.checkPendingPipelineRunExistence(ctx, wfe, resourceName, logger)
		if tekReturn {
			return resourceName, tekResult, tekErr, true
		}
	case executionEngineAnsible:
		// AWX manages jobs externally — no K8s resource to check.
		// Use ExecutionRef as the idempotency signal.
		resourceExists = wfe.Status.ExecutionRef != nil
	default:
		logger.Info("Unknown engine for existence check, skipping audit guard",
			"engine", wfe.Spec.WorkflowRef.ExecutionEngine)
	}

	if !resourceExists {
		// Issue #1711 cascade (DD-KA-001 v1.1): WorkflowName is now Required and
		// catalog-authoritative on WorkflowRef's embedded WorkflowSnapshot (Issue
		// #1661 Change 12), so it's read straight from the CRD spec here instead
		// of the deferred empty-string placeholder (see IT-AW-1111-001 for the
		// original SOC2 CC8.1 rationale on why workflow_id alone was sufficient
		// before this field existed).
		if err := r.AuditManager.RecordWorkflowSelectionCompleted(ctx, wfe, wfe.Spec.WorkflowRef.WorkflowName); err != nil {
			logger.Error(err, "Failed to record mandatory workflow.selection.completed audit event")
			return resourceName, ctrl.Result{}, fmt.Errorf("record workflow.selection.completed audit event: %w", err), true
		}
	} else {
		logger.V(2).Info("Skipping workflow.selection.completed audit event - execution resource already exists",
			"resource", resourceName, "engine", wfe.Spec.WorkflowRef.ExecutionEngine)
	}

	return resourceName, ctrl.Result{}, nil, false
}

// classifyJobCollision resolves a Job-engine AlreadyExists collision
// (DD-WE-010: never resolved by deleting the existing Job). Returns
// (result, decided, error): decided=true means the caller must return the
// decision immediately (fleet-disabled requeue, transient lookup error, the
// Deduplicated terminal mark, the unverified-collision requeue, or the
// bounded own-backend-collision requeue); decided=false falls through to
// the generic Unknown classification (a foreign or unlabeled occupant of
// the deterministic per-WFE Job name, or a verified own-backend mismatch
// observed twice). #2792 (DD-AF-022): dispatch evidence exists (this lane
// follows a create attempt), so the fleet-disabled class requeues at the
// bounded cadence. The acquired client is reused for the owner lookup so a
// transient lookup failure requeues instead of terminal-marking the WFE as
// Unknown (#2796, CodeRabbit 7A1GDF). #2796 (CodeRabbit 7A1GDJ rounds 4/5):
// when the owner label names the CURRENT WFE, the label alone authorizes
// nothing — an UNVERIFIED collision (createErr carries
// weexecutor.ErrUnverifiedCollision: the executor's verification read
// could not be performed — NotFound, ServiceUnavailable, timeout,
// Forbidden) requeues without bound, because it is never terminal
// evidence and Unknown is reserved for a VERIFIED mismatch; a verified
// mismatch requeues through the bounded OwnBackendCollisionObserved
// protocol (the next reconcile's existence check performs the real identity
// verification — IsExpectedJob / verifyExistingJob — and adopts on a match)
// and only a second spaced observation falls back to the Unknown mark.
func (r *WorkflowExecutionReconciler) classifyJobCollision(
	ctx context.Context,
	wfe *workflowexecutionv1alpha1.WorkflowExecution,
	resourceName string,
	createErr error,
) (ctrl.Result, bool, error) {
	executionClient, clientErr := r.executionClientFor(ctx, wfe.Spec.ClusterID)
	if clientErr != nil {
		if errors.Is(clientErr, fleet.ErrFleetDisabled) {
			return ctrl.Result{RequeueAfter: configWaitFleetRestored}, true, nil
		}
		return ctrl.Result{}, true, fmt.Errorf("get execution client for Job collision classification: %w", clientErr)
	}
	originalWFE, jobUID, lookupErr := r.getOriginalWFEFromJob(ctx, executionClient, resourceName)
	if lookupErr != nil {
		// Transient owner-lookup failure: requeue rather than guessing
		// Unknown or Deduplicated. When the create error already carries
		// the unverified-collision class, the warning is still emitted
		// (#2796, CodeRabbit 7BAR63): operators must see the diagnosable
		// loop exactly as in the verified-read lane below; no ownership is
		// inferred from the failed read.
		if createErr != nil && errors.Is(createErr, weexecutor.ErrUnverifiedCollision) {
			r.emitCollisionUnverifiedWarning(wfe, resourceName, createErr)
		}
		return ctrl.Result{}, true, lookupErr
	}
	if originalWFE != "" && originalWFE != wfe.Name {
		// Issue #190: preserve the existing collision classification, but
		// never delete or replace the Job that supplied the evidence.
		return ctrl.Result{}, true, r.MarkFailedAsDeduplicated(ctx, wfe, originalWFE)
	}
	if originalWFE == wfe.Name {
		if createErr != nil && errors.Is(createErr, weexecutor.ErrUnverifiedCollision) {
			r.emitCollisionUnverifiedWarning(wfe, resourceName, createErr)
			return ctrl.Result{RequeueAfter: backendNotFoundConfirmDelay}, true, nil
		}
		return r.requeueOrBoundOwnBackendCollision(ctx, wfe, resourceName, jobUID)
	}
	return ctrl.Result{}, false, nil
}

// emitCollisionUnverifiedWarning emits the rate-limited CollisionUnverified
// warning for an unverified create-collision (#2796, CodeRabbit 7A1GDJ
// rounds 5/6, 7BAR63): the collision could not be verified — the executor's
// verification read could not be performed (NotFound, ServiceUnavailable,
// timeout, Forbidden) while the create proved the resource exists
// server-side. Never terminal evidence: the caller requeues without bound
// until the read converges (a permanently failing read keeps the WFE
// Pending and observable; the EventCorrelator rate-limits this event, which
// carries the failure cause). The repeated selection audit is idempotent
// server-side (DD-AUDIT-010 deterministic event_id). The cause is flattened
// onto one line and clamped: Kubernetes event messages are capped (~1KB
// server-side), and a pathological multi-KB Forbidden text would otherwise
// get the event write rejected in exactly the permanent-class loop this
// event exists to make diagnosable (the executor's log carries the full
// cause independently).
func (r *WorkflowExecutionReconciler) emitCollisionUnverifiedWarning(wfe *workflowexecutionv1alpha1.WorkflowExecution, resourceName string, createErr error) {
	cause := strings.ReplaceAll(createErr.Error(), "\n", "; ")
	if len(cause) > 1024 {
		cause = cause[:1024] + "…(truncated)"
	}
	r.Recorder.Event(wfe, corev1.EventTypeWarning, events.EventReasonCollisionUnverified,
		fmt.Sprintf("Execution resource %s collided but could not be verified; requeueing: %s",
			resourceName, cause))
}

// requeueOrBoundOwnBackendCollision handles a VERIFIED own-backend
// collision — a create-collision whose Job carries the CURRENT WFE's owner
// metadata and whose identity check ran (#2796, CodeRabbit 7A1GDJ round 4;
// unverified collisions are requeued earlier in classifyJobCollision and
// never reach this). The owner metadata alone must not authorize adoption:
// the first observation persists the OwnBackendCollisionObserved condition
// (bound to the observed Job's UID, #2796 CodeRabbit 7BAR7C) and requeues
// (the next reconcile's existence check performs the real identity
// verification — IsExpectedJob on the warmed cache, then verifyExistingJob
// on the create path — and adopts on a match). Only a SECOND observation,
// at least backendNotFoundConfirmDelay after the first and of the SAME Job
// (same UID), falls back to the generic Unknown mark, bounding the requeue
// loop for a permanently mismatched occupant (label forgery, external
// mutation, cross-version template drift). A Job REPLACEMENT (same
// deterministic name, different UID) restarts the observation from scratch:
// each mismatched Job gets its own spaced pair of observations before any
// terminal mark. The condition is inert outside this lane: adoption
// transitions the WFE past Pending, where it is never read again.
func (r *WorkflowExecutionReconciler) requeueOrBoundOwnBackendCollision(
	ctx context.Context,
	wfe *workflowexecutionv1alpha1.WorkflowExecution,
	resourceName string,
	jobUID types.UID,
) (ctrl.Result, bool, error) {
	cond := meta.FindStatusCondition(wfe.Status.Conditions, weconditions.ConditionOwnBackendCollisionObserved)
	if cond != nil && cond.Status == metav1.ConditionTrue &&
		cond.Message != "" && jobUID != "" && observedCollisionJobUID(cond.Message) != "" &&
		observedCollisionJobUID(cond.Message) != string(jobUID) {
		// The occupying Job was replaced (same name, different UID): the
		// recorded observation belongs to the deleted object. Remove and
		// re-set the condition so LastTransitionTime resets — a plain
		// SetStatusCondition would keep the aged timestamp (Status stays
		// True) and the next observation could terminal-mark the
		// replacement without its own spaced pair (#2796, CodeRabbit
		// 7BAR7C).
		meta.RemoveStatusCondition(&wfe.Status.Conditions, weconditions.ConditionOwnBackendCollisionObserved)
		cond = nil
	}
	if cond == nil || cond.Status != metav1.ConditionTrue {
		meta.SetStatusCondition(&wfe.Status.Conditions, metav1.Condition{
			Type:               weconditions.ConditionOwnBackendCollisionObserved,
			Status:             metav1.ConditionTrue,
			Reason:             "OwnLabelCollisionObserved",
			Message:            fmt.Sprintf("job-uid=%s; execution Job %s collided carrying this WFE's owner metadata; requeueing for identity verification (#2796)", jobUID, resourceName),
			ObservedGeneration: wfe.Generation,
		})
		if err := r.updateStatus(ctx, wfe, "record own-backend collision observation"); err != nil {
			return ctrl.Result{}, true, fmt.Errorf("persist own-backend collision observation: %w", err)
		}
		return ctrl.Result{RequeueAfter: backendNotFoundConfirmDelay}, true, nil
	}
	elapsed := time.Since(cond.LastTransitionTime.Time)
	if elapsed < backendNotFoundConfirmDelay {
		return ctrl.Result{RequeueAfter: backendNotFoundConfirmDelay - elapsed}, true, nil
	}
	// Second spaced observation of the same own-labeled collision: the
	// identity verification had its chance and did not adopt. Fall back to
	// the generic fail-closed Unknown classification via decided=false.
	return ctrl.Result{}, false, nil
}

// observedCollisionJobUID extracts the Job UID recorded in an
// OwnBackendCollisionObserved condition message ("job-uid=<uid>; …").
// Empty when the condition predates the UID binding.
func observedCollisionJobUID(message string) string {
	const prefix = "job-uid="
	if !strings.HasPrefix(message, prefix) {
		return ""
	}
	rest := message[len(prefix):]
	if idx := strings.Index(rest, ";"); idx >= 0 {
		return rest[:idx]
	}
	return rest
}

// checkPendingPipelineRunExistence runs the Tekton pending-lane existence
// check (#2796): found → exists with the NotFound confirmation reset;
// NotFound with an ExecutionRef → the externally-deleted confirmation
// contract (classifyPendingPipelineRunMissing); other errors → wrapped
// requeue. Returns (exists, result, err, shouldReturn).
func (r *WorkflowExecutionReconciler) checkPendingPipelineRunExistence(
	ctx context.Context,
	wfe *workflowexecutionv1alpha1.WorkflowExecution,
	resourceName string,
	logger logr.Logger,
) (bool, ctrl.Result, error, bool) {
	executionClient, clientErr := r.executionClientFor(ctx, wfe.Spec.ClusterID)
	if clientErr != nil {
		// #2792 (DD-AF-022): see pendingExecutionClientError for the
		// terminal-vs-requeue classification.
		result, err := r.pendingExecutionClientError(ctx, wfe, clientErr, "PipelineRun existence check")
		return false, result, err, true
	}
	existingPR := &tektonv1.PipelineRun{}
	existingPR.SetGroupVersionKind(tektonv1.SchemeGroupVersion.WithKind("PipelineRun"))
	err := executionClient.Get(ctx, client.ObjectKey{Name: resourceName, Namespace: r.ExecutionNamespace}, existingPR)
	switch {
	case err == nil:
		if clearErr := r.clearBackendNotFoundObserved(ctx, wfe); clearErr != nil {
			return false, ctrl.Result{}, clearErr, true
		}
		return true, ctrl.Result{}, nil, false
	case apierrors.IsNotFound(err):
		if wfe.Status.ExecutionRef != nil {
			return r.classifyPendingPipelineRunMissing(ctx, wfe, resourceName, err, logger)
		}
		return false, ctrl.Result{}, nil, false
	default:
		return false, ctrl.Result{}, fmt.Errorf("check existing PipelineRun %s/%s: %w", r.ExecutionNamespace, resourceName, err), true
	}
}

// classifyPendingPipelineRunMissing resolves a NotFound PipelineRun
// existence check for a Pending WFE with an ExecutionRef (#2796, CodeRabbit
// 7A1GDJ/7A1GDQ): a single NotFound is not authoritative (informer lag on
// hub, gateway relay on remote) and the started audit is retried before any
// terminal mark. Returns (exists, result, err, shouldReturn): a
// cache-lag-disproven NotFound returns exists=true with shouldReturn=false —
// mirroring the Job site — so the caller continues with the resource marked
// existing (no duplicate selection audit, no create attempt against the
// live backend); every other decision returns shouldReturn=true.
func (r *WorkflowExecutionReconciler) classifyPendingPipelineRunMissing(
	ctx context.Context,
	wfe *workflowexecutionv1alpha1.WorkflowExecution,
	resourceName string,
	notFoundErr error,
	logger logr.Logger,
) (bool, ctrl.Result, error, bool) {
	outcome, clsResult, clsErr := r.classifyMissingBackend(ctx, wfe, resourceName, func() client.Object {
		pr := &tektonv1.PipelineRun{}
		pr.SetGroupVersionKind(tektonv1.SchemeGroupVersion.WithKind("PipelineRun"))
		return pr
	}, logger)
	switch outcome {
	case backendMissingExists:
		// Cache lag disproven: the backend is present on the authoritative
		// read; continue the normal pending flow with the resource marked
		// existing.
		return true, ctrl.Result{}, nil, false
	case backendMissingUnconfirmed:
		return false, clsResult, clsErr, true
	default:
		if auditErr := r.retryStartedAuditBeforeTerminal(ctx, wfe); auditErr != nil {
			logger.Error(auditErr, "Started-audit retry failed; staying Pending instead of terminal-marking")
			return false, ctrl.Result{}, auditErr, true
		}
		logger.Error(notFoundErr, "Execution resource confirmed deleted externally during Pending phase",
			"engine", wfe.Spec.WorkflowRef.ExecutionEngine)
		result, markErr := r.MarkFailed(ctx, wfe, nil)
		return false, result, markErr, true
	}
}

// backendNotFoundConfirmDelay is the minimum spacing between the first and
// the confirming NotFound observation of a remote execution backend
// (#2796, CodeRabbit 7A1GDJ).
const backendNotFoundConfirmDelay = 30 * time.Second

// shortObservationRequeue is the bounded cadence at which the persisted
// two-step NotFound confirmation requeues between persisted observations
// (the promotion to a persisted second observation is short-lived: the next
// reconcile performs the confirming observation).
const shortObservationRequeue = time.Second

// The persisted two-step confirmation protocol's condition reasons: a NotFound
// observation first promotes FirstNotFoundObserved →
// SecondNotFoundObserved (each write persisted before it is relied upon),
// and only a later reconcile observing Second confirms external deletion.
// A stale FIRST observation left behind by a failed clear can therefore
// never confirm a deletion off its old timestamp (the SECOND-reason
// residual is documented on clearBackendNotFoundObserved).
const (
	reasonFirstNotFoundObservation  = "FirstNotFoundObservation"
	reasonSecondNotFoundObservation = "SecondNotFoundObservation"
)

// backendMissingOutcome classifies a NotFound existence-check result for a
// WFE whose ExecutionRef is set (#2796, CodeRabbit 7A1GDJ/7A1GDQ).
type backendMissingOutcome int

const (
	// backendMissingUnconfirmed: not yet authoritative — requeue, never
	// terminal-mark.
	backendMissingUnconfirmed backendMissingOutcome = iota
	// backendMissingConfirmed: authoritative absence — the caller may
	// terminal-mark after the started-audit retry.
	backendMissingConfirmed
	// backendMissingExists: the first NotFound was a stale/cached read; the
	// backend is present.
	backendMissingExists
)

// classifyMissingBackend decides whether a NotFound existence check for a
// WFE's referenced backend is an authoritative externally-deleted
// classification (#2796): a cached read (hub informer lag) or a
// gateway-relayed read (remote cluster) is not authoritative on its own, so
// a WFE whose backend may still exist must never be terminal-marked off a
// single NotFound. Hub identities confirm in-reconcile through the uncached
// APIReader; remote identities use a PERSISTED three-observation protocol —
// first NotFound writes the BackendNotFoundObserved condition
// (FirstNotFoundObservation), a later NotFound at least
// backendNotFoundConfirmDelay after promotes it to a persisted
// SecondNotFoundObservation (short requeue), and only a still-later
// NotFound observing that persisted second state confirms — so every state
// transition is written before it is relied upon and a stale condition left
// behind by a failed clear cannot let a single fresh NotFound confirm off a
// stale FIRST observation (the SECOND-reason exception — a failed clear of
// a persisted Second observation — is an accepted residual documented on
// clearBackendNotFoundObserved).
// newProbe builds the engine's backend object for the authoritative hub
// re-read.
func (r *WorkflowExecutionReconciler) classifyMissingBackend(
	ctx context.Context,
	wfe *workflowexecutionv1alpha1.WorkflowExecution,
	resourceName string,
	newProbe func() client.Object,
	logger logr.Logger,
) (backendMissingOutcome, ctrl.Result, error) {
	if wfe.Spec.ClusterID == "" {
		// Hub: the APIReader bypasses the informer cache — an immediate
		// authoritative second observation in the same reconcile.
		probe := newProbe()
		err := r.APIReader.Get(ctx, client.ObjectKey{Name: resourceName, Namespace: r.ExecutionNamespace}, probe)
		switch {
		case err == nil:
			logger.Info("Backend NotFound was informer-cache lag; backend present on authoritative read",
				"resource", resourceName, "engine", wfe.Spec.WorkflowRef.ExecutionEngine)
			return backendMissingExists, ctrl.Result{}, nil
		case apierrors.IsNotFound(err):
			return backendMissingConfirmed, ctrl.Result{}, nil
		default:
			return backendMissingUnconfirmed, ctrl.Result{}, fmt.Errorf("authoritative re-read of backend %s/%s: %w", r.ExecutionNamespace, resourceName, err)
		}
	}
	// Remote: the gateway-side read cannot be verified uncached from the
	// controller, so confirm across reconciles with a PERSISTED two-step
	// protocol (#2796, CodeRabbit 7A1GDJ): every state transition is
	// written before it is relied upon, so a failed clear cannot let a
	// single fresh NotFound confirm off a stale FIRST observation (the
	// SECOND-reason residual is documented on clearBackendNotFoundObserved).
	cond := meta.FindStatusCondition(wfe.Status.Conditions, weconditions.ConditionBackendNotFoundObserved)
	if cond == nil || cond.Status != metav1.ConditionTrue {
		// First observation (a cleared/non-True condition counts as none:
		// the confirmation restarts from scratch after the backend
		// reappeared).
		meta.SetStatusCondition(&wfe.Status.Conditions, metav1.Condition{
			Type:               weconditions.ConditionBackendNotFoundObserved,
			Status:             metav1.ConditionTrue,
			Reason:             reasonFirstNotFoundObservation,
			Message:            fmt.Sprintf("Execution backend %s was NotFound once through the fleet client; confirming before terminal classification (#2796)", resourceName),
			ObservedGeneration: wfe.Generation,
		})
		if err := r.updateStatus(ctx, wfe, "record first backend NotFound observation"); err != nil {
			return backendMissingUnconfirmed, ctrl.Result{}, fmt.Errorf("persist first backend NotFound observation: %w", err)
		}
		logger.Info("Recorded first backend NotFound observation; requeueing to confirm",
			"resource", resourceName, "clusterID", wfe.Spec.ClusterID)
		return backendMissingUnconfirmed, ctrl.Result{RequeueAfter: backendNotFoundConfirmDelay}, nil
	}
	if cond.Reason != reasonSecondNotFoundObservation {
		if elapsed := time.Since(cond.LastTransitionTime.Time); elapsed < backendNotFoundConfirmDelay {
			return backendMissingUnconfirmed, ctrl.Result{RequeueAfter: backendNotFoundConfirmDelay - elapsed}, nil
		}
		// Promote to the second observation and persist it: the confirming
		// reconcile must see a Second observation that was WRITTEN by a
		// previous NotFound reconcile, never a stale first observation left
		// behind by a failed clear.
		meta.SetStatusCondition(&wfe.Status.Conditions, metav1.Condition{
			Type:               weconditions.ConditionBackendNotFoundObserved,
			Status:             metav1.ConditionTrue,
			Reason:             reasonSecondNotFoundObservation,
			Message:            fmt.Sprintf("Execution backend %s was NotFound again after the confirm delay; one more observation confirms external deletion (#2796)", resourceName),
			ObservedGeneration: wfe.Generation,
		})
		if err := r.updateStatus(ctx, wfe, "record second backend NotFound observation"); err != nil {
			return backendMissingUnconfirmed, ctrl.Result{}, fmt.Errorf("persist second backend NotFound observation: %w", err)
		}
		logger.Info("Recorded second backend NotFound observation; requeueing for the confirming observation",
			"resource", resourceName, "clusterID", wfe.Spec.ClusterID)
		return backendMissingUnconfirmed, ctrl.Result{RequeueAfter: shortObservationRequeue}, nil
	}
	return backendMissingConfirmed, ctrl.Result{}, nil
}

// clearBackendNotFoundObserved resolves a stale first-observation condition
// once the backend is observed again (the externally-deleted confirmation
// must restart from scratch on any subsequent disappearance). The clear
// PROPAGATES its failure (#2796 implementation review): a silently-failed
// clear would leave the old True condition persisted, and a later single
// NotFound could confirm off its stale timestamp — so the caller requeues
// and retries the clear instead of continuing.
//
// Accepted residual (#2796 adversarial review, CodeRabbit 7BAR6w; owner
// decision): a failed clear of a SECOND-reason condition leaves a persisted
// SecondNotFoundObservation that the next NotFound confirms immediately
// (no additional delay). After a successful backend read whose clear write
// failed, that confirming NotFound can be a single stale relay read, so the
// WFE can terminal-mark while the backend exists. Accepted because the
// window is self-limiting: the clear failure propagates and the reconcile
// requeues and retries the clear while the backend is observed, and the
// confirming terminal write shares the same apiserver status-write path
// that just failed. The stale-FIRST hazard (a single fresh NotFound
// confirming off a first observation) is closed by the persisted protocol.
func (r *WorkflowExecutionReconciler) clearBackendNotFoundObserved(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution) error {
	cond := meta.FindStatusCondition(wfe.Status.Conditions, weconditions.ConditionBackendNotFoundObserved)
	if cond == nil || cond.Status != metav1.ConditionTrue {
		return nil
	}
	meta.SetStatusCondition(&wfe.Status.Conditions, metav1.Condition{
		Type:               weconditions.ConditionBackendNotFoundObserved,
		Status:             metav1.ConditionFalse,
		Reason:             "BackendObserved",
		Message:            "Execution backend observed again; NotFound confirmation reset (#2796)",
		ObservedGeneration: wfe.Generation,
	})
	if err := r.updateStatus(ctx, wfe, "clear backend NotFound observation"); err != nil {
		return fmt.Errorf("persist backend NotFound observation clear: %w", err)
	}
	return nil
}

// retryStartedAuditBeforeTerminal re-attempts the mandatory
// execution.workflow.started audit for a Pending WFE with an ExecutionRef
// whose backend is being classified as externally deleted (#2796,
// CodeRabbit 7A1GDQ): the started audit is recorded only on the Running
// transition, so a WFE whose started-audit write failed earlier would end
// its life terminal without the event. The call needs only the recorded
// reference, not the backend object. At-least-once: a WFE whose audit
// already succeeded (phase-write failure case) may emit a duplicate.
func (r *WorkflowExecutionReconciler) retryStartedAuditBeforeTerminal(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution) error {
	ref := wfe.Status.ExecutionRef
	if ref == nil {
		return nil
	}
	if err := r.AuditManager.RecordExecutionWorkflowStarted(ctx, wfe, ref.Name, r.ExecutionNamespace); err != nil {
		return fmt.Errorf("retry started audit before externally-deleted classification: %w", err)
	}
	return nil
}

// pendingExecutionClientError classifies a pending-lane execution-client
// error for the caller to return immediately (#2792, CodeRabbit CR-C):
// the permanent fleet-disabled mismatch is a terminal ConfigurationError —
// but only when no execution backend can exist: neither an ExecutionRef nor
// the ExecutionCreationAttempted evidence (persisted durably before executor
// Create) is present. With either set, a backend may be running, so the WFE
// stays nonterminal with an explicit one-minute requeue (no error, so
// controller-runtime honors the cadence instead of applying its own backoff)
// and the backend is adopted or cleaned up once fleet returns. Every other
// error is a wrapped requeue error.
func (r *WorkflowExecutionReconciler) pendingExecutionClientError(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution, clientErr error, what string) (ctrl.Result, error) {
	if !executionBackendMayExist(wfe) {
		if handled, markErr := r.markFleetDisabled(ctx, wfe, clientErr); handled {
			return ctrl.Result{}, markErr
		}
	} else if errors.Is(clientErr, fleet.ErrFleetDisabled) {
		log.FromContext(ctx).Info("Fleet execution disabled while an execution backend may exist; requeuing at a bounded cadence",
			"wfe", wfe.Name, "clusterID", wfe.Spec.ClusterID)
		return ctrl.Result{RequeueAfter: configWaitFleetRestored}, nil
	}
	return ctrl.Result{}, fmt.Errorf("get execution client for %s: %w", what, clientErr)
}

// executionBackendMayExist reports whether durable status evidence says an
// execution backend may have been created for the WFE: an ExecutionRef, or
// the ExecutionCreationAttempted condition set durably before executor
// Create (#2792) — the latter covers a backend whose ExecutionRef write
// failed after creation.
func executionBackendMayExist(wfe *workflowexecutionv1alpha1.WorkflowExecution) bool {
	if wfe.Status.ExecutionRef != nil {
		return true
	}
	return meta.FindStatusCondition(wfe.Status.Conditions, weconditions.ConditionExecutionCreationAttempted) != nil
}

func (r *WorkflowExecutionReconciler) checkPendingJobResource(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution, resourceName string, logger logr.Logger) (bool, ctrl.Result, error, bool) {
	executionClient, clientErr := r.executionClientFor(ctx, wfe.Spec.ClusterID)
	if clientErr != nil {
		// #2792 (DD-AF-022): see pendingExecutionClientError for the
		// terminal-vs-requeue classification.
		result, err := r.pendingExecutionClientError(ctx, wfe, clientErr, "Job existence check")
		return false, result, err, true
	}

	existingJob := &batchv1.Job{}
	existingJob.SetGroupVersionKind(batchv1.SchemeGroupVersion.WithKind("Job"))
	err := executionClient.Get(ctx, client.ObjectKey{Name: resourceName, Namespace: r.ExecutionNamespace}, existingJob)
	switch {
	case err == nil:
		if clearErr := r.clearBackendNotFoundObserved(ctx, wfe); clearErr != nil {
			return false, ctrl.Result{}, clearErr, true
		}
		return r.jobMatchesPendingWFE(ctx, wfe, resourceName, existingJob, logger), ctrl.Result{}, nil, false
	case apierrors.IsNotFound(err):
		if wfe.Status.ExecutionRef == nil {
			return false, ctrl.Result{}, nil, false
		}
		// #2796 (CodeRabbit 7A1GDJ/7A1GDQ): confirm the absence before any
		// terminal mark, and retry the started audit first.
		outcome, clsResult, clsErr := r.classifyMissingBackend(ctx, wfe, resourceName, func() client.Object {
			job := &batchv1.Job{}
			job.SetGroupVersionKind(batchv1.SchemeGroupVersion.WithKind("Job"))
			return job
		}, logger)
		switch outcome {
		case backendMissingExists:
			return true, ctrl.Result{}, nil, false
		case backendMissingUnconfirmed:
			return false, clsResult, clsErr, true
		default:
			if auditErr := r.retryStartedAuditBeforeTerminal(ctx, wfe); auditErr != nil {
				logger.Error(auditErr, "Started-audit retry failed; staying Pending instead of terminal-marking")
				return false, ctrl.Result{}, auditErr, true
			}
			logger.Error(err, "Execution resource confirmed deleted externally during Pending phase",
				"engine", wfe.Spec.WorkflowRef.ExecutionEngine)
			result, markErr := r.MarkFailed(ctx, wfe, nil)
			return false, result, markErr, true
		}
	default:
		logger.Error(err, "Failed to check existing Job",
			"execution_namespace", r.ExecutionNamespace,
			"execution_name", resourceName,
		)
		return false, ctrl.Result{}, fmt.Errorf("check existing Job %s/%s: %w", r.ExecutionNamespace, resourceName, err), true
	}
}

func (r *WorkflowExecutionReconciler) jobMatchesPendingWFE(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution, resourceName string, existingJob *batchv1.Job, logger logr.Logger) bool {
	if r.ExecutorRegistry == nil {
		return true
	}
	exec, err := r.ExecutorRegistry.Get(executionEngineJob)
	if err != nil {
		return true
	}
	jobExec, ok := exec.(*weexecutor.JobExecutor)
	if !ok {
		return true
	}
	if jobExec.IsExpectedJob(ctx, wfe, existingJob, r.ExecutionNamespace) {
		return true
	}
	logger.Info("Existing Job name is occupied by a foreign or mismatched resource; selection audit will be recorded", "resource", resourceName)
	return false
}

// createPendingExecutionResource dispatches to the engine-specific executor
// (BR-WE-014) to create the execution resource, handling the
// already-exists collision path (DD-WE-003 Layer 2: Tekton delegates to
// HandleAlreadyExists; Job collisions fail closed without stale replacement,
// DD-WE-010). shouldReturn is true when
// the caller must immediately return (result, err) — unsupported engine,
// unresolvable collision, or hard creation failure. Reads the engine
// directly from the immutable wfe.Spec.WorkflowRef.ExecutionEngine, already
// validated non-empty by resolvePendingSchemaAndEngine before this is
// called. Extracted from reconcilePending per
// GO-ANTIPATTERN-AUDIT-2026-07-01 Wave 2 (issue #1520).
func (r *WorkflowExecutionReconciler) createPendingExecutionResource(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution, resourceName string, createOpts weexecutor.CreateOptions, logger logr.Logger) (*weexecutor.CreateResult, ctrl.Result, error, bool) {
	exec, err := r.ExecutorRegistry.Get(wfe.Spec.WorkflowRef.ExecutionEngine)
	if err != nil {
		// Issue #868: Provide actionable guidance for unavailable engines
		guidance := engineGuidance(wfe.Spec.WorkflowRef.ExecutionEngine)
		msg := fmt.Sprintf("execution engine %q is not available -- %s", wfe.Spec.WorkflowRef.ExecutionEngine, guidance)
		logger.Error(err, "Unsupported execution engine", "engine", wfe.Spec.WorkflowRef.ExecutionEngine)
		r.Recorder.Event(wfe, corev1.EventTypeWarning, events.EventReasonWorkflowValidationFailed, msg)
		markErr := r.MarkFailedWithReason(ctx, wfe, "UnsupportedEngine", msg)
		return &weexecutor.CreateResult{}, ctrl.Result{}, markErr, true
	}

	logger.Info("Creating execution resource",
		"engine", wfe.Spec.WorkflowRef.ExecutionEngine,
		"resource", resourceName,
		"execution_namespace", r.ExecutionNamespace,
	)

	// DD-WE-006 / F6: Dependencies, parameter names, and dependency validation
	// already resolved by resolveSchemaMetadata above (createOpts is populated).

	// #2792 (CodeRabbit): durably record that backend creation is being
	// attempted BEFORE exec.Create, so finalization can distinguish "failed
	// before any backend could exist" from "a backend may have been created
	// but the ExecutionRef write failed". If this write fails, Create does
	// not run on this reconcile — no backend can exist from it.
	meta.SetStatusCondition(&wfe.Status.Conditions, metav1.Condition{
		Type:               weconditions.ConditionExecutionCreationAttempted,
		Status:             metav1.ConditionTrue,
		Reason:             "Dispatching",
		Message:            fmt.Sprintf("Dispatching %s execution resource %s", wfe.Spec.WorkflowRef.ExecutionEngine, resourceName),
		ObservedGeneration: wfe.Generation,
	})
	if err := r.updateStatus(ctx, wfe, "Pending with creation-attempt evidence"); err != nil {
		return &weexecutor.CreateResult{}, ctrl.Result{}, err, true
	}

	createResult, createErr := exec.Create(ctx, wfe, r.ExecutionNamespace, createOpts)
	if createErr == nil {
		return createResult, ctrl.Result{}, nil, false
	}

	if errors.Is(createErr, weexecutor.ErrAWXLaunchRecoveryPending) {
		wfe.Status.AWXLaunchRecoveryRetryCount++
		conditionReason := "AWXLaunchRecoveryPending"
		if wfe.Status.AWXLaunchRecoveryRetryCount >= awxLaunchRecoveryMaxRetries {
			conditionReason = "AWXLaunchRecoveryExhausted"
		}
		meta.SetStatusCondition(&wfe.Status.Conditions, metav1.Condition{
			Type:               "AWXLaunchRecovery",
			Status:             metav1.ConditionFalse,
			Reason:             conditionReason,
			Message:            createErr.Error(),
			ObservedGeneration: wfe.Generation,
		})
		if err := r.updateStatus(ctx, wfe, "AWX launch recovery"); err != nil {
			return &weexecutor.CreateResult{}, ctrl.Result{}, err, true
		}
		if wfe.Status.AWXLaunchRecoveryRetryCount >= awxLaunchRecoveryMaxRetries {
			logger.Error(createErr, "AWX launch recovery retry budget exhausted; retaining Pending phase")
			return &weexecutor.CreateResult{}, ctrl.Result{}, nil, true
		}
		logger.Info("AWX launch response is ambiguous; retrying label discovery",
			"attempt", wfe.Status.AWXLaunchRecoveryRetryCount,
			"maxAttempts", awxLaunchRecoveryMaxRetries)
		return &weexecutor.CreateResult{}, ctrl.Result{RequeueAfter: awxLaunchRecoveryRequeue}, nil, true
	}
	if !apierrors.IsAlreadyExists(createErr) {
		logger.Error(createErr, "Failed to create execution resource", "engine", wfe.Spec.WorkflowRef.ExecutionEngine)
		// #2792 (DD-AF-022): dispatch evidence was durably written above
		// (ConditionExecutionCreationAttempted, before exec.Create), so the
		// fleet-disabled class requeues at the bounded cadence like the
		// sibling sites instead of terminal-marking — the probe-order race
		// (fleet flips off between the existence check and Create) must not
		// discard a WFE that can recover once fleet returns.
		if errors.Is(createErr, fleet.ErrFleetDisabled) {
			return &weexecutor.CreateResult{}, ctrl.Result{RequeueAfter: configWaitFleetRestored}, nil, true
		}
		markErr := r.MarkFailedWithReason(ctx, wfe, "Unknown",
			fmt.Sprintf("Failed to create %s execution resource: %v", wfe.Spec.WorkflowRef.ExecutionEngine, createErr))
		return &weexecutor.CreateResult{}, ctrl.Result{}, markErr, true
	}

	// DD-WE-003 Layer 2: Execution-time collision handling
	result, res, err := r.handleCreateAlreadyExists(ctx, wfe, resourceName, createErr)
	return result, res, err, true
}

// handleCreateAlreadyExists resolves a DD-WE-003 Layer 2 execution-time
// collision (the execution resource already exists): Tekton delegates to
// HandleAlreadyExists, Job collisions fail closed without deleting retained
// Jobs (DD-WE-010), and any other outcome
// (including non-tekton/non-job engines) fails the WFE with a
// fail-closed collision message. The caller always returns after this decision.
// Extracted from createPendingExecutionResource (Wave 6 6e-ii GREEN: nestif
// remediation) — pure code motion, no behavior change.
func (r *WorkflowExecutionReconciler) handleCreateAlreadyExists(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution, resourceName string, createErr error) (*weexecutor.CreateResult, ctrl.Result, error) {
	if wfe.Spec.WorkflowRef.ExecutionEngine == workflowexecutionv1alpha1.ExecutionEngineTekton {
		result, handleErr := r.HandleAlreadyExists(ctx, wfe, resourceName, createErr)
		return &weexecutor.CreateResult{}, result, handleErr
	}

	// DD-WE-010: Job identity is per WFE/RR, so an AlreadyExists collision is
	// never resolved by deleting the existing Job. The executor has already
	// recognized an exact same-WFE retry; reaching this branch means the
	// collision is foreign or could not be verified.
	if wfe.Spec.WorkflowRef.ExecutionEngine == executionEngineJob {
		result, res, err := r.classifyJobCollision(ctx, wfe, resourceName, createErr)
		if err != nil || result.RequeueAfter > 0 || res {
			return &weexecutor.CreateResult{}, result, err
		}
	}

	markErr := r.MarkFailedWithReason(ctx, wfe, "Unknown",
		fmt.Sprintf("Execution resource %s already exists and could not be verified", resourceName))
	return &weexecutor.CreateResult{}, ctrl.Result{}, markErr
}

// finalizePendingToRunning persists the created execution resource's
// warnings (Issue #501) and observability trail (execution.workflow.started
// audit — Gap #6/BR-AUDIT-005, ExecutionCreated condition — BR-WE-006),
// transitions the WFE to Running (P0: Phase State Machine), and requeues to
// poll execution status. Extracted from reconcilePending per
// GO-ANTIPATTERN-AUDIT-2026-07-01 Wave 2 (issue #1520).
func (r *WorkflowExecutionReconciler) finalizePendingToRunning(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution, createResult *weexecutor.CreateResult, logger logr.Logger) (ctrl.Result, error) {
	createdName := createResult.ResourceName

	// Issue #501: Process warnings from CreateResult (e.g., TokenTTL issues)
	for _, w := range createResult.Warnings {
		meta.SetStatusCondition(&wfe.Status.Conditions, metav1.Condition{
			Type:               w.Type,
			Status:             metav1.ConditionTrue,
			Reason:             w.Reason,
			Message:            w.Message,
			ObservedGeneration: wfe.Generation,
		})
		r.Recorder.Event(wfe, corev1.EventTypeWarning, w.Reason, w.Message)
		logger.Info("CreateResult warning applied", "type", w.Type, "reason", w.Reason)
	}

	// ========================================
	// BR-WE-006: Set ExecutionCreated condition
	// ========================================
	// #2792 (CodeRabbit CR-C): the ExecutionRef and ExecutionCreated
	// evidence are persisted BEFORE the started-audit write (DD-WE-009's
	// status-then-audit ordering). If the audit write fails, the WFE stays
	// Pending but durably records that a backend exists, so a later
	// fleet-disabled reconcile requeues instead of terminal-failing and
	// orphaning the running PipelineRun.
	weconditions.SetExecutionCreated(wfe, true,
		weconditions.ReasonExecutionCreated,
		fmt.Sprintf("%s execution resource %s created in %s namespace",
			wfe.Spec.WorkflowRef.ExecutionEngine, createdName, r.ExecutionNamespace))

	// ========================================
	// Step 3: Persist the execution reference while still Pending, BEFORE
	// the mandatory started audit (#2792 / CodeRabbit CR-C).
	// DD-WE-009 ordering note: this first commit records durable evidence
	// that a backend exists; if the audit write below fails, the WFE stays
	// Pending WITH the reference, so a retry re-enters the pending lane,
	// finds the existing resource, and re-attempts the audit — and a
	// fleet-disabled reconcile in between requeues (backend may exist)
	// instead of terminal-failing and orphaning the running resource.
	// ========================================
	now := metav1.Now()
	// #2796 (CodeRabbit 7BAR7L): preserve the recorded start time across
	// adoption retries — a retry after a failed started-audit write must
	// not move the persisted start time forward (completion computes the
	// duration from it).
	if wfe.Status.StartTime == nil {
		wfe.Status.StartTime = &now
	}
	wfe.Status.ExecutionRef = &corev1.LocalObjectReference{
		Name: createdName,
	}
	if err := r.updateStatus(ctx, wfe, "Pending with execution reference"); err != nil {
		return ctrl.Result{}, err
	}

	// ========================================
	// Gap #6: Record execution workflow started audit event (BR-AUDIT-005)
	// ========================================
	if err := r.AuditManager.RecordExecutionWorkflowStarted(ctx, wfe, createdName, r.ExecutionNamespace); err != nil {
		logger.Error(err, "Failed to record mandatory execution.workflow.started audit event")
		weconditions.SetAuditRecorded(wfe, false,
			weconditions.ReasonAuditFailed,
			fmt.Sprintf("Failed to record audit event: %v", err))
		return ctrl.Result{}, fmt.Errorf("record mandatory execution.workflow.started audit event: %w", err)
	} else {
		weconditions.SetAuditRecorded(wfe, true,
			weconditions.ReasonAuditSucceeded,
			"Audit event execution.workflow.started recorded to DataStorage")
	}

	// ========================================
	// Step 4: Transition to Running (P0: Phase State Machine) only after the
	// mandatory audit succeeded (ADR-032), committing the audit condition.
	// ========================================
	if err := r.PhaseManager.TransitionTo(wfe, wephase.Running); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to transition to Running: %w", err)
	}
	if err := r.updateStatus(ctx, wfe, "Running with conditions"); err != nil {
		return ctrl.Result{}, err
	}

	r.Recorder.Event(wfe, corev1.EventTypeNormal, events.EventReasonExecutionCreated,
		fmt.Sprintf("Created %s execution resource %s/%s", wfe.Spec.WorkflowRef.ExecutionEngine, r.ExecutionNamespace, createdName))

	// DD-EVENT-001 v1.1: PhaseTransition breadcrumb for Pending → Running
	r.emitPhaseTransition(wfe, "Pending", "Running")

	// Requeue to check execution status
	return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
}
