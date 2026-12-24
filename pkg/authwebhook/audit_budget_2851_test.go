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
	"sync"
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
	//
	// CodeRabbit #2851 (4929851084/4929851100): the writer is GATED (entry
	// signal + release channel), not sleep-based — the buffer stays provably
	// full through the admission assertion — and the child deadline is
	// compared with the parent deadline DIRECTLY; Close's shutdown result is
	// asserted (the fifth admission deliberately drops an event).
	It("UT-AW-2851-035: a delayed lookup consumes the audit wait's budget (no clock restart)", func() {
		// Handler entry: the shared budget (2s here so the spec stays
		// robust on slow CI runners — the mechanism under test is deadline
		// inheritance, not the absolute value; CodeRabbit #2851
		// 4932130487).
		entryCtx, cancelEntry := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancelEntry()

		// The lookup stalls 500ms of the 2s budget.
		time.Sleep(500 * time.Millisecond)

		// The audit seam must inherit the REMAINING ~1.5s, not restart the
		// full budget.
		auditCtx, cancelAudit := admissionAuditCtx(entryCtx)
		defer cancelAudit()

		// CodeRabbit #2851 (4932130487): guard the setup-time assumption —
		// if the runner stalls past the budget during setup, the admission
		// would start expired and the abort-below-the-wait-limit proof
		// below degenerates. A 500ms floor gives the ~1.5s expected
		// remainder a 3x margin on slow runners; the full
		// entered-the-wait-then-aborted proof (blocked admission parked,
		// then shutdown-aborted) is covered deterministically by
		// UT-AU-2844-036's gated structure in pkg/audit.
		if deadline, ok := auditCtx.Deadline(); ok {
			remaining := time.Until(deadline)
			Expect(remaining).To(BeNumerically(">=", 500*time.Millisecond),
				"setup must leave a meaningful remainder of the inherited budget")
		}

		// DIRECT deadline comparison (CodeRabbit #2851 4929851084): the
		// child deadline IS the parent's — inheritance, not a fresh clock.
		childDeadline, childOK := auditCtx.Deadline()
		parentDeadline, parentOK := entryCtx.Deadline()
		Expect(childOK).To(BeTrue(), "the audit context must carry the inherited deadline")
		Expect(parentOK).To(BeTrue())
		Expect(childDeadline).To(Equal(parentDeadline),
			"the audit context inherits the shared entry-level deadline exactly — no clock restart")

		// Full buffer + GATED writer: the admission wait must abort within
		// the inherited remainder, far before the store's own 5s
		// AdmissionWaitLimit (which a restarted clock would have allowed).
		// BatchSize=2 so the writer parks in the batch-full write after two
		// events; BufferSize=2 so two more events fill the channel and the
		// budgeted fifth admission must block.
		gated := newGatedAW2851()
		storeConfig := audit.Config{
			BufferSize:         2,
			BatchSize:          2,
			FlushInterval:      10 * time.Second,
			MaxRetries:         1,
			AdmissionWaitLimit: 5 * time.Second,
		}
		Expect(storeConfig.Validate()).To(Succeed(),
			"an invalid config would silently fall back to DefaultConfig and unwedge the test")
		store, err := audit.NewBufferedStore(gated, storeConfig, "authwebhook", logr.Discard())
		Expect(err).ToNot(HaveOccurred())
		// Failure-safe cleanup registered IMMEDIATELY after construction
		// (CodeRabbit #2851 4929851023): release the gate BEFORE Close so a
		// failed assertion can never park Close on the gated writer, and
		// assert the shutdown disclosure — the fifth admission deliberately
		// drops an event, so Close must report exactly that loss class.
		defer func() {
			gated.unblock()
			closeErr := store.Close()
			Expect(closeErr).To(HaveOccurred(),
				"the deliberate admission drop must be disclosed at shutdown")
			Expect(closeErr.Error()).To(ContainSubstring("dropped"))
			// CodeRabbit #2851 (4934935981): the timeout error also
			// embeds dropped=N — reject it explicitly.
			Expect(closeErr.Error()).ToNot(ContainSubstring("timeout waiting"),
				"a shutdown timeout must not pass as the drop disclosure")
		}()

		// Fill: two events fill the batch (the gated flush parks the writer),
		// two more occupy the channel's two slots.
		for i := 0; i < 4; i++ {
			Expect(store.StoreAudit(context.Background(), validAWAuditEvent())).To(Succeed())
		}
		Eventually(gated.entered, "5s").Should(Receive(),
			"the writer must provably be inside the gated write before the admission assertion")

		// CodeRabbit #2851 (4933391272): the 500ms floor is re-checked AFTER
		// store construction and queue setup — those steps can consume the
		// remaining deadline, and an admission that starts with an
		// already-expired context passes the error assertions vacuously.
		// Failing loudly here keeps the spec's "abort below the wait
		// limit" proof sound.
		if deadline, ok := auditCtx.Deadline(); ok {
			// 100ms floor (widened from 250ms — CI runners under load and
			// the #2906 deps bump make store construction slower; the
			// budget is ~1.5s so 100ms still proves a meaningful
			// remainder and keeps the vacuous-pass guard sound).
			Expect(time.Until(deadline)).To(BeNumerically(">=", 100*time.Millisecond),
				"queue setup must still leave a meaningful remainder of the inherited budget")
		}

		start := time.Now()
		err = store.StoreAudit(auditCtx, validAWAuditEvent())
		elapsed := time.Since(start)

		Expect(err).To(HaveOccurred(),
			"the buffer-full admission must abort when the inherited budget expires")
		Expect(err.Error()).To(ContainSubstring("context deadline exceeded"))
		Expect(elapsed).To(BeNumerically("<", 2*time.Second),
			"aborts within the inherited ~1.5s remainder, not the store's 5s admission wait limit")
	})

	// UT-AW-2851-036 (CodeRabbit #2851, 4929851122): a parent deadline LATER
	// than the budget is CAPPED at the budget — the validator's standalone
	// path (no entry-level budget, e.g. a 30s parent) can never let a
	// buffer-full admission wait outlive the response margin.
	It("UT-AW-2851-036: caps the audit wait at the budget when the parent deadline is later", func() {
		parentCtx, cancelParent := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancelParent()

		auditCtx, cancelAudit := admissionAuditCtx(parentCtx)
		defer cancelAudit()

		childDeadline, ok := auditCtx.Deadline()
		Expect(ok).To(BeTrue())
		budget := audit.AdmissionWebhookDeadline - auditWebhookResponseMargin
		Expect(time.Until(childDeadline)).To(BeNumerically("<=", budget),
			"the audit wait is capped at the budget even with a later parent deadline")
		Expect(time.Until(childDeadline)).To(BeNumerically(">", budget-2*time.Second),
			"the cap is the full budget, not something shorter")
	})
})

// gatedAW2851 gates the background writer deterministically for the budget
// specs: StoreBatch signals entry and blocks on the release channel (closed
// by the spec's single failure-safe deferred cleanup) before succeeding.
type gatedAW2851 struct {
	entered chan struct{}
	release chan struct{}
	relOnce sync.Once
}

func newGatedAW2851() *gatedAW2851 {
	return &gatedAW2851{
		entered: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
}

func (g *gatedAW2851) StoreBatch(_ context.Context, _ []*api.AuditEventRequest) error {
	select {
	case g.entered <- struct{}{}:
	default:
	}
	<-g.release
	return nil
}

func (g *gatedAW2851) unblock() { g.relOnce.Do(func() { close(g.release) }) }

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
