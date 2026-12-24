package audit

import (
	"context"
	"encoding/json"

	"github.com/go-logr/logr"
	sharedaudit "github.com/jordigilh/kubernaut/pkg/audit"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// Issue #2918: the statemachine recovery's `degraded` marker
// ("unresolved" for the transient-verification path, "true" for the
// committed-but-degraded path) must survive DS persistence so the stored
// AU-12 trail distinguishes a confirmed transition from an
// unresolved/optimistic or degraded-confirmed one (BR-AUDIT-005, FedRAMP
// AU-3/AU-12; DD-AF-025 covers the same-version wire change).
//
// The emission lands via PR #2908 (not yet merged at this branch's base);
// these specs pin the persistence contract that emission writes into.
//
// The validatingStore lineage mirrors BufferedAuditStore's persist
// contract: every stored event must pass ValidateAuditEventRequest against
// the embedded OpenAPI spec copy before buffering (pattern:
// store_adapter_audit_lifecycle_persist_test.go, #2749).
var _ = Describe("UT-AF-2918-001 [BR-AUDIT-005, AU-3, AU-12]: the session_phase_changed degraded marker survives the real persist-path validation", func() {

	emitted := func(detail map[string]string) *validatingStore {
		store := &validatingStore{validate: sharedaudit.ValidateAuditEventRequest}
		adapter := NewStoreAdapter(store, logr.Discard())
		adapter.Emit(context.Background(), &Event{
			Type:          EventSessionPhaseChanged,
			CorrelationID: "sess-2918",
			RequestID:     "sess-2918",
			UserID:        "operator@corp",
			Detail:        detail,
		})
		return store
	}

	// serializedDegraded asserts the durable JSON wire shape (CodeRabbit
	// review 6486182306): the typed Degraded assertions alone cannot catch a
	// generated-encoder regression that stops emitting the field, because
	// ValidateAuditEventRequest passes on optional-field absence.
	serializedDegraded := func(event json.Marshaler) any {
		raw, err := event.MarshalJSON()
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		var envelope struct {
			EventData map[string]any `json:"event_data"`
		}
		ExpectWithOffset(1, json.Unmarshal(raw, &envelope)).To(Succeed())
		ExpectWithOffset(1, envelope.EventData).NotTo(BeNil(), "event_data must be present in the serialized event")
		return envelope.EventData["degraded"]
	}

	It("persists degraded=\"unresolved\" (transient-verification path) into the stored payload", func() {
		store := emitted(map[string]string{
			"session_id": "sess-2918",
			"from_phase": "Verifying",
			"to_phase":   "Running",
			"degraded":   "unresolved",
		})

		Expect(store.stored).To(HaveLen(1), "the event must be persisted, not dropped by validation")
		payload, ok := store.stored[0].EventData.GetApifrontendSessionPhaseChangedPayload()
		Expect(ok).To(BeTrue(), "event_data must decode as the phase_changed payload")
		Expect(payload.Degraded.IsSet()).To(BeTrue(), "the degraded marker must survive persistence")
		Expect(string(payload.Degraded.Value)).To(Equal("unresolved"))
		Expect(serializedDegraded(store.stored[0])).To(Equal("unresolved"),
			"the serialized event_data must carry degraded=\"unresolved\" — catches a generated-encoder regression the typed assertions cannot")
	})

	It("UT-AF-2918-002: persists degraded=\"true\" (committed-but-degraded path) into the stored payload", func() {
		store := emitted(map[string]string{
			"session_id": "sess-2918",
			"from_phase": "Pending",
			"to_phase":   "Running",
			"degraded":   "true",
		})

		Expect(store.stored).To(HaveLen(1))
		payload, ok := store.stored[0].EventData.GetApifrontendSessionPhaseChangedPayload()
		Expect(ok).To(BeTrue())
		Expect(payload.Degraded.IsSet()).To(BeTrue())
		Expect(string(payload.Degraded.Value)).To(Equal("true"))
		Expect(serializedDegraded(store.stored[0])).To(Equal("true"),
			"the serialized event_data must carry degraded=\"true\"")
	})

	It("UT-AF-2918-003: leaves degraded unset (absent, not empty-string) when the emission omits the key", func() {
		store := emitted(map[string]string{
			"session_id": "sess-2918",
			"from_phase": "Pending",
			"to_phase":   "Running",
		})

		Expect(store.stored).To(HaveLen(1))
		payload, ok := store.stored[0].EventData.GetApifrontendSessionPhaseChangedPayload()
		Expect(ok).To(BeTrue())
		Expect(payload.Degraded.IsSet()).To(BeFalse(), "absence must persist as field absence, never an empty string")
		Expect(serializedDegraded(store.stored[0])).To(BeNil(),
			"the serialized event_data must omit the degraded key entirely when the emission omits it")
	})
})
