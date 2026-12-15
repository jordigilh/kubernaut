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
// retried on the writer cycle, never blocking later events (BR-AUDIT-005,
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
}

func newSizeCapClient(inner *MockDataStorageClient, capBytes int64) *sizeCapClient {
	c := &sizeCapClient{inner: inner}
	c.capBytes.Store(capBytes)
	return c
}

func (c *sizeCapClient) StoreBatch(ctx context.Context, events []*ogenclient.AuditEventRequest) error {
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

		// UT-AU-2844-046b: a TICK defers our event between Store and Flush;
		// the flush returns nil over a drained lane — the nil path must
		// surface the deferred outcome, not blind-certify (B-R3-1's
		// verifyOutcomeAfterFlush half).
		It("UT-AU-2844-046b: a tick-deferred event fails verification via the nil path", func() {
			mock := NewMockDataStorageClient()
			ours := oversizedEvent("046b")
			sizeCap := newSizeCapClient(mock, capBelowEveryEvent(ours, createTestEvent()))
			store, err := audit.NewBufferedStore(sizeCap, audit.Config{
				BufferSize: 100, BatchSize: 10,
				FlushInterval: 100 * time.Millisecond, // tick drives the write
				MaxRetries:    1,
			}, "test-service", logger.logr)
			Expect(err).ToNot(HaveOccurred())
			defer func() { expectCloseDiscloses(store.Close(), "deferred") }()

			verifiedErr := audit.StoreAuditVerified(ctx, store, ours)
			// Whether the tick or the flush owns the write, the outcome is
			// our event deferred: either the flush discloses the deferral or
			// (tick-first) the nil path reports the deferred outcome.
			Expect(verifiedErr).To(HaveOccurred(),
				"a deferred event is never certified")
			Expect(errors.Is(verifiedErr, audit.ErrDeferredDuringFlush)).To(BeTrue(),
				"both the deferred-sentinel path and the tick-deferred nil path report the deferred sentinel")
			Expect(errors.Is(verifiedErr, audit.ErrQuarantinedDuringFlush)).To(BeFalse())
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
		// exists for) admits the deferred event on the next writer cycle.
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

			// The next explicit flush's POST-REPLY sweep retries the lane.
			Expect(store.Flush(ctx)).To(Succeed(),
				"the empty-batch flush succeeds; the sweep runs post-reply")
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
				closeErr := store.Close()
				ExpectWithOffset(1, closeErr).To(HaveOccurred())
				ExpectWithOffset(1, closeErr.Error()).To(ContainSubstring("deferred"))
			}()

			concrete := store.(*audit.BufferedAuditStore)
			// BatchSize=1: every StoreAudit+Flush pair attempts a singleton
			// write; the oversized ones defer one at a time.
			for i := 0; i < 100; i++ {
				Expect(store.StoreAudit(ctx, oversizedEvent("042"))).To(Succeed())
				_ = store.Flush(ctx) // deferral disclosures
			}
			Eventually(func() int64 { return concrete.Deferred413Len() }, "5s").Should(Equal(int64(100)),
				"the lane fills to its bound")

			// The 101st..200th oversized singletons move to the OVERFLOW
			// queue — recoverable-pending, NOT quarantined.
			for i := 0; i < 100; i++ {
				Expect(store.StoreAudit(ctx, oversizedEvent("042"))).To(Succeed())
				_ = store.Flush(ctx)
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
			_ = store.Flush(ctx)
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
				_ = store.Flush(ctx)
			}
			Eventually(func() int64 { return concrete.Deferred413OverflowLen() }, "5s").Should(Equal(int64(1)),
				"the 101st event waits in the overflow queue")
			writtenBefore := mock.TotalEventsWritten()

			// Raise the cap: the sweep writes lane members, promotion
			// refills the lane from the overflow queue, and the promoted
			// member is eventually written too — bounded at ~101/4 cycles,
			// each cycle one explicit Flush (deterministic driver).
			sizeCap.capBytes.Store(1024 * 1024)
			for i := 0; i < 40; i++ {
				_ = store.Flush(ctx) // each cycle: up to 4 writes/promotions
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
			_ = store.Flush(ctx) // defer the big singleton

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
			_ = store.Flush(ctx) // defer

			// Raise the cap so the retry passes the size check, then reject
			// with 400: genuinely poison now.
			sizeCap.capBytes.Store(1024 * 1024)
			mock.SetCustomError(audit.NewHTTPError(400, "schema violation"))
			Expect(store.Flush(ctx)).To(Succeed()) // triggers the sweep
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
			_ = store2.Flush(ctx)
			sizeCap2.capBytes.Store(1024 * 1024)
			mock2.SetCustomError(audit.NewHTTPError(409, "event id conflict"))
			Expect(store2.Flush(ctx)).To(Succeed())
			concrete2 := store2.(*audit.BufferedAuditStore)
			Eventually(func() int64 { return concrete2.QuarantinedCount() }, "5s").Should(Equal(int64(1)),
				"a 409 on retry follows the main path's quarantine ruling")
			Expect(concrete2.Deferred413Len()).To(Equal(int64(0)))
			Expect(store.Close()).To(HaveOccurred())
			Expect(store2.Close()).To(HaveOccurred())
		})

		// UT-AU-2844-047: buffered-event arrivals NEVER trigger the
		// deferred sweep — only tick tops and explicit flushes do
		// (round-7 plan M1: no per-event sweeps on a hot buffer).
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
			_ = store.Flush(ctx) // defer + one post-reply sweep attempt (413 again, kept)
			concrete := store.(*audit.BufferedAuditStore)
			Eventually(func() int64 { return concrete.Deferred413Len() }, "5s").Should(Equal(int64(1)))

			writtenBefore := mock.TotalEventsWritten()
			// Buffer-arm traffic below BatchSize: appends only, no write,
			// no sweep.
			for i := 0; i < 5; i++ {
				Expect(store.StoreAudit(ctx, createTestEvent())).To(Succeed())
			}
			Consistently(func() int64 { return concrete.Deferred413Len() }, "500ms").Should(Equal(int64(1)),
				"buffer-arm arrivals must not sweep the deferred lane")
			Expect(mock.TotalEventsWritten()).To(Equal(writtenBefore),
				"no deferred retry attempts fire on the buffer arm")
		})

		// UT-AU-2844-051: the lane dedups by EventID — re-emissions of the
		// same event (WFE requeue; EM same-id semantics) cannot fill the
		// lane with copies; events WITHOUT an EventID never dedup.
		It("UT-AU-2844-051: deferral dedups by EventID and grows for unset ids", func() {
			mock := NewMockDataStorageClient()
			sizeCap := newSizeCapClient(mock, capBelowEveryEvent(oversizedEvent("051"), createTestEvent()))
			store, err := audit.NewBufferedStore(sizeCap, audit.Config{
				BufferSize:    100,
				BatchSize:     1,
				FlushInterval: 60 * time.Second,
				MaxRetries:    1,
			}, "test-service", logger.logr)
			Expect(err).ToNot(HaveOccurred())
			defer func() {
				closeErr := store.Close()
				ExpectWithOffset(1, closeErr).To(HaveOccurred())
				ExpectWithOffset(1, closeErr.Error()).To(ContainSubstring("deferred"))
			}()

			concrete := store.(*audit.BufferedAuditStore)

			// Same EventID, same content: the second copy is dropped at
			// defer time (deliberate, m-R2-8: the lane's first copy owns
			// the retry).
			first := oversizedEvent("051")
			first.EventID.SetTo(deterministicTestUUID())
			Expect(store.StoreAudit(ctx, first)).To(Succeed())
			_ = store.Flush(ctx)
			Eventually(func() int64 { return concrete.Deferred413Len() }, "5s").Should(Equal(int64(1)))

			second := oversizedEvent("051")
			second.EventID = first.EventID
			Expect(store.StoreAudit(ctx, second)).To(Succeed())
			_ = store.Flush(ctx)
			Consistently(func() int64 { return concrete.Deferred413Len() }, "300ms").Should(Equal(int64(1)),
				"a same-EventID re-emission must not grow the lane")

			// Unset EventID (createTestEvent leaves it unset): never dedups.
			third := oversizedEvent("051-noid")
			Expect(store.StoreAudit(ctx, third)).To(Succeed())
			_ = store.Flush(ctx)
			Eventually(func() int64 { return concrete.Deferred413Len() }, "5s").Should(Equal(int64(2)),
				"events without an EventID never dedup")

			// Same EventID, DIFFERING content (m-R2-8): the new copy is
			// dropped at defer time too — deliberate (the lane's first
			// copy owns the retry); the drop is logged and observable
			// (deferred413Deduped counter).
			dedupedBefore := concrete.Deferred413DedupedCount()
			fourth := oversizedEvent("051-differing")
			fourth.EventID = first.EventID
			Expect(store.StoreAudit(ctx, fourth)).To(Succeed())
			_ = store.Flush(ctx)
			Consistently(func() int64 { return concrete.Deferred413Len() }, "300ms").Should(Equal(int64(2)),
				"a same-EventID copy with differing content is also dropped — the first copy owns the retry")
			Expect(concrete.Deferred413DedupedCount()).To(BeNumerically(">", dedupedBefore),
				"the dedup drop is observable via the counter")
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
			_ = store.Flush(ctx) // both defer
			concrete := store.(*audit.BufferedAuditStore)
			Eventually(func() int64 { return concrete.Deferred413Len() }, "5s").Should(Equal(int64(2)))

			// Raise the cap above the TAIL only.
			client.capBytes.Store(capBetweenEvents(smallTail, bigHead) - 1)

			// The next sweep attempts the head (413, rotated) then the
			// tail (admitted) — without rotation the tail would starve
			// forever behind the over-cap head.
			_ = store.Flush(ctx)
			Eventually(func() int64 { return concrete.Deferred413Len() }, "5s").Should(Equal(int64(1)),
				"the under-cap tail must be written despite the over-cap head")
			Expect(mock.TotalEventsWritten()).To(Equal(1),
				"the tail is durably written")
			Expect(concrete.QuarantinedCount()).To(Equal(int64(0)))
		})
		// UT-AU-2844-049: the SHUTDOWN flush itself defers a singleton 413 —
		// the writer exits after, so no later cycle retries it — and Close's
		// disclosure must carry the deferred class (m4 probe).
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

		// UT-AU-2844-050: the sweep is POST-REPLY and bounded — the explicit
		// flush's caller gets its result promptly even with a hanging
		// DataStorage and a non-empty lane (M-R2-3), and the sweep attempts
		// at most maxDeferredAttemptsPerCycle per cycle against a per-attempt
		// timeout (M2).
		It("UT-AU-2844-050: the deferred sweep is post-reply, capped per cycle, and deadline-bounded", func() {
			hang := &hangingPhaseClient{}
			store, err := audit.NewBufferedStore(hang, audit.Config{
				BufferSize: 100, BatchSize: 1, FlushInterval: 60 * time.Second, MaxRetries: 1,
			}, "test-service", logger.logr)
			Expect(err).ToNot(HaveOccurred())
			defer func() { expectCloseDiscloses(store.Close(), "deferred") }()

			concrete := store.(*audit.BufferedAuditStore)
			// Phase 0 (size-cap): five oversized singletons defer one at a
			// time (BatchSize=1 → each Store+Flush pair defers one).
			hang.capBytes.Store(capBelowEveryEvent(oversizedEvent("050"), createTestEvent()))
			for i := 0; i < 5; i++ {
				Expect(store.StoreAudit(ctx, oversizedEvent("050"))).To(Succeed())
				_ = store.Flush(ctx)
			}
			Eventually(func() int64 { return concrete.Deferred413Len() }, "5s").Should(Equal(int64(5)),
				"five events await retry in the lane")

			// Phase 1 (hang): StoreBatch blocks until its per-attempt ctx
			// expires (2s), counting attempts. First let the deferral-phase
			// post-reply sweeps FINISH — they are CPU-instant in phase 0
			// (mock 413s), so a 1s settle barrier is 6 orders of magnitude
			// beyond their runtime and guarantees the writer is parked in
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
			// bounded by the 2s per-attempt timeout within the 8s sweep
			// deadline.
			Eventually(func() int64 { return hang.attempts.Load() }, "12s").Should(Equal(int64(4)),
				"the sweep attempts exactly maxDeferredAttemptsPerCycle events")
			Consistently(func() int64 { return hang.attempts.Load() }, "2s").Should(Equal(int64(4)),
				"no further attempts fire within one cycle")
			Expect(concrete.Deferred413Len()).To(Equal(int64(5)),
				"ctx-deadline attempts are retryable — the events stay in the lane")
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
