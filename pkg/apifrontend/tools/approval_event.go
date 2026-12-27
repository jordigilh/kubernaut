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
package tools

import (
	"encoding/json"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"
)

// ApprovalRequestEventPayload is the structured payload emitted as a
// TaskStatusUpdateEvent with metadata.type="approval_request" when
// kubernaut_watch detects AwaitingApproval. The console uses this to
// render a rich approval card with Approve/Decline buttons.
type ApprovalRequestEventPayload struct {
	Name string `json:"name"`
	// RARUid + ArmedAt carry the approval-round identity (#2953, BR-INTERACTIVE,
	// DD-AF-026): re-arm is delete/recreate, so the instance UID (with the
	// status.createdAt arming timestamp) discriminates approval rounds of the
	// same name.
	RARUid                 string                       `json:"rarUid,omitempty"`
	ArmedAt                string                       `json:"armedAt,omitempty"`
	Namespace              string                       `json:"namespace"`
	RemediationRequestName string                       `json:"remediationRequestName"`
	RCAConfidence          *float64                     `json:"rcaConfidence,omitempty"`
	WorkflowConfidence     float64                      `json:"workflowConfidence"`
	ConfidenceLevel        string                       `json:"confidenceLevel"`
	Reason                 string                       `json:"reason"`
	WhyApprovalRequired    string                       `json:"whyApprovalRequired"`
	RecommendedWorkflow    *ApprovalWorkflowPayload     `json:"recommendedWorkflow,omitempty"`
	InvestigationSummary   string                       `json:"investigationSummary"`
	EvidenceCollected      []string                     `json:"evidenceCollected,omitempty"`
	RecommendedActions     []ApprovalActionPayload      `json:"recommendedActions,omitempty"`
	AlternativesConsidered []ApprovalAlternativePayload `json:"alternativesConsidered,omitempty"`
	PolicyEvaluation       *ApprovalPolicyPayload       `json:"policyEvaluation,omitempty"`
	RequiredBy             string                       `json:"requiredBy"`
}

// ApprovalWorkflowPayload represents the recommended workflow in the approval event.
type ApprovalWorkflowPayload struct {
	WorkflowID      string `json:"workflowId"`
	Version         string `json:"version"`
	ExecutionBundle string `json:"executionBundle,omitempty"`
	Rationale       string `json:"rationale"`
}

// ApprovalActionPayload represents a recommended action in the approval event.
type ApprovalActionPayload struct {
	Action    string `json:"action"`
	Rationale string `json:"rationale"`
}

// ApprovalAlternativePayload represents an alternative considered in the approval event.
type ApprovalAlternativePayload struct {
	Approach string `json:"approach"`
	ProsCons string `json:"prosCons"`
}

// ApprovalPolicyPayload represents policy evaluation results in the approval event.
type ApprovalPolicyPayload struct {
	PolicyName   string   `json:"policyName"`
	MatchedRules []string `json:"matchedRules,omitempty"`
	Decision     string   `json:"decision"`
	// PolicyHash is the SHA-256 hash of the policy that produced this decision
	// (BR-AI-030, Issue #1981/#2005), so operators can see the exact policy
	// bundle revision pinned on the approval card, not just its name.
	PolicyHash string `json:"policyHash,omitempty"`
}

// ApprovalResolvedEventPayload is the structured payload emitted as a
// TaskStatusUpdateEvent with metadata.type="approval_request_resolved"
// when the RAR decision is made or expires.
type ApprovalResolvedEventPayload struct {
	Name string `json:"name"`
	// RARUid + ArmedAt carry the approval-round identity (#2953, BR-INTERACTIVE).
	RARUid           string                           `json:"rarUid,omitempty"`
	ArmedAt          string                           `json:"armedAt,omitempty"`
	Decision         string                           `json:"decision"`
	DecidedBy        string                           `json:"decidedBy,omitempty"`
	DecidedAt        string                           `json:"decidedAt,omitempty"`
	DecisionMessage  string                           `json:"decisionMessage,omitempty"`
	WorkflowOverride *ApprovalWorkflowOverridePayload `json:"workflowOverride,omitempty"`
}

// ApprovalWorkflowOverridePayload represents an operator workflow override.
type ApprovalWorkflowOverridePayload struct {
	WorkflowName string                        `json:"workflowName,omitempty"`
	Parameters   sharedtypes.TypedParameterMap `json:"parameters,omitempty"`
	Rationale    string                        `json:"rationale,omitempty"`
}

// approvalArmedAt renders the RAR status.createdAt arming timestamp in the
// canonical UTC wire form; empty when the arming timestamp is unset.
func approvalArmedAt(createdAt *metav1.Time) string {
	if createdAt == nil {
		return ""
	}
	return createdAt.UTC().Format(time.RFC3339)
}

// MarshalApprovalRequestPayload extracts RAR spec fields from a typed
// RemediationApprovalRequest and returns a JSON string suitable for
// EmitStructuredMeta emission.
func MarshalApprovalRequestPayload(rar *remediationv1.RemediationApprovalRequest) (string, error) {
	payload := ApprovalRequestEventPayload{
		Name:                   rar.Name,
		RARUid:                 string(rar.UID),
		ArmedAt:                approvalArmedAt(rar.Status.CreatedAt),
		Namespace:              rar.Namespace,
		RemediationRequestName: rar.Spec.RemediationRequestRef.Name,
		RCAConfidence:          rar.Spec.RCAConfidence,
		WorkflowConfidence:     rar.Spec.Confidence,
		ConfidenceLevel:        rar.Spec.ConfidenceLevel,
		Reason:                 rar.Spec.Reason,
		WhyApprovalRequired:    rar.Spec.WhyApprovalRequired,
		InvestigationSummary:   rar.Spec.InvestigationSummary,
		EvidenceCollected:      rar.Spec.EvidenceCollected,
	}

	if !rar.Spec.RequiredBy.IsZero() {
		payload.RequiredBy = rar.Spec.RequiredBy.Format(time.RFC3339)
	}

	wf := rar.Spec.RecommendedWorkflow
	if wf.WorkflowID != "" || wf.Version != "" {
		payload.RecommendedWorkflow = &ApprovalWorkflowPayload{
			WorkflowID:      wf.WorkflowID,
			Version:         wf.Version,
			ExecutionBundle: wf.ExecutionBundle,
			Rationale:       wf.Rationale,
		}
	}

	for _, a := range rar.Spec.RecommendedActions {
		payload.RecommendedActions = append(payload.RecommendedActions, ApprovalActionPayload{
			Action:    a.Action,
			Rationale: a.Rationale,
		})
	}

	for _, a := range rar.Spec.AlternativesConsidered {
		payload.AlternativesConsidered = append(payload.AlternativesConsidered, ApprovalAlternativePayload{
			Approach: a.Approach,
			ProsCons: a.ProsCons,
		})
	}

	if rar.Spec.PolicyEvaluation != nil {
		payload.PolicyEvaluation = &ApprovalPolicyPayload{
			PolicyName:   rar.Spec.PolicyEvaluation.PolicyName,
			Decision:     rar.Spec.PolicyEvaluation.Decision,
			MatchedRules: rar.Spec.PolicyEvaluation.MatchedRules,
			PolicyHash:   rar.Spec.PolicyEvaluation.PolicyHash,
		}
	}

	b, err := json.Marshal(payload)
	return string(b), err
}

// MarshalApprovalResolvedPayload extracts RAR status decision fields from a
// typed RemediationApprovalRequest and returns a JSON string for the resolution
// event.
func MarshalApprovalResolvedPayload(rar *remediationv1.RemediationApprovalRequest) (string, error) {
	payload := ApprovalResolvedEventPayload{
		Name:            rar.Name,
		RARUid:          string(rar.UID),
		ArmedAt:         approvalArmedAt(rar.Status.CreatedAt),
		Decision:        string(rar.Status.Decision),
		DecidedBy:       rar.Status.DecidedBy,
		DecisionMessage: rar.Status.DecisionMessage,
	}

	if rar.Status.DecidedAt != nil {
		payload.DecidedAt = rar.Status.DecidedAt.Format(time.RFC3339)
	}

	if wo := rar.Status.WorkflowOverride; wo != nil {
		payload.WorkflowOverride = &ApprovalWorkflowOverridePayload{
			WorkflowName: wo.WorkflowName,
			Parameters:   wo.Parameters,
			Rationale:    wo.Rationale,
		}
	}

	b, err := json.Marshal(payload)
	return string(b), err
}
