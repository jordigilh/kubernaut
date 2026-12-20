package handler

// mcp_followup_internal_test.go exercises the follow-up registry and
// EventStore wrapper at their unexported seams (#2884 CodeRabbit round-4):
// the binding-held started marker (R4-3), the priming-append exclusion
// (R4-4), and the token-scoped placeholder rollback (R4-5). The
// HTTP-surface cells live in mcp_followup_test.go (external package).

import (
	"context"
	"iter"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
)

// internalFakeAuditor captures audit events for the internal cells.
type internalFakeAuditor struct {
	mu     sync.Mutex
	events []*audit.Event
}

func (f *internalFakeAuditor) Emit(_ context.Context, event *audit.Event) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, event)
}

func (f *internalFakeAuditor) startedEvents() []*audit.Event {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*audit.Event
	for _, ev := range f.events {
		if ev.Type == audit.EventFollowupSessionStarted {
			out = append(out, ev)
		}
	}
	return out
}

// internalStubEventStore is a no-op inner EventStore.
type internalStubEventStore struct{}

func (s *internalStubEventStore) Open(context.Context, string, string) error { return nil }
func (s *internalStubEventStore) Append(context.Context, string, string, []byte) error {
	return nil
}
func (s *internalStubEventStore) After(context.Context, string, string, int) iter.Seq2[[]byte, error] {
	return nil
}
func (s *internalStubEventStore) SessionClosed(context.Context, string) error { return nil }

var _ = Describe("follow-up registry and event-store wrapper internals (#2884 round-4)", func() {
	It("UT-AF-2884-022 [R4-3/R4-4]: the started marker rides the binding — priming appends excluded, late appends re-create nothing", func() {
		registry := newFollowupRegistry()
		aud := &internalFakeAuditor{}
		store := &followupEventStore{inner: &internalStubEventStore{}, registry: registry, auditor: aud}
		registry.bind("sre@corp", "rr-terminal-001", "sess-a")
		class := &followupRequestClass{IsFollowup: true, RRID: "rr-terminal-001", Principal: "sre@corp", Phase: "Completed"}
		ctx := context.WithValue(context.Background(), followupContextKey{}, class)

		// SSE priming append (nil data): excluded (R4-4) — the SDK calls
		// Append with no data before the initialize parameters decode.
		Expect(store.Append(ctx, "sess-a", "s1", nil)).NotTo(HaveOccurred())
		Expect(aud.startedEvents()).To(BeEmpty(),
			"the SDK's empty-data priming append must not emit a started event")

		// Real successful response: emits exactly once (R4-3).
		Expect(store.Append(ctx, "sess-a", "s1", []byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))).NotTo(HaveOccurred())
		Expect(aud.startedEvents()).To(HaveLen(1))

		// Duplicate append: no second emission.
		Expect(store.Append(ctx, "sess-a", "s2", []byte(`{"jsonrpc":"2.0","id":2,"result":{}}`))).NotTo(HaveOccurred())
		Expect(aud.startedEvents()).To(HaveLen(1))

		// Teardown releases the marker with the binding; a late append
		// re-creates nothing and leaks no state (R4-3: no startedSeen
		// outliving the session).
		_, _, _, found := registry.evict("sess-a")
		Expect(found).To(BeTrue())
		Expect(store.Append(ctx, "sess-a", "s3", []byte(`{"jsonrpc":"2.0","id":3,"result":{}}`))).NotTo(HaveOccurred())
		Expect(aud.startedEvents()).To(HaveLen(1),
			"a late append after SessionClosed must not re-emit the started event")
	})

	It("UT-AF-2884-023a [R4-5]: a failed initialize's deferred rollback cannot remove another request's placeholder", func() {
		registry := newFollowupRegistry()

		// A claims and binds, then its session is torn down (the SDK's
		// initialize-failure SessionClosed at streamable.go:764-769).
		_, tokenA, ok := registry.claim("sre@corp", "rr-terminal-001")
		Expect(ok).To(BeTrue())
		registry.bind("sre@corp", "rr-terminal-001", "sess-a")
		_, _, _, found := registry.evict("sess-a")
		Expect(found).To(BeTrue())

		// B claims the now-free pair while A's deferred cleanup has not run.
		_, tokenB, okB := registry.claim("sre@corp", "rr-terminal-001")
		Expect(okB).To(BeTrue())

		// A's deferred rollback runs: it must NOT remove B's reservation.
		registry.rollback("sre@corp", "rr-terminal-001", tokenA)
		sid, bound := registry.boundSession("sre@corp", "rr-terminal-001")
		Expect(bound).To(BeTrue())
		Expect(isPlaceholder(sid)).To(BeTrue(), "B's placeholder survives A's deferred rollback")

		// B's own rollback (matching token) still works — the pair is
		// never permanently blocked.
		registry.rollback("sre@corp", "rr-terminal-001", tokenB)
		_, boundAfter := registry.boundSession("sre@corp", "rr-terminal-001")
		Expect(boundAfter).To(BeFalse())
	})
})
