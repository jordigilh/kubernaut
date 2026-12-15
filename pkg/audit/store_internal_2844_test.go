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
	"regexp"
	"strconv"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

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
			_ = store.Close()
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

	// UT-AU-2844-025 (round-4 review finding 4): the pin in UT-AU-2844-016
	// compares code constants, so a drift in the manifest's timeoutSeconds
	// would silently break the 5s < deadline safety claim. Pin the manifest
	// itself: every webhook configuration's timeoutSeconds must equal
	// AdmissionWebhookDeadline.
	It("UT-AU-2844-025: config/webhook/manifests.yaml timeoutSeconds equals AdmissionWebhookDeadline", func() {
		data, err := os.ReadFile(filepath.Join("..", "..", "config", "webhook", "manifests.yaml"))
		Expect(err).ToNot(HaveOccurred(), "the webhook manifest must exist in the repo")

		re := regexp.MustCompile(`(?m)^\s*timeoutSeconds:\s*(\d+)\s*$`)
		matches := re.FindAllStringSubmatch(string(data), -1)
		Expect(matches).ToNot(BeEmpty(), "manifest must declare webhook timeouts")

		want := strconv.Itoa(int(AdmissionWebhookDeadline / time.Second))
		for _, m := range matches {
			Expect(m[1]).To(Equal(want),
				"a webhook timeout other than %s breaks the admission-bound safety pin (config.go)", want)
		}
	})
})
