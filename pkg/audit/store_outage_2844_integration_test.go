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
// recovers. The outage window (2s) is shorter than the store's total retry
// budget (MaxRetries=4 with ~1s+~2s+~4s backoff), so every event is
// eventually durably written — no silent loss, no quarantine of retryable
// failures (BR-AUDIT-005, ADR-032; SOC2 CC7.2, FedRAMP AU-2/AU-3/AU-9).
//
// Deterministic per #2844 pre-review amendment 4: the outage window is fixed
// relative to the retry budget, so the test does not depend on a live
// DataStorage deployment or wall-clock scheduling luck.
var _ = Describe("BufferedAuditStore DataStorage outage window (Issue #2844, BR-AUDIT-005)", func() {
	var (
		ctx        context.Context
		outageEnds time.Time
		rejected   int64
		accepted   int64
		server     *httptest.Server
	)

	BeforeEach(func() {
		ctx = context.Background()
		outageEnds = time.Now().Add(2 * time.Second)
		rejected = 0
		accepted = 0
		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			Expect(r.Method).To(Equal(http.MethodPost))
			Expect(r.URL.Path).To(Equal("/api/v1/audit/events/batch"))

			body, readErr := io.ReadAll(r.Body)
			Expect(readErr).ToNot(HaveOccurred())
			eventCount := int64(strings.Count(string(body), `"correlation_id"`))

			if time.Now().Before(outageEnds) {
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

	It("retains and eventually writes every event across the outage with zero permanent loss", func() {
		client, err := audit.NewOpenAPIClientAdapterWithTransport(server.URL, 5*time.Second, http.DefaultTransport)
		Expect(err).ToNot(HaveOccurred())

		store, err := audit.NewBufferedStore(client, audit.Config{
			BufferSize:    100,
			BatchSize:     50,
			FlushInterval: 500 * time.Millisecond,
			MaxRetries:    4, // retry budget (~1s+~2s+~4s backoff) exceeds the 2s outage window
		}, "wfe-cancel-lane-test", logr.Discard())
		Expect(err).ToNot(HaveOccurred())
		defer func() { _ = store.Close() }()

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
