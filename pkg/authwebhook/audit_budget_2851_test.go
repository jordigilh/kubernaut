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

package authwebhook

import (
	"context"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	audit "github.com/jordigilh/kubernaut/pkg/audit"
	api "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
)

// UT-AW-2851-034 (CodeRabbit #2851, comment 4922874532 / plan item C1): the
// admission audit budget must stay strictly below the apiserver webhook
// deadline. admissionAuditCtx derives its budget as
// AdmissionWebhookDeadline - auditWebhookResponseMargin; nothing fails if
// that margin were ever set to 0 or negative — this pin does.
//
// BR-AUDIT-005 / ADR-032: a budget ≥ the deadline would let a buffer-full
// admission wait consume the whole webhook window, converting backpressure
// into webhook timeouts (#2769 wedge precedent).
// NOTE: this file lives in package `authwebhook` (internal) to pin the
// unexported auditWebhookResponseMargin; it registers into the same Ginkgo
// suite as suite_test.go (package authwebhook_test).
var _ = Describe("admission audit budget pin (Issue #2844, CodeRabbit #2851)", func() {
	It("UT-AW-2851-034: reserves a positive response margin below the admission webhook deadline", func() {
		budget := audit.AdmissionWebhookDeadline - auditWebhookResponseMargin
		Expect(budget).To(BeNumerically(">", 0),
			"the budget must be positive: a non-positive margin breaks the derivation")
		Expect(budget).To(BeNumerically("<", audit.AdmissionWebhookDeadline),
			"the audit-store portion must leave response margin inside the webhook deadline")
		Expect(audit.DefaultAdmissionWaitLimit).To(BeNumerically("<=", budget),
			"the default admission wait must fit inside the budget (defense-in-depth, not a behavior change)")
		Expect(auditWebhookResponseMargin).To(BeNumerically(">=", 500*time.Millisecond),
			"the reserved margin must be non-trivial so the handler can still respond")
	})

	// UT-AW-2851-035 (CodeRabbit #2851, comment 4924711594): the budget is
	// established ONCE at handler entry; a slow lookup consumes the audit
	// wait's budget instead of the audit seam restarting a fresh one. A
	// buffer-full admission under the inherited remaining budget must abort
	// within that remainder — never extend past the shared deadline.
	It("UT-AW-2851-035: a delayed lookup consumes the audit wait's budget (no clock restart)", func() {
		// Handler entry: the shared budget (short here so the spec is fast —
		// the mechanism under test is deadline inheritance, not the 8s value).
		entryCtx, cancelEntry := context.WithTimeout(context.Background(), 800*time.Millisecond)
		defer cancelEntry()

		// The lookup stalls 500ms of the 800ms budget.
		time.Sleep(500 * time.Millisecond)

		// The audit seam must inherit the REMAINING ~300ms, not restart the
		// full budget.
		auditCtx, cancelAudit := admissionAuditCtx(entryCtx)
		defer cancelAudit()

		deadline, ok := auditCtx.Deadline()
		Expect(ok).To(BeTrue(), "the audit context must carry the inherited deadline")
		remaining := time.Until(deadline)
		Expect(remaining).To(BeNumerically(">", 0))
		Expect(remaining).To(BeNumerically("<", 400*time.Millisecond),
			"the audit wait inherits the shared budget's remaining time — no clock restart after a slow lookup")

		// Full buffer + wedged writer: the admission wait must abort within
		// the inherited remainder, far before the store's own 5s
		// AdmissionWaitLimit (which a restarted clock would have allowed).
		// BatchSize=2 so the writer parks in a 2s batch-full write after two
		// events; BufferSize=2 so two more events fill the channel and the
		// budgeted fifth admission must block.
		wedged := &slowDSClient2851{delay: 2 * time.Second}
		storeConfig := audit.Config{
			BufferSize:         2,
			BatchSize:          2,
			FlushInterval:      10 * time.Second,
			MaxRetries:         1,
			AdmissionWaitLimit: 5 * time.Second,
		}
		Expect(storeConfig.Validate()).To(Succeed(),
			"an invalid config would silently fall back to DefaultConfig and unwedge the test")
		store, err := audit.NewBufferedStore(wedged, storeConfig, "authwebhook", logr.Discard())
		Expect(err).ToNot(HaveOccurred())
		defer func() { _ = store.Close() }()

		// Fill: two events fill the batch (the 2s flush parks the writer),
		// two more occupy the channel's two slots.
		for i := 0; i < 4; i++ {
			Expect(store.StoreAudit(context.Background(), validAWAuditEvent())).To(Succeed())
		}

		start := time.Now()
		err = store.StoreAudit(auditCtx, validAWAuditEvent())
		elapsed := time.Since(start)

		Expect(err).To(HaveOccurred(),
			"the buffer-full admission must abort when the inherited budget expires")
		Expect(err.Error()).To(ContainSubstring("context deadline exceeded"))
		Expect(elapsed).To(BeNumerically("<", 1*time.Second),
			"aborts within the inherited ~300ms remainder, not the store's 5s admission wait limit")
	})
})

// slowDSClient2851 parks each StoreBatch for `delay` before succeeding —
// weds the writer so a test can hold the buffer full.
type slowDSClient2851 struct {
	delay time.Duration
}

func (c *slowDSClient2851) StoreBatch(_ context.Context, _ []*api.AuditEventRequest) error {
	time.Sleep(c.delay)
	return nil
}

// validAWAuditEvent builds a minimal valid audit event for the authwebhook
// budget spec (admission envelope shape, see buildAuditEnvelope).
func validAWAuditEvent() *api.AuditEventRequest {
	event := audit.NewAuditEventRequest()
	audit.SetEventType(event, EventTypeConfigReloaded)
	audit.SetEventCategory(event, EventCategorySecurity)
	audit.SetEventAction(event, "reloaded")
	audit.SetEventOutcome(event, audit.OutcomeSuccess)
	audit.SetActor(event, "user", "test-user")
	audit.SetResource(event, "Config", "ca_cert")
	audit.SetCorrelationID(event, "budget-2851")
	event.EventData = api.NewAuthwebhookConfigReloadedPayloadAuditEventRequestEventData(api.AuthwebhookConfigReloadedPayload{
		EventType: api.AuthwebhookConfigReloadedPayloadEventTypeAuthwebhookConfigReloaded,
		Component: "ca_cert",
	})
	return event
}
