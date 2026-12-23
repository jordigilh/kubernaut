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
	"errors"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/adk/v2/model"
	adksession "google.golang.org/adk/v2/session"
	"google.golang.org/genai"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	v1alpha1 "github.com/jordigilh/kubernaut/api/investigationsession/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/session"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/sessiontranscript"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// IT-AF-2903-OWNER: the CRDSessionService owner-resolution and filtered
// transcript seams backing the Console session-transcript read (#2903,
// BR-INTERACTIVE-013, AC-6/CC7.2). Real InMemoryService delegate and fake
// client; no session-store mocks.
var _ = Describe("IT-AF-2903-OWNER: CRDSessionService transcript seams (#2903)", func() {
	// Tail-default sync guard (ocr-gate round-16): the session package's
	// exported seam cannot import sessiontranscript (cycle via
	// crdSessionSource), so its default tail is a mirror constant. This
	// external test package MAY import sessiontranscript (test-only cycle),
	// pinning the mirror to the production default: tuning one without the
	// other fails here instead of silently diverging the handler's default
	// and GetTranscript's fallback.
	Expect(session.TranscriptDefaultTail).To(Equal(sessiontranscript.DefaultTailLimit),
		"session.TranscriptDefaultTail must mirror sessiontranscript.DefaultTailLimit")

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
	It("IT-AF-2903-OWNER-011 [CodeRabbit round-6]: ambiguous write + failed verification through the REAL UpdatePhase path — unresolved record immediately, retry reconciles with no double-count", func() {
		// End-to-end scenario-B probe (r5026982799): a status write that
		// fails transiently (not a conflict), then a verification read
		// that also fails transiently — driven through the real
		// UpdatePhase statemachine, not the gauge helper.
		gauge := prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "sessions_test_011"}, []string{"phase"})
		recorder := &recordingAuditor{}
		testScheme := newScheme()

		// Injection state: the status write fails transiently ONCE (the
		// ambiguous write); the NEXT read then fails transiently ONCE
		// (the failed verification). Counters are armed AFTER setup so
		// MaterializeCRD's own status write is not intercepted.
		statusFailures := 0
		verifyGetFailures := 0
		k8sAmb := fake.NewClientBuilder().
			WithScheme(testScheme).
			WithStatusSubresource(&v1alpha1.InvestigationSession{}).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					if statusFailures > 0 {
						statusFailures--
						return errors.New("etcd request timeout")
					}
					return c.SubResource(subResourceName).Update(ctx, obj, opts...)
				},
				Get: func(ctx context.Context, c client.WithWatch, key types.NamespacedName, obj client.Object, opts ...client.GetOption) error {
					if statusFailures == 0 && verifyGetFailures > 0 {
						verifyGetFailures--
						return errors.New("transient apiserver read error")
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}).Build()

		testSvc := session.NewCRDSessionService(
			adksession.InMemoryService(), k8sAmb, testScheme, "test-ns",
			session.WithSessionsActive(gauge),
			session.WithAuditor(recorder),
			session.WithAPIReader(k8sAmb),
		)
		testDec := session.NewServiceDecorator(testSvc)

		createCtx := auth.WithUserIdentity(ctx, &auth.UserIdentity{Username: "alice@corp", Groups: []string{"sre"}})
		createCtx = session.WithCreateContext(createCtx, &session.CreateContext{TaskID: "task-011"})
		_, err := testDec.Create(createCtx, &adksession.CreateRequest{AppName: "kubernaut", UserID: "alice@corp", SessionID: "sess-011-test"})
		Expect(err).NotTo(HaveOccurred())
		Expect(testSvc.MaterializeCRD(ctx, "sess-011-test", v1alpha1.ObjectRef{Name: "rr-011", Namespace: "test-ns"})).To(Succeed())

		// Arm the failure injections only now (setup is fully healthy).
		statusFailures = 1
		verifyGetFailures = 1

		readGauge := func(phase string) float64 {
			var m dto.Metric
			_ = gauge.WithLabelValues(phase).Write(&m)
			return m.GetGauge().GetValue()
		}
		Expect(readGauge(string(v1alpha1.SessionPhaseActive))).To(Equal(1.0))

		// Phase 1: the ambiguous transition. The status write fails
		// transiently and the verification read also fails — the
		// recovery records the gauge move and the audits IMMEDIATELY
		// with the degraded=unresolved marker (CodeRabbit round-5/6).
		err = testSvc.UpdatePhase(ctx, "sess-011-test", v1alpha1.SessionPhaseFailed, "ambiguous attempt", "alice@corp")
		Expect(err).To(HaveOccurred(), "the write failure surfaces to the caller")

		Expect(readGauge(string(v1alpha1.SessionPhaseActive))).To(Equal(0.0))
		Expect(readGauge(string(v1alpha1.SessionPhaseFailed))).To(Equal(1.0),
			"the unresolved recovery moved the gauge optimistically (immediate record, no deferral)")

		Expect(recorder.events).To(HaveLen(3), "session-created + phase-changed (unresolved) + session-completed audits")
		phaseChanged := recorder.events[1]
		Expect(phaseChanged.Type).To(Equal(audit.EventSessionPhaseChanged))
		Expect(phaseChanged.Detail["degraded"]).To(Equal("unresolved"),
			"the AU-12 trail distinguishes the unresolved outcome from a confirmed transition")
		Expect(phaseChanged.Detail["to_phase"]).To(Equal(string(v1alpha1.SessionPhaseFailed)))
		Expect(recorder.events[2].Type).To(Equal(audit.EventSessionCompleted))

		// The label repair reconciles against the ACTUAL status: the
		// write never landed, so the CRD still holds Active and the
		// repaired label matches it (never a stale Failed target).
		var crd v1alpha1.InvestigationSession
		Expect(k8sAmb.Get(ctx, types.NamespacedName{Name: "sess-011-test", Namespace: "test-ns"}, &crd)).To(Succeed())
		Expect(crd.Status.Phase).To(Equal(v1alpha1.SessionPhaseActive), "the write never landed")
		Expect(crd.Labels).To(HaveKeyWithValue(session.LabelPhase, string(v1alpha1.SessionPhaseActive)),
			"the label repair derives from the object's own status phase, not the unverified target")

		// Phase 2: the no-successful-retry state is bounded and
		// observable — the gauge is ahead of the CRD with the
		// degraded=unresolved marker recording why.
		// Phase 3: the caller's retry commits. The value check makes
		// the retry's gauge move a NO-OP — exactly one move total.
		Expect(testSvc.UpdatePhase(ctx, "sess-011-test", v1alpha1.SessionPhaseFailed, "retry commits", "alice@corp")).To(Succeed())

		Expect(readGauge(string(v1alpha1.SessionPhaseFailed))).To(Equal(1.0),
			"the retry's move is a no-op: one gauge move per transition, no double-count")
		Expect(readGauge(string(v1alpha1.SessionPhaseActive))).To(Equal(0.0))

		Expect(k8sAmb.Get(ctx, types.NamespacedName{Name: "sess-011-test", Namespace: "test-ns"}, &crd)).To(Succeed())
		Expect(crd.Status.Phase).To(Equal(v1alpha1.SessionPhaseFailed))
		Expect(crd.Labels).To(HaveKeyWithValue(session.LabelPhase, string(v1alpha1.SessionPhaseFailed)),
			"the committed transition repairs the label to the committed phase")
	})

	It("IT-AF-2903-OWNER-012 [CodeRabbit round-6]: a failed sweep with a stale cached client cannot keep a retention-deleted transcript readable (uncached backstop fails closed)", func() {
		// The exact state r5026979809 asks to pin: the sweep fails
		// transiently (process-local entries survive) while the CACHED
		// client still holds the deleted CRD — the read must still fail
		// closed, because verifyRetentionState consults the UNCACHED
		// reader whose NotFound reflects the API server's truth.
		testScheme := newScheme()
		cachedK8s := newFakeClient(testScheme) // stale informer-cache stand-in: HOLDS the CRD

		sweepGetFailures := 0 // armed only for the sweep itself
		uncachedReader := &flakyReader{Client: newFakeClient(testScheme), getFailures: &sweepGetFailures}
		// The uncached reader's backing store has NO CRD: once the
		// transient failure is consumed, its Get returns a real
		// NotFound — the API-server truth after retention deletion.

		testSvc := session.NewCRDSessionService(
			adksession.InMemoryService(), cachedK8s, testScheme, "test-ns",
			session.WithAPIReader(uncachedReader),
		)

		createCtx := auth.WithUserIdentity(ctx, &auth.UserIdentity{Username: "alice@corp", Groups: []string{"sre"}})
		createCtx = session.WithCreateContext(createCtx, &session.CreateContext{TaskID: "task-012"})
		testDec := session.NewServiceDecorator(testSvc)
		_, err := testDec.Create(createCtx, &adksession.CreateRequest{AppName: "kubernaut", UserID: "alice@corp", SessionID: "sess-012-test"})
		Expect(err).NotTo(HaveOccurred())
		Expect(testSvc.MaterializeCRD(ctx, "sess-012-test", v1alpha1.ObjectRef{Name: "rr-012", Namespace: "test-ns"})).To(Succeed())
		getResp, err := testSvc.Get(ctx, &adksession.GetRequest{AppName: "kubernaut", UserID: "alice@corp", SessionID: "sess-012-test"})
		Expect(err).NotTo(HaveOccurred())
		evt := adksession.NewEvent(ctx, "inv-1")
		evt.LLMResponse = model.LLMResponse{Content: &genai.Content{Role: "model", Parts: []*genai.Part{{Text: "retained turn"}}}}
		evt.Timestamp = time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
		Expect(testSvc.AppendEvent(ctx, getResp.Session, evt)).To(Succeed())

		// Sanity: the cached client holds the materialized CRD.
		var cachedCRD v1alpha1.InvestigationSession
		Expect(cachedK8s.Get(ctx, types.NamespacedName{Name: "sess-012-test", Namespace: "test-ns"}, &cachedCRD)).To(Succeed())

		// The failed sweep: the uncached read errors transiently, so
		// the sweep keeps the process-local entries (the transient
		// failure is armed here and consumed by the sweep's Get).
		sweepGetFailures = 1
		Expect(testSvc.PruneTerminalEntries(ctx)).To(Equal(0),
			"the transient sweep failure keeps the entries (the read-time backstop is the enforcement)")

		// The backstop: entries intact, the cached client still serving
		// the CRD — yet the read fails closed not_found, because the
		// UNCACHED reader's NotFound is the API server's truth. A
		// stale informer cache cannot mask the deletion.
		_, err = testSvc.GetTranscript(ctx, session.TranscriptRequest{SessionID: "sess-012-test", UserID: "alice@corp"})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("not found"),
			"the transcript read fails closed not_found: the uncached backstop, not the stale cache, decides")
	})

	It("IT-AF-2903-OWNER-013 [CodeRabbit round-7]: the early-CRD production flow links the ADK session to the task CRD — retention deletion ends replay before, during and after the sweep", func() {
		// Regression for r5027219788: CreateInvestigationSession registers
		// the retention CRD (is-<rr>) under the A2A Task ID BEFORE the ADK
		// session exists; the ADK session's own crdIndex entry would be a
		// deferred self-named CRD that never exists in this flow, so the
		// backstop saw no materialized marker and a retention-deleted
		// is-<rr> left the transcript readable. Create() now links the
		// ADK session to the live task CRD. Distinct task and session IDs
		// throughout (the bot's exact ask).
		testScheme := newScheme()
		cachedK8s := newFakeClient(testScheme)

		sweepGetFailures := 0 // armed only for the failed-sweep phase
		uncachedReader := &flakyReader{Client: cachedK8s, getFailures: &sweepGetFailures}
		// Unlike OWNER-012's stale-cache shape, this reader shares the
		// cached client's store: the CRD is visible until actually
		// deleted, then its Get is a real NotFound — the normal
		// production truth, with a transient-failure injector for the
		// failed-sweep phase.

		testSvc := session.NewCRDSessionService(
			adksession.InMemoryService(), cachedK8s, testScheme, "test-ns",
			session.WithAPIReader(uncachedReader),
		)
		testDec := session.NewServiceDecorator(testSvc)

		// The early-CRD production path: is-<rr> exists under TaskID
		// BEFORE the ADK session.
		crdName, err := testSvc.CreateInvestigationSession(ctx, session.CreateISConfig{
			RRNamespace: "test-ns",
			RRName:      "rr-early",
			TaskID:      "task-early-013",
			Username:    "alice@corp",
			Groups:      []string{"sre"},
			JoinMode:    v1alpha1.SessionJoinModeStart,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(crdName).To(Equal("is-rr-early"))

		// AA acknowledges the IS (the production Model A handshake).
		var early v1alpha1.InvestigationSession
		Expect(cachedK8s.Get(ctx, types.NamespacedName{Name: "is-rr-early", Namespace: "test-ns"}, &early)).To(Succeed())
		early.Status.Phase = v1alpha1.SessionPhaseActive
		Expect(cachedK8s.Status().Update(ctx, &early)).To(Succeed())

		// The ADK session: DISTINCT session ID, linked to the task CRD
		// by Create() because an early materialized CRD exists under the
		// TaskID.
		createCtx := auth.WithUserIdentity(ctx, &auth.UserIdentity{Username: "alice@corp", Groups: []string{"sre"}})
		createCtx = session.WithCreateContext(createCtx, &session.CreateContext{TaskID: "task-early-013"})
		_, err = testDec.Create(createCtx, &adksession.CreateRequest{AppName: "kubernaut", UserID: "alice@corp", SessionID: "sess-early-distinct"})
		Expect(err).NotTo(HaveOccurred())

		getResp, err := testSvc.Get(ctx, &adksession.GetRequest{AppName: "kubernaut", UserID: "alice@corp", SessionID: "sess-early-distinct"})
		Expect(err).NotTo(HaveOccurred())
		evt := adksession.NewEvent(ctx, "inv-early")
		evt.LLMResponse = model.LLMResponse{Content: &genai.Content{Role: "model", Parts: []*genai.Part{{Text: "early-flow turn"}}}}
		evt.Timestamp = time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
		Expect(testSvc.AppendEvent(ctx, getResp.Session, evt)).To(Succeed())

		// Readable while retained (Active and terminal).
		result, err := testSvc.GetTranscript(ctx, session.TranscriptRequest{SessionID: "sess-early-distinct", UserID: "alice@corp"})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Events).To(HaveLen(1))

		Expect(testSvc.UpdatePhase(ctx, "task-early-013", v1alpha1.SessionPhaseFailed, "terminal while retained", "alice@corp")).To(Succeed())
		result, err = testSvc.GetTranscript(ctx, session.TranscriptRequest{SessionID: "sess-early-distinct", UserID: "alice@corp"})
		Expect(err).NotTo(HaveOccurred(), "a terminal-phase session stays readable while retained (ruling 2)")
		Expect(result.Events).To(HaveLen(1))

		// Retention deletion of is-<rr>: the read fails closed BEFORE any
		// sweep runs (the linkage makes the backstop see the real
		// retention boundary).
		Expect(cachedK8s.Get(ctx, types.NamespacedName{Name: "is-rr-early", Namespace: "test-ns"}, &early)).To(Succeed())
		Expect(cachedK8s.Delete(ctx, &early)).To(Succeed())
		_, err = testSvc.GetTranscript(ctx, session.TranscriptRequest{SessionID: "sess-early-distinct", UserID: "alice@corp"})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("not found"),
			"pre-prune: the backstop fails closed through the task-CRD linkage")

		// Deletion after a FAILED sweep: the transient read error keeps
		// the entries, and the read still fails closed. Only the session
		// entry performs the uncached read (the task-keyed entry now
		// skips via the early-ownership check), so arm one failure.
		sweepGetFailures = 1
		Expect(testSvc.PruneTerminalEntries(ctx)).To(Equal(0), "the transient sweep failure keeps the entries")
		_, err = testSvc.GetTranscript(ctx, session.TranscriptRequest{SessionID: "sess-early-distinct", UserID: "alice@corp"})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("not found"),
			"failed-sweep state: the backstop, not the sweep, is the enforcement")

		// Successful sweep, then the post-prune read.
		sweepGetFailures = 0
		Expect(testSvc.PruneTerminalEntries(ctx)).To(Equal(1), "the linked ADK session entry is wiped; the task entry is not ours to wipe (owner re-check)")
		_, err = testSvc.GetTranscript(ctx, session.TranscriptRequest{SessionID: "sess-early-distinct", UserID: "alice@corp"})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("not found"),
			"post-prune: the swept entries remove read eligibility")
	})

	It("IT-AF-2903-OWNER-014 [CodeRabbit round-7]: a sweep that wipes read eligibility mid-read cannot serve the delegate's events (post-read recheck)", func() {
		// Regression for r5027208763: GetTranscript captures appName, the
		// retention sweep wipes appNames/crdMaterialized BEFORE
		// verifyRetentionState runs... — no: the exact race is the sweep
		// firing between the pre-read checks and the delegate read. The
		// racing delegate triggers the sweep inside its Get, so the
		// delegate returns events for a session whose eligibility was
		// removed mid-read. The post-delegate recheck must fail closed.
		testScheme := newScheme()
		cachedK8s := newFakeClient(testScheme)

		firstReadDone := false
		racingReader := &racingReader{Client: newFakeClient(testScheme), firstSeen: &firstReadDone}
		// First reader Get (verifyRetentionState) fabricates a found
		// object; every later Get delegates to the empty backing store
		// (real NotFound) — the sweep's read then wipes.

		inner := adksession.InMemoryService()
		armed := false
		delegateRan := false
		prunedMidRead := -1
		var testSvc *session.CRDSessionService
		delegate := &racingDelegate{
			Service: inner,
			armed:   &armed,
			onGet: func(ctx context.Context, req *adksession.GetRequest) (*adksession.GetResponse, error) {
				// The sweep fires mid-read: the CRD is gone from the
				// uncached truth and this session is materialized, so the
				// wipe removes appNames while the delegate still holds
				// the events.
				delegateRan = true
				prunedMidRead = testSvc.PruneTerminalEntries(ctx)
				return inner.Get(ctx, req)
			},
		}
		testSvc = session.NewCRDSessionService(
			delegate, cachedK8s, testScheme, "test-ns",
			session.WithAPIReader(racingReader),
		)
		testDec := session.NewServiceDecorator(testSvc)

		createCtx := auth.WithUserIdentity(ctx, &auth.UserIdentity{Username: "alice@corp", Groups: []string{"sre"}})
		createCtx = session.WithCreateContext(createCtx, &session.CreateContext{TaskID: "task-014"})
		_, err := testDec.Create(createCtx, &adksession.CreateRequest{AppName: "kubernaut", UserID: "alice@corp", SessionID: "sess-014-race"})
		Expect(err).NotTo(HaveOccurred())
		Expect(testSvc.MaterializeCRD(ctx, "sess-014-race", v1alpha1.ObjectRef{Name: "rr-014", Namespace: "test-ns"})).To(Succeed())
		getResp, err := testSvc.Get(ctx, &adksession.GetRequest{AppName: "kubernaut", UserID: "alice@corp", SessionID: "sess-014-race"})
		Expect(err).NotTo(HaveOccurred())
		evt := adksession.NewEvent(ctx, "inv-014")
		evt.LLMResponse = model.LLMResponse{Content: &genai.Content{Role: "model", Parts: []*genai.Part{{Text: "raced turn"}}}}
		evt.Timestamp = time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
		Expect(testSvc.AppendEvent(ctx, getResp.Session, evt)).To(Succeed())

		// Re-arm the fabricated first read (CodeRabbit 5033828936): the
		// setup calls above (MaterializeCRD / AppendEvent) also consume
		// reader Gets — without this reset, the transcript request's
		// PRE-read retention check reads the real (empty) store and fails
		// not_found there, so the test passes without ever exercising the
		// post-delegate recheck.
		firstReadDone = false

		// ARM the race only now (r5027845947): the setup calls above went
		// through the delegate's passthrough; the transcript request is
		// the first Get to trigger the mid-read sweep.
		armed = true

		// The read races the sweep: the delegate returns the events, but
		// the mid-read wipe removed the eligibility — the recheck fails
		// closed instead of serving the page.
		_, err = testSvc.GetTranscript(ctx, session.TranscriptRequest{SessionID: "sess-014-race", UserID: "alice@corp"})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("not found"),
			"the post-delegate recheck fails closed when the sweep wipes eligibility mid-read")
		Expect(delegateRan).To(BeTrue(),
			"the armed delegate actually ran (the failure came from the post-read recheck, not the pre-read check)")
		Expect(prunedMidRead).To(Equal(1),
			"the mid-read sweep removed the session entry (its own sweep on a later pass finds nothing)")
		Expect(testSvc.PruneTerminalEntries(ctx)).To(Equal(0),
			"the entry is gone: the mid-read wipe was the take-once removal")
	})

	It("IT-AF-2903-OWNER-015 [CodeRabbit round-7]: serialized commit+gauge — an out-of-order gauge callback cannot strand the gauge at an intermediate phase", func() {
		// Regression for r5027208770: Active→Disconnected commits and
		// pauses before its gauge move; Disconnected→Failed then commits
		// and its gauge move is DISCARDED by the value check (entry still
		// Active); the first callback finally moves the gauge to
		// Disconnected while the CRD holds Failed. The per-CRD lock
		// serializes each session's commit+gauge, so the second
		// transition cannot run between the first's commit and its move.
		gauge := prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "sessions_test_015"}, []string{"phase"})
		testScheme := newScheme()
		testK8s := newFakeClient(testScheme)
		testSvc := session.NewCRDSessionService(
			adksession.InMemoryService(), testK8s, testScheme, "test-ns",
			session.WithSessionsActive(gauge),
			session.WithAPIReader(testK8s),
		)
		testDec := session.NewServiceDecorator(testSvc)

		createCtx := auth.WithUserIdentity(ctx, &auth.UserIdentity{Username: "alice@corp", Groups: []string{"sre"}})
		createCtx = session.WithCreateContext(createCtx, &session.CreateContext{TaskID: "task-015"})
		_, err := testDec.Create(createCtx, &adksession.CreateRequest{AppName: "kubernaut", UserID: "alice@corp", SessionID: "sess-015-serial"})
		Expect(err).NotTo(HaveOccurred())
		Expect(testSvc.MaterializeCRD(ctx, "sess-015-serial", v1alpha1.ObjectRef{Name: "rr-015", Namespace: "test-ns"})).To(Succeed())

		entered := make(chan struct{})
		release := make(chan struct{})
		var hookClaimed atomic.Bool
		testSvc.SetPhaseCommitHookForTest(func() {
			// CAS claim (CodeRabbit r5027845956): only the FIRST caller
			// pauses; concurrent callers pass straight through. A
			// sync.Once.Do here would block the second caller at the hook
			// itself, letting the Consistently assertion pass without the
			// production phase lock.
			if hookClaimed.CompareAndSwap(false, true) {
				close(entered)
				<-release
			}
		})
		defer testSvc.SetPhaseCommitHookForTest(nil)

		firstDone := make(chan error, 1)
		go func() {
			firstDone <- testSvc.UpdatePhase(ctx, "sess-015-serial", v1alpha1.SessionPhaseDisconnected, "first", "alice@corp")
		}()
		<-entered // first transition committed, paused before its gauge move

		secondDone := make(chan error, 1)
		go func() {
			secondDone <- testSvc.UpdatePhase(ctx, "sess-015-serial", v1alpha1.SessionPhaseFailed, "second", "alice@corp")
		}()
		// Without the serialization the second transition would complete
		// during the pause (its gauge move discarded, the first's move
		// applied last — gauge stranded at Disconnected). With the lock
		// it must stay blocked until the first finishes.
		Consistently(secondDone, "200ms").ShouldNot(Receive(),
			"the second transition must not run between the first's commit and its gauge move")

		// While the winner is paused, the CRD must hold the FIRST
		// transition's committed phase — proof the second transition has
		// not committed either (r5027845956).
		var paused v1alpha1.InvestigationSession
		Expect(testK8s.Get(ctx, types.NamespacedName{Name: "sess-015-serial", Namespace: "test-ns"}, &paused)).To(Succeed())
		Expect(paused.Status.Phase).To(Equal(v1alpha1.SessionPhaseDisconnected),
			"while the first transition is paused, the CRD holds only the first commit")

		close(release)
		Expect(<-firstDone).To(Succeed())
		Expect(<-secondDone).To(Succeed())

		readGauge := func(phase string) float64 {
			var m dto.Metric
			_ = gauge.WithLabelValues(phase).Write(&m)
			return m.GetGauge().GetValue()
		}
		Expect(readGauge(string(v1alpha1.SessionPhaseFailed))).To(Equal(1.0),
			"the final phase is counted exactly once")
		Expect(readGauge(string(v1alpha1.SessionPhaseDisconnected))).To(Equal(0.0),
			"the intermediate phase is not stranded in the gauge")
		Expect(readGauge(string(v1alpha1.SessionPhaseActive))).To(Equal(0.0))

		var crd v1alpha1.InvestigationSession
		Expect(testK8s.Get(ctx, types.NamespacedName{Name: "sess-015-serial", Namespace: "test-ns"}, &crd)).To(Succeed())
		Expect(crd.Status.Phase).To(Equal(v1alpha1.SessionPhaseFailed))
	})

	It("IT-AF-2903-OWNER-016 [OCR round-7]: idempotent CreateInvestigationSession re-entry registers the linkage, and a stale task entry never binds a new session to a deleted CRD", func() {
		// Two corners of the early-CRD linkage the round-7 fix exposed:
		// (a) CreateInvestigationSession's idempotent early returns
		// (reconcile-existing / AlreadyExists) previously skipped the
		// TaskID registry registration, so a retried call left
		// crdIndex[TaskID] unset and the ADK session's backstop silently
		// missed; (b) after the linked session is deleted and swept, the
		// task-ID-keyed entries linger — a new session with the same
		// TaskID must NOT bind to the deleted CRD (crdOwners liveness
		// check) and instead keeps its own deferred lifecycle.
		testScheme := newScheme()
		cachedK8s := newFakeClient(testScheme)
		sweepGetFailures := 0
		uncachedReader := &flakyReader{Client: cachedK8s, getFailures: &sweepGetFailures}
		gauge := prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "sessions_test_016"}, []string{"phase"})
		testSvc := session.NewCRDSessionService(
			adksession.InMemoryService(), cachedK8s, testScheme, "test-ns",
			session.WithAPIReader(uncachedReader),
			session.WithSessionsActive(gauge),
		)
		testDec := session.NewServiceDecorator(testSvc)
		gaugeActive := func() float64 {
			var m dto.Metric
			_ = gauge.WithLabelValues(string(v1alpha1.SessionPhaseActive)).Write(&m)
			return m.GetGauge().GetValue()
		}

		isCfg := session.CreateISConfig{
			RRNamespace: "test-ns",
			RRName:      "rr-016",
			TaskID:      "task-016",
			Username:    "alice@corp",
			Groups:      []string{"sre"},
			JoinMode:    v1alpha1.SessionJoinModeStart,
		}

		// Fresh create registers the linkage.
		_, err := testSvc.CreateInvestigationSession(ctx, isCfg)
		Expect(err).NotTo(HaveOccurred())

		// AA acknowledges the IS.
		var early v1alpha1.InvestigationSession
		Expect(cachedK8s.Get(ctx, types.NamespacedName{Name: "is-rr-016", Namespace: "test-ns"}, &early)).To(Succeed())
		early.Status.Phase = v1alpha1.SessionPhaseActive
		Expect(cachedK8s.Status().Update(ctx, &early)).To(Succeed())

		// (a) Idempotent re-entry: the reconcile-existing done branch must
		// register the linkage too — a third CreateInvestigationSession
		// call (retry) leaves the registry intact either way.
		for i := 0; i < 2; i++ {
			_, err = testSvc.CreateInvestigationSession(ctx, isCfg)
			Expect(err).NotTo(HaveOccurred(), "idempotent re-entry %d", i)
		}
		Expect(gaugeActive()).To(Equal(float64(0)),
			"sanity: CIS creates do not touch the ADK session gauge")

		// The ADK session links through the (re-registered) task entry.
		createCtx := auth.WithUserIdentity(ctx, &auth.UserIdentity{Username: "alice@corp", Groups: []string{"sre"}})
		createCtx = session.WithCreateContext(createCtx, &session.CreateContext{TaskID: "task-016"})
		_, err = testDec.Create(createCtx, &adksession.CreateRequest{AppName: "kubernaut", UserID: "alice@corp", SessionID: "sess-016a"})
		Expect(err).NotTo(HaveOccurred())
		getResp, err := testSvc.Get(ctx, &adksession.GetRequest{AppName: "kubernaut", UserID: "alice@corp", SessionID: "sess-016a"})
		Expect(err).NotTo(HaveOccurred())
		evt := adksession.NewEvent(ctx, "inv-016")
		evt.LLMResponse = model.LLMResponse{Content: &genai.Content{Role: "model", Parts: []*genai.Part{{Text: "016a turn"}}}}
		evt.Timestamp = time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
		Expect(testSvc.AppendEvent(ctx, getResp.Session, evt)).To(Succeed())
		result, err := testSvc.GetTranscript(ctx, session.TranscriptRequest{SessionID: "sess-016a", UserID: "alice@corp"})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Events).To(HaveLen(1), "the linked session reads through the live task CRD")

		// (c) Duplicate delivery while the first session is alive: the
		// task CRD is now CLAIMED by sess-016a (crdOwners), so a second
		// Create with the same TaskID must NOT rebind — one CRD, one
		// live session (single-driver); the duplicate keeps its own
		// deferred lifecycle.
		_, err = testDec.Create(createCtx, &adksession.CreateRequest{AppName: "kubernaut", UserID: "alice@corp", SessionID: "sess-016c"})
		Expect(err).NotTo(HaveOccurred())
		getRespC, err := testSvc.Get(ctx, &adksession.GetRequest{AppName: "kubernaut", UserID: "alice@corp", SessionID: "sess-016c"})
		Expect(err).NotTo(HaveOccurred())
		evtC := adksession.NewEvent(ctx, "inv-016c")
		evtC.LLMResponse = model.LLMResponse{Content: &genai.Content{Role: "model", Parts: []*genai.Part{{Text: "016c turn"}}}}
		evtC.Timestamp = time.Date(2026, 12, 21, 12, 2, 0, 0, time.UTC)
		Expect(testSvc.AppendEvent(ctx, getRespC.Session, evtC)).To(Succeed())
		_, err = testSvc.GetTranscript(ctx, session.TranscriptRequest{SessionID: "sess-016c", UserID: "alice@corp"})
		Expect(err).NotTo(HaveOccurred(),
			"the duplicate delivery must not rebind the claimed task CRD (a not_found here would mean the second session bound to the same CRD)")
		result, err = testSvc.GetTranscript(ctx, session.TranscriptRequest{SessionID: "sess-016a", UserID: "alice@corp"})
		Expect(err).NotTo(HaveOccurred(), "the first session keeps its linkage and reads")
		Expect(result.Events).To(HaveLen(1))

		// (d) CIS retry while a live session has CLAIMED the CRD: the
		// owner claim must not be clobbered back to the TaskID (that
		// would re-enable double-binding); a further Create with the same
		// TaskID stays unlinked.
		_, err = testSvc.CreateInvestigationSession(ctx, isCfg)
		Expect(err).NotTo(HaveOccurred(), "the idempotent retry succeeds")
		_, err = testDec.Create(createCtx, &adksession.CreateRequest{AppName: "kubernaut", UserID: "alice@corp", SessionID: "sess-016d"})
		Expect(err).NotTo(HaveOccurred())
		getRespD, err := testSvc.Get(ctx, &adksession.GetRequest{AppName: "kubernaut", UserID: "alice@corp", SessionID: "sess-016d"})
		Expect(err).NotTo(HaveOccurred())
		evtD := adksession.NewEvent(ctx, "inv-016d")
		evtD.LLMResponse = model.LLMResponse{Content: &genai.Content{Role: "model", Parts: []*genai.Part{{Text: "016d turn"}}}}
		evtD.Timestamp = time.Date(2026, 12, 21, 12, 3, 0, 0, time.UTC)
		Expect(testSvc.AppendEvent(ctx, getRespD.Session, evtD)).To(Succeed())
		_, err = testSvc.GetTranscript(ctx, session.TranscriptRequest{SessionID: "sess-016d", UserID: "alice@corp"})
		Expect(err).NotTo(HaveOccurred(),
			"the CIS retry must not re-assert TaskID ownership over the live session's claim")

		// (e) Same RR, DIFFERENT TaskID (A2A redelivery): idempotency is
		// task-AGNOSTIC per the #1332 contract (UT-AF-1332-052) — the
		// existing CRD is returned and the new TaskID is registered
		// against it, but the live session's owner claim prevents a
		// rebind while it is active.
		otherName, err := testSvc.CreateInvestigationSession(ctx, session.CreateISConfig{
			RRNamespace: "test-ns",
			RRName:      "rr-016",
			TaskID:      "task-016-other",
			Username:    "alice@corp",
			Groups:      []string{"sre"},
			JoinMode:    v1alpha1.SessionJoinModeStart,
		})
		Expect(err).NotTo(HaveOccurred(), "task-agnostic idempotency: the redelivery joins the existing IS")
		Expect(otherName).To(Equal("is-rr-016"))
		otherCtx := auth.WithUserIdentity(ctx, &auth.UserIdentity{Username: "alice@corp", Groups: []string{"sre"}})
		otherCtx = session.WithCreateContext(otherCtx, &session.CreateContext{TaskID: "task-016-other"})
		_, err = testDec.Create(otherCtx, &adksession.CreateRequest{AppName: "kubernaut", UserID: "alice@corp", SessionID: "sess-016e"})
		Expect(err).NotTo(HaveOccurred())
		getRespE, err := testSvc.Get(ctx, &adksession.GetRequest{AppName: "kubernaut", UserID: "alice@corp", SessionID: "sess-016e"})
		Expect(err).NotTo(HaveOccurred())
		evtE := adksession.NewEvent(ctx, "inv-016e")
		evtE.LLMResponse = model.LLMResponse{Content: &genai.Content{Role: "model", Parts: []*genai.Part{{Text: "016e turn"}}}}
		evtE.Timestamp = time.Date(2026, 12, 21, 12, 4, 0, 0, time.UTC)
		Expect(testSvc.AppendEvent(ctx, getRespE.Session, evtE)).To(Succeed())
		_, err = testSvc.GetTranscript(ctx, session.TranscriptRequest{SessionID: "sess-016e", UserID: "alice@corp"})
		Expect(err).NotTo(HaveOccurred(),
			"the redelivery keeps its own deferred lifecycle while the first session's owner claim is live")

		// Delete the CRD and sweep: the linked session's entries
		// (including crdOwners) are wiped; the task-ID-keyed entries
		// linger as stale state.
		activeBeforeSweep := gaugeActive()
		Expect(cachedK8s.Get(ctx, types.NamespacedName{Name: "is-rr-016", Namespace: "test-ns"}, &early)).To(Succeed())
		Expect(cachedK8s.Delete(ctx, &early)).To(Succeed())
		Expect(testSvc.PruneTerminalEntries(ctx)).To(Equal(1))

		// Gauge take-once in the cascade (ocr-gate round-11): the wipe
		// removes the CLAIMING session (sess-016a) AND every
		// retention-linked redelivery bound to this CRD — sess-016c,
		// sess-016d and sess-016e (all created while 016a's claim was
		// live) — so all four Active counts drop. A leak here means the
		// cascade missed a redelivery's phase entry.
		Expect(gaugeActive()).To(Equal(activeBeforeSweep-4),
			"the claiming session AND all retention-linked redeliveries decrement the Active gauge")

		// The RETENTION-linked redelivery session (sess-016e) enforces the
		// same boundary: its read fails closed not_found through the
		// retentionLinks check (r5027845921). The claiming session's wipe
		// also cascades sess-016e's link entries away (ocr-gate round-9)
		// — memory reclamation; the not_found outcome is identical either
		// way because the backstop and the appNames guard both wrap
		// ErrNotFound.
		_, err = testSvc.GetTranscript(ctx, session.TranscriptRequest{SessionID: "sess-016e", UserID: "alice@corp"})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("not found"),
			"the retention-linked redelivery session fails closed when the claimed CRD is deleted")

		// The same-TaskID DUPLICATES (sess-016c duplicate delivery,
		// sess-016d CIS retry) enforce the boundary identically
		// (CodeRabbit r5037767009): the cascade above wiped their
		// appNames entries, so their reads fail closed not_found at the
		// appNames guard — previously only the redelivery (sess-016e)
		// carried the post-deletion read assertion; the duplicates were
		// gauge-asserted only.
		_, err = testSvc.GetTranscript(ctx, session.TranscriptRequest{SessionID: "sess-016c", UserID: "alice@corp"})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("not found"),
			"the same-TaskID duplicate delivery fails closed once the claimed CRD is deleted and swept")
		_, err = testSvc.GetTranscript(ctx, session.TranscriptRequest{SessionID: "sess-016d", UserID: "alice@corp"})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("not found"),
			"the same-TaskID CIS-retry duplicate fails closed once the claimed CRD is deleted and swept")

		// (b) A NEW session with the SAME TaskID must not bind to the
		// stale (deleted) CRD: the crdOwners liveness check skips the
		// linkage, the session keeps its own deferred lifecycle, and its
		// read works without any CRD existing.
		_, err = testDec.Create(createCtx, &adksession.CreateRequest{AppName: "kubernaut", UserID: "alice@corp", SessionID: "sess-016b"})
		Expect(err).NotTo(HaveOccurred())
		getRespB, err := testSvc.Get(ctx, &adksession.GetRequest{AppName: "kubernaut", UserID: "alice@corp", SessionID: "sess-016b"})
		Expect(err).NotTo(HaveOccurred())
		evtB := adksession.NewEvent(ctx, "inv-016b")
		evtB.LLMResponse = model.LLMResponse{Content: &genai.Content{Role: "model", Parts: []*genai.Part{{Text: "016b turn"}}}}
		evtB.Timestamp = time.Date(2026, 12, 21, 12, 1, 0, 0, time.UTC)
		Expect(testSvc.AppendEvent(ctx, getRespB.Session, evtB)).To(Succeed())
		resultB, err := testSvc.GetTranscript(ctx, session.TranscriptRequest{SessionID: "sess-016b", UserID: "alice@corp"})
		Expect(err).NotTo(HaveOccurred(),
			"the stale task entry must not bind the new session to the deleted CRD (fail-closed not_found would indicate a stale linkage)")
		Expect(resultB.Events).To(HaveLen(1),
			"the sess-016b page itself carries its own event (ocr-gate round-15: asserting the earlier sess-016a result let a zero-event sess-016b page pass)")
	})

	It("IT-AF-2903-OWNER-017 [CodeRabbit round-8]: a diverged gauge phase reconciles from the CRD's committed phase before the next move", func() {
		// Regression for r5027845941: an unresolved optimistic move leaves
		// the tracked phase at Failed while the status write never landed
		// (CRD still Active). A later transition to a DIFFERENT target
		// (Active→Cancelled) previously found entry≠from and silently
		// skipped the move, stranding Failed=1/Cancelled=0. The reconcile
		// adopts the committed phase first, so the move applies from the
		// true baseline.
		gauge := prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "sessions_test_017"}, []string{"phase"})
		testScheme := newScheme()
		testK8s := newFakeClient(testScheme)
		testSvc := session.NewCRDSessionService(
			adksession.InMemoryService(), testK8s, testScheme, "test-ns",
			session.WithSessionsActive(gauge),
			session.WithAPIReader(testK8s),
		)
		testDec := session.NewServiceDecorator(testSvc)

		createCtx := auth.WithUserIdentity(ctx, &auth.UserIdentity{Username: "alice@corp", Groups: []string{"sre"}})
		createCtx = session.WithCreateContext(createCtx, &session.CreateContext{TaskID: "task-017"})
		_, err := testDec.Create(createCtx, &adksession.CreateRequest{AppName: "kubernaut", UserID: "alice@corp", SessionID: "sess-017-rec"})
		Expect(err).NotTo(HaveOccurred())
		Expect(testSvc.MaterializeCRD(ctx, "sess-017-rec", v1alpha1.ObjectRef{Name: "rr-017", Namespace: "test-ns"})).To(Succeed())

		readGauge := func(phase string) float64 {
			var m dto.Metric
			_ = gauge.WithLabelValues(phase).Write(&m)
			return m.GetGauge().GetValue()
		}

		// Simulate the unresolved optimistic move: the entry and gauge
		// advance to Failed while the CRD still holds Active (the write
		// never landed and no same-target retry ever comes).
		testSvc.MoveSessionGaugeForTest("sess-017-rec", v1alpha1.SessionPhaseActive, v1alpha1.SessionPhaseFailed)
		Expect(readGauge(string(v1alpha1.SessionPhaseFailed))).To(Equal(1.0))
		Expect(readGauge(string(v1alpha1.SessionPhaseActive))).To(Equal(0.0))

		// A later transition to a DIFFERENT target: the CRD is Active, so
		// Active→Cancelled is valid. The reconcile adopts Active first
		// (dec Failed, inc Active), then the move Active→Cancelled applies.
		Expect(testSvc.UpdatePhase(ctx, "sess-017-rec", v1alpha1.SessionPhaseCancelled, "different target", "alice@corp")).To(Succeed())

		Expect(readGauge(string(v1alpha1.SessionPhaseCancelled))).To(Equal(1.0),
			"the later transition's gauge move applied after the reconcile")
		Expect(readGauge(string(v1alpha1.SessionPhaseFailed))).To(Equal(0.0),
			"the stranded unresolved count was reconciled away")
		Expect(readGauge(string(v1alpha1.SessionPhaseActive))).To(Equal(0.0))

		var crd v1alpha1.InvestigationSession
		Expect(testK8s.Get(ctx, types.NamespacedName{Name: "sess-017-rec", Namespace: "test-ns"}, &crd)).To(Succeed())
		Expect(crd.Status.Phase).To(Equal(v1alpha1.SessionPhaseCancelled))
	})

	It("IT-AF-2903-OWNER-018 [CodeRabbit round-8]: a CRD replacement invalidates the previous generation's owner claim", func() {
		// Regression for r5027845931: S1 claim-links to is-<rr>; the IS
		// goes terminal and CreateInvestigationSession REPLACES it (same
		// name, new generation, new task). The stale owner claim must be
		// invalidated — Delete(S1) must clean S1's entries without
		// destroying the replacement CRD.
		testScheme := newScheme()
		cachedK8s := newFakeClient(testScheme)
		sweepGetFailures := 0
		uncachedReader := &flakyReader{Client: cachedK8s, getFailures: &sweepGetFailures}
		gauge := prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "sessions_test_018"}, []string{"phase"})
		testSvc := session.NewCRDSessionService(
			adksession.InMemoryService(), cachedK8s, testScheme, "test-ns",
			session.WithAPIReader(uncachedReader),
			session.WithSessionsActive(gauge),
		)
		testDec := session.NewServiceDecorator(testSvc)
		gaugeActive := func() float64 {
			var m dto.Metric
			_ = gauge.WithLabelValues(string(v1alpha1.SessionPhaseActive)).Write(&m)
			return m.GetGauge().GetValue()
		}

		isCfg1 := session.CreateISConfig{
			RRNamespace: "test-ns", RRName: "rr-018", TaskID: "task-018-gen1",
			Username: "alice@corp", Groups: []string{"sre"}, JoinMode: v1alpha1.SessionJoinModeStart,
		}
		_, err := testSvc.CreateInvestigationSession(ctx, isCfg1)
		Expect(err).NotTo(HaveOccurred())
		var gen1 v1alpha1.InvestigationSession
		Expect(cachedK8s.Get(ctx, types.NamespacedName{Name: "is-rr-018", Namespace: "test-ns"}, &gen1)).To(Succeed())
		gen1.Status.Phase = v1alpha1.SessionPhaseActive
		Expect(cachedK8s.Status().Update(ctx, &gen1)).To(Succeed())

		// S1 claim-links to the first generation.
		createCtx := auth.WithUserIdentity(ctx, &auth.UserIdentity{Username: "alice@corp", Groups: []string{"sre"}})
		createCtx1 := session.WithCreateContext(createCtx, &session.CreateContext{TaskID: "task-018-gen1"})
		_, err = testDec.Create(createCtx1, &adksession.CreateRequest{AppName: "kubernaut", UserID: "alice@corp", SessionID: "sess-018-s1"})
		Expect(err).NotTo(HaveOccurred())
		Expect(gaugeActive()).To(Equal(float64(1)), "the claim-linked session is gauge-counted Active")

		// The first generation goes terminal, then a replacement is
		// created under a new task ID (reconcile deletes terminal →
		// fresh create → FORCE claim).
		Expect(testSvc.UpdatePhase(ctx, "task-018-gen1", v1alpha1.SessionPhaseFailed, "terminal", "alice@corp")).To(Succeed())
		isCfg2 := session.CreateISConfig{
			RRNamespace: "test-ns", RRName: "rr-018", TaskID: "task-018-gen2",
			Username: "alice@corp", Groups: []string{"sre"}, JoinMode: v1alpha1.SessionJoinModeStart,
		}
		_, err = testSvc.CreateInvestigationSession(ctx, isCfg2)
		Expect(err).NotTo(HaveOccurred())
		var gen2 v1alpha1.InvestigationSession
		Expect(cachedK8s.Get(ctx, types.NamespacedName{Name: "is-rr-018", Namespace: "test-ns"}, &gen2)).To(Succeed(),
			"the replacement CRD exists")

		// ocr-gate round-14 gauge take-once pin: S1's Delete never ran,
		// so its Active count was an ORPHAN under the replaced name. The
		// force claim is the one event that knows a task registration
		// (never gauge-counted) now owns the name — it must take and dec
		// the orphaned phase so the count cannot leak for the process
		// lifetime.
		Expect(gaugeActive()).To(Equal(float64(0)),
			"the force claim takes and decrements the previous generation's orphaned Active count")

		// Delete(S1): S1 no longer owns the name (the force claim
		// re-asserted task-018-gen2) — the reuse path cleans S1's
		// process-local entries WITHOUT deleting the replacement.
		err = testSvc.Delete(ctx, &adksession.DeleteRequest{AppName: "kubernaut", UserID: "alice@corp", SessionID: "sess-018-s1"})
		Expect(err).NotTo(HaveOccurred())
		Expect(cachedK8s.Get(ctx, types.NamespacedName{Name: "is-rr-018", Namespace: "test-ns"}, &gen2)).To(Succeed(),
			"the replacement CRD survives the previous generation session's Delete")
		Expect(gaugeActive()).To(Equal(float64(0)),
			"the reuse-path Delete takes no gauge phase (the orphan was already taken at force-claim time)")
	})

	It("IT-AF-2903-OWNER-019 [ocr-gate round-14]: an explicit Delete cascades the wipe to retention-linked redelivery sessions", func() {
		// The retention sweep cascades because redelivery sessions can
		// never be swept through their own entries — an explicit Delete
		// destroys the same CRD, so it must cascade identically or the
		// redeliveries' Active counts and process-local entries leak for
		// the process lifetime.
		testScheme := newScheme()
		cachedK8s := newFakeClient(testScheme)
		gauge := prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "sessions_test_019"}, []string{"phase"})
		testSvc := session.NewCRDSessionService(
			adksession.InMemoryService(), cachedK8s, testScheme, "test-ns",
			session.WithAPIReader(cachedK8s),
			session.WithSessionsActive(gauge),
		)
		testDec := session.NewServiceDecorator(testSvc)
		gaugeActive := func() float64 {
			var m dto.Metric
			_ = gauge.WithLabelValues(string(v1alpha1.SessionPhaseActive)).Write(&m)
			return m.GetGauge().GetValue()
		}

		isCfg := session.CreateISConfig{
			RRNamespace: "test-ns", RRName: "rr-019", TaskID: "task-019",
			Username: "alice@corp", Groups: []string{"sre"}, JoinMode: v1alpha1.SessionJoinModeStart,
		}
		_, err := testSvc.CreateInvestigationSession(ctx, isCfg)
		Expect(err).NotTo(HaveOccurred())
		var early v1alpha1.InvestigationSession
		Expect(cachedK8s.Get(ctx, types.NamespacedName{Name: "is-rr-019", Namespace: "test-ns"}, &early)).To(Succeed())
		early.Status.Phase = v1alpha1.SessionPhaseActive
		Expect(cachedK8s.Status().Update(ctx, &early)).To(Succeed())

		createCtx := auth.WithUserIdentity(ctx, &auth.UserIdentity{Username: "alice@corp", Groups: []string{"sre"}})
		claimCtx := session.WithCreateContext(createCtx, &session.CreateContext{TaskID: "task-019"})
		_, err = testDec.Create(claimCtx, &adksession.CreateRequest{AppName: "kubernaut", UserID: "alice@corp", SessionID: "sess-019a"})
		Expect(err).NotTo(HaveOccurred())
		Expect(gaugeActive()).To(Equal(float64(1)), "the claiming session is Active")

		// A2A redelivery under a new task ID joins the existing IS: the
		// new TaskID registers against the claimed CRD and the new
		// session binds in RETENTION mode.
		_, err = testSvc.CreateInvestigationSession(ctx, session.CreateISConfig{
			RRNamespace: "test-ns", RRName: "rr-019", TaskID: "task-019-other",
			Username: "alice@corp", Groups: []string{"sre"}, JoinMode: v1alpha1.SessionJoinModeStart,
		})
		Expect(err).NotTo(HaveOccurred())
		retentionCtx := session.WithCreateContext(createCtx, &session.CreateContext{TaskID: "task-019-other"})
		_, err = testDec.Create(retentionCtx, &adksession.CreateRequest{AppName: "kubernaut", UserID: "alice@corp", SessionID: "sess-019e"})
		Expect(err).NotTo(HaveOccurred())
		Expect(gaugeActive()).To(Equal(float64(2)), "claiming session plus retention redelivery are Active")

		// Explicit Delete of the CLAIMING session destroys the shared CRD
		// — the cascade must wipe the retention redelivery too.
		err = testSvc.Delete(ctx, &adksession.DeleteRequest{AppName: "kubernaut", UserID: "alice@corp", SessionID: "sess-019a"})
		Expect(err).NotTo(HaveOccurred())
		Expect(gaugeActive()).To(Equal(float64(0)),
			"the explicit Delete cascades: BOTH the claiming session and the retention redelivery decrement Active")

		_, err = testSvc.GetTranscript(ctx, session.TranscriptRequest{SessionID: "sess-019e", UserID: "alice@corp"})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("not found"),
			"the retention-linked redelivery fails closed once the claiming session's Delete destroyed the shared CRD")
	})

	It("IT-AF-2903-OWNER-020 [ocr-gate round-15]: a replacement CRD reusing the name cannot resurrect an expired redelivery's transcript", func() {
		// CodeRabbit 5033786477 / 5033846594: the retention link binds to
		// the CRD GENERATION (UID), not just the name. Delete the linked
		// generation out from under the redelivery (directly from the
		// client, no sweep — the redelivery's entries stay), then
		// recreate the name with a NEW generation. The name-only check
		// would serve the stale transcript against the replacement; the
		// UID-bound check must fail closed not_found.
		testScheme := newScheme()
		cachedK8s := newFakeClient(testScheme)
		testSvc := session.NewCRDSessionService(
			adksession.InMemoryService(), cachedK8s, testScheme, "test-ns",
			session.WithAPIReader(cachedK8s),
		)
		testDec := session.NewServiceDecorator(testSvc)

		isCfg := session.CreateISConfig{
			RRNamespace: "test-ns", RRName: "rr-020", TaskID: "task-020",
			Username: "alice@corp", Groups: []string{"sre"}, JoinMode: v1alpha1.SessionJoinModeStart,
		}
		_, err := testSvc.CreateInvestigationSession(ctx, isCfg)
		Expect(err).NotTo(HaveOccurred())
		var early v1alpha1.InvestigationSession
		Expect(cachedK8s.Get(ctx, types.NamespacedName{Name: "is-rr-020", Namespace: "test-ns"}, &early)).To(Succeed())
		// The fake client does not assign UIDs: pin the generation's UID
		// explicitly so the link records a concrete generation.
		early.UID = "gen-020-original"
		Expect(cachedK8s.Update(ctx, &early)).To(Succeed())
		early.Status.Phase = v1alpha1.SessionPhaseActive
		Expect(cachedK8s.Status().Update(ctx, &early)).To(Succeed())
		boundUID := early.UID
		Expect(boundUID).NotTo(BeEmpty(), "sanity: the generation UID is pinned")

		createCtx := auth.WithUserIdentity(ctx, &auth.UserIdentity{Username: "alice@corp", Groups: []string{"sre"}})
		claimCtx := session.WithCreateContext(createCtx, &session.CreateContext{TaskID: "task-020"})
		_, err = testDec.Create(claimCtx, &adksession.CreateRequest{AppName: "kubernaut", UserID: "alice@corp", SessionID: "sess-020a"})
		Expect(err).NotTo(HaveOccurred())

		// A2A redelivery joins the existing IS and binds in RETENTION
		// mode, its link recording the live generation's UID.
		_, err = testSvc.CreateInvestigationSession(ctx, session.CreateISConfig{
			RRNamespace: "test-ns", RRName: "rr-020", TaskID: "task-020-other",
			Username: "alice@corp", Groups: []string{"sre"}, JoinMode: v1alpha1.SessionJoinModeStart,
		})
		Expect(err).NotTo(HaveOccurred())
		retentionCtx := session.WithCreateContext(createCtx, &session.CreateContext{TaskID: "task-020-other"})
		_, err = testDec.Create(retentionCtx, &adksession.CreateRequest{AppName: "kubernaut", UserID: "alice@corp", SessionID: "sess-020e"})
		Expect(err).NotTo(HaveOccurred())
		getRespE, err := testSvc.Get(ctx, &adksession.GetRequest{AppName: "kubernaut", UserID: "alice@corp", SessionID: "sess-020e"})
		Expect(err).NotTo(HaveOccurred())
		evtE := adksession.NewEvent(ctx, "inv-020e")
		evtE.LLMResponse = model.LLMResponse{Content: &genai.Content{Role: "model", Parts: []*genai.Part{{Text: "020e turn"}}}}
		evtE.Timestamp = time.Date(2026, 12, 21, 12, 5, 0, 0, time.UTC)
		Expect(testSvc.AppendEvent(ctx, getRespE.Session, evtE)).To(Succeed())
		_, err = testSvc.GetTranscript(ctx, session.TranscriptRequest{SessionID: "sess-020e", UserID: "alice@corp"})
		Expect(err).NotTo(HaveOccurred(), "sanity: the redelivery reads while the bound generation lives")

		// Delete the bound generation WITHOUT sweeping (the redelivery's
		// process-local entries stay), then recreate the name as a NEW
		// generation with a different UID.
		Expect(cachedK8s.Delete(ctx, &early)).To(Succeed())
		replacement := &v1alpha1.InvestigationSession{
			ObjectMeta: metav1.ObjectMeta{Name: "is-rr-020", Namespace: "test-ns", UID: "gen-020-replacement"},
			Spec:       early.Spec,
		}
		Expect(cachedK8s.Create(ctx, replacement)).To(Succeed())
		var reloaded v1alpha1.InvestigationSession
		Expect(cachedK8s.Get(ctx, types.NamespacedName{Name: "is-rr-020", Namespace: "test-ns"}, &reloaded)).To(Succeed())
		Expect(reloaded.UID).NotTo(Equal(boundUID), "sanity: the replacement is a new generation")

		// The expired redelivery fails closed against the replacement:
		// the name exists, but the bound generation does not.
		_, err = testSvc.GetTranscript(ctx, session.TranscriptRequest{SessionID: "sess-020e", UserID: "alice@corp"})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("not found"),
			"a replacement CRD reusing the name must not resurrect the expired redelivery's transcript (UID-bound retention link)")
	})
})

type allowAllAuthorizer struct{}

func (allowAllAuthorizer) Check(context.Context, string, []string, string) (bool, error) {
	return true, nil
}

type nopAuditor struct{}

func (nopAuditor) Emit(context.Context, *audit.Event) {}

// recordingAuditor captures audit events for the ambiguous-commit probe.
type recordingAuditor struct{ events []*audit.Event }

func (r *recordingAuditor) Emit(_ context.Context, event *audit.Event) {
	r.events = append(r.events, event)
}

// flakyReader wraps a client.Client whose Get fails transiently while the
// counter is positive, then delegates (a real NotFound when the backing
// store lacks the object) — the uncached-reader stand-in for a transient
// sweep failure followed by the API server's post-deletion truth.
type flakyReader struct {
	client.Client
	getFailures *int
}

func (f *flakyReader) Get(ctx context.Context, key types.NamespacedName, obj client.Object, opts ...client.GetOption) error {
	if f.getFailures != nil && *f.getFailures > 0 {
		*f.getFailures--
		return errors.New("transient apiserver read error")
	}
	return f.Client.Get(ctx, key, obj, opts...)
}

// racingReader fabricates a found object on its FIRST Get (the read-time
// retention backstop passes) and delegates every later Get to its empty
// backing store (real NotFound) — the mid-read deletion truth for the
// OWNER-014 sweep-race probe.
type racingReader struct {
	client.Client
	firstSeen *bool
}

func (r *racingReader) Get(ctx context.Context, key types.NamespacedName, obj client.Object, opts ...client.GetOption) error {
	if r.firstSeen != nil && !*r.firstSeen {
		*r.firstSeen = true
		return nil // fabricated found: the backstop's pre-read check passes
	}
	return r.Client.Get(ctx, key, obj, opts...)
}

// racingDelegate wraps the ADK delegate so its Get triggers the retention
// sweep mid-read (OWNER-014): the delegate still returns the stored events
// while the sweep has wiped the process-local read eligibility. ARMED
// gating (CodeRabbit r5027845947): the test's own setup calls
// (Get/AppendEvent) go through this delegate too — without the gate they
// would consume racingReader's fabricated read and trigger the sweep
// before the transcript request, making the test pass at the EARLIER
// retention check instead of exercising the post-read eligibility recheck.
type racingDelegate struct {
	adksession.Service
	onGet func(ctx context.Context, req *adksession.GetRequest) (*adksession.GetResponse, error)
	armed *bool
}

func (d *racingDelegate) Get(ctx context.Context, req *adksession.GetRequest) (*adksession.GetResponse, error) {
	if d.armed != nil && !*d.armed {
		return d.Service.Get(ctx, req) // setup passthrough
	}
	return d.onGet(ctx, req)
}
