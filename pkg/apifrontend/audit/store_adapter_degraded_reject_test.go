package audit

import (
	"context"

	"github.com/go-logr/logr"
	sharedaudit "github.com/jordigilh/kubernaut/pkg/audit"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// UT-AF-2918-004 documents the persist-path boundary for the degraded
// marker (OCR round-1 finding, waived with reason): the adapter performs no
// adapter-level enum validation — same convention as every other
// enum-constrained payload field in this adapter (e.g. JoinMode) — and an
// out-of-contract value is rejected fail-closed by the embedded-spec
// persist-path validation (SI-10), never silently stored with a corrupted
// marker.
var _ = Describe("IT-AF-2918-004 [BR-AUDIT-005, SI-10]: an out-of-contract degraded value is rejected at the persist-path validation", func() {
	It("drops the event rather than persisting a corrupted marker", func() {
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
		Expect(store.stored).To(BeEmpty(), "unknown value must be rejected at persist-path validation, not silently stored")
	})
})
