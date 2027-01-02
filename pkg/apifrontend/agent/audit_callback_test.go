package agent

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"google.golang.org/adk/v2/agent"
	adkmemory "google.golang.org/adk/v2/memory"
	adksession "google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/toolconfirmation"
	"google.golang.org/genai"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	k8sfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	isv1alpha1 "github.com/jordigilh/kubernaut/api/investigationsession/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auditlifecycle"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/session"
)

func testCRDScheme() *k8sruntime.Scheme {
	s := k8sruntime.NewScheme()
	_ = isv1alpha1.AddToScheme(s)
	return s
}

// fakeToolContext satisfies agent.Context for unit testing callbacks.
// Only context.Value is exercised; all ADK-specific methods return zero
// values. functionCallID (#2994) lets cells exercise distinct
// sync.Map-by-FunctionCallID keying; zero value keeps the historical "".
type fakeToolContext struct {
	context.Context
	functionCallID string
}

func (fakeToolContext) UserContent() *genai.Content             { return nil }
func (fakeToolContext) InvocationID() string                    { return "" }
func (fakeToolContext) AgentName() string                       { return "" }
func (fakeToolContext) ReadonlyState() adksession.ReadonlyState { return nil }
func (fakeToolContext) UserID() string                          { return "" }
func (fakeToolContext) AppName() string                         { return "" }
func (fakeToolContext) SessionID() string                       { return "" }
func (fakeToolContext) Branch() string                          { return "" }
func (fakeToolContext) Artifacts() agent.Artifacts              { return nil }
func (fakeToolContext) State() adksession.State                 { return nil }
func (c fakeToolContext) FunctionCallID() string                 { return c.functionCallID }
func (fakeToolContext) Actions() *adksession.EventActions       { return nil }
func (fakeToolContext) SearchMemory(context.Context, string) (*adkmemory.SearchResponse, error) {
	return nil, nil
}
func (fakeToolContext) ToolConfirmation() *toolconfirmation.ToolConfirmation { return nil }
func (fakeToolContext) RequestConfirmation(string, any) error                { return nil }
func (fakeToolContext) Agent() agent.Agent                                   { return nil }
func (fakeToolContext) Memory() agent.Memory                                 { return nil }
func (fakeToolContext) Session() adksession.Session                          { return nil }
func (fakeToolContext) IsolationScope() string                               { return "" }
func (fakeToolContext) RunConfig() *agent.RunConfig                          { return nil }
func (fakeToolContext) EndInvocation()                                       {}
func (fakeToolContext) Ended() bool                                          { return false }
func (fakeToolContext) ResumedInput(string) (any, bool)                      { return nil, false }
func (fakeToolContext) WithContext(ctx context.Context) agent.InvocationContext {
	return nil
}
func (fakeToolContext) WithICDelta(*agent.InvocationContextDelta) agent.InvocationContext {
	return nil
}
func (fakeToolContext) Path() string                                   { return "" }
func (fakeToolContext) RunID() string                                  { return "" }
func (fakeToolContext) SubScheduler() agent.DynamicSubScheduler        { return nil }
func (fakeToolContext) WithAgentContext(context.Context) agent.Context { return nil }
func (fakeToolContext) WithAgentTimeout(time.Duration) (agent.Context, context.CancelFunc) {
	return nil, nil
}
func (fakeToolContext) WithAgentCancel() (agent.Context, context.CancelFunc) { return nil, nil }
func (fakeToolContext) OutputForAncestors() []string                         { return nil }
func (fakeToolContext) WithDelta(*agent.CommonContextDelta) agent.Context    { return nil }

// Compile-time interface satisfaction check.
var _ agent.Context = fakeToolContext{}

// fakeTool satisfies tool.Tool for unit testing callbacks.
type fakeTool struct {
	name string
}

func (t fakeTool) Name() string      { return t.name }
func (fakeTool) Description() string { return "" }
func (fakeTool) IsLongRunning() bool { return false }

// capturingAuditor captures audit events for test assertions.
type capturingAuditor struct {
	events []*audit.Event
}

func (a *capturingAuditor) Emit(_ context.Context, event *audit.Event) {
	a.events = append(a.events, event)
}

var _ = Describe("newAuditToolCallback (#1189)", func() {
	var (
		auditor  *capturingAuditor
		callback func(agent.Context, tool.Tool, map[string]any, map[string]any, error) (map[string]any, error)
	)

	BeforeEach(func() {
		auditor = &capturingAuditor{}
		_, callback = newAuditToolCallbacks(auditor, nil, "kubernaut-system")
	})

	// ── UT-AF-2808-002: resolved-correlation fingerprint on the A2A read trail ─
	It("UT-AF-2808-002a: evidence read records the RESOLVED correlation fingerprint (AU-12, #2808)", func() {
		ctx := context.Background()
		ctx = auth.WithUserIdentity(ctx, &auth.UserIdentity{Username: "reviewer-2808"})

		tc := fakeToolContext{Context: ctx}
		_, err := callback(tc, fakeTool{name: "kubernaut_list_approval_request_evidence"},
			map[string]any{"rar_id": "rar-2761"},
			map[string]any{"rar_name": "rar-2761", "correlation_id": "rr-2808-a2a", "state": "success"},
			nil)
		Expect(err).NotTo(HaveOccurred())

		Expect(auditor.events).To(HaveLen(1))
		detail := auditor.events[0].Detail
		Expect(detail).To(HaveKey("resolved_correlation_fingerprint"))
		// The audit-lifecycle (non-echo) domain: the same fingerprint the
		// #2749 console read trail carries for this correlation.
		Expect(detail["resolved_correlation_fingerprint"]).To(Equal(auditlifecycle.CorrelationFingerprint("rr-2808-a2a")))
		for key, value := range detail {
			Expect(key).NotTo(ContainSubstring("rr-2808-a2a"), "the raw correlation is never echoed in the read trail")
			Expect(value).NotTo(ContainSubstring("rr-2808-a2a"), "the raw correlation is never echoed in the read trail")
		}
		// Read events never join the business correlation stream.
		Expect(auditor.events[0].CorrelationID).NotTo(Equal("rr-2808-a2a"))
	})

	It("UT-AF-2808-002b: no resolved fingerprint when the evidence read failed", func() {
		ctx := context.Background()
		ctx = auth.WithUserIdentity(ctx, &auth.UserIdentity{Username: "reviewer-2808"})

		tc := fakeToolContext{Context: ctx}
		_, err := callback(tc, fakeTool{name: "kubernaut_list_approval_request_evidence"},
			map[string]any{"rar_id": "rar-2761"},
			map[string]any{"correlation_id": "rr-2808-a2a"},
			fmt.Errorf("invalid input"))
		Expect(err).NotTo(HaveOccurred())

		Expect(auditor.events).To(HaveLen(1))
		_, hasResolved := auditor.events[0].Detail["resolved_correlation_fingerprint"]
		Expect(hasResolved).To(BeFalse(), "a failed read resolved nothing; no fingerprint may be fabricated")
	})

	It("UT-AF-2808-002c: no resolved fingerprint when the result carries no correlation (not_found/unavailable)", func() {
		ctx := context.Background()
		ctx = auth.WithUserIdentity(ctx, &auth.UserIdentity{Username: "reviewer-2808"})

		tc := fakeToolContext{Context: ctx}
		_, err := callback(tc, fakeTool{name: "kubernaut_list_approval_request_evidence"},
			map[string]any{"rar_id": "rar-2761"},
			map[string]any{"rar_name": "rar-2761", "correlation_id": "", "state": "not_found"},
			nil)
		Expect(err).NotTo(HaveOccurred())

		Expect(auditor.events).To(HaveLen(1))
		_, hasResolved := auditor.events[0].Detail["resolved_correlation_fingerprint"]
		Expect(hasResolved).To(BeFalse())
	})

	It("UT-AF-2808-002d: a degraded DS envelope (state unavailable/partial) still fingerprints the targeted correlation", func() {
		// CONTRACT §5 partial row: the correlation was resolved and targeted
		// even though no evidence was served; the A2A trail must attribute
		// the read to it (mirrored by IT-AF-2808-003 on the MCP path).
		ctx := context.Background()
		ctx = auth.WithUserIdentity(ctx, &auth.UserIdentity{Username: "reviewer-2808"})

		tc := fakeToolContext{Context: ctx}
		_, err := callback(tc, fakeTool{name: "kubernaut_list_approval_request_evidence"},
			map[string]any{"rar_id": "rar-2761"},
			map[string]any{"rar_name": "rar-2761", "correlation_id": "rr-2808-degraded", "state": "unavailable"},
			nil)
		Expect(err).NotTo(HaveOccurred())

		Expect(auditor.events).To(HaveLen(1))
		detail := auditor.events[0].Detail
		Expect(detail).To(HaveKeyWithValue("resolved_correlation_fingerprint", auditlifecycle.CorrelationFingerprint("rr-2808-degraded")))
		for _, value := range detail {
			Expect(value).NotTo(ContainSubstring("rr-2808-degraded"), "the raw correlation is never echoed in the read trail")
		}
	})

	It("UT-AF-1189-001: includes a2a_task_id when session CreateContext is present", func() {
		ctx := context.Background()
		ctx = session.WithCreateContext(ctx, &session.CreateContext{TaskID: "task-abc-123"})
		ctx = auth.WithUserIdentity(ctx, &auth.UserIdentity{Username: "sre-alice"})

		tc := fakeToolContext{Context: ctx}
		_, err := callback(tc, fakeTool{name: "kubectl_list_events"}, nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())

		Expect(auditor.events).To(HaveLen(1))
		Expect(auditor.events[0].Detail["a2a_task_id"]).To(Equal("task-abc-123"))
	})

	It("UT-AF-1189-002: omits a2a_task_id when no session CreateContext", func() {
		ctx := context.Background()
		ctx = auth.WithUserIdentity(ctx, &auth.UserIdentity{Username: "sre-bob"})

		tc := fakeToolContext{Context: ctx}
		_, err := callback(tc, fakeTool{name: "kubectl_list_events"}, nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())

		Expect(auditor.events).To(HaveLen(1))
		_, hasTaskID := auditor.events[0].Detail["a2a_task_id"]
		Expect(hasTaskID).To(BeFalse())
	})

	It("UT-AF-1189-003: non-correlation tool does not trigger RR correlation (#1332 redesign)", func() {
		ctx := context.Background()
		ctx = session.WithCreateContext(ctx, &session.CreateContext{TaskID: "task-xyz"})
		ctx = auth.WithUserIdentity(ctx, &auth.UserIdentity{Username: "sre-carol"})

		output := map[string]any{"rr_id": "rr-prod-001"}
		tc := fakeToolContext{Context: ctx}
		_, err := callback(tc, fakeTool{name: "kubernaut_list_remediations"}, nil, output, nil)
		Expect(err).NotTo(HaveOccurred())

		Expect(auditor.events).To(HaveLen(1))
		_, hasRRID := auditor.events[0].Detail["rr_id"]
		Expect(hasRRID).To(BeFalse(), "non-correlation tools must not set rr_id")
		Expect(auditor.events[0].Detail["a2a_task_id"]).To(Equal("task-xyz"))
	})

	It("UT-AF-1189-004: omits rr_id when non-correlation tool fails", func() {
		ctx := context.Background()
		ctx = session.WithCreateContext(ctx, &session.CreateContext{TaskID: "task-fail"})
		ctx = auth.WithUserIdentity(ctx, &auth.UserIdentity{Username: "sre-dave"})

		tc := fakeToolContext{Context: ctx}
		toolErr := fmt.Errorf("creation failed")
		_, err := callback(tc, fakeTool{name: "kubernaut_list_remediations"}, nil, nil, toolErr)
		Expect(err).NotTo(HaveOccurred())

		Expect(auditor.events).To(HaveLen(1))
		_, hasRRID := auditor.events[0].Detail["rr_id"]
		Expect(hasRRID).To(BeFalse())
		Expect(auditor.events[0].Detail["tool_outcome"]).To(Equal("failure"))
	})

	It("UT-AF-1189-005: omits rr_id for non-correlation tools", func() {
		ctx := context.Background()
		ctx = session.WithCreateContext(ctx, &session.CreateContext{TaskID: "task-other"})

		output := map[string]any{"rr_id": "should-not-appear"}
		tc := fakeToolContext{Context: ctx}
		_, err := callback(tc, fakeTool{name: "kubectl_list_events"}, nil, output, nil)
		Expect(err).NotTo(HaveOccurred())

		Expect(auditor.events).To(HaveLen(1))
		_, hasRRID := auditor.events[0].Detail["rr_id"]
		Expect(hasRRID).To(BeFalse())
	})

	It("UT-AF-1189-006: records user identity in audit event", func() {
		ctx := context.Background()
		ctx = auth.WithUserIdentity(ctx, &auth.UserIdentity{Username: "sre-eve"})

		tc := fakeToolContext{Context: ctx}
		_, err := callback(tc, fakeTool{name: "kubectl_list"}, map[string]any{"namespace": "prod"}, nil, nil)
		Expect(err).NotTo(HaveOccurred())

		Expect(auditor.events).To(HaveLen(1))
		Expect(auditor.events[0].UserID).To(Equal("sre-eve"))
		Expect(auditor.events[0].Detail["namespace"]).To(Equal("prod"))
	})
})

var _ = Describe("IS CRD creation callback (race fix)", func() {

	newIndexedFakeClient := func() client.Client {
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

	It("UT-AF-1326-090: non-correlation tool does NOT create IS CRD (#1332 redesign)", func() {
		k8sClient := newIndexedFakeClient()
		svc := session.NewCRDSessionService(
			adksession.InMemoryService(), k8sClient, testCRDScheme(), "kubernaut-system",
		)

		auditor := &capturingAuditor{}
		_, cb := newAuditToolCallbacks(auditor, svc, "kubernaut-system")

		ctx := context.Background()
		ctx = auth.WithUserIdentity(ctx, &auth.UserIdentity{
			Username: "admin",
			Groups:   []string{"system:masters"},
		})

		output := map[string]any{"rr_id": "rr-abc123-def456"}
		tc := fakeToolContext{Context: ctx}
		_, err := cb(tc, fakeTool{name: "kubernaut_list_remediations"}, nil, output, nil)
		Expect(err).NotTo(HaveOccurred())

		var isList isv1alpha1.InvestigationSessionList
		Expect(k8sClient.List(ctx, &isList)).To(Succeed())
		Expect(isList.Items).To(BeEmpty(), "IS CRD creation removed from callback — now done inside kubernaut_investigate")
	})

	It("UT-AF-1326-091: non-correlation tool does not set rr_id in audit (#1332 redesign)", func() {
		auditor := &capturingAuditor{}
		_, cb := newAuditToolCallbacks(auditor, nil, "kubernaut-system")

		ctx := context.Background()
		ctx = auth.WithUserIdentity(ctx, &auth.UserIdentity{Username: "admin"})

		output := map[string]any{"rr_id": "rr-no-svc-091"}
		tc := fakeToolContext{Context: ctx}
		_, err := cb(tc, fakeTool{name: "kubernaut_list_remediations"}, nil, output, nil)
		Expect(err).NotTo(HaveOccurred())

		Expect(auditor.events).To(HaveLen(1))
		_, hasRRID := auditor.events[0].Detail["rr_id"]
		Expect(hasRRID).To(BeFalse(), "non-correlation tools must not set rr_id")
	})

	It("UT-AF-1326-092: non-correlation tool failure does not create IS CRD", func() {
		k8sClient := newIndexedFakeClient()
		svc := session.NewCRDSessionService(
			adksession.InMemoryService(), k8sClient, testCRDScheme(), "kubernaut-system",
		)

		auditor := &capturingAuditor{}
		_, cb := newAuditToolCallbacks(auditor, svc, "kubernaut-system")

		ctx := context.Background()
		ctx = auth.WithUserIdentity(ctx, &auth.UserIdentity{Username: "admin"})

		tc := fakeToolContext{Context: ctx}
		toolErr := fmt.Errorf("creation failed")
		_, err := cb(tc, fakeTool{name: "kubernaut_list_remediations"}, nil, nil, toolErr)
		Expect(err).NotTo(HaveOccurred())

		var isList isv1alpha1.InvestigationSessionList
		Expect(k8sClient.List(ctx, &isList)).To(Succeed())
		Expect(isList.Items).To(BeEmpty(), "no IS CRD on tool failure")
	})

	It("UT-AF-1326-093: callback skips IS CRD when no user identity in context", func() {
		k8sClient := newIndexedFakeClient()
		svc := session.NewCRDSessionService(
			adksession.InMemoryService(), k8sClient, testCRDScheme(), "kubernaut-system",
		)

		auditor := &capturingAuditor{}
		_, cb := newAuditToolCallbacks(auditor, svc, "kubernaut-system")

		ctx := context.Background()

		output := map[string]any{"rr_id": "rr-no-identity-093"}
		tc := fakeToolContext{Context: ctx}
		_, err := cb(tc, fakeTool{name: "kubernaut_list_remediations"}, nil, output, nil)
		Expect(err).NotTo(HaveOccurred())

		var isList isv1alpha1.InvestigationSessionList
		Expect(k8sClient.List(ctx, &isList)).To(Succeed())
		Expect(isList.Items).To(BeEmpty(), "no IS CRD without user identity")
	})

})

var _ = Describe("Audit callback — Intent-Based Tool Redesign (#1332)", func() {
	var (
		auditor  *capturingAuditor
		callback func(agent.Context, tool.Tool, map[string]any, map[string]any, error) (map[string]any, error)
	)

	BeforeEach(func() {
		auditor = &capturingAuditor{}
		_, callback = newAuditToolCallbacks(auditor, nil, "kubernaut-system")
	})

	Describe("A2A task-to-RR correlation for kubernaut_remediate (TI-05)", func() {
		It("UT-AF-1332-020: kubernaut_remediate success sets sc.RRName and sc.RRNamespace", func() {
			ctx := context.Background()
			sc := &session.CreateContext{TaskID: "task-rem-001"}
			ctx = session.WithCreateContext(ctx, sc)
			ctx = auth.WithUserIdentity(ctx, &auth.UserIdentity{Username: "sre-alice"})

			output := map[string]any{"rr_id": "rr-remediate-001"}
			tc := fakeToolContext{Context: ctx}
			_, err := callback(tc, fakeTool{name: "kubernaut_remediate"}, nil, output, nil)
			Expect(err).NotTo(HaveOccurred())

			Expect(sc.RRName).To(Equal("rr-remediate-001"))
			Expect(sc.RRNamespace).To(Equal("kubernaut-system"))
			Expect(auditor.events).To(HaveLen(1))
			Expect(auditor.events[0].Detail["rr_id"]).To(Equal("rr-remediate-001"))
		})

		It("UT-AF-1332-021: kubernaut_investigate success sets sc.RRName and sc.RRNamespace", func() {
			ctx := context.Background()
			sc := &session.CreateContext{TaskID: "task-inv-001"}
			ctx = session.WithCreateContext(ctx, sc)
			ctx = auth.WithUserIdentity(ctx, &auth.UserIdentity{Username: "sre-bob"})

			output := map[string]any{"rr_id": "rr-investigate-001"}
			tc := fakeToolContext{Context: ctx}
			_, err := callback(tc, fakeTool{name: "kubernaut_investigate"}, nil, output, nil)
			Expect(err).NotTo(HaveOccurred())

			Expect(sc.RRName).To(Equal("rr-investigate-001"))
			Expect(sc.RRNamespace).To(Equal("kubernaut-system"))
			Expect(auditor.events).To(HaveLen(1))
			Expect(auditor.events[0].Detail["rr_id"]).To(Equal("rr-investigate-001"))
		})
	})

	Describe("NO IS creation from audit callback (TI-06)", func() {
		It("UT-AF-1332-022: kubernaut_remediate does NOT create IS CRD", func() {
			k8sClient := k8sfake.NewClientBuilder().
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

			svc := session.NewCRDSessionService(
				adksession.InMemoryService(), k8sClient, testCRDScheme(), "kubernaut-system",
			)

			aud := &capturingAuditor{}
			_, cb := newAuditToolCallbacks(aud, svc, "kubernaut-system")

			ctx := context.Background()
			ctx = auth.WithUserIdentity(ctx, &auth.UserIdentity{
				Username: "admin",
				Groups:   []string{"system:masters"},
			})

			output := map[string]any{"rr_id": "rr-no-is-022"}
			tc := fakeToolContext{Context: ctx}
			_, err := cb(tc, fakeTool{name: "kubernaut_remediate"}, nil, output, nil)
			Expect(err).NotTo(HaveOccurred())

			var isList isv1alpha1.InvestigationSessionList
			Expect(k8sClient.List(ctx, &isList)).To(Succeed())
			Expect(isList.Items).To(BeEmpty(), "kubernaut_remediate must NOT create IS CRD")
		})

		It("UT-AF-1332-023: kubernaut_investigate does NOT create IS CRD from callback", func() {
			k8sClient := k8sfake.NewClientBuilder().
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

			svc := session.NewCRDSessionService(
				adksession.InMemoryService(), k8sClient, testCRDScheme(), "kubernaut-system",
			)

			aud := &capturingAuditor{}
			_, cb := newAuditToolCallbacks(aud, svc, "kubernaut-system")

			ctx := context.Background()
			ctx = auth.WithUserIdentity(ctx, &auth.UserIdentity{
				Username: "admin",
				Groups:   []string{"system:masters"},
			})

			output := map[string]any{"rr_id": "rr-no-is-023", "session_id": "sess-023"}
			tc := fakeToolContext{Context: ctx}
			_, err := cb(tc, fakeTool{name: "kubernaut_investigate"}, nil, output, nil)
			Expect(err).NotTo(HaveOccurred())

			var isList isv1alpha1.InvestigationSessionList
			Expect(k8sClient.List(ctx, &isList)).To(Succeed())
			Expect(isList.Items).To(BeEmpty(), "kubernaut_investigate creates IS inside tool, NOT callback")
		})

		It("UT-AF-1332-024: non-correlation tool does not trigger correlation or IS", func() {
			ctx := context.Background()
			sc := &session.CreateContext{TaskID: "task-old-tool"}
			ctx = session.WithCreateContext(ctx, sc)
			ctx = auth.WithUserIdentity(ctx, &auth.UserIdentity{Username: "sre-old"})

			output := map[string]any{"rr_id": "rr-old-tool-024"}
			tc := fakeToolContext{Context: ctx}
			_, err := callback(tc, fakeTool{name: "kubernaut_list_remediations"}, nil, output, nil)
			Expect(err).NotTo(HaveOccurred())

			Expect(sc.RRName).To(BeEmpty(), "non-correlation tools should not set correlation")
		})
	})
})
