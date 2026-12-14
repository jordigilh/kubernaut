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

package effectivenessmonitor_test

// Issue #2833: EA lifecycle phase-transition capture (real delta) plus the
// two #2833 vocabulary-fidelity regression pins (assessment_reason and
// validity_deadline are already captured correctly — these tests pin that
// fact so the crd_* discipline cannot regress silently, in the style of
// PR #1037's vocabulary regression tests).
//
// Control objectives: BR-AUDIT-005 reconstruction (SOC2 CC7.2), FedRAMP
// AU-3 content-of-audit-records, AU-2 audit events.

import (
	"context"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	eav1 "github.com/jordigilh/kubernaut/api/effectivenessassessment/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/effectivenessmonitor/audit"
)

var _ = Describe("Issue #2833 — EA phase transitions (BR-AUDIT-005, AU-2/AU-3, crd_* discipline)", func() {
	var (
		spy *spyAuditStore
		mgr *audit.Manager
		ctx context.Context
		ea  *eav1.EffectivenessAssessment
	)

	BeforeEach(func() {
		spy = &spyAuditStore{}
		mgr = audit.NewManager(spy, logr.Discard())
		ctx = context.Background()
		ea = newTestEA()
		ea.Status.Phase = eav1.PhaseCancelling
	})

	It("UT-EM-2833-001: emits effectiveness.phase.transitioned with the verbatim CRD phase pair", func() {
		err := mgr.RecordPhaseTransitioned(ctx, ea, "Assessing")
		Expect(err).NotTo(HaveOccurred())

		Expect(spy.lastEvent.EventType).To(Equal("effectiveness.phase.transitioned"),
			"the eight-value EA CRD lifecycle had NO audit events before #2833 — the verification projection's lifecycle dimension is unreconstructable without them")

		payload := extractPayload(spy.lastEvent)
		Expect(string(payload.Phase.Value)).To(Equal("Cancelling"),
			"verbatim CRD vocabulary (crd_* discipline) — never a lossy mapping")
		Expect(payload.PreviousPhase.IsSet()).To(BeTrue())
		Expect(string(payload.PreviousPhase.Value)).To(Equal("Assessing"))
		Expect(string(payload.Component)).To(Equal("lifecycle"),
			"transitions are lifecycle-scoped, not component-scoped")
		Expect(payload.CorrelationID).To(Equal(ea.Spec.CorrelationID),
			"correlation_id is the reconstruction join key (CC7.2)")
	})

	It("UT-EM-2833-002: terminal Completed transition carries the recorded completed_at", func() {
		ea.Status.Phase = eav1.PhaseCompleted
		ea.Status.CompletedAt = &metav1.Time{Time: time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)}

		err := mgr.RecordPhaseTransitioned(ctx, ea, "Assessing")
		Expect(err).NotTo(HaveOccurred())

		payload := extractPayload(spy.lastEvent)
		Expect(payload.CompletedAt.IsSet()).To(BeTrue(),
			"the verification projection's lifecycle.completed_at must survive CR cleanup (AU-3)")
		Expect(payload.CompletedAt.Value.Equal(ea.Status.CompletedAt.Time)).To(BeTrue())
	})
})

var _ = Describe("Issue #2833 regression pins — already-captured EA fields (#1037-style vocabulary fidelity)", func() {
	var (
		spy *spyAuditStore
		mgr *audit.Manager
		ctx context.Context
		ea  *eav1.EffectivenessAssessment
	)

	BeforeEach(func() {
		spy = &spyAuditStore{}
		mgr = audit.NewManager(spy, logr.Discard())
		ctx = context.Background()
		ea = newTestEA()
	})

	It("UT-EM-2833-003: assessment_reason is the CRD enum verbatim (SpecDrift), never a lossy lowercase form", func() {
		err := mgr.RecordAssessmentCompleted(ctx, ea, eav1.AssessmentReasonSpecDrift)
		Expect(err).NotTo(HaveOccurred())

		payload := extractPayload(spy.lastEvent)
		Expect(payload.Reason.IsSet()).To(BeTrue())
		Expect(payload.Reason.Value).To(Equal("SpecDrift"),
			"CRD vocabulary must travel verbatim (#1033 Gap-1 sin: lossy generic mappings made reconstruction impossible)")
	})

	It("UT-EM-2833-004: validity_deadline is the recorded CR value (not a recomputed config-window value)", func() {
		extended := metav1.NewTime(time.Date(2026, 12, 2, 13, 0, 0, 0, time.UTC))
		ea.Status.ValidityDeadline = &extended

		err := mgr.RecordAssessmentScheduled(ctx, ea, 30*time.Minute)
		Expect(err).NotTo(HaveOccurred())

		payload := extractPayload(spy.lastEvent)
		Expect(payload.ValidityDeadline.IsSet()).To(BeTrue())
		Expect(payload.ValidityDeadline.Value.Equal(extended.Time)).To(BeTrue(),
			"the runtime guard can EXTEND ValidityDeadline beyond creationTimestamp+configWindow; the event must carry the recorded value (AU-3 fidelity)")
	})
})
