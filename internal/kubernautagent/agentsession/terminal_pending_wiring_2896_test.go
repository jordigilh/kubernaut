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

// Issue #2896 finding 2 (BR-AA-KA-065.11): a terminal AgentSession status
// write that fails transiently must stay PENDING until acknowledged or
// superseded -- the session.Manager terminal hook fires exactly once per
// winning transition, so an unconditional unregister after a failed write
// silently drops the terminal outcome and leaves a non-terminal CR with no
// publisher. This black-box wiring cell drives the full production path:
// Reconcile dispatch -> terminal hook -> faulted SubResourceUpdate ->
// fault clears -> Reconcile republishes the snapshot with its curated
// content verbatim.
package agentsession_test

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/runtime"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentsessionv1 "github.com/jordigilh/kubernaut/api/agentsession/v1alpha1"
	coordinationv1 "k8s.io/api/coordination/v1"
	"github.com/jordigilh/kubernaut/internal/kubernautagent/agentsession"
	kametrics "github.com/jordigilh/kubernaut/internal/kubernautagent/metrics"
	"github.com/jordigilh/kubernaut/internal/kubernautagent/session"
	katypes "github.com/jordigilh/kubernaut/pkg/kubernautagent/types"
)

// newPendingWiringClient2896 builds the package-standard fake client whose
// Status().Update is faulted while failTerminalStatusWrites is armed AND the
// object being written already carries a terminal phase -- i.e. exactly the
// terminal publication writes (dispatch-time writes carry Pending/
// Investigating and always pass). rejectedTerminalWrites counts the
// faulted terminal writes, giving tests an explicit checkpoint that the
// terminal hook actually attempted (and had rejected) its publication
// (CodeRabbit PR #2915 review: elapsed time or a still-Investigating CR
// proves nothing). Delegation mirrors the established failNStatusUpdates
// idiom (internal/controller/aianalysis).
func newPendingWiringClient2896(failTerminalStatusWrites *atomic.Bool, rejectedTerminalWrites *atomic.Int32) crclient.WithWatch {
	scheme := runtime.NewScheme()
	Expect(coordinationv1.AddToScheme(scheme)).To(Succeed())
	Expect(agentsessionv1.AddToScheme(scheme)).To(Succeed())
	return fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&agentsessionv1.AgentSession{}).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, c crclient.Client, subResourceName string, obj crclient.Object, opts ...crclient.SubResourceUpdateOption) error {
				if failTerminalStatusWrites.Load() {
					if as, ok := obj.(*agentsessionv1.AgentSession); ok && isTerminalAgentSessionPhase2896(as.Status.Phase) {
						rejectedTerminalWrites.Add(1)
						return fmt.Errorf("simulated transient terminal status write failure (#2896)")
					}
				}
				return c.SubResource(subResourceName).Update(ctx, obj, opts...)
			},
		}).
		Build()
}

func isTerminalAgentSessionPhase2896(p agentsessionv1.AgentSessionPhase) bool {
	switch p {
	case agentsessionv1.AgentSessionPhaseCompleted, agentsessionv1.AgentSessionPhaseFailed, agentsessionv1.AgentSessionPhaseCancelled:
		return true
	default:
		return false
	}
}

// IT-KA-2896-001 (BR-AA-KA-065.11, issue #2896): wiring proof that the
// pending-publication machinery is reachable through the production entry
// points (Reconcile dispatch + wireHooks' TerminalHook registration, both
// mirroring cmd/kubernautagent/agentsession_wiring.go) and that the retried
// snapshot carries its curated content verbatim.
var _ = Describe("Dispatcher — BR-AA-KA-065.11 terminal publication pending until acknowledged (#2896)", func() {
	var (
		ctx                 context.Context
		cancel              context.CancelFunc
		failTerminal        atomic.Bool
		rejectedTerminal    atomic.Int32
		cli                 crclient.WithWatch
		mgr                 *session.Manager
		block               chan struct{}
		dispatcherUnderTest *agentsession.Dispatcher
	)

	BeforeEach(func() {
		ctx, cancel = context.WithCancel(context.Background())
		failTerminal.Store(false)
		rejectedTerminal.Store(0)
		cli = newPendingWiringClient2896(&failTerminal, &rejectedTerminal)
		mgr = session.NewManager(session.NewStore(5*time.Minute), logr.Discard(), nil, kametrics.NewMetrics())
		block = make(chan struct{})
	})

	AfterEach(func() {
		cancel()
	})

	It("IT-KA-2896-001: a transiently failed terminal write stays pending and is republished by the next reconcile with its curated result verbatim", func() {
		runner := &fakeInvestigationRunner{
			block:  block,
			result: &katypes.InvestigationResult{RCASummary: "oom root cause found", Confidence: 0.9},
		}
		dispatcherUnderTest = agentsession.NewDispatcher(cli, testNamespace, "replica-a", mgr, runner, logr.Discard(), agentsession.WithResyncInterval(20*time.Millisecond))
		wireHooks(mgr, dispatcherUnderTest)

		as := newPendingAgentSession("as-2896-wiring")
		Expect(cli.Create(ctx, as)).To(Succeed())
		mustReconcile(ctx, dispatcherUnderTest, as)
		key := crclient.ObjectKeyFromObject(as)

		// The dispatch-time status write (Phase=Investigating) must land
		// BEFORE the fault is armed, so the fault only ever sees the
		// terminal publication write.
		Eventually(func() agentsessionv1.AgentSessionPhase {
			got := &agentsessionv1.AgentSession{}
			Expect(cli.Get(ctx, key, got)).To(Succeed())
			return got.Status.Phase
		}, "2s", "10ms").Should(Equal(agentsessionv1.AgentSessionPhaseInvestigating),
			"the investigation must be dispatched and running before the fault is armed")

		// Arm the fault, then release the investigation: the terminal hook
		// fires exactly once and its Completed write fails transiently.
		failTerminal.Store(true)
		close(block)

		// CodeRabbit PR #2915 review: prove the faulted terminal write was
		// actually attempted and rejected before drawing any conclusion --
		// the rejection happens synchronously inside the hook's
		// writeTerminalStatus, and the park follows within the same hook
		// invocation. The pre-#2896 code path also reaches this checkpoint
		// (it unregisters after the rejected write), so the discriminating
		// assertion remains the post-fault republish below.
		Eventually(rejectedTerminal.Load, "2s", "10ms").Should(BeNumerically(">=", 1),
			"the terminal publication write must have been attempted and rejected while faulted")

		// While faulted, the CR must stay non-terminal: the publication is
		// pending, not dropped, and every resync-driven retry hits the same
		// fault without corrupting the status.
		Consistently(func() agentsessionv1.AgentSessionPhase {
			got := &agentsessionv1.AgentSession{}
			Expect(cli.Get(ctx, key, got)).To(Succeed())
			return got.Status.Phase
		}, "300ms", "10ms").Should(Equal(agentsessionv1.AgentSessionPhaseInvestigating),
			"a faulted terminal write must not terminalize the CR nor be dropped silently")

		// Fault clears: drive the resync cadence exactly as the Manager's
		// RequeueAfter loop would (each poll re-reconciles), so the parked
		// publication is delivered by a Reconcile-launched retry even if the
		// park landed after the first reconcile -- no single-shot timing
		// assumption (CodeRabbit PR #2915 fresh-eyes pass).
		failTerminal.Store(false)

		got := &agentsessionv1.AgentSession{}
		Eventually(func() agentsessionv1.AgentSessionPhase {
			mustReconcile(ctx, dispatcherUnderTest, as)
			Expect(cli.Get(ctx, key, got)).To(Succeed())
			return got.Status.Phase
		}, "2s", "10ms").Should(Equal(agentsessionv1.AgentSessionPhaseCompleted),
			"the pending publication must be delivered once the write path recovers")
		Expect(got.Status.Result).NotTo(BeNil(),
			"the retried snapshot carries the terminal outcome's result verbatim (BR-AA-KA-065.4: no silent drop)")
		Expect(got.Status.Result.Analysis).To(ContainSubstring("oom root cause found"))
		Expect(got.Status.CompletedAt).NotTo(BeNil())
	})
})
