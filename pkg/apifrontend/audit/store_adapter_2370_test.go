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

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
)

// #2370 CodeRabbit F3: the browser-safe cancel route emits
// ka.result_received with tool_outcome=failure on KA rejections and
// downstream failures; StoreAdapter.eventOutcome previously classified
// every EventKAResultReceived as success. The assertions run on the
// converted AuditEventRequest (the production wire object), not the
// in-memory Event.
var _ = Describe("UT-AF-2370-015: ka.result_received failure outcomes survive the StoreAdapter", func() {
	var store *capturingStore
	var adapter audit.ClosableEmitter

	BeforeEach(func() {
		store = &capturingStore{}
		adapter = audit.NewStoreAdapter(store, logr.Discard())
	})

	It("records tool_outcome=failure as a failure outcome", func() {
		adapter.Emit(context.Background(), &audit.Event{
			Type:          audit.EventKAResultReceived,
			CorrelationID: "rr-2370-f3",
			Detail: map[string]string{
				"rr_id":        "rr-2370-f3",
				"result_type":  "cancelled",
				"tool_outcome": "failure",
			},
		})

		evt := store.lastEvent()
		Expect(evt).NotTo(BeNil())
		Expect(string(evt.EventOutcome)).To(Equal("failure"),
			"a failed cancellation must be auditable as a failure (AU-2/AU-3)")
		Expect(evt.CorrelationID).To(Equal("rr-2370-f3"),
			"the RR correlation must survive the conversion (CodeRabbit F2)")
	})

	It("keeps success for tool_outcome=success and for emitters that omit the field", func() {
		adapter.Emit(context.Background(), &audit.Event{
			Type:   audit.EventKAResultReceived,
			Detail: map[string]string{"session_id": "sess-1", "result_type": "rca_complete", "tool_outcome": "success"},
		})
		Expect(string(store.lastEvent().EventOutcome)).To(Equal("success"))

		adapter.Emit(context.Background(), &audit.Event{
			Type:   audit.EventKAResultReceived,
			Detail: map[string]string{"session_id": "sess-1", "result_type": "rca_complete"},
		})
		Expect(string(store.lastEvent().EventOutcome)).To(Equal("success"),
			"pre-existing emitters that omit tool_outcome must be unchanged")
	})
})
