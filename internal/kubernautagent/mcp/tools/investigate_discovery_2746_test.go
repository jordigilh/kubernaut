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

// #2746 facet 1: a bridge-driven discover_workflows that reuses a stored RCA
// can short-circuit Phase 3 WITHOUT a fresh catalog query: the authoritative
// human-review route returns the stored result unchanged (which can retain a
// prior cycle's WorkflowID, #2745 keep-workflow semantics), and the target
// API-version validation gate's exhaustion exit types the result rca_incomplete
// with the workflow fields cleared. Neither is completed_selected, so neither
// may re-present the previous cycle's recommendation as this run's discovery:
// the select gate (v1.5 strict gating, BR-WORKFLOW-004, SI-10) reads
// DiscoveryResult, and a stale Recommended restricts selection to the stale
// workflow_id (invalid_workflow for everything else).
var _ = Describe("#2746: stored-RCA discovery does not present stale recommendations (BR-WORKFLOW-004, BR-INTERACTIVE-010)", func() {

	Describe("UT-KA-DW-018: extractDiscoveryResult gates Recommended on a completed selection", func() {
		DescribeTable("a discovery result whose status is not completed_selected must not present a recommendation",
			func(status sharedtypes.WorkflowDiscoveryStatus) {
				result := &katypes.InvestigationResult{
					RCASummary:              "stored RCA from a previous cycle",
					WorkflowID:              "wf-stale-2746",
					WorkflowDiscoveryStatus: status,
				}

				dr := mcptools.ExtractDiscoveryResult(result)
				Expect(dr).NotTo(BeNil(), "the discovery envelope must exist for the response contract")
				Expect(dr.Recommended).To(BeNil(),
					"a %q discovery result kept its stored WorkflowID; it must not surface as this run's recommendation", status)
				Expect(dr.FullResult.WorkflowID).To(Equal("wf-stale-2746"),
					"#2745: the RCA result itself keeps the workflow; only the presentation gate changes")
			},
			Entry("not_started (markRCAIncomplete short-circuit, #2745 keeps WorkflowID)", sharedtypes.WorkflowDiscoveryStatusNotStarted),
			Entry("started (mid-flight result)", sharedtypes.WorkflowDiscoveryStatusStarted),
			Entry("empty (legacy/stored result predating the typed-status gate)", sharedtypes.WorkflowDiscoveryStatus("")),
			Entry("failed", sharedtypes.WorkflowDiscoveryStatusFailed),
			Entry("skipped_due_to_failure", sharedtypes.WorkflowDiscoveryStatusSkippedDueToFailure),
		)

		It("still presents the recommendation for a completed_selected result (takeover contract, #1425/UT-KA-DW-012)", func() {
			result := &katypes.InvestigationResult{
				WorkflowID:              "wf-fresh-2746",
				WorkflowName:            "fresh workflow",
				WorkflowDiscoveryStatus: sharedtypes.WorkflowDiscoveryStatusCompletedSelected,
			}

			dr := mcptools.ExtractDiscoveryResult(result)
			Expect(dr.Recommended).NotTo(BeNil())
			Expect(dr.Recommended.WorkflowID).To(Equal("wf-fresh-2746"))
			Expect(dr.SelectedWorkflow).NotTo(BeNil(),
				"a confirmed selection projects SelectedWorkflow (live selection contract)")
			Expect(dr.SelectedWorkflow.WorkflowID).To(Equal("wf-fresh-2746"))
		})

		It("demotes a stale stored selection to the proposed-workflow assessment (review r3 finding 1)", func() {
			result := &katypes.InvestigationResult{
				WorkflowID:              "wf-stale-2746",
				WorkflowName:            "stale workflow",
				WorkflowDiscoveryStatus: sharedtypes.WorkflowDiscoveryStatusNotStarted,
			}

			dr := mcptools.ExtractDiscoveryResult(result)
			Expect(dr.Recommended).To(BeNil())
			Expect(dr.SelectedWorkflow).To(BeNil(),
				"the live selection context must not contradict the null Recommended with a stale selected_workflow")
			Expect(dr.SelectionAssessment).NotTo(BeNil(),
				"#2769 demotion contract: an unconfirmed retained workflow projects as a rejected proposal")
			Expect(dr.SelectionAssessment.ProposedWorkflowID).To(Equal("wf-stale-2746"))
		})

		It("still presents alternatives that survived a failed discovery (#2769 presentation contract)", func() {
			result := &katypes.InvestigationResult{
				WorkflowDiscoveryStatus: sharedtypes.WorkflowDiscoveryStatusFailed,
				AlternativeWorkflows: []katypes.AlternativeWorkflow{
					{WorkflowID: "wf-alt-2746"},
				},
			}

			dr := mcptools.ExtractDiscoveryResult(result)
			Expect(dr.Recommended).To(BeNil())
			Expect(dr.Alternatives).To(HaveLen(1),
				"alternatives surviving a failure remain presented so operators can compare")
		})
	})

	Describe("UT-KA-DW-018: discover_workflows handler stores a presentation-gated DiscoveryResult", func() {
		It("keeps the stored RCA workflow but presents no recommendation for a human-review short-circuit", func() {
			autoMgr := &mockAutoMgrDW2013{
				rcaResult: &katypes.InvestigationResult{RCASummary: "stored RCA"},
			}
			sess := &mcpinternal.InteractiveSession{
				SessionID:  "sess-2746-018",
				ActingUser: mcpinternal.UserInfo{Username: "alice"},
			}
			sessionMgr := &mockSessionManager{isActive: true, getDriverResult: sess}
			// Ground-truth shape (traced, review r1 finding 2): the
			// authoritative human-review short-circuit in
			// RunWorkflowDiscoveryFromRCA (investigator_discovery.go:68-74)
			// returns the STORED result unchanged — a prior cycle's result can
			// still carry its WorkflowID under #2745 keep-workflow semantics
			// while its typed status is not completed_selected. Re-presenting
			// that WorkflowID as this run's recommendation is exactly the
			// #2746 stale-cached-RCA defect.
			runner := &mockInvestigatorRunner{
				workflowDiscoveryResult: &katypes.InvestigationResult{
					RCASummary:              "stored RCA",
					WorkflowID:              "wf-stale-2746",
					HumanReviewNeeded:       true,
					HumanReviewReason:       katypes.HumanReviewReasonRCAIncomplete,
					WorkflowDiscoveryStatus: sharedtypes.WorkflowDiscoveryStatusNotStarted,
				},
			}

			tool := mcptools.NewInvestigateTool(sessionMgr, runner, &mockContextReconstructor{}, autoMgr,
				mcptools.WithWorkflowCatalog(&mockWorkflowCatalog{}))

			output, err := tool.Handle(context.Background(), mcptools.InvestigateInput{
				RRID:   "rr-2746-018",
				Action: mcptools.ActionDiscoverWorkflows,
			}, mcpinternal.UserInfo{Username: "alice"})

			Expect(err).NotTo(HaveOccurred())
			Expect(output.Status).To(Equal("workflows_discovered"))
			Expect(sess.RCAResult.WorkflowID).To(Equal("wf-stale-2746"),
				"the stored RCA keeps its workflow selection")
			Expect(sess.DiscoveryResult).NotTo(BeNil())
			Expect(sess.DiscoveryResult.Recommended).To(BeNil(),
				"the stale stored recommendation must not satisfy the select gate")
		})
	})

	Describe("IT-KA-2746-001: rca_incomplete discovery terminal-closes the session (BR-INTERACTIVE-010, AU-2/AU-3)", func() {
		It("emits session_ended with the typed reason before HTTP completion and persists no pending decision", func() {
			order := &orderRecorder{}
			completer := &orderedHTTPCompleter{foundID: "http-sess-2746-001", found: true, order: order}
			autoMgr := &mockAutoMgrDW2013{
				rcaResult: &katypes.InvestigationResult{RCASummary: "stored RCA"},
				order:     order,
			}
			sess := &mcpinternal.InteractiveSession{
				SessionID:  "sess-2746-001",
				ActingUser: mcpinternal.UserInfo{Username: "alice"},
			}
			sessionMgr := &mockSessionManager{isActive: true, getDriverResult: sess}
			// Ground-truth shape (traced, review r1 finding 1/2): the
			// pre-selection API-version validation gate's exhaustion exit
			// (apiVersionGateExhaustion -> markRCAIncomplete) clears the
			// workflow fields, types the result not_started with
			// TerminalOutcome rca_incomplete, and requests human review with
			// reason rca_incomplete. Nothing is selectable and the close must
			// fire despite HumanReviewNeeded (a human-review decision with
			// nothing selectable has no selection to present).
			runner := &mockInvestigatorRunner{
				workflowDiscoveryResult: &katypes.InvestigationResult{
					RCASummary:              "stored RCA target failed verification",
					HumanReviewNeeded:       true,
					HumanReviewReason:       katypes.HumanReviewReasonRCAIncomplete,
					WorkflowDiscoveryStatus: sharedtypes.WorkflowDiscoveryStatusNotStarted,
					TerminalOutcome:         sharedtypes.TerminalOutcomeRCAIncomplete,
				},
			}

			tool := mcptools.NewInvestigateTool(sessionMgr, runner, &mockContextReconstructor{}, autoMgr,
				mcptools.WithHTTPCompleter(completer),
				mcptools.WithWorkflowCatalog(&mockWorkflowCatalog{}))

			output, err := tool.Handle(context.Background(), mcptools.InvestigateInput{
				RRID:   "rr-2746-001",
				Action: mcptools.ActionDiscoverWorkflows,
			}, mcpinternal.UserInfo{Username: "alice"})
			Expect(err).NotTo(HaveOccurred())
			Expect(output.Status).To(Equal("workflows_discovered"))

			Eventually(func(g Gomega) {
				calls := autoMgr.getEmitCalls()
				g.Expect(calls).To(HaveLen(1))
				g.Expect(calls[0].RRID).To(Equal("rr-2746-001"))
				g.Expect(calls[0].Reason).To(Equal("workflow_discovery_rca_incomplete"),
					"AU-3: the terminal close reason must carry the typed rca_incomplete taxonomy")
			}).WithTimeout(2 * time.Second).WithPolling(50 * time.Millisecond).Should(Succeed())

			Eventually(func(g Gomega) {
				id, _ := completer.getCompleted()
				g.Expect(id).To(Equal("http-sess-2746-001"))
			}).WithTimeout(2 * time.Second).WithPolling(50 * time.Millisecond).Should(Succeed())

			Eventually(func(g Gomega) {
				id, reason := sessionMgr.getReleased()
				g.Expect(id).To(Equal("sess-2746-001"))
				g.Expect(reason).To(Equal("workflow_discovery_rca_incomplete"))
			}).WithTimeout(2 * time.Second).WithPolling(50 * time.Millisecond).Should(Succeed())

			Expect(order.snapshot()).To(Equal([]string{"emit_session_ended", "complete_user_driving"}),
				"#1438: session_ended must be emitted BEFORE the HTTP session completes")
			_, _, pendingCalls := completer.getPending()
			Expect(pendingCalls).To(Equal(0),
				"a terminal close must not leave a pending-decision preview behind")
		})
	})

	Describe("IT-KA-2746-002: every nothing-presentable rca_incomplete shape terminal-closes (review r2 finding 1)", func() {
		DescribeTable("closes with the typed reason regardless of the status the short-circuit left behind",
			func(discoveryResult *katypes.InvestigationResult) {
				order := &orderRecorder{}
				completer := &orderedHTTPCompleter{foundID: "http-sess-2746-002", found: true, order: order}
				autoMgr := &mockAutoMgrDW2013{
					rcaResult: &katypes.InvestigationResult{RCASummary: "stored RCA"},
					order:     order,
				}
				sess := &mcpinternal.InteractiveSession{
					SessionID:  "sess-2746-002",
					ActingUser: mcpinternal.UserInfo{Username: "alice"},
				}
				sessionMgr := &mockSessionManager{isActive: true, getDriverResult: sess}
				runner := &mockInvestigatorRunner{workflowDiscoveryResult: discoveryResult}

				tool := mcptools.NewInvestigateTool(sessionMgr, runner, &mockContextReconstructor{}, autoMgr,
					mcptools.WithHTTPCompleter(completer),
					mcptools.WithWorkflowCatalog(&mockWorkflowCatalog{}))

				output, err := tool.Handle(context.Background(), mcptools.InvestigateInput{
					RRID:   "rr-2746-002",
					Action: mcptools.ActionDiscoverWorkflows,
				}, mcpinternal.UserInfo{Username: "alice"})
				Expect(err).NotTo(HaveOccurred())
				Expect(output.Status).To(Equal("workflows_discovered"))

				Eventually(func(g Gomega) {
					calls := autoMgr.getEmitCalls()
					g.Expect(calls).To(HaveLen(1))
					g.Expect(calls[0].Reason).To(Equal("workflow_discovery_rca_incomplete"),
						"the close predicate must match the presentation predicate, not the raw WorkflowID")
				}).WithTimeout(2 * time.Second).WithPolling(50 * time.Millisecond).Should(Succeed())
			},
			Entry("post-selection revalidate exhaustion keeps completed_selected while clearing the workflow fields",
				&katypes.InvestigationResult{
					RCASummary:              "target failed post-selection revalidation",
					HumanReviewNeeded:       true,
					HumanReviewReason:       katypes.HumanReviewReasonRCAIncomplete,
					WorkflowDiscoveryStatus: sharedtypes.WorkflowDiscoveryStatusCompletedSelected,
				}),
			Entry("authoritative human-review stored result retains a stale WorkflowID without completed_selected",
				&katypes.InvestigationResult{
					RCASummary:              "stored RCA",
					WorkflowID:              "wf-stale-2746",
					HumanReviewNeeded:       true,
					HumanReviewReason:       katypes.HumanReviewReasonRCAIncomplete,
					WorkflowDiscoveryStatus: sharedtypes.WorkflowDiscoveryStatusNotStarted,
				}),
		)

		It("keeps the session alive for a presentable takeover selection (negative control)", func() {
			autoMgr := &mockAutoMgrDW2013{
				rcaResult: &katypes.InvestigationResult{RCASummary: "stored RCA"},
			}
			sess := &mcpinternal.InteractiveSession{
				SessionID:  "sess-2746-002-neg",
				ActingUser: mcpinternal.UserInfo{Username: "alice"},
			}
			sessionMgr := &mockSessionManager{isActive: true, getDriverResult: sess}
			runner := &mockInvestigatorRunner{
				workflowDiscoveryResult: &katypes.InvestigationResult{
					RCASummary:              "stored RCA",
					WorkflowID:              "wf-fresh-2746",
					WorkflowDiscoveryStatus: sharedtypes.WorkflowDiscoveryStatusCompletedSelected,
				},
			}

			tool := mcptools.NewInvestigateTool(sessionMgr, runner, &mockContextReconstructor{}, autoMgr,
				mcptools.WithWorkflowCatalog(&mockWorkflowCatalog{}))

			output, err := tool.Handle(context.Background(), mcptools.InvestigateInput{
				RRID:   "rr-2746-002-neg",
				Action: mcptools.ActionDiscoverWorkflows,
			}, mcpinternal.UserInfo{Username: "alice"})
			Expect(err).NotTo(HaveOccurred())
			Expect(output.Status).To(Equal("workflows_discovered"))
			Expect(sess.DiscoveryResult.Recommended).NotTo(BeNil(),
				"a completed_selected selection still presents (#1425 takeover contract)")
			Consistently(func() int {
				return len(autoMgr.getEmitCalls())
			}, 300*time.Millisecond, 50*time.Millisecond).Should(Equal(0),
				"a presentable selection must not terminal-close the session")
		})
	})

	Describe("IT-KA-2746-003: pending-decision preview strips a stale selection (review r2 finding 2)", func() {
		It("stores no executable workflow identity for a non-completed retained WorkflowID", func() {
			completer := &orderedHTTPCompleter{foundID: "http-sess-2746-003", found: true}
			autoMgr := &mockAutoMgrDW2013{
				rcaResult: &katypes.InvestigationResult{RCASummary: "stored RCA"},
			}
			sess := &mcpinternal.InteractiveSession{
				SessionID:  "sess-2746-003",
				ActingUser: mcpinternal.UserInfo{Username: "alice"},
			}
			sessionMgr := &mockSessionManager{isActive: true, getDriverResult: sess}
			// Legacy stored shape: retained WorkflowID, no typed status, no
			// human-review taxonomy — nothing terminal-closes it, so the
			// pending-decision preview is the inactivity-timeout fallback.
			runner := &mockInvestigatorRunner{
				workflowDiscoveryResult: &katypes.InvestigationResult{
					RCASummary:      "stored RCA",
					WorkflowID:      "wf-stale-2746",
					WorkflowName:    "stale workflow",
					ExecutionBundle: "registry/stale@sha256:deadbeef",
					Parameters:      map[string]interface{}{"KEY": "val"},
				},
			}

			tool := mcptools.NewInvestigateTool(sessionMgr, runner, &mockContextReconstructor{}, autoMgr,
				mcptools.WithHTTPCompleter(completer),
				mcptools.WithWorkflowCatalog(&mockWorkflowCatalog{}))

			output, err := tool.Handle(context.Background(), mcptools.InvestigateInput{
				RRID:   "rr-2746-003",
				Action: mcptools.ActionDiscoverWorkflows,
			}, mcpinternal.UserInfo{Username: "alice"})
			Expect(err).NotTo(HaveOccurred())
			Expect(output.Status).To(Equal("workflows_discovered"))

			Eventually(func(g Gomega) {
				id, preview, calls := completer.getPending()
				g.Expect(calls).To(Equal(1))
				g.Expect(id).To(Equal("http-sess-2746-003"))
				g.Expect(preview.RCASummary).To(Equal("stored RCA"),
					"the RCA summary stays for display")
				g.Expect(preview.WorkflowID).To(BeEmpty(),
					"the stale workflow must not leak into the timeout-finalized RR")
				g.Expect(preview.ExecutionBundle).To(BeEmpty())
				g.Expect(preview.Parameters).To(BeNil())
				g.Expect(preview.HumanReviewReason).To(Equal(katypes.HumanReviewReasonDecisionExpired))
			}).WithTimeout(2 * time.Second).WithPolling(50 * time.Millisecond).Should(Succeed())
		})
	})
})
