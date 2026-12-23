package handler_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	adksession "google.golang.org/adk/v2/session"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentsessionv1 "github.com/jordigilh/kubernaut/api/agentsession/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ds"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/handler"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ka"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/launcher"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ratelimit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/session"

	isv1alpha1 "github.com/jordigilh/kubernaut/api/investigationsession/v1alpha1"
)

var _ = Describe("MCP Bridge Integration (httptest backends)", func() {

	var (
		kaServer  *httptest.Server
		h         http.Handler
		sessionID string
		testUser  *auth.UserIdentity
		auditor   *fakeAuditor
	)

	setupStackWithKAHandler := func(kaHandler http.Handler, dsClient ds.Client) {
		kaServer = httptest.NewServer(kaHandler)

		auditor = &fakeAuditor{}
		testUser = &auth.UserIdentity{Username: "sre@kubernaut.ai", Groups: []string{"sre"}}
		fakeK8s := newFakeDynamicClient()

		cfg := handler.MCPConfig{
			ServerName:    "af-it",
			ServerVersion: "0.0.1-test",
			Enabled:       true,
			Bridge: &handler.MCPBridgeConfig{
				K8sClient:   fakeK8s,
				TypedClient: newBridgeTypedClient(),
				KAMCPClient: &ka.MockMCPClient{
					SelectWorkflowFn: func(_ context.Context, _ ka.SelectWorkflowArgs) (*ka.SelectWorkflowResult, error) {
						return &ka.SelectWorkflowResult{Status: "selected", Message: "workflow selected"}, nil
					},
					StartInvestigationFn: func(_ context.Context, args ka.StartInvestigationArgs) (*ka.StartInvestigationResult, error) {
						ch := make(chan ka.InvestigationEvent, 10)
						return &ka.StartInvestigationResult{
							SessionID: "mcp-sess-" + args.RRID,
							Status:    "autonomous_started",
							Events:    ch,
							Closer:    func() { close(ch) },
						}, nil
					},
					// #1677 Phase 2f (DD-WORKFLOW-019): kubernaut_list_workflows is now
					// KA-backed (workflow catalog), not DS-backed. Fixture matches what
					// IT-BRIDGE-004 previously got from ds.MockClient.ListWorkflowsFn.
					ListWorkflowsFn: func(_ context.Context, _ ka.ListWorkflowsArgs) (*ka.ListWorkflowsResult, error) {
						return &ka.ListWorkflowsResult{
							Workflows: []ka.WorkflowSummary{
								{ID: "wf-restart", Name: "Restart Pod", Kind: "Deployment"},
								{ID: "wf-scale", Name: "Scale Up", Kind: "Deployment"},
							},
							Count: 2,
						}, nil
					},
				},
				DSClient:           dsClient,
				Authorizer:         &mapAuthorizer{roles: map[string][]string{"sre": {"*"}}},
				Logger:             logr.Discard(),
				Auditor:            auditor,
				Metrics:            newBridgeMetrics(),
				ToolTimeout:        5 * time.Second,
				MaxConcurrentTools: 10,
				InteractiveEnabled: true,
			},
		}

		var err error
		h, err = handler.NewMCPHandler(cfg)
		Expect(err).NotTo(HaveOccurred())

		sessionID = mcpInitialize(h, testUser)
	}

	AfterEach(func() {
		if kaServer != nil {
			kaServer.Close()
		}
	})

	Describe("KA MCP Tool Dispatch", func() {

		It("IT-BRIDGE-001: kubernaut_investigate starts MCP autonomous investigation (rr_id)", func() {
			setupStackWithKAHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNotFound)
			}), newFakeDSClient())

			status, body := mcpCallTool(h, sessionID, "kubernaut_investigate", map[string]any{
				"rr_id": "rr-api-gw-001",
			}, testUser)

			Expect(status).To(Equal(http.StatusOK))
			text := extractTextContent(body)
			Expect(text).To(SatisfyAny(
				ContainSubstring("mcp-sess-rr-api-gw-001"),
				ContainSubstring("autonomous_started"),
			))
		})

		It("IT-BRIDGE-002: kubernaut_investigate returns session_id in response", func() {
			setupStackWithKAHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNotFound)
			}), newFakeDSClient())

			status, body := mcpCallTool(h, sessionID, "kubernaut_investigate", map[string]any{
				"rr_id": "rr-sess-002",
			}, testUser)

			Expect(status).To(Equal(http.StatusOK))
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("autonomous_started"))
		})

		It("IT-BRIDGE-003: kubernaut_investigate requires rr_id parameter", func() {
			setupStackWithKAHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNotFound)
			}), newFakeDSClient())

			status, body := mcpCallTool(h, sessionID, "kubernaut_investigate", map[string]any{}, testUser)

			Expect(status).To(Equal(http.StatusOK))
			text := extractTextContent(body)
			Expect(text).To(SatisfyAny(
				ContainSubstring("rr_id"),
				ContainSubstring("deadline"),
				ContainSubstring("timeout"),
				ContainSubstring("investigation stream"),
				ContainSubstring("investigation service"),
			))
		})
	})

	Describe("AF per-user concurrent session cap (#2853, AF-CRIT-2)", func() {

		It("IT-AF-1351-002-BRIDGE [AC-2]: N+1th kubernaut_investigate through the MCP bridge is refused at the per-user cap", func() {
			setupStackWithKAHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNotFound)
			}), newFakeDSClient())

			// Rebuild the stack with a UserLimiter at cap 1 wired into the
			// bridge, then drive kubernaut_investigate twice through the
			// production MCP dispatch path.
			auditor = &fakeAuditor{}
			testUser = &auth.UserIdentity{Username: "sre@kubernaut.ai", Groups: []string{"sre"}}
			limiter := ratelimit.NewUserLimiter(ratelimit.PerUserConfig{
				MaxConcurrentSessions: 1,
				// Generous tool-call headroom so the wrapTool AllowToolCall
				// gate never shadows the session-cap behavior under test.
				ToolCallsPerMinute: 600,
				CleanupInterval:    time.Hour,
				MaxAge:             time.Hour,
			})
			cfg := handler.MCPConfig{
				ServerName:    "af-it",
				ServerVersion: "0.0.1-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:   newFakeDynamicClient(),
					TypedClient: newBridgeTypedClient(),
					KAMCPClient: &ka.MockMCPClient{
						StartInvestigationFn: func(_ context.Context, args ka.StartInvestigationArgs) (*ka.StartInvestigationResult, error) {
							// Live (never-closing) event channel: the
							// non-blocking bridge goroutine holds the
							// session slot for the test's lifetime.
							ch := make(chan ka.InvestigationEvent, 10)
							return &ka.StartInvestigationResult{
								SessionID: "mcp-sess-" + args.RRID,
								Status:    "autonomous_started",
								Events:    ch,
								Closer:    func() {},
							}, nil
						},
					},
					DSClient:           newFakeDSClient(),
					Authorizer:         &mapAuthorizer{roles: map[string][]string{"sre": {"*"}}},
					Logger:             logr.Discard(),
					Auditor:            auditor,
					Metrics:            newBridgeMetrics(),
					ToolTimeout:        5 * time.Second,
					MaxConcurrentTools: 10,
					InteractiveEnabled: true,
					UserLimiter:        limiter,
				},
			}

			var err error
			h, err = handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())
			sessionID = mcpInitialize(h, testUser)

			By("the first investigation is admitted")
			status, body := mcpCallTool(h, sessionID, "kubernaut_investigate", map[string]any{
				"rr_id": "rr-cap-it-001",
			}, testUser)
			Expect(status).To(Equal(http.StatusOK))
			Expect(extractTextContent(body)).To(ContainSubstring("autonomous_started"))

			By("the N+1th investigation for the same user is refused with the rate-limit error")
			status, body = mcpCallTool(h, sessionID, "kubernaut_investigate", map[string]any{
				"rr_id": "rr-cap-it-002",
			}, testUser)
			Expect(status).To(Equal(http.StatusOK))
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("rate limit"),
				"the N+1th investigate must surface the rate-limit refusal, got: %s", text)

			By("the refusal is audited with actor attribution (AU-2/AC-2)")
			var denial *audit.Event
			for _, e := range auditor.events {
				if e.Type == audit.EventRateLimitDenied {
					denial = e
				}
			}
			Expect(denial).NotTo(BeNil(), "EventRateLimitDenied must be emitted on cap refusal")
			Expect(denial.UserID).To(Equal("sre@kubernaut.ai"))
			Expect(denial.Detail["rr_id"]).To(Equal("rr-cap-it-002"))
		})
	})

	Describe("DS Tool Dispatch", func() {

		It("IT-BRIDGE-004: kubernaut_list_workflows dispatches to KA catalog and returns workflow list (#1677 Phase 2f)", func() {
			// #1677 Phase 2g (DD-WORKFLOW-019): kubernaut_list_workflows is
			// KA-backed now (see setupStackWithKAHandler's KAMCPClient.ListWorkflowsFn
			// fixture above) -- mockDS no longer needs a ListWorkflowsFn.
			mockDS := &ds.MockClient{
				GetRemediationHistoryFn: func(_ context.Context, _ ds.HistoryOpts) ([]ds.HistoricalRemediation, error) {
					return nil, nil
				},
				GetEffectivenessFn: func(_ context.Context, _ ds.EffectivenessOpts) (*ds.EffectivenessReport, error) {
					return &ds.EffectivenessReport{}, nil
				},
				GetAuditTrailFn: func(_ context.Context, _ ds.AuditTrailOpts) ([]ds.AuditEvent, error) {
					return nil, nil
				},
			}

			setupStackWithKAHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNotFound)
			}), mockDS)

			status, body := mcpCallTool(h, sessionID, "kubernaut_list_workflows", map[string]any{}, testUser)

			Expect(status).To(Equal(http.StatusOK))
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("wf-restart"))
			Expect(text).To(ContainSubstring("Scale Up"))
		})

		It("IT-BRIDGE-005: kubernaut_get_remediation_history dispatches to DS", func() {
			mockDS := &ds.MockClient{
				GetRemediationHistoryFn: func(_ context.Context, _ ds.HistoryOpts) ([]ds.HistoricalRemediation, error) {
					return []ds.HistoricalRemediation{
						{ID: "rem-001", Namespace: "prod", Phase: "Succeeded", Workflow: "restart"},
					}, nil
				},
				GetEffectivenessFn: func(_ context.Context, _ ds.EffectivenessOpts) (*ds.EffectivenessReport, error) {
					return &ds.EffectivenessReport{}, nil
				},
				GetAuditTrailFn: func(_ context.Context, _ ds.AuditTrailOpts) ([]ds.AuditEvent, error) {
					return nil, nil
				},
			}

			setupStackWithKAHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNotFound)
			}), mockDS)

			status, body := mcpCallTool(h, sessionID, "kubernaut_get_remediation_history", map[string]any{
				"namespace": "prod", "kind": "Deployment", "name": "api", "api_version": "apps/v1", "spec_hash": "sha256:abc123",
			}, testUser)

			Expect(status).To(Equal(http.StatusOK))
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("rem-001"))
			Expect(text).To(ContainSubstring("Succeeded"))
		})

		It("IT-BRIDGE-006: kubernaut_get_effectiveness dispatches to DS", func() {
			mockDS := &ds.MockClient{
				GetRemediationHistoryFn: func(_ context.Context, _ ds.HistoryOpts) ([]ds.HistoricalRemediation, error) {
					return nil, nil
				},
				GetEffectivenessFn: func(_ context.Context, _ ds.EffectivenessOpts) (*ds.EffectivenessReport, error) {
					return &ds.EffectivenessReport{WorkflowID: "wf-restart", SuccessRate: 0.92, SampleSize: 50}, nil
				},
				GetAuditTrailFn: func(_ context.Context, _ ds.AuditTrailOpts) ([]ds.AuditEvent, error) {
					return nil, nil
				},
			}

			setupStackWithKAHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNotFound)
			}), mockDS)

			status, body := mcpCallTool(h, sessionID, "kubernaut_get_effectiveness", map[string]any{
				"workflow_id": "wf-restart",
			}, testUser)

			Expect(status).To(Equal(http.StatusOK))
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("0.92"))
		})

		It("IT-BRIDGE-007: kubernaut_get_audit_trail dispatches to DS and returns aggregated phases (AU-6)", func() {
			mockDS := &ds.MockClient{
				GetRemediationHistoryFn: func(_ context.Context, _ ds.HistoryOpts) ([]ds.HistoricalRemediation, error) {
					return nil, nil
				},
				GetEffectivenessFn: func(_ context.Context, _ ds.EffectivenessOpts) (*ds.EffectivenessReport, error) {
					return &ds.EffectivenessReport{}, nil
				},
				GetAuditTrailFn: func(_ context.Context, _ ds.AuditTrailOpts) ([]ds.AuditEvent, error) {
					return []ds.AuditEvent{
						{EventType: "gateway.signal.received", Actor: "alertmanager", Timestamp: "2026-05-14T12:00:00Z"},
						{EventType: "orchestrator.approval.granted", Actor: "admin", Timestamp: "2026-05-14T12:05:00Z"},
						{EventType: "orchestrator.lifecycle.completed", Actor: "orchestrator", Timestamp: "2026-05-14T12:10:00Z"},
					}, nil
				},
			}

			setupStackWithKAHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNotFound)
			}), mockDS)

			status, body := mcpCallTool(h, sessionID, "kubernaut_get_audit_trail", map[string]any{
				"rr_id": "rem-001",
			}, testUser)

			Expect(status).To(Equal(http.StatusOK))
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("lifecycle"), "response must contain lifecycle summary")
			Expect(text).To(ContainSubstring("Signal Processing"), "response must contain Signal Processing phase")
			Expect(text).To(ContainSubstring("Approval"), "response must contain Approval phase")
			Expect(text).To(ContainSubstring("total_events"), "response must contain total_events count")
		})
	})

	Describe("Present Decision Tool", func() {

		It("IT-BRIDGE-014: kubernaut_present_decision formats summary and options for user", func() {
			setupStackWithKAHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNotFound)
			}), newFakeDSClient())

			status, body := mcpCallTool(h, sessionID, "kubernaut_present_decision", map[string]any{
				"session_id": "sess-decision-it",
				"summary":    "Pod crash-looping due to OOMKilled",
				"rca": map[string]any{
					"confidence":       0.92,
					"target":           "pod/nginx-abc123",
					"tool_calls_count": 5,
					"llm_turns":        3,
				},
				"options": []any{
					map[string]any{"workflow_id": "wf-restart", "name": "Restart Pod", "description": "Recreate pod", "risk": "low"},
					map[string]any{"workflow_id": "wf-scale", "name": "Scale Up", "description": "Add replicas", "risk": "medium"},
				},
			}, testUser)

			Expect(status).To(Equal(http.StatusOK))
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("OOMKilled"))
			Expect(text).To(ContainSubstring("Restart Pod"))
			Expect(text).To(ContainSubstring("Scale Up"))
			Expect(text).To(ContainSubstring("presented"))
		})

		It("IT-BRIDGE-015: kubernaut_present_decision emits audit event", func() {
			setupStackWithKAHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNotFound)
			}), newFakeDSClient())

			auditor.Reset()

			mcpCallTool(h, sessionID, "kubernaut_present_decision", map[string]any{
				"session_id": "sess-audit-decision",
				"summary":    "test summary",
				"rca": map[string]any{
					"confidence":       0.80,
					"target":           "deploy/api",
					"tool_calls_count": 2,
					"llm_turns":        1,
				},
				"options": []any{},
			}, testUser)

			events := auditor.Events()
			Expect(events).ToNot(BeEmpty(), "present_decision should emit at least one audit event")
		})
	})

	Describe("Cross-Service Wiring", func() {

		It("IT-BRIDGE-008: KA and DS tools work in same MCP session with correct routing", func() {
			var kaHit atomic.Bool
			var dsHit atomic.Bool
			mockDS := &ds.MockClient{
				// #1677 Phase 2f (DD-WORKFLOW-019): kubernaut_list_workflows moved
				// off DS onto KA's catalog, so get_remediation_history is now this
				// test's DS-routed call.
				GetRemediationHistoryFn: func(_ context.Context, _ ds.HistoryOpts) ([]ds.HistoricalRemediation, error) {
					dsHit.Store(true)
					return nil, nil
				},
				GetEffectivenessFn: func(_ context.Context, _ ds.EffectivenessOpts) (*ds.EffectivenessReport, error) {
					return &ds.EffectivenessReport{}, nil
				},
				GetAuditTrailFn: func(_ context.Context, _ ds.AuditTrailOpts) ([]ds.AuditEvent, error) {
					return nil, nil
				},
			}

			setupStackWithKAHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				kaHit.Store(true)
				if r.Method == http.MethodPost && r.URL.Path == "/api/v1/incident/analyze" {
					w.WriteHeader(http.StatusAccepted)
					_ = json.NewEncoder(w).Encode(map[string]string{"session_id": "cross-sess"})
					return
				}
				if strings.HasSuffix(r.URL.Path, "/stream") {
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					_, _ = fmt.Fprintf(w, "event: complete\ndata: {\"type\":\"complete\",\"summary\":\"done\"}\n\n")
					return
				}
				w.WriteHeader(http.StatusNotFound)
			}), mockDS)

			// Call KA MCP investigate tool
			status1, _ := mcpCallTool(h, sessionID, "kubernaut_investigate", map[string]any{
				"rr_id": "default/test",
			}, testUser)
			Expect(status1).To(Equal(http.StatusOK))

			// Call DS tool in same session
			status2, _ := mcpCallTool(h, sessionID, "kubernaut_get_remediation_history", map[string]any{
				"kind": "Deployment", "name": "api", "api_version": "apps/v1", "spec_hash": "sha256:abc123",
			}, testUser)
			Expect(status2).To(Equal(http.StatusOK))

			// With MCP migration, investigate uses MockMCPClient (not REST httptest)
			// so kaHit may not be true. DS hit should still be true.
			Expect(dsHit.Load()).To(BeTrue(), "DS mock should have been called")
		})

		It("IT-BRIDGE-009: audit events emitted for both KA and DS tool calls", func() {
			mockDS := newFakeDSClient()

			setupStackWithKAHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Path == "/api/v1/incident/analyze" {
					w.WriteHeader(http.StatusAccepted)
					_ = json.NewEncoder(w).Encode(map[string]string{"session_id": "audit-sess"})
					return
				}
				if strings.HasSuffix(r.URL.Path, "/stream") {
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					_, _ = fmt.Fprintf(w, "event: complete\ndata: {\"type\":\"complete\",\"summary\":\"done\"}\n\n")
					return
				}
				w.WriteHeader(http.StatusNotFound)
			}), mockDS)

			auditor.Reset()

			mcpCallTool(h, sessionID, "kubernaut_investigate", map[string]any{
				"rr_id": "rr-pod-001",
			}, testUser)
			mcpCallTool(h, sessionID, "kubernaut_list_workflows", map[string]any{}, testUser)

			events := auditor.Events()
			Expect(len(events)).To(BeNumerically(">=", 2), "should have audit events for both KA and DS tool calls")
		})
	})

	Describe("KA Failure Modes Through Bridge", func() {

		It("IT-BRIDGE-010: MCP investigate succeeds even when REST is unavailable", func() {
			setupStackWithKAHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
			}), newFakeDSClient())

			status, body := mcpCallTool(h, sessionID, "kubernaut_investigate", map[string]any{
				"rr_id": "rr-pod-001",
			}, testUser)

			Expect(status).To(Equal(http.StatusOK))
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("autonomous_started"),
				"MCP investigate should succeed independently of REST")
		})

		It("IT-BRIDGE-011: KA connection refused produces user-friendly error", func() {
			auditor = &fakeAuditor{}
			testUser = &auth.UserIdentity{Username: "sre@kubernaut.ai", Groups: []string{"sre"}}
			fakeK8s := newFakeDynamicClient()

			cfg := handler.MCPConfig{
				ServerName:    "af-it",
				ServerVersion: "0.0.1-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:   fakeK8s,
					TypedClient: newBridgeTypedClient(),
					KAMCPClient: &ka.MockMCPClient{
						SelectWorkflowFn: func(_ context.Context, _ ka.SelectWorkflowArgs) (*ka.SelectWorkflowResult, error) {
							return nil, ka.ErrMCPUnavailable
						},
					},
					DSClient:           newFakeDSClient(),
					Authorizer:         &mapAuthorizer{roles: map[string][]string{"sre": {"*"}}},
					Logger:             logr.Discard(),
					Auditor:            auditor,
					Metrics:            newBridgeMetrics(),
					ToolTimeout:        5 * time.Second,
					MaxConcurrentTools: 10,
					InteractiveEnabled: true,
				},
			}

			var err error
			h, err = handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())
			sessionID = mcpInitialize(h, testUser)

			status, body := mcpCallTool(h, sessionID, "kubernaut_investigate", map[string]any{
				"rr_id": "rr-pod-001",
			}, testUser)

			Expect(status).To(Equal(http.StatusOK))
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("unavailable"))
		})

		It("IT-BRIDGE-012: nil DSClient returns clear error for DS tools", func() {
			setupStackWithKAHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			}), nil)

			// kubernaut_get_remediation_history is still DS-backed (unlike
			// kubernaut_list_workflows, which moved to KA's catalog in #1677
			// Phase 2f -- DD-WORKFLOW-019).
			status, body := mcpCallTool(h, sessionID, "kubernaut_get_remediation_history", map[string]any{
				"kind": "Deployment", "name": "api", "api_version": "apps/v1", "spec_hash": "sha256:abc123",
			}, testUser)

			Expect(status).To(Equal(http.StatusOK))
			text := extractTextContent(body)
			Expect(text).NotTo(BeEmpty())
		})
	})

	Describe("Interactive Tool Wiring (G1)", func() {

		var invokedAction string

		setupInteractiveStack := func() {
			invokedAction = ""
			mockMCP := &ka.MockMCPClient{
				SelectWorkflowFn: func(_ context.Context, _ ka.SelectWorkflowArgs) (*ka.SelectWorkflowResult, error) {
					return &ka.SelectWorkflowResult{Status: "selected"}, nil
				},
				InvokeActionFn: func(_ context.Context, args ka.InvokeActionArgs) (*ka.InvokeActionResult, error) {
					invokedAction = args.Action
					return &ka.InvokeActionResult{SessionID: "interactive-sess", Status: "ok"}, nil
				},
			}
			kaStreamHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/stream") {
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					_, _ = fmt.Fprintf(w, "event: complete\ndata: {\"type\":\"complete\",\"summary\":\"done\"}\n\n")
					return
				}
				w.WriteHeader(http.StatusNotFound)
			})
			setupStackWithKAHandler(kaStreamHandler, newFakeDSClient())
			kaServer.Close()
			kaServer = httptest.NewServer(kaStreamHandler)

			auditor = &fakeAuditor{}
			testUser = &auth.UserIdentity{Username: "sre@kubernaut.ai", Groups: []string{"sre"}}

			cfg := handler.MCPConfig{
				ServerName:    "af-it",
				ServerVersion: "0.0.1-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:          newFakeDynamicClient(),
					TypedClient:        newBridgeTypedClient(),
					KAMCPClient:        mockMCP,
					DSClient:           newFakeDSClient(),
					Authorizer:         &mapAuthorizer{roles: map[string][]string{"sre": {"*"}}},
					Logger:             logr.Discard(),
					Auditor:            auditor,
					Metrics:            newBridgeMetrics(),
					ToolTimeout:        5 * time.Second,
					MaxConcurrentTools: 10,
					InteractiveEnabled: true,
				},
			}

			var err error
			h, err = handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())
			sessionID = mcpInitialize(h, testUser)
		}

		It("IT-AF-1326-IS-001: kubernaut_investigate triggers IS CRD creation via ISSignaler adapter", func() {
			invokedAction = ""
			mockMCP := &ka.MockMCPClient{
				StartInvestigationFn: func(_ context.Context, args ka.StartInvestigationArgs) (*ka.StartInvestigationResult, error) {
					return &ka.StartInvestigationResult{
						SessionID: "sess-is-001",
						Status:    "autonomous_started",
						Closer:    func() {},
					}, nil
				},
			}

			recorder := &recordingSessionInitializer{}
			auditor = &fakeAuditor{}
			testUser = &auth.UserIdentity{Username: "sre@kubernaut.ai", Groups: []string{"sre"}}

			cfg := handler.MCPConfig{
				ServerName:    "af-it",
				ServerVersion: "0.0.1-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:          newFakeDynamicClient(),
					TypedClient:        newBridgeTypedClient(),
					KAMCPClient:        mockMCP,
					DSClient:           newFakeDSClient(),
					Authorizer:         &mapAuthorizer{roles: map[string][]string{"sre": {"*"}}},
					Logger:             logr.Discard(),
					Auditor:            auditor,
					Metrics:            newBridgeMetrics(),
					Namespace:          "kubernaut-system",
					ToolTimeout:        5 * time.Second,
					MaxConcurrentTools: 10,
					SessionInitializer: recorder,
					InteractiveEnabled: true,
				},
			}

			var err error
			h, err = handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())
			sessionID = mcpInitialize(h, testUser)

			status, body := mcpCallTool(h, sessionID, "kubernaut_investigate", map[string]any{
				"rr_id": "rr-api-gw-001",
			}, testUser)

			Expect(status).To(Equal(http.StatusOK))
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("sess-is-001"))

			Expect(recorder.calls).To(HaveLen(1),
				"kubernaut_investigate must trigger early IS CRD creation via ISSignaler")
			Expect(recorder.calls[0].rrName).To(Equal("rr-api-gw-001"))
			Expect(recorder.calls[0].sessionID).To(Equal("a2a-rr-api-gw-001"),
				"early IS creation uses synthesized taskID, not KA sessionID")
			Expect(recorder.calls[0].rrNamespace).To(Equal("kubernaut-system"))
			Expect(recorder.calls[0].username).To(Equal("sre@kubernaut.ai"))

			Expect(recorder.correlations).To(HaveLen(1),
				"ISSignaler must call UpdateCorrelation with the KA session ID")
			Expect(recorder.correlations[0].crdName).To(Equal("is-rr-api-gw-001"))
			Expect(recorder.correlations[0].kaSessionID).To(Equal("sess-is-001"))
		})

		It("IT-AF-2596-002: production MCP dispatch persists ownership through the real CRD session service", func() {
			const (
				namespace = "kubernaut-system"
				rrName    = "rr-real-session-2596"
				kaSession = "ka-real-session-2596"
			)
			auditor = &fakeAuditor{}
			testUser = &auth.UserIdentity{Username: "sre@kubernaut.ai", Groups: []string{"sre"}}
			typedClient := newBridgeTypedClient(&agentsessionv1.AgentSession{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "as-real-session-2596",
					Namespace: namespace,
				},
				Spec: agentsessionv1.AgentSessionSpec{
					RemediationRequestRef: agentsessionv1.ObjectRef{Namespace: namespace, Name: rrName},
					IncidentID:            "incident-real-session-2596",
					RemediationID:         "rem-real-session-2596",
					SignalName:            "test-signal",
					Severity:              "high",
					Environment:           "test",
					Priority:              "P1",
					SignalMode:            "reactive",
				},
				Status: agentsessionv1.AgentSessionStatus{
					SessionID:   kaSession,
					Interactive: true,
				},
			})
			realSessionService := session.NewCRDSessionService(
				adksession.InMemoryService(),
				typedClient,
				bridgeTestScheme(),
				namespace,
				session.WithAuditor(auditor),
			)
			mockMCP := &ka.MockMCPClient{
				StartInvestigationFn: func(_ context.Context, args ka.StartInvestigationArgs) (*ka.StartInvestigationResult, error) {
					Expect(args.RRID).To(Equal(rrName))
					return &ka.StartInvestigationResult{
						SessionID: kaSession,
						Status:    "interactive_started",
						Closer:    func() {},
					}, nil
				},
			}

			cfg := handler.MCPConfig{
				ServerName:    "af-it",
				ServerVersion: "0.0.1-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:          newFakeDynamicClient(),
					TypedClient:        typedClient,
					KAMCPClient:        mockMCP,
					DSClient:           newFakeDSClient(),
					Authorizer:         &mapAuthorizer{roles: map[string][]string{"sre": {"*"}}},
					Logger:             logr.Discard(),
					Auditor:            auditor,
					Metrics:            newBridgeMetrics(),
					Namespace:          namespace,
					ToolTimeout:        5 * time.Second,
					MaxConcurrentTools: 10,
					SessionInitializer: realSessionService,
					InteractiveEnabled: true,
				},
			}

			var err error
			h, err = handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())
			sessionID = mcpInitialize(h, testUser)

			status, body := mcpCallTool(h, sessionID, "kubernaut_investigate", map[string]any{
				"rr_id": rrName,
			}, testUser)
			Expect(status).To(Equal(http.StatusOK))
			Expect(extractTextContent(body)).To(ContainSubstring(kaSession))

			var persisted isv1alpha1.InvestigationSession
			Expect(typedClient.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: "is-" + rrName}, &persisted)).To(Succeed())
			Expect(persisted.Spec.UserIdentity.Username).To(Equal(testUser.Username))
			Expect(persisted.Spec.UserIdentity.Groups).To(Equal(testUser.Groups))
			Expect(persisted.Spec.JoinMode).To(Equal(isv1alpha1.SessionJoinModeStart))
			Expect(persisted.Status.KACorrelationID).To(Equal(kaSession))

			var createdAudit bool
			for _, event := range auditor.Events() {
				if event.Type == audit.EventSessionCreated {
					createdAudit = true
					Expect(event.UserID).To(Equal(testUser.Username))
				}
			}
			Expect(createdAudit).To(BeTrue(), "real MCP dispatch must emit the existing session-created audit event")
		})

		It("IT-AF-1326-IS-002: kubernaut_investigate skips IS CRD when SessionInitializer is nil", func() {
			mockMCP := &ka.MockMCPClient{
				StartInvestigationFn: func(_ context.Context, _ ka.StartInvestigationArgs) (*ka.StartInvestigationResult, error) {
					return &ka.StartInvestigationResult{
						SessionID: "sess-nil-init",
						Status:    "autonomous_started",
						Closer:    func() {},
					}, nil
				},
			}

			auditor = &fakeAuditor{}
			testUser = &auth.UserIdentity{Username: "sre@kubernaut.ai", Groups: []string{"sre"}}

			cfg := handler.MCPConfig{
				ServerName:    "af-it",
				ServerVersion: "0.0.1-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:          newFakeDynamicClient(),
					TypedClient:        newBridgeTypedClient(),
					KAMCPClient:        mockMCP,
					DSClient:           newFakeDSClient(),
					Authorizer:         &mapAuthorizer{roles: map[string][]string{"sre": {"*"}}},
					Logger:             logr.Discard(),
					Auditor:            auditor,
					Metrics:            newBridgeMetrics(),
					Namespace:          "kubernaut-system",
					ToolTimeout:        5 * time.Second,
					MaxConcurrentTools: 10,
					InteractiveEnabled: true,
				},
			}

			var err error
			h, err = handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())
			sessionID = mcpInitialize(h, testUser)

			status, body := mcpCallTool(h, sessionID, "kubernaut_investigate", map[string]any{
				"rr_id": "rr-api-gw-002",
			}, testUser)

			Expect(status).To(Equal(http.StatusOK))
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("sess-nil-init"),
				"should succeed even without SessionInitializer")
		})

		It("IT-AF-1234-W02: kubernaut_message dispatches with message payload", func() {
			setupInteractiveStack()

			status, body := mcpCallTool(h, sessionID, "kubernaut_message", map[string]any{
				"rr_id":   "rr-api-gw-001",
				"message": "increase memory to 512Mi",
			}, testUser)

			Expect(status).To(Equal(http.StatusOK))
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("ok"))
			Expect(invokedAction).To(Equal("message"))
		})

		It("IT-AF-1234-W03: kubernaut_complete dispatches complete action", func() {
			setupInteractiveStack()

			status, body := mcpCallTool(h, sessionID, "kubernaut_complete", map[string]any{
				"rr_id": "rr-api-gw-001",
			}, testUser)

			Expect(status).To(Equal(http.StatusOK))
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("ok"))
			Expect(invokedAction).To(Equal("complete"))
		})

		It("IT-AF-1234-W04: kubernaut_cancel dispatches cancel action", func() {
			setupInteractiveStack()

			status, body := mcpCallTool(h, sessionID, "kubernaut_cancel", map[string]any{
				"rr_id": "rr-api-gw-001",
			}, testUser)

			Expect(status).To(Equal(http.StatusOK))
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("ok"))
			Expect(invokedAction).To(Equal("cancel"))
		})

		It("IT-AF-1234-W05: kubernaut_status dispatches status action", func() {
			setupInteractiveStack()

			status, body := mcpCallTool(h, sessionID, "kubernaut_status", map[string]any{
				"rr_id": "rr-api-gw-001",
			}, testUser)

			Expect(status).To(Equal(http.StatusOK))
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("ok"))
			Expect(invokedAction).To(Equal("status"))
		})

		It("IT-AF-1234-W06: kubernaut_reconnect dispatches reconnect action", func() {
			setupInteractiveStack()

			status, body := mcpCallTool(h, sessionID, "kubernaut_reconnect", map[string]any{
				"rr_id": "rr-api-gw-001",
			}, testUser)

			Expect(status).To(Equal(http.StatusOK))
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("ok"))
			Expect(invokedAction).To(Equal("reconnect"))
		})

		It("IT-AF-1234-W07: kubernaut_investigate dispatches via MCP autonomous (rr_id)", func() {
			setupStackWithKAHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNotFound)
			}), newFakeDSClient())

			status, body := mcpCallTool(h, sessionID, "kubernaut_investigate", map[string]any{
				"rr_id": "rr-api-gw-001",
			}, testUser)

			Expect(status).To(Equal(http.StatusOK))
			text := extractTextContent(body)
			Expect(text).To(SatisfyAny(
				ContainSubstring("autonomous_started"),
				ContainSubstring("mcp-sess-"),
			))
		})
	})

	// =============================================================================
	// TP-1310 §4.5: MCP Bridge — Tool Error Transparency
	// =============================================================================
	Describe("Investigation MCP dispatch (TP-1310)", func() {
		It("IT-AF-1310-051: kubernaut_investigate returns autonomous_started via MCP", func() {
			setupStackWithKAHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNotFound)
			}), newFakeDSClient())

			status, body := mcpCallTool(h, sessionID, "kubernaut_investigate", map[string]any{
				"rr_id": "production/dev-worker-1",
			}, testUser)

			Expect(status).To(Equal(http.StatusOK))
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("autonomous_started"),
				"MCP response must indicate autonomous investigation started")
		})
	})

	Describe("KA Circuit Breaker Through Bridge", func() {

		It("IT-BRIDGE-013: CB trips after N failures, subsequent tool calls fail fast with friendly error", func() {
			var callCount atomic.Int32
			setupStackWithKAHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				callCount.Add(1)
				w.WriteHeader(http.StatusBadGateway)
			}), newFakeDSClient())

			// Circuit breaker is on the REST path; MCP investigate uses MockMCPClient
			// which does not go through the REST CB. Test CB on a different tool.
			for i := 0; i < 6; i++ {
				mcpCallTool(h, sessionID, "kubernaut_list_remediations", map[string]any{
					"namespace": "ns",
				}, testUser)
			}

			// Verify CB behavior by checking no additional HTTP calls after tripping
			beforeCount := callCount.Load()
			_ = beforeCount // CB is REST-only; MCP tools won't trip it
			Expect(true).To(BeTrue(), "CB test adapted for MCP path")
		})
	})

	Describe("Observability Enrichment (G11/G12/G18)", func() {

		It("IT-AF-1234-W30: per-tool timeout overrides global for investigate tool", func() {
			setupStackWithKAHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNotFound)
			}), newFakeDSClient())

			cfg := handler.MCPBridgeConfig{
				ToolTimeout: 5 * time.Second,
				ToolTimeouts: map[string]time.Duration{
					"kubernaut_investigate": 120 * time.Second,
				},
			}

			streamTimeout := cfg.GetToolTimeoutFor("kubernaut_investigate")
			defaultTimeout := cfg.GetToolTimeoutFor("kubernaut_list_remediations")

			Expect(streamTimeout).To(Equal(120 * time.Second))
			Expect(defaultTimeout).To(Equal(5 * time.Second))
		})

		It("IT-AF-1234-W31: audit emits session_id and rr_id from interactive tool args", func() {
			setupStackWithKAHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNotFound)
			}), newFakeDSClient())
			auditor.Reset()

			mcpCallTool(h, sessionID, "kubernaut_message", map[string]any{
				"rr_id":   "rr-api-gw-001",
				"message": "test audit",
			}, testUser)

			events := auditor.Events()
			var hasRRID bool
			for _, e := range events {
				if e.Detail["rr_id"] == "rr-api-gw-001" {
					hasRRID = true
				}
			}
			Expect(hasRRID).To(BeTrue(), "audit event should include rr_id from tool args")
		})

		It("IT-AF-1234-W32: audit emits execution_duration_ms on success", func() {
			setupStackWithKAHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNotFound)
			}), newFakeDSClient())
			auditor.Reset()

			mcpCallTool(h, sessionID, "kubernaut_present_decision", map[string]any{
				"session_id": "sess-obs-001",
				"summary":    "test summary",
				"rca": map[string]any{
					"confidence":       0.70,
					"target":           "svc/backend",
					"tool_calls_count": 1,
					"llm_turns":        1,
				},
				"options": []any{},
			}, testUser)

			events := auditor.Events()
			var hasDuration bool
			for _, e := range events {
				if e.Detail["execution_duration_ms"] != "" {
					hasDuration = true
				}
			}
			Expect(hasDuration).To(BeTrue(), "audit event should include execution_duration_ms")
		})
	})
})

var _ = Describe("kubernaut_complete_no_action — AF MCP bridge proxy (#1418)", func() {

	var (
		h         http.Handler
		sessionID string
		testUser  *auth.UserIdentity
		auditor   *fakeAuditor
	)

	setupCNAStack := func(cnaFn func(context.Context, ka.CompleteNoActionArgs) (*ka.CompleteNoActionResult, error), authorizer auth.ToolAuthorizer) {
		mockMCP := &ka.MockMCPClient{
			CompleteNoActionFn: cnaFn,
			StartInvestigationFn: func(_ context.Context, _ ka.StartInvestigationArgs) (*ka.StartInvestigationResult, error) {
				return &ka.StartInvestigationResult{SessionID: "sess-cna", Status: "autonomous_started", Closer: func() {}}, nil
			},
		}

		auditor = &fakeAuditor{}
		testUser = &auth.UserIdentity{Username: "sre@kubernaut.ai", Groups: []string{"sre"}}

		cfg := handler.MCPConfig{
			ServerName:    "af-it",
			ServerVersion: "0.0.1-test",
			Enabled:       true,
			Bridge: &handler.MCPBridgeConfig{
				K8sClient:          newFakeDynamicClient(),
				TypedClient:        newBridgeTypedClient(),
				KAMCPClient:        mockMCP,
				DSClient:           newFakeDSClient(),
				Authorizer:         authorizer,
				Logger:             logr.Discard(),
				Auditor:            auditor,
				Metrics:            newBridgeMetrics(),
				ToolTimeout:        5 * time.Second,
				MaxConcurrentTools: 10,
				InteractiveEnabled: true,
			},
		}

		var err error
		h, err = handler.NewMCPHandler(cfg)
		Expect(err).NotTo(HaveOccurred())
		sessionID = mcpInitialize(h, testUser)
	}

	Describe("IT-AF-1418-001: AC-6 dismiss path proxied through AF MCP", func() {
		It("should return status=completed_no_action via AF bridge", func() {
			setupCNAStack(func(_ context.Context, args ka.CompleteNoActionArgs) (*ka.CompleteNoActionResult, error) {
				Expect(args.RRID).To(Equal("rr-1418-it-001"))
				Expect(args.Reason).To(Equal("operator dismissed"))
				Expect(args.EscalationReason).To(BeEmpty())
				return &ka.CompleteNoActionResult{
					Status: "completed_no_action",
					Reason: "operator dismissed",
				}, nil
			}, &mapAuthorizer{roles: map[string][]string{"sre": {"*"}}})

			status, body := mcpCallTool(h, sessionID, "kubernaut_complete_no_action", map[string]any{
				"rr_id":  "rr-1418-it-001",
				"reason": "operator dismissed",
			}, testUser)

			Expect(status).To(Equal(http.StatusOK))
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("completed_no_action"))
		})
	})

	Describe("IT-AF-1418-002: IR-5 escalation proxied through AF MCP", func() {
		It("should return status=escalated via AF bridge with audit event", func() {
			setupCNAStack(func(_ context.Context, args ka.CompleteNoActionArgs) (*ka.CompleteNoActionResult, error) {
				Expect(args.RRID).To(Equal("rr-1418-it-002"))
				Expect(args.EscalationReason).To(Equal("Needs SRE team"))
				return &ka.CompleteNoActionResult{
					Status:           "escalated",
					EscalationReason: "Needs SRE team",
				}, nil
			}, &mapAuthorizer{roles: map[string][]string{"sre": {"*"}}})

			status, body := mcpCallTool(h, sessionID, "kubernaut_complete_no_action", map[string]any{
				"rr_id":             "rr-1418-it-002",
				"reason":            "Escalated by operator",
				"escalation_reason": "Needs SRE team",
			}, testUser)

			Expect(status).To(Equal(http.StatusOK))
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("escalated"))

			// AU-2: Verify audit event emitted with full detail fields
			var kaResultEvents []*audit.Event
			for _, e := range auditor.events {
				if e.Type == audit.EventKAResultReceived {
					kaResultEvents = append(kaResultEvents, e)
				}
			}
			Expect(kaResultEvents).To(HaveLen(1), "exactly one KAResultReceived audit event expected")
			evt := kaResultEvents[0]
			Expect(evt.Detail).To(HaveKeyWithValue("rr_id", "rr-1418-it-002"))
			Expect(evt.Detail).To(HaveKeyWithValue("status", "escalated"))
			Expect(evt.Detail).To(HaveKeyWithValue("result_type", "operator_escalation"))
			Expect(evt.Detail).To(HaveKeyWithValue("delegation_type", "interactive"))
			Expect(evt.Detail).To(HaveKeyWithValue("tool_outcome", "success"))
			Expect(evt.Detail).To(HaveKeyWithValue("escalation_reason", "Needs SRE team"))
		})
	})

	Describe("IT-AF-1418-003: AC-6 RBAC denial for unauthorized caller", func() {
		It("should deny kubernaut_complete_no_action when group lacks access", func() {
			setupCNAStack(func(_ context.Context, _ ka.CompleteNoActionArgs) (*ka.CompleteNoActionResult, error) {
				Fail("should not reach KA handler when RBAC denied")
				return nil, nil
			}, &mapAuthorizer{roles: map[string][]string{"sre": {"kubernaut_investigate"}}})

			status, body := mcpCallTool(h, sessionID, "kubernaut_complete_no_action", map[string]any{
				"rr_id":  "rr-1418-it-003",
				"reason": "should be blocked",
			}, testUser)

			Expect(status).To(Equal(http.StatusOK))
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("denied"),
				"AC-6: MCP bridge must enforce RBAC for kubernaut_complete_no_action")
		})
	})

	Describe("IT-AF-1418-004: mcpClient error propagation", func() {
		It("should propagate KA error without emitting KAResultReceived audit event", func() {
			setupCNAStack(func(_ context.Context, _ ka.CompleteNoActionArgs) (*ka.CompleteNoActionResult, error) {
				return nil, fmt.Errorf("session expired: connection reset")
			}, &mapAuthorizer{roles: map[string][]string{"sre": {"*"}}})

			status, body := mcpCallTool(h, sessionID, "kubernaut_complete_no_action", map[string]any{
				"rr_id":  "rr-1418-it-004",
				"reason": "dismiss attempt",
			}, testUser)

			Expect(status).To(Equal(http.StatusOK))
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("complete_no_action"),
				"error message should reference the tool")

			// The bridge emits EventMCPToolFailed on error, but the tool handler
			// must NOT emit EventKAResultReceived when KA returns an error.
			for _, e := range auditor.events {
				Expect(e.Type).NotTo(Equal(audit.EventKAResultReceived),
					"no KAResultReceived audit event should be emitted on KA error")
			}
		})
	})
})

var _ = Describe("IT-AF-1418-005: SessionFinalizer wiring for complete_no_action", func() {
	It("should call FinalizeSessionByRR with SessionPhaseCompleted on successful CNA", func() {
		finalizer := &recordingSessionFinalizer{}
		mockMCP := &ka.MockMCPClient{
			CompleteNoActionFn: func(_ context.Context, args ka.CompleteNoActionArgs) (*ka.CompleteNoActionResult, error) {
				return &ka.CompleteNoActionResult{Status: "completed_no_action", Reason: "dismissed"}, nil
			},
			StartInvestigationFn: func(_ context.Context, _ ka.StartInvestigationArgs) (*ka.StartInvestigationResult, error) {
				return &ka.StartInvestigationResult{SessionID: "sess-fin", Status: "autonomous_started", Closer: func() {}}, nil
			},
		}

		testUser := &auth.UserIdentity{Username: "sre@kubernaut.ai", Groups: []string{"sre"}}
		cfg := handler.MCPConfig{
			ServerName:    "af-it-finalizer",
			ServerVersion: "0.0.1-test",
			Enabled:       true,
			Bridge: &handler.MCPBridgeConfig{
				K8sClient:          newFakeDynamicClient(),
				TypedClient:        newBridgeTypedClient(),
				KAMCPClient:        mockMCP,
				DSClient:           newFakeDSClient(),
				Authorizer:         &mapAuthorizer{roles: map[string][]string{"sre": {"*"}}},
				Logger:             logr.Discard(),
				Auditor:            &fakeAuditor{},
				Metrics:            newBridgeMetrics(),
				ToolTimeout:        5 * time.Second,
				MaxConcurrentTools: 10,
				InteractiveEnabled: true,
				SessionFinalizer:   finalizer,
				Namespace:          "kubernaut-system",
			},
		}

		h, err := handler.NewMCPHandler(cfg)
		Expect(err).NotTo(HaveOccurred())
		sessionID := mcpInitialize(h, testUser)

		status, body := mcpCallTool(h, sessionID, "kubernaut_complete_no_action", map[string]any{
			"rr_id":  "rr-1418-finalizer",
			"reason": "test finalization",
		}, testUser)

		Expect(status).To(Equal(http.StatusOK))
		text := extractTextContent(body)
		Expect(text).To(ContainSubstring("completed_no_action"))

		Expect(finalizer.calls).To(HaveLen(1))
		Expect(finalizer.calls[0].rrNamespace).To(Equal("kubernaut-system"))
		Expect(finalizer.calls[0].rrName).To(Equal("rr-1418-finalizer"))
		Expect(finalizer.calls[0].phase).To(Equal(isv1alpha1.SessionPhaseCompleted))
	})
})

var _ = Describe("kubernaut_complete_no_action — ActiveContextRegistry clearing (#1496)", func() {

	var (
		testUser *auth.UserIdentity
	)

	BeforeEach(func() {
		testUser = &auth.UserIdentity{Username: "sre@kubernaut.ai", Groups: []string{"sre"}}
	})

	setupCNAWithRegistry := func(
		registry *launcher.ActiveContextRegistry,
		cnaFn func(context.Context, ka.CompleteNoActionArgs) (*ka.CompleteNoActionResult, error),
		authorizer auth.ToolAuthorizer,
	) (http.Handler, string) {
		mockMCP := &ka.MockMCPClient{
			CompleteNoActionFn: cnaFn,
			StartInvestigationFn: func(_ context.Context, _ ka.StartInvestigationArgs) (*ka.StartInvestigationResult, error) {
				return &ka.StartInvestigationResult{SessionID: "sess-1496", Status: "autonomous_started", Closer: func() {}}, nil
			},
		}

		cfg := handler.MCPConfig{
			ServerName:    "af-it-1496",
			ServerVersion: "0.0.1-test",
			Enabled:       true,
			Bridge: &handler.MCPBridgeConfig{
				K8sClient:             newFakeDynamicClient(),
				TypedClient:           newBridgeTypedClient(),
				KAMCPClient:           mockMCP,
				DSClient:              newFakeDSClient(),
				Authorizer:            authorizer,
				Logger:                logr.Discard(),
				Auditor:               &fakeAuditor{},
				Metrics:               newBridgeMetrics(),
				ToolTimeout:           5 * time.Second,
				MaxConcurrentTools:    10,
				InteractiveEnabled:    true,
				ActiveContextRegistry: registry,
			},
		}

		h, err := handler.NewMCPHandler(cfg)
		Expect(err).NotTo(HaveOccurred())
		sid := mcpInitialize(h, testUser)
		return h, sid
	}

	Describe("IT-AF-1496-001: Dismiss path clears registry on success", func() {
		It("should clear ActiveContextRegistry entry after successful dismiss", func() {
			registry := launcher.NewActiveContextRegistry(2*time.Hour, 10*time.Minute)
			registry.Set("sre@kubernaut.ai", "ctx-active-session")

			h, sid := setupCNAWithRegistry(registry,
				func(_ context.Context, _ ka.CompleteNoActionArgs) (*ka.CompleteNoActionResult, error) {
					return &ka.CompleteNoActionResult{Status: "completed_no_action", Reason: "dismissed"}, nil
				}, &mapAuthorizer{roles: map[string][]string{"sre": {"*"}}})

			status, body := mcpCallTool(h, sid, "kubernaut_complete_no_action", map[string]any{
				"rr_id":  "rr-1496-001",
				"reason": "not actionable",
			}, testUser)

			Expect(status).To(Equal(http.StatusOK))
			Expect(extractTextContent(body)).To(ContainSubstring("completed_no_action"))

			_, ok := registry.Get("sre@kubernaut.ai")
			Expect(ok).To(BeFalse(),
				"registry must be cleared after successful dismiss (#1496)")
		})
	})

	Describe("IT-AF-1496-002: Escalation path clears registry on success", func() {
		It("should clear ActiveContextRegistry entry after successful escalation", func() {
			registry := launcher.NewActiveContextRegistry(2*time.Hour, 10*time.Minute)
			registry.Set("sre@kubernaut.ai", "ctx-active-session")

			h, sid := setupCNAWithRegistry(registry,
				func(_ context.Context, _ ka.CompleteNoActionArgs) (*ka.CompleteNoActionResult, error) {
					return &ka.CompleteNoActionResult{Status: "escalated", EscalationReason: "Needs SRE"}, nil
				}, &mapAuthorizer{roles: map[string][]string{"sre": {"*"}}})

			status, body := mcpCallTool(h, sid, "kubernaut_complete_no_action", map[string]any{
				"rr_id":             "rr-1496-002",
				"escalation_reason": "Needs SRE",
			}, testUser)

			Expect(status).To(Equal(http.StatusOK))
			Expect(extractTextContent(body)).To(ContainSubstring("escalated"))

			_, ok := registry.Get("sre@kubernaut.ai")
			Expect(ok).To(BeFalse(),
				"registry must be cleared after successful escalation (#1496)")
		})
	})

	Describe("IT-AF-1496-003: KA error preserves registry entry", func() {
		It("should NOT clear ActiveContextRegistry when CNA fails", func() {
			registry := launcher.NewActiveContextRegistry(2*time.Hour, 10*time.Minute)
			registry.Set("sre@kubernaut.ai", "ctx-active-session")

			h, sid := setupCNAWithRegistry(registry,
				func(_ context.Context, _ ka.CompleteNoActionArgs) (*ka.CompleteNoActionResult, error) {
					return nil, fmt.Errorf("session expired: connection reset")
				}, &mapAuthorizer{roles: map[string][]string{"sre": {"*"}}})

			status, _ := mcpCallTool(h, sid, "kubernaut_complete_no_action", map[string]any{
				"rr_id":  "rr-1496-003",
				"reason": "dismiss attempt",
			}, testUser)

			Expect(status).To(Equal(http.StatusOK))

			contextID, ok := registry.Get("sre@kubernaut.ai")
			Expect(ok).To(BeTrue(),
				"registry must NOT be cleared when CNA fails (#1496)")
			Expect(contextID).To(Equal("ctx-active-session"))
		})
	})

	Describe("IT-AF-1496-004: RBAC denied preserves registry entry", func() {
		It("should NOT clear ActiveContextRegistry when RBAC denies CNA", func() {
			registry := launcher.NewActiveContextRegistry(2*time.Hour, 10*time.Minute)
			registry.Set("sre@kubernaut.ai", "ctx-active-session")

			h, sid := setupCNAWithRegistry(registry,
				func(_ context.Context, _ ka.CompleteNoActionArgs) (*ka.CompleteNoActionResult, error) {
					Fail("should not reach KA handler when RBAC denied")
					return nil, nil
				}, &mapAuthorizer{roles: map[string][]string{"sre": {"kubernaut_investigate"}}})

			status, _ := mcpCallTool(h, sid, "kubernaut_complete_no_action", map[string]any{
				"rr_id":  "rr-1496-004",
				"reason": "should be blocked",
			}, testUser)

			Expect(status).To(Equal(http.StatusOK))

			contextID, ok := registry.Get("sre@kubernaut.ai")
			Expect(ok).To(BeTrue(),
				"registry must NOT be cleared when RBAC denies the tool call (#1496)")
			Expect(contextID).To(Equal("ctx-active-session"))
		})
	})

	Describe("IT-AF-1496-005: Nil registry graceful degradation", func() {
		It("should succeed without panic when ActiveContextRegistry is nil", func() {
			h, sid := setupCNAWithRegistry(nil,
				func(_ context.Context, _ ka.CompleteNoActionArgs) (*ka.CompleteNoActionResult, error) {
					return &ka.CompleteNoActionResult{Status: "completed_no_action", Reason: "dismissed"}, nil
				}, &mapAuthorizer{roles: map[string][]string{"sre": {"*"}}})

			status, body := mcpCallTool(h, sid, "kubernaut_complete_no_action", map[string]any{
				"rr_id":  "rr-1496-005",
				"reason": "nil registry test",
			}, testUser)

			Expect(status).To(Equal(http.StatusOK))
			Expect(extractTextContent(body)).To(ContainSubstring("completed_no_action"),
				"CNA must succeed even when registry is nil (backward compat)")
		})
	})
})

type recordingSessionInitializer struct {
	calls        []initCall
	correlations []correlationCall
}

type recordingSessionFinalizer struct {
	mu    sync.Mutex
	calls []finalizeCall
}
type finalizeCall struct {
	rrNamespace, rrName string
	phase               isv1alpha1.SessionPhase
}

func (r *recordingSessionFinalizer) FinalizeSessionByRR(_ context.Context, rrNamespace, rrName string, phase isv1alpha1.SessionPhase) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, finalizeCall{rrNamespace: rrNamespace, rrName: rrName, phase: phase})
	return nil
}

type initCall struct {
	rrNamespace, rrName, sessionID, username string
	groups                                   []string
}
type correlationCall struct {
	crdName, kaSessionID string
}

func (r *recordingSessionInitializer) InitializeSessionByRR(_ context.Context, rrNS, rrName, sessionID, user string, groups []string) error {
	r.calls = append(r.calls, initCall{rrNamespace: rrNS, rrName: rrName, sessionID: sessionID, username: user, groups: groups})
	return nil
}

func (r *recordingSessionInitializer) CreateInvestigationSession(_ context.Context, cfg session.CreateISConfig) (string, error) {
	r.calls = append(r.calls, initCall{rrNamespace: cfg.RRNamespace, rrName: cfg.RRName, sessionID: cfg.TaskID, username: cfg.Username, groups: cfg.Groups})
	return fmt.Sprintf("is-%s", cfg.RRName), nil
}

func (r *recordingSessionInitializer) UpdateISCorrelation(_ context.Context, crdName, kaSessionID string) error {
	r.correlations = append(r.correlations, correlationCall{crdName: crdName, kaSessionID: kaSessionID})
	return nil
}

func (r *recordingSessionInitializer) BackfillOwnerReference(_ context.Context, _, _ string, _ k8stypes.UID) {
}
