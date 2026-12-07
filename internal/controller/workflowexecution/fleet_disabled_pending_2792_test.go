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
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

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

// recordingAuditStore2792 is a minimal in-memory pkg/audit.AuditStore so the
// mandatory workflow.failed event (ADR-032) can be recorded in-process.
type recordingAuditStore2792 struct {
	events int
}

func (s *recordingAuditStore2792) StoreAudit(_ context.Context, _ *ogenclient.AuditEventRequest) error {
	s.events++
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

	It("UT-WE-2792-007 [BR-FLEET-054, AC-4]: a collision-lane fleet-disabled mismatch is ConfigurationError and is never overwritten by the Deduplicated classification", func() {
		ctx := context.Background()
		scheme := runtime.NewScheme()
		Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())

		wfe := &workflowexecutionv1alpha1.WorkflowExecution{
			ObjectMeta: metav1.ObjectMeta{Name: "wfe-fleet-mismatch-collision", Namespace: "kubernaut-system"},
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

		_, err := reconciler.HandleAlreadyExists(ctx, wfe, "already-existing-pr", errors.New("already exists"))
		Expect(err).NotTo(HaveOccurred(),
			"the terminal marking is the outcome; its own failure would be the only error")

		var got workflowexecutionv1alpha1.WorkflowExecution
		Expect(c.Get(ctx, client.ObjectKeyFromObject(wfe), &got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhaseFailed))
		Expect(got.Status.FailureReason).To(Equal("ConfigurationError"),
			"the fleet-disabled mismatch is a ConfigurationError, not a RaceConditionError")
		Expect(got.Status.FailureDetails.Reason).To(Equal("ConfigurationError"))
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
