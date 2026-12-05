package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	aianalysisv1 "github.com/jordigilh/kubernaut/api/aianalysis/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ds"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/policyread"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type policyContextWiringAuthorizer struct {
	allowAllToolAuthorizer
}

func (policyContextWiringAuthorizer) CheckTarget(context.Context, string, []string, auth.TargetAccess) (bool, error) {
	return true, nil
}

type wiredPolicyContextSource struct{}

func (wiredPolicyContextSource) ReadPolicyContext(context.Context, string) ([]policyread.PolicyConfig, error) {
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
	}, nil
}

type wiredPolicyContextHistory struct{}

func (wiredPolicyContextHistory) ListAIAnalysis(context.Context) ([]aianalysisv1.AIAnalysis, error) {
	completed := metav1.NewTime(time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC))
	record := aianalysisv1.AIAnalysis{
		ObjectMeta: metav1.ObjectMeta{Name: "ai-1", CreationTimestamp: completed},
		Spec:       aianalysisv1.AIAnalysisSpec{RemediationRequestRef: corev1.ObjectReference{Name: "rr-42"}},
		Status:     aianalysisv1.AIAnalysisStatus{CompletedAt: &completed},
	}
	record.Status.Approval = &aianalysisv1.ApprovalStatus{
		ApprovalRequired: true,
		ApprovalContext: &aianalysisv1.ApprovalContext{PolicyEvaluation: &aianalysisv1.PolicyEvaluation{
			PolicyName: "aianalysis.approval",
			PolicyHash: "abababababababababababababababababababababababababababababababab",
			Decision:   aianalysisv1.PolicyDecisionManualReviewRequired,
		}},
	}
	record.Status.InvestigationMetadata = &aianalysisv1.InvestigationMetadata{DegradedMode: false}
	return []aianalysisv1.AIAnalysis{record}, nil
}

// stubDSClient is just enough DS wiring to register the #2749 audit-lifecycle
// route; the policy-context wiring test never calls it.
type stubDSClient struct{}

func (*stubDSClient) GetRemediationHistory(context.Context, ds.HistoryOpts) ([]ds.HistoricalRemediation, error) {
	return nil, nil
}
func (*stubDSClient) GetEffectiveness(context.Context, ds.EffectivenessOpts) (*ds.EffectivenessReport, error) {
	return nil, nil
}
func (*stubDSClient) GetAuditTrail(context.Context, ds.AuditTrailOpts) ([]ds.AuditEvent, error) {
	return nil, nil
}
func (*stubDSClient) QueryCorrelationAuditEvents(context.Context, ds.CorrelationAuditQuery) (ds.CorrelationAuditPage, error) {
	return ds.CorrelationAuditPage{}, nil
}

var _ = Describe("BR-AI-014 / BR-AI-030: Console policy-context production wiring (#2772)", func() {
	It("IT-AF-2772-WIRING-001/002 [CHECKPOINT W]: buildRouterConfig serves the policy context from backendDeps.PolicyContextSource", func() {
		params := testRouterBuildParams(&policyContextWiringAuthorizer{})
		Expect(params.HDeps.Backends).NotTo(BeNil())
		params.HDeps.Backends.PolicyContextSource = wiredPolicyContextSource{}
		params.HDeps.Backends.HistorySource = wiredPolicyContextHistory{}
		params.AuthMiddleware = func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next.ServeHTTP(w, r.WithContext(auth.WithUserIdentity(r.Context(), &auth.UserIdentity{Username: "alice"})))
			})
		}
		_, router, err := buildRouterConfig(params)
		Expect(err).NotTo(HaveOccurred())

		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/policies/context", http.NoBody))
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(recorder.Body.String()).To(ContainSubstring(`"kind":"PolicyContext"`))
		Expect(recorder.Body.String()).To(ContainSubstring(`"type":"aiAnalysis"`))
		Expect(recorder.Body.String()).To(ContainSubstring(`"type":"signalProcessing"`))
		Expect(recorder.Body.String()).To(ContainSubstring(`"revisionSource":"configMap-content"`))
	})

	It("IT-AF-2772-WIRING-003 [ASVS V7]: an unwired source fails the read closed", func() {
		params := testRouterBuildParams(&policyContextWiringAuthorizer{})
		params.HDeps.Backends.PolicyContextSource = nil
		params.HDeps.Backends.HistorySource = wiredPolicyContextHistory{}
		params.AuthMiddleware = func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next.ServeHTTP(w, r.WithContext(auth.WithUserIdentity(r.Context(), &auth.UserIdentity{Username: "alice"})))
			})
		}
		_, router, err := buildRouterConfig(params)
		Expect(err).NotTo(HaveOccurred())

		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/policies/context", http.NoBody))
		Expect(recorder.Code).To(Equal(http.StatusServiceUnavailable))
		Expect(recorder.Body.String()).To(ContainSubstring(`"state":"unavailable"`))
	})

	It("IT-AF-2772-WIRING-006 [AU-3]: links are issued only when the audit-lifecycle route is registered", func() {
		newParams := func(dsClient ds.Client) routerBuildParams {
			params := testRouterBuildParams(&policyContextWiringAuthorizer{})
			params.HDeps.Backends.PolicyContextSource = wiredPolicyContextSource{}
			params.HDeps.Backends.HistorySource = wiredPolicyContextHistory{}
			params.HDeps.Backends.DSClient = dsClient
			params.AuthMiddleware = func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					next.ServeHTTP(w, r.WithContext(auth.WithUserIdentity(r.Context(), &auth.UserIdentity{Username: "alice"})))
				})
			}
			return params
		}

		_, withDS, err := buildRouterConfig(newParams(&stubDSClient{}))
		Expect(err).NotTo(HaveOccurred())
		recorder := httptest.NewRecorder()
		withDS.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/policies/context", http.NoBody))
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(recorder.Body.String()).To(ContainSubstring(`"caseId":"rr-42"`))
		Expect(recorder.Body.String()).To(ContainSubstring(`"caseLink":"/api/v1/console/audit/lifecycle?correlation_id=rr-42"`))

		_, withoutDS, err := buildRouterConfig(newParams(nil))
		Expect(err).NotTo(HaveOccurred())
		recorder = httptest.NewRecorder()
		withoutDS.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/policies/context", http.NoBody))
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(recorder.Body.String()).To(ContainSubstring(`"caseId":"rr-42"`))
		Expect(recorder.Body.String()).NotTo(ContainSubstring(`"caseLink"`))
	})
})
