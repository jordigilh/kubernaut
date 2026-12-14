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
	It("stops draining once the buffer channel is closed", func() {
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

var _ = Describe("Admission bound vs webhook deadline (Issue #2844 watch-item, issuecomment-7714722748)", func() {
	// UT-AU-2844-016: pins the safety claim that bounded admission backpressure
	// cannot outlive the caller-side deadline on the deadlock-sensitive
	// authwebhook lane. The apiserver applies timeoutSeconds: 10
	// (config/webhook/manifests.yaml) to every admission webhook call whose
	// handler directly calls StoreAudit; the DEFAULT admission bound (what
	// authwebhook runs with, cmd/authwebhook/main.go sets no override) must
	// stay strictly below it so the webhook can always observe the rejection
	// and respond in time (#2769 wedge precedent, FedRAMP AU-9).
	//
	// MaxAdmissionWaitLimit is deliberately NOT pinned against this deadline:
	// it is a global config ceiling for all callers (WFE reconcile loops and
	// EM collectors have no webhook deadline) and is bounded separately by
	// the Close()/shutdown-delay rationale in config.go.
	It("UT-AU-2844-016: DefaultAdmissionWaitLimit stays below the admission webhook handler deadline", func() {
		Expect(DefaultAdmissionWaitLimit).To(BeNumerically(">", 0))
		Expect(DefaultAdmissionWaitLimit).To(BeNumerically("<", minAdmissionWebhookHandlerDeadline),
			"admission backpressure must degrade before the apiserver's webhook timeout (%v) fires",
			minAdmissionWebhookHandlerDeadline)
	})
})
