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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"sigs.k8s.io/yaml"

	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
)

// Issue #2844 §4 (scoped in per pre-review amendment 3): the
// Flush-vs-Close drain race. When Close() closes s.buffer while an explicit
// flush is being served, the drain must observe the closed channel (ok=false)
// and stop. Without the ok-check the loop receives nil events forever — a
// hot spin with unbounded memory growth that wedges the writer goroutine.
//
// BR-AUDIT-005, FedRAMP AU-9 (no silent loss / no wedged audit lane).
// NOTE: no separate Test/RunSpecs bootstrap here — this file lives in
// package `audit` but registers into the same Ginkgo suite as
// audit_suite_test.go (package audit_test); both compile into one test
// binary and Ginkgo's global suite is shared.

type nilDSClient struct{}

func (nilDSClient) StoreBatch(_ context.Context, _ []*ogenclient.AuditEventRequest) error {
	return nil
}

var _ = Describe("drainBuffer vs closed buffer (Issue #2844)", func() {
	// UT-AU-2844-009: draining a closed buffer channel must terminate
	// immediately without appending nil events, instead of hot-spinning.
	It("UT-AU-2844-009: stops draining once the buffer channel is closed", func() {
		iface, err := NewBufferedStore(nilDSClient{}, Config{
			BufferSize:    10,
			BatchSize:     10,
			FlushInterval: 10 * time.Second,
			MaxRetries:    1,
		}, "test-service", logr.Discard())
		Expect(err).ToNot(HaveOccurred())
		store := iface.(*BufferedAuditStore)

		// Simulate Close()'s first step: the buffer channel is closed while
		// a drain is in progress.
		close(store.buffer)

		state := &auditWriterLoopState{
			batch:         make([]*ogenclient.AuditEventRequest, 0, 4),
			lastFlushTime: time.Now(),
		}

		done := make(chan struct{})
		go func() {
			defer close(done)
			store.drainBuffer(state)
		}()

		select {
		case <-done:
			// Drain terminated: no nil events appended, no spin.
			Expect(state.batch).To(BeEmpty())
		case <-time.After(2 * time.Second):
			Fail("drain never terminated: hot-spinning on the closed buffer channel")
		}

		// Clean up the store lifecycle without re-closing s.buffer (the
		// test closed it directly above): release the store-scoped context.
		defer store.ctxCancel()

		// The background writer exits on its own via the closed buffer.
		writerDone := make(chan struct{})
		go func() {
			store.wg.Wait()
			close(writerDone)
		}()
		select {
		case <-writerDone:
		case <-time.After(2 * time.Second):
			Fail("background writer did not exit after buffer close")
		}
	})
})

var _ = Describe("waitFlushResult prefer-done semantics (Issue #2844 §4, adversarial review finding 7)", func() {
	// UT-AU-2844-007 (spurious Flush error fix): a flush result already
	// delivered by the writer must win over a ctx that was cancelled after
	// the write durably completed. The both-ready race between done and
	// ctx.Done is not deterministically reachable through the public Flush
	// API, so the preference is pinned at the waitFlushResult seam.
	//
	// BR-AUDIT-005, ADR-032: WFE's storeMandatoryAudit re-emits on flush
	// errors, so a fabricated error for a durable write would double-emit.
	var store *BufferedAuditStore

	newStore := func() {
		iface, err := NewBufferedStore(nilDSClient{}, Config{
			BufferSize:    10,
			BatchSize:     10,
			FlushInterval: 10 * time.Second,
			MaxRetries:    1,
		}, "test-service", logr.Discard())
		Expect(err).ToNot(HaveOccurred())
		store = iface.(*BufferedAuditStore)
	}

	AfterEach(func() {
		if store != nil {
			// CodeRabbit #2851 (4922874549): never discard the shutdown
			// result — these specs lose no events, so Close must succeed.
			Expect(store.Close()).To(Succeed(),
				"no-loss spec: a clean shutdown is part of the contract")
			store = nil
		}
	})

	It("UT-AU-2844-007a: returns a delivered success despite an already-cancelled context", func() {
		newStore()
		cancellable, cancel := context.WithCancel(context.Background())
		cancel()

		done := make(chan error, 1)
		done <- nil // write durably completed and the writer delivered the result

		Expect(store.waitFlushResult(done, cancellable)).To(Succeed(),
			"a cancelled context must not fabricate an error for a durable write")
	})

	It("UT-AU-2844-007b: returns a delivered flush error despite an already-cancelled context", func() {
		newStore()
		cancellable, cancel := context.WithCancel(context.Background())
		cancel()

		done := make(chan error, 1)
		done <- fmt.Errorf("write failed after retries")

		err := store.waitFlushResult(done, cancellable)
		Expect(err).To(MatchError(ContainSubstring("flush failed: write failed after retries")),
			"a genuine flush error must still surface, not be masked by cancellation")
	})

	It("UT-AU-2844-007c: returns the ctx error when no result was delivered before cancellation", func() {
		newStore()
		cancellable, cancel := context.WithCancel(context.Background())
		cancel()

		done := make(chan error, 1) // empty: the writer never delivered a result

		err := store.waitFlushResult(done, cancellable)
		Expect(err).To(MatchError(context.Canceled),
			"a cancellation before completion must surface as a flush timeout")
	})
})

var _ = Describe("classifyFlushError fail-closed branches (Issue #2844, round-9 finding 1)", func() {
	// UT-AU-2844-029: a store with no reachable registry cannot be
	// membership-checked, so BOTH sentinel-carrying shapes (pure disclosure
	// and the mixed retained-write failure) must keep the sentinel reachable —
	// never be blind-certified (fail-open) or stripped to a plain retryable
	// error. The concrete test in store_durability_2844_test.go covers the
	// pure sentinel shape through the public API; this pins the mixed shape
	// at the classifyFlushError seam.
	It("UT-AU-2844-029: keeps the sentinel for a mixed error with no reachable registry", func() {
		event := &ogenclient.AuditEventRequest{}
		cause := fmt.Errorf("audit batch write failed after 1 attempts: %w", NewHTTPError(503, "outage"))
		mixed := &retainedWriteFailureError{cause: cause, quarantined: 2}

		err := classifyFlushError(nil, event, mixed)
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, ErrQuarantinedDuringFlush)).To(BeTrue(),
			"fail closed: the sentinel survives so a wrapping store's own-quarantine cannot be misclassified as retryable")
		Expect(errors.Is(err, cause)).To(BeTrue(),
			"the retryable cause also stays reachable for diagnosis")
	})

	It("UT-AU-2844-030: fails closed for a pure sentinel error with no reachable registry", func() {
		event := &ogenclient.AuditEventRequest{}
		pure := fmt.Errorf("flush completed with 1 %w (accepted loss)", ErrQuarantinedDuringFlush)

		err := classifyFlushError(nil, event, pure)
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, ErrQuarantinedDuringFlush)).To(BeTrue(),
			"never certify a foreign store's sentinel disclosure blindly")
	})
})

// expectCloseDisclosesInternal is the package-internal twin of the
// audit_test helper expectCloseDiscloses (round-8 plan T7/A4, CodeRabbit
// #2851, 4938047180): the close result must carry the named loss class
// AND must not be the shutdown TIMEOUT error, which also embeds the same
// words as counters ("dropped=N failed_batches=N quarantined=N") — a
// timeout must never satisfy a loss-disclosure assertion.
func expectCloseDisclosesInternal(err error, class string) {
	ExpectWithOffset(1, err).To(HaveOccurred(),
		"the close result must carry a loss disclosure")
	ExpectWithOffset(1, err.Error()).To(ContainSubstring(class),
		"the close result must disclose the "+class+" loss class")
	ExpectWithOffset(1, err.Error()).ToNot(ContainSubstring("timeout waiting"),
		"a shutdown timeout must not pass as the "+class+" loss disclosure")
}

var _ = Describe("classifyFlushError deferred-outcome branches (CodeRabbit #2851, 4935323317)", func() {
	// UT-AU-2844-048: the plain-error branch is PINNED to return a plain
	// retryable error AS-IS when THIS event's registry outcome is DEFERRED
	// — pending, never reclassified into either sentinel (round-7 plan
	// point 4). Also pins the deferred-outcome resolution inside the
	// retainedWriteFailureError branch (point 2) at the internal seam.
	newDeferredEventStore := func() (*BufferedAuditStore, *ogenclient.AuditEventRequest) {
		storeIface, err := NewBufferedStore(noopDSClient{}, Config{
			BufferSize: 10, BatchSize: 2, FlushInterval: 60 * time.Second, MaxRetries: 1,
		}, "test-service", logr.Discard())
		Expect(err).ToNot(HaveOccurred())
		store := storeIface.(*BufferedAuditStore)
		event := &ogenclient.AuditEventRequest{CorrelationID: "ut-048"}
		store.beginVerification(event)
		store.markVerificationDeferred([]*ogenclient.AuditEventRequest{event})
		DeferCleanup(func() {
			store.endVerification(event)
			// Round-8 plan T6 (CodeRabbit #2851, 4938047170): stop discarding
			// the shutdown result — the fixture never enqueues an event, so a
			// clean close is provable and a shutdown failure must fail the spec.
			ExpectWithOffset(1, store.Close()).To(Succeed())
		})
		return store, event
	}

	It("UT-AU-2844-048a: returns a plain retryable error as-is for a deferred outcome", func() {
		store, event := newDeferredEventStore()
		plain := fmt.Errorf("audit batch write failed after 1 attempts: %w", NewHTTPError(503, "outage"))

		got := classifyFlushError(store, event, plain)
		Expect(got).To(MatchError(plain),
			"point 4 pin: a deferred outcome under a plain retryable error stays pending — the error is returned as-is")
		Expect(errors.Is(got, ErrDeferredDuringFlush)).To(BeFalse(),
			"never reclassified into the deferred sentinel")
		Expect(errors.Is(got, ErrQuarantinedDuringFlush)).To(BeFalse(),
			"never reclassified into the accepted-loss sentinel")
	})

	It("UT-AU-2844-048b: resolves the deferred outcome inside the retained-mixed branch", func() {
		store, event := newDeferredEventStore()
		cause := fmt.Errorf("audit batch write failed after 1 attempts: %w", NewHTTPError(503, "outage"))
		mixed := &retainedWriteFailureError{cause: cause, quarantined: 1}

		got := classifyFlushError(store, event, mixed)
		Expect(errors.Is(got, ErrDeferredDuringFlush)).To(BeTrue(),
			"point 2: a deferred event under a retained-mixed failure is reported recoverable-pending")
		Expect(errors.Is(got, ErrQuarantinedDuringFlush)).To(BeFalse(),
			"point 2: pending, never accepted loss")
	})

	// UT-AU-2861-010 (round-7 review BLOCKER): a PLAIN StoreAudit admitted
	// while a verification is active must never insert a registry entry —
	// the map-zero-value (verificationInFlight) must not satisfy
	// markVerificationAdmitted's guard. Untracked insertions would pin
	// event payloads in the registry for the store's lifetime.
	It("UT-AU-2861-010: a plain admission concurrent with an active verification inserts no registry entry", func() {
		storeIface, err := NewBufferedStore(noopDSClient{}, Config{
			// BatchSize 10: with a batch size equal to the admitted events,
			// a batch-full write could mark the tracked event written before
			// the assertion runs (CodeRabbit #2862: do not require the
			// asynchronous outcome to remain admitted). No batch-full flush
			// and a 60s tick keep the outcome deterministically admitted.
			BufferSize: 10, BatchSize: 10, FlushInterval: 60 * time.Second, MaxRetries: 1,
		}, "test-service", logr.Discard())
		Expect(err).ToNot(HaveOccurred())
		store := storeIface.(*BufferedAuditStore)
		DeferCleanup(func() { Expect(store.Close()).To(Succeed()) })

		tracked := internalVerifiedEvent("ut-2861-010-tracked")
		store.beginVerification(tracked)
		DeferCleanup(func() { store.endVerification(tracked) })
		Expect(store.StoreAudit(context.Background(), tracked)).To(Succeed(),
			"the tracked pointer is admitted through the real StoreAudit path")

		// A plain, untracked admission while the verification above is
		// active (verificationActive >= 1 — the fast path does not skip).
		untracked := internalVerifiedEvent("ut-2861-010-plain")
		Expect(store.StoreAudit(context.Background(), untracked)).To(Succeed())

		store.verificationMu.Lock()
		_, plainTracked := store.verification[untracked]
		outcome, trackedOk := store.verification[tracked]
		store.verificationMu.Unlock()
		Expect(plainTracked).To(BeFalse(),
			"an untracked pointer must never gain a registry entry from markVerificationAdmitted")
		Expect(trackedOk).To(BeTrue(),
			"the tracked pointer was admitted by the same StoreAudit path")
		Expect(outcome).To(Equal(verificationAdmitted),
			"a tracked pointer transitions in-flight to admitted on successful admission")
	})

	// UT-AU-2861-011 (CodeRabbit #2862 architecture finding): an
	// ADMITTED-but-unresolved outcome (retained in memory) under a pure
	// quarantine sentinel about FOREIGN events must NOT be certified (nil
	// would persist a durable-write verdict for a pending write) and must
	// NOT carry the quarantine sentinel (a retained event is
	// recoverable-pending, never accepted loss) — a plain pending error
	// keeps the caller's retry semantics.
	It("UT-AU-2861-011: refuses to certify a retained event under a foreign quarantine disclosure", func() {
		storeIface, err := NewBufferedStore(noopDSClient{}, Config{
			BufferSize: 10, BatchSize: 2, FlushInterval: 60 * time.Second, MaxRetries: 1,
		}, "test-service", logr.Discard())
		Expect(err).ToNot(HaveOccurred())
		store := storeIface.(*BufferedAuditStore)
		DeferCleanup(func() { Expect(store.Close()).To(Succeed()) })

		event := internalVerifiedEvent("ut-2861-011")
		store.beginVerification(event)
		DeferCleanup(func() { store.endVerification(event) })
		store.markVerificationAdmitted(event)

		pure := fmt.Errorf("flush completed with 1 %w (accepted loss)", ErrQuarantinedDuringFlush)
		got := classifyFlushError(store, event, pure)
		Expect(got).To(HaveOccurred(),
			"an admitted-but-unresolved (retained) event is never certified under a foreign disclosure")
		Expect(errors.Is(got, ErrQuarantinedDuringFlush)).To(BeFalse(),
			"pending, never escalated to terminal accepted loss")
		Expect(errors.Is(got, ErrDeferredDuringFlush)).To(BeFalse())
	})
})

// parkGateClient parks every StoreBatch call on its release channel and
// signals the first entry (round-8 plan probes 1-3, CodeRabbit #2851,
// 4938047193/4938047201/4938047208).
type parkGateClient struct {
	release     chan struct{}
	entered     chan struct{}
	enteredOnce sync.Once
}

func (c *parkGateClient) StoreBatch(_ context.Context, _ []*ogenclient.AuditEventRequest) error {
	c.enteredOnce.Do(func() { close(c.entered) })
	<-c.release
	return nil
}

// orderRecordingClient records each StoreBatch's correlation ids in order
// (probe 3: the shutdown batch write must start before the final deferred
// sweep) and applies size-cap semantics.
type orderRecordingClient struct {
	mu       sync.Mutex
	order    []string
	capBytes int64
}

func (c *orderRecordingClient) StoreBatch(_ context.Context, events []*ogenclient.AuditEventRequest) error {
	c.mu.Lock()
	for _, e := range events {
		if e != nil {
			c.order = append(c.order, e.CorrelationID)
		}
	}
	c.mu.Unlock()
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
	if total > c.capBytes {
		return NewHTTPError(413, "request entity too large")
	}
	return nil
}

func (c *orderRecordingClient) snapshot() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, len(c.order))
	copy(out, c.order)
	return out
}

var _ = Describe("Round-8 plan probes: shutdown-timeout release, coherent snapshot, shutdown ordering", func() {
	ctx := context.Background()

	// UT-AU-2844-058 (round-8 plan P1 probe, CodeRabbit #2851,
	// 4938047193): a Flush caller parked on a writer that Close's drain
	// timeout abandoned is RELEASED by the shutdown-timeout signal with an
	// outcome-unknown error — both the queued caller (closed-store wait)
	// and the caller parked trying to submit. The signal is fired
	// directly at the seam (Close's timeout branch closes it after the
	// 30s budget; the spec does not wait that out).
	It("UT-AU-2844-058: the shutdown-timeout signal releases parked flush callers promptly", func() {
		client := &parkGateClient{release: make(chan struct{}), entered: make(chan struct{})}
		iface, err := NewBufferedStore(client, Config{
			BufferSize: 10, BatchSize: 10, FlushInterval: 50 * time.Millisecond, MaxRetries: 1,
		}, "test-service", logr.Discard())
		Expect(err).ToNot(HaveOccurred())
		store := iface.(*BufferedAuditStore)

		// Park the writer on a tick write of a buffered event.
		Expect(store.StoreAudit(ctx, internalVerifiedEvent("058-tick"))).To(Succeed())
		<-client.entered

		// Caller A: flush request queued behind the parked writer — it
		// ends up in the closed-store wait once Close seals. A's queueing
		// is OBSERVED via the flush channel length before Close starts, so
		// A deterministically passes the closed check pre-seal.
		flushA := make(chan error, 1)
		go func() { flushA <- store.Flush(ctx) }()
		Eventually(func() int { return len(store.flushChan) }, "5s", "50ms").Should(Equal(1),
			"caller A's flush request is queued behind the parked writer")

		// Start Close: the seal (shutdownCh, buffer, closedCh) completes
		// immediately; the drain waits on the gated writer.
		closeDone := make(chan error, 1)
		go func() { closeDone <- store.Close() }()
		Eventually(func() bool {
			select {
			case <-store.closedCh:
				return true
			default:
				return false
			}
		}, "5s", "10ms").Should(BeTrue(), "Close sealed the store")

		// Fire the shutdown-timeout seam.
		close(store.shutdownTimeoutCh)

		// The queued caller returns the outcome-unknown error PROMPTLY —
		// the writer is still gated, so the signal is its only release
		// (CodeRabbit #2851, 4938047193: the released caller must not wait
		// for a writer that will not come back).
		Eventually(flushA, "2s").Should(Receive(MatchError(
			ContainSubstring("store shutdown timed out; write outcome unknown"))),
			"the queued caller is released by the shutdown-timeout signal")

		// A caller arriving AFTER the seal fails fast at the closed check
		// — the timeout signal exists for callers parked BEFORE it.
		Expect(store.Flush(ctx)).To(MatchError(ContainSubstring("audit store is closed")))

		// Release the gate so Close's drain completes via the done path —
		// its 30s timeout branch must NOT fire (it would close the
		// already-closed signal channel).
		close(client.release)
		Eventually(closeDone, "10s").Should(Receive(Succeed()))
	})

	// UT-AU-2844-059 (round-8 plan P2/A10 probe, CodeRabbit #2851,
	// 4938047201): the pending-deferred snapshot is COHERENT while a
	// worker sweep is mid-attempt — the in-place attempt does not hide
	// the head from the count (a pop-first sweep would).
	It("UT-AU-2844-059: the pending snapshot stays coherent during a parked sweep attempt", func() {
		client := &parkGateClient{release: make(chan struct{}), entered: make(chan struct{})}
		iface, err := NewBufferedStore(client, Config{
			BufferSize: 10, BatchSize: 10, FlushInterval: 60 * time.Second, MaxRetries: 1,
		}, "test-service", logr.Discard())
		Expect(err).ToNot(HaveOccurred())
		store := iface.(*BufferedAuditStore)

		// White-box fill (internal seam, mirroring UT-048's direct registry
		// use): 3 lane members + 2 overflow members.
		store.deferredMu.Lock()
		store.deferred = append(store.deferred,
			internalVerifiedEvent("059-l1"), internalVerifiedEvent("059-l2"), internalVerifiedEvent("059-l3"))
		store.deferredOverflow = append(store.deferredOverflow,
			internalVerifiedEvent("059-o1"), internalVerifiedEvent("059-o2"))
		store.deferredMu.Unlock()
		atomic.StoreInt64(&store.deferredLen, 3)
		atomic.StoreInt64(&store.deferredOverflowLen, 2)

		// Run the sweep exactly as the worker does; it parks on the first
		// attempt with the head IN PLACE.
		sweepDone := make(chan struct{})
		go func() {
			store.attemptDeferred413WithBudget(10 * time.Second)
			close(sweepDone)
		}()
		<-client.entered

		// Concurrent snapshot: exact counts, no mid-promotion hole. The
		// sweep's loop top promoted one overflow member into the lane
		// BEFORE the parked attempt (4 + 1 is the coherent state — a
		// pop-first or torn snapshot could lose the promoted event).
		lane, overflow := store.deferredPendingSnapshot()
		Expect(lane).To(Equal(4), "the parked in-place attempt does not hide the lane head")
		Expect(overflow).To(Equal(1))

		close(client.release)
		Eventually(sweepDone, "10s").Should(BeClosed())
		// One sweep: 4 attempts (3 lane writes + 1 promoted-then-written),
		// leaving exactly 1 pending.
		Eventually(func() int {
			l, o := store.deferredPendingSnapshot()
			return l + o
		}, "5s", "50ms").Should(Equal(1), "4 in-place attempts + promotion resolve 4 of the 5 events")

		// The worker's final post-writerDone sweep attempts the last
		// pending event with the released client and writes it — Close is
		// clean (P3's ordering property incidentally probed here too).
		Expect(store.Close()).To(Succeed())
	})

	// UT-AU-2844-060 (round-8 plan P3 probe, CodeRabbit #2851,
	// 4938047208): the ordinary shutdown batch gets its write attempt
	// FIRST; the final deferred sweep (worker, post-writerDone) attempts
	// afterwards.
	It("UT-AU-2844-060: the shutdown batch is written before the final deferred sweep", func() {
		big := internalVerifiedEvent("060-big")
		big.CorrelationID = strings.Repeat("b", 255)
		small := internalVerifiedEvent("060-small")
		bigJSON, err := json.Marshal(big)
		Expect(err).ToNot(HaveOccurred())
		smallJSON, err := json.Marshal(small)
		Expect(err).ToNot(HaveOccurred())
		client := &orderRecordingClient{capBytes: (int64(len(smallJSON)) + int64(len(bigJSON))) / 2}
		iface, err := NewBufferedStore(client, Config{
			BufferSize: 10, BatchSize: 10, FlushInterval: 60 * time.Second, MaxRetries: 1,
		}, "test-service", logr.Discard())
		Expect(err).ToNot(HaveOccurred())
		store := iface.(*BufferedAuditStore)

		// big defers under the cap (deterministic: BatchSize 10 keeps it
		// in the batch until the explicit flush).
		bigCorr := strings.Repeat("b", 255)
		Expect(store.StoreAudit(ctx, big)).To(Succeed())
		flushErr := store.Flush(ctx)
		Expect(flushErr).To(HaveOccurred())
		Expect(errors.Is(flushErr, ErrDeferredDuringFlush)).To(BeTrue())
		// Let the flush's post-reply kick sweep finish its bounded 4
		// attempts (all 413 → kept+rotated) before the shutdown window.
		Eventually(func() []string { return client.snapshot() }, "5s", "50ms").
			Should(HaveLen(5), "1 deferral attempt + the kick sweep's 4 bounded attempts")
		// small stays buffered for the shutdown batch.
		Expect(store.StoreAudit(ctx, small)).To(Succeed())

		Expect(store.Close()).To(HaveOccurred())
		// Recorded order: [big x5 (deferral attempt + kick sweep)], then
		// the shutdown BATCH write (small), THEN the final post-writerDone
		// sweep's 4 attempts (big x4). The batch write starting first is
		// the probe's claim (CodeRabbit #2851, 4938047208).
		snapshot := client.snapshot()
		Expect(snapshot).To(HaveLen(10))
		for i := 0; i < 5; i++ {
			Expect(snapshot[i]).To(Equal(bigCorr), "pre-shutdown records are the deferral + kick-sweep attempts")
		}
		Expect(snapshot[5]).To(Equal("060-small"), "the ordinary shutdown batch is written next")
		for i := 6; i < 10; i++ {
			Expect(snapshot[i]).To(Equal(bigCorr), "the final deferred sweep attempts AFTER the batch write")
		}
	})
})

// noopDSClient is a minimal DataStorageClient double for internal seam
// specs that never reach the write path.
type noopDSClient struct{}

func (noopDSClient) StoreBatch(_ context.Context, _ []*ogenclient.AuditEventRequest) error {
	return nil
}

var _ = Describe("Admission bound vs webhook deadline (Issue #2844 watch-item, issuecomment-7714722748)", func() {
	// UT-AU-2844-016: pins the safety claim that bounded admission backpressure
	// cannot outlive the caller-side deadline on the deadlock-sensitive
	// authwebhook lane. The apiserver applies timeoutSeconds: 10
	// (config/webhook/manifests.yaml) to every admission webhook call whose
	// handler directly calls StoreAudit; the DEFAULT admission bound (what
	// authwebhook runs with, cmd/authwebhook/main.go sets no override and
	// guards against one at construction) must stay strictly below it so the
	// webhook can always observe the rejection and respond in time (#2769
	// wedge precedent, FedRAMP AU-9).
	//
	// MaxAdmissionWaitLimit is deliberately NOT pinned against this deadline:
	// it is a global config ceiling for all callers (WFE reconcile loops and
	// EM collectors have no webhook deadline) and is bounded separately by
	// the Close()/shutdown-delay rationale in config.go. The authwebhook
	// bootstrap independently fail-fasts if its effective bound ever exceeds
	// AdmissionWebhookDeadline (adversarial review finding 4).
	It("UT-AU-2844-016: DefaultAdmissionWaitLimit stays below the admission webhook handler deadline", func() {
		Expect(DefaultAdmissionWaitLimit).To(BeNumerically(">", 0))
		Expect(DefaultAdmissionWaitLimit).To(BeNumerically("<", AdmissionWebhookDeadline),
			"admission backpressure must degrade before the apiserver's webhook timeout (%v) fires",
			AdmissionWebhookDeadline)
	})

	// UT-AU-2844-025 (round-4 review finding 4; CodeRabbit #2851 4922874552:
	// regex skipped commented/odd lines): parse the manifest YAML and check
	// EVERY webhooks[] entry across all configurations. Each entry must
	// declare an explicit timeoutSeconds EQUAL to AdmissionWebhookDeadline —
	// equality transitively implies > DefaultAdmissionWaitLimit and keeps the
	// authwebhook startup guard and the admissionAuditCtx budget premise
	// true; a bare "> 5s" check would let a 7s entry silently break both.
	It("UT-AU-2844-025: every config/webhook/manifests.yaml webhooks[] entry has timeoutSeconds == AdmissionWebhookDeadline", func() {
		data, err := os.ReadFile(filepath.Join("..", "..", "config", "webhook", "manifests.yaml"))
		Expect(err).ToNot(HaveOccurred(), "the webhook manifest must exist in the repo")

		var checked int
		for _, doc := range strings.Split(string(data), "\n---") {
			if strings.TrimSpace(doc) == "" {
				continue
			}
			var manifests struct {
				Webhooks []struct {
					Name           string `yaml:"name"`
					TimeoutSeconds *int   `yaml:"timeoutSeconds"`
				} `yaml:"webhooks"`
			}
			Expect(yaml.Unmarshal([]byte(doc), &manifests)).To(Succeed(),
				"each manifest document must parse against the webhook schema (fixture ground-truth fidelity)")
			want := int(AdmissionWebhookDeadline / time.Second)
			for _, wh := range manifests.Webhooks {
				checked++
				Expect(wh.TimeoutSeconds).ToNot(BeNil(),
					"webhook %s must declare an explicit timeoutSeconds (the API default is not pinned)", wh.Name)
				Expect(*wh.TimeoutSeconds).To(Equal(want),
					"webhook %s: a timeout other than %ds breaks the admission-bound safety pin (config.go) and the admissionAuditCtx budget premise", wh.Name, want)
			}
		}
		Expect(checked).To(BeNumerically(">=", 4),
			"all webhook configurations in the manifest must be covered by this pin")
	})
})

// rejectAllDSClient rejects every batch with a non-retryable 400, mimicking
// DataStorage schema validation (UT-AU-2844-031a).
type rejectAllDSClient struct{}

func (rejectAllDSClient) StoreBatch(_ context.Context, _ []*ogenclient.AuditEventRequest) error {
	return NewHTTPError(400, "invalid payload")
}

// rejectPoisonDSClient rejects any batch containing the poison correlation
// ID with a non-retryable 400 and records written batches (UT-AU-2844-031b).
type rejectPoisonDSClient struct {
	poisonCorrelationID string
	written             [][]*ogenclient.AuditEventRequest
}

func (c *rejectPoisonDSClient) StoreBatch(_ context.Context, events []*ogenclient.AuditEventRequest) error {
	for _, e := range events {
		if e != nil && e.CorrelationID == c.poisonCorrelationID {
			return NewHTTPError(400, "schema violation: poison event")
		}
	}
	batch := make([]*ogenclient.AuditEventRequest, len(events))
	copy(batch, events)
	c.written = append(c.written, batch)
	return nil
}

// internalVerifiedEvent builds a validation-clean event (gateway.crd.created
// with a matching EventData discriminator) for the internal seam specs.
func internalVerifiedEvent(correlationID string) *ogenclient.AuditEventRequest {
	event := NewAuditEventRequest()
	SetEventType(event, "gateway.crd.created")
	SetEventCategory(event, "gateway")
	SetEventAction(event, "created")
	SetEventOutcome(event, OutcomeSuccess)
	SetActor(event, "service", "test-service")
	SetResource(event, "TestResource", "test-123")
	SetCorrelationID(event, correlationID)
	payload := ogenclient.GatewayAuditPayload{
		EventType:   ogenclient.GatewayAuditPayloadEventTypeGatewayCrdCreated,
		SignalType:  ogenclient.GatewayAuditPayloadSignalTypeAlert,
		SignalName:  "test-alert",
		Namespace:   "default",
		Fingerprint: "test-fingerprint",
	}
	SetEventData(event, ogenclient.NewAuditEventRequestEventDataGatewayCrdCreatedAuditEventRequestEventData(payload))
	return event
}

// UT-AU-2844-031a/b (CodeRabbit #2851 4923531856): the two concurrent-flush
// verification contracts, pinned at the internal verifyOutcomeAfterFlush /
// classifyFlushError seams — driving them through the public
// StoreAuditVerified would RE-ADMIT the event and produce its own quarantine
// error, passing without exercising the composed false-nil guard.
//
// BR-AUDIT-005 / ADR-032 / SOC2 CC7.2 / FedRAMP AU-9.
var _ = Describe("StoreAuditVerified internal seams (Issue #2844, CodeRabbit #2851)", func() {
	ctx := context.Background()

	It("UT-AU-2844-031a: verifyOutcomeAfterFlush fails on a concurrent-flush quarantine despite a nil Flush", func() {
		iface, err := NewBufferedStore(rejectAllDSClient{}, Config{
			BufferSize:    100,
			BatchSize:     10,
			FlushInterval: 50 * time.Millisecond, // tick quarantines during the test
			MaxRetries:    1,
		}, "test-service", logr.Discard())
		Expect(err).ToNot(HaveOccurred())
		store := iface.(*BufferedAuditStore)

		event := internalVerifiedEvent("verified-concurrent-corr")
		store.beginVerification(event)
		defer store.endVerification(event)

		// Admit the event and let the 50ms tick quarantine it — the
		// concurrent-consumption window of round-6 finding 1.
		Expect(store.StoreAudit(ctx, event)).To(Succeed())
		Eventually(func() int64 { return store.QuarantinedCount() }, "5s").Should(Equal(int64(1)))

		// Raw Flush on the drained lane returns nil — the hole itself.
		Expect(store.Flush(ctx)).To(Succeed(),
			"raw Flush on a drained lane returns nil — the false-certification hole itself")

		// The composed guard must still refuse to certify the quarantined event.
		err = store.verifyOutcomeAfterFlush(event)
		Expect(err).To(HaveOccurred(),
			"round-6 finding 1: verification must catch an event quarantined by a concurrent flush")
		Expect(errors.Is(err, ErrQuarantinedDuringFlush)).To(BeTrue())

		// CodeRabbit #2851 (4923531864): Close must disclose the accepted
		// loss — as a COMPLETED close, never a shutdown timeout (round-8
		// plan T7, 4938047180: a timeout also contains "quarantined=").
		expectCloseDisclosesInternal(store.Close(), "quarantined")
	})

	It("UT-AU-2844-031b: classifyFlushError tolerates a foreign event's quarantine in the same flush", func() {
		poison := internalVerifiedEvent("verified-poison")
		good := internalVerifiedEvent("verified-good")
		client := &rejectPoisonDSClient{poisonCorrelationID: poison.CorrelationID}

		iface, err := NewBufferedStore(client, Config{
			BufferSize:    100,
			BatchSize:     10,
			FlushInterval: 60 * time.Second, // only the explicit Flush processes the batch
			MaxRetries:    1,
		}, "test-service", logr.Discard())
		Expect(err).ToNot(HaveOccurred())
		store := iface.(*BufferedAuditStore)

		store.beginVerification(good)
		defer store.endVerification(good)

		// Poison and good share ONE explicit flush; bisection quarantines the
		// poison and durably writes the good event in the same flush.
		Expect(store.StoreAudit(ctx, poison)).To(Succeed())
		Expect(store.StoreAudit(ctx, good)).To(Succeed())

		flushErr := store.Flush(ctx)
		Expect(flushErr).To(HaveOccurred(),
			"the flush must disclose the poison's quarantine (accepted loss)")
		Expect(errors.Is(flushErr, ErrQuarantinedDuringFlush)).To(BeTrue())

		// THIS event's verification is unaffected by the foreign loss, and its
		// registry outcome proves the durable write.
		Expect(classifyFlushError(store, good, flushErr)).To(Succeed(),
			"round-6 finding 2: a foreign event's quarantine must not fail this event's verification")
		outcome, tracked := store.verificationOutcomeOf(good)
		Expect(tracked).To(BeTrue())
		Expect(outcome).To(Equal(verificationWritten))
		Expect(client.written).To(HaveLen(1), "the good event was durably written")
		Expect(client.written[0]).To(ContainElement(good))

		// CodeRabbit #2851 (4923531864): Close must disclose the accepted
		// loss — as a COMPLETED close (round-8 plan T7).
		expectCloseDisclosesInternal(store.Close(), "quarantined")
	})
})

// UT-AU-2844-038 (CodeRabbit #2851, comment 4923531892 — the absolute
// shutdown deadline): Close()'s 30s drain budget is measured from Close()
// ENTRY, spanning BOTH the seal (shutdown signal + buffer close) and the
// drain — pre-seal work consumes the same window, so the total shutdown
// wait is bounded absolutely, not from the seal.
var _ = Describe("drainBudgetRemaining (Issue #2844, CodeRabbit #2851 4923531892)", func() {
	It("UT-AU-2844-038: returns the full budget when Close just entered", func() {
		// Single entry per assertion (review finding 2): the two bounds
		// tolerate ~1s of scheduler stall without sharing a time.Now().
		remaining := drainBudgetRemaining(time.Now())
		Expect(remaining).To(BeNumerically("<=", closeDrainBudget))
		Expect(closeDrainBudget - remaining).To(BeNumerically("<", time.Second))
	})

	It("UT-AU-2844-038: subtracts pre-seal time from the drain window", func() {
		// Close spent 5s sealing (slow admission abort path): only 25s of
		// drain budget remain — the total stays ≤30s from entry.
		remaining := drainBudgetRemaining(time.Now().Add(-5 * time.Second))
		Expect(remaining).To(BeNumerically("<=", 25*time.Second))
		Expect(25*time.Second - remaining).To(BeNumerically("<", time.Second))
	})

	It("UT-AU-2844-038: floors at zero when the budget is exhausted pre-drain", func() {
		// Sealing alone outlived the budget: the drain must time out
		// immediately, never extend past the absolute deadline.
		Expect(drainBudgetRemaining(time.Now().Add(-31 * time.Second))).To(Equal(time.Duration(0)))
	})
})

// NOTE (implementation review finding 1, deferred): UT-038 pins the
// drainBudgetRemaining helper — Close's call site (store.go) is not
// independently covered; reverting the drain select to a literal
// time.After(30 * time.Second) would NOT fail this suite. A real-time
// 30s Close integration test is impractical in CI; the helper is the
// accepted regression seam. If a second bufferMu.RLock holder ever
// appears that does not honor shutdownCh, the absolute deadline's
// seal-side bound silently breaks — the single-RLock-holder invariant
// is load-bearing and must be preserved.
