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

import (
	"context"
	"sync"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	workflowexecutionv1alpha1 "github.com/jordigilh/kubernaut/api/workflowexecution/v1alpha1"
	pkgaudit "github.com/jordigilh/kubernaut/pkg/audit"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	weconditions "github.com/jordigilh/kubernaut/pkg/workflowexecution"
	weaudit "github.com/jordigilh/kubernaut/pkg/workflowexecution/audit"
)

// Issue #2844 (round-6 adversarial review finding 2, MAJOR): a quarantined
// phase-transition event is accepted loss whose re-emission is futile (the
// deterministic event ID repeats the same non-retryable rejection). The
// cancel lane must escalate to the terminal TransitionAuditQuarantined alarm
// instead of requeueing forever — one poison event cannot wedge the
// Cancelling/Cancelled commit or hold deletion indefinitely.
//
// BR-AUDIT-005 / ADR-032 / SOC2 CC7.2 (observable loss) / FedRAMP AU-9.
// The ONLY external dependency mocked is the DataStorage boundary; the real
// BufferedAuditStore and real WFE audit manager run the production path.

// rejectingDSClient2844 fails every batch write with a non-retryable 400
// until setAllowSuccess flips it into its recovery phase (UT-WFE-2844-033).
type rejectingDSClient2844 struct {
	mu           sync.Mutex
	batches      int
	allowSuccess bool
}

func (c *rejectingDSClient2844) StoreBatch(_ context.Context, _ []*ogenclient.AuditEventRequest) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.batches++
	if c.allowSuccess {
		return nil
	}
	return pkgaudit.NewHTTPError(400, "schema violation: terminal event rejected")
}

// setAllowSuccess flips the client into its recovery phase under the same
// mutex StoreBatch reads allowSuccess with (implementation review round 1,
// finding 1: an unguarded write would be a -race finding for a background
// flush straggler).
func (c *rejectingDSClient2844) setAllowSuccess() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.allowSuccess = true
}

// mixedOutcomeDSClient2844 simulates the round-7 BLOCKER shape: during the
// outage it 400-rejects any batch containing a poison correlation ID
// (foreign quarantine) and 503-rejects everything else (retryable failure)
// — the SAME flush produces both a quarantine and a retained-batch failure.
// After recovery (outage=false) writes succeed and are counted.
type mixedOutcomeDSClient2844 struct {
	mu                sync.Mutex
	poisonCorrelation string
	outage            bool
	written           int
}

func (c *mixedOutcomeDSClient2844) StoreBatch(_ context.Context, events []*ogenclient.AuditEventRequest) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.outage {
		c.written += len(events)
		return nil
	}
	for _, e := range events {
		if e != nil && e.CorrelationID == c.poisonCorrelation {
			return pkgaudit.NewHTTPError(400, "schema violation: poison event")
		}
	}
	return pkgaudit.NewHTTPError(503, "datastorage outage")
}

// setRecovered clears the outage under the same mutex StoreBatch reads it
// with (CodeRabbit #2851, 4929850995): an unguarded write would race a
// background timer flush straggler under -race.
func (c *mixedOutcomeDSClient2844) setRecovered() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.outage = false
}

var _ = Describe("Phase-transition audit quarantine terminal alarm (Issue #2844, BR-AUDIT-005)", func() {
	var ctx context.Context

	newQuarantineReconciler := func() (*WorkflowExecutionReconciler, *workflowexecutionv1alpha1.WorkflowExecution, *rejectingDSClient2844) {
		dsClient := &rejectingDSClient2844{}
		store, err := pkgaudit.NewBufferedStore(dsClient, pkgaudit.Config{
			BufferSize:    100,
			BatchSize:     100,
			FlushInterval: 10 * time.Second, // no tick interference: the explicit flush is the only writer trigger
			MaxRetries:    1,
		}, "workflowexecution-controller", logr.Discard())
		Expect(err).ToNot(HaveOccurred())
		// CodeRabbit #2851: every goroutine needs an exit path — close the
		// store (and stop its background writer + ticker) when the spec ends.
		// A rejecting store reports its quarantined loss at shutdown; that is
		// the expected Close outcome here, not a failure.
		DeferCleanup(func() { _ = store.Close() })

		wfe := &workflowexecutionv1alpha1.WorkflowExecution{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "wfe-quarantine-2844",
				Namespace: "default",
				UID:       types.UID("quarantine-uid-2844"),
			},
			Spec: workflowexecutionv1alpha1.WorkflowExecutionSpec{
				RemediationRequestRef: corev1.ObjectReference{
					Name: "rr-quarantine-2844",
					UID:  "rr-uid-2844",
				},
				TargetResource: "default/apps/v1/Deployment/test-app",
				ClusterID:      "cluster-2844",
			},
			Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{
				Phase: workflowexecutionv1alpha1.PhaseRunning,
			},
		}

		scheme := runtime.NewScheme()
		Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())
		reconciler := &WorkflowExecutionReconciler{
			Client:       fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(wfe).Build(),
			AuditManager: weaudit.NewManager(store, logr.Discard()),
			Recorder:     record.NewFakeRecorder(8),
		}
		Expect(reconciler.Client.Create(ctx, wfe)).To(Succeed())
		return reconciler, wfe, dsClient
	}

	BeforeEach(func() {
		ctx = context.Background()
	})

	// UT-WFE-2844-030: a Cancelling transition whose mandatory audit event is
	// 4xx-rejected commits WITHOUT being held and lands the terminal
	// TransitionAuditQuarantined alarm — no infinite requeue loop.
	It("UT-WFE-2844-030: commits the transition and raises the terminal alarm when the audit event is quarantined", func() {
		reconciler, wfe, _ := newQuarantineReconciler()

		fetched := wfe.DeepCopy()
		Expect(reconciler.Client.Get(ctx, types.NamespacedName{Name: wfe.Name, Namespace: wfe.Namespace}, fetched)).To(Succeed())
		before := fetched.DeepCopy().Status
		fetched.Status.Phase = workflowexecutionv1alpha1.PhaseCancelling

		// The commit is NOT held: the quarantine alarm replaces the retry loop.
		Expect(reconciler.updateCancellationStatus(ctx, fetched, before)).To(Succeed(),
			"a quarantined event is accepted loss — the transition must not be held hostage to a futile retry")

		updated := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(reconciler.Client.Get(ctx, types.NamespacedName{Name: wfe.Name, Namespace: wfe.Namespace}, updated)).To(Succeed())
		Expect(updated.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhaseCancelling))
		cond := weconditions.GetCondition(updated, weconditions.ConditionTransitionAuditRecorded)
		Expect(cond).ToNot(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(weconditions.ReasonTransitionAuditQuarantined),
			"the persistent condition reason IS the alarm (mirrors ReasonTransitionAuditUnrecoverable)")
		Expect(cond.Message).To(Equal(workflowexecutionv1alpha1.PhaseRunning),
			"the pre-transition phase is preserved for forensics despite the terminal reason")

		// The warning event is the operator-facing alarm.
		recorder := reconciler.Recorder.(*record.FakeRecorder)
		var events []string
	EventLoop:
		for {
			select {
			case e := <-recorder.Events:
				events = append(events, e)
			default:
				break EventLoop
			}
		}
		Expect(events).To(ContainElement(ContainSubstring("PhaseTransitionAuditQuarantined")))
	})

	// UT-WFE-2844-031: the hoisted retry treats the terminal quarantine alarm
	// as done — no re-emission, no wedge.
	It("UT-WFE-2844-031: retryUnrecordedTransitionAudit does not re-emit a terminally quarantined transition", func() {
		reconciler, wfe, dsClient := newQuarantineReconciler()

		fetched := wfe.DeepCopy()
		Expect(reconciler.Client.Get(ctx, types.NamespacedName{Name: wfe.Name, Namespace: wfe.Namespace}, fetched)).To(Succeed())
		before := fetched.DeepCopy().Status
		fetched.Status.Phase = workflowexecutionv1alpha1.PhaseCancelling
		Expect(reconciler.updateCancellationStatus(ctx, fetched, before)).To(Succeed())

		attemptsBefore := dsClient.batches

		updated := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(reconciler.Client.Get(ctx, types.NamespacedName{Name: wfe.Name, Namespace: wfe.Namespace}, updated)).To(Succeed())
		Expect(reconciler.retryUnrecordedTransitionAudit(ctx, updated, logr.Discard())).To(Succeed(),
			"the terminal alarm short-circuits the retry — a deterministic ID would repeat the same rejection")

		Expect(dsClient.batches).To(Equal(attemptsBefore),
			"no re-emission happens for a terminally quarantined event")
	})

	// UT-WFE-2844-033 (CodeRabbit #2851, comment 4923531822): the persistent
	// alarm condition survives a LATER successful transition. The per-transition
	// ConditionTransitionAuditRecorded slot is replaced (Quarantined ->
	// Succeeded), but ConditionTransitionAuditQuarantined remains as the
	// on-object evidence of the earlier accepted loss (K8s warning events have
	// ~1h TTL; the alarm condition lives as long as the object).
	It("UT-WFE-2844-033: the quarantine alarm condition persists across a later successful transition", func() {
		// Phase 1: DataStorage 4xx-rejects everything; Running -> Cancelling
		// is quarantined and both conditions are set.
		rejecting := &rejectingDSClient2844{}
		rStore, err := pkgaudit.NewBufferedStore(rejecting, pkgaudit.Config{
			BufferSize:    100,
			BatchSize:     100,
			FlushInterval: 10 * time.Second,
			MaxRetries:    1,
		}, "workflowexecution-controller", logr.Discard())
		Expect(err).ToNot(HaveOccurred())
		DeferCleanup(func() { _ = rStore.Close() })

		wfe := &workflowexecutionv1alpha1.WorkflowExecution{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "wfe-alarm-2844",
				Namespace: "default",
				UID:       types.UID("alarm-uid-2844"),
			},
			Spec: workflowexecutionv1alpha1.WorkflowExecutionSpec{
				RemediationRequestRef: corev1.ObjectReference{
					Name: "rr-alarm-2844",
					UID:  "rr-uid-alarm",
				},
				TargetResource: "default/apps/v1/Deployment/test-app",
				ClusterID:      "cluster-2844",
			},
			Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{
				Phase: workflowexecutionv1alpha1.PhaseRunning,
			},
		}
		scheme := runtime.NewScheme()
		Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())
		r := &WorkflowExecutionReconciler{
			Client:       fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(wfe).Build(),
			AuditManager: weaudit.NewManager(rStore, logr.Discard()),
			Recorder:     record.NewFakeRecorder(8),
		}
		Expect(r.Client.Create(ctx, wfe)).To(Succeed())

		// Running -> Cancelling: quarantined (4xx) — alarm condition set.
		f := wfe.DeepCopy()
		Expect(r.Client.Get(ctx, types.NamespacedName{Name: wfe.Name, Namespace: wfe.Namespace}, f)).To(Succeed())
		before := f.DeepCopy().Status
		f.Status.Phase = workflowexecutionv1alpha1.PhaseCancelling
		Expect(r.updateCancellationStatus(ctx, f, before)).To(Succeed())

		afterQuarantine := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(r.Client.Get(ctx, types.NamespacedName{Name: wfe.Name, Namespace: wfe.Namespace}, afterQuarantine)).To(Succeed())
		alarm := weconditions.GetCondition(afterQuarantine, weconditions.ConditionTransitionAuditQuarantined)
		Expect(alarm).ToNot(BeNil(), "the persistent alarm condition must be set")
		Expect(alarm.Status).To(Equal(metav1.ConditionTrue))
		Expect(alarm.Reason).To(Equal(weconditions.ReasonTransitionAuditQuarantined))

		// Phase 2: DataStorage recovers; Cancelling -> Cancelled succeeds.
		// The per-transition slot flips to Succeeded; the alarm REMAINS.
		rejecting.setAllowSuccess()

		f3 := afterQuarantine.DeepCopy()
		before3 := afterQuarantine.DeepCopy().Status
		f3.Status.Phase = workflowexecutionv1alpha1.PhaseCancelled
		Expect(r.updateCancellationStatus(ctx, f3, before3)).To(Succeed(),
			"the later transition proceeds — the alarm condition must not hold cancellation")

		final := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(r.Client.Get(ctx, types.NamespacedName{Name: wfe.Name, Namespace: wfe.Namespace}, final)).To(Succeed())
		perTransition := weconditions.GetCondition(final, weconditions.ConditionTransitionAuditRecorded)
		Expect(perTransition).ToNot(BeNil())
		Expect(perTransition.Status).To(Equal(metav1.ConditionTrue),
			"the later successful transition replaces the per-transition slot")
		persistedAlarm := weconditions.GetCondition(final, weconditions.ConditionTransitionAuditQuarantined)
		Expect(persistedAlarm).ToNot(BeNil(),
			"CodeRabbit 4923531822: the alarm condition must SURVIVE the later transition")
		Expect(persistedAlarm.Status).To(Equal(metav1.ConditionTrue))
		Expect(persistedAlarm.Reason).To(Equal(weconditions.ReasonTransitionAuditQuarantined))
	})

	// UT-WFE-2844-032 (round-7 review BLOCKER): a mixed-outcome flush — a
	// FOREIGN poison event quarantined AND a retryable 503 failure in the
	// same flush — must stay RECOVERABLE: the condition keeps the retryable
	// ReasonTransitionAuditFailed shape and the retry succeeds after
	// recovery. The sentinel leaking through the mixed error must never let
	// the WFE lane classify a recoverable event as terminal accepted loss.
	It("UT-WFE-2844-032: mixed foreign-quarantine + outage stays recoverable, never terminal accepted-loss", func() {
		client := &mixedOutcomeDSClient2844{poisonCorrelation: "wfe-mixed-poison", outage: true}
		store, err := pkgaudit.NewBufferedStore(client, pkgaudit.Config{
			BufferSize:    100,
			BatchSize:     100,
			FlushInterval: 10 * time.Second, // no tick interference
			MaxRetries:    1,
		}, "workflowexecution-controller", logr.Discard())
		Expect(err).ToNot(HaveOccurred())
		DeferCleanup(func() { _ = store.Close() })

		// Seed a foreign poison event into the lane BEFORE the transition.
		poison := pkgaudit.NewAuditEventRequest()
		pkgaudit.SetEventType(poison, "gateway.crd.created")
		pkgaudit.SetEventCategory(poison, "gateway")
		pkgaudit.SetEventAction(poison, "created")
		pkgaudit.SetEventOutcome(poison, pkgaudit.OutcomeSuccess)
		pkgaudit.SetActor(poison, "service", "test")
		pkgaudit.SetResource(poison, "Poison", "poison-1")
		pkgaudit.SetCorrelationID(poison, client.poisonCorrelation)
		payload := ogenclient.GatewayAuditPayload{
			EventType:   ogenclient.GatewayAuditPayloadEventTypeGatewayCrdCreated,
			SignalType:  ogenclient.GatewayAuditPayloadSignalTypeAlert,
			SignalName:  "mixed-poison",
			Namespace:   "default",
			Fingerprint: "mixed-poison",
		}
		pkgaudit.SetEventData(poison, ogenclient.NewAuditEventRequestEventDataGatewayCrdCreatedAuditEventRequestEventData(payload))
		Expect(store.StoreAudit(ctx, poison)).To(Succeed())

		wfe := &workflowexecutionv1alpha1.WorkflowExecution{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "wfe-mixed-2844",
				Namespace: "default",
				UID:       types.UID("mixed-uid-2844"),
			},
			Spec: workflowexecutionv1alpha1.WorkflowExecutionSpec{
				RemediationRequestRef: corev1.ObjectReference{
					Name: "rr-mixed-2844",
					UID:  "rr-uid-mixed",
				},
				TargetResource: "default/apps/v1/Deployment/test-app",
				ClusterID:      "cluster-2844",
			},
			Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{
				Phase: workflowexecutionv1alpha1.PhaseRunning,
			},
		}
		scheme := runtime.NewScheme()
		Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())
		reconciler := &WorkflowExecutionReconciler{
			Client:       fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(wfe).Build(),
			AuditManager: weaudit.NewManager(store, logr.Discard()),
			Recorder:     record.NewFakeRecorder(8),
		}
		Expect(reconciler.Client.Create(ctx, wfe)).To(Succeed())

		// Commit the Cancelling transition through the real lane: the
		// verification flush hits the mixed outcome (poison quarantined +
		// transition event retained by the 503). The transition commit is
		// durable; the audit retry stays pending and RECOVERABLE.
		fetched := wfe.DeepCopy()
		Expect(reconciler.Client.Get(ctx, types.NamespacedName{Name: wfe.Name, Namespace: wfe.Namespace}, fetched)).To(Succeed())
		before := fetched.DeepCopy().Status
		fetched.Status.Phase = workflowexecutionv1alpha1.PhaseCancelling
		commitErr := reconciler.updateCancellationStatus(ctx, fetched, before)
		Expect(commitErr).To(HaveOccurred(),
			"the retryable half of the mixed outcome must surface as a retryable failure")

		updated := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(reconciler.Client.Get(ctx, types.NamespacedName{Name: wfe.Name, Namespace: wfe.Namespace}, updated)).To(Succeed())
		Expect(updated.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhaseCancelling),
			"the phase commit itself is durable (A1)")
		cond := weconditions.GetCondition(updated, weconditions.ConditionTransitionAuditRecorded)
		Expect(cond).ToNot(BeNil())
		Expect(cond.Reason).To(Equal(weconditions.ReasonTransitionAuditFailed),
			"the RECOVERABLE shape — never the terminal ReasonTransitionAuditQuarantined for a recoverable event")
		Expect(store.(*pkgaudit.BufferedAuditStore).QuarantinedCount()).To(Equal(int64(1)),
			"the foreign poison WAS quarantined in the same flush — this test pins the mixed shape, not a plain outage")

		// Recovery: the outage clears; the hoisted retry re-emits and flips
		// the condition True — zero permanent loss of the mandatory event.
		// CodeRabbit #2851 (4929850995): the outage reset is synchronized
		// with the SAME mutex StoreBatch reads it under — an unsynchronized
		// write could race a background timer flush straggler under -race.
		client.setRecovered()
		Expect(reconciler.retryUnrecordedTransitionAudit(ctx, updated, logr.Discard())).To(Succeed())

		reloaded := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(reconciler.Client.Get(ctx, types.NamespacedName{Name: wfe.Name, Namespace: wfe.Namespace}, reloaded)).To(Succeed())
		finalCond := weconditions.GetCondition(reloaded, weconditions.ConditionTransitionAuditRecorded)
		Expect(finalCond.Status).To(Equal(metav1.ConditionTrue),
			"after recovery the mandatory event is durably written and the condition flips True")
		Expect(client.written).To(BeNumerically(">=", 1),
			"the transition event was durably written after recovery")
	})
})
