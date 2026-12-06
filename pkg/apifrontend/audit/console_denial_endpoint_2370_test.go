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
	sharedaudit "github.com/jordigilh/kubernaut/pkg/audit"
)

// #2370 CodeRabbit round 3 (AUrHS): the auth.access_denied endpoint enum
// previously allowed only a2a/mcp, so BufferedAuditStore's schema
// validation silently DROPPED every denial emitted by the Console routes
// ("console", "console-investigation-cancel"). The enum now carries both
// Console values; this spec proves a cancel-route denial survives the full
// conversion + validation pipeline (AU-2/AU-12).
var _ = Describe("UT-AF-2370-027: Console denial endpoints survive audit validation", func() {
	var store *capturingStore
	var adapter audit.ClosableEmitter

	BeforeEach(func() {
		store = &capturingStore{}
		adapter = audit.NewStoreAdapter(store, logr.Discard())
	})

	It("accepts the console-investigation-cancel endpoint", func() {
		adapter.Emit(context.Background(), &audit.Event{
			Type:          audit.EventAuthAccessDenied,
			UserID:        "sre@kubernaut.ai",
			CorrelationID: "rr-2370-denied",
			Detail: map[string]string{
				"endpoint": "console-investigation-cancel",
				"reason":   "console_cancel_authorization",
			},
		})

		evt := store.lastEvent()
		Expect(evt).NotTo(BeNil(), "the denial event must be stored, not dropped by validation")
		Expect(sharedaudit.ValidateAuditEventRequest(evt)).To(Succeed(),
			"the Console cancel-route denial must pass the embedded audit schema validation")
	})

	It("accepts the plain console endpoint (console_access.go parity)", func() {
		adapter.Emit(context.Background(), &audit.Event{
			Type:   audit.EventAuthAccessDenied,
			UserID: "viewer@kubernaut.ai",
			Detail: map[string]string{
				"endpoint": "console",
				"reason":   "console_access_denied",
			},
		})

		evt := store.lastEvent()
		Expect(evt).NotTo(BeNil())
		Expect(sharedaudit.ValidateAuditEventRequest(evt)).To(Succeed())
	})
})
