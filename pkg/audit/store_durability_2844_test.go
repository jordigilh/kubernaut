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
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	audit "github.com/jordigilh/kubernaut/pkg/audit"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
)

// Issue #2844: BufferedAuditStore admission durability, poison-batch wedge
// eviction/quarantine, and write-verification contract.
//
// Business requirement: BR-AUDIT-005 v2.0 (ADR-032 mandatory-audit contract)
// Control mapping: SOC2 CC7.2 (reconstruction completeness), FedRAMP
// AU-2/AU-3 (audit events and record content), AU-9 (protection of audit
// information — no silent loss).
var _ = Describe("BufferedAuditStore durability (Issue #2844, BR-AUDIT-005)", func() {
	var (
		mockClient *MockDataStorageClient
		logger     *errorCaptureLogger
		ctx        context.Context
	)

	BeforeEach(func() {
		ctx = context.Background()
		mockClient = NewMockDataStorageClient()
		logger = newErrorCaptureLogger()
	})

	AfterEach(func() {
		// Stores created in individual specs are closed there; this hook
		// exists for symmetry with the main suite.
	})

	durabilityConfig := func(bufferSize, batchSize int, admissionWait time.Duration) audit.Config {
		return audit.Config{
			BufferSize: bufferSize,
			BatchSize:  batchSize,
			// CodeRabbit #2851: 60s so the tick can NEVER race the explicit
			// Flush in specs that assert which flush handled the rejection
			// (UT-024/026) — even on a pathologically slow CI runner.
			FlushInterval:      60 * time.Second,
			MaxRetries:         1,
			AdmissionWaitLimit: admissionWait,
		}
	}

	// expectCloseDiscloses (package-level, defined below with the other
	// helpers) asserts that a Close/Flush error discloses the named loss
	// class AND is not the shutdown TIMEOUT error, which also embeds the
	// same words as counters ("dropped=N failed_batches=N quarantined=N")
	// — a timeout must never satisfy a loss-disclosure assertion
	// (CodeRabbit #2851, 4934935981).

	Describe("AC1: bounded blocking admission", func() {
		Context("buffer full under load", func() {
			// (gatedDSClient is defined at package level below.)

			// UT-AU-2844-001: A buffer-full StoreAudit blocks until buffer
			// space frees (admission durability — the event is never
			// silently dropped while the store is open and the caller is
			// willing to wait).
			It("UT-AU-2844-001: blocks until space frees, then accepts the event (no loss)", func() {
				gated := newGatedDSClient()
				store, err := audit.NewBufferedStore(gated, durabilityConfig(5, 5, 5*time.Second), "test-service", logger.logr)
				Expect(err).ToNot(HaveOccurred())
				// CodeRabbit #2851: a no-loss spec must fail if its shutdown
				// reports a loss (AGENTS.md: never ignore errors). DeferCleanup
				// is LIFO: the gate's unblock runs BEFORE Close, so a failed
				// mid-spec assertion can never park Close on a gated writer.
				defer func() { ExpectWithOffset(1, store.Close()).To(Succeed()) }()
				defer gated.unblock()

				// Batch fills (5) -> writer gated inside StoreBatch; buffer (cap 5) fills.
				for i := 0; i < 10; i++ {
					Expect(store.StoreAudit(ctx, createTestEvent())).To(Succeed())
				}
				Eventually(gated.entered, "5s").Should(Receive(),
					"the writer must provably be inside the gated write before the admission assertions")

				blocked := make(chan error, 1)
				go func() { blocked <- store.StoreAudit(ctx, createTestEvent()) }()

				// Still blocked: writer is gated and the buffer is full.
				Consistently(func() int { return len(blocked) }, "200ms").Should(Equal(0),
					"the parked admission must not resolve while the store is open (non-consuming length guard)")

				// Release the writer: the write completes, the buffer drains,
				// and the blocked admission proceeds — no loss under load.
				gated.releaseWriter()
				Eventually(blocked, "10s").Should(Receive(Succeed()))
			})

			// UT-AU-2844-002a: blocking is bounded — after the admission
			// wait limit the caller gets an observable error, never an
			// unbounded park (deadlock-hazard bound, #2844 amendment 1).
			It("UT-AU-2844-002a: returns an observable error once the admission wait limit is exceeded", func() {
				gated := newGatedDSClient()
				store, err := audit.NewBufferedStore(gated, durabilityConfig(5, 5, 100*time.Millisecond), "test-service", logger.logr)
				Expect(err).ToNot(HaveOccurred())
				// CodeRabbit #2851: this spec deliberately drops one event at
				// admission — Close must disclose exactly that, and silently
				// ignoring the shutdown result would hide regressions.
				defer func() {
					closeErr := store.Close()
					ExpectWithOffset(1, closeErr).To(HaveOccurred())
					expectCloseDiscloses(closeErr, "dropped")
				}()
				defer gated.unblock()

				for i := 0; i < 10; i++ {
					Expect(store.StoreAudit(ctx, createTestEvent())).To(Succeed())
				}
				Eventually(gated.entered, "5s").Should(Receive(),
					"the writer stays gated for the whole assertion window")

				start := time.Now()
				err = store.StoreAudit(ctx, createTestEvent())
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("buffer full"))
				Expect(err.Error()).To(ContainSubstring("admission wait limit"),
					"the rejection must report admission-wait expiry, not an immediate drop (CodeRabbit #2851)")
				Expect(time.Since(start)).To(BeNumerically(">=", 90*time.Millisecond))
			})

			// UT-AU-2844-002b: blocking honors caller context cancellation.
			It("UT-AU-2844-002b: honors caller context cancellation while blocked", func() {
				gated := newGatedDSClient()
				store, err := audit.NewBufferedStore(gated, durabilityConfig(5, 5, 5*time.Second), "test-service", logger.logr)
				Expect(err).ToNot(HaveOccurred())
				defer func() {
					closeErr := store.Close()
					ExpectWithOffset(1, closeErr).To(HaveOccurred())
					expectCloseDiscloses(closeErr, "dropped")
				}()
				defer gated.unblock()

				for i := 0; i < 10; i++ {
					Expect(store.StoreAudit(ctx, createTestEvent())).To(Succeed())
				}
				Eventually(gated.entered, "5s").Should(Receive(),
					"the writer stays gated for the whole assertion window")

				cancellable, cancel := context.WithCancel(ctx)
				defer cancel()
				blocked := make(chan error, 1)
				go func() { blocked <- store.StoreAudit(cancellable, createTestEvent()) }()

				// CodeRabbit #2851 (4932130487): synchronize the
				// cancellation with ENTRY into the wait — the counter
				// proves the admission goroutine reached the bounded
				// full-buffer select before cancel(), so the "context"
				// error can only come from a live parked admission.
				concrete := store.(*audit.BufferedAuditStore)
				Eventually(func() int64 { return concrete.AdmissionsWaiting() }, "5s").Should(Equal(int64(1)),
					"the admission must provably be parked in the bounded wait before cancellation")
				Consistently(func() int { return len(blocked) }, "100ms").Should(Equal(0),
					"the parked admission must not resolve early (non-consuming length guard)")
				cancel()

				var admissionErr error
				Eventually(blocked, "2s").Should(Receive(&admissionErr))
				Expect(admissionErr).To(HaveOccurred())
				Expect(admissionErr.Error()).To(ContainSubstring("context"))
			})
		})
	})

	Describe("AC2: poison-batch eviction and quarantine", func() {
		// rejectIfPoisonClient rejects any batch containing a marked poison
		// event with a non-retryable 4xx, mimicking DataStorage schema
		// validation. Used to prove bisection isolates the poison event
		// without destroying valid batch-mates (adversarial review finding 1).
		// UT-AU-2844-015.
		It("UT-AU-2844-015: isolates a poison event by bisection and writes its valid batch-mates", func() {
			inner := NewMockDataStorageClient()
			poison := createTestEvent()
			poison.CorrelationID = "poison-corr"
			rejecting := &rejectIfPoisonClient{inner: inner, poisonCorrelationID: poison.CorrelationID}

			store, err := audit.NewBufferedStore(rejecting, durabilityConfig(100, 3, time.Second), "test-service", logger.logr)
			Expect(err).ToNot(HaveOccurred())
			// CodeRabbit #2851: quarantine specs must assert the disclosed
			// accepted-loss at shutdown instead of discarding it.
			defer func() {
				closeErr := store.Close()
				ExpectWithOffset(1, closeErr).To(HaveOccurred())
				expectCloseDiscloses(closeErr, "quarantined")
			}()

			concrete := store.(*audit.BufferedAuditStore)

			Expect(store.StoreAudit(ctx, createTestEvent())).To(Succeed()) // good
			Expect(store.StoreAudit(ctx, poison)).To(Succeed())            // poison
			Expect(store.StoreAudit(ctx, createTestEvent())).To(Succeed()) // good

			Eventually(func() int { return inner.TotalEventsWritten() }, "10s").Should(Equal(2))
			Eventually(func() int64 { return concrete.QuarantinedCount() }, "5s").Should(Equal(int64(1)))
			Expect(concrete.QuarantinedEvents()).To(HaveLen(1))
			Expect(concrete.QuarantinedEvents()[0].CorrelationID).To(Equal("poison-corr"))
		})

		// UT-AU-2844-003: a non-retryable (4xx) chunk is evicted/quarantined
		// and the lane continues processing subsequent events — one
		// malformed event must not permanently wedge the lane.
		It("UT-AU-2844-003: quarantines a non-retryable batch and continues processing later events", func() {
			store, err := audit.NewBufferedStore(mockClient, durabilityConfig(100, 5, time.Second), "test-service", logger.logr)
			Expect(err).ToNot(HaveOccurred())
			// CodeRabbit #2851: quarantine specs must assert the disclosed
			// accepted-loss at shutdown instead of discarding it.
			defer func() {
				closeErr := store.Close()
				ExpectWithOffset(1, closeErr).To(HaveOccurred())
				expectCloseDiscloses(closeErr, "quarantined")
			}()

			concrete := store.(*audit.BufferedAuditStore)

			// Poison the lane: DataStorage rejects the first batch with 400.
			mockClient.SetCustomError(audit.NewHTTPError(400, "invalid payload"))
			for i := 0; i < 5; i++ {
				Expect(store.StoreAudit(ctx, createTestEvent())).To(Succeed())
			}
			Eventually(func() int64 { return concrete.QuarantinedCount() }, "5s").Should(Equal(int64(5)))

			// Lane continues: subsequent good events are written.
			mockClient.SetCustomError(nil)
			for i := 0; i < 5; i++ {
				Expect(store.StoreAudit(ctx, createTestEvent())).To(Succeed())
			}
			Eventually(func() int { return mockClient.TotalEventsWritten() }, "5s").Should(Equal(5))
		})

		// UT-AU-2844-004: quarantined events are observable — retained for
		// forensic inspection with correlation IDs (SOC2 CC7.2, FedRAMP AU-3).
		It("UT-AU-2844-004: exposes quarantined events and logs the quarantine", func() {
			store, err := audit.NewBufferedStore(mockClient, durabilityConfig(100, 3, time.Second), "test-service", logger.logr)
			Expect(err).ToNot(HaveOccurred())
			// CodeRabbit #2851: quarantine specs must assert the disclosed
			// accepted-loss at shutdown instead of discarding it.
			defer func() {
				closeErr := store.Close()
				ExpectWithOffset(1, closeErr).To(HaveOccurred())
				expectCloseDiscloses(closeErr, "quarantined")
			}()

			concrete := store.(*audit.BufferedAuditStore)

			event := createTestEvent()
			mockClient.SetCustomError(audit.NewHTTPError(422, "schema violation"))
			Expect(store.StoreAudit(ctx, event)).To(Succeed())
			Expect(store.StoreAudit(ctx, createTestEvent())).To(Succeed())
			Expect(store.StoreAudit(ctx, createTestEvent())).To(Succeed())

			Eventually(func() int64 { return concrete.QuarantinedCount() }, "5s").Should(Equal(int64(3)))

			quarantined := concrete.QuarantinedEvents()
			Expect(quarantined).To(HaveLen(3))
			for _, q := range quarantined {
				Expect(q).ToNot(BeNil())
				Expect(q.CorrelationID).To(Equal("corr-123"))
			}
			Expect(logger.hasError("quarantin")).To(BeTrue())
		})

		// UT-AU-2844-017 (issuecomment-7714722748 item 1): quarantine is an
		// explicit accepted-loss, so Close() must disclose it to the caller —
		// observable, never silent (ADR-032 GAP-12, FedRAMP AU-9).
		It("UT-AU-2844-017: discloses quarantined events in the Close error", func() {
			store, err := audit.NewBufferedStore(mockClient, durabilityConfig(100, 3, time.Second), "test-service", logger.logr)
			Expect(err).ToNot(HaveOccurred())
			// CodeRabbit #2851 (4929851023): failure-safe cleanup registered
			// immediately after construction — if a mid-spec assertion fails, the
			// writer still gets an exit path. Close is idempotent (a no-op after
			// the body's own Close); a REAL close here must disclose the
			// quarantined accepted-loss, so we assert on any non-nil result.
			DeferCleanup(func() {
				if closeErr := store.Close(); closeErr != nil {
					expectCloseDiscloses(closeErr, "quarantined")
				}
			})

			mockClient.SetCustomError(audit.NewHTTPError(400, "invalid payload"))
			for i := 0; i < 3; i++ {
				Expect(store.StoreAudit(ctx, createTestEvent())).To(Succeed())
			}

			concrete := store.(*audit.BufferedAuditStore)
			Eventually(func() int64 { return concrete.QuarantinedCount() }, "5s").Should(Equal(int64(3)))

			closeErr := store.Close()
			Expect(closeErr).To(HaveOccurred(),
				"Close must disclose accepted-loss quarantines, not report a clean shutdown")
			expectCloseDiscloses(closeErr, "quarantined")
			Expect(closeErr.Error()).To(ContainSubstring("3"))
		})

		// UT-AU-2844-023 (round-2 review finding 2): the in-memory quarantine is
		// BOUNDED (quarantineCapacity=100) with oldest-evicted-on-overflow — a
		// documented accepted-loss class that must have a proving spec
		// (FedRAMP AU-9: even the loss's loss is observable). Past capacity,
		// QuarantinedCount() keeps counting every rejected event while
		// QuarantinedEvents() retains only the most recent capacity events.
		It("UT-AU-2844-023: bounds quarantine retention at capacity while the counter keeps counting", func() {
			mockClient.SetCustomError(audit.NewHTTPError(400, "invalid payload"))
			store, err := audit.NewBufferedStore(mockClient, durabilityConfig(500, 50, time.Second), "test-service", logger.logr)
			Expect(err).ToNot(HaveOccurred())
			// CodeRabbit #2851 (4929851023): failure-safe cleanup registered
			// immediately after construction — if a mid-spec assertion fails, the
			// writer still gets an exit path. Close is idempotent (a no-op after
			// the body's own Close); a REAL close here must disclose the
			// quarantined accepted-loss, so we assert on any non-nil result.
			DeferCleanup(func() {
				if closeErr := store.Close(); closeErr != nil {
					expectCloseDiscloses(closeErr, "quarantined")
				}
			})

			concrete := store.(*audit.BufferedAuditStore)

			// Quarantine 1.2x the retention capacity. The explicit flush (not
			// the tick — see the 60s FlushInterval note in durabilityConfig)
			// drives every partial batch through the rejecting writer.
			for i := 0; i < 120; i++ {
				Expect(store.StoreAudit(ctx, createTestEvent())).To(Succeed())
			}

			// every rejected event is counted, even past retention capacity
			Eventually(func() int64 {
				// CodeRabbit #2851 (4929851001, 4932130356): accept nil or the
				// PURE quarantine disclosure; any OTHER flush error fails the
				// spec — a retained-write failure (mixed outcome) would mean
				// events are stuck behind a retryable failure, not the
				// all-quarantine shape this spec drives.
				if err := store.Flush(ctx); err != nil &&
					(!errors.Is(err, audit.ErrQuarantinedDuringFlush) || audit.IsRetainedWriteFailure(err)) {
					Fail(fmt.Sprintf("unexpected Flush error while driving the quarantine: %v", err))
				}
				return concrete.QuarantinedCount()
			}, "15s", "50ms").Should(Equal(int64(120)))
			Eventually(func() int { return len(concrete.QuarantinedEvents()) }, "5s").Should(BeNumerically("<=", 100),
				"retention is bounded by quarantineCapacity (oldest evicted on overflow)")
			Expect(concrete.QuarantinedEvents()).To(HaveLen(100),
				"the most recent capacity events are retained for forensics")

			closeErr := store.Close()
			Expect(closeErr).To(HaveOccurred())
			Expect(closeErr.Error()).To(ContainSubstring("120 quarantined events"),
				"Close discloses the FULL loss count, not just what retention still holds")
		})

		// UT-AU-2844-024 (round-4 review finding 1; CodeRabbit #2851
		// 4923531843): Flush is a write-VERIFICATION contract (AC3: EM/WFE
		// rely on nil == durably written). Events quarantined during the
		// flush are accepted loss and MUST be disclosed as an error — never
		// certified as verified (BR-AUDIT-005, FedRAMP AU-9).
		//
		// DETERMINISTIC ATTRIBUTION (the writer gate CodeRabbit asked for):
		// the writer parks inside the EXPLICIT flush's StoreBatch before any
		// assertion runs — Eventually(entered) proves the explicit Flush owns
		// the single-threaded writer, so a tick (60s away) provably cannot
		// race the rejection attribution. releaseWriter() is one-shot, so the
		// 400-everything bisection's subsequent probes pass freely.
		It("UT-AU-2844-024: discloses quarantined events in the Flush result instead of reporting success", func() {
			gated := newGatedDSClient()
			gated.inner.(*MockDataStorageClient).SetCustomError(audit.NewHTTPError(400, "invalid payload"))

			// CodeRabbit #2851 (4934732813): tick immunity — the flush
			// interval is set far beyond any binary or CI job timeout
			// (go test -timeout bounds every run that produces a
			// result), so the periodic tick can NEVER fire inside this
			// spec: only the batch-full trigger and the explicit Flush
			// can start writes, and the sentinel-wrap assertions below
			// fail loudly (never pass vacuously) if the explicit Flush
			// does not own the rejection.
			cfg := durabilityConfig(100, 10, time.Second)
			cfg.FlushInterval = 24 * time.Hour

			store, err := audit.NewBufferedStore(gated, cfg, "test-service", logger.logr)
			Expect(err).ToNot(HaveOccurred())
			// CodeRabbit #2851 (4929851023 + 4932130369): failure-safe cleanup
			// registered immediately after construction. unblock runs BEFORE
			// Close so a failed mid-spec assertion can never park Close on the
			// gate. The Close result is checked per-path: if the body's own
			// Close already ran (atomic flag), the cleanup close is a no-op
			// (nil allowed); on a failed-spec first-close, the loss disclosure
			// MUST surface — silently discarding it would hide write failures
			// (AGENTS.md: always handle errors).
			bodyClosed := &atomic.Bool{}
			DeferCleanup(func() {
				gated.unblock()
				if bodyClosed.Load() {
					return // no-op close after the body's checked Close
				}
				closeErr := store.Close()
				Expect(closeErr).To(HaveOccurred(),
					"the FIRST close (failed-spec path) must surface the quarantined loss")
				expectCloseDiscloses(closeErr, "quarantined")
			})

			concrete := store.(*audit.BufferedAuditStore)

			for i := 0; i < 3; i++ {
				Expect(store.StoreAudit(ctx, createTestEvent())).To(Succeed())
			}

			// The explicit Flush is the ONLY trigger (BatchSize 10 > 3 events,
			// tick 60s away). It parks the writer inside StoreBatch.
			flushDone := make(chan error, 1)
			go func() { flushDone <- store.Flush(ctx) }()

			// ATTRIBUTION PROOF: the writer is inside the EXPLICIT flush's
			// write — a tick cannot interleave (single-threaded writer).
			//
			// CodeRabbit #2851 (4932191768): the entry signal alone cannot
			// identify WHICH trigger started the write — but the flush
			// RESULT can, structurally: only handleExplicitFlush wraps its
			// error with ErrQuarantinedDuringFlush ("N events quarantined
			// during flush"); handleFlushTick/handleBufferedEvent never do.
			// If a timer had processed the batch first, this Flush would
			// drain an empty lane and return nil — and the
			// Expect(flushErr).To(HaveOccurred()) + sentinel assertions
			// below would FAIL, not pass vacuously. The 60s FlushInterval
			// (first tick 60s away, spec finishes in seconds) plus the
			// sentinel-wrap assertion together make timer-first ordering
			// unobservable-here provably: the pass condition requires the
			// EXPLICIT flush to own the rejection.
			Eventually(gated.entered, "5s").Should(Receive(),
				"the explicit Flush must provably own the writer (CodeRabbit 4923531843: controllable writer)")

			gated.releaseWriter()

			var flushErr error
			Eventually(flushDone, "5s").Should(Receive(&flushErr))
			Expect(flushErr).To(HaveOccurred(),
				"AC3: a flush that quarantined events must not report a verified write")
			Expect(flushErr.Error()).To(ContainSubstring("3 events quarantined during flush"))
			Expect(errors.Is(flushErr, audit.ErrQuarantinedDuringFlush)).To(BeTrue(),
				"the disclosure must be programmatically distinguishable from a retryable write failure")
			Expect(flushErr.Error()).ToNot(ContainSubstring("flush failed"),
				"the surviving writes are durable; the disclosure must not be mislabeled as a write failure")
			Expect(gated.inner.(*MockDataStorageClient).TotalEventsWritten()).To(Equal(0))
			Eventually(func() int64 { return concrete.QuarantinedCount() }, "5s").Should(Equal(int64(3)))

			closeErr := store.Close()
			bodyClosed.Store(true)
			Expect(closeErr).To(HaveOccurred())
			expectCloseDiscloses(closeErr, "quarantined")
		})

		// UT-AU-2844-026 (round-6 review finding 4; CodeRabbit #2851
		// 4923531843): a flush with BOTH a quarantine and a retryable write
		// failure must surface both facts in one error: errors.Is reaches the
		// ErrQuarantinedDuringFlush sentinel AND the underlying write failure,
		// and the retained (non-quarantined) events are rewritten after
		// recovery — the disclosure never masks the failure nor vice versa.
		//
		// DETERMINISTIC ATTRIBUTION (plan-review round 3, finding 4): the
		// gate is REQUIRED here too — if a tick processed the batch first,
		// the explicit Flush would see quarantineDelta=0 and return a plain
		// retryable error without the sentinel. Same gated structure as
		// UT-024: Eventually(entered) proves the explicit Flush owns the
		// writer; releaseWriter() is one-shot so bisection's 2N-1 probes pass
		// freely (finding 5: never a per-attempt gate).
		It("UT-AU-2844-026: mixed flush surfaces both the write failure and the quarantine disclosure", func() {
			poison := createTestEvent()
			poison.CorrelationID = "mixed-poison"
			outageClient := &poisonAndOutageClient{inner: mockClient, poisonCorrelationID: poison.CorrelationID}
			outageClient.outage.Store(true)
			gated := newGatedClient(outageClient)

			// CodeRabbit #2851 (4934732813): tick immunity — see the
			// UT-024 note above; the periodic tick can never fire inside
			// a run bounded by go test -timeout, so only the batch-full
			// trigger and the explicit Flush start writes.
			cfg := durabilityConfig(100, 10, time.Second)
			cfg.FlushInterval = 24 * time.Hour

			store, err := audit.NewBufferedStore(gated, cfg, "test-service", logger.logr)
			Expect(err).ToNot(HaveOccurred())
			// CodeRabbit #2851 (4929851023 + 4932130369): failure-safe cleanup
			// registered immediately after construction. unblock runs BEFORE
			// Close so a failed mid-spec assertion can never park Close on the
			// gate. The Close result is checked per-path (atomic flag): a
			// no-op close after the body's checked Close is allowed; a
			// FIRST close on the failed-spec path must surface the loss
			// (AGENTS.md: always handle errors).
			bodyClosed := &atomic.Bool{}
			DeferCleanup(func() {
				gated.unblock()
				if bodyClosed.Load() {
					return // no-op close after the body's checked Close
				}
				closeErr := store.Close()
				Expect(closeErr).To(HaveOccurred(),
					"the FIRST close (failed-spec path) must surface the quarantined loss")
				expectCloseDiscloses(closeErr, "quarantined")
			})

			concrete := store.(*audit.BufferedAuditStore)

			Expect(store.StoreAudit(ctx, poison)).To(Succeed())
			good := createTestEvent()
			Expect(store.StoreAudit(ctx, good)).To(Succeed())

			// The explicit Flush parks the writer inside the FIRST StoreBatch
			// ([poison, good] -> 400 on the poison). Bisection probes after
			// releaseWriter() pass freely.
			flushDone := make(chan error, 1)
			go func() { flushDone <- store.Flush(ctx) }()

			// ATTRIBUTION PROOF: the writer is inside the EXPLICIT flush's
			// write — a tick cannot interleave. See the UT-024 note above
			// (4932191768): the sentinel + retainedWriteFailure assertions
			// below can ONLY be satisfied by handleExplicitFlush's
			// wrapping — a timer-first write would leave this Flush nil and
			// fail the spec, so timer-first ordering is unobservable-here.
			Eventually(gated.entered, "5s").Should(Receive(),
				"the explicit Flush must provably own the writer (CodeRabbit 4923531843: controllable writer)")

			gated.releaseWriter()

			var flushErr error
			Eventually(flushDone, "5s").Should(Receive(&flushErr))
			Expect(flushErr).To(HaveOccurred())
			Expect(errors.Is(flushErr, audit.ErrQuarantinedDuringFlush)).To(BeTrue(),
				"the quarantine half of the mixed outcome must stay reachable via errors.Is")
			// CodeRabbit #2851 (4932130356): prove the MIXED shape through the
			// public API — a sentinel-only wrap with the 503 surviving as text
			// would pass the errors.Is above but is NOT the contract.
			Expect(audit.IsRetainedWriteFailure(flushErr)).To(BeTrue(),
				"the mixed outcome must carry the retained-write-failure type, not a sentinel-only wrap")
			var httpCause *audit.HTTPError
			Expect(errors.As(flushErr, &httpCause)).To(BeTrue(),
				"the typed 503 cause must stay reachable via errors.As")
			Expect(httpCause.StatusCode).To(Equal(503))
			Expect(flushErr.Error()).To(ContainSubstring("failed"),
				"the write-failure half must not be masked by the disclosure")
			Expect(flushErr.Error()).To(ContainSubstring("quarantined during flush"))

			Eventually(func() int64 { return concrete.QuarantinedCount() }, "5s").Should(Equal(int64(1)),
				"the poison event was isolated by bisection despite the concurrent outage")

			// Recovery: the outage clears; the retained good event is written.
			outageClient.outage.Store(false)
			Eventually(func() error { return store.Flush(ctx) }, "5s").Should(Succeed())
			Eventually(func() int { return outageClient.inner.TotalEventsWritten() }, "5s").Should(Equal(1),
				"the retained non-poison event must be written after recovery — zero permanent loss")

			closeErr := store.Close()
			bodyClosed.Store(true)
			Expect(closeErr).To(HaveOccurred(), "Close still discloses the quarantined loss")
			// CodeRabbit #2851 (4932130369): HaveOccurred() alone also
			// accepts a bare failed-batches error — the disclosure must
			// name the QUARANTINE class this spec drove.
			expectCloseDiscloses(closeErr, "quarantined")
		})

		// UT-AU-2844-031 (round-6 review findings 1 & 2; CodeRabbit #2851
		// 4923531856): StoreAuditVerified verifies THIS event, not just the
		// lane. Contracts (a) an event quarantined by a concurrent flush
		// between Store and Flush must fail the verification even though the
		// flush itself returned nil, and (b) a flush disclosure about OTHER
		// events must NOT fail this event's verification, are pinned at the
		// internal verifyOutcomeAfterFlush / classifyFlushError seam in
		// store_internal_2844_test.go — driving them through the public API
		// would RE-SADMIT the event (the resubmission hole CodeRabbit
		// flagged). (c) a clean write verifies, via the public API here.
		Describe("StoreAuditVerified", func() {
			quarantiningConfig := audit.Config{
				BufferSize:    100,
				BatchSize:     10,
				FlushInterval: 50 * time.Millisecond, // tick fires during the test
				MaxRetries:    1,
			}

			It("UT-AU-2844-031c: verifies a clean write", func() {
				store, err := audit.NewBufferedStore(mockClient, quarantiningConfig, "test-service", logger.logr)
				Expect(err).ToNot(HaveOccurred())
				// CodeRabbit #2851 (4923531864): a no-loss spec must fail if
				// its shutdown reports a loss (AGENTS.md: never ignore errors).
				defer func() { ExpectWithOffset(1, store.Close()).To(Succeed()) }()

				Expect(audit.StoreAuditVerified(ctx, store, createTestEvent())).To(Succeed())
				Expect(mockClient.TotalEventsWritten()).To(Equal(1))
			})

			// UT-AU-2844-032 (round-9 finding 1): a sentinel-wrapped flush error
			// from a store that is NOT *BufferedAuditStore must fail CLOSED — no
			// quarantine membership check is possible, so never certify blindly.
			// This pins both fail-closed branches of classifyFlushError against a
			// future regression that inverts the guard to fail-open.
			It("UT-AU-2844-032: fails closed for sentinel-wrapped flush errors from a non-buffered store", func() {
				foreign := &sentinelFlushingFakeStore{}
				err := audit.StoreAuditVerified(ctx, foreign, createTestEvent())
				Expect(err).To(HaveOccurred(),
					"a foreign store's sentinel disclosure must never be blind-certified")
				Expect(errors.Is(err, audit.ErrQuarantinedDuringFlush)).To(BeTrue(),
					"the sentinel stays reachable so callers can classify the loss")
			})
		})

		// UT-AU-2844-036 (CodeRabbit #2851, comments 4923531892 + 4932130384):
		// Close() must signal admissions ALREADY blocked on a full buffer
		// BEFORE taking the write lock, so the seal is never delayed by the
		// admission wait. The blocked admission aborts promptly (well before
		// its 30s AdmissionWaitLimit) and is counted as dropped so Close's
		// loss disclosure observes it.
		//
		// DETERMINISM (4932130384): a GATED writer (not a 2s write delay)
		// wedges the buffer — the batch-full flush parks inside StoreBatch
		// INDEFINITELY (no timer), so the buffer provably stays full until
		// the spec releases the gate. The failure-safe cleanup (unblock +
		// Close) is registered IMMEDIATELY after construction, BEFORE any
		// filling StoreAudit — a failed fill assertion still exits cleanly.
		It("UT-AU-2844-036: Close unblocks a full-buffer admission promptly via the shutdown signal", func() {
			gated := newGatedDSClient()

			store, err := audit.NewBufferedStore(gated, audit.Config{
				BufferSize:         2,
				BatchSize:          2,
				FlushInterval:      60 * time.Second,
				MaxRetries:         1,
				AdmissionWaitLimit: 30 * time.Second, // far longer than the spec: only shutdown may abort it
			}, "test-service", logger.logr)
			Expect(err).ToNot(HaveOccurred())
			// CodeRabbit #2851 (4932130394): the cleanup is registered
			// IMMEDIATELY after construction — before any filling
			// StoreAudit — AND it AWAITS the body's already-started Close
			// result instead of treating a second Close() as proof the
			// first completed. If the spec fails before the body launches
			// Close, the cleanup performs the close itself. Either way the
			// writer/ticker get an exit path (AGENTS.md goroutine rule).
			closeDone := make(chan error, 1)
			closeLaunched := make(chan struct{})
			closeChecked := &atomic.Bool{}
			// fifthLaunched records whether the body reached the fifth
			// (full-buffer) admission launch — the cleanup's first-close
			// assertion depends on it (CodeRabbit #2851, 4934746359).
			fifthLaunched := &atomic.Bool{}
			// blocked receives the fifth admission's StoreAudit result.
			// Declared here so the cleanup can AWAIT its resolution after
			// starting Close — proving the shutdown signal reached the
			// admission BEFORE the writer is unblocked (CodeRabbit #2851,
			// 4934935981: otherwise the freed buffer slot lets the fifth
			// admission succeed and the disclosure assertion races).
			var blocked chan error
			// admissionChecked records whether the body received AND
			// asserted the fifth admission's shutdown resolution — the
			// cleanup's launched path only needs to await `blocked`
			// itself when the body died before consuming it
			// (CodeRabbit #2851, 4935071162: closeLaunched signals
			// before the Close goroutine starts, so the body can fail
			// with the goroutine unscheduled and the admission still
			// parked).
			admissionChecked := &atomic.Bool{}
			DeferCleanup(func() {
				select {
				case <-closeLaunched:
					if closeChecked.Load() {
						return // the body already received and checked the result
					}
					// Failed-spec path: the body launched Close only AFTER
					// proving the fifth admission parked. Await its
					// resolution inside a closure that DEFERS the writer
					// release (CodeRabbit #2851, 4935323285: a failed wait
					// or assertion must not skip the release — deferred
					// calls run during Ginkgo's panic unwinding; the normal
					// path keeps the writer gated until the admission
					// resolves, and the buffer stays provably full while it
					// does, so the resolution can only be the shutdown
					// abort or the closed check, never a buffer send).
					func() {
						defer gated.unblock()
						if !admissionChecked.Load() {
							var admissionErr error
							Eventually(blocked, "35s").Should(Receive(&admissionErr),
								"the fifth admission must resolve via the launched close before the writer unblocks")
							Expect(admissionErr).To(HaveOccurred(),
								"the fifth admission must be rejected by the launched close")
						}
					}()
					var closeErr error
					Eventually(closeDone, "35s").Should(Receive(&closeErr),
						"cleanup must await the body's already-started Close")
					// The fifth admission provably resolved via the
					// shutdown abort (or the closed check) — both count as
					// dropped, so the disclosure must name that class and
					// must not be the timeout error.
					expectCloseDiscloses(closeErr, "dropped")
				default:
					// The body never launched Close — the cleanup performs
					// the (first) close itself, shutting down BEFORE
					// unblocking the writer so the buffer is still full
					// while shutdownCh propagates: any parked fifth
					// admission aborts deterministically instead of racing
					// a freed buffer slot. The gate release is deferred
					// (CodeRabbit #2851, 4935323285) so a failed wait or
					// assertion cannot skip it.
					closeRes := make(chan error, 1)
					go func() { closeRes <- store.Close() }()
					func() {
						defer gated.unblock()
						if fifthLaunched.Load() {
							// SYNCHRONIZATION (4934935981): await the fifth
							// admission's OWN resolution while the writer is
							// still gated — it can only be the shutdown abort
							// (buffer still full) or the closed check, never
							// a buffer send.
							var admissionErr error
							Eventually(blocked, "35s").Should(Receive(&admissionErr),
								"the fifth admission must resolve via the shutdown signal before the writer unblocks")
							Expect(admissionErr).To(HaveOccurred(),
								"the fifth admission must be rejected by the cleanup's close")
						}
					}()
					var closeErr error
					Eventually(closeRes, "35s").Should(Receive(&closeErr),
						"the cleanup's first close must complete")
					if fifthLaunched.Load() {
						// The fifth admission resolved via the shutdown
						// abort or the closed check — both are counted as
						// dropped, so the disclosure must name that class
						// and must not be the timeout error (CodeRabbit
						// #2851, 4935071162).
						expectCloseDiscloses(closeErr, "dropped")
					} else {
						// No fifth admission exists: the buffer holds at
						// most the four fill events, all drained cleanly
						// through the (unblocked) mock — no loss classes.
						Expect(closeErr).To(Succeed(),
							"UT-036 with no fifth admission is a no-loss close")
					}
				}
			})

			// Fill the batch (events 1-2 -> batch-full flush parks inside
			// the GATED StoreBatch, holding the writer indefinitely) and
			// the channel's two slots (events 3-4).
			for i := 0; i < 4; i++ {
				Expect(store.StoreAudit(ctx, createTestEvent())).To(Succeed())
			}

			// The writer is provably parked (gate entered) — no timer to race.
			Eventually(gated.entered, "5s").Should(Receive(),
				"the batch-full flush must be parked inside the gated write")

			// The fifth admission blocks on the full buffer.
			blocked = make(chan error, 1)
			fifthLaunched.Store(true)
			go func() { blocked <- store.StoreAudit(ctx, createTestEvent()) }()

			// CodeRabbit #2851 (4932130384): PROVE the producer reached the
			// full-buffer wait before Close starts — AdmissionsWaiting()
			// increments on entry into the bounded-wait select, so a
			// producer that merely hasn't been scheduled yet reads 0. The
			// silent-channel Consistently below is retained only as a
			// no-progress guard; the counter is the entry proof.
			concrete := store.(*audit.BufferedAuditStore)
			Eventually(func() int64 { return concrete.AdmissionsWaiting() }, "5s").Should(Equal(int64(1)),
				"the fifth admission must provably be parked in the bounded full-buffer wait")
			Consistently(func() int { return len(blocked) }, "200ms").Should(Equal(0),
				"the parked admission must not resolve while the store is open (non-consuming length guard)")

			// Close() must unblock it via shutdownCh — not wait out the
			// 30s AdmissionWaitLimit (which would deadlock the spec).
			close(closeLaunched)
			go func() { closeDone <- store.Close() }()

			var admissionErr error
			Eventually(blocked, "3s").Should(Receive(&admissionErr),
				"Close must abort the blocked admission promptly via the shutdown signal")
			// CodeRabbit #2851 (4935323285): track receipt IMMEDIATELY —
			// before the error assertions below — so a failed assertion
			// leaves the cleanup's launched path knowing the channel was
			// consumed (it must not await a second value).
			admissionChecked.Store(true)
			Expect(admissionErr).To(HaveOccurred())
			Expect(admissionErr.Error()).To(ContainSubstring("shutdown"),
				"the abort must be distinguishable from a wait-limit expiry")

			// Release the gated writer so Close's drain can complete.
			gated.releaseWriter()

			var closeErr error
			Eventually(closeDone, "5s").Should(Receive(&closeErr),
				"Close must complete after unblocking the admission")
			closeChecked.Store(true)
			Expect(closeErr).To(HaveOccurred(),
				"Close must disclose the shutdown-aborted admission as a dropped event")
			expectCloseDiscloses(closeErr, "dropped")
		})

		// UT-AU-2844-039 (CodeRabbit #2851, comment 4933844705): a BLOCKED
		// LOGGER on the admission-abort path must never delay Close's seal.
		// The admission's logging runs OUTSIDE the buffer read-lock
		// (admitEvent performs only atomic ops under the RLock), so the
		// parked log call cannot hold up Close's bufferMu.Lock — the absolute
		// 30s shutdown deadline stays honest. The blocking sink targets ONLY
		// the shutdown-abort log line so the store's own Close logging passes
		// through freely.
		It("UT-AU-2844-039: a stalled logger on the admission-abort path does not delay Close's seal", func() {
			gated := newGatedDSClient()
			sink := &blockingAdmissionLogSink{gate: make(chan struct{}), parked: make(chan struct{})}

			store, err := audit.NewBufferedStore(gated, audit.Config{
				BufferSize:         2,
				BatchSize:          2,
				FlushInterval:      60 * time.Second,
				MaxRetries:         1,
				AdmissionWaitLimit: 30 * time.Second, // only shutdown may abort it
			}, "test-service", logr.New(sink))
			Expect(err).ToNot(HaveOccurred())
			// CodeRabbit #2851 (comment 4935323297): the cleanup checks the
			// FIRST Close() result on every path — launched (await
			// closeDone when the body did not consume it) or never
			// launched (the cleanup closes itself). The sink is released
			// FIRST (M-R2-5): the fifth admission's abort log call parks
			// in the sink BEFORE it can send to blocked, so awaiting
			// blocked with the sink still gated would hang. The cleanup
			// NEVER awaits or asserts sink.parked (M7: the never-launched
			// path may resolve the admission via the closed-check branch,
			// whose log message does not match the sink gate).
			closeDone := make(chan error, 1)
			closeLaunched := make(chan struct{})
			closeChecked := &atomic.Bool{}
			admissionChecked := &atomic.Bool{}
			fifthLaunched := &atomic.Bool{}
			var blocked chan error
			DeferCleanup(func() {
				sink.release()
				select {
				case <-closeLaunched:
					if closeChecked.Load() {
						return // the body already received and checked the result
					}
					func() {
						defer gated.unblock()
						if !admissionChecked.Load() {
							var admissionErr error
							Eventually(blocked, "35s").Should(Receive(&admissionErr),
								"the fifth admission must resolve via the launched close before the writer unblocks")
							Expect(admissionErr).To(HaveOccurred(),
								"the fifth admission must be rejected by the launched close")
						}
					}()
					var closeErr error
					Eventually(closeDone, "35s").Should(Receive(&closeErr),
						"cleanup must await the body's already-started Close")
					expectCloseDiscloses(closeErr, "dropped")
				default:
					// The body never launched Close — the cleanup performs
					// the (first) close itself, shutting down BEFORE
					// unblocking the writer so the buffer is still full
					// while shutdownCh propagates.
					closeRes := make(chan error, 1)
					go func() { closeRes <- store.Close() }()
					func() {
						defer gated.unblock()
						if fifthLaunched.Load() {
							var admissionErr error
							Eventually(blocked, "35s").Should(Receive(&admissionErr),
								"the fifth admission must resolve via the shutdown signal before the writer unblocks")
							Expect(admissionErr).To(HaveOccurred(),
								"the fifth admission must be rejected by the cleanup's close")
						}
					}()
					var closeErr error
					Eventually(closeRes, "35s").Should(Receive(&closeErr),
						"the cleanup's first close must complete")
					if fifthLaunched.Load() {
						expectCloseDiscloses(closeErr, "dropped")
					} else {
						Expect(closeErr).To(Succeed(),
							"UT-039 with no fifth admission is a no-loss close")
					}
				}
			})

			// Fill: events 1-2 fill the batch (the batch-full flush parks in
			// the gated write), events 3-4 fill the channel's two slots.
			for i := 0; i < 4; i++ {
				Expect(store.StoreAudit(ctx, createTestEvent())).To(Succeed())
			}
			Eventually(gated.entered, "5s").Should(Receive(),
				"the writer must be parked inside the gated write")

			// The fifth admission blocks on the full buffer.
			blocked = make(chan error, 1)
			fifthLaunched.Store(true)
			go func() { blocked <- store.StoreAudit(ctx, createTestEvent()) }()
			// PRODUCER-ENTRY PROOF (admissionsWaiting counter, CodeRabbit
			// #2851 4932130384): the admission is parked in the bounded
			// wait BEFORE Close starts — a Consistently window alone cannot
			// distinguish "blocked" from "not yet scheduled", and an
			// unscheduled admission would see the closed flag and skip the
			// shutdown-abort path entirely.
			Eventually(func() int64 {
				return store.(*audit.BufferedAuditStore).AdmissionsWaiting()
			}, "5s").Should(Equal(int64(1)),
				"the admission must provably be parked in the full-buffer wait")
			Consistently(func() int { return len(blocked) }, "200ms").Should(Equal(0),
				"the parked admission must not resolve while the store is open (non-consuming length guard)")

			// Close() must complete (seal + drain + disclosure) even though
			// the aborted admission's log call is PARKED in the sink. The
			// parked goroutine cannot return its error until the gate opens,
			// so the admission error is asserted AFTER Close completes —
			// the completion itself is the proof the log call is outside
			// the read-lock (a parked log under the RLock would deadlock
			// Close's seal on bufferMu.Lock and time this out).
			close(closeLaunched)
			go func() { closeDone <- store.Close() }()

			// SELECT-RACE GUARD: AdmissionsWaiting drops to 0 when the
			// admission's select RETURNS — at that moment the buffer is
			// still provably full (the writer is still gated), so the ONLY
			// ready case was shutdownCh: the shutdown-abort branch is
			// taken deterministically. Releasing the writer before this
			// point would free a buffer slot and leave BOTH select cases
			// ready — Go picks randomly, and a buffer-send win would
			// produce a clean Close with no drop disclosure (race-run
			// flake, observed 2026-12-15).
			Eventually(func() int64 {
				return store.(*audit.BufferedAuditStore).AdmissionsWaiting()
			}, "5s").Should(Equal(int64(0)),
				"the admission must take the shutdown-abort branch while the buffer is still full")

			// CodeRabbit #2851 (comment 4935323309): PROVE the logger is
			// actually stalled — sink.parked closes the moment the abort
			// log call REACHES the gate. Without this signal the spec
			// would pass vacuously if the log line were renamed/removed
			// (the drop count and admission error would be unchanged).
			Eventually(sink.isParked, "5s").Should(BeTrue(),
				"the abort log call must provably reach the stalled sink before the writer is released")

			gated.releaseWriter()

			var closeErr error
			Eventually(closeDone, "5s").Should(Receive(&closeErr),
				"the seal and drain must complete despite the stalled logger")
			closeChecked.Store(true)
			Expect(closeErr).To(HaveOccurred(),
				"Close must disclose the shutdown-aborted admission as a dropped event")
			expectCloseDiscloses(closeErr, "dropped")

			// NOW un-park the stalled logger: the aborted admission returns
			// its shutdown error — after Close has already completed (the
			// sink stayed gated through Close's return, per 4935323309).
			sink.release()
			var admissionErr error
			Eventually(blocked, "5s").Should(Receive(&admissionErr),
				"the aborted admission resolves once the logger unstalls")
			admissionChecked.Store(true)
			Expect(admissionErr).To(MatchError(ContainSubstring("shutdown")))
		})

		// UT-AU-2844-005 (regression): retryable (5xx) failures still retain
		// the batch for a later retry — quarantine must only apply to
		// non-retryable rejections.
		It("UT-AU-2844-005: retains the batch on retryable failure and writes it after recovery", func() {
			store, err := audit.NewBufferedStore(mockClient, durabilityConfig(100, 5, time.Second), "test-service", logger.logr)
			Expect(err).ToNot(HaveOccurred())
			// CodeRabbit #2851: the spec deliberately triggers a failed
			// batch (the 503 attempt) — Close must disclose that transient
			// failure class even though the event itself was later written.
			defer func() {
				closeErr := store.Close()
				ExpectWithOffset(1, closeErr).To(HaveOccurred())
				ExpectWithOffset(1, closeErr.Error()).To(ContainSubstring("failed batches"))
			}()

			mockClient.SetCustomError(audit.NewHTTPError(503, "temporarily unavailable"))
			for i := 0; i < 5; i++ {
				Expect(store.StoreAudit(ctx, createTestEvent())).To(Succeed())
			}

			// CodeRabbit #2851: wait for a completed FAILED attempt while the
			// outage is still active, so the spec proves retention-and-recovery
			// instead of racing past the failure to an immediate success.
			Eventually(func() int { return mockClient.FailureCount() }, "5s").Should(BeNumerically(">=", 1),
				"the batch-full flush must fail at least once before recovery")

			// Recover DataStorage, then force a flush of the retained batch.
			mockClient.SetCustomError(nil)
			Expect(store.Flush(ctx)).To(Succeed())
			Expect(mockClient.TotalEventsWritten()).To(Equal(5))

			concrete := store.(*audit.BufferedAuditStore)
			Expect(concrete.QuarantinedCount()).To(Equal(int64(0)))
		})
	})

	Describe("AC4 (regression pin): sequential StoreAudit -> Flush durability", func() {
		// UT-AU-2844-006: PIN, not a RED test. The explicit-flush drain
		// (store.go handleExplicitFlush) guarantees the just-enqueued event
		// is written before Flush returns. Guards the drain against
		// regressions from the #2844 changes (#2844 correction note).
		It("UT-AU-2844-006 (AC4 pin): proves a sequentially stored event is durably written by Flush", func() {
			store, err := audit.NewBufferedStore(mockClient, durabilityConfig(100, 10, time.Second), "test-service", logger.logr)
			Expect(err).ToNot(HaveOccurred())
			// CodeRabbit #2851: no-loss spec — a clean shutdown is part of the contract.
			defer func() { ExpectWithOffset(1, store.Close()).To(Succeed()) }()

			Expect(store.StoreAudit(ctx, createTestEvent())).To(Succeed())
			Expect(store.Flush(ctx)).To(Succeed())

			Expect(mockClient.TotalEventsWritten()).To(Equal(1))
			Expect(mockClient.BatchCount()).To(Equal(1))
		})
		// UT-AU-2844-022 (round-3 review finding 1): a 409 from the batch
		// endpoint is a GENUINE id-key conflict (DD-AUDIT-010: event id
		// already bound to different logical content) and the server rolls
		// back the whole chunk transaction. It must NOT be counted as
		// written — bisection isolates the conflicting events into
		// quarantine and Close discloses the accepted loss (FedRAMP AU-9:
		// no silent, counter-certified loss).
		It("UT-AU-2844-022: quarantines a 409 id-key conflict via bisection and discloses it at Close", func() {
			mockClient.SetCustomError(audit.NewHTTPError(409, "audit event id conflict: already bound to a different logical event"))
			store, err := audit.NewBufferedStore(mockClient, durabilityConfig(100, 5, time.Second), "test-service", logger.logr)
			Expect(err).ToNot(HaveOccurred())
			// CodeRabbit #2851 (4929851023): failure-safe cleanup registered
			// immediately after construction — if a mid-spec assertion fails, the
			// writer still gets an exit path. Close is idempotent (a no-op after
			// the body's own Close); a REAL close here must disclose the
			// quarantined accepted-loss, so we assert on any non-nil result.
			DeferCleanup(func() {
				if closeErr := store.Close(); closeErr != nil {
					expectCloseDiscloses(closeErr, "quarantined")
				}
			})

			concrete := store.(*audit.BufferedAuditStore)

			for i := 0; i < 5; i++ {
				Expect(store.StoreAudit(ctx, createTestEvent())).To(Succeed())
			}

			// Every conflicting event is quarantined (observable), none
			// counted as written.
			Eventually(func() int64 { return concrete.QuarantinedCount() }, "5s").Should(Equal(int64(5)))
			Expect(mockClient.TotalEventsWritten()).To(Equal(0))

			// Close discloses the accepted loss instead of certifying it as
			// a clean shutdown — as a COMPLETED close, never a shutdown
			// timeout (round-8 plan A12, CodeRabbit #2851, 4938047180).
			expectCloseDiscloses(store.Close(), "quarantined events")
		})
	})

	Describe("Secondary modes (#2844 §4)", func() {
		// UT-AU-2844-007 (spurious Flush error) is pinned deterministically at
		// the waitFlushResult seam in store_internal_2844_test.go: the
		// both-ready race (delivered result vs cancelled ctx) is not
		// reachable through the public API without scheduler luck.

		// UT-AU-2844-008: a Flush pending while Close() proceeds must return
		// promptly (bounded), not park forever on a result the exiting
		// writer will never send. CodeRabbit #2851 (4923531872): the spec
		// must PROVE the flush request is queued before Close runs — a
		// second short-ctx Flush retried inside Eventually until it returns
		// "flush cancelled" proves the channel (cap 1) is full; that error is
		// only reachable at the submission select.
		It("UT-AU-2844-008: returns promptly when the store closes during a pending flush", func() {
			gated := newGatedDSClient()
			store, err := audit.NewBufferedStore(gated, durabilityConfig(100, 5, time.Second), "test-service", logger.logr)
			Expect(err).ToNot(HaveOccurred())
			// CodeRabbit #2851 (4929851013): ONE failure-safe cleanup, registered
			// immediately after construction, that releases the gate BEFORE
			// closing — two separate defers would run in LIFO order and park
			// Close on the gated writer for its 30s timeout if the probe
			// assertion failed. Close result is checked per-path via the
			// atomic flag (4932130369): this is a NO-LOSS spec — a FIRST
			// close on the failed-spec path must Succeed (buffer drained,
			// nothing retained); a no-op close after the body's checked
			// Close allows nil. The flag is atomic because the body sets it
			// from a non-Ginkgo goroutine (-race clean).
			bodyClosed := &atomic.Bool{}
			closeStarted := make(chan struct{})
			closeDone := make(chan error, 1)
			defer func() {
				gated.unblock()
				select {
				case <-closeStarted:
					// CodeRabbit #2851 (4933298065): the body already
					// launched Close — await ITS result instead of issuing
					// a racing second Close (the second call's CAS-no-op can
					// return before the first completes, so checking it
					// would verify nothing). If the body already received
					// and checked the result, bodyClosed is set and there is
					// nothing to do.
					if bodyClosed.Load() {
						return
					}
					// Failed-spec path: await the already-started close so
					// the store never outlives the spec, and CHECK its
					// result (CodeRabbit #2851, 4934746359): UT-008 is a
					// no-loss spec — the mock client is healthy and every
					// buffered event drains, so the first close must
					// Succeed no matter how far the spec got.
					var closeErr error
					EventuallyWithOffset(1, closeDone, "35s").Should(Receive(&closeErr),
						"cleanup must await the body's already-started Close")
					ExpectWithOffset(1, closeErr).To(Succeed(),
						"UT-008 is a no-loss spec: the awaited close must succeed")
				default:
					// The body never launched Close — the cleanup performs
					// the (first) close itself. UT-008 is a no-loss spec:
					// a first close on the failed-spec path must Succeed.
					ExpectWithOffset(1, store.Close()).To(Succeed(),
						"UT-008 is a no-loss spec: the cleanup-time first close must succeed")
				}
			}()

			// Batch fills (5) -> writer gated inside StoreBatch.
			for i := 0; i < 5; i++ {
				Expect(store.StoreAudit(ctx, createTestEvent())).To(Succeed())
			}
			Eventually(gated.entered, "5s").Should(Receive(),
				"the writer must provably be inside the gated write")

			flushCtx, flushCancel := context.WithTimeout(ctx, 30*time.Second)
			defer flushCancel()
			flushErr := make(chan error, 1)
			go func() { flushErr <- store.Flush(flushCtx) }()

			// Prove the first flush request is QUEUED: while the writer is
			// gated, flushChan (cap 1) holds it, so a second short-ctx Flush
			// must block at submission and return "flush cancelled". A
			// failed probe consumes nothing — retry inside Eventually with a
			// FRESH timeout each time (a pre-cancelled ctx would race the
			// send randomly and make the proof unsound).
			Eventually(func() string {
				probeCtx, probeCancel := context.WithTimeout(ctx, 100*time.Millisecond)
				defer probeCancel()
				err := store.Flush(probeCtx)
				if err == nil {
					return ""
				}
				return err.Error()
			}, "5s", "50ms").Should(ContainSubstring("flush cancelled"),
				"only a full flushChan yields the submission-cancellation error — proving the first request is queued")

			// Close concurrently with the writer gated: cleanup unblocks the
			// writer, the buffer-closed branch runs, and the pending Flush
			// must resolve promptly (not wait for its 30s context).
			// CodeRabbit #2851 (4933247532): bodyClosed is stored only AFTER
			// the Close result is RECEIVED AND CHECKED on the Ginkgo
			// goroutine — never set pre-Close in the spawned goroutine
			// (that both raced the cleanup's read and could let a paused
			// goroutine fool the cleanup into skipping while the store was
			// still running).
			go func() {
				defer GinkgoRecover()
				close(closeStarted)
				gated.unblock() // let the in-flight write complete so Close is clean
				closeDone <- store.Close()
			}()
			<-closeStarted

			var flushResult error
			Eventually(flushErr, "5s").Should(Receive(&flushResult), "pending flush must not park forever when the store closes")

			// The spec's own shutdown contract: wait for the body's Close
			// result (never a cleanup no-op) — a no-loss spec, Close must
			// Succeed. The flag is set only on the Ginkgo goroutine, after
			// the result is checked — the cleanup can never observe a
			// "closed" state that hasn't been verified (-race clean).
			var closeErr error
			Eventually(closeDone, "35s").Should(Receive(&closeErr),
				"the body's Close must complete before the spec ends")
			// Set the flag IMMEDIATELY after receiving — before the Succeed
			// check — so a cleanup triggered by THIS assertion failing never
			// re-awaits an already-consumed channel result.
			bodyClosed.Store(true)
			Expect(closeErr).To(Succeed())
		})
	})
})

// sentinelFlushingFakeStore is a minimal AuditStore double whose Flush always
// returns a sentinel-wrapped error — standing in for a wrapping/decorating
// store implementation that surfaces the sentinel without exposing a
// membership-checkable quarantine (UT-AU-2844-032, round-9 finding 1).
type sentinelFlushingFakeStore struct{}

// expectCloseDiscloses asserts that a Close/Flush error discloses the
// named loss class AND is not the shutdown TIMEOUT error, which also
// embeds the same words as counters ("dropped=N failed_batches=N
// quarantined=N") — a timeout must never satisfy a loss-disclosure
// assertion (CodeRabbit #2851, 4934935981).
func expectCloseDiscloses(err error, class string) {
	ExpectWithOffset(1, err).To(HaveOccurred(),
		"the close result must carry a loss disclosure")
	ExpectWithOffset(1, err.Error()).To(ContainSubstring(class),
		"the close result must disclose the "+class+" loss class")
	ExpectWithOffset(1, err.Error()).ToNot(ContainSubstring("timeout waiting"),
		"a shutdown timeout must not pass as the "+class+" loss disclosure")
}

// blockingAdmissionLogSink is a logr.LogSink whose Info/Error call PARKS
// FOREVER (until release) on the admission shutdown-abort log line —
// simulating a stalled logger (CodeRabbit #2851, comment 4933844705).
// Everything else passes through so the store's own Close logging is
// unaffected. UT-039 proves that log call runs OUTSIDE the buffer
// read-lock: if it were inside, Close's seal would deadlock on
// bufferMu.Lock and the spec would time out.
//
// CodeRabbit #2851 (comment 4935323309): `parked` is closed (once) the
// moment a log call REACHES the gate — the spec awaits it to PROVE the
// abort log call actually happened (AdmissionsWaiting()==0 alone proves
// the select returned, not that the sink stalled; a renamed/removed log
// line would otherwise make UT-039 pass vacuously).
type blockingAdmissionLogSink struct {
	gate     chan struct{}
	parked   chan struct{}
	relOnce  sync.Once
	parkOnce sync.Once
}

func (b *blockingAdmissionLogSink) release() {
	b.relOnce.Do(func() { close(b.gate) })
}

// reachGate signals the parked channel once, then parks on the gate.
func (b *blockingAdmissionLogSink) reachGate() {
	b.parkOnce.Do(func() { close(b.parked) })
	<-b.gate
}

func (b *blockingAdmissionLogSink) Init(logr.RuntimeInfo) {}

func (b *blockingAdmissionLogSink) Enabled(int) bool { return true }

func (b *blockingAdmissionLogSink) Info(_ int, msg string, _ ...interface{}) {
	if strings.Contains(msg, "aborted by store shutdown") {
		b.reachGate()
	}
}

func (b *blockingAdmissionLogSink) Error(_ error, msg string, _ ...interface{}) {
	if strings.Contains(msg, "aborted by store shutdown") {
		b.reachGate()
	}
}

// isParked reports whether a log call has reached the gate (true once the
// parked channel is closed — poll-friendly: Gomega's Receive matcher
// treats a closed channel as a failure, so specs poll this instead).
func (b *blockingAdmissionLogSink) isParked() bool {
	select {
	case <-b.parked:
		return true
	default:
		return false
	}
}

func (b *blockingAdmissionLogSink) WithValues(...interface{}) logr.LogSink { return b }

func (b *blockingAdmissionLogSink) WithName(string) logr.LogSink { return b }

func (s *sentinelFlushingFakeStore) StoreAudit(_ context.Context, _ *ogenclient.AuditEventRequest) error {
	return nil
}

func (s *sentinelFlushingFakeStore) Flush(_ context.Context) error {
	return fmt.Errorf("flush completed with 1 %w (accepted loss)", audit.ErrQuarantinedDuringFlush)
}

func (s *sentinelFlushingFakeStore) Close() error { return nil }

// poisonAndOutageClient rejects any batch containing the poison correlation
// ID with a non-retryable 400 (quarantine path) and every other batch with a
// retryable 503 (retention path) while the outage flag is set; clearing the
// flag delegates to the inner mock (recovery). Used to pin the mixed-outcome
// flush error (round-6 review finding 4).
//
// CodeRabbit #2851 (4923531852): the outage flag is an atomic.Bool — the
// spec writes it while the writer goroutine may read it on a timer flush,
// and the race-enabled shared-packages workflow must stay clean.
type poisonAndOutageClient struct {
	inner               *MockDataStorageClient
	poisonCorrelationID string
	outage              atomic.Bool
}

func (c *poisonAndOutageClient) StoreBatch(ctx context.Context, events []*ogenclient.AuditEventRequest) error {
	if !c.outage.Load() {
		return c.inner.StoreBatch(ctx, events)
	}
	for _, e := range events {
		if e != nil && e.CorrelationID == c.poisonCorrelationID {
			return audit.NewHTTPError(400, "schema violation: poison event")
		}
	}
	return audit.NewHTTPError(503, "datastorage outage")
}

// rejectIfPoisonClient wraps a MockDataStorageClient and rejects any batch
// containing an event with the poison correlation ID, mimicking DataStorage
// schema validation (adversarial review finding 1).
type rejectIfPoisonClient struct {
	inner               *MockDataStorageClient
	poisonCorrelationID string
}

func (c *rejectIfPoisonClient) StoreBatch(ctx context.Context, events []*ogenclient.AuditEventRequest) error {
	for _, e := range events {
		if e != nil && e.CorrelationID == c.poisonCorrelationID {
			return audit.NewHTTPError(400, "schema violation: poison event")
		}
	}
	return c.inner.StoreBatch(ctx, events)
}

// gatedDSClient occupies the background writer deterministically
// (CodeRabbit #2851, 4923531877/4922874541): StoreBatch signals entry and
// blocks on release (or the cleanup-done channel, or ctx) before delegating —
// no sleep-based timing dependence. Specs register unblock via DeferCleanup
// AFTER the store-closing cleanup (LIFO: unblock runs before Close) so a
// failed mid-spec assertion can never park Close on a gated writer.
//
// The inner client is the DataStorageClient interface so specs can gate any
// mock (CodeRabbit #2851, comment 4923531843: the gate makes the explicit
// Flush provably own the writer — releaseWriter() is ONE-SHOT, so bisection's
// subsequent probe attempts pass freely and can never deadlock on the gate).
type gatedDSClient struct {
	inner    audit.DataStorageClient
	entered  chan struct{}
	release  chan struct{}
	done     chan struct{}
	relOnce  sync.Once
	doneOnce sync.Once
}

func newGatedDSClient() *gatedDSClient {
	return &gatedDSClient{
		inner:   NewMockDataStorageClient(),
		entered: make(chan struct{}, 1),
		release: make(chan struct{}),
		done:    make(chan struct{}),
	}
}

// newGatedClient wraps ANY DataStorageClient mock (e.g. poisonAndOutageClient)
// in the deterministic writer gate.
func newGatedClient(inner audit.DataStorageClient) *gatedDSClient {
	return &gatedDSClient{
		inner:   inner,
		entered: make(chan struct{}, 1),
		release: make(chan struct{}),
		done:    make(chan struct{}),
	}
}

func (g *gatedDSClient) StoreBatch(ctx context.Context, events []*ogenclient.AuditEventRequest) error {
	select {
	case g.entered <- struct{}{}:
	default:
	}
	select {
	case <-g.release:
	case <-g.done:
	case <-ctx.Done():
		return ctx.Err()
	}
	return g.inner.StoreBatch(ctx, events)
}

func (g *gatedDSClient) releaseWriter() { g.relOnce.Do(func() { close(g.release) }) }
func (g *gatedDSClient) unblock()       { g.doneOnce.Do(func() { close(g.done) }) }

// errorCaptureLogger bundles an errorCaptureSink (defined in store_test.go)
// with its logr.Logger and exposes substring matching over captured errors.
type errorCaptureLogger struct {
	sink *errorCaptureSink
	logr logr.Logger
}

func newErrorCaptureLogger() *errorCaptureLogger {
	sink := &errorCaptureSink{}
	l := logr.New(sink)
	return &errorCaptureLogger{sink: sink, logr: l}
}

func (l *errorCaptureLogger) hasError(substr string) bool {
	return l.sink.hasErrorContaining(substr)
}
