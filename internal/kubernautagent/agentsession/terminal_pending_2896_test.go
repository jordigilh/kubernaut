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

// Issue #2896 finding 2 (BR-AA-KA-065.11): terminal publication stays
// pending until acknowledged or superseded. White-box cells
// (package agentsession, mirroring cancel_reason_2885_test.go) because the
// interleavings under test -- pending-map parking, supersede-by-identity,
// tri-state lease ownership, bounded exhaustion -- are only reachable
// through the package-internal writer and map state.
package agentsession

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	agentsessionv1 "github.com/jordigilh/kubernaut/api/agentsession/v1alpha1"
	"github.com/jordigilh/kubernaut/internal/kubernautagent/session"
	katypes "github.com/jordigilh/kubernaut/pkg/kubernautagent/types"
)

// faultKnobs2896 arms the failure modes a cell needs. failTerminalStatus
// faults Status().Update for AgentSession writes carrying a terminal phase
// (the terminal publication write -- dispatch-time writes carry Pending/
// Investigating and pass). failLeaseGet faults the dispatch-Lease Get so
// ownership cannot be resolved (tri-state "unknown" branch).
type faultKnobs2896 struct {
	failTerminalStatus atomic.Bool
	failLeaseGet       atomic.Bool
	// fenceFlipHolder flips the dispatch Lease's holder to "replica-b" in
	// the backing store when the FENCE's Lease Get arrives (#2922): the
	// qualification check (unmarked Get) still observes replica-a, the
	// write-time fence observes the takeover — the exact check→write
	// interleaving the fence closes. Call-site scoped via the fence
	// context marker, never a global Get counter.
	fenceFlipHolder atomic.Bool
	// fenceFailGet fails the fence's Lease Get with a server timeout, so
	// ownership is unresolvable at write time (tri-state unknown).
	fenceFailGet atomic.Bool
}

func newPendingClient2896(knobs *faultKnobs2896) crclient.WithWatch {
	scheme := runtime.NewScheme()
	Expect(coordinationv1.AddToScheme(scheme)).To(Succeed())
	Expect(agentsessionv1.AddToScheme(scheme)).To(Succeed())
	return fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&agentsessionv1.AgentSession{}).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, c crclient.Client, subResourceName string, obj crclient.Object, opts ...crclient.SubResourceUpdateOption) error {
				if knobs.failTerminalStatus.Load() {
					if as, ok := obj.(*agentsessionv1.AgentSession); ok && isTerminalPhase(as.Status.Phase) {
						return fmt.Errorf("simulated transient terminal status write failure (#2896)")
					}
				}
				return c.SubResource(subResourceName).Update(ctx, obj, opts...)
			},
			Get: func(ctx context.Context, c crclient.WithWatch, key crclient.ObjectKey, obj crclient.Object, opts ...crclient.GetOption) error {
				if lease, ok := obj.(*coordinationv1.Lease); ok && isLeaseFenceGet(ctx) {
					if knobs.fenceFailGet.Load() {
						return apierrors.NewServerTimeout(coordinationv1.Resource("lease"), "get", 1)
					}
					if knobs.fenceFlipHolder.Load() {
						if err := c.Get(ctx, key, obj, opts...); err != nil {
							return err
						}
						other := "replica-b"
						lease.Spec.HolderIdentity = &other
						return c.Update(ctx, lease)
					}
				}
				if knobs.failLeaseGet.Load() {
					if _, ok := obj.(*coordinationv1.Lease); ok {
						return apierrors.NewServerTimeout(coordinationv1.Resource("lease"), "get", 1)
					}
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).
		Build()
}

// seed2896 creates an AgentSession whose attempt sessionID is dispatched by
// this replica (Status.SessionID set, fresh dispatch Lease held by
// holder "replica-a", dispatched-map entry registered), then returns the
// dispatcher, client, and object key.
func seed2896(knobs *faultKnobs2896, name, remediationID, sessionID string, sink logr.LogSink) (*Dispatcher, crclient.WithWatch, crclient.ObjectKey) {
	cli := newPendingClient2896(knobs)
	store := session.NewStore(5 * time.Minute)
	mgr := session.NewManager(store, logr.Discard(), nil, nil)
	var logger logr.Logger
	if sink == nil {
		logger = logr.Discard()
	} else {
		logger = logr.New(sink)
	}
	d := NewDispatcher(cli, "test-ns", "replica-a", mgr, &stubRunner2896{}, logger, WithResyncInterval(10*time.Millisecond))

	as := &agentsessionv1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test-ns"},
		Spec: agentsessionv1.AgentSessionSpec{
			RemediationRequestRef: agentsessionv1.ObjectRef{Name: remediationID, Namespace: "test-ns"},
			IncidentID:            "incident-" + name,
			RemediationID:         remediationID,
			SignalName:            "OOMKilled",
			Severity:              "critical",
		},
	}
	Expect(cli.Create(context.Background(), as)).To(Succeed())
	as.Status.Phase = agentsessionv1.AgentSessionPhaseInvestigating
	as.Status.SessionID = sessionID
	Expect(cli.Status().Update(context.Background(), as)).To(Succeed())

	duration := int32(dispatchLeaseDuration.Seconds())
	now := metav1.NowMicro()
	holder := "replica-a"
	lease := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: dispatchLeaseName(name), Namespace: "test-ns"},
		Spec: coordinationv1.LeaseSpec{
			HolderIdentity:       &holder,
			LeaseDurationSeconds: &duration,
			AcquireTime:          &now,
			RenewTime:            &now,
		},
	}
	Expect(cli.Create(context.Background(), lease)).To(Succeed())

	key := crclient.ObjectKeyFromObject(as)
	d.registerDispatched(remediationID, key, sessionID)
	return d, cli, key
}

// stubRunner2896 satisfies InvestigationRunner; it must never actually run
// in these cells (no dispatch is launched).
type stubRunner2896 struct{}

func (stubRunner2896) Investigate(_ context.Context, _ katypes.SignalContext) (*katypes.InvestigationResult, error) {
	return nil, fmt.Errorf("stub runner must not be invoked (#2896 cells drive OnTerminal directly)")
}

func completedSnap2896(remediationID, sessionID string) session.TerminalSnapshot {
	return session.TerminalSnapshot{
		SessionID:     sessionID,
		RemediationID: remediationID,
		Status:        session.StatusCompleted,
		Result:        &katypes.InvestigationResult{RCASummary: "oom root cause found", Confidence: 0.9},
	}
}

func timeoutCancelledSnap2896(remediationID, sessionID string) session.TerminalSnapshot {
	return session.TerminalSnapshot{
		SessionID:      sessionID,
		RemediationID:  remediationID,
		Status:         session.StatusCancelled,
		CancelReason:   timeoutCancelReason,
		EvidenceStatus: katypes.NewEvidenceStatus(katypes.EvidenceFailureTransportUnavailable, katypes.EvidenceSourceMCP, katypes.EvidenceOutcomeTransportUnavailable),
	}
}

// pendingState reads the pending map under its lock.
func pendingState2896(d *Dispatcher) map[string]pendingPublication {
	d.dispatchedMu.Lock()
	defer d.dispatchedMu.Unlock()
	cp := make(map[string]pendingPublication, len(d.pending))
	for k, v := range d.pending {
		cp[k] = v
	}
	return cp
}

// dispatchedState reads the dispatched map under its lock.
func dispatchedState2896(d *Dispatcher) map[string]dispatchedEntry {
	d.dispatchedMu.Lock()
	defer d.dispatchedMu.Unlock()
	cp := make(map[string]dispatchedEntry, len(d.dispatched))
	for k, v := range d.dispatched {
		cp[k] = v
	}
	return cp
}

func getAgentSession2896(ctx context.Context, cli crclient.WithWatch, key crclient.ObjectKey) *agentsessionv1.AgentSession {
	as := &agentsessionv1.AgentSession{}
	ExpectWithOffset(1, cli.Get(ctx, key, as)).To(Succeed())
	return as
}

var _ = ginkgo.Describe("Dispatcher — BR-AA-KA-065.11 pending terminal publication (#2896)", func() {
	var (
		ctx    context.Context
		cancel context.CancelFunc
		knobs  *faultKnobs2896
	)

	ginkgo.BeforeEach(func() {
		ctx, cancel = context.WithCancel(context.Background())
		knobs = &faultKnobs2896{}
	})

	ginkgo.AfterEach(func() {
		cancel()
	})

	ginkgo.It("UT-KA-2896-001: a faulted terminal write parks the snapshot and keeps the dispatched entry registered", func() {
		knobs.failTerminalStatus.Store(true)
		d, cli, key := seed2896(knobs, "as-2896-001", "rr-1", "sess-1", nil)

		d.OnTerminal(completedSnap2896("rr-1", "sess-1"))

		Expect(pendingState2896(d)).To(HaveKey("rr-1"),
			"the unacknowledged snapshot must stay pending (BR-AA-KA-065.11: no silent drop)")
		p := pendingState2896(d)["rr-1"]
		Expect(p.sessionID).To(Equal("sess-1"))
		Expect(p.snap.Status).To(Equal(session.StatusCompleted))
		Expect(dispatchedState2896(d)).To(HaveKey("rr-1"),
			"the entry must not be unregistered before the write is acknowledged")
		Expect(getAgentSession2896(ctx, cli, key).Status.Phase).To(Equal(agentsessionv1.AgentSessionPhaseInvestigating))
	})

	ginkgo.It("UT-KA-2896-002: the parked snapshot is republished by the next reconcile with its content verbatim", func() {
		knobs.failTerminalStatus.Store(true)
		d, cli, key := seed2896(knobs, "as-2896-002", "rr-2", "sess-2", nil)

		d.OnTerminal(completedSnap2896("rr-2", "sess-2"))
		knobs.failTerminalStatus.Store(false)
		_, err := d.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		Eventually(func() map[string]pendingPublication { return pendingState2896(d) }, "2s", "10ms").Should(BeEmpty(),
			"the acknowledged write clears the pending publication")
		Eventually(func() map[string]dispatchedEntry { return dispatchedState2896(d) }, "2s", "10ms").Should(BeEmpty(),
			"the acknowledged write completes the unregister handshake")
		got := getAgentSession2896(ctx, cli, key)
		Expect(got.Status.Phase).To(Equal(agentsessionv1.AgentSessionPhaseCompleted))
		Expect(got.Status.Result).NotTo(BeNil())
		Expect(got.Status.Result.Analysis).To(ContainSubstring("oom root cause found"))
	})

	ginkgo.It("UT-KA-2896-002b: a parked Cancelled+reason snapshot republishes with Reason, Error and EvidenceStatus verbatim (#2814/#2885 guard)", func() {
		knobs.failTerminalStatus.Store(true)
		d, cli, key := seed2896(knobs, "as-2896-002b", "rr-2b", "sess-2b", nil)

		d.OnTerminal(timeoutCancelledSnap2896("rr-2b", "sess-2b"))
		knobs.failTerminalStatus.Store(false)
		_, err := d.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		Eventually(func() map[string]pendingPublication { return pendingState2896(d) }, "2s", "10ms").Should(BeEmpty())
		got := getAgentSession2896(ctx, cli, key)
		Expect(got.Status.Phase).To(Equal(agentsessionv1.AgentSessionPhaseCancelled))
		Expect(got.Status.Error).To(ContainSubstring("TimesOutAt"),
			"#2814: the curated reason must ride the retried write, not a reason-less fallback")
		Expect(got.Status.Reason).To(Equal(agentsessionv1.AgentSessionReasonTimesOutExceeded),
			"#2885: the machine-readable marker rides the retried write")
		Expect(got.Status.EvidenceStatus).NotTo(BeNil(),
			"the commit-time captured evidence rides the retried write")
		Expect(dispatchedState2896(d)).To(BeEmpty())
	})

	ginkgo.It("UT-KA-2896-003: a pending publication superseded by another terminal writer clears without touching the terminal status", func() {
		knobs.failTerminalStatus.Store(true)
		d, cli, key := seed2896(knobs, "as-2896-003", "rr-3", "sess-3", nil)

		d.OnTerminal(completedSnap2896("rr-3", "sess-3"))
		knobs.failTerminalStatus.Store(false)

		// cancelOnTimeout's direct write wins while the publication was
		// pending (same-reason invariant per the #2885 addendum).
		as := getAgentSession2896(ctx, cli, key)
		as.Status.Phase = agentsessionv1.AgentSessionPhaseFailed
		as.Status.Error = timeoutCancelReason
		as.Status.Reason = agentsessionv1.AgentSessionReasonTimesOutExceeded
		Expect(cli.Status().Update(ctx, as)).To(Succeed())

		_, err := d.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		Eventually(func() map[string]pendingPublication { return pendingState2896(d) }, "2s", "10ms").Should(BeEmpty(),
			"an already-terminal CR acknowledges-by-successor: the pending entry clears")
		Eventually(func() map[string]dispatchedEntry { return dispatchedState2896(d) }, "2s", "10ms").Should(BeEmpty())
		got := getAgentSession2896(ctx, cli, key)
		Expect(got.Status.Phase).To(Equal(agentsessionv1.AgentSessionPhaseFailed),
			"the stale Completed snapshot must not overwrite the winning terminal write")
		Expect(got.Status.Reason).To(Equal(agentsessionv1.AgentSessionReasonTimesOutExceeded))

		// OCR round 1 (cadence gap) + CodeRabbit PR #2915 review
		// (synchronization): while the publication is still pending against
		// the terminal CR, Reconcile must keep the resync cadence alive.
		// Block the async deliver goroutine at an explicit checkpoint (the
		// in-flight flag) so the requeue and pending-state assertions are
		// deterministic, then release and assert cleanup.
		d2, cli2, key2 := seed2896(knobs, "as-2896-003b", "rr-3b", "sess-3b", nil)
		knobs.failTerminalStatus.Store(true)
		d2.OnTerminal(completedSnap2896("rr-3b", "sess-3b"))
		knobs.failTerminalStatus.Store(false)
		as2 := getAgentSession2896(ctx, cli2, key2)
		as2.Status.Phase = agentsessionv1.AgentSessionPhaseFailed
		Expect(cli2.Status().Update(ctx, as2)).To(Succeed())
		d2.dispatchedMu.Lock()
		cur := d2.pending["rr-3b"]
		cur.delivering = true
		d2.pending["rr-3b"] = cur
		d2.dispatchedMu.Unlock()
		res, err := d2.Reconcile(ctx, ctrl.Request{NamespacedName: key2})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeNumerically(">", 0),
			"a terminal CR with a pending publication keeps the resync cadence (OCR round 1)")
		Expect(d2.hasPendingPublications(key2)).To(BeTrue(),
			"delivery is checkpoint-blocked; the pending entry is still present")
		d2.dispatchedMu.Lock()
		cur = d2.pending["rr-3b"]
		cur.delivering = false
		d2.pending["rr-3b"] = cur
		d2.dispatchedMu.Unlock()
		// CodeRabbit follow-up: the Reconcile goroutine launched above may
		// claim the delivery the instant the flag clears, racing this
		// synchronous retry (which then skips on the in-flight flag).
		// Either claimant converges on the same finalization, so the
		// cleanup assertion must be Eventually, not immediate.
		d2.retryPendingPublications(ctx, key2)
		Eventually(func() map[string]pendingPublication { return pendingState2896(d2) }, "2s", "10ms").Should(BeEmpty(),
			"released delivery observes the terminal CR and clears the superseded publication")
	})

	ginkgo.It("UT-KA-2896-004: a pending publication superseded by a newer attempt identity is discarded, including the empty-sessionID window", func() {
		knobs.failTerminalStatus.Store(true)
		d, cli, key := seed2896(knobs, "as-2896-004", "rr-4", "sess-4", nil)
		d.OnTerminal(completedSnap2896("rr-4", "sess-4"))
		knobs.failTerminalStatus.Store(false)

		// Recovered dispatch re-registers the remediation under a new
		// attempt before filling the session ID (registerDispatched with
		// ""), then with the new attempt's session ID.
		d.registerDispatched("rr-4", key, "")
		_, err := d.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() map[string]pendingPublication { return pendingState2896(d) }, "2s", "10ms").Should(BeEmpty(),
			"a re-registration with an unfilled session ID counts as superseded (newer attempt in flight)")
		Expect(dispatchedState2896(d)).To(HaveKey("rr-4"),
			"the supersede must not unregister the newer attempt's entry")
		Expect(getAgentSession2896(ctx, cli, key).Status.Phase).To(Equal(agentsessionv1.AgentSessionPhaseInvestigating),
			"the stale snapshot must not land on the CR")

		// Same discipline for the filled new identity.
		d.setDispatchedSessionID("rr-4", "sess-4-new")
		as := getAgentSession2896(ctx, cli, key)
		as.Status.SessionID = "sess-4-new"
		Expect(cli.Status().Update(ctx, as)).To(Succeed())
		d.OnTerminal(completedSnap2896("rr-4", "sess-4-new"))
		p := pendingState2896(d)
		Expect(p).NotTo(HaveKey("rr-4"), "an acknowledged new-attempt write does not resurrect the old pending entry")
	})

	ginkgo.It("UT-KA-2896-005: a deleted CR abandons its pending publication and releases the dispatched entry", func() {
		knobs.failTerminalStatus.Store(true)
		d, cli, key := seed2896(knobs, "as-2896-005", "rr-5", "sess-5", nil)
		d.OnTerminal(completedSnap2896("rr-5", "sess-5"))
		knobs.failTerminalStatus.Store(false)

		Expect(cli.Delete(ctx, getAgentSession2896(ctx, cli, key))).To(Succeed())
		_, err := d.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		Expect(pendingState2896(d)).To(BeEmpty(),
			"publication is moot once the CR is gone")
		Expect(dispatchedState2896(d)).To(BeEmpty(),
			"the dispatched entry is released with the abandoned publication")
	})

	ginkgo.It("UT-KA-2896-005b: the reconcileDelete sweep abandons a pending publication against a deleting CR, including one its own hook just parked", func() {
		knobs.failTerminalStatus.Store(true)
		d, cli, key := seed2896(knobs, "as-2896-005b", "rr-5b", "sess-5b", nil)
		d.OnTerminal(completedSnap2896("rr-5b", "sess-5b"))
		Expect(pendingState2896(d)).To(HaveKey("rr-5b"))

		// Deleting CR: add dispatchCleanupFinalizer first, then Delete() --
		// the fake client marks the object deleting instead of removing it
		// (deletionTimestamp is immutable to plain Update). Reconcile routes
		// through reconcileDelete; cancelOnDelete fires the force-cancel
		// hook synchronously (ErrSessionNotFound here -- no Manager session
		// was ever started), then the #2896 sweep must release the parked
		// publication before the finalizer is removed.
		as := getAgentSession2896(ctx, cli, key)
		controllerutil.AddFinalizer(as, dispatchCleanupFinalizer)
		Expect(cli.Update(ctx, as)).To(Succeed())
		Expect(cli.Delete(ctx, as)).To(Succeed())
		Expect(getAgentSession2896(ctx, cli, key).GetDeletionTimestamp()).NotTo(BeNil())

		_, err := d.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		Expect(pendingState2896(d)).To(BeEmpty(),
			"reconcileDelete's post-cancelOnDelete sweep releases a pending publication against a deleting CR")
		Expect(dispatchedState2896(d)).To(BeEmpty())
	})

	ginkgo.It("UT-KA-2896-009b: the deliver path's known not-owner branch clears pending but keeps the dispatched entry", func() {
		knobs.failTerminalStatus.Store(true)
		d, cli, key := seed2896(knobs, "as-2896-009b", "rr-9b", "sess-9b", nil)
		d.OnTerminal(completedSnap2896("rr-9b", "sess-9b"))
		knobs.failTerminalStatus.Store(false)

		// Lease ownership moves to another replica between the park and the
		// retry: a known not-owner outcome on the deliver path supersedes
		// the pending publication but preserves the pre-#2896 keep-entry
		// behavior for the dispatched map.
		lease := &coordinationv1.Lease{}
		Expect(cli.Get(ctx, crclient.ObjectKey{Name: dispatchLeaseName("as-2896-009b"), Namespace: "test-ns"}, lease)).To(Succeed())
		other := "replica-b"
		lease.Spec.HolderIdentity = &other
		Expect(cli.Update(ctx, lease)).To(Succeed())

		_, err := d.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())

		Eventually(func() map[string]pendingPublication { return pendingState2896(d) }, "2s", "10ms").Should(BeEmpty(),
			"a confirmed not-owner retry supersedes the pending publication")
		Expect(dispatchedState2896(d)).To(HaveKey("rr-9b"),
			"pre-existing behavior preserved: not-owner clears pending but keeps the dispatched entry")
	})

	ginkgo.It("UT-KA-2896-010: OnTerminal against an already-deleted CR abandons instead of parking (no both-map leak)", func() {
		knobs.failTerminalStatus.Store(true)
		d, cli, key := seed2896(knobs, "as-2896-010", "rr-10", "sess-10", nil)

		Expect(cli.Delete(ctx, getAgentSession2896(ctx, cli, key))).To(Succeed())

		// The write fails with NotFound inside updateStatus, and the park
		// decision must not leave a pending entry the reconcile cadence can
		// never revisit (OCR round 1: park-for-deleted-CR permanent leak).
		d.OnTerminal(completedSnap2896("rr-10", "sess-10"))

		Expect(pendingState2896(d)).To(BeEmpty(),
			"a snapshot for a gone CR is abandoned, not parked")
		Expect(dispatchedState2896(d)).To(BeEmpty(),
			"the dispatched entry is released with the abandoned publication")
	})

	ginkgo.It("UT-KA-2896-011: a stale deliver cannot delete a newer pending snapshot for the same remediationID", func() {
		knobs.failTerminalStatus.Store(true)
		d, cli, key := seed2896(knobs, "as-2896-011", "rr-11", "sess-11", nil)

		// A newer attempt re-registers and parks its own snapshot (OCR
		// round 2 interleaving: this can happen while a stale deliver copy
		// for the OLD attempt is mid-flight).
		d.setDispatchedSessionID("rr-11", "sess-11-new")
		d.OnTerminal(completedSnap2896("rr-11", "sess-11-new"))
		Expect(pendingState2896(d)).To(HaveKey("rr-11"),
			"the new attempt's own unacknowledged write parks")
		Expect(pendingState2896(d)["rr-11"].sessionID).To(Equal("sess-11-new"))

		// The stale deliver, copied before the newer park, must not delete
		// the newer entry when it discovers the supersede.
		stale := pendingPublication{
			key:           key,
			remediationID: "rr-11",
			sessionID:     "sess-11",
			snap:          completedSnap2896("rr-11", "sess-11"),
		}
		d.deliverPendingPublication(ctx, stale)

		Expect(pendingState2896(d)).To(HaveKey("rr-11"),
			"the supersede delete is identity-guarded: only the stale deliver's OWN entry may be discarded")
		Expect(pendingState2896(d)["rr-11"].sessionID).To(Equal("sess-11-new"))
		Expect(getAgentSession2896(ctx, cli, key).Status.Phase).To(Equal(agentsessionv1.AgentSessionPhaseInvestigating))
	})

	ginkgo.It("UT-KA-2896-012: an in-flight deliver blocks overlapping retries from double-consuming the budget", func() {
		knobs.failTerminalStatus.Store(true)
		d, cli, key := seed2896(knobs, "as-2896-012", "rr-12", "sess-12", nil)
		d.OnTerminal(completedSnap2896("rr-12", "sess-12"))

		// Simulate a deliver already in flight (retryPendingPublications
		// sets this flag under the lock when it copies the entry out).
		d.dispatchedMu.Lock()
		cur := d.pending["rr-12"]
		cur.delivering = true
		d.pending["rr-12"] = cur
		d.dispatchedMu.Unlock()

		d.retryPendingPublications(ctx, key)

		p := pendingState2896(d)["rr-12"]
		Expect(p.attempts).To(Equal(0),
			"an overlapping reconcile must not run a second deliver for an in-flight entry")
		Expect(p.delivering).To(BeTrue())
		Expect(getAgentSession2896(ctx, cli, key).Status.Phase).To(Equal(agentsessionv1.AgentSessionPhaseInvestigating))
	})

	ginkgo.It("UT-KA-2896-013: a stale park cannot clobber a newer attempt's pending entry, and a matching park refreshes its own", func() {
		knobs.failTerminalStatus.Store(true)
		d, _, key := seed2896(knobs, "as-2896-013", "rr-13", "sess-13", nil)

		// Newer attempt is current in the dispatched map and parks its own
		// snapshot.
		d.setDispatchedSessionID("rr-13", "sess-13-new")
		d.OnTerminal(completedSnap2896("rr-13", "sess-13-new"))
		Expect(pendingState2896(d)["rr-13"].sessionID).To(Equal("sess-13-new"))

		// A stale park copy for the OLD attempt (racing the newer
		// registration through OnTerminal's lookup-to-park window) must be
		// discarded, not overwrite the newer entry (OCR round 3).
		d.parkPendingPublication(key, completedSnap2896("rr-13", "sess-13"))
		Expect(pendingState2896(d)).To(HaveKey("rr-13"))
		Expect(pendingState2896(d)["rr-13"].sessionID).To(Equal("sess-13-new"),
			"the stale park is discarded; the newer attempt's pending entry survives")

		// A matching park refreshes its own entry (legitimate: OnTerminal
		// fires once per session, so this only re-parks the same snapshot).
		d.parkPendingPublication(key, completedSnap2896("rr-13", "sess-13-new"))
		Expect(pendingState2896(d)["rr-13"].sessionID).To(Equal("sess-13-new"))
	})

	ginkgo.It("UT-KA-2896-014: a UserDriving acknowledgement does not clear a concurrently parked cancellation snapshot", func() {
		// CodeRabbit PR #2915 review (major, data integrity): the
		// cancellation's terminal publication is the CR's only publisher
		// once parked; a UserDriving ack arriving after it (hook paused
		// mid-flight, cancellation force-cancel firing concurrently) must
		// not discard it.
		knobs.failTerminalStatus.Store(true)
		d, cli, key := seed2896(knobs, "as-2896-014", "rr-14", "sess-14", nil)

		// The cancellation snapshot parks (its write is faulted).
		d.OnTerminal(timeoutCancelledSnap2896("rr-14", "sess-14"))
		Expect(pendingState2896(d)).To(HaveKey("rr-14"))

		// The UserDriving hook completes its own successful write and
		// acknowledges.
		knobs.failTerminalStatus.Store(false)
		d.OnTerminal(session.TerminalSnapshot{
			SessionID:     "sess-14",
			RemediationID: "rr-14",
			Status:        session.StatusUserDriving,
		})

		Expect(pendingState2896(d)).To(HaveKey("rr-14"),
			"a UserDriving acknowledgement owns no pending machinery and must not clear another snapshot's publication")
		Expect(pendingState2896(d)["rr-14"].snap.Status).To(Equal(session.StatusCancelled))
		Expect(dispatchedState2896(d)).To(HaveKey("rr-14"),
			"pre-existing behavior: UserDriving never unregisters")
		got := getAgentSession2896(ctx, cli, key)
		Expect(got.Status.Interactive).To(BeTrue(), "the UserDriving write itself still landed")
	})

	ginkgo.It("UT-KA-2896-015: nextAttemptAt spaces retries one resync interval apart regardless of event bursts", func() {
		knobs.failTerminalStatus.Store(true)
		d, _, key := seed2896(knobs, "as-2896-015", "rr-15", "sess-15", nil)
		d.OnTerminal(completedSnap2896("rr-15", "sess-15"))

		// A freshly parked snapshot retries immediately (zero nextAttemptAt).
		d.retryPendingPublications(ctx, key)
		Expect(pendingState2896(d)["rr-15"].attempts).To(Equal(1),
			"the first retry is immediate for a fresh park")

		// An immediate second attempt -- what a burst of watch events would
		// produce -- is skipped: the budget is consumed at most once per
		// resync interval, never per event.
		d.retryPendingPublications(ctx, key)
		Expect(pendingState2896(d)["rr-15"].attempts).To(Equal(1),
			"an immediate retry inside the spacing window is skipped")

		// After the spacing window passes, the next attempt runs.
		time.Sleep(d.resyncInterval + 20*time.Millisecond)
		d.retryPendingPublications(ctx, key)
		Expect(pendingState2896(d)["rr-15"].attempts).To(Equal(2),
			"the next attempt runs once the resync spacing has elapsed")
	})

	ginkgo.It("UT-KA-2922-001: a lease takeover between the qualification check and the write-time fence no-ops the terminal write and parks", func() {
		// #2922 (BR-AA-KA-065.3/065.11): the qualification check observes
		// replica-a's ownership, the fence observes the flipped holder --
		// the exact check→write window a takeover could previously slip
		// through. The stale terminal outcome must not land on the CR.
		sink := &capturingLogSink2896{}
		knobs.fenceFlipHolder.Store(true)
		d, cli, key := seed2896(knobs, "as-2922-001", "rr-22-1", "sess-22-1", sink)

		d.OnTerminal(completedSnap2896("rr-22-1", "sess-22-1"))

		got := getAgentSession2896(ctx, cli, key)
		Expect(got.Status.Phase).To(Equal(agentsessionv1.AgentSessionPhaseInvestigating),
			"a former owner's terminal outcome must not land once the dispatch Lease is lost (#2922)")
		Expect(got.Status.Result).To(BeNil())
		Expect(pendingState2896(d)).To(HaveKey("rr-22-1"),
			"a fenced-off write is not acknowledged: the snapshot parks for retry")
		Expect(dispatchedState2896(d)).To(HaveKey("rr-22-1"),
			"the entry stays registered until acknowledged or superseded")
		Expect(sink.hasInfoContaining("status write fenced")).To(BeTrue(),
			"a fenced-off write must be observable (SOC2 CC7.2: distinguishable from an apiserver error)")
	})

	ginkgo.It("UT-KA-2922-002: the pending-retry deliver path is fenced; a takeover inside its check→write window keeps the write pending until superseded", func() {
		knobs.failTerminalStatus.Store(true)
		d, cli, key := seed2896(knobs, "as-2922-002", "rr-22-2", "sess-22-2", nil)
		d.OnTerminal(completedSnap2896("rr-22-2", "sess-22-2"))
		Expect(pendingState2896(d)).To(HaveKey("rr-22-2"))

		// Retry 1: the write fault has cleared, but the Lease flips inside
		// the deliver path's own check→write window.
		knobs.failTerminalStatus.Store(false)
		knobs.fenceFlipHolder.Store(true)
		d.retryPendingPublications(ctx, key)

		Expect(getAgentSession2896(ctx, cli, key).Status.Phase).To(Equal(agentsessionv1.AgentSessionPhaseInvestigating),
			"the fenced deliver must not land the stale snapshot")
		p := pendingState2896(d)["rr-22-2"]
		Expect(p.sessionID).To(Equal("sess-22-2"),
			"the unacknowledged publication stays pending")
		Expect(p.attempts).To(Equal(1),
			"the fenced-off deliver consumed one bounded-budget attempt")

		// Retry 2: the flipped holder is authoritative at qualification
		// time too -- a confirmed not-owner supersedes the pending
		// publication (pre-existing keep-entry behavior).
		knobs.fenceFlipHolder.Store(false)
		time.Sleep(d.resyncInterval + 20*time.Millisecond)
		d.retryPendingPublications(ctx, key)

		Expect(pendingState2896(d)).To(BeEmpty(),
			"a confirmed not-owner retry supersedes the pending publication")
		Expect(dispatchedState2896(d)).To(HaveKey("rr-22-2"),
			"pre-existing behavior: not-owner clears pending but keeps the dispatched entry")
		Expect(getAgentSession2896(ctx, cli, key).Status.Phase).To(Equal(agentsessionv1.AgentSessionPhaseInvestigating))
	})

	ginkgo.It("UT-KA-2922-003: an unresolvable fence keeps the publication pending and converges once ownership resolves again", func() {
		knobs.failTerminalStatus.Store(true)
		d, cli, key := seed2896(knobs, "as-2922-003", "rr-22-3", "sess-22-3", nil)
		d.OnTerminal(completedSnap2896("rr-22-3", "sess-22-3"))

		// Retry 1: the fence's Lease Get fails -- ownership unresolvable at
		// write time (tri-state unknown). The write must not land, and the
		// snapshot must park rather than be silently dropped.
		knobs.failTerminalStatus.Store(false)
		knobs.fenceFailGet.Store(true)
		d.retryPendingPublications(ctx, key)

		Expect(pendingState2896(d)).To(HaveKey("rr-22-3"),
			"unknown ownership at write time parks, never silently drops")
		Expect(getAgentSession2896(ctx, cli, key).Status.Phase).To(Equal(agentsessionv1.AgentSessionPhaseInvestigating))

		// Retry 2: the fault clears; the fenced write lands and the
		// handshake completes.
		knobs.fenceFailGet.Store(false)
		time.Sleep(d.resyncInterval + 20*time.Millisecond)
		d.retryPendingPublications(ctx, key)

		Expect(pendingState2896(d)).To(BeEmpty(),
			"the acknowledged write clears the pending publication")
		Expect(dispatchedState2896(d)).To(BeEmpty(),
			"the acknowledged write completes the unregister handshake")
		got := getAgentSession2896(ctx, cli, key)
		Expect(got.Status.Phase).To(Equal(agentsessionv1.AgentSessionPhaseCompleted))
		Expect(got.Status.Result).NotTo(BeNil())
	})

	ginkgo.It("UT-KA-2922-004: the fenced writer never blocks a legitimate owner's terminal write", func() {
		d, cli, key := seed2896(knobs, "as-2922-004", "rr-22-4", "sess-22-4", nil)

		d.OnTerminal(completedSnap2896("rr-22-4", "sess-22-4"))

		got := getAgentSession2896(ctx, cli, key)
		Expect(got.Status.Phase).To(Equal(agentsessionv1.AgentSessionPhaseCompleted),
			"the fence must re-establish, not contradict, the qualification check's ownership")
		Expect(got.Status.Result).NotTo(BeNil())
		Expect(pendingState2896(d)).To(BeEmpty())
		Expect(dispatchedState2896(d)).To(BeEmpty())
	})

	ginkgo.It("UT-KA-2922-005: a UserDriving interactive-hold write is never blocked by the fence (best-effort, no pending machinery)", func() {
		// CodeRabbit PR #2926 review: fencing the UserDriving branch would
		// create an UNRETRIED drop path for the interactive marker (the
		// hook fires once per winning transition and UserDriving owns no
		// pending machinery). The write must stay best-effort exactly as
		// pre-#2922: even when the fence's Lease Get cannot resolve, the
		// qualification check's owner confirmation stands and the marker
		// lands.
		knobs.fenceFailGet.Store(true)
		d, cli, key := seed2896(knobs, "as-2922-005", "rr-22-5", "sess-22-5", nil)

		d.OnTerminal(session.TerminalSnapshot{
			SessionID:     "sess-22-5",
			RemediationID: "rr-22-5",
			Status:        session.StatusUserDriving,
		})

		got := getAgentSession2896(ctx, cli, key)
		Expect(got.Status.Interactive).To(BeTrue(),
			"a qualified owner's interactive-hold marker must not be dropped by an unresolvable fence read")
		Expect(got.Status.Phase).To(Equal(agentsessionv1.AgentSessionPhaseInvestigating),
			"an interactive hold never writes a terminal phase")
		Expect(pendingState2896(d)).To(BeEmpty(),
			"UserDriving owns no pending machinery")
		Expect(dispatchedState2896(d)).To(HaveKey("rr-22-5"),
			"pre-existing behavior: UserDriving never unregisters")
	})

	ginkgo.It("UT-KA-2896-006: a StatusUserDriving snapshot is never parked and never unregisters the entry", func() {
		knobs.failTerminalStatus.Store(true)
		d, _, _ := seed2896(knobs, "as-2896-006", "rr-6", "sess-6", nil)

		d.OnTerminal(session.TerminalSnapshot{
			SessionID:     "sess-6",
			RemediationID: "rr-6",
			Status:        session.StatusUserDriving,
		})

		Expect(pendingState2896(d)).To(BeEmpty(),
			"an interactive hold is not terminal publication; it must not enter the pending machinery")
		Expect(dispatchedState2896(d)).To(HaveKey("rr-6"),
			"pre-existing behavior: UserDriving never unregisters")
	})

	ginkgo.It("UT-KA-2896-007: a permanently failing write exhausts bounded retries with an observable error and releases both maps", func() {
		sink := &capturingLogSink2896{}
		knobs.failTerminalStatus.Store(true)
		d, cli, key := seed2896(knobs, "as-2896-007", "rr-7", "sess-7", sink)

		d.OnTerminal(completedSnap2896("rr-7", "sess-7"))

		// CodeRabbit PR #2915 review (synchronization): drive each attempt
		// synchronously through retryPendingPublications -- a direct call
		// completes its deliver before returning -- spacing them past
		// nextAttemptAt so none is skipped; no timing assumption about
		// Reconcile's goroutine.
		for i := 0; i < maxPendingPublicationAttempts; i++ {
			time.Sleep(d.resyncInterval + 20*time.Millisecond)
			d.retryPendingPublications(ctx, key)
		}

		Expect(pendingState2896(d)).To(BeEmpty(),
			"a doomed publication must terminate at the bounded retry budget")
		Expect(dispatchedState2896(d)).To(BeEmpty())
		Expect(sink.hasErrorContaining("terminal publication retries exhausted")).To(BeTrue(),
			"the abandonment endpoint must be observable (fail-open safety)")
		Expect(getAgentSession2896(ctx, cli, key).Status.Phase).To(Equal(agentsessionv1.AgentSessionPhaseInvestigating))
	})

	ginkgo.It("UT-KA-2896-008: a stale snapshot whose CR carries a fresh SessionID is rejected by the identity guard and exhausts without landing", func() {
		knobs.failTerminalStatus.Store(true)
		d, cli, key := seed2896(knobs, "as-2896-008", "rr-8", "sess-8", nil)
		d.OnTerminal(completedSnap2896("rr-8", "sess-8"))
		knobs.failTerminalStatus.Store(false)

		// A dispatch-Lease recovery replaced the attempt on the CR, but this
		// replica's dispatched map still holds the old identity: the CR-side
		// identity guard must reject the stale snapshot at write time.
		as := getAgentSession2896(ctx, cli, key)
		as.Status.SessionID = "sess-8-new"
		Expect(cli.Status().Update(ctx, as)).To(Succeed())

		for i := 0; i < maxPendingPublicationAttempts; i++ {
			// Synchronous per-attempt drive, same rationale as
			// UT-KA-2896-007 (CodeRabbit PR #2915 review).
			time.Sleep(d.resyncInterval + 20*time.Millisecond)
			d.retryPendingPublications(ctx, key)
		}

		Expect(pendingState2896(d)).To(BeEmpty(),
			"an unlandable stale snapshot must exhaust and release, not retry forever")
		got := getAgentSession2896(ctx, cli, key)
		Expect(got.Status.Phase).To(Equal(agentsessionv1.AgentSessionPhaseInvestigating),
			"the stale snapshot must never terminalize the new attempt's CR")
		Expect(got.Status.Result).To(BeNil())
	})

	ginkgo.It("UT-KA-2896-009: tri-state lease ownership -- unresolvable parks, confirmed not-owner does not", func() {
		// Confirmed not-owner: the dispatch Lease does not exist at all, so
		// ownership is known-false and the snapshot is superseded, not parked.
		knobs.failTerminalStatus.Store(true)
		d, cli, _ := seed2896(knobs, "as-2896-009", "rr-9", "sess-9", nil)
		Expect(cli.Delete(ctx, &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: dispatchLeaseName("as-2896-009"), Namespace: "test-ns"}})).To(Succeed())

		d.OnTerminal(completedSnap2896("rr-9", "sess-9"))
		Expect(pendingState2896(d)).To(BeEmpty(),
			"a confirmed not-owner outcome is a supersede, not a pending publication")
		Expect(dispatchedState2896(d)).To(HaveKey("rr-9"),
			"pre-existing behavior: not-owner skips the write and keeps the entry")

		// Unresolvable: the Lease Get fails, so ownership is unknown and the
		// snapshot must be parked rather than silently dropped.
		knobs.failLeaseGet.Store(true)
		d.OnTerminal(completedSnap2896("rr-9", "sess-9"))
		Expect(pendingState2896(d)).To(HaveKey("rr-9"),
			"an unresolvable lease check parks the snapshot (tri-state unknown)")
	})
})

// capturingLogSink2896 follows the house pattern
// (cancel_on_timeout_log_2815_test.go's capturingLogSink2815), extended with
// Error-level capture for the abandonment endpoint. Mutex-guarded: the
// retry goroutine and considerAgentSession's dispatch goroutines log
// concurrently (-race clean). Entries carry their level so level-specific
// probes (hasErrorContaining/hasInfoContaining) never silently match the
// other level's logs (adversarial-review finding: an Info assertion must
// not pass on an Error log).
type capturingLogSink2896 struct {
	mu      sync.Mutex
	entries []capturingLogEntry2896
}

type capturingLogEntry2896 struct {
	errorLevel bool
	msg        string
}

func (c *capturingLogSink2896) Init(_ logr.RuntimeInfo) {}

func (c *capturingLogSink2896) Enabled(_ int) bool { return true }

func (c *capturingLogSink2896) Info(_ int, msg string, _ ...interface{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = append(c.entries, capturingLogEntry2896{msg: msg})
}

func (c *capturingLogSink2896) Error(_ error, msg string, _ ...interface{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = append(c.entries, capturingLogEntry2896{errorLevel: true, msg: msg})
}

func (c *capturingLogSink2896) WithValues(_ ...interface{}) logr.LogSink { return c }

func (c *capturingLogSink2896) WithName(_ string) logr.LogSink { return c }

func (c *capturingLogSink2896) hasErrorContaining(substr string) bool {
	return c.hasContaining(substr, true)
}

func (c *capturingLogSink2896) hasInfoContaining(substr string) bool {
	return c.hasContaining(substr, false)
}

func (c *capturingLogSink2896) hasContaining(substr string, errorLevel bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, e := range c.entries {
		if e.errorLevel == errorLevel && strings.Contains(e.msg, substr) {
			return true
		}
	}
	return false
}
