package apifrontend_test

// followup_session_test.go proves the AF-managed terminal-remediation
// follow-up session class (#2884, BR-INTERACTIVE-012) through the
// production dispatch path with PRODUCTION dependencies only
// (CodeRabbit round-2 plan I7 — zero mocks): the real SAR gate
// (SubjectAccessReview against the envtest API server), the envtest K8s
// client for terminal-RR resolution, the production audit chain
// (StoreAdapter → BufferedStore → DataStorage), a configured LLM test
// endpoint for the answerer, and the shared production timeline adapter
// over the real DataStorage client. Cells: IT-AF-2884-020 (journey), 021
// (session-bound routing + dispose idempotency), 022 (fail-closed tool
// exclusion over the wire), 023 (reconstruction + persisted transcript
// payloads from the unified audit store alone — CC7.2). Wiring Manifest
// R1-R5, R7, R8 (docs/tests/2884/IMPLEMENTATION_PLAN.md).

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	aianalysisv1 "github.com/jordigilh/kubernaut/api/aianalysis/v1alpha1"
	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auditlifecycle"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ds"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/followup"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/handler"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/launcher"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/tools"
	sharedaudit "github.com/jordigilh/kubernaut/pkg/audit"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	sharedtls "github.com/jordigilh/kubernaut/pkg/shared/tls"
	"github.com/jordigilh/kubernaut/pkg/shared/types"
	"github.com/jordigilh/kubernaut/test/infrastructure"
)

// itFollowupRRID is the terminal RR created for the journey — unique per
// spec (the DS audit store persists across specs, so correlation-scoped
// assertions must not see earlier specs' events).
var itFollowupRRID string

// itFollowupAnswerText is the canned mock-LLM answer.
const itFollowupAnswerText = "The remediation completed; the crash loop was resolved."

// itFollowupUser holds the follow-up SAR grant through a Group binding.
var itFollowupUser = &auth.UserIdentity{
	Username: "followup-it@corp",
	Groups:   []string{"followup-sre"},
	Issuer:   "test",
}

// itFollowupLLM spins a configured LLM test endpoint answering every call
// with the canned follow-up answer (the production answerer adapter runs
// against it — zero test doubles in the follow-up path).
// itFollowupLLM starts the configured LLM test endpoint. It records the
// last request body so ITs can assert what the assembled prompt carried
// (round-4 R4-1b).
var itLastLLMRequest struct {
	mu   sync.Mutex
	body string
}

func itFollowupLLM() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		itLastLLMRequest.mu.Lock()
		itLastLLMRequest.body = string(body)
		itLastLLMRequest.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		resp := fmt.Sprintf(`{"candidates":[{"content":{"role":"model","parts":[{"text":%q}]},"finishReason":"STOP"}],"modelVersion":"mock-model"}`, itFollowupAnswerText)
		_, _ = io.WriteString(w, resp)
	}))
}

// itFollowupRootCause is the recorded investigation root cause the IT
// AIAnalysis fixture carries (round-4 R4-1: the context must include it).
const itFollowupRootCause = "memory pressure triggered an OOM kill of the api-server pod"

// itTerminalRRResolver adapts tools.ResolveTerminalRemediation to the
// handler.FollowupRRResolver seam (production resolver shape).
type itTerminalRRResolver struct {
	client    client.Client
	namespace string
}

func (r *itTerminalRRResolver) ResolveTerminalRR(ctx context.Context, rrID string) (string, error) {
	rec, err := tools.ResolveTerminalRemediation(ctx, r.client, r.namespace, rrID)
	if err != nil {
		return "", err
	}
	return rec.Phase, nil
}

var _ = Describe("IT-AF-2884: follow-up session class through the production dispatch path", func() {
	var (
		h        http.Handler
		dsClient ds.Client
		auditSt  sharedaudit.AuditStore
		rrNS     string
	)

	grantFollowupSAR := func() {
		role := &rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{Name: "kubernaut-followup-it"},
			Rules: []rbacv1.PolicyRule{{
				APIGroups:     []string{"kubernaut.ai"},
				Resources:     []string{"tools"},
				ResourceNames: []string{tools.FollowupQueryToolName},
				Verbs:         []string{"use"},
			}},
		}
		Expect(k8sClient.Create(context.Background(), role)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(context.Background(), role)).To(Succeed()) })

		binding := &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "kubernaut-followup-it"},
			RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: role.Name},
			Subjects:   []rbacv1.Subject{{Kind: "Group", APIGroup: "rbac.authorization.k8s.io", Name: "followup-sre"}},
		}
		Expect(k8sClient.Create(context.Background(), binding)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(context.Background(), binding)).To(Succeed()) })
	}

	createTerminalRR := func() {
		rrNS = defaultFixture
		completed := metav1.NewTime(time.Now().UTC().Add(-time.Minute))
		rr := &remediationv1.RemediationRequest{
			ObjectMeta: metav1.ObjectMeta{Namespace: rrNS, Name: itFollowupRRID},
			Spec: remediationv1.RemediationRequestSpec{
				TargetResource: remediationv1.ResourceIdentifier{Kind: "Deployment", Name: "api-server", Namespace: defaultFixture},
				// CRD validation (envtest applies the published schema):
				// these spec fields are required for every RR.
				SignalFingerprint: strings.Repeat("a", 64),
				SignalName:        "KubePodCrashLooping",
				Severity:          "warning",
				SignalType:        "alert",
				TargetType:        "kubernetes",
				FiringTime:        metav1.Now(),
				ReceivedTime:      metav1.Now(),
			},
		}
		Expect(k8sClient.Create(context.Background(), rr)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(context.Background(), rr)).To(Succeed()) })
		rr.Status.OverallPhase = remediationv1.RemediationPhase("Completed")
		rr.Status.CompletedAt = &completed
		// Round-4 R4-1: the RR references its recorded AIAnalysis, whose
		// RCAResult.RootCause must reach the follow-up context.
		rr.Status.PhaseProgress = &remediationv1.PhaseProgress{
			AIAnalysisRef: &corev1.ObjectReference{Namespace: rrNS, Name: "aia-" + itFollowupRRID},
		}
		Expect(k8sClient.Status().Update(context.Background(), rr)).To(Succeed())

		aia := &aianalysisv1.AIAnalysis{
			ObjectMeta: metav1.ObjectMeta{Namespace: rrNS, Name: "aia-" + itFollowupRRID},
			Spec: aianalysisv1.AIAnalysisSpec{
				RemediationRequestRef: corev1.ObjectReference{Name: itFollowupRRID, Namespace: rrNS},
				RemediationID:         itFollowupRRID,
				AnalysisRequest: aianalysisv1.AnalysisRequest{
					SignalContext: aianalysisv1.SignalContextInput{
						Fingerprint:      strings.Repeat("a", 64),
						Severity:         "warning",
						SignalName:       "KubePodCrashLooping",
						SignalMode:       "reactive",
						Environment:      "production",
						BusinessPriority: "P1",
						TargetResource: aianalysisv1.TargetResource{
							Kind: "Deployment", Name: "api-server", Namespace: rrNS,
						},
						EnrichmentResults: types.EnrichmentResults{},
					},
					AnalysisTypes: []aianalysisv1.AnalysisType{aianalysisv1.AnalysisTypeInvestigation},
				},
			},
		}
		Expect(k8sClient.Create(context.Background(), aia)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(context.Background(), aia)).To(Succeed()) })
		// CRD validation requires a supported phase enum value on status.
		aia.Status.Phase = "Completed"
		aia.Status.RCAResult = &aianalysisv1.RCAResult{RootCause: itFollowupRootCause}
		Expect(k8sClient.Status().Update(context.Background(), aia)).To(Succeed())
	}

	buildStack := func() {
		logger := logr.Discard()

		// Production audit chain: StoreAdapter over the BufferedStore over
		// the DataStorage OpenAPI client (I7: real persistence).
		transport, err := sharedtls.NewTLSTransport(infrastructure.BootstrapTLSCAFile("https://localhost:18096"))
		Expect(err).NotTo(HaveOccurred())
		bearer := &bearerTransport{token: serviceAccountToken, base: transport}
		auditClient, err := sharedaudit.NewOpenAPIClientAdapterWithTransport("https://localhost:18096", 5*time.Second, bearer)
		Expect(err).NotTo(HaveOccurred())
		auditSt, err = sharedaudit.NewBufferedStore(auditClient, sharedaudit.Config{
			BufferSize: 100, BatchSize: 10, FlushInterval: 50 * time.Millisecond, MaxRetries: 1,
		}, "apifrontend", logger)
		Expect(err).NotTo(HaveOccurred())
		emitter := audit.NewStoreAdapter(auditSt, logger)
		DeferCleanup(func() { Expect(emitter.Close(context.Background())).To(Succeed()) })

		// Production DS client: the shared timeline adapter and the
		// reconstruction read both run over it.
		dsClient, err = ds.NewOgenClient(ds.OgenClientConfig{
			BaseURL: "https://localhost:18096", Transport: bearer, Timeout: 5 * time.Second, Logger: logger,
		})
		Expect(err).NotTo(HaveOccurred())

		// Production answerer adapter over a configured LLM test endpoint.
		llm := itFollowupLLM()
		DeferCleanup(llm.Close)
		model, err := launcher.NewModelFromConfig(context.Background(), types.LLMConfig{
			Provider: types.LLMProviderGemini, Model: "mock-model", Endpoint: llm.URL, APIKey: "test-key",
		})
		Expect(err).NotTo(HaveOccurred())
		answerer := tools.NewLLMFollowupAnswerer(model)
		Expect(answerer).NotTo(BeNil())

		sar := auth.NewSARChecker(k8sClientset, time.Second, logger)

		h = nil
		h, err = handler.NewMCPHandler(handler.MCPConfig{
			ServerName:     "kubernaut-apifrontend",
			ServerVersion:  "v0.1.0-it",
			Enabled:        true,
			Auditor:        emitter,
			SessionTimeout: 30 * time.Minute,
			Bridge: &handler.MCPBridgeConfig{
				TypedClient:        nil,
				Namespace:          defaultFixture,
				Authorizer:         sar,
				Auditor:            emitter,
				Logger:             logger,
				ToolTimeout:        10 * time.Second,
				MaxConcurrentTools: 5,
				InteractiveEnabled: true,
			},
			Followup: &handler.FollowupConfig{
				Enabled:     true,
				LifetimeCap: 4 * time.Hour,
				Resolver:    &itTerminalRRResolver{client: k8sClient, namespace: defaultFixture},
				Authorizer:  sar,
				Auditor:     emitter,
				Logger:      logger,
				QueryDeps: tools.FollowupConfig{
					K8sClient: k8sClient,
					Namespace: defaultFixture,
					Timeline:  followup.NewCorrelationFollowupTimeline(dsClient),
					Answerer:  answerer,
					Auditor:   emitter,
				},
				ToolTimeout:        10 * time.Second,
				MaxConcurrentTools: 5,
			},
		})
		Expect(err).NotTo(HaveOccurred())
		// I8: every handler built here stops its reaper on cleanup.
		if stoppable, ok := h.(handler.StoppableFollowupReaper); ok {
			DeferCleanup(stoppable.StopFollowupReaper)
		}
	}

	BeforeEach(func() {
		itFollowupRRID = fmt.Sprintf("rr-it-followup-%d", time.Now().UnixNano()%100000000)
		grantFollowupSAR()
		createTerminalRR()
		buildStack()
	})

	initializeFollowup := func() string {
		body := map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "initialize",
			"params": map[string]any{
				"protocolVersion": "2025-03-26",
				"capabilities":    map[string]any{},
				"clientInfo":      map[string]any{"name": "kubernaut-console", "version": "1.0"},
				"_meta": map[string]any{
					"kubernaut_session_type":     "followup",
					"kubernaut_followup_context": map[string]any{"rr_id": itFollowupRRID},
				},
			},
		}
		data, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(data))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req = req.WithContext(auth.WithUserIdentity(req.Context(), itFollowupUser))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		Expect(rec.Code).To(Equal(http.StatusOK), "follow-up initialize: %s", rec.Body.String())
		sid := rec.Header().Get("Mcp-Session-Id")
		Expect(sid).NotTo(BeEmpty())
		return sid
	}

	postTool := func(sid string, payload map[string]any) *httptest.ResponseRecorder {
		data, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(data))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if sid != "" {
			req.Header.Set("Mcp-Session-Id", sid)
		}
		req = req.WithContext(auth.WithUserIdentity(req.Context(), itFollowupUser))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	deleteSession := func(sid string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodDelete, "/mcp", http.NoBody)
		req.Header.Set("Mcp-Session-Id", sid)
		req = req.WithContext(auth.WithUserIdentity(req.Context(), itFollowupUser))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	flushAudit := func() {
		Expect(auditSt.Flush(context.Background())).To(Succeed())
	}

	It("IT-AF-2884-020: initialize -> tools/list -> query -> dispose journey over the production stack (real SAR, real persistence)", func() {
		// SAR denial proves the gate runs against the real API server: an
		// ungranted principal cannot even initialize the follow-up class.
		noGrant := &auth.UserIdentity{Username: "nogrant@corp", Groups: []string{"nogroup"}}
		denialBody := map[string]any{
			"jsonrpc": "2.0", "id": 0, "method": "initialize",
			"params": map[string]any{
				"protocolVersion": "2025-03-26",
				"capabilities":    map[string]any{},
				"clientInfo":      map[string]any{"name": "c", "version": "1"},
				"_meta": map[string]any{
					"kubernaut_session_type":     "followup",
					"kubernaut_followup_context": map[string]any{"rr_id": itFollowupRRID},
				},
			},
		}
		denialData, _ := json.Marshal(denialBody)
		denialReq := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(denialData))
		denialReq.Header.Set("Content-Type", "application/json")
		denialReq.Header.Set("Accept", "application/json, text/event-stream")
		denialReq = denialReq.WithContext(auth.WithUserIdentity(denialReq.Context(), noGrant))
		denialRec := httptest.NewRecorder()
		h.ServeHTTP(denialRec, denialReq)
		Expect(denialRec.Code).To(Equal(http.StatusBadRequest))
		Expect(denialRec.Body.String()).To(ContainSubstring("not granted"))

		sid := initializeFollowup()
		flushAudit()
		Eventually(func() bool {
			events, err := dsClient.QueryCorrelationAuditEvents(context.Background(), ds.CorrelationAuditQuery{
				CorrelationID: itFollowupRRID, Limit: 200,
			})
			if err != nil {
				return false
			}
			for _, ev := range events.Events {
				if ev.EventType == "apifrontend.followup.session_started" {
					return true
				}
			}
			return false
		}, 10*time.Second, 200*time.Millisecond).Should(BeTrue(),
			"the started event must be persisted to the unified audit store")

		// The SAR-denial refusal (the fifth event type) is persisted too —
		// with the failure outcome classification. Round-4 AB1: the GATE
		// refusal correlates under the namespaced request-scoped id
		// (the denial body's JSON-RPC id is 0), never the unverified
		// caller-supplied rr_id.
		Eventually(func() bool {
			events, err := dsClient.QueryCorrelationAuditEvents(context.Background(), ds.CorrelationAuditQuery{
				CorrelationID: "followup_init:0", Limit: 200,
			})
			if err != nil {
				return false
			}
			for _, ev := range events.Events {
				if ev.EventType == "apifrontend.followup.out_of_scope_refused" &&
					ev.Outcome == "failure" {
					return true
				}
			}
			return false
		}, 10*time.Second, 200*time.Millisecond).Should(BeTrue(),
			"the SAR-denial initialize refusal must persist as a failure outcome under the request-scoped correlation (I2, round-4 AB1)")

		// tools/list exposes exactly the follow-up tool.
		listRec := postTool(sid, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list", "params": map[string]any{}})
		Expect(listRec.Code).To(Equal(http.StatusOK))
		Expect(listRec.Body.String()).To(ContainSubstring(tools.FollowupQueryToolName))
		Expect(listRec.Body.String()).NotTo(ContainSubstring("kubernaut_investigate"))

		// Query answered over the follow-up path by the configured LLM
		// endpoint through the production answerer.
		queryRec := postTool(sid, map[string]any{
			"jsonrpc": "2.0", "id": 3, "method": "tools/call",
			"params": map[string]any{
				"name":      tools.FollowupQueryToolName,
				"arguments": map[string]any{"rr_id": itFollowupRRID, "question": "what was the outcome?"},
			},
		})
		Expect(queryRec.Code).To(Equal(http.StatusOK))
		Expect(queryRec.Body.String()).To(ContainSubstring(itFollowupAnswerText))

		// Dispose over the production DELETE path.
		Expect(deleteSession(sid).Code).To(Equal(http.StatusNoContent))
	})

	It("IT-AF-2884-021: session-bound routing for POST/GET/DELETE; eager dispose is idempotent", func() {
		sid := initializeFollowup()

		// POST with the session id routes to the follow-up server (query works).
		queryRec := postTool(sid, map[string]any{
			"jsonrpc": "2.0", "id": 2, "method": "tools/call",
			"params": map[string]any{
				"name":      tools.FollowupQueryToolName,
				"arguments": map[string]any{"rr_id": itFollowupRRID, "question": "outcome?"},
			},
		})
		Expect(queryRec.Code).To(Equal(http.StatusOK))

		// GET requires a valid session id (SDK behavior inherited unchanged).
		getReq := httptest.NewRequest(http.MethodGet, "/mcp", http.NoBody)
		getRec := httptest.NewRecorder()
		h.ServeHTTP(getRec, getReq)
		Expect(getRec.Code).To(Equal(http.StatusBadRequest))

		// Double dispose: first 204, repeat 404, and the disposed event is
		// persisted exactly once.
		Expect(deleteSession(sid).Code).To(Equal(http.StatusNoContent))
		Expect(deleteSession(sid).Code).To(Equal(http.StatusNotFound))
		flushAudit()
		Eventually(func() int {
			events, err := dsClient.QueryCorrelationAuditEvents(context.Background(), ds.CorrelationAuditQuery{
				CorrelationID: itFollowupRRID, Limit: 200,
			})
			Expect(err).NotTo(HaveOccurred())
			count := 0
			for _, ev := range events.Events {
				if ev.EventType == "apifrontend.followup.session_disposed" {
					count++
				}
			}
			return count
		}, 10*time.Second, 200*time.Millisecond).Should(Equal(1), "no dispose-audit spam on repeated DELETE")
	})

	It("IT-AF-2884-022: an excluded tool call over the wire fails as unknown tool (fail-closed)", func() {
		sid := initializeFollowup()
		rec := postTool(sid, map[string]any{
			"jsonrpc": "2.0", "id": 2, "method": "tools/call",
			"params": map[string]any{"name": "kubernaut_investigate", "arguments": map[string]any{"rr_id": itFollowupRRID}},
		})
		Expect(rec.Code).To(Equal(http.StatusOK), "JSON-RPC error arrives in a 200 envelope")
		Expect(rec.Body.String()).To(ContainSubstring("unknown tool"))
		Expect(strings.Contains(rec.Body.String(), "investigation_started")).To(BeFalse(),
			"AC-6: the excluded tool must not execute")
	})

	It("IT-AF-2884-023 [CC7.2]: follow-up Q&A reconstructs from the unified audit store alone (persisted transcript payloads)", func() {
		sid := initializeFollowup()
		queryRec := postTool(sid, map[string]any{
			"jsonrpc": "2.0", "id": 2, "method": "tools/call",
			"params": map[string]any{
				"name":      tools.FollowupQueryToolName,
				"arguments": map[string]any{"rr_id": itFollowupRRID, "question": "what happened?"},
			},
		})
		Expect(queryRec.Code).To(Equal(http.StatusOK))

		// Round-4 R4-1b: the assembled prompt carried the recorded
		// investigation summary (AIAnalysis RCAResult.RootCause) — the
		// production resolver followed the RR's AIAnalysisRef.
		itLastLLMRequest.mu.Lock()
		capturedPrompt := itLastLLMRequest.body
		itLastLLMRequest.mu.Unlock()
		Expect(capturedPrompt).To(ContainSubstring("Recorded investigation summary"),
			"the context prompt must carry the investigation summary section")
		Expect(capturedPrompt).To(ContainSubstring(itFollowupRootCause),
			"the recorded root cause must reach the model (round-4 R4-1)")

		// Round-4 AB1: a mismatched rr_id query is refused under the
		// session's VERIFIED correlation, with the requested id in the
		// typed payload.
		mismatchRec := postTool(sid, map[string]any{
			"jsonrpc": "2.0", "id": 3, "method": "tools/call",
			"params": map[string]any{
				"name":      tools.FollowupQueryToolName,
				"arguments": map[string]any{"rr_id": "rr-foreign-it-9", "question": "what happened?"},
			},
		})
		Expect(mismatchRec.Code).To(Equal(http.StatusOK)) // typed tool result carrying the refusal
		Expect(mismatchRec.Body.String()).To(ContainSubstring("does not match"))

		deleteSession(sid)
		flushAudit()

		// The real #2749 service reads the same store the follow-up events
		// were persisted to; the transcript must reconstruct from it alone.
		svc, err := auditlifecycle.NewService(auditlifecycle.Dependencies{
			Source:     dsClient,
			Authorizer: allowAllLifecycle{},
			Auditor:    nil,
			Logger:     logr.Discard(),
		})
		Expect(err).NotTo(HaveOccurred())

		var page auditlifecycle.Page
		Eventually(func(g Gomega) {
			p, readErr := svc.Read(context.Background(), itFollowupUser.Username, itFollowupUser.Groups,
				auditlifecycle.Query{CorrelationID: itFollowupRRID, Limit: 100})
			g.Expect(readErr).NotTo(HaveOccurred())
			page = p
			typesSeen := map[string]bool{}
			for _, ev := range page.Events {
				typesSeen[ev.Type] = true
			}
			g.Expect(typesSeen["apifrontend.followup.session_started"]).To(BeTrue(), "started event must reconstruct from the audit read")
			g.Expect(typesSeen["apifrontend.followup.query_received"]).To(BeTrue(), "question event must reconstruct")
			g.Expect(typesSeen["apifrontend.followup.answer_delivered"]).To(BeTrue(), "answer event must reconstruct")
			g.Expect(typesSeen["apifrontend.followup.session_disposed"]).To(BeTrue(), "dispose event must reconstruct")
		}, 15*time.Second, 300*time.Millisecond).Should(Succeed())

		// A1/I7: the persisted typed payloads carry the transcript fields
		// (question, answer, context_as_of, mcp_session_id) — an authorized
		// projection can recover the exchange, not just the event names.
		// Read via the raw ogen client: only it exposes the event_data
		// union (ds.CorrelationAuditEvent is the redacted projection).
		ogenTLS, err := sharedtls.NewTLSTransport(infrastructure.BootstrapTLSCAFile("https://localhost:18096"))
		Expect(err).NotTo(HaveOccurred())
		ogenQuery, err := ogenclient.NewClient("https://localhost:18096", ogenclient.WithClient(&http.Client{
			Transport: &bearerTransport{token: serviceAccountToken, base: ogenTLS},
			Timeout:   5 * time.Second,
		}))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			response, qErr := ogenQuery.QueryAuditEvents(context.Background(), ogenclient.QueryAuditEventsParams{
				CorrelationID: ogenclient.NewOptString(itFollowupRRID),
				EventType:     ogenclient.NewOptString("apifrontend.followup.answer_delivered"),
			})
			g.Expect(qErr).NotTo(HaveOccurred())
			g.Expect(response.Data).To(HaveLen(1))
			payload, ok := response.Data[0].EventData.GetApifrontendFollowupAnswerDeliveredPayload()
			g.Expect(ok).To(BeTrue())
			g.Expect(payload.Answer).To(ContainSubstring(itFollowupAnswerText),
				"the sanitized answer text persists in the typed payload")
			g.Expect(payload.Question.Value).To(ContainSubstring("what happened"),
				"the sanitized question text persists")
			g.Expect(payload.ContextAsOf).NotTo(BeEmpty(),
				"the as-of-terminal timestamp persists (BR-INTERACTIVE-012 SC4)")
			g.Expect(payload.McpSessionID.Value).To(Equal(sid),
				"A1: the record is session-linked")
			g.Expect(response.Data[0].ActorID.Value).To(Equal(itFollowupUser.Username),
				"AU-3: actor attribution persists")
		}, 15*time.Second, 300*time.Millisecond).Should(Succeed())

		// Round-4 AB1: the persisted mismatch refusal carries the verified
		// correlation target and the requested id (queryable denial record).
		Eventually(func(g Gomega) {
			response, qErr := ogenQuery.QueryAuditEvents(context.Background(), ogenclient.QueryAuditEventsParams{
				CorrelationID: ogenclient.NewOptString(itFollowupRRID),
				EventType:     ogenclient.NewOptString("apifrontend.followup.out_of_scope_refused"),
			})
			g.Expect(qErr).NotTo(HaveOccurred())
			found := false
			for _, row := range response.Data {
				payload, ok := row.EventData.GetApifrontendFollowupOutOfScopeRefusedPayload()
				if !ok {
					continue
				}
				if payload.Reason == "rr_id_mismatch" {
					found = true
					g.Expect(payload.RrID).To(Equal(itFollowupRRID),
						"the typed payload's rr_id is the verified session target")
					g.Expect(payload.RequestedRrID.Value).To(Equal("rr-foreign-it-9"),
						"the requested id rides in the payload for forensic joins")
					g.Expect(payload.McpSessionID.Value).To(Equal(sid),
						"the refusal is session-linked (R4-6)")
				}
			}
			g.Expect(found).To(BeTrue(), "the mismatch refusal must persist (AB1)")
		}, 15*time.Second, 300*time.Millisecond).Should(Succeed())
	})
})

// allowAllLifecycle authorizes the reconstruction read (the IT focuses on
// the reconstruction, not the SAR gate, which IT-020 proves for real).
type allowAllLifecycle struct{}

func (allowAllLifecycle) Check(context.Context, string, []string, string) (bool, error) {
	return true, nil
}
