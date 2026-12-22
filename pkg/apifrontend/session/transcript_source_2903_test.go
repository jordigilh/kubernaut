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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/adk/v2/model"
	adksession "google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/session"
	"strconv"
)

// IT-AF-2903-OWNER: the CRDSessionService owner-resolution and filtered
// transcript seams backing the Console session-transcript read (#2903,
// BR-INTERACTIVE-013, AC-6/CC7.2). Real InMemoryService delegate and fake
// client; no session-store mocks.
var _ = Describe("IT-AF-2903-OWNER: CRDSessionService transcript seams (#2903)", func() {
	var (
		svc *session.CRDSessionService
		dec *session.ServiceDecorator
		ctx context.Context
	)

	createSession := func(username string) string {
		createCtx := auth.WithUserIdentity(ctx, &auth.UserIdentity{Username: username, Groups: []string{"sre"}})
		createCtx = session.WithCreateContext(createCtx, &session.CreateContext{TaskID: "task-2903"})
		resp, err := dec.Create(createCtx, &adksession.CreateRequest{AppName: "kubernaut", UserID: username})
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		return resp.Session.ID()
	}

	BeforeEach(func() {
		scheme := newScheme()
		k8s := newFakeClient(scheme)
		svc = session.NewCRDSessionService(adksession.InMemoryService(), k8s, scheme, "test-ns")
		dec = session.NewServiceDecorator(svc)
		ctx = context.Background()
	})

	appendEvent := func(sessionID, username, inv string, ts time.Time) {
		getResp, err := svc.Get(ctx, &adksession.GetRequest{AppName: "kubernaut", UserID: username, SessionID: sessionID})
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		evt := adksession.NewEvent(ctx, inv)
		evt.LLMResponse = model.LLMResponse{Content: &genai.Content{Role: "model", Parts: []*genai.Part{{Text: "turn at " + ts.Format(time.RFC3339)}}}}
		evt.Timestamp = ts
		ExpectWithOffset(1, svc.AppendEvent(ctx, getResp.Session, evt)).To(Succeed())
	}

	It("IT-AF-2903-OWNER-001 [AC-6]: ResolveOwner returns the creating user's identity", func() {
		sessionID := createSession("alice@corp")
		owner, err := svc.ResolveOwner(ctx, sessionID)
		Expect(err).NotTo(HaveOccurred())
		Expect(owner).To(Equal("alice@corp"))
	})

	It("IT-AF-2903-OWNER-002 [fail-closed]: an unknown session wraps adksession.ErrNotFound", func() {
		_, err := svc.ResolveOwner(ctx, "sess-never-created")
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("not found"), "the owner seam must fail closed with the store's not-found")
	})

	It("IT-AF-2903-OWNER-004 [CodeRabbit C]: a tail cut that splits a same-timestamp tie group marks the page truncated (exact-keys invalidity signal)", func() {
		sessionID := createSession("alice@corp")
		base := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
		// E0 and E1 share (invocation_id, timestamp): one tie group; E2 is newer.
		appendEvent(sessionID, "alice@corp", "inv-1", base)
		appendEvent(sessionID, "alice@corp", "inv-1", base)
		appendEvent(sessionID, "alice@corp", "inv-1", base.Add(time.Minute))

		// Complete window (tail=3): nothing cut, truncated=false — every
		// tie group in the page is complete, so exact-key stitching is
		// valid and the numbering matches the full-stream (live) numbering.
		result, err := svc.GetTranscript(ctx, session.TranscriptRequest{
			SessionID: sessionID, UserID: "alice@corp", NumRecentEvents: 3,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Truncated).To(BeFalse(), "a window containing every stored event is complete")

		// Split (tail=2): the cut drops E0, and SeqOffsets carries E0's
		// group-base advance so E1 keeps its live numbering (sequence 1,
		// not a restart at 0); the truncated flag marks the page's
		// exact-keys as invalid for the console's unkeyed-append rule.
		cutKey := "inv-1\x1f" + strconv.FormatInt(base.UTC().UnixNano(), 10)
		result, err = svc.GetTranscript(ctx, session.TranscriptRequest{
			SessionID: sessionID, UserID: "alice@corp", NumRecentEvents: 2,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Events).To(HaveLen(2))
		Expect(result.SeqOffsets).To(HaveKeyWithValue(cutKey, 1),
			"the split tie group keeps live numbering: the dropped E0 advances E1's sequence base")
		Expect(result.Truncated).To(BeTrue(),
			"a tail cut of floor-passing events is always visible — the window is composed floor-then-tail over the full store")

		// Smaller-tail retry (tail=1): the documented over-budget retry
		// shape — still flagged, and E2 survives with its own group
		// unaffected by the cut tie group.
		result, err = svc.GetTranscript(ctx, session.TranscriptRequest{
			SessionID: sessionID, UserID: "alice@corp", NumRecentEvents: 1,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Events).To(HaveLen(1))
		Expect(result.Truncated).To(BeTrue())
	})

	It("IT-AF-2903-OWNER-003 [SI-10]: GetTranscript applies the inclusive floor first, then the tail window, and reports truncation", func() {
		sessionID := createSession("alice@corp")
		base := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
		for i := 0; i < 5; i++ {
			appendEvent(sessionID, "alice@corp", "inv-1", base.Add(time.Duration(i)*time.Minute))
		}

		// Tail window over the full store: the 3 most recent events are
		// minutes 2,3,4.
		result, err := svc.GetTranscript(ctx, session.TranscriptRequest{
			SessionID: sessionID, UserID: "alice@corp", NumRecentEvents: 3,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Events).To(HaveLen(3))
		Expect(result.Truncated).To(BeTrue(), "the tail window cut 2 older events")

		// Floor first, then tail: floor=minute 3 keeps minutes 3,4; the
		// tail=3 bound admits both, so nothing was cut.
		result, err = svc.GetTranscript(ctx, session.TranscriptRequest{
			SessionID: sessionID, UserID: "alice@corp",
			NumRecentEvents: 3, After: base.Add(3 * time.Minute),
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Events).To(HaveLen(2), "floor-then-tail composition over the full store")

		// A window that cuts only floor-older events is not truncated.
		result, err = svc.GetTranscript(ctx, session.TranscriptRequest{
			SessionID: sessionID, UserID: "alice@corp",
			NumRecentEvents: 2, After: base.Add(4 * time.Minute),
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Events).To(HaveLen(1))
		Expect(result.Truncated).To(BeFalse(), "cut events below the floor do not mark the page truncated")

		// The exported seam guards its own tail bound: a non-positive
		// value must never reach the window arithmetic (#2908 OCR gate).
		result, err = svc.GetTranscript(ctx, session.TranscriptRequest{
			SessionID: sessionID, UserID: "alice@corp", NumRecentEvents: -1,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Events).To(HaveLen(5),
			"a non-positive tail clamps to the default window bound instead of panicking")
	})

	It("IT-AF-2903-OWNER-005 [CodeRabbit round-3]: an out-of-order append cannot silently drop a floor-qualifying tie-group sibling", func() {
		// The pinned ADK store applies its tail window BEFORE the after
		// floor and assumes sorted appends; with the counterexample
		// E0(T), X(T-1), E1(T) (E0/E1 one tie group) the delegated
		// tail+1 probe returned E1 alone with truncated=false and E1's
		// projected sequence restarted at 0 — E0's live message_id
		// (#2908 CodeRabbit round-3). GetTranscript must therefore fetch
		// the full store and apply floor-then-tail client-side: the
		// floor-qualifying E0 is visible to the cut, so the page is
		// marked truncated and E1's numbering carries E0's group-base.
		sessionID := createSession("alice@corp")
		base := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
		appendEvent(sessionID, "alice@corp", "inv-1", base)                    // E0(T)
		appendEvent(sessionID, "alice@corp", "inv-x", base.Add(-time.Minute)) // X(T-1), out-of-order append
		appendEvent(sessionID, "alice@corp", "inv-1", base)                    // E1(T), same tie group as E0

		result, err := svc.GetTranscript(ctx, session.TranscriptRequest{
			SessionID: sessionID, UserID: "alice@corp",
			NumRecentEvents: 1, After: base,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Events).To(HaveLen(1), "tail=1 keeps exactly the most recent floor-passing event")
		Expect(result.Truncated).To(BeTrue(),
			"E0 qualifies for the inclusive after=T floor; cutting it from the tail window must be visible, never silent")
	})

	It("IT-AF-2903-OWNER-006 [CodeRabbit round-3]: a cut tie group keeps live numbering (dropped-head group-base offset)", func() {
		// Parity requirement (#2908 CodeRabbit round-3): a stored event
		// must carry one message_id in every read. The live bridge
		// numbers tie-group parts from the group's full base
		// (groupBase, event_bridge.go); the replay must number E1 from
		// the base E0 consumed (offset 1), not restart at 0, so tail=1
		// and tail=3 derive the same composite.
		sessionID := createSession("alice@corp")
		base := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
		appendEvent(sessionID, "alice@corp", "inv-1", base) // E0: live seq 0
		appendEvent(sessionID, "alice@corp", "inv-1", base) // E1: live seq 1

		narrow, err := svc.GetTranscript(ctx, session.TranscriptRequest{
			SessionID: sessionID, UserID: "alice@corp", NumRecentEvents: 1,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(narrow.Truncated).To(BeTrue())

		// The cut E0 must contribute its part count to the surviving
		// sibling's sequence base: E1's offset is 1 in the narrow read.
		key := "inv-1\x1f" + strconv.FormatInt(base.UTC().UnixNano(), 10)
		Expect(narrow.SeqOffsets).To(HaveKeyWithValue(key, 1),
			"the dropped head event advances the surviving tie-group sibling's sequence base, matching the live bridge")

		// Narrow (tail=1, E1 survives) and wide (tail=2, complete) must
		// derive the same numbering base for E1: the narrow read carries
		// offset 1, the wide read numbers E0's part 0, so both place E1
		// at sequence 1 — the live bridge's group-base.
		wide, err := svc.GetTranscript(ctx, session.TranscriptRequest{
			SessionID: sessionID, UserID: "alice@corp", NumRecentEvents: 2,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(wide.Truncated).To(BeFalse())
	})
})
