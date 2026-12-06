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

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	crfakeclient "sigs.k8s.io/controller-runtime/pkg/client"
	crfakebuilder "sigs.k8s.io/controller-runtime/pkg/client/fake"

	eav1alpha1 "github.com/jordigilh/kubernaut/api/effectivenessassessment/v1alpha1"
	rrv1alpha1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	wev1alpha1 "github.com/jordigilh/kubernaut/api/workflowexecution/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/config"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/executionread"
	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"
)

const execTestNamespace = "kubernaut-system"

// execWiringFixture builds the exact-reference chain
// WorkflowExecution -> RemediationRequest -> EffectivenessAssessment.
func execWiringFixture() (*wev1alpha1.WorkflowExecution, *rrv1alpha1.RemediationRequest, *eav1alpha1.EffectivenessAssessment) {
	execution := &wev1alpha1.WorkflowExecution{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "we-wired",
			Namespace:         execTestNamespace,
			UID:               types.UID("wfe-uid-wired"),
			CreationTimestamp: metav1.NewTime(time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)),
		},
		Spec: wev1alpha1.WorkflowExecutionSpec{
			RemediationRequestRef: corev1.ObjectReference{Name: "rr-wired", Namespace: execTestNamespace},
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
	rr := &rrv1alpha1.RemediationRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "rr-wired", Namespace: execTestNamespace, UID: types.UID("rr-uid-wired")},
		Status: rrv1alpha1.RemediationRequestStatus{
			OverallPhase: rrv1alpha1.PhaseCompleted,
			PhaseProgress: &rrv1alpha1.PhaseProgress{
				EffectivenessAssessmentRef: &corev1.ObjectReference{Name: "ea-rr-wired", Namespace: execTestNamespace},
			},
			CompletionStatus: &rrv1alpha1.CompletionStatus{Outcome: "Remediated"},
		},
	}
	wiredController := true
	ea := &eav1alpha1.EffectivenessAssessment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ea-rr-wired",
			Namespace: execTestNamespace,
			UID:       types.UID("ea-uid-wired"),
			// The EA creator sets a controller ownerReference to the
			// parent RR; the RR fixture's UID is rr-uid-wired.
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "kubernaut.ai/v1alpha1",
				Kind:       "RemediationRequest",
				Name:       "rr-wired",
				UID:        types.UID("rr-uid-wired"),
				Controller: &wiredController,
			}},
		},
		Spec: eav1alpha1.EffectivenessAssessmentSpec{
			CorrelationID:           "rr-wired",
			RemediationRequestPhase: "Verifying",
		},
		Status: eav1alpha1.EffectivenessAssessmentStatus{
			Phase:            eav1alpha1.PhaseCompleted,
			AssessmentReason: eav1alpha1.AssessmentReasonFull,
		},
	}
	return execution, rr, ea
}

func execWiringScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	Expect(wev1alpha1.AddToScheme(scheme)).To(Succeed())
	Expect(rrv1alpha1.AddToScheme(scheme)).To(Succeed())
	Expect(eav1alpha1.AddToScheme(scheme)).To(Succeed())
	return scheme
}

var _ = Describe("BR-API-021/BR-CRD-001: Console execution-history production wiring (Issue #2766)", func() {
	It("IT-AF-2766-WIRING-SOURCE [BR-CRD-001]: buildExecutionReadDeps builds the CRD source from the bounded typed client", func() {
		scheme := execWiringScheme()
		fakeClient := crfakebuilder.NewClientBuilder().WithScheme(scheme).Build()
		deps := &backendDeps{k8sPolicyClient: fakeClient}

		buildExecutionReadDeps(deps, logr.Discard())

		Expect(deps.ExecutionHistorySource).NotTo(BeNil(), "the Console execution routes must have a production source")
		executions, err := deps.ExecutionHistorySource.ListExecutions(context.Background(), execTestNamespace, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(executions).To(BeEmpty())
	})

	It("IT-AF-2766-WIRING-FILTER [BR-CRD-001, DD-CRD-003]: the workflowId filter is applied server-side through the selectable CRD field", func() {
		execution, rr, ea := execWiringFixture()
		other := execution.DeepCopy()
		other.Name = "we-wired-other"
		other.Spec.RemediationRequestRef.Name = "rr-other"
		other.Spec.WorkflowRef.WorkflowID = "00000000-0000-5000-8000-000000000002"
		scheme := execWiringScheme()
		// The fake client honors custom field selectors only through a
		// matching index; the key mirrors the selector the production
		// KubernetesSource builds over the CRD's selectable field.
		client := crfakebuilder.NewClientBuilder().WithScheme(scheme).WithObjects(execution, other, rr, ea).
			WithIndex(&wev1alpha1.WorkflowExecution{}, "spec.workflowRef.workflowId", func(object crfakeclient.Object) []string {
				return []string{object.(*wev1alpha1.WorkflowExecution).Spec.WorkflowRef.WorkflowID}
			}).
			Build()

		source, err := executionread.NewKubernetesSource(client)
		Expect(err).NotTo(HaveOccurred())

		filtered, err := source.ListExecutions(context.Background(), execTestNamespace, "e68cd334-be72-507b-bb81-4ac21dd7bc01")
		Expect(err).NotTo(HaveOccurred())
		Expect(filtered).To(HaveLen(1), "the field selector bounds the traversal server-side and returns only the matching record")
		Expect(filtered[0].Name).To(Equal("we-wired"))

		unfiltered, err := source.ListExecutions(context.Background(), execTestNamespace, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(unfiltered).To(HaveLen(2), "an absent filter keeps the full-history sibling traversal")
	})

	It("IT-AF-2766-WIRING-SOURCE [BR-CRD-001]: fails closed (nil source) when the bounded typed client is unavailable", func() {
		deps := &backendDeps{}
		buildExecutionReadDeps(deps, logr.Discard())
		Expect(deps.ExecutionHistorySource).To(BeNil(), "no fallback reader may widen the execution-history read")
	})

	It("IT-AF-2766-WIRING-{LIST,GET,VERIF} [BR-CRD-001]: buildRouterConfig serves all three routes through the production construction", func() {
		execution, rr, ea := execWiringFixture()
		scheme := execWiringScheme()
		client := crfakebuilder.NewClientBuilder().WithScheme(scheme).WithObjects(execution, rr, ea).Build()

		params := testRouterBuildParams(&dualToolConsoleAuthorizer{})
		Expect(params.HDeps.Backends).NotTo(BeNil())
		params.HDeps.Cfg = &config.Config{}
		params.HDeps.Cfg.Session.Namespace = execTestNamespace
		params.HDeps.Backends.k8sPolicyClient = client
		buildExecutionReadDeps(params.HDeps.Backends, logr.Discard())
		Expect(params.HDeps.Backends.ExecutionHistorySource).NotTo(BeNil())
		params.AuthMiddleware = func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next.ServeHTTP(w, r.WithContext(auth.WithUserIdentity(r.Context(), &auth.UserIdentity{Username: "alice"})))
			})
		}
		_, router, err := buildRouterConfig(params)
		Expect(err).NotTo(HaveOccurred())

		By("List read")
		listRecorder := httptest.NewRecorder()
		router.ServeHTTP(listRecorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/executions", http.NoBody))
		Expect(listRecorder.Code).To(Equal(http.StatusOK))
		Expect(listRecorder.Body.String()).To(ContainSubstring(`"state":"success"`))
		Expect(listRecorder.Body.String()).To(ContainSubstring(`"id":"we-wired"`))
		Expect(listRecorder.Body.String()).To(ContainSubstring(`"source":"workflow-execution"`))

		By("Exact execution read")
		getRecorder := httptest.NewRecorder()
		router.ServeHTTP(getRecorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/executions/we-wired", http.NoBody))
		Expect(getRecorder.Code).To(Equal(http.StatusOK))
		Expect(getRecorder.Body.String()).To(ContainSubstring(`"workflow_id":"e68cd334-be72-507b-bb81-4ac21dd7bc01"`))
		Expect(getRecorder.Body.String()).To(ContainSubstring(`"version":"1.0.7"`))

		By("Verification read (nil-DS deployment: explicit effectiveness missing-field marker)")
		verifRecorder := httptest.NewRecorder()
		router.ServeHTTP(verifRecorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/executions/we-wired/verification", http.NoBody))
		Expect(verifRecorder.Code).To(Equal(http.StatusOK))
		Expect(verifRecorder.Body.String()).To(ContainSubstring(`"execution_id":"we-wired"`))
		Expect(verifRecorder.Body.String()).To(ContainSubstring(`"phase":"Completed"`))
		Expect(verifRecorder.Body.String()).To(ContainSubstring(`"missing_fields":["effectiveness"]`))
	})

	It("IT-AF-2766-WIRING-VERIF [BR-CRD-001]: the verification chain resolves exact references through the CRD source", func() {
		execution, rr, ea := execWiringFixture()
		scheme := execWiringScheme()
		client := crfakebuilder.NewClientBuilder().WithScheme(scheme).WithObjects(execution, rr, ea).Build()

		params := testRouterBuildParams(&dualToolConsoleAuthorizer{})
		params.HDeps.Cfg = &config.Config{}
		params.HDeps.Cfg.Session.Namespace = execTestNamespace
		params.HDeps.Backends.k8sPolicyClient = client
		buildExecutionReadDeps(params.HDeps.Backends, logr.Discard())

		handlerHTTP, err := buildConsoleExecutionReadHandler(params, logr.Discard())
		Expect(err).NotTo(HaveOccurred())
		Expect(handlerHTTP).NotTo(BeNil())
		mux := http.NewServeMux()
		mux.Handle("GET /api/v1/console/executions", handlerHTTP)
		mux.Handle("GET /api/v1/console/executions/{executionID}", handlerHTTP)
		mux.Handle("GET /api/v1/console/executions/{executionID}/verification", handlerHTTP)

		By("An execution with no EA reference on the parent RR fails closed not_found")
		noEAExecution := execution.DeepCopy()
		noEAExecution.Name = "we-no-ea"
		noEAExecution.Spec.RemediationRequestRef.Name = "rr-no-ea"
		bareRR := rr.DeepCopy()
		bareRR.Name = "rr-no-ea"
		bareRR.Status.PhaseProgress = &rrv1alpha1.PhaseProgress{}
		params.HDeps.Backends.k8sPolicyClient = crfakebuilder.NewClientBuilder().WithScheme(scheme).WithObjects(noEAExecution, bareRR).Build()
		buildExecutionReadDeps(params.HDeps.Backends, logr.Discard())
		handlerNoEA, err := buildConsoleExecutionReadHandler(params, logr.Discard())
		Expect(err).NotTo(HaveOccurred())
		muxNoEA := http.NewServeMux()
		muxNoEA.Handle("GET /api/v1/console/executions/{executionID}/verification", handlerNoEA)

		req := httptest.NewRequest(http.MethodGet, "/api/v1/console/executions/we-no-ea/verification", http.NoBody)
		req = req.WithContext(auth.WithUserIdentity(req.Context(), &auth.UserIdentity{Username: "alice"}))
		recorder := httptest.NewRecorder()
		muxNoEA.ServeHTTP(recorder, req)
		Expect(recorder.Code).To(Equal(http.StatusNotFound))
		Expect(recorder.Body.String()).To(ContainSubstring(`"state":"not_found"`))
	})
})
