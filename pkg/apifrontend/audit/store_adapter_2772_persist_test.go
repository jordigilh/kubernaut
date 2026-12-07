package audit

import (
	"context"

	"github.com/go-logr/logr"
	sharedaudit "github.com/jordigilh/kubernaut/pkg/audit"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// IT-AF-2772-PERSIST-001 [BR-AUDIT-005, AU-2/AU-3, CC7.2]: the policy-context
// read event must survive the BufferedAuditStore's embedded-spec validation.
// The ogen client alone cannot catch a stale embedded copy, so this exercises
// the same validator the real persist path applies.
var _ = Describe("IT-AF-2772-PERSIST: policy-context audit event survives the real persist path", func() {
	It("passes the embedded-spec validation the BufferedAuditStore applies before buffering", func() {
		store := &validatingStore{validate: sharedaudit.ValidateAuditEventRequest}
		adapter := NewStoreAdapter(store, logr.Discard())

		adapter.Emit(context.Background(), &Event{
			Type:          EventConsolePolicyContextRead,
			CorrelationID: "req-2772",
			RequestID:     "req-2772",
			UserID:        "author@corp",
			// #2793: the policy-context read emits no cluster identity.
			Detail:        map[string]string{"result_state": "success"},
		})

		Expect(store.stored).To(HaveLen(1), "the policy-context read event must be persisted, not dropped by validation")
		Expect(store.stored[0].EventType).To(Equal("apifrontend.console.policy_context_read"))
		Expect(store.stored[0].CorrelationID).To(Equal("req-2772"))
	})
})
