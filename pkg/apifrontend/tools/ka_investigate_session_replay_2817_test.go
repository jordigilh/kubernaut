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

// #2817 session-join replay: a new conversation joining an already-active
// interactive session on a decision-pending RR must receive the session's
// existing KA-stored findings re-presented (session_replay), never the
// "No investigation content is available" fallback observed in the console
// fleet lane (RCA 2026-12-08, lane 48086973580).
//
// Authority: kubernaut#2817; design decision approved 2026-12-09 (AF-side
// REST replay via the existing ka.Client.Result pollable-session contract,
// #2029 -- no KA changes).
//
// FedRAMP: AU-3 (honest replay of KA's stored finding, not a fabrication),
// AC-6 (session_active guidance preserved when nothing is stored), SI-10.
// SOC2: CC7.2.

import (
	"context"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	isv1alpha1 "github.com/jordigilh/kubernaut/api/investigationsession/v1alpha1"
	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ka"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/launcher"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/session"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/tools"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"k8s.io/apimachinery/pkg/runtime"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func replayTestScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	_ = isv1alpha1.AddToScheme(s)
	_ = remediationv1.AddToScheme(s)
	return s
}

// newReplayTestClient builds a fake cluster carrying one RR and (optionally)
// one InvestigationSession bound to it with a KA correlation ID.
func newReplayTestClient(rr *remediationv1.RemediationRequest, is *isv1alpha1.InvestigationSession) crclient.Client {
	builder := fake.NewClientBuilder().WithScheme(replayTestScheme())
	objects := []crclient.Object{}
	if rr != nil {
		objects = append(objects, rr)
	}
	if is != nil {
		objects = append(objects, is)
		builder = builder.WithStatusSubresource(is)
	}
	return builder.WithObjects(objects...).Build()
}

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

func replayIS(correlationID string) *isv1alpha1.InvestigationSession {
	return &isv1alpha1.InvestigationSession{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "kubernaut-system",
			Name:      "is-" + replayTestRRID,
			// Production ISes carry the RR-name label the replay lookup
			// selects on (session.LabelRRName; CRDSessionService sets it at
			// creation).
			Labels: map[string]string{session.LabelRRName: replayTestRRID},
		},
		Spec: isv1alpha1.InvestigationSessionSpec{
			RemediationRequestRef: isv1alpha1.ObjectRef{
				Namespace: "kubernaut-system",
				Name:      replayTestRRID,
			},
		},
		Status: isv1alpha1.InvestigationSessionStatus{
			KACorrelationID: correlationID,
		},
	}
}

// replayActiveMCP mocks KA's status preflight as an active interactive
// session held by another driver, and hard-fails StartInvestigation: the
// replay path must never need a start call (#1922 preflight contract).
func replayActiveMCP(rrID string) *ka.MockMCPClient {
	return &ka.MockMCPClient{
		InvokeActionFn: func(_ context.Context, args ka.InvokeActionArgs) (*ka.InvokeActionResult, error) {
			Expect(args.Action).To(Equal("status"))
			return &ka.InvokeActionResult{
				Status:   "status",
				Response: fmt.Sprintf(`{"rr_id":%q,"mode":"interactive","driver":"alice"}`, rrID),
			}, nil
		},
		StartInvestigationFn: func(_ context.Context, _ ka.StartInvestigationArgs) (*ka.StartInvestigationResult, error) {
			Fail("a join with a stored result must not call StartInvestigation")
			return nil, nil
		},
	}
}

// fakeReplayReader stands in for the production ka.Client REST reader.
type fakeReplayReader struct {
	result *ka.IncidentResponse
	err    error
	calls  int
}

func (f *fakeReplayReader) Result(_ context.Context, _ string) (*ka.IncidentResponse, error) {
	f.calls++
	return f.result, f.err
}

func replayCtx() context.Context {
	queue := &bridgeQueue{}
	return launcher.WithEventBridge(
		auth.WithUserIdentity(context.Background(), &auth.UserIdentity{
			Username: "bob",
			Groups:   []string{"sre"},
		}),
		queue, "task-2817-replay", "ctx-2817-replay", nil,
	)
}

var _ = Describe("Session-join replay — #2817 [BR-INTERACTIVE-004, BR-AUDIT-005] (AU-3, AC-6, SI-10, CC7.2)", func() {
	It("UT-AF-2817-001: a joining conversation on an active decision-pending session receives KA's stored findings as session_replay, not the empty fallback", func() {
		stored := &ka.IncidentResponse{
			SessionID: "inv-744c47fe",
			Summary:   "CrashLoopBackOff caused by a failed readiness probe after the latest rollout; rollback is available.",
		}
		reader := &fakeReplayReader{result: stored}

		result, err := tools.HandleInvestigationMCPWithRegistry(
			replayCtx(), &tools.InvestigateConfig{
				MCPClient:      replayActiveMCP(replayTestRRID),
				Client:         newReplayTestClient(replayRR(), replayIS("inv-744c47fe")),
				Namespace:      "kubernaut-system",
				KAResultReader: reader,
			}, tools.InvestigateMCPArgs{RRID: replayTestRRID},
			true, "bob",
		)

		Expect(err).NotTo(HaveOccurred())
		Expect(result.Status).To(Equal("session_replay"),
			"#2817: a stored real finding must be re-presented to the joining conversation")
		Expect(result.RRID).To(Equal(replayTestRRID))
		Expect(result.Summary).To(Equal(stored.Summary),
			"the replayed summary must be KA's stored finding verbatim, never fabricated (AU-3)")
		Expect(result.Error).To(BeEmpty(), "session_replay is not an error state")
		Expect(reader.calls).To(Equal(1), "exactly one KA result fetch per join")
	})

	It("UT-AF-2817-002: with no stored result the join keeps the session_active guidance contract (#1922 regression guard)", func() {
		for _, tc := range []struct {
			name string
			is   *isv1alpha1.InvestigationSession
			rd   *fakeReplayReader
		}{
			{"result fetch fails (session in progress, 409)", replayIS("inv-none"), &fakeReplayReader{err: fmt.Errorf("session in progress")}},
			{"no InvestigationSession CRD for the RR", nil, &fakeReplayReader{}},
			{"stored result carries no findings", replayIS("inv-empty"), &fakeReplayReader{result: &ka.IncidentResponse{SessionID: "inv-empty"}}},
		} {
			By(tc.name)
			result, err := tools.HandleInvestigationMCPWithRegistry(
				replayCtx(), &tools.InvestigateConfig{
					MCPClient:      replayActiveMCP(replayTestRRID),
					Client:         newReplayTestClient(replayRR(), tc.is),
					Namespace:      "kubernaut-system",
					KAResultReader: tc.rd,
				}, tools.InvestigateMCPArgs{RRID: replayTestRRID},
				true, "bob",
			)

			Expect(err).NotTo(HaveOccurred())
			Expect(result.Status).To(Equal("session_active"),
				"#1922: an actively-driven session with nothing stored keeps status-only guidance")
			Expect(result.Summary).To(BeEmpty(), "guidance must not fabricate findings (AU-3)")
			Expect(result.RCA).To(BeNil())
			Expect(result.Error).NotTo(BeEmpty(), "guidance must remain actionable")
		}
	})

	It("UT-AF-2817-003: a nil KAResult reader leaves the legacy session_active behavior unchanged (fail-open to guidance, never to fabrication)", func() {
		result, err := tools.HandleInvestigationMCPWithRegistry(
			replayCtx(), &tools.InvestigateConfig{
				MCPClient: replayActiveMCP(replayTestRRID),
				Client:    newReplayTestClient(replayRR(), replayIS("inv-2817-nil")),
				Namespace: "kubernaut-system",
			}, tools.InvestigateMCPArgs{RRID: replayTestRRID},
			true, "bob",
		)

		Expect(err).NotTo(HaveOccurred())
		Expect(result.Status).To(Equal("session_active"))
		Expect(result.Summary).To(BeEmpty())
	})
})
