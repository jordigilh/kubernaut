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
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	workflowexecutionv1alpha1 "github.com/jordigilh/kubernaut/api/workflowexecution/v1alpha1"
	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"
	weexecutor "github.com/jordigilh/kubernaut/pkg/workflowexecution/executor"
	weaudit "github.com/jordigilh/kubernaut/pkg/workflowexecution/audit"
	weconditions "github.com/jordigilh/kubernaut/pkg/workflowexecution"
	wephase "github.com/jordigilh/kubernaut/pkg/workflowexecution/phase"
	westatus "github.com/jordigilh/kubernaut/pkg/workflowexecution/status"
)

// #2792 (DD-AF-022) rolling-upgrade dispatch race: the elected provenance
// re-pass and the pending-lane gate it opens.

var _ = Describe("WorkflowExecution elected provenance re-pass (#2792)", func() {
	Describe("UT-WE-2792-014: the re-pass sequence", func() {
		type repassOutcome struct {
			passCalled   bool
			completed    bool
			failure      error
			passCtx      context.Context
		}

		run := func(ctx context.Context, elected <-chan struct{}, passFn func(context.Context) error) repassOutcome {
			outcome := repassOutcome{}
			RunElectedProvenanceRepass(
				ctx,
				elected,
				func(ctx context.Context) error {
					outcome.passCalled = true
					outcome.passCtx = ctx
					return passFn(ctx)
				},
				func() { outcome.completed = true },
				func(err error) { outcome.failure = err },
				logr.Discard(),
			)
			return outcome
		}

		It("runs the pass after election and opens the gate on success", func() {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			elected := make(chan struct{})
			passErr := make(chan error, 1)
			done := make(chan repassOutcome, 1)

			go func() { done <- run(ctx, elected, func(context.Context) error { return <-passErr }) }()

			Consistently(done, 50*time.Millisecond).ShouldNot(Receive(),
				"before election the sequence must block, not run the pass")

			passErr <- nil
			close(elected)
			var outcome repassOutcome
			Eventually(done, "1s").Should(Receive(&outcome))
			Expect(outcome.passCalled).To(BeTrue(), "the pass runs once elected")
			Expect(outcome.completed).To(BeTrue(), "a successful pass opens the pending-lane gate")
			Expect(outcome.failure).NotTo(HaveOccurred())
			Expect(outcome.passCtx).To(Equal(ctx),
				"the pass runs under the cancellable manager context so cancel aborts it in flight")
		})

		It("reports a non-ctx pass failure to the failure callback", func() {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			elected := make(chan struct{})
			close(elected)
			boom := errors.New("stamp write forbidden")

			outcome := run(ctx, elected, func(context.Context) error { return boom })

			Expect(outcome.passCalled).To(BeTrue())
			Expect(outcome.failure).To(MatchError(boom),
				"a failed re-pass re-opens the #2792 upgrade window: the caller must stop the manager")
			Expect(outcome.completed).To(BeFalse())
		})

		It("treats a ctx-class pass error as shutdown, not failure", func() {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			elected := make(chan struct{})
			close(elected)

			outcome := run(ctx, elected, func(context.Context) error { return context.Canceled })

			Expect(outcome.passCalled).To(BeTrue())
			Expect(outcome.completed).To(BeFalse())
			Expect(outcome.failure).NotTo(HaveOccurred(),
				"shutdown mid-re-pass is silent: the replacement replica re-runs the pass")
		})

		It("returns silently when shutdown arrives before election", func() {
			ctx, cancel := context.WithCancel(context.Background())
			elected := make(chan struct{})
			cancel()

			outcome := run(ctx, elected, func(context.Context) error {
				Fail("the pass must not run before election")
				return nil
			})

			Expect(outcome.passCalled).To(BeFalse(),
				"a never-elected replica must not re-run the pass")
			Expect(outcome.completed).To(BeFalse())
			Expect(outcome.failure).NotTo(HaveOccurred())
		})
	})

	Describe("UT-WE-2792-015: the pending-lane gate", func() {
		newReconciler := func(c client.Client, scheme *runtime.Scheme) *WorkflowExecutionReconciler {
			return &WorkflowExecutionReconciler{
				Client:             c,
				APIReader:          c,
				Scheme:             scheme,
				Recorder:           record.NewFakeRecorder(10),
				StatusManager:      westatus.NewManager(c),
				PhaseManager:       wephase.NewManager(),
				AuditManager:       weaudit.NewManager(&recordingAuditStore2792{}, logr.Discard()),
				ExecutionNamespace: "kubernaut-system",
				ClientFactory:      fleetDisabledClientFactory2792{},
			}
		}

		// A no-evidence WFE with an invalid spec (no executionBundle): if the
		// reconcile gets past the gate, validation terminal-marks it — making
		// "which side of the gate did we land on" observable in status.
		newNoEvidenceWFE := func(name string) *workflowexecutionv1alpha1.WorkflowExecution {
			return &workflowexecutionv1alpha1.WorkflowExecution{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "kubernaut-system"},
				Spec: workflowexecutionv1alpha1.WorkflowExecutionSpec{
					TargetResource: "default/apps/v1/Deployment/web",
					ClusterID:      "prod-east",
					WorkflowRef:    workflowexecutionv1alpha1.WorkflowRef{},
				},
				Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{Phase: workflowexecutionv1alpha1.PhasePending},
			}
		}

		It("defers the whole pre-creation lane while the gate window is armed", func() {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())
			wfe := newNoEvidenceWFE("wfe-gate-armed")
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(wfe).
				WithStatusSubresource(wfe).
				Build()
			reconciler := newReconciler(c, scheme)
			reconciler.ArmPendingLaneGate()

			result, err := reconciler.reconcilePending(ctx, wfe)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(electedPassRequeue),
				"bounded deferral, not a terminal decision")
			Expect(result.Requeue).To(BeFalse())

			var got workflowexecutionv1alpha1.WorkflowExecution
			Expect(c.Get(ctx, client.ObjectKeyFromObject(wfe), &got)).To(Succeed())
			Expect(got.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhasePending),
				"no terminal mark while the gate window is armed")
			Expect(got.Status.FailureReason).To(BeEmpty())

			recorder := reconciler.Recorder.(*record.FakeRecorder)
			Expect(recorder.Events).To(BeEmpty(),
				"the deferral must short-circuit event emission too — no event-per-requeue spam")
		})

		It("terminal-marks the same WFE in the steady state (window unarmed or completed)", func() {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())
			wfe := newNoEvidenceWFE("wfe-gate-steady")
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(wfe).
				WithStatusSubresource(wfe).
				Build()
			reconciler := newReconciler(c, scheme)

			result, err := reconciler.reconcilePending(ctx, wfe)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeZero(),
				"steady state: the pre-creation lane runs")

			var got workflowexecutionv1alpha1.WorkflowExecution
			Expect(c.Get(ctx, client.ObjectKeyFromObject(wfe), &got)).To(Succeed())
			Expect(got.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhaseFailed),
				"the invalid spec is terminal-marked in the steady state — the reconcile reached validation")
			Expect(got.Status.FailureReason).To(Equal("ConfigurationError"))

			// The completed re-pass closes an armed window back to the same
			// steady state.
			armed := newReconciler(c, scheme)
			armed.ArmPendingLaneGate()
			armed.MarkElectedProvenanceRepassComplete()
			armedWFE := newNoEvidenceWFE("wfe-gate-completed")
			Expect(c.Create(ctx, armedWFE)).To(Succeed())
			_, err = armed.reconcilePending(ctx, armedWFE)
			Expect(err).NotTo(HaveOccurred())
			Expect(c.Get(ctx, client.ObjectKeyFromObject(armedWFE), armedWFE)).To(Succeed())
			Expect(armedWFE.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhaseFailed),
				"a completed re-pass re-opens the steady state")
		})

		It("never defers an evidence-carrying WFE, even while the gate window is armed", func() {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())
			wfe := newNoEvidenceWFE("wfe-gate-evidence")
			// The startup-pass ProvenanceUnknown stamp is backend-may-exist
			// evidence: the race WFE the old controller dispatched is exactly
			// this shape after the pre-start pass stamped it.
			wfe.Status.Conditions = []metav1.Condition{{
				Type:               weconditions.ConditionExecutionProvenanceUnknown,
				Status:             metav1.ConditionTrue,
				Reason:             "StartupProvenancePass",
				LastTransitionTime: metav1.Now(),
			}}
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(wfe).
				WithStatusSubresource(wfe).
				Build()
			reconciler := newReconciler(c, scheme)

			_, err := reconciler.reconcilePending(ctx, wfe)
			Expect(err).NotTo(HaveOccurred())

			var got workflowexecutionv1alpha1.WorkflowExecution
			Expect(c.Get(ctx, client.ObjectKeyFromObject(wfe), &got)).To(Succeed())
			Expect(got.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhaseFailed),
				"evidence means the WFE was never deferred: validation ran and terminal-marked the invalid spec")
		})

		It("defers the fleet-disabled terminal decision while the gate window is armed", func() {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())
			wfe := newNoEvidenceWFE("wfe-gate-fleet-disabled")
			wfe.Spec.WorkflowRef = workflowexecutionv1alpha1.WorkflowRef{
				WorkflowSnapshot: workflowExecutionSnapshotForGateTest(),
			}
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(wfe).
				WithStatusSubresource(wfe).
				Build()
			reconciler := newReconciler(c, scheme)
			reconciler.ArmPendingLaneGate()

			// UT-WE-2792-006 drives this same entry point in the steady
			// state and asserts the terminal ConfigurationError; here the
			// window is armed, so the mismatch must be deferred instead.
			_, _, err, shouldReturn := reconciler.recordPendingSelectionAudit(ctx, wfe, logr.Discard())
			Expect(shouldReturn).To(BeTrue())
			Expect(err).NotTo(HaveOccurred(),
				"the deferral is a bounded requeue, not an error")

			var got workflowexecutionv1alpha1.WorkflowExecution
			Expect(c.Get(ctx, client.ObjectKeyFromObject(wfe), &got)).To(Succeed())
			Expect(got.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhasePending),
				"the fleet-disabled terminal mark is deferred until the re-pass completes")
		})

		It("gates the deletion backend-safeguard skip on the re-pass window too", func() {
			// A WFE that durably failed before backend creation: pure
			// evidence says the safeguards may be skipped — but not while
			// the gate window is armed.
			neverCreated := &workflowexecutionv1alpha1.WorkflowExecution{
				Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{
					FailureDetails: &workflowexecutionv1alpha1.FailureDetails{Reason: "ConfigurationError", WasExecutionFailure: false},
				},
			}
			reconciler := &WorkflowExecutionReconciler{}

			Expect(reconciler.maySkipBackendSafeguards(neverCreated)).To(BeTrue(),
				"steady state (window never armed): the pure evidence governs")

			reconciler.ArmPendingLaneGate()
			Expect(reconciler.maySkipBackendSafeguards(neverCreated)).To(BeFalse(),
				"while the window is armed, deletion keeps the conservative path (safeguards retained)")

			reconciler.MarkElectedProvenanceRepassComplete()
			Expect(reconciler.maySkipBackendSafeguards(neverCreated)).To(BeTrue(),
				"once the re-pass completes, the pure evidence governs again")

			attempted := &workflowexecutionv1alpha1.WorkflowExecution{
				Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{
					FailureDetails: &workflowexecutionv1alpha1.FailureDetails{Reason: "ConfigurationError", WasExecutionFailure: false},
					Conditions: []metav1.Condition{{
						Type:   weconditions.ConditionExecutionCreationAttempted,
						Status: metav1.ConditionTrue,
					}},
				},
			}
			Expect(reconciler.maySkipBackendSafeguards(attempted)).To(BeFalse(),
				"creation-attempt evidence keeps the safeguards in force regardless of the gate")
		})
		It("drives the deletion conservative path while the gate window is armed (UT-WE-2792-015, reconciler level)", func() {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())

			deletionTime := metav1.Now()
			// A WFE that durably failed before backend creation, now deleted:
			// pure evidence says the safeguards may be skipped — but not
			// while the gate is closed.
			wfe := &workflowexecutionv1alpha1.WorkflowExecution{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "wfe-gate-delete",
					Namespace:         "kubernaut-system",
					DeletionTimestamp: &deletionTime,
					Finalizers:        []string{FinalizerName},
				},
				Spec: workflowexecutionv1alpha1.WorkflowExecutionSpec{
					WorkflowRef: workflowexecutionv1alpha1.WorkflowRef{
						WorkflowSnapshot: sharedtypes.WorkflowSnapshot{ExecutionEngine: "job"},
					},
				},
				Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{
					Phase: workflowexecutionv1alpha1.PhaseFailed,
					FailureDetails: &workflowexecutionv1alpha1.FailureDetails{
						Reason: "ConfigurationError", WasExecutionFailure: false,
					},
				},
			}
			executorMock := &cancellationExecutor{verification: weexecutor.StopVerification{State: weexecutor.StopStateStopped}}
			registry := weexecutor.NewRegistry()
			registry.Register("job", executorMock)
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithStatusSubresource(wfe).
				WithObjects(wfe).
				Build()
			reconciler := &WorkflowExecutionReconciler{
				Client:             c,
				Scheme:             scheme,
				Recorder:           record.NewFakeRecorder(10),
				StatusManager:      westatus.NewManager(c),
				PhaseManager:       wephase.NewManager(),
				AuditManager:       weaudit.NewManager(&recordingAuditStore2792{}, logr.Discard()),
				ExecutionNamespace: "kubernaut-system",
				ExecutorRegistry:   registry,
			}

			// Window armed: the backend stop is still requested (conservative
			// path), not skipped.
			reconciler.ArmPendingLaneGate()
			_, handled, err := reconciler.reconcileDeleteExecutionStop(ctx, wfe, logr.Discard())
			Expect(err).NotTo(HaveOccurred())
			Expect(handled).To(BeFalse(),
				"the stop verified, so finalization proceeds — but only after the stop was actually requested")
			Expect(executorMock.stopCalls).To(Equal(1),
				"while the window is armed the deletion safeguards stay in force")

			// Window closed (re-pass complete): the same WFE skips the
			// backend stop entirely.
			executorMock.stopCalls = 0
			reconciler.MarkElectedProvenanceRepassComplete()
			_, handled, err = reconciler.reconcileDeleteExecutionStop(ctx, wfe, logr.Discard())
			Expect(err).NotTo(HaveOccurred())
			Expect(handled).To(BeFalse())
			Expect(executorMock.stopCalls).To(Equal(0),
				"once the re-pass completes, the pure never-created evidence skips the stop verification")
		})
	})
})

func workflowExecutionSnapshotForGateTest() sharedtypes.WorkflowSnapshot {
	return sharedtypes.WorkflowSnapshot{ExecutionEngine: "tekton"}
}
