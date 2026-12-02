package audit

import (
	"context"

	"github.com/go-logr/logr"
	sharedaudit "github.com/jordigilh/kubernaut/pkg/audit"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// validatingStore mirrors BufferedAuditStore's persist contract: every
// stored event must pass ValidateAuditEventRequest against the EMBEDDED
// OpenAPI spec copy (pkg/audit/openapi_spec_data.yaml). #2749 review loop 4,
// finding 1: a stale embedded copy silently drops the read-audit event even
// though the ogen types accept it.
type validatingStore struct {
	stored   []*ogenclient.AuditEventRequest
	validate func(event *ogenclient.AuditEventRequest) error
}

func (s *validatingStore) StoreAudit(_ context.Context, event *ogenclient.AuditEventRequest) error {
	if err := s.validate(event); err != nil {
		return err
	}
	s.stored = append(s.stored, event)
	return nil
}

func (*validatingStore) Flush(context.Context) error { return nil }
func (*validatingStore) Close() error                { return nil }

var _ sharedaudit.AuditStore = (*validatingStore)(nil)

var _ = Describe("IT-AF-2749-022 [BR-AUDIT-005, CC7.2]: the console audit lifecycle read event survives the real persist-path validation", func() {
	It("passes the embedded-spec validation the BufferedAuditStore applies before buffering", func() {
		store := &validatingStore{validate: sharedaudit.ValidateAuditEventRequest}
		adapter := NewStoreAdapter(store, logr.Discard())

		adapter.Emit(context.Background(), &Event{
			Type:          EventConsoleAuditLifecycleRead,
			CorrelationID: "req-2749",
			RequestID:     "req-2749",
			UserID:        "auditor@corp",
			Detail: map[string]string{
				"result_state":            "partial",
				"correlation_fingerprint": "sha256:" + repeatHex(64),
				"total_events":            "120",
				"truncated":               "true",
			},
		})

		Expect(store.stored).To(HaveLen(1), "the read-audit event must be persisted, not dropped by validation")
		Expect(store.stored[0].EventType).To(Equal("apifrontend.console.audit_lifecycle_read"))
		Expect(store.stored[0].CorrelationID).To(Equal("req-2749"), "the persisted read event correlates by request id, never the business correlation")
		Expect(store.stored[0].EventOutcome).To(Equal(ogenclient.AuditEventRequestEventOutcomeSuccess), "partial (paged) reads persist as success")
	})
})
