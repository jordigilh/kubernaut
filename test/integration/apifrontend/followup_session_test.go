package apifrontend_test

// followup_session_test.go proves the AF-managed terminal-remediation
// follow-up session class (#2884, BR-INTERACTIVE-012) through the
// production dispatch path: handler.NewMCPHandler with the real SAR gate
// (SubjectAccessReview against the envtest API server), the envtest K8s
// client for terminal-RR resolution, and the real #2749
// auditlifecycle.Service for CC7.2 reconstruction. Cells: IT-AF-2884-020
// (journey), 021 (session-bound routing + dispose idempotency), 022
// (fail-closed tool exclusion over the wire), 023 (reconstruction from the
// unified audit read alone). Wiring Manifest R1-R5, R7, R8
// (docs/tests/2884/IMPLEMENTATION_PLAN.md).

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auditlifecycle"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ds"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/handler"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/tools"
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
)

// itFollowupRRID is the terminal RR created for the journey.
const itFollowupRRID = "rr-it-followup-001"

// itFollowupUser holds the follow-up SAR grant through a Group binding.
var itFollowupUser = &auth.UserIdentity{
	Username: "followup-it@corp",
	Groups:   []string{"followup-sre"},
	Issuer:   "test",
}

// itFollowupAnswerer stubs the constrained LLM call (external dependency).
type itFollowupAnswerer struct {
	prompts []tools.FollowupAnswerRequest
}

func (a *itFollowupAnswerer) AnswerFollowup(_ context.Context, req tools.FollowupAnswerRequest) (tools.FollowupAnswer, error) {
	a.prompts = append(a.prompts, req)
	return tools.FollowupAnswer{Text: "The remediation completed; the crash loop was resolved."}, nil
}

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

// itFollowupDS is a ds.Client serving the correlation audit read from the
// suite's recording emitter — the same store the production timeline source
// consumes (the hard console-coupling requirement).
type itFollowupDS struct {
	recorder *recordingEmitter
}

func (c *itFollowupDS) GetRemediationHistory(context.Context, ds.HistoryOpts) ([]ds.HistoricalRemediation, error) {
	return nil, nil
}

func (c *itFollowupDS) GetEffectiveness(context.Context, ds.EffectivenessOpts) (*ds.EffectivenessReport, error) {
	return nil, nil
}

func (c *itFollowupDS) GetAuditTrail(context.Context, ds.AuditTrailOpts) ([]ds.AuditEvent, error) {
	return nil, nil
}

func (c *itFollowupDS) QueryCorrelationAuditEvents(_ context.Context, opts ds.CorrelationAuditQuery) (ds.CorrelationAuditPage, error) {
	events := c.recorder.Events()
	page := ds.CorrelationAuditPage{Limit: opts.Limit, PaginationKnown: true}
	for _, rec := range events {
		if rec.Event.CorrelationID != opts.CorrelationID {
			continue
		}
		page.Events = append(page.Events, ds.CorrelationAuditEvent{
			EventID:       string(rec.Event.Type) + "-" + rec.Event.UserID,
			Timestamp:     rec.Event.Timestamp,
			EventType:     string(rec.Event.Type),
			Action:        rec.Event.Detail["reason"],
			Outcome:       "success",
			ActorType:     "user",
			ActorID:       rec.Event.UserID,
			CorrelationID: rec.Event.CorrelationID,
		})
	}
	page.Total = len(page.Events)
	return page, nil
}

// itFollowupTimeline adapts the ds.Client correlation read to the
// tools.FollowupTimelineSource seam (production: cmd/apifrontend
// dsFollowupTimeline over the same DS read).
type itFollowupTimeline struct {
	ds *itFollowupDS
}

func (t *itFollowupTimeline) FollowupTimeline(ctx context.Context, rrID string, notAfter time.Time) ([]tools.FollowupTimelineEvent, error) {
	page, err := t.ds.QueryCorrelationAuditEvents(ctx, ds.CorrelationAuditQuery{CorrelationID: rrID, Limit: 200})
	if err != nil {
		return nil, err
	}
	events := make([]tools.FollowupTimelineEvent, 0, len(page.Events))
	for _, ev := range page.Events {
		if strings.HasPrefix(ev.EventType, "followup.") {
			continue
		}
		if !notAfter.IsZero() && ev.Timestamp.After(notAfter) {
			continue
		}
		events = append(events, tools.FollowupTimelineEvent{
			EventType:  ev.EventType,
			ActorID:    ev.ActorID,
			ObservedAt: ev.Timestamp.UTC().Format(time.RFC3339),
			Summary:    ev.Action,
		})
	}
	return events, nil
}

var _ = Describe("IT-AF-2884: follow-up session class through the production dispatch path", func() {
	var (
		h        http.Handler
		answerer *itFollowupAnswerer
		dsMock   *itFollowupDS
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
		Expect(k8sClient.Status().Update(context.Background(), rr)).To(Succeed())
	}

	buildStack := func() {
		auditRecorder.Reset()
		answerer = &itFollowupAnswerer{}
		dsMock = &itFollowupDS{recorder: auditRecorder}
		sar := auth.NewSARChecker(k8sClientset, time.Second, logr.Discard())

		h = nil
		var err error
		h, err = handler.NewMCPHandler(handler.MCPConfig{
			ServerName:    "kubernaut-apifrontend",
			ServerVersion: "v0.1.0-it",
			Enabled:       true,
			Auditor:       auditRecorder,
			SessionTimeout: 30 * time.Minute,
			Bridge: &handler.MCPBridgeConfig{
				TypedClient:        nil,
				Namespace:          defaultFixture,
				Authorizer:         sar,
				Auditor:            auditRecorder,
				Logger:             logr.Discard(),
				ToolTimeout:        2 * time.Second,
				MaxConcurrentTools: 5,
				InteractiveEnabled: true,
			},
			Followup: &handler.FollowupConfig{
				Enabled:     true,
				LifetimeCap: 4 * time.Hour,
				Resolver:    &itTerminalRRResolver{client: k8sClient, namespace: defaultFixture},
				Authorizer:  sar,
				Auditor:     auditRecorder,
				Logger:      logr.Discard(),
				QueryDeps: tools.FollowupConfig{
					K8sClient: k8sClient,
					Namespace: defaultFixture,
					Timeline:  &itFollowupTimeline{ds: dsMock},
					Answerer:  answerer,
					Auditor:   auditRecorder,
				},
			},
		})
		Expect(err).NotTo(HaveOccurred())
	}

	BeforeEach(func() {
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

	It("IT-AF-2884-020: initialize -> tools/list -> query -> dispose journey over the production stack (real SAR)", func() {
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
		Expect(auditRecorder.EventsOfType(audit.EventFollowupSessionStarted)).To(HaveLen(1))

		// tools/list exposes exactly the follow-up tool.
		listRec := postTool(sid, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list", "params": map[string]any{}})
		Expect(listRec.Code).To(Equal(http.StatusOK))
		Expect(listRec.Body.String()).To(ContainSubstring(tools.FollowupQueryToolName))
		Expect(listRec.Body.String()).NotTo(ContainSubstring("kubernaut_investigate"))

		// Query answered over the follow-up path.
		queryRec := postTool(sid, map[string]any{
			"jsonrpc": "2.0", "id": 3, "method": "tools/call",
			"params": map[string]any{
				"name":      tools.FollowupQueryToolName,
				"arguments": map[string]any{"rr_id": itFollowupRRID, "question": "what was the outcome?"},
			},
		})
		Expect(queryRec.Code).To(Equal(http.StatusOK))
		Expect(queryRec.Body.String()).To(ContainSubstring("crash loop was resolved"))
		Expect(answerer.prompts).To(HaveLen(1))
		Expect(answerer.prompts[0].ContextPrompt).To(ContainSubstring(itFollowupRRID))

		// Dispose over the production DELETE path.
		Expect(deleteSession(sid).Code).To(Equal(http.StatusNoContent))
		Eventually(func() int {
			return len(auditRecorder.EventsOfType(audit.EventFollowupSessionDisposed))
		}, 2*time.Second, 100*time.Millisecond).Should(Equal(1))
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

		// Double dispose: first 204, repeat 404, exactly one disposed event.
		Expect(deleteSession(sid).Code).To(Equal(http.StatusNoContent))
		Expect(deleteSession(sid).Code).To(Equal(http.StatusNotFound))
		Eventually(func() int {
			return len(auditRecorder.EventsOfType(audit.EventFollowupSessionDisposed))
		}, 2*time.Second, 100*time.Millisecond).Should(Equal(1))
		Consistently(func() int {
			return len(auditRecorder.EventsOfType(audit.EventFollowupSessionDisposed))
		}, 500*time.Millisecond, 100*time.Millisecond).Should(Equal(1), "no dispose-audit spam on repeated DELETE")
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

	It("IT-AF-2884-023 [CC7.2]: follow-up Q&A reconstructs from the #2749 lifecycle read alone", func() {
		sid := initializeFollowup()
		queryRec := postTool(sid, map[string]any{
			"jsonrpc": "2.0", "id": 2, "method": "tools/call",
			"params": map[string]any{
				"name":      tools.FollowupQueryToolName,
				"arguments": map[string]any{"rr_id": itFollowupRRID, "question": "what happened?"},
			},
		})
		Expect(queryRec.Code).To(Equal(http.StatusOK))
		deleteSession(sid)

		// The real #2749 service reads the same store the follow-up events
		// landed in; the transcript must reconstruct from it alone.
		svc, err := auditlifecycle.NewService(auditlifecycle.Dependencies{
			Source:     dsMock,
			Authorizer: allowAllLifecycle{},
			Auditor:    auditRecorder,
			Logger:     logr.Discard(),
		})
		Expect(err).NotTo(HaveOccurred())

		page, err := svc.Read(context.Background(), itFollowupUser.Username, itFollowupUser.Groups,
			auditlifecycle.Query{CorrelationID: itFollowupRRID, Limit: 100})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.State).To(Equal(inventory.StateSuccess))

		types := map[string]bool{}
		for _, ev := range page.Events {
			types[ev.Type] = true
		}
		Expect(types["followup.session_started"]).To(BeTrue(), "started event must reconstruct from the audit read")
		Expect(types["followup.query_received"]).To(BeTrue(), "question event must reconstruct")
		Expect(types["followup.answer_delivered"]).To(BeTrue(), "answer event must reconstruct")
		Expect(types["followup.session_disposed"]).To(BeTrue(), "dispose event must reconstruct")
	})
})

// allowAllLifecycle authorizes the reconstruction read (the IT focuses on
// the reconstruction, not the SAR gate, which IT-020 proves for real).
type allowAllLifecycle struct{}

func (allowAllLifecycle) Check(context.Context, string, []string, string) (bool, error) {
	return true, nil
}
