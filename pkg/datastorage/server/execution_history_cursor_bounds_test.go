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

// Cursor window-bound tests for the execution-history route (Issue #2837,
// C5-L6 / CodeRabbit #4908387212).
//
// Business Requirements:
//   - BR-AUDIT-005 v2.0 (AU-11: window honesty; SI-10: cursor validation)
//
// Test Plan scenario matrix (UT-DS-2833-*):
//
//	UT-DS-2833-041 a windowed continuation reuses the cursor's first-page
//	               bounds (bound computation is idempotent per page sequence)
//	UT-DS-2833-042 a windowed continuation without cursor bounds, a width
//	               mismatch, or a future bound is a 400 — never a silent
//	               recompute
//	UT-DS-2833-043 the minted windowed cursor carries the page sequence's
//	               bounds; correlation-mode cursors do not; cursorKeysEqual
//	               ignores bounds
//
// DX note: in-package (white-box) because resolveHistoryBounds,
// pageExecutionHistoryRows and the cursor types are unexported; same
// convention as execution_history_parse_test.go.
package server

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
)

var _ = Describe("BR-AUDIT-005/AU-11: execution-history cursor window bounds (#2837 C5-L6, CR-4908387212)", func() {
	newHandler := func() *Handler { return &Handler{logger: logr.Discard()} }
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	tier2 := 90 * 24 * time.Hour

	It("UT-DS-2833-041 [BR-AUDIT-005, AU-11]: a windowed continuation reuses the cursor's first-page bounds instead of recomputing", func() {
		h := newHandler()

		By("First page: bounds compute from now")
		req := executionHistoryRequest{tier2Window: tier2}
		since, until, ok := h.resolveHistoryBounds(httptest.NewRecorder(), req, now)
		Expect(ok).To(BeTrue())
		Expect(since).To(Equal(now.Add(-tier2)))
		Expect(until).To(Equal(now))

		By("Continuation: the cursor's first-page bounds stand even after the clock moved")
		firstSince, firstUntil := now.Add(-tier2), now
		later := now.Add(2 * time.Second) // the boundary row's event is now 2s inside a recomputed bound
		continuation := executionHistoryRequest{
			tier2Window: tier2,
			cursor: executionHistoryCursor{
				Time:  now.Add(-time.Hour),
				Since: &firstSince,
				Until: &firstUntil,
			},
		}
		since2, until2, ok := h.resolveHistoryBounds(httptest.NewRecorder(), continuation, later)
		Expect(ok).To(BeTrue())
		Expect(since2).To(Equal(firstSince), "the lower bound does NOT move with the later clock reading")
		Expect(until2).To(Equal(firstUntil))

		By("Correlation mode is unbounded regardless of the cursor")
		correlation := executionHistoryRequest{
			correlationID: "rr-x",
			cursor:        executionHistoryCursor{Time: now, Since: &firstSince, Until: &firstUntil},
		}
		since3, until3, ok := h.resolveHistoryBounds(httptest.NewRecorder(), correlation, now)
		Expect(ok).To(BeTrue())
		Expect(since3.IsZero()).To(BeTrue())
		Expect(until3.IsZero()).To(BeTrue())
	})

	It("UT-DS-2833-042 [BR-AUDIT-005, SI-10]: malformed windowed continuations are rejected 400 — never a silent recompute", func() {
		h := newHandler()
		boundOK := now
		badWidth := now.Add(-24 * time.Hour)

		By("A windowed continuation without cursor bounds (correlation-minted or forged token)")
		w := httptest.NewRecorder()
		_, _, ok := h.resolveHistoryBounds(w, executionHistoryRequest{
			tier2Window: tier2,
			cursor:      executionHistoryCursor{Time: now},
		}, now)
		Expect(ok).To(BeFalse())
		Expect(w.Code).To(Equal(http.StatusBadRequest))
		Expect(w.Body.String()).To(ContainSubstring("window bounds"))

		By("A width mismatch between the token and the requested window")
		w = httptest.NewRecorder()
		_, _, ok = h.resolveHistoryBounds(w, executionHistoryRequest{
			tier2Window: tier2,
			cursor: executionHistoryCursor{
				Time:  now,
				Since: &badWidth,
				Until: &boundOK,
			},
		}, now)
		Expect(ok).To(BeFalse())
		Expect(w.Code).To(Equal(http.StatusBadRequest))
		Expect(w.Body.String()).To(ContainSubstring("do not match the requested tier2Window"))

		By("A future upper bound beyond the skew tolerance")
		futureUntil := now.Add(2 * time.Minute)
		futureSince := futureUntil.Add(-tier2)
		w = httptest.NewRecorder()
		_, _, ok = h.resolveHistoryBounds(w, executionHistoryRequest{
			tier2Window: tier2,
			cursor: executionHistoryCursor{
				Time:  now,
				Since: &futureSince,
				Until: &futureUntil,
			},
		}, now)
		Expect(ok).To(BeFalse())
		Expect(w.Code).To(Equal(http.StatusBadRequest))
		Expect(w.Body.String()).To(ContainSubstring("into the future"))

		By("A small skew (clock drift) is tolerated")
		slightlyUntil := now.Add(30 * time.Second)
		slightlySince := slightlyUntil.Add(-tier2)
		_, _, ok = h.resolveHistoryBounds(httptest.NewRecorder(), executionHistoryRequest{
			tier2Window: tier2,
			cursor: executionHistoryCursor{
				Time:  now,
				Since: &slightlySince,
				Until: &slightlyUntil,
			},
		}, now)
		Expect(ok).To(BeTrue())
	})

	It("UT-DS-2833-043 [BR-AUDIT-005, AU-11]: the minted cursor carries the page sequence's bounds; position equality ignores them", func() {
		newRow := func(name, correlation string) ogenclient.ExecutionHistoryProjection {
			createdAt := now
			return ogenclient.ExecutionHistoryProjection{
				CorrelationID: correlation,
				ExecutionName: ogenclient.NewOptString(name),
				CreatedAt:     ogenclient.NewOptDateTime(createdAt),
			}
		}
		rows := []ogenclient.ExecutionHistoryProjection{newRow("we-a", "rr-a"), newRow("we-b", "rr-b")}

		By("Windowed mode: the next cursor embeds the resolved bounds")
		req := executionHistoryRequest{tier2Window: tier2, limit: 1}
		page, next := pageExecutionHistoryRows(rows, req, now.Add(-tier2), now)
		Expect(page).To(HaveLen(1))
		decoded, err := decodeExecutionHistoryCursor(next)
		Expect(err).NotTo(HaveOccurred())
		Expect(decoded.hasBounds()).To(BeTrue())
		Expect(*decoded.Since).To(Equal(now.Add(-tier2)))
		Expect(*decoded.Until).To(Equal(now))

		By("Correlation mode: no bounds are embedded")
		correlationReq := executionHistoryRequest{correlationID: "rr-x", limit: 1}
		_, nextCorrelation := pageExecutionHistoryRows(rows, correlationReq, time.Time{}, time.Time{})
		decodedCorrelation, err := decodeExecutionHistoryCursor(nextCorrelation)
		Expect(err).NotTo(HaveOccurred())
		Expect(decodedCorrelation.hasBounds()).To(BeFalse())

		By("cursorKeysEqual ignores the bounds (position equality is sort-key-only)")
		boundA, boundB := now, now.Add(time.Hour)
		withBounds := executionHistoryCursor{Time: now, Since: &boundA, Until: &boundA}
		otherBounds := executionHistoryCursor{Time: now, Since: &boundB, Until: &boundB}
		Expect(cursorKeysEqual(withBounds, otherBounds)).To(BeTrue(),
			"the same sort position with different minted bounds is still the same served position")
	})
})

func TestCursorBoundUnits(t *testing.T) {
	// Direct unit pin for the decode tolerance: omitempty s/u keeps
	// first-generation and correlation-mode token shapes decodable.
	raw, err := json.Marshal(executionHistoryCursor{Time: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeExecutionHistoryCursor(base64.RawURLEncoding.EncodeToString(raw)); err != nil {
		t.Fatalf("bounds-free cursor must decode: %v", err)
	}
}
