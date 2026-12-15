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
	"fmt"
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
		ctx              context.Context
		rejected         int64
		accepted         int64
		server           *httptest.Server
		outageEnds       atomic.Value // time.Time; set on first request
		firstOnce        sync.Once
		writeErrs        chan error
		droppedWriteErrs int64
		acceptedBodies   []string
		bodiesMu         sync.Mutex
	)

	BeforeEach(func() {
		ctx = context.Background()
		rejected = 0
		accepted = 0
		writeErrs = make(chan error, 16)
		droppedWriteErrs = 0
		acceptedBodies = nil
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

			// CodeRabbit #2851 (4932130423): the request that STARTS the
			// outage window is rejected UNCONDITIONALLY — no clock check on
			// the first request, so a slow handler can never let it slip
			// through. (Clarity restructure: the previous shape also always
			// 503'd the first request, since the window is set on it; this
			// makes that guarantee structural rather than emergent.)
			// Implementation-review round 3 finding 1: the rejection is a
			// single guarded branch with an early return — the first
			// request must write EXACTLY ONE problem+json body, or the
			// generated decoder ("unexpected trailing data") turns the 503
			// into a DecodeBodyError instead of HTTPError{503}, silently
			// breaking the wire fidelity the fixture exists to pin.
			var firstRequest bool
			var ends time.Time
			firstOnce.Do(func() {
				ends = time.Now().Add(200 * time.Millisecond)
				outageEnds.Store(ends)
				firstRequest = true
			})
			if !firstRequest {
				ends, _ = outageEnds.Load().(time.Time)
			}
			if firstRequest || time.Now().Before(ends) {
				atomic.AddInt64(&rejected, 1)
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(http.StatusServiceUnavailable)
				// Wire-faithful 503 per the generated client's non-2xx
				// decoder: RFC 7807 problem+json, so the adapter surfaces
				// HTTPError{503} (retryable) instead of a NetworkError
				// (adversarial review finding 2 — oas_response_decoders_gen.go
				// only accepts application/problem+json for non-201).
				if _, writeErr := w.Write([]byte(`{"type":"about:blank","title":"Service Unavailable","status":503}`)); writeErr != nil {
					// CodeRabbit #2851 (4932130435): fixture write failures
					// must fail the spec, distinct from outage behavior.
					select {
					case writeErrs <- writeErr:
					default:
						// Implementation-review round 3 finding 4: a full
						// channel must still fail the spec below, not be
						// silently dropped.
						atomic.AddInt64(&droppedWriteErrs, 1)
					}
				}
				return
			}
			atomic.AddInt64(&accepted, eventCount)
			// CodeRabbit #2851 (4932130408): capture the accepted body
			// (under the mutex — the store's retries can serve concurrent
			// requests) so the spec can assert the accepted event ID SET,
			// not just the count.
			bodiesMu.Lock()
			acceptedBodies = append(acceptedBodies, string(body))
			bodiesMu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			if _, writeErr := w.Write([]byte(`{"event_ids":[],"message":"Batch created successfully"}`)); writeErr != nil {
				select {
				case writeErrs <- writeErr:
				default:
					atomic.AddInt64(&droppedWriteErrs, 1)
				}
			}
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
		}, "store-outage-test", logr.Discard())
		Expect(err).ToNot(HaveOccurred())
		defer func() { ExpectWithOffset(1, store.Close()).To(Succeed()) }()

		concrete := store.(*audit.BufferedAuditStore)

		// CodeRabbit #2851 (4932130408): DISTINCT correlation IDs per
		// fixture — a count-only assertion cannot detect a lost-and-
		// duplicated pair.
		submitted := make([]string, 5)
		for i := 0; i < 5; i++ {
			ev := createTestEvent()
			submitted[i] = fmt.Sprintf("outage-it-%d", i)
			ev.CorrelationID = submitted[i]
			Expect(store.StoreAudit(ctx, ev)).To(Succeed())
		}

		// After the outage recovers, a flush must durably write every event.
		// CodeRabbit #2851 (4932130435): the flush result is checked FIRST —
		// accepted counters increment before the response is written, so the
		// count alone could pass while a response write failed.
		Eventually(func() bool {
			if err := store.Flush(ctx); err != nil {
				return false
			}
			return atomic.LoadInt64(&accepted) == 5
		}, "30s", "500ms").Should(BeTrue(),
			"the outage must resolve with a SUCCESSFUL flush and all 5 events accepted")

		// Zero permanent loss: quarantine only applies to non-retryable
		// rejections; a 503 outage must never quarantine events.
		Expect(concrete.QuarantinedCount()).To(Equal(int64(0)))
		Expect(atomic.LoadInt64(&rejected)).To(BeNumerically(">", 0), "outage window must actually have rejected writes")

		// CodeRabbit #2851 (4932130408): assert the accepted event ID SET
		// exactly matches the five submitted IDs — no loss, no duplicates,
		// no extras. Decoding the batch envelope structurally (not a raw
		// substring scan) so a correlation_id nested inside EventData can
		// never inflate the count.
		bodiesMu.Lock()
		captured := make([]string, len(acceptedBodies))
		copy(captured, acceptedBodies)
		bodiesMu.Unlock()
		Expect(captured).ToNot(BeEmpty(), "at least one accepted batch must have been captured")
		acceptedIDs := make(map[string]int)
		for _, body := range captured {
			var envelope []struct {
				CorrelationID string `json:"correlation_id"`
			}
			Expect(json.Unmarshal([]byte(body), &envelope)).To(Succeed(),
				"the accepted batch body must decode as the wire-shaped event envelope")
			for _, ev := range envelope {
				acceptedIDs[ev.CorrelationID]++
			}
		}
		Expect(acceptedIDs).To(HaveLen(5),
			"exactly the five submitted correlation IDs must appear across the accepted batches")
		for _, id := range submitted {
			Expect(acceptedIDs[id]).To(Equal(1),
				"each submitted event must be written exactly once (no loss, no duplicate): "+id)
		}

		// CodeRabbit #2851 (4932130435): any fixture write failure surfaced
		// by the handler fails the spec instead of masquerading as outage
		// behavior — including ones dropped past the writeErrs channel cap.
		Expect(writeErrs).To(BeEmpty())
		Expect(atomic.LoadInt64(&droppedWriteErrs)).To(BeZero(),
			"fixture write errors dropped past the channel cap must still fail the spec")
	})
})
