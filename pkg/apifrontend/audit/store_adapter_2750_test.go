/*
Copyright 2026 Jordi Gil.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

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

// Contract for Issue #2750 / BR-API-021 (DD-AF-020): Console cluster reads
// stay in the typed AF/DataStorage audit path with bounded, sanitized
// payloads (AU-2/AU-3).
var _ = Describe("UT-AF-2750-012: typed Console cluster read audit events", func() {
	var (
		store   *capturingStore
		adapter audit.ClosableEmitter
	)

	BeforeEach(func() {
		store = &capturingStore{}
		adapter = audit.NewStoreAdapter(store, logr.Discard())
	})

	DescribeTable("persists one sanitized typed event per authenticated cluster read",
		func(eventType audit.EventType, resultState, expectedType, expectedOutcome string) {
			adapter.Emit(context.Background(), &audit.Event{
				Type:          eventType,
				CorrelationID: "request-2750-correlation",
				RequestID:     "request-2750",
				UserID:        "alice",
				ClusterID:     "prod-east",
				Detail: map[string]string{
					"result_state": resultState,
					// Values the payload must never copy through.
					"returned_records": "prod-east/provider=aws",
					"registry_labels":  "kubernaut.ai/environment=production",
				},
			})

			event := store.lastEvent()
			Expect(event).NotTo(BeNil(), "Console cluster reads must not use the logged-only path")
			Expect(event.EventType).To(Equal(expectedType))
			Expect(event.EventAction).To(Equal("read"))
			Expect(string(event.EventOutcome)).To(Equal(expectedOutcome))
			Expect(event.CorrelationID).To(Equal("request-2750-correlation"))
			Expect(event.ActorType.Value).To(Equal("user"))
			Expect(event.ActorID.Value).To(Equal("alice"))

			payload, err := json.Marshal(event.EventData)
			Expect(err).NotTo(HaveOccurred())
			payloadText := string(payload)
			Expect(payloadText).To(ContainSubstring(`"result_state":"` + resultState + `"`))
			Expect(payloadText).To(ContainSubstring(`"cluster_id":"prod-east"`))
			Expect(payloadText).NotTo(ContainSubstring("returned_records"))
			Expect(payloadText).NotTo(ContainSubstring("registry_labels"))
			Expect(payloadText).NotTo(ContainSubstring("provider=aws"))
		},
		Entry("cluster list success", audit.EventType("console.cluster_list_read"), "success", "apifrontend.console.cluster_list_read", "success"),
		Entry("cluster list empty", audit.EventType("console.cluster_list_read"), "empty", "apifrontend.console.cluster_list_read", "success"),
		Entry("cluster list forbidden", audit.EventType("console.cluster_list_read"), "forbidden", "apifrontend.console.cluster_list_read", "failure"),
		Entry("cluster get success", audit.EventType("console.cluster_get_read"), "success", "apifrontend.console.cluster_get_read", "success"),
		Entry("cluster get not_found", audit.EventType("console.cluster_get_read"), "not_found", "apifrontend.console.cluster_get_read", "failure"),
		Entry("cluster get unavailable", audit.EventType("console.cluster_get_read"), "unavailable", "apifrontend.console.cluster_get_read", "failure"),
	)

	It("validates every Console cluster payload against the generated event union", func() {
		adapter.Emit(context.Background(), &audit.Event{
			Type:          audit.EventType("console.cluster_get_read"),
			CorrelationID: "request-2750-union",
			UserID:        "alice",
			ClusterID:     "prod-east",
			Detail:        map[string]string{"result_state": "success"},
		})

		event := store.lastEvent()
		Expect(event).NotTo(BeNil())
		Expect(event.EventData.Validate()).To(Succeed())
		Expect(event.EventData.Type).To(Equal(ogenclient.AuditEventRequestEventDataType("apifrontend.console.cluster_get_read")))
	})

	It("preserves an authenticated rejected list read with a null cluster identity", func() {
		adapter.Emit(context.Background(), &audit.Event{
			Type:          audit.EventType("console.cluster_list_read"),
			CorrelationID: "request-2750-no-cluster",
			UserID:        "alice",
			Detail:        map[string]string{"result_state": "unavailable"},
		})

		event := store.lastEvent()
		Expect(event).NotTo(BeNil())
		Expect(event.EventData.Validate()).To(Succeed())
		payload, err := json.Marshal(event.EventData)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(payload)).To(ContainSubstring(`"cluster_id":null`))
	})
})
