package agent

import (
	"context"
	"strconv"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	adksession "google.golang.org/adk/v2/session"
	"sigs.k8s.io/controller-runtime/pkg/client"
	k8sfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	isv1alpha1 "github.com/jordigilh/kubernaut/api/investigationsession/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ratelimit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/session"
)

// new2994IndexedFakeClient builds a fake client with the IS CRD scheme and
// the RR-name index the session service's reconcile paths read.
func new2994IndexedFakeClient() client.Client {
	return k8sfake.NewClientBuilder().
		WithScheme(testCRDScheme()).
		WithStatusSubresource(&isv1alpha1.InvestigationSession{}).
		WithIndex(&isv1alpha1.InvestigationSession{}, session.FieldIndexRRName,
			func(obj client.Object) []string {
				is := obj.(*isv1alpha1.InvestigationSession)
				if is.Spec.RemediationRequestRef.Name == "" {
					return nil
				}
				return []string{is.Spec.RemediationRequestRef.Name}
			}).
		Build()
}

// BR-AUDIT-005: the A2A-path tool.executed Detail must carry
// session_id and execution_duration_ms (audit.buildToolExecutedPayload reads
// both), and the a2a_tool rate-limit denial must carry limit_type
// (buildRateLimitDeniedPayload reads it) — or the REQUIRED fields persist
// empty (SOC2 CC7.2, FedRAMP AU-2/AU-3, ASVS v5.0.0 V16.2.1/V16.2.4/V16.5.3).
var _ = Describe("A2A audit detail keys (#2994)", func() {
	It("UT-AF-2994-011: tool.executed carries session_id as the IS CRD name, not the A2A ContextID", func() {
		k8sClient := new2994IndexedFakeClient()
		svc := session.NewCRDSessionService(adksession.InMemoryService(), k8sClient, testCRDScheme(), "kubernaut-system")
		auditor := &capturingAuditor{}
		_, callback := newAuditToolCallbacks(auditor, svc, "kubernaut-system")

		// CreateInvestigationSession creates is-rr-011 linked under the
		// A2A task ID; the tool callback's CreateContext carries the
		// DISTINCT ContextID the launcher assigned after session Create.
		_, err := svc.CreateInvestigationSession(context.Background(), session.CreateISConfig{
			RRNamespace: "kubernaut-system", RRName: "rr-011", TaskID: "task-2994-011",
			Username: "sre-2994", JoinMode: isv1alpha1.SessionJoinModeStart,
		})
		Expect(err).NotTo(HaveOccurred())

		ctx := auth.WithUserIdentity(context.Background(), &auth.UserIdentity{Username: "sre-2994"})
		ctx = session.WithCreateContext(ctx, &session.CreateContext{SessionID: "ctx-2994-011-a2a", TaskID: "task-2994-011"})
		tc := fakeToolContext{Context: ctx}

		_, err = callback(tc, fakeTool{name: "kubernaut_list_remediations"}, nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(auditor.events).To(HaveLen(1))
		Expect(auditor.events[0].Detail["session_id"]).To(Equal("is-rr-011"),
			"BR-AUDIT-005/AU-3: the schema defines tool.executed.session_id as the InvestigationSession CRD name; the ContextID cannot join session.* events keyed is-<rr>")
		Expect(auditor.events[0].Detail["session_id"]).NotTo(Equal("ctx-2994-011-a2a"),
			"the A2A ContextID is not the session identity on the wire")
	})

	It("UT-AF-2994-036: a ContextID distinct from the CRD name still resolves the CRD name for session_id", func() {
		k8sClient := new2994IndexedFakeClient()
		svc := session.NewCRDSessionService(adksession.InMemoryService(), k8sClient, testCRDScheme(), "kubernaut-system")
		auditor := &capturingAuditor{}
		_, callback := newAuditToolCallbacks(auditor, svc, "kubernaut-system")

		_, err := svc.CreateInvestigationSession(context.Background(), session.CreateISConfig{
			RRNamespace: "kubernaut-system", RRName: "rr-036", TaskID: "task-2994-036-t1",
			Username: "sre-2994", JoinMode: isv1alpha1.SessionJoinModeStart,
		})
		Expect(err).NotTo(HaveOccurred())

		ctx := auth.WithUserIdentity(context.Background(), &auth.UserIdentity{Username: "sre-2994"})
		ctx = session.WithCreateContext(ctx, &session.CreateContext{SessionID: "ctx-2994-036", TaskID: "task-2994-036-t1"})
		tc := fakeToolContext{Context: ctx}

		_, err = callback(tc, fakeTool{name: "kubernaut_investigate"}, nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(auditor.events).To(HaveLen(1))
		Expect(auditor.events[0].Detail["session_id"]).To(Equal("is-rr-036"),
			"BR-AUDIT-005/AU-3: tool records must join session.* events — the CRD name, never the ContextID")
	})

	It("UT-AF-2994-038: a later turn with a NEW task ID and the SAME ContextID resolves via the memoized association", func() {
		k8sClient := new2994IndexedFakeClient()
		svc := session.NewCRDSessionService(adksession.InMemoryService(), k8sClient, testCRDScheme(), "kubernaut-system")
		auditor := &capturingAuditor{}
		_, callback := newAuditToolCallbacks(auditor, svc, "kubernaut-system")

		_, err := svc.CreateInvestigationSession(context.Background(), session.CreateISConfig{
			RRNamespace: "kubernaut-system", RRName: "rr-038", TaskID: "task-2994-038-t1",
			Username: "sre-2994", JoinMode: isv1alpha1.SessionJoinModeStart,
		})
		Expect(err).NotTo(HaveOccurred())

		ctx := auth.WithUserIdentity(context.Background(), &auth.UserIdentity{Username: "sre-2994"})
		// Turn 1: the taskID hit memoizes crdIndex[ctx-2994-038] = is-rr-038.
		ctx = session.WithCreateContext(ctx, &session.CreateContext{SessionID: "ctx-2994-038", TaskID: "task-2994-038-t1"})
		_, err = callback(fakeToolContext{Context: ctx}, fakeTool{name: "kubernaut_investigate"}, nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())

		// Turn 2: a NEW task ID, same stable ContextID — resolution must
		// come from the memoized ContextID association.
		ctx2 := session.WithCreateContext(ctx, &session.CreateContext{SessionID: "ctx-2994-038", TaskID: "task-2994-038-t2"})
		_, err = callback(fakeToolContext{Context: ctx2}, fakeTool{name: "kubernaut_remediate"}, nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())

		Expect(auditor.events).To(HaveLen(2))
		Expect(auditor.events[1].Detail["session_id"]).To(Equal("is-rr-038"),
			"BR-AUDIT-005/AU-3: the stable ContextID must keep resolving the CRD name across turns with fresh task IDs")
	})

	It("UT-AF-2994-039: an unresolved identity keeps the ContextID fallback — never empty, never fabricated", func() {
		k8sClient := new2994IndexedFakeClient()
		svc := session.NewCRDSessionService(adksession.InMemoryService(), k8sClient, testCRDScheme(), "kubernaut-system")
		auditor := &capturingAuditor{}
		_, callback := newAuditToolCallbacks(auditor, svc, "kubernaut-system")

		// No CRD was created for this task — resolution returns "" and the
		// callback keeps the CreateContext's session identity.
		ctx := auth.WithUserIdentity(context.Background(), &auth.UserIdentity{Username: "sre-2994"})
		ctx = session.WithCreateContext(ctx, &session.CreateContext{SessionID: "ctx-2994-039", TaskID: "task-2994-039"})
		tc := fakeToolContext{Context: ctx}

		_, err := callback(tc, fakeTool{name: "kubernaut_list_remediations"}, nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(auditor.events).To(HaveLen(1))
		Expect(auditor.events[0].Detail["session_id"]).To(Equal("ctx-2994-039"),
			"documented degradation lane: an unresolved CRD name keeps the real ContextID identity rather than emptying or fabricating one")
	})

	It("UT-AF-2994-012: tool.executed carries execution_duration_ms from the paired Before callback", func() {
		auditor := &capturingAuditor{}
		before, after := newAuditToolCallbacks(auditor, nil, "kubernaut-system")

		ctx := auth.WithUserIdentity(context.Background(), &auth.UserIdentity{Username: "sre-2994"})
		tc := fakeToolContext{Context: ctx}
		t := fakeTool{name: "kubernaut_list_remediations"}

		_, err := before(tc, t, nil)
		Expect(err).NotTo(HaveOccurred())
		// A real tool body runs here; a short sleep keeps the duration
		// observable without asserting a lower bound tied to scheduler noise.
		time.Sleep(20 * time.Millisecond)
		_, err = after(tc, t, nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())

		Expect(auditor.events).To(HaveLen(1))
		detail := auditor.events[0].Detail
		Expect(detail).To(HaveKey("execution_duration_ms"),
			"BR-AUDIT-005/AU-3: buildToolExecutedPayload reads execution_duration_ms; the A2A path never wrote it")
		duration, convErr := strconv.Atoi(detail["execution_duration_ms"])
		Expect(convErr).NotTo(HaveOccurred())
		Expect(duration).To(BeNumerically(">=", 10))
	})

	It("UT-AF-2994-013: a2a_tool rate-limit denial carries limit_type", func() {
		auditor := &capturingAuditor{}
		limiter := ratelimit.NewUserLimiter(ratelimit.PerUserConfig{ToolCallsPerMinute: 0})
		defer limiter.Stop()
		guard := newRateLimitGuard(limiter, auditor)

		ctx := auth.WithUserIdentity(context.Background(), &auth.UserIdentity{Username: "sre-2994"})
		tc := fakeToolContext{Context: ctx}

		_, err := guard(tc, fakeTool{name: "kubernaut_list_remediations"}, nil)
		Expect(err).NotTo(HaveOccurred())

		Expect(auditor.events).To(HaveLen(1))
		Expect(auditor.events[0].Type).To(Equal(audit.EventRateLimitDenied))
		Expect(auditor.events[0].Detail["limit_type"]).To(Equal("a2a_tool"),
			"BR-AUDIT-005/AU-3: buildRateLimitDeniedPayload reads limit_type; the tier key was never mapped")
	})

	It("UT-AF-2994-026: absent CreateContext leaves the tool.executed detail without a session_id key", func() {
		auditor := &capturingAuditor{}
		_, callback := newAuditToolCallbacks(auditor, nil, "kubernaut-system")

		// No session.WithCreateContext: CreateContextFromContext returns
		// nil and the sc==nil branch must write NO session_id key -- an
		// absent key, not an empty-string fabrication.
		ctx := auth.WithUserIdentity(context.Background(), &auth.UserIdentity{Username: "sre-2994"})
		tc := fakeToolContext{Context: ctx}

		_, err := callback(tc, fakeTool{name: "kubernaut_list_remediations"}, nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(auditor.events).To(HaveLen(1))
		Expect(auditor.events[0].Detail).NotTo(HaveKey("session_id"),
			"BR-AUDIT-005/AU-3: the sc==nil boundary must leave session_id absent; an empty-string fabrication would collide with the REQUIRED-payload semantics pinned in UT-AF-2994-024")
	})

	It("UT-AF-2994-035: a start older than the sweep cutoff still yields execution_duration_ms — the audit lane runs no sweeper", func() {
		ctx := auth.WithUserIdentity(context.Background(), &auth.UserIdentity{Username: "sre-2994"})

		// Defect probe: the sweep body evicts by AGE, not liveness — it
		// would drop the start of a blocking investigation still running
		// past the 5-minute cutoff, which is why the audit callbacks run
		// no sweeper (the metrics lane keeps it: its loss is a missing
		// histogram sample, not a corrupted audit record).
		var probe sync.Map
		probe.Store("call-2994-035-probe", time.Now().Add(-6*time.Minute))
		evictStaleStarts(&probe, time.Now().Add(-5*time.Minute))
		_, evicted := probe.Load("call-2994-035-probe")
		Expect(evicted).To(BeFalse(), "the sweep body drops >5-minute entries regardless of liveness — the eviction semantics behind the no-sweep decision")

		// GREEN contract: with no sweeper on the audit lane's starts map,
		// a start older than the sweep cutoff survives until the call's
		// After callback consumes it — the duration consumer computes
		// from the real capture.
		var starts sync.Map
		starts.Store("call-2994-035", time.Now().Add(-6*time.Minute))

		detail := map[string]string{}
		recordAuditToolDuration(&starts, fakeToolContext{Context: ctx, functionCallID: "call-2994-035"}, detail)

		Expect(detail).To(HaveKey("execution_duration_ms"),
			"BR-AUDIT-005/AU-3: an ACTIVE call older than the sweep cutoff keeps its start; the sweeper must not evict it and persist duration 0")
		duration, convErr := strconv.Atoi(detail["execution_duration_ms"])
		Expect(convErr).NotTo(HaveOccurred())
		Expect(duration).To(BeNumerically(">=", 300000),
			"the real ~6-minute capture, not the sweep-eaten 0")
	})

	It("UT-AF-2994-027: execution durations key by FunctionCallID — two distinct calls keep their own starts", func() {
		auditor := &capturingAuditor{}
		before, after := newAuditToolCallbacks(auditor, nil, "kubernaut-system")

		ctx := auth.WithUserIdentity(context.Background(), &auth.UserIdentity{Username: "sre-2994"})
		tcA := fakeToolContext{Context: ctx, functionCallID: "call-2994-027-a"}
		tcB := fakeToolContext{Context: ctx, functionCallID: "call-2994-027-b"}
		t := fakeTool{name: "kubernaut_list_remediations"}

		// A starts first and ends last; B is nested inside A's window.
		_, err := before(tcA, t, nil)
		Expect(err).NotTo(HaveOccurred())
		time.Sleep(30 * time.Millisecond)
		_, err = before(tcB, t, nil)
		Expect(err).NotTo(HaveOccurred())
		time.Sleep(30 * time.Millisecond)
		_, err = after(tcB, t, nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		_, err = after(tcA, t, nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())

		// Emission order: B's after ran first.
		Expect(auditor.events).To(HaveLen(2))
		durB, convErr := strconv.Atoi(auditor.events[0].Detail["execution_duration_ms"])
		Expect(convErr).NotTo(HaveOccurred())
		durA, convErr := strconv.Atoi(auditor.events[1].Detail["execution_duration_ms"])
		Expect(convErr).NotTo(HaveOccurred())
		Expect(durB).To(BeNumerically(">=", 20),
			"BR-AUDIT-005/AU-3: B's duration must come from B's own start capture")
		Expect(durA).To(BeNumerically(">", durB),
			"BR-AUDIT-005/AU-3: recordAuditToolDuration keys starts by FunctionCallID; a mis-keying regression would swap or drop the two durations")
	})
})
