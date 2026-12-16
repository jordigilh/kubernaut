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
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	audit "github.com/jordigilh/kubernaut/pkg/audit"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
)

// Deferred-413 retry lane specs (CodeRabbit #2851, comment 4935323317;
// round-7 plan): a singleton rejected with HTTP 413 is cap-bound, not
// poison — DataStorage's maxBodySize is OPERATOR-CONFIGURABLE, so the
// event stays recoverable in a bounded lane OUTSIDE the write lane and is
// retried by the deferred worker, never blocking later events (BR-AUDIT-005,
// ADR-032; FedRAMP AU-9 observability).

// sizeCapClient accepts a batch iff the TOTAL marshaled size of its events
// stays under the CURRENT cap (atomic — specs raise it to simulate an
// operator maxBodySize increase); otherwise it rejects with HTTP 413,
// mirroring DataStorage's request-body-cap semantics (aggregate-size
// rejection: a batch can 413 while its singleton halves fit).
//
// Delegates accepted batches to the inner mock (m3 probe: the boundary is
// the marshaled byte total — exactly-at-cap accepts, +1 byte rejects).
type sizeCapClient struct {
	inner     *MockDataStorageClient
	capBytes  atomic.Int64
	lastTotal atomic.Int64
	// attempts counts EVERY StoreBatch call (writer and deferred worker
	// alike) so UT-047 can prove buffer-arm arrivals trigger no sweep
	// attempts (round-8 plan T5/B4).
	attempts atomic.Int64
}

func newSizeCapClient(inner *MockDataStorageClient, capBytes int64) *sizeCapClient {
	c := &sizeCapClient{inner: inner}
	c.capBytes.Store(capBytes)
	return c
}

func (c *sizeCapClient) StoreBatch(ctx context.Context, events []*ogenclient.AuditEventRequest) error {
	c.attempts.Add(1)
	total := int64(0)
	for _, e := range events {
		if e == nil {
			continue
		}
		b, err := json.Marshal(e)
		if err != nil {
			return err
		}
		total += int64(len(b))
	}
	if total > c.capBytes.Load() {
		return audit.NewHTTPError(413, "request entity too large: batch exceeds the configured body cap")
	}
	c.lastTotal.Store(total)
	return c.inner.StoreBatch(ctx, events)
}

// oversizedEvent returns a test event at the OpenAPI correlation-id
// maximum (255 chars) — the largest VALID event, used with a computed
// cap to simulate a singleton over the DataStorage body cap.
func oversizedEvent(suffix string) *ogenclient.AuditEventRequest {
	e := createTestEvent()
	e.CorrelationID = "oversized-" + suffix + "-" + strings.Repeat("x", 200)
	return e
}

// capBetweenEvents returns a cap ABOVE the smaller event and BELOW the
// bigger one: any batch containing the bigger event rejects with 413, its
// singleton defers, and the smaller event passes.
func capBetweenEvents(smaller, bigger *ogenclient.AuditEventRequest) int64 {
	s, err := json.Marshal(smaller)
	if err != nil {
		panic(err)
	}
	b, err := json.Marshal(bigger)
	if err != nil {
		panic(err)
	}
	if int64(len(b)) <= int64(len(s)) {
		panic("capBetweenEvents: bigger must marshal larger than smaller")
	}
	return (int64(len(s))+int64(len(b)))/2 + 1
}

// capForBisectableBatch returns a cap ABOVE every single event and ABOVE
// every half-batch but BELOW the full batch: the full batch rejects with
// 413, bisection's halves reject too, and every singleton fits — the
// aggregate rejection resolves entirely into written singletons.
func capForBisectableBatch(events ...*ogenclient.AuditEventRequest) int64 {
	maxSingle := int64(0)
	for _, e := range events {
		b, err := json.Marshal(e)
		if err != nil {
			panic(err)
		}
		if int64(len(b)) > maxSingle {
			maxSingle = int64(len(b))
		}
	}
	return maxSingle + maxSingle/2 + 1
}

// capBelowEveryEvent returns a byte cap smaller than any single test
// event — every singleton write rejects with 413 (lane-filling specs).
func capBelowEveryEvent(events ...*ogenclient.AuditEventRequest) int64 {
	minSingle := int64(1 << 62)
	for _, e := range events {
		b, err := json.Marshal(e)
		if err != nil {
			panic(err)
		}
		if int64(len(b)) < minSingle {
			minSingle = int64(len(b))
		}
	}
	return minSingle - 1
}

// expectDeferFlush asserts a defer-phase driving flush discloses the
// deferral (round-8 plan T3, CodeRabbit #2851, 4938047141): the singleton
// 413 defers during THIS flush, so the result must carry the deferred
// sentinel — never silently nil, never an unrelated error.
func expectDeferFlush(err error) {
	// TOLERANT variant — ONLY for specs where a batch-full write can
	// process the event BEFORE the explicit flush (BatchSize=1 specs):
	// the pre-empting batch-full flush defers the singleton, the explicit
	// flush then drains an empty batch and legitimately returns nil
	// (CodeRabbit #2851, 4938047141: "accept only nil or the expected
	// disclosure and fail on unrelated errors"). Non-preemptible specs
	// MUST use requireDeferFlush (CodeRabbit #2851, 4939493560).
	if err == nil {
		return
	}
	ExpectWithOffset(1, errors.Is(err, audit.ErrDeferredDuringFlush)).To(BeTrue(),
		"a defer-phase flush must disclose the deferral; got: %v", err)
}

// requireDeferFlush STRICTLY requires the deferred disclosure — nil fails
// (batch-full preemption is impossible at the calling site: fewer events
// stored than BatchSize, so the explicit flush provably owns the write),
// and any unrelated error shape fails (CodeRabbit #2851, 4939493560).
func requireDeferFlush(err error) {
	ExpectWithOffset(1, err).To(HaveOccurred(),
		"a defer-phase flush must disclose the deferral — nil would falsely certify the event")
	ExpectWithOffset(1, errors.Is(err, audit.ErrDeferredDuringFlush)).To(BeTrue(),
		"a defer-phase flush must disclose the deferral; got: %v", err)
}

// expectQuarantineFlush asserts a driving flush whose singleton is
// terminally quarantined (both queues full, or a content conflict)
// discloses the quarantine (round-8 plan T3).
func expectQuarantineFlush(err error) {
	// TOLERANT variant — ONLY for batch-full-preemptible specs (see
	// expectDeferFlush). Non-preemptible specs MUST use
	// requireQuarantineFlush (CodeRabbit #2851, 4939493560).
	if err == nil {
		return
	}
	ExpectWithOffset(1, errors.Is(err, audit.ErrQuarantinedDuringFlush)).To(BeTrue(),
		"a quarantine-phase flush must disclose the accepted loss; got: %v", err)
}

// requireQuarantineFlush STRICTLY requires the quarantine disclosure —
// nil fails (no batch-full preemption possible at the calling site), and
// any unrelated error shape fails (CodeRabbit #2851, 4939493560).
func requireQuarantineFlush(err error) {
	ExpectWithOffset(1, err).To(HaveOccurred(),
		"a quarantine-phase flush must disclose the accepted loss — nil would falsely certify the event")
	ExpectWithOffset(1, errors.Is(err, audit.ErrQuarantinedDuringFlush)).To(BeTrue(),
		"a quarantine-phase flush must disclose the accepted loss; got: %v", err)
}

// slowAdmitClient is a size-cap client whose under-cap writes sleep a
// fixed delay first — used by UT-056 to prove a deferred write needing
// longer than the OLD 2s attempt budget can complete (round-8 plan P8,
// CodeRabbit #2851, 4938047255).
type slowAdmitClient struct {
	inner    *MockDataStorageClient
	capBytes atomic.Int64
	delay    time.Duration
}

func (c *slowAdmitClient) StoreBatch(ctx context.Context, events []*ogenclient.AuditEventRequest) error {
	total := int64(0)
	for _, e := range events {
		if e == nil {
			continue
		}
		b, err := json.Marshal(e)
		if err != nil {
			return err
		}
		total += int64(len(b))
	}
	if total > c.capBytes.Load() {
		return audit.NewHTTPError(413, "request entity too large")
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(c.delay):
	}
	return c.inner.StoreBatch(ctx, events)
}

// mockHasCorrelationPrefix reports whether the mock has durably written
// any event whose correlation id starts with the prefix (UT-054's
// promoted-member pin; same test package — the mock's fields are
// accessible).
func mockHasCorrelationPrefix(m *MockDataStorageClient, prefix string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, batch := range m.batches {
		for _, e := range batch {
			if e != nil && strings.HasPrefix(e.CorrelationID, prefix) {
				return true
			}
		}
	}
	return false
}

// gated409Client combines size-cap semantics (see sizeCapClient) with a
// gated 409: once ARMED, the deferred retry attempt of the given
// correlation parks on the release channel and then rejects with 409;
// every other batch takes the normal size-check path and delegates to
// the inner mock. The delegate counter lets UT-057 observe that the
// writer's write is IN FLIGHT before releasing the gate (round-8 plan
// A2 probe: a worker-side quarantine landing mid-flush must not pollute
// the flush result).
type gated409Client struct {
	inner      *MockDataStorageClient
	capBytes   atomic.Int64
	gateCorr   string
	armed      atomic.Bool
	release    chan struct{}
	parked     chan struct{}
	parkedOnce sync.Once
	delegates  atomic.Int64
}

func (c *gated409Client) StoreBatch(ctx context.Context, events []*ogenclient.AuditEventRequest) error {
	for _, e := range events {
		if e != nil && c.armed.Load() && e.CorrelationID == c.gateCorr {
			c.parkedOnce.Do(func() { close(c.parked) })
			<-c.release
			return audit.NewHTTPError(409, "event id conflict")
		}
	}
	total := int64(0)
	for _, e := range events {
		if e == nil {
			continue
		}
		b, err := json.Marshal(e)
		if err != nil {
			return err
		}
		total += int64(len(b))
	}
	if total > c.capBytes.Load() {
		return audit.NewHTTPError(413, "request entity too large")
	}
	c.delegates.Add(1)
	return c.inner.StoreBatch(ctx, events)
}

// sizeCapPoisonClient combines the size-cap and poison behaviors: a batch
// containing the poison correlation rejects 400; otherwise the aggregate
// size check applies (413); accepted batches delegate to the mock. Used by
// the UT-046 joined-sentinel shapes.
type sizeCapPoisonClient struct {
	inner               *MockDataStorageClient
	poisonCorrelationID string
	capBytes            atomic.Int64
}

func (c *sizeCapPoisonClient) StoreBatch(ctx context.Context, events []*ogenclient.AuditEventRequest) error {
	for _, e := range events {
		if e != nil && e.CorrelationID == c.poisonCorrelationID {
			return audit.NewHTTPError(400, "schema violation: poison event")
		}
	}
	total := int64(0)
	for _, e := range events {
		if e == nil {
			continue
		}
		b, err := json.Marshal(e)
		if err != nil {
			return err
		}
		total += int64(len(b))
	}
	if total > c.capBytes.Load() {
		return audit.NewHTTPError(413, "request entity too large")
	}
	return c.inner.StoreBatch(ctx, events)
}

// hangingPhaseClient is a size-cap client with a hang phase: while
// hangMode is set, StoreBatch counts the attempt and blocks until its
// context expires (simulating a hung DataStorage for the sweep-bound
// specs; gatedDSClient honors ctx.Done the same way).
type hangingPhaseClient struct {
	capBytes  atomic.Int64
	hangMode  atomic.Bool
	attempts  atomic.Int64
	writtenMu sync.Mutex
	written   []*ogenclient.AuditEventRequest
}

func (c *hangingPhaseClient) StoreBatch(ctx context.Context, events []*ogenclient.AuditEventRequest) error {
	c.attempts.Add(1)
	if c.hangMode.Load() {
		<-ctx.Done()
		return ctx.Err()
	}
	total := int64(0)
	for _, e := range events {
		if e == nil {
			continue
		}
		b, err := json.Marshal(e)
		if err != nil {
			return err
		}
		total += int64(len(b))
	}
	if total > c.capBytes.Load() {
		return audit.NewHTTPError(413, "request entity too large")
	}
	c.writtenMu.Lock()
	c.written = append(c.written, events...)
	c.writtenMu.Unlock()
	return nil
}

var _ = Describe("BufferedAuditStore deferred-413 retry lane (Issue #2844, CodeRabbit #2851 4935323317)", func() {
	var ctx context.Context
	var logger *errorCaptureLogger

	BeforeEach(func() {
		ctx = context.Background()
		logger = newErrorCaptureLogger()
	})

	Describe("StoreAuditVerified classification of deferred outcomes", func() {
		// UT-AU-2844-046 (CodeRabbit #2851, 4935323317; round-7 plan
		// B-R2-1/B-R3-1/M-R4-1/m-R3-5): a deferred event is NEVER certified
		// and NEVER misclassified as accepted loss — across the reachable
		// flush-error shapes.
		It("UT-AU-2844-046: classifies deferred and quarantined outcomes correctly across flush-error shapes", func() {
			// Shape 1 (explicit-flush deferral): our verified event defers;
			// the flush carries the deferred sentinel; classification is
			// recoverable-pending, not accepted loss.
			mock := NewMockDataStorageClient()
			ours := oversizedEvent("046-ours")
			sizeCap := newSizeCapClient(mock, capBetweenEvents(createTestEvent(), ours))
			store, err := audit.NewBufferedStore(sizeCap, audit.Config{
				BufferSize: 100, BatchSize: 10, FlushInterval: 60 * time.Second, MaxRetries: 1,
			}, "test-service", logger.logr)
			Expect(err).ToNot(HaveOccurred())
			defer func() { expectCloseDiscloses(store.Close(), "deferred") }()

			verifiedErr := audit.StoreAuditVerified(ctx, store, ours)
			Expect(verifiedErr).To(HaveOccurred())
			Expect(errors.Is(verifiedErr, audit.ErrDeferredDuringFlush)).To(BeTrue(),
				"shape 1: our deferred event fails verification with the deferred sentinel")
			Expect(errors.Is(verifiedErr, audit.ErrQuarantinedDuringFlush)).To(BeFalse(),
				"shape 1: a deferred event is recoverable-pending, NEVER accepted loss")
			Expect(store.(*audit.BufferedAuditStore).Deferred413Len()).To(Equal(int64(1)))

			// Shape 2 (joined sentinel, our event DEFERRED): a foreign poison
			// quarantines in the same flush that defers our event — the
			// quarantine branch must NOT blind-certify our deferred event
			// (B-R3-1 pin).
			mock2 := NewMockDataStorageClient()
			ours2 := oversizedEvent("046-joined-ours")
			poison := createTestEvent()
			poison.CorrelationID = "poison-046"
			reject := &sizeCapPoisonClient{inner: mock2, poisonCorrelationID: "poison-046"}
			reject.capBytes.Store(capBetweenEvents(createTestEvent(), ours2))
			store2, err := audit.NewBufferedStore(reject, audit.Config{
				BufferSize: 100, BatchSize: 10, FlushInterval: 60 * time.Second, MaxRetries: 1,
			}, "test-service", logger.logr)
			Expect(err).ToNot(HaveOccurred())
			defer func() { expectCloseDiscloses(store2.Close(), "deferred") }()

			Expect(store2.StoreAudit(ctx, poison)).To(Succeed())
			verifiedErr2 := audit.StoreAuditVerified(ctx, store2, ours2)
			Expect(verifiedErr2).To(HaveOccurred())
			Expect(errors.Is(verifiedErr2, audit.ErrDeferredDuringFlush)).To(BeTrue(),
				"shape 2: our deferred event stays recoverable-pending under the joined sentinel")
			Expect(errors.Is(verifiedErr2, audit.ErrQuarantinedDuringFlush)).To(BeFalse(),
				"shape 2: the quarantine half of the joined disclosure must not swallow our deferred classification")
			Expect(store2.(*audit.BufferedAuditStore).QuarantinedCount()).To(Equal(int64(1)),
				"the foreign poison IS quarantined")

			// Shape 3 (joined sentinel, OUR event QUARANTINED — M-R4-1): our
			// verified event is the poison; a foreign big event defers in the
			// same flush. The deferred-sentinel-carrying error must route our
			// quarantined event to the QUARANTINE classification (terminal
			// accepted loss), never to pending.
			mock3 := NewMockDataStorageClient()
			foreignBig := oversizedEvent("046-foreign-big")
			reject3 := &sizeCapPoisonClient{inner: mock3, poisonCorrelationID: "poison-046-ours"}
			reject3.capBytes.Store(capBetweenEvents(createTestEvent(), foreignBig))
			ourPoison := createTestEvent()
			ourPoison.CorrelationID = "poison-046-ours"
			store3, err := audit.NewBufferedStore(reject3, audit.Config{
				BufferSize: 100, BatchSize: 10, FlushInterval: 60 * time.Second, MaxRetries: 1,
			}, "test-service", logger.logr)
			Expect(err).ToNot(HaveOccurred())
			defer func() { expectCloseDiscloses(store3.Close(), "quarantined") }()

			Expect(store3.StoreAudit(ctx, foreignBig)).To(Succeed())
			verifiedErr3 := audit.StoreAuditVerified(ctx, store3, ourPoison)
			Expect(verifiedErr3).To(HaveOccurred())
			Expect(errors.Is(verifiedErr3, audit.ErrQuarantinedDuringFlush)).To(BeTrue(),
				"shape 3: our quarantined event reaches the quarantine classification even under a deferred-sentinel-carrying flush error")
			Expect(errors.Is(verifiedErr3, audit.ErrDeferredDuringFlush)).To(BeFalse(),
				"shape 3: a quarantined event is never misrouted to recoverable-pending")
			Expect(store3.(*audit.BufferedAuditStore).Deferred413Len()).To(Equal(int64(1)),
				"the foreign big event is the deferred one")
		})

		// UT-AU-2844-046b: a nil Flush over a lane whose tracked event was
		// deferred by an EARLIER write must surface the deferred outcome,
		// not blind-certify (B-R3-1's verifyOutcomeAfterFlush half).
		//
		// Round-8 plan T1/A1 (CodeRabbit #2851, 4938047126): the event
		// carries a deterministic EventID and the earlier plain write defers
		// the original, so the verification flush's re-admitted copy
		// dedup-drops at defer time (no NEW deferral delta) and the
		// verification flush returns NIL — the nil path is forced
		// deterministically instead of raced against a tick (the explicit
		// flush could previously handle the event before the first tick,
		// letting the deferred-sentinel branch satisfy every assertion
		// even if the nil path blind-certified).
		It("UT-AU-2844-046b: a nil-Flush verification surfaces the deferred outcome", func() {
			mock := NewMockDataStorageClient()
			ours := oversizedEvent("046b")
			ours.EventID.SetTo(deterministicTestUUID())
			sizeCap := newSizeCapClient(mock, capBelowEveryEvent(ours, createTestEvent()))
			store, err := audit.NewBufferedStore(sizeCap, audit.Config{
				BufferSize: 100, BatchSize: 10,
				FlushInterval: 60 * time.Second, // no tick races — determinism
				MaxRetries:    1,
			}, "test-service", logger.logr)
			Expect(err).ToNot(HaveOccurred())
			defer func() { expectCloseDiscloses(store.Close(), "deferred") }()

			// Admit the tracked event once; the earlier write defers it.
			Expect(store.StoreAudit(ctx, ours)).To(Succeed())
			firstFlush := store.Flush(ctx)
			Expect(errors.Is(firstFlush, audit.ErrDeferredDuringFlush)).To(BeTrue(),
				"the earlier write defers the tracked event (deferred disclosure)")

			// Raw Flush on the drained lane: nothing to flush, no new
			// deferral — the nil path's precondition.
			Expect(store.Flush(ctx)).To(Succeed(),
				"the raw flush over the drained lane returns nil — the nil path itself")

			// The verification flush re-admits a same-EventID same-content
			// copy: it dedup-drops at defer time (no new deferral counter
			// delta), so the flush result is nil and ONLY the per-event
			// registry outcome can refuse certification.
			verifiedErr := audit.StoreAuditVerified(ctx, store, ours)
			Expect(verifiedErr).To(HaveOccurred(),
				"a deferred event is never certified through the nil path")
			Expect(errors.Is(verifiedErr, audit.ErrDeferredDuringFlush)).To(BeTrue(),
				"the nil path reports the deferred sentinel from the registry outcome")
			Expect(errors.Is(verifiedErr, audit.ErrQuarantinedDuringFlush)).To(BeFalse(),
				"pending, never accepted loss")
			Expect(store.(*audit.BufferedAuditStore).Deferred413Len()).To(Equal(int64(1)))
		})

		// UT-AU-2844-046c (m-R3-5): a foreign store's deferred-sentinel
		// error fails closed — no registry to check, never certified
		// (UT-AU-2844-032's fail-closed pin extended to the new sentinel).
		It("UT-AU-2844-046c: fails closed for a foreign store's deferred sentinel", func() {
			foreign := &deferredFlushingFakeStore{}
			err := audit.StoreAuditVerified(ctx, foreign, createTestEvent())
			Expect(err).To(HaveOccurred(),
				"a foreign store's deferred-sentinel disclosure must never be blind-certified")
			Expect(errors.Is(err, audit.ErrDeferredDuringFlush)).To(BeTrue(),
				"the sentinel stays reachable so callers can classify the pending state")
		})
	})

	Describe("413 deferral, recovery, and lane bounds", func() {
		// UT-AU-2844-040: a singleton over the CURRENT cap is DEFERRED, not
		// quarantined — the lane continues (later events are written), the
		// deferral is disclosed on the Flush result, and the event stays
		// recoverable (CR 4935323317's core requirement).
		It("UT-AU-2844-040: singleton 413 defers instead of quarantining and does not block the lane", func() {
			mock := NewMockDataStorageClient()
			big := oversizedEvent("040")
			small := createTestEvent()
			sizeCap := newSizeCapClient(mock, capBetweenEvents(small, big))
			store, err := audit.NewBufferedStore(sizeCap, audit.Config{
				BufferSize:    100,
				BatchSize:     10,
				FlushInterval: 60 * time.Second,
				MaxRetries:    1,
			}, "test-service", logger.logr)
			Expect(err).ToNot(HaveOccurred())
			// The big event is still deferred at Close — the unwritten
			// remainder is a disclosed loss class (UT-043 pins it fully).
			defer func() { expectCloseDiscloses(store.Close(), "deferred") }()

			Expect(store.StoreAudit(ctx, big)).To(Succeed())
			Expect(store.StoreAudit(ctx, createTestEvent())).To(Succeed())

			flushErr := store.Flush(ctx)
			// The batch [big, small] exceeds the cap -> bisection -> the
			// big singleton defers (413), the small singleton is written.
			// The deferral MUST be disclosed: a nil would falsely certify
			// the big event as durably written (round-7 plan B1 option (a)).
			Expect(flushErr).To(HaveOccurred(),
				"a deferral during an explicit flush must be disclosed, never nil")
			Expect(errors.Is(flushErr, audit.ErrDeferredDuringFlush)).To(BeTrue(),
				"the deferred sentinel must be reachable via errors.Is")
			Expect(errors.Is(flushErr, audit.ErrQuarantinedDuringFlush)).To(BeFalse(),
				"a deferred event is recoverable-pending, NEVER accepted-loss")

			concrete := store.(*audit.BufferedAuditStore)
			Expect(concrete.Deferred413Count()).To(Equal(int64(1)),
				"the big singleton is deferred exactly once")
			Expect(concrete.Deferred413Len()).To(Equal(int64(1)),
				"one event awaits a cap raise in the lane")
			Expect(concrete.QuarantinedCount()).To(Equal(int64(0)),
				"a cap-bound event is NOT quarantined")
			Expect(mock.TotalEventsWritten()).To(Equal(1),
				"the small event is written — the lane is not blocked")
		})

		// UT-AU-2844-041: raising the cap (the operator action this design
		// exists for) admits the deferred event on the worker's next cycle.
		It("UT-AU-2844-041: a deferred event is written after the cap is raised", func() {
			mock := NewMockDataStorageClient()
			big := oversizedEvent("041")
			sizeCap := newSizeCapClient(mock, capBetweenEvents(createTestEvent(), big))
			store, err := audit.NewBufferedStore(sizeCap, audit.Config{
				BufferSize:    100,
				BatchSize:     10,
				FlushInterval: 60 * time.Second,
				MaxRetries:    1,
			}, "test-service", logger.logr)
			Expect(err).ToNot(HaveOccurred())
			defer func() { ExpectWithOffset(1, store.Close()).To(Succeed()) }()

			Expect(store.StoreAudit(ctx, oversizedEvent("041"))).To(Succeed())
			Expect(store.StoreAudit(ctx, createTestEvent())).To(Succeed())
			Expect(store.Flush(ctx)).To(HaveOccurred()) // deferral disclosure

			// The operator raises the DataStorage cap.
			sizeCap.capBytes.Store(1024 * 1024)

			// The next explicit flush KICKS the deferred worker's sweep
			// (post-reply, off the writer — round-8 plan DD).
			Expect(store.Flush(ctx)).To(Succeed(),
				"the empty-batch flush succeeds; the kick runs the sweep post-reply")
			concrete := store.(*audit.BufferedAuditStore)
			Eventually(func() int64 { return concrete.Deferred413Len() }, "5s").Should(Equal(int64(0)),
				"the deferred event must leave the lane once the cap admits it")
			Expect(mock.TotalEventsWritten()).To(Equal(2),
				"both events are durably written after the cap raise")
			Expect(concrete.QuarantinedCount()).To(Equal(int64(0)))
		})

		// UT-AU-2844-042 (v6, CodeRabbit #2851 comment 4936986387): the
		// lane is bounded at 100 — the 101st deferred event moves to the
		// bounded deferred-OVERFLOW queue (recoverable-pending: the sweep
		// promotes it back when capacity frees); only the 201st distinct
		// event reaches the forensic quarantine as the terminal
		// accepted-loss class of the bounded chain.
		It("UT-AU-2844-042: lane overflow queues recoverably; the 201st quarantines", func() {
			mock := NewMockDataStorageClient()
			sizeCap := newSizeCapClient(mock, capBelowEveryEvent(oversizedEvent("042"), createTestEvent()))
			store, err := audit.NewBufferedStore(sizeCap, audit.Config{
				BufferSize:    1000,
				BatchSize:     1,
				FlushInterval: 60 * time.Second,
				MaxRetries:    1,
			}, "test-service", logger.logr)
			Expect(err).ToNot(HaveOccurred())
			defer func() {
				// Round-8 plan T2 (CodeRabbit #2851, 4938047134): require a
				// COMPLETED close disclosing the deferred class — a shutdown
				// timeout also contains "deferred=" and must not pass.
				expectCloseDiscloses(store.Close(), "deferred")
			}()

			concrete := store.(*audit.BufferedAuditStore)
			// BatchSize=1: every StoreAudit+Flush pair attempts a singleton
			// write; the oversized ones defer one at a time.
			for i := 0; i < 100; i++ {
				Expect(store.StoreAudit(ctx, oversizedEvent("042"))).To(Succeed())
				expectDeferFlush(store.Flush(ctx)) // deferral disclosures
			}
			Eventually(func() int64 { return concrete.Deferred413Len() }, "5s").Should(Equal(int64(100)),
				"the lane fills to its bound")

			// The 101st..200th oversized singletons move to the OVERFLOW
			// queue — recoverable-pending, NOT quarantined.
			for i := 0; i < 100; i++ {
				Expect(store.StoreAudit(ctx, oversizedEvent("042"))).To(Succeed())
				expectDeferFlush(store.Flush(ctx))
			}
			Eventually(func() int64 { return concrete.Deferred413OverflowLen() }, "5s").Should(Equal(int64(100)),
				"the overflow queue fills to its bound")
			Expect(concrete.Deferred413Len()).To(Equal(int64(100)),
				"the lane stays at its bound")
			Expect(concrete.QuarantinedCount()).To(Equal(int64(0)),
				"overflow events are recoverable-pending, never quarantined")

			// The 201st distinct event is the terminal accepted-loss class:
			// forensic quarantine, logged, observable.
			Expect(store.StoreAudit(ctx, oversizedEvent("terminal"))).To(Succeed())
			expectQuarantineFlush(store.Flush(ctx)) // both queues full: terminal accepted loss
			Eventually(func() int64 { return concrete.QuarantinedCount() }, "5s").Should(Equal(int64(1)),
				"the event beyond both bounds is quarantined observably")
			Expect(concrete.Deferred413Len()).To(Equal(int64(100)))
			Expect(concrete.Deferred413OverflowLen()).To(Equal(int64(100)))
		})

		// UT-AU-2844-053 (v6, CodeRabbit #2851 comment 4936986387): a
		// cap-raise recovery reaches a PROMOTED overflow event — the
		// overflow queue is a recoverable path, not a cliff. Worst-case
		// recovery latency is bounded at ≈(lane+overflow)/4 cycles
		// (promotion: one per attempt iteration; attempts: 4/cycle).
		It("UT-AU-2844-053: a promoted overflow event is written after the cap is raised", func() {
			mock := NewMockDataStorageClient()
			big := oversizedEvent("053")
			sizeCap := newSizeCapClient(mock, capBelowEveryEvent(big, createTestEvent()))
			store, err := audit.NewBufferedStore(sizeCap, audit.Config{
				BufferSize:    1000,
				BatchSize:     1,
				FlushInterval: 60 * time.Second,
				MaxRetries:    1,
			}, "test-service", logger.logr)
			Expect(err).ToNot(HaveOccurred())
			// Recovery spec: everything is written — Close must be clean.
			defer func() { ExpectWithOffset(1, store.Close()).To(Succeed()) }()

			concrete := store.(*audit.BufferedAuditStore)
			// Fill the lane (100) and the overflow queue (1) under the low cap.
			for i := 0; i < 101; i++ {
				Expect(store.StoreAudit(ctx, oversizedEvent("053"))).To(Succeed())
				expectDeferFlush(store.Flush(ctx))
			}
			Eventually(func() int64 { return concrete.Deferred413OverflowLen() }, "5s").Should(Equal(int64(1)),
				"the 101st event waits in the overflow queue")
			writtenBefore := mock.TotalEventsWritten()

			// Raise the cap: the worker's sweeps write lane members,
			// promotion refills the lane from the overflow queue, and the
			// promoted member is written too — bounded at ~101/4 cycles.
			//
			// Round-8 plan A3/B3: the sweep is KICKED (it runs on the
			// deferred worker) and kicks coalesce while a sweep is in flight,
			// so a fixed 40-flush loop no longer drives ~101 attempts. The
			// driver is progress-driven instead: each iteration kicks ONE
			// sweep and waits for its progress (or full drain) before the
			// next — a stall FAILS the bounded Eventually instead of hanging.
			sizeCap.capBytes.Store(1024 * 1024)
			for i := 0; i < 100; i++ {
				if concrete.Deferred413Len()+concrete.Deferred413OverflowLen() == 0 {
					break
				}
				// Snapshot BEFORE the flush: the flush's own kick guarantees a
				// sweeping write while events remain (capturing after the flush
				// could absorb the sweep's writes into the baseline and then
				// wait for a FUTURE kick only the next iteration would send —
				// a self-deadlock found by the -race runs).
				writtenNow := mock.TotalEventsWritten()
				Expect(store.Flush(ctx)).To(Succeed(),
					"the empty-batch flush succeeds; the kick runs the sweep post-reply")
				Eventually(func() int { return mock.TotalEventsWritten() }, "10s", "50ms").
					Should(BeNumerically(">", writtenNow),
						"each kicked sweep must make progress (write or promote-then-write)")
			}
			Eventually(func() int { return mock.TotalEventsWritten() }, "30s").Should(Equal(writtenBefore+101),
				"every lane member AND the promoted overflow member are durably written")
			Expect(concrete.Deferred413Len()).To(Equal(int64(0)),
				"the lane drains")
			Expect(concrete.Deferred413OverflowLen()).To(Equal(int64(0)),
				"the overflow queue drains via promotion")
			Expect(concrete.QuarantinedCount()).To(Equal(int64(0)),
				"no accepted loss during recovery")
		})

		// UT-AU-2844-043: Close discloses the unwritten deferred remainder
		// as its own loss class; a clean close has no deferred mention.
		It("UT-AU-2844-043: Close discloses deferred events unwritten at close", func() {
			mock := NewMockDataStorageClient()
			big := oversizedEvent("043")
			sizeCap := newSizeCapClient(mock, capBetweenEvents(createTestEvent(), big))
			store, err := audit.NewBufferedStore(sizeCap, audit.Config{
				BufferSize:    100,
				BatchSize:     10,
				FlushInterval: 60 * time.Second,
				MaxRetries:    1,
			}, "test-service", logger.logr)
			Expect(err).ToNot(HaveOccurred())

			Expect(store.StoreAudit(ctx, oversizedEvent("043"))).To(Succeed())
			Expect(store.StoreAudit(ctx, createTestEvent())).To(Succeed())
			requireDeferFlush(store.Flush(ctx)) // defer the big singleton (no preemption: 2 events < BatchSize 10)

			closeErr := store.Close()
			Expect(closeErr).To(HaveOccurred(),
				"a deferred-unwritten remainder is a loss class at close")
			expectCloseDiscloses(closeErr, "deferred")

			// Clean-close contrast: no deferred events -> no deferred class.
			cleanMock := NewMockDataStorageClient()
			cleanStore, err := audit.NewBufferedStore(cleanMock, audit.Config{
				BufferSize: 10, BatchSize: 2, FlushInterval: 60 * time.Second, MaxRetries: 1,
			}, "test-service", logger.logr)
			Expect(err).ToNot(HaveOccurred())
			Expect(cleanStore.Close()).To(Succeed(),
				"a store with an empty deferred lane closes clean")
		})

		// UT-AU-2844-044: a batch rejected 413 on AGGREGATE size whose
		// singletons each fit is fully written by bisection — the deferred
		// lane stays empty (413 deferral is strictly singleton-scoped).
		It("UT-AU-2844-044: aggregate-size 413 bisects to written singletons; nothing defers", func() {
			mock := NewMockDataStorageClient()
			// Three mid-size events whose batch exceeds the cap while each
			// singleton fits.
			mids := make([]*ogenclient.AuditEventRequest, 3)
			for i := range mids {
				e := createTestEvent()
				e.CorrelationID = "mid-" + strings.Repeat("m", 200)
				mids[i] = e
			}
			sizeCap := newSizeCapClient(mock, capForBisectableBatch(mids...))
			store, err := audit.NewBufferedStore(sizeCap, audit.Config{
				BufferSize:    100,
				BatchSize:     3,
				FlushInterval: 60 * time.Second,
				MaxRetries:    1,
			}, "test-service", logger.logr)
			Expect(err).ToNot(HaveOccurred())
			defer func() { ExpectWithOffset(1, store.Close()).To(Succeed()) }()

			for i := 0; i < 3; i++ {
				e := createTestEvent()
				e.CorrelationID = "mid-" + strings.Repeat("m", 200)
				Expect(store.StoreAudit(ctx, e)).To(Succeed())
			}
			Expect(store.Flush(ctx)).To(Succeed(),
				"bisection must write every individually-fitting singleton")

			concrete := store.(*audit.BufferedAuditStore)
			Expect(mock.TotalEventsWritten()).To(Equal(3),
				"all three events are durably written")
			Expect(concrete.Deferred413Count()).To(Equal(int64(0)),
				"aggregate-size rejections never defer")
			Expect(concrete.QuarantinedCount()).To(Equal(int64(0)))
		})

		// UT-AU-2844-045: a deferred event whose retry is rejected with a
		// NON-413 non-retryable error is reclassified to quarantine — the
		// lane holds only cap-bound events. 409 follows the main path's
		// ruling (round-3 finding 1): quarantine, observable, and for
		// deterministic-id re-emissions after durable persist NO data is
		// lost (the persisted copy exists).
		It("UT-AU-2844-045: deferred events reclassify to quarantine on later non-retryable rejections", func() {
			mock := NewMockDataStorageClient()
			big := oversizedEvent("045-400")
			sizeCap := newSizeCapClient(mock, capBetweenEvents(createTestEvent(), big))
			store, err := audit.NewBufferedStore(sizeCap, audit.Config{
				BufferSize:    100,
				BatchSize:     10,
				FlushInterval: 60 * time.Second,
				MaxRetries:    1,
			}, "test-service", logger.logr)
			Expect(err).ToNot(HaveOccurred())

			Expect(store.StoreAudit(ctx, oversizedEvent("045-400"))).To(Succeed())
			Expect(store.StoreAudit(ctx, createTestEvent())).To(Succeed())
			requireDeferFlush(store.Flush(ctx)) // defer (no preemption: 2 events < BatchSize 10)

			// Round-8 plan T4 (CodeRabbit #2851, 4938047148): install the 400
			// rejection FIRST — while the size check still blocks the event,
			// every attempt keeps 413-ing, so no sweep can write the event in
			// the gap — THEN raise the cap so the next retry attempt hits the
			// 400 deterministically.
			mock.SetCustomError(audit.NewHTTPError(400, "schema violation"))
			sizeCap.capBytes.Store(1024 * 1024)
			Expect(store.Flush(ctx)).To(Succeed()) // kicks the sweep
			concrete := store.(*audit.BufferedAuditStore)
			Eventually(func() int64 { return concrete.QuarantinedCount() }, "5s").Should(Equal(int64(1)),
				"a 400 on retry reclassifies the deferred event to quarantine")
			Expect(concrete.Deferred413Len()).To(Equal(int64(0)))

			// 409 variant (M-R3-3 option (a): consistent with the main path).
			mock.SetCustomError(audit.NewHTTPError(409, "event id conflict"))
			mock2 := NewMockDataStorageClient()
			big2 := oversizedEvent("045-409")
			sizeCap2 := newSizeCapClient(mock2, capBetweenEvents(createTestEvent(), big2))
			store2, err := audit.NewBufferedStore(sizeCap2, audit.Config{
				BufferSize: 100, BatchSize: 2, FlushInterval: 60 * time.Second, MaxRetries: 1,
			}, "test-service", logger.logr)
			Expect(err).ToNot(HaveOccurred())
			Expect(store2.StoreAudit(ctx, oversizedEvent("045-409"))).To(Succeed())
			Expect(store2.StoreAudit(ctx, createTestEvent())).To(Succeed())
			expectDeferFlush(store2.Flush(ctx))
			// Round-8 plan T4: rejection BEFORE the cap raise (same rationale
			// as the 400 variant).
			mock2.SetCustomError(audit.NewHTTPError(409, "event id conflict"))
			sizeCap2.capBytes.Store(1024 * 1024)
			Expect(store2.Flush(ctx)).To(Succeed())
			concrete2 := store2.(*audit.BufferedAuditStore)
			Eventually(func() int64 { return concrete2.QuarantinedCount() }, "5s").Should(Equal(int64(1)),
				"a 409 on retry follows the main path's quarantine ruling")
			Expect(concrete2.Deferred413Len()).To(Equal(int64(0)))
			// Round-8 plan T2 (CodeRabbit #2851, 4938047134): require a
			// COMPLETED close disclosing the quarantined class — a shutdown
			// timeout also contains "quarantined=" and must not pass.
			expectCloseDiscloses(store.Close(), "quarantined")
			expectCloseDiscloses(store2.Close(), "quarantined")
		})

		// UT-AU-2844-047: buffered-event arrivals NEVER trigger the
		// deferred sweep — only the worker's FlushInterval cadence and
		// explicit-flush kicks do (round-7 plan M1 + round-8 plan DD: no
		// per-event sweeps on a hot buffer).
		It("UT-AU-2844-047: buffer-arm arrivals do not trigger deferred retries", func() {
			mock := NewMockDataStorageClient()
			big := oversizedEvent("047")
			sizeCap := newSizeCapClient(mock, capBetweenEvents(createTestEvent(), big))
			store, err := audit.NewBufferedStore(sizeCap, audit.Config{
				BufferSize:    100,
				BatchSize:     50, // buffer-arm appends only; no batch-full write
				FlushInterval: 60 * time.Second,
				MaxRetries:    1,
			}, "test-service", logger.logr)
			Expect(err).ToNot(HaveOccurred())
			// The big event stays deferred through the spec — Close must
			// disclose the unwritten remainder (not succeed silently).
			defer func() { expectCloseDiscloses(store.Close(), "deferred") }()

			Expect(store.StoreAudit(ctx, oversizedEvent("047"))).To(Succeed())
			Expect(store.StoreAudit(ctx, createTestEvent())).To(Succeed())
			requireDeferFlush(store.Flush(ctx)) // defer (no preemption: 2 events < BatchSize 50)
			concrete := store.(*audit.BufferedAuditStore)
			Eventually(func() int64 { return concrete.Deferred413Len() }, "5s").Should(Equal(int64(1)))

			writtenBefore := mock.TotalEventsWritten()
			// Round-8 plan T5/B4 (CodeRabbit #2851, 4938047162): the flush's
			// post-reply kick triggers ONE worker sweep asynchronously.
			// The barrier is the DETERMINISTIC final attempt count: the
			// driving flush itself attempts 3 writes (the aggregate batch,
			// then the big singleton 413, then the small singleton), and
			// the kicked sweep burns exactly maxDeferredAttemptsPerCycle=4
			// attempts on the single lane member (each 413 → kept+rotated)
			// before the worker parks (ticker is 60s here — no further
			// sweeps inside the window). A ">=1" barrier would let
			// attempts 2-4 land inside the no-increase window and flake.
			Eventually(func() int64 { return sizeCap.attempts.Load() }, "5s", "50ms").
				Should(Equal(int64(7)),
					"flush attempts (3) + the post-kick sweep's bounded attempts (4) complete before the window opens")
			attemptsSettled := sizeCap.attempts.Load()
			// Buffer-arm traffic below BatchSize: appends only, no write,
			// no sweep.
			for i := 0; i < 5; i++ {
				Expect(store.StoreAudit(ctx, createTestEvent())).To(Succeed())
			}
			Consistently(func() int64 { return concrete.Deferred413Len() }, "500ms").Should(Equal(int64(1)),
				"buffer-arm arrivals must not sweep the deferred lane")
			Consistently(func() int64 { return sizeCap.attempts.Load() }, "500ms").
				Should(Equal(attemptsSettled),
					"buffer-arm arrivals must not trigger ANY deferred retry attempt")
			Expect(mock.TotalEventsWritten()).To(Equal(writtenBefore),
				"no deferred retry attempts fire on the buffer arm")
		})

		// UT-AU-2844-051: the lane dedups by EventID AND content (round-8
		// plan P7, CodeRabbit #2851, 4938047243) — same-content re-emissions
		// (WFE requeue; EM same-id semantics) cannot fill the lane with
		// copies; differing-content payloads under a live EventID are
		// explicit conflicts; events WITHOUT an EventID never dedup.
		It("UT-AU-2844-051: deferral dedups by EventID and grows for unset ids", func() {
			mock := NewMockDataStorageClient()
			sizeCap := newSizeCapClient(mock, capBelowEveryEvent(oversizedEvent("051"), createTestEvent()))
			store, err := audit.NewBufferedStore(sizeCap, audit.Config{
				BufferSize: 100,
				// BatchSize 10 keeps each singleton IN the batch until the
				// EXPLICIT flush — the dedup/conflict sentinel shapes are
				// deterministic (no batch-full preemption).
				BatchSize:     10,
				FlushInterval: 60 * time.Second,
				MaxRetries:    1,
			}, "test-service", logger.logr)
			Expect(err).ToNot(HaveOccurred())
			defer func() {
				// Round-8 plan T2: require a COMPLETED close — a timeout must
				// not pass as the deferred-class disclosure.
				expectCloseDiscloses(store.Close(), "deferred")
			}()

			concrete := store.(*audit.BufferedAuditStore)

			// Same EventID, same content: the second copy dedup-drops at
			// defer time (the lane's first copy owns the retry; observable
			// via the deferred413Deduped counter).
			first := oversizedEvent("051")
			first.EventID.SetTo(deterministicTestUUID())
			Expect(store.StoreAudit(ctx, first)).To(Succeed())
			requireDeferFlush(store.Flush(ctx))
			Eventually(func() int64 { return concrete.Deferred413Len() }, "5s").Should(Equal(int64(1)))

			second := oversizedEvent("051")
			second.EventID = first.EventID
			Expect(store.StoreAudit(ctx, second)).To(Succeed())
			// The re-admitted copy dedup-drops — NO new deferral, so the
			// flush reports nil (the nil path UT-046b pins for verification).
			Expect(store.Flush(ctx)).To(Succeed(),
				"a same-content same-EventID re-emission dedup-drops without a new deferral")
			Consistently(func() int64 { return concrete.Deferred413Len() }, "300ms").Should(Equal(int64(1)),
				"a same-EventID re-emission must not grow the lane")

			// Unset EventID (createTestEvent leaves it unset): never dedups.
			third := oversizedEvent("051-noid")
			Expect(store.StoreAudit(ctx, third)).To(Succeed())
			requireDeferFlush(store.Flush(ctx))
			Eventually(func() int64 { return concrete.Deferred413Len() }, "5s").Should(Equal(int64(2)),
				"events without an EventID never dedup")

			// Same EventID, DIFFERING content: an EXPLICIT CONFLICT
			// (round-8 plan P7, CodeRabbit #2851, 4938047243 — supersedes
			// the round-7 m-R2-8 drop ruling): the differing payload must
			// NOT be reported recoverable through the first copy's retry.
			// It is quarantined at defer time as observable accepted loss
			// (DataStorage would 409 it under the id-key contract,
			// DD-AUDIT-010).
			dedupedBefore := concrete.Deferred413DedupedCount()
			fourth := oversizedEvent("051-differing")
			fourth.EventID = first.EventID
			Expect(store.StoreAudit(ctx, fourth)).To(Succeed())
			requireQuarantineFlush(store.Flush(ctx))
			Eventually(func() int64 { return concrete.QuarantinedCount() }, "5s").Should(Equal(int64(1)),
				"a differing-content payload under a live EventID terminates as an explicit conflict quarantine")
			Consistently(func() int64 { return concrete.Deferred413Len() }, "300ms").Should(Equal(int64(2)),
				"the conflict copy never enters the lane")
			Expect(concrete.Deferred413DedupedCount()).To(Equal(dedupedBefore),
				"a content conflict is NOT a dedup drop — the counters stay separate (P6)")

			// Unhashed-field probe (round-8 plan A8): a payload differing
			// only in a field OUTSIDE the EM hash projection still differs
			// in logical content — conflict quarantine, never a silent drop.
			fifth := oversizedEvent("051-unhashed")
			fifth.EventID = first.EventID
			fifth.EventAction = "assessment.unverified-conflict"
			Expect(store.StoreAudit(ctx, fifth)).To(Succeed())
			requireQuarantineFlush(store.Flush(ctx))
			Eventually(func() int64 { return concrete.QuarantinedCount() }, "5s").Should(Equal(int64(2)),
				"a payload differing only in an unhashed field is still a content conflict")
		})

		// UT-AU-2844-052 (implementation-review MAJOR-1): the sweep ROTATES
		// a kept head to the tail — a lane member the raised cap NOW
		// admits must not starve behind a head that is still over the cap.
		It("UT-AU-2844-052: sweep rotation prevents head starvation inside the lane", func() {
			mock := NewMockDataStorageClient()
			bigHead := oversizedEvent("052-big")
			smallTail := createTestEvent()
			// Cap below BOTH initially: both defer. Then raised between
			// them: the head stays over the cap, the tail is admitted.
			initialCap := capBelowEveryEvent(bigHead, smallTail)
			client := &sizeCapClient{inner: mock}
			client.capBytes.Store(initialCap)
			store, err := audit.NewBufferedStore(client, audit.Config{
				BufferSize: 100, BatchSize: 10, FlushInterval: 60 * time.Second, MaxRetries: 1,
			}, "test-service", logger.logr)
			Expect(err).ToNot(HaveOccurred())
			defer func() { expectCloseDiscloses(store.Close(), "deferred") }()

			Expect(store.StoreAudit(ctx, bigHead)).To(Succeed())
			Expect(store.StoreAudit(ctx, smallTail)).To(Succeed())
			requireDeferFlush(store.Flush(ctx)) // both defer (no preemption: 2 events < BatchSize 10)
			concrete := store.(*audit.BufferedAuditStore)
			Eventually(func() int64 { return concrete.Deferred413Len() }, "5s").Should(Equal(int64(2)))

			// Raise the cap above the TAIL only.
			client.capBytes.Store(capBetweenEvents(smallTail, bigHead) - 1)

			// The next kicked sweep attempts the head (413, rotated) then
			// the tail (admitted) — without rotation the tail would starve
			// forever behind the over-cap head.
			Expect(store.Flush(ctx)).To(Succeed(),
				"the empty-batch recovery flush succeeds; the kick runs the sweep")
			Eventually(func() int64 { return concrete.Deferred413Len() }, "5s").Should(Equal(int64(1)),
				"the under-cap tail must be written despite the over-cap head")
			Expect(mock.TotalEventsWritten()).To(Equal(1),
				"the tail is durably written")
			Expect(concrete.QuarantinedCount()).To(Equal(int64(0)))
		})
		// UT-AU-2844-049: the SHUTDOWN flush itself defers a singleton 413
		// and Close's disclosure must carry the deferred class (m4 probe).
		// Round-8 plan A11: the deferred worker now runs ONE final
		// post-writer sweep at close (still 413 — the cap is unchanged), so
		// "the writer exits and no later cycle retries it" is no longer
		// accurate; the event stays deferred through close either way.
		It("UT-AU-2844-049: a shutdown-flush deferral is disclosed at Close", func() {
			mock := NewMockDataStorageClient()
			big := oversizedEvent("049")
			sizeCap := newSizeCapClient(mock, capBetweenEvents(createTestEvent(), big))
			store, err := audit.NewBufferedStore(sizeCap, audit.Config{
				BufferSize: 100, BatchSize: 10, FlushInterval: 60 * time.Second, MaxRetries: 1,
			}, "test-service", logger.logr)
			Expect(err).ToNot(HaveOccurred())

			// No explicit flush: the event is still buffered when Close runs.
			Expect(store.StoreAudit(ctx, big)).To(Succeed())

			closeErr := store.Close()
			Expect(closeErr).To(HaveOccurred(),
				"the shutdown flush deferred the singleton — the unwritten remainder is disclosed")
			expectCloseDiscloses(closeErr, "deferred")
			Expect(mock.TotalEventsWritten()).To(Equal(0),
				"nothing was admitted under the cap")
		})

		// UT-AU-2844-050: the sweep is WORKER-ISOLATED and bounded — the
		// explicit flush's caller gets its result promptly even with a
		// hanging DataStorage and a non-empty lane (M-R2-3 + round-8 plan
		// DD), the sweep attempts at most maxDeferredAttemptsPerCycle per
		// cycle against the per-attempt timeout (M2 + round-8 plan B6: the
		// Config.DeferredAttemptTimeout override shrinks the per-attempt
		// window to 2s for this spec; the per-cycle cap stays the constant).
		It("UT-AU-2844-050: the deferred sweep is post-reply, capped per cycle, and deadline-bounded", func() {
			hang := &hangingPhaseClient{}
			store, err := audit.NewBufferedStore(hang, audit.Config{
				BufferSize: 100, BatchSize: 1, FlushInterval: 60 * time.Second, MaxRetries: 1,
				DeferredAttemptTimeout: 2 * time.Second, // round-8 plan B6: bounded hang window
			}, "test-service", logger.logr)
			Expect(err).ToNot(HaveOccurred())
			defer func() { expectCloseDiscloses(store.Close(), "deferred") }()

			concrete := store.(*audit.BufferedAuditStore)
			// Phase 0 (size-cap): five oversized singletons defer one at a
			// time (BatchSize=1 → each Store+Flush pair defers one).
			hang.capBytes.Store(capBelowEveryEvent(oversizedEvent("050"), createTestEvent()))
			for i := 0; i < 5; i++ {
				Expect(store.StoreAudit(ctx, oversizedEvent("050"))).To(Succeed())
				expectDeferFlush(store.Flush(ctx))
			}
			Eventually(func() int64 { return concrete.Deferred413Len() }, "5s").Should(Equal(int64(5)),
				"five events await retry in the lane")

			// Phase 1 (hang): StoreBatch blocks until its per-attempt ctx
			// expires (2s), counting attempts. First let the deferral-phase
			// post-kick sweeps FINISH — they are CPU-instant in phase 0
			// (mock 413s), so a 1s settle barrier is 6 orders of magnitude
			// beyond their runtime and guarantees the WORKER is parked in
			// its select loop before the timing window opens (a
			// counter-stability poll cannot see a sweep that has not yet
			// started, which raced the flip in earlier runs).
			time.Sleep(1 * time.Second)
			hang.hangMode.Store(true)
			hang.attempts.Store(0)

			start := time.Now()
			Expect(store.Flush(ctx)).To(Succeed(),
				"the empty-batch flush reply arrives without waiting for the sweep (post-reply)")
			elapsed := time.Since(start)
			Expect(elapsed).To(BeNumerically("<", 1500*time.Millisecond),
				"the sweep runs AFTER the reply — it must never eat the caller's verification budget")

			// The sweep attempts at most 4 events (cap per cycle), each
			// bounded by the 2s per-attempt timeout configured above (the
			// sweep deadline itself is the worker's 30s constant).
			Eventually(func() int64 { return hang.attempts.Load() }, "12s").Should(Equal(int64(4)),
				"the sweep attempts exactly maxDeferredAttemptsPerCycle events")
			Consistently(func() int64 { return hang.attempts.Load() }, "2s").Should(Equal(int64(4)),
				"no further attempts fire within one cycle")
			Expect(concrete.Deferred413Len()).To(Equal(int64(5)),
				"ctx-deadline attempts are retryable — the events stay in the lane")
		})

		// UT-AU-2844-054 (round-8 plan P9, CodeRabbit #2851, 4938047267):
		// overflow entries get a SHARE of the attempt budget even while the
		// retry lane stays FULL of too-large events — a cap increase that
		// admits ONLY an overflow event is honored without freeing a lane
		// slot (in-place overflow attempts on every second attempt).
		It("UT-AU-2844-054: an overflow event is retried while the lane stays full", func() {
			mock := NewMockDataStorageClient()
			big := oversizedEvent("054-big")
			mid := createTestEvent()
			mid.CorrelationID = "054-mid-" + strings.Repeat("m", 100)
			sizeCap := newSizeCapClient(mock, capBelowEveryEvent(big, mid))
			store, err := audit.NewBufferedStore(sizeCap, audit.Config{
				BufferSize: 1000, BatchSize: 1, FlushInterval: 60 * time.Second, MaxRetries: 1,
			}, "test-service", logger.logr)
			Expect(err).ToNot(HaveOccurred())
			// A non-nil close MUST disclose the deferred remainder; a clean
			// close is legitimate when the final phase drained everything.
			defer func() {
				if closeErr := store.Close(); closeErr != nil {
					expectCloseDiscloses(closeErr, "deferred")
				}
			}()

			concrete := store.(*audit.BufferedAuditStore)
			// Fill the lane with 100 too-large events, then queue the mid
			// event in overflow (lane full under the low cap).
			for i := 0; i < 100; i++ {
				Expect(store.StoreAudit(ctx, big)).To(Succeed())
				expectDeferFlush(store.Flush(ctx))
			}
			Expect(store.StoreAudit(ctx, mid)).To(Succeed())
			expectDeferFlush(store.Flush(ctx)) // overflow admission (UT-055 pins the disclosure)
			Eventually(func() int64 { return concrete.Deferred413OverflowLen() }, "5s").Should(Equal(int64(1)),
				"the mid event waits in the overflow queue")

			// Raise the cap to admit ONLY the mid event — every lane member
			// stays over the cap, so no promotion can free a lane slot.
			sizeCap.capBytes.Store(capBetweenEvents(mid, big))
			Expect(store.Flush(ctx)).To(Succeed(), "the kick runs the sweep post-reply")
			Eventually(func() int { return mock.TotalEventsWritten() }, "5s").Should(Equal(1),
				"the overflow event is written by its in-place attempt share")
			Eventually(func() int64 { return concrete.Deferred413OverflowLen() }, "5s").Should(Equal(int64(0)),
				"the overflow queue drains without a lane slot")
			Consistently(func() int64 { return concrete.Deferred413Len() }, "300ms").Should(Equal(int64(100)),
				"the still-oversized lane members stay queued")

			// Fairness pin (round-8 plan A15; corrected per CodeRabbit
			// 4939608146): under a cap that admits BOTH queues with the lane
			// still full, ONE cycle progresses BOTH — the lane write at i0
			// frees a slot, promotion at i1 moves the overflow member into
			// the lane, and the cycle's remaining attempts advance the lane.
			// The PROMOTED member sits at the lane TAIL: it is provably
			// written within the bounded rotation window (≈lane/4 further
			// cycles), NOT necessarily the first cycle — pinned below by
			// scanning the mock for its distinguishable correlation.
			promoted := oversizedEvent("054-ovf")
			Expect(store.StoreAudit(ctx, promoted)).To(Succeed())
			expectDeferFlush(store.Flush(ctx)) // lane full → overflow admission
			Eventually(func() int64 { return concrete.Deferred413OverflowLen() }, "5s").Should(Equal(int64(1)))
			sizeCap.capBytes.Store(1024 * 1024)
			Expect(store.Flush(ctx)).To(Succeed())
			Eventually(func() int64 {
				return concrete.Deferred413Len() + concrete.Deferred413OverflowLen()
			}, "5s").Should(BeNumerically("<=", int64(97)),
				"one cycle progresses BOTH queues: the promotion drains the overflow queue and the lane advances")
			Consistently(func() int64 { return concrete.Deferred413OverflowLen() }, "300ms").Should(Equal(int64(0)),
				"the overflow queue drained via promotion, not stranding")
			// The promoted member is durably written within the bounded
			// rotation window — progress-driven kicks (kicks coalesce, so
			// each iteration waits for its sweep's writes before the next)
			// drive the now-writable lane members out ahead of it.
			for i := 0; i < 60 && !mockHasCorrelationPrefix(mock, "oversized-054-ovf"); i++ {
				writtenNow := mock.TotalEventsWritten()
				Expect(store.Flush(ctx)).To(Succeed(), "kick the sweep")
				if concrete.Deferred413Len()+concrete.Deferred413OverflowLen() == 0 {
					break
				}
				Eventually(func() int { return mock.TotalEventsWritten() }, "10s", "50ms").
					Should(BeNumerically(">", writtenNow), "each kicked sweep writes")
			}
			Expect(mockHasCorrelationPrefix(mock, "oversized-054-ovf")).To(BeTrue(),
				"the promoted overflow member is durably written within the bounded rotation window")
		})

		// UT-AU-2844-055 (round-8 plan P6, CodeRabbit #2851, 4938047233):
		// an OVERFLOW admission during an explicit flush is disclosed via
		// ErrDeferredDuringFlush — the flush previously returned nil for an
		// event it did not write (the counter bracket covered the lane only).
		It("UT-AU-2844-055: an overflow admission during a flush discloses the deferred sentinel", func() {
			mock := NewMockDataStorageClient()
			sizeCap := newSizeCapClient(mock, capBelowEveryEvent(oversizedEvent("055"), createTestEvent()))
			store, err := audit.NewBufferedStore(sizeCap, audit.Config{
				// BatchSize 10: the batch-full flush fills the lane in batches
				// of ten, and the 101st event stays IN the batch until the
				// EXPLICIT flush — the overflow admission must be disclosed on
				// THAT flush's result (the spec's core assertion).
				BufferSize: 1000, BatchSize: 10, FlushInterval: 60 * time.Second, MaxRetries: 1,
			}, "test-service", logger.logr)
			Expect(err).ToNot(HaveOccurred())
			defer func() { expectCloseDiscloses(store.Close(), "deferred") }()

			concrete := store.(*audit.BufferedAuditStore)
			// Fill the lane to its bound under the low cap (batch-full
			// flushes defer ten at a time via bisection).
			for i := 0; i < 100; i++ {
				Expect(store.StoreAudit(ctx, oversizedEvent("055"))).To(Succeed())
			}
			Eventually(func() int64 { return concrete.Deferred413Len() }, "5s").Should(Equal(int64(100)),
				"the lane fills to its bound")

			// The 101st oversized singleton overflows the lane — its
			// EXPLICIT flush MUST disclose the deferral (nil would falsely
			// certify it; the old counter bracket covered the lane only).
			Expect(store.StoreAudit(ctx, oversizedEvent("055-overflow"))).To(Succeed())
			overflowFlush := store.Flush(ctx)
			Expect(overflowFlush).To(HaveOccurred(),
				"an overflow admission is just as unwritten as a lane one — nil would falsely certify it")
			Expect(errors.Is(overflowFlush, audit.ErrDeferredDuringFlush)).To(BeTrue(),
				"the disclosure covers BOTH queues (writer-local chunkOutcome)")
			Expect(errors.Is(overflowFlush, audit.ErrQuarantinedDuringFlush)).To(BeFalse(),
				"recoverable-pending, never accepted loss")
			Eventually(func() int64 { return concrete.Deferred413OverflowLen() }, "5s").Should(Equal(int64(1)))
			Expect(concrete.QuarantinedCount()).To(Equal(int64(0)),
				"an overflow admission is NOT a quarantine")

			// Fill the overflow queue to its bound, then the next event —
			// the terminal BOTH-QUEUES-FULL quarantine — must be disclosed on
			// the EXPLICIT flush result (fresh-eyes review finding 1: the
			// terminal loss used to be invisible to the raw Flush, which
			// returned nil; the writer-local chunkOutcome now counts it in
			// the quarantined bucket). Batch-full cadence admits 90 via nine
			// batch flushes; the explicit flush below admits the remaining
			// nine; the terminal singleton then hits both bounds.
			for i := 0; i < 99; i++ {
				Expect(store.StoreAudit(ctx, oversizedEvent("055"))).To(Succeed())
			}
			// The writer processes the buffer ASYNCHRONOUSLY — sync on the
			// eventual state, not an instant snapshot.
			Eventually(func() int64 { return concrete.Deferred413OverflowLen() }, "5s", "50ms").
				Should(Equal(int64(91)), "nine batch-full flushes admit 90 to the overflow queue")
			fillFlush := store.Flush(ctx)
			Expect(errors.Is(fillFlush, audit.ErrDeferredDuringFlush)).To(BeTrue(),
				"the remaining nine overflow admissions are disclosed as deferrals")
			Eventually(func() int64 { return concrete.Deferred413OverflowLen() }, "5s").Should(Equal(int64(100)),
				"the overflow queue fills to its bound")
			Expect(store.StoreAudit(ctx, oversizedEvent("055-terminal"))).To(Succeed())
			terminalFlush := store.Flush(ctx)
			Expect(terminalFlush).To(HaveOccurred(),
				"the terminal both-queues-full loss is disclosed on the raw Flush, never a false nil")
			Expect(errors.Is(terminalFlush, audit.ErrQuarantinedDuringFlush)).To(BeTrue(),
				"the explicit-flush quarantine sentinel carries the terminal loss")
			Expect(errors.Is(terminalFlush, audit.ErrDeferredDuringFlush)).To(BeFalse())
			Eventually(func() int64 { return concrete.QuarantinedCount() }, "5s").Should(Equal(int64(1)))
		})

		// UT-AU-2844-056 (round-8 plan P8, CodeRabbit #2851, 4938047255):
		// a deferred write that needs LONGER than the old 2s attempt budget
		// completes once the cap admits it — the deferred worker's attempt
		// budget now matches the main write path's.
		It("UT-AU-2844-056: a deferred write outlasting the old 2s budget completes", func() {
			mock := NewMockDataStorageClient()
			big := oversizedEvent("056")
			slow := &slowAdmitClient{inner: mock, delay: 3 * time.Second}
			slow.capBytes.Store(capBetweenEvents(createTestEvent(), big))
			store, err := audit.NewBufferedStore(slow, audit.Config{
				BufferSize: 100, BatchSize: 10, FlushInterval: 60 * time.Second, MaxRetries: 1,
			}, "test-service", logger.logr)
			Expect(err).ToNot(HaveOccurred())
			defer func() { ExpectWithOffset(1, store.Close()).To(Succeed()) }()

			Expect(store.StoreAudit(ctx, big)).To(Succeed())
			Expect(store.StoreAudit(ctx, createTestEvent())).To(Succeed())
			requireDeferFlush(store.Flush(ctx)) // the big singleton defers (no preemption: 2 events < BatchSize 10)

			// The operator raises the cap; the deferred worker's next attempt
			// needs 3s of DataStorage latency — longer than the OLD 2s
			// per-attempt cancellation, which would have aborted it forever.
			slow.capBytes.Store(1024 * 1024)
			Expect(store.Flush(ctx)).To(Succeed(), "the kick runs the sweep post-reply")
			Eventually(func() int { return mock.TotalEventsWritten() }, "15s", "250ms").Should(Equal(2),
				"the 3s deferred write completes under the 30s attempt budget")
			Expect(store.(*audit.BufferedAuditStore).Deferred413Len()).To(Equal(int64(0)))
			Expect(store.(*audit.BufferedAuditStore).QuarantinedCount()).To(Equal(int64(0)))
		})

		// UT-AU-2844-057 (round-8 plan A2, adversarial round-1 finding 2):
		// a quarantine executed by the deferred WORKER while a flush is in
		// flight must never bleed into that flush's result — the accounting
		// is writer-local (chunkOutcome), not a global counter delta. The
		// old delta-based code fabricated a quarantine disclosure (or a
		// flushed-count) for a caller whose batch fully wrote.
		It("UT-AU-2844-057: a worker-side quarantine never pollutes a concurrent flush result", func() {
			mock := NewMockDataStorageClient()
			mock.SetWriteDelay(500 * time.Millisecond) // widen the flush-in-flight window
			big := oversizedEvent("057-big")
			gate := &gated409Client{
				inner: mock, gateCorr: big.CorrelationID,
				release: make(chan struct{}), parked: make(chan struct{}),
			}
			gate.capBytes.Store(capBetweenEvents(createTestEvent(), big))
			store, err := audit.NewBufferedStore(gate, audit.Config{
				BufferSize: 100, BatchSize: 10, FlushInterval: 60 * time.Second, MaxRetries: 1,
			}, "test-service", logger.logr)
			Expect(err).ToNot(HaveOccurred())
			defer func() { expectCloseDiscloses(store.Close(), "quarantined") }()

			concrete := store.(*audit.BufferedAuditStore)
			Expect(store.StoreAudit(ctx, big)).To(Succeed())
			Expect(store.StoreAudit(ctx, createTestEvent())).To(Succeed())
			requireDeferFlush(store.Flush(ctx)) // big defers; small writes (delegate 1; no preemption: 2 events < BatchSize 10)

			// Arm the gate and kick a sweep: the worker parks on the big
			// event's retry attempt.
			gate.armed.Store(true)
			Expect(store.Flush(ctx)).To(Succeed(), "empty-batch kick")
			<-gate.parked

			// Start a flush whose write is IN FLIGHT (the small2 write is
			// delegated and sleeping in the mock's write delay), then release
			// the gate: the worker's 409 quarantine of the big event lands
			// MID-FLUSH. The flush result must stay nil.
			Expect(store.StoreAudit(ctx, createTestEvent())).To(Succeed())
			flushDone := make(chan error, 1)
			go func() { flushDone <- store.Flush(ctx) }()
			Eventually(func() int64 { return gate.delegates.Load() }, "5s", "10ms").Should(Equal(int64(2)),
				"the flush's write is in flight before the gate releases")
			close(gate.release)
			Expect(<-flushDone).To(Succeed(),
				"a worker-side quarantine landing mid-flush must not pollute the flush result")
			Eventually(func() int64 { return concrete.QuarantinedCount() }, "5s").Should(Equal(int64(1)),
				"the worker's 409 reclassify is observable on its own")
			Expect(mock.TotalEventsWritten()).To(Equal(2),
				"both small events are durably written; the big event is the worker's quarantine")
		})
	})
})

// deterministicTestUUID returns a stable UUID for dedup specs.
func deterministicTestUUID() uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte("kubernaut-test/dedup/051"))
}

// deferredFlushingFakeStore is a non-buffered AuditStore whose Flush
// returns the deferred sentinel (CodeRabbit #2851, comment 4935323317;
// m-R3-5): StoreAuditVerified must fail closed for it — no registry
// membership check is possible, so no blind certification.
type deferredFlushingFakeStore struct{}

func (s *deferredFlushingFakeStore) StoreAudit(_ context.Context, _ *ogenclient.AuditEventRequest) error {
	return nil
}

func (s *deferredFlushingFakeStore) Flush(_ context.Context) error {
	return fmt.Errorf("flush completed with 1 %w (recoverable-pending)", audit.ErrDeferredDuringFlush)
}

func (s *deferredFlushingFakeStore) Close() error { return nil }
