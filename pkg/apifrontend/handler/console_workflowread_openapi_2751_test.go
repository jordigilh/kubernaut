package handler_test

import (
	"context"
	"net/http"
	"net/http/httptest"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	atv1alpha1 "github.com/jordigilh/kubernaut/api/actiontype/v1alpha1"
	rwv1alpha1 "github.com/jordigilh/kubernaut/api/remediationworkflow/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/handler"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/metrics"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/workflowread"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// workflowUndocumentedFieldValue marks a field the contract does not declare;
// the schema check must reject it (SI-10 closed-schema proof).
const workflowUndocumentedFieldValue = "leaked"

// workflowOpenAPISource serves one complete stored record so the schema check
// covers the full projection without manufacturing fields.
type workflowOpenAPISource struct{}

func (*workflowOpenAPISource) ListWorkflows(context.Context) ([]rwv1alpha1.RemediationWorkflow, error) {
	registeredAt := metav1.NewTime(metav1.Now().Time)
	return []rwv1alpha1.RemediationWorkflow{{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "restart-pod",
			CreationTimestamp: metav1.NewTime(metav1.Now().Time),
		},
		Spec: rwv1alpha1.RemediationWorkflowSpec{
			Version:    "1.0.0",
			ActionType: "RestartPod",
			Description: rwv1alpha1.RemediationWorkflowDescription{
				What: "restarts the pod", WhenToUse: "crash loops",
				WhenNotToUse: "maintenance", Preconditions: "controller managed",
			},
		},
		Status: rwv1alpha1.RemediationWorkflowStatus{
			WorkflowID:    "e68cd334-be72-507b-bb81-4ac21dd7bc01",
			CatalogStatus: "Active",
			RegisteredAt:  &registeredAt,
		},
	}}, nil
}
func (*workflowOpenAPISource) ListActionTypes(context.Context) ([]atv1alpha1.ActionType, error) {
	return []atv1alpha1.ActionType{{
		ObjectMeta: metav1.ObjectMeta{Name: "restart-pod-at"},
		Spec: atv1alpha1.ActionTypeSpec{
			Name:        "RestartPod",
			Description: atv1alpha1.ActionTypeDescription{What: "restarts a workload pod"},
		},
	}}, nil
}

var _ = Describe("IT-AF-2751-OPENAPI: Console workflow read OpenAPI contract", func() {
	// The handler is exercised through the production router: the detail
	// route's {workflowID} path value only exists after route dispatch.
	newWorkflowReadRouter := func() http.Handler {
		service, err := workflowread.NewService(workflowread.Config{}, workflowread.Dependencies{
			Source:     &workflowOpenAPISource{},
			Authorizer: &workflowAuthorizerStub{allowed: true},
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
					next.ServeHTTP(w, r.WithContext(auth.WithUserIdentity(r.Context(), &auth.UserIdentity{Username: "alice"})))
				})
			},
			ReadyChecker:               func() bool { return true },
			ConsoleWorkflowReadHandler: handler.NewConsoleWorkflowReadHandler(service, logr.Discard()),
		})
		Expect(err).NotTo(HaveOccurred())
		return router
	}

	doWorkflowRead := func(handlerToCall http.Handler, target string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, target, http.NoBody)
		recorder := httptest.NewRecorder()
		handlerToCall.ServeHTTP(recorder, req)
		return recorder
	}

	It("IT-AF-2751-OPENAPI-001 [BR-API-001, FedRAMP SI-10]: the served catalog page satisfies the versioned schema and rejects undocumented fields", func() {
		doc := loadConsoleOpenAPI()
		readHandler := newWorkflowReadRouter()

		recorder := doWorkflowRead(readHandler, "/api/v1/console/workflows")
		Expect(recorder.Code).To(Equal(http.StatusOK))

		schema := consoleResponseSchema(doc, "/api/v1/console/workflows", "application/json", http.StatusOK)
		body := decodeConsoleBody(recorder)
		Expect(body).To(HaveKeyWithValue("state", "success"))
		Expect(body).To(HaveKeyWithValue("completeness", "complete"))
		Expect(schema.VisitJSON(body)).To(Succeed(), "the served catalog page must match the documented schema")

		// The projection is allowlisted (`additionalProperties: false`): a
		// field the contract does not declare is a violation, not an extension.
		body["undocumented_field"] = workflowUndocumentedFieldValue
		Expect(schema.VisitJSON(body)).NotTo(Succeed())
	})

	It("IT-AF-2751-OPENAPI-002 [BR-API-001, FedRAMP SI-10]: the served detail page satisfies the versioned schema", func() {
		doc := loadConsoleOpenAPI()
		readHandler := newWorkflowReadRouter()

		recorder := doWorkflowRead(readHandler, "/api/v1/console/workflows/e68cd334-be72-507b-bb81-4ac21dd7bc01?version=1.0.0")
		Expect(recorder.Code).To(Equal(http.StatusOK))

		schema := consoleResponseSchema(doc, "/api/v1/console/workflows/{workflowId}", "application/json", http.StatusOK)
		body := decodeConsoleBody(recorder)
		Expect(body).To(HaveKeyWithValue("state", "success"))
		Expect(schema.VisitJSON(body)).To(Succeed(), "the served detail page must match the documented schema")

		body["undocumented_field"] = workflowUndocumentedFieldValue
		Expect(schema.VisitJSON(body)).NotTo(Succeed())
	})

	It("IT-AF-2751-OPENAPI-003 [BR-API-001, FedRAMP SI-10]: invalid filters use the documented RFC 9457 envelope", func() {
		doc := loadConsoleOpenAPI()
		readHandler := newWorkflowReadRouter()

		recorder := doWorkflowRead(readHandler, "/api/v1/console/workflows?status=Healthy")
		Expect(recorder.Code).To(Equal(http.StatusBadRequest))

		schema := consoleResponseSchema(doc, "/api/v1/console/workflows", "application/problem+json", http.StatusBadRequest)
		body := decodeConsoleBody(recorder)
		Expect(body).To(HaveKeyWithValue("type", "about:blank"))
		Expect(body).To(HaveKeyWithValue("status", float64(http.StatusBadRequest)))
		Expect(schema.VisitJSON(body)).To(Succeed())
	})

	It("IT-AF-2751-OPENAPI-004 [BR-API-001, FedRAMP SI-10]: the not-found detail state satisfies the documented envelope", func() {
		doc := loadConsoleOpenAPI()
		readHandler := newWorkflowReadRouter()

		recorder := doWorkflowRead(readHandler, "/api/v1/console/workflows/e68cd334-be72-507b-bb81-4ac21dd7bc01?version=2.0.0")
		Expect(recorder.Code).To(Equal(http.StatusNotFound))

		schema := consoleResponseSchema(doc, "/api/v1/console/workflows/{workflowId}", "application/json", http.StatusNotFound)
		body := decodeConsoleBody(recorder)
		Expect(body).To(HaveKeyWithValue("state", "not_found"))
		Expect(schema.VisitJSON(body)).To(Succeed())
	})
})
