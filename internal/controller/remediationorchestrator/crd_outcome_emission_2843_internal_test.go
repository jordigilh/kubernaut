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

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/audit"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	"github.com/jordigilh/kubernaut/pkg/remediationorchestrator/metrics"
)

// timeoutAuditCaptureStore captures timeout-path audit events in memory.
//
// Issue #2843 (CHECKPOINT W): emitTimeoutAudit builds its payload INLINE
// (audit_events.go — not via a Manager builder), so no builder-level UT can
// prove the crd_outcome wiring. This internal-package test calls the
// unexported production emitter directly — the same emitter reached in
// production from timeout_handling.go (global timeout) and
// timeout_management.go (phase timeout).
type timeoutAuditCaptureStore struct {
	events []*ogenclient.AuditEventRequest
}

func (s *timeoutAuditCaptureStore) StoreAudit(_ context.Context, event *ogenclient.AuditEventRequest) error {
	s.events = append(s.events, event)
	return nil
}

func (s *timeoutAuditCaptureStore) Flush(_ context.Context) error { return nil }
func (s *timeoutAuditCaptureStore) Close() error                  { return nil }

// Interface guard: the capture store satisfies the production store contract.
var _ audit.AuditStore = (*timeoutAuditCaptureStore)(nil)

var _ = Describe("Issue #2843: emitTimeoutAudit inline-payload crd_outcome (BR-AUDIT-005)", func() {
	newReconcilerWithCapture := func(capture *timeoutAuditCaptureStore) *Reconciler {
		scheme := runtime.NewScheme()
		Expect(remediationv1.AddToScheme(scheme)).To(Succeed())
		k8sClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&remediationv1.RemediationRequest{}).
			Build()
		return NewReconciler(ReconcilerDeps{
			Client:     k8sClient,
			APIReader:  k8sClient,
			Scheme:     scheme,
			AuditStore: capture,
			Recorder:   record.NewFakeRecorder(20),
			Metrics:    metrics.NewMetricsWithRegistry(prometheus.NewRegistry()),
			Timeouts:   TimeoutConfig{},
		})
	}

	It("UT-RO-2843-007: timeout lifecycle.completed carries crd_outcome when the CRD records one [BR-AUDIT-005, AU-3]", func() {
		capture := &timeoutAuditCaptureStore{}
		r := newReconcilerWithCapture(capture)

		// Synthetic wiring probe: both production timeout paths
		// (timeout_handling.go, timeout_management.go) record no completion
		// Outcome — a timed-out RR cannot carry one — so this shape cannot
		// occur in production. It isolates the inline-payload wiring exactly
		// as the amendment-3(b) CHECKPOINT W row requires; UT-RO-2843-007b
		// pins the production shape (empty Outcome → unset crd_outcome).
		rr := &remediationv1.RemediationRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "rr-2843-timeout-001", Namespace: "test-ns"},
		}
		rr.Status.EnsureCompletionStatus().Outcome = remediationv1.OutcomeManualReviewRequired

		r.emitTimeoutAudit(context.Background(), rr, "global", string(remediationv1.FailurePhaseApproval), 1000)

		Expect(capture.events).To(HaveLen(1), "the timeout event must be stored (ADR-032 §1)")
		payload := capture.events[0].EventData.RemediationOrchestratorAuditPayload
		Expect(payload.CrdOutcome.IsSet()).To(BeTrue(),
			"the inline timeout payload must carry crd_outcome when the RR CRD records an Outcome (#2843)")
		Expect(payload.CrdOutcome.Value).To(Equal(remediationv1.OutcomeManualReviewRequired),
			"crd_outcome must carry the CRD vocabulary verbatim (crd_* discipline)")
		Expect(payload.FailurePhase.IsSet()).To(BeTrue(),
			"timeout failure evidence must stay intact alongside the outcome capture")
	})

	It("UT-RO-2843-007b: timeout lifecycle.completed leaves crd_outcome unset for an empty CRD outcome [AU-3]", func() {
		capture := &timeoutAuditCaptureStore{}
		r := newReconcilerWithCapture(capture)

		rr := &remediationv1.RemediationRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "rr-2843-timeout-002", Namespace: "test-ns"},
		}

		r.emitTimeoutAudit(context.Background(), rr, "phase", "Analyzing", 1000)

		Expect(capture.events).To(HaveLen(1))
		payload := capture.events[0].EventData.RemediationOrchestratorAuditPayload
		Expect(payload.CrdOutcome.IsSet()).To(BeFalse(),
			"an empty CRD outcome must remain an unset crd_outcome — never fabricated (AU-3)")
	})
})
