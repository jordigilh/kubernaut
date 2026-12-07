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

package executionread_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"

	eav1alpha1 "github.com/jordigilh/kubernaut/api/effectivenessassessment/v1alpha1"
	rrv1alpha1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	wev1alpha1 "github.com/jordigilh/kubernaut/api/workflowexecution/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ds"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/executionread"
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"
)

// ─── Test doubles ───────────────────────────────────────────────────────────

const testNamespace = "kubernaut-system"

type stubExecutionSource struct {
	executions       []wev1alpha1.WorkflowExecution
	listErr          error
	getErr           error
	getCalls         int
	forwardedFilters []string
}

func (s *stubExecutionSource) ListExecutions(_ context.Context, _ string, workflowID string) ([]wev1alpha1.WorkflowExecution, error) {
	s.forwardedFilters = append(s.forwardedFilters, workflowID)
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.executions, nil
}

func (s *stubExecutionSource) GetExecution(_ context.Context, _, name string) (*wev1alpha1.WorkflowExecution, error) {
	s.getCalls++
	if s.getErr != nil {
		return nil, s.getErr
	}
	for i := range s.executions {
		if s.executions[i].Name == name {
			return &s.executions[i], nil
		}
	}
	return nil, nil
}

// substitutingExecutionSource deliberately misbehaves: GetExecution returns
// its record regardless of the requested name, proving the service's
// exact-identity binding guard (defense in depth, #2757 review pattern).
type substitutingExecutionSource struct {
	record *wev1alpha1.WorkflowExecution
}

func (s *substitutingExecutionSource) ListExecutions(_ context.Context, _ string, _ string) ([]wev1alpha1.WorkflowExecution, error) {
	return nil, nil
}

func (s *substitutingExecutionSource) GetExecution(_ context.Context, _, _ string) (*wev1alpha1.WorkflowExecution, error) {
	return s.record, nil
}

type stubCaseSource struct {
	requests []rrv1alpha1.RemediationRequest
	getErr   error
}

func (s *stubCaseSource) GetRequest(_ context.Context, _, name string) (*rrv1alpha1.RemediationRequest, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	for i := range s.requests {
		if s.requests[i].Name == name {
			return &s.requests[i], nil
		}
	}
	return nil, nil
}

type stubAssessmentSource struct {
	assessments []eav1alpha1.EffectivenessAssessment
	getErr      error
}

func (s *stubAssessmentSource) GetAssessment(_ context.Context, _, name string) (*eav1alpha1.EffectivenessAssessment, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	for i := range s.assessments {
		if s.assessments[i].Name == name {
			return &s.assessments[i], nil
		}
	}
	return nil, nil
}

type stubEffectivenessSource struct {
	report *ds.CorrelationEffectiveness
	err    error
	calls  []string
	// forwardedNamespaces records the namespace scope of each call, in
	// call order alongside calls.
	forwardedNamespaces []string
}

// substitutingCaseSource deliberately misbehaves: GetRequest returns its
// record regardless of the requested name, proving the service's
// exact-identity binding guard on the parent case link.
type substitutingCaseSource struct {
	record *rrv1alpha1.RemediationRequest
}

func (s *substitutingCaseSource) GetRequest(_ context.Context, _, _ string) (*rrv1alpha1.RemediationRequest, error) {
	return s.record, nil
}

// substitutingAssessmentSource deliberately misbehaves: GetAssessment
// returns its record regardless of the requested name, proving the
// service's exact-identity binding guard on the assessment link.
type substitutingAssessmentSource struct {
	record *eav1alpha1.EffectivenessAssessment
}

func (s *substitutingAssessmentSource) GetAssessment(_ context.Context, _, _ string) (*eav1alpha1.EffectivenessAssessment, error) {
	return s.record, nil
}

func (s *stubEffectivenessSource) GetCorrelationEffectiveness(_ context.Context, correlationID, namespace string) (*ds.CorrelationEffectiveness, error) {
	s.calls = append(s.calls, correlationID)
	s.forwardedNamespaces = append(s.forwardedNamespaces, namespace)
	if s.err != nil {
		return nil, s.err
	}
	return s.report, nil
}

type stubAuthorizer struct {
	allow    bool
	err      error
	calls    int
	lastCaps []string
}

func (a *stubAuthorizer) Check(_ context.Context, _ string, _ []string, capability string) (bool, error) {
	a.calls++
	a.lastCaps = append(a.lastCaps, capability)
	return a.allow, a.err
}

type recordingAuditor struct{ events []*audit.Event }

func (r *recordingAuditor) Emit(_ context.Context, event *audit.Event) {
	r.events = append(r.events, event)
}

// ─── Fixtures ───────────────────────────────────────────────────────────────

func newExecution(name string, mutate func(*wev1alpha1.WorkflowExecution)) *wev1alpha1.WorkflowExecution {
	created := metav1.NewTime(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	execution := &wev1alpha1.WorkflowExecution{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         testNamespace,
			UID:               k8stypes.UID("wfe-uid-" + name),
			CreationTimestamp: created,
		},
		Spec: wev1alpha1.WorkflowExecutionSpec{
			RemediationRequestRef: corev1.ObjectReference{Name: "rr-" + name, Namespace: testNamespace},
			WorkflowRef: wev1alpha1.WorkflowRef{WorkflowSnapshot: sharedtypes.WorkflowSnapshot{
				WorkflowID:      "e68cd334-be72-507b-bb81-4ac21dd7bc01",
				WorkflowName:    "restart-unhealthy-pods",
				ActionType:      "RestartPod",
				Version:         "1.0.7",
				ExecutionBundle: "registry.example.com/workflows/restart-unhealthy-pods@sha256:abcd",
			}},
			TargetResource: "payment/apps/v1/Deployment/payment-api",
		},
		Status: wev1alpha1.WorkflowExecutionStatus{
			Phase:          wev1alpha1.PhaseCompleted,
			StartTime:      &metav1.Time{Time: time.Date(2026, 12, 1, 10, 0, 5, 0, time.UTC)},
			CompletionTime: &metav1.Time{Time: time.Date(2026, 12, 1, 10, 2, 5, 0, time.UTC)},
		},
	}
	if mutate != nil {
		mutate(execution)
	}
	return execution
}

func newRR(name string, mutate func(*rrv1alpha1.RemediationRequest)) *rrv1alpha1.RemediationRequest {
	rr := &rrv1alpha1.RemediationRequest{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace, UID: k8stypes.UID("rr-uid-" + name)},
		Status: rrv1alpha1.RemediationRequestStatus{
			OverallPhase: rrv1alpha1.PhaseCompleted,
			PhaseProgress: &rrv1alpha1.PhaseProgress{
				EffectivenessAssessmentRef: &corev1.ObjectReference{Name: "ea-" + name, Namespace: testNamespace},
			},
			CompletionStatus: &rrv1alpha1.CompletionStatus{Outcome: "Remediated"},
		},
	}
	if mutate != nil {
		mutate(rr)
	}
	return rr
}

func newEA(name string, mutate func(*eav1alpha1.EffectivenessAssessment)) *eav1alpha1.EffectivenessAssessment {
	score := 1.0
	// The EA creator sets a controller ownerReference to the parent RR
	// (SetControllerReference); the fixture convention "ea-<rr name>"
	// recovers the RR name and its fixture UID.
	rrName := strings.TrimPrefix(name, "ea-")
	controller := true
	ea := &eav1alpha1.EffectivenessAssessment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: testNamespace,
			UID:       k8stypes.UID("ea-uid-" + name),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "kubernaut.ai/v1alpha1",
				Kind:       "RemediationRequest",
				Name:       rrName,
				UID:        k8stypes.UID("rr-uid-" + rrName),
				Controller: &controller,
			}},
		},
		Spec: eav1alpha1.EffectivenessAssessmentSpec{
			// Ground truth: the RO creator records the parent RR name as
			// the correlation id (the fixture convention "ea-<rr name>"
			// strips the ea- prefix to recover it).
			CorrelationID:           rrName,
			RemediationRequestPhase: "Verifying",
			SignalTarget:            eav1alpha1.TargetResource{Kind: "Deployment", Name: "payment-api", Namespace: "payment", APIVersion: "apps/v1"},
			RemediationTarget:       eav1alpha1.TargetResource{Kind: "Deployment", Name: "payment-api", Namespace: "payment", APIVersion: "apps/v1"},
		},
		Status: eav1alpha1.EffectivenessAssessmentStatus{
			Phase:            eav1alpha1.PhaseCompleted,
			AssessmentReason: eav1alpha1.AssessmentReasonFull,
			CompletedAt:      &metav1.Time{Time: time.Date(2026, 12, 1, 10, 30, 0, 0, time.UTC)},
			Components: eav1alpha1.EAComponents{
				HealthAssessed:  true,
				HealthScore:     &score,
				HashComputed:    true,
				AlertAssessed:   true,
				AlertScore:      &score,
				MetricsAssessed: true,
				MetricsScore:    &score,
			},
		},
	}
	if mutate != nil {
		mutate(ea)
	}
	return ea
}

func consoleUser() *auth.UserIdentity {
	return &auth.UserIdentity{Username: "alice@example.com", Groups: []string{"console-readers"}}
}

func newService(deps executionread.Dependencies) *executionread.Service {
	deps.Logger = logr.Discard()
	if deps.Namespace == "" {
		deps.Namespace = testNamespace
	}
	service, err := executionread.NewService(deps)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return service
}

func allowAll() *stubAuthorizer {
	return &stubAuthorizer{allow: true}
}

// ─── AUTH (UT-AF-2766-AUTH-001..005) ───────────────────────────────────────

var _ = Describe("Console execution read authorization", func() {
	It("UT-AF-2766-AUTH-001 [BR-AUTH-001, AC-6]: rejects an unauthenticated caller forbidden", func() {
		service := newService(executionread.Dependencies{Authorizer: allowAll()})
		page, err := service.ListExecutions(context.Background(), nil, executionread.Filters{})
		Expect(err).To(HaveOccurred())
		Expect(executionread.StateOf(err)).To(Equal(inventory.StateForbidden))
		Expect(page.State).To(Equal(inventory.StateForbidden))
	})

	It("UT-AF-2766-AUTH-002 [BR-AUTH-001, AC-6]: rejects a service account forbidden", func() {
		service := newService(executionread.Dependencies{Authorizer: allowAll()})
		user := consoleUser()
		user.IsServiceAccount = true
		_, err := service.ListExecutions(context.Background(), user, executionread.Filters{})
		Expect(executionread.StateOf(err)).To(Equal(inventory.StateForbidden))
	})

	It("UT-AF-2766-AUTH-003 [BR-AUTH-001, AC-6]: denies a caller without the named capability forbidden", func() {
		authorizer := &stubAuthorizer{allow: false}
		service := newService(executionread.Dependencies{Authorizer: authorizer})
		_, err := service.ListExecutions(context.Background(), consoleUser(), executionread.Filters{})
		Expect(executionread.StateOf(err)).To(Equal(inventory.StateForbidden))
		Expect(authorizer.lastCaps).To(ContainElement("kubernaut_list_workflow_executions"))
	})

	It("UT-AF-2766-AUTH-004 [BR-AUTH-001]: an authorizer failure fails closed unavailable, taking precedence over a grant", func() {
		// The authorizer returns allow:true WITH an error: the error must
		// win, and no source read may run (CodeRabbit #2776).
		source := &stubExecutionSource{executions: []wev1alpha1.WorkflowExecution{*newExecution("we-demo-01", nil)}}
		authorizer := &stubAuthorizer{allow: true, err: errors.New("sar backend down")}
		service := newService(executionread.Dependencies{Executions: source, Authorizer: authorizer})
		_, err := service.GetExecution(context.Background(), consoleUser(), "we-demo-01")
		Expect(executionread.StateOf(err)).To(Equal(inventory.StateUnavailable))
		Expect(source.getCalls).To(BeZero(), "authorization failure must precede any source read")
	})

	It("UT-AF-2766-AUTH-005 [BR-AUTH-001]: a nil authorizer fails closed unavailable, never widening", func() {
		source := &stubExecutionSource{executions: []wev1alpha1.WorkflowExecution{*newExecution("we-demo-01", nil)}}
		service := newService(executionread.Dependencies{Executions: source})
		_, err := service.GetExecution(context.Background(), consoleUser(), "we-demo-01")
		Expect(executionread.StateOf(err)).To(Equal(inventory.StateUnavailable))
		Expect(source.getCalls).To(BeZero(), "the nil-authorizer failure must precede any source read")
	})
})

// ─── LIST (UT-AF-2766-LIST-001..008) ────────────────────────────────────────

var _ = Describe("Console execution list read", func() {
	It("UT-AF-2766-LIST-001 [BR-API-021]: a valid empty history returns the empty state with an always-present items array", func() {
		service := newService(executionread.Dependencies{
			Executions: &stubExecutionSource{},
			Authorizer: allowAll(),
		})
		page, err := service.ListExecutions(context.Background(), consoleUser(), executionread.Filters{})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.State).To(Equal(inventory.StateEmpty))
		Expect(page.Executions).NotTo(BeNil())
		Expect(page.Executions).To(BeEmpty())
	})

	It("UT-AF-2766-LIST-002 [BR-API-021]: projects execution identity, recorded workflow snapshot, target and phase without synthesis", func() {
		service := newService(executionread.Dependencies{
			Executions: &stubExecutionSource{executions: []wev1alpha1.WorkflowExecution{*newExecution("we-demo-01", nil)}},
			Authorizer: allowAll(),
		})
		page, err := service.ListExecutions(context.Background(), consoleUser(), executionread.Filters{})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.State).To(Equal(inventory.StateSuccess))
		Expect(page.Source).To(Equal("workflow-execution"))
		Expect(page.ObservedAt).To(BeTemporally("~", time.Now(), 2*time.Minute))
		Expect(page.Completeness).To(Equal(inventory.CompletenessComplete))
		Expect(page.Executions).To(HaveLen(1))
		row := page.Executions[0]
		Expect(row.ID).To(Equal("we-demo-01"))
		Expect(row.Namespace).To(Equal(testNamespace))
		Expect(row.Workflow.WorkflowID).To(Equal("e68cd334-be72-507b-bb81-4ac21dd7bc01"))
		Expect(row.Workflow.Version).To(Equal("1.0.7"))
		Expect(row.Workflow.WorkflowName).To(Equal("restart-unhealthy-pods"))
		Expect(row.Workflow.ActionType).To(Equal("RestartPod"))
		Expect(row.Target.Resource).To(Equal("payment/apps/v1/Deployment/payment-api"))
		Expect(row.Phase).To(Equal("Completed"))
		Expect(row.CorrelationID).To(Equal("rr-we-demo-01"))
		Expect(row.StartedAt).NotTo(BeNil())
		Expect(row.CompletedAt).NotTo(BeNil())
	})

	It("UT-AF-2766-LIST-003 [BR-API-021]: the workflow filter stays exact and filters the history", func() {
		service := newService(executionread.Dependencies{
			Executions: &stubExecutionSource{executions: []wev1alpha1.WorkflowExecution{
				*newExecution("we-demo-01", nil),
				*newExecution("we-demo-02", func(w *wev1alpha1.WorkflowExecution) {
					w.Spec.WorkflowRef.WorkflowID = "00000000-0000-5000-8000-000000000002"
				}),
			}},
			Authorizer: allowAll(),
		})
		page, err := service.ListExecutions(context.Background(), consoleUser(), executionread.Filters{WorkflowID: "e68cd334-be72-507b-bb81-4ac21dd7bc01"})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Executions).To(HaveLen(1))
		Expect(page.Executions[0].ID).To(Equal("we-demo-01"))
	})

	It("UT-AF-2766-LIST-004 [BR-API-021, SI-10]: an invalid workflow filter is rejected, never broadened to all history", func() {
		service := newService(executionread.Dependencies{
			Executions: &stubExecutionSource{executions: []wev1alpha1.WorkflowExecution{*newExecution("we-demo-01", nil)}},
			Authorizer: allowAll(),
		})
		_, err := service.ListExecutions(context.Background(), consoleUser(), executionread.Filters{WorkflowID: "not a uuid!"})
		Expect(err).To(MatchError(executionread.ErrInvalidQuery))
	})

	It("UT-AF-2766-LIST-005 [SI-10]: limit bounds are enforced", func() {
		service := newService(executionread.Dependencies{Executions: &stubExecutionSource{}, Authorizer: allowAll()})
		_, err := service.ListExecutions(context.Background(), consoleUser(), executionread.Filters{Limit: executionread.MaxLimit + 1})
		Expect(err).To(MatchError(executionread.ErrInvalidQuery))
	})

	It("UT-AF-2766-LIST-006 [BR-API-021]: cursor paging pages newest-first with drift tolerance", func() {
		executions := make([]wev1alpha1.WorkflowExecution, 0, 3)
		for i, name := range []string{"we-old", "we-mid", "we-new"} {
			executions = append(executions, *newExecution(name, func(w *wev1alpha1.WorkflowExecution) {
				w.CreationTimestamp = metav1.NewTime(time.Date(2026, 12, 1, 10, 0, i, 0, time.UTC))
			}))
		}
		service := newService(executionread.Dependencies{
			Executions: &stubExecutionSource{executions: executions},
			Authorizer: allowAll(),
		})
		page, err := service.ListExecutions(context.Background(), consoleUser(), executionread.Filters{Limit: 2})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Executions).To(HaveLen(2))
		Expect(page.Executions[0].ID).To(Equal("we-new"))
		Expect(page.Executions[1].ID).To(Equal("we-mid"))
		Expect(page.Paging.HasMore).To(BeTrue())
		Expect(page.Paging.NextCursor).NotTo(BeEmpty())

		next, err := service.ListExecutions(context.Background(), consoleUser(), executionread.Filters{Limit: 2, Cursor: page.Paging.NextCursor})
		Expect(err).NotTo(HaveOccurred())
		Expect(next.Executions).To(HaveLen(1))
		Expect(next.Executions[0].ID).To(Equal("we-old"))

		// Drift past the end is an empty success page, not an error, and
		// never reports has_more (CodeRabbit #2776: exercise an exhausted
		// cursor beyond the fixture, not a replay of the last page).
		drifted, err := service.ListExecutions(context.Background(), consoleUser(), executionread.Filters{Limit: 2, Cursor: "v1:99"})
		Expect(err).NotTo(HaveOccurred())
		Expect(drifted.State).To(Equal(inventory.StateSuccess))
		Expect(drifted.Executions).To(BeEmpty())
		Expect(drifted.Paging.HasMore).To(BeFalse())
	})

	It("UT-AF-2766-LIST-007 [BR-API-021]: unprojectable records report partial completeness, never silent shrinkage", func() {
		service := newService(executionread.Dependencies{
			Executions: &stubExecutionSource{executions: []wev1alpha1.WorkflowExecution{
				*newExecution("we-demo-01", nil),
				*newExecution("we-broken", func(w *wev1alpha1.WorkflowExecution) {
					w.Spec.WorkflowRef.WorkflowID = ""
				}),
			}},
			Authorizer: allowAll(),
		})
		page, err := service.ListExecutions(context.Background(), consoleUser(), executionread.Filters{})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Completeness).To(Equal(inventory.CompletenessPartial))
		Expect(page.Executions).To(HaveLen(1))
	})

	It("UT-AF-2766-LIST-008 [BR-API-021]: a source failure fails closed unavailable", func() {
		service := newService(executionread.Dependencies{
			Executions: &stubExecutionSource{listErr: errors.New("api server down")},
			Authorizer: allowAll(),
		})
		page, err := service.ListExecutions(context.Background(), consoleUser(), executionread.Filters{})
		Expect(err).To(HaveOccurred())
		Expect(executionread.StateOf(err)).To(Equal(inventory.StateUnavailable))
		Expect(page.State).To(Equal(inventory.StateUnavailable))
	})
})

// ─── GET (UT-AF-2766-GET-001..003) ──────────────────────────────────────────

var _ = Describe("Console execution detail read", func() {
	It("UT-AF-2766-GET-001 [BR-API-021]: resolves the exact record with sanitized structured failure", func() {
		service := newService(executionread.Dependencies{
			Executions: &stubExecutionSource{executions: []wev1alpha1.WorkflowExecution{*newExecution("we-demo-01", func(w *wev1alpha1.WorkflowExecution) {
				w.Status.Phase = wev1alpha1.PhaseFailed
				w.Status.FailureDetails = &wev1alpha1.FailureDetails{
					Reason:              wev1alpha1.FailureReasonTaskFailed,
					Message:             "task restart-pod exited 1",
					FailedTaskName:      "restart-pod",
					FailedStepName:      "kubectl-delete",
					WasExecutionFailure: true,
				}
			})}},
			Authorizer: allowAll(),
		})
		detail, err := service.GetExecution(context.Background(), consoleUser(), "we-demo-01")
		Expect(err).NotTo(HaveOccurred())
		Expect(detail.State).To(Equal(inventory.StateSuccess))
		Expect(detail.Execution.ID).To(Equal("we-demo-01"))
		Expect(detail.Execution.Phase).To(Equal("Failed"))
		Expect(detail.Execution.Failure).NotTo(BeNil())
		Expect(detail.Execution.Failure.Reason).To(Equal("TaskFailed"))
		Expect(detail.Execution.Failure.FailedTask).To(Equal("restart-pod"))
		Expect(detail.Execution.Failure.WasExecutionFailure).To(BeTrue())
		// No execution bundle, engine config, parameters or credentials:
		// the closed workflow-ref projection carries identity only.
		encodedWorkflow, err := json.Marshal(detail.Execution.Workflow)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(encodedWorkflow)).NotTo(ContainSubstring("bundle"))
		Expect(string(encodedWorkflow)).NotTo(ContainSubstring("engine"))
		Expect(string(encodedWorkflow)).NotTo(ContainSubstring("parameter"))
	})

	It("UT-AF-2766-GET-002 [BR-API-021]: an unknown reference fails closed not_found, never substituting", func() {
		service := newService(executionread.Dependencies{
			Executions: &stubExecutionSource{executions: []wev1alpha1.WorkflowExecution{*newExecution("we-demo-01", nil)}},
			Authorizer: allowAll(),
		})
		detail, err := service.GetExecution(context.Background(), consoleUser(), "we-demo-99")
		Expect(err).To(HaveOccurred())
		Expect(executionread.StateOf(err)).To(Equal(inventory.StateNotFound))
		Expect(detail.State).To(Equal(inventory.StateNotFound))
		Expect(detail.Execution.ID).To(BeEmpty())
	})

	It("UT-AF-2766-GET-003 [BR-API-021, SI-10]: a malformed reference is rejected and authorization precedes id classification (no existence oracle)", func() {
		authorizer := &stubAuthorizer{allow: false}
		service := newService(executionread.Dependencies{
			Executions: &stubExecutionSource{executions: []wev1alpha1.WorkflowExecution{*newExecution("we-demo-01", nil)}},
			Authorizer: authorizer,
		})
		_, err := service.GetExecution(context.Background(), consoleUser(), "../../etc/passwd")
		Expect(executionread.StateOf(err)).To(Equal(inventory.StateForbidden))
		Expect(authorizer.calls).To(BeNumerically(">", 0))
	})
})

// ─── VERIFICATION (UT-AF-2766-VERIF-001..008) ───────────────────────────────

var _ = Describe("Console execution verification read", func() {
	fullDeps := func() executionread.Dependencies {
		return executionread.Dependencies{
			Executions: &stubExecutionSource{executions: []wev1alpha1.WorkflowExecution{*newExecution("we-demo-01", nil)}},
			Cases:      &stubCaseSource{requests: []rrv1alpha1.RemediationRequest{*newRR("rr-we-demo-01", nil)}},
			Assessments: &stubAssessmentSource{assessments: []eav1alpha1.EffectivenessAssessment{
				*newEA("ea-rr-we-demo-01", nil),
			}},
			Effectiveness: &stubEffectivenessSource{report: &ds.CorrelationEffectiveness{
				Score:            float64Ptr(0.85),
				AssessmentStatus: "completed",
				ComputedAt:       timePtr(time.Date(2026, 12, 1, 10, 31, 0, 0, time.UTC)),
			}},
			Authorizer: allowAll(),
		}
	}

	It("UT-AF-2766-VERIF-001 [BR-API-021]: separately qualifies lifecycle, application, assessment and effectiveness states", func() {
		service := newService(fullDeps())
		detail, err := service.GetVerification(context.Background(), consoleUser(), "we-demo-01")
		Expect(err).NotTo(HaveOccurred())
		Expect(detail.State).To(Equal(inventory.StateSuccess))
		v := detail.Verification
		Expect(v).NotTo(BeNil())
		Expect(v.ExecutionID).To(Equal("we-demo-01"))
		Expect(v.CorrelationID).To(Equal("rr-we-demo-01"))
		// Lifecycle from the EA record.
		Expect(v.Lifecycle.Phase).To(Equal("Completed"))
		Expect(v.Lifecycle.AssessmentReason).To(Equal("Full"))
		// Application from the RR record.
		Expect(v.Application.OverallPhase).To(Equal("Completed"))
		Expect(v.Application.Outcome).To(Equal("Remediated"))
		// Assessment components projected, never aggregated into a total.
		Expect(v.Assessment.Components.Health.Assessed).To(BeTrue())
		Expect(*v.Assessment.Components.Health.Score).To(Equal(1.0))
		Expect(v.Assessment.Components.Alert.Assessed).To(BeTrue())
		Expect(v.Assessment.Components.Metrics.Assessed).To(BeTrue())
		// No server-side total is computed or aggregated from components
		// (screen contract: the browser never computes the total score;
		// the API must not either). The only score surfaces are the
		// per-component scores and the separately qualified DS score.
		encoded, err := json.Marshal(v.Assessment)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(encoded)).NotTo(ContainSubstring("total"))
		// Effectiveness is the nullable DS per-correlation score.
		Expect(v.Effectiveness).NotTo(BeNil())
		Expect(*v.Effectiveness.Score).To(Equal(0.85))
		Expect(v.Effectiveness.AssessmentStatus).To(Equal("completed"))
		// Signal and recovery independently supplied from EA components.
		Expect(v.Signal.Assessed).To(BeTrue())
		Expect(v.Recovery.Assessed).To(BeTrue())
	})

	It("UT-AF-2766-VERIF-002 [BR-API-021]: a DS 404 leaves the effectiveness score null without failing the read", func() {
		deps := fullDeps()
		deps.Effectiveness = &stubEffectivenessSource{}
		service := newService(deps)
		detail, err := service.GetVerification(context.Background(), consoleUser(), "we-demo-01")
		Expect(err).NotTo(HaveOccurred())
		Expect(detail.State).To(Equal(inventory.StateSuccess))
		Expect(detail.Verification.Effectiveness).To(BeNil())
		Expect(detail.MissingFields).To(ContainElement("effectiveness"))
	})

	It("UT-AF-2766-VERIF-003 [BR-API-021]: a runtime DS failure degrades to partial with an explicit missing field", func() {
		deps := fullDeps()
		deps.Effectiveness = &stubEffectivenessSource{err: errors.New("ds unreachable")}
		service := newService(deps)
		detail, err := service.GetVerification(context.Background(), consoleUser(), "we-demo-01")
		Expect(err).NotTo(HaveOccurred())
		Expect(detail.State).To(Equal(inventory.StatePartial))
		Expect(detail.Completeness).To(Equal(inventory.CompletenessPartial))
		Expect(detail.MissingFields).To(ContainElement("effectiveness"))
		Expect(detail.Verification.Lifecycle.Phase).To(Equal("Completed"))
	})

	It("UT-AF-2766-VERIF-004 [BR-API-021]: an execution without an EA reference fails closed not_found", func() {
		deps := fullDeps()
		deps.Cases = &stubCaseSource{requests: []rrv1alpha1.RemediationRequest{*newRR("rr-we-demo-01", func(rr *rrv1alpha1.RemediationRequest) {
			rr.Status.PhaseProgress = &rrv1alpha1.PhaseProgress{}
		})}}
		service := newService(deps)
		detail, err := service.GetVerification(context.Background(), consoleUser(), "we-demo-01")
		Expect(err).To(HaveOccurred())
		Expect(executionread.StateOf(err)).To(Equal(inventory.StateNotFound))
		Expect(detail.State).To(Equal(inventory.StateNotFound))
	})

	It("UT-AF-2766-VERIF-005 [BR-API-021]: a missing parent RR fails closed not_found", func() {
		deps := fullDeps()
		deps.Cases = &stubCaseSource{}
		service := newService(deps)
		_, err := service.GetVerification(context.Background(), consoleUser(), "we-demo-01")
		Expect(executionread.StateOf(err)).To(Equal(inventory.StateNotFound))
	})

	It("UT-AF-2766-VERIF-006 [BR-API-021]: in-progress EA phases are preserved verbatim", func() {
		deps := fullDeps()
		deps.Assessments = &stubAssessmentSource{assessments: []eav1alpha1.EffectivenessAssessment{
			*newEA("ea-rr-we-demo-01", func(ea *eav1alpha1.EffectivenessAssessment) {
				ea.Status.Phase = eav1alpha1.PhaseStabilizing
				ea.Status.AssessmentReason = ""
				ea.Status.CompletedAt = nil
			}),
		}}
		service := newService(deps)
		detail, err := service.GetVerification(context.Background(), consoleUser(), "we-demo-01")
		Expect(err).NotTo(HaveOccurred())
		Expect(detail.Verification.Lifecycle.Phase).To(Equal("Stabilizing"))
		Expect(detail.Verification.Lifecycle.AssessmentReason).To(BeEmpty())
	})

	It("UT-AF-2766-VERIF-007 [BR-API-021]: SpecDrift is preserved as attribution-invalid, never reported as recovery", func() {
		deps := fullDeps()
		deps.Assessments = &stubAssessmentSource{assessments: []eav1alpha1.EffectivenessAssessment{
			*newEA("ea-rr-we-demo-01", func(ea *eav1alpha1.EffectivenessAssessment) {
				ea.Status.AssessmentReason = eav1alpha1.AssessmentReasonSpecDrift
				ea.Status.Components = eav1alpha1.EAComponents{
					HashComputed:            true,
					PostRemediationSpecHash: "sha256:aaa",
					CurrentSpecHash:         "sha256:bbb",
				}
			}),
		}}
		service := newService(deps)
		detail, err := service.GetVerification(context.Background(), consoleUser(), "we-demo-01")
		Expect(err).NotTo(HaveOccurred())
		Expect(detail.Verification.Lifecycle.AssessmentReason).To(Equal("SpecDrift"))
		Expect(detail.Verification.Assessment.Components.Hash.Computed).To(BeTrue())
		Expect(detail.Verification.Assessment.Components.Hash.PostRemediationSpecHash).To(Equal("sha256:aaa"))
		Expect(detail.Verification.Assessment.Components.Hash.CurrentSpecHash).To(Equal("sha256:bbb"))
		// The hash-only fixture records no health component: the
		// projection must not fabricate recovery from the completed RR
		// (CodeRabbit #2776).
		Expect(detail.Verification.Recovery.Assessed).To(BeFalse())
		Expect(detail.Verification.Recovery.Score).To(BeNil())
		encoded, err := json.Marshal(detail.Verification.Assessment)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(encoded)).NotTo(ContainSubstring("total"))
	})

	It("UT-AF-2766-VERIF-008 [BR-API-021, AC-6]: an unknown execution fails closed and a substituted record is rejected", func() {
		deps := fullDeps()
		deps.Executions = &substitutingExecutionSource{record: newExecution("we-demo-01", nil)}
		service := newService(deps)
		_, err := service.GetVerification(context.Background(), consoleUser(), "we-demo-99")
		Expect(executionread.StateOf(err)).To(Equal(inventory.StateNotFound))
	})
})

// ─── AUDIT (UT-AF-2766-AUDIT-001..002) ──────────────────────────────────────

var _ = Describe("Console execution read audit", func() {
	It("UT-AF-2766-AUDIT-001 [BR-AUDIT-005, AU-2/AU-3]: emits exactly one typed event per read with the true wire state", func() {
		auditor := &recordingAuditor{}
		service := newService(executionread.Dependencies{
			Executions: &stubExecutionSource{executions: []wev1alpha1.WorkflowExecution{*newExecution("we-demo-01", nil)}},
			Authorizer: allowAll(),
			Auditor:    auditor,
		})
		_, err := service.GetExecution(context.Background(), consoleUser(), "we-demo-01")
		Expect(err).NotTo(HaveOccurred())
		Expect(auditor.events).To(HaveLen(1))
		event := auditor.events[0]
		Expect(event.Type).To(Equal(audit.EventConsoleExecutionGetRead))
		Expect(event.UserID).To(Equal("alice@example.com"))
		Expect(event.Detail["result_state"]).To(Equal("success"))
	})

	It("UT-AF-2766-AUDIT-002 [BR-AUDIT-005, AU-3]: filter and resource reads carry fingerprints, never raw values", func() {
		auditor := &recordingAuditor{}
		service := newService(executionread.Dependencies{
			Executions: &stubExecutionSource{executions: []wev1alpha1.WorkflowExecution{*newExecution("we-demo-01", nil)}},
			Authorizer: allowAll(),
			Auditor:    auditor,
		})
		_, err := service.ListExecutions(context.Background(), consoleUser(), executionread.Filters{WorkflowID: "e68cd334-be72-507b-bb81-4ac21dd7bc01"})
		Expect(err).NotTo(HaveOccurred())
		Expect(auditor.events).To(HaveLen(1))
		event := auditor.events[0]
		Expect(event.Type).To(Equal(audit.EventConsoleExecutionListRead))
		fingerprint := event.Detail["filter_fingerprint"]
		Expect(fingerprint).To(HavePrefix("sha256:"))
		Expect(fingerprint).NotTo(ContainSubstring("e68cd334"))
	})
})

// ─── Round-1 review gaps (UT-AF-2766-REV1-001..008) ─────────────────────────

var _ = Describe("Console execution read review-round-1 scenarios", func() {
	baseDeps := func() executionread.Dependencies {
		return executionread.Dependencies{
			Executions: &stubExecutionSource{executions: []wev1alpha1.WorkflowExecution{*newExecution("we-demo-01", nil)}},
			Cases:      &stubCaseSource{requests: []rrv1alpha1.RemediationRequest{*newRR("rr-we-demo-01", nil)}},
			Assessments: &stubAssessmentSource{assessments: []eav1alpha1.EffectivenessAssessment{
				*newEA("ea-rr-we-demo-01", nil),
			}},
			Effectiveness: &stubEffectivenessSource{},
			Authorizer:    allowAll(),
		}
	}

	It("UT-AF-2766-REV1-001 [BR-API-021]: a nil-DS deployment serves success with an explicit effectiveness missing-field", func() {
		deps := baseDeps()
		deps.Effectiveness = nil
		service := newService(deps)
		detail, err := service.GetVerification(context.Background(), consoleUser(), "we-demo-01")
		Expect(err).NotTo(HaveOccurred())
		Expect(detail.State).To(Equal(inventory.StateSuccess))
		Expect(detail.Completeness).To(Equal(inventory.CompletenessComplete))
		Expect(detail.Verification.Effectiveness).To(BeNil())
		Expect(detail.MissingFields).To(ContainElement("effectiveness"))
	})

	It("UT-AF-2766-REV1-002 [BR-API-021, AC-6]: a substituted parent RR is rejected not_found", func() {
		deps := baseDeps()
		substituted := newRR("rr-other", nil)
		deps.Cases = &substitutingCaseSource{record: substituted}
		// Supply a fully valid assessment for the substituted RR's own
		// chain (name, correlation, controller ownerRef all consistent
		// with rr-other), so the read can fail ONLY via the RR name guard
		// (CodeRabbit #2776).
		deps.Assessments = &stubAssessmentSource{assessments: []eav1alpha1.EffectivenessAssessment{*newEA("ea-rr-other", nil)}}
		service := newService(deps)
		_, err := service.GetVerification(context.Background(), consoleUser(), "we-demo-01")
		Expect(executionread.StateOf(err)).To(Equal(inventory.StateNotFound))
	})

	It("UT-AF-2766-REV1-003 [BR-API-021, AC-6]: a substituted assessment is rejected not_found", func() {
		deps := baseDeps()
		// The substituted EA keeps the wrong NAME but carries the target
		// chain's correlation and controller ownerRef, so ONLY the
		// exact-name guard can fail the read (CodeRabbit #2776;
		// REV2-001 covers the inverse correlation case).
		deps.Assessments = &substitutingAssessmentSource{record: newEA("ea-other", func(ea *eav1alpha1.EffectivenessAssessment) {
			ea.Spec.CorrelationID = "rr-we-demo-01"
			ea.OwnerReferences[0].Name = "rr-we-demo-01"
			ea.OwnerReferences[0].UID = k8stypes.UID("rr-uid-rr-we-demo-01")
		})}
		service := newService(deps)
		_, err := service.GetVerification(context.Background(), consoleUser(), "we-demo-01")
		Expect(executionread.StateOf(err)).To(Equal(inventory.StateNotFound))
	})

	It("UT-AF-2766-REV1-004 [BR-API-021, ADR-057]: a cross-namespace parent reference fails closed not_found, never widening", func() {
		deps := baseDeps()
		deps.Executions = &stubExecutionSource{executions: []wev1alpha1.WorkflowExecution{*newExecution("we-demo-01", func(w *wev1alpha1.WorkflowExecution) {
			w.Spec.RemediationRequestRef.Namespace = "foreign-namespace"
		})}}
		service := newService(deps)
		_, err := service.GetVerification(context.Background(), consoleUser(), "we-demo-01")
		Expect(executionread.StateOf(err)).To(Equal(inventory.StateNotFound))
	})

	It("UT-AF-2766-REV1-005 [BR-API-021, ADR-057]: a cross-namespace assessment reference fails closed not_found", func() {
		deps := baseDeps()
		deps.Cases = &stubCaseSource{requests: []rrv1alpha1.RemediationRequest{*newRR("rr-we-demo-01", func(rr *rrv1alpha1.RemediationRequest) {
			rr.Status.PhaseProgress.EffectivenessAssessmentRef.Namespace = "foreign-namespace"
		})}}
		service := newService(deps)
		_, err := service.GetVerification(context.Background(), consoleUser(), "we-demo-01")
		Expect(executionread.StateOf(err)).To(Equal(inventory.StateNotFound))
	})

	It("UT-AF-2766-REV1-006 [BR-AUTH-001, AC-6]: service accounts are rejected on the exact and verification reads too", func() {
		service := newService(baseDeps())
		user := consoleUser()
		user.IsServiceAccount = true
		_, err := service.GetExecution(context.Background(), user, "we-demo-01")
		Expect(executionread.StateOf(err)).To(Equal(inventory.StateForbidden))
		_, err = service.GetVerification(context.Background(), user, "we-demo-01")
		Expect(executionread.StateOf(err)).To(Equal(inventory.StateForbidden))
	})

	It("UT-AF-2766-REV1-007 [BR-API-021]: a page that is exactly full reports has_more conservatively and the next page is empty", func() {
		executions := make([]wev1alpha1.WorkflowExecution, 0, 2)
		for i, name := range []string{"we-a", "we-b"} {
			executions = append(executions, *newExecution(name, func(w *wev1alpha1.WorkflowExecution) {
				w.CreationTimestamp = metav1.NewTime(time.Date(2026, 12, 1, 10, 0, i, 0, time.UTC))
			}))
		}
		deps := baseDeps()
		deps.Executions = &stubExecutionSource{executions: executions}
		service := newService(deps)
		page, err := service.ListExecutions(context.Background(), consoleUser(), executionread.Filters{Limit: 2})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Executions).To(HaveLen(2))
		Expect(page.Paging.HasMore).To(BeTrue(), "a full page conservatively reports has_more across a re-list")
		next, err := service.ListExecutions(context.Background(), consoleUser(), executionread.Filters{Limit: 2, Cursor: page.Paging.NextCursor})
		Expect(err).NotTo(HaveOccurred())
		Expect(next.Executions).To(BeEmpty())
		Expect(next.Paging.HasMore).To(BeFalse())
		Expect(next.State).To(Equal(inventory.StateSuccess), "an exhausted cursor is drift, not an error or a first-page empty")
	})

	It("UT-AF-2766-REV1-008 [SI-10]: malformed cursors are rejected, including a supplied v1:0 and noncanonical offsets", func() {
		service := newService(baseDeps())
		for _, cursor := range []string{"v1:0", "v1:", "v1:-1", "v1:+1", "v1:1x", "v1:01", "nope"} {
			_, err := service.ListExecutions(context.Background(), consoleUser(), executionread.Filters{Cursor: cursor})
			ExpectWithOffset(1, err).To(MatchError(executionread.ErrInvalidQuery), "cursor %q must be rejected", cursor)
		}
	})

	It("UT-AF-2766-REV3-001 [BR-API-021, DD-CRD-003]: the service forwards the workflowId filter to the source seam", func() {
		source := &stubExecutionSource{executions: []wev1alpha1.WorkflowExecution{*newExecution("we-demo-01", nil)}}
		deps := baseDeps()
		deps.Executions = source
		service := newService(deps)
		_, err := service.ListExecutions(context.Background(), consoleUser(), executionread.Filters{WorkflowID: "e68cd334-be72-507b-bb81-4ac21dd7bc01"})
		Expect(err).NotTo(HaveOccurred())
		// The server-side field-selector bound traversal only happens if
		// the filter reaches the source; this is the wiring proof for the
		// bounded-traversal fix itself.
		Expect(source.forwardedFilters).To(ConsistOf("e68cd334-be72-507b-bb81-4ac21dd7bc01"))
	})

	It("UT-AF-2766-REV3-002 [BR-API-021]: a source that ignores the filter hint stays correct via the in-memory exact filter", func() {
		// Defense in depth: the seam contract does not require honoring
		// the selector, so the service-level filter must still hold.
		service := newService(baseDeps())
		page, err := service.ListExecutions(context.Background(), consoleUser(), executionread.Filters{WorkflowID: "00000000-0000-5000-8000-000000000002"})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Executions).To(BeEmpty())
	})

	It("UT-AF-2766-REV3-003 [BR-API-021]: filtered completeness is scoped to the filtered population, not the whole history", func() {
		// A hint-ignoring source returns both the matching record and an
		// unprojectable one (no recorded workflow id). The unprojectable
		// record is OUTSIDE the filtered population: the read stays
		// complete, unlike the unfiltered path which reports partial
		// (CodeRabbit #2776 round 3).
		deps := baseDeps()
		deps.Executions = &stubExecutionSource{executions: []wev1alpha1.WorkflowExecution{
			*newExecution("we-demo-01", nil),
			*newExecution("we-broken", func(w *wev1alpha1.WorkflowExecution) {
				w.Spec.WorkflowRef.WorkflowID = ""
			}),
		}}
		service := newService(deps)
		page, err := service.ListExecutions(context.Background(), consoleUser(), executionread.Filters{WorkflowID: "e68cd334-be72-507b-bb81-4ac21dd7bc01"})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Executions).To(HaveLen(1))
		Expect(page.Completeness).To(Equal(inventory.CompletenessComplete), "records outside the filtered population do not degrade completeness")

		By("The unfiltered read over the same source still reports partial")
		unfiltered, err := service.ListExecutions(context.Background(), consoleUser(), executionread.Filters{})
		Expect(err).NotTo(HaveOccurred())
		Expect(unfiltered.Completeness).To(Equal(inventory.CompletenessPartial))

		By("A filtered read with no matches in the population is a confirmed empty, complete result")
		none, err := service.ListExecutions(context.Background(), consoleUser(), executionread.Filters{WorkflowID: "00000000-0000-5000-8000-000000000009"})
		Expect(err).NotTo(HaveOccurred())
		Expect(none.State).To(Equal(inventory.StateEmpty))
		Expect(none.Completeness).To(Equal(inventory.CompletenessComplete))
	})

	It("UT-AF-2766-REV4-001 [BR-API-021]: an exact read of an execution without a recorded workflow id fails closed not_found", func() {
		// Identity qualification: the list path skips such records; the
		// exact read must not serve them as complete records with an
		// empty required snapshot id (CodeRabbit #2776).
		deps := baseDeps()
		deps.Executions = &stubExecutionSource{executions: []wev1alpha1.WorkflowExecution{*newExecution("we-demo-01", func(w *wev1alpha1.WorkflowExecution) {
			w.Spec.WorkflowRef.WorkflowID = ""
		})}}
		service := newService(deps)
		detail, err := service.GetExecution(context.Background(), consoleUser(), "we-demo-01")
		Expect(err).To(HaveOccurred())
		Expect(executionread.StateOf(err)).To(Equal(inventory.StateNotFound))
		Expect(detail.State).To(Equal(inventory.StateNotFound))
	})

	It("UT-AF-2766-REV4-002 [BR-API-021]: a recreated same-name parent RR is a broken chain, not_found", func() {
		// The execution recorded the original RR's UID; a same-name RR
		// with a different UID is a different object whose assessment
		// must never be attributed to this execution (CodeRabbit #2776).
		deps := baseDeps()
		deps.Executions = &stubExecutionSource{executions: []wev1alpha1.WorkflowExecution{*newExecution("we-demo-01", func(w *wev1alpha1.WorkflowExecution) {
			w.Spec.RemediationRequestRef.UID = k8stypes.UID("rr-uid-original")
		})}}
		recreated := newRR("rr-we-demo-01", nil)
		recreated.UID = "rr-uid-recreated"
		deps.Cases = &stubCaseSource{requests: []rrv1alpha1.RemediationRequest{*recreated}}
		service := newService(deps)
		_, err := service.GetVerification(context.Background(), consoleUser(), "we-demo-01")
		Expect(executionread.StateOf(err)).To(Equal(inventory.StateNotFound))
	})

	It("UT-AF-2766-REV4-003 [BR-API-021]: a matching recorded RR UID resolves the chain unchanged", func() {
		deps := baseDeps()
		deps.Executions = &stubExecutionSource{executions: []wev1alpha1.WorkflowExecution{*newExecution("we-demo-01", func(w *wev1alpha1.WorkflowExecution) {
			w.Spec.RemediationRequestRef.UID = k8stypes.UID("rr-uid-rr-we-demo-01")
		})}}
		service := newService(deps)
		detail, err := service.GetVerification(context.Background(), consoleUser(), "we-demo-01")
		Expect(err).NotTo(HaveOccurred())
		Expect(detail.State).To(Equal(inventory.StateSuccess))
	})

	It("UT-AF-2766-REV4-004 [BR-API-021, DD-AF-020]: list pages carry a per-page freshness marker", func() {
		service := newService(baseDeps())
		page, err := service.ListExecutions(context.Background(), consoleUser(), executionread.Filters{})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Freshness.State).To(Equal(inventory.FreshnessFresh))
		Expect(page.Freshness.AsOf).To(Equal(page.ObservedAt), "freshness.as_of is the same observation time as observed_at")
	})

	It("UT-AF-2766-REV5-001 [BR-API-021]: a stale EA from an earlier same-name RR incarnation is rejected not_found", func() {
		// The EA creator reuses an existing ea-<rr.Name> without ownership
		// checks; the controller ownerReference UID is the discriminator
		// (CodeRabbit #2776).
		deps := baseDeps()
		deps.Assessments = &stubAssessmentSource{assessments: []eav1alpha1.EffectivenessAssessment{
			*newEA("ea-rr-we-demo-01", func(ea *eav1alpha1.EffectivenessAssessment) {
				ea.OwnerReferences[0].UID = k8stypes.UID("rr-uid-old-incarnation")
			}),
		}}
		service := newService(deps)
		_, err := service.GetVerification(context.Background(), consoleUser(), "we-demo-01")
		Expect(executionread.StateOf(err)).To(Equal(inventory.StateNotFound))
	})

	It("UT-AF-2766-REV5-002 [BR-API-021]: an EA without a controller ownerReference fails closed not_found", func() {
		deps := baseDeps()
		deps.Assessments = &stubAssessmentSource{assessments: []eav1alpha1.EffectivenessAssessment{
			*newEA("ea-rr-we-demo-01", func(ea *eav1alpha1.EffectivenessAssessment) {
				ea.OwnerReferences = nil
			}),
		}}
		service := newService(deps)
		_, err := service.GetVerification(context.Background(), consoleUser(), "we-demo-01")
		Expect(executionread.StateOf(err)).To(Equal(inventory.StateNotFound))
	})

	It("UT-AF-2766-REV5-003 [BR-API-021]: the DS effectiveness query is scoped to the resolved RR's namespace", func() {
		// RR names are unique only within a namespace; the DS event query
		// must be scoped so a same-name request in another namespace
		// cannot pollute the score (CodeRabbit #2776).
		source := &stubEffectivenessSource{}
		deps := baseDeps()
		deps.Effectiveness = source
		service := newService(deps)
		_, err := service.GetVerification(context.Background(), consoleUser(), "we-demo-01")
		Expect(err).NotTo(HaveOccurred())
		Expect(source.calls).To(ConsistOf("rr-we-demo-01"))
		Expect(source.forwardedNamespaces).To(ConsistOf(testNamespace))
	})

	It("UT-AF-2766-REV5-004 [BR-API-021]: an execution without a recorded workflow id fails closed on the verification route too", func() {
		deps := baseDeps()
		deps.Executions = &stubExecutionSource{executions: []wev1alpha1.WorkflowExecution{*newExecution("we-demo-01", func(w *wev1alpha1.WorkflowExecution) {
			w.Spec.WorkflowRef.WorkflowID = ""
		})}}
		service := newService(deps)
		_, err := service.GetVerification(context.Background(), consoleUser(), "we-demo-01")
		Expect(executionread.StateOf(err)).To(Equal(inventory.StateNotFound))
	})

	It("UT-AF-2766-REV5-005 [BR-API-021]: a stored component score outside the published 0-1 range is omitted, never clamped", func() {
		outOfRange := 1.25
		deps := baseDeps()
		deps.Assessments = &stubAssessmentSource{assessments: []eav1alpha1.EffectivenessAssessment{
			*newEA("ea-rr-we-demo-01", func(ea *eav1alpha1.EffectivenessAssessment) {
				ea.Status.Components = eav1alpha1.EAComponents{
					HealthAssessed: true,
					HealthScore:    &outOfRange,
				}
			}),
		}}
		service := newService(deps)
		detail, err := service.GetVerification(context.Background(), consoleUser(), "we-demo-01")
		Expect(err).NotTo(HaveOccurred())
		Expect(detail.Verification.Recovery.Assessed).To(BeTrue(), "the component was assessed")
		Expect(detail.Verification.Recovery.Score).To(BeNil(), "an out-of-range stored score is unrepresentable, never clamped")
		Expect(detail.Verification.Assessment.Components.Health.Score).To(BeNil())

		By("Valid boundary scores 0 and 1 still serialize")
		zero, one := 0.0, 1.0
		deps.Assessments = &stubAssessmentSource{assessments: []eav1alpha1.EffectivenessAssessment{
			*newEA("ea-rr-we-demo-01", func(ea *eav1alpha1.EffectivenessAssessment) {
				ea.Status.Components = eav1alpha1.EAComponents{
					HealthAssessed:  true,
					HealthScore:     &zero,
					AlertAssessed:   true,
					AlertScore:      &one,
				}
			}),
		}}
		service = newService(deps)
		detail, err = service.GetVerification(context.Background(), consoleUser(), "we-demo-01")
		Expect(err).NotTo(HaveOccurred())
		Expect(*detail.Verification.Recovery.Score).To(Equal(0.0))
		Expect(*detail.Verification.Signal.Score).To(Equal(1.0))
	})

	It("UT-AF-2766-REV2-001 [BR-API-021]: an assessment recording a different correlation is a broken chain, not_found", func() {
		deps := baseDeps()
		deps.Assessments = &stubAssessmentSource{assessments: []eav1alpha1.EffectivenessAssessment{
			*newEA("ea-rr-we-demo-01", func(ea *eav1alpha1.EffectivenessAssessment) {
				ea.Spec.CorrelationID = "rr-someone-else"
			}),
		}}
		service := newService(deps)
		_, err := service.GetVerification(context.Background(), consoleUser(), "we-demo-01")
		Expect(executionread.StateOf(err)).To(Equal(inventory.StateNotFound))
	})

	It("UT-AF-2766-REV2-002 [BR-API-021]: an EA whose lifecycle phase is not yet recorded fails closed not_found, never coercing a phase", func() {
		deps := baseDeps()
		deps.Assessments = &stubAssessmentSource{assessments: []eav1alpha1.EffectivenessAssessment{
			*newEA("ea-rr-we-demo-01", func(ea *eav1alpha1.EffectivenessAssessment) {
				ea.Status.Phase = ""
			}),
		}}
		service := newService(deps)
		_, err := service.GetVerification(context.Background(), consoleUser(), "we-demo-01")
		Expect(executionread.StateOf(err)).To(Equal(inventory.StateNotFound))
	})

	It("UT-AF-2766-REV2-003 [BR-API-021]: a pre-execution failure keeps its false classification on the wire and no raw message is projected", func() {
		deps := baseDeps()
		deps.Executions = &stubExecutionSource{executions: []wev1alpha1.WorkflowExecution{*newExecution("we-demo-01", func(w *wev1alpha1.WorkflowExecution) {
			w.Status.Phase = wev1alpha1.PhaseFailed
			w.Status.FailureDetails = &wev1alpha1.FailureDetails{
				Reason:              wev1alpha1.FailureReasonImagePullBackOff,
				Message:             "raw step output with secret tok=abc123 and user@corp.com",
				WasExecutionFailure: false,
			}
		})}}
		service := newService(deps)
		detail, err := service.GetExecution(context.Background(), consoleUser(), "we-demo-01")
		Expect(err).NotTo(HaveOccurred())
		encoded, err := json.Marshal(detail.Execution.Failure)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(encoded)).To(ContainSubstring(`"was_execution_failure":false`), "false is a recorded classification, never omitted")
		Expect(string(encoded)).NotTo(ContainSubstring("message"), "the raw controller failure message is never projected")
		Expect(string(encoded)).NotTo(ContainSubstring("tok=abc123"))
	})
})

// ─── helpers ────────────────────────────────────────────────────────────────

func float64Ptr(v float64) *float64  { return &v }
func timePtr(v time.Time) *time.Time { return &v }
