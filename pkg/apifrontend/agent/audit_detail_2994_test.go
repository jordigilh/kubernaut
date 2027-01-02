package agent

import (
	"context"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ratelimit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/session"
)

// BR-AUDIT-005 (#2994 Slice 1): the A2A-path tool.executed Detail must carry
// session_id and execution_duration_ms (audit.buildToolExecutedPayload reads
// both), and the a2a_tool rate-limit denial must carry limit_type
// (buildRateLimitDeniedPayload reads it) — or the REQUIRED fields persist
// empty (SOC2 CC7.2, FedRAMP AU-2/AU-3, ASVS v5.0.0 V16.2.1/V16.2.4/V16.5.3).
var _ = Describe("A2A audit detail keys (#2994)", func() {
	It("UT-AF-2994-011: tool.executed carries session_id from the CreateContext", func() {
		auditor := &capturingAuditor{}
		_, callback := newAuditToolCallbacks(auditor, nil, "kubernaut-system")

		ctx := auth.WithUserIdentity(context.Background(), &auth.UserIdentity{Username: "sre-2994"})
		ctx = session.WithCreateContext(ctx, &session.CreateContext{SessionID: "sess-2994-a2a", TaskID: "task-2994-011"})
		tc := fakeToolContext{Context: ctx}

		_, err := callback(tc, fakeTool{name: "kubernaut_list_remediations"}, nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(auditor.events).To(HaveLen(1))
		Expect(auditor.events[0].Detail["session_id"]).To(Equal("sess-2994-a2a"),
			"BR-AUDIT-005/AU-3: buildToolExecutedPayload reads session_id; the A2A path never wrote it")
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
