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

// #2817 session-join replay (design pivot, approved 2026-12-10): a new
// conversation joining an already-active interactive session on a
// decision-pending RR takes the session_replay handback — KA's own
// same-user reconnect action — instead of the "No investigation content is
// available" fallback observed in the console fleet lane (RCA 2026-12-08,
// lane 48086973580).
//
// Business requirements: BR-INTERACTIVE-010 (same-user reconnection is the
// allowed case; the console's fresh-conversation join IS that case),
// BR-AUDIT-005 (AU-3: the replay route never fabricates content — it hands
// back the live session), BR-INTERACTIVE-004 (different-user joins keep the
// session_active guidance).
//
// Authority: kubernaut#2817; the data-source RCA (retired REST endpoints,
// no AgentSession for interactive sessions) is recorded on the issue and in
// sameUserReconnectResult's doc comment.
//
// FedRAMP: AU-3, AC-6, SI-10. SOC2: CC7.2.

import (
	"context"
	"fmt"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ka"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/launcher"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/tools"
)

const replayTestRRID = "rr-replay-2817-001"

func replayRR() *remediationv1.RemediationRequest {
	return &remediationv1.RemediationRequest{
		ObjectMeta: objMeta("kubernaut-system", replayTestRRID),
		Spec: remediationv1.RemediationRequestSpec{
			SignalName: "KubePodCrashLooping",
			ClusterID:  hubClusterID,
			TargetResource: remediationv1.ResourceIdentifier{
				Kind:      "Deployment",
				Name:      "web-replay-2817",
				Namespace: "prod",
			},
		},
		Status: remediationv1.RemediationRequestStatus{},
	}
}

// replayActiveSameDriverMCP mocks KA's status preflight exactly as KA's
// handleStatus behaves for the SAME user: mode=interactive WITH the driver
// name populated. The reconnect action succeeds. StartInvestigation must
// never be reached.
func replayActiveSameDriverMCP(rrID, driver string) *ka.MockMCPClient {
	return &ka.MockMCPClient{
		InvokeActionFn: func(_ context.Context, args ka.InvokeActionArgs) (*ka.InvokeActionResult, error) {
			switch args.Action {
			case statusMetaType:
				return &ka.InvokeActionResult{
					Status:   "status",
					Response: fmt.Sprintf(`{"rr_id":%q,"mode":"interactive","driver":%q}`, rrID, driver),
				}, nil
			case "reconnect":
				return &ka.InvokeActionResult{
					SessionID: "sess-driver-2817",
					Status:    "reconnected",
				}, nil
			}
			Fail("unexpected action for the same-user replay join: " + args.Action)
			return nil, nil
		},
		StartInvestigationFn: func(_ context.Context, _ ka.StartInvestigationArgs) (*ka.StartInvestigationResult, error) {
			Fail("a same-user join handback must not call StartInvestigation")
			return nil, nil
		},
	}
}

// replayOtherDriverMCP mocks status WITHOUT the driver name — KA's
// handleStatus populates driver only for the requesting user, so this is
// the different-user statement. The reconnect action is never legal here.
func replayOtherDriverMCP(rrID string) *ka.MockMCPClient {
	return &ka.MockMCPClient{
		InvokeActionFn: func(_ context.Context, args ka.InvokeActionArgs) (*ka.InvokeActionResult, error) {
			Expect(args.Action).To(Equal("status"), "a different-user join must only probe status")
			return &ka.InvokeActionResult{
				Status:   "status",
				Response: fmt.Sprintf(`{"rr_id":%q,"mode":"interactive"}`, rrID),
			}, nil
		},
		StartInvestigationFn: func(_ context.Context, _ ka.StartInvestigationArgs) (*ka.StartInvestigationResult, error) {
			Fail("a different-user join must be rejected before StartInvestigation")
			return nil, nil
		},
	}
}

func replayCtx() context.Context {
	queue := &bridgeQueue{}
	return launcher.WithEventBridge(
		auth.WithUserIdentity(context.Background(), &auth.UserIdentity{
			Username: "alice",
			Groups:   []string{"sre"},
		}),
		queue, "task-2817-replay", "ctx-2817-replay", nil,
	)
}

// barrierMCP reaches startKAInvestigation's session_active race barrier with a
// KA error naming the given driver, and counts reconnect attempts.
func barrierMCP(rrID, driver string, reconnectOK bool) (*ka.MockMCPClient, *int32) {
	var reconnectCalls int32
	return &ka.MockMCPClient{
		InvokeActionFn: func(_ context.Context, args ka.InvokeActionArgs) (*ka.InvokeActionResult, error) {
			switch args.Action {
			case statusMetaType:
				// Not interactive at preflight time (autonomous mode passes
				// through) so the join reaches the StartInvestigation
				// barrier — that is the path UT-AF-2817-004 exercises.
				return &ka.InvokeActionResult{
					Status:   "status",
					Response: fmt.Sprintf(`{"rr_id":%q,"mode":"autonomous"}`, rrID),
				}, nil
			case "reconnect":
				atomic.AddInt32(&reconnectCalls, 1)
				if reconnectOK {
					return &ka.InvokeActionResult{SessionID: "sess-driver-2817", Status: "reconnected"}, nil
				}
				return nil, fmt.Errorf("not_driving")
			}
			Fail("unexpected action on the barrier path: " + args.Action)
			return nil, nil
		},
		StartInvestigationFn: func(_ context.Context, _ ka.StartInvestigationArgs) (*ka.StartInvestigationResult, error) {
			return nil, fmt.Errorf("kubernaut_investigate start_autonomous: session_active: Investigation is being driven by another user (map[driver:%s])", driver)
		},
	}, &reconnectCalls
}

var _ = Describe("Session-join replay — #2817 [BR-INTERACTIVE-010, BR-AUDIT-005] (AU-3, AC-6, SI-10, CC7.2)", func() {
	It("UT-AF-2817-001: a same-user joining conversation receives the reconnect handback (session_replay), never the empty fallback", func() {
		result, err := tools.HandleInvestigationMCPWithRegistry(
			replayCtx(), &tools.InvestigateConfig{
				MCPClient: replayActiveSameDriverMCP(replayTestRRID, "alice"),
				Client:    newTypedClientForInvestigate(replayRR()),
				Namespace: "kubernaut-system",
			}, tools.InvestigateMCPArgs{RRID: replayTestRRID},
			true, "alice",
		)

		Expect(err).NotTo(HaveOccurred())
		Expect(result.Status).To(Equal("session_replay"),
			"#2817: the same-user join takes the reconnection handback")
		Expect(result.RRID).To(Equal(replayTestRRID))
		Expect(result.SessionID).To(Equal("sess-driver-2817"),
			"the handback exposes the reconnected session id")
		Expect(result.Replay).To(BeTrue(), "the result carries the replay marker for the grounding guard")
		Expect(result.Error).To(BeEmpty(), "session_replay is not an error state")
	})

	It("UT-AF-2817-002: a different-user join keeps the session_active guidance contract (#1922 regression guard)", func() {
		result, err := tools.HandleInvestigationMCPWithRegistry(
			replayCtx(), &tools.InvestigateConfig{
				MCPClient: replayOtherDriverMCP(replayTestRRID),
				Client:    newTypedClientForInvestigate(replayRR()),
				Namespace: "kubernaut-system",
			}, tools.InvestigateMCPArgs{RRID: replayTestRRID},
			true, "alice",
		)

		Expect(err).NotTo(HaveOccurred())
		Expect(result.Status).To(Equal("session_active"),
			"BR-INTERACTIVE-004: another user's driven session keeps status-only guidance")
		Expect(result.Summary).To(BeEmpty(), "guidance must not fabricate findings (AU-3)")
		Expect(result.RCA).To(BeNil())
		Expect(result.Replay).To(BeFalse())
		Expect(result.Error).NotTo(BeEmpty(), "guidance must remain actionable")
	})

	It("UT-AF-2817-003: a reconnect refusal (KA-side policy change, transport error) fails open to session_active guidance", func() {
		refusalMCP := &ka.MockMCPClient{
			InvokeActionFn: func(_ context.Context, args ka.InvokeActionArgs) (*ka.InvokeActionResult, error) {
				if args.Action == "status" {
					return &ka.InvokeActionResult{
						Status:   "status",
						Response: fmt.Sprintf(`{"rr_id":%q,"mode":"interactive","driver":"alice"}`, replayTestRRID),
					}, nil
				}
				// KA refuses the reconnect (e.g. lease released between the
				// probe and the reconnect attempt).
				return nil, fmt.Errorf("not_driving: session no longer held")
			},
			StartInvestigationFn: func(_ context.Context, _ ka.StartInvestigationArgs) (*ka.StartInvestigationResult, error) {
				Fail("a failed reconnect handback must fall back to guidance, not restart the investigation")
				return nil, nil
			},
		}

		result, err := tools.HandleInvestigationMCPWithRegistry(
			replayCtx(), &tools.InvestigateConfig{
				MCPClient: refusalMCP,
				Client:    newTypedClientForInvestigate(replayRR()),
				Namespace: "kubernaut-system",
			}, tools.InvestigateMCPArgs{RRID: replayTestRRID},
			true, "alice",
		)

		Expect(err).NotTo(HaveOccurred())
		Expect(result.Status).To(Equal("session_active"),
			"a refused handback fails open to the #1922 guidance, never to a silent fresh start or fabrication")
	})

	It("UT-AF-2817-004: the session_active race barrier takes the handback only when the error's driver IS the caller", func() {
		By("Different-user driver named: no reconnect attempt, guidance only")
		differentMCP, differentCalls := barrierMCP(replayTestRRID, "charlie", true)
		result, err := tools.HandleInvestigationMCPWithRegistry(
			replayCtx(), &tools.InvestigateConfig{
				MCPClient: differentMCP,
				Client:    newTypedClientForInvestigate(replayRR()),
				Namespace: "kubernaut-system",
			}, tools.InvestigateMCPArgs{RRID: replayTestRRID},
			true, "alice",
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Status).To(Equal("session_active"),
			"m1: a barrier error naming ANOTHER user must never attempt the handback")
		Expect(atomic.LoadInt32(differentCalls)).To(Equal(int32(0)),
			"no wasted reconnect RPC for a different-user barrier hit")
		Expect(result.Error).To(ContainSubstring("charlie"))

		By("Caller named: handback via the barrier path")
		sameMCP, sameCalls := barrierMCP(replayTestRRID, "alice", true)
		result, err = tools.HandleInvestigationMCPWithRegistry(
			replayCtx(), &tools.InvestigateConfig{
				MCPClient: sameMCP,
				Client:    newTypedClientForInvestigate(replayRR()),
				Namespace: "kubernaut-system",
			}, tools.InvestigateMCPArgs{RRID: replayTestRRID},
			true, "alice",
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Status).To(Equal("session_replay"),
			"the same-user barrier hit takes the handback for the reconnected session")
		Expect(atomic.LoadInt32(sameCalls)).To(Equal(int32(1)))
	})
})
