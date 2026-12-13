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

package controller

// Issue #2833 review round 3, finding 1 (MAJOR): the round-2 regression guard
// tested the callee (emitCommittedTransitionAudits) only, leaving the exact
// re-nesting failure invisible. These specs pin the CALLERS: postCommitActions
// per committed combination (pending-only / completing-only / both), and the
// alert-deferral early-return commit path. A re-nest of the emit under the
// completing branch fails UT-EM-2833-005; a dropped deferral-path call fails
// UT-EM-2833-009. Control objectives: BR-AUDIT-005 reconstruction (SOC2
// CC7.2), FedRAMP AU-2/AU-3.

import (
	"context"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	eav1 "github.com/jordigilh/kubernaut/api/effectivenessassessment/v1alpha1"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	"github.com/jordigilh/kubernaut/pkg/effectivenessmonitor/alert"
	emaudit "github.com/jordigilh/kubernaut/pkg/effectivenessmonitor/audit"
	emmetrics "github.com/jordigilh/kubernaut/pkg/effectivenessmonitor/metrics"
)

// spyTransitionStore captures ALL events for the caller-level regression
// tests — postCommitActions' completing branches also emit
// assessment.completed, which a single-event spy would let overwrite the
// transition event under assertion.
type spyTransitionStore struct {
	events []*ogenclient.AuditEventRequest
}

func (s *spyTransitionStore) StoreAudit(_ context.Context, e *ogenclient.AuditEventRequest) error {
	cp := *e
	s.events = append(s.events, &cp)
	return nil
}

func (s *spyTransitionStore) Close() error                { return nil }
func (s *spyTransitionStore) Flush(context.Context) error { return nil }

// transitionEvent returns the (first) effectiveness.phase.transitioned event.
func (s *spyTransitionStore) transitionEvent() *ogenclient.AuditEventRequest {
	for _, e := range s.events {
		if e.EventType == "effectiveness.phase.transitioned" {
			return e
		}
	}
	return nil
}

// transitionEventCount pins the #1597 single-event-per-commit invariant: a
// dedup failure produces MORE than one transition event for one committed
// update, which the first-match lookup above cannot see (round 4 finding 1,
// verified by mutation).
func (s *spyTransitionStore) transitionEventCount() int {
	n := 0
	for _, e := range s.events {
		if e.EventType == "effectiveness.phase.transitioned" {
			n++
		}
	}
	return n
}

var _ = Describe("postCommitActions call flow (BR-AUDIT-005, CC7.2 — round 3 finding 1)", func() {
	newEA := func(phase string) *eav1.EffectivenessAssessment {
		return &eav1.EffectivenessAssessment{
			ObjectMeta: metav1.ObjectMeta{Name: "ea-2833-flow", Namespace: "default"},
			Spec:       eav1.EffectivenessAssessmentSpec{CorrelationID: "rr-2833-flow"},
			Status:     eav1.EffectivenessAssessmentStatus{Phase: phase},
		}
	}

	It("UT-EM-2833-005: pending-only commit (NOT completing) emits its audit and returns not-done", func() {
		store := &spyTransitionStore{}
		recorder := record.NewFakeRecorder(8)
		r := &Reconciler{AuditManager: emaudit.NewManager(store, logr.Discard()), Recorder: recorder}
		rctx := &reconcileContext{
			ea:                newEA(eav1.PhaseAssessing),
			rawPhase:          eav1.PhaseStabilizing,
			currentPhase:      eav1.PhaseStabilizing,
			pendingTransition: true,
		}

		done := r.postCommitActions(context.Background(), rctx, false, logr.Discard())

		Expect(done).To(BeFalse(), "pending-only commit requeues for the remaining components, never terminal")
		Expect(store.transitionEvent()).NotTo(BeNil(),
			"BUSINESS OUTCOME: the deferred-only commit must record its transition — re-nesting this emit under the completing branch is exactly the round-2 BLOCKER; this spec fails if it recurs")
		Expect(store.transitionEvent().EventType).To(Equal("effectiveness.phase.transitioned"))
		Expect(store.transitionEventCount()).To(Equal(1),
			"#1597 invariant: exactly one transition event per committed update — a removed dedup emits duplicates this first-match lookup alone cannot catch (round 4 finding 1)")
		payload, _ := store.transitionEvent().EventData.GetEffectivenessAssessmentAuditPayload()
		Expect(string(payload.Phase.Value)).To(Equal(eav1.PhaseAssessing))
		Expect(string(payload.PreviousPhase.Value)).To(Equal(eav1.PhaseStabilizing))
		Expect(recorder.Events).ToNot(BeEmpty(),
			"the AssessmentStarted K8s breadcrumb rides the deferred commit (round 3 finding 2)")
	})

	It("UT-EM-2833-006: completing-only (steady state) emits currentPhase→terminal and returns done", func() {
		store := &spyTransitionStore{}
		r := &Reconciler{AuditManager: emaudit.NewManager(store, logr.Discard()), Recorder: record.NewFakeRecorder(8), Metrics: emmetrics.NewMetricsWithRegistry(prometheus.NewRegistry())}
		rctx := &reconcileContext{
			ea:           newEA(eav1.PhaseCompleted),
			rawPhase:     eav1.PhaseStabilizing,
			currentPhase: eav1.PhaseAssessing,
		}

		done := r.postCommitActions(context.Background(), rctx, true, logr.Discard())

		Expect(done).To(BeTrue())
		Expect(store.transitionEvent()).NotTo(BeNil(),
			"the steady-state terminal transition (the round-1 BLOCKER) must be recorded")
		payload, _ := store.transitionEvent().EventData.GetEffectivenessAssessmentAuditPayload()
		Expect(string(payload.PreviousPhase.Value)).To(Equal(eav1.PhaseAssessing),
			"from the durable pre-terminal phase — the EA was durably Assessing before this reconcile completed it")
	})

	It("UT-EM-2833-008: pending + completing co-commit emits exactly ONE event (rawPhase→terminal) and returns done", func() {
		store := &spyTransitionStore{}
		r := &Reconciler{AuditManager: emaudit.NewManager(store, logr.Discard()), Recorder: record.NewFakeRecorder(8), Metrics: emmetrics.NewMetricsWithRegistry(prometheus.NewRegistry())}
		rctx := &reconcileContext{
			ea:                newEA(eav1.PhaseCompleted),
			rawPhase:          eav1.PhaseStabilizing,
			currentPhase:      eav1.PhaseStabilizing,
			pendingTransition: true,
		}

		done := r.postCommitActions(context.Background(), rctx, true, logr.Discard())

		Expect(done).To(BeTrue())
		Expect(store.transitionEvent()).NotTo(BeNil())
		Expect(store.transitionEventCount()).To(Equal(1),
			"#1597 invariant: the co-occurring commit emits exactly ONE transition event (rawPhase→terminal) — removing the dedup early return doubles it (round 4 finding 1, mutation-verified)")
		payload, _ := store.transitionEvent().EventData.GetEffectivenessAssessmentAuditPayload()
		Expect(string(payload.PreviousPhase.Value)).To(Equal(eav1.PhaseStabilizing),
			"the single update committed one logical transition: the deferred intermediate phase never durably landed")
		Expect(string(payload.Phase.Value)).To(Equal(eav1.PhaseCompleted))
	})

	It("UT-EM-2833-009: alert-deferral deferred commit emits its audit + breadcrumb via postCommitActions", func() {
		// The EARLY-RETURN path in reconcile_components must not silently
		// drop the deferred commit's audit (round-2 same-class hole) nor its
		// AssessmentStarted breadcrumb (round 3 finding 2). Drive
		// handleAlertDeferralRequeue through the commit branch and assert BOTH.
		store := &spyTransitionStore{}
		recorder := record.NewFakeRecorder(8)
		ea := newEA(eav1.PhaseAssessing)
		ea.Status.Components.HealthAssessed = true
		ea.Status.Components.HashComputed = true
		ea.Status.Components.MetricsAssessed = true
		scheme := runtime.NewScheme()
		Expect(eav1.AddToScheme(scheme)).To(Succeed())
		r := &Reconciler{
			Client:       fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(ea).Build(),
			AuditManager: emaudit.NewManager(store, logr.Discard()),
			Recorder:     recorder,
		}
		Expect(r.Client.Create(context.Background(), ea)).To(Succeed())
		rctx := &reconcileContext{
			ea:                ea,
			rawPhase:          eav1.PhaseStabilizing,
			currentPhase:      eav1.PhaseStabilizing,
			pendingTransition: true,
			alertDeferred:     alert.AlertDeferralResult{ShouldDefer: true, RequeueAfter: time.Minute},
		}

		_, _, err := r.handleAlertDeferralRequeue(context.Background(), rctx)

		Expect(err).NotTo(HaveOccurred())
		Expect(store.transitionEvent()).NotTo(BeNil(),
			"the deferral early-return path owns the same after-commit emission discipline as Step 9 — a dropped call here is the round-2 BLOCKER class")
		payload, _ := store.transitionEvent().EventData.GetEffectivenessAssessmentAuditPayload()
		Expect(string(payload.Phase.Value)).To(Equal(eav1.PhaseAssessing))
		Expect(recorder.Events).ToNot(BeEmpty(),
			"the AssessmentStarted breadcrumb must ride the deferral commit too (round 3 finding 2)")
	})
})
