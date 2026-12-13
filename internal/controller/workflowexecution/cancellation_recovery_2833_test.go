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

// Issue #2833 review round 2 (findings 1 and 2): scenario tests for the two
// regression guards round 2 demanded.
//
// 1. UT-WFE-2833-1xx (recovery protocol, BR-AUDIT-005 / ADR-032): prove that
//    a transient audit-store failure at commit time is RECOVERABLE — the
//    PhaseTransitionAuditRecorded condition records the pre-transition phase,
//    the retry re-emits the SAME deterministic event (DS dedups on
//    event_id+fingerprint), and the condition flips to true. Plus the
//    unrecoverable (empty pre-phase) terminal-alarm path and the nil-manager
//    fail-loud path. Controls: SOC2 CC7.2 (reconstruction completeness),
//    AU-3, fail-open observability.
// 2. UT-EM-2833-7xx (deferred-only commit emission): see
//    reconcile_status_2833_test.go companion in the EM package — the
//    pendingTransition && !completing flow is covered there via
//    emitCommittedTransitionAudits call-flow tests.

import (
	"context"
	"errors"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	workflowexecutionv1alpha1 "github.com/jordigilh/kubernaut/api/workflowexecution/v1alpha1"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	weconditions "github.com/jordigilh/kubernaut/pkg/workflowexecution"
	weaudit "github.com/jordigilh/kubernaut/pkg/workflowexecution/audit"
)

// controllableTransitionAuditStore fails the first N StoreAudit calls, then
// succeeds — simulating a transient DS outage across the recovery protocol.
type controllableTransitionAuditStore struct {
	events    []*ogenclient.AuditEventRequest
	failFirst int
}

func (s *controllableTransitionAuditStore) StoreAudit(_ context.Context, event *ogenclient.AuditEventRequest) error {
	cp := *event
	s.events = append(s.events, &cp)
	if s.failFirst > 0 {
		s.failFirst--
		return errors.New("simulated DS outage")
	}
	return nil
}

func (s *controllableTransitionAuditStore) Close() error                { return nil }
func (s *controllableTransitionAuditStore) Flush(context.Context) error { return nil }

var _ = Describe("Phase-transition audit recovery protocol (Issue #2833, BR-AUDIT-005, ADR-032, CC7.2)", func() {
	var (
		ctx        context.Context
		wfe        *workflowexecutionv1alpha1.WorkflowExecution
		store      *controllableTransitionAuditStore
		reconciler *WorkflowExecutionReconciler
	)

	newReconciledWFE := func() *workflowexecutionv1alpha1.WorkflowExecution {
		return &workflowexecutionv1alpha1.WorkflowExecution{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "wfe-recovery-2833",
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
		wfe = newReconciledWFE()
		store = &controllableTransitionAuditStore{}
		scheme := runtime.NewScheme()
		Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())
		reconciler = &WorkflowExecutionReconciler{
			Client:       fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(wfe).Build(),
			AuditManager: weaudit.NewManager(store, logr.Discard()),
		}
		Expect(reconciler.Client.Create(ctx, wfe)).To(Succeed())
	})

	commitCancellingTransition := func() error {
		fetched := wfe.DeepCopy()
		Expect(reconciler.Client.Get(ctx, types.NamespacedName{Name: wfe.Name, Namespace: wfe.Namespace}, fetched)).To(Succeed())
		before := fetched.DeepCopy().Status
		fetched.Status.Phase = workflowexecutionv1alpha1.PhaseCancelling
		return reconciler.updateCancellationStatus(ctx, fetched, before)
	}

	// wfeFetched re-reads the live WFE from the fake client so condition
	// assertions observe durable state, not stale in-memory copies.
	wfeFetched := func() *workflowexecutionv1alpha1.WorkflowExecution {
		fetched := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(reconciler.Client.Get(ctx, types.NamespacedName{Name: wfe.Name, Namespace: wfe.Namespace}, fetched)).To(Succeed())
		return fetched
	}

	It("UT-WFE-2833-101: audit failure at commit time -> condition false carrying the pre-transition phase", func() {
		store.failFirst = 1

		Expect(commitCancellingTransition()).NotTo(Succeed(),
			"A DR-032 mandatory audit failure must fail observably, never pass silently")

		cond := weconditions.GetCondition(wfeFetched(), weconditions.ConditionTransitionAuditRecorded)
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

	It("UT-WFE-2833-103: unrecoverable pre-phase -> terminal alarm reason, warn once, no endless retry", func() {
		// The recovery hook only engages for Cancelling/Cancelled WFEs; drive
		// the fixture into a durably committed Cancelling phase first (no
		// condition written — e.g. an upgrade landed mid-transition).
		fetched := wfeFetched()
		fetched.Status.Phase = workflowexecutionv1alpha1.PhaseCancelling
		Expect(reconciler.Client.Status().Update(ctx, fetched)).To(Succeed())
		fetched = wfeFetched()
		weconditions.SetCondition(fetched, weconditions.ConditionTransitionAuditRecorded,
			metav1.ConditionFalse, weconditions.ReasonTransitionAuditFailed, "")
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

	It("UT-WFE-2833-104: nil AuditManager on a committed transition fails loudly", func() {
		reconciler.AuditManager = nil

		Expect(commitCancellingTransition()).NotTo(Succeed(),
			"a misconfigured controller must never silently skip a mandatory event (review finding #8)")
	})
})
