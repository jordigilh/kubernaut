package audit

import (
	"context"
	"encoding/json"

	"github.com/go-logr/logr"
	sharedaudit "github.com/jordigilh/kubernaut/pkg/audit"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// UT-AF-2930-001..008/010 [BR-AUDIT-005, AU-3, AU-12, SI-10]: an out-of-contract
// producer value for a required enum field defaults per DD-AF-012 instead of
// dropping the AU-12 event at persist-path validation; a valid value passes
// through unchanged. UT-AF-2930-009 pins the #2500 endpoint exemption
// (stays fail-closed).
var _ = Describe("UT-AF-2930 enum containment", func() {

	// serializedField returns event_data[key] from the stored event's wire
	// shape (CodeRabbit 6486182306 convention: the typed field alone cannot
	// catch an encoder regression).
	serializedField := func(event json.Marshaler, key string) any {
		raw, err := event.MarshalJSON()
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		var envelope struct {
			EventData map[string]any `json:"event_data"`
		}
		ExpectWithOffset(1, json.Unmarshal(raw, &envelope)).To(Succeed())
		ExpectWithOffset(1, envelope.EventData).NotTo(BeNil())
		return envelope.EventData[key]
	}

	// serializedOutcome returns the stored event's envelope event_outcome —
	// the field failure-filtered audit queries key on.
	serializedOutcome := func(event json.Marshaler) any {
		raw, err := event.MarshalJSON()
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		var envelope struct {
			EventOutcome any `json:"event_outcome"`
		}
		ExpectWithOffset(1, json.Unmarshal(raw, &envelope)).To(Succeed())
		return envelope.EventOutcome
	}

	emittedField := func(eventType EventType, detail map[string]string, key string) any {
		store := &validatingStore{validate: sharedaudit.ValidateAuditEventRequest}
		adapter := NewStoreAdapter(store, logr.Discard())
		adapter.Emit(context.Background(), &Event{
			Type:          eventType,
			CorrelationID: "sess-2930",
			RequestID:     "sess-2930",
			UserID:        "operator@corp",
			ClusterID:     "cluster-1",
			Detail:        detail,
		})
		ExpectWithOffset(1, store.stored).To(HaveLen(1), "the event must persist, not drop at validation")
		return serializedField(store.stored[0], key)
	}

	emittedOutcome := func(eventType EventType, detail map[string]string) any {
		store := &validatingStore{validate: sharedaudit.ValidateAuditEventRequest}
		adapter := NewStoreAdapter(store, logr.Discard())
		adapter.Emit(context.Background(), &Event{
			Type:          eventType,
			CorrelationID: "sess-2930",
			RequestID:     "sess-2930",
			UserID:        "operator@corp",
			ClusterID:     "cluster-1",
			Detail:        detail,
		})
		ExpectWithOffset(1, store.stored).To(HaveLen(1), "the event must persist, not drop at validation")
		return serializedOutcome(store.stored[0])
	}

	type containmentCase struct {
		id         string
		eventType  EventType
		key        string
		baseDetail map[string]string
		validValue string
		defaultTo  string
	}

	// baseDetail carries each payload's required fields (the UT-AF-1156
	// mapping-table shapes) plus the enum key under test.
	cases := []containmentCase{
		{"UT-AF-2930-001", EventAuthSuccess, "auth_method", map[string]string{"issuer": "dex"}, "jwt", "jwt"},
		{"UT-AF-2930-002", EventAuthFailure, "auth_method", map[string]string{"failure_reason": "expired"}, "token_review", "jwt"},
		{"UT-AF-2930-003", EventSessionCreated, "join_mode", map[string]string{"session_id": "sess-1", "a2a_task_id": "task-1", "user_identity": "alice"}, "takeover", "start"},
		{"UT-AF-2930-004", EventSessionCompleted, "terminal_phase", map[string]string{"session_id": "sess-1", "total_duration_ms": "12345"}, "Completed", "Failed"},
		{"UT-AF-2930-005", EventTriageCompleted, "triage_outcome", map[string]string{"session_id": "sess-1", "triage_duration_ms": "500"}, "rr_created", "error"},
		{"UT-AF-2930-006", EventKADelegated, "delegation_type", map[string]string{"session_id": "sess-1", "ka_correlation_id": "ka-1"}, "autonomous", "interactive"},
		{"UT-AF-2930-007", EventKAResultReceived, "result_type", map[string]string{"session_id": "sess-1", "ka_correlation_id": "ka-1"}, "rca_complete", "rca_failed"},
		{"UT-AF-2930-008", EventUserDecision, "decision", map[string]string{"session_id": "sess-1", "workflow_id": "restart-pod"}, "accept", "investigate_more"},
		{"UT-AF-2930-010", EventToolExecuted, "tool_outcome", map[string]string{"session_id": "sess-1", "tool_name": "kubectl_get", "execution_duration_ms": "100"}, "success", "failure"},
	}

	for _, c := range cases {
		c := c
		It(c.id+": a valid "+c.key+" passes persistence unchanged", func() {
			detail := map[string]string{}
			for k, v := range c.baseDetail {
				detail[k] = v
			}
			detail[c.key] = c.validValue
			Expect(emittedField(c.eventType, detail, c.key)).To(Equal(c.validValue))
		})

		It(c.id+": a bogus "+c.key+" defaults and the event still persists", func() {
			detail := map[string]string{}
			for k, v := range c.baseDetail {
				detail[k] = v
			}
			detail[c.key] = "bogus-value"
			Expect(emittedField(c.eventType, detail, c.key)).To(Equal(c.defaultTo),
				"an out-of-contract value must resolve to the lineage default, never drop the event")
		})
	}

	// UT-AF-2930-009 pins the #2500 exemption: endpoint is the one enum
	// field that stays fail-closed — a denial record must never carry a
	// fabricated protocol, so an unknown value drops the event loudly.
	It("UT-AF-2930-009: an unknown endpoint stays fail-closed (never defaulted, #2500)", func() {
		store := &validatingStore{validate: sharedaudit.ValidateAuditEventRequest}
		adapter := NewStoreAdapter(store, logr.Discard())
		adapter.Emit(context.Background(), &Event{
			Type:          EventAuthAccessDenied,
			CorrelationID: "sess-2930",
			RequestID:     "sess-2930",
			UserID:        "operator@corp",
			Detail:        map[string]string{"tool_name": "kubectl_exec", "user_role": "viewer", "endpoint": "bogus-value"},
		})
		Expect(store.stored).To(BeEmpty(), "an unknown protocol must fail persist-path validation, not persist a fabricated endpoint")
	})

	// UT-AF-2930-011 (CodeRabbit PR #2944 r5055643870): the envelope
	// event_outcome must classify from the SAME normalized tool_outcome the
	// payload persists — otherwise a bogus value records payload failure
	// under envelope success and vanishes from failure-filtered queries.
	toolBase := map[string]string{"session_id": "sess-1", "tool_name": "kubectl_get", "execution_duration_ms": "100"}

	It("UT-AF-2930-011: a bogus tool_outcome classifies the envelope as failure too", func() {
		detail := map[string]string{}
		for k, v := range toolBase {
			detail[k] = v
		}
		detail["tool_outcome"] = "bogus-value"
		Expect(emittedOutcome(EventToolExecuted, detail)).To(Equal("failure"),
			"the envelope must not claim success over a payload normalized to failure")
	})

	It("UT-AF-2930-011: an absent tool_outcome classifies the envelope as failure (normalized like the payload)", func() {
		Expect(emittedOutcome(EventToolExecuted, toolBase)).To(Equal("failure"),
			"an absent tool_outcome is a producer bug; payload and envelope must both normalize to failure")
	})

	It("UT-AF-2930-011: a valid success tool_outcome keeps envelope success", func() {
		detail := map[string]string{}
		for k, v := range toolBase {
			detail[k] = v
		}
		detail["tool_outcome"] = "success"
		Expect(emittedOutcome(EventToolExecuted, detail)).To(Equal("success"))
	})

	It("UT-AF-2930-011: denied and timeout tool_outcomes classify the envelope as failure", func() {
		for _, outcome := range []string{"denied", "timeout"} {
			detail := map[string]string{}
			for k, v := range toolBase {
				detail[k] = v
			}
			detail["tool_outcome"] = outcome
			Expect(emittedOutcome(EventToolExecuted, detail)).To(Equal("failure"))
		}
	})
})
