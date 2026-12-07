package handler_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	aianalysisv1 "github.com/jordigilh/kubernaut/api/aianalysis/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/handler"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/metrics"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/policyread"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const consolePolicyContextPath = "/api/v1/console/policies/context"

type policyContextHTTPAuthorizer struct {
	allowed bool
}

func (a *policyContextHTTPAuthorizer) Check(context.Context, string, []string, string) (bool, error) {
	return a.allowed, nil
}

func (a *policyContextHTTPAuthorizer) CheckTarget(context.Context, string, []string, auth.TargetAccess) (bool, error) {
	return a.allowed, nil
}

type policyContextHTTPSource struct {
	configs []policyread.PolicyConfig
	err     error
}

func (s *policyContextHTTPSource) ReadPolicyContext(context.Context, string) ([]policyread.PolicyConfig, error) {
	return s.configs, s.err
}

type policyContextHTTPHistory struct {
	records []aianalysisv1.AIAnalysis
}

func (h *policyContextHTTPHistory) ListAIAnalysis(context.Context) ([]aianalysisv1.AIAnalysis, error) {
	return h.records, nil
}

func policyContextHTTPEvaluatedRecord() aianalysisv1.AIAnalysis {
	completed := metav1.NewTime(time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC))
	record := aianalysisv1.AIAnalysis{
		ObjectMeta: metav1.ObjectMeta{Name: "ai-1", CreationTimestamp: completed},
		Spec:       aianalysisv1.AIAnalysisSpec{RemediationRequestRef: corev1.ObjectReference{Name: "rr-42"}},
		Status:     aianalysisv1.AIAnalysisStatus{CompletedAt: &completed},
	}
	record.Status.Approval = &aianalysisv1.ApprovalStatus{
		ApprovalRequired: true,
		ApprovalContext: &aianalysisv1.ApprovalContext{
			PolicyEvaluation: &aianalysisv1.PolicyEvaluation{
				PolicyName:   "aianalysis.approval",
				PolicyHash:   strings.Repeat("ab", 32),
				MatchedRules: []string{"production_requires_review"},
				Decision:     aianalysisv1.PolicyDecisionManualReviewRequired,
			},
		},
	}
	record.Status.InvestigationMetadata = &aianalysisv1.InvestigationMetadata{DegradedMode: false}
	return record
}

func policyContextHTTPConfigs() []policyread.PolicyConfig {
	updated := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	return []policyread.PolicyConfig{
		{
			Type: policyread.PolicyEngineAIAnalysis, ConfigMapName: "aianalysis-policy", ConfigMapKey: "approval.rego",
			Content: []byte("package approval"), UpdatedAt: &updated, UpdatedAtSource: "managedFields",
			Threshold: &policyread.Threshold{Value: 0.8, Source: "runtime-config", Kind: "rego-approval"},
		},
		{
			Type: policyread.PolicyEngineSignalProcessing, ConfigMapName: "signalpolicy", ConfigMapKey: "policy.rego",
			Content: []byte("package signal"), UpdatedAt: &updated, UpdatedAtSource: "managedFields",
		},
	}
}

func newPolicyContextRouter(authorizer *policyContextHTTPAuthorizer, source *policyContextHTTPSource, recorder *consoleAuditRecorder, identity *auth.UserIdentity) http.Handler {
	return newPolicyContextRouterWithHistory(authorizer, source, &policyContextHTTPHistory{}, recorder, identity)
}

func newPolicyContextRouterWithHistory(authorizer *policyContextHTTPAuthorizer, source *policyContextHTTPSource, history *policyContextHTTPHistory, recorder *consoleAuditRecorder, identity *auth.UserIdentity) http.Handler {
	service, err := policyread.NewService(policyread.Config{}, policyread.Dependencies{
		PolicyContext: source,
		History:       history,
		Authorizer:    authorizer,
		Auditor:       recorder,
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
				if identity == nil {
					next.ServeHTTP(w, r)
					return
				}
				next.ServeHTTP(w, r.WithContext(auth.WithUserIdentity(r.Context(), identity)))
			})
		},
		ReadyChecker:             func() bool { return true },
		ConsolePolicyReadHandler: handler.NewConsolePolicyReadHandler(service, logr.Discard()),
	})
	Expect(err).NotTo(HaveOccurred())
	return router
}

func doPolicyContextRequest(router http.Handler, method, target string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, http.NoBody)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)
	return recorder
}

var _ = Describe("IT-AF-2772: Console policy-context read", func() {
	It("IT-AF-2772-ROUTE-001 [AC-6, SC-8]: dispatches the context route and rejects non-GET methods", func() {
		recorder := &consoleAuditRecorder{}
		router := newPolicyContextRouter(&policyContextHTTPAuthorizer{allowed: true}, &policyContextHTTPSource{configs: policyContextHTTPConfigs()}, recorder, &auth.UserIdentity{Username: "alice"})

		response := doPolicyContextRequest(router, http.MethodGet, consolePolicyContextPath)
		Expect(response.Code).To(Equal(http.StatusOK))

		post := doPolicyContextRequest(router, http.MethodPost, consolePolicyContextPath)
		Expect(post.Code).To(Equal(http.StatusMethodNotAllowed))
	})

	It("IT-AF-2772-HTTP-001 [SI-10]: serves the two-engine page without query parameters", func() {
		recorder := &consoleAuditRecorder{}
		router := newPolicyContextRouter(&policyContextHTTPAuthorizer{allowed: true}, &policyContextHTTPSource{configs: policyContextHTTPConfigs()}, recorder, &auth.UserIdentity{Username: "alice"})

		response := doPolicyContextRequest(router, http.MethodGet, consolePolicyContextPath)
		Expect(response.Code).To(Equal(http.StatusOK))
		body := decodeConsoleBody(response)
		Expect(body).To(HaveKeyWithValue("state", "success"))
		Expect(body).To(HaveKeyWithValue("source", "policy-configmaps"))
		Expect(body).To(HaveKey("engines"))
	})

	It("IT-AF-2772-HTTP-002 [SI-10]: rejects any query parameter with the RFC 9457 envelope", func() {
		router := newPolicyContextRouter(&policyContextHTTPAuthorizer{allowed: true}, &policyContextHTTPSource{configs: policyContextHTTPConfigs()}, &consoleAuditRecorder{}, &auth.UserIdentity{Username: "alice"})

		for _, target := range []string{
			consolePolicyContextPath + "?cluster_id=local",
			consolePolicyContextPath + "?x=1&x=2",
			consolePolicyContextPath + "?%zz",
		} {
			response := doPolicyContextRequest(router, http.MethodGet, target)
			Expect(response.Code).To(Equal(http.StatusBadRequest), target)
			body := decodeConsoleBody(response)
			Expect(body).To(HaveKeyWithValue("status", float64(http.StatusBadRequest)))
		}
	})

	It("IT-AF-2772-HTTP-003 [AC-6]: denied capability and service accounts get a 403 state envelope", func() {
		denied := newPolicyContextRouter(&policyContextHTTPAuthorizer{allowed: false}, &policyContextHTTPSource{configs: policyContextHTTPConfigs()}, &consoleAuditRecorder{}, &auth.UserIdentity{Username: "alice"})
		response := doPolicyContextRequest(denied, http.MethodGet, consolePolicyContextPath)
		Expect(response.Code).To(Equal(http.StatusForbidden))
		Expect(decodeConsoleBody(response)).To(HaveKeyWithValue("state", "forbidden"))

		serviceAccount := newPolicyContextRouter(&policyContextHTTPAuthorizer{allowed: true}, &policyContextHTTPSource{configs: policyContextHTTPConfigs()}, &consoleAuditRecorder{}, &auth.UserIdentity{Username: "sa", IsServiceAccount: true})
		response = doPolicyContextRequest(serviceAccount, http.MethodGet, consolePolicyContextPath)
		Expect(response.Code).To(Equal(http.StatusForbidden))
	})

	It("IT-AF-2772-HTTP-004 [ASVS V7]: a source failure is a state-only 503", func() {
		router := newPolicyContextRouter(&policyContextHTTPAuthorizer{allowed: true}, &policyContextHTTPSource{err: errors.New("configmap unavailable")}, &consoleAuditRecorder{}, &auth.UserIdentity{Username: "alice"})

		response := doPolicyContextRequest(router, http.MethodGet, consolePolicyContextPath)
		Expect(response.Code).To(Equal(http.StatusServiceUnavailable))
		body := decodeConsoleBody(response)
		Expect(body).To(HaveKeyWithValue("state", "unavailable"))
		Expect(body).NotTo(HaveKey("engines"))
	})

	It("IT-AF-2772-HTTP-005 [AU-2/AU-3]: emits exactly one typed audit event for the served read", func() {
		auditor := &consoleAuditRecorder{}
		router := newPolicyContextRouter(&policyContextHTTPAuthorizer{allowed: true}, &policyContextHTTPSource{configs: policyContextHTTPConfigs()}, auditor, &auth.UserIdentity{Username: "alice"})

		response := doPolicyContextRequest(router, http.MethodGet, consolePolicyContextPath)
		Expect(response.Code).To(Equal(http.StatusOK))
		Expect(auditor.events).To(HaveLen(1))
		Expect(auditor.events[0].Type).To(Equal(audit.EventConsolePolicyContextRead))
		Expect(auditor.events[0].UserID).To(Equal("alice"))
		Expect(auditor.events[0].Detail["result_state"]).To(Equal("success"))
		// #2793: no cluster dimension in the read contract, so the handler-emitted
		// audit event must not fabricate a cluster identity (AU-3; the DS
		// payload's null cluster_id is proven by the store-adapter tests).
		Expect(auditor.events[0].ClusterID).To(BeEmpty())
		Expect(auditor.events[0].Detail).NotTo(HaveKey("cluster_id"))
	})

	It("IT-AF-2772-HTTP-006 [AU-2/AU-3]: a 400 is audited with its true wire state", func() {
		auditor := &consoleAuditRecorder{}
		router := newPolicyContextRouter(&policyContextHTTPAuthorizer{allowed: true}, &policyContextHTTPSource{configs: policyContextHTTPConfigs()}, auditor, &auth.UserIdentity{Username: "alice"})

		response := doPolicyContextRequest(router, http.MethodGet, consolePolicyContextPath+"?limit=1")
		Expect(response.Code).To(Equal(http.StatusBadRequest))
		Expect(auditor.events).To(HaveLen(1))
		Expect(auditor.events[0].Type).To(Equal(audit.EventConsolePolicyContextRead))
		Expect(auditor.events[0].Detail["result_state"]).To(Equal("unavailable"))
	})

	It("IT-AF-2772-OPENAPI-001 [BR-API-001, SI-10]: the served page with evaluations satisfies the versioned schema and rejects undocumented fields", func() {
		doc := loadConsoleOpenAPI()
		history := &policyContextHTTPHistory{records: []aianalysisv1.AIAnalysis{policyContextHTTPEvaluatedRecord()}}
		router := newPolicyContextRouterWithHistory(&policyContextHTTPAuthorizer{allowed: true}, &policyContextHTTPSource{configs: policyContextHTTPConfigs()}, history, &consoleAuditRecorder{}, &auth.UserIdentity{Username: "alice"})

		response := doPolicyContextRequest(router, http.MethodGet, consolePolicyContextPath)
		Expect(response.Code).To(Equal(http.StatusOK))
		schema := consoleResponseSchema(doc, consolePolicyContextPath, "application/json", http.StatusOK)
		body := decodeConsoleBody(response)
		Expect(body).To(HaveKey("engines"))
		Expect(body["engines"]).To(HaveLen(2))
		Expect(schema.VisitJSON(body)).To(Succeed())

		body["undocumented_field"] = workflowUndocumentedFieldValue
		Expect(schema.VisitJSON(body)).NotTo(Succeed())
	})

	It("IT-AF-2772-OPENAPI-002 [SI-10]: the invalid-request response satisfies the documented ProblemDetail", func() {
		doc := loadConsoleOpenAPI()
		router := newPolicyContextRouter(&policyContextHTTPAuthorizer{allowed: true}, &policyContextHTTPSource{configs: policyContextHTTPConfigs()}, &consoleAuditRecorder{}, &auth.UserIdentity{Username: "alice"})

		response := doPolicyContextRequest(router, http.MethodGet, consolePolicyContextPath+"?x=1")
		Expect(response.Code).To(Equal(http.StatusBadRequest))
		schema := consoleResponseSchema(doc, consolePolicyContextPath, "application/problem+json", http.StatusBadRequest)
		Expect(schema.VisitJSON(decodeConsoleBody(response))).To(Succeed())
	})
})
