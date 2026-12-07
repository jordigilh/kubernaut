package audit_test

import (
	"context"
	"encoding/json"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
)

// Contract for Issue #2772 / BR-AUDIT-005: every authenticated policy-context
// read persists through the typed AF/DataStorage audit union with actor
// attribution and a bounded payload (AU-2/AU-3), and failure states classify
// as failures (CC7.2 evidence). Policy source and case ids never enter it.
var _ = Describe("IT-AF-2772-AUDIT: typed Console policy-context read events", func() {
	var (
		store   *capturingStore
		adapter audit.ClosableEmitter
	)

	BeforeEach(func() {
		store = &capturingStore{}
		adapter = audit.NewStoreAdapter(store, logr.Discard())
	})

	DescribeTable("persists one sanitized typed event per authenticated read",
		func(resultState, expectedOutcome string) {
			adapter.Emit(context.Background(), &audit.Event{
				Type:          audit.EventConsolePolicyContextRead,
				CorrelationID: "request-2772-correlation",
				RequestID:     "request-2772",
				UserID:        "alice",
				// #2793: the policy-context read emits no cluster identity.
				Detail: map[string]string{
					"result_state":  resultState,
					"policy_source": "package main; secret-token",
					"case_ids":      "rr-42,rr-43",
				},
			})

			event := store.lastEvent()
			Expect(event).NotTo(BeNil(), "authenticated Console reads must not use the logged-only path")
			Expect(event.EventType).To(Equal("apifrontend.console.policy_context_read"))
			Expect(event.EventAction).To(Equal("read"))
			Expect(string(event.EventOutcome)).To(Equal(expectedOutcome))
			Expect(event.CorrelationID).To(Equal("request-2772-correlation"))
			Expect(event.ActorType.Value).To(Equal("user"))
			Expect(event.ActorID.Value).To(Equal("alice"))

			payload, err := json.Marshal(event.EventData)
			Expect(err).NotTo(HaveOccurred())
			payloadText := string(payload)
			Expect(payloadText).To(ContainSubstring(`"result_state":"` + resultState + `"`))
			Expect(payloadText).To(ContainSubstring(`"cluster_id":null`), "#2793: no cluster dimension, so the DS payload must carry a null cluster_id")
			Expect(payloadText).NotTo(ContainSubstring("policy_source"))
			Expect(payloadText).NotTo(ContainSubstring("case_ids"))
			Expect(payloadText).NotTo(ContainSubstring("secret-token"))
		},
		Entry("success", "success", "success"),
		Entry("forbidden", "forbidden", "failure"),
		Entry("unavailable", "unavailable", "failure"),
	)

	It("UT-AF-2772-AUDIT-UNION-001: the generated event union validates the policy-context payload", func() {
		adapter.Emit(context.Background(), &audit.Event{
			Type:          audit.EventConsolePolicyContextRead,
			CorrelationID: "request-2772-union",
			UserID:        "alice",
			Detail:        map[string]string{"result_state": "success"},
		})

		event := store.lastEvent()
		Expect(event).NotTo(BeNil())
		Expect(event.EventData.Validate()).To(Succeed())
		Expect(event.EventData.Type).To(Equal(ogenclient.AuditEventRequestEventDataType("apifrontend.console.policy_context_read")))
	})
})
