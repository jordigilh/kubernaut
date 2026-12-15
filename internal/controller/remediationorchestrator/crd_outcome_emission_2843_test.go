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

package controller_test

import (
	"context"
	"errors"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	eav1 "github.com/jordigilh/kubernaut/api/effectivenessassessment/v1alpha1"
	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	controller "github.com/jordigilh/kubernaut/internal/controller/remediationorchestrator"
	roaudit "github.com/jordigilh/kubernaut/pkg/remediationorchestrator/audit"
	"github.com/jordigilh/kubernaut/pkg/remediationorchestrator/creator"
	"github.com/jordigilh/kubernaut/pkg/remediationorchestrator/metrics"
	"github.com/jordigilh/kubernaut/pkg/remediationorchestrator/phase"
)

// ============================================================================
// Issue #2843: RO producer crd_outcome capture on failure/verification paths.
//
// BR-AUDIT-005 v2.0 (reconstruction from audit traces alone); SOC2 CC7.2
// (reconstruction completeness); FedRAMP AU-3 (content of audit records);
// OWASP ASVS 7.1.2 (log record completeness). The #1033→#1037 crd_*
// discipline: every RO lifecycle terminal/verification event carries the
// RR CRD's recorded Outcome verbatim in crd_outcome — the success path
// (BuildCompletionEvent) already does; these tests pin the wiring for the
// verification and failure paths through the PRODUCTION dispatch
// (Reconcile / ApplyTransition — never the builder alone).
// ============================================================================
var _ = Describe("Issue #2843: producer crd_outcome capture on failure/verification paths (BR-AUDIT-005)", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	newReconciler := func(scheme *runtime.Scheme, k8sClient client.Client, mockAuditStore *MockAuditStore) *controller.Reconciler {
		return controller.NewReconciler(controller.ReconcilerDeps{
			Client:        k8sClient,
			APIReader:     k8sClient,
			Scheme:        scheme,
			AuditStore:    mockAuditStore,
			Recorder:      record.NewFakeRecorder(20),
			Metrics:       metrics.NewMetricsWithRegistry(prometheus.NewRegistry()),
			Timeouts:      controller.TimeoutConfig{},
			RoutingEngine: &MockRoutingEngine{},
		})
	}

	// ========================================
	// emitVerificationCompletedAudit wiring (verifying_handler.go:116 →
	// reconciler callbacks → audit_events.go emitVerificationCompletedAudit)
	// ========================================
	Context("emitVerificationCompletedAudit", func() {
		It("UT-RO-2843-004: verification_completed carries crd_outcome=Remediated when EA completes [BR-AUDIT-005, CC7.2, AU-3]", func() {
			scheme := setupScheme()
			rrName := "rr-2843-verify-001"
			startTime := metav1.NewTime(time.Now().Add(-2 * time.Minute))
			deadline := metav1.NewTime(time.Now().Add(10 * time.Minute))
			rr := newRemediationRequest(rrName, testNs, remediationv1.PhaseVerifying)
			rr.Status.StartTime = &startTime
			rr.Status.PhaseProgress = &remediationv1.PhaseProgress{
				EffectivenessAssessmentRef: &corev1.ObjectReference{
					Kind:      "EffectivenessAssessment",
					Name:      "ea-" + rrName,
					Namespace: testNs,
				},
				VerificationDeadline: &deadline,
			}
			ea := &eav1.EffectivenessAssessment{
				ObjectMeta: metav1.ObjectMeta{Name: "ea-" + rrName, Namespace: testNs},
				Status: eav1.EffectivenessAssessmentStatus{
					Phase:            eav1.PhaseCompleted,
					AssessmentReason: eav1.AssessmentReasonFull,
					Message:          "Assessment completed: Full",
				},
			}

			k8sClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(rr, ea).
				WithStatusSubresource(rr, ea).
				Build()

			mockAuditStore := &MockAuditStore{}
			reconciler := newReconciler(scheme, k8sClient, mockAuditStore)

			_, err := reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{Name: rrName, Namespace: testNs},
			})
			Expect(err).ToNot(HaveOccurred())

			events := mockAuditStore.GetEventsByType(roaudit.EventTypeLifecycleVerificationCompleted)
			Expect(events).To(HaveLen(1),
				"orchestrator.lifecycle.verification_completed must be emitted on EA terminal (#280, BR-AUDIT-005)")

			payload := events[0].EventData.RemediationOrchestratorAuditPayload
			Expect(payload.CrdOutcome.IsSet()).To(BeTrue(),
				"verification_completed must carry crd_outcome — the RR CRD records an Outcome on this path (#2843)")
			Expect(payload.CrdOutcome.Value).To(Equal(remediationv1.OutcomeRemediated),
				"crd_outcome must carry the CRD vocabulary verbatim (crd_* discipline, AC-3 of #2833)")
		})
	})

	// ========================================
	// emitVerificationTimedOutAudit wiring (verifying_handler.go:187 — the
	// handler commits Outcome=VerificationTimedOut at :175 BEFORE emitting)
	// ========================================
	Context("emitVerificationTimedOutAudit", func() {
		It("UT-RO-2843-005: verification_timed_out carries crd_outcome=VerificationTimedOut on deadline expiry [BR-AUDIT-005, AU-3]", func() {
			scheme := setupScheme()
			rrName := "rr-2843-verify-timeout-001"
			startTime := metav1.NewTime(time.Now().Add(-20 * time.Minute))
			expiredDeadline := metav1.NewTime(time.Now().Add(-1 * time.Minute))
			rr := newRemediationRequest(rrName, testNs, remediationv1.PhaseVerifying)
			rr.Status.StartTime = &startTime
			rr.Status.PhaseProgress = &remediationv1.PhaseProgress{
				EffectivenessAssessmentRef: &corev1.ObjectReference{
					Kind:      "EffectivenessAssessment",
					Name:      "ea-" + rrName,
					Namespace: testNs,
				},
				VerificationDeadline: &expiredDeadline,
			}
			ea := &eav1.EffectivenessAssessment{
				ObjectMeta: metav1.ObjectMeta{Name: "ea-" + rrName, Namespace: testNs},
				Status: eav1.EffectivenessAssessmentStatus{
					Phase: eav1.PhaseAssessing, // still in progress — deadline expiry drives the timeout
				},
			}

			k8sClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(rr, ea).
				WithStatusSubresource(rr, ea).
				Build()

			mockAuditStore := &MockAuditStore{}
			reconciler := newReconciler(scheme, k8sClient, mockAuditStore)

			_, err := reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{Name: rrName, Namespace: testNs},
			})
			Expect(err).ToNot(HaveOccurred())

			timedOutEvents := mockAuditStore.GetEventsByType(roaudit.EventTypeLifecycleVerificationTimedOut)
			Expect(timedOutEvents).To(HaveLen(1),
				"orchestrator.lifecycle.verification_timed_out must be emitted on deadline expiry (#280, BR-AUDIT-005)")

			payload := timedOutEvents[0].EventData.RemediationOrchestratorAuditPayload
			Expect(payload.CrdOutcome.IsSet()).To(BeTrue(),
				"verification_timed_out must carry crd_outcome — the handler commits VerificationTimedOut before emitting (#2843)")
			Expect(payload.CrdOutcome.Value).To(Equal("VerificationTimedOut"),
				"crd_outcome must carry the CRD vocabulary verbatim (crd_* discipline)")
		})
	})

	// ========================================
	// Uncommitted-outcome gate (CodeRabbit pass on PR #2848, minor 2; AU-3):
	// TrackEffectivenessStatus mutates rr inside its status-update closure —
	// when the update FAILS, the committed CRD still holds Verifying with no
	// outcome, and emitting the completion events from the mutated
	// in-memory rr would record an outcome the CRD never stored.
	// ========================================
	Context("uncommitted-outcome emission gate", func() {
		It("UT-RO-2843-008: no completion audit events when the tracking status update fails [BR-AUDIT-005, AU-3]", func() {
			scheme := setupScheme()
			rrName := "rr-2843-uncommitted-001"
			startTime := metav1.NewTime(time.Now().Add(-2 * time.Minute))
			deadline := metav1.NewTime(time.Now().Add(10 * time.Minute))
			rr := newRemediationRequest(rrName, testNs, remediationv1.PhaseVerifying)
			rr.Status.StartTime = &startTime
			rr.Status.PhaseProgress = &remediationv1.PhaseProgress{
				EffectivenessAssessmentRef: &corev1.ObjectReference{
					Kind:      "EffectivenessAssessment",
					Name:      "ea-" + rrName,
					Namespace: testNs,
				},
				VerificationDeadline: &deadline,
			}
			ea := &eav1.EffectivenessAssessment{
				ObjectMeta: metav1.ObjectMeta{Name: "ea-" + rrName, Namespace: testNs},
				Status: eav1.EffectivenessAssessmentStatus{
					Phase:            eav1.PhaseCompleted,
					AssessmentReason: eav1.AssessmentReasonFull,
				},
			}

			k8sClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(rr, ea).
				WithStatusSubresource(rr, ea).
				Build()

			emitCompleted := 0
			emitVerificationCompleted := 0
			cbs := noopCallbacks()
			// The production tracking callback mutates rr inside the status
			// update closure; this simulates the update FAILING after the
			// in-memory mutation (the uncommitted-outcome shape).
			cbs.TrackEffectivenessStatus = func(_ context.Context, rr *remediationv1.RemediationRequest) error {
				rr.Status.OverallPhase = phase.Completed
				rr.Status.EnsureCompletionStatus().Outcome = remediationv1.OutcomeRemediated
				return errors.New("status update failed")
			}
			cbs.EmitCompletionAudit = func(_ context.Context, _ *remediationv1.RemediationRequest, _ string, _ int64) {
				emitCompleted++
			}
			cbs.EmitVerificationCompletedAudit = func(_ context.Context, _ *remediationv1.RemediationRequest) {
				emitVerificationCompleted++
			}

			m := metrics.NewMetricsWithRegistry(prometheus.NewRegistry())
			h := controller.NewVerifyingHandler(
				k8sClient, m, controller.TimeoutConfig{Verifying: 10 * time.Minute}, cbs)

			_, err := h.Handle(ctx, rr)
			Expect(err).ToNot(HaveOccurred())

			Expect(emitVerificationCompleted).To(Equal(0),
				"verification_completed must not be emitted from an UNCOMMITTED in-memory outcome (AU-3)")
			Expect(emitCompleted).To(Equal(0),
				"lifecycle.completed must not be emitted from an UNCOMMITTED in-memory outcome (AU-3)")

			// The committed CRD state is unchanged: still Verifying, no outcome.
			fetched := &remediationv1.RemediationRequest{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: rrName, Namespace: testNs}, fetched)).
				To(Succeed())
			Expect(fetched.Status.OverallPhase).To(Equal(remediationv1.PhaseVerifying),
				"the committed CRD state is the ground truth the audit trail must match")
			Expect(fetched.Status.EnsureCompletionStatus().Outcome).To(BeEmpty())
		})
	})

	// ========================================
	// emitFailureAudit wiring (ApplyTransition dispatch → transitionToFailed
	// → audit_events.go emitFailureAudit — the production entry point)
	// ========================================
	Context("emitFailureAudit", func() {
		It("UT-RO-2843-006: approval manual-review failure carries crd_outcome=ManualReviewRequired [BR-AUDIT-005, AU-3]", func() {
			scheme := setupScheme()
			rrName := "rr-2843-fail-manual-001"
			startTime := metav1.NewTime(time.Now().Add(-90 * time.Second))
			rr := newRemediationRequest(rrName, testNs, remediationv1.PhaseAnalyzing)
			rr.Status.StartTime = &startTime

			k8sClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(rr).
				WithStatusSubresource(rr).
				Build()

			mockAuditStore := &MockAuditStore{}
			reconciler := newReconciler(scheme, k8sClient, mockAuditStore)

			// RAR_CREATE_COLLISION is the exact reason code that makes
			// applyFailedTransitionFields record Outcome=ManualReviewRequired
			// on the failure path (terminal_transitions.go:585-588).
			intent := phase.Fail(remediationv1.FailurePhaseApproval,
				errors.New(creator.ApprovalCreationReasonCollision), "approval creation failed")
			_, err := reconciler.ApplyTransition(ctx, rr, intent)
			Expect(err).ToNot(HaveOccurred())

			events := mockAuditStore.GetEventsByType(roaudit.EventTypeLifecycleCompleted)
			Expect(events).To(HaveLen(1),
				"the failure path emits lifecycle.completed with a failure outcome (DD-AUDIT-003)")

			payload := events[0].EventData.RemediationOrchestratorAuditPayload
			Expect(payload.CrdOutcome.IsSet()).To(BeTrue(),
				"the failure path must carry crd_outcome when the RR CRD records an Outcome (#2843)")
			Expect(payload.CrdOutcome.Value).To(Equal(remediationv1.OutcomeManualReviewRequired),
				"crd_outcome must carry the CRD vocabulary verbatim (crd_* discipline)")
			Expect(payload.FailurePhase.IsSet()).To(BeTrue(),
				"failure evidence must stay intact alongside the outcome capture")
		})

		It("UT-RO-2843-006b: pure failure leaves crd_outcome unset — the CRD outcome is genuinely empty [AU-3]", func() {
			scheme := setupScheme()
			rrName := "rr-2843-fail-pure-001"
			startTime := metav1.NewTime(time.Now().Add(-90 * time.Second))
			rr := newRemediationRequest(rrName, testNs, remediationv1.PhaseAnalyzing)
			rr.Status.StartTime = &startTime

			k8sClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(rr).
				WithStatusSubresource(rr).
				Build()

			mockAuditStore := &MockAuditStore{}
			reconciler := newReconciler(scheme, k8sClient, mockAuditStore)

			intent := phase.Fail(remediationv1.FailurePhaseAIAnalysis,
				errors.New("analysis failed"), "analysis failed")
			_, err := reconciler.ApplyTransition(ctx, rr, intent)
			Expect(err).ToNot(HaveOccurred())

			events := mockAuditStore.GetEventsByType(roaudit.EventTypeLifecycleCompleted)
			Expect(events).To(HaveLen(1))

			payload := events[0].EventData.RemediationOrchestratorAuditPayload
			Expect(payload.CrdOutcome.IsSet()).To(BeFalse(),
				"a pure failure records no CRD outcome — crd_outcome must stay unset, never fabricated (AU-3)")
			Expect(payload.FailurePhase.IsSet()).To(BeTrue(),
				"failure evidence must stay intact")
		})
	})
})
