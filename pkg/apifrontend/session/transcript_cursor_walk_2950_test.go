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
	"context"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/adk/v2/model"
	adksession "google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/session"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/sessiontranscript"
)

// UT-AF-2950-WALK: end-to-end backward-paging walk over the real store
// through the real projection (#2950, BR-INTERACTIVE-013 amendment).
// Integration of the two halves the cursor spans: the real
// CRDSessionService.GetTranscript (cursor resolution + windowing) feeding
// the real crdSessionSource and sessiontranscript Service.Read
// (projection numbering). The stitched pages' message_id sets must equal
// the full read's set exactly — the parity the #2908 stability amendment
// guarantees within a page, extended across page boundaries.
var _ = Describe("UT-AF-2950-WALK: backward-paging walk parity (#2950)", func() {
	var (
		svc *session.CRDSessionService
		dec *session.ServiceDecorator
		ctx context.Context
	)

	createSession := func(username string) string {
		createCtx := auth.WithUserIdentity(ctx, &auth.UserIdentity{Username: username, Groups: []string{"sre"}})
		createCtx = session.WithCreateContext(createCtx, &session.CreateContext{TaskID: "task-2950w"})
		resp, err := dec.Create(createCtx, &adksession.CreateRequest{AppName: "kubernaut", UserID: username})
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		return resp.Session.ID()
	}

	appendEventParts := func(sessionID, username, inv string, ts time.Time, parts ...*genai.Part) {
		getResp, err := svc.Get(ctx, &adksession.GetRequest{AppName: "kubernaut", UserID: username, SessionID: sessionID})
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		evt := adksession.NewEvent(ctx, inv)
		evt.LLMResponse = model.LLMResponse{Content: &genai.Content{Role: "model", Parts: parts}}
		evt.Timestamp = ts
		ExpectWithOffset(1, svc.AppendEvent(ctx, getResp.Session, evt)).To(Succeed())
	}

	text := func(s string) *genai.Part { return &genai.Part{Text: s} }

	newTranscriptService := func() *sessiontranscript.Service {
		stSvc, err := sessiontranscript.NewService(sessiontranscript.Dependencies{
			Source:     sessiontranscript.NewCRDSessionSource(svc),
			Authorizer: &allowAllAuthorizer2950{},
			Logger:     logr.Discard(),
		})
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		return stSvc
	}

	readPage := func(stSvc *sessiontranscript.Service, sessionID, cursor string, tail int) sessiontranscript.Page {
		page, err := stSvc.Read(ctx, "alice@corp", nil, sessiontranscript.Query{
			SessionID: sessionID, Tail: tail, Cursor: cursor,
		})
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		return page
	}

	collect := func(page sessiontranscript.Page) map[string]string {
		ids := make(map[string]string, len(page.Events))
		for _, evt := range page.Events {
			ids[evt.MessageID] = evt.Text
		}
		return ids
	}

	// idOfText looks up the message_id a full read assigned to one text.
	idOfText := func(full map[string]string, txt string) string {
		for id, t := range full {
			if t == txt {
				return id
			}
		}
		return ""
	}

	BeforeEach(func() {
		scheme := newScheme()
		k8s := newFakeClient(scheme)
		svc = session.NewCRDSessionService(adksession.InMemoryService(), k8s, scheme, "test-ns",
			session.WithAPIReader(k8s))
		dec = session.NewServiceDecorator(svc)
		ctx = context.Background()
	})

	It("UT-AF-2950-002b [SC-2/SC-4a]: stitched cursor pages equal the full read (disjoint union, identical ids and texts)", func() {
		sessionID := createSession("alice@corp")
		base := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
		for i := 0; i < 12; i++ {
			appendEventParts(sessionID, "alice@corp", "inv-1", base.Add(time.Duration(i)*time.Minute),
				text("turn "+string(rune('a'+i))))
		}
		stSvc := newTranscriptService()

		full := collect(readPage(stSvc, sessionID, "", 12))
		Expect(full).To(HaveLen(12))

		walked := make(map[string]string, 12)
		cursor := ""
		pages := 0
		for {
			page := readPage(stSvc, sessionID, cursor, 5)
			for id, txt := range collect(page) {
				Expect(walked).NotTo(HaveKey(id), "pages must be disjoint: id %q served twice", id)
				walked[id] = txt
			}
			pages++
			if page.Completeness != sessiontranscript.CompletenessTruncated || len(page.Events) == 0 {
				break
			}
			cursor = page.Events[0].MessageID
			Expect(pages).To(BeNumerically("<", 10), "the walk must terminate")
		}
		Expect(walked).To(Equal(full), "the stitched walk must reproduce the full read exactly: identical ids, identical texts")
	})

	It("UT-AF-2950-003b [SC-2]: nil parts and page-edge tie-group splits keep one message_id per part", func() {
		sessionID := createSession("alice@corp")
		base := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
		// Tie group at base: E0 [nil, "a"] (nil consumes seq 0, text seq 1),
		// E1 ["b"] (seq 2); then a newer event below the first page.
		appendEventParts(sessionID, "alice@corp", "inv-1", base, nil, text("a"))
		appendEventParts(sessionID, "alice@corp", "inv-1", base, text("b"))
		appendEventParts(sessionID, "alice@corp", "inv-1", base.Add(time.Minute), text("c"))
		stSvc := newTranscriptService()

		full := collect(readPage(stSvc, sessionID, "", 5))
		Expect(full).To(HaveLen(3), "nil contributes no event; a, b, c do")

		// Page 1 (tail=1): [c], truncated. Cursor = c's id.
		page1 := readPage(stSvc, sessionID, "", 1)
		Expect(page1.Completeness).To(Equal(sessiontranscript.CompletenessTruncated))
		page2 := readPage(stSvc, sessionID, page1.Events[0].MessageID, 5)
		expected := make(map[string]string, 2)
		for id, txt := range full {
			if txt == "a" || txt == "b" {
				expected[id] = txt
			}
		}
		Expect(collect(page2)).To(Equal(expected),
			"the tie-group page below the edge must carry the full read's ids (nil slot consumed seq 0, so a=seq1, b=seq2)")
		Expect(page2.Completeness).To(Equal(sessiontranscript.CompletenessComplete))
	})

	It("UT-AF-2950-004b [SC-2/SC-4a]: out-of-order appends partition exactly under the cursor walk", func() {
		// GetTranscript fetches full history precisely because appends can
		// arrive out of order (#2908); the cursor bound is positional over
		// that same stored order. The OLDEST-timestamp event is appended
		// LAST, so stored order and timestamp order disagree on every
		// window — an implementation that sorts by timestamp fails the
		// page-membership assertion below.
		sessionID := createSession("alice@corp")
		base := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
		appendEventParts(sessionID, "alice@corp", "inv-1", base, text("e0"))                    // stored 0
		appendEventParts(sessionID, "alice@corp", "inv-1", base.Add(time.Minute), text("e1"))   // stored 1
		appendEventParts(sessionID, "alice@corp", "inv-1", base.Add(2*time.Minute), text("e2")) // stored 2
		appendEventParts(sessionID, "alice@corp", "inv-x", base.Add(-time.Minute), text("x"))   // stored 3, oldest ts
		stSvc := newTranscriptService()

		full := collect(readPage(stSvc, sessionID, "", 10))
		Expect(full).To(HaveLen(4))

		// Page 1 (tail=2, stored order): [e2, x]. A timestamp-ordered
		// implementation would serve [e1, e2] instead — x unreachable.
		page1 := readPage(stSvc, sessionID, "", 2)
		textsOf := func(page sessiontranscript.Page) []string {
			texts := make([]string, 0, len(page.Events))
			for _, evt := range page.Events {
				texts = append(texts, evt.Text)
			}
			return texts
		}
		Expect(textsOf(page1)).To(Equal([]string{"e2", "x"}),
			"the tail window follows STORED order, so the out-of-order x is in the newest window")
		Expect(page1.Completeness).To(Equal(sessiontranscript.CompletenessTruncated))

		walked := make(map[string]string, 4)
		cursor := ""
		pages := 0
		for {
			page := readPage(stSvc, sessionID, cursor, 2)
			for id, txt := range collect(page) {
				Expect(walked).NotTo(HaveKey(id), "pages must be disjoint: id %q served twice", id)
				walked[id] = txt
			}
			pages++
			Expect(pages).To(BeNumerically("<", 10), "the walk must terminate")
			if page.Completeness != sessiontranscript.CompletenessTruncated || len(page.Events) == 0 {
				break
			}
			cursor = page.Events[0].MessageID
		}
		Expect(walked).To(Equal(full), "the out-of-order store must partition exactly: identical ids, identical texts")
	})

	It("UT-AF-2950-003c [SC-2]: a mid-tie-group cursor boundary keeps the below page's numbering equal to the full read", func() {
		// Ensemble HIGH probe (ocr run2): the claimed divergence needs the
		// below page to serve tie-group parts whose stored-order position
		// is NOT the group's prefix. The cursor bound is event-level, so
		// the below page can only ever contain the group's stored-order
		// PREFIX events — prefix numbering equals absolute numbering. This
		// cell pins that with a boundary event mid-group and a multi-part
		// boundary event.
		sessionID := createSession("alice@corp")
		base := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
		// Tie group G: E0 (2 parts: a0, a1), E1 (2 parts: b0, b1) — same
		// invocation and nanosecond timestamp; then a newer standalone event.
		appendEventParts(sessionID, "alice@corp", "inv-g", base, text("a0"), text("a1"))
		appendEventParts(sessionID, "alice@corp", "inv-g", base, text("b0"), text("b1"))
		appendEventParts(sessionID, "alice@corp", "inv-n", base.Add(time.Minute), text("n"))
		stSvc := newTranscriptService()

		full := collect(readPage(stSvc, sessionID, "", 10))
		Expect(full).To(HaveLen(5), "a0, a1, b0, b1, n")

		// Cursor = b0's id (E1 is the group's SECOND event — a mid-group
		// boundary). Below page: [E0, n-less...] — events strictly below E1
		// = E0 only; a0/a1 keep the full read's ids (group prefix, seq 0/1).
		b0ID := ""
		for id, txt := range full {
			if txt == "b0" {
				b0ID = id
			}
		}
		Expect(b0ID).NotTo(BeEmpty())
		pageBelow := readPage(stSvc, sessionID, b0ID, 10)
		expected := make(map[string]string, 2)
		for id, txt := range full {
			if txt == "a0" || txt == "a1" {
				expected[id] = txt
			}
		}
		Expect(collect(pageBelow)).To(Equal(expected),
			"the mid-group boundary serves the group's stored-order prefix with the full read's ids")
		Expect(pageBelow.Completeness).To(Equal(sessiontranscript.CompletenessComplete))

		// Cursor = a1's id (the boundary event's SECOND part): the bound is
		// event-level, so a0 (same event, earlier part) is excluded too —
		// nothing remains below, an honest empty complete page.
		a1ID := ""
		for id, txt := range full {
			if txt == "a1" {
				a1ID = id
			}
		}
		pageEmpty := readPage(stSvc, sessionID, a1ID, 10)
		Expect(pageEmpty.Events).To(BeEmpty())
		Expect(pageEmpty.Completeness).To(Equal(sessiontranscript.CompletenessComplete))
	})

	// appendStateOnly stores a nil-Content (state-only) event: zero parts,
	// projects nothing, consumes no sequence.
	appendStateOnly := func(sessionID, inv string, ts time.Time) {
		getResp, err := svc.Get(ctx, &adksession.GetRequest{AppName: "kubernaut", UserID: "alice@corp", SessionID: sessionID})
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		evt := adksession.NewEvent(ctx, inv)
		evt.Timestamp = ts
		ExpectWithOffset(1, svc.AppendEvent(ctx, getResp.Session, evt)).To(Succeed())
	}

	// appendAllNil stores a non-nil-Content event whose every part is nil:
	// projects nothing but CONSUMES sequence slots (the #2908 nil-part
	// numbering contract).
	appendAllNil := func(sessionID, inv string, ts time.Time, slots int) {
		getResp, err := svc.Get(ctx, &adksession.GetRequest{AppName: "kubernaut", UserID: "alice@corp", SessionID: sessionID})
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		evt := adksession.NewEvent(ctx, inv)
		parts := make([]*genai.Part, slots)
		evt.LLMResponse = model.LLMResponse{Content: &genai.Content{Role: "model", Parts: parts}}
		evt.Timestamp = ts
		ExpectWithOffset(1, svc.AppendEvent(ctx, getResp.Session, evt)).To(Succeed())
	}

	// walkAll drives the walk to completion; perPage (may be nil) observes
	// each served page. P5's invariant rides the cells: every non-terminal
	// page serves at most one event (tail=1), the terminal page may be
	// empty-complete.
	walkAll := func(stSvc *sessiontranscript.Service, sessionID string, tail int, perPage func(sessiontranscript.Page)) map[string]string {
		walked := make(map[string]string)
		cursor := ""
		for pages := 0; ; {
			page := readPage(stSvc, sessionID, cursor, tail)
			for id, txt := range collect(page) {
				ExpectWithOffset(1, walked).NotTo(HaveKey(id), "pages must be disjoint: id %q served twice", id)
				walked[id] = txt
			}
			if perPage != nil {
				perPage(page)
			}
			pages++
			ExpectWithOffset(1, pages).To(BeNumerically("<", 10), "the walk must terminate")
			if page.Completeness != sessiontranscript.CompletenessTruncated || len(page.Events) == 0 {
				return walked
			}
			cursor = page.Events[0].MessageID
		}
	}

	atMostOneEventPerPage := func(page sessiontranscript.Page) {
		if page.Completeness == sessiontranscript.CompletenessTruncated {
			ExpectWithOffset(1, page.Events).To(HaveLen(1),
				"tail=1: every non-terminal walk page serves at most one event")
		}
	}

	It("UT-AF-2950-005b [SC-4a]: a walk across a state-only event terminates and reaches every projectable event", func() {
		// P1 (RED at base): a nil-Content event must not occupy a window
		// slot — with [A, S(state-only), C] and tail=1, a slot-occupying S
		// strands page 2 as an empty truncated page with no continuation
		// key.
		sessionID := createSession("alice@corp")
		base := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
		appendEventParts(sessionID, "alice@corp", "inv-1", base, text("a"))
		appendStateOnly(sessionID, "inv-s", base.Add(time.Second))
		appendEventParts(sessionID, "alice@corp", "inv-1", base.Add(2*time.Second), text("c"))
		stSvc := newTranscriptService()

		full := collect(readPage(stSvc, sessionID, "", 10))
		Expect(full).To(HaveLen(2), "a and c; the state-only event projects nothing")
		walked := walkAll(stSvc, sessionID, 1, atMostOneEventPerPage)
		Expect(walked).To(Equal(full), "the walk must reach every projectable event across the state-only event")
	})

	It("UT-AF-2950-005c [SC-4a]: a walk across an all-nil-parts event terminates with the full read's ids", func() {
		// P2 (RED at base): an all-nil event consumes sequence slots, so it
		// cannot be excluded from the window; the cut must collapse to the
		// last projectable event so no truncated page is ever empty.
		sessionID := createSession("alice@corp")
		base := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
		appendEventParts(sessionID, "alice@corp", "inv-1", base, text("a"))
		appendAllNil(sessionID, "inv-n", base.Add(time.Second), 2) // own tie group
		appendEventParts(sessionID, "alice@corp", "inv-1", base.Add(2*time.Second), text("c"))
		stSvc := newTranscriptService()

		full := collect(readPage(stSvc, sessionID, "", 10))
		Expect(full).To(HaveLen(2), "a and c; the all-nil event projects nothing")
		walked := walkAll(stSvc, sessionID, 1, atMostOneEventPerPage)
		Expect(walked).To(Equal(full), "the walk must reach a and c with the full read's ids")
	})

	It("UT-AF-2950-005c-o [SC-2]: nil slots below a cut advance the group base (offsets accounting)", func() {
		// P2o (PIN, green at base): N shares A's tie group and lands BELOW
		// the page-2 cut, so A's sequence must be 2 (N's slots counted in
		// the offsets) — a regression in eventPartCount/offsets yields 0.
		sessionID := createSession("alice@corp")
		base := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
		appendAllNil(sessionID, "inv-1", base, 2) // same tie group as A
		appendEventParts(sessionID, "alice@corp", "inv-1", base, text("a"))
		appendEventParts(sessionID, "alice@corp", "inv-1", base.Add(time.Minute), text("c"))
		stSvc := newTranscriptService()

		full := collect(readPage(stSvc, sessionID, "", 10))
		Expect(full).To(HaveLen(2))
		Expect(full).To(HaveKey(sessiontranscript.MessageID("inv-1", base, 2)),
			"A's sequence must be 2: the all-nil sibling's slots below the cut advance the group base")
		walked := walkAll(stSvc, sessionID, 1, atMostOneEventPerPage)
		Expect(walked).To(Equal(full))
	})

	It("UT-AF-2950-005d [SC-4a]: a below-cursor set with no projectable events serves an honest empty complete page", func() {
		// P3 (RED at base): when NOTHING below the cursor projects, the
		// honest page is empty and complete — an empty truncated page has
		// no continuation key and strands the walk.
		sessionID := createSession("alice@corp")
		base := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
		appendAllNil(sessionID, "inv-n", base, 2)
		appendAllNil(sessionID, "inv-n", base.Add(time.Second), 2)
		appendEventParts(sessionID, "alice@corp", "inv-1", base.Add(2*time.Second), text("c"))
		stSvc := newTranscriptService()

		page1 := readPage(stSvc, sessionID, "", 1)
		Expect(page1.Events).To(HaveLen(1))
		Expect(page1.Completeness).To(Equal(sessiontranscript.CompletenessTruncated))

		page2 := readPage(stSvc, sessionID, page1.Events[0].MessageID, 1)
		Expect(page2.Events).To(BeEmpty(), "nothing projectable exists below the cursor")
		Expect(page2.Completeness).To(Equal(sessiontranscript.CompletenessComplete),
			"an empty truncated page strands the walk; empty complete is the honest terminal page")
	})

	It("UT-AF-2950-005e [SC-4a]: a state-only entry occupies no window slot (single-read completeness)", func() {
		// P6 (RED at base via the completeness flag): [S, A] tail=1 must
		// serve [A] COMPLETE — S is not a window occupant. At base the page
		// serves [A] TRUNCATED because S consumes the slot.
		sessionID := createSession("alice@corp")
		base := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
		appendStateOnly(sessionID, "inv-s", base)
		appendEventParts(sessionID, "alice@corp", "inv-1", base.Add(time.Second), text("a"))
		stSvc := newTranscriptService()

		page := readPage(stSvc, sessionID, "", 1)
		Expect(collect(page)).To(HaveLen(1), "the state-only entry projects nothing")
		Expect(page.Completeness).To(Equal(sessiontranscript.CompletenessComplete),
			"a state-only entry occupies no window slot: A is the only servable event and the page is terminal")
	})

	It("UT-AF-2950-005f [SC-4a]: a non-projecting event leading a truncated window does not break the walk", func() {
		// P4 (PIN, green at base): window [N, P2] tail=2 → wire [P2]; the
		// continuation key is the wire's oldest message_id; next page [P0]
		// complete. Nothing is skipped: N has no wire shape to lose.
		sessionID := createSession("alice@corp")
		base := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
		appendEventParts(sessionID, "alice@corp", "inv-1", base, text("p0"))
		appendAllNil(sessionID, "inv-n", base.Add(time.Second), 2)
		appendEventParts(sessionID, "alice@corp", "inv-1", base.Add(2*time.Second), text("p2"))
		stSvc := newTranscriptService()

		full := collect(readPage(stSvc, sessionID, "", 10))
		Expect(full).To(HaveLen(2), "p0 and p2; the all-nil event projects nothing")

		page1 := readPage(stSvc, sessionID, "", 2)
		Expect(collect(page1)).To(HaveLen(1), "the non-projecting leader adds no wire events")
		Expect(page1.Completeness).To(Equal(sessiontranscript.CompletenessTruncated))

		page2 := readPage(stSvc, sessionID, page1.Events[0].MessageID, 2)
		Expect(collect(page2)).To(Equal(map[string]string{
			idOfText(full, "p0"): "p0",
		}), "the walk continues past the non-projecting leader without loss")
		Expect(page2.Completeness).To(Equal(sessiontranscript.CompletenessComplete))
	})

	It("UT-AF-2950-005g [SC-4a]: a plain read skips state-only entries in the window (shared #2903 path)", func() {
		// R1 (RED at base): the non-cursor read shares the window
		// composition; [A, S, C] tail=2 must serve [A, C] complete — at
		// base S consumes a slot and the page serves [C] truncated.
		sessionID := createSession("alice@corp")
		base := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
		appendEventParts(sessionID, "alice@corp", "inv-1", base, text("a"))
		appendStateOnly(sessionID, "inv-s", base.Add(time.Second))
		appendEventParts(sessionID, "alice@corp", "inv-1", base.Add(2*time.Second), text("c"))
		stSvc := newTranscriptService()
		full := collect(readPage(stSvc, sessionID, "", 10))

		page := readPage(stSvc, sessionID, "", 2)
		Expect(collect(page)).To(Equal(map[string]string{
			idOfText(full, "a"): "a",
			idOfText(full, "c"): "c",
		}), "the state-only entry consumes no window slot on the plain read")
		Expect(page.Completeness).To(Equal(sessiontranscript.CompletenessComplete))
	})
})

type allowAllAuthorizer2950 struct{}

func (*allowAllAuthorizer2950) Check(context.Context, string, []string, string) (bool, error) {
	return true, nil
}
