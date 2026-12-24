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

package aianalysis

import (
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	aianalysisv1 "github.com/jordigilh/kubernaut/api/aianalysis/v1alpha1"
)

// Condition types for AIAnalysis
const (
	// ConditionReady indicates the AIAnalysis is ready (aggregate condition)
	ConditionReady = "Ready"

	// ConditionInvestigationComplete indicates investigation phase finished
	ConditionInvestigationComplete = "InvestigationComplete"

	// ConditionAnalysisComplete indicates analysis phase finished
	ConditionAnalysisComplete = "AnalysisComplete"

	// ConditionWorkflowResolved indicates a workflow was successfully selected
	ConditionWorkflowResolved = "WorkflowResolved"

	// ConditionApprovalRequired indicates human approval is needed
	ConditionApprovalRequired = "ApprovalRequired"

	// ConditionInvestigationSessionReady indicates the KA session health
	// BR-AA-KA-064.7: Operators can observe session health via standard K8s Conditions
	ConditionInvestigationSessionReady = "InvestigationSessionReady"

	// ConditionBackstopExceeded (#2923): checkInvestigationTimeout committed
	// the backstop failure (Phase=Failed at the ~25m fallback deadline).
	// The #2923 late-result observation requires this marker: a Failed
	// analysis is not sufficient, because an ordinary processed result
	// (Completed session, RCA-incomplete) is also deliberately committed as
	// Failed (CodeRabbit PR #2929 review) and must not record a spurious
	// late-result event.
	ConditionBackstopExceeded = "BackstopExceeded"

	// ConditionLateResultObserved (#2923): the late-result audit event was
	// recorded (at-most-once marker for the deep-tail observation). Sibling
	// of ConditionBackstopExceeded — the same discriminator logic reads
	// both (OCR review: keep the pair together in the shared conditions
	// surface, not split across packages).
	ConditionLateResultObserved = "LateResultObserved"
)

// Rego evaluation outcome constants (Issue #262: use constants, not hardcoded strings)
// These values flow through handlers → metrics → audit and must stay consistent.
const (
	OutcomeAutoApproved     = "auto_approved"
	OutcomeRequiresApproval = "requires_approval"
	OutcomeAllow            = "allow"
	OutcomeSuccess          = "success"
	OutcomeDeny             = "deny"
	OutcomeFailure          = "failure"
)

// Condition reasons
const (
	// ReasonReady - AIAnalysis is ready
	ReasonReady = "Ready"

	// ReasonNotReady - AIAnalysis is not ready
	ReasonNotReady = "NotReady"

	// ReasonBackstopExceeded (#2923): the investigation exceeded the
	// checkInvestigationTimeout fallback deadline.
	ReasonBackstopExceeded = "InvestigationTimeout"

	// ReasonLateResultObserved (#2923): a terminal AgentSession result was
	// observed after the analysis's own backstop failure commit.
	ReasonLateResultObserved = "LateTerminalResultObserved"

	// ReasonInvestigationSucceeded - investigation completed successfully
	ReasonInvestigationSucceeded = "InvestigationSucceeded"

	// ReasonInvestigationFailed - investigation failed
	ReasonInvestigationFailed = "InvestigationFailed"

	// ReasonAnalysisSucceeded - analysis completed successfully
	ReasonAnalysisSucceeded = "AnalysisSucceeded"

	// ReasonAnalysisFailed - analysis failed
	ReasonAnalysisFailed = "AnalysisFailed"

	// ReasonWorkflowSelected - a workflow was selected
	ReasonWorkflowSelected = "WorkflowSelected"

	// ReasonNoWorkflowNeeded - problem resolved, no workflow needed
	ReasonNoWorkflowNeeded = "NoWorkflowNeeded"

	// ReasonWorkflowResolutionFailed - workflow selection failed
	ReasonWorkflowResolutionFailed = "WorkflowResolutionFailed"

	// ReasonNoMatchingWorkflows - investigation succeeded but no workflow matched (#768)
	ReasonNoMatchingWorkflows = "NoMatchingWorkflows"

	// ReasonLowConfidence - confidence below threshold
	ReasonLowConfidence = "LowConfidence"

	// ReasonPolicyRequiresApproval - Rego policy requires approval
	ReasonPolicyRequiresApproval = "PolicyRequiresApproval"

	// ========================================
	// Session-related reasons (BR-AA-KA-064)
	// ========================================

	// ReasonSessionCreated - KA session was created successfully
	ReasonSessionCreated = "SessionCreated"

	// ReasonSessionActive - KA session is active and being polled
	ReasonSessionActive = "SessionActive"

	// ReasonSessionLost - KA session was lost (404 on poll)
	ReasonSessionLost = "SessionLost"

	// ReasonSessionRegenerated - KA session was regenerated after loss
	ReasonSessionRegenerated = "SessionRegenerated"

	// ReasonSessionRegenerationExceeded - session regeneration cap exceeded
	ReasonSessionRegenerationExceeded = "SessionRegenerationExceeded"
)

// SetCondition sets or updates a condition on the AIAnalysis status
func SetCondition(analysis *aianalysisv1.AIAnalysis, conditionType string, status metav1.ConditionStatus, reason, message string) {
	condition := metav1.Condition{
		Type:               conditionType,
		Status:             status,
		LastTransitionTime: metav1.Now(),
		Reason:             reason,
		Message:            message,
		ObservedGeneration: analysis.Generation,
	}
	meta.SetStatusCondition(&analysis.Status.Conditions, condition)
}

// SetReady sets the Ready condition on the AIAnalysis
func SetReady(analysis *aianalysisv1.AIAnalysis, ready bool, reason, message string) {
	status := metav1.ConditionTrue
	if !ready {
		status = metav1.ConditionFalse
	}
	SetCondition(analysis, ConditionReady, status, reason, message)
}

// GetCondition returns the condition with the specified type, or nil if not found
func GetCondition(analysis *aianalysisv1.AIAnalysis, conditionType string) *metav1.Condition {
	return meta.FindStatusCondition(analysis.Status.Conditions, conditionType)
}

// SetInvestigationComplete sets the InvestigationComplete condition
func SetInvestigationComplete(analysis *aianalysisv1.AIAnalysis, succeeded bool, message string) {
	status := metav1.ConditionTrue
	reason := ReasonInvestigationSucceeded
	if !succeeded {
		status = metav1.ConditionFalse
		reason = ReasonInvestigationFailed
	}
	SetCondition(analysis, ConditionInvestigationComplete, status, reason, message)
}

// SetAnalysisComplete sets the AnalysisComplete condition
func SetAnalysisComplete(analysis *aianalysisv1.AIAnalysis, succeeded bool, message string) {
	status := metav1.ConditionTrue
	reason := ReasonAnalysisSucceeded
	if !succeeded {
		status = metav1.ConditionFalse
		reason = ReasonAnalysisFailed
	}
	SetCondition(analysis, ConditionAnalysisComplete, status, reason, message)
}

// SetWorkflowResolved sets the WorkflowResolved condition
func SetWorkflowResolved(analysis *aianalysisv1.AIAnalysis, resolved bool, reason, message string) {
	status := metav1.ConditionTrue
	if !resolved {
		status = metav1.ConditionFalse
	}
	SetCondition(analysis, ConditionWorkflowResolved, status, reason, message)
}

// SetApprovalRequired sets the ApprovalRequired condition
func SetApprovalRequired(analysis *aianalysisv1.AIAnalysis, required bool, reason, message string) {
	status := metav1.ConditionTrue
	if !required {
		status = metav1.ConditionFalse
	}
	SetCondition(analysis, ConditionApprovalRequired, status, reason, message)
}

// SetInvestigationSessionReady sets the InvestigationSessionReady condition
// BR-AA-KA-064.7: Operators can observe session health via standard K8s Conditions
func SetInvestigationSessionReady(analysis *aianalysisv1.AIAnalysis, ready bool, reason, message string) {
	status := metav1.ConditionTrue
	if !ready {
		status = metav1.ConditionFalse
	}
	SetCondition(analysis, ConditionInvestigationSessionReady, status, reason, message)
}
