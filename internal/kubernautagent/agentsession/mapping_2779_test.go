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
	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/internal/kubernautagent/agentsession"
	katypes "github.com/jordigilh/kubernaut/pkg/kubernautagent/types"
	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"
)

// UT-AA-KA-2779-001 (#2779 review finding 3, AU-3): the watchdog's typed
// workflow_discovery_timeout reason must survive the AgentSession result
// mapping verbatim — the heuristic fallback would launder it to
// investigation_inconclusive, losing the diagnosable cause on the artifact
// auditors correlate on.
var _ = Describe("MapInvestigationResultToAgentSessionResult — watchdog timeout reason (#2779)", func() {
	It("UT-AA-KA-2779-001: workflow_discovery_timeout maps verbatim, not laundered to investigation_inconclusive", func() {
		result := &katypes.InvestigationResult{
			RCASummary:              "workflow discovery did not complete within the discover-level deadline",
			HumanReviewNeeded:       true,
			HumanReviewReason:       "workflow_discovery_timeout",
			TerminalOutcome:         sharedtypes.TerminalOutcomeWorkflowDiscoveryFailed,
			WorkflowDiscoveryStatus: sharedtypes.WorkflowDiscoveryStatusFailed,
		}

		mapped := agentsession.MapInvestigationResultToAgentSessionResult(logr.Discard(), result, "incident-2779-001")

		Expect(mapped.HumanReviewReason).To(Equal("workflow_discovery_timeout"),
			"AU-3: the typed timeout cause must survive the CRD projection verbatim")
		Expect(mapped.NeedsHumanReview).To(BeTrue())
		Expect(mapped.TerminalOutcome).To(Equal(sharedtypes.TerminalOutcomeWorkflowDiscoveryFailed))
	})
})
