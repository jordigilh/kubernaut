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

package agentsession_test

import (
	"encoding/json"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/internal/kubernautagent/agentsession"
	katypes "github.com/jordigilh/kubernaut/pkg/kubernautagent/types"
	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"
)

// UT-AA-KA-2769-001 (#2769 CodeRabbit major, BR-KA-191/AU-3): a failed
// discovery result can retain its WorkflowID (catalog-unavailable,
// self-correction exhaustion — markWorkflowDiscoveryFailed only sets the
// status). The AgentSession mapping boundary must demote that ID to the
// rejected-proposal field so no consumer of status.result.selected_workflow
// can treat an unconfirmed workflow as selected.
var _ = Describe("MapInvestigationResultToAgentSessionResult — failed-selection demotion (#2769)", func() {
	It("UT-AA-KA-2769-001: failed discovery retaining WorkflowID never surfaces as SelectedWorkflow", func() {
		result := &katypes.InvestigationResult{
			RCASummary:              "catalog unavailable mid-selection",
			HumanReviewNeeded:       true,
			HumanReviewReason:       "catalog_unavailable",
			WorkflowID:              "wf-retained-2769",
			WorkflowDiscoveryStatus: sharedtypes.WorkflowDiscoveryStatusFailed,
		}

		mapped := agentsession.MapInvestigationResultToAgentSessionResult(logr.Discard(), result, "incident-2769-001")

		Expect(mapped.SelectedWorkflow).To(BeNil(),
			"a failed discovery result must not produce SelectedWorkflow")
		// #2771 (CodeRabbit): the failure status must outrank the retained
		// WorkflowID in the typed-outcome fallback — the demotion must not
		// leave a stale workflow_selected behind.
		Expect(mapped.TerminalOutcome).To(Equal(sharedtypes.TerminalOutcomeWorkflowDiscoveryFailed))
		Expect(mapped.WorkflowDiscoveryStatus).To(Equal(sharedtypes.WorkflowDiscoveryStatusFailed))
		Expect(mapped.NeedsHumanReview).To(BeTrue())
		Expect(mapped.SelectionAssessment).NotTo(BeNil(),
			"the rejected proposal is preserved for operator/audit context")
		var assessment map[string]interface{}
		Expect(json.Unmarshal(mapped.SelectionAssessment.Raw, &assessment)).To(Succeed())
		Expect(assessment["proposed_workflow_id"]).To(Equal("wf-retained-2769"))
	})

	It("UT-AA-KA-2769-002: a genuinely selected workflow still maps to SelectedWorkflow (regression guard)", func() {
		result := &katypes.InvestigationResult{
			RCASummary:              "OOM fixed by memory bump",
			WorkflowID:              "wf-selected-2769",
			WorkflowDiscoveryStatus: sharedtypes.WorkflowDiscoveryStatusCompletedSelected,
		}

		mapped := agentsession.MapInvestigationResultToAgentSessionResult(logr.Discard(), result, "incident-2769-002")

		Expect(mapped.SelectedWorkflow).NotTo(BeNil())
		Expect(mapped.SelectedWorkflow.WorkflowID).To(Equal("wf-selected-2769"))
		Expect(mapped.TerminalOutcome).To(Equal(sharedtypes.TerminalOutcomeWorkflowSelected),
			"a completed_selected result keeps the workflow_selected outcome (regression guard)")
	})

	// UT-AA-KA-2746-001 (#2746 review r4 finding 1, BR-WORKFLOW-004/SI-10):
	// the demotion must cover every non-completed status, not only the
	// failed/skipped pair. A stored-RCA short-circuit can surface a prior
	// cycle's keep-workflow selection with status not_started; presenting it
	// as SelectedWorkflow on the AgentSession CRD would contradict the demoted
	// discover_workflows wire response for the same result.
	It("UT-AA-KA-2746-001: a retained keep-workflow selection under a non-completed status never surfaces as SelectedWorkflow", func() {
		result := &katypes.InvestigationResult{
			RCASummary:              "stored RCA short-circuited Phase 3",
			HumanReviewNeeded:       true,
			HumanReviewReason:       katypes.HumanReviewReasonRCAIncomplete,
			WorkflowID:              "wf-stale-2746",
			WorkflowDiscoveryStatus: sharedtypes.WorkflowDiscoveryStatusNotStarted,
		}

		mapped := agentsession.MapInvestigationResultToAgentSessionResult(logr.Discard(), result, "incident-2746-001")

		Expect(mapped.SelectedWorkflow).To(BeNil(),
			"an unconfirmed stored selection must not produce SelectedWorkflow on the CRD boundary")
		Expect(mapped.TerminalOutcome).To(Equal(sharedtypes.TerminalOutcomeRCAIncomplete),
			"#2746 CodeRabbit: a demoted selection must not keep workflow_selected — AA would surface an inconsistent investigation_inconclusive")
		Expect(mapped.SelectionAssessment).NotTo(BeNil(),
			"the stale proposal is preserved as the rejected-proposal assessment for audit context")
		var assessment map[string]interface{}
		Expect(json.Unmarshal(mapped.SelectionAssessment.Raw, &assessment)).To(Succeed())
		Expect(assessment["proposed_workflow_id"]).To(Equal("wf-stale-2746"))
	})

	It("UT-AA-KA-2746-002: an empty-status retained selection still maps to SelectedWorkflow (legacy fallback regression guard)", func() {
		result := &katypes.InvestigationResult{
			RCASummary: "legacy stored selection predating the typed-status gate",
			WorkflowID: "wf-legacy-2746",
		}

		mapped := agentsession.MapInvestigationResultToAgentSessionResult(logr.Discard(), result, "incident-2746-002")

		Expect(mapped.SelectedWorkflow).NotTo(BeNil(),
			"applyTypedOutcomeFallback normalizes an empty status with a retained WorkflowID to completed_selected")
		Expect(mapped.SelectedWorkflow.WorkflowID).To(Equal("wf-legacy-2746"))
	})

	// UT-AA-KA-2746-003 (#2746 plan-review finding 1, BR-WORKFLOW-004/AU-3):
	// markWorkflowDiscoveryStarted (#2745 keep-workflow) can leave a
	// string-VALID workflow_selected outcome on a started result whose
	// WorkflowID is then demoted at this boundary. The CRD must not report
	// workflow_selected with no SelectedWorkflow.
	It("UT-AA-KA-2746-003: a valid workflow_selected outcome under a non-completed status is reclassified when demoted", func() {
		result := &katypes.InvestigationResult{
			RCASummary:              "stored keep-workflow selection mid-flight when the session completed",
			WorkflowID:              "wf-stale-2746",
			WorkflowDiscoveryStatus: sharedtypes.WorkflowDiscoveryStatusStarted,
			TerminalOutcome:         sharedtypes.TerminalOutcomeWorkflowSelected,
		}

		mapped := agentsession.MapInvestigationResultToAgentSessionResult(logr.Discard(), result, "incident-2746-003")

		Expect(mapped.SelectedWorkflow).To(BeNil(),
			"a started (unconfirmed) retained selection must not produce SelectedWorkflow")
		Expect(mapped.TerminalOutcome).To(Equal(sharedtypes.TerminalOutcomeRCAIncomplete),
			"the demotion must reclassify the stale workflow_selected — the CRD cannot report a selected workflow that is not present")
		Expect(mapped.SelectionAssessment).NotTo(BeNil())
		var assessment map[string]interface{}
		Expect(json.Unmarshal(mapped.SelectionAssessment.Raw, &assessment)).To(Succeed())
		Expect(assessment["proposed_workflow_id"]).To(Equal("wf-stale-2746"))
	})

	// UT-AA-KA-2746-004 (#2746 implementation-review finding 3): the
	// DD-KA-2496 repeat-justification guard clears the selection BEFORE
	// demoteFailedSelection runs — a string-valid workflow_selected on that
	// path must be reclassified too, or the CRD reports a selected workflow
	// that is not present.
	It("UT-AA-KA-2746-004: a workflow_selected outcome is reclassified when the repeat-justification guard clears the selection", func() {
		required := true
		result := &katypes.InvestigationResult{
			RCASummary:                  "repeat selection with unsafe justification",
			WorkflowID:                  "wf-repeat-2746",
			WorkflowDiscoveryStatus:     sharedtypes.WorkflowDiscoveryStatusCompletedSelected,
			TerminalOutcome:             sharedtypes.TerminalOutcomeWorkflowSelected,
			RepeatJustificationRequired: &required,
			RepeatJustification:         &sharedtypes.RepeatJustification{EvidenceBasis: "", PriorOutcomeRelevance: "", ExpectedMechanism: ""},
		}

		mapped := agentsession.MapInvestigationResultToAgentSessionResult(logr.Discard(), result, "incident-2746-004")

		Expect(mapped.SelectedWorkflow).To(BeNil(),
			"the guard demotes the unsafe repeat selection to a rejected proposal")
		Expect(mapped.TerminalOutcome).To(Equal(sharedtypes.TerminalOutcomeRCAIncomplete),
			"the guard's selection clear must also reclassify workflow_selected")
		Expect(mapped.NeedsHumanReview).To(BeTrue())
	})
})
