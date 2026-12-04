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

package tools_test

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	mcpinternal "github.com/jordigilh/kubernaut/internal/kubernautagent/mcp"
	mcptools "github.com/jordigilh/kubernaut/internal/kubernautagent/mcp/tools"
	katypes "github.com/jordigilh/kubernaut/pkg/kubernautagent/types"
	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"
)

// IT-KA-2769-003 (#2769, BR-INTERACTIVE-010, AU-2/AU-3): an interactive
// discover_workflows that concludes in a typed FAILURE or human-review state
// must terminate the interactive session exactly like the #2013
// no_matching_workflows auto-close — session_ended before HTTP completion
// (#1438 ordering), lease released. Today only no_matching_workflows
// auto-closes; every other terminal discovery failure leaves the session
// active until the blunt inactivity timeout, which is the zombie the console
// lane observed as an unchanging "Decision pending".
var _ = Describe("#2769: failed interactive discovery terminates the session (BR-INTERACTIVE-010)", func() {

	Describe("IT-KA-2769-003: workflow discovery failed auto-closes with #1438 ordering", func() {
		It("emits session_ended before completing and releases the lease for a typed discovery failure", func() {
			order := &orderRecorder{}
			completer := &orderedHTTPCompleter{foundID: "http-sess-2769-003", found: true, order: order}
			autoMgr := &mockAutoMgrDW2013{
				rcaResult: &katypes.InvestigationResult{RCASummary: "OOM crash"},
				order:     order,
			}
			sessionMgr := &mockSessionManager{
				isActive: true,
				getDriverResult: &mcpinternal.InteractiveSession{
					SessionID:  "sess-2769-003",
					ActingUser: mcpinternal.UserInfo{Username: "alice"},
				},
			}
			runner := &mockInvestigatorRunner{
				workflowDiscoveryResult: &katypes.InvestigationResult{
					RCASummary:        "OOM crash",
					HumanReviewNeeded: true,
					HumanReviewReason: "llm_parsing_error",
					Reason:            "self-correction exhausted after 3 attempts",
					WorkflowDiscoveryStatus: sharedtypes.WorkflowDiscoveryStatusFailed,
				},
			}
			recon := &mockContextReconstructor{}

			tool := mcptools.NewInvestigateTool(sessionMgr, runner, recon, autoMgr,
				mcptools.WithHTTPCompleter(completer),
				mcptools.WithWorkflowCatalog(&mockWorkflowCatalog{}),
			)

			output, err := tool.Handle(context.Background(), mcptools.InvestigateInput{
				RRID:   "rr-2769-003",
				Action: mcptools.ActionDiscoverWorkflows,
			}, mcpinternal.UserInfo{Username: "alice"})
			Expect(err).NotTo(HaveOccurred())
			Expect(output.Status).To(Equal("workflows_discovered"),
				"the discovery response body is unchanged; auto-close is a side effect")

			Eventually(func(g Gomega) {
				calls := autoMgr.getEmitCalls()
				g.Expect(calls).To(HaveLen(1))
				g.Expect(calls[0].RRID).To(Equal("rr-2769-003"))
				g.Expect(calls[0].Reason).To(Equal("workflow_discovery_failed"))
			}).WithTimeout(2 * time.Second).WithPolling(50 * time.Millisecond).Should(Succeed())

			Eventually(func(g Gomega) {
				id, result := completer.getCompleted()
				g.Expect(id).To(Equal("http-sess-2769-003"))
				g.Expect(result).NotTo(BeNil())
			}).WithTimeout(2 * time.Second).WithPolling(50 * time.Millisecond).Should(Succeed())

			Eventually(func(g Gomega) {
				id, reason := sessionMgr.getReleased()
				g.Expect(id).To(Equal("sess-2769-003"))
				g.Expect(reason).To(Equal("workflow_discovery_failed"))
			}).WithTimeout(2 * time.Second).WithPolling(50 * time.Millisecond).Should(Succeed())

			Expect(order.snapshot()).To(Equal([]string{"emit_session_ended", "complete_user_driving"}),
				"#1438: session_ended must be emitted BEFORE the HTTP session completes so "+
					"EventLogBridge can forward it to AF before the channel closes")
		})
	})

	Describe("IT-KA-2769-004: a legitimate recommendation still does not auto-close (regression guard)", func() {
		It("keeps the session active when discovery recommends a workflow", func() {
			autoMgr := &mockAutoMgrDW2013{
				rcaResult: &katypes.InvestigationResult{RCASummary: "OOM crash"},
			}
			completer := &orderedHTTPCompleter{foundID: "http-sess-2769-004", found: true}
			sessionMgr := &mockSessionManager{
				isActive: true,
				getDriverResult: &mcpinternal.InteractiveSession{
					SessionID:  "sess-2769-004",
					ActingUser: mcpinternal.UserInfo{Username: "alice"},
				},
			}
			runner := &mockInvestigatorRunner{
				workflowDiscoveryResult: &katypes.InvestigationResult{
					RCASummary:  "OOM crash",
					WorkflowID: "wf-recommended-2769",
					Confidence: 0.9,
				},
			}
			recon := &mockContextReconstructor{}

			tool := mcptools.NewInvestigateTool(sessionMgr, runner, recon, autoMgr,
				mcptools.WithHTTPCompleter(completer),
				mcptools.WithWorkflowCatalog(&mockWorkflowCatalog{
					workflow: &mcptools.CatalogWorkflow{WorkflowID: "wf-recommended-2769", WorkflowName: "Mock Workflow"},
				}),
			)

			_, err := tool.Handle(context.Background(), mcptools.InvestigateInput{
				RRID:   "rr-2769-004",
				Action: mcptools.ActionDiscoverWorkflows,
			}, mcpinternal.UserInfo{Username: "alice"})
			Expect(err).NotTo(HaveOccurred())

			Consistently(func(g Gomega) {
				g.Expect(autoMgr.getEmitCalls()).To(BeEmpty(),
					"a legitimate recommendation must not trigger the failure auto-close")
				id, _ := sessionMgr.getReleased()
				g.Expect(id).To(BeEmpty(), "session must remain active for the user to select a workflow")
			}).WithTimeout(300 * time.Millisecond).WithPolling(50 * time.Millisecond).Should(Succeed())
		})
	})
})
