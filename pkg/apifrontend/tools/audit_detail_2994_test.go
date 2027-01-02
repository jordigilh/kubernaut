package tools_test

import (
	"context"
	"strconv"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ka"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/tools"
	"github.com/jordigilh/kubernaut/pkg/gateway/types"
)

// BR-AUDIT-005 (#2994 Slice 1): emitter↔builder Detail-key alignment on the
// tools surfaces (SOC2 CC7.2, FedRAMP AU-2/AU-3, ASVS v5.0.0
// V16.2.1/V16.2.4/V16.5.3).
var _ = Describe("tools audit detail keys (#2994)", func() {
	It("UT-AF-2994-014: rr.deduplicated drops the redundant existing_rr key", func() {
		rr := newTypedRRWithFingerprint("rr-deploy-web-2994", "Executing")
		rr.Spec.ClusterID = hubClusterID
		rr.Spec.SignalFingerprint = types.CalculateClusterAwareFingerprint(hubClusterID, types.ResourceIdentifier{
			Namespace: "prod", Kind: "Deployment", Name: "web", APIVersion: "apps/v1",
		})
		tc := newTypedFakeClient(rr)
		rec := &auditRecorder{}

		result, err := tools.HandleCreateRR(context.Background(), &tools.ToolDeps{
			Client:       tc,
			ControllerNS: "prod",
			Auditor:      rec,
			Triager:      defaultTestTriager("prod", "Deployment", "web"),
			ScopeChecker: testAlwaysManagedScopeChecker()}, &tools.CreateRRArgs{ClusterID: hubClusterID,
			Namespace: "prod", Kind: "Deployment", Name: "web",
			Description: "audit dedup 2994", APIVersion: "apps/v1",
		}, "bob")
		Expect(err).NotTo(HaveOccurred())
		Expect(result.AlreadyExists).To(BeTrue())

		Expect(rec.events).To(HaveLen(1))
		detail := rec.events[0].Detail
		Expect(detail).NotTo(HaveKey("existing_rr"),
			"#2994: the builder reads existing_rr_name; existing_rr was a redundant drop-shadow key")
		Expect(detail["existing_rr_name"]).To(Equal(result.RRID))
	})

	It("UT-AF-2994-015: interactive tool.executed carries execution_duration_ms", func() {
		mockMCP := &ka.MockMCPClient{
			InvokeActionFn: func(_ context.Context, _ ka.InvokeActionArgs) (*ka.InvokeActionResult, error) {
				return &ka.InvokeActionResult{Status: "active", SessionID: "session-2994"}, nil
			},
		}
		spy := &spyAuditor{}

		_, err := tools.HandleMessage(context.Background(), mockMCP, tools.InteractiveActionArgs{
			RRID:    "rr-prod-001",
			Message: "inspect logs",
		}, spy)
		Expect(err).NotTo(HaveOccurred())

		Expect(spy.events).To(HaveLen(1))
		detail := spy.events[0].Detail
		Expect(detail).To(HaveKey("execution_duration_ms"),
			"BR-AUDIT-005/AU-3: buildToolExecutedPayload reads execution_duration_ms; the interactive path never wrote it")
		duration, convErr := strconv.Atoi(detail["execution_duration_ms"])
		Expect(convErr).NotTo(HaveOccurred())
		Expect(duration).To(BeNumerically(">=", 0))
	})

	It("UT-AF-2994-016: user_session cap denial carries limit_type", func() {
		limiter := newSessionCapLimiter(1)
		mockMCP := &ka.MockMCPClient{
			StartInvestigationFn: liveSessionStartFn("sess-cap-2994"),
		}
		recorder := &auditRecorder{}
		cfg := &tools.InvestigateConfig{
			MCPClient:      mockMCP,
			SessionLimiter: limiter,
			Auditor:        recorder,
		}
		ctx := sessionCapUserCtx("alice")

		_, err := tools.HandleInvestigationMCPWithRegistry(ctx, cfg,
			tools.InvestigateMCPArgs{RRID: "rr-cap-2994a"}, false, "")
		Expect(err).NotTo(HaveOccurred())
		_, err = tools.HandleInvestigationMCPWithRegistry(ctx, cfg,
			tools.InvestigateMCPArgs{RRID: "rr-cap-2994b"}, false, "")
		Expect(err).To(HaveOccurred())

		var denial *audit.Event
		for _, e := range recorder.events {
			if e.Type == audit.EventRateLimitDenied {
				denial = e
			}
		}
		Expect(denial).NotTo(BeNil(), "EventRateLimitDenied must be emitted on cap refusal")
		Expect(denial.Detail["limit_type"]).To(Equal("user_session"),
			"BR-AUDIT-005/AU-3: buildRateLimitDeniedPayload reads limit_type; the tier key was never mapped")
	})

	It("UT-AF-2994-017: get_approval_request AuditFields record resource_name + correlation_fingerprint per #2761", func() {
		byRarID := tools.GetApprovalRequestArgs{RARID: "rar-2994-001"}.AuditFields()
		Expect(byRarID).NotTo(HaveKey("resource_id"),
			"#2761 frozen contract: resource_id is never read by the builder; the identity key is resource_name")
		Expect(byRarID["resource_name"]).To(Equal("rar-2994-001"))
		Expect(byRarID["correlation_fingerprint"]).To(HavePrefix("sha256:"))
		Expect(byRarID["correlation_fingerprint"]).NotTo(ContainSubstring("rar-2994-001"),
			"the #2749 non-echo rule: the fingerprint never contains the raw identity")

		byName := tools.GetApprovalRequestArgs{Namespace: "payments", Name: "rar-2994-002"}.AuditFields()
		Expect(byName["resource_name"]).To(Equal("rar-2994-002"))
		Expect(byName["correlation_fingerprint"]).To(HavePrefix("sha256:"))
	})
})
