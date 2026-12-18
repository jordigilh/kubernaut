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

package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	aianalysisv1 "github.com/jordigilh/kubernaut/api/aianalysis/v1alpha1"
	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/remediationorchestrator/config"
	"github.com/jordigilh/kubernaut/pkg/remediationorchestrator/creator"
	"github.com/jordigilh/kubernaut/pkg/remediationorchestrator/helpers"
	"github.com/jordigilh/kubernaut/pkg/remediationorchestrator/metrics"
	"github.com/jordigilh/kubernaut/pkg/remediationorchestrator/phase"
	"github.com/jordigilh/kubernaut/pkg/remediationorchestrator/routing"
	"github.com/jordigilh/kubernaut/pkg/remediationrequest"
)

// TargetRef is a minimal struct to avoid importing routing or AI types.
type TargetRef struct {
	Kind      string
	Name      string
	Namespace string
}

// DualTargetResult holds the signal and remediation targets.
type DualTargetResult struct {
	Remediation TargetRef
}

// AnalyzingCallbacks provides reconciler methods needed by the AnalyzingHandler.
//
// Reference: Issue #666, TP-666-v1 §8.4
type AnalyzingCallbacks struct {
	AtomicStatusUpdate                func(ctx context.Context, rr *remediationv1.RemediationRequest, fn func() error) error
	IsWorkflowNotNeeded               func(ai *aianalysisv1.AIAnalysis) bool
	HandleWorkflowNotNeeded           func(ctx context.Context, rr *remediationv1.RemediationRequest, ai *aianalysisv1.AIAnalysis) (ctrl.Result, error)
	CreateApproval                    func(ctx context.Context, rr *remediationv1.RemediationRequest, ai *aianalysisv1.AIAnalysis) (string, error)
	TransitionApprovalCreationFailure func(ctx context.Context, rr *remediationv1.RemediationRequest, creationErr *creator.ApprovalCreationError) (ctrl.Result, error)
	HandleAIAnalysisStatus            func(ctx context.Context, rr *remediationv1.RemediationRequest, ai *aianalysisv1.AIAnalysis) (ctrl.Result, error)
	HandleRemediationTargetMissing    func(ctx context.Context, rr *remediationv1.RemediationRequest, ai *aianalysisv1.AIAnalysis) (ctrl.Result, error)
	EmitApprovalRequestedAudit        func(ctx context.Context, rr *remediationv1.RemediationRequest, confidence float64, workflowID string)
	RecordEvent                       func(rr *remediationv1.RemediationRequest, eventType string, reason string, message string)
	FetchFreshRR                      func(ctx context.Context, key client.ObjectKey) (*remediationv1.RemediationRequest, error)
	CheckPostAnalysisConditions       func(ctx context.Context, rr *remediationv1.RemediationRequest, workflowID, targetResource, preHash, actionType, executionClusterID string) (*routing.BlockingCondition, error)
	HandleBlocked                     func(ctx context.Context, rr *remediationv1.RemediationRequest, bc *routing.BlockingCondition, fromPhase, workflowID string) (ctrl.Result, error)
	AcquireLock                       func(ctx context.Context, target string) (bool, error)
	ReleaseLock                       func(ctx context.Context, target string) error
	CapturePreRemediationHash         func(ctx context.Context, kind, name, namespace, clusterID string) (hash string, degradedReason string, err error)
	ResolveDualTargets                func(rr *remediationv1.RemediationRequest, ai *aianalysisv1.AIAnalysis) DualTargetResult
	PersistPreHash                    func(ctx context.Context, rr *remediationv1.RemediationRequest, preHash string) error
	IsDryRun                          func() bool // #712, #736: returns true when dry-run mode is enabled
	WFECallbacks                      WFECreationCallbacks
}

// AnalyzingHandler encapsulates the reconcile logic for the Analyzing phase.
//
// Internalizes logic from reconciler.handleAnalyzingPhase (reconciler.go).
//
// Reference: Issue #666, TP-666-v1 §8.4, BR-ORCH-036, BR-ORCH-037
type AnalyzingHandler struct {
	k8sClient client.Client
	m         *metrics.Metrics
	callbacks AnalyzingCallbacks
}

func NewAnalyzingHandler(
	k8sClient client.Client,
	m *metrics.Metrics,
	callbacks AnalyzingCallbacks,
) *AnalyzingHandler {
	return &AnalyzingHandler{
		k8sClient: k8sClient,
		m:         m,
		callbacks: callbacks,
	}
}

func (h *AnalyzingHandler) Phase() phase.Phase {
	return phase.Analyzing
}

func (h *AnalyzingHandler) Handle(ctx context.Context, rr *remediationv1.RemediationRequest) (phase.TransitionIntent, error) {
	logger := log.FromContext(ctx).WithValues("remediationRequest", rr.Name)

	if rr.Status.EnsurePhaseProgress().AIAnalysisRef == nil {
		logger.V(1).Info("AIAnalysis not created yet, waiting")
		return phase.Requeue(config.RequeueGenericError, "AI ref not set"), nil
	}

	ai := &aianalysisv1.AIAnalysis{}
	err := h.k8sClient.Get(ctx, client.ObjectKey{
		Name:      rr.Status.EnsurePhaseProgress().AIAnalysisRef.Name,
		Namespace: rr.Status.EnsurePhaseProgress().AIAnalysisRef.Namespace,
	}, ai)
	if err != nil {
		if apierrors.IsNotFound(err) {
			logger.Info("AIAnalysis CRD not found, waiting for creation")
			return phase.Requeue(config.RequeueGenericError, "AI not found"), nil
		}
		logger.Error(err, "Failed to fetch AIAnalysis CRD")
		return phase.TransitionIntent{}, err
	}

	switch ai.Status.Phase {
	case "Completed":
		return h.handleCompleted(ctx, rr, ai)
	case "Failed":
		return h.handleFailed(ctx, rr, ai)
	case "Pending", "Investigating", "Analyzing":
		logger.V(1).Info("AIAnalysis in progress", "phase", ai.Status.Phase)
		return phase.Requeue(10*time.Second, "AI in progress"), nil
	default:
		logger.Info("Unknown AIAnalysis phase", "phase", ai.Status.Phase)
		return phase.Requeue(10*time.Second, "AI unknown phase"), nil
	}
}

func (h *AnalyzingHandler) handleCompleted(ctx context.Context, rr *remediationv1.RemediationRequest, ai *aianalysisv1.AIAnalysis) (phase.TransitionIntent, error) {
	logger := log.FromContext(ctx).WithValues("remediationRequest", rr.Name)

	// Set AIAnalysisComplete condition (best-effort)
	if err := h.callbacks.AtomicStatusUpdate(ctx, rr, func() error {
		remediationrequest.SetAIAnalysisComplete(rr, true,
			remediationrequest.ReasonAIAnalysisSucceeded,
			"AIAnalysis completed successfully", h.m)
		return nil
	}); err != nil {
		logger.Error(err, "Failed to update AIAnalysisComplete condition")
	}

	if h.callbacks.IsWorkflowNotNeeded(ai) {
		logger.Info("AIAnalysis: WorkflowNotNeeded - delegating to handler")
		result, err := h.callbacks.HandleWorkflowNotNeeded(ctx, rr, ai)
		if err != nil {
			return phase.TransitionIntent{}, err
		}
		return resultToIntent(result, "workflowNotNeeded"), nil
	}

	// #805 / BR-ORCH-036: NeedsHumanReview with no workflow → ManualReview NR
	if ai.Status.GetReview().NeedsHumanReview && ai.Status.GetRCAResult().SelectedWorkflow == nil {
		logger.Info("AIAnalysis completed with NeedsHumanReview (no workflow) - delegating to handler")
		result, err := h.callbacks.HandleAIAnalysisStatus(ctx, rr, ai)
		if err != nil {
			return phase.TransitionIntent{}, err
		}
		return resultToIntent(result, "needsHumanReview"), nil
	}

	// #712, #736: Dry-run intercept — stop pipeline before creating WFE or RAR
	if h.callbacks.IsDryRun() {
		logger.Info("Dry-run mode: completing without execution or verification")
		return phase.CompleteWithoutVerification("dry-run mode enabled"), nil
	}

	if ai.Status.GetApproval().ApprovalRequired {
		return h.handleApprovalRequired(ctx, rr, ai)
	}

	return h.handleDirectExecution(ctx, rr, ai)
}

func (h *AnalyzingHandler) handleApprovalRequired(ctx context.Context, rr *remediationv1.RemediationRequest, ai *aianalysisv1.AIAnalysis) (phase.TransitionIntent, error) {
	logger := log.FromContext(ctx).WithValues("remediationRequest", rr.Name)

	rarName, err := h.callbacks.CreateApproval(ctx, rr, ai)
	if err != nil {
		var creationErr *creator.ApprovalCreationError
		if errors.As(err, &creationErr) && h.callbacks.TransitionApprovalCreationFailure != nil {
			result, transitionErr := h.callbacks.TransitionApprovalCreationFailure(ctx, rr, creationErr)
			if transitionErr != nil {
				return phase.TransitionIntent{}, transitionErr
			}
			logger.Error(creationErr.Err, "RAR creation reached a terminal safety outcome",
				"outcome", creationErr.Outcome,
				"reason", creationErr.ReasonCode,
			)
			return resultToIntent(result, "approval creation safety outcome"), nil
		}
		logger.Error(err, "Failed to create RemediationApprovalRequest")
		if isWorkflowVerificationError(err) {
			return phase.Fail(remediationv1.FailurePhaseApproval, err, "workflow verification failed"), nil
		}
		return phase.Requeue(config.RequeueGenericError, "RAR creation failed"), nil
	}
	logger.Info("Created RemediationApprovalRequest", "rarName", rarName)

	sw := ai.Status.GetRCAResult().SelectedWorkflow
	if sw != nil {
		h.callbacks.RecordEvent(rr, "Normal", "ApprovalRequired",
			fmt.Sprintf("Human approval required (confidence %.0f%%): %s",
				sw.Confidence*100, ai.Status.GetApproval().ApprovalReason))
	}

	oldPhase := rr.Status.OverallPhase
	result, err := h.callbacks.HandleAIAnalysisStatus(ctx, rr, ai)
	if err != nil {
		return phase.TransitionIntent{}, err
	}
	_ = result

	intent := phase.Advance(phase.AwaitingApproval, "approval required")

	if oldPhase != phase.AwaitingApproval && sw != nil {
		h.callbacks.EmitApprovalRequestedAudit(ctx, rr, sw.Confidence, sw.WorkflowID)
	}

	return intent, nil
}

func (h *AnalyzingHandler) handleDirectExecution(ctx context.Context, rr *remediationv1.RemediationRequest, ai *aianalysisv1.AIAnalysis) (phase.TransitionIntent, error) {
	logger := log.FromContext(ctx).WithValues("remediationRequest", rr.Name)

	if intent, handled := h.checkStaleAnalyzingCache(ctx, rr, logger); handled {
		return intent, nil
	}

	if intent, handled, err := h.failIfRemediationTargetMissing(ctx, rr, ai, logger); handled {
		return intent, err
	}

	hashCtx, hashIntent, done, err := h.capturePreRemediationHashStep(ctx, rr, ai, logger)
	if done {
		return hashIntent, err
	}

	// Lock acquisition
	acquired, lockErr := h.callbacks.AcquireLock(ctx, hashCtx.targetResource)
	if lockErr != nil {
		logger.Error(lockErr, "Distributed lock acquisition failed", "target", hashCtx.targetResource)
		return phase.Requeue(config.RequeueGenericError, "lock acquisition failed"), nil
	}
	if !acquired {
		logger.V(1).Info("Lock contention on target resource, requeuing", "target", hashCtx.targetResource)
		return phase.Requeue(5*time.Second, "lock contention"), nil
	}
	defer func() {
		if releaseErr := h.callbacks.ReleaseLock(ctx, hashCtx.targetResource); releaseErr != nil {
			logger.Error(releaseErr, "Failed to release distributed lock", "target", hashCtx.targetResource)
		}
	}()

	// Routing checks
	executionClusterID := creator.ResolveExecutionClusterID(rr, ai)
	blocked, err := h.callbacks.CheckPostAnalysisConditions(ctx, rr, hashCtx.workflowID, hashCtx.targetResource, hashCtx.preHash, hashCtx.actionType, executionClusterID)
	if err != nil && !errors.Is(err, routing.ErrNotBlocked) {
		logger.Error(err, "Failed to check routing conditions")
		return phase.Requeue(config.RequeueGenericError, "routing check failed"), nil
	}
	if blocked != nil {
		logger.Info("Routing blocked - will not create WorkflowExecution",
			"reason", blocked.Reason, "block_message", blocked.Message)
		result, err := h.callbacks.HandleBlocked(ctx, rr, blocked, string(remediationv1.PhaseAnalyzing), hashCtx.workflowID)
		if err != nil {
			return phase.TransitionIntent{}, err
		}
		return resultToIntent(result, "routing blocked"), nil
	}

	logger.Info("Routing checks passed, creating WorkflowExecution")
	return CreateWFEAndTransition(ctx, h.k8sClient, h.m, rr, ai, hashCtx.preHash, h.callbacks.WFECallbacks)
}

// checkStaleAnalyzingCache guards against acting on a stale informer-cache
// view of an RR that another reconcile has already advanced past Analyzing.
// Extracted from handleDirectExecution per GO-ANTIPATTERN-AUDIT-2026-07-01
// Wave 2 (issue #1520).
func (h *AnalyzingHandler) checkStaleAnalyzingCache(ctx context.Context, rr *remediationv1.RemediationRequest, logger logr.Logger) (phase.TransitionIntent, bool) {
	freshRR, err := h.callbacks.FetchFreshRR(ctx, client.ObjectKeyFromObject(rr))
	if err != nil {
		return phase.TransitionIntent{}, false
	}
	if freshRR.Status.OverallPhase != phase.Analyzing {
		logger.Info("Phase already advanced past Analyzing (stale cache), no-op",
			"freshPhase", freshRR.Status.OverallPhase)
		return phase.NoOp("stale cache"), true
	}
	if freshRR.Status.EnsurePhaseProgress().WorkflowExecutionRef != nil {
		logger.Info("WFE already created but phase still Analyzing, completing transition",
			"wfeName", freshRR.Status.EnsurePhaseProgress().WorkflowExecutionRef.Name)
		return phase.Advance(phase.Executing, "WFE already exists"), true
	}
	return phase.TransitionIntent{}, false
}

// failIfRemediationTargetMissing escalates to manual review when the
// completed AIAnalysis has no usable RemediationTarget (DD-KA-006 v1.2,
// BR-ORCH-036 v4.0). Extracted from handleDirectExecution per
// GO-ANTIPATTERN-AUDIT-2026-07-01 Wave 2 (issue #1520).
func (h *AnalyzingHandler) failIfRemediationTargetMissing(ctx context.Context, rr *remediationv1.RemediationRequest, ai *aianalysisv1.AIAnalysis, logger logr.Logger) (phase.TransitionIntent, bool, error) {
	rca := ai.Status.GetRCAResult().RootCauseAnalysis
	if rca != nil && rca.RemediationTarget != nil && rca.RemediationTarget.Kind != "" && rca.RemediationTarget.Name != "" {
		return phase.TransitionIntent{}, false, nil
	}
	logger.Error(fmt.Errorf("RCA RemediationTarget missing on completed AIAnalysis"),
		"Failing RR with ManualReviewRequired per DD-KA-006 v1.2 / BR-ORCH-036 v4.0",
		"aianalysis", ai.Name)
	h.callbacks.RecordEvent(rr, "Warning", "EscalatedToManualReview",
		"RemediationTarget missing on completed AIAnalysis - manual investigation required")
	result, err := h.callbacks.HandleRemediationTargetMissing(ctx, rr, ai)
	if err != nil {
		return phase.TransitionIntent{}, true, err
	}
	return resultToIntent(result, "remediationTargetMissing"), true, nil
}

// preRemediationHashContext bundles the values handleDirectExecution needs
// after pre-remediation hash capture: the hash itself plus the workflow
// identifiers used by subsequent routing checks and WFE creation. Extracted
// per GO-ANTIPATTERN-AUDIT-2026-07-01 Wave 2 (issue #1520).
type preRemediationHashContext struct {
	preHash        string
	workflowID     string
	actionType     string
	targetResource string
}

// capturePreRemediationHashStep captures the pre-remediation resource hash
// (needed for later effectiveness assessment), failing the RR terminally if
// the target resource state cannot be determined, or recording a degraded
// (non-fatal) capture otherwise. Extracted from handleDirectExecution per
// GO-ANTIPATTERN-AUDIT-2026-07-01 Wave 2 (issue #1520).
// Returns done=true when the caller must return (intent, err) immediately.
func (h *AnalyzingHandler) capturePreRemediationHashStep(ctx context.Context, rr *remediationv1.RemediationRequest, ai *aianalysisv1.AIAnalysis, logger logr.Logger) (preRemediationHashContext, phase.TransitionIntent, bool, error) {
	var workflowID, actionType string
	if sw := ai.Status.GetRCAResult().SelectedWorkflow; sw != nil {
		workflowID = sw.WorkflowID
		actionType = sw.ActionType
	}
	targetResource := formatRemediationTargetString(rr, ai)
	remTarget := h.callbacks.ResolveDualTargets(rr, ai).Remediation

	preHash, degradedReason, hashErr := h.callbacks.CapturePreRemediationHash(
		ctx, remTarget.Kind, remTarget.Name, remTarget.Namespace, rr.Spec.ClusterID)
	if hashErr != nil {
		// Terminal by the pinned #214/#545 contract (UT-ANZ-H-015): after
		// #545's soft-fail of reader.Get errors, remaining hard errors are
		// treated as permanent. The #2792 fleet-disabled mismatch
		// (fleet.ErrFleetDisabled) is the same terminal class; making
		// transient factory errors retryable here is a deliberate contract
		// change left to the RO owners (out of #2792 scope — see DD-AF-022).
		logger.Error(hashErr, "Failed to capture pre-remediation hash (terminal)")
		if updateErr := helpers.UpdateRemediationRequestStatus(ctx, h.k8sClient, rr, func(rr *remediationv1.RemediationRequest) error {
			rr.Status.OverallPhase = remediationv1.PhaseFailed
			reason := fmt.Sprintf("Cannot determine target resource state: %v", hashErr)
			rr.Status.EnsureCompletionStatus().FailureReason = &reason
			return nil
		}); updateErr != nil {
			logger.Error(updateErr, "Failed to update RR to Failed after hash error")
			return preRemediationHashContext{}, phase.TransitionIntent{}, true, updateErr
		}
		return preRemediationHashContext{}, phase.Fail(remediationv1.FailurePhaseAIAnalysis, hashErr, "pre-hash computation failed"), true, nil
	}
	if degradedReason != "" {
		logger.Info("Pre-remediation hash capture degraded, EA may be non-functional",
			"degradedReason", degradedReason)
		h.callbacks.RecordEvent(rr, "Warning", "HashCaptureDegraded",
			fmt.Sprintf("Pre-remediation hash unavailable for %s/%s: %s", remTarget.Kind, remTarget.Name, degradedReason))
		remediationrequest.SetPreRemediationHashCaptured(rr, false, degradedReason, h.m)
	}
	if preHash != "" && rr.Status.EnsureOperatorAudit().PreRemediationSpecHash == "" {
		if err := h.callbacks.PersistPreHash(ctx, rr, preHash); err != nil {
			logger.Error(err, "Failed to persist pre-remediation hash on RR status (non-fatal)")
		}
	}

	return preRemediationHashContext{
		preHash:        preHash,
		workflowID:     workflowID,
		actionType:     actionType,
		targetResource: targetResource,
	}, phase.TransitionIntent{}, false, nil
}

func (h *AnalyzingHandler) handleFailed(ctx context.Context, rr *remediationv1.RemediationRequest, ai *aianalysisv1.AIAnalysis) (phase.TransitionIntent, error) {
	logger := log.FromContext(ctx).WithValues("remediationRequest", rr.Name)

	// Set AIAnalysisComplete=False condition (best-effort)
	if err := h.callbacks.AtomicStatusUpdate(ctx, rr, func() error {
		remediationrequest.SetAIAnalysisComplete(rr, false,
			remediationrequest.ReasonAIAnalysisFailed,
			"AIAnalysis failed", h.m)
		return nil
	}); err != nil {
		logger.Error(err, "Failed to update AIAnalysisComplete condition")
	}

	if ai.Status.GetReview().NeedsHumanReview {
		h.callbacks.RecordEvent(rr, "Warning", "EscalatedToManualReview",
			fmt.Sprintf("AI analysis requires manual review: %s", ai.Status.Message))
	}

	logger.Info("AIAnalysis failed - delegating to handler")
	result, err := h.callbacks.HandleAIAnalysisStatus(ctx, rr, ai)
	if err != nil {
		return phase.TransitionIntent{}, err
	}
	return resultToIntent(result, "AI failed"), nil
}
