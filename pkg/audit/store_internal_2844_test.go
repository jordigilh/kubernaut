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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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
	// UT-AU-2844-029: a non-BufferedAuditStore cannot be membership-checked,
	// so BOTH sentinel-carrying shapes (pure disclosure and the mixed
	// retained-write failure) must keep the sentinel reachable — never be
	// blind-certified (fail-open) or stripped to a plain retryable error.
	// The concrete test in store_durability_2844_test.go covers the pure
	// sentinel shape through the public API; this pins the mixed shape at
	// the classifyFlushError seam.
	It("UT-AU-2844-029: keeps the sentinel for a mixed error from a non-buffered store", func() {
		event := &ogenclient.AuditEventRequest{}
		cause := fmt.Errorf("audit batch write failed after 1 attempts: %w", NewHTTPError(503, "outage"))
		mixed := &retainedWriteFailureError{cause: cause, quarantined: 2}

		foreign := &fakeFlushingStore{flushErr: mixed}

		err := classifyFlushError(foreign, event, mixed)
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, ErrQuarantinedDuringFlush)).To(BeTrue(),
			"fail closed: the sentinel survives so a wrapping store's own-quarantine cannot be misclassified as retryable")
		Expect(errors.Is(err, cause)).To(BeTrue(),
			"the retryable cause also stays reachable for diagnosis")
	})

	It("UT-AU-2844-030: fails closed for a pure sentinel error from a non-buffered store", func() {
		event := &ogenclient.AuditEventRequest{}
		pure := fmt.Errorf("flush completed with 1 %w (accepted loss)", ErrQuarantinedDuringFlush)

		foreign := &fakeFlushingStore{flushErr: pure}

		err := classifyFlushError(foreign, event, pure)
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, ErrQuarantinedDuringFlush)).To(BeTrue(),
			"never certify a foreign store's sentinel disclosure blindly")
	})
})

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
			_ = store.Close()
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
})

// noopDSClient is a minimal DataStorageClient double for internal seam
// specs that never reach the write path.
type noopDSClient struct{}

func (noopDSClient) StoreBatch(_ context.Context, _ []*ogenclient.AuditEventRequest) error {
	return nil
}

// fakeFlushingStore is a minimal AuditStore double for classifyFlushError
// seam tests: StoreAudit succeeds, Flush returns a preset error, and it is
// deliberately NOT a *BufferedAuditStore.
type fakeFlushingStore struct {
	flushErr error
}

func (s *fakeFlushingStore) StoreAudit(_ context.Context, _ *ogenclient.AuditEventRequest) error {
	return nil
}

func (s *fakeFlushingStore) Flush(_ context.Context) error { return s.flushErr }

func (s *fakeFlushingStore) Close() error { return nil }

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

		// CodeRabbit #2851 (4923531864): Close must disclose the accepted loss.
		Expect(store.Close()).To(MatchError(ContainSubstring("quarantined")))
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

		// CodeRabbit #2851 (4923531864): Close must disclose the accepted loss.
		Expect(store.Close()).To(MatchError(ContainSubstring("quarantined")))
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
