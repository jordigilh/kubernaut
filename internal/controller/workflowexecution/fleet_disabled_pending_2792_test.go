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

package workflowexecution

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"

	workflowexecutionv1alpha1 "github.com/jordigilh/kubernaut/api/workflowexecution/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/fleet"
	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	weconditions "github.com/jordigilh/kubernaut/pkg/workflowexecution"
	weaudit "github.com/jordigilh/kubernaut/pkg/workflowexecution/audit"
	wephase "github.com/jordigilh/kubernaut/pkg/workflowexecution/phase"
	westatus "github.com/jordigilh/kubernaut/pkg/workflowexecution/status"
	weexecutor "github.com/jordigilh/kubernaut/pkg/workflowexecution/executor"
)

type fleetDisabledClientFactory2792 struct{}

func (f fleetDisabledClientFactory2792) ClientFor(_ context.Context, clusterID string) (weexecutor.ExecutorClient, error) {
	return nil, fmt.Errorf("cluster %q is not executable: %w", clusterID, fleet.ErrFleetDisabled)
}

// fleetDisabledCreateExecutor2792 is an Executor double whose Create fails
// with the fleet-disabled class, proving the create-path requeue site.
type fleetDisabledCreateExecutor2792 struct{}

func (e *fleetDisabledCreateExecutor2792) Create(_ context.Context, _ *workflowexecutionv1alpha1.WorkflowExecution, _ string, _ weexecutor.CreateOptions) (*weexecutor.CreateResult, error) {
	return nil, fmt.Errorf("create execution resource: %w", fleet.ErrFleetDisabled)
}

func (e *fleetDisabledCreateExecutor2792) GetStatus(_ context.Context, _ *workflowexecutionv1alpha1.WorkflowExecution, _ string) (*weexecutor.ExecutionResult, error) {
	return nil, nil
}

func (e *fleetDisabledCreateExecutor2792) Cleanup(_ context.Context, _ *workflowexecutionv1alpha1.WorkflowExecution, _ string) error {
	return nil
}

func (e *fleetDisabledCreateExecutor2792) Engine() string { return "tekton" }

// conditionAssertingCreateExecutor2792 is the create-path Executor double
// that proves the dispatch evidence ordering (#2796, CodeRabbit 7BAR6Y):
// ConditionExecutionCreationAttempted must be durably persisted BEFORE
// executor Create is invoked — a controller that stopped persisting it
// would let the next fleet-disabled probe terminal-mark a WFE with no
// ExecutionRef. Create re-reads the WFE from the fake store (not the
// in-memory argument) so the assertion reflects persisted state.
type conditionAssertingCreateExecutor2792 struct {
	store client.Client
}

func (e *conditionAssertingCreateExecutor2792) Create(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution, _ string, _ weexecutor.CreateOptions) (*weexecutor.CreateResult, error) {
	fresh := &workflowexecutionv1alpha1.WorkflowExecution{}
	if err := e.store.Get(ctx, client.ObjectKeyFromObject(wfe), fresh); err != nil {
		return nil, fmt.Errorf("condition-asserting executor: read WFE from store: %w", err)
	}
	cond := meta.FindStatusCondition(fresh.Status.Conditions, weconditions.ConditionExecutionCreationAttempted)
	Expect(cond).NotTo(BeNil(),
		"dispatch evidence (ExecutionCreationAttempted) must be persisted before executor Create (#2796, CodeRabbit 7BAR6Y)")
	Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	return nil, fmt.Errorf("create execution resource: %w", fleet.ErrFleetDisabled)
}

func (e *conditionAssertingCreateExecutor2792) GetStatus(_ context.Context, _ *workflowexecutionv1alpha1.WorkflowExecution, _ string) (*weexecutor.ExecutionResult, error) {
	return nil, nil
}

func (e *conditionAssertingCreateExecutor2792) Cleanup(_ context.Context, _ *workflowexecutionv1alpha1.WorkflowExecution, _ string) error {
	return nil
}

func (e *conditionAssertingCreateExecutor2792) Engine() string { return "tekton" }

// workingClientFactory2792 returns a delegating ExecutorClient so a flow's
// client check passes and the executor's Create failure is what gets
// classified. Delete delegates to the fake client, making the
// replacement-create test's retained-PipelineRun deletion causal
// (CodeRabbit #2796: a no-op Delete proved nothing).
type workingClientFactory2792 struct {
	delegate client.Client
}

func (f workingClientFactory2792) ClientFor(_ context.Context, _ string) (weexecutor.ExecutorClient, error) {
	return delegatingExecutorClient2792{f.delegate}, nil
}

type delegatingExecutorClient2792 struct{ c client.Client }

func (d delegatingExecutorClient2792) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	return d.c.Get(ctx, key, obj, opts...)
}

func (d delegatingExecutorClient2792) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	return d.c.List(ctx, list, opts...)
}

func (d delegatingExecutorClient2792) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	return d.c.Create(ctx, obj, opts...)
}

func (d delegatingExecutorClient2792) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	return d.c.Delete(ctx, obj, opts...)
}

// plainErrorClientFactory2792 returns a plain (non-fleet) error, proving the
// job collision branch surfaces transient client errors with their cause.
type plainErrorClientFactory2792 struct{}

func (plainErrorClientFactory2792) ClientFor(_ context.Context, _ string) (weexecutor.ExecutorClient, error) {
	return nil, errors.New("MCP session not available (gateway disconnected)")
}



// recordingAuditStore2792 is a minimal in-memory pkg/audit.AuditStore so the
// mandatory workflow.failed event (ADR-032) can be recorded in-process. It
// records the event types in write order, and — when an observer client is
// wired — the WFE's phase at each write, so tests can prove audit/phase
// ordering (#2796, CodeRabbit 7BAR6f/7BAR6j).
type recordingAuditStore2792 struct {
	events     int
	eventTypes []string
	// phasesAtWrite records the observed WFE phase per write when observer
	// and wfeKey are set ("" when unset or unreadable).
	phasesAtWrite []string
	observer      client.Client
	wfeKey        client.ObjectKey
}

func (s *recordingAuditStore2792) StoreAudit(ctx context.Context, req *ogenclient.AuditEventRequest) error {
	s.events++
	s.eventTypes = append(s.eventTypes, req.EventType)
	phase := ""
	if s.observer != nil {
		wfe := &workflowexecutionv1alpha1.WorkflowExecution{}
		if err := s.observer.Get(ctx, s.wfeKey, wfe); err == nil {
			phase = wfe.Status.Phase
		}
	}
	s.phasesAtWrite = append(s.phasesAtWrite, phase)
	return nil
}

func (s *recordingAuditStore2792) Flush(_ context.Context) error { return nil }

func (s *recordingAuditStore2792) Close() error { return nil }

// Issue #2792 (DD-AF-022): a fleet-routed WFE on a standalone (fleet-disabled)
// deployment is a permanent configuration mismatch. The pending-lane existence
// checks must fail the WFE terminally with ConfigurationError — visible in WFE
// status — instead of requeueing forever.
var _ = Describe("WorkflowExecution pending-lane fleet-disabled mismatch (#2792)", func() {
	It("UT-WE-2792-005 [BR-FLEET-054, AC-4]: a fleet-routed WFE on a standalone deployment fails terminally with ConfigurationError, not an endless requeue", func() {
		ctx := context.Background()
		scheme := runtime.NewScheme()
		Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())

		wfe := &workflowexecutionv1alpha1.WorkflowExecution{
			ObjectMeta: metav1.ObjectMeta{Name: "wfe-fleet-mismatch", Namespace: "kubernaut-system"},
			Spec: workflowexecutionv1alpha1.WorkflowExecutionSpec{
				TargetResource: "default/apps/v1/Deployment/web",
				ClusterID:      "prod-east",
				WorkflowRef: workflowexecutionv1alpha1.WorkflowRef{
					WorkflowSnapshot: sharedtypes.WorkflowSnapshot{ExecutionEngine: "job"},
				},
			},
			Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{Phase: workflowexecutionv1alpha1.PhasePending},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(wfe).
			WithStatusSubresource(wfe).
			Build()

		reconciler := &WorkflowExecutionReconciler{
			Client:             c,
			Scheme:             scheme,
			Recorder:           record.NewFakeRecorder(10),
			StatusManager:      westatus.NewManager(c),
			PhaseManager:       wephase.NewManager(),
			AuditManager:       weaudit.NewManager(&recordingAuditStore2792{}, logr.Discard()),
			ExecutionNamespace: "kubernaut-system",
			ClientFactory:      fleetDisabledClientFactory2792{},
		}

		exists, _, err, shouldReturn := reconciler.checkPendingJobResource(ctx, wfe, "wfe-fleet-mismatch-job", logr.Discard())
		Expect(shouldReturn).To(BeTrue())
		Expect(err).NotTo(HaveOccurred(),
			"the permanent mismatch is terminally marked, not returned as a requeued error")
		Expect(exists).To(BeFalse())

		var got workflowexecutionv1alpha1.WorkflowExecution
		Expect(c.Get(ctx, client.ObjectKeyFromObject(wfe), &got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhaseFailed),
			"the mismatch must surface in WFE status, not only in controller logs")
		Expect(got.Status.FailureReason).To(Equal("ConfigurationError"))
		Expect(got.Status.FailureDetails.Message).To(ContainSubstring("prod-east"))
	})

	It("UT-WE-2792-006 [BR-FLEET-054, AC-4]: the Tekton pending existence check terminalizes the same mismatch", func() {
		ctx := context.Background()
		scheme := runtime.NewScheme()
		Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())

		wfe := &workflowexecutionv1alpha1.WorkflowExecution{
			ObjectMeta: metav1.ObjectMeta{Name: "wfe-fleet-mismatch-tekton", Namespace: "kubernaut-system"},
			Spec: workflowexecutionv1alpha1.WorkflowExecutionSpec{
				TargetResource: "default/apps/v1/Deployment/web",
				ClusterID:      "prod-east",
				WorkflowRef: workflowexecutionv1alpha1.WorkflowRef{
					WorkflowSnapshot: sharedtypes.WorkflowSnapshot{ExecutionEngine: "tekton"},
				},
			},
			Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{Phase: workflowexecutionv1alpha1.PhasePending},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(wfe).
			WithStatusSubresource(wfe).
			Build()

		reconciler := &WorkflowExecutionReconciler{
			Client:             c,
			Scheme:             scheme,
			Recorder:           record.NewFakeRecorder(10),
			StatusManager:      westatus.NewManager(c),
			PhaseManager:       wephase.NewManager(),
			AuditManager:       weaudit.NewManager(&recordingAuditStore2792{}, logr.Discard()),
			ExecutionNamespace: "kubernaut-system",
			ClientFactory:      fleetDisabledClientFactory2792{},
		}

		_, _, err, shouldReturn := reconciler.recordPendingSelectionAudit(ctx, wfe, logr.Discard())
		Expect(shouldReturn).To(BeTrue())
		Expect(err).NotTo(HaveOccurred(),
			"the permanent mismatch is terminally marked, not returned as a requeued error")

		var got workflowexecutionv1alpha1.WorkflowExecution
		Expect(c.Get(ctx, client.ObjectKeyFromObject(wfe), &got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhaseFailed))
		Expect(got.Status.FailureReason).To(Equal("ConfigurationError"))
	})

	It("UT-WE-2792-011 [BR-FLEET-054, AC-4]: every collision/create-lane fleet-disabled site requeues at the bounded cadence — no terminal mark, no Deduplicated overwrite", func() {
		ctx := context.Background()
		scheme := runtime.NewScheme()
		Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(tektonv1.AddToScheme(scheme)).To(Succeed())

		newWFE := func(name string) *workflowexecutionv1alpha1.WorkflowExecution {
			return &workflowexecutionv1alpha1.WorkflowExecution{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "kubernaut-system"},
				Spec: workflowexecutionv1alpha1.WorkflowExecutionSpec{
					TargetResource: "default/apps/v1/Deployment/web",
					ClusterID:      "prod-east",
					WorkflowRef: workflowexecutionv1alpha1.WorkflowRef{
						WorkflowSnapshot: sharedtypes.WorkflowSnapshot{ExecutionEngine: "tekton"},
					},
				},
				Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{Phase: workflowexecutionv1alpha1.PhasePending},
			}
		}
		build := func(wfe *workflowexecutionv1alpha1.WorkflowExecution) (*WorkflowExecutionReconciler, client.Client) {
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(wfe).
				WithStatusSubresource(wfe).
				Build()
			return &WorkflowExecutionReconciler{
				Client:             c,
				Scheme:             scheme,
				Recorder:           record.NewFakeRecorder(10),
				StatusManager:      westatus.NewManager(c),
				PhaseManager:       wephase.NewManager(),
				AuditManager:       weaudit.NewManager(&recordingAuditStore2792{}, logr.Discard()),
				ExecutionNamespace: "kubernaut-system",
				ClientFactory:      fleetDisabledClientFactory2792{},
			}, c
		}

		By("collision entry site: requeue, no error, no terminal mark")
		entryWFE := newWFE("wfe-2792-011-entry")
		entryReconciler, entryClient := build(entryWFE)
		result, err := entryReconciler.HandleAlreadyExists(ctx, entryWFE, "already-existing-pr", errors.New("already exists"))
		Expect(err).NotTo(HaveOccurred(),
			"no error: controller-runtime must honor the explicit requeue cadence")
		Expect(result.RequeueAfter).To(Equal(configWaitFleetRestored),
			"the collision lane implies dispatch evidence: the WFE stays nonterminal")
		var got workflowexecutionv1alpha1.WorkflowExecution
		Expect(entryClient.Get(ctx, client.ObjectKeyFromObject(entryWFE), &got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhasePending),
			"the collision-lane fleet-disabled class must not terminal-fail a WFE whose backend exists")

		By("replacement-client site: requeue with handled=true escaping the Deduplicated fall-through")
		replacementWFE := newWFE("wfe-2792-011-replacement")
		replacementReconciler, _ := build(replacementWFE)
		foreignPR := &tektonv1.PipelineRun{
			ObjectMeta: metav1.ObjectMeta{Name: "foreign-pr", Namespace: "kubernaut-system"},
		}
		foreignPR.SetGroupVersionKind(tektonv1.SchemeGroupVersion.WithKind("PipelineRun"))
		// createReplacementPipelineRun's client check is the first statement:
		// the fleet-disabled factory fails there with the same classification
		// the replacement-create site uses, proving both handled=true
		// requeue contracts (the create site's errors.Is branch is identical
		// and additionally exercised via the pending create-path spec below).
		res, handled, replaceErr := replacementReconciler.createReplacementPipelineRun(ctx, replacementWFE, foreignPR)
		Expect(replaceErr).NotTo(HaveOccurred())
		Expect(handled).To(BeTrue(),
			"handled=true stops HandleAlreadyExists before MarkFailedAsDeduplicated can overwrite the outcome")
		Expect(res.RequeueAfter).To(Equal(configWaitFleetRestored))

		By("pending create-path site: requeue instead of the Unknown terminal mark")
		createWFE := newWFE("wfe-2792-011-create")
		// No pre-seeded condition: the double below proves the controller
		// persists the dispatch evidence BEFORE executor Create (#2796,
		// CodeRabbit 7BAR6Y) — a pre-seeded condition would hide its removal.
		createReconciler, createClient := build(createWFE)
		createRegistry := weexecutor.NewRegistry()
		createRegistry.Register("tekton", &conditionAssertingCreateExecutor2792{store: createClient})
		createReconciler.ExecutorRegistry = createRegistry
		_, createRes, createPathErr, shouldReturn := createReconciler.createPendingExecutionResource(
			ctx, createWFE, "wfe-2792-011-create-pr", weexecutor.CreateOptions{}, logr.Discard())
		Expect(shouldReturn).To(BeTrue())
		Expect(createPathErr).NotTo(HaveOccurred())
		Expect(createRes.RequeueAfter).To(Equal(configWaitFleetRestored),
			"dispatch evidence exists: the fleet-disabled create failure requeues")
		var createGot workflowexecutionv1alpha1.WorkflowExecution
		Expect(createClient.Get(ctx, client.ObjectKeyFromObject(createWFE), &createGot)).To(Succeed())
		Expect(createGot.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhasePending))

		By("job collision-branch site: fleet-disabled requeues; non-fleet errors surface wrapped")
		jobWFE := newWFE("wfe-2792-011-job-branch")
		jobWFE.Spec.WorkflowRef.ExecutionEngine = executionEngineJob
		jobReconciler, _ := build(jobWFE)
		jobCreateResult, jobResult, jobErr := jobReconciler.handleCreateAlreadyExists(ctx, jobWFE, "wfe-2792-011-job-branch-job", errors.New("already exists"))
		Expect(jobErr).NotTo(HaveOccurred())
		Expect(jobCreateResult).NotTo(BeNil())
		Expect(jobResult.RequeueAfter).To(Equal(configWaitFleetRestored),
			"the job collision branch requeues on the fleet-disabled class (caller sets shouldReturn=true)")

		By("job collision-branch site: a non-fleet client error surfaces as the wrapped error, not the generic Unknown mark")
		plainErrWFE := newWFE("wfe-2792-011-job-plain-err")
		plainErrWFE.Spec.WorkflowRef.ExecutionEngine = executionEngineJob
		plainErrReconciler, _ := build(plainErrWFE)
		plainErrReconciler.ClientFactory = plainErrorClientFactory2792{}
		_, _, plainErr := plainErrReconciler.handleCreateAlreadyExists(ctx, plainErrWFE, "wfe-2792-011-job-plain-err-job", errors.New("already exists"))
		Expect(plainErr).To(MatchError(ContainSubstring("get execution client for Job collision classification")),
			"the transient gateway error is surfaced with its cause, never swallowed into the Unknown mark")

		By("replacement-create site: a Create failing fleet-disabled requeues with handled=true")
		replaceCreateWFE := newWFE("wfe-2792-011-replace-create")
		replaceCreateReconciler, replaceCreateClient := build(replaceCreateWFE)
		// The client check must PASS (a working execution client), so the
		// flow reaches exec.Create, which fails with the fleet-disabled class.
		// This lane (createReplacementPipelineRun) never persists the
		// creation-attempt condition, so it keeps the plain fleet-disabled
		// double — separate registry from the create-path site above
		// (#2796, CodeRabbit 7BAR6Y).
		replaceCreateReconciler.ClientFactory = workingClientFactory2792{delegate: replaceCreateClient}
		replaceRegistry := weexecutor.NewRegistry()
		replaceRegistry.Register("tekton", &fleetDisabledCreateExecutor2792{})
		replaceCreateReconciler.ExecutorRegistry = replaceRegistry
		foreignFailedPR := &tektonv1.PipelineRun{
			ObjectMeta: metav1.ObjectMeta{Name: "foreign-failed-pr", Namespace: "kubernaut-system"},
		}
		foreignFailedPR.SetGroupVersionKind(tektonv1.SchemeGroupVersion.WithKind("PipelineRun"))
		// Seed the retained PipelineRun in the same fake client the working
		// factory delegates to, so the deletion is observable (#2796,
		// CodeRabbit: a no-op Delete double proved nothing).
		Expect(replaceCreateClient.Create(ctx, foreignFailedPR)).To(Succeed())
		replaceRes, replaceHandled, replaceCreateErr := replaceCreateReconciler.createReplacementPipelineRun(ctx, replaceCreateWFE, foreignFailedPR)
		Expect(replaceCreateErr).NotTo(HaveOccurred())
		Expect(replaceHandled).To(BeTrue())
		Expect(replaceRes.RequeueAfter).To(Equal(configWaitFleetRestored),
			"the replacement-create site requeues on the fleet-disabled class")
		probePR := &tektonv1.PipelineRun{}
		probePR.SetGroupVersionKind(tektonv1.SchemeGroupVersion.WithKind("PipelineRun"))
		Expect(apierrors.IsNotFound(replaceCreateClient.Get(ctx, client.ObjectKeyFromObject(foreignFailedPR), probePR))).To(BeTrue(),
			"the retained PipelineRun was actually deleted before the replacement create was attempted")
	})

	It("UT-WE-2792-008 [#2792, AC-4]: a fleet-disabled WFE with an ExecutionRef requeues at the bounded cadence instead of terminal-failing", func() {
		ctx := context.Background()
		scheme := runtime.NewScheme()
		Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())

		wfe := &workflowexecutionv1alpha1.WorkflowExecution{
			ObjectMeta: metav1.ObjectMeta{Name: "wfe-fleet-ref-set", Namespace: "kubernaut-system"},
			Spec: workflowexecutionv1alpha1.WorkflowExecutionSpec{
				TargetResource: "default/apps/v1/Deployment/web",
				ClusterID:      "prod-east",
				WorkflowRef: workflowexecutionv1alpha1.WorkflowRef{
					WorkflowSnapshot: sharedtypes.WorkflowSnapshot{ExecutionEngine: "job"},
				},
			},
			Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{
				Phase:       workflowexecutionv1alpha1.PhasePending,
				ExecutionRef: &corev1.LocalObjectReference{Name: "wfe-fleet-ref-set-job"},
			},
		}
		reconciler := &WorkflowExecutionReconciler{
			ClientFactory: fleetDisabledClientFactory2792{},
		}

		result, err := reconciler.pendingExecutionClientError(ctx, wfe, fmt.Errorf("cluster %q is not executable: %w", "prod-east", fleet.ErrFleetDisabled), "Job existence check")
		Expect(err).NotTo(HaveOccurred(),
			"no error: controller-runtime must honor the explicit requeue cadence instead of applying error backoff")
		Expect(result.RequeueAfter).To(Equal(time.Minute),
			"a backend may exist (ExecutionRef set): the WFE stays nonterminal at the documented one-minute cadence")
	})

	It("UT-WE-2792-010 [#2792, AC-4]: creation-attempt evidence without an ExecutionRef also requeues instead of terminal-failing", func() {
		ctx := context.Background()
		// A backend was created but the ExecutionRef status write failed;
		// the ExecutionCreationAttempted condition (persisted before
		// executor Create) is the durable evidence (CodeRabbit).
		wfe := &workflowexecutionv1alpha1.WorkflowExecution{
			Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{
				Phase: workflowexecutionv1alpha1.PhasePending,
				Conditions: []metav1.Condition{{
					Type:   weconditions.ConditionExecutionCreationAttempted,
					Status: metav1.ConditionTrue,
				}},
			},
		}
		reconciler := &WorkflowExecutionReconciler{
			ClientFactory: fleetDisabledClientFactory2792{},
		}

		result, err := reconciler.pendingExecutionClientError(ctx, wfe, fmt.Errorf("cluster %q is not executable: %w", "prod-east", fleet.ErrFleetDisabled), "Job existence check")
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(time.Minute),
			"creation-attempt evidence means a backend may exist: no terminal mark")
	})

	It("UT-WE-2792-009 [#2792, AC-4]: executionNeverCreatedBackend keeps the deletion safeguards once creation was attempted", func() {
		// Pre-execution failure with no ref and no creation-attempt
		// evidence: nothing to stop or clean.
		never := &workflowexecutionv1alpha1.WorkflowExecution{
			Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{
				FailureDetails: &workflowexecutionv1alpha1.FailureDetails{Reason: "ConfigurationError", WasExecutionFailure: false},
			},
		}
		Expect(executionNeverCreatedBackend(never)).To(BeTrue(),
			"a WFE that failed before dispatch has no backend to stop or clean")

		// Creation was attempted (condition set durably before executor
		// Create) but the ExecutionRef write failed: a backend may exist, so
		// both deletion safeguards must remain in force (CodeRabbit).
		attempted := &workflowexecutionv1alpha1.WorkflowExecution{
			Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{
				FailureDetails: &workflowexecutionv1alpha1.FailureDetails{Reason: "ConfigurationError", WasExecutionFailure: false},
				Conditions: []metav1.Condition{{
					Type:   weconditions.ConditionExecutionCreationAttempted,
					Status: metav1.ConditionTrue,
				}},
			},
		}
		Expect(executionNeverCreatedBackend(attempted)).To(BeFalse(),
			"creation-attempt evidence means a backend may exist: stop verification and cleanup must not be skipped")
	})
})
