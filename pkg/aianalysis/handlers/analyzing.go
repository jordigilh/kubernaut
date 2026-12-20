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

// Package handlers provides phase-specific handlers for AIAnalysis reconciliation.
package handlers

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	aianalysisv1 "github.com/jordigilh/kubernaut/api/aianalysis/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/aianalysis"
	"github.com/jordigilh/kubernaut/pkg/aianalysis/metrics"
	"github.com/jordigilh/kubernaut/pkg/aianalysis/rego"
	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"
)

// P1.3 Refactoring: RegoEvaluatorInterface and AnalyzingAuditClientInterface moved to interfaces.go

// AnalyzingHandler handles the Analyzing phase.
// BR-AI-012: Evaluate Rego approval policies
// BR-AI-014: Graceful degradation for policy failures
// BR-AI-019: Populate ApprovalContext if approval required
//
// Per reconciliation-phases.md v2.0: Analyzing transitions directly to Completed.
// The Recommending phase was removed in v1.8 as workflow data is captured in Investigating.
type AnalyzingHandler struct {
	log                 logr.Logger
	evaluator           RegoEvaluatorInterface
	metrics             *metrics.Metrics              // DD-METRICS-001: Injected metrics
	auditClient         AnalyzingAuditClientInterface // DD-AUDIT-003: Injected audit client
	confidenceThreshold *float64                      // #225: Operator-configurable confidence threshold
}

const autoApprovalFallbackReason = "Auto-approved by policy evaluation"

// NewAnalyzingHandler creates a new AnalyzingHandler.
func NewAnalyzingHandler(evaluator RegoEvaluatorInterface, log logr.Logger, m *metrics.Metrics, auditClient AnalyzingAuditClientInterface) *AnalyzingHandler {
	if m == nil {
		panic("metrics cannot be nil: metrics are mandatory for observability")
	}
	if evaluator == nil {
		panic("evaluator cannot be nil: Rego policy evaluation is mandatory (BR-AI-012, BR-AI-030)")
	}
	return &AnalyzingHandler{
		evaluator:   evaluator,
		metrics:     m,
		auditClient: auditClient,
		log:         log.WithName("analyzing-handler"),
	}
}

// WithConfidenceThreshold sets the operator-configurable confidence threshold (#225).
// When set, this value is passed as input.confidence_threshold to the Rego policy,
// overriding the policy's built-in default. Stepping stone toward BR-AI-088.
func (h *AnalyzingHandler) WithConfidenceThreshold(threshold *float64) *AnalyzingHandler {
	h.confidenceThreshold = threshold
	return h
}

// Name returns the handler name.
func (h *AnalyzingHandler) Name() string {
	return "analyzing"
}

// Handle processes the Analyzing phase.
// BR-AI-012: Evaluate Rego policies to determine approval requirement.
// BR-AI-014: If evaluation fails, default to approvalRequired=true (safe default).
// BR-AI-018: Validate workflow exists in status (from InvestigatingHandler).
// BR-AI-019: Populate ApprovalContext if approval is required.
//
// Per reconciliation-phases.md v2.0: Transitions directly to Completed (no Recommending phase).
func (h *AnalyzingHandler) Handle(ctx context.Context, analysis *aianalysisv1.AIAnalysis) (ctrl.Result, error) {
	// Keep the request logger on a per-call copy. The original is shared by workers.
	if logger, err := logr.FromContext(ctx); err == nil {
		scoped := *h
		scoped.log = logger.WithName("analyzing-handler")
		h = &scoped
	}
	h.log.Info("Processing Analyzing phase", "analysis_name", analysis.Name)

	// Track phase for audit logging (used for idempotency check)
	oldPhase := analysis.Status.Phase

	// AA-BUG-009: Idempotency check #1 - Per RO pattern (RO_AUDIT_DUPLICATION_RISK_ANALYSIS_JAN_01_2026.md - Option C)
	// Skip if we're ALREADY in Completed state for this generation
	// This prevents duplicate processing and audit events when controller reconciles due to annotation/label changes
	if analysis.Status.ObservedGeneration == analysis.Generation && oldPhase == aianalysis.PhaseCompleted {
		h.log.Info("Already in Completed phase for this generation, skipping",
			"generation", analysis.Generation,
			"phase", oldPhase)
		return ctrl.Result{}, nil
	}

	// BR-AI-018: Validate workflow exists (captured by InvestigatingHandler)
	if analysis.Status.RCAResult == nil || analysis.Status.RCAResult.SelectedWorkflow == nil {
		h.handleNoWorkflowSelected(ctx, analysis)
		return ctrl.Result{}, nil
	}

	// Build policy input from analysis
	input := h.buildPolicyInput(analysis)

	// Evaluate Rego policy - track duration for audit
	result, regoDuration, evalErr := h.evaluateRegoPolicy(ctx, input)
	if evalErr != nil {
		h.handleRegoEvaluationError(ctx, analysis, evalErr, regoDuration)
		return ctrl.Result{}, nil
	}

	// Record Rego evaluation metric
	outcome := aianalysis.OutcomeAutoApproved
	if result.ApprovalRequired {
		outcome = aianalysis.OutcomeRequiresApproval
	}
	h.metrics.RecordRegoEvaluation(outcome, result.Degraded)

	// DD-AUDIT-003: Record Rego evaluation audit event
	// BR-AI-030, Issue #1981/#2005: pin the policy hash onto the audit trail
	h.auditClient.RecordRegoEvaluation(ctx, analysis, outcome, result.Degraded, int(regoDuration), result.Reason, result.PolicyHash)

	// Store evaluation results in status
	approval := analysis.Status.EnsureApproval()
	approval.ApprovalRequired = result.ApprovalRequired
	approval.ApprovalReason = result.Reason
	analysis.Status.EnsureInvestigationMetadata().DegradedMode = result.Degraded

	h.log.Info("Rego evaluation complete",
		"approvalRequired", result.ApprovalRequired,
		"degraded", result.Degraded,
		"reason", result.Reason,
	)

	h.recordApprovalDecision(ctx, analysis, result)

	// Set WorkflowResolved condition (we already validated workflow exists above)
	aianalysis.SetWorkflowResolved(analysis, true, aianalysis.ReasonWorkflowSelected,
		"Workflow "+analysis.Status.RCAResult.SelectedWorkflow.WorkflowID+" selected with confidence "+
			formatConfidence(analysis.Status.RCAResult.SelectedWorkflow.Confidence))

	// Set AnalysisComplete condition
	aianalysis.SetAnalysisComplete(analysis, true, "Rego policy evaluation completed successfully")

	h.completeAnalyzingPhase(ctx, analysis, oldPhase, result)

	return ctrl.Result{}, nil // Final phase - no requeue
}

// handleNoWorkflowSelected fails the analysis when InvestigatingHandler did
// not capture a selected workflow (BR-AI-018). Records failure metrics,
// the mandatory analysis-failed audit event, and the WorkflowResolved /
// ApprovalRequired / AnalysisComplete conditions for the failure path.
// Extracted from Handle (Wave 6 6c GREEN: funlen remediation) — pure code
// motion, no behavior change.
func (h *AnalyzingHandler) handleNoWorkflowSelected(ctx context.Context, analysis *aianalysisv1.AIAnalysis) {
	h.log.Error(nil, "No workflow selected - investigation may have failed", "analysis_name", analysis.Name)
	analysis.Status.Phase = aianalysis.PhaseFailed
	analysis.Status.ObservedGeneration = analysis.Generation // DD-CONTROLLER-001
	analysis.Status.Message = "No workflow selected - investigation may have failed"
	analysis.Status.Reason = aianalysisv1.ReasonNoWorkflowSelected

	// BR-KA-197: Track failure metrics
	h.metrics.RecordFailure("NoWorkflowSelected", "InvestigationFailed") // P2.3: Use convenience method

	// DD-AUDIT-003: Record analysis failure audit event
	failureErr := fmt.Errorf("no workflow selected from investigation")
	if auditErr := h.auditClient.RecordAnalysisFailed(ctx, analysis, failureErr); auditErr != nil {
		h.log.V(1).Info("Failed to record analysis failure audit", "error", auditErr)
	}

	// Set WorkflowResolved=False and ApprovalRequired=False before AnalysisComplete
	aianalysis.SetWorkflowResolved(analysis, false, aianalysis.ReasonWorkflowResolutionFailed, "No workflow selected from investigation")
	aianalysis.SetApprovalRequired(analysis, false, "NotApplicable", "No workflow to approve")
	// Set AnalysisComplete=False condition
	aianalysis.SetAnalysisComplete(analysis, false, "No workflow selected from investigation")

	// AA-BUG-008: Phase transition recorded by CONTROLLER ONLY (phase_handlers.go:215)
	// Handler changes phase but does NOT record transition (follows InvestigatingHandler pattern)
}

// evaluateRegoPolicy runs the Rego evaluator against input and returns the
// result plus the evaluation duration (minimum 1ms so audit trails never
// show a zero duration). Extracted from Handle (Wave 6 6c GREEN: funlen
// remediation) — pure code motion, no behavior change.
func (h *AnalyzingHandler) evaluateRegoPolicy(ctx context.Context, input *rego.PolicyInput) (*rego.PolicyResult, int64, error) {
	regoStartTime := metav1.Now()
	result, err := h.evaluator.Evaluate(ctx, input)
	regoDuration := metav1.Now().Sub(regoStartTime.Time).Milliseconds()

	// Ensure minimum duration of 1ms for audit trail (evaluation time may round to 0)
	if regoDuration == 0 {
		regoDuration = 1
	}
	return result, regoDuration, err
}

// handleRegoEvaluationError fails the analysis when the Rego evaluator
// itself returns an error (shouldn't normally happen — the evaluator should
// handle errors gracefully — but this is the safe-default fallback).
// Extracted from Handle (Wave 6 6c GREEN: funlen remediation) — pure code
// motion, no behavior change.
func (h *AnalyzingHandler) handleRegoEvaluationError(ctx context.Context, analysis *aianalysisv1.AIAnalysis, err error, regoDuration int64) {
	// This shouldn't happen - evaluator should handle errors gracefully
	// But if it does, use safe defaults
	h.log.Error(err, "Rego evaluation returned error, using safe default")

	// Record Rego evaluation failure metric
	h.metrics.RecordRegoEvaluation("error", true)

	// DD-AUDIT-003: Record Rego evaluation audit event
	// No PolicyResult is available on this unexpected-error path, so there is no hash to attribute.
	h.auditClient.RecordRegoEvaluation(ctx, analysis, "error", true, int(regoDuration), "Rego evaluation failed unexpectedly", "")

	analysis.Status.Phase = aianalysis.PhaseFailed
	analysis.Status.ObservedGeneration = analysis.Generation // DD-CONTROLLER-001
	analysis.Status.Message = "Rego evaluation failed unexpectedly"
	analysis.Status.Reason = aianalysisv1.ReasonRegoEvaluationError

	// BR-KA-197: Track failure metrics
	h.metrics.RecordFailure("RegoEvaluationError", "PolicyEvaluationFailed") // P2.3: Use convenience method

	// DD-AUDIT-003: Record analysis failure audit event
	if auditErr := h.auditClient.RecordAnalysisFailed(ctx, analysis, err); auditErr != nil {
		h.log.V(1).Info("Failed to record analysis failure audit", "error", auditErr)
	}

	// Set WorkflowResolved=False and ApprovalRequired=False before AnalysisComplete
	aianalysis.SetWorkflowResolved(analysis, false, aianalysis.ReasonWorkflowResolutionFailed, "Rego evaluation failed, cannot resolve workflow")
	aianalysis.SetApprovalRequired(analysis, false, "NotApplicable", "Rego evaluation failed, approval status unknown")
	// Set AnalysisComplete=False condition
	aianalysis.SetAnalysisComplete(analysis, false, "Rego policy evaluation failed: "+err.Error())

	// AA-BUG-008: Phase transition recorded by CONTROLLER ONLY (phase_handlers.go:215)
	// Handler changes phase but does NOT record transition (follows InvestigatingHandler pattern)
}

// recordApprovalDecision sets the ApprovalRequired condition (and, if
// required, the ApprovalContext) based on the Rego result, then records the
// approval-decision metric and audit event exactly once (idempotency guarded
// by the pre-existing ApprovalRequired condition, since the controller may
// reconcile multiple times in the Analyzing phase before ObservedGeneration
// is updated). Extracted from Handle (Wave 6 6c GREEN: funlen remediation) —
// pure code motion, no behavior change.
func (h *AnalyzingHandler) recordApprovalDecision(ctx context.Context, analysis *aianalysisv1.AIAnalysis, result *rego.PolicyResult) {
	// Check if ApprovalRequired condition is already set to prevent duplicate audit events
	// This can happen when controller reconciles multiple times in Analyzing phase
	// (e.g., status update triggers immediate re-reconcile before ObservedGeneration is updated)
	approvalCondition := aianalysis.GetCondition(analysis, aianalysis.ConditionApprovalRequired)
	alreadyRecorded := approvalCondition != nil && approvalCondition.Status != ""

	outcome := aianalysis.OutcomeAutoApproved
	reason := result.Reason

	// BR-AI-019: Populate ApprovalContext if approval is required
	if result.ApprovalRequired {
		h.populateApprovalContext(analysis, result)
		aianalysis.SetApprovalRequired(analysis, true, aianalysis.ReasonPolicyRequiresApproval, result.Reason)
		outcome = aianalysis.OutcomeRequiresApproval
	} else {
		// Set ApprovalRequired=False condition (auto-approved)
		if reason == "" {
			reason = autoApprovalFallbackReason
		}
		analysis.Status.EnsureApproval().ApprovalReason = reason
		aianalysis.SetApprovalRequired(analysis, false, "AutoApproved", reason)
	}

	if alreadyRecorded {
		h.log.V(1).Info("Approval decision already recorded, skipping duplicate", "decision", outcome)
		return
	}

	environment := getEnvironment(analysis)
	h.metrics.RecordApprovalDecision(outcome, environment)

	// DD-AUDIT-003: Record approval decision audit event (idempotent - only once)
	h.auditClient.RecordApprovalDecision(ctx, analysis, outcome, reason)
	h.log.V(1).Info("Approval decision recorded", "decision", outcome)
}

// completeAnalyzingPhase transitions analysis to Completed (per
// reconciliation-phases.md v2.0: no Recommending phase) and records the
// mandatory analysis-completed audit event exactly once, on the transition
// (AA-BUG-006/008: the handler changes phase but the phase-transition audit
// itself is recorded by the controller only). Extracted from Handle (Wave 6
// 6c GREEN: funlen remediation) — pure code motion, no behavior change.
func (h *AnalyzingHandler) completeAnalyzingPhase(ctx context.Context, analysis *aianalysisv1.AIAnalysis, oldPhase string, result *rego.PolicyResult) {
	now := metav1.Now()
	analysis.Status.Phase = aianalysis.PhaseCompleted
	analysis.Status.Reason = aianalysisv1.ReasonAnalysisCompleted
	analysis.Status.ObservedGeneration = analysis.Generation // DD-CONTROLLER-001
	analysis.Status.CompletedAt = &now
	if analysis.Status.StartedAt != nil {
		analysis.Status.EnsureInvestigationMetadata().TotalAnalysisTime = now.Sub(analysis.Status.StartedAt.Time).Milliseconds()
	}
	analysis.Status.Message = "Analysis complete"

	// DD-AUDIT-003: Record analysis completion when transitioning to Completed
	// AA-BUG-008: Phase transition recorded by CONTROLLER ONLY (phase_handlers.go:215)
	// Handler should NOT record phase transition to avoid duplicates (follows InvestigatingHandler pattern)
	if analysis.Status.Phase != oldPhase {
		// AA-BUG-006: Record analysis.completed here (on transition), not in recordPhaseMetrics
		// This ensures it's only recorded ONCE when transitioning TO Completed, not on every reconcile
		h.auditClient.RecordAnalysisComplete(ctx, analysis)
	}

	h.log.Info("Analysis completed",
		"analysis_name", analysis.Name,
		"approvalRequired", result.ApprovalRequired,
	)
}

// populateApprovalContext populates the ApprovalContext for approval notifications.
// BR-AI-019: Rich context for approval notification
func (h *AnalyzingHandler) populateApprovalContext(analysis *aianalysisv1.AIAnalysis, result *rego.PolicyResult) {
	approval := analysis.Status.EnsureApproval()
	if approval.ApprovalContext == nil {
		approval.ApprovalContext = &aianalysisv1.ApprovalContext{}
	}

	ctx := approval.ApprovalContext
	ctx.Reason = result.Reason
	ctx.WhyApprovalRequired = result.Reason

	rca := analysis.Status.RCAResult

	// Get confidence from SelectedWorkflow
	if rca != nil {
		ctx.RCAConfidence = rca.RCAConfidence
	}
	if rca != nil && rca.SelectedWorkflow != nil {
		ctx.ConfidenceScore = rca.SelectedWorkflow.Confidence

		// Set confidence level based on score
		switch {
		case ctx.ConfidenceScore >= 0.8:
			ctx.ConfidenceLevel = "high"
		case ctx.ConfidenceScore >= 0.6:
			ctx.ConfidenceLevel = "medium"
		default:
			ctx.ConfidenceLevel = "low"
		}

		// Populate RecommendedActions from SelectedWorkflow
		ctx.RecommendedActions = []aianalysisv1.RecommendedAction{
			{
				WorkflowId: rca.SelectedWorkflow.WorkflowID,
				Rationale:  rca.SelectedWorkflow.Rationale,
			},
		}
	}

	// Include investigation summary from RCA
	if rca != nil && rca.RootCauseAnalysis != nil {
		ctx.InvestigationSummary = rca.RootCauseAnalysis.Summary

		// Populate EvidenceCollected from contributing factors
		if len(rca.RootCauseAnalysis.ContributingFactors) > 0 {
			ctx.EvidenceCollected = rca.RootCauseAnalysis.ContributingFactors
		}
	}

	// Populate AlternativesConsidered from AlternativeWorkflows
	if rca != nil && len(rca.AlternativeWorkflows) > 0 {
		ctx.AlternativesConsidered = make([]aianalysisv1.AlternativeApproach, 0, len(rca.AlternativeWorkflows))
		for _, alt := range rca.AlternativeWorkflows {
			ctx.AlternativesConsidered = append(ctx.AlternativesConsidered, aianalysisv1.AlternativeApproach{
				Approach: alt.WorkflowID,
				ProsCons: alt.Rationale,
			})
		}
	}

	// Populate PolicyEvaluation with Rego details
	ctx.PolicyEvaluation = &aianalysisv1.PolicyEvaluation{
		PolicyName: "aianalysis.approval",
		Decision:   aianalysisv1.PolicyDecisionManualReviewRequired,
		// BR-AI-030, Issue #1981: pin the policy hash for after-the-fact attribution
		PolicyHash: result.PolicyHash,
	}
	if result.Degraded {
		ctx.PolicyEvaluation.Decision = aianalysisv1.PolicyDecisionDegradedMode
	}
}

// buildPolicyInput constructs the Rego policy input from AIAnalysis.
// BR-AI-012: Build input from status fields populated by InvestigatingHandler.
// Per IMPLEMENTATION_PLAN_V1.0.md lines 1756-1785 (ApprovalInput schema)
func (h *AnalyzingHandler) buildPolicyInput(analysis *aianalysisv1.AIAnalysis) *rego.PolicyInput {
	input := &rego.PolicyInput{
		// Signal context (from Spec.AnalysisRequest.SignalContext)
		SignalContext: rego.SignalContextInput{
			SignalType:       analysis.Spec.AnalysisRequest.SignalContext.SignalName,
			Severity:         analysis.Spec.AnalysisRequest.SignalContext.Severity,
			Environment:      analysis.Spec.AnalysisRequest.SignalContext.Environment,
			BusinessPriority: analysis.Spec.AnalysisRequest.SignalContext.BusinessPriority,
		},

		// Target resource
		TargetResource: rego.TargetResourceInput{
			APIVersion: analysis.Spec.AnalysisRequest.SignalContext.TargetResource.APIVersion,
			Kind:       analysis.Spec.AnalysisRequest.SignalContext.TargetResource.Kind,
			Name:       analysis.Spec.AnalysisRequest.SignalContext.TargetResource.Name,
			Namespace:  analysis.Spec.AnalysisRequest.SignalContext.TargetResource.Namespace,
		},

		// KA response data
		KAResponse: rego.KAResponseInput{
			Warnings: analysis.Status.GetInvestigationMetadata().Warnings,
		},
	}

	rca := analysis.Status.RCAResult

	if rca != nil {
		input.KAResponse.RCAConfidence = rca.RCAConfidence
	}
	// Get confidence and action type from SelectedWorkflow (populated by InvestigatingHandler)
	// #247: ActionType enables infrastructure-action approval gating independent
	// of remediation_target.kind (see rego.PolicyInput.ActionType doc comment).
	if rca != nil && rca.SelectedWorkflow != nil {
		input.KAResponse.Confidence = rca.SelectedWorkflow.Confidence
		input.ActionType = rca.SelectedWorkflow.ActionType
		// #2714: Expose the catalog-authoritative workflow identity (never
		// LLM-suppliable — DD-WORKFLOW-018 WorkflowSnapshot) for per-workflow
		// selective autonomy (BR-AI-085 FR-AI-085-007). Empty-identity
		// snapshots are not filtered here: fail-closed is a policy-authoring
		// convention (guard on id != "", see the BR-AI-085-007 example).
		input.SelectedWorkflow = &rego.SelectedWorkflowInput{
			ID:      rca.SelectedWorkflow.WorkflowID,
			Name:    rca.SelectedWorkflow.WorkflowName,
			Version: rca.SelectedWorkflow.Version,
		}
	}

	// ADR-055: Populate RemediationTarget for Rego policy evaluation
	if rca != nil && rca.RootCauseAnalysis != nil && rca.RootCauseAnalysis.RemediationTarget != nil {
		ar := rca.RootCauseAnalysis.RemediationTarget
		input.RemediationTarget = &rego.RemediationTargetInput{
			APIVersion: ar.APIVersion,
			Kind:       ar.Kind,
			Name:       ar.Name,
			Namespace:  ar.Namespace,
		}
	}

	// ADR-056: DetectedLabels read exclusively from PostRCAContext (HAPI post-RCA).
	dl := h.resolveDetectedLabels(analysis)
	input.Classification.DetectedLabels = h.detectedLabelsToMap(dl)

	if dl != nil {
		input.KAResponse.FailedDetections = dl.FailedDetections
	}

	// Populate CustomLabels from EnrichmentResults (Issue #113: now on KubernetesContext)
	er := analysis.Spec.AnalysisRequest.SignalContext.EnrichmentResults
	if er.KubernetesContext != nil && er.KubernetesContext.CustomLabels != nil {
		input.Classification.CustomLabels = er.KubernetesContext.CustomLabels
	} else {
		input.Classification.CustomLabels = make(map[string][]string)
	}

	// #225: Pass operator-configurable threshold to Rego policy
	input.ConfidenceThreshold = h.confidenceThreshold

	// Populate BusinessClassification from EnrichmentResults (BR-SP-002, BR-SP-080, BR-SP-081)
	input.Classification.BusinessClassification = buildBusinessClassification(er.BusinessClassification)

	// #774: Populate identity from InteractiveSession status (user-driven flows).
	// Nil for autonomous (alert-driven) flows; Rego policies handle absence
	// with `default require_approval := true`.
	input.Identity = buildIdentityInput(analysis.Status.InteractiveSession)

	return input
}

// buildBusinessClassification converts EnrichmentResults.BusinessClassification
// into the string-map form expected by the Rego policy input (BR-SP-002,
// BR-SP-080, BR-SP-081). Returns nil when bc is nil. Extracted from
// buildPolicyInput (Wave 6 6c GREEN: funlen remediation) — pure code motion,
// no behavior change.
func buildBusinessClassification(bc *aianalysisv1.BusinessClassification) map[string]string {
	if bc == nil {
		return nil
	}
	classification := make(map[string]string)
	if bc.BusinessUnit != "" {
		classification["business_unit"] = bc.BusinessUnit
	}
	if bc.ServiceOwner != "" {
		classification["service_owner"] = bc.ServiceOwner
	}
	if bc.Criticality != "" {
		classification["criticality"] = string(bc.Criticality)
	}
	if bc.SLARequirement != "" {
		classification["sla_requirement"] = string(bc.SLARequirement)
	}
	return classification
}

// buildIdentityInput populates the Rego IdentityInput from an
// InteractiveSession's acting-user fields (#774). Returns nil for autonomous
// (alert-driven) flows — Rego policies handle absence with
// `default require_approval := true`. Extracted from buildPolicyInput
// (Wave 6 6c GREEN: funlen remediation) — pure code motion, no behavior
// change.
func buildIdentityInput(iss *aianalysisv1.InteractiveSessionInfo) *rego.IdentityInput {
	if iss == nil || iss.ActingUser == "" {
		return nil
	}
	return &rego.IdentityInput{
		User:   iss.ActingUser,
		Groups: iss.ActingUserGroups,
	}
}

// formatConfidence formats a confidence score as a percentage string.
func formatConfidence(confidence float64) string {
	return fmt.Sprintf("%.0f%%", confidence*100)
}

// getEnvironment extracts environment from analysis request
func getEnvironment(analysis *aianalysisv1.AIAnalysis) string {
	return analysis.Spec.AnalysisRequest.SignalContext.Environment
}

// resolveDetectedLabels returns DetectedLabels from PostRCAContext.
// ADR-056: PostRCAContext.DetectedLabels are computed by HAPI at RCA time
// and are the sole source of cluster characteristics for Rego policy input.
func (h *AnalyzingHandler) resolveDetectedLabels(analysis *aianalysisv1.AIAnalysis) *sharedtypes.DetectedLabels {
	if analysis.Status.PostRCAContext != nil {
		return analysis.Status.PostRCAContext.DetectedLabels
	}
	return nil
}

// detectedLabelsToMap converts the typed DetectedLabels struct to a map for Rego.
// Per DD-WORKFLOW-001 v2.2: DetectedLabels uses snake_case field names in JSON.
// Rego policies access these as input.detected_labels.stateful, etc.
func (h *AnalyzingHandler) detectedLabelsToMap(dl *sharedtypes.DetectedLabels) map[string]interface{} {
	labels := make(map[string]interface{})
	if dl == nil {
		return labels
	}

	labels["git_ops_managed"] = dl.GitOpsManaged
	labels["git_ops_tool"] = dl.GitOpsTool
	labels["pdb_protected"] = dl.PDBProtected
	labels["hpa_enabled"] = dl.HPAEnabled
	labels["stateful"] = dl.Stateful
	labels["helm_managed"] = dl.HelmManaged
	labels["network_isolated"] = dl.NetworkIsolated
	labels["service_mesh"] = dl.ServiceMesh
	labels["resource_quota_constrained"] = dl.ResourceQuotaConstrained
	labels["virtual_machine"] = dl.VirtualMachine
	labels["live_migratable"] = dl.LiveMigratable
	labels["cdi_managed"] = dl.CDIManaged
	labels["storage_backend"] = dl.StorageBackend

	return labels
}
