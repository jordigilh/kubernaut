package audit

import (
	"context"

	"github.com/go-logr/logr"
	sharedaudit "github.com/jordigilh/kubernaut/pkg/audit"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// UT-AF-2918-004 pins the containment boundary for a bogus degraded value
// (OCR round-1 finding, fixed per the ambiguityReasonValue precedent,
// DD-AF-012): the adapter skips an out-of-contract marker instead of
// persisting it — an invalid enum value would otherwise fail the
// embedded-spec persist-path validation and drop the whole AU-12 event for
// the transition. The event itself must stay persistable.
var _ = Describe("IT-AF-2918-004 [BR-AUDIT-005, AU-3, AU-12, SI-10]: an out-of-contract degraded value is contained, not allowed to drop the AU-12 event", func() {
	It("persists the transition without the marker", func() {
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
})
