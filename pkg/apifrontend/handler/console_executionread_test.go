/*
Copyright 2026 Jordi Gil.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package handler_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	eav1alpha1 "github.com/jordigilh/kubernaut/api/effectivenessassessment/v1alpha1"
	rrv1alpha1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	wev1alpha1 "github.com/jordigilh/kubernaut/api/workflowexecution/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ds"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/executionread"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/handler"
	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"
)

// ─── Handler-test doubles (narrow, local to this file) ──────────────────────

type erExecutionStub struct {
	executions []wev1alpha1.WorkflowExecution
}

func (s *erExecutionStub) ListExecutions(_ context.Context, _ string, _ string) ([]wev1alpha1.WorkflowExecution, error) {
	return s.executions, nil
}

func (s *erExecutionStub) GetExecution(_ context.Context, _, name string) (*wev1alpha1.WorkflowExecution, error) {
	for i := range s.executions {
		if s.executions[i].Name == name {
			return &s.executions[i], nil
		}
	}
	return nil, nil
}

func (s *erExecutionStub) GetRequest(_ context.Context, _, name string) (*rrv1alpha1.RemediationRequest, error) {
	return nil, nil
}

func (s *erExecutionStub) GetAssessment(_ context.Context, _, _ string) (*eav1alpha1.EffectivenessAssessment, error) {
	return nil, nil
}

type erCaseStub struct {
	requests []rrv1alpha1.RemediationRequest
}

func (s *erCaseStub) GetRequest(_ context.Context, _, name string) (*rrv1alpha1.RemediationRequest, error) {
	for i := range s.requests {
		if s.requests[i].Name == name {
			return &s.requests[i], nil
		}
	}
	return nil, nil
}

type erAssessmentStub struct {
	assessments []eav1alpha1.EffectivenessAssessment
}

func (s *erAssessmentStub) GetAssessment(_ context.Context, _, name string) (*eav1alpha1.EffectivenessAssessment, error) {
	for i := range s.assessments {
		if s.assessments[i].Name == name {
			return &s.assessments[i], nil
		}
	}
	return nil, nil
}

type erEffectivenessStub struct {
	report *ds.CorrelationEffectiveness
}

func (s *erEffectivenessStub) GetCorrelationEffectiveness(_ context.Context, _ string, _ string) (*ds.CorrelationEffectiveness, error) {
	return s.report, nil
}

func erExecution(name string) *wev1alpha1.WorkflowExecution {
	return &wev1alpha1.WorkflowExecution{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         "kubernaut-system",
			UID:               types.UID("wfe-uid-" + name),
			CreationTimestamp: metav1.NewTime(time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)),
		},
		Spec: wev1alpha1.WorkflowExecutionSpec{
			RemediationRequestRef: corev1.ObjectReference{Name: "rr-alpha", Namespace: "kubernaut-system"},
			WorkflowRef: wev1alpha1.WorkflowRef{WorkflowSnapshot: sharedtypes.WorkflowSnapshot{
				WorkflowID:   "e68cd334-be72-507b-bb81-4ac21dd7bc01",
				WorkflowName: "restart-unhealthy-pods",
				ActionType:   "RestartPod",
				Version:      "1.0.7",
			}},
			TargetResource: "default/apps/v1/Deployment/web",
		},
		Status: wev1alpha1.WorkflowExecutionStatus{Phase: wev1alpha1.PhaseCompleted},
	}
}

func erRR() *rrv1alpha1.RemediationRequest {
	return &rrv1alpha1.RemediationRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "rr-alpha", Namespace: "kubernaut-system", UID: types.UID("rr-uid-alpha")},
		Status: rrv1alpha1.RemediationRequestStatus{
			OverallPhase: rrv1alpha1.PhaseCompleted,
			PhaseProgress: &rrv1alpha1.PhaseProgress{
				EffectivenessAssessmentRef: &corev1.ObjectReference{Name: "ea-alpha", Namespace: "kubernaut-system"},
			},
			CompletionStatus: &rrv1alpha1.CompletionStatus{Outcome: "Remediated"},
		},
	}
}

func erEA() *eav1alpha1.EffectivenessAssessment {
	controller := true
	return &eav1alpha1.EffectivenessAssessment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ea-alpha",
			Namespace: "kubernaut-system",
			UID:       types.UID("ea-uid-alpha"),
			// The EA creator sets a controller ownerReference to the
			// parent RR; erRR's fixture UID is rr-uid-alpha.
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "kubernaut.ai/v1alpha1",
				Kind:       "RemediationRequest",
				Name:       "rr-alpha",
				UID:        types.UID("rr-uid-alpha"),
				Controller: &controller,
			}},
		},
		Spec:   eav1alpha1.EffectivenessAssessmentSpec{CorrelationID: "rr-alpha", RemediationRequestPhase: "Verifying"},
		Status: eav1alpha1.EffectivenessAssessmentStatus{Phase: eav1alpha1.PhaseCompleted, AssessmentReason: eav1alpha1.AssessmentReasonFull},
	}
}

func newExecutionReadHandler(authorizer *clusterAuthorizerStub, auditor *clusterAuditRecorder, effectiveness *erEffectivenessStub) http.Handler {
	svc, err := executionread.NewService(executionread.Dependencies{
		Executions:    &erExecutionStub{executions: []wev1alpha1.WorkflowExecution{*erExecution("we-alpha")}},
		Cases:         &erCaseStub{requests: []rrv1alpha1.RemediationRequest{*erRR()}},
		Assessments:   &erAssessmentStub{assessments: []eav1alpha1.EffectivenessAssessment{*erEA()}},
		Effectiveness: effectiveness,
		Authorizer:    authorizer,
		Auditor:       auditor,
		Logger:        logr.Discard(),
		Namespace:     "kubernaut-system",
	})
	Expect(err).NotTo(HaveOccurred())
	return handler.NewConsoleExecutionReadHandler(svc, logr.Discard())
}

// erMux routes requests through a pattern mux so {executionID} path values
// are populated exactly as the production router does.
func erMux(handler http.Handler) *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle("GET /api/v1/console/executions", handler)
	mux.Handle("GET /api/v1/console/executions/{executionID}", handler)
	mux.Handle("GET /api/v1/console/executions/{executionID}/verification", handler)
	return mux
}

func erGet(handler http.Handler, target string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, target, http.NoBody)
	req = req.WithContext(auth.WithUserIdentity(req.Context(), &auth.UserIdentity{Username: "alice"}))
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	return recorder
}

func erGetUnauthenticated(handler http.Handler, target string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, target, http.NoBody))
	return recorder
}

func erBody(response *httptest.ResponseRecorder) map[string]any {
	body := map[string]any{}
	ExpectWithOffset(1, json.Unmarshal(response.Body.Bytes(), &body)).To(Succeed())
	return body
}

var _ = Describe("BR-API-021: Console execution-history dispatch (Issue #2766)", func() {
	var auditor *clusterAuditRecorder

	BeforeEach(func() {
		auditor = &clusterAuditRecorder{}
	})

	It("IT-AF-2766-ROUTER-001 [BR-AUTH-001]: an unauthenticated request is rejected 401 with one problem+json event", func() {
		response := erGetUnauthenticated(erMux(newExecutionReadHandler(&clusterAuthorizerStub{allow: true}, auditor, nil)), "/api/v1/console/executions")
		Expect(response.Code).To(Equal(http.StatusUnauthorized))
		Expect(response.Header().Get("Content-Type")).To(ContainSubstring("application/problem+json"))
		Expect(auditor.events).To(BeEmpty())
	})

	It("IT-AF-2766-ROUTER-002 [BR-AUTH-001, AC-6]: a denied caller receives 403 and a typed failure audit event", func() {
		response := erGet(erMux(newExecutionReadHandler(&clusterAuthorizerStub{allow: false}, auditor, nil)), "/api/v1/console/executions")
		Expect(response.Code).To(Equal(http.StatusForbidden))
		body := erBody(response)
		Expect(body).To(HaveKeyWithValue("state", "forbidden"))
		Expect(auditor.events).To(HaveLen(1))
		Expect(auditor.events[0].Type).To(Equal(audit.EventConsoleExecutionListRead))
		Expect(auditor.events[0].Detail["result_state"]).To(Equal("forbidden"))
		// #2793: no cluster dimension in the read contract, so the handler-emitted
		// audit event must not fabricate a cluster identity (AU-3; the DS
		// payload's null cluster_id is proven by the store-adapter tests).
		Expect(auditor.events[0].ClusterID).To(BeEmpty())
		Expect(auditor.events[0].Detail).NotTo(HaveKey("cluster_id"))
	})

	It("IT-AF-2766-ROUTER-003 [BR-API-021]: the list route serves the paged projection with the exact workflow filter", func() {
		mux := erMux(newExecutionReadHandler(&clusterAuthorizerStub{allow: true}, auditor, nil))
		response := erGet(mux, "/api/v1/console/executions?workflowId=e68cd334-be72-507b-bb81-4ac21dd7bc01")
		Expect(response.Code).To(Equal(http.StatusOK))
		body := erBody(response)
		Expect(body).To(HaveKeyWithValue("state", "success"))
		Expect(body).To(HaveKeyWithValue("source", "workflow-execution"))
		rows, ok := body["executions"].([]any)
		Expect(ok).To(BeTrue())
		Expect(rows).To(HaveLen(1))

		By("An invalid workflow filter never broadens to all history")
		invalid := erGet(mux, "/api/v1/console/executions?workflowId=not-a-uuid")
		Expect(invalid.Code).To(Equal(http.StatusBadRequest))
		Expect(invalid.Header().Get("Content-Type")).To(ContainSubstring("application/problem+json"))
	})

	It("IT-AF-2766-ROUTER-004 [BR-API-021]: closed query-parameter set on the list route", func() {
		mux := erMux(newExecutionReadHandler(&clusterAuthorizerStub{allow: true}, auditor, nil))
		Expect(erGet(mux, "/api/v1/console/executions?phase=Completed").Code).To(Equal(http.StatusBadRequest))
		Expect(erGet(mux, "/api/v1/console/executions?limit=0").Code).To(Equal(http.StatusBadRequest))
		Expect(erGet(mux, "/api/v1/console/executions?limit=-5").Code).To(Equal(http.StatusBadRequest))
		Expect(erGet(mux, "/api/v1/console/executions?cursor=v1:-1").Code).To(Equal(http.StatusBadRequest))
	})

	It("IT-AF-2766-ROUTER-005 [BR-API-021]: the exact execution read resolves by id and accepts no query parameters", func() {
		mux := erMux(newExecutionReadHandler(&clusterAuthorizerStub{allow: true}, auditor, nil))
		response := erGet(mux, "/api/v1/console/executions/we-alpha")
		Expect(response.Code).To(Equal(http.StatusOK))
		body := erBody(response)
		execution, ok := body["execution"].(map[string]any)
		Expect(ok).To(BeTrue())
		Expect(execution).To(HaveKeyWithValue("id", "we-alpha"))
		Expect(execution).To(HaveKeyWithValue("phase", "Completed"))

		Expect(erGet(mux, "/api/v1/console/executions/we-alpha?x=1").Code).To(Equal(http.StatusBadRequest))
		Expect(erGet(mux, "/api/v1/console/executions/we-gone").Code).To(Equal(http.StatusNotFound))
	})

	It("IT-AF-2766-ROUTER-006 [BR-API-021]: the verification read serves the separately qualified states", func() {
		score := 0.85
		mux := erMux(newExecutionReadHandler(&clusterAuthorizerStub{allow: true}, auditor, &erEffectivenessStub{report: &ds.CorrelationEffectiveness{
			Score:            &score,
			AssessmentStatus: "Full",
			ComputedAt:       &time.Time{},
		}}))
		response := erGet(mux, "/api/v1/console/executions/we-alpha/verification")
		Expect(response.Code).To(Equal(http.StatusOK))
		body := erBody(response)
		Expect(body).To(HaveKeyWithValue("execution_id", "we-alpha"))
		verification, ok := body["verification"].(map[string]any)
		Expect(ok).To(BeTrue())
		Expect(verification).To(HaveKey("lifecycle"))
		Expect(verification).To(HaveKey("application"))
		Expect(verification).To(HaveKey("assessment"))
		Expect(verification).To(HaveKey("effectiveness"))
		Expect(verification).To(HaveKey("signal"))
		Expect(verification).To(HaveKey("recovery"))

		By("The verification route is not confused with an execution named verification")
		Expect(erGet(mux, "/api/v1/console/executions/verification").Code).To(Equal(http.StatusNotFound))
	})

	It("IT-AF-2766-ROUTER-007 [BR-API-021, AU-9]: non-GET methods are rejected 405 by the method-pattern mux", func() {
		mux := erMux(newExecutionReadHandler(&clusterAuthorizerStub{allow: true}, auditor, nil))
		req := httptest.NewRequest(http.MethodPost, "/api/v1/console/executions", http.NoBody)
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, req)
		Expect(recorder.Code).To(Equal(http.StatusMethodNotAllowed))
	})

	It("IT-AF-2766-ROUTER-008 [BR-API-021, AU-9]: HEAD is rejected 405 and never performs the read", func() {
		// The Go method-pattern mux matches HEAD for GET patterns, so the
		// handler's explicit GET-only guard is the enforcement point
		// (CodeRabbit #2776).
		mux := erMux(newExecutionReadHandler(&clusterAuthorizerStub{allow: true}, auditor, nil))
		req := httptest.NewRequest(http.MethodHead, "/api/v1/console/executions", http.NoBody)
		req = req.WithContext(auth.WithUserIdentity(req.Context(), &auth.UserIdentity{Username: "alice"}))
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, req)
		Expect(recorder.Code).To(Equal(http.StatusMethodNotAllowed))
		// A HEAD request must not produce an audit read event: no read ran.
		Expect(auditor.events).To(BeEmpty())
	})
})
