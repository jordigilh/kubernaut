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

package audit

import (
	"context"
	"encoding/json"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	sharedaudit "github.com/jordigilh/kubernaut/pkg/audit"
)

// Contract for Issue #2766 (BR-API-021, BR-CRD-001, BR-AUDIT-005): Console
// execution-history reads stay in the typed AF/DataStorage audit path with
// bounded, sanitized payloads (AU-2/AU-3), and survive the real persist-
// path validation against the embedded OpenAPI spec copies.
var _ = Describe("IT-AF-2766-AUDIT / IT-AF-2766-AUDIT-ADAPTER: typed Console execution read audit events", func() {
	type entry struct {
		eventType   EventType
		resultState string
		expectedDS  string
		outcome     string
	}

	DescribeTable("persists one sanitized typed event per authenticated execution read",
		func(e entry) {
			store := &validatingStore{validate: sharedaudit.ValidateAuditEventRequest}
			adapter := NewStoreAdapter(store, logr.Discard())

			detail := map[string]string{
				"result_state": e.resultState,
				// Values the payload must never copy through.
				"returned_records": "we-alpha/rr-alpha",
				"target":           "payment/apps/v1/Deployment/payment-api",
			}
			adapter.Emit(context.Background(), &Event{
				Type:          e.eventType,
				CorrelationID: "request-2766-correlation",
				RequestID:     "request-2766",
				UserID:        "alice",
				Detail:        detail,
			})

			Expect(store.stored).To(HaveLen(1), "Console execution reads must not use the logged-only path")
			event := store.stored[0]
			Expect(event.EventType).To(Equal(e.expectedDS))
			Expect(event.EventAction).To(Equal("read"))
			Expect(string(event.EventOutcome)).To(Equal(e.outcome))
			Expect(event.CorrelationID).To(Equal("request-2766-correlation"))
			Expect(event.ActorType.Value).To(Equal("user"))
			Expect(event.ActorID.Value).To(Equal("alice"))

			payload, err := json.Marshal(event.EventData)
			Expect(err).NotTo(HaveOccurred())
			payloadText := string(payload)
			Expect(payloadText).To(ContainSubstring(`"result_state":"` + e.resultState + `"`))
			Expect(payloadText).To(ContainSubstring(`"cluster_id":null`), "#2793: no cluster dimension, so the DS payload must carry a null cluster_id")
			Expect(payloadText).NotTo(ContainSubstring("returned_records"))
			Expect(payloadText).NotTo(ContainSubstring("target"))
			Expect(payloadText).NotTo(ContainSubstring("payment-api"))
		},
		Entry("execution list success", entry{EventConsoleExecutionListRead, "success", "apifrontend.console.execution_list_read", "success"}),
		Entry("execution list empty", entry{EventConsoleExecutionListRead, "empty", "apifrontend.console.execution_list_read", "success"}),
		Entry("execution list forbidden", entry{EventConsoleExecutionListRead, "forbidden", "apifrontend.console.execution_list_read", "failure"}),
		Entry("execution list partial", entry{EventConsoleExecutionListRead, "partial", "apifrontend.console.execution_list_read", "success"}),
		Entry("execution get success", entry{EventConsoleExecutionGetRead, "success", "apifrontend.console.execution_get_read", "success"}),
		Entry("execution get not_found", entry{EventConsoleExecutionGetRead, "not_found", "apifrontend.console.execution_get_read", "failure"}),
		Entry("verification success", entry{EventConsoleExecutionVerificationRead, "success", "apifrontend.console.execution_verification_read", "success"}),
		Entry("verification partial (degraded DS effectiveness)", entry{EventConsoleExecutionVerificationRead, "partial", "apifrontend.console.execution_verification_read", "success"}),
		Entry("verification unavailable", entry{EventConsoleExecutionVerificationRead, "unavailable", "apifrontend.console.execution_verification_read", "failure"}),
	)

	It("validates every Console execution payload against the generated event union", func() {
		store := &validatingStore{validate: sharedaudit.ValidateAuditEventRequest}
		adapter := NewStoreAdapter(store, logr.Discard())

		for _, eventType := range []EventType{EventConsoleExecutionListRead, EventConsoleExecutionGetRead, EventConsoleExecutionVerificationRead} {
			adapter.Emit(context.Background(), &Event{
				Type:   eventType,
				UserID: "alice",
				Detail: map[string]string{"result_state": "success"},
			})
		}

		Expect(store.stored).To(HaveLen(3), "every execution read event type must persist")
		for _, event := range store.stored {
			Expect(event.EventData).NotTo(BeNil(), "the typed payload builder must be registered for %s", event.EventType)
		}
	})
})
