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
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	audit "github.com/jordigilh/kubernaut/pkg/audit"
)

// IT-AU-2844-014: a mandatory-audit caller survives a bounded DataStorage
// outage window with zero permanent event loss (issue #2844 AC5).
//
// This is a true integration test of the production write path: the real
// OpenAPIClientAdapter (DD-API-001) over real HTTP against a DataStorage
// stand-in that rejects writes with 503 for a bounded outage window and then
// recovers.
//
// Deterministic per #2844 pre-review amendment 4 (adversarial review finding
// 3): the outage window (200ms) is pinned strictly inside the store's own
// retry timing — shorter than the FIRST backoff gap (~1s, writeBatchWithRetry
// backoff BasePeriod=1s) so the first retry lands after recovery, and far
// under the total retry budget (MaxRetries=4 ⇒ ~1s+2s+4s). The spec therefore
// completes in ~1.5s in the unit lane and does not depend on a live
// DataStorage deployment or wall-clock scheduling luck beyond the store's
// own backoff constants.
var _ = Describe("BufferedAuditStore DataStorage outage window (Issue #2844, BR-AUDIT-005)", func() {
	var (
		ctx        context.Context
		rejected   int64
		accepted   int64
		server     *httptest.Server
		outageEnds atomic.Value // time.Time; set on first request
		firstOnce  sync.Once
	)

	BeforeEach(func() {
		ctx = context.Background()
		rejected = 0
		accepted = 0
		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Assertions in a non-Ginkgo goroutine must be wrapped so a
			// fixture/wire mismatch fails the spec with the assertion message
			// instead of surfacing as an opaque connection-reset retry loop
			// (adversarial review round 2, finding 1).
			defer GinkgoRecover()

			Expect(r.Method).To(Equal(http.MethodPost))
			Expect(r.URL.Path).To(Equal("/api/v1/audit/events/batch"))

			body, readErr := io.ReadAll(r.Body)
			Expect(readErr).ToNot(HaveOccurred())
			eventCount := int64(strings.Count(string(body), `"event_action"`))
			// Counting note (round-3 review finding 5): "event_action"
			// appears exactly once per event — only in the outer
			// AuditEventRequest envelope; no EventData payload variant
			// carries it. Payload fields like event_type/correlation_id
			// can also appear inside EventData and would double-count.

			// CodeRabbit #2851: the outage window starts when the FIRST
			// request arrives — setup delays cannot consume it.
			firstOnce.Do(func() {
				outageEnds.Store(time.Now().Add(200 * time.Millisecond))
			})
			ends, _ := outageEnds.Load().(time.Time)

			if time.Now().Before(ends) {
				atomic.AddInt64(&rejected, 1)
				// Wire-faithful 503 per the generated client's non-2xx
				// decoder: RFC 7807 problem+json, so the adapter surfaces
				// HTTPError{503} (retryable) instead of a NetworkError
				// (adversarial review finding 2 — oas_response_decoders_gen.go
				// only accepts application/problem+json for non-201).
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"type":"about:blank","title":"Service Unavailable","status":503}`))
				return
			}
			atomic.AddInt64(&accepted, eventCount)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"event_ids":[],"message":"Batch created successfully"}`))
		}))
	})

	AfterEach(func() {
		server.Close()
	})

	It("IT-AU-2844-014: retains and eventually writes every event across the outage with zero permanent loss", func() {
		client, err := audit.NewOpenAPIClientAdapterWithTransport(server.URL, 5*time.Second, http.DefaultTransport)
		Expect(err).ToNot(HaveOccurred())

		store, err := audit.NewBufferedStore(client, audit.Config{
			BufferSize:    100,
			BatchSize:     50,
			FlushInterval: 100 * time.Millisecond,
			// Retry budget (~1s+2s+4s backoff) far exceeds the 200ms outage
			// window; the first retry (~1s) lands after recovery.
			MaxRetries: 4,
		}, "wfe-cancel-lane-test", logr.Discard())
		Expect(err).ToNot(HaveOccurred())
		defer func() { ExpectWithOffset(1, store.Close()).To(Succeed()) }()

		concrete := store.(*audit.BufferedAuditStore)

		// Emit events INTO the outage window: the first batch write fails
		// with 503 and must be retained and retried, not lost.
		for i := 0; i < 5; i++ {
			Expect(store.StoreAudit(ctx, createTestEvent())).To(Succeed())
		}

		// After the outage recovers, a flush must durably write every event.
		Eventually(func() int64 {
			_ = store.Flush(ctx)
			return atomic.LoadInt64(&accepted)
		}, "30s", "500ms").Should(Equal(int64(5)))

		// Zero permanent loss: quarantine only applies to non-retryable
		// rejections; a 503 outage must never quarantine events.
		Expect(concrete.QuarantinedCount()).To(Equal(int64(0)))
		Expect(atomic.LoadInt64(&rejected)).To(BeNumerically(">", 0), "outage window must actually have rejected writes")
	})
})
