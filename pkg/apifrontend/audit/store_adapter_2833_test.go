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

// Contract for Issue #2833 Milestone C (BR-API-021, BR-AUDIT-005 v2.0):
// Console audit-reconstructed execution-HISTORY reads persist under their
// DISTINCT event types (never the live #2766 types — a reconstruction must
// not conflate with a live read in the CC7.2 trail), with bounded,
// sanitized payloads (AU-2/AU-3) that survive the real persist-path
// validation against the embedded OpenAPI spec copies.
var _ = Describe("IT-AF-2833-AUDIT-ADAPTER: typed Console execution history read audit events", func() {
	type entry struct {
		eventType   EventType
		resultState string
		expectedDS  string
		outcome     string
	}

	DescribeTable("persists one sanitized typed event per authenticated history read",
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
				CorrelationID: "request-2833-correlation",
				RequestID:     "request-2833",
				UserID:        "alice",
				Detail:        detail,
			})

			Expect(store.stored).To(HaveLen(1), "Console history reads must not use the logged-only path")
			event := store.stored[0]
			Expect(event.EventType).To(Equal(e.expectedDS))
			Expect(event.EventAction).To(Equal("read"))
			Expect(string(event.EventOutcome)).To(Equal(e.outcome))
			Expect(event.CorrelationID).To(Equal("request-2833-correlation"))
			Expect(event.ActorType.Value).To(Equal("user"))
			Expect(event.ActorID.Value).To(Equal("alice"))

			payload, err := json.Marshal(event.EventData)
			Expect(err).NotTo(HaveOccurred())
			payloadText := string(payload)
			Expect(payloadText).To(ContainSubstring(`"result_state":"` + e.resultState + `"`))
			Expect(payloadText).To(ContainSubstring(`"cluster_id":null`), "an unfiltered history read has no cluster dimension (#2793)")
			Expect(payloadText).NotTo(ContainSubstring("returned_records"))
			Expect(payloadText).NotTo(ContainSubstring("payment-api"))
		},
		Entry("history list success", entry{EventConsoleExecutionHistoryListRead, "success", "apifrontend.console.execution_history_list_read", "success"}),
		Entry("history list empty (confirmed empty correlation reconstruction)", entry{EventConsoleExecutionHistoryListRead, "empty", "apifrontend.console.execution_history_list_read", "success"}),
		Entry("history list forbidden", entry{EventConsoleExecutionHistoryListRead, "forbidden", "apifrontend.console.execution_history_list_read", "failure"}),
		Entry("history list partial (recordable dimension missing from the audit events)", entry{EventConsoleExecutionHistoryListRead, "partial", "apifrontend.console.execution_history_list_read", "success"}),
		Entry("history list unavailable (DS reconstruction failure)", entry{EventConsoleExecutionHistoryListRead, "unavailable", "apifrontend.console.execution_history_list_read", "failure"}),
		Entry("history get success", entry{EventConsoleExecutionHistoryGetRead, "success", "apifrontend.console.execution_history_get_read", "success"}),
		Entry("history get partial (contradictory-chain row error)", entry{EventConsoleExecutionHistoryGetRead, "partial", "apifrontend.console.execution_history_get_read", "success"}),
		Entry("history get not_found (outside the effective reconstruction window)", entry{EventConsoleExecutionHistoryGetRead, "not_found", "apifrontend.console.execution_history_get_read", "failure"}),
		Entry("history get unavailable (exhausted scan budget)", entry{EventConsoleExecutionHistoryGetRead, "unavailable", "apifrontend.console.execution_history_get_read", "failure"}),
	)

	It("IT-AF-2833-AUDIT-CLUSTER: a clusterId-filtered list read is cluster-qualified in the typed payload", func() {
		store := &validatingStore{validate: sharedaudit.ValidateAuditEventRequest}
		adapter := NewStoreAdapter(store, logr.Discard())

		adapter.Emit(context.Background(), &Event{
			Type:          EventConsoleExecutionHistoryListRead,
			CorrelationID: "request-2833-correlation",
			UserID:        "alice",
			Detail: map[string]string{
				"result_state": "success",
				"cluster_id":   "cluster-us-east-1",
			},
		})

		Expect(store.stored).To(HaveLen(1))
		payload, err := json.Marshal(store.stored[0].EventData)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(payload)).To(ContainSubstring(`"cluster_id":"cluster-us-east-1"`), "the fleet-scope filter is the read's cluster identity (Issue #1802)")
	})

	It("validates every Console execution history payload against the generated event union", func() {
		store := &validatingStore{validate: sharedaudit.ValidateAuditEventRequest}
		adapter := NewStoreAdapter(store, logr.Discard())

		for _, eventType := range []EventType{EventConsoleExecutionHistoryListRead, EventConsoleExecutionHistoryGetRead} {
			adapter.Emit(context.Background(), &Event{
				Type: eventType,
				Detail: map[string]string{
					"result_state":         "partial",
					"filter_fingerprint":   "sha256:0123456789abcdef",
					"resource_fingerprint": "sha256:0123456789abcdef",
				},
			})
		}
		Expect(store.stored).To(HaveLen(2), "both recorded events survive persist-path validation")
	})

	It("keeps the history event types distinct from the live execution read types", func() {
		Expect(EventConsoleExecutionHistoryListRead).NotTo(Equal(EventConsoleExecutionListRead))
		Expect(EventConsoleExecutionHistoryGetRead).NotTo(Equal(EventConsoleExecutionGetRead))
		Expect(string(EventConsoleExecutionHistoryListRead)).To(Equal("console.execution_history_list_read"))
		Expect(string(EventConsoleExecutionHistoryGetRead)).To(Equal("console.execution_history_get_read"))
	})
})
