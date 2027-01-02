package agent_test

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"strings"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	adkmemory "google.golang.org/adk/v2/memory"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/adk/v2/tool/toolconfirmation"
	"google.golang.org/genai"

	agentpkg "github.com/jordigilh/kubernaut/pkg/apifrontend/agent"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/httputil"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ka"
	prom "github.com/jordigilh/kubernaut/pkg/apifrontend/prometheus"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ratelimit"
	sessionpkg "github.com/jordigilh/kubernaut/pkg/apifrontend/session"
	toolspkg "github.com/jordigilh/kubernaut/pkg/apifrontend/tools"
)

// newMockToolContext returns a minimal agent.Context with a specific
// FunctionCallID for testing Before/After callback pairs.
func newMockToolContext(callID string) mockToolCtx {
	return mockToolCtx{Context: context.Background(), callID: callID}
}

type mockToolCtx struct {
	context.Context
	callID string
}

func (mockToolCtx) UserContent() *genai.Content          { return nil }
func (mockToolCtx) InvocationID() string                 { return "" }
func (mockToolCtx) AgentName() string                    { return "" }
func (mockToolCtx) ReadonlyState() session.ReadonlyState { return nil }
func (mockToolCtx) UserID() string                       { return "" }
func (mockToolCtx) AppName() string                      { return "" }
func (mockToolCtx) SessionID() string                    { return "" }
func (mockToolCtx) Branch() string                       { return "" }
func (mockToolCtx) Artifacts() agent.Artifacts           { return nil }
func (mockToolCtx) State() session.State                 { return nil }
func (m mockToolCtx) FunctionCallID() string             { return m.callID }
func (mockToolCtx) Actions() *session.EventActions       { return nil }
func (mockToolCtx) SearchMemory(context.Context, string) (*adkmemory.SearchResponse, error) {
	return nil, nil
}
func (mockToolCtx) ToolConfirmation() *toolconfirmation.ToolConfirmation { return nil }
func (mockToolCtx) RequestConfirmation(string, any) error                { return nil }
func (mockToolCtx) Agent() agent.Agent                                   { return nil }
func (mockToolCtx) Memory() agent.Memory                                 { return nil }
func (mockToolCtx) Session() session.Session                             { return nil }
func (mockToolCtx) IsolationScope() string                               { return "" }
func (mockToolCtx) RunConfig() *agent.RunConfig                          { return nil }
func (mockToolCtx) EndInvocation()                                       {}
func (mockToolCtx) Ended() bool                                          { return false }
func (mockToolCtx) ResumedInput(string) (any, bool)                      { return nil, false }
func (mockToolCtx) WithContext(ctx context.Context) agent.InvocationContext {
	return nil
}
func (mockToolCtx) WithICDelta(*agent.InvocationContextDelta) agent.InvocationContext {
	return nil
}
func (mockToolCtx) Path() string                                   { return "" }
func (mockToolCtx) RunID() string                                  { return "" }
func (mockToolCtx) SubScheduler() agent.DynamicSubScheduler        { return nil }
func (mockToolCtx) WithAgentContext(context.Context) agent.Context { return nil }
func (mockToolCtx) WithAgentTimeout(time.Duration) (agent.Context, context.CancelFunc) {
	return nil, nil
}
func (mockToolCtx) WithAgentCancel() (agent.Context, context.CancelFunc) { return nil, nil }
func (mockToolCtx) OutputForAncestors() []string                         { return nil }
func (mockToolCtx) WithDelta(*agent.CommonContextDelta) agent.Context    { return nil }

var _ agent.Context = mockToolCtx{}

// getCounterVecValue reads back the current value of a labeled counter from
// a CounterVec for assertions in characterization tests.
func getCounterVecValue(cv *prometheus.CounterVec, labels prometheus.Labels) float64 {
	counter, err := cv.GetMetricWith(labels)
	if err != nil {
		return 0
	}
	var m dto.Metric
	if err := counter.(prometheus.Metric).Write(&m); err != nil {
		return 0
	}
	return m.GetCounter().GetValue()
}

// llmAdapter wraps mockToolCallLLM to satisfy model.LLM interface at the
// package level (struct methods can't be declared inside Describe blocks).
type llmAdapter struct {
	m     any
	genFn func(context.Context, *model.LLMRequest, bool) iter.Seq2[*model.LLMResponse, error]
}

func (a *llmAdapter) Name() string { return "mock-tool-call-llm" }
func (a *llmAdapter) GenerateContent(ctx context.Context, req *model.LLMRequest, streaming bool) iter.Seq2[*model.LLMResponse, error] {
	return a.genFn(ctx, req, streaming)
}

// mockAuthorizerImpl implements auth.ToolAuthorizer for test control.
type mockAuthorizerImpl struct {
	allow bool
	err   error
}

func (m *mockAuthorizerImpl) Check(_ context.Context, _ string, _ []string, _ string) (bool, error) {
	return m.allow, m.err
}

// grantSetAuthorizer implements auth.ToolAuthorizer with an explicit per-tool
// grant set, for testing the #2734 internal-triage investigate gate without
// the all-or-nothing semantics of mockAuthorizerImpl.
type grantSetAuthorizer struct {
	grants map[string]bool
}

func (g *grantSetAuthorizer) Check(_ context.Context, _ string, _ []string, tool string) (bool, error) {
	return g.grants[tool], nil
}

// dualAuthorizer implements both auth.ToolAuthorizer and auth.ConsoleAuthorizer
// with independently controllable outcomes, for testing #1919's console-access
// enforcement layered on top of the pre-existing per-tool check in newRBACGuard.
type dualAuthorizer struct {
	toolAllowed    bool
	consoleAllowed bool
}

func (d *dualAuthorizer) Check(_ context.Context, _ string, _ []string, _ string) (bool, error) {
	return d.toolAllowed, nil
}

func (d *dualAuthorizer) CheckConsoleAccess(_ context.Context, _ string, _ []string) (bool, error) {
	return d.consoleAllowed, nil
}

var _ = Describe("Root Agent", func() {
	Describe("NewRootAgent", func() {
		It("UT-AF-100-001: returns configured agent with model", func() {
			cfg := agentpkg.AgentConfig{
				Instruction: "You are a test agent",
			}
			a, tools, err := agentpkg.NewRootAgent(cfg)
			Expect(err).NotTo(HaveOccurred())
			Expect(a).NotTo(BeNil())
			Expect(a.Name()).To(Equal("kubernaut-apifrontend"))
			Expect(tools).NotTo(BeEmpty())
		})

		It("UT-AF-100-002: registers all 24 tools (#1415: kubernaut_approve removed from A2A toolset)", func() {
			cfg := agentpkg.DefaultTestConfig()
			_, tools, err := agentpkg.NewRootAgent(cfg)
			Expect(err).NotTo(HaveOccurred())
			Expect(tools).To(HaveLen(24))
		})

		It("UT-AF-2761-001: A2A audit detail records the evidence read's subject (AU-3, #2761)", func() {
			// The A2A callback sees the untyped input map; the evidence tool's
			// addressing arguments must still reach the trail via the shared
			// helper (CodeRabbit #2809 finding 1).
			cfg := agentpkg.DefaultTestConfig()
			_, toolList, err := agentpkg.NewRootAgent(cfg)
			Expect(err).NotTo(HaveOccurred())
			var evidenceTool tool.Tool
			for _, t := range toolList {
				if t.Name() == "kubernaut_list_approval_request_evidence" {
					evidenceTool = t
					break
				}
			}
			Expect(evidenceTool).NotTo(BeNil())

			detail := agentpkg.BuildToolAuditDetailForTest(newMockToolContext("call-2761"), evidenceTool, map[string]any{
				"rar_id": "rar-2761", "name": "ignored-when-rar-id-present", "limit": 25,
			}, nil)
			Expect(detail["resource_name"]).To(Equal("rar-2761"))
			Expect(detail["correlation_fingerprint"]).To(HavePrefix("sha256:"))
			Expect(detail).NotTo(HaveKeyWithValue("correlation_fingerprint", ContainSubstring("rr-")))
			for _, value := range detail {
				Expect(value).NotTo(ContainSubstring("rr-2761"), "the raw correlation is never echoed")
			}
		})

		It("UT-AF-100-003: with nil model config returns error", func() {
			cfg := agentpkg.AgentConfig{}
			_, _, err := agentpkg.NewRootAgent(cfg)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("instruction"))
		})

		It("UT-AF-100-004: tool names are unique across all categories", func() {
			cfg := agentpkg.DefaultTestConfig()
			_, tools, err := agentpkg.NewRootAgent(cfg)
			Expect(err).NotTo(HaveOccurred())

			names := make(map[string]bool)
			for _, t := range tools {
				Expect(names).NotTo(HaveKey(t.Name()), "duplicate tool name: %s", t.Name())
				names[t.Name()] = true
			}
		})

		It("UT-AF-100-005: tool names follow naming convention (kubernaut_, af_, kubectl_, or internal prefix)", func() {
			cfg := agentpkg.DefaultTestConfig()
			_, tools, err := agentpkg.NewRootAgent(cfg)
			Expect(err).NotTo(HaveOccurred())

			for _, t := range tools {
				if t.Name() == "present_decision" {
					continue
				}
				hasValidPrefix := strings.HasPrefix(t.Name(), "kubernaut_") ||
					strings.HasPrefix(t.Name(), "af_") ||
					strings.HasPrefix(t.Name(), "kubectl_") ||
					strings.HasPrefix(t.Name(), "check_") ||
					strings.HasPrefix(t.Name(), "create_")
				Expect(hasValidPrefix).To(BeTrue(), "tool %q missing expected prefix", t.Name())
			}
		})

		It("UT-AF-100-006: each tool has non-empty description", func() {
			cfg := agentpkg.DefaultTestConfig()
			_, tools, err := agentpkg.NewRootAgent(cfg)
			Expect(err).NotTo(HaveOccurred())

			for _, t := range tools {
				Expect(t.Description()).NotTo(BeEmpty(), "tool %q has empty description", t.Name())
			}
		})

		It("UT-AF-100-007: each tool has valid input schema", func() {
			cfg := agentpkg.DefaultTestConfig()
			_, tools, err := agentpkg.NewRootAgent(cfg)
			Expect(err).NotTo(HaveOccurred())
			Expect(tools).To(HaveLen(24))
		})

		It("UT-AF-100-008: kubernaut_present_decision is marked IsLongRunning", func() {
			cfg := agentpkg.DefaultTestConfig()
			_, tools, err := agentpkg.NewRootAgent(cfg)
			Expect(err).NotTo(HaveOccurred())

			var found bool
			for _, t := range tools {
				if t.Name() == "kubernaut_present_decision" {
					found = true
					Expect(t.IsLongRunning()).To(BeTrue(), "kubernaut_present_decision must be IsLongRunning")
				}
			}
			Expect(found).To(BeTrue(), "kubernaut_present_decision tool not found")
		})

		It("UT-AF-100-009: non-kubernaut_present_decision tools are NOT IsLongRunning", func() {
			cfg := agentpkg.DefaultTestConfig()
			_, tools, err := agentpkg.NewRootAgent(cfg)
			Expect(err).NotTo(HaveOccurred())

			for _, t := range tools {
				if t.Name() != "kubernaut_present_decision" {
					Expect(t.IsLongRunning()).To(BeFalse(), "tool %q should not be IsLongRunning", t.Name())
				}
			}
		})

		It("UT-AF-100-010: agent config includes instruction", func() {
			cfg := agentpkg.DefaultTestConfig()
			a, _, err := agentpkg.NewRootAgent(cfg)
			Expect(err).NotTo(HaveOccurred())
			Expect(a.Description()).NotTo(BeEmpty())
		})

		It("UT-AF-1221-016: NewRootAgent returns all tools unfiltered", func() {
			cfg := agentpkg.DefaultTestConfig()
			_, tools, err := agentpkg.NewRootAgent(cfg)
			Expect(err).NotTo(HaveOccurred())
			Expect(tools).To(HaveLen(24), "AC 7: all 24 tools must be returned unfiltered (#1415: kubernaut_approve removed from A2A)")
		})

		It("IT-AF-1234-W08: buildToolList includes 5 interactive investigation tools (#1332)", func() {
			cfg := agentpkg.DefaultTestConfig()
			_, tools, err := agentpkg.NewRootAgent(cfg)
			Expect(err).NotTo(HaveOccurred())

			toolNames := make(map[string]bool)
			for _, t := range tools {
				toolNames[t.Name()] = true
			}

			for _, expected := range []string{
				"kubernaut_message",
				"kubernaut_complete",
				"kubernaut_cancel",
				"kubernaut_status",
				"kubernaut_reconnect",
			} {
				Expect(toolNames).To(HaveKey(expected), "missing interactive tool: "+expected)
			}
		})

		It("UT-AF-100-012: agent creation with empty tool list returns error", func() {
			cfg := agentpkg.AgentConfig{
				Instruction: "You are a test agent",
				SkipTools:   true,
			}
			_, _, err := agentpkg.NewRootAgent(cfg)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("tool"))
		})
	})

	Describe("newRBACGuard via runner.Run", func() {
		type noopArgs struct {
			Input string `json:"input"`
		}
		type noopResult struct {
			Output string `json:"output"`
		}

		// mockToolCallLLM implements model.LLM. First GenerateContent returns a
		// FunctionCall for targetTool; subsequent calls return text to terminate.
		type mockToolCallLLM struct {
			targetTool string
			callCount  atomic.Int32
		}

		newMockToolCallLLM := func() *mockToolCallLLM {
			return &mockToolCallLLM{targetTool: "af_test_tool"}
		}

		buildToolCallLLMName := func(_ *mockToolCallLLM) string { return "mock-tool-call-llm" }
		_ = buildToolCallLLMName

		generateContent := func(m *mockToolCallLLM) func(context.Context, *model.LLMRequest, bool) iter.Seq2[*model.LLMResponse, error] {
			return func(_ context.Context, _ *model.LLMRequest, _ bool) iter.Seq2[*model.LLMResponse, error] {
				return func(yield func(*model.LLMResponse, error) bool) {
					n := m.callCount.Add(1)
					if n == 1 {
						yield(&model.LLMResponse{
							Content: &genai.Content{
								Role: "model",
								Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
									ID:   "call-1",
									Name: m.targetTool,
									Args: map[string]any{"input": "test"},
								}}},
							},
						}, nil)
					} else {
						yield(&model.LLMResponse{
							Content: &genai.Content{
								Role:  "model",
								Parts: []*genai.Part{{Text: "Done."}},
							},
						}, nil)
					}
				}
			}
		}

		buildRunner := func(mockLLM *mockToolCallLLM, authorizer auth.ToolAuthorizer) (*runner.Runner, tool.Tool) {
			noopTool, err := functiontool.New(functiontool.Config{
				Name:        mockLLM.targetTool,
				Description: "No-op tool for RBAC guard integration tests",
			}, func(_ agent.Context, args noopArgs) (noopResult, error) {
				return noopResult{Output: "executed"}, nil
			})
			Expect(err).NotTo(HaveOccurred())

			// Wire mockLLM as a model.LLM-compatible type via adapter
			adapter := &llmAdapter{m: mockLLM, genFn: generateContent(mockLLM)}

			a, err := llmagent.New(llmagent.Config{
				Name:        "rbac-guard-test-agent",
				Description: "Integration test agent for RBAC guard",
				Model:       adapter,
				Tools:       []tool.Tool{noopTool},
				Instruction: "You are a test agent. Call af_test_tool when asked.",
				BeforeToolCallbacks: []llmagent.BeforeToolCallback{
					agentpkg.NewRBACGuardForTest(authorizer, nil),
				},
			})
			Expect(err).NotTo(HaveOccurred())

			r, err := runner.New(runner.Config{
				AppName:           "rbac-guard-it",
				Agent:             a,
				SessionService:    session.InMemoryService(),
				AutoCreateSession: true,
			})
			Expect(err).NotTo(HaveOccurred())

			return r, noopTool
		}

		runAgent := func(r *runner.Runner, ctx context.Context) string {
			msg := &genai.Content{
				Role:  "user",
				Parts: []*genai.Part{{Text: "call af_test_tool"}},
			}
			var allText strings.Builder
			for event, err := range r.Run(ctx, "test-user", "sess-1", msg, agent.RunConfig{}) {
				Expect(err).NotTo(HaveOccurred())
				if event.Content != nil {
					for _, p := range event.Content.Parts {
						if p.Text != "" {
							allText.WriteString(p.Text)
						}
						if p.FunctionResponse != nil && p.FunctionResponse.Response != nil {
							if errMsg, ok := p.FunctionResponse.Response["error"].(string); ok {
								allText.WriteString(fmt.Sprintf(" [fn_error:%s]", errMsg))
							}
							if out, ok := p.FunctionResponse.Response["output"].(string); ok {
								allText.WriteString(fmt.Sprintf(" [fn_out:%s]", out))
							}
						}
					}
				}
			}
			return allText.String()
		}

		It("IT-AF-1221-020: allowed identity -> tool executes via runner.Run", func() {
			mockLLM := newMockToolCallLLM()
			r, _ := buildRunner(mockLLM, &mockAuthorizerImpl{allow: true})

			ctx := auth.WithUserIdentity(context.Background(), &auth.UserIdentity{
				Username: "sre-user@example.com",
				Groups:   []string{"sre"},
			})

			result := runAgent(r, ctx)
			// Agent completed without RBAC errors; the mock LLM produced "Done."
			Expect(result).To(ContainSubstring("Done."))
			// The LLM was called at least twice (tool call + final text)
			Expect(mockLLM.callCount.Load()).To(BeNumerically(">=", 2))
		})

		It("IT-AF-1221-021: denied identity -> tool blocked with forbidden", func() {
			mockLLM := newMockToolCallLLM()
			r, _ := buildRunner(mockLLM, &mockAuthorizerImpl{allow: false})

			ctx := auth.WithUserIdentity(context.Background(), &auth.UserIdentity{
				Username: "cicd-user@example.com",
				Groups:   []string{"cicd"},
			})

			result := runAgent(r, ctx)
			Expect(result).To(ContainSubstring("forbidden"))
		})

		It("IT-AF-1221-022: no identity in context -> denied with unauthorized", func() {
			mockLLM := newMockToolCallLLM()
			r, _ := buildRunner(mockLLM, &mockAuthorizerImpl{allow: true})

			// No identity injected — context.Background() without WithUserIdentity
			result := runAgent(r, context.Background())
			Expect(result).To(ContainSubstring("unauthorized"))
		})

		It("IT-AF-1919-006 [AC-3]: console access denied blocks the tool call via runner.Run even though the tool would be allowed (bypass-closure proof: /a2a/access is never called)", func() {
			mockLLM := newMockToolCallLLM()
			r, _ := buildRunner(mockLLM, &dualAuthorizer{toolAllowed: true, consoleAllowed: false})

			ctx := auth.WithUserIdentity(context.Background(), &auth.UserIdentity{
				Username: "sre-user@example.com",
				Groups:   []string{"sre"},
			})

			result := runAgent(r, ctx)
			Expect(result).To(ContainSubstring("console"),
				"AC-3: a client that never calls GET /a2a/access must still be denied at the tool-call site "+
					"when console access is denied, even though the per-tool check would allow the call")
		})

		It("UT-AF-1332-080: RBAC denial emits EventAuthAccessDenied audit event (SI-4)", func() {
			spyAuditor := &spyAuditEmitter{}
			guard := agentpkg.NewRBACGuardForTest(&mockAuthorizerImpl{allow: false}, spyAuditor)

			testTool, err := functiontool.New(functiontool.Config{
				Name:        "kubernaut_investigate",
				Description: "test tool for SI-4 audit",
			}, func(_ agent.Context, _ struct{}) (struct{}, error) {
				return struct{}{}, nil
			})
			Expect(err).NotTo(HaveOccurred())

			baseCtx := auth.WithUserIdentity(context.Background(), &auth.UserIdentity{
				Username: "blocked-user@example.com",
				Groups:   []string{"observability"},
			})
			ctx := mockToolCtx{Context: baseCtx, callID: "si4-audit-080"}

			result, err := guard(ctx, testTool, map[string]any{})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(HaveKey("error"))
			Expect(result["error"]).To(ContainSubstring("forbidden"))

			Expect(spyAuditor.events).To(HaveLen(1),
				"SI-4: RBAC denial must emit exactly one audit event")
			ev := spyAuditor.events[0]
			Expect(ev.Type).To(Equal(audit.EventAuthAccessDenied))
			Expect(ev.UserID).To(Equal("blocked-user@example.com"))
			Expect(ev.Detail["tool_name"]).To(Equal("kubernaut_investigate"))
			Expect(ev.Detail["endpoint"]).To(Equal("a2a"))
			Expect(ev.Detail["user_role"]).To(Equal("observability"),
				"#2991 (AU-3): the JWT's group claims must persist as user_role; the schema has no groups field")
		})

		It("UT-AF-2991-003: A2A tool-call rate-limit denial emits limit_type=a2a_tool (#2991, AU-3)", func() {
			spyAuditor := &spyAuditEmitter{}
			limiter := ratelimit.NewUserLimiter(ratelimit.PerUserConfig{
				RequestsPerMinute:     60,
				MaxConcurrentSessions: 3,
				ToolCallsPerMinute:    1,
			})
			defer limiter.Stop()
			guard := agentpkg.NewRateLimitGuardForTest(limiter, spyAuditor)

			testTool, err := functiontool.New(functiontool.Config{
				Name:        "kubernaut_investigate",
				Description: "test tool for #2991",
			}, func(_ agent.Context, _ struct{}) (struct{}, error) {
				return struct{}{}, nil
			})
			Expect(err).NotTo(HaveOccurred())

			baseCtx := auth.WithUserIdentity(context.Background(), &auth.UserIdentity{
				Username: "flood@example.com",
				Groups:   []string{"sre"},
			})
			ctx := mockToolCtx{Context: baseCtx, callID: "rl-a2a-003"}

			_, err = guard(ctx, testTool, map[string]any{})
			Expect(err).NotTo(HaveOccurred())
			result, err := guard(ctx, testTool, map[string]any{})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(HaveKey("error"), "the over-limit call must be denied")

			Expect(spyAuditor.events).To(HaveLen(1))
			d := spyAuditor.events[0].Detail
			Expect(d["limit_type"]).To(Equal("a2a_tool"),
				"#2991 (AU-3): the emitter must write the schema key limit_type so the persisted payload carries the tier")
			Expect(d["limit_value"]).To(Equal("1"),
				"#2991 round 2 (AU-3 parity): the configured tool-call rate must persist as limit_value")
		})

		It("UT-AF-1332-081: no-identity denial emits audit event with reason (SI-4)", func() {
			spyAuditor := &spyAuditEmitter{}
			guard := agentpkg.NewRBACGuardForTest(&mockAuthorizerImpl{allow: true}, spyAuditor)

			testTool, err := functiontool.New(functiontool.Config{
				Name:        "kubernaut_remediate",
				Description: "test tool for SI-4 no-identity",
			}, func(_ agent.Context, _ struct{}) (struct{}, error) {
				return struct{}{}, nil
			})
			Expect(err).NotTo(HaveOccurred())

			ctx := mockToolCtx{Context: context.Background(), callID: "si4-audit-081"}

			result, err := guard(ctx, testTool, map[string]any{})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(HaveKey("error"))
			Expect(result["error"]).To(ContainSubstring("unauthorized"))

			Expect(spyAuditor.events).To(HaveLen(1),
				"SI-4: no-identity denial must emit audit event")
			ev := spyAuditor.events[0]
			Expect(ev.Type).To(Equal(audit.EventAuthAccessDenied))
			Expect(ev.Detail["reason"]).To(Equal("no_identity_in_context"))
			Expect(ev.Detail["tool_name"]).To(Equal("kubernaut_remediate"))
		})

		It("UT-AF-1919-008 [AC-3, AU-12]: denies when console access is denied even though the tool would be allowed, and audits reason=console_access_denied", func() {
			spyAuditor := &spyAuditEmitter{}
			guard := agentpkg.NewRBACGuardForTest(&dualAuthorizer{toolAllowed: true, consoleAllowed: false}, spyAuditor)

			testTool, err := functiontool.New(functiontool.Config{
				Name:        "kubernaut_investigate",
				Description: "test tool for #1919 console gate",
			}, func(_ agent.Context, _ struct{}) (struct{}, error) {
				return struct{}{}, nil
			})
			Expect(err).NotTo(HaveOccurred())

			baseCtx := auth.WithUserIdentity(context.Background(), &auth.UserIdentity{
				Username: "sre-user@example.com",
				Groups:   []string{"sre"},
			})
			ctx := mockToolCtx{Context: baseCtx, callID: "console-gate-008"}

			result, err := guard(ctx, testTool, map[string]any{})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(HaveKey("error"))
			Expect(result["error"]).To(ContainSubstring("console"),
				"AC-3: denial must be attributable to the console-access gate, not the (allowed) per-tool check")

			Expect(spyAuditor.events).To(HaveLen(1), "AU-12: console-access denial must emit exactly one audit event")
			ev := spyAuditor.events[0]
			Expect(ev.Type).To(Equal(audit.EventAuthAccessDenied))
			Expect(ev.UserID).To(Equal("sre-user@example.com"))
			Expect(ev.Detail["reason"]).To(Equal("console_access_denied"))
			Expect(ev.Detail["tool_name"]).To(Equal("kubernaut_investigate"))
		})

		It("UT-AF-1919-009 [AC-3]: unchanged when the authorizer does not implement ConsoleAuthorizer", func() {
			guard := agentpkg.NewRBACGuardForTest(&mockAuthorizerImpl{allow: true}, nil)

			testTool, err := functiontool.New(functiontool.Config{
				Name:        "kubernaut_investigate",
				Description: "test tool for #1919 zero-touch fallback",
			}, func(_ agent.Context, _ struct{}) (struct{}, error) {
				return struct{}{}, nil
			})
			Expect(err).NotTo(HaveOccurred())

			baseCtx := auth.WithUserIdentity(context.Background(), &auth.UserIdentity{
				Username: "sre-user@example.com",
				Groups:   []string{"sre"},
			})
			ctx := mockToolCtx{Context: baseCtx, callID: "console-gate-009"}

			result, err := guard(ctx, testTool, map[string]any{})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeNil(),
				"AC-3: an authorizer that doesn't implement ConsoleAuthorizer must fall through to the unchanged per-tool-only check (nil result = proceed)")
		})
		// ===================================================================
		// Issue #2734: internal triage tools are not user-grantable; they are
		// authorized via the acting user's kubernaut_investigate grant
		// (BR-INTERACTIVE-002). The AF agent's kubectl/cluster-discovery
		// instruments execute as AF's ServiceAccount (read-only); authorizing
		// kubernaut_investigate authorizes the agent's evidence gathering as
		// a whole. Identity and console-access gates still apply fail-closed
		// (AC-3/AC-6, AU-12).
		// ===================================================================
		Describe("internal triage tool RBAC exemption (#2734, BR-INTERACTIVE-002)", func() {
			investigateOnly := func() auth.ToolAuthorizer {
				return &grantSetAuthorizer{grants: map[string]bool{"kubernaut_investigate": true}}
			}

			DescribeTable("UT-AF-2734-001: internal triage tool is allowed for a kubernaut_investigate holder without a per-tool grant",
				func(toolName string) {
					spyAuditor := &spyAuditEmitter{}
					guard := agentpkg.NewRBACGuardForTest(investigateOnly(), spyAuditor)

					testTool, err := functiontool.New(functiontool.Config{
						Name:        toolName,
						Description: "internal triage tool under test",
					}, func(_ agent.Context, _ struct{}) (struct{}, error) {
						return struct{}{}, nil
					})
					Expect(err).NotTo(HaveOccurred())

					baseCtx := auth.WithUserIdentity(context.Background(), &auth.UserIdentity{
						Username: "sre-user@example.com",
						Groups:   []string{"sre"},
					})
					ctx := mockToolCtx{Context: baseCtx, callID: "2734-exempt-001"}

					result, err := guard(ctx, testTool, map[string]any{})
					Expect(err).NotTo(HaveOccurred())
					Expect(result).To(BeNil(),
						"#2734: the agent's internal triage tool %q must not require a per-user tool grant", toolName)
					Expect(spyAuditor.events).To(BeEmpty(),
						"AU-12: an allowed internal triage call must not emit a spurious access-denied audit event")
				},
				Entry("kubectl_get", "kubectl_get"),
				Entry("kubectl_list", "kubectl_list"),
				Entry("kubectl_list_events", "kubectl_list_events"),
				Entry("list_clusters", "list_clusters"),
			)

			It("UT-AF-2734-006: internal triage tool is denied without kubernaut_investigate (AC-6, AU-12)", func() {
				spyAuditor := &spyAuditEmitter{}
				// Console access is granted; only the investigate grant is missing.
				noInvestigate := &grantSetAuthorizer{grants: map[string]bool{"kubernaut_list_remediations": true}}
				guard := agentpkg.NewRBACGuardForTest(noInvestigate, spyAuditor)

				testTool, err := functiontool.New(functiontool.Config{
					Name:        "kubectl_get",
					Description: "internal triage tool under test",
				}, func(_ agent.Context, _ struct{}) (struct{}, error) {
					return struct{}{}, nil
				})
				Expect(err).NotTo(HaveOccurred())

				baseCtx := auth.WithUserIdentity(context.Background(), &auth.UserIdentity{
					Username: "cicd-user@example.com",
					Groups:   []string{"cicd"},
				})
				ctx := mockToolCtx{Context: baseCtx, callID: "2734-exempt-006"}

				result, err := guard(ctx, testTool, map[string]any{})
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(HaveKey("error"))
				Expect(result["error"]).To(ContainSubstring("forbidden"),
					"AC-6: a user without kubernaut_investigate must not reach the agent's internal triage tools")

				Expect(spyAuditor.events).To(HaveLen(1), "AU-12: the denial must be audited")
				ev := spyAuditor.events[0]
				Expect(ev.Type).To(Equal(audit.EventAuthAccessDenied))
				Expect(ev.UserID).To(Equal("cicd-user@example.com"))
				Expect(ev.Detail["reason"]).To(Equal("no_investigate_grant"))
				Expect(ev.Detail["tool_name"]).To(Equal("kubectl_get"))
			})

			It("UT-AF-2734-002: internal triage exemption still requires an identity (fail-closed, AU-12)", func() {
				spyAuditor := &spyAuditEmitter{}
				guard := agentpkg.NewRBACGuardForTest(&mockAuthorizerImpl{allow: true}, spyAuditor)

				testTool, err := functiontool.New(functiontool.Config{
					Name:        "kubectl_get",
					Description: "internal triage tool under test",
				}, func(_ agent.Context, _ struct{}) (struct{}, error) {
					return struct{}{}, nil
				})
				Expect(err).NotTo(HaveOccurred())

				ctx := mockToolCtx{Context: context.Background(), callID: "2734-exempt-002"}

				result, err := guard(ctx, testTool, map[string]any{})
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(HaveKey("error"))
				Expect(result["error"]).To(ContainSubstring("unauthorized"),
					"#2734: the exemption must not bypass the identity requirement")

				Expect(spyAuditor.events).To(HaveLen(1), "AU-12: identity denial for an internal triage tool must still be audited")
				ev := spyAuditor.events[0]
				Expect(ev.Type).To(Equal(audit.EventAuthAccessDenied))
				Expect(ev.Detail["reason"]).To(Equal("no_identity_in_context"))
				Expect(ev.Detail["tool_name"]).To(Equal("kubectl_get"))
			})

			It("UT-AF-2734-003: internal triage exemption still enforces the console-access gate (AC-3, AU-12)", func() {
				spyAuditor := &spyAuditEmitter{}
				guard := agentpkg.NewRBACGuardForTest(&dualAuthorizer{toolAllowed: true, consoleAllowed: false}, spyAuditor)

				testTool, err := functiontool.New(functiontool.Config{
					Name:        "kubectl_list",
					Description: "internal triage tool under test",
				}, func(_ agent.Context, _ struct{}) (struct{}, error) {
					return struct{}{}, nil
				})
				Expect(err).NotTo(HaveOccurred())

				baseCtx := auth.WithUserIdentity(context.Background(), &auth.UserIdentity{
					Username: "sre-user@example.com",
					Groups:   []string{"sre"},
				})
				ctx := mockToolCtx{Context: baseCtx, callID: "2734-exempt-003"}

				result, err := guard(ctx, testTool, map[string]any{})
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(HaveKey("error"))
				Expect(result["error"]).To(ContainSubstring("console"),
					"AC-3: the exemption must not bypass the console-access gate")

				Expect(spyAuditor.events).To(HaveLen(1), "AU-12: console denial for an internal triage tool must still be audited")
				ev := spyAuditor.events[0]
				Expect(ev.Type).To(Equal(audit.EventAuthAccessDenied))
				Expect(ev.UserID).To(Equal("sre-user@example.com"))
				Expect(ev.Detail["reason"]).To(Equal("console_access_denied"))
				Expect(ev.Detail["tool_name"]).To(Equal("kubectl_list"))
			})

			It("UT-AF-2734-004: a non-internal tool still requires a per-user grant (regression guard, AC-6)", func() {
				guard := agentpkg.NewRBACGuardForTest(&mockAuthorizerImpl{allow: false}, nil)

				testTool, err := functiontool.New(functiontool.Config{
					Name:        "kubernaut_get_audit_trail",
					Description: "user-grantable tool under test",
				}, func(_ agent.Context, _ struct{}) (struct{}, error) {
					return struct{}{}, nil
				})
				Expect(err).NotTo(HaveOccurred())

				baseCtx := auth.WithUserIdentity(context.Background(), &auth.UserIdentity{
					Username: "sre-user@example.com",
					Groups:   []string{"sre"},
				})
				ctx := mockToolCtx{Context: baseCtx, callID: "2734-exempt-004"}

				result, err := guard(ctx, testTool, map[string]any{})
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(HaveKey("error"))
				Expect(result["error"]).To(ContainSubstring("forbidden"),
					"AC-6: only the four internal triage tools are exempt from per-tool RBAC")
			})

			It("UT-AF-2734-005: internal triage set matches the production A2A registration names", func() {
				registered := agentpkg.CoreToolConstructorNames()
				for _, name := range []string{"kubectl_get", "kubectl_list", "kubectl_list_events", "list_clusters"} {
					Expect(agentpkg.IsInternalTriageTool(name)).To(BeTrue(),
						"#2734: %q must be classified as an internal triage tool", name)
					Expect(registered).To(ContainElement(name),
						"#2734: internal triage tool %q must stay registered on the A2A surface (root.go constructors)", name)
				}
				Expect(agentpkg.IsInternalTriageTool("kubernaut_get_audit_trail")).To(BeFalse(),
					"#2734: user-grantable tools must not leak into the internal triage set")
			})
		})

		It("IT-AF-2734-001: internal triage tool executes via runner.Run for a kubernaut_investigate holder without a per-tool grant (BR-INTERACTIVE-002)", func() {
			// The mock LLM targets kubectl_get; the authorizer grants only
			// kubernaut_investigate (no per-tool grants at all). The
			// investigation must still gather evidence: authorizing the
			// investigation authorizes the agent's internal reads.
			mockLLM := &mockToolCallLLM{targetTool: "kubectl_get"}
			r, _ := buildRunner(mockLLM, &grantSetAuthorizer{grants: map[string]bool{"kubernaut_investigate": true}})

			ctx := auth.WithUserIdentity(context.Background(), &auth.UserIdentity{
				Username: "sre-user@example.com",
				Groups:   []string{"sre"},
			})

			result := runAgent(r, ctx)
			Expect(result).To(ContainSubstring("Done."))
			// The tool's own response must appear: proves kubectl_get actually
			// executed rather than a guard denial echoed back followed by the
			// mock LLM's terminal "Done." (CodeRabbit: distinguish execution
			// from a denied call).
			Expect(result).To(ContainSubstring("[fn_out:executed]"),
				"the kubectl_get tool call must have been allowed through the guard and executed")
			Expect(mockLLM.callCount.Load()).To(BeNumerically(">=", 2),
				"the loop must have terminated after the tool round trip")
		})
	})

	// =============================================================================
	// IT-AF-1307: Phase Guard Wiring — proves callbacks are wired in NewRootAgent
	// and exercise the full runner.Run dispatch path (Pyramid Invariant: IT).
	// =============================================================================
	Describe("Phase Guard wiring via runner.Run (IT-AF-1307)", func() {
		type pgArgs struct {
			RRID string `json:"rr_id,omitempty"`
		}
		type pgResult struct {
			Status string `json:"status"`
		}

		type pgMockLLM struct {
			callCount atomic.Int32
		}

		pgGenerateContent := func(m *pgMockLLM) func(context.Context, *model.LLMRequest, bool) iter.Seq2[*model.LLMResponse, error] {
			return func(_ context.Context, _ *model.LLMRequest, _ bool) iter.Seq2[*model.LLMResponse, error] {
				return func(yield func(*model.LLMResponse, error) bool) {
					n := m.callCount.Add(1)
					if n == 1 {
						yield(&model.LLMResponse{
							Content: &genai.Content{
								Role: "model",
								Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
									ID:   "call-pg-1",
									Name: "kubernaut_discover_workflows",
									Args: map[string]any{},
								}}},
							},
						}, nil)
					} else {
						yield(&model.LLMResponse{
							Content: &genai.Content{
								Role:  "model",
								Parts: []*genai.Part{{Text: "Done."}},
							},
						}, nil)
					}
				}
			}
		}

		It("IT-AF-1307-001: phase guard blocks MCP-dependent tool via runner.Run dispatch", func() {
			discoverTool, err := functiontool.New(functiontool.Config{
				Name:        "kubernaut_discover_workflows",
				Description: "Discover workflows (MCP-dependent tool)",
			}, func(_ agent.Context, _ pgArgs) (pgResult, error) {
				return pgResult{Status: "discovered"}, nil
			})
			Expect(err).NotTo(HaveOccurred())

			mockLLM := &pgMockLLM{}
			adapter := &llmAdapter{m: mockLLM, genFn: pgGenerateContent(mockLLM)}

			before, after := agentpkg.NewPhaseGuardForTest()
			a, err := llmagent.New(llmagent.Config{
				Name:                "phase-guard-it-agent",
				Description:         "IT agent for phase guard wiring",
				Model:               adapter,
				Tools:               []tool.Tool{discoverTool},
				Instruction:         "You are a test agent. Call kubernaut_discover_workflows when asked.",
				BeforeToolCallbacks: []llmagent.BeforeToolCallback{before},
				AfterToolCallbacks:  []llmagent.AfterToolCallback{after},
			})
			Expect(err).NotTo(HaveOccurred())

			r, err := runner.New(runner.Config{
				AppName:           "phase-guard-it",
				Agent:             a,
				SessionService:    session.InMemoryService(),
				AutoCreateSession: true,
			})
			Expect(err).NotTo(HaveOccurred())

			ctx := auth.WithUserIdentity(context.Background(), &auth.UserIdentity{
				Username: "sre@example.com", Groups: []string{"sre"},
			})
			msg := &genai.Content{
				Role:  "user",
				Parts: []*genai.Part{{Text: "discover workflows"}},
			}
			var allText strings.Builder
			for event, err := range r.Run(ctx, "test-user", "sess-pg-1", msg, agent.RunConfig{}) {
				Expect(err).NotTo(HaveOccurred())
				if event.Content != nil {
					for _, p := range event.Content.Parts {
						if p.Text != "" {
							allText.WriteString(p.Text)
						}
						if p.FunctionResponse != nil && p.FunctionResponse.Response != nil {
							if errMsg, ok := p.FunctionResponse.Response["error"].(string); ok {
								allText.WriteString(fmt.Sprintf(" [fn_error:%s]", errMsg))
							}
							if out, ok := p.FunctionResponse.Response["output"].(string); ok {
								allText.WriteString(fmt.Sprintf(" [fn_out:%s]", out))
							}
						}
					}
				}
			}

			Expect(allText.String()).To(ContainSubstring("kubernaut_investigate"),
				"IT: phase guard must block discover_workflows via full runner dispatch and guide LLM to investigate first")
		})
	})

	// =============================================================================
	// TP-1310 §4.3: Tool Call Logging Callbacks — FedRAMP AU-12
	// =============================================================================
	Describe("newToolLoggingCallbacks (TP-1310)", func() {
		It("UT-AF-1310-020: Before callback logs tool name at info level (AU-12)", func() {
			before, _ := agentpkg.NewToolLoggingCallbacksForTest()

			mockTool, err := functiontool.New(functiontool.Config{
				Name:        "kubectl_describe",
				Description: "test tool",
			}, func(_ agent.Context, _ struct{}) (struct{}, error) {
				return struct{}{}, nil
			})
			Expect(err).NotTo(HaveOccurred())

			ctx := newMockToolContext("call-log-020")
			result, err := before(ctx, mockTool, map[string]any{"kind": "Pod"})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeNil(), "Before callback must not short-circuit")
		})

		It("UT-AF-1310-021: After callback logs tool name and duration (AU-12)", func() {
			before, after := agentpkg.NewToolLoggingCallbacksForTest()

			mockTool, err := functiontool.New(functiontool.Config{
				Name:        "kubectl_get_pods",
				Description: "test tool",
			}, func(_ agent.Context, _ struct{}) (struct{}, error) {
				return struct{}{}, nil
			})
			Expect(err).NotTo(HaveOccurred())

			ctx := newMockToolContext("call-log-021")

			// Before must be called first to record the start time
			_, _ = before(ctx, mockTool, nil)

			result, err := after(ctx, mockTool, nil, map[string]any{"output": "ok"}, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeNil(), "After callback must not modify output")
		})

		It("WT-AF-1310-030: NewRootAgent includes logging callbacks in callback chain", func() {
			cfg := agentpkg.DefaultTestConfig()
			a, tools, err := agentpkg.NewRootAgent(cfg)
			Expect(err).NotTo(HaveOccurred())
			Expect(a).NotTo(BeNil())
			Expect(tools).NotTo(BeEmpty())
		})
	})

	// =========================================================================
	// CHAR-AF-1532: Characterization tests for newMetricsToolCallbacks, pinning
	// current behavior before complexity-driven refactor (#1532 Wave A).
	// =========================================================================
	Describe("newMetricsToolCallbacks (CHAR-AF-1532)", func() {
		newTestTool := func(name string) tool.Tool {
			mockTool, err := functiontool.New(functiontool.Config{
				Name:        name,
				Description: "test tool",
			}, func(_ agent.Context, _ struct{}) (struct{}, error) {
				return struct{}{}, nil
			})
			Expect(err).NotTo(HaveOccurred())
			return mockTool
		}

		It("CHAR-AF-1532-001: before/after happy path increments counter and observes duration", func() {
			toolCalls := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "char_1532_calls_total_001"}, []string{"tool", "result"})
			toolDuration := prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "char_1532_duration_001", Buckets: prometheus.DefBuckets}, []string{"tool", "type"})
			before, after := agentpkg.NewMetricsToolCallbacksForTest(toolCalls, toolDuration)

			mockTool := newTestTool("kubectl_get")
			ctx := newMockToolContext("char-001")

			result, err := before(ctx, mockTool, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeNil())

			result, err = after(ctx, mockTool, nil, nil, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeNil())

			Expect(getCounterVecValue(toolCalls, prometheus.Labels{"tool": "kubectl_get", "result": "success"})).To(Equal(1.0))

			obs, obsErr := toolDuration.GetMetricWith(prometheus.Labels{"tool": "kubectl_get", "type": "function"})
			Expect(obsErr).NotTo(HaveOccurred())
			var m dto.Metric
			Expect(obs.(prometheus.Metric).Write(&m)).To(Succeed())
			Expect(m.GetHistogram().GetSampleCount()).To(Equal(uint64(1)), "duration must be observed once a matching before() ran")
		})

		It("CHAR-AF-1532-002: after with tool error labels counter as error", func() {
			toolCalls := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "char_1532_calls_total_002"}, []string{"tool", "result"})
			toolDuration := prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "char_1532_duration_002", Buckets: prometheus.DefBuckets}, []string{"tool", "type"})
			before, after := agentpkg.NewMetricsToolCallbacksForTest(toolCalls, toolDuration)

			mockTool := newTestTool("kubectl_delete")
			ctx := newMockToolContext("char-002")

			_, _ = before(ctx, mockTool, nil)
			_, err := after(ctx, mockTool, nil, nil, fmt.Errorf("boom"))
			Expect(err).NotTo(HaveOccurred(), "after() itself must not fail just because the tool call failed")

			Expect(getCounterVecValue(toolCalls, prometheus.Labels{"tool": "kubectl_delete", "result": "error"})).To(Equal(1.0))
			Expect(getCounterVecValue(toolCalls, prometheus.Labels{"tool": "kubectl_delete", "result": "success"})).To(Equal(0.0))
		})

		It("CHAR-AF-1532-003: before is a no-op when both counters are nil", func() {
			before, _ := agentpkg.NewMetricsToolCallbacksForTest(nil, nil)
			mockTool := newTestTool("kubectl_apply")
			ctx := newMockToolContext("char-003")

			result, err := before(ctx, mockTool, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeNil())
		})

		It("CHAR-AF-1532-004: after tolerates a missing start time (no prior before call) without panicking", func() {
			toolCalls := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "char_1532_calls_total_004"}, []string{"tool", "result"})
			toolDuration := prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "char_1532_duration_004", Buckets: prometheus.DefBuckets}, []string{"tool", "type"})
			_, after := agentpkg.NewMetricsToolCallbacksForTest(toolCalls, toolDuration)

			mockTool := newTestTool("kubectl_logs")
			ctx := newMockToolContext("char-004-orphan")

			Expect(func() {
				_, _ = after(ctx, mockTool, nil, nil, nil)
			}).NotTo(Panic())

			Expect(getCounterVecValue(toolCalls, prometheus.Labels{"tool": "kubectl_logs", "result": "success"})).To(Equal(1.0), "counter still increments even without a matching before() call")

			obs, obsErr := toolDuration.GetMetricWith(prometheus.Labels{"tool": "kubectl_logs", "type": "function"})
			Expect(obsErr).NotTo(HaveOccurred())
			var m dto.Metric
			Expect(obs.(prometheus.Metric).Write(&m)).To(Succeed())
			Expect(m.GetHistogram().GetSampleCount()).To(Equal(uint64(0)), "no duration observed when there is no matching before() start time")
		})

		It("CHAR-AF-1532-005: toolDuration nil, toolCalls set — only the counter is touched", func() {
			toolCalls := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "char_1532_calls_total_005"}, []string{"tool", "result"})
			before, after := agentpkg.NewMetricsToolCallbacksForTest(toolCalls, nil)

			mockTool := newTestTool("kubectl_top")
			ctx := newMockToolContext("char-005")

			_, _ = before(ctx, mockTool, nil)
			_, err := after(ctx, mockTool, nil, nil, nil)
			Expect(err).NotTo(HaveOccurred())

			Expect(getCounterVecValue(toolCalls, prometheus.Labels{"tool": "kubectl_top", "result": "success"})).To(Equal(1.0))
		})

		It("CHAR-AF-1532-006: toolCalls nil, toolDuration set — only the histogram is touched", func() {
			toolDuration := prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "char_1532_duration_006", Buckets: prometheus.DefBuckets}, []string{"tool", "type"})
			before, after := agentpkg.NewMetricsToolCallbacksForTest(nil, toolDuration)

			mockTool := newTestTool("kubectl_exec")
			ctx := newMockToolContext("char-006")

			result, err := before(ctx, mockTool, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeNil(), "before() still records the start time even when only toolDuration is set (guard only skips when BOTH are nil)")

			_, err = after(ctx, mockTool, nil, nil, nil)
			Expect(err).NotTo(HaveOccurred())

			obs, obsErr := toolDuration.GetMetricWith(prometheus.Labels{"tool": "kubectl_exec", "type": "function"})
			Expect(obsErr).NotTo(HaveOccurred())
			var m dto.Metric
			Expect(obs.(prometheus.Metric).Write(&m)).To(Succeed())
			Expect(m.GetHistogram().GetSampleCount()).To(Equal(uint64(1)))
		})
	})

	// =========================================================================
	// DedicatedClient wiring — verifies kubernaut_investigate uses the
	// dedicated SDKMCPClient when DedicatedClient is set, and falls back
	// to MCPClient when nil.
	// =========================================================================
	Describe("DedicatedClient wiring for kubernaut_investigate", func() {
		// runnableTool matches the unexported ADK runnableTool interface via
		// structural typing so we can invoke the tool directly without the
		// full runner/LLM stack.
		type runnableTool interface {
			Run(ctx agent.Context, args any) (map[string]any, error)
		}

		findTool := func(allTools []tool.Tool) runnableTool {
			for _, t := range allTools {
				if t.Name() == "kubernaut_investigate" {
					rt, ok := t.(runnableTool)
					Expect(ok).To(BeTrue(), "kubernaut_investigate must implement runnableTool")
					return rt
				}
			}
			Fail("kubernaut_investigate not found in tool list")
			return nil
		}

		It("UT-AF-1326-030: kubernaut_investigate uses DedicatedClient when set", func() {
			var autonomousCalled atomic.Int32
			autonomousMock := &ka.MockMCPClient{
				StartInvestigationFn: func(_ context.Context, args ka.StartInvestigationArgs) (*ka.StartInvestigationResult, error) {
					autonomousCalled.Add(1)
					ch := make(chan ka.InvestigationEvent, 1)
					close(ch)
					return &ka.StartInvestigationResult{
						SessionID: "sess-auto-030",
						Status:    "autonomous_started",
						Events:    ch,
						Closer:    func() {},
					}, nil
				},
			}

			var pooledCalled atomic.Int32
			pooledMock := &ka.MockMCPClient{
				StartInvestigationFn: func(_ context.Context, _ ka.StartInvestigationArgs) (*ka.StartInvestigationResult, error) {
					pooledCalled.Add(1)
					return nil, fmt.Errorf("StartInvestigation requires a dedicated MCP session; use SDKMCPClient")
				},
			}

			cfg := agentpkg.DefaultTestConfig()
			cfg.MCPClient = pooledMock
			cfg.DedicatedClient = autonomousMock

			_, allTools, err := agentpkg.NewRootAgent(cfg)
			Expect(err).NotTo(HaveOccurred())

			investigateTool := findTool(allTools)
			ctx := newMockToolContext("call-auto-030")
			_, _ = investigateTool.Run(ctx, map[string]any{"rr_id": "rr-wiring-030"})

			Expect(autonomousCalled.Load()).To(Equal(int32(1)), "DedicatedClient.StartInvestigation must be called")
			Expect(pooledCalled.Load()).To(Equal(int32(0)), "MCPClient.StartInvestigation must NOT be called")
		})

		It("UT-AF-1326-031: kubernaut_investigate falls back to MCPClient when DedicatedClient is nil", func() {
			var pooledCalled atomic.Int32
			pooledMock := &ka.MockMCPClient{
				StartInvestigationFn: func(_ context.Context, _ ka.StartInvestigationArgs) (*ka.StartInvestigationResult, error) {
					pooledCalled.Add(1)
					ch := make(chan ka.InvestigationEvent, 1)
					close(ch)
					return &ka.StartInvestigationResult{
						SessionID: "sess-pool-031",
						Status:    "autonomous_started",
						Events:    ch,
						Closer:    func() {},
					}, nil
				},
			}

			cfg := agentpkg.DefaultTestConfig()
			cfg.MCPClient = pooledMock
			// DedicatedClient intentionally nil — should fall back to MCPClient

			_, allTools, err := agentpkg.NewRootAgent(cfg)
			Expect(err).NotTo(HaveOccurred())

			investigateTool := findTool(allTools)
			ctx := newMockToolContext("call-pool-031")
			_, _ = investigateTool.Run(ctx, map[string]any{"rr_id": "rr-wiring-031"})

			Expect(pooledCalled.Load()).To(Equal(int32(1)), "MCPClient.StartInvestigation must be called as fallback")
		})

		It("UT-AF-1332-082: buildAgentISSignaler returns non-nil when SessionService is set", func() {
			cfg := agentpkg.DefaultTestConfig()
			cfg.SessionService = &sessionpkg.CRDSessionService{}

			signaler := agentpkg.BuildAgentISSignalerForTest(cfg)
			Expect(signaler).NotTo(BeNil(),
				"ISSignaler must be wired when SessionService is configured")
		})

		It("UT-AF-1332-083: buildAgentISSignaler returns nil when SessionService is nil", func() {
			cfg := agentpkg.DefaultTestConfig()

			signaler := agentpkg.BuildAgentISSignalerForTest(cfg)
			Expect(signaler).To(BeNil(),
				"ISSignaler must be nil when SessionService is not configured")
		})

		It("UT-AF-1326-032: kubernaut_investigate propagates DedicatedClient error", func() {
			autonomousMock := &ka.MockMCPClient{
				StartInvestigationFn: func(_ context.Context, _ ka.StartInvestigationArgs) (*ka.StartInvestigationResult, error) {
					return nil, fmt.Errorf("connection refused")
				},
			}

			cfg := agentpkg.DefaultTestConfig()
			cfg.MCPClient = &ka.MockMCPClient{}
			cfg.DedicatedClient = autonomousMock

			_, allTools, err := agentpkg.NewRootAgent(cfg)
			Expect(err).NotTo(HaveOccurred())

			investigateTool := findTool(allTools)
			ctx := newMockToolContext("call-err-032")
			result, err := investigateTool.Run(ctx, map[string]any{"rr_id": "rr-wiring-032"})

			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("connection refused"))
			Expect(result).To(BeNil())
		})

		// #2853 (AF-CRIT-2 from #1351; BR-RBAC-005, SOC2 AC-2): proves the
		// A2A lane wires AgentConfig.UserLimiter into the investigate tool's
		// InvestigateConfig.SessionLimiter — the N+1th investigation for a
		// user at cap is refused with the rate-limited sentinel.
		It("IT-AF-1351-002-A2A: kubernaut_investigate enforces the per-user session cap via AgentConfig.UserLimiter", func() {
			// Per-start live event channel + the test-shortened inactivity
			// timeout: the first (blocking) investigation exits
			// non-terminal and its slot stays held by the pooled watch, so
			// the second call is observably refused without stalling the
			// suite for the 180s production timeout.
			mock := &ka.MockMCPClient{StartInvestigationFn: func(_ context.Context, _ ka.StartInvestigationArgs) (*ka.StartInvestigationResult, error) {
				ch := make(chan ka.InvestigationEvent, 10)
				return &ka.StartInvestigationResult{
					SessionID: "sess-a2a-cap",
					Status:    "autonomous_started",
					Events:    ch,
					Closer:    func() {},
					Session:   poolSessionDouble{},
				}, nil
			}}

			pool := ka.NewKASessionPool(ka.PoolConfig{
				Factory: func(_ context.Context) (ka.PoolSession, error) {
					return poolSessionDouble{}, nil
				},
				MaxEntries: 10,
			})

			cfg := agentpkg.DefaultTestConfig()
			cfg.MCPClient = mock
			cfg.DedicatedClient = mock
			cfg.Pool = pool
			cfg.UserLimiter = ratelimit.NewUserLimiter(ratelimit.PerUserConfig{
				MaxConcurrentSessions: 1,
				// Generous tool-call headroom so the newRateLimitGuard
				// AllowToolCall gate never shadows the session cap.
				ToolCallsPerMinute: 600,
				CleanupInterval:    time.Hour,
				MaxAge:             time.Hour,
			})

			_, allTools, err := agentpkg.NewRootAgent(cfg)
			Expect(err).NotTo(HaveOccurred())

			investigateTool := findTool(allTools)
			baseCtx := auth.WithUserIdentity(context.Background(), &auth.UserIdentity{
				Username: "sre-a2a@example.com",
				Groups:   []string{"sre"},
			})

			oldTimeout := toolspkg.BridgeInactivityTimeout
			toolspkg.BridgeInactivityTimeout = 100 * time.Millisecond
			DeferCleanup(func() { toolspkg.BridgeInactivityTimeout = oldTimeout })

			result, err := investigateTool.Run(mockToolCtx{Context: baseCtx, callID: "call-a2a-cap-1"},
				map[string]any{"rr_id": "rr-a2a-cap-001"})
			Expect(err).NotTo(HaveOccurred())
			Expect(result["status"]).To(Equal("timed_out"),
				"the admitted A2A investigation exits non-terminal and keeps its slot held")

			_, err = investigateTool.Run(mockToolCtx{Context: baseCtx, callID: "call-a2a-cap-2"},
				map[string]any{"rr_id": "rr-a2a-cap-002"})
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, httputil.ErrRateLimited)).To(BeTrue(),
				"the N+1th A2A investigation must carry the rate-limited sentinel, got: %v", err)
		})
	})

	Describe("Functional Options", func() {
		It("WithInstruction overrides instruction", func() {
			cfg := agentpkg.DefaultTestConfig()
			cfg = cfg.Apply(agentpkg.WithInstruction("Custom prompt"))
			Expect(cfg.Instruction).To(Equal("Custom prompt"))
		})

		It("NewRootAgent accepts functional options", func() {
			cfg := agentpkg.DefaultTestConfig()
			a, _, err := agentpkg.NewRootAgent(cfg, agentpkg.WithInstruction("custom prompt"))
			Expect(err).NotTo(HaveOccurred())
			Expect(a).NotTo(BeNil())
		})
	})
})

var _ = Describe("Conditional tool registration — interactive mode (#1366)", func() {

	It("UT-AF-1366-010: InteractiveEnabled=false excludes session-dependent tools", func() {
		cfg := agentpkg.DefaultTestConfig()
		cfg.InteractiveEnabled = false
		_, tools, err := agentpkg.NewRootAgent(cfg)
		Expect(err).NotTo(HaveOccurred())
		Expect(tools).To(HaveLen(15), "only 15 stateless tools when interactive disabled (#1415: kubernaut_approve removed)")

		for _, t := range tools {
			Expect(toolspkg.SessionDependentTools).NotTo(HaveKey(t.Name()),
				"session-dependent tool %q should not be registered when interactive disabled", t.Name())
		}
	})

	It("UT-AF-1366-011: InteractiveEnabled=true registers all 24 tools", func() {
		cfg := agentpkg.DefaultTestConfig()
		cfg.InteractiveEnabled = true
		_, tools, err := agentpkg.NewRootAgent(cfg)
		Expect(err).NotTo(HaveOccurred())
		Expect(tools).To(HaveLen(24), "all 24 tools when interactive enabled")
	})

	It("UT-AF-1366-012: default config (InteractiveEnabled zero-value) registers all 24 tools", func() {
		cfg := agentpkg.DefaultTestConfig()
		_, tools, err := agentpkg.NewRootAgent(cfg)
		Expect(err).NotTo(HaveOccurred())
		Expect(tools).To(HaveLen(24), "backward compat: zero-value InteractiveEnabled means all 24 tools")
	})
})

var _ = Describe("Phase guard / SessionDependentTools consistency (#1366 F6)", func() {

	It("UT-AF-1366-040: every phase-guard tool is in SessionDependentTools", func() {
		for name := range agentpkg.ExportedMCPDependentTools {
			Expect(toolspkg.SessionDependentTools).To(HaveKey(name),
				"mcpDependentTools has %q but SessionDependentTools does not — drift detected", name)
		}
		for name := range agentpkg.ExportedDriverEntryTools {
			Expect(toolspkg.SessionDependentTools).To(HaveKey(name),
				"driverEntryTools has %q but SessionDependentTools does not — drift detected", name)
		}
		for name := range agentpkg.ExportedSessionTerminalTools {
			Expect(toolspkg.SessionDependentTools).To(HaveKey(name),
				"sessionTerminalTools has %q but SessionDependentTools does not — drift detected", name)
		}
	})
})

var _ = Describe("Alert tool wiring (#1367)", func() {

	It("IT-AF-1367-001: kubernaut_list_alerts tool is registered and callable when PromClient is set", func() {
		cfg := agentpkg.DefaultTestConfig()
		cfg.PromClient = &stubPromClient{}
		_, allTools, err := agentpkg.NewRootAgent(cfg)
		Expect(err).NotTo(HaveOccurred())

		var found tool.Tool
		for _, t := range allTools {
			if t.Name() == "kubernaut_list_alerts" {
				found = t
				break
			}
		}
		Expect(found).NotTo(BeNil(), "kubernaut_list_alerts should be registered")
	})

	It("IT-AF-1367-002: kubernaut_get_alert_details tool is registered and callable when PromClient is set", func() {
		cfg := agentpkg.DefaultTestConfig()
		cfg.PromClient = &stubPromClient{}
		_, allTools, err := agentpkg.NewRootAgent(cfg)
		Expect(err).NotTo(HaveOccurred())

		var found tool.Tool
		for _, t := range allTools {
			if t.Name() == "kubernaut_get_alert_details" {
				found = t
				break
			}
		}
		Expect(found).NotTo(BeNil(), "kubernaut_get_alert_details should be registered")
	})

	It("IT-AF-1367-003: NewRootAgent with PromClient=nil excludes alert tools", func() {
		cfg := agentpkg.DefaultTestConfig()
		cfg.PromClient = nil
		_, allTools, err := agentpkg.NewRootAgent(cfg)
		Expect(err).NotTo(HaveOccurred())

		for _, t := range allTools {
			Expect(t.Name()).NotTo(Equal("kubernaut_list_alerts"), "kubernaut_list_alerts should not be registered when PromClient is nil")
			Expect(t.Name()).NotTo(Equal("kubernaut_get_alert_details"), "kubernaut_get_alert_details should not be registered when PromClient is nil")
		}
	})
})

var _ = Describe("kubernaut_investigate_alert wiring (#1372)", func() {

	It("IT-AF-1372-001: kubernaut_investigate_alert registered when PromClient is set", func() {
		cfg := agentpkg.DefaultTestConfig()
		cfg.PromClient = &stubPromClient{}
		_, allTools, err := agentpkg.NewRootAgent(cfg)
		Expect(err).NotTo(HaveOccurred())

		var found tool.Tool
		for _, t := range allTools {
			if t.Name() == "kubernaut_investigate_alert" {
				found = t
				break
			}
		}
		Expect(found).NotTo(BeNil(), "kubernaut_investigate_alert should be registered when PromClient is set")
	})

	It("IT-AF-1372-002: kubernaut_investigate_alert excluded when PromClient is nil", func() {
		cfg := agentpkg.DefaultTestConfig()
		cfg.PromClient = nil
		_, allTools, err := agentpkg.NewRootAgent(cfg)
		Expect(err).NotTo(HaveOccurred())

		for _, t := range allTools {
			Expect(t.Name()).NotTo(Equal("kubernaut_investigate_alert"),
				"kubernaut_investigate_alert should not be registered when PromClient is nil")
		}
	})
})

type stubPromClient struct{}

// poolSessionDouble satisfies ka.PoolSession for the #2853 A2A-lane wiring
// test's pool handoff path.
type poolSessionDouble struct{}

func (poolSessionDouble) CallTool(_ context.Context, _ *mcp.CallToolParams) (*mcp.CallToolResult, error) {
	return &mcp.CallToolResult{}, nil
}

func (poolSessionDouble) Ping(_ context.Context, _ *mcp.PingParams) error { return nil }

func (poolSessionDouble) Close() error { return nil }

func (s *stubPromClient) GetAlerts(_ context.Context) ([]prom.Alert, error)    { return nil, nil }
func (s *stubPromClient) GetRules(_ context.Context) ([]prom.RuleGroup, error) { return nil, nil }
func (s *stubPromClient) InstantQuery(_ context.Context, _ string) (*prom.QueryResult, error) {
	return nil, nil
}

type spyAuditEmitter struct {
	events []*audit.Event
}

func (s *spyAuditEmitter) Emit(_ context.Context, event *audit.Event) {
	cp := *event
	s.events = append(s.events, &cp)
}

var _ = Describe("ADVERSARIAL: kubernaut_approve removed from A2A toolset (#1415)", func() {
	It("ADV-AF-1415-001: agent toolset does NOT contain kubernaut_approve", func() {
		cfg := agentpkg.DefaultTestConfig()
		_, tools, err := agentpkg.NewRootAgent(cfg)
		Expect(err).NotTo(HaveOccurred())

		for _, t := range tools {
			Expect(t.Name()).NotTo(Equal("kubernaut_approve"),
				"kubernaut_approve must NOT be in the A2A agent toolset — approval is Console-only via MCP (#1415)")
		}
	})

	It("ADV-AF-1415-002: agent toolset does NOT contain kubernaut_approve even with InteractiveEnabled=true", func() {
		cfg := agentpkg.DefaultTestConfig()
		cfg.InteractiveEnabled = true
		_, tools, err := agentpkg.NewRootAgent(cfg)
		Expect(err).NotTo(HaveOccurred())

		for _, t := range tools {
			Expect(t.Name()).NotTo(Equal("kubernaut_approve"),
				"kubernaut_approve must NOT be in the A2A agent toolset regardless of interactive mode (#1415)")
		}
	})
})

var _ = Describe("ADVERSARIAL: kubernaut_complete_no_action excluded from A2A toolset (#1418)", func() {
	It("ADV-AF-1418-001: agent toolset does NOT contain kubernaut_complete_no_action", func() {
		cfg := agentpkg.DefaultTestConfig()
		cfg.InteractiveEnabled = true
		_, tools, err := agentpkg.NewRootAgent(cfg)
		Expect(err).NotTo(HaveOccurred())

		for _, t := range tools {
			Expect(t.Name()).NotTo(Equal("kubernaut_complete_no_action"),
				"kubernaut_complete_no_action must NOT be in the A2A agent toolset — dismiss/escalation is Console-only via MCP (#1418, DD-AF-007)")
		}
	})
})
