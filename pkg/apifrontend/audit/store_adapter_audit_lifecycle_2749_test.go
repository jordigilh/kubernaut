package audit

import (
	"encoding/json"

	"github.com/go-faster/jx"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("BR-AUDIT-005: console audit lifecycle read payload (#2749)", func() {
	It("UT-AF-2749-012: the read event persists a typed, fingerprinted payload with paging honesty signals", func() {
		event := &Event{
			Type:          EventConsoleAuditLifecycleRead,
			CorrelationID: "rr-2749",
			RequestID:     "req-2749",
			Detail: map[string]string{
				"result_state":            "partial",
				"correlation_fingerprint": "sha256:" + repeatHex(64),
				"total_events":            "120",
				"truncated":               "true",
			},
		}

		Expect(hasTypedPayload(event.Type)).To(BeTrue(), "the read event must be persisted, not logged-only")

		union, err := buildEventDataChecked(event)
		Expect(err).NotTo(HaveOccurred())
		Expect(union.Validate()).To(Succeed())

		var encoder jx.Encoder
		union.Encode(&encoder)
		var fields map[string]json.RawMessage
		Expect(json.Unmarshal(encoder.Bytes(), &fields)).To(Succeed())
		Expect(string(fields["event_type"])).To(MatchJSON(`"apifrontend.console.audit_lifecycle_read"`))
		Expect(string(fields["result_state"])).To(MatchJSON(`"partial"`))
		Expect(string(fields["correlation_fingerprint"])).To(MatchJSON(`"sha256:` + repeatHex(64) + `"`))
		Expect(string(fields["total_events"])).To(MatchJSON(`120`))
		Expect(string(fields["truncated"])).To(MatchJSON(`true`))
		Expect(string(fields["request_id"])).To(MatchJSON(`"req-2749"`))
		Expect(fields).NotTo(HaveKey("correlation_id"), "the raw correlation id is never echoed in the payload")
	})

	It("UT-AF-2749-013: a not_found read outcome is persisted as a failure outcome (CC7.2)", func() {
		event := &Event{
			Type:          EventConsoleAuditLifecycleRead,
			CorrelationID: "rr-unknown",
			Detail:        map[string]string{"result_state": "not_found"},
		}
		Expect(eventOutcome(event)).To(Equal(ogenclient.AuditEventRequestEventOutcomeFailure))
	})

	It("UT-AF-2749-014: a partial (paged) read outcome is persisted as a success outcome (CC7.2)", func() {
		// Review finding 2: a truncated page is normal paging behavior; a
		// failure outcome here would fire failure alerting on every paged
		// console audit read.
		event := &Event{
			Type:          EventConsoleAuditLifecycleRead,
			CorrelationID: "rr-2749",
			Detail:        map[string]string{"result_state": "partial", "total_events": "120", "truncated": "true"},
		}
		Expect(eventOutcome(event)).To(Equal(ogenclient.AuditEventRequestEventOutcomeSuccess))
	})
})

func repeatHex(n int) string {
	bytes := make([]byte, n)
	for i := range bytes {
		bytes[i] = 'a'
	}
	return string(bytes)
}
