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
	"sigs.k8s.io/controller-runtime/pkg/client"
	"strconv"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	v1alpha1 "github.com/jordigilh/kubernaut/api/investigationsession/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/session"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/sessiontranscript"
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
		k8s client.Client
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
		k8s = newFakeClient(scheme)
		svc = session.NewCRDSessionService(adksession.InMemoryService(), k8s, scheme, "test-ns",
			session.WithAPIReader(k8s))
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

	It("IT-AF-2903-OWNER-010 [CodeRabbit round-5 proof]: an ambiguous terminal write that didn't land reconciles via retry — one gauge move, no double-count", func() {
		// Scenario-B proof for the unresolved-commit recovery (r5024911353):
		// an ambiguous status write that did NOT land triggers the optimistic
		// gauge move; the caller's retry then succeeds and its own
		// moveSessionGauge must be a NO-OP (the entry already holds the
		// target). End state: gauge correct, exactly one move per phase.
		gauge := prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "sessions_test_010"}, []string{"phase"})
		testScheme := newScheme()
		testK8s := newFakeClient(testScheme)
		testSvc := session.NewCRDSessionService(
			adksession.InMemoryService(), testK8s, testScheme, "test-ns",
			session.WithSessionsActive(gauge),
			session.WithAPIReader(testK8s),
		)

		// Create a session: registers sessionPhases[crdName] = Active and
		// increments the Active gauge. With an explicit SessionID,
		// crdName == sessionID, so MoveSessionGaugeForTest's key matches.
		createCtx := auth.WithUserIdentity(ctx, &auth.UserIdentity{Username: "alice@corp", Groups: []string{"sre"}})
		createCtx = session.WithCreateContext(createCtx, &session.CreateContext{TaskID: "task-010"})
		_, err := testSvc.Create(createCtx, &adksession.CreateRequest{AppName: "kubernaut", UserID: "alice@corp", SessionID: "sess-010-test"})
		Expect(err).NotTo(HaveOccurred())

		readGauge := func(phase string) float64 {
			var m dto.Metric
			_ = gauge.WithLabelValues(phase).Write(&m)
			return m.GetGauge().GetValue()
		}
		Expect(readGauge(string(v1alpha1.SessionPhaseActive))).To(Equal(1.0),
			"Create registered the session as Active")

		// Phase B (optimistic move): the ambiguous recovery moves the gauge
		// from Active to Failed — the entry holds Active (the commit-time
		// from-phase), so the value check passes and the move fires.
		testSvc.MoveSessionGaugeForTest("sess-010-test", v1alpha1.SessionPhaseActive, v1alpha1.SessionPhaseFailed)
		Expect(readGauge(string(v1alpha1.SessionPhaseActive))).To(Equal(0.0))
		Expect(readGauge(string(v1alpha1.SessionPhaseFailed))).To(Equal(1.0),
			"the optimistic move advanced the gauge to Failed")

		// Phase C (retry): the caller's retry performs the same
		// Active→Failed move. The entry already holds Failed (from the
		// optimistic move), so the value check makes this a NO-OP —
		// no double-count.
		testSvc.MoveSessionGaugeForTest("sess-010-test", v1alpha1.SessionPhaseActive, v1alpha1.SessionPhaseFailed)
		Expect(readGauge(string(v1alpha1.SessionPhaseFailed))).To(Equal(1.0),
			"the retry's move is a no-op: the entry already holds Failed, so the value check prevents a double-count")
		Expect(readGauge(string(v1alpha1.SessionPhaseActive))).To(Equal(0.0),
			"the Active count stays at zero — exactly one move per phase transition")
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
		appendEvent(sessionID, "alice@corp", "inv-1", base)                   // E0(T)
		appendEvent(sessionID, "alice@corp", "inv-x", base.Add(-time.Minute)) // X(T-1), out-of-order append
		appendEvent(sessionID, "alice@corp", "inv-1", base)                   // E1(T), same tie group as E0

		result, err := svc.GetTranscript(ctx, session.TranscriptRequest{
			SessionID: sessionID, UserID: "alice@corp",
			NumRecentEvents: 1, After: base,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Events).To(HaveLen(1), "tail=1 keeps exactly the most recent floor-passing event")
		Expect(result.Truncated).To(BeTrue(),
			"E0 qualifies for the inclusive after=T floor; cutting it from the tail window must be visible, never silent")
		ooCutKey := "inv-1\x1f" + strconv.FormatInt(base.UTC().UnixNano(), 10)
		Expect(result.SeqOffsets).To(HaveKeyWithValue(ooCutKey, 1),
			"E1's numbering carries E0's group-base so its message_id cannot collide with E0's live key")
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

	It("IT-AF-2903-OWNER-007 [round-3 end-to-end]: the real store through the real projection derives one message_id across tail sizes", func() { // Integration of the two halves the round-3 fix spans: the real
		// CRDSessionService.GetTranscript (windowing + SeqOffsets) feeding
		// the real crdSessionSource and sessiontranscript Service.Read
		// (projection numbering). A cut tie group must yield the SAME
		// message_id for E1 at tail=1 and tail=2 — the parity the pinned
		// spec's "stable across reads" sentence claims.
		sessionID := createSession("alice@corp")
		base := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
		appendEvent(sessionID, "alice@corp", "inv-1", base) // E0: live seq 0
		appendEvent(sessionID, "alice@corp", "inv-1", base) // E1: live seq 1

		stSvc, err := sessiontranscript.NewService(sessiontranscript.Dependencies{
			Source:     sessiontranscript.NewCRDSessionSource(svc),
			Authorizer: allowAllAuthorizer{},
			Auditor:    nopAuditor{},
			Logger:     logr.Discard(),
		})
		Expect(err).NotTo(HaveOccurred())

		narrow, err := stSvc.Read(ctx, "alice@corp", []string{"sre"}, sessiontranscript.Query{SessionID: sessionID, Tail: 1})
		Expect(err).NotTo(HaveOccurred())
		Expect(narrow.Events).To(HaveLen(1))
		Expect(narrow.Completeness).To(Equal(sessiontranscript.CompletenessTruncated))

		wide, err := stSvc.Read(ctx, "alice@corp", []string{"sre"}, sessiontranscript.Query{SessionID: sessionID, Tail: 2})
		Expect(err).NotTo(HaveOccurred())
		Expect(wide.Events).To(HaveLen(2))
		Expect(wide.Completeness).To(Equal(sessiontranscript.CompletenessComplete))

		Expect(narrow.Events[0].MessageID).To(Equal(wide.Events[1].MessageID),
			"E1 carries one message_id in every read — the end-to-end floor-then-tail + offset chain, not two halves")
		Expect(wide.Events[0].MessageID).NotTo(Equal(wide.Events[1].MessageID))
	})

	It("IT-AF-2903-OWNER-008 [CodeRabbit round-4]: retention deletion ends replay; terminal-phase sessions stay readable while retained", func() {
		// The production sequence (#2908 CodeRabbit r5018750457,
		// owner-ruled enforcement): the TTL reconciler keeps a terminal
		// session readable while retained (DD-AF-024 ruling 2), then
		// deletes the CRD and calls PruneTerminalEntries — the prune's
		// not-found branch is the retention-deletion event and must drop
		// the process-local read-eligibility state so replay fails
		// closed not_found, matching the pinned spec.
		sessionID := createSession("alice@corp")
		base := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
		appendEvent(sessionID, "alice@corp", "inv-1", base)
		Expect(svc.MaterializeCRD(ctx, sessionID, v1alpha1.ObjectRef{Name: "rr-2908", Namespace: "test-ns"})).To(Succeed())

		// Terminal but retained, through the REAL statemachine path:
		// UpdatePhase transitions Active→Failed and must keep the read
		// working (ruling 2) AND keep the crdIndex entry — it is the
		// deletion watcher the sweep needs (OCR round-4 fifth pass);
		// otherwise the retention wipe below is unreachable for sessions
		// that went terminal through the statemachine.
		Expect(svc.UpdatePhase(ctx, sessionID, v1alpha1.SessionPhaseFailed, "test terminal", "alice@corp")).To(Succeed())
		owner, err := svc.ResolveOwner(ctx, sessionID)
		Expect(err).NotTo(HaveOccurred(), "a terminal-phase session stays readable while retained")
		Expect(owner).To(Equal("alice@corp"))
		result, err := svc.GetTranscript(ctx, session.TranscriptRequest{SessionID: sessionID, UserID: "alice@corp"})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Events).To(HaveLen(1))

		// Retention deletion: CRD deleted first, then the sweep (the TTL
		// reconciler's call order, ttl.go).
		var list v1alpha1.InvestigationSessionList
		Expect(k8s.List(ctx, &list)).To(Succeed())
		Expect(list.Items).To(HaveLen(1))
		crd := list.Items[0]
		Expect(k8s.Delete(ctx, &crd)).To(Succeed())
		Expect(svc.PruneTerminalEntries(ctx)).To(Equal(1))

		_, err = svc.ResolveOwner(ctx, sessionID)
		Expect(err).To(HaveOccurred(), "retention deletion must end owner resolution (fail closed not_found)")
		_, err = svc.GetTranscript(ctx, session.TranscriptRequest{SessionID: sessionID, UserID: "alice@corp"})
		Expect(err).To(HaveOccurred(), "retention deletion must end replay (fail closed not_found)")
	})

	It("IT-AF-2903-OWNER-009 [OCR round-4]: an unmaterialized active session survives the prune sweep", func() {
		// CRD creation is deferred until MaterializeCRD; an active session
		// that never produced an RR has a crdIndex entry but no CRD, so the
		// sweep's not-found branch fires for it. That must NOT be read as a
		// retention deletion: owner resolution and the transcript read keep
		// working for the live session.
		sessionID := createSession("alice@corp")
		base := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
		appendEvent(sessionID, "alice@corp", "inv-1", base)

		Expect(svc.PruneTerminalEntries(ctx)).To(Equal(0),
			"the deferred-CRD state of a live session is never swept: not-found here is expected, not a deletion")

		owner, err := svc.ResolveOwner(ctx, sessionID)
		Expect(err).NotTo(HaveOccurred(), "an unmaterialized active session must not lose its owner resolution")
		Expect(owner).To(Equal("alice@corp"))
		result, err := svc.GetTranscript(ctx, session.TranscriptRequest{SessionID: sessionID, UserID: "alice@corp"})
		Expect(err).NotTo(HaveOccurred(), "an unmaterialized active session must not lose its transcript read")
		Expect(result.Events).To(HaveLen(1))
	})
})

type allowAllAuthorizer struct{}

func (allowAllAuthorizer) Check(context.Context, string, []string, string) (bool, error) {
	return true, nil
}

type nopAuditor struct{}

func (nopAuditor) Emit(context.Context, *audit.Event) {}
