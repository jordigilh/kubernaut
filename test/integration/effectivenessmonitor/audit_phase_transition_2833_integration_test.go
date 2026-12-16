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

package effectivenessmonitor

// Issue #2833 (BR-AUDIT-005, SOC2 CC7.2, FedRAMP AU-2/AU-3): the eight-value
// EA CRD lifecycle previously had NO audit events — after EA CR cleanup the
// console verification projection's lifecycle dimension (phase, completed_at)
// was unreconstructable. This IT proves the WIRING: the real EM reconcile
// path emits effectiveness.phase.transitioned carrying the verbatim CRD phase
// pair, ending in the terminal Completed transition.

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/types"

	eav1 "github.com/jordigilh/kubernaut/api/effectivenessassessment/v1alpha1"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
)

var _ = Describe("EA phase-transition audit IT (Issue #2833, BR-AUDIT-005, CC7.2)", func() {
	It("IT-EM-2833-001: emits effectiveness.phase.transitioned through the real reconcile path with the verbatim terminal Completed transition", func() {
		ns := createTestNamespace(ctx, "em-2833-trans")
		defer deleteTestNamespace(ns)

		By("Creating an EA with a full-assessment fixture (BUSINESS LOGIC TRIGGER)")
		correlationID := "rr-2833-trans-001"
		ea := createEffectivenessAssessment(ns, "ea-2833-trans-001", correlationID)

		By("Waiting for the assessment to complete (BUSINESS LOGIC)")
		fetchedEA := &eav1.EffectivenessAssessment{}
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: ea.Name, Namespace: ea.Namespace,
			}, fetchedEA)).To(Succeed())
			g.Expect(fetchedEA.Status.Phase).To(Equal(eav1.PhaseCompleted))
		}, timeout, interval).Should(Succeed())

		By("Querying the audit trail for the terminal phase transition (SIDE EFFECT)")
		// Issue #2833 review finding #6: explicit flush per the suite's drain
		// discipline — audit failures in EM are log-only, so an unflushed
		// buffer would surface as a flake rather than an error.
		Expect(auditStore.Flush(context.Background())).To(Succeed())
		var terminalPayload *ogenclient.EffectivenessAssessmentAuditPayload
		Eventually(func() bool {
			resp, err := dsClients.OpenAPIClient.QueryAuditEvents(ctx, ogenclient.QueryAuditEventsParams{
				CorrelationID: ogenclient.NewOptString(correlationID),
				Limit:         ogenclient.NewOptInt(100),
			})
			if err != nil {
				GinkgoWriter.Printf("Audit query error: %v\n", err)
				return false
			}
			for i := range resp.Data {
				if resp.Data[i].EventType != "effectiveness.phase.transitioned" {
					continue
				}
				payload, ok := resp.Data[i].EventData.GetEffectivenessAssessmentAuditPayload()
				if !ok {
					continue
				}
				if string(payload.Phase.Value) == "Completed" {
					terminalPayload = &payload
					return true
				}
			}
			return false
		}, 30*time.Second, 2*time.Second).Should(BeTrue(),
			"BR-AUDIT-005 (Issue #2833): the terminal Completed transition MUST be durably audited — the verification projection's lifecycle dimension is unreconstructable after EA CR cleanup without it")

		By("Validating verbatim CRD vocabulary and recorded completion time")
		Expect(string(terminalPayload.Phase.Value)).To(Equal("Completed"),
			"crd_* discipline: the reconstructed phase must equal the last-known CRD value verbatim (#1037)")

		// Issue #2844 CI diagnosis: which of the two DOCUMENTED transition
		// shapes occurred depends on controller-start timing relative to the
		// component checks' eligibility (creation + StabilizationWindow):
		//
		//   - multi-reconcile completion (the production norm): the EA
		//     durably recorded a live phase (Assessing/Stabilizing/Pending)
		//     before the terminal commit — previous_phase MUST be one of them;
		//   - single-reconcile completion (all components eligible in the
		//     EA's FIRST reconcile — fast CI runners): one atomic status
		//     commit carries the whole transition (pendingTransition), the
		//     pre-terminal phase was never durably recorded, and the
		//     controller contract (internal/controller/effectivenessmonitor/
		//     events.go round-1 finding #4, UT-pinned in
		//     reconcile_status_2833_test.go) deliberately emits previous_phase
		//     UNSET — absent, never fabricated.
		if terminalPayload.PreviousPhase.IsSet() {
			Expect(terminalPayload.PreviousPhase.Value == ogenclient.EffectivenessAssessmentAuditPayloadPreviousPhase("Assessing") ||
				terminalPayload.PreviousPhase.Value == ogenclient.EffectivenessAssessmentAuditPayloadPreviousPhase("Stabilizing") ||
				terminalPayload.PreviousPhase.Value == ogenclient.EffectivenessAssessmentAuditPayloadPreviousPhase("Pending")).To(BeTrue(),
				"the terminal transition must arrive from a live pre-terminal phase")
		} else {
			// Consistency check for the single-reconcile shape: if no
			// pre-terminal phase was durably recorded, no INTERMEDIATE
			// phase.transitioned event may exist either — the terminal event
			// is the only one. An unset previous_phase WITH intermediate
			// events present would be a real reconstruction defect.
			resp, err := dsClients.OpenAPIClient.QueryAuditEvents(ctx, ogenclient.QueryAuditEventsParams{
				CorrelationID: ogenclient.NewOptString(correlationID),
				Limit:         ogenclient.NewOptInt(100),
			})
			Expect(err).ToNot(HaveOccurred())
			transitions := 0
			for i := range resp.Data {
				if resp.Data[i].EventType == "effectiveness.phase.transitioned" {
					transitions++
				}
			}
			Expect(transitions).To(Equal(1),
				"single-reconcile completion: the terminal transition is the only phase.transitioned event")
		}

		Expect(fetchedEA.Status.CompletedAt).NotTo(BeNil())
		Expect(terminalPayload.CompletedAt.IsSet()).To(BeTrue(),
			"AU-3: the recorded CR completion time must travel on the terminal transition event")
		Expect(terminalPayload.CompletedAt.Value.Equal(fetchedEA.Status.CompletedAt.Time)).To(BeTrue(),
			"the audited completed_at must be the RECORDED CR value, not an emission-time approximation")
		Expect(terminalPayload.CorrelationID).To(Equal(correlationID),
			"correlation_id is the reconstruction join key (CC7.2)")
	})
})
