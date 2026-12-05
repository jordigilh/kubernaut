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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	katypes "github.com/jordigilh/kubernaut/pkg/kubernautagent/types"
	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"
)

// UT-KA-2769-008 (#2769 final adversarial review, BR-KA-191/AU-3):
// LiveSelectionFromResult feeds the discover_workflows wire response, the
// session RCA event payload, and the validation audit event. A failed
// discovery result can retain WorkflowID+WorkflowName (Validate sets the
// name before parameter validation fails; the outer ExhaustedResult path
// marks the status without clearing the fields) — the projection must
// demote it to the rejected-proposal assessment, never SelectedWorkflow.
var _ = Describe("LiveSelectionFromResult — failed-selection demotion (#2769)", func() {
	It("UT-KA-2769-008: a failed result retaining WorkflowID+WorkflowName projects to the proposal assessment", func() {
		result := &katypes.InvestigationResult{
			WorkflowID:              "wf-retained-2769",
			WorkflowName:            "oomkill-increase-memory-v1",
			WorkflowDiscoveryStatus: sharedtypes.WorkflowDiscoveryStatusFailed,
			HumanReviewNeeded:       true,
			HumanReviewReason:       "llm_parsing_error",
		}

		live := katypes.LiveSelectionFromResult(result)

		Expect(live.SelectedWorkflow).To(BeNil(),
			"a failed discovery result must not surface as a live selected workflow")
		Expect(live.SelectionAssessment).NotTo(BeNil(),
			"the rejected proposal is preserved for the console and audit payloads")
		Expect(live.SelectionAssessment.ProposedWorkflowID).To(Equal("wf-retained-2769"))

		By("the caller's result object is not mutated (projection-local copy)")
		Expect(result.WorkflowID).To(Equal("wf-retained-2769"))
	})

	It("UT-KA-2769-009: a genuinely selected workflow still projects as selected (regression guard)", func() {
		result := &katypes.InvestigationResult{
			WorkflowID:              "wf-selected-2769",
			WorkflowName:            "oomkill-increase-memory-v1",
			WorkflowDiscoveryStatus: sharedtypes.WorkflowDiscoveryStatusCompletedSelected,
		}

		live := katypes.LiveSelectionFromResult(result)

		Expect(live.SelectedWorkflow).NotTo(BeNil())
		Expect(live.SelectedWorkflow.WorkflowID).To(Equal("wf-selected-2769"))
	})
})
