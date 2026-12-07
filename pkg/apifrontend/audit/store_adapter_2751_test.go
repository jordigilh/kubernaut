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

// Contract for Issue #2751 / BR-AUDIT-005: every authenticated Console
// workflow-catalog read persists through the typed AF/DataStorage audit
// union with actor attribution and bounded, fingerprint-only payloads
// (AU-2/AU-3), and failure states classify as failures (CC7.2 evidence).
var _ = Describe("IT-AF-2751-AUDIT: typed Console workflow read audit events", func() {
	var (
		store   *capturingStore
		adapter audit.ClosableEmitter
	)

	BeforeEach(func() {
		store = &capturingStore{}
		adapter = audit.NewStoreAdapter(store, logr.Discard())
	})

	DescribeTable("persists one sanitized typed event per authenticated catalog read",
		func(eventType audit.EventType, resultState, expectedType, expectedOutcome string) {
			adapter.Emit(context.Background(), &audit.Event{
				Type:          eventType,
				CorrelationID: "request-2751-correlation",
				RequestID:     "request-2751",
				UserID:        "alice",
				// #2793: the workflow-catalog read emits no cluster identity.
				Detail: map[string]string{
					"result_state":         resultState,
					"filter_fingerprint":   "sha256:filter-fingerprint",
					"resource_fingerprint": "sha256:resource-fingerprint",
					// Values the handler must never copy into an audit payload.
					"workflow_names":   "restart-pod,scale-replicas",
					"arbitrary_filter": "status=Active&token=secret-token",
				},
			})

			event := store.lastEvent()
			Expect(event).NotTo(BeNil(), "authenticated Console catalog reads must not use the logged-only path")
			Expect(event.EventType).To(Equal(expectedType))
			Expect(event.EventAction).To(Equal("read"))
			Expect(string(event.EventOutcome)).To(Equal(expectedOutcome))
			Expect(event.CorrelationID).To(Equal("request-2751-correlation"))
			Expect(event.ActorType.Value).To(Equal("user"))
			Expect(event.ActorID.Value).To(Equal("alice"))

			payload, err := json.Marshal(event.EventData)
			Expect(err).NotTo(HaveOccurred())
			payloadText := string(payload)
			Expect(payloadText).To(ContainSubstring(`"result_state":"` + resultState + `"`))
			Expect(payloadText).To(ContainSubstring(`"cluster_id":null`), "#2793: no cluster dimension, so the DS payload must carry a null cluster_id")
			Expect(payloadText).NotTo(ContainSubstring("workflow_names"))
			Expect(payloadText).NotTo(ContainSubstring("secret-token"))
			Expect(payloadText).NotTo(ContainSubstring("arbitrary_filter"))
		},
		Entry("workflow list success", audit.EventType("console.workflow_list_read"), "success", "apifrontend.console.workflow_list_read", "success"),
		Entry("workflow list empty", audit.EventType("console.workflow_list_read"), "empty", "apifrontend.console.workflow_list_read", "success"),
		Entry("workflow list forbidden", audit.EventType("console.workflow_list_read"), "forbidden", "apifrontend.console.workflow_list_read", "failure"),
		Entry("workflow get not found", audit.EventType("console.workflow_get_read"), "not_found", "apifrontend.console.workflow_get_read", "failure"),
		Entry("workflow get success", audit.EventType("console.workflow_get_read"), "success", "apifrontend.console.workflow_get_read", "success"),
	)

	It("UT-AF-2751-AUDIT-UNION-001: the generated event union validates every workflow read payload", func() {
		adapter.Emit(context.Background(), &audit.Event{
			Type:          audit.EventType("console.workflow_get_read"),
			CorrelationID: "request-2751-union",
			UserID:        "alice",
			Detail: map[string]string{
				"result_state":         "not_found",
				"resource_fingerprint": "sha256:resource-fingerprint",
			},
		})

		event := store.lastEvent()
		Expect(event).NotTo(BeNil())
		Expect(event.EventData.Validate()).To(Succeed())
		Expect(event.EventData.Type).To(Equal(ogenclient.AuditEventRequestEventDataType("apifrontend.console.workflow_get_read")))
		payload, err := json.Marshal(event.EventData)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(payload)).To(ContainSubstring(`"cluster_id":null`))
	})
})
