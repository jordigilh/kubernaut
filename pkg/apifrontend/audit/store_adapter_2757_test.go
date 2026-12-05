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

// Contract for Issue #2757 (BR-API-021, BR-CRD-001, BR-AUDIT-005): Console
// remediation-case reads stay in the typed AF/DataStorage audit path with
// bounded, sanitized payloads (AU-2/AU-3), and survive the real persist-
// path validation against the embedded OpenAPI spec copies.
var _ = Describe("IT-AF-2757-AUDIT / IT-AF-2757-AUDIT-ADAPTER: typed Console remediation-case read audit events", func() {
	type entry struct {
		eventType   EventType
		resultState string
		expectedDS  string
		outcome     string
		rrName      string
	}

	DescribeTable("persists one sanitized typed event per authenticated remediation-case read",
		func(e entry) {
			store := &validatingStore{validate: sharedaudit.ValidateAuditEventRequest}
			adapter := NewStoreAdapter(store, logr.Discard())

			detail := map[string]string{
				"result_state": e.resultState,
				// Values the payload must never copy through.
				"returned_records": "rr-alpha/Deployment/web-frontend",
				"signal_labels":    "team=payments",
			}
			if e.rrName != "" {
				detail["rr_name"] = e.rrName
			}
			adapter.Emit(context.Background(), &Event{
				Type:          e.eventType,
				CorrelationID: "request-2757-correlation",
				RequestID:     "request-2757",
				UserID:        "alice",
				Detail:        detail,
			})

			Expect(store.stored).To(HaveLen(1), "Console remediation-case reads must not use the logged-only path")
			event := store.stored[0]
			Expect(event.EventType).To(Equal(e.expectedDS))
			Expect(event.EventAction).To(Equal("read"))
			Expect(string(event.EventOutcome)).To(Equal(e.outcome))
			Expect(event.CorrelationID).To(Equal("request-2757-correlation"))
			Expect(event.ActorType.Value).To(Equal("user"))
			Expect(event.ActorID.Value).To(Equal("alice"))

			payload, err := json.Marshal(event.EventData)
			Expect(err).NotTo(HaveOccurred())
			payloadText := string(payload)
			Expect(payloadText).To(ContainSubstring(`"result_state":"` + e.resultState + `"`))
			if e.rrName != "" {
				Expect(payloadText).To(ContainSubstring(`"rr_name":"` + e.rrName + `"`))
			}
			Expect(payloadText).NotTo(ContainSubstring("returned_records"))
			Expect(payloadText).NotTo(ContainSubstring("signal_labels"))
			Expect(payloadText).NotTo(ContainSubstring("web-frontend"))
		},
		Entry("case list success", entry{EventConsoleRemediationCaseListRead, "success", "apifrontend.console.remediation_case_list_read", "success", ""}),
		Entry("case list empty", entry{EventConsoleRemediationCaseListRead, "empty", "apifrontend.console.remediation_case_list_read", "success", ""}),
		Entry("case list forbidden", entry{EventConsoleRemediationCaseListRead, "forbidden", "apifrontend.console.remediation_case_list_read", "failure", ""}),
		Entry("case get success", entry{EventConsoleRemediationCaseGetRead, "success", "apifrontend.console.remediation_case_get_read", "success", "rr-alpha"}),
		Entry("case get partial", entry{EventConsoleRemediationCaseGetRead, "partial", "apifrontend.console.remediation_case_get_read", "success", "rr-alpha"}),
		Entry("case get not_found", entry{EventConsoleRemediationCaseGetRead, "not_found", "apifrontend.console.remediation_case_get_read", "failure", "rr-gone"}),
		Entry("workspace success", entry{EventConsoleRemediationCaseWorkspaceRead, "success", "apifrontend.console.remediation_case_workspace_read", "success", "rr-alpha"}),
		Entry("workspace unavailable", entry{EventConsoleRemediationCaseWorkspaceRead, "unavailable", "apifrontend.console.remediation_case_workspace_read", "failure", "rr-alpha"}),
	)

	It("validates every Console remediation-case payload against the generated event union", func() {
		store := &validatingStore{validate: sharedaudit.ValidateAuditEventRequest}
		adapter := NewStoreAdapter(store, logr.Discard())

		for _, eventType := range []EventType{EventConsoleRemediationCaseListRead, EventConsoleRemediationCaseGetRead, EventConsoleRemediationCaseWorkspaceRead} {
			adapter.Emit(context.Background(), &Event{
				Type:          eventType,
				CorrelationID: "request-2757-union",
				UserID:        "alice",
				Detail:        map[string]string{"result_state": "success", "rr_name": "rr-alpha"},
			})
		}

		Expect(store.stored).To(HaveLen(3))
		for _, event := range store.stored {
			Expect(event.EventData.Validate()).To(Succeed())
		}
	})

	It("preserves an authenticated rejected list read with a null rr_name", func() {
		store := &validatingStore{validate: sharedaudit.ValidateAuditEventRequest}
		adapter := NewStoreAdapter(store, logr.Discard())

		adapter.Emit(context.Background(), &Event{
			Type:          EventConsoleRemediationCaseListRead,
			CorrelationID: "request-2757-no-rr",
			UserID:        "alice",
			Detail:        map[string]string{"result_state": "unavailable"},
		})

		Expect(store.stored).To(HaveLen(1))
		Expect(store.stored[0].EventData.Validate()).To(Succeed())
		payload, err := json.Marshal(store.stored[0].EventData)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(payload)).To(ContainSubstring(`"rr_name":null`))
	})

	It("drops a malformed rr_name from the audit detail rather than failing DS-side validation", func() {
		store := &validatingStore{validate: sharedaudit.ValidateAuditEventRequest}
		adapter := NewStoreAdapter(store, logr.Discard())

		adapter.Emit(context.Background(), &Event{
			Type:          EventConsoleRemediationCaseGetRead,
			CorrelationID: "request-2757-bad-rr",
			UserID:        "alice",
			Detail:        map[string]string{"result_state": "unavailable", "rr_name": "rr-" + repeatHex(300)},
		})

		Expect(store.stored).To(HaveLen(1), "the attempt itself is still recorded")
		payload, err := json.Marshal(store.stored[0].EventData)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(payload)).To(ContainSubstring(`"rr_name":null`))
	})
})
