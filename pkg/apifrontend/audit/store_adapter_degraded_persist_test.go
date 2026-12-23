package audit

import (
	"context"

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
	})
})
