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

// CodeRabbit trivial finding on PR #2883 (b888ad157 re-review): when the
// cancellation owner's hook write loses the CR race to cancelOnTimeout's
// direct Failed fallback (e.g. a second timeout reconcile after the owner
// already committed Cancelled in memory), the fallback carried the curated
// reason but not the committed evidence classification -- and once the
// terminal phase landed, nothing could repair it. The fallback must preserve
// the classification when this replica still holds the stored result.
//
// White-box (package agentsession): the interleaving requires an in-memory
// Cancelled session WITHOUT a CR-terminal phase, which the public
// hook-wired flows never expose -- the hook always publishes first.
package agentsession

import (
	"context"
	"time"

	"github.com/go-logr/logr"
	"github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	agentsessionv1 "github.com/jordigilh/kubernaut/api/agentsession/v1alpha1"
	"github.com/jordigilh/kubernaut/internal/kubernautagent/session"
	katypes "github.com/jordigilh/kubernaut/pkg/kubernautagent/types"
)

var _ = ginkgo.Describe("UT-AA-2814-003 / #2814 (CodeRabbit trivial): cancelOnTimeout's direct fallback preserves the evidence classification", func() {
	ginkgo.It("should carry the stored EvidenceStatus alongside the reason when the fallback write wins", func() {
		ctx := context.Background()
		scheme := runtime.NewScheme()
		Expect(agentsessionv1.AddToScheme(scheme)).To(Succeed())
		cli := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&agentsessionv1.AgentSession{}).
			Build()

		store := session.NewStore(5 * time.Minute)
		mgr := session.NewManager(store, logr.Discard(), nil, nil)
		// Deliberately NO terminal hook wired: simulates the owner having
		// committed Cancelled in memory without its hook's CR write landing,
		// so the direct fallback write is the one that must carry both the
		// reason and the classification.
		runner := &fakeRunner2814{}
		d := NewDispatcher(cli, "test-ns", "replica-a", mgr, runner, logr.Discard())

		// A committed interactive handoff with a classified evidence status.
		sessID, err := mgr.StartInvestigation(ctx, func(ctx context.Context) (*katypes.InvestigationResult, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}, map[string]string{"remediation_id": "rr-2814-007"})
		Expect(err).NotTo(HaveOccurred())
		ginkgo.DeferCleanup(func() { _, _ = mgr.ForceCancelByRemediationID("rr-2814-007", "") })
		Eventually(func() session.Status {
			s, gerr := mgr.GetSession(sessID)
			if gerr != nil || s == nil {
				return ""
			}
			return s.Status
		}, "2s", "10ms").Should(Equal(session.StatusRunning))
		Expect(store.Update(sessID, session.StatusUserDriving, &katypes.InvestigationResult{
			RCASummary: "hold",
			EvidenceStatus: &katypes.EvidenceStatus{
				Version: "1",
				Source:  katypes.EvidenceSourceMCP,
				Outcome: katypes.EvidenceOutcomeSuccess,
			},
		}, nil)).To(Succeed())

		// The AgentSession whose deadline expired (CR not yet terminal),
		// dispatched by this replica so it carries this attempt's SessionID.
		past := metav1.NewTime(time.Now().Add(-1 * time.Hour))
		as := &agentsessionv1.AgentSession{
			ObjectMeta: metav1.ObjectMeta{Name: "as-2814-3", Namespace: "test-ns"},
			Spec: agentsessionv1.AgentSessionSpec{
				RemediationID: "rr-2814-007",
				TimesOutAt:    &past,
			},
		}
		as.Status.SessionID = sessID
		Expect(cli.Create(ctx, as)).To(Succeed())

		// cancelOnTimeout: ForceCancel commits Cancelled in memory (nil
		// hook fires nothing), then the direct fallback writes the terminal
		// status -- which must carry BOTH the reason and the classification.
		d.cancelOnTimeout(ctx, as)

		got := &agentsessionv1.AgentSession{}
		Expect(cli.Get(ctx, crclient.ObjectKeyFromObject(as), got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(agentsessionv1.AgentSessionPhaseFailed))
		Expect(got.Status.Error).To(ContainSubstring("TimesOutAt"),
			"#2814: the fallback must record the curated deadline cause")
		Expect(got.Status.EvidenceStatus).NotTo(BeNil(),
			"CodeRabbit trivial finding: the fallback must preserve the committed evidence classification when the owner's hook write loses the race")
	})

	ginkgo.It("should NOT attach a previous attempt's evidence to a lease-recovered AgentSession (misattribution guard)", func() {
		ctx := context.Background()
		scheme := runtime.NewScheme()
		Expect(agentsessionv1.AddToScheme(scheme)).To(Succeed())
		cli := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&agentsessionv1.AgentSession{}).
			Build()

		store := session.NewStore(5 * time.Minute)
		mgr := session.NewManager(store, logr.Discard(), nil, nil)
		runner := &fakeRunner2814{}
		d := NewDispatcher(cli, "test-ns", "replica-a", mgr, runner, logr.Discard())

		// An OLD attempt's session with a committed result still held by
		// this replica (e.g. lost the dispatch-Lease race to a recovered
		// attempt on another replica).
		oldID, err := mgr.StartInvestigation(ctx, func(ctx context.Context) (*katypes.InvestigationResult, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}, map[string]string{"remediation_id": "rr-2814-008"})
		Expect(err).NotTo(HaveOccurred())
		ginkgo.DeferCleanup(func() { _, _ = mgr.ForceCancelByRemediationID("rr-2814-008", "") })
		Eventually(func() session.Status {
			s, gerr := mgr.GetSession(oldID)
			if gerr != nil || s == nil {
				return ""
			}
			return s.Status
		}, "2s", "10ms").Should(Equal(session.StatusRunning))
		Expect(store.Update(oldID, session.StatusUserDriving, &katypes.InvestigationResult{
			RCASummary: "stale attempt",
			EvidenceStatus: &katypes.EvidenceStatus{
				Version: "1",
				Source:  katypes.EvidenceSourceMCP,
				Outcome: katypes.EvidenceOutcomeSuccess,
			},
		}, nil)).To(Succeed())

		// The CURRENT AgentSession carries a DIFFERENT session ID (the
		// lease-recovered attempt), with an expired deadline.
		past := metav1.NewTime(time.Now().Add(-1 * time.Hour))
		as := &agentsessionv1.AgentSession{
			ObjectMeta: metav1.ObjectMeta{Name: "as-2814-4", Namespace: "test-ns"},
			Spec: agentsessionv1.AgentSessionSpec{
				RemediationID: "rr-2814-008",
				TimesOutAt:    &past,
			},
		}
		as.Status.SessionID = "sess-recovered-attempt"
		Expect(cli.Create(ctx, as)).To(Succeed())

		d.cancelOnTimeout(ctx, as)

		got := &agentsessionv1.AgentSession{}
		Expect(cli.Get(ctx, crclient.ObjectKeyFromObject(as), got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(agentsessionv1.AgentSessionPhaseFailed))
		Expect(got.Status.Error).To(ContainSubstring("TimesOutAt"))
		Expect(got.Status.EvidenceStatus).To(BeNil(),
			"CodeRabbit minor finding: the fallback must never attach a previous attempt's evidence classification to a lease-recovered AgentSession")
	})
})

// fakeRunner2814 is a no-op runner: cancelOnTimeout never dispatches, so the
// investigate function is never invoked.
type fakeRunner2814 struct{}

func (f *fakeRunner2814) Investigate(ctx context.Context, _ katypes.SignalContext) (*katypes.InvestigationResult, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}
