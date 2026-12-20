package audit

// store_adapter_followup_2887_test.go pins the #2884 follow-up event
// persistence and outcome classification contracts (CodeRabbit round-2
// plan rows I2/I3/I4/A1 — docs/tests/2884/CODERABBIT_ROUND2_PLAN.md):
// every refusal is a failure outcome; started/delivered stay successes;
// the typed payloads carry the attribution fields (mcp_session_id,
// bound_principal, reason) the handlers emit.

import (
	"encoding/json"

	"github.com/go-faster/jx"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
)

var _ = Describe("follow-up event persistence (#2884, CodeRabbit I2/I3/I4/A1)", func() {
	It("UT-AF-2884-901: all five follow-up event types are persisted (typed payloads registered)", func() {
		for _, t := range []EventType{
			EventFollowupSessionStarted,
			EventFollowupQueryReceived,
			EventFollowupAnswerDelivered,
			EventFollowupOutOfScopeRefused,
			EventFollowupSessionDisposed,
		} {
			Expect(hasTypedPayload(t)).To(BeTrue(), "event type %s must be persisted, not logged-only", t)
			Expect(eventDataBuilders).To(HaveKey(t), "event type %s must have a payload builder", t)
		}
	})

	It("UT-AF-2884-902: refusals are failure outcomes; started/delivered are successes (I2)", func() {
		Expect(eventOutcome(&Event{Type: EventFollowupOutOfScopeRefused,
			Detail: map[string]string{"reason": "sar_denied"}}),
		).To(Equal(ogenclient.AuditEventRequestEventOutcomeFailure),
			"failure-filtered audit queries must include SAR-denied follow-ups")
		Expect(eventOutcome(&Event{Type: EventFollowupSessionStarted})).To(Equal(ogenclient.AuditEventRequestEventOutcomeSuccess))
		Expect(eventOutcome(&Event{Type: EventFollowupQueryReceived})).To(Equal(ogenclient.AuditEventRequestEventOutcomeSuccess))
		Expect(eventOutcome(&Event{Type: EventFollowupAnswerDelivered})).To(Equal(ogenclient.AuditEventRequestEventOutcomeSuccess))
	})

	It("UT-AF-2884-903: the refusal payload carries the ownership attribution fields (I3)", func() {
		event := &Event{
			Type:          EventFollowupOutOfScopeRefused,
			CorrelationID: "rr-attrib-1",
			UserID:        "other@corp",
			Detail: map[string]string{
				"rr_id":           "rr-attrib-1",
				"reason":          "principal_mismatch",
				"mcp_session_id":  "sess-attrib-1",
				"bound_principal": "sre@corp",
			},
		}
		union, err := buildEventDataChecked(event)
		Expect(err).NotTo(HaveOccurred())
		Expect(union.Validate()).To(Succeed())

		var encoder jx.Encoder
		union.Encode(&encoder)
		var fields map[string]json.RawMessage
		Expect(json.Unmarshal(encoder.Bytes(), &fields)).To(Succeed())
		Expect(string(fields["reason"])).To(MatchJSON(`"principal_mismatch"`))
		Expect(string(fields["mcp_session_id"])).To(MatchJSON(`"sess-attrib-1"`))
		Expect(string(fields["bound_principal"])).To(MatchJSON(`"sre@corp"`))
	})

	It("UT-AF-2884-904: the refusal payload validates without the optional attribution fields (pre-binding refusals)", func() {
		event := &Event{
			Type:          EventFollowupOutOfScopeRefused,
			CorrelationID: "",
			Detail:        map[string]string{"reason": "followup_unavailable"},
		}
		union, err := buildEventDataChecked(event)
		Expect(err).NotTo(HaveOccurred())
		Expect(union.Validate()).To(Succeed(), "pre-binding refusals carry empty rr_id and no attribution")
	})

	It("UT-AF-2884-906 [round-4 AB1/AB2]: the refusal payload carries context_as_of, requested_rr_id and refusal_correlation when supplied", func() {
		event := &Event{
			Type:          EventFollowupOutOfScopeRefused,
			CorrelationID: "rr-session-bound-1",
			UserID:        "sre@corp",
			Detail: map[string]string{
				"rr_id":               "rr-session-bound-1",
				"reason":              "rr_id_mismatch",
				"requested_rr_id":     "rr-foreign-9",
				"refusal_correlation": "rr-session-bound-1",
				"context_as_of":       "2026-12-19T10:14:02Z",
				"mcp_session_id":      "sess-906",
			},
		}
		union, err := buildEventDataChecked(event)
		Expect(err).NotTo(HaveOccurred())
		Expect(union.Validate()).To(Succeed())

		var encoder jx.Encoder
		union.Encode(&encoder)
		var fields map[string]json.RawMessage
		Expect(json.Unmarshal(encoder.Bytes(), &fields)).To(Succeed())
		Expect(string(fields["requested_rr_id"])).To(MatchJSON(`"rr-foreign-9"`))
		Expect(string(fields["refusal_correlation"])).To(MatchJSON(`"rr-session-bound-1"`))
		Expect(string(fields["context_as_of"])).To(MatchJSON(`"2026-12-19T10:14:02Z"`),
			"AB2: the evaluated context timestamp survives on post-assembly refusals")
	})

	It("UT-AF-2884-907 [round-4 AB1/AB2]: the optional round-4 fields stay unset on refusals that never supplied them", func() {
		event := &Event{
			Type:          EventFollowupOutOfScopeRefused,
			CorrelationID: "followup_init:1",
			Detail: map[string]string{
				"rr_id":               "rr-gate-1",
				"reason":              "not_terminal",
				"refusal_correlation": "followup_init:1",
			},
		}
		union, err := buildEventDataChecked(event)
		Expect(err).NotTo(HaveOccurred())
		Expect(union.Validate()).To(Succeed())

		var encoder jx.Encoder
		union.Encode(&encoder)
		var fields map[string]json.RawMessage
		Expect(json.Unmarshal(encoder.Bytes(), &fields)).To(Succeed())
		// Unset optionals serialize as empty strings (the established wire
		// shape — question/bound_principal behave identically).
		Expect(string(fields["context_as_of"])).To(MatchJSON(`""`),
			"pre-assembly refusals carry no timestamp")
		Expect(string(fields["requested_rr_id"])).To(MatchJSON(`""`),
			"gate refusals carry no verified-session target")
		Expect(string(fields["refusal_correlation"])).To(MatchJSON(`"followup_init:1"`))
	})

	It("UT-AF-2884-905: the Q&A payloads carry the session id for transcript linking (A1)", func() {
		for _, tc := range []struct {
			eventType EventType
			detail    map[string]string
		}{
			{EventFollowupQueryReceived, map[string]string{
				"rr_id": "rr-a1", "question": "what happened?", "mcp_session_id": "sess-a1"}},
			{EventFollowupAnswerDelivered, map[string]string{
				"rr_id": "rr-a1", "question": "what happened?", "answer": "it completed",
				"context_as_of": "2026-12-19T10:14:02Z", "mcp_session_id": "sess-a1"}},
		} {
			event := &Event{Type: tc.eventType, CorrelationID: tc.detail["rr_id"], Detail: tc.detail}
			union, err := buildEventDataChecked(event)
			Expect(err).NotTo(HaveOccurred())
			Expect(union.Validate()).To(Succeed())

			var encoder jx.Encoder
			union.Encode(&encoder)
			var fields map[string]json.RawMessage
			Expect(json.Unmarshal(encoder.Bytes(), &fields)).To(Succeed())
			Expect(string(fields["mcp_session_id"])).To(MatchJSON(`"sess-a1"`),
				"%s must carry the session id", tc.eventType)
		}
	})
})
