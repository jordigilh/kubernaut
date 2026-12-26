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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/sessiontranscript"
)

// UT-AF-2950-WALK: end-to-end backward-paging walk over the real store
// through the real projection (#2950, BR-INTERACTIVE-013 amendment). The
// stitched pages' message_id sets must equal the full read's set exactly —
// the parity the #2908 stability amendment guarantees within a page,
// extended across page boundaries.
var _ = Describe("UT-AF-2950-WALK: backward-paging walk parity (#2950)", func() {
	var h cursorHarness

	BeforeEach(func() {
		h = newCursorHarness()
	})

	// atMostOneEventPerPage rides the tail=1 walk cells: every
	// non-terminal page serves at most one event; the terminal page may
	// be empty-complete.
	atMostOneEventPerPage := func(page sessiontranscript.Page) {
		if page.Completeness == sessiontranscript.CompletenessTruncated {
			ExpectWithOffset(1, page.Events).To(HaveLen(1),
				"tail=1: every non-terminal walk page serves at most one event")
		}
	}

	It("UT-AF-2950-002b [SC-2/SC-4a]: stitched cursor pages equal the full read (disjoint union, identical ids and texts)", func() {
		sessionID := h.createSession()
		for i := 0; i < 12; i++ {
			h.append(sessionID, "inv-1", cursorBase.Add(time.Duration(i)*time.Minute),
				text("turn "+string(rune('a'+i))))
		}
		stSvc := h.transcript()

		full := ids(h.read(stSvc, sessionID, "", 12, time.Time{}))
		Expect(full).To(HaveLen(12))
		Expect(h.walk(stSvc, sessionID, 5, time.Time{}, nil)).To(Equal(full),
			"the stitched walk must reproduce the full read exactly: identical ids, identical texts")
	})

	It("UT-AF-2950-003b [SC-2]: nil parts and page-edge tie-group splits keep one message_id per part", func() {
		sessionID := h.createSession()
		// Tie group at cursorBase: E0 [nil, "a"] (nil consumes seq 0, text
		// seq 1), E1 ["b"] (seq 2); then a newer event below the first page.
		h.append(sessionID, "inv-1", cursorBase, nil, text("a"))
		h.append(sessionID, "inv-1", cursorBase, text("b"))
		h.append(sessionID, "inv-1", cursorBase.Add(time.Minute), text("c"))
		stSvc := h.transcript()

		full := ids(h.read(stSvc, sessionID, "", 5, time.Time{}))
		Expect(full).To(HaveLen(3), "nil contributes no event; a, b, c do")

		// Page 1 (tail=1): [c], truncated. The page below c's cursor must
		// carry the full read's ids for a and b.
		page1 := h.read(stSvc, sessionID, "", 1, time.Time{})
		Expect(page1.Completeness).To(Equal(sessiontranscript.CompletenessTruncated))
		page2 := h.read(stSvc, sessionID, page1.Events[0].MessageID, 5, time.Time{})
		expected := map[string]string{idOf(full, "a"): "a", idOf(full, "b"): "b"}
		Expect(ids(page2)).To(Equal(expected),
			"the tie-group page below the edge must carry the full read's ids (nil slot consumed seq 0, so a=seq1, b=seq2)")
		Expect(page2.Completeness).To(Equal(sessiontranscript.CompletenessComplete))
	})

	It("UT-AF-2950-004b [SC-2/SC-4a]: out-of-order appends partition exactly under the cursor walk", func() {
		// The OLDEST-timestamp event is appended LAST, so stored order and
		// timestamp order disagree on every window — an implementation
		// that sorts by timestamp fails the page-membership assertion.
		sessionID := h.createSession()
		h.append(sessionID, "inv-1", cursorBase, text("e0"))                    // stored 0
		h.append(sessionID, "inv-1", cursorBase.Add(time.Minute), text("e1"))   // stored 1
		h.append(sessionID, "inv-1", cursorBase.Add(2*time.Minute), text("e2")) // stored 2
		h.append(sessionID, "inv-x", cursorBase.Add(-time.Minute), text("x"))   // stored 3, oldest ts
		stSvc := h.transcript()

		full := ids(h.read(stSvc, sessionID, "", 10, time.Time{}))
		Expect(full).To(HaveLen(4))

		// Page 1 (tail=2, stored order): [e2, x]. A timestamp-ordered
		// implementation would serve [e1, e2] instead — x unreachable.
		page1 := h.read(stSvc, sessionID, "", 2, time.Time{})
		Expect(ids(page1)).To(Equal(map[string]string{idOf(full, "e2"): "e2", idOf(full, "x"): "x"}),
			"the tail window follows STORED order, so the out-of-order x is in the newest window")
		Expect(page1.Completeness).To(Equal(sessiontranscript.CompletenessTruncated))
		Expect(h.walk(stSvc, sessionID, 2, time.Time{}, nil)).To(Equal(full),
			"the out-of-order store must partition exactly: identical ids, identical texts")
	})

	It("UT-AF-2950-003c [SC-2]: a mid-tie-group cursor boundary keeps the below page's numbering equal to the full read", func() {
		// The cursor bound is event-level, so the below page can only ever
		// contain a tie group's stored-order PREFIX — prefix numbering
		// equals absolute numbering. Pinned with a boundary event
		// mid-group and a multi-part boundary event.
		sessionID := h.createSession()
		// Tie group G: E0 (a0, a1), E1 (b0, b1) — same invocation and
		// nanosecond timestamp; then a newer standalone event.
		h.append(sessionID, "inv-g", cursorBase, text("a0"), text("a1"))
		h.append(sessionID, "inv-g", cursorBase, text("b0"), text("b1"))
		h.append(sessionID, "inv-n", cursorBase.Add(time.Minute), text("n"))
		stSvc := h.transcript()

		full := ids(h.read(stSvc, sessionID, "", 10, time.Time{}))
		Expect(full).To(HaveLen(5), "a0, a1, b0, b1, n")

		// Cursor = b0's id (E1 is the group's SECOND event — a mid-group
		// boundary): the below page serves E0 with the full read's ids.
		pageBelow := h.read(stSvc, sessionID, idOf(full, "b0"), 10, time.Time{})
		expected := map[string]string{idOf(full, "a0"): "a0", idOf(full, "a1"): "a1"}
		Expect(ids(pageBelow)).To(Equal(expected),
			"the mid-group boundary serves the group's stored-order prefix with the full read's ids")
		Expect(pageBelow.Completeness).To(Equal(sessiontranscript.CompletenessComplete))

		// Cursor = a1's id (the boundary event's SECOND part): the bound
		// is event-level, so a0 (same event, earlier part) is excluded too
		// — nothing remains below, an honest empty complete page.
		pageEmpty := h.read(stSvc, sessionID, idOf(full, "a1"), 10, time.Time{})
		Expect(pageEmpty.Events).To(BeEmpty())
		Expect(pageEmpty.Completeness).To(Equal(sessiontranscript.CompletenessComplete))
	})

	It("UT-AF-2950-002c [SC-2/SC-4a]: a floored walk keeps the full read's ids (floor cannot split a tie group)", func() {
		// The after floor is timestamp-based and a tie group shares one
		// timestamp, so the floor includes or excludes WHOLE groups —
		// resolution over the full history and projection over the
		// floor-passing window therefore agree on every group's numbering.
		sessionID := h.createSession()
		for i := 0; i < 6; i++ {
			h.append(sessionID, "inv-1", cursorBase.Add(time.Duration(i)*time.Minute),
				text("turn-"+string(rune('0'+i))))
		}
		// A tie group sharing a timestamp at the floor boundary itself.
		h.append(sessionID, "inv-g", cursorBase.Add(3*time.Minute), text("g0"))
		h.append(sessionID, "inv-g", cursorBase.Add(3*time.Minute), text("g1"))
		stSvc := h.transcript()
		floor := cursorBase.Add(2 * time.Minute)

		full := ids(h.read(stSvc, sessionID, "", 10, floor))
		Expect(full).To(HaveLen(6), "floor drops minutes 0-1; the tie group at minute 3 passes whole")
		Expect(h.walk(stSvc, sessionID, 2, floor, nil)).To(Equal(full),
			"the floored walk must reproduce the floored full read exactly, tie group included")
	})

	It("UT-AF-2950-005b [SC-4a]: a walk across a state-only event terminates and reaches every projectable event", func() {
		// A nil-Content (state-only) event must not occupy a window slot:
		// with [A, S(state-only), C] and tail=1, a slot-occupying S
		// strands page 2 as an empty truncated page with no continuation
		// key.
		sessionID := h.createSession()
		h.append(sessionID, "inv-1", cursorBase, text("a"))
		h.append(sessionID, "inv-s", cursorBase.Add(time.Second))
		h.append(sessionID, "inv-1", cursorBase.Add(2*time.Second), text("c"))
		stSvc := h.transcript()

		full := ids(h.read(stSvc, sessionID, "", 10, time.Time{}))
		Expect(full).To(HaveLen(2), "a and c; the state-only event projects nothing")
		walked := h.walk(stSvc, sessionID, 1, time.Time{}, atMostOneEventPerPage)
		Expect(walked).To(Equal(full), "the walk must reach every projectable event across the state-only event")
	})

	It("UT-AF-2950-005c [SC-4a]: a walk across an all-nil-parts event terminates with the full read's ids", func() {
		// An all-nil event consumes sequence slots, so it cannot be
		// excluded from the window; the cut must collapse to the last
		// projectable event so no truncated page is ever empty.
		sessionID := h.createSession()
		h.append(sessionID, "inv-1", cursorBase, text("a"))
		h.append(sessionID, "inv-n", cursorBase.Add(time.Second), nilParts2()...) // own tie group
		h.append(sessionID, "inv-1", cursorBase.Add(2*time.Second), text("c"))
		stSvc := h.transcript()

		full := ids(h.read(stSvc, sessionID, "", 10, time.Time{}))
		Expect(full).To(HaveLen(2), "a and c; the all-nil event projects nothing")
		walked := h.walk(stSvc, sessionID, 1, time.Time{}, atMostOneEventPerPage)
		Expect(walked).To(Equal(full), "the walk must reach a and c with the full read's ids")
	})

	It("UT-AF-2950-005c-o [SC-2]: nil slots below a cut advance the group base (offsets accounting)", func() {
		// N shares A's tie group and lands BELOW the page-2 cut, so A's
		// sequence must be 2 (N's slots counted in the offsets) — a
		// regression in eventPartCount/offsets yields 0.
		sessionID := h.createSession()
		h.append(sessionID, "inv-1", cursorBase, nilParts2()...) // same tie group as A
		h.append(sessionID, "inv-1", cursorBase, text("a"))
		h.append(sessionID, "inv-1", cursorBase.Add(time.Minute), text("c"))
		stSvc := h.transcript()

		full := ids(h.read(stSvc, sessionID, "", 10, time.Time{}))
		Expect(full).To(HaveLen(2))
		Expect(full).To(HaveKey(sessiontranscript.MessageID("inv-1", cursorBase, 2)),
			"A's sequence must be 2: the all-nil sibling's slots below the cut advance the group base")
		Expect(h.walk(stSvc, sessionID, 1, time.Time{}, atMostOneEventPerPage)).To(Equal(full))
	})

	It("UT-AF-2950-005d [SC-4a]: a below-cursor set with no projectable events serves an honest empty complete page", func() {
		// When NOTHING below the cursor projects, the honest page is
		// empty and complete — an empty truncated page has no
		// continuation key and strands the walk.
		sessionID := h.createSession()
		h.append(sessionID, "inv-n", cursorBase, nilParts2()...)
		h.append(sessionID, "inv-n", cursorBase.Add(time.Second), nilParts2()...)
		h.append(sessionID, "inv-1", cursorBase.Add(2*time.Second), text("c"))
		stSvc := h.transcript()

		page1 := h.read(stSvc, sessionID, "", 1, time.Time{})
		Expect(page1.Events).To(HaveLen(1))
		Expect(page1.Completeness).To(Equal(sessiontranscript.CompletenessTruncated))

		page2 := h.read(stSvc, sessionID, page1.Events[0].MessageID, 1, time.Time{})
		Expect(page2.Events).To(BeEmpty(), "nothing projectable exists below the cursor")
		Expect(page2.Completeness).To(Equal(sessiontranscript.CompletenessComplete),
			"an empty truncated page strands the walk; empty complete is the honest terminal page")
	})

	It("UT-AF-2950-005e [SC-4a]: a state-only entry occupies no window slot (single-read completeness)", func() {
		// [S, A] tail=1 must serve [A] COMPLETE — S is not a window
		// occupant. A slot-occupying S yields [A] TRUNCATED.
		sessionID := h.createSession()
		h.append(sessionID, "inv-s", cursorBase)
		h.append(sessionID, "inv-1", cursorBase.Add(time.Second), text("a"))
		stSvc := h.transcript()

		page := h.read(stSvc, sessionID, "", 1, time.Time{})
		Expect(ids(page)).To(HaveLen(1), "the state-only entry projects nothing")
		Expect(page.Completeness).To(Equal(sessiontranscript.CompletenessComplete),
			"a state-only entry occupies no window slot: A is the only servable event and the page is terminal")
	})

	It("UT-AF-2950-005f [SC-4a]: a non-projecting event leading a truncated window does not break the walk", func() {
		// Window [N, P2] tail=2 → wire [P2]; the continuation key is the
		// wire's oldest message_id; next page [P0] complete. Nothing is
		// skipped: N has no wire shape to lose.
		sessionID := h.createSession()
		h.append(sessionID, "inv-1", cursorBase, text("p0"))
		h.append(sessionID, "inv-n", cursorBase.Add(time.Second), nilParts2()...)
		h.append(sessionID, "inv-1", cursorBase.Add(2*time.Second), text("p2"))
		stSvc := h.transcript()

		full := ids(h.read(stSvc, sessionID, "", 10, time.Time{}))
		Expect(full).To(HaveLen(2), "p0 and p2; the all-nil event projects nothing")

		page1 := h.read(stSvc, sessionID, "", 2, time.Time{})
		Expect(ids(page1)).To(HaveLen(1), "the non-projecting leader adds no wire events")
		Expect(page1.Completeness).To(Equal(sessiontranscript.CompletenessTruncated))

		page2 := h.read(stSvc, sessionID, page1.Events[0].MessageID, 2, time.Time{})
		Expect(ids(page2)).To(Equal(map[string]string{idOf(full, "p0"): "p0"}),
			"the walk continues past the non-projecting leader without loss")
		Expect(page2.Completeness).To(Equal(sessiontranscript.CompletenessComplete))
	})

	It("UT-AF-2950-005g [SC-4a]: a plain read skips state-only entries in the window (shared #2903 path)", func() {
		// The non-cursor read shares the window composition; [A, S, C]
		// tail=2 must serve [A, C] complete — a slot-occupying S serves
		// [C] truncated instead.
		sessionID := h.createSession()
		h.append(sessionID, "inv-1", cursorBase, text("a"))
		h.append(sessionID, "inv-s", cursorBase.Add(time.Second))
		h.append(sessionID, "inv-1", cursorBase.Add(2*time.Second), text("c"))
		stSvc := h.transcript()
		full := ids(h.read(stSvc, sessionID, "", 10, time.Time{}))

		page := h.read(stSvc, sessionID, "", 2, time.Time{})
		Expect(ids(page)).To(Equal(map[string]string{
			idOf(full, "a"): "a",
			idOf(full, "c"): "c",
		}), "the state-only entry consumes no window slot on the plain read")
		Expect(page.Completeness).To(Equal(sessiontranscript.CompletenessComplete))
	})
})
