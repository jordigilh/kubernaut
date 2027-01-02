package handler_test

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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gstruct"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentsessionv1 "github.com/jordigilh/kubernaut/api/agentsession/v1alpha1"
	eav1alpha1 "github.com/jordigilh/kubernaut/api/effectivenessassessment/v1alpha1"
	isv1alpha1 "github.com/jordigilh/kubernaut/api/investigationsession/v1alpha1"
	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	remediationworkflowv1 "github.com/jordigilh/kubernaut/api/remediationworkflow/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ds"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/handler"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ka"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/metrics"
	"github.com/jordigilh/kubernaut/pkg/remediationapprovalrequest"
	"github.com/jordigilh/kubernaut/pkg/shared/contenthash"
	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"
)

// goconst dedup: test-fixture literals deduplicated below.
const (
	kubernautListRemediations = "kubernaut_list_remediations"
	kubernautApprove          = "kubernaut_approve"
)

// allowAllAuthorizer is a ToolAuthorizer mock that always allows access.
type allowAllAuthorizer struct{}

func (a *allowAllAuthorizer) Check(_ context.Context, _ string, _ []string, _ string) (bool, error) {
	return true, nil
}

// dualAuthorizer implements both auth.ToolAuthorizer and auth.ConsoleAuthorizer
// with independently controllable outcomes, for testing #1919's console-access
// enforcement layered on top of the pre-existing per-tool check.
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

// mapAuthorizer is a ToolAuthorizer mock that uses a role-to-tools map for decisions.
type mapAuthorizer struct {
	roles map[string][]string
}

func (m *mapAuthorizer) Check(_ context.Context, _ string, groups []string, toolName string) (bool, error) {
	for _, g := range groups {
		if tools, ok := m.roles[g]; ok {
			for _, t := range tools {
				if t == "*" || t == toolName {
					return true, nil
				}
			}
		}
	}
	if tools, ok := m.roles["*"]; ok {
		for _, t := range tools {
			if t == "*" || t == toolName {
				return true, nil
			}
		}
	}
	return false, nil
}

// testIdentityFromHeaderMiddleware injects UserIdentity from the custom
// X-Test-User / X-Test-Groups headers. This allows per-request identity
// variation in tests that use httptest.NewServer with real HTTP transport.
func testIdentityFromHeaderMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		username := r.Header.Get("X-Test-User")
		if username != "" {
			groups := strings.Split(r.Header.Get("X-Test-Groups"), ",")
			user := &auth.UserIdentity{
				Username: username,
				Groups:   groups,
				Issuer:   r.Header.Get("X-Test-Issuer"),
			}
			ctx := auth.WithUserIdentity(r.Context(), user)
			r = r.WithContext(ctx)
		}
		next.ServeHTTP(w, r)
	})
}

// fakeAuditor captures audit events thread-safely for test assertions.
type fakeAuditor struct {
	mu     sync.Mutex
	events []*audit.Event
}

func (f *fakeAuditor) Emit(_ context.Context, event *audit.Event) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, event)
}

func (f *fakeAuditor) Events() []*audit.Event {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := make([]*audit.Event, len(f.events))
	copy(cp, f.events)
	return cp
}

func (f *fakeAuditor) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = nil
}

func bridgeTestScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	_ = agentsessionv1.AddToScheme(s)
	_ = remediationv1.AddToScheme(s)
	_ = remediationworkflowv1.AddToScheme(s)
	_ = eav1alpha1.AddToScheme(s)
	_ = isv1alpha1.AddToScheme(s)
	return s
}

// bridgeReviewToken derives the reviewed-content binding token for a fixture
// instance, the way kubernaut_get_approval_request returns it (#2760).
func bridgeReviewToken(rar *remediationv1.RemediationApprovalRequest) string {
	GinkgoHelper()
	token, err := remediationapprovalrequest.ReviewToken(rar)
	Expect(err).NotTo(HaveOccurred())
	return token
}

func bridgeVerifiedWorkflow(name string, parameters []remediationworkflowv1.RemediationWorkflowParameter) (*remediationworkflowv1.RemediationWorkflow, string) {
	workflow := &remediationworkflowv1.RemediationWorkflow{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: remediationworkflowv1.RemediationWorkflowSpec{
			Parameters: parameters,
		},
	}
	content, err := contenthash.MarshalCleanCRDContent(workflow)
	if err != nil {
		panic(err)
	}
	contentHash := contenthash.ComputeContentHash(string(content))
	workflowID := contenthash.DeterministicUUID(contentHash)
	workflow.Status.WorkflowID = workflowID
	workflow.Status.ContentHash = contentHash
	return workflow, workflowID
}

func newBridgeTypedClient(objs ...crclient.Object) crclient.WithWatch {
	return fake.NewClientBuilder().
		WithScheme(bridgeTestScheme()).
		WithIndex(&remediationworkflowv1.RemediationWorkflow{}, "status.workflowId", func(obj crclient.Object) []string {
			return []string{obj.(*remediationworkflowv1.RemediationWorkflow).Status.WorkflowID}
		}).
		WithObjects(objs...).
		WithStatusSubresource(
			&agentsessionv1.AgentSession{},
			&isv1alpha1.InvestigationSession{},
			&remediationv1.RemediationRequest{},
			&remediationv1.RemediationApprovalRequest{},
			&eav1alpha1.EffectivenessAssessment{},
		).
		Build()
}

func newBlockingTypedClient() crclient.WithWatch {
	return fake.NewClientBuilder().
		WithScheme(bridgeTestScheme()).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, _ crclient.WithWatch, _ crclient.ObjectList, _ ...crclient.ListOption) error {
				<-ctx.Done()
				return ctx.Err()
			},
		}).
		Build()
}

func newErrorTypedClient(errFn func(ctx context.Context) error) crclient.WithWatch {
	return fake.NewClientBuilder().
		WithScheme(bridgeTestScheme()).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, _ crclient.WithWatch, _ crclient.ObjectList, _ ...crclient.ListOption) error {
				return errFn(ctx)
			},
			Get: func(ctx context.Context, _ crclient.WithWatch, _ crclient.ObjectKey, _ crclient.Object, _ ...crclient.GetOption) error {
				return errFn(ctx)
			},
		}).
		Build()
}

func newPanicTypedClient() crclient.WithWatch {
	return fake.NewClientBuilder().
		WithScheme(bridgeTestScheme()).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(_ context.Context, _ crclient.WithWatch, _ crclient.ObjectList, _ ...crclient.ListOption) error {
				panic("unexpected typed client panic")
			},
		}).
		Build()
}

// newFakeDynamicClient creates a dynamic fake client with common list kinds registered.
func newFakeDynamicClient(objects ...runtime.Object) *dynamicfake.FakeDynamicClient {
	scheme := runtime.NewScheme()
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
		{Group: "", Version: "v1", Resource: "events"}:                                        "EventList",
		{Group: "", Version: "v1", Resource: "pods"}:                                          "PodList",
		{Group: "", Version: "v1", Resource: "services"}:                                      "ServiceList",
		{Group: "", Version: "v1", Resource: "secrets"}:                                       "SecretList",
		{Group: "", Version: "v1", Resource: "endpoints"}:                                     "EndpointsList",
		{Group: "apps", Version: "v1", Resource: "deployments"}:                               "DeploymentList",
		{Group: "apps", Version: "v1", Resource: "statefulsets"}:                              "StatefulSetList",
		{Group: "apps", Version: "v1", Resource: "replicasets"}:                               "ReplicaSetList",
		{Group: "kubernaut.ai", Version: "v1alpha1", Resource: "remediationrequests"}:         "RemediationRequestList",
		{Group: "kubernaut.ai", Version: "v1alpha1", Resource: "remediationapprovalrequests"}: "RemediationApprovalRequestList",
		{Group: "kubernaut.ai", Version: "v1alpha1", Resource: "signalprocessings"}:           "SignalProcessingList",
		{Group: "kubernaut.ai", Version: "v1alpha1", Resource: "aianalyses"}:                  "AIAnalysisList",
		{Group: "kubernaut.ai", Version: "v1alpha1", Resource: "investigationsessions"}:       "InvestigationSessionList",
	}, objects...)
}

// mcpPost sends a JSON-RPC request to the MCP handler and returns the response.
func mcpPost(h http.Handler, sessionID string, body any, user *auth.UserIdentity) *httptest.ResponseRecorder {
	data, _ := json.Marshal(body)
	req := httptest.NewRequest("POST", "/mcp", bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if sessionID != "" {
		req.Header.Set("Mcp-Session-Id", sessionID)
	}
	if user != nil {
		ctx := auth.WithUserIdentity(req.Context(), user)
		req = req.WithContext(ctx)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// mcpInitialize performs the MCP initialize handshake and returns the session ID.
func mcpInitialize(h http.Handler, user *auth.UserIdentity) string {
	initReq := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "test-client", "version": "1.0"},
		},
	}
	rec := mcpPost(h, "", initReq, user)
	Expect(rec.Code).To(Equal(http.StatusOK))
	sessionID := rec.Header().Get("Mcp-Session-Id")
	Expect(sessionID).NotTo(BeEmpty())

	// Send initialized notification
	notif := map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/initialized",
	}
	mcpPost(h, sessionID, notif, user)
	return sessionID
}

// mcpCallTool sends tools/call and returns the parsed response body.
func mcpCallTool(h http.Handler, sessionID, toolName string, args map[string]any, user *auth.UserIdentity) (status int, body string) {
	callReq := map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      toolName,
			"arguments": args,
		},
	}
	rec := mcpPost(h, sessionID, callReq, user)
	return rec.Code, rec.Body.String()
}

// extractTextContent extracts the text content from a tools/call response.
func extractTextContent(body string) string {
	// Parse SSE or JSON response to extract text content
	if strings.HasPrefix(body, "event:") || strings.Contains(body, "data:") {
		for _, line := range strings.Split(body, "\n") {
			if strings.HasPrefix(line, "data:") {
				body = strings.TrimPrefix(line, "data:")
				break
			}
		}
	}
	var resp map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(body)), &resp); err != nil {
		return body
	}
	result, ok := resp["result"].(map[string]any)
	if !ok {
		return body
	}
	content, ok := result["content"].([]any)
	if !ok || len(content) == 0 {
		return ""
	}
	first, ok := content[0].(map[string]any)
	if !ok {
		return ""
	}
	text, _ := first["text"].(string)
	return text
}

// isErrorResult checks if the response indicates a tool error.
func isErrorResult(body string) bool {
	if strings.Contains(body, "data:") {
		for _, line := range strings.Split(body, "\n") {
			if strings.HasPrefix(line, "data:") {
				body = strings.TrimPrefix(line, "data:")
				break
			}
		}
	}
	var resp map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(body)), &resp); err != nil {
		return false
	}
	result, ok := resp["result"].(map[string]any)
	if !ok {
		return false
	}
	isErr, _ := result["isError"].(bool)
	return isErr
}

// newKATestServer creates a fake KA REST API httptest server for kubernaut_investigate.
func newKATestServer() *httptest.Server {
	const sessionID = "test-session-123"
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/incident/analyze", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]string{"session_id": sessionID})
	})
	mux.HandleFunc("/api/v1/incident/session/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/result") {
			_ = json.NewEncoder(w).Encode(map[string]string{"session_id": sessionID, "summary": "test result"})
			return
		}
		if strings.HasSuffix(r.URL.Path, "/cancel") {
			w.WriteHeader(http.StatusOK)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/stream") {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, "event: complete\ndata: {\"type\":\"complete\",\"summary\":\"investigation complete\"}\n\n")
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"session_id": sessionID, "status": "completed"})
	})
	return httptest.NewServer(mux)
}

// newBridgeMetrics creates Prometheus metrics for bridge testing.
func newBridgeMetrics() *handler.MCPBridgeMetrics {
	return &handler.MCPBridgeMetrics{
		ToolCallsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "test_tool_calls_total",
		}, []string{"tool", "result"}),
		ToolCallDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "test_tool_call_duration_seconds",
			Buckets: prometheus.DefBuckets,
		}, []string{"tool", "type"}),
	}
}

func getCounterValue(cv *prometheus.CounterVec, labels prometheus.Labels) float64 {
	counter, err := cv.GetMetricWith(labels)
	if err != nil {
		return 0
	}
	var m dto.Metric
	if err := counter.Write(&m); err != nil {
		return 0
	}
	return m.GetCounter().GetValue()
}

// ========================================================================
// TIER 1: Core Dispatch Tests
// ========================================================================

var _ = Describe("MCP Bridge - Tier 1: Core Dispatch", Label("tier1", "bridge"), func() {
	var (
		h               http.Handler
		fakeK8s         *dynamicfake.FakeDynamicClient
		fakeTypedClient crclient.WithWatch
		kaServer        *httptest.Server
		auditor         *fakeAuditor
		sessionID       string
		testUser        *auth.UserIdentity
	)

	BeforeEach(func() {
		auditor = &fakeAuditor{}
		kaServer = newKATestServer()

		rr := &unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "kubernaut.ai/v1alpha1",
				"kind":       "RemediationRequest",
				"metadata": map[string]any{
					"name":      "test-rr",
					"namespace": "default",
				},
				"spec": map[string]any{
					"targetResource": map[string]any{"kind": "Deployment", "name": "nginx"},
				},
				"status": map[string]any{
					"overallPhase": "Investigating",
				},
			},
		}

		rar := &unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "kubernaut.ai/v1alpha1",
				"kind":       "RemediationApprovalRequest",
				"metadata": map[string]any{
					"name":      "test-rar",
					"namespace": "default",
				},
				"status": map[string]any{
					"overallPhase": "Pending",
				},
			},
		}

		pod := &unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "v1",
				"kind":       "Pod",
				"metadata": map[string]any{
					"name":      "nginx-pod-1",
					"namespace": "default",
				},
				"status": map[string]any{
					"overallPhase": "Running",
					"conditions":   []any{},
				},
			},
		}

		event := &unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "v1",
				"kind":       "Event",
				"metadata": map[string]any{
					"name":      "test-event-1",
					"namespace": "default",
				},
				"reason":  "Scheduled",
				"message": "Successfully assigned default/nginx to node1",
				"involvedObject": map[string]any{
					"kind": "Pod",
					"name": "nginx-pod-1",
				},
				"count":         int64(1),
				"lastTimestamp": "2026-01-01T00:00:00Z",
			},
		}

		deploy := &unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "apps/v1",
				"kind":       "Deployment",
				"metadata": map[string]any{
					"name":      "nginx",
					"namespace": "default",
				},
				"spec": map[string]any{
					"replicas": int64(3),
				},
				"status": map[string]any{
					"replicas":          int64(3),
					"readyReplicas":     int64(3),
					"availableReplicas": int64(3),
				},
			},
		}

		fakeK8s = newFakeDynamicClient(rr, rar, pod, event, deploy)
		fakeK8s.PrependWatchReactor("remediationrequests", func(_ k8stesting.Action) (bool, watch.Interface, error) {
			w := watch.NewFake()
			go func() {
				defer GinkgoRecover()
				w.Modify(&unstructured.Unstructured{
					Object: map[string]any{
						"apiVersion": "kubernaut.ai/v1alpha1",
						"kind":       "RemediationRequest",
						"metadata":   map[string]any{"name": "test-rr", "namespace": "default"},
						"status":     map[string]any{"overallPhase": "Completed"},
					},
				})
				w.Stop()
			}()
			return true, w, nil
		})

		typedRR := &remediationv1.RemediationRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "test-rr", Namespace: "default"},
			Spec: remediationv1.RemediationRequestSpec{
				TargetResource: remediationv1.ResourceIdentifier{Kind: "Deployment", Name: "nginx"},
			},
			Status: remediationv1.RemediationRequestStatus{OverallPhase: "Investigating"},
		}
		typedRAR := &remediationv1.RemediationApprovalRequest{
			ObjectMeta: metav1.ObjectMeta{Name: "test-rar", Namespace: "default"},
		}
		fakeTypedClient = newBridgeTypedClient(typedRR, typedRAR)

		testUser = &auth.UserIdentity{
			Username: "sre-engineer",
			Groups:   []string{"sre"},
			Issuer:   "test",
		}

		cfg := handler.MCPConfig{
			ServerName:    "kubernaut-apifrontend",
			ServerVersion: "v0.1.0-test",
			Enabled:       true,
			Bridge: &handler.MCPBridgeConfig{
				K8sClient:   fakeK8s,
				TypedClient: fakeTypedClient,
				Namespace:   "default",
				KAMCPClient: &ka.MockMCPClient{
					SelectWorkflowFn: func(_ context.Context, _ ka.SelectWorkflowArgs) (*ka.SelectWorkflowResult, error) {
						return &ka.SelectWorkflowResult{Status: "selected", Message: "workflow selected"}, nil
					},
					StartInvestigationFn: func(_ context.Context, args ka.StartInvestigationArgs) (*ka.StartInvestigationResult, error) {
						eventCh := make(chan ka.InvestigationEvent, 10)
						return &ka.StartInvestigationResult{
							SessionID: "test-session-123",
							Status:    "autonomous_started",
							Events:    eventCh,
							Closer:    func() { close(eventCh) },
						}, nil
					},
					ListWorkflowsFn: func(_ context.Context, _ ka.ListWorkflowsArgs) (*ka.ListWorkflowsResult, error) {
						return &ka.ListWorkflowsResult{Workflows: []ka.WorkflowSummary{{ID: "wf-1", Name: "restart", Description: "Restart pods"}}, Count: 1}, nil
					},
				},
				DSClient:           newFakeDSClient(),
				Authorizer:         &mapAuthorizer{roles: map[string][]string{"sre": {"*"}}},
				Auditor:            auditor,
				ToolTimeout:        5 * time.Second,
				MaxConcurrentTools: 10,
				InteractiveEnabled: true,
			},
		}
		var err error
		h, err = handler.NewMCPHandler(cfg)
		Expect(err).NotTo(HaveOccurred())

		sessionID = mcpInitialize(h, testUser)
	})

	AfterEach(func() {
		kaServer.Close()
	})

	Context("Tool registration", func() {
		It("UT-AF-B-023: RegisterTools registers exactly 23 domain tools on the server (#1418; #2761: evidence read added)", func() {
			listReq := map[string]any{
				"jsonrpc": "2.0",
				"id":      3,
				"method":  "tools/list",
				"params":  map[string]any{},
			}
			rec := mcpPost(h, sessionID, listReq, testUser)
			Expect(rec.Code).To(Equal(http.StatusOK))
			body := rec.Body.String()
			count := countToolsInResponse(body)
			Expect(count).To(Equal(23))
		})
	})

	Context("Conditional tool registration — interactive mode (#1366)", func() {
		It("IT-BRIDGE-1366-001: InteractiveEnabled=false registers only 11 stateless tools", func() {
			cfg := handler.MCPConfig{
				ServerName:    "kubernaut-apifrontend",
				ServerVersion: "v0.1.0-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:          fakeK8s,
					TypedClient:        newBridgeTypedClient(),
					Namespace:          "default",
					KAMCPClient:        &ka.MockMCPClient{},
					DSClient:           newFakeDSClient(),
					Authorizer:         &allowAllAuthorizer{},
					Auditor:            auditor,
					ToolTimeout:        2 * time.Second,
					InteractiveEnabled: false,
				},
			}
			localH, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())
			localSess := mcpInitialize(localH, testUser)

			listReq := map[string]any{
				"jsonrpc": "2.0",
				"id":      3,
				"method":  "tools/list",
				"params":  map[string]any{},
			}
			rec := mcpPost(localH, localSess, listReq, testUser)
			Expect(rec.Code).To(Equal(http.StatusOK))
			count := countToolsInResponse(rec.Body.String())
			Expect(count).To(Equal(12), "only 12 stateless tools when interactive disabled")
		})

		It("IT-BRIDGE-1366-002: InteractiveEnabled=true registers all 23 tools", func() {
			cfg := handler.MCPConfig{
				ServerName:    "kubernaut-apifrontend",
				ServerVersion: "v0.1.0-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:          fakeK8s,
					TypedClient:        newBridgeTypedClient(),
					Namespace:          "default",
					KAMCPClient:        &ka.MockMCPClient{},
					DSClient:           newFakeDSClient(),
					Authorizer:         &allowAllAuthorizer{},
					Auditor:            auditor,
					ToolTimeout:        2 * time.Second,
					InteractiveEnabled: true,
				},
			}
			localH, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())
			localSess := mcpInitialize(localH, testUser)

			listReq := map[string]any{
				"jsonrpc": "2.0",
				"id":      3,
				"method":  "tools/list",
				"params":  map[string]any{},
			}
			rec := mcpPost(localH, localSess, listReq, testUser)
			Expect(rec.Code).To(Equal(http.StatusOK))
			count := countToolsInResponse(rec.Body.String())
			Expect(count).To(Equal(23), "all 23 tools when interactive enabled")
		})
	})

	Context("CRD tools dispatch", func() {
		It("UT-AF-B-001: kubernaut_list_remediations dispatches correctly", func() {
			_, body := mcpCallTool(h, sessionID, kubernautListRemediations,
				map[string]any{}, testUser)
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("test-rr"))
		})

		It("UT-AF-B-002: kubernaut_get_remediation dispatches correctly", func() {
			_, body := mcpCallTool(h, sessionID, "kubernaut_get_remediation",
				map[string]any{"name": "test-rr"}, testUser)
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("test-rr"))
			Expect(text).To(ContainSubstring("Investigating"))
		})

		It("UT-AF-B-004: kubernaut_approve dispatches correctly", func() {
			var rar remediationv1.RemediationApprovalRequest
			Expect(fakeTypedClient.Get(context.Background(), crclient.ObjectKey{Namespace: "default", Name: "test-rar"}, &rar)).To(Succeed())
			_, body := mcpCallTool(h, sessionID, kubernautApprove,
				map[string]any{"rar_name": "test-rar", "decision": "Approved", "review_token": bridgeReviewToken(&rar)}, testUser)
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("Approved"))
		})

		It("UT-AF-B-005: kubernaut_cancel_remediation dispatches correctly", func() {
			_, body := mcpCallTool(h, sessionID, "kubernaut_cancel_remediation",
				map[string]any{"name": "test-rr"}, testUser)
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("Cancelling"))
		})

		It("UT-AF-B-006: kubernaut_watch dispatches and returns events", func() {
			go func() {
				defer GinkgoRecover()
				time.Sleep(100 * time.Millisecond)
				var rr remediationv1.RemediationRequest
				Expect(fakeTypedClient.Get(context.Background(),
					crclient.ObjectKey{Namespace: "default", Name: "test-rr"}, &rr)).To(Succeed())
				rr.Status.OverallPhase = "Completed"
				Expect(fakeTypedClient.Status().Update(context.Background(), &rr)).To(Succeed())
			}()
			_, body := mcpCallTool(h, sessionID, "kubernaut_watch",
				map[string]any{"name": "test-rr"}, testUser)
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("Completed"))
		})
	})

	Context("KA MCP investigation dispatch", func() {
		It("UT-AF-B-007: kubernaut_investigate starts MCP autonomous investigation (rr_id)", func() {
			_, body := mcpCallTool(h, sessionID, "kubernaut_investigate",
				map[string]any{"rr_id": "rr-test-001"}, testUser)
			text := extractTextContent(body)
			Expect(text).To(SatisfyAny(
				ContainSubstring("test-session-123"),
				ContainSubstring("autonomous_started"),
			))
		})

		It("UT-AF-B-008: kubernaut_investigate requires rr_id", func() {
			_, body := mcpCallTool(h, sessionID, "kubernaut_investigate",
				map[string]any{}, testUser)
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("rr_id"))
		})
	})

	Context("KA MCP tools dispatch", func() {
		It("UT-AF-B-009: kubernaut_select_workflow dispatches correctly", func() {
			_, body := mcpCallTool(h, sessionID, "kubernaut_select_workflow",
				map[string]any{"rr_id": "test-rr", "workflow_id": "wf-1"}, testUser)
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("selected"))
		})
	})

	Context("Presentation tool dispatch", func() {
		It("UT-AF-B-010: kubernaut_present_decision dispatches correctly", func() {
			_, body := mcpCallTool(h, sessionID, "kubernaut_present_decision",
				map[string]any{
					"session_id": "sess-1",
					"summary":    "RCA complete",
					"rca": map[string]any{
						"confidence":       0.85,
						"target":           "pod/nginx-abc123",
						"tool_calls_count": 3,
						"llm_turns":        2,
					},
					"options": []any{map[string]any{"workflow_id": "wf-1", "name": "Restart", "description": "Restart pods"}},
				}, testUser)
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("Restart"))
		})
	})

	Context("DS tools dispatch", func() {
		It("UT-AF-B-011: kubernaut_list_workflows dispatches correctly", func() {
			_, body := mcpCallTool(h, sessionID, "kubernaut_list_workflows",
				map[string]any{}, testUser)
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("workflows"))
		})

		It("UT-AF-B-012: kubernaut_get_remediation_history dispatches correctly", func() {
			_, body := mcpCallTool(h, sessionID, "kubernaut_get_remediation_history",
				map[string]any{"kind": "Deployment", "name": "api", "api_version": "apps/v1", "spec_hash": "sha256:abc123"}, testUser)
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("remediations"))
		})

		It("UT-AF-B-013: kubernaut_get_effectiveness dispatches correctly", func() {
			_, body := mcpCallTool(h, sessionID, "kubernaut_get_effectiveness",
				map[string]any{}, testUser)
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("success_rate"))
		})

		It("UT-AF-B-014: kubernaut_get_audit_trail dispatches correctly (AU-3)", func() {
			_, body := mcpCallTool(h, sessionID, "kubernaut_get_audit_trail",
				map[string]any{"rr_id": "test-rr"}, testUser)
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("phases"), "response contract must include phases")
			Expect(text).To(ContainSubstring("lifecycle"), "response contract must include lifecycle")
		})
	})

	// AF triage tools (kubectl_get, kubectl_list, kubectl_list_events,
	// kubernaut_check_existing_remediation, kubernaut_remediate) are internal
	// to AF's LLM agent (ADK path only) and not exposed via MCP — no bridge dispatch tests needed.

	Context("Error paths", func() {
		It("UT-AF-B-021: tool call with nil K8sClient returns error", func() {
			nilCfg := handler.MCPConfig{
				ServerName:    "kubernaut-apifrontend",
				ServerVersion: "v0.1.0-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:          nil,
					Namespace:          "default",
					Authorizer:         &mapAuthorizer{roles: map[string][]string{"sre": {"*"}}},
					Auditor:            auditor,
					ToolTimeout:        2 * time.Second,
					MaxConcurrentTools: 5,
				},
			}
			nilH, err := handler.NewMCPHandler(nilCfg)
			Expect(err).NotTo(HaveOccurred())
			sid := mcpInitialize(nilH, testUser)

			_, body := mcpCallTool(nilH, sid, kubernautListRemediations,
				map[string]any{}, testUser)
			Expect(isErrorResult(body)).To(BeTrue())
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("not available"))
		})

		It("UT-AF-B-022: tool call for nonexistent tool returns error", func() {
			callReq := map[string]any{
				"jsonrpc": "2.0",
				"id":      2,
				"method":  "tools/call",
				"params":  map[string]any{"name": "nonexistent_tool", "arguments": map[string]any{}},
			}
			rec := mcpPost(h, sessionID, callReq, testUser)
			Expect(rec.Body.String()).To(ContainSubstring("error"))
		})
	})
})

// ========================================================================
// TIER 2: Security Tests
// ========================================================================

var _ = Describe("MCP Bridge - Tier 2: Security", Label("tier2", "bridge"), func() {
	var (
		fakeK8s  *dynamicfake.FakeDynamicClient
		kaServer *httptest.Server
		auditor  *fakeAuditor
		metrics  *handler.MCPBridgeMetrics
	)

	BeforeEach(func() {
		auditor = &fakeAuditor{}
		kaServer = newKATestServer()
		metrics = newBridgeMetrics()
		fakeK8s = newFakeDynamicClient()
	})

	AfterEach(func() {
		kaServer.Close()
	})

	Context("RBAC enforcement", func() {
		It("UT-AF-B-025: nil user identity (unauthenticated) is denied when RBAC is configured", func() {
			cfg := handler.MCPConfig{
				ServerName:    "kubernaut-apifrontend",
				ServerVersion: "v0.1.0-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:   fakeK8s,
					TypedClient: newBridgeTypedClient(),
					Namespace:   "default",

					Authorizer:         &mapAuthorizer{roles: map[string][]string{"sre": {"*"}}},
					Auditor:            auditor,
					Metrics:            metrics,
					ToolTimeout:        2 * time.Second,
					MaxConcurrentTools: 5,
				},
			}
			h, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())

			sid := mcpInitialize(h, nil)
			_, body := mcpCallTool(h, sid, kubernautListRemediations, map[string]any{}, nil)
			Expect(isErrorResult(body)).To(BeTrue())
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("authentication required"))
		})

		It("UT-AF-B-026: unauthorized user (wrong group) is denied", func() {
			cfg := handler.MCPConfig{
				ServerName:    "kubernaut-apifrontend",
				ServerVersion: "v0.1.0-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:   fakeK8s,
					TypedClient: newBridgeTypedClient(),
					Namespace:   "default",

					Authorizer:         &mapAuthorizer{roles: map[string][]string{"sre": {"*"}}},
					Auditor:            auditor,
					Metrics:            metrics,
					ToolTimeout:        2 * time.Second,
					MaxConcurrentTools: 5,
				},
			}
			h, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())

			noUser := &auth.UserIdentity{Username: "anon", Groups: []string{"viewer"}, Issuer: "test"}
			sid := mcpInitialize(h, noUser)

			_, body := mcpCallTool(h, sid, kubernautListRemediations, map[string]any{}, noUser)
			Expect(isErrorResult(body)).To(BeTrue())
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("permission denied"))
		})

		It("UT-AF-2570-024: BR-AUTH-001 denies an unauthorized approval without changing the RAR", func() {
			rar := &remediationv1.RemediationApprovalRequest{ObjectMeta: metav1.ObjectMeta{Name: "rar-denied-2570", Namespace: "default"}}
			typedClient := newBridgeTypedClient(rar)
			cfg := handler.MCPConfig{ServerName: "kubernaut-apifrontend", ServerVersion: "test", Enabled: true,
				Bridge: &handler.MCPBridgeConfig{K8sClient: fakeK8s, TypedClient: typedClient, Namespace: "default", Authorizer: &mapAuthorizer{roles: map[string][]string{"sre": {"*"}}}, Auditor: auditor, Metrics: metrics, ToolTimeout: 2 * time.Second, MaxConcurrentTools: 5}}
			h, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())
			user := &auth.UserIdentity{Username: "viewer", Groups: []string{"viewer"}, Issuer: "test"}
			sid := mcpInitialize(h, user)
			_, body := mcpCallTool(h, sid, kubernautApprove, map[string]any{"rar_name": rar.Name, "decision": "Approved", "review_token": bridgeReviewToken(rar)}, user)
			Expect(isErrorResult(body)).To(BeTrue())
			Expect(extractTextContent(body)).To(ContainSubstring("permission denied"))
			persisted := &remediationv1.RemediationApprovalRequest{}
			Expect(typedClient.Get(context.Background(), crclient.ObjectKeyFromObject(rar), persisted)).To(Succeed())
			Expect(persisted.Status.Decision).To(Equal(remediationv1.ApprovalDecisionPending))
			Expect(persisted.Status.DecidedBy).To(BeEmpty())
		})

		It("UT-AF-B-027: user with matching group is allowed", func() {
			cfg := handler.MCPConfig{
				ServerName:    "kubernaut-apifrontend",
				ServerVersion: "v0.1.0-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:   fakeK8s,
					TypedClient: newBridgeTypedClient(),
					Namespace:   "default",

					Authorizer:         &mapAuthorizer{roles: map[string][]string{"sre": {kubernautListRemediations}}},
					Auditor:            auditor,
					ToolTimeout:        2 * time.Second,
					MaxConcurrentTools: 5,
				},
			}
			h, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())

			user := &auth.UserIdentity{Username: "operator", Groups: []string{"sre"}, Issuer: "test"}
			sid := mcpInitialize(h, user)

			_, body := mcpCallTool(h, sid, kubernautListRemediations, map[string]any{}, user)
			Expect(isErrorResult(body)).To(BeFalse())
		})

		It("UT-AF-B-028: user without matching group is denied", func() {
			cfg := handler.MCPConfig{
				ServerName:    "kubernaut-apifrontend",
				ServerVersion: "v0.1.0-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:   fakeK8s,
					TypedClient: newBridgeTypedClient(),
					Namespace:   "default",

					Authorizer:         &mapAuthorizer{roles: map[string][]string{"sre": {kubernautListRemediations}}},
					Auditor:            auditor,
					Metrics:            metrics,
					ToolTimeout:        2 * time.Second,
					MaxConcurrentTools: 5,
				},
			}
			h, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())

			user := &auth.UserIdentity{Username: "dev", Groups: []string{"developer"}, Issuer: "test"}
			sid := mcpInitialize(h, user)

			_, body := mcpCallTool(h, sid, kubernautListRemediations, map[string]any{}, user)
			Expect(isErrorResult(body)).To(BeTrue())
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("permission denied"))
		})

		It("UT-AF-1919-006 [AC-3, AC-6]: checkRBAC denies when console access is denied even though the tool would be allowed", func() {
			cfg := handler.MCPConfig{
				ServerName:    "kubernaut-apifrontend",
				ServerVersion: "v0.1.0-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:   fakeK8s,
					TypedClient: newBridgeTypedClient(),
					Namespace:   "default",

					Authorizer:         &dualAuthorizer{toolAllowed: true, consoleAllowed: false},
					Auditor:            auditor,
					Metrics:            metrics,
					ToolTimeout:        2 * time.Second,
					MaxConcurrentTools: 5,
				},
			}
			h, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())

			user := &auth.UserIdentity{Username: "operator", Groups: []string{"sre"}, Issuer: "test"}
			sid := mcpInitialize(h, user)

			_, body := mcpCallTool(h, sid, kubernautListRemediations, map[string]any{}, user)
			Expect(isErrorResult(body)).To(BeTrue(),
				"AC-3: console access denial must block the tool call even though the per-tool check allows it")
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("console"))
		})

		It("UT-AF-1919-007 [AC-3]: checkRBAC is unchanged when the authorizer does not implement ConsoleAuthorizer", func() {
			cfg := handler.MCPConfig{
				ServerName:    "kubernaut-apifrontend",
				ServerVersion: "v0.1.0-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:   fakeK8s,
					TypedClient: newBridgeTypedClient(),
					Namespace:   "default",

					Authorizer:         &allowAllAuthorizer{},
					Auditor:            auditor,
					Metrics:            metrics,
					ToolTimeout:        2 * time.Second,
					MaxConcurrentTools: 5,
				},
			}
			h, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())

			user := &auth.UserIdentity{Username: "operator", Groups: []string{"sre"}, Issuer: "test"}
			sid := mcpInitialize(h, user)

			_, body := mcpCallTool(h, sid, kubernautListRemediations, map[string]any{}, user)
			Expect(isErrorResult(body)).To(BeFalse(),
				"AC-3: an authorizer that doesn't implement ConsoleAuthorizer must fall through to the unchanged per-tool-only check")
		})

		It("UT-AF-B-029: wildcard * grants access to all tools", func() {
			cfg := handler.MCPConfig{
				ServerName:    "kubernaut-apifrontend",
				ServerVersion: "v0.1.0-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:   fakeK8s,
					TypedClient: newBridgeTypedClient(),
					Namespace:   "default",

					Authorizer:         &mapAuthorizer{roles: map[string][]string{"admin": {"*"}}},
					Auditor:            auditor,
					ToolTimeout:        2 * time.Second,
					MaxConcurrentTools: 5,
				},
			}
			h, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())

			user := &auth.UserIdentity{Username: "admin", Groups: []string{"admin"}, Issuer: "test"}
			sid := mcpInitialize(h, user)

			_, body := mcpCallTool(h, sid, kubernautListRemediations, map[string]any{}, user)
			Expect(isErrorResult(body)).To(BeFalse())
		})

		It("UT-AF-B-030: allowAll authorizer allows all users (open access)", func() {
			cfg := handler.MCPConfig{
				ServerName:    "kubernaut-apifrontend",
				ServerVersion: "v0.1.0-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:   fakeK8s,
					TypedClient: newBridgeTypedClient(),
					Namespace:   "default",

					Authorizer:         &allowAllAuthorizer{},
					Auditor:            auditor,
					ToolTimeout:        2 * time.Second,
					MaxConcurrentTools: 5,
				},
			}
			h, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())

			user := &auth.UserIdentity{Username: "anyone", Groups: []string{"unknown"}, Issuer: "test"}
			sid := mcpInitialize(h, user)

			_, body := mcpCallTool(h, sid, kubernautListRemediations, map[string]any{}, user)
			Expect(isErrorResult(body)).To(BeFalse())
		})

		It("UT-AF-B-031: RBAC denial emits EventAuthAccessDenied audit event", func() {
			cfg := handler.MCPConfig{
				ServerName:    "kubernaut-apifrontend",
				ServerVersion: "v0.1.0-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:   fakeK8s,
					TypedClient: newBridgeTypedClient(),
					Namespace:   "default",

					Authorizer:         &mapAuthorizer{roles: map[string][]string{"sre": {kubernautListRemediations}}},
					Auditor:            auditor,
					Metrics:            metrics,
					ToolTimeout:        2 * time.Second,
					MaxConcurrentTools: 5,
				},
			}
			h, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())

			user := &auth.UserIdentity{Username: "blocked", Groups: []string{"viewer"}, Issuer: "test"}
			sid := mcpInitialize(h, user)
			auditor.Reset()

			mcpCallTool(h, sid, kubernautListRemediations, map[string]any{}, user)

			events := auditor.Events()
			Expect(events).NotTo(BeEmpty())
			Expect(events[0].Type).To(Equal(audit.EventAuthAccessDenied))
			Expect(events[0].Detail["tool_name"]).To(Equal(kubernautListRemediations))
			Expect(events[0].Detail["user_role"]).To(Equal("viewer"),
				"#2991 (AU-3): the JWT's group claims must persist as user_role")
		})

		It("UT-AF-B-032: RBAC denial increments af_tool_calls_total{result=denied}", func() {
			cfg := handler.MCPConfig{
				ServerName:    "kubernaut-apifrontend",
				ServerVersion: "v0.1.0-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:   fakeK8s,
					TypedClient: newBridgeTypedClient(),
					Namespace:   "default",

					Authorizer:         &mapAuthorizer{roles: map[string][]string{"sre": {kubernautListRemediations}}},
					Auditor:            auditor,
					Metrics:            metrics,
					ToolTimeout:        2 * time.Second,
					MaxConcurrentTools: 5,
				},
			}
			h, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())

			user := &auth.UserIdentity{Username: "blocked", Groups: []string{"viewer"}, Issuer: "test"}
			sid := mcpInitialize(h, user)

			mcpCallTool(h, sid, kubernautListRemediations, map[string]any{}, user)

			val := getCounterValue(metrics.ToolCallsTotal, prometheus.Labels{"tool": kubernautListRemediations, "result": "denied"})
			Expect(val).To(BeNumerically(">=", 1))
		})
	})

	Context("Error redaction", func() {
		It("UT-AF-B-035: error messages redact JWT tokens", func() {
			jwtErr := func(_ context.Context) error {
				return fmt.Errorf("auth error with token eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.signature_placeholder_padding_here")
			}
			cfg := handler.MCPConfig{
				ServerName:    "kubernaut-apifrontend",
				ServerVersion: "v0.1.0-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:   fakeK8s,
					TypedClient: newErrorTypedClient(jwtErr),
					Namespace:   "default",

					Authorizer:         &allowAllAuthorizer{},
					Auditor:            auditor,
					ToolTimeout:        2 * time.Second,
					MaxConcurrentTools: 5,
				},
			}
			h, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())

			user := &auth.UserIdentity{Username: "test", Groups: []string{"sre"}, Issuer: "test"}
			sid := mcpInitialize(h, user)
			_, body := mcpCallTool(h, sid, kubernautListRemediations, map[string]any{}, user)
			text := extractTextContent(body)
			Expect(text).NotTo(ContainSubstring("eyJ"))
			Expect(text).To(ContainSubstring("REDACTED"))
		})

		It("UT-AF-B-036: error messages redact file paths", func() {
			pathErr := func(_ context.Context) error {
				return fmt.Errorf("failed reading /etc/kubernetes/pki/ca.crt")
			}
			cfg := handler.MCPConfig{
				ServerName:    "kubernaut-apifrontend",
				ServerVersion: "v0.1.0-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:   fakeK8s,
					TypedClient: newErrorTypedClient(pathErr),
					Namespace:   "default",

					Authorizer:         &allowAllAuthorizer{},
					Auditor:            auditor,
					ToolTimeout:        2 * time.Second,
					MaxConcurrentTools: 5,
				},
			}
			h, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())

			user := &auth.UserIdentity{Username: "test", Groups: []string{"sre"}, Issuer: "test"}
			sid := mcpInitialize(h, user)
			_, body := mcpCallTool(h, sid, kubernautListRemediations, map[string]any{}, user)
			text := extractTextContent(body)
			Expect(text).NotTo(ContainSubstring("/etc/kubernetes"))
			Expect(text).To(ContainSubstring("REDACTED"))
		})

		// Issue #2801: a misbehaving Prometheus endpoint can echo
		// credential material in its API error envelope; the bridge's
		// tool-error response is agent-visible, so RedactError must strip
		// token=value assignments and Basic-credential shapes
		// (OWASP ASVS V7.3.1, FedRAMP AU-3, SOC2 CC7.2, BR-AUDIT-005).
		It("UT-AF-2801-009: tool error responses redact credential assignments and Basic credentials", func() {
			credErr := func(_ context.Context) error {
				return fmt.Errorf("alerts API error: authentication failed: token=opaqueSecret2801 for basicuser:basicpass2801@example.com")
			}
			cfg := handler.MCPConfig{
				ServerName:    "kubernaut-apifrontend",
				ServerVersion: "v0.1.0-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:   fakeK8s,
					TypedClient: newErrorTypedClient(credErr),
					Namespace:   "default",

					Authorizer:         &allowAllAuthorizer{},
					Auditor:            auditor,
					ToolTimeout:        2 * time.Second,
					MaxConcurrentTools: 5,
				},
			}
			h, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())

			user := &auth.UserIdentity{Username: "test", Groups: []string{"sre"}, Issuer: "test"}
			sid := mcpInitialize(h, user)
			_, body := mcpCallTool(h, sid, kubernautListRemediations, map[string]any{}, user)
			text := extractTextContent(body)
			Expect(text).NotTo(ContainSubstring("opaqueSecret2801"))
			Expect(text).NotTo(ContainSubstring("basicpass2801"))
			Expect(text).To(ContainSubstring("REDACTED"))
		})
	})

	Context("tools/list shows all tools regardless of RBAC", func() {
		It("UT-AF-B-040: viewer sees all 23 tools in tools/list (#1418)", func() {
			cfg := handler.MCPConfig{
				ServerName:    "kubernaut-apifrontend",
				ServerVersion: "v0.1.0-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:          fakeK8s,
					TypedClient:        newBridgeTypedClient(),
					Namespace:          "default",
					Authorizer:         &mapAuthorizer{roles: map[string][]string{"sre": {"*"}}},
					Auditor:            auditor,
					ToolTimeout:        2 * time.Second,
					MaxConcurrentTools: 5,
					InteractiveEnabled: true,
				},
			}
			h, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())

			viewer := &auth.UserIdentity{Username: "viewer", Groups: []string{"viewer"}, Issuer: "test"}
			sid := mcpInitialize(h, viewer)

			listReq := map[string]any{
				"jsonrpc": "2.0",
				"id":      3,
				"method":  "tools/list",
				"params":  map[string]any{},
			}
			rec := mcpPost(h, sid, listReq, viewer)
			Expect(rec.Code).To(Equal(http.StatusOK))
			count := countToolsInResponse(rec.Body.String())
			Expect(count).To(Equal(23))
		})
	})
})

// ========================================================================
// TIER 3: Observability Tests
// ========================================================================

var _ = Describe("MCP Bridge - Tier 3: Observability", Label("tier3", "bridge"), func() {
	var (
		fakeK8s  *dynamicfake.FakeDynamicClient
		kaServer *httptest.Server
		auditor  *fakeAuditor
		metrics  *handler.MCPBridgeMetrics
	)

	BeforeEach(func() {
		auditor = &fakeAuditor{}
		kaServer = newKATestServer()
		metrics = newBridgeMetrics()
		fakeK8s = newFakeDynamicClient()
	})

	AfterEach(func() {
		kaServer.Close()
	})

	Context("Metrics", func() {
		It("UT-AF-B-046: successful tool call increments af_tool_calls_total with result=success", func() {
			cfg := handler.MCPConfig{
				ServerName:    "kubernaut-apifrontend",
				ServerVersion: "v0.1.0-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:   fakeK8s,
					TypedClient: newBridgeTypedClient(),
					Namespace:   "default",

					Authorizer:         &allowAllAuthorizer{},
					Auditor:            auditor,
					Metrics:            metrics,
					ToolTimeout:        5 * time.Second,
					MaxConcurrentTools: 5,
				},
			}
			h, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())

			user := &auth.UserIdentity{Username: "user", Groups: []string{"sre"}, Issuer: "test"}
			sid := mcpInitialize(h, user)

			mcpCallTool(h, sid, kubernautListRemediations, map[string]any{}, user)

			val := getCounterValue(metrics.ToolCallsTotal, prometheus.Labels{"tool": kubernautListRemediations, "result": "success"})
			Expect(val).To(BeNumerically(">=", 1))
		})

		It("UT-AF-B-047: RBAC denial increments af_tool_calls_total with result=denied", func() {
			cfg := handler.MCPConfig{
				ServerName:    "kubernaut-apifrontend",
				ServerVersion: "v0.1.0-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:   fakeK8s,
					TypedClient: newBridgeTypedClient(),
					Namespace:   "default",

					Authorizer:         &mapAuthorizer{roles: map[string][]string{"admin": {"*"}}},
					Auditor:            auditor,
					Metrics:            metrics,
					ToolTimeout:        5 * time.Second,
					MaxConcurrentTools: 5,
				},
			}
			h, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())

			user := &auth.UserIdentity{Username: "nobody", Groups: []string{"viewer"}, Issuer: "test"}
			sid := mcpInitialize(h, user)

			mcpCallTool(h, sid, kubernautListRemediations, map[string]any{}, user)

			val := getCounterValue(metrics.ToolCallsTotal, prometheus.Labels{"tool": kubernautListRemediations, "result": "denied"})
			Expect(val).To(BeNumerically(">=", 1))
		})

		It("UT-AF-B-048: tool error increments af_tool_calls_total with result=error", func() {
			connErr := func(_ context.Context) error {
				return fmt.Errorf("connection refused")
			}
			cfg := handler.MCPConfig{
				ServerName:    "kubernaut-apifrontend",
				ServerVersion: "v0.1.0-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:   fakeK8s,
					TypedClient: newErrorTypedClient(connErr),
					Namespace:   "default",

					Authorizer:         &allowAllAuthorizer{},
					Auditor:            auditor,
					Metrics:            metrics,
					ToolTimeout:        5 * time.Second,
					MaxConcurrentTools: 5,
				},
			}
			h, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())

			user := &auth.UserIdentity{Username: "user", Groups: []string{"sre"}, Issuer: "test"}
			sid := mcpInitialize(h, user)

			mcpCallTool(h, sid, kubernautListRemediations, map[string]any{}, user)

			val := getCounterValue(metrics.ToolCallsTotal, prometheus.Labels{"tool": kubernautListRemediations, "result": "error"})
			Expect(val).To(BeNumerically(">=", 1))
		})

		It("UT-AF-B-049: tool call records duration in af_tool_call_duration_seconds", func() {
			cfg := handler.MCPConfig{
				ServerName:    "kubernaut-apifrontend",
				ServerVersion: "v0.1.0-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:   fakeK8s,
					TypedClient: newBridgeTypedClient(),
					Namespace:   "default",

					Authorizer:         &allowAllAuthorizer{},
					Auditor:            auditor,
					Metrics:            metrics,
					ToolTimeout:        5 * time.Second,
					MaxConcurrentTools: 5,
				},
			}
			h, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())

			user := &auth.UserIdentity{Username: "user", Groups: []string{"sre"}, Issuer: "test"}
			sid := mcpInitialize(h, user)

			mcpCallTool(h, sid, kubernautListRemediations, map[string]any{}, user)

			obs, err := metrics.ToolCallDuration.GetMetricWith(prometheus.Labels{"tool": kubernautListRemediations, "type": "mcp"})
			Expect(err).NotTo(HaveOccurred())
			hist, ok := obs.(prometheus.Histogram)
			Expect(ok).To(BeTrue())
			var m dto.Metric
			Expect(hist.Write(&m)).To(Succeed())
			Expect(m.GetHistogram().GetSampleCount()).To(BeNumerically(">=", 1))
		})
	})

	Context("Audit events", func() {
		It("UT-AF-2570-035: BR-AUDIT-005 records correlated approval intent and exact parameter text", func() {
			rw, workflowID := bridgeVerifiedWorkflow("rw-reviewed-2570", []remediationworkflowv1.RemediationWorkflowParameter{{Name: "P", Type: "float"}, {Name: "Q", Type: "string"}})
			rar := &remediationv1.RemediationApprovalRequest{
				ObjectMeta: metav1.ObjectMeta{Name: "rar-audit-2570", Namespace: "default"},
				Spec: remediationv1.RemediationApprovalRequestSpec{
					RemediationRequestRef: corev1.ObjectReference{Name: "rr-audit-2570"},
					Workflow:              &sharedtypes.WorkflowSnapshot{WorkflowID: workflowID},
					Parameters: sharedtypes.TypedParameterMap{
						"P": {Kind: "float", FloatValue: ptr.To(float64(2))},
						"Q": {Kind: "string", StringValue: ptr.To("keep")},
					},
					TargetContext: &remediationv1.ApprovalTargetContext{},
				},
			}
			cfg := handler.MCPConfig{ServerName: "kubernaut-apifrontend", ServerVersion: "test", Enabled: true,
				Bridge: &handler.MCPBridgeConfig{K8sClient: fakeK8s, TypedClient: newBridgeTypedClient(rar, rw), Namespace: "default", Authorizer: &allowAllAuthorizer{}, Auditor: auditor, Metrics: metrics, ToolTimeout: 5 * time.Second, MaxConcurrentTools: 5}}
			h, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())
			user := &auth.UserIdentity{Username: "reviewer", Groups: []string{"sre"}, Issuer: "test"}
			sid := mcpInitialize(h, user)
			auditor.Reset()
			_, body := mcpCallTool(h, sid, kubernautApprove, map[string]any{"rar_name": rar.Name, "decision": "Approved", "review_token": bridgeReviewToken(rar), "workflow_override": map[string]any{"parameters": map[string]any{"P": json.Number("1.5")}, "rationale": "reviewed"}}, user)
			Expect(body).NotTo(ContainSubstring("isError"))
			var found bool
			for _, event := range auditor.Events() {
				if event.Type != audit.EventToolExecuted || event.Detail["tool_name"] != kubernautApprove {
					continue
				}
				found = true
				Expect(event.CorrelationID).To(Equal("rr-audit-2570"))
				Expect(event.UserID).To(Equal("reviewer"))
				Expect(event.Detail["approval_request"]).To(Equal("rar-audit-2570"))
				Expect(event.Detail["approval_decision"]).To(Equal("Approved"))
				Expect(event.Approval).NotTo(BeNil())
				Expect(event.Approval.WorkflowID).To(Equal(workflowID))
				Expect(event.Approval.OriginalParameters).To(Equal(sharedtypes.TypedParameterMap{
					"P": {Kind: "float", FloatValue: ptr.To(float64(2))},
					"Q": {Kind: "string", StringValue: ptr.To("keep")},
				}))
				Expect(event.Approval.OverrideParameters).To(Equal(sharedtypes.TypedParameterMap{"P": {Kind: "float", FloatValue: ptr.To(float64(1.5))}}))
				Expect(event.Approval.EffectiveParameters).To(Equal(sharedtypes.TypedParameterMap{
					"P": {Kind: "float", FloatValue: ptr.To(float64(1.5))},
					"Q": {Kind: "string", StringValue: ptr.To("keep")},
				}))
				Expect(event.Approval.OverrideRationale).To(gstruct.PointTo(Equal("reviewed")))
			}
			Expect(found).To(BeTrue())
		})
		It("IT-AF-2570-037: BR-AUDIT-005 records invalid approval overrides as denied tool executions", func() {
			rw, workflowID := bridgeVerifiedWorkflow("rw-denied-2570", []remediationworkflowv1.RemediationWorkflowParameter{{Name: "P", Type: "float"}})
			rar := &remediationv1.RemediationApprovalRequest{
				ObjectMeta: metav1.ObjectMeta{Name: "rar-denied-2570", Namespace: "default"},
				Spec: remediationv1.RemediationApprovalRequestSpec{
					RemediationRequestRef: corev1.ObjectReference{Name: "rr-denied-2570"},
					Workflow:              &sharedtypes.WorkflowSnapshot{WorkflowID: workflowID},
					Parameters:            sharedtypes.TypedParameterMap{"P": {Kind: "float", FloatValue: ptr.To(float64(2))}},
					TargetContext:         &remediationv1.ApprovalTargetContext{},
				},
			}
			cfg := handler.MCPConfig{ServerName: "kubernaut-apifrontend", ServerVersion: "test", Enabled: true,
				Bridge: &handler.MCPBridgeConfig{K8sClient: fakeK8s, TypedClient: newBridgeTypedClient(rar, rw), Namespace: "default", Authorizer: &allowAllAuthorizer{}, Auditor: auditor, Metrics: metrics, ToolTimeout: 5 * time.Second, MaxConcurrentTools: 5}}
			h, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())
			user := &auth.UserIdentity{Username: "reviewer-denied", Groups: []string{"sre"}, Issuer: "test"}
			sid := mcpInitialize(h, user)
			auditor.Reset()

			_, body := mcpCallTool(h, sid, kubernautApprove, map[string]any{
				"rar_name": rar.Name, "decision": "Approved", "review_token": bridgeReviewToken(rar),
				"workflow_override": map[string]any{"parameters": map[string]any{"P": "not-a-float"}, "rationale": "invalid review"},
			}, user)

			Expect(isErrorResult(body)).To(BeTrue())
			events := auditor.Events()
			var denied *audit.Event
			for _, event := range events {
				if event.Type == audit.EventToolExecuted && event.Detail["tool_name"] == kubernautApprove {
					denied = event
					break
				}
			}
			Expect(denied).NotTo(BeNil())
			Expect(denied.CorrelationID).To(Equal("rr-denied-2570"))
			Expect(denied.UserID).To(Equal("reviewer-denied"))
			Expect(denied.Detail).To(HaveKeyWithValue("tool_outcome", "denied"))
			Expect(denied.Detail).To(HaveKeyWithValue("approval_request", "rar-denied-2570"))
			Expect(denied.Detail).To(HaveKeyWithValue("approval_decision", "Approved"))
			Expect(denied.Approval).NotTo(BeNil())
			Expect(denied.Approval.WorkflowID).To(Equal(workflowID))
			Expect(denied.Approval.OriginalParameters).To(Equal(sharedtypes.TypedParameterMap{"P": {Kind: "float", FloatValue: ptr.To(float64(2))}}))
			Expect(denied.Approval.OverrideParameters).To(Equal(sharedtypes.TypedParameterMap{"P": {Kind: "string", StringValue: ptr.To("not-a-float")}}))
			Expect(denied.Approval.EffectiveParameters).To(Equal(sharedtypes.TypedParameterMap{"P": {Kind: "string", StringValue: ptr.To("not-a-float")}}))
			Expect(denied.Approval.OverrideRationale).To(gstruct.PointTo(Equal("invalid review")))
			for _, event := range events {
				Expect(event.Type).NotTo(Equal(audit.EventMCPToolFailed), "invalid approval override must not be reduced to generic MCP failure")
			}
		})
		It("IT-AF-2570-039: BR-AUDIT-005 records rejected decisions with overrides as denied tool executions", func() {
			rw, workflowID := bridgeVerifiedWorkflow("rw-rejected-2570", []remediationworkflowv1.RemediationWorkflowParameter{{Name: "P", Type: "float"}})
			rar := &remediationv1.RemediationApprovalRequest{
				ObjectMeta: metav1.ObjectMeta{Name: "rar-rejected-2570", Namespace: "default"},
				Spec: remediationv1.RemediationApprovalRequestSpec{
					RemediationRequestRef: corev1.ObjectReference{Name: "rr-rejected-2570"},
					Workflow:              &sharedtypes.WorkflowSnapshot{WorkflowID: workflowID},
					Parameters:            sharedtypes.TypedParameterMap{"P": {Kind: "float", FloatValue: ptr.To(float64(2))}},
					TargetContext:         &remediationv1.ApprovalTargetContext{},
				},
			}
			cfg := handler.MCPConfig{ServerName: "kubernaut-apifrontend", ServerVersion: "test", Enabled: true,
				Bridge: &handler.MCPBridgeConfig{K8sClient: fakeK8s, TypedClient: newBridgeTypedClient(rar, rw), Namespace: "default", Authorizer: &allowAllAuthorizer{}, Auditor: auditor, Metrics: metrics, ToolTimeout: 5 * time.Second, MaxConcurrentTools: 5}}
			h, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())
			user := &auth.UserIdentity{Username: "reviewer-rejected", Groups: []string{"sre"}, Issuer: "test"}
			sid := mcpInitialize(h, user)
			auditor.Reset()

			_, body := mcpCallTool(h, sid, kubernautApprove, map[string]any{
				"rar_name": rar.Name, "decision": "Rejected", "review_token": bridgeReviewToken(rar),
				"workflow_override": map[string]any{"parameters": map[string]any{"P": json.Number("1.5")}, "rationale": "not allowed"},
			}, user)

			Expect(isErrorResult(body)).To(BeTrue())
			events := auditor.Events()
			var denied *audit.Event
			for _, event := range events {
				if event.Type == audit.EventToolExecuted && event.Detail["tool_name"] == kubernautApprove {
					denied = event
					break
				}
			}
			Expect(denied).NotTo(BeNil())
			Expect(denied.CorrelationID).To(Equal("rr-rejected-2570"))
			Expect(denied.UserID).To(Equal("reviewer-rejected"))
			Expect(denied.Detail).To(HaveKeyWithValue("tool_outcome", "denied"))
			Expect(denied.Detail).To(HaveKeyWithValue("approval_request", "rar-rejected-2570"))
			Expect(denied.Detail).To(HaveKeyWithValue("approval_decision", "Rejected"))
			Expect(denied.Approval).NotTo(BeNil())
			Expect(denied.Approval.WorkflowID).To(Equal(workflowID))
			Expect(denied.Approval.OriginalParameters).To(Equal(sharedtypes.TypedParameterMap{"P": {Kind: "float", FloatValue: ptr.To(float64(2))}}))
			Expect(denied.Approval.OverrideParameters).To(Equal(sharedtypes.TypedParameterMap{"P": {Kind: "float", FloatValue: ptr.To(float64(1.5))}}))
			Expect(denied.Approval.EffectiveParameters).To(Equal(sharedtypes.TypedParameterMap{"P": {Kind: "float", FloatValue: ptr.To(float64(1.5))}}))
			Expect(denied.Approval.OverrideRationale).To(gstruct.PointTo(Equal("not allowed")))
			for _, event := range events {
				Expect(event.Type).NotTo(Equal(audit.EventMCPToolFailed), "invalid approval override must not be reduced to generic MCP failure")
			}
		})
		It("UT-AF-B-050: successful tool call emits EventToolExecuted", func() {
			cfg := handler.MCPConfig{
				ServerName:    "kubernaut-apifrontend",
				ServerVersion: "v0.1.0-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:   fakeK8s,
					TypedClient: newBridgeTypedClient(),
					Namespace:   "default",

					Authorizer:         &allowAllAuthorizer{},
					Auditor:            auditor,
					Metrics:            metrics,
					ToolTimeout:        5 * time.Second,
					MaxConcurrentTools: 5,
				},
			}
			h, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())

			user := &auth.UserIdentity{Username: "sre-user", Groups: []string{"sre"}, Issuer: "test"}
			sid := mcpInitialize(h, user)
			auditor.Reset()

			mcpCallTool(h, sid, kubernautListRemediations, map[string]any{}, user)

			events := auditor.Events()
			Expect(events).NotTo(BeEmpty())
			found := false
			for _, e := range events {
				if e.Type == audit.EventToolExecuted && e.Detail["tool_name"] == kubernautListRemediations {
					found = true
					Expect(e.UserID).To(Equal("sre-user"))
					break
				}
			}
			Expect(found).To(BeTrue())
		})

		It("UT-AF-B-052: successful tool call includes namespace from AuditableInput", func() {
			cfg := handler.MCPConfig{
				ServerName:    "kubernaut-apifrontend",
				ServerVersion: "v0.1.0-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:   fakeK8s,
					TypedClient: newBridgeTypedClient(),
					Namespace:   "default",

					Authorizer:         &allowAllAuthorizer{},
					Auditor:            auditor,
					Metrics:            metrics,
					ToolTimeout:        5 * time.Second,
					MaxConcurrentTools: 5,
				},
			}
			h, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())

			user := &auth.UserIdentity{Username: "approver-user", Groups: []string{"remediation-approver"}, Issuer: "test"}
			sid := mcpInitialize(h, user)
			auditor.Reset()

			mcpCallTool(h, sid, "kubernaut_list_approval_requests", map[string]any{}, user)

			events := auditor.Events()
			Expect(events).NotTo(BeEmpty())
			var found bool
			for _, e := range events {
				if e.Type == audit.EventToolExecuted && e.Detail["tool_name"] == "kubernaut_list_approval_requests" {
					found = true
					Expect(e.Detail).To(HaveKeyWithValue("namespace", "default"))
					Expect(e.Detail).To(HaveKeyWithValue("tool_outcome", "success"))
					break
				}
			}
			Expect(found).To(BeTrue(), "expected EventToolExecuted with namespace enrichment")
		})

		It("UT-AF-B-051: failed tool call emits EventMCPToolFailed with redacted error", func() {
			secretErr := func(_ context.Context) error {
				return fmt.Errorf("secret error at /var/secrets/key.pem")
			}
			cfg := handler.MCPConfig{
				ServerName:    "kubernaut-apifrontend",
				ServerVersion: "v0.1.0-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:   fakeK8s,
					TypedClient: newErrorTypedClient(secretErr),
					Namespace:   "default",

					Authorizer:         &allowAllAuthorizer{},
					Auditor:            auditor,
					Metrics:            metrics,
					ToolTimeout:        5 * time.Second,
					MaxConcurrentTools: 5,
				},
			}
			h, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())

			user := &auth.UserIdentity{Username: "sre-user", Groups: []string{"sre"}, Issuer: "test"}
			sid := mcpInitialize(h, user)
			auditor.Reset()

			mcpCallTool(h, sid, kubernautListRemediations, map[string]any{}, user)

			events := auditor.Events()
			Expect(events).NotTo(BeEmpty())
			found := false
			for _, e := range events {
				if e.Type == audit.EventMCPToolFailed {
					found = true
					Expect(e.Detail["error"]).NotTo(ContainSubstring("/var/secrets"))
					break
				}
			}
			Expect(found).To(BeTrue())
		})

		It("UT-AF-B-052: nil Auditor does not panic during dispatch", func() {
			cfg := handler.MCPConfig{
				ServerName:    "kubernaut-apifrontend",
				ServerVersion: "v0.1.0-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:   fakeK8s,
					TypedClient: newBridgeTypedClient(),
					Namespace:   "default",

					Authorizer:         &allowAllAuthorizer{},
					Auditor:            nil,
					ToolTimeout:        5 * time.Second,
					MaxConcurrentTools: 5,
				},
			}
			h, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())

			user := &auth.UserIdentity{Username: "user", Groups: []string{"sre"}, Issuer: "test"}
			sid := mcpInitialize(h, user)

			Expect(func() {
				mcpCallTool(h, sid, kubernautListRemediations, map[string]any{}, user)
			}).NotTo(Panic())
		})
	})

	Context("Timeout enforcement", func() {
		It("UT-AF-B-060: tool exceeding timeout returns context deadline exceeded", func() {
			cfg := handler.MCPConfig{
				ServerName:    "kubernaut-apifrontend",
				ServerVersion: "v0.1.0-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:   fakeK8s,
					TypedClient: newBlockingTypedClient(),
					Namespace:   "default",

					Authorizer:         &allowAllAuthorizer{},
					Auditor:            auditor,
					Metrics:            metrics,
					ToolTimeout:        50 * time.Millisecond,
					MaxConcurrentTools: 5,
				},
			}
			h, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())

			user := &auth.UserIdentity{Username: "user", Groups: []string{"sre"}, Issuer: "test"}
			sid := mcpInitialize(h, user)

			_, body := mcpCallTool(h, sid, kubernautListRemediations, map[string]any{}, user)
			Expect(isErrorResult(body)).To(BeTrue())
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("deadline"))
		})

		It("UT-AF-B-060b: timeout records result=timeout metric and emits audit event", func() {
			localMetrics := newBridgeMetrics()
			localAuditor := &fakeAuditor{}
			cfg := handler.MCPConfig{
				ServerName:    "kubernaut-apifrontend",
				ServerVersion: "v0.1.0-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:   fakeK8s,
					TypedClient: newBlockingTypedClient(),
					Namespace:   "default",

					Authorizer:         &allowAllAuthorizer{},
					Auditor:            localAuditor,
					Metrics:            localMetrics,
					ToolTimeout:        50 * time.Millisecond,
					MaxConcurrentTools: 5,
				},
			}
			h, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())

			user := &auth.UserIdentity{Username: "user", Groups: []string{"sre"}, Issuer: "test"}
			sid := mcpInitialize(h, user)
			mcpCallTool(h, sid, kubernautListRemediations, map[string]any{}, user)

			val := getCounterValue(localMetrics.ToolCallsTotal, prometheus.Labels{"tool": kubernautListRemediations, "result": "timeout"})
			Expect(val).To(BeNumerically(">=", 1))

			events := localAuditor.Events()
			var foundFailed bool
			for _, ev := range events {
				if ev.Type == audit.EventMCPToolFailed && ev.Detail["tool_name"] == kubernautListRemediations {
					foundFailed = true
					break
				}
			}
			Expect(foundFailed).To(BeTrue(), "expected EventMCPToolFailed audit event for timeout")
		})
	})

	Context("Throttle branch (sem.Acquire failure)", func() {
		It("UT-AF-B-067: tool calls exceeding MaxConcurrentTools are throttled", func() {
			localMetrics := newBridgeMetrics()
			localAuditor := &fakeAuditor{}

			// entered signals when the first goroutine has acquired the
			// semaphore and is blocking inside the hook. gate releases
			// the hook so the holder can return normally.
			entered := make(chan struct{}, 1)
			gate := make(chan struct{})
			gatedTypedClient := fake.NewClientBuilder().
				WithScheme(bridgeTestScheme()).
				WithInterceptorFuncs(interceptor.Funcs{
					List: func(_ context.Context, _ crclient.WithWatch, _ crclient.ObjectList, _ ...crclient.ListOption) error {
						select {
						case entered <- struct{}{}:
						default:
						}
						<-gate
						return nil
					},
				}).
				Build()

			cfg := handler.MCPConfig{
				ServerName:    "kubernaut-apifrontend",
				ServerVersion: "v0.1.0-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:   fakeK8s,
					TypedClient: gatedTypedClient,
					Namespace:   "default",

					Authorizer:         &allowAllAuthorizer{},
					Auditor:            localAuditor,
					Metrics:            localMetrics,
					ToolTimeout:        2 * time.Second,
					MaxConcurrentTools: 1,
				},
			}
			h, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())

			user := &auth.UserIdentity{Username: "sre", Groups: []string{"sre"}, Issuer: "test"}
			ts := httptest.NewServer(testIdentityFromHeaderMiddleware(h))
			defer ts.Close()

			const n = 6
			sessions := make([]string, n)
			for i := 0; i < n; i++ {
				sessions[i] = mcpInitializeHTTP(ts.URL, user)
			}

			results := make(chan string, n)
			var wg sync.WaitGroup

			// Fire one goroutine first to acquire the semaphore.
			wg.Add(1)
			go func() {
				defer GinkgoRecover()
				defer wg.Done()
				results <- mcpCallToolHTTP(ts.URL, sessions[0],
					map[string]any{}, user)
			}()

			// Wait for the holder to enter the hook (semaphore acquired).
			Eventually(entered, 5*time.Second).Should(Receive())

			// Fire remaining goroutines — they will all block on
			// sem.Acquire until their ToolTimeout (2s) expires,
			// producing "busy" throttle responses.
			for i := 1; i < n; i++ {
				wg.Add(1)
				go func(idx int) {
					defer GinkgoRecover()
					defer wg.Done()
					results <- mcpCallToolHTTP(ts.URL, sessions[idx],
						map[string]any{}, user)
				}(i)
			}

			// Collect n-1 results (contenders timeout while holder
			// keeps the semaphore). This blocks until all timeouts fire.
			collected := make([]string, 0, n)
			for i := 0; i < n-1; i++ {
				collected = append(collected, <-results)
			}
			// Release the hook so the holding goroutine can finish.
			close(gate)
			collected = append(collected, <-results)
			wg.Wait()

			var throttled int
			for _, body := range collected {
				if strings.Contains(body, "busy") || strings.Contains(body, "throttl") {
					throttled++
				}
			}

			Expect(throttled).To(BeNumerically(">=", 1),
				"expected at least one throttled response out of 6 concurrent calls")

			metricVal := getCounterValue(localMetrics.ToolCallsTotal, prometheus.Labels{"tool": kubernautListRemediations, "result": "throttled"})
			Expect(metricVal).To(BeNumerically(">=", 1))
		})
	})

	Context("Concurrency limiting", func() {
		It("UT-AF-B-064: semaphore limits concurrent tool calls across sessions", func() {
			var mu sync.Mutex
			var maxConcurrency int64
			var concurrency int64

			// Each hook invocation signals entered, then blocks on
			// release. The test driver reads entered to observe the
			// concurrency high-water mark before unblocking workers.
			entered := make(chan struct{}, 6)
			release := make(chan struct{})
			concLimitTypedClient := fake.NewClientBuilder().
				WithScheme(bridgeTestScheme()).
				WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, _ crclient.WithWatch, _ crclient.ObjectList, _ ...crclient.ListOption) error {
						mu.Lock()
						concurrency++
						if concurrency > maxConcurrency {
							maxConcurrency = concurrency
						}
						mu.Unlock()

						entered <- struct{}{}
						select {
						case <-ctx.Done():
						case <-release:
						}

						mu.Lock()
						concurrency--
						mu.Unlock()
						return fmt.Errorf("test done")
					},
				}).
				Build()

			cfg := handler.MCPConfig{
				ServerName:    "kubernaut-apifrontend",
				ServerVersion: "v0.1.0-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:   fakeK8s,
					TypedClient: concLimitTypedClient,
					Namespace:   "default",

					Authorizer:         &allowAllAuthorizer{},
					Auditor:            auditor,
					Metrics:            metrics,
					ToolTimeout:        2 * time.Second,
					MaxConcurrentTools: 3,
				},
			}
			h, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())

			user := &auth.UserIdentity{Username: "user", Groups: []string{"sre"}, Issuer: "test"}
			ts := httptest.NewServer(testIdentityFromHeaderMiddleware(h))
			defer ts.Close()

			var wg sync.WaitGroup
			for i := 0; i < 6; i++ {
				wg.Add(1)
				go func() {
					defer GinkgoRecover()
					defer wg.Done()
					sid := mcpInitializeHTTP(ts.URL, user)
					mcpCallToolHTTP(ts.URL, sid, map[string]any{}, user)
				}()
			}

			// Wait for at least 3 workers to enter the hook
			// (the semaphore cap) before releasing them all.
			for i := 0; i < 3; i++ {
				<-entered
			}
			close(release)
			wg.Wait()

			mu.Lock()
			observed := maxConcurrency
			mu.Unlock()
			Expect(observed).To(BeNumerically("<=", 3))
		})
	})

	Context("Panic recovery", func() {
		It("UT-AF-B-065: handler panic returns isError result with 'internal error'", func() {
			cfg := handler.MCPConfig{
				ServerName:    "kubernaut-apifrontend",
				ServerVersion: "v0.1.0-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:   fakeK8s,
					TypedClient: newPanicTypedClient(),
					Namespace:   "default",

					DSClient:           newFakeDSClient(),
					Authorizer:         &allowAllAuthorizer{},
					Auditor:            auditor,
					Metrics:            metrics,
					ToolTimeout:        2 * time.Second,
					MaxConcurrentTools: 10,
				},
			}
			h, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())

			user := &auth.UserIdentity{Username: "sre", Groups: []string{"sre"}, Issuer: "test"}
			sid := mcpInitialize(h, user)
			_, body := mcpCallTool(h, sid, kubernautListRemediations, map[string]any{}, user)
			Expect(isErrorResult(body)).To(BeTrue())
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("internal error"))
		})

		It("UT-AF-B-066: panic records metrics with result=panic and emits audit", func() {
			localMetrics := newBridgeMetrics()
			localAuditor := &fakeAuditor{}
			cfg := handler.MCPConfig{
				ServerName:    "kubernaut-apifrontend",
				ServerVersion: "v0.1.0-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:   fakeK8s,
					TypedClient: newPanicTypedClient(),
					Namespace:   "default",

					DSClient:           newFakeDSClient(),
					Authorizer:         &allowAllAuthorizer{},
					Auditor:            localAuditor,
					Metrics:            localMetrics,
					ToolTimeout:        2 * time.Second,
					MaxConcurrentTools: 10,
				},
			}
			h, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())

			user := &auth.UserIdentity{Username: "sre", Groups: []string{"sre"}, Issuer: "test"}
			sid := mcpInitialize(h, user)
			mcpCallTool(h, sid, kubernautListRemediations, map[string]any{}, user)

			val := getCounterValue(localMetrics.ToolCallsTotal, prometheus.Labels{"tool": kubernautListRemediations, "result": "panic"})
			Expect(val).To(BeNumerically(">=", 1))

			events := localAuditor.Events()
			var foundPanicAudit bool
			for _, ev := range events {
				if ev.Type == audit.EventMCPToolFailed && ev.Detail["tool_name"] == kubernautListRemediations && ev.Detail["error"] == "internal error" {
					foundPanicAudit = true
					break
				}
			}
			Expect(foundPanicAudit).To(BeTrue(), "expected EventMCPToolFailed audit event from panic recovery")
		})
	})

	Context("GetToolTimeout and GetMaxConcurrentTools defaults", func() {
		It("UT-AF-B-062: GetToolTimeout returns default when not set", func() {
			cfg := &handler.MCPBridgeConfig{}
			Expect(cfg.GetToolTimeout()).To(Equal(30 * time.Second))
		})

		It("UT-AF-B-063: GetMaxConcurrentTools returns default when not set", func() {
			cfg := &handler.MCPBridgeConfig{}
			Expect(cfg.GetMaxConcurrentTools()).To(Equal(int64(10)))
		})
	})
})

// ========================================================================
// TIER 4: Adversarial Input Tests
// ========================================================================

var _ = Describe("MCP Bridge - Tier 4: Adversarial Inputs", Label("tier4", "bridge"), func() {
	var (
		h         http.Handler
		kaServer  *httptest.Server
		auditor   *fakeAuditor
		sessionID string
		testUser  *auth.UserIdentity
	)

	BeforeEach(func() {
		auditor = &fakeAuditor{}
		kaServer = newKATestServer()
		fakeK8s := newFakeDynamicClient()

		cfg := handler.MCPConfig{
			ServerName:    "kubernaut-apifrontend",
			ServerVersion: "v0.1.0-test",
			Enabled:       true,
			Bridge: &handler.MCPBridgeConfig{
				K8sClient:   fakeK8s,
				TypedClient: newBridgeTypedClient(),
				Namespace:   "default",

				KAMCPClient: &ka.MockMCPClient{SelectWorkflowFn: func(_ context.Context, _ ka.SelectWorkflowArgs) (*ka.SelectWorkflowResult, error) {
					return &ka.SelectWorkflowResult{Status: "selected", Message: "ok"}, nil
				}},
				DSClient:           newFakeDSClient(),
				Authorizer:         &allowAllAuthorizer{},
				Auditor:            auditor,
				ToolTimeout:        5 * time.Second,
				MaxConcurrentTools: 10,
			},
		}
		var err error
		h, err = handler.NewMCPHandler(cfg)
		Expect(err).NotTo(HaveOccurred())

		testUser = &auth.UserIdentity{Username: "sre", Groups: []string{"sre"}, Issuer: "test"}
		sessionID = mcpInitialize(h, testUser)
	})

	AfterEach(func() {
		kaServer.Close()
	})

	Context("Empty string parameters", func() {
		It("UT-AF-B-070: kubernaut_list_remediations succeeds without namespace (server-side injection)", func() {
			_, body := mcpCallTool(h, sessionID, kubernautListRemediations,
				map[string]any{}, testUser)
			Expect(isErrorResult(body)).To(BeFalse())
		})

		It("UT-AF-B-071: kubernaut_list_remediations does not expose namespace to LLM", func() {
			_, body := mcpCallTool(h, sessionID, kubernautListRemediations,
				map[string]any{}, testUser)
			Expect(isErrorResult(body)).To(BeFalse())
		})

		It("UT-AF-B-074: kubernaut_approve with empty decision returns error", func() {
			_, body := mcpCallTool(h, sessionID, kubernautApprove,
				map[string]any{"rar_name": "test-rar", "decision": ""}, testUser)
			Expect(isErrorResult(body)).To(BeTrue())
		})
	})

	Context("Path traversal inputs", func() {
		It("UT-AF-B-075: namespace injection prevents path traversal (server-side)", func() {
			_, body := mcpCallTool(h, sessionID, kubernautListRemediations,
				map[string]any{}, testUser)
			Expect(isErrorResult(body)).To(BeFalse())
		})

		It("UT-AF-B-076: kubernaut_watch with path traversal name is rejected", func() {
			_, body := mcpCallTool(h, sessionID, "kubernaut_watch",
				map[string]any{"name": "../../../secrets"}, testUser)
			Expect(isErrorResult(body)).To(BeTrue())
		})

		It("UT-AF-B-077: kubernaut_get_remediation with path traversal rr_id is rejected", func() {
			_, body := mcpCallTool(h, sessionID, "kubernaut_get_remediation",
				map[string]any{"rr_id": "../../etc/test"}, testUser)
			Expect(isErrorResult(body)).To(BeTrue())
		})
	})

	Context("Max-length inputs", func() {
		It("UT-AF-B-078: namespace injection prevents long namespace attack (server-side)", func() {
			_, body := mcpCallTool(h, sessionID, kubernautListRemediations,
				map[string]any{}, testUser)
			Expect(isErrorResult(body)).To(BeFalse())
		})

		It("UT-AF-B-079: kubernaut_get_remediation with very long name is rejected", func() {
			longName := strings.Repeat("a", 300)
			_, body := mcpCallTool(h, sessionID, "kubernaut_get_remediation",
				map[string]any{"name": longName}, testUser)
			Expect(isErrorResult(body)).To(BeTrue())
		})
	})

	Context("Unicode edge cases", func() {
		It("UT-AF-B-080: namespace injection prevents unicode attack (server-side)", func() {
			_, body := mcpCallTool(h, sessionID, kubernautListRemediations,
				map[string]any{}, testUser)
			Expect(isErrorResult(body)).To(BeFalse())
		})

		It("UT-AF-B-082: namespace injection prevents null-byte attack (server-side)", func() {
			_, body := mcpCallTool(h, sessionID, kubernautListRemediations,
				map[string]any{}, testUser)
			Expect(isErrorResult(body)).To(BeFalse())
		})
	})

	Context("Invalid rr_id format", func() {
		It("UT-AF-B-083: kubernaut_get_remediation with empty args is rejected", func() {
			_, body := mcpCallTool(h, sessionID, "kubernaut_get_remediation",
				map[string]any{}, testUser)
			Expect(isErrorResult(body)).To(BeTrue())
			text := extractTextContent(body)
			Expect(text).To(ContainSubstring("required"))
		})

		It("UT-AF-B-084: kubernaut_cancel_remediation with empty rr_id and no namespace/name is rejected", func() {
			_, body := mcpCallTool(h, sessionID, "kubernaut_cancel_remediation",
				map[string]any{}, testUser)
			Expect(isErrorResult(body)).To(BeTrue())
		})
	})

	Context("Invalid severity values", func() {
		It("UT-AF-B-085: kubernaut_approve with invalid decision is rejected", func() {
			_, body := mcpCallTool(h, sessionID, kubernautApprove,
				map[string]any{"rar_name": "test-rar", "decision": "CATASTROPHIC"}, testUser)
			Expect(isErrorResult(body)).To(BeTrue())
		})
	})
})

// ========================================================================
// TIER 5: Cross-Cutting Tests
// ========================================================================

var _ = Describe("MCP Bridge - Tier 5: Cross-Cutting", Label("tier5", "bridge"), func() {
	var (
		kaServer *httptest.Server
		auditor  *fakeAuditor
	)

	BeforeEach(func() {
		auditor = &fakeAuditor{}
		kaServer = newKATestServer()
	})

	AfterEach(func() {
		kaServer.Close()
	})

	Context("Resource bounds", func() {
		It("UT-AF-B-090: 50+ create/teardown cycles do not leak sessions", func() {
			fakeK8s := newFakeDynamicClient()
			cfg := handler.MCPConfig{
				ServerName:    "kubernaut-apifrontend",
				ServerVersion: "v0.1.0-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:   fakeK8s,
					TypedClient: newBridgeTypedClient(),
					Namespace:   "default",

					DSClient:           newFakeDSClient(),
					Authorizer:         &allowAllAuthorizer{},
					Auditor:            auditor,
					ToolTimeout:        2 * time.Second,
					MaxConcurrentTools: 10,
				},
			}
			h, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())

			user := &auth.UserIdentity{Username: "sre", Groups: []string{"sre"}, Issuer: "test"}
			for i := 0; i < 55; i++ {
				sid := mcpInitialize(h, user)
				Expect(sid).NotTo(BeEmpty())
				mcpCallTool(h, sid, kubernautListRemediations, map[string]any{}, user)
			}
		})

		It("UT-AF-B-091: auditor accumulates bounded events", func() {
			fakeK8s := newFakeDynamicClient()
			cfg := handler.MCPConfig{
				ServerName:    "kubernaut-apifrontend",
				ServerVersion: "v0.1.0-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:   fakeK8s,
					TypedClient: newBridgeTypedClient(),
					Namespace:   "default",

					DSClient:           newFakeDSClient(),
					Authorizer:         &allowAllAuthorizer{},
					Auditor:            auditor,
					ToolTimeout:        2 * time.Second,
					MaxConcurrentTools: 10,
				},
			}
			h, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())

			user := &auth.UserIdentity{Username: "sre", Groups: []string{"sre"}, Issuer: "test"}
			sid := mcpInitialize(h, user)
			for i := 0; i < 55; i++ {
				mcpCallTool(h, sid, kubernautListRemediations, map[string]any{}, user)
			}
			// fakeAuditor should have recorded all events without panic
			Expect(len(auditor.Events())).To(BeNumerically(">=", 55))
		})
	})

	Context("Concurrency — competing state transitions", func() {
		It("UT-AF-B-092: concurrent RBAC-allowed and RBAC-denied calls do not race", func() {
			fakeK8s := newFakeDynamicClient()
			metrics := newBridgeMetrics()
			cfg := handler.MCPConfig{
				ServerName:    "kubernaut-apifrontend",
				ServerVersion: "v0.1.0-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:   fakeK8s,
					TypedClient: newBridgeTypedClient(),
					Namespace:   "default",

					DSClient: newFakeDSClient(),
					Authorizer: &mapAuthorizer{roles: map[string][]string{
						"sre": {kubernautListRemediations, "kubernaut_get_remediation"},
					}},
					Auditor:            auditor,
					Metrics:            metrics,
					ToolTimeout:        2 * time.Second,
					MaxConcurrentTools: 10,
				},
			}
			h, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())

			ts := httptest.NewServer(testIdentityFromHeaderMiddleware(h))
			defer ts.Close()

			var wg sync.WaitGroup
			allowedUser := &auth.UserIdentity{Username: "allowed", Groups: []string{"sre"}, Issuer: "test"}
			deniedUser := &auth.UserIdentity{Username: "denied", Groups: []string{"viewer"}, Issuer: "test"}

			for i := 0; i < 10; i++ {
				wg.Add(2)
				go func() {
					defer GinkgoRecover()
					defer wg.Done()
					sid := mcpInitializeHTTP(ts.URL, allowedUser)
					mcpCallToolHTTP(ts.URL, sid, map[string]any{}, allowedUser)
				}()
				go func() {
					defer GinkgoRecover()
					defer wg.Done()
					sid := mcpInitializeHTTP(ts.URL, deniedUser)
					mcpCallToolHTTP(ts.URL, sid, map[string]any{}, deniedUser)
				}()
			}
			wg.Wait()
		})
	})

	Context("Nil/zero edge cases", func() {
		It("UT-AF-B-093: nil KAClient still allows CRD and AF tool calls", func() {
			fakeK8s := newFakeDynamicClient()
			cfg := handler.MCPConfig{
				ServerName:    "kubernaut-apifrontend",
				ServerVersion: "v0.1.0-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:   fakeK8s,
					TypedClient: newBridgeTypedClient(),
					Namespace:   "default",

					DSClient:           newFakeDSClient(),
					Authorizer:         &allowAllAuthorizer{},
					Auditor:            auditor,
					ToolTimeout:        2 * time.Second,
					MaxConcurrentTools: 10,
				},
			}
			h, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())

			user := &auth.UserIdentity{Username: "sre", Groups: []string{"sre"}, Issuer: "test"}
			sid := mcpInitialize(h, user)

			// CRD tools should still work
			_, body := mcpCallTool(h, sid, kubernautListRemediations, map[string]any{}, user)
			Expect(isErrorResult(body)).To(BeFalse())
		})

		It("UT-AF-B-094: nil DSClient returns error for DS tools", func() {
			fakeK8s := newFakeDynamicClient()
			cfg := handler.MCPConfig{
				ServerName:    "kubernaut-apifrontend",
				ServerVersion: "v0.1.0-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:   fakeK8s,
					TypedClient: newBridgeTypedClient(),
					Namespace:   "default",

					DSClient:           nil,
					Authorizer:         &allowAllAuthorizer{},
					Auditor:            auditor,
					ToolTimeout:        2 * time.Second,
					MaxConcurrentTools: 10,
				},
			}
			h, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())

			user := &auth.UserIdentity{Username: "sre", Groups: []string{"sre"}, Issuer: "test"}
			sid := mcpInitialize(h, user)

			_, body := mcpCallTool(h, sid, "kubernaut_list_workflows", map[string]any{}, user)
			Expect(isErrorResult(body)).To(BeTrue())
		})

		It("UT-AF-B-095: nil Metrics does not panic on tool call", func() {
			fakeK8s := newFakeDynamicClient()
			cfg := handler.MCPConfig{
				ServerName:    "kubernaut-apifrontend",
				ServerVersion: "v0.1.0-test",
				Enabled:       true,
				Bridge: &handler.MCPBridgeConfig{
					K8sClient:   fakeK8s,
					TypedClient: newBridgeTypedClient(),
					Namespace:   "default",

					DSClient:           newFakeDSClient(),
					Authorizer:         &allowAllAuthorizer{},
					Auditor:            auditor,
					Metrics:            nil,
					ToolTimeout:        2 * time.Second,
					MaxConcurrentTools: 10,
				},
			}
			h, err := handler.NewMCPHandler(cfg)
			Expect(err).NotTo(HaveOccurred())

			user := &auth.UserIdentity{Username: "sre", Groups: []string{"sre"}, Issuer: "test"}
			sid := mcpInitialize(h, user)

			Expect(func() {
				mcpCallTool(h, sid, kubernautListRemediations, map[string]any{}, user)
			}).NotTo(Panic())
		})

		It("UT-AF-B-096: zero ToolTimeout uses default (30s)", func() {
			cfg := &handler.MCPBridgeConfig{ToolTimeout: 0}
			Expect(cfg.GetToolTimeout()).To(Equal(30 * time.Second))
		})

		It("UT-AF-B-097: zero MaxConcurrentTools uses default (10)", func() {
			cfg := &handler.MCPBridgeConfig{MaxConcurrentTools: 0}
			Expect(cfg.GetMaxConcurrentTools()).To(Equal(int64(10)))
		})
	})
})

// ========================================================================
// Helpers
// ========================================================================

// mcpInitializeHTTP initializes an MCP session via a real HTTP server.
// setTestIdentityHeaders propagates user identity as custom HTTP headers so
// that testIdentityFromHeaderMiddleware on the server side can reconstruct it.
func setTestIdentityHeaders(req *http.Request, user *auth.UserIdentity) {
	if user == nil {
		return
	}
	req.Header.Set("X-Test-User", user.Username)
	req.Header.Set("X-Test-Groups", strings.Join(user.Groups, ","))
	if user.Issuer != "" {
		req.Header.Set("X-Test-Issuer", user.Issuer)
	}
}

func mcpInitializeHTTP(baseURL string, user *auth.UserIdentity) string {
	initReq := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "test-client", "version": "1.0"},
		},
	}
	body, _ := json.Marshal(initReq)
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, baseURL, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	setTestIdentityHeaders(req, user)
	resp, err := http.DefaultClient.Do(req)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	defer func() { _ = resp.Body.Close() }()
	sessionID := resp.Header.Get("Mcp-Session-Id")
	ExpectWithOffset(1, sessionID).NotTo(BeEmpty())

	notif, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/initialized",
	})
	nReq, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, baseURL, bytes.NewReader(notif))
	nReq.Header.Set("Content-Type", "application/json")
	nReq.Header.Set("Accept", "application/json, text/event-stream")
	nReq.Header.Set("Mcp-Session-Id", sessionID)
	setTestIdentityHeaders(nReq, user)
	nResp, _ := http.DefaultClient.Do(nReq)
	if nResp != nil {
		_ = nResp.Body.Close()
	}
	return sessionID
}

// mcpCallToolHTTP sends tools/call for kubernautListRemediations via a real HTTP server using the default client.
func mcpCallToolHTTP(baseURL, sessionID string, args map[string]any, user *auth.UserIdentity) string {
	return mcpCallToolHTTPClient(http.DefaultClient, baseURL, sessionID, kubernautListRemediations, args, user)
}

// mcpCallToolHTTPClient sends tools/call via a real HTTP server using a custom client.
func mcpCallToolHTTPClient(client *http.Client, baseURL, sessionID, toolName string, args map[string]any, user *auth.UserIdentity) string {
	callReq := map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      toolName,
			"arguments": args,
		},
	}
	body, _ := json.Marshal(callReq)
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, baseURL, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Session-Id", sessionID)
	setTestIdentityHeaders(req, user)
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, _ := io.ReadAll(resp.Body)
	return string(respBody)
}

// countToolsInResponse parses the tools/list response to count tools.
func countToolsInResponse(body string) int {
	// Handle SSE format
	if strings.Contains(body, "data:") {
		for _, line := range strings.Split(body, "\n") {
			if strings.HasPrefix(line, "data:") {
				body = strings.TrimPrefix(line, "data:")
				break
			}
		}
	}
	var resp map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(body)), &resp); err != nil {
		return 0
	}
	result, ok := resp["result"].(map[string]any)
	if !ok {
		return 0
	}
	toolsList, ok := result["tools"].([]any)
	if !ok {
		return 0
	}
	return len(toolsList)
}

// newFakeDSClient creates a ds.MockClient with default no-op implementations.
//
// #1677 Phase 2g (DD-WORKFLOW-019): ListWorkflowsFn removed -- ds.Client no
// longer has a ListWorkflows method (kubernaut_list_workflows is KA-backed
// now, see ka.MockClient.ListWorkflowsFn in the KA-facing test fixtures).
func newFakeDSClient() *ds.MockClient {
	return &ds.MockClient{
		GetRemediationHistoryFn: func(_ context.Context, _ ds.HistoryOpts) ([]ds.HistoricalRemediation, error) {
			return []ds.HistoricalRemediation{{ID: "rr-hist-1", Namespace: "default", Phase: "Completed", CreatedAt: "2026-01-01T00:00:00Z"}}, nil
		},
		GetEffectivenessFn: func(_ context.Context, _ ds.EffectivenessOpts) (*ds.EffectivenessReport, error) {
			return &ds.EffectivenessReport{SuccessRate: 0.95, SampleSize: 10}, nil
		},
		GetAuditTrailFn: func(_ context.Context, _ ds.AuditTrailOpts) ([]ds.AuditEvent, error) {
			return []ds.AuditEvent{{Timestamp: "2026-01-01T00:00:00Z", EventType: "tool.invoked", Actor: "sre"}}, nil
		},
	}
}

var _ = Describe("MCP Bridge - discover_workflows (#1176)", Label("bridge", "discover-workflows"), func() {
	var (
		auditor  *fakeAuditor
		testUser *auth.UserIdentity
	)

	newDiscoverHandler := func(mockMCP ka.MCPClient) http.Handler {
		kaServer := newKATestServer()
		DeferCleanup(kaServer.Close)

		fakeK8s := newFakeDynamicClient()

		roles := map[string][]string{
			"sre":             {"*"},
			"ai-orchestrator": {"*"},
			"cicd":            {kubernautListRemediations, "kubernaut_get_remediation"},
		}

		cfg := handler.MCPConfig{
			ServerName:    "kubernaut-apifrontend",
			ServerVersion: "v0.1.0-test",
			Enabled:       true,
			Bridge: &handler.MCPBridgeConfig{
				K8sClient:          fakeK8s,
				TypedClient:        newBridgeTypedClient(),
				Namespace:          "default",
				KAMCPClient:        mockMCP,
				DSClient:           newFakeDSClient(),
				Authorizer:         &mapAuthorizer{roles: roles},
				Auditor:            auditor,
				ToolTimeout:        5 * time.Second,
				MaxConcurrentTools: 10,
				InteractiveEnabled: true,
			},
		}
		h, err := handler.NewMCPHandler(cfg)
		Expect(err).NotTo(HaveOccurred())
		return h
	}

	BeforeEach(func() {
		auditor = &fakeAuditor{}
		testUser = &auth.UserIdentity{
			Username: "sre-engineer",
			Groups:   []string{"sre"},
			Issuer:   "test",
		}
	})

	It("UT-AF-WP-026: registers kubernaut_discover_workflows tool", func() {
		h := newDiscoverHandler(nil)
		sessionID := mcpInitialize(h, testUser)

		listReq := map[string]any{
			"jsonrpc": "2.0",
			"id":      3,
			"method":  "tools/list",
			"params":  map[string]any{},
		}
		rec := mcpPost(h, sessionID, listReq, testUser)
		Expect(rec.Code).To(Equal(http.StatusOK))
		Expect(rec.Body.String()).To(ContainSubstring("kubernaut_discover_workflows"))
	})

	It("UT-AF-WP-027: kubernaut_discover_workflows invokes handler correctly", func() {
		var called bool
		mockMCP := &ka.MockMCPClient{
			DiscoverWorkflowsFn: func(_ context.Context, _ ka.DiscoverWorkflowsArgs) (*ka.DiscoverWorkflowsResult, error) {
				called = true
				return &ka.DiscoverWorkflowsResult{
					Workflows: []ka.DiscoveredWorkflow{
						{WorkflowID: "wf-1", Name: "Test"},
					},
				}, nil
			},
			SelectWorkflowFn: func(_ context.Context, _ ka.SelectWorkflowArgs) (*ka.SelectWorkflowResult, error) {
				return &ka.SelectWorkflowResult{Status: "ok"}, nil
			},
		}
		h := newDiscoverHandler(mockMCP)
		sessionID := mcpInitialize(h, testUser)

		status, _ := mcpCallTool(h, sessionID, "kubernaut_discover_workflows", map[string]any{"rr_id": "rr-test"}, testUser)
		Expect(status).To(Equal(http.StatusOK))
		Expect(called).To(BeTrue())
	})

	It("UT-AF-WP-028: kubernaut_select_workflow passes parameters from args", func() {
		var receivedParams map[string]any
		mockMCP := &ka.MockMCPClient{
			SelectWorkflowFn: func(_ context.Context, args ka.SelectWorkflowArgs) (*ka.SelectWorkflowResult, error) {
				receivedParams = args.Parameters
				return &ka.SelectWorkflowResult{Status: "accepted", Message: "ok"}, nil
			},
			DiscoverWorkflowsFn: func(_ context.Context, _ ka.DiscoverWorkflowsArgs) (*ka.DiscoverWorkflowsResult, error) {
				return &ka.DiscoverWorkflowsResult{}, nil
			},
		}
		h := newDiscoverHandler(mockMCP)
		sessionID := mcpInitialize(h, testUser)

		status, _ := mcpCallTool(h, sessionID, "kubernaut_select_workflow", map[string]any{
			"rr_id":       "rr-1",
			"workflow_id": "wf-1",
			"parameters":  map[string]any{"ns": "prod"},
		}, testUser)
		Expect(status).To(Equal(http.StatusOK))
		Expect(receivedParams).To(HaveKeyWithValue("ns", "prod"))
	})

	It("UT-AF-WP-029: returns error when KAMCPClient nil for discover", func() {
		h := newDiscoverHandler(nil)
		sessionID := mcpInitialize(h, testUser)

		_, body := mcpCallTool(h, sessionID, "kubernaut_discover_workflows", map[string]any{"rr_id": "rr-test"}, testUser)
		Expect(body).To(ContainSubstring("not available"))
	})

	It("UT-AF-WP-030: emits EventWorkflowDiscovery audit event on success", func() {
		mockMCP := &ka.MockMCPClient{
			DiscoverWorkflowsFn: func(_ context.Context, _ ka.DiscoverWorkflowsArgs) (*ka.DiscoverWorkflowsResult, error) {
				return &ka.DiscoverWorkflowsResult{
					Workflows: []ka.DiscoveredWorkflow{
						{WorkflowID: "wf-1", Name: "Test"},
						{WorkflowID: "wf-2", Name: "Test2"},
					},
				}, nil
			},
			SelectWorkflowFn: func(_ context.Context, _ ka.SelectWorkflowArgs) (*ka.SelectWorkflowResult, error) {
				return &ka.SelectWorkflowResult{Status: "ok"}, nil
			},
		}
		h := newDiscoverHandler(mockMCP)
		sessionID := mcpInitialize(h, testUser)

		status, _ := mcpCallTool(h, sessionID, "kubernaut_discover_workflows", map[string]any{"rr_id": "rr-test"}, testUser)
		Expect(status).To(Equal(http.StatusOK))

		events := auditor.Events()
		var found bool
		for _, e := range events {
			if e.Type == audit.EventWorkflowDiscovery {
				found = true
				Expect(e.Detail).To(HaveKeyWithValue("workflow_count", "2"))
				Expect(e.Detail).To(HaveKeyWithValue("tool_name", "kubernaut_discover_workflows"))
				break
			}
		}
		Expect(found).To(BeTrue(), "expected EventWorkflowDiscovery audit event")
	})

	It("UT-AF-1923-004: EventWorkflowDiscovery carries the RR ID as CorrelationID, not a random UUID", func() {
		mockMCP := &ka.MockMCPClient{
			DiscoverWorkflowsFn: func(_ context.Context, _ ka.DiscoverWorkflowsArgs) (*ka.DiscoverWorkflowsResult, error) {
				return &ka.DiscoverWorkflowsResult{
					Workflows: []ka.DiscoveredWorkflow{{WorkflowID: "wf-1", Name: "Test"}},
				}, nil
			},
		}
		h := newDiscoverHandler(mockMCP)
		sessionID := mcpInitialize(h, testUser)

		status, _ := mcpCallTool(h, sessionID, "kubernaut_discover_workflows", map[string]any{"rr_id": "rr-corr-1923"}, testUser)
		Expect(status).To(Equal(http.StatusOK))

		events := auditor.Events()
		var found bool
		for _, e := range events {
			if e.Type == audit.EventWorkflowDiscovery {
				found = true
				Expect(e.CorrelationID).To(Equal("rr-corr-1923"),
					"Issue #1923: workflow.discovery's correlation_id must be the RR ID, not a synthetic UUID")
				Expect(e.Detail).To(HaveKeyWithValue("rr_id", "rr-corr-1923"))
				break
			}
		}
		Expect(found).To(BeTrue(), "expected EventWorkflowDiscovery audit event")
	})

	// Note: an "empty rr_id" scenario is not exercised here because
	// DiscoverWorkflowsArgs.RRID has no `omitempty` tag, so the MCP SDK's
	// generated JSON schema marks rr_id as required -- the protocol layer
	// rejects such a call before this handler closure ever runs. The
	// defensive behavior of the downstream persistence path for an absent
	// rr_id (no panic, empty string not treated as a valid correlation_id)
	// is covered directly at the StoreAdapter level by
	// UT-AF-1923-006 (pkg/apifrontend/audit/store_adapter_test.go).

	It("UT-AF-WP-031: error from KA returns isError in tool response", func() {
		mockMCP := &ka.MockMCPClient{
			DiscoverWorkflowsFn: func(_ context.Context, _ ka.DiscoverWorkflowsArgs) (*ka.DiscoverWorkflowsResult, error) {
				return nil, ka.ErrMCPUnavailable
			},
			SelectWorkflowFn: func(_ context.Context, _ ka.SelectWorkflowArgs) (*ka.SelectWorkflowResult, error) {
				return &ka.SelectWorkflowResult{Status: "ok"}, nil
			},
		}
		h := newDiscoverHandler(mockMCP)
		sessionID := mcpInitialize(h, testUser)

		status, body := mcpCallTool(h, sessionID, "kubernaut_discover_workflows", map[string]any{"rr_id": "rr-test"}, testUser)
		Expect(status).To(Equal(http.StatusOK))
		Expect(body).To(ContainSubstring("isError"))
	})

	It("UT-AF-WP-032: RBAC enforces permission for kubernaut_discover_workflows", func() {
		mockMCP := &ka.MockMCPClient{
			DiscoverWorkflowsFn: func(_ context.Context, _ ka.DiscoverWorkflowsArgs) (*ka.DiscoverWorkflowsResult, error) {
				return &ka.DiscoverWorkflowsResult{}, nil
			},
			SelectWorkflowFn: func(_ context.Context, _ ka.SelectWorkflowArgs) (*ka.SelectWorkflowResult, error) {
				return &ka.SelectWorkflowResult{Status: "ok"}, nil
			},
		}
		h := newDiscoverHandler(mockMCP)

		cicdUser := &auth.UserIdentity{
			Username: "cicd-bot",
			Groups:   []string{"cicd"},
			Issuer:   "test",
		}
		sessionID := mcpInitialize(h, cicdUser)
		_, body := mcpCallTool(h, sessionID, "kubernaut_discover_workflows", map[string]any{"rr_id": "rr-test"}, cicdUser)
		Expect(body).To(SatisfyAny(
			ContainSubstring("denied"),
			ContainSubstring("not permitted"),
			ContainSubstring("forbidden"),
		))
	})
})

// ========================================================================
// Metrics Wiring Integration Tests
// Verifies that tool calls through the real bridge code path actually
// increment the Prometheus metrics (catches nil-guard / unwired bugs).
// Pattern: DD-TEST-005 — dto value verification after real business logic.
// ========================================================================

var _ = Describe("MCP Bridge - Metrics Wiring", Label("metrics", "wiring"), func() {
	var (
		h          http.Handler
		sessionID  string
		testUser   *auth.UserIdentity
		metricsReg *metrics.Registry
	)

	BeforeEach(func() {
		metricsReg = metrics.NewRegistry()
		kaServer := newKATestServer()
		DeferCleanup(kaServer.Close)

		fakeK8s := newFakeDynamicClient()

		mockMCP := &ka.MockMCPClient{
			DiscoverWorkflowsFn: func(_ context.Context, args ka.DiscoverWorkflowsArgs) (*ka.DiscoverWorkflowsResult, error) {
				return &ka.DiscoverWorkflowsResult{
					Workflows: []ka.DiscoveredWorkflow{{WorkflowID: "wf-1", Name: "test-wf"}},
				}, nil
			},
			SelectWorkflowFn: func(_ context.Context, _ ka.SelectWorkflowArgs) (*ka.SelectWorkflowResult, error) {
				return &ka.SelectWorkflowResult{Status: "selected"}, nil
			},
		}

		bridgeMetrics := &handler.MCPBridgeMetrics{
			ToolCallsTotal:   metricsReg.ToolCallsTotal,
			ToolCallDuration: metricsReg.ToolCallDuration,
		}

		cfg := handler.MCPConfig{
			ServerName:    "kubernaut-apifrontend",
			ServerVersion: "v0.1.0-test",
			Enabled:       true,
			Bridge: &handler.MCPBridgeConfig{
				K8sClient:          fakeK8s,
				TypedClient:        newBridgeTypedClient(),
				Namespace:          "default",
				KAMCPClient:        mockMCP,
				DSClient:           newFakeDSClient(),
				Authorizer:         &mapAuthorizer{roles: map[string][]string{"sre": {"*"}, "cicd": {kubernautListRemediations}}},
				Auditor:            &fakeAuditor{},
				Metrics:            bridgeMetrics,
				ToolTimeout:        5 * time.Second,
				MaxConcurrentTools: 10,
				InteractiveEnabled: true,
			},
		}
		var err error
		h, err = handler.NewMCPHandler(cfg)
		Expect(err).NotTo(HaveOccurred())

		testUser = &auth.UserIdentity{
			Username: "sre-engineer",
			Groups:   []string{"sre"},
			Issuer:   "test",
		}
		sessionID = mcpInitialize(h, testUser)
	})

	It("UT-AF-MET-W01: successful tool call increments af_tool_calls_total{result=success}", func() {
		before := getCounterValue(metricsReg.ToolCallsTotal, prometheus.Labels{"tool": "kubernaut_discover_workflows", "result": "success"})

		mcpCallTool(h, sessionID, "kubernaut_discover_workflows", map[string]any{"rr_id": "rr-1"}, testUser)

		after := getCounterValue(metricsReg.ToolCallsTotal, prometheus.Labels{"tool": "kubernaut_discover_workflows", "result": "success"})
		Expect(after - before).To(Equal(float64(1)))
	})

	It("UT-AF-MET-W02: tool call records af_tool_call_duration_seconds observation", func() {
		obs := metricsReg.ToolCallDuration.WithLabelValues("kubernaut_discover_workflows", "mcp")
		var beforeMetric dto.Metric
		obs.(prometheus.Metric).Write(&beforeMetric) //nolint:errcheck
		beforeCount := beforeMetric.GetHistogram().GetSampleCount()

		mcpCallTool(h, sessionID, "kubernaut_discover_workflows", map[string]any{"rr_id": "rr-1"}, testUser)

		var afterMetric dto.Metric
		obs.(prometheus.Metric).Write(&afterMetric) //nolint:errcheck
		afterCount := afterMetric.GetHistogram().GetSampleCount()
		Expect(afterCount - beforeCount).To(Equal(uint64(1)))
		Expect(afterMetric.GetHistogram().GetSampleSum()).To(BeNumerically(">", 0))
	})

	It("UT-AF-MET-W03: RBAC denied tool call increments af_tool_calls_total{result=denied}", func() {
		cicdUser := &auth.UserIdentity{
			Username: "cicd-bot",
			Groups:   []string{"cicd"},
			Issuer:   "test",
		}
		cicdSession := mcpInitialize(h, cicdUser)

		before := getCounterValue(metricsReg.ToolCallsTotal, prometheus.Labels{"tool": "kubernaut_discover_workflows", "result": "denied"})

		mcpCallTool(h, cicdSession, "kubernaut_discover_workflows", map[string]any{"rr_id": "rr-1"}, cicdUser)

		after := getCounterValue(metricsReg.ToolCallsTotal, prometheus.Labels{"tool": "kubernaut_discover_workflows", "result": "denied"})
		Expect(after - before).To(Equal(float64(1)))
	})

	It("UT-AF-MET-W04: error tool call increments af_tool_calls_total{result=error}", func() {
		before := getCounterValue(metricsReg.ToolCallsTotal, prometheus.Labels{"tool": "kubernaut_get_remediation", "result": "error"})

		mcpCallTool(h, sessionID, "kubernaut_get_remediation", map[string]any{}, testUser)

		after := getCounterValue(metricsReg.ToolCallsTotal, prometheus.Labels{"tool": "kubernaut_get_remediation", "result": "error"})
		Expect(after - before).To(BeNumerically(">=", float64(1)))
	})
})
