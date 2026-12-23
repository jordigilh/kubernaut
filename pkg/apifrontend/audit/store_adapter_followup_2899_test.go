package audit

// store_adapter_followup_2899_test.go covers the #2899 amendment
// (kubernaut-console#407 round-13): the per-exchange correlation id
// `followup_exchange_id` persisted as a typed optional column on the three
// exchange-member follow-up payloads — and deliberately NOT on the two
// lifecycle payloads. BR-INTERACTIVE-012 / BR-AUDIT-005, AU-2/AU-3.

import (
	"encoding/json"

	"github.com/go-faster/jx"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func followupEncodedFields(event *Event) map[string]json.RawMessage {
	union, err := buildEventDataChecked(event)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	ExpectWithOffset(1, union.Validate()).To(Succeed())

	var encoder jx.Encoder
	union.Encode(&encoder)
	var fields map[string]json.RawMessage
	ExpectWithOffset(1, json.Unmarshal(encoder.Bytes(), &fields)).To(Succeed())
	return fields
}

var _ = Describe("follow-up exchange id persistence (#2899 amendment)", func() {
	exchangePayloadCases := []struct {
		name      string
		eventType EventType
		detail    map[string]string
	}{
		{
			name:      "query_received",
			eventType: EventFollowupQueryReceived,
			detail: map[string]string{
				"rr_id":                "rr-2899-1",
				"question":             "what happened?",
				"mcp_session_id":       "sess-2899",
				"followup_exchange_id": "fuex-abc123",
			},
		},
		{
			name:      "answer_delivered",
			eventType: EventFollowupAnswerDelivered,
			detail: map[string]string{
				"rr_id":                "rr-2899-1",
				"question":             "what happened?",
				"answer":               "it completed",
				"context_as_of":        "2026-12-19T10:14:02Z",
				"mcp_session_id":       "sess-2899",
				"followup_exchange_id": "fuex-abc123",
			},
		},
		{
			name:      "out_of_scope_refused",
			eventType: EventFollowupOutOfScopeRefused,
			detail: map[string]string{
				"rr_id":                "rr-2899-1",
				"reason":               "out_of_scope",
				"question":             "who is admin?",
				"context_as_of":        "2026-12-19T10:14:02Z",
				"mcp_session_id":       "sess-2899",
				"followup_exchange_id": "fuex-abc123",
			},
		},
	}

	for _, tc := range exchangePayloadCases {
		tc := tc
		It("UT-AF-2899-001a: "+tc.name+" carries followup_exchange_id verbatim", func() {
			fields := followupEncodedFields(&Event{
				Type:          tc.eventType,
				CorrelationID: "rr-2899-1",
				UserID:        "sre@corp",
				Detail:        tc.detail,
			})
			Expect(string(fields["followup_exchange_id"])).To(MatchJSON(`"fuex-abc123"`),
				"the exchange id is copied verbatim onto %s", tc.name)
		})
	}

	lifecyclePayloadCases := []struct {
		name      string
		eventType EventType
		detail    map[string]string
	}{
		{
			name:      "session_started",
			eventType: EventFollowupSessionStarted,
			detail: map[string]string{
				"rr_id":                "rr-2899-1",
				"mcp_session_id":       "sess-2899",
				"terminal_phase":       "Completed",
				"followup_exchange_id": "fuex-abc123",
			},
		},
		{
			name:      "session_disposed",
			eventType: EventFollowupSessionDisposed,
			detail: map[string]string{
				"rr_id":                "rr-2899-1",
				"mcp_session_id":       "sess-2899",
				"reason":               "client_delete",
				"followup_exchange_id": "fuex-abc123",
			},
		},
	}

	for _, tc := range lifecyclePayloadCases {
		tc := tc
		It("UT-AF-2899-001b: "+tc.name+" must never carry followup_exchange_id", func() {
			fields := followupEncodedFields(&Event{
				Type:          tc.eventType,
				CorrelationID: "rr-2899-1",
				UserID:        "sre@corp",
				Detail:        tc.detail,
			})
			Expect(fields).NotTo(HaveKey("followup_exchange_id"),
				"lifecycle events are not exchange members: the id must be dropped on %s", tc.name)
		})
	}

	It("UT-AF-2899-001c: pre-acceptance refusals validate without an exchange id (legacy shape)", func() {
		fields := followupEncodedFields(&Event{
			Type:          EventFollowupOutOfScopeRefused,
			CorrelationID: "rr-2899-1",
			Detail: map[string]string{
				"rr_id":           "rr-2899-1",
				"reason":          "rr_id_mismatch",
				"requested_rr_id": "rr-foreign-1",
				"mcp_session_id":  "sess-2899",
			},
		})
		Expect(string(fields["followup_exchange_id"])).To(MatchJSON(`""`),
			"absence is the legacy shape: unset optionals serialize empty like context_as_of")
	})
})
