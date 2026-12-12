package handler_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	atv1alpha1 "github.com/jordigilh/kubernaut/api/actiontype/v1alpha1"
	rwv1alpha1 "github.com/jordigilh/kubernaut/api/remediationworkflow/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/handler"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/metrics"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/workflowread"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type workflowSourceStub struct {
	workflows []rwv1alpha1.RemediationWorkflow
	listErr   error
}

func (s *workflowSourceStub) ListWorkflows(_ context.Context) ([]rwv1alpha1.RemediationWorkflow, error) {
	return s.workflows, s.listErr
}

func (s *workflowSourceStub) ListActionTypes(_ context.Context) ([]atv1alpha1.ActionType, error) {
	return nil, nil
}

type workflowAuthorizerStub struct {
	allowed bool
}

func (a *workflowAuthorizerStub) Check(_ context.Context, _ string, _ []string, _ string) (bool, error) {
	return a.allowed, nil
}

type workflowAuditRecorder struct {
	events []*audit.Event
}

func (r *workflowAuditRecorder) Emit(_ context.Context, event *audit.Event) {
	r.events = append(r.events, event)
}

func workflowReadRouter(authorizer *workflowAuthorizerStub, source *workflowSourceStub, recorder *workflowAuditRecorder, identity *auth.UserIdentity) (http.Handler, *int) {
	authCalls := 0
	service, err := workflowread.NewService(workflowread.Config{}, workflowread.Dependencies{
		Source: source, Authorizer: authorizer, Auditor: recorder,
	})
	Expect(err).NotTo(HaveOccurred())
	router, err := handler.NewRouter(handler.RouterConfig{
		MetricsRegistry: metrics.NewRegistry(),
		A2AHandler:      http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
		MCPHandler:      http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
		PublicRoutes: handler.PublicRouteConfig{
			AgentCardHandler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
			BackendContract:  handler.BackendContractConfig{Incarnation: testBackendIncarnation},
		},
		AuthMiddleware: func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				authCalls++
				if identity == nil {
					next.ServeHTTP(w, r)
					return
				}
				next.ServeHTTP(w, r.WithContext(auth.WithUserIdentity(r.Context(), identity)))
			})
		},
		ReadyChecker:               func() bool { return true },
		ConsoleWorkflowReadHandler: handler.NewConsoleWorkflowReadHandler(service, logrDiscard()),
	})
	Expect(err).NotTo(HaveOccurred())
	return router, &authCalls
}

func workflowReadFixture() rwv1alpha1.RemediationWorkflow {
	return rwv1alpha1.RemediationWorkflow{
		ObjectMeta: metav1.ObjectMeta{Name: "restart-pod", CreationTimestamp: metav1.NewTime(metav1.Now().Time)},
		Spec: rwv1alpha1.RemediationWorkflowSpec{
			Version:    "1.0.0",
			ActionType: "RestartPod",
			Description: rwv1alpha1.RemediationWorkflowDescription{
				What: "restarts the pod", WhenToUse: "crash loops",
				WhenNotToUse: "maintenance", Preconditions: "controller managed",
			},
		},
		Status: rwv1alpha1.RemediationWorkflowStatus{WorkflowID: "e68cd334-be72-507b-bb81-4ac21dd7bc01", CatalogStatus: "Active"},
	}
}

var _ = Describe("BR-SECURITY-016 / BR-WORKFLOW-006: Console workflow read routes (#2751)", func() {
	alice := &auth.UserIdentity{Username: "alice", Groups: []string{"sre"}}

	It("IT-AF-2751-ROUTE-001 [BR-WORKFLOW-006]: registers both catalog routes in the authenticated middleware tier", func() {
		source := &workflowSourceStub{workflows: []rwv1alpha1.RemediationWorkflow{workflowReadFixture()}}
		router, authCalls := workflowReadRouter(&workflowAuthorizerStub{allowed: true}, source, &workflowAuditRecorder{}, alice)
		for _, path := range []string{
			"/api/v1/console/workflows",
			"/api/v1/console/workflows/e68cd334-be72-507b-bb81-4ac21dd7bc01",
		} {
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, http.NoBody))
			Expect(recorder.Code).To(Equal(http.StatusOK), "route %s should dispatch and resolve", path)
		}
		Expect(*authCalls).To(Equal(2), "every catalog read must pass the authentication middleware")
	})

	It("IT-AF-2751-HTTP-001 [BR-SECURITY-016]: returns 401 when no verified identity is present", func() {
		router, _ := workflowReadRouter(&workflowAuthorizerStub{allowed: true}, &workflowSourceStub{}, &workflowAuditRecorder{}, nil)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/workflows", http.NoBody))
		Expect(recorder.Code).To(Equal(http.StatusUnauthorized))
	})

	It("IT-AF-2751-HTTP-002 [BR-WORKFLOW-006]: serves a sanitized list page for an authorized interactive user", func() {
		source := &workflowSourceStub{workflows: []rwv1alpha1.RemediationWorkflow{workflowReadFixture()}}
		router, _ := workflowReadRouter(&workflowAuthorizerStub{allowed: true}, source, &workflowAuditRecorder{}, alice)

		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/workflows", http.NoBody))
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(recorder.Header().Get("Content-Type")).To(Equal("application/json"))

		var page struct {
			State        string `json:"state"`
			ObservedAt   string `json:"observedAt"`
			Completeness string `json:"completeness"`
			Items        []struct {
				ID         string `json:"id"`
				Version    string `json:"version"`
				Name       string `json:"name"`
				ActionType struct {
					Name string `json:"name"`
				} `json:"actionType"`
				Status string `json:"status"`
			} `json:"items"`
		}
		Expect(json.Unmarshal(recorder.Body.Bytes(), &page)).To(Succeed())
		Expect(page.State).To(Equal("success"))
		Expect(page.Completeness).To(Equal("complete"))
		Expect(page.ObservedAt).ToNot(BeEmpty())
		Expect(page.Items).To(HaveLen(1))
		Expect(page.Items[0].ID).To(Equal("e68cd334-be72-507b-bb81-4ac21dd7bc01"))
		Expect(page.Items[0].Version).To(Equal("1.0.0"))
		Expect(page.Items[0].ActionType.Name).To(Equal("RestartPod"))
		Expect(page.Items[0].Status).To(Equal("Active"))
	})

	It("IT-AF-2751-HTTP-003 [BR-WORKFLOW-006]: detail resolves by the exact content-hash id alone", func() {
		source := &workflowSourceStub{workflows: []rwv1alpha1.RemediationWorkflow{workflowReadFixture()}}
		router, _ := workflowReadRouter(&workflowAuthorizerStub{allowed: true}, source, &workflowAuditRecorder{}, alice)

		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/workflows/e68cd334-be72-507b-bb81-4ac21dd7bc01", http.NoBody))
		Expect(recorder.Code).To(Equal(http.StatusOK))
		var detail struct {
			State    string `json:"state"`
			Workflow struct {
				Version      string `json:"version"`
				WhenNotToUse string `json:"whenNotToUse"`
			} `json:"workflow"`
		}
		Expect(json.Unmarshal(recorder.Body.Bytes(), &detail)).To(Succeed())
		Expect(detail.State).To(Equal("success"))
		Expect(detail.Workflow.Version).To(Equal("1.0.0"), "the version is served from the resolved record")
		Expect(detail.Workflow.WhenNotToUse).To(Equal("maintenance"))

		recorder = httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/workflows/e68cd334-be72-507b-bb81-4ac21dd7bc99", http.NoBody))
		Expect(recorder.Code).To(Equal(http.StatusNotFound), "an unknown id must never fall back to another record")
	})

	It("IT-AF-2751-HTTP-004 [BR-SECURITY-016]: denies a service-account identity with 403", func() {
		serviceAccount := &auth.UserIdentity{Username: "system:sa", IsServiceAccount: true}
		router, _ := workflowReadRouter(&workflowAuthorizerStub{allowed: true}, &workflowSourceStub{}, &workflowAuditRecorder{}, serviceAccount)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/workflows", http.NoBody))
		Expect(recorder.Code).To(Equal(http.StatusForbidden))
	})

	It("IT-AF-2751-HTTP-005 [BR-WORKFLOW-006]: rejects invalid filters with RFC 7807 400", func() {
		router, _ := workflowReadRouter(&workflowAuthorizerStub{allowed: true}, &workflowSourceStub{}, &workflowAuditRecorder{}, alice)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/workflows?status=Healthy", http.NoBody))
		Expect(recorder.Code).To(Equal(http.StatusBadRequest))
		Expect(recorder.Header().Get("Content-Type")).To(ContainSubstring("application/problem+json"))

		recorder = httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/workflows?category=pods", http.NoBody))
		Expect(recorder.Code).To(Equal(http.StatusBadRequest), "unknown query parameters must be rejected")

		recorder = httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/workflows?limit=0", http.NoBody))
		Expect(recorder.Code).To(Equal(http.StatusBadRequest), "an explicit limit below the documented minimum of 1 must be rejected")

		recorder = httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/workflows?limit=-5", http.NoBody))
		Expect(recorder.Code).To(Equal(http.StatusBadRequest))

		recorder = httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/workflows?limit=501", http.NoBody))
		Expect(recorder.Code).To(Equal(http.StatusBadRequest), "limit above the documented maximum of 500 must be rejected")

		// #2825 ratified contract (D2): a supplied-but-empty value is a
		// malformed request, never an omitted filter.
		for _, query := range []string{
			"limit=",
			"status=",
			"actionType=",
			"cursor=",
		} {
			recorder = httptest.NewRecorder()
			router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/workflows?"+query, http.NoBody))
			Expect(recorder.Code).To(Equal(http.StatusBadRequest), "supplied-but-empty %q must be rejected", query)
		}
	})

	It("IT-AF-2751-HTTP-007 [BR-WORKFLOW-006]: exact reads reject every query parameter, including legacy version links", func() {
		source := &workflowSourceStub{workflows: []rwv1alpha1.RemediationWorkflow{workflowReadFixture()}}
		router, _ := workflowReadRouter(&workflowAuthorizerStub{allowed: true}, source, &workflowAuditRecorder{}, alice)

		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/workflows/e68cd334-be72-507b-bb81-4ac21dd7bc01?category=pods", http.NoBody))
		Expect(recorder.Code).To(Equal(http.StatusBadRequest), "unknown query parameters must be rejected on exact reads too")

		// Maintainer contract change (2026-12-02): the version parameter is
		// dropped; the id is 1:1 with the stored version. Legacy ?version=
		// links hard-fail with 400 — no back-compat surface by decision.
		recorder = httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/workflows/e68cd334-be72-507b-bb81-4ac21dd7bc01?version=1.0.0", http.NoBody))
		Expect(recorder.Code).To(Equal(http.StatusBadRequest), "legacy version links must hard-fail, not resolve")
	})

	It("IT-AF-2751-HTTP-009 [BR-API-001, SI-10]: rejects malformed query encodings instead of silently dropping pairs", func() {
		router, _ := workflowReadRouter(&workflowAuthorizerStub{allowed: true}, &workflowSourceStub{}, &workflowAuditRecorder{}, alice)

		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/workflows?status=Active&status=%ZZ", http.NoBody))
		Expect(recorder.Code).To(Equal(http.StatusBadRequest), "an undecodable pair must not be silently discarded into an accepted request")

		recorder = httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/workflows/e68cd334-be72-507b-bb81-4ac21dd7bc01?category=%ZZ", http.NoBody))
		Expect(recorder.Code).To(Equal(http.StatusBadRequest))
	})

	It("IT-AF-2751-HTTP-006 [BR-WORKFLOW-006]: fails closed unavailable when the catalog source errors", func() {
		router, _ := workflowReadRouter(&workflowAuthorizerStub{allowed: true}, &workflowSourceStub{listErr: errors.New("etcd down")}, &workflowAuditRecorder{}, alice)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/workflows", http.NoBody))
		Expect(recorder.Code).To(Equal(http.StatusServiceUnavailable))
	})

	It("IT-AF-2751-HTTP-008 [BR-WORKFLOW-006]: an empty catalog page always carries an empty items array", func() {
		// Console #211's fail-closed adapter requires envelope.items to be an
		// array; an omitted key is classified as a contract mismatch, not an
		// empty catalog. The wire must therefore always emit items.
		router, _ := workflowReadRouter(&workflowAuthorizerStub{allowed: true}, &workflowSourceStub{}, &workflowAuditRecorder{}, alice)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/workflows", http.NoBody))
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(recorder.Body.String()).To(ContainSubstring(`"items":[]`))
		Expect(recorder.Body.String()).To(ContainSubstring(`"state":"empty"`))
	})

	It("IT-AF-2751-AUDIT-001 [BR-AUDIT-005, AU-2, AU-3]: emits one typed audit event per HTTP catalog read", func() {
		recorder := &workflowAuditRecorder{}
		source := &workflowSourceStub{workflows: []rwv1alpha1.RemediationWorkflow{workflowReadFixture()}}
		router, _ := workflowReadRouter(&workflowAuthorizerStub{allowed: true}, source, recorder, alice)

		router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/v1/console/workflows", http.NoBody))
		router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/v1/console/workflows/e68cd334-be72-507b-bb81-4ac21dd7bc99", http.NoBody))
		router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/v1/console/workflows?status=Healthy", http.NoBody))

		Expect(recorder.events).To(HaveLen(3))
		Expect(recorder.events[0].Type).To(Equal(audit.EventType("console.workflow_list_read")))
		Expect(recorder.events[0].UserID).To(Equal("alice"))
		Expect(recorder.events[0].Detail["result_state"]).To(Equal("success"))
		Expect(recorder.events[1].Type).To(Equal(audit.EventType("console.workflow_get_read")))
		Expect(recorder.events[1].Detail["result_state"]).To(Equal("not_found"))
		Expect(recorder.events[2].Detail["result_state"]).To(Equal("unavailable"))
		// #2793: no cluster dimension in the read contract, so the handler-emitted
		// audit events must not fabricate a cluster identity (AU-3; the DS
		// payload's null cluster_id is proven by the store-adapter tests).
		for _, event := range recorder.events {
			Expect(event.ClusterID).To(BeEmpty())
			Expect(event.Detail).NotTo(HaveKey("cluster_id"))
		}
	})
})
