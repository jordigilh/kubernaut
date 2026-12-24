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

// #2923 (CodeRabbit PR #2929 review): the late-result observation must
// reach the PUBLIC reconstruction response, not just the parsed layer —
// the response is the correlation-keyed forensic surface (BR-AUDIT-005 /
// SOC2 CC7.2 / FedRAMP AU-3).
package server

import (
	"context"
	"fmt"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	"github.com/jordigilh/kubernaut/pkg/datastorage/reconstruction"
	kubelog "github.com/jordigilh/kubernaut/pkg/log"
)

var _ = Describe("lateResultObservationsFromParsed (#2923)", func() {
	It("UT-DS-2923-009: collects late-result observations with every field, skipping other event types", func() {
		observedAt := time.Date(2026, 1, 12, 19, 52, 5, 0, time.UTC)
		parsed := []reconstruction.ParsedAuditData{
			{EventType: "gateway.signal.received", SignalName: "HighCPU"},
			{
				EventType:                     reconstruction.EventTypeAnalysisLateResultObserved,
				CorrelationID:                 "rr-late-1",
				LateResultSessionID:           "sess-late-1",
				LateResultAgentPhase:          "Completed",
				LateResultAgentCompletedAt:    time.Date(2026, 1, 12, 19, 52, 0, 0, time.UTC),
				LateResultAnalysisCompletedAt: time.Date(2026, 1, 12, 19, 25, 0, 0, time.UTC),
				LateResultObservedAt:          observedAt,
			},
		}

		obs := lateResultObservationsFromParsed(parsed)

		Expect(obs).To(HaveLen(1), "only the late-result event is collected")
		Expect(obs[0].SessionID.Value).To(Equal("sess-late-1"))
		Expect(obs[0].AgentSessionPhase.Value).To(Equal("Completed"))
		Expect(obs[0].AgentSessionCompletedAt.Value.UTC()).To(Equal(time.Date(2026, 1, 12, 19, 52, 0, 0, time.UTC)))
		Expect(obs[0].AnalysisCompletedAt.Value.UTC()).To(Equal(time.Date(2026, 1, 12, 19, 25, 0, 0, time.UTC)))
		Expect(obs[0].ObservedAt.Value.UTC()).To(Equal(observedAt))
	})

	It("UT-DS-2923-010: an empty observation set yields nil (response field stays unset)", func() {
		Expect(lateResultObservationsFromParsed(nil)).To(BeNil())
		Expect(lateResultObservationsFromParsed([]reconstruction.ParsedAuditData{
			{EventType: "gateway.signal.received"},
		})).To(BeNil())
	})

	It("UT-DS-2923-011: partially populated parsed fields yield only the set response fields", func() {
		obs := lateResultObservationsFromParsed([]reconstruction.ParsedAuditData{{
			EventType:           reconstruction.EventTypeAnalysisLateResultObserved,
			LateResultSessionID: "sess-late-1",
		}})
		Expect(obs).To(HaveLen(1))
		Expect(obs[0].SessionID.Value).To(Equal("sess-late-1"))
		Expect(obs[0].AgentSessionPhase.Set).To(BeFalse())
		Expect(obs[0].ObservedAt.Set).To(BeFalse(),
			"a zero time.Time means unset — omitted, never zero-valued")
	})
})

// Compile-time interface guard: the collector's output is the exact ogen
// response type (fixture ground truth: the response field exists on
// ReconstructionResponse).
var _ []ogenclient.LateResultObservation = lateResultObservationsFromParsed(nil)

// UT-DS-2923-012 (CodeRabbit PR #2929 follow-up): the PUBLIC reconstruction
// response carries the late-result observation — driven through the ogen
// handler end-to-end with a sqlmock-backed store, not the collector in
// isolation. The RR state itself is unchanged by the observation.
var _ = Describe("ReconstructRemediationRequest late_result_observations (#2923)", func() {
	It("UT-DS-2923-012: the response carries the observation, both timestamps, and an unchanged RR", func() {
		ctx := context.Background()
		mockDB, mock, err := sqlmock.New()
		Expect(err).ToNot(HaveOccurred())
		defer func() { _ = mockDB.Close() }()

		// Column list mirrors the reconstruction query exactly
		// (fixture ground truth: pkg/datastorage/reconstruction/query.go).
		cols := []string{
			"event_id", "event_version", "event_type", "event_category", "event_action",
			"correlation_id", "event_timestamp", "event_outcome", "severity",
			"resource_type", "resource_id", "actor_type", "actor_id", "parent_event_id",
			"event_data", "event_date", "namespace", "cluster_id",
			"duration_ms", "error_code", "error_message",
		}
		observed := time.Date(2026, 1, 12, 19, 52, 5, 0, time.UTC)
		// Genesis event first (MergeAuditData requires gateway.signal.received
		// or apifronted.rr.created to reconstruct the RR), then the
		// late-result observation.
		mock.ExpectQuery("SELECT").
			WithArgs("rr-late-pub").
			WillReturnRows(sqlmock.NewRows(cols).
				AddRow(
					"55555555-5555-5555-5555-555555555555", "1.0", "gateway.signal.received", "gateway", "signal_received",
					"rr-late-pub", observed.Add(-30*time.Minute), "success", nil,
					nil, nil, nil, nil, nil,
					[]byte(`{"event_type":"gateway.signal.received","signal_type":"alert","signal_name":"HighCPU","namespace":"default","fingerprint":"fp-late-pub-0000000000000000000000000000000000000000000000000000000000000000","signal_labels":{"severity":"critical"},"signal_annotations":{"summary":"CPU high"},"original_payload":{"message":"cpu high"}}`), nil, "default", nil,
					nil, nil, nil,
				).
				AddRow(
					"44444444-4444-4444-4444-444444444444", "1.0", "aianalysis.analysis.late_result_observed", "analysis", "analysis_late_result_observed",
					"rr-late-pub", observed, "success", nil,
					nil, nil, nil, nil, nil,
					[]byte(`{"event_type":"aianalysis.analysis.late_result_observed","analysis_name":"aa-1","namespace":"default","phase":"Failed","approval_required":false,"degraded_mode":false,"warnings_count":0,"session_id":"sess-late-pub","agent_session_phase":"Completed","agent_session_completed_at":"2026-01-12T19:52:00Z","analysis_completed_at":"2026-01-12T19:25:00Z"}`), nil, "default", nil,
					nil, nil, nil,
				))

		h := NewHandler(WithSQLDB(mockDB), WithLogger(kubelog.NewLogger(kubelog.DefaultOptions())))

		res, err := h.ReconstructRemediationRequest(ctx, ogenclient.ReconstructRemediationRequestParams{
			CorrelationID: "rr-late-pub",
		})
		Expect(err).ToNot(HaveOccurred())

		response, ok := res.(*ogenclient.ReconstructionResponse)
		Expect(ok).To(BeTrue(), fmt.Sprintf("the handler returns a ReconstructionResponse, not %T", res))
		Expect(response.LateResultObservations).To(HaveLen(1),
			"the PUBLIC response carries the observation (BR-AUDIT-005/CC7.2: the response is the forensic surface)")
		obs := response.LateResultObservations[0]
		Expect(obs.SessionID.Value).To(Equal("sess-late-pub"))
		Expect(obs.AgentSessionPhase.Value).To(Equal("Completed"))
		Expect(obs.AgentSessionCompletedAt.Value.UTC()).To(Equal(time.Date(2026, 1, 12, 19, 52, 0, 0, time.UTC)))
		Expect(obs.AnalysisCompletedAt.Value.UTC()).To(Equal(time.Date(2026, 1, 12, 19, 25, 0, 0, time.UTC)))
		Expect(obs.ObservedAt.Value.UTC()).To(Equal(observed))
		Expect(mock.ExpectationsWereMet()).To(Succeed())

		// CodeRabbit follow-up: a substring check proves nothing about RR
		// invariance — compare the reconstructed RR Spec+Status WITH and
		// WITHOUT the late-result event (identical genesis fixture, two
		// handler runs). The observation must change nothing in the RR.
		baselineDB, baselineMock, err := sqlmock.New()
		Expect(err).ToNot(HaveOccurred())
		defer func() { _ = baselineDB.Close() }()
		baselineMock.ExpectQuery("SELECT").
			WithArgs("rr-late-pub").
			WillReturnRows(sqlmock.NewRows(cols).
				AddRow(
					"55555555-5555-5555-5555-555555555555", "1.0", "gateway.signal.received", "gateway", "signal_received",
					"rr-late-pub", observed.Add(-30*time.Minute), "success", nil,
					nil, nil, nil, nil, nil,
					[]byte(`{"event_type":"gateway.signal.received","signal_type":"alert","signal_name":"HighCPU","namespace":"default","fingerprint":"fp-late-pub-0000000000000000000000000000000000000000000000000000000000000000","signal_labels":{"severity":"critical"},"signal_annotations":{"summary":"CPU high"},"original_payload":{"message":"cpu high"}}`), nil, "default", nil,
					nil, nil, nil,
				))
		baselineRes, err := NewHandler(WithSQLDB(baselineDB), WithLogger(kubelog.NewLogger(kubelog.DefaultOptions()))).
			ReconstructRemediationRequest(ctx, ogenclient.ReconstructRemediationRequestParams{CorrelationID: "rr-late-pub"})
		Expect(err).ToNot(HaveOccurred())
		baselineResponse, ok := baselineRes.(*ogenclient.ReconstructionResponse)
		Expect(ok).To(BeTrue())
		Expect(baselineResponse.LateResultObservations).To(BeEmpty(),
			"the baseline (no late-result event) carries no observations")

		rrWith := unmarshalRRFor2923(response.RemediationRequestYaml)
		rrWithout := unmarshalRRFor2923(baselineResponse.RemediationRequestYaml)
		Expect(rrWith.Spec).To(Equal(rrWithout.Spec),
			"the late-result event must not change the reconstructed RR Spec")
		Expect(rrWith.Status).To(Equal(rrWithout.Status),
			"the late-result event must not change the reconstructed RR Status")
	})
})

// unmarshalRRFor2923 decodes a reconstructed-RR YAML into the CRD type for
// differential comparison. ObjectMeta is zeroed: BuildRemediationRequest
// stamps per-run annotations (reconstructed-at, correlation-id provenance)
// that legitimately differ between handler invocations.
func unmarshalRRFor2923(yamlText string) remediationv1.RemediationRequest {
	var rr remediationv1.RemediationRequest
	ExpectWithOffset(1, yaml.Unmarshal([]byte(yamlText), &rr)).To(Succeed())
	rr.ObjectMeta = metav1.ObjectMeta{}
	return rr
}
