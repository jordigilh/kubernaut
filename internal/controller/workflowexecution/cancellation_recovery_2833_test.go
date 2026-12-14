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

package workflowexecution

// Issue #2833 CodeRabbit remediation lanes A1/A2/A3 (rev 3 plan):
// scenario tests for the matured transition-audit recovery protocol
// (BR-AUDIT-005 / ADR-032, SOC2 CC7.2 reconstruction completeness,
// FedRAMP AU-2/AU-3, fail-open observability).
//
//   - A1 (UT-WFE-2833-101/102/104): the pending recovery record is part of
//     the SAME status write that commits the phase — a simulated
//     status-commit+audit double failure still leaves the predecessor
//     durably recoverable; the retry re-emits the SAME deterministic event
//     (the DS idempotency registry dedups on event_id ALONE — its primary
//     key — without double-storing) and flips the condition true.
//   - A2 (UT-WFE-2833-103a/103b): the terminal Unrecoverable alarm applies
//     ONLY to an absent condition (mid-flight upgrade); an empty-message
//     Failed condition is a RECORDED empty predecessor and is retried.
//   - A3 (UT-WFE-2833-105..108): the pending-flush rule holds a NEW commit
//     when flushing the pending pair fails; a successful flush lets the
//     normal commit replace the pending record; the hoisted retry is
//     non-fatal (cancellation continues) and an exhausted-budget Cancelling
//     WFE still gets a bounded requeue when the retry fails.

import (
	"context"
	"errors"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	workflowexecutionv1alpha1 "github.com/jordigilh/kubernaut/api/workflowexecution/v1alpha1"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	"github.com/jordigilh/kubernaut/pkg/shared/cancellation"
	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"
	weconditions "github.com/jordigilh/kubernaut/pkg/workflowexecution"
	weaudit "github.com/jordigilh/kubernaut/pkg/workflowexecution/audit"
	"github.com/jordigilh/kubernaut/pkg/workflowexecution/executor"
)

// controllableTransitionAuditStore fails the first N StoreAudit calls, then
// succeeds — simulating a transient DS outage across the recovery protocol.
// failOnCalls individually fails specific 0-based call indexes (nil disables
// the per-call mode), letting a spec recover the outage BETWEEN two calls
// (e.g. first commit fails, pending flush succeeds, next audit fails).
type controllableTransitionAuditStore struct {
	events      []*ogenclient.AuditEventRequest
	failFirst   int
	failOnCalls map[int]bool
	call        int
}

func (s *controllableTransitionAuditStore) StoreAudit(_ context.Context, event *ogenclient.AuditEventRequest) error {
	cp := *event
	s.events = append(s.events, &cp)
	idx := s.call
	s.call++
	if s.failOnCalls != nil {
		if s.failOnCalls[idx] {
			return errors.New("simulated DS outage")
		}
		return nil
	}
	if s.failFirst > 0 {
		s.failFirst--
		return errors.New("simulated DS outage")
	}
	return nil
}

func (s *controllableTransitionAuditStore) Close() error                { return nil }
func (s *controllableTransitionAuditStore) Flush(context.Context) error { return nil }

var _ = Describe("Phase-transition audit recovery protocol (Issue #2833 remediation A1/A2/A3, BR-AUDIT-005, ADR-032, CC7.2)", func() {
	var (
		ctx        context.Context
		wfe        *workflowexecutionv1alpha1.WorkflowExecution
		store      *controllableTransitionAuditStore
		reconciler *WorkflowExecutionReconciler
	)

	newReconciledWFE := func(name string) *workflowexecutionv1alpha1.WorkflowExecution {
		return &workflowexecutionv1alpha1.WorkflowExecution{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
				UID:       types.UID("recovery-uid-2833"),
			},
			Spec: workflowexecutionv1alpha1.WorkflowExecutionSpec{
				TargetResource: "default/apps/v1/Deployment/test-app",
			},
			Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{
				Phase: workflowexecutionv1alpha1.PhaseRunning,
			},
		}
	}

	BeforeEach(func() {
		ctx = context.Background()
		wfe = newReconciledWFE("wfe-recovery-2833")
		store = &controllableTransitionAuditStore{}
		scheme := runtime.NewScheme()
		Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())
		reconciler = &WorkflowExecutionReconciler{
			Client:       fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(wfe).Build(),
			AuditManager: weaudit.NewManager(store, logr.Discard()),
		}
		Expect(reconciler.Client.Create(ctx, wfe)).To(Succeed())
	})

	commitTransitionTo := func(phase string) error {
		fetched := wfe.DeepCopy()
		Expect(reconciler.Client.Get(ctx, types.NamespacedName{Name: wfe.Name, Namespace: wfe.Namespace}, fetched)).To(Succeed())
		before := fetched.DeepCopy().Status
		fetched.Status.Phase = phase
		return reconciler.updateCancellationStatus(ctx, fetched, before)
	}

	// commitTransitionToWithCompletion simulates the reachable double-failure
	// window: applyStopVerification has ALREADY set the NEW transition's
	// CompletionTime in memory (for an about-to-commit Cancelled) when the
	// pending flush runs — the flush emission must still carry predecessor-era
	// timing (review round 1, finding 4).
	commitTransitionToWithCompletion := func(phase string) error {
		fetched := wfe.DeepCopy()
		Expect(reconciler.Client.Get(ctx, types.NamespacedName{Name: wfe.Name, Namespace: wfe.Namespace}, fetched)).To(Succeed())
		before := fetched.DeepCopy().Status
		fetched.Status.Phase = phase
		now := metav1.Now()
		fetched.Status.CompletionTime = &now
		return reconciler.updateCancellationStatus(ctx, fetched, before)
	}

	commitCancellingTransition := func() error {
		return commitTransitionTo(workflowexecutionv1alpha1.PhaseCancelling)
	}

	// wfeFetched re-reads the live WFE from the fake client so condition
	// assertions observe durable state, not stale in-memory copies.
	wfeFetched := func() *workflowexecutionv1alpha1.WorkflowExecution {
		fetched := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(reconciler.Client.Get(ctx, types.NamespacedName{Name: wfe.Name, Namespace: wfe.Namespace}, fetched)).To(Succeed())
		return fetched
	}

	transitionEventPayload := func(event *ogenclient.AuditEventRequest) ogenclient.WorkflowExecutionAuditPayload {
		payload, ok := event.EventData.GetWorkflowExecutionAuditPayload()
		Expect(ok).To(BeTrue(), "event data must decode as the WorkflowExecutionAuditPayload union member")
		return payload
	}

	It("UT-WFE-2833-101: audit failure at commit time -> the pending recovery condition is ALREADY persisted with the phase (atomic pending record)", func() {
		store.failFirst = 1

		err := commitCancellingTransition()
		Expect(err).NotTo(Succeed(),
			"an ADR-032 mandatory audit failure must fail observably, never pass silently")

		// A1 atomicity: the phase AND the recovery record landed in the SAME
		// status write — a subsequent condition-write failure could never
		// strand the predecessor (the pre-A1 loss window).
		fetched := wfeFetched()
		Expect(fetched.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhaseCancelling),
			"the phase commit is durable even though the mandatory audit failed")
		cond := weconditions.GetCondition(fetched, weconditions.ConditionTransitionAuditRecorded)
		Expect(cond).NotTo(BeNil(), "the failure must persist a PhaseTransitionAuditRecorded condition")
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(weconditions.ReasonTransitionAuditFailed))
		Expect(cond.Message).To(Equal(workflowexecutionv1alpha1.PhaseRunning),
			"the condition message must carry the pre-transition phase so the retry re-emits the SAME deterministic event")
	})

	It("UT-WFE-2833-102: retry after recovery re-emits the identical deterministic event and flips the condition true", func() {
		store.failFirst = 1
		Expect(commitCancellingTransition()).NotTo(Succeed())

		// Second pass: DS is back. The hoisted retry path must succeed with
		// the SAME event (deterministic ID on the phase pair) and repair the
		// condition.
		Expect(reconciler.retryUnrecordedTransitionAudit(ctx, wfeFetched(), logr.Discard())).To(Succeed())

		Expect(store.events).To(HaveLen(2), "both attempts captured")
		Expect(store.events[0].EventID).To(Equal(store.events[1].EventID),
			"BUSINESS OUTCOME: the re-emitted event has the identical deterministic ID (phase pair keyed) — DS claimAuditEventID dedups it without double-storing or advancing the hash chain")
		cond := weconditions.GetCondition(wfeFetched(), weconditions.ConditionTransitionAuditRecorded)
		Expect(cond.Status).To(Equal(metav1.ConditionTrue),
			"the mandatory event is now durably recorded — the recovery contract is fulfilled")
	})

	It("UT-WFE-2833-103a: ABSENT condition on a committed Cancelling phase -> terminal unrecoverable alarm, warn once, no fabricated pair", func() {
		// After A1, a Cancelling/Cancelled WFE with NO condition can only be
		// a pre-A1 mid-flight upgrade: the predecessor is unrecoverable.
		fetched := wfeFetched()
		fetched.Status.Phase = workflowexecutionv1alpha1.PhaseCancelling
		Expect(reconciler.Client.Status().Update(ctx, fetched)).To(Succeed())

		Expect(reconciler.retryUnrecordedTransitionAudit(ctx, wfeFetched(), logr.Discard())).To(Succeed(),
			"unrecoverable is a terminal state, not a reconcile error — the condition reason is the alarm")

		cond := weconditions.GetCondition(wfeFetched(), weconditions.ConditionTransitionAuditRecorded)
		Expect(cond.Reason).To(Equal(weconditions.ReasonTransitionAuditUnrecoverable),
			"the unrecoverable state must be distinguishable from the retryable one — for an ADR-032 mandatory event this difference is the alarm")
		Expect(store.events).To(BeEmpty(), "no fabricated previous phase is ever emitted")

		// Idempotent on subsequent reconciles: no more writes, no more events.
		Expect(reconciler.retryUnrecordedTransitionAudit(ctx, wfeFetched(), logr.Discard())).To(Succeed())
		Expect(store.events).To(BeEmpty())
	})

	It("UT-WFE-2833-103b: Failed condition with an EMPTY message is a recorded empty predecessor — retried with previous_phase unset", func() {
		// A2 (CodeRabbit #4905414481): the transition committed from no phase
		// (RO-created WFE, empty predecessor); the empty message IS the
		// recorded value, never a loss.
		fetched := wfeFetched()
		fetched.Status.Phase = workflowexecutionv1alpha1.PhaseCancelling
		weconditions.SetCondition(fetched, weconditions.ConditionTransitionAuditRecorded,
			metav1.ConditionFalse, weconditions.ReasonTransitionAuditFailed, "")
		Expect(reconciler.Client.Status().Update(ctx, fetched)).To(Succeed())

		Expect(reconciler.retryUnrecordedTransitionAudit(ctx, wfeFetched(), logr.Discard())).To(Succeed(),
			"an empty predecessor is retryable — the builder omits previous_phase instead of fabricating one")

		Expect(store.events).To(HaveLen(1))
		payload := transitionEventPayload(store.events[0])
		Expect(string(payload.Phase)).To(Equal(workflowexecutionv1alpha1.PhaseCancelling))
		Expect(payload.PreviousPhase.IsSet()).To(BeFalse(),
			"an absent value, never a fabricated one — the recorded predecessor was empty")
		cond := weconditions.GetCondition(wfeFetched(), weconditions.ConditionTransitionAuditRecorded)
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	})

	It("UT-WFE-2833-104: nil AuditManager on a committed transition fails loudly AND persists the pending recovery record", func() {
		reconciler.AuditManager = nil

		Expect(commitCancellingTransition()).NotTo(Succeed(),
			"a misconfigured controller must never silently skip a mandatory event (review finding #8)")

		fetched := wfeFetched()
		Expect(fetched.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhaseCancelling))
		cond := weconditions.GetCondition(fetched, weconditions.ConditionTransitionAuditRecorded)
		Expect(cond).NotTo(BeNil(),
			"the A1 atomic pending record survives the nil-manager failure — a later once-configured retry can recover")
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(weconditions.ReasonTransitionAuditFailed))
		Expect(cond.Message).To(Equal(workflowexecutionv1alpha1.PhaseRunning))
	})

	It("UT-WFE-2833-105: pending flush BEFORE the next transition — a failed flush holds the NEW commit and the pending record survives", func() {
		// First transition Running→Cancelling: audit fails once, the pending
		// record (message=Running) is durably committed with the phase.
		store.failFirst = 5
		Expect(commitCancellingTransition()).NotTo(Succeed())
		Expect(store.events).To(HaveLen(1))

		// NEW transition Cancelling→Cancelled while the pending condition is
		// False: the flush of the pending pair must fail observably and the
		// new commit must be HELD (fatal error, ADR-032).
		err := commitTransitionToWithCompletion(workflowexecutionv1alpha1.PhaseCancelled)
		Expect(err).NotTo(Succeed(),
			"a failed pending flush must hold the new commit — overwriting the single condition slot would permanently drop the pending pair")

		Expect(err.Error()).To(ContainSubstring("flush pending phase-transition audit"))

		fetched := wfeFetched()
		Expect(fetched.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhaseCancelling),
			"the Cancelled commit is held — the durable phase is still the pending transition's destination")
		cond := weconditions.GetCondition(fetched, weconditions.ConditionTransitionAuditRecorded)
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Message).To(Equal(workflowexecutionv1alpha1.PhaseRunning),
			"the pending record survives the failed flush untouched")

		// The flush attempt is the PENDING pair, keyed identically to the
		// original commit's emission — and carries the explicit current
		// phase (Cancelling), NOT the in-memory uncommitted Cancelled.
		Expect(store.events).To(HaveLen(2))
		Expect(store.events[1].EventID).To(Equal(store.events[0].EventID),
			"the flushed event keys on the same deterministic (previous, current) pair as the original emission — DS dedups the collision harmlessly")
		flushPayload := transitionEventPayload(store.events[1])
		Expect(string(flushPayload.Phase)).To(Equal(workflowexecutionv1alpha1.PhaseCancelling),
			"explicit-phase emission: the flush pair is (Running→Cancelling), never (Running→Cancelled)")
		Expect(flushPayload.PreviousPhase.IsSet()).To(BeTrue())
		Expect(string(flushPayload.PreviousPhase.Value)).To(Equal(workflowexecutionv1alpha1.PhaseRunning))
		Expect(flushPayload.CompletedAt.IsSet()).To(BeFalse(),
			"AU-3 pair fidelity (finding 4): the pending-pair event carries predecessor-era timing — the in-memory CompletionTime of the not-yet-committed Cancelled transition must not leak into it")
	})

	It("UT-WFE-2833-106: successful flush lets the new commit proceed and the pending record is REPLACED with the new transition's pair", func() {
		// DS is down for the first commit (call 0), recovers for the pending
		// flush (call 1), and is down again for the new transition's own
		// audit (call 2).
		store.failOnCalls = map[int]bool{0: true, 2: true}
		Expect(commitCancellingTransition()).NotTo(Succeed())
		Expect(store.events).To(HaveLen(1))

		err2 := commitTransitionToWithCompletion(workflowexecutionv1alpha1.PhaseCancelled)
		Expect(err2).NotTo(Succeed(),
			"the new transition's own audit failure is still fatal (first-attempt discipline)")

		// The flush emitted the pending pair (Running→Cancelling) with the
		// same deterministic event ID; the new audit emitted the NEW pair.
		Expect(store.events).To(HaveLen(3))
		Expect(store.events[1].EventID).To(Equal(store.events[0].EventID))
		flushPayload := transitionEventPayload(store.events[1])
		Expect(string(flushPayload.Phase)).To(Equal(workflowexecutionv1alpha1.PhaseCancelling))
		Expect(flushPayload.CompletedAt.IsSet()).To(BeFalse(),
			"AU-3 pair fidelity: the flushed pending pair keeps predecessor-era timing")
		newPayload := transitionEventPayload(store.events[2])
		Expect(string(newPayload.PreviousPhase.Value)).To(Equal(workflowexecutionv1alpha1.PhaseCancelling))
		Expect(string(newPayload.Phase)).To(Equal(workflowexecutionv1alpha1.PhaseCancelled))
		Expect(newPayload.CompletedAt.IsSet()).To(BeTrue(),
			"the NEW pair's own event carries the new transition's timing — the snapshot correction is scoped to the flush emission alone")

		// The Cancelled commit landed; the atomic pending write replaced the
		// old pending record with the NEW transition's predecessor.
		fetched := wfeFetched()
		Expect(fetched.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhaseCancelled))
		cond := weconditions.GetCondition(fetched, weconditions.ConditionTransitionAuditRecorded)
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Message).To(Equal(workflowexecutionv1alpha1.PhaseCancelling),
			"the pending record now carries the NEW transition's predecessor for the next retry")

		// Recovery: DS is back — the retry re-emits the new pair and flips
		// the condition true.
		Expect(reconciler.retryUnrecordedTransitionAudit(ctx, wfeFetched(), logr.Discard())).To(Succeed())
		Expect(store.events).To(HaveLen(4))
		Expect(store.events[3].EventID).To(Equal(store.events[2].EventID))
		cond = weconditions.GetCondition(wfeFetched(), weconditions.ConditionTransitionAuditRecorded)
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	})

	Describe("hoisted retry is non-fatal (A3, CodeRabbit #4905414488)", func() {
		var (
			parent           *remediationv1.RemediationRequest
			executorMock     *cancellationExecutor
			newCancellingWFE func(name string, retryCount int32) *workflowexecutionv1alpha1.WorkflowExecution
		)

		BeforeEach(func() {
			scheme := runtime.NewScheme()
			Expect(remediationv1.AddToScheme(scheme)).To(Succeed())
			Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())

			parent = &remediationv1.RemediationRequest{
				ObjectMeta: metav1.ObjectMeta{Name: "rr-audit-outage", Namespace: "system", UID: types.UID("rr-audit-outage-uid")},
				Status:     remediationv1.RemediationRequestStatus{OverallPhase: remediationv1.PhaseCancelling},
			}
			executorMock = &cancellationExecutor{verification: executor.StopVerification{State: executor.StopStateRunning, Message: "job still active"}}
			registry := executor.NewRegistry()
			registry.Register("job", executorMock)

			newCancellingWFE = func(name string, retryCount int32) *workflowexecutionv1alpha1.WorkflowExecution {
				w := &workflowexecutionv1alpha1.WorkflowExecution{
					ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "system", Finalizers: []string{FinalizerName}},
					Spec: workflowexecutionv1alpha1.WorkflowExecutionSpec{
						RemediationRequestRef: corev1.ObjectReference{Name: parent.Name, Namespace: parent.Namespace, UID: parent.UID},
						WorkflowRef:           workflowexecutionv1alpha1.WorkflowRef{WorkflowSnapshot: sharedtypes.WorkflowSnapshot{ExecutionEngine: "job"}},
					},
					Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{
						Phase:                  workflowexecutionv1alpha1.PhaseCancelling,
						CancellationRetryCount: retryCount,
					},
				}
				// The cancellation condition reflects the durable retry state
				// (set by production code on every recorded attempt).
				cancellation.SetFailed(&w.Status.Conditions, 1, "backend termination not yet verified")
				// The A1 pending transition-audit record from the committed
				// Running→Cancelling transition.
				weconditions.SetCondition(w, weconditions.ConditionTransitionAuditRecorded,
					metav1.ConditionFalse, weconditions.ReasonTransitionAuditFailed, workflowexecutionv1alpha1.PhaseRunning)
				return w
			}
		})

		It("UT-WFE-2833-107: a failed hoisted retry does NOT abort cancellation — stop verification continues and requeues", func() {
			store.failFirst = 10
			w := newCancellingWFE("wfe-audit-outage-continue", 1)
			scheme := runtime.NewScheme()
			Expect(remediationv1.AddToScheme(scheme)).To(Succeed())
			Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(parent, w).WithStatusSubresource(parent, w).Build()
			registry := executor.NewRegistry()
			registry.Register("job", executorMock)
			r := &WorkflowExecutionReconciler{
				Client:             c,
				ExecutorRegistry:   registry,
				ExecutionNamespace: "system",
				AuditManager:       weaudit.NewManager(store, logr.Discard()),
				Recorder:           record.NewFakeRecorder(8),
			}

			result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: w.Name, Namespace: w.Namespace}})
			Expect(err).NotTo(HaveOccurred(),
				"A3: the hoisted audit retry failure is non-fatal — a fatal return stalled cancellation during a DS outage")

			Expect(executorMock.stopCalls).To(Equal(1),
				"BUSINESS OUTCOME: backend stop verification progressed despite the audit outage")
			Expect(result.RequeueAfter).To(BeNumerically(">", 0),
				"the cancellation backoff schedule drives the next attempt")

			var got workflowexecutionv1alpha1.WorkflowExecution
			Expect(c.Get(ctx, types.NamespacedName{Name: w.Name, Namespace: w.Namespace}, &got)).To(Succeed())
			Expect(got.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhaseCancelling))
			cond := weconditions.GetCondition(&got, weconditions.ConditionTransitionAuditRecorded)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionFalse),
				"the pending record survives for the next retry while cancellation progresses")
		})

		It("UT-WFE-2833-108: an exhausted-budget Cancelling WFE still requeues (bounded) when the hoisted retry fails", func() {
			// F-04: exhaustion returns handled WITHOUT error and GenerationChangedPredicate
			// filters status-only updates — without the bounded requeue the
			// pending condition would stall at False forever.
			store.failFirst = 10
			w := newCancellingWFE("wfe-audit-outage-exhausted", cancellation.MaxCancellationRetries)
			scheme := runtime.NewScheme()
			Expect(remediationv1.AddToScheme(scheme)).To(Succeed())
			Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(parent, w).WithStatusSubresource(parent, w).Build()
			r := &WorkflowExecutionReconciler{
				Client:             c,
				ExecutionNamespace: "system",
				AuditManager:       weaudit.NewManager(store, logr.Discard()),
				Recorder:           record.NewFakeRecorder(8),
			}

			result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: w.Name, Namespace: w.Namespace}})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(transitionAuditRequeueInterval),
				"F-04 bounded requeue: the only requeue source for an exhausted Cancelling WFE whose audit retry failed")
			Expect(executorMock.stopCalls).To(Equal(0), "an exhausted budget never calls the backend again")

			var got workflowexecutionv1alpha1.WorkflowExecution
			Expect(c.Get(ctx, types.NamespacedName{Name: w.Name, Namespace: w.Namespace}, &got)).To(Succeed())
			Expect(got.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhaseCancelling))
			cond := weconditions.GetCondition(&got, weconditions.ConditionTransitionAuditRecorded)
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		})
	})
})

var _ = Describe("Terminal phase preservation on stop-verification exhaustion (Issue #2833 remediation A4, CodeRabbit #4905414496)", func() {
	var (
		ctx context.Context
	)

	BeforeEach(func() {
		ctx = context.Background()
	})

	buildDeletingWFE := func(name, phase string) *workflowexecutionv1alpha1.WorkflowExecution {
		deletionTime := metav1.Now()
		w := &workflowexecutionv1alpha1.WorkflowExecution{
			ObjectMeta: metav1.ObjectMeta{
				Name:              name,
				Namespace:         "system",
				DeletionTimestamp: &deletionTime,
				Finalizers:        []string{FinalizerName},
			},
			Spec: workflowexecutionv1alpha1.WorkflowExecutionSpec{
				WorkflowRef: workflowexecutionv1alpha1.WorkflowRef{WorkflowSnapshot: sharedtypes.WorkflowSnapshot{ExecutionEngine: "job"}},
			},
			Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{
				Phase:                  phase,
				ExecutionRef:           &corev1.LocalObjectReference{Name: "job-1"},
				CancellationRetryCount: workflowExecutionCancellationMaxRetries - 1,
			},
		}
		return w
	}

	runExhaustedDelete := func(w *workflowexecutionv1alpha1.WorkflowExecution, st *controllableTransitionAuditStore) (client.Client, error) {
		scheme := runtime.NewScheme()
		Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(w).WithObjects(w).Build()
		executorMock := &cancellationExecutor{verification: executor.StopVerification{State: executor.StopStateRunning, Message: "job still active"}}
		registry := executor.NewRegistry()
		registry.Register("job", executorMock)
		r := &WorkflowExecutionReconciler{
			Client:             c,
			ExecutorRegistry:   registry,
			ExecutionNamespace: "system",
			AuditManager:       weaudit.NewManager(st, logr.Discard()),
			Recorder:           record.NewFakeRecorder(8),
		}
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: w.Name, Namespace: w.Namespace}})
		return c, err
	}

	fetchWFE := func(c client.Client, name string) *workflowexecutionv1alpha1.WorkflowExecution {
		fetched := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(c.Get(ctx, types.NamespacedName{Name: name, Namespace: "system"}, fetched)).To(Succeed())
		return fetched
	}

	It("UT-WFE-2833-109: a TERMINAL WFE keeps its terminal phase when delete stop-verification exhausts — no false Completed→Cancelling trajectory", func() {
		store := &controllableTransitionAuditStore{}
		w := buildDeletingWFE("wfe-terminal-exhausted", workflowexecutionv1alpha1.PhaseCompleted)
		c, err := runExhaustedDelete(w, store)
		Expect(err).NotTo(HaveOccurred())

		fetched := fetchWFE(c, w.Name)
		Expect(fetched.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhaseCompleted),
			"BUSINESS OUTCOME: the business outcome (Completed) is preserved — a Cancelling overwrite would emit a false trajectory and fail the reconstruction closed")
		Expect(cancellation.IsFailed(fetched.Status.Conditions)).To(BeTrue(),
			"the failed stop verification is recorded in the existing cancellation condition")
		Expect(fetched.Status.FailureReason).NotTo(BeEmpty())
		Expect(fetched.Finalizers).To(ContainElement(FinalizerName),
			"the deletion finalizer is retained — the backend was never verified stopped")
		Expect(store.events).To(BeEmpty(),
			"no transition event is emitted: the terminal phase was never overwritten, so no false pair can exist in the reconstruction")
	})
	It("UT-WFE-2833-110: a NONTERMINAL WFE still enters Cancelling with its transition audited on the same exhaustion path", func() {
		store := &controllableTransitionAuditStore{}
		w := buildDeletingWFE("wfe-running-exhausted", workflowexecutionv1alpha1.PhaseRunning)
		c, err := runExhaustedDelete(w, store)
		Expect(err).NotTo(HaveOccurred())

		fetched := fetchWFE(c, w.Name)
		Expect(fetched.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhaseCancelling),
			"nonterminal WFEs retain current behavior (enter Cancelling)")
		Expect(cancellation.IsFailed(fetched.Status.Conditions)).To(BeTrue())
		Expect(store.events).To(HaveLen(1),
			"the Running→Cancelling commit emits exactly one transition event")
		payload, ok := store.events[0].EventData.GetWorkflowExecutionAuditPayload()
		Expect(ok).To(BeTrue())
		Expect(string(payload.PreviousPhase.Value)).To(Equal(workflowexecutionv1alpha1.PhaseRunning))
		Expect(string(payload.Phase)).To(Equal(workflowexecutionv1alpha1.PhaseCancelling))
	})
})

var _ = Describe("Finalizer-removal gate for pending transition audit (Issue #2837 C3 G1, CodeRabbit #4906316282, BR-AUDIT-005, ADR-032, CC7.2)", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	// buildDeletingWFE builds a Cancelling/Cancelled WFE under active
	// deletion whose backend never existed (pre-execution FailureDetails) —
	// stop verification and executor cleanup are skipped, so the spec
	// exercises the finalizer-removal gate directly (the single write-set
	// site) without standing up the executor lane.
	buildDeletingWFE := func(name string) *workflowexecutionv1alpha1.WorkflowExecution {
		deletionTime := metav1.Now()
		return &workflowexecutionv1alpha1.WorkflowExecution{
			ObjectMeta: metav1.ObjectMeta{
				Name:              name,
				Namespace:         "system",
				DeletionTimestamp: &deletionTime,
				Finalizers:        []string{FinalizerName},
			},
			Spec: workflowexecutionv1alpha1.WorkflowExecutionSpec{
				TargetResource: "default/apps/v1/Deployment/test-app",
			},
			Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{
				Phase: workflowexecutionv1alpha1.PhaseCancelled,
				FailureDetails: &workflowexecutionv1alpha1.FailureDetails{
					WasExecutionFailure: false,
				},
			},
		}
	}

	// runDeleteReconcile drives ReconcileDelete through the production
	// entry point (backendStopVerified=false — executionNeverCreatedBackend
	// skips the stop lane) and returns the live client, the in-memory WFE
	// handed to ReconcileDelete, and the call error.
	runDeleteReconcile := func(w *workflowexecutionv1alpha1.WorkflowExecution, st *controllableTransitionAuditStore) (client.Client, *workflowexecutionv1alpha1.WorkflowExecution, error) {
		scheme := runtime.NewScheme()
		Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(w).WithObjects(w).Build()
		r := &WorkflowExecutionReconciler{
			Client:             c,
			ExecutionNamespace: "system",
			AuditManager:       weaudit.NewManager(st, logr.Discard()),
			Recorder:           record.NewFakeRecorder(8),
		}
		fetched := w.DeepCopy()
		Expect(c.Get(ctx, types.NamespacedName{Name: w.Name, Namespace: w.Namespace}, fetched)).To(Succeed())
		_, err := r.ReconcileDelete(ctx, fetched)
		return c, fetched, err
	}

	fetchWFE := func(c client.Client, name string) *workflowexecutionv1alpha1.WorkflowExecution {
		fetched := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(c.Get(ctx, types.NamespacedName{Name: name, Namespace: "system"}, fetched)).To(Succeed())
		return fetched
	}

	It("UT-WFE-2833-111: deletion is HELD while the pending audit is Failed and the flush fails — finalizer intact, error returned", func() {
		store := &controllableTransitionAuditStore{failFirst: 5}
		w := buildDeletingWFE("wfe-gate-held")
		weconditions.SetCondition(w, weconditions.ConditionTransitionAuditRecorded,
			metav1.ConditionFalse, weconditions.ReasonTransitionAuditFailed, workflowexecutionv1alpha1.PhaseRunning)

		c, _, err := runDeleteReconcile(w, store)
		Expect(err).NotTo(Succeed(),
			"BUSINESS OUTCOME: a failed flush must hold the deletion observably — removing the finalizer would delete the ONLY durable recovery record for the mandatory transition event")
		Expect(err.Error()).To(ContainSubstring("flush pending phase-transition audit"))

		fetched := fetchWFE(c, w.Name)
		Expect(fetched.Finalizers).To(ContainElement(FinalizerName),
			"the finalizer — and with it the recovery record — survives the hold")

		// The belt-and-braces flush attempted the pending pair
		// (Running -> Cancelled) with the same deterministic event id the
		// hoisted retry keys — DS dedups the collision harmlessly.
		Expect(store.events).To(HaveLen(1))
		payload, ok := store.events[0].EventData.GetWorkflowExecutionAuditPayload()
		Expect(ok).To(BeTrue())
		Expect(string(payload.PreviousPhase.Value)).To(Equal(workflowexecutionv1alpha1.PhaseRunning))
		Expect(string(payload.Phase)).To(Equal(workflowexecutionv1alpha1.PhaseCancelled))

		cond := weconditions.GetCondition(fetched, weconditions.ConditionTransitionAuditRecorded)
		Expect(cond.Status).To(Equal(metav1.ConditionFalse),
			"the pending record survives the failed gate flush untouched")
	})

	It("UT-WFE-2833-112: deletion proceeds after a successful gate flush — finalizer removed", func() {
		store := &controllableTransitionAuditStore{}
		w := buildDeletingWFE("wfe-gate-flushed")
		weconditions.SetCondition(w, weconditions.ConditionTransitionAuditRecorded,
			metav1.ConditionFalse, weconditions.ReasonTransitionAuditFailed, workflowexecutionv1alpha1.PhaseRunning)

		c, removed, err := runDeleteReconcile(w, store)
		Expect(err).NotTo(HaveOccurred(),
			"the flush repaired the pending pair — nothing blocks the deletion anymore")

		Expect(removed.Finalizers).To(BeEmpty(),
			"BUSINESS OUTCOME: the finalizer is removed only AFTER the mandatory event durably landed")
		Expect(c.Get(ctx, types.NamespacedName{Name: w.Name, Namespace: "system"}, &workflowexecutionv1alpha1.WorkflowExecution{})).NotTo(Succeed(),
			"with the finalizer gone the deletion completes — the object is removed")

		Expect(store.events).To(HaveLen(1))
		payload, ok := store.events[0].EventData.GetWorkflowExecutionAuditPayload()
		Expect(ok).To(BeTrue())
		Expect(string(payload.PreviousPhase.Value)).To(Equal(workflowexecutionv1alpha1.PhaseRunning))
		Expect(string(payload.Phase)).To(Equal(workflowexecutionv1alpha1.PhaseCancelled))
	})

	It("UT-WFE-2833-113: deletion unblocked on condition True (durably recorded) — no flush attempt", func() {
		store := &controllableTransitionAuditStore{}
		w := buildDeletingWFE("wfe-gate-true")
		weconditions.SetCondition(w, weconditions.ConditionTransitionAuditRecorded,
			metav1.ConditionTrue, weconditions.ReasonTransitionAuditSucceeded, "recorded")

		_, removed, err := runDeleteReconcile(w, store)
		Expect(err).NotTo(HaveOccurred())
		Expect(removed.Finalizers).To(BeEmpty(),
			"BUSINESS OUTCOME: an already-recorded transition audit never blocks deletion")
		Expect(store.events).To(BeEmpty(), "a True condition is never re-flushed")
	})

	It("UT-WFE-2833-114: deletion unblocked on a nil condition (no transition ever committed — A1/A2, A4 terminal-preserved compose)", func() {
		store := &controllableTransitionAuditStore{}
		w := buildDeletingWFE("wfe-gate-nil")

		_, removed, err := runDeleteReconcile(w, store)
		Expect(err).NotTo(HaveOccurred())
		Expect(removed.Finalizers).To(BeEmpty(),
			"BUSINESS OUTCOME: a WFE that never committed a cancel-lane transition (the terminal-preserved A4 shape) deletes unimpeded")
		Expect(store.events).To(BeEmpty(), "no pair is ever fabricated for a transition that never happened")
	})

	It("UT-WFE-2833-115: deletion unblocked on ReasonTransitionAuditUnrecoverable (round 2 finding 5 adjudication)", func() {
		store := &controllableTransitionAuditStore{}
		w := buildDeletingWFE("wfe-gate-unrecoverable")
		weconditions.SetCondition(w, weconditions.ConditionTransitionAuditRecorded,
			metav1.ConditionFalse, weconditions.ReasonTransitionAuditUnrecoverable, "")

		_, removed, err := runDeleteReconcile(w, store)
		Expect(err).NotTo(HaveOccurred(),
			"unrecoverable is terminal — the warning K8s event and the persistent condition reason survive object deletion as the alarm")
		Expect(removed.Finalizers).To(BeEmpty())
		Expect(store.events).To(BeEmpty(), "nothing is flushable: the recorded predecessor is empty by construction")
	})
})

var _ = Describe("Finalizer gate before the first cancellation commit (Issue #2837 C7, CodeRabbit #4911065699, BR-AUDIT-005)", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	It("UT-WFE-2833-116 [BR-AUDIT-005, CC7.2]: a finalizer-less WFE cancelled before its first normal reconcile gets the finalizer committed BEFORE any cancellation state", func() {
		scheme := runtime.NewScheme()
		Expect(remediationv1.AddToScheme(scheme)).To(Succeed())
		Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())

		parent := &remediationv1.RemediationRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "rr-early-cancel", Namespace: "system", UID: types.UID("rr-early-cancel-uid")},
			Status:     remediationv1.RemediationRequestStatus{OverallPhase: remediationv1.PhaseCancelling},
		}
		// The thread's exact scenario: the creator installs no finalizer and
		// the parent requests cancellation before the first normal reconcile.
		w := &workflowexecutionv1alpha1.WorkflowExecution{
			ObjectMeta: metav1.ObjectMeta{Name: "wfe-early-cancel", Namespace: "system"},
			Spec: workflowexecutionv1alpha1.WorkflowExecutionSpec{
				RemediationRequestRef: corev1.ObjectReference{Name: parent.Name, Namespace: parent.Namespace, UID: parent.UID},
				WorkflowRef:           workflowexecutionv1alpha1.WorkflowRef{WorkflowSnapshot: sharedtypes.WorkflowSnapshot{ExecutionEngine: "job"}},
			},
			Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{Phase: workflowexecutionv1alpha1.PhaseRunning},
		}
		executorMock := &cancellationExecutor{verification: executor.StopVerification{State: executor.StopStateRunning, Message: "job still active"}}
		registry := executor.NewRegistry()
		registry.Register("job", executorMock)
		c := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(parent, w).WithStatusSubresource(parent, w).Build()
		r := &WorkflowExecutionReconciler{
			Client:             c,
			ExecutorRegistry:   registry,
			ExecutionNamespace: "system",
			AuditManager:       newCancellationTestAuditManager(),
			Recorder:           record.NewFakeRecorder(8),
		}

		By("First pass: the gate commits ONLY the finalizer and requeues")
		result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: w.Name, Namespace: w.Namespace}})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Requeue).To(BeTrue(), "the gate requeues so the cancellation commit runs with the finalizer durable")
		var got workflowexecutionv1alpha1.WorkflowExecution
		Expect(c.Get(ctx, types.NamespacedName{Name: w.Name, Namespace: w.Namespace}, &got)).To(Succeed())
		Expect(got.Finalizers).To(ContainElement(FinalizerName),
			"the recovery record's protection is committed BEFORE the first cancellation state")
		Expect(got.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhaseRunning),
			"no cancellation state is committed on the gate pass")
		Expect(executorMock.stopCalls).To(Equal(0), "the backend is not yet touched")

		By("Second pass: the cancellation handler proceeds with the finalizer durable")
		_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: w.Name, Namespace: w.Namespace}})
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Get(ctx, types.NamespacedName{Name: w.Name, Namespace: w.Namespace}, &got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhaseCancelling))
		Expect(got.Finalizers).To(ContainElement(FinalizerName))
		Expect(executorMock.stopCalls).To(Equal(1))
	})

	// Note on the deleting-finalizer-less corner (review amendment A2): a
	// WFE with a deletionTimestamp and NO finalizer is unconstructable —
	// both the real API server (immediate deletion, no grace period on CRDs)
	// and the controller-runtime fake client (builder refuses the object)
	// guarantee reconcile never observes it. The gate's DeletionTimestamp
	// guard is therefore pure defense-in-depth; no spec can pin it.
})
