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

// Issue #2833 review finding #1 (BLOCKER) regression guard: the steady-state
// terminal completion (EA durably in Assessing from an EARLIER reconcile —
// the production norm when components span reconciles) must emit its own
// effectiveness.phase.transitioned (Assessing -> Completed/Failed), and the
// single-reconcile deferred path must NOT emit a second event for one commit.
// BR-AUDIT-005 / SOC2 CC7.2: without the steady-state emission the lifecycle
// trajectory is broken after EA CR cleanup for the most common completion.

import (
	"context"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	eav1 "github.com/jordigilh/kubernaut/api/effectivenessassessment/v1alpha1"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	emaudit "github.com/jordigilh/kubernaut/pkg/effectivenessmonitor/audit"
)

// spyTransitionStore captures the last transition event for the call-flow
// regression tests (round 2 finding 1 demanded coverage that discriminates
// the pending-only commit, which the pure-function pair cannot).
type spyTransitionStore struct {
	event *ogenclient.AuditEventRequest
}

func (s *spyTransitionStore) StoreAudit(_ context.Context, e *ogenclient.AuditEventRequest) error {
	cp := *e
	s.event = &cp
	return nil
}

func (s *spyTransitionStore) Close() error                { return nil }
func (s *spyTransitionStore) Flush(context.Context) error { return nil }

var _ = Describe("emitCommittedTransitionAudits call flow (BR-AUDIT-005, CC7.2)", func() {
	It("UT-EM-2833-007: deferred-only commit (pendingTransition, NOT completing) emits its transition audit", func() {
		// SCENARIO (round 2 finding 1, the regression the pure-function pair
		// could not catch): components span reconciles, Step 9 commits the
		// deferred Stabilizing→Assessing transition, and completion happens in a
		// LATER reconcile. This commit MUST emit its own audit event or the
		// pre-terminal trajectory is permanently absent from the durable record.
		store := &spyTransitionStore{}
		r := &Reconciler{AuditManager: emaudit.NewManager(store, logr.Discard())}
		ea := &eav1.EffectivenessAssessment{
			ObjectMeta: metav1.ObjectMeta{Name: "ea-2833-007", Namespace: "default"},
			Spec:       eav1.EffectivenessAssessmentSpec{CorrelationID: "rr-2833-007"},
			Status:     eav1.EffectivenessAssessmentStatus{Phase: eav1.PhaseAssessing},
		}
		rctx := &reconcileContext{
			ea:                ea,
			rawPhase:          eav1.PhaseStabilizing,
			currentPhase:      eav1.PhaseStabilizing,
			pendingTransition: true,
		}

		r.emitCommittedTransitionAudits(context.Background(), rctx)

		Expect(store.event).NotTo(BeNil(),
			"BUSINESS OUTCOME: the deferred-only commit must record its transition — the phase trajectory after CR cleanup depends on it (SOC2 CC7.2)")
		Expect(store.event.EventType).To(Equal("effectiveness.phase.transitioned"))
		payload, ok := store.event.EventData.GetEffectivenessAssessmentAuditPayload()
		Expect(ok).To(BeTrue())
		Expect(string(payload.Phase.Value)).To(Equal("Assessing"),
			"verbatim CRD vocabulary of the committed transition")
		Expect(payload.PreviousPhase.IsSet()).To(BeTrue())
		Expect(string(payload.PreviousPhase.Value)).To(Equal("Stabilizing"),
			"rawPhase (recorded pre-transition value), not a fabricated one")
	})
})

var _ = Describe("terminalTransitionEmitFrom (BR-AUDIT-005, CC7.2 — steady-state terminal emission)", func() {
	It("UT-EM-2833-005: steady-state completion (no pending transition) emits from the durable pre-terminal phase", func() {
		from, emit := terminalTransitionEmitFrom(false, "Assessing")

		Expect(emit).To(BeTrue(),
			"BUSINESS OUTCOME: an EA that was durably Assessing before Step 8 completed it in this reconcile MUST record the Assessing->Completed transition — the projection's lifecycle dimension depends on it after CR cleanup")
		Expect(from).To(Equal("Assessing"),
			"the pre-transition phase is the durably recorded one, carried verbatim (AU-3)")
	})

	It("UT-EM-2833-006: single-reconcile deferred completion does not emit twice for one commit", func() {
		from, emit := terminalTransitionEmitFrom(true, "Assessing")

		Expect(emit).To(BeFalse(),
			"#1597 discipline: the pendingTransition branch already emitted Assessing->terminal for this same committed update; a second event would double-audit one transition")
		Expect(from).To(Equal("Assessing"),
			"the already-emitted event carries this pre-transition phase")
	})
})
