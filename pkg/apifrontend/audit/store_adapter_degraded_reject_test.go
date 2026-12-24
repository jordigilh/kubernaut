package audit

import (
	"context"

	"github.com/go-logr/logr"
	sharedaudit "github.com/jordigilh/kubernaut/pkg/audit"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// UT-AF-2918-004 pins the containment boundary for out-of-contract
// degraded values (OCR round-1 finding, fixed per the ambiguityReasonValue
// precedent, DD-AF-012): the adapter skips a bogus or empty marker instead
// of persisting it — an invalid enum value would otherwise fail the
// embedded-spec persist-path validation and drop the whole AU-12 event for
// the transition. The event itself must stay persistable. The emission
// lands via PR #2908 (not yet merged at this branch's base).
var _ = Describe("UT-AF-2918-004 [BR-AUDIT-005, AU-3, AU-12, SI-10]: an out-of-contract degraded value is contained, not allowed to drop the AU-12 event", func() {
	It("persists the transition without the marker for a bogus value", func() {
		store := &validatingStore{validate: sharedaudit.ValidateAuditEventRequest}
		adapter := NewStoreAdapter(store, logr.Discard())
		adapter.Emit(context.Background(), &Event{
			Type:          EventSessionPhaseChanged,
			CorrelationID: "sess-2918",
			RequestID:     "sess-2918",
			UserID:        "operator@corp",
			Detail: map[string]string{
				"session_id": "sess-2918",
				"from_phase": "Verifying",
				"to_phase":   "Running",
				"degraded":   "bogus-value",
			},
		})
		Expect(store.stored).To(HaveLen(1), "the transition must persist even when a producer emits a bogus marker value")
		payload, ok := store.stored[0].EventData.GetApifrontendSessionPhaseChangedPayload()
		Expect(ok).To(BeTrue())
		Expect(payload.Degraded.IsSet()).To(BeFalse(), "a bogus marker must be skipped, never persisted")
	})

	It("persists the transition without the marker for a present-but-empty value", func() {
		store := &validatingStore{validate: sharedaudit.ValidateAuditEventRequest}
		adapter := NewStoreAdapter(store, logr.Discard())
		adapter.Emit(context.Background(), &Event{
			Type:          EventSessionPhaseChanged,
			CorrelationID: "sess-2918",
			RequestID:     "sess-2918",
			UserID:        "operator@corp",
			Detail: map[string]string{
				"session_id": "sess-2918",
				"from_phase": "Verifying",
				"to_phase":   "Running",
				"degraded":   "",
			},
		})
		Expect(store.stored).To(HaveLen(1), "the transition must persist even when a producer emits an empty marker value")
		payload, ok := store.stored[0].EventData.GetApifrontendSessionPhaseChangedPayload()
		Expect(ok).To(BeTrue())
		Expect(payload.Degraded.IsSet()).To(BeFalse(), "an empty-string marker is out-of-contract (the schema enum excludes \"\") and must persist as field absence, never an empty string")
	})
})
