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

// Package agentsession implements KA's side of the AgentSession CRD
// dispatch/result channel (DD-AA-KA-001, BR-AA-KA-065): a raw watch on
// AgentSession Create/Update events, exactly-once dispatch via a
// per-AgentSession coordination/v1 Lease, and curated Status writes.
package agentsession

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/go-logr/logr"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"

	agentsessionv1 "github.com/jordigilh/kubernaut/api/agentsession/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/datastorage/models"
	"github.com/jordigilh/kubernaut/pkg/fleet"
	katypes "github.com/jordigilh/kubernaut/pkg/kubernautagent/types"
	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"
)

const humanReviewReasonParameterValidationFailed = "parameter_validation_failed"

// synthesizeNilResultPlaceholder returns the curated placeholder used when
// MapInvestigationResultToAgentSessionResult is called with a nil result —
// a legitimate call pattern (nil-result completion paths, #2222/#2233); see
// the caller's doc comment for the full rationale and the mirror it keeps
// with the retired HTTP handler's synthesizeNilResult default branch.
func synthesizeNilResultPlaceholder(log logr.Logger, incidentID string) *katypes.InvestigationResult {
	log.Info("MapInvestigationResultToAgentSessionResult: nil InvestigationResult, synthesizing curated placeholder", "incidentID", incidentID)
	return &katypes.InvestigationResult{
		RCASummary:              "Investigation completed without result",
		TerminalOutcome:         sharedtypes.TerminalOutcomeRCAIncomplete,
		WorkflowDiscoveryStatus: sharedtypes.WorkflowDiscoveryStatusNotStarted,
		HistoryStatus:           sharedtypes.HistoryStatusNotRequested,
	}
}

// demoteFailedSelection implements the #2769 CodeRabbit major at this
// boundary, generalized by #2746 (review r4 finding 1): a discovery result
// can retain its WorkflowID without the discovery ever confirming that
// selection — failed/skipped statuses (#2769: catalog-unavailable,
// self-correction exhaustion) AND any other non-completed status (#2746: a
// stored-RCA short-circuit returning a prior cycle's keep-workflow selection
// with status not_started/started). A non-confirmed workflow must never
// surface as SelectedWorkflow on the completed session: demote it to the
// rejected-proposal field, mirroring the parameter-rejection path in
// MapInvestigationResultToAgentSessionResult and validator.SelfCorrect's
// exhaustion behavior. Empty statuses are normalized by
// applyTypedOutcomeFallback (which runs first) — a retained WorkflowID with
// an empty status becomes completed_selected there, so this demotion only
// fires on an explicit non-completed status.
func demoteFailedSelection(r *katypes.InvestigationResult) *katypes.InvestigationResult {
	if r == nil || r.WorkflowID == "" {
		return r
	}
	if r.WorkflowDiscoveryStatus == sharedtypes.WorkflowDiscoveryStatusCompletedSelected {
		return r
	}
	copyResult := *r
	copyResult.ProposedWorkflowID = r.WorkflowID
	copyResult.WorkflowID = ""
	// #2746 (CodeRabbit, plan-review finding 1): a string-VALID
	// workflow_selected outcome can coexist with a non-completed status —
	// markWorkflowDiscoveryStarted (the #2745 keep-workflow shape) keeps a
	// prior workflow_selected while typing the result started, and
	// terminalOutcomeAllowed explicitly permits that pair. If the session
	// completes in that window, the demotion fires and the stale outcome
	// would survive on the CRD as workflow_selected with no SelectedWorkflow.
	// Reclassify it to the unconfirmed classification, mirroring the
	// parameter-rejection reclassification below.
	if copyResult.TerminalOutcome == sharedtypes.TerminalOutcomeWorkflowSelected {
		copyResult.TerminalOutcome = sharedtypes.TerminalOutcomeRCAIncomplete
	}
	return &copyResult
}

// MapSpecToSignal converts an AgentSession's Spec (AA's 1:1 translation of
// the retired agentclient.IncidentRequest, BR-AA-KA-065.2) into KA's
// internal SignalContext. Mirrors
// internal/kubernautagent/server/handler.go's MapIncidentRequestToSignal.
func MapSpecToSignal(spec agentsessionv1.AgentSessionSpec) katypes.SignalContext {
	sc := katypes.SignalContext{
		Name:               spec.SignalName,
		Namespace:          spec.ResourceNamespace,
		Severity:           spec.Severity,
		Message:            spec.ErrorMessage,
		IncidentID:         spec.IncidentID,
		RemediationID:      spec.RemediationID,
		ResourceKind:       spec.ResourceKind,
		ResourceName:       spec.ResourceName,
		ResourceAPIVersion: spec.ResourceAPIVersion,
		ClusterName:        spec.ClusterName,
		Environment:        spec.Environment,
		Priority:           spec.Priority,
		RiskTolerance:      spec.RiskTolerance,
		SignalSource:       spec.SignalSource,
		BusinessCategory:   spec.BusinessCategory,
		Description:        spec.Description,
		SignalMode:         strings.ToLower(spec.SignalMode),
		// CI RCA (run 32220596605, E2E-FLEET-017/018): spec.ClusterName was
		// only mapped into sc.ClusterName above, never into sc.ClusterID --
		// the field prescopeFleetOverlay (fleet_overlay.go) actually reads
		// to resolve the per-investigation fleet tool overlay. Every
		// fleet-target investigation dispatched via AgentSession silently
		// fell back to hub-local tools regardless of cluster_id. Mirrors
		// the retired HTTP path's MapIncidentRequestToSignal
		// (internal/kubernautagent/server/handler.go), which mapped
		// req.ClusterName into both fields for exactly this reason.
		//
		// CI RCA (Issue #2314, kubernautagent integration + aianalysis E2E):
		// request_builder.go's clusterNameFor falls back to the cosmetic
		// katypes.DefaultClusterNameSentinel ("default") display value for
		// hub-local investigations with no real target cluster. Promoting
		// that literal into ClusterID made prescopeFleetOverlay treat every
		// such investigation as a fleet target and fail closed with no
		// FleetOverlayResolver configured. Excluded here so hub-local
		// investigations keep ClusterID == "" (prescopeFleetOverlay's
		// documented skip-overlay contract) while genuine fleet-target
		// cluster names still propagate unchanged.
		ClusterID:             clusterIDFleetTarget(spec.ClusterName),
		ClusterClassification: spec.Cluster,
		FiringTime:            spec.FiringTime,
		ReceivedTime:          spec.ReceivedTime,
		FirstSeen:             spec.FirstSeen,
		LastSeen:              spec.LastSeen,
		SignalAnnotations:     spec.SignalAnnotations,
		SignalLabels:          spec.SignalLabels,
		// Interactive is deliberately NOT mapped here (DD-AA-KA-001
		// Amendment Gap 1): Spec has no Interactive field. The dispatcher
		// sets sc.Interactive itself, from its own dispatch-time
		// InvestigationSession-existence check -- the freshest-possible
		// data, since Spec is an immutable Create-time snapshot.
	}
	if spec.IsDuplicate != nil {
		sc.IsDuplicate = spec.IsDuplicate
	}
	if spec.OccurrenceCount != nil {
		sc.OccurrenceCount = spec.OccurrenceCount
	}
	if spec.DeduplicationWindowMinutes != nil {
		sc.DeduplicationWindowMinutes = spec.DeduplicationWindowMinutes
	}
	return sc
}

// clusterIDFleetTarget returns clusterName unchanged, except for the
// placeholder and reserved hub identities that are never real fleet cluster
// identifiers: katypes.DefaultClusterNameSentinel ("default") must not reach
// SignalContext.ClusterID (Issue #2314), and the reserved hub-local sentinel
// ("local") is normalized to the empty hub identity so persisted/session
// identities keep the CRD contract "empty ClusterID = hub" instead of
// fragmenting the identity space (#2792, DD-AF-022).
func clusterIDFleetTarget(clusterName string) string {
	if clusterName == katypes.DefaultClusterNameSentinel {
		return ""
	}
	if clusterName == fleet.ReservedHubClusterID {
		return ""
	}
	return clusterName
}

// MapInvestigationResultToAgentSessionResult converts KA's internal
// InvestigationResult into the CRD-native AgentSessionResult written to
// AgentSession.Status.Result on the Completed transition (SI-10: curated
// subset only). Mirrors
// internal/kubernautagent/server/handler_response_mapping.go's
// mapInvestigationResultToResponse, targeting the CRD-native type instead
// of the retired ogen agentclient.IncidentResponse.
func MapInvestigationResultToAgentSessionResult(log logr.Logger, r *katypes.InvestigationResult, incidentID string) *agentsessionv1.AgentSessionResult {
	// A nil r is a legitimate call pattern, not a caller bug:
	// session.Manager.CompleteUserDriving is documented (manager_query.go)
	// to invoke the disconnect/inactivity-timeout completion path with a
	// nil result, and the terminal hook still fires with StatusCompleted
	// when no SetPendingDecisionResult was ever attached (e.g. a session
	// released via GracefulSessionClosedHandler before any investigation
	// produced a result). Every other field below unconditionally
	// dereferences r, so this must be the first check (CI RCA, PR #2222,
	// run 32488044647; re-confirmed independently via #2233, run
	// 32524002195: an unguarded nil r here crashed the whole KA pod).
	//
	// #2233: the synthesized placeholder deliberately mirrors the retired
	// HTTP-polling handler's synthesizeNilResult default branch
	// (internal/kubernautagent/server/handler.go, #1390) instead of an
	// ad-hoc literal -- AA's isSessionTimedOutWithoutResult
	// (pkg/aianalysis/handlers/investigating.go) already detects that
	// exact literal+confidence combination and reclassifies
	// SubReason=InvestigationInconclusive, so no AA-side change is needed
	// to correctly surface this outcome.
	if r == nil {
		r = synthesizeNilResultPlaceholder(log, incidentID)
	} else {
		// Typed compatibility projection must not mutate the investigator's
		// authoritative result. The same result is retained for audit and
		// terminal hooks after this mapping boundary.
		copyResult := *r
		r = &copyResult
	}
	applyTypedOutcomeFallback(r)
	// DD-KA-2496: an accepted repeat must not lose mandatory reasoning at a
	// persistence boundary. Fail to the existing non-executable review shape.
	if r.WorkflowID != "" && r.RepeatJustificationRequired != nil && *r.RepeatJustificationRequired && katypes.SafeRepeatJustification(r.RepeatJustification) == nil {
		log.Info("mandatory repeat explanation cannot be safely persisted; requiring review", "incidentID", incidentID)
		copyResult := *r
		copyResult.ProposedWorkflowID, copyResult.WorkflowID = r.WorkflowID, ""
		copyResult.HumanReviewNeeded, copyResult.HumanReviewReason = true, katypes.HumanReviewReasonRCAIncomplete
		copyResult.RepeatValidationOutcome = "rejected"
		// #2746 (implementation-review finding 3): this guard clears the
		// selection BEFORE demoteFailedSelection runs (which no-ops on an
		// empty WorkflowID), so a string-valid workflow_selected would
		// survive as res.TerminalOutcome with no SelectedWorkflow — the same
		// CRD inconsistency the demotion reclassification fixes. Reclassify
		// here too.
		if copyResult.TerminalOutcome == sharedtypes.TerminalOutcomeWorkflowSelected {
			copyResult.TerminalOutcome = sharedtypes.TerminalOutcomeRCAIncomplete
		}
		r = &copyResult
	}

	// #2746 (CodeRabbit, plan-review finding 1): demote BEFORE constructing
	// res so the reclassified terminal outcome (a demoted selection loses
	// workflow_selected) is what the CRD carries — previously res copied the
	// pre-demotion outcome.
	r = demoteFailedSelection(r)

	res := &agentsessionv1.AgentSessionResult{
		IncidentID:              incidentID,
		Analysis:                r.RCASummary,
		Confidence:              r.Confidence,
		RCAConfidence:           r.RCAConfidence,
		Timestamp:               time.Now().UTC().Format(time.RFC3339),
		RootCauseAnalysis:       marshalJSON(buildRootCauseAnalysisMap(r)),
		NeedsHumanReview:        r.HumanReviewNeeded,
		Warnings:                buildWarnings(r),
		EvidenceStatus:          mapEvidenceStatus(r.EvidenceStatus),
		TerminalOutcome:         r.TerminalOutcome,
		WorkflowDiscoveryStatus: r.WorkflowDiscoveryStatus,
		HistoryStatus:           r.HistoryStatus,
	}

	applyHumanReviewReason(res, log, r)

	if r.WorkflowID != "" {
		selected, err := buildTypedSelectedWorkflow(r)
		if err != nil {
			log.Error(err, "selected workflow parameters rejected at AgentSession boundary", "incidentID", incidentID)
			copyResult := *r
			copyResult.WorkflowID = ""
			copyResult.ProposedWorkflowID = r.WorkflowID
			copyResult.HumanReviewNeeded = true
			copyResult.HumanReviewReason = humanReviewReasonParameterValidationFailed
			copyResult.TerminalOutcome = sharedtypes.TerminalOutcomeRCAIncomplete
			copyResult.WorkflowDiscoveryStatus = sharedtypes.WorkflowDiscoveryStatusFailed
			copyResult.Warnings = append(append([]string(nil), r.Warnings...), "selected workflow parameters rejected")
			r = &copyResult
			res.NeedsHumanReview = true
			res.HumanReviewReason = humanReviewReasonParameterValidationFailed
			res.Warnings = buildWarnings(r)
			res.TerminalOutcome = r.TerminalOutcome
			res.WorkflowDiscoveryStatus = r.WorkflowDiscoveryStatus
		} else {
			res.SelectedWorkflow = selected
		}
	} else if r.ProposedWorkflowID != "" {
		res.SelectionAssessment = marshalJSON(buildSelectionAssessmentMap(r))
	}
	if r.IsActionable != nil {
		res.IsActionable = r.IsActionable
	}
	if len(r.DetectedLabels) > 0 {
		res.DetectedLabels = marshalJSON(r.DetectedLabels)
	}
	if len(r.AlternativeWorkflows) > 0 {
		res.AlternativeWorkflows = buildAlternativeWorkflows(r)
	}
	if len(r.ValidationAttemptsHistory) > 0 {
		res.ValidationAttemptsHistory = buildValidationAttempts(r)
	}
	if r.AlignmentVerdict != nil {
		res.AlignmentVerdict = buildAlignmentVerdict(r)
	}
	return res
}

// buildTypedSelectedWorkflow is the KA-to-AgentSession
// selection writer. It converts ordinary JSON parameters before the CRD object
// is constructed, retaining a separate lossless evidence string for downstream
// audit builders. No schema snapshot or derived allowlist crosses this boundary.
func buildTypedSelectedWorkflow(r *katypes.InvestigationResult) (*agentsessionv1.AgentSessionSelectedWorkflow, error) {
	parameters, evidence, err := sharedtypes.TypedParameterMapFromValues(r.Parameters)
	if err != nil {
		return nil, err
	}
	selected := &agentsessionv1.AgentSessionSelectedWorkflow{
		WorkflowID:            r.WorkflowID,
		WorkflowName:          r.WorkflowName,
		ActionType:            r.ActionType,
		Version:               r.WorkflowVersion,
		ExecutionBundle:       r.ExecutionBundle,
		ExecutionBundleDigest: r.ExecutionBundleDigest,
		ExecutionEngine:       r.ExecutionEngine,
		ServiceAccountName:    r.ServiceAccountName,
		ExecutionClusterID:    r.ExecutionClusterID,
		Confidence:            r.Confidence,
		Parameters:            parameters,
		ParameterEvidence:     evidence,
		Rationale:             r.WorkflowRationale,
		RepeatValidation:      r.RepeatValidationOutcome,
		HandoffDigest:         r.HandoffDigest,
		PriorRemediationUIDs:  append([]string(nil), r.PriorRemediationUIDs...),
	}
	if r.EngineConfig != nil {
		selected.EngineConfig = r.EngineConfig.DeepCopy()
	}
	if r.Dependencies != nil {
		selected.Dependencies = mapWorkflowDependencies(r.Dependencies)
	}
	if r.Resources != nil {
		selected.Resources = r.Resources.DeepCopy()
	}
	if r.WorkflowSelectionConfidence != nil {
		value := *r.WorkflowSelectionConfidence
		selected.SelectionConfidence = &value
	}
	if r.RepeatJustificationRequired != nil {
		value := *r.RepeatJustificationRequired
		selected.RepeatRequired = &value
	}
	if r.PriorWorkflowMatch != nil {
		value := *r.PriorWorkflowMatch
		selected.PriorWorkflowMatch = &value
	}
	if safe := katypes.SafeRepeatJustification(r.RepeatJustification); safe != nil {
		selected.RepeatJustification = safe.DeepCopy()
	}
	return selected, nil
}

func mapWorkflowDependencies(input *models.WorkflowDependencies) *sharedtypes.WorkflowDependencies {
	if input == nil {
		return nil
	}
	output := &sharedtypes.WorkflowDependencies{}
	if input.Secrets != nil {
		output.Secrets = make([]sharedtypes.WorkflowResourceDependency, len(input.Secrets))
		for i, item := range input.Secrets {
			output.Secrets[i].Name = item.Name
		}
	}
	if input.ConfigMaps != nil {
		output.ConfigMaps = make([]sharedtypes.WorkflowResourceDependency, len(input.ConfigMaps))
		for i, item := range input.ConfigMaps {
			output.ConfigMaps[i].Name = item.Name
		}
	}
	return output
}

// mapEvidenceStatus converts KA's internal bounded evidence contract to the
// AgentSession CRD projection. The conversion is explicit so an internal
// status can never accidentally serialize raw transport errors or unbounded
// dependency metadata (BR-AUDIT-005, DD-FLEET-009).
func mapEvidenceStatus(status *katypes.EvidenceStatus) *agentsessionv1.EvidenceStatus {
	if status == nil {
		return nil
	}
	mapped := &agentsessionv1.EvidenceStatus{
		Version:          status.Version,
		Class:            agentsessionv1.EvidenceFailureClass(status.Class),
		Source:           agentsessionv1.EvidenceSource(status.Source),
		Outcome:          agentsessionv1.EvidenceOutcome(status.Outcome),
		TargetRef:        status.TargetRef,
		ClusterID:        status.ClusterID,
		LogicalTool:      status.LogicalTool,
		Attempts:         status.Attempts,
		LastFailureCode:  status.LastFailureCode,
		CorrelationID:    status.CorrelationID,
		SourcesTruncated: status.SourcesTruncated,
	}
	if len(status.Sources) == 0 {
		return mapped
	}
	mapped.Sources = make([]agentsessionv1.EvidenceSourceStatus, 0, len(status.Sources))
	for _, source := range status.Sources {
		mapped.Sources = append(mapped.Sources, agentsessionv1.EvidenceSourceStatus{
			Version:         source.Version,
			Class:           agentsessionv1.EvidenceFailureClass(source.Class),
			Source:          agentsessionv1.EvidenceSource(source.Source),
			Outcome:         agentsessionv1.EvidenceOutcome(source.Outcome),
			TargetRef:       source.TargetRef,
			ClusterID:       source.ClusterID,
			LogicalTool:     source.LogicalTool,
			Attempts:        source.Attempts,
			LastFailureCode: source.LastFailureCode,
			CorrelationID:   source.CorrelationID,
		})
	}
	return mapped
}

// applyTypedOutcomeFallback protects the AgentSession boundary when an older
// investigator result arrives without the new typed fields. It is deliberately
// conservative: a missing workflow never becomes no_matching_workflows. New
// production results are expected to arrive already classified by the
// Investigator (DD-KA-2520-2521).
func applyTypedOutcomeFallback(r *katypes.InvestigationResult) {
	if r == nil {
		return
	}
	if r.HistoryStatus == "" {
		r.HistoryStatus = sharedtypes.HistoryStatusNotRequested
	}
	if r.WorkflowDiscoveryStatus == "" {
		switch {
		case r.WorkflowID != "":
			r.WorkflowDiscoveryStatus = sharedtypes.WorkflowDiscoveryStatusCompletedSelected
		case r.Cancelled:
			r.WorkflowDiscoveryStatus = sharedtypes.WorkflowDiscoveryStatusNotStarted
		default:
			r.WorkflowDiscoveryStatus = sharedtypes.WorkflowDiscoveryStatusNotStarted
		}
	}
	if r.TerminalOutcome.IsValid() {
		return
	}
	switch {
	case r.Cancelled:
		r.TerminalOutcome = sharedtypes.TerminalOutcomeCancelled
	// #2771 (CodeRabbit): an explicit failure status outranks a retained
	// WorkflowID — a failed result can still carry the ID
	// (catalog-unavailable, self-correction exhaustion), and demoting the
	// selection further down must not leave a stale workflow_selected
	// terminal outcome behind.
	case r.WorkflowDiscoveryStatus == sharedtypes.WorkflowDiscoveryStatusFailed ||
		r.WorkflowDiscoveryStatus == sharedtypes.WorkflowDiscoveryStatusSkippedDueToFailure:
		r.TerminalOutcome = sharedtypes.TerminalOutcomeWorkflowDiscoveryFailed
	// #2746 (CodeRabbit): only a CONFIRMED selection may claim
	// workflow_selected. A retained WorkflowID under a non-completed status
	// (a stored-RCA short-circuit typed not_started/started) is demoted by
	// demoteFailedSelection below — assigning workflow_selected here would
	// leave the CRD reporting a selected workflow that is not present
	// (SelectedWorkflow nil), which AA surfaces as an inconsistent
	// investigation_inconclusive. The unconfirmed shape falls through to the
	// review/no-match/default classification instead.
	case r.WorkflowID != "" && r.WorkflowDiscoveryStatus == sharedtypes.WorkflowDiscoveryStatusCompletedSelected:
		r.TerminalOutcome = sharedtypes.TerminalOutcomeWorkflowSelected
	case r.InvestigationOutcome == katypes.InvestigationOutcomeProblemResolved:
		r.TerminalOutcome = sharedtypes.TerminalOutcomeProblemResolved
	case r.WorkflowDiscoveryStatus == sharedtypes.WorkflowDiscoveryStatusCompletedNoMatch:
		// This is the only legacy-compatible no-match projection: the
		// phase-aware discovery gate is explicit.
		r.TerminalOutcome = sharedtypes.TerminalOutcomeNoMatchingWorkflows
	default:
		r.TerminalOutcome = sharedtypes.TerminalOutcomeRCAIncomplete
	}
}

// marshalJSON marshals v into an apiextensionsv1.JSON, returning nil when v
// is nil/empty or marshaling fails (never panics on a malformed result).
func marshalJSON(v interface{}) *apiextensionsv1.JSON {
	if v == nil {
		return nil
	}
	raw, err := json.Marshal(v)
	if err != nil || len(raw) == 0 || string(raw) == "null" || string(raw) == "{}" {
		return nil
	}
	return &apiextensionsv1.JSON{Raw: raw}
}

func buildRootCauseAnalysisMap(r *katypes.InvestigationResult) map[string]interface{} {
	rca := map[string]interface{}{}
	if r.RCASummary != "" {
		rca["summary"] = r.RCASummary
	}
	if r.Severity != "" {
		rca["severity"] = r.Severity
	}
	if r.RemediationTarget.Kind != "" {
		rca["remediationTarget"] = r.RemediationTarget
	}
	if r.SignalName != "" {
		rca["signal_name"] = r.SignalName
	}
	if len(r.ContributingFactors) > 0 {
		rca["contributing_factors"] = r.ContributingFactors
	}
	if len(r.CausalChain) > 0 {
		rca["causal_chain"] = r.CausalChain
	}
	if r.CausalMechanismStatus != "" {
		rca["causal_mechanism_status"] = r.CausalMechanismStatus
	}
	if r.DueDiligence != nil {
		rca["due_diligence"] = r.DueDiligence
	}
	// #2387 Gap 1 (acceptance criterion #1): surface the server-computed
	// call-level counts in status.result.rootCauseAnalysis (free-form JSON —
	// no CRD change needed). Emitted only when non-zero so the empty-result
	// → nil-RCA contract below (and UT-AA-KA-065-015) is preserved; any real
	// investigation records at least one LLM turn.
	if r.TotalLLMTurns > 0 {
		rca["total_llm_turns"] = r.TotalLLMTurns
	}
	if r.TotalToolCalls > 0 {
		rca["total_tool_calls"] = r.TotalToolCalls
	}
	if len(rca) == 0 {
		return nil
	}
	return rca
}

// DD-KA-2496: this explicit allow-list cannot promote a rejected ID into an
// executable workflow or accidentally serialize private execution material.
func buildSelectionAssessmentMap(r *katypes.InvestigationResult) map[string]interface{} {
	assessment := map[string]interface{}{"proposed_workflow_id": r.ProposedWorkflowID}
	addSelectionMetadata(assessment, r)
	if r.WorkflowName != "" {
		assessment["workflow_name"] = r.WorkflowName
	}
	if r.RepeatJustification != nil {
		assessment["repeat_justification"] = katypes.SafeRepeatJustificationAssessment(&sharedtypes.RepeatJustificationAssessment{
			EvidenceBasis: r.RepeatJustification.EvidenceBasis, PriorOutcomeRelevance: r.RepeatJustification.PriorOutcomeRelevance, ExpectedMechanism: r.RepeatJustification.ExpectedMechanism,
		})
	}
	return assessment
}

func addSelectionMetadata(destination map[string]interface{}, r *katypes.InvestigationResult) {
	if r.WorkflowSelectionConfidence != nil {
		destination["workflow_selection_confidence"] = *r.WorkflowSelectionConfidence
	}
	if r.RepeatJustificationRequired != nil {
		destination["repeat_justification_required"] = *r.RepeatJustificationRequired
	}
	if r.PriorWorkflowMatch != nil {
		destination["prior_workflow_match"] = *r.PriorWorkflowMatch
	}
	if r.RepeatValidationOutcome != "" {
		destination["repeat_validation_outcome"] = r.RepeatValidationOutcome
	}
	if r.HandoffDigest != "" {
		destination["handoff_digest"] = r.HandoffDigest
	}
	if len(r.PriorRemediationUIDs) > 0 {
		destination["prior_remediation_uids"] = r.PriorRemediationUIDs
	}
}

// Omit unrepresentable rejected parts; never truncate them into apparently
// valid reasoning. The rejection outcome is preserved independently.
func buildWarnings(r *katypes.InvestigationResult) []string {
	if len(r.Warnings) > 0 {
		return r.Warnings
	}
	if r.HumanReviewNeeded {
		return []string{synthesizeHumanReviewWarning(r)}
	}
	return []string{}
}

func synthesizeHumanReviewWarning(r *katypes.InvestigationResult) string {
	reason := r.HumanReviewReason
	if reason == "" {
		reason = r.Reason
	}
	if reason != "" {
		return fmt.Sprintf("Human review required: %s", reason)
	}
	return "Human review required: investigation could not determine automated remediation"
}

// applyHumanReviewReason sets res.HumanReviewReason when review is needed,
// mapping the (possibly LLM-provided, possibly unrecognized) reason string
// to a canonical value. Empty string when review is not needed, matching
// AgentSessionResult.HumanReviewReason's "empty means no reason" contract.
func applyHumanReviewReason(res *agentsessionv1.AgentSessionResult, log logr.Logger, r *katypes.InvestigationResult) {
	if !r.HumanReviewNeeded {
		return
	}
	reason := r.HumanReviewReason
	// Interactive operator escalation is an explicit user decision and must
	// take precedence over a stale compatibility reason retained from an
	// earlier investigation phase.
	if r.Reason == "operator_escalation" {
		reason = r.Reason
	}
	if reason == "" {
		reason = r.Reason
	}
	mapped, isDefault := mapHumanReviewReason(reason)
	if isDefault && reason != "" {
		log.Info("unrecognized human review reason, falling back to investigation_inconclusive",
			"original_reason", reason)
	}
	res.HumanReviewReason = mapped
}

var exactHumanReviewReasons = map[string]string{
	"rca_incomplete":                           "rca_incomplete",
	"investigation_inconclusive":               "investigation_inconclusive",
	"workflow_not_found":                       "workflow_not_found",
	"no_matching_workflows":                    "no_matching_workflows",
	"image_mismatch":                           "image_mismatch",
	humanReviewReasonParameterValidationFailed: humanReviewReasonParameterValidationFailed,
	"low_confidence":                           "low_confidence",
	"llm_parsing_error":                        "llm_parsing_error",
	"workflow_discovery_timeout":               "workflow_discovery_timeout",
	"alignment_check_failed":                   "alignment_check_failed",
	"operator_escalation":                      "operator_escalation",
	"decision_expired":                         "decision_expired",
}

func mapHumanReviewReason(reason string) (string, bool) {
	if mapped, ok := exactHumanReviewReasons[reason]; ok {
		return mapped, false
	}
	return mapHumanReviewReasonHeuristic(reason)
}

func mapHumanReviewReasonHeuristic(reason string) (string, bool) {
	switch {
	case strings.Contains(reason, "exhausted during RCA"):
		return "rca_incomplete", false
	case strings.Contains(reason, "exhausted during workflow selection"):
		return "investigation_inconclusive", false
	case strings.Contains(reason, "not found") && strings.Contains(reason, "catalog"):
		return "workflow_not_found", false
	case strings.Contains(reason, "no matching"):
		return "no_matching_workflows", false
	case strings.Contains(reason, "mismatch") || strings.Contains(reason, "image"):
		return "image_mismatch", false
	case strings.Contains(reason, "parameter") || strings.Contains(reason, "validation"):
		return humanReviewReasonParameterValidationFailed, false
	case strings.Contains(reason, "confidence"):
		return "low_confidence", false
	case strings.Contains(reason, "parse") || strings.Contains(reason, "parsing"):
		return "llm_parsing_error", false
	default:
		return "investigation_inconclusive", true
	}
}

func buildAlternativeWorkflows(r *katypes.InvestigationResult) []agentsessionv1.AgentSessionAlternativeWorkflow {
	alts := make([]agentsessionv1.AgentSessionAlternativeWorkflow, 0, len(r.AlternativeWorkflows))
	for _, aw := range r.AlternativeWorkflows {
		alts = append(alts, agentsessionv1.AgentSessionAlternativeWorkflow{
			WorkflowID:      aw.WorkflowID,
			ExecutionBundle: aw.ExecutionBundle,
			Confidence:      aw.Confidence,
			Rationale:       aw.Rationale,
		})
	}
	return alts
}

func buildValidationAttempts(r *katypes.InvestigationResult) []agentsessionv1.AgentSessionValidationAttempt {
	attempts := make([]agentsessionv1.AgentSessionValidationAttempt, 0, len(r.ValidationAttemptsHistory))
	for _, va := range r.ValidationAttemptsHistory {
		attempts = append(attempts, agentsessionv1.AgentSessionValidationAttempt{
			Attempt:    va.Attempt,
			WorkflowID: va.WorkflowID,
			IsValid:    va.IsValid,
			Errors:     va.Errors,
			Timestamp:  va.Timestamp,
		})
	}
	return attempts
}

func buildAlignmentVerdict(r *katypes.InvestigationResult) *agentsessionv1.AgentSessionAlignmentVerdict {
	av := &agentsessionv1.AgentSessionAlignmentVerdict{
		Result:                  r.AlignmentVerdict.Result,
		CircuitBreakerActivated: r.AlignmentVerdict.CircuitBreakerActivated,
		Summary:                 r.AlignmentVerdict.Summary,
		Flagged:                 r.AlignmentVerdict.Flagged,
		Total:                   r.AlignmentVerdict.Total,
	}
	for _, f := range r.AlignmentVerdict.Findings {
		av.Findings = append(av.Findings, agentsessionv1.AgentSessionAlignmentFinding{
			StepIndex:   f.StepIndex,
			StepKind:    f.StepKind,
			Tool:        f.Tool,
			Explanation: f.Explanation,
		})
	}
	return av
}
