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

package session_test

import (
	"errors"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	adksession "google.golang.org/adk/v2/session"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/session"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/sessiontranscript"
)

// UT-AF-2950: GetTranscript backward-paging cursor resolution and
// windowing (#2950, BR-INTERACTIVE-013 amendment, SC-4a). The cursor is a
// previously served message_id (sessiontranscript.MessageID) — the
// client-visible composite the #2908 stability amendment guarantees.
var _ = Describe("UT-AF-2950: GetTranscript backward-paging cursor (#2950)", func() {
	var h cursorHarness

	// texts extracts the first part's text per event, for exact
	// window-membership assertions over the store-level result.
	texts := func(result session.TranscriptResult) []string {
		out := make([]string, 0, len(result.Events))
		for _, evt := range result.Events {
			if evt.Content != nil && len(evt.Content.Parts) > 0 && evt.Content.Parts[0] != nil {
				out = append(out, evt.Content.Parts[0].Text)
			}
		}
		return out
	}

	// seed stores n one-minute-apart text events.
	seed := func(sessionID string, n int) {
		for i := 0; i < n; i++ {
			ts := cursorBase.Add(time.Duration(i) * time.Minute)
			h.append(sessionID, "inv-1", ts, text("turn at "+ts.Format(time.RFC3339)))
		}
	}

	BeforeEach(func() {
		h = newCursorHarness()
	})

	It("UT-AF-2950-002 [SC-4a]: a cursor page is the exact complement below the boundary", func() {
		sessionID := h.createSession()
		seed(sessionID, 12)

		// Page 1 (no cursor): newest 5 (minutes 7-11), truncated.
		page1, err := h.svc.GetTranscript(h.ctx, session.TranscriptRequest{
			SessionID: sessionID, UserID: ownerUser, NumRecentEvents: 5,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(page1.Truncated).To(BeTrue())
		Expect(texts(page1)).To(HaveLen(5))

		// Cursor = page 1's oldest event's message_id (minute 7, seq 0).
		cursor := sessiontranscript.MessageID("inv-1", cursorBase.Add(7*time.Minute), 0)
		page2, err := h.svc.GetTranscript(h.ctx, session.TranscriptRequest{
			SessionID: sessionID, UserID: ownerUser, NumRecentEvents: 5, Cursor: cursor,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(texts(page2)).To(Equal([]string{
			"turn at " + cursorBase.Add(2*time.Minute).Format(time.RFC3339),
			"turn at " + cursorBase.Add(3*time.Minute).Format(time.RFC3339),
			"turn at " + cursorBase.Add(4*time.Minute).Format(time.RFC3339),
			"turn at " + cursorBase.Add(5*time.Minute).Format(time.RFC3339),
			"turn at " + cursorBase.Add(6*time.Minute).Format(time.RFC3339),
		}), "the cursor page is the 5 events directly below the boundary — the exact complement")
		Expect(page2.Truncated).To(BeTrue(), "minutes 0-1 remain reachable below this page")

		// Cursor chaining reaches the bottom: cursor = minute 2's id.
		cursor = sessiontranscript.MessageID("inv-1", cursorBase.Add(2*time.Minute), 0)
		page3, err := h.svc.GetTranscript(h.ctx, session.TranscriptRequest{
			SessionID: sessionID, UserID: ownerUser, NumRecentEvents: 5, Cursor: cursor,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(texts(page3)).To(HaveLen(2), "only minutes 0-1 remain")
		Expect(page3.Truncated).To(BeFalse(), "the walk reached the bottom of the store")
	})

	It("UT-AF-2950-003 [SC-2]: a tie group spanning a page edge keeps live numbering", func() {
		sessionID := h.createSession()
		h.append(sessionID, "inv-1", cursorBase, text("e0"))                  // E0: group seq 0
		h.append(sessionID, "inv-1", cursorBase, text("e1"))                  // E1: group seq 1
		h.append(sessionID, "inv-1", cursorBase.Add(time.Minute), text("e2")) // E2: own group

		// Page 1 (tail=1): [E2], truncated; the tie group's base advanced
		// by E0+E1 (2 parts) — the existing dropped-head mechanism.
		page1, err := h.svc.GetTranscript(h.ctx, session.TranscriptRequest{
			SessionID: sessionID, UserID: ownerUser, NumRecentEvents: 1,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(page1.Truncated).To(BeTrue())
		tieKey := "inv-1\x1f" + strconv.FormatInt(cursorBase.UTC().UnixNano(), 10)
		Expect(page1.SeqOffsets).To(HaveKeyWithValue(tieKey, 2), "the whole tie group was cut by the head")

		// Page 2 (cursor = E2's id): [E0, E1], complete, numbered from the
		// group's own base — the identical events a full read serves.
		cursor := sessiontranscript.MessageID("inv-1", cursorBase.Add(time.Minute), 0)
		page2, err := h.svc.GetTranscript(h.ctx, session.TranscriptRequest{
			SessionID: sessionID, UserID: ownerUser, NumRecentEvents: 5, Cursor: cursor,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(page2.Truncated).To(BeFalse())
		Expect(page2.Events).To(HaveLen(2))

		// The full read numbers E0 seq 0, E1 seq 1; the cursor page must
		// carry zero SeqOffsets for the tie group (nothing below the
		// window in that group).
		Expect(page2.SeqOffsets).NotTo(HaveKey(tieKey),
			"the whole tie group is inside the window: its numbering restarts at the group's own base, matching the full read")
	})

	It("UT-AF-2950-004 [SC-4a]: a well-formed cursor resolving to no stored part fails closed not_found", func() {
		sessionID := h.createSession()
		h.append(sessionID, "inv-1", cursorBase, text("e0"))

		fabricated := sessiontranscript.MessageID("inv-other", cursorBase, 7)
		_, err := h.svc.GetTranscript(h.ctx, session.TranscriptRequest{
			SessionID: sessionID, UserID: ownerUser, NumRecentEvents: 5, Cursor: fabricated,
		})
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, adksession.ErrNotFound)).To(BeTrue(),
			"an unresolvable cursor is an honest not_found — never an empty-but-successful page")
	})

	It("UT-AF-2950-004c [SI-10]: a malformed cursor fails closed at the exported seam without echoing the raw value", func() {
		// The seam (exported through SessionStore) must reject a malformed
		// cursor itself, fail closed not_found, and never echo the raw
		// value — it is unvalidated client input of unbounded length.
		sessionID := h.createSession()
		h.append(sessionID, "inv-1", cursorBase, text("e0"))

		raw := "not-a-cursor-with-" + strings.Repeat("x", 300) + "-padding"
		_, err := h.svc.GetTranscript(h.ctx, session.TranscriptRequest{
			SessionID: sessionID, UserID: ownerUser, NumRecentEvents: 5, Cursor: raw,
		})
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, adksession.ErrNotFound)).To(BeTrue(),
			"a malformed cursor is an honest not_found, never an empty-but-successful page")
		Expect(err.Error()).NotTo(ContainSubstring(raw),
			"the seam error classifies by shape and length, never echoing raw unvalidated input")
		Expect(err.Error()).NotTo(ContainSubstring(strings.Repeat("x", 40)),
			"no run of the raw value rides the error")
	})

	It("UT-AF-2950-005 [SC-4a]: the cursor composes with the after floor (floor first, then bound, then tail)", func() {
		sessionID := h.createSession()
		seed(sessionID, 6)
		floor := cursorBase.Add(3 * time.Minute)

		// Floor-passing set: minutes 3,4,5. Page 1 (tail=1): [5], truncated.
		cursor := sessiontranscript.MessageID("inv-1", cursorBase.Add(5*time.Minute), 0)
		page2, err := h.svc.GetTranscript(h.ctx, session.TranscriptRequest{
			SessionID: sessionID, UserID: ownerUser, NumRecentEvents: 1,
			After: floor, Cursor: cursor,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(texts(page2)).To(HaveLen(1))
		Expect(page2.Truncated).To(BeTrue(), "minute 3 remains below this page")

		// Cursor = minute 3's id (the oldest floor-passing event): the
		// walk reached the floor — an honest empty page, complete.
		cursor = sessiontranscript.MessageID("inv-1", cursorBase.Add(3*time.Minute), 0)
		page3, err := h.svc.GetTranscript(h.ctx, session.TranscriptRequest{
			SessionID: sessionID, UserID: ownerUser, NumRecentEvents: 1,
			After: floor, Cursor: cursor,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(page3.Events).To(BeEmpty())
		Expect(page3.Truncated).To(BeFalse())

		// A cursor naming an event BELOW the floor still resolves (the
		// bound applies, the floor filters): nothing passes both.
		cursor = sessiontranscript.MessageID("inv-1", cursorBase.Add(time.Minute), 0)
		page4, err := h.svc.GetTranscript(h.ctx, session.TranscriptRequest{
			SessionID: sessionID, UserID: ownerUser, NumRecentEvents: 5,
			After: floor, Cursor: cursor,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(page4.Events).To(BeEmpty())
		Expect(page4.Truncated).To(BeFalse())
	})

	It("UT-AF-2950-007 [SC-2]: the session package's cursor composite equals sessiontranscript.MessageID", func() {
		// Cross-package guard (TranscriptDefaultTail precedent): the
		// session package cannot import sessiontranscript (cycle via
		// crdSessionSource), so its cursor-resolution composite is a
		// mirror. This test pins the mirror to the production composite
		// AND the shape mirrors to each other: the seam's cursorIDShape
		// must accept exactly the ids sessiontranscript's validator
		// accepts and reject exactly what it rejects.
		samples := []struct {
			inv string
			ts  time.Time
			seq int
		}{
			{"inv-1", cursorBase, 0},
			{"inv-1", cursorBase, 1},
			{"inv-other", cursorBase.Add(time.Minute), 42},
		}
		for _, s := range samples {
			id := sessiontranscript.MessageID(s.inv, s.ts, s.seq)
			Expect(session.CursorMessageID(s.inv, s.ts, s.seq)).To(Equal(id),
				"cursor resolution must recompute the exact composite the projection served")
			// The seam must resolve what the projection would serve.
			Expect(session.CursorShapeValid(id)).To(BeTrue(),
				"the seam's shape mirror must accept every wire message_id")
		}
		for _, malformed := range []string{
			"deadbeefdeadbeefdeadbeefdeadbeef",
			"st-DEADBEEFDEADBEEFDEADBEEFDEADBEEF",
			"st-deadbeef",
			"st-zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz",
			sessiontranscript.MessageID("inv-1", cursorBase, 0) + "00",
		} {
			_, err := sessiontranscript.ValidateQuery(sessiontranscript.Query{SessionID: "sess-1", Cursor: malformed})
			Expect(err).To(HaveOccurred(), "validator rejects %q", malformed)
			Expect(session.CursorShapeValid(malformed)).To(BeFalse(),
				"the seam's shape mirror must reject exactly what the validator rejects")
		}
	})
})
