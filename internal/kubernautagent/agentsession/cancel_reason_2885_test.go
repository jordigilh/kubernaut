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

// Issue #2885 (follow-up to #2814 / PR #2883): the curated cancel cause is
// recorded as prose in Status.Error, but AA's handleSessionCancelled needs a
// machine-readable marker to distinguish a TimesOutAt deadline force-cancel
// from an operator-initiated cancel without string coupling across services.
// These cells pin the KA-side write: BOTH terminal writes cancelOnTimeout can
// produce -- its direct Failed write and the force-cancel TerminalHook's
// Cancelled write -- must set Status.Reason=AgentSessionReasonTimesOutExceeded,
// and an operator cancel (no curated cause) must leave Reason empty.
//
// White-box (package agentsession): mirrors cancel_on_timeout_2814_test.go --
// the interleavings under test (direct fallback vs hook write) are only
// reachable through the package-internal writers.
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

// newDispatcher2885 builds a Dispatcher over a fresh fake client + in-memory
// Manager with NO terminal hook wired, so the writer under test is exercised
// in isolation.
func newDispatcher2885() (*Dispatcher, crclient.Client, *session.Manager) {
	scheme := runtime.NewScheme()
	Expect(agentsessionv1.AddToScheme(scheme)).To(Succeed())
	cli := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&agentsessionv1.AgentSession{}).
		Build()
	store := session.NewStore(5 * time.Minute)
	mgr := session.NewManager(store, logr.Discard(), nil, nil)
	return NewDispatcher(cli, "test-ns", "replica-a", mgr, &fakeRunner2814{}, logr.Discard()), cli, mgr
}

var _ = ginkgo.Describe("UT-AA-2885-001 / BR-AA-KA-065 (issue #2885): cancelOnTimeout's direct Failed write carries the machine-readable timeout reason", func() {
	ginkgo.It("should set Status.Reason=AgentSessionReasonTimesOutExceeded alongside Status.Error", func() {
		d, cli, mgr := newDispatcher2885()
		ctx := context.Background()

		// This replica owns the in-memory session, but no hook is wired --
		// the direct fallback write must carry the reason.
		sessID, err := mgr.StartInvestigation(ctx, func(ctx context.Context) (*katypes.InvestigationResult, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}, map[string]string{"remediation_id": "rr-2885-001"})
		Expect(err).NotTo(HaveOccurred())
		ginkgo.DeferCleanup(func() { _, _ = mgr.ForceCancelByRemediationID("rr-2885-001", "") })

		past := metav1.NewTime(time.Now().Add(-1 * time.Hour))
		as := &agentsessionv1.AgentSession{
			ObjectMeta: metav1.ObjectMeta{Name: "as-2885-1", Namespace: "test-ns"},
			Spec: agentsessionv1.AgentSessionSpec{
				RemediationID: "rr-2885-001",
				TimesOutAt:    &past,
			},
		}
		as.Status.SessionID = sessID
		Expect(cli.Create(ctx, as)).To(Succeed())

		d.cancelOnTimeout(ctx, as)

		got := &agentsessionv1.AgentSession{}
		Expect(cli.Get(ctx, crclient.ObjectKeyFromObject(as), got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(agentsessionv1.AgentSessionPhaseFailed))
		Expect(got.Status.Error).To(ContainSubstring("TimesOutAt"))
		Expect(got.Status.Reason).To(Equal(agentsessionv1.AgentSessionReasonTimesOutExceeded),
			"#2885: AA must be able to branch on a machine-readable timeout marker, not string-match the curated Error")
	})
})

var _ = ginkgo.Describe("UT-AA-2885-002 / BR-AA-KA-065 (issue #2885): the force-cancel hook's Cancelled write carries the machine-readable timeout reason", func() {
	ginkgo.It("should set Status.Reason=AgentSessionReasonTimesOutExceeded when CancelReason is the curated deadline cause", func() {
		d, cli, _ := newDispatcher2885()
		ctx := context.Background()

		as := &agentsessionv1.AgentSession{
			ObjectMeta: metav1.ObjectMeta{Name: "as-2885-2", Namespace: "test-ns"},
			Spec:       agentsessionv1.AgentSessionSpec{RemediationID: "rr-2885-002"},
		}
		as.Status.SessionID = "sess-2885-2"
		Expect(cli.Create(ctx, as)).To(Succeed())

		// The #2814 shape: cancelOnTimeout's ForceCancelByRemediationID fires
		// the TerminalHook with the curated deadline cause; the hook's
		// Cancelled write wins the terminal transition.
		d.writeTerminalStatus(ctx, crclient.ObjectKeyFromObject(as), session.TerminalSnapshot{
			SessionID:    "sess-2885-2",
			Status:       session.StatusCancelled,
			CancelReason: timeoutCancelReason,
		})

		got := &agentsessionv1.AgentSession{}
		Expect(cli.Get(ctx, crclient.ObjectKeyFromObject(as), got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(agentsessionv1.AgentSessionPhaseCancelled))
		Expect(got.Status.Error).To(ContainSubstring("TimesOutAt"))
		Expect(got.Status.Reason).To(Equal(agentsessionv1.AgentSessionReasonTimesOutExceeded),
			"#2885: the hook write must carry the machine-readable marker so AA attributes the timeout cancel correctly")
	})
})

var _ = ginkgo.Describe("UT-AA-2885-003 / BR-AA-KA-065 (issue #2885): an operator-initiated cancel leaves Status.Reason empty", func() {
	ginkgo.It("should preserve the pre-#2885 sparse Cancelled status when no curated cause exists", func() {
		d, cli, _ := newDispatcher2885()
		ctx := context.Background()

		as := &agentsessionv1.AgentSession{
			ObjectMeta: metav1.ObjectMeta{Name: "as-2885-3", Namespace: "test-ns"},
			Spec:       agentsessionv1.AgentSessionSpec{RemediationID: "rr-2885-003"},
		}
		as.Status.SessionID = "sess-2885-3"
		Expect(cli.Create(ctx, as)).To(Succeed())

		// Operator-initiated cancel (e.g. kubernaut_investigate action=cancel):
		// no curated cause is threaded (#2814 preserves the sparse status).
		d.writeTerminalStatus(ctx, crclient.ObjectKeyFromObject(as), session.TerminalSnapshot{
			SessionID: "sess-2885-3",
			Status:    session.StatusCancelled,
		})

		got := &agentsessionv1.AgentSession{}
		Expect(cli.Get(ctx, crclient.ObjectKeyFromObject(as), got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(agentsessionv1.AgentSessionPhaseCancelled))
		Expect(got.Status.Error).To(BeEmpty(),
			"operator cancels carry no curated cause (#2814 sparse-status contract)")
		Expect(got.Status.Reason).To(BeEmpty(),
			"#2885: Reason=TimesOutExceeded is reserved for the deadline force-cancel; AA must keep attributing operator cancels as interactive")
	})
})
