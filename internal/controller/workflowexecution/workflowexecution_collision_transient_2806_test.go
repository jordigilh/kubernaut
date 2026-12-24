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

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	workflowexecutionv1alpha1 "github.com/jordigilh/kubernaut/api/workflowexecution/v1alpha1"
	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"
	weaudit "github.com/jordigilh/kubernaut/pkg/workflowexecution/audit"
	wephase "github.com/jordigilh/kubernaut/pkg/workflowexecution/phase"
	westatus "github.com/jordigilh/kubernaut/pkg/workflowexecution/status"
)

// UT-WE-2806-001/002/003 pin the Tekton-lane transient verification-read
// contract (#2806, mirroring the Job-lane UT-WE-2792-017k/017m from #2796):
// the create's AlreadyExists is server truth the PipelineRun exists, so a
// non-NotFound verification Get failure (ServiceUnavailable, timeout,
// Forbidden, Invalid) is an UNVERIFIED collision — absence of evidence,
// never grounds for the RaceConditionError terminal mark. The WFE requeues
// (controller-runtime backoff via the returned error) and stays Pending;
// terminal marks remain reserved for VERIFIED identity mismatches (the
// Deduplicated classification from a successfully read foreign owner).
//
// Tekton-lane asymmetry vs the Job lane (DD-WE-003): the verification read
// lives in the CONTROLLER (HandleAlreadyExists must classify
// adoption/retention/replacement per #190 label semantics on the full
// PipelineRun object), not in the executor — so the ErrUnverifiedCollision
// join is unnecessary here (the controller is already inside the collision
// lane; no AlreadyExists routing needs preserving) and the unverified
// decision is made directly.

var _ = Describe("Tekton collision verification read contract (#2806)", func() {
	newPendingTektonWFE := func(name string) *workflowexecutionv1alpha1.WorkflowExecution {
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

	// buildTransientReconciler wires a reconciler whose execution client
	// (HandleAlreadyExists's verification reader) fails every Get with the
	// injected error, while the hub Client/APIReader operate on a plain
	// fake client seeded with the WFE.
	buildTransientReconciler := func(wfe *workflowexecutionv1alpha1.WorkflowExecution, getErr error) (*WorkflowExecutionReconciler, client.Client) {
		scheme := runtime.NewScheme()
		Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(tektonv1.AddToScheme(scheme)).To(Succeed())
		c := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(wfe).
			WithStatusSubresource(wfe).
			Build()
		failingReader := fake.NewClientBuilder().WithScheme(scheme).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
					return getErr
				},
			}).Build()
		return &WorkflowExecutionReconciler{
			Client:             c,
			APIReader:          c,
			Scheme:             scheme,
			Recorder:           record.NewFakeRecorder(10),
			StatusManager:      westatus.NewManager(c),
			PhaseManager:       wephase.NewManager(),
			AuditManager:       weaudit.NewManager(&recordingAuditStore2792{}, logr.Discard()),
			ExecutionNamespace: "kubernaut-system",
			ClientFactory:      staticClientFactory2796{c: staticClient2796{reader: failingReader}},
		}, c
	}

	alreadyExists := apierrors.NewAlreadyExists(tektonv1.SchemeGroupVersion.WithResource("pipelineruns").GroupResource(), "colliding-pr")

	It("UT-WE-2806-001 [BR-WE-002]: AlreadyExists + ServiceUnavailable verification read requeues — never the RaceConditionError terminal", func() {
		ctx := context.Background()
		wfe := newPendingTektonWFE("wfe-2806-001-transient-read")
		reconciler, c := buildTransientReconciler(wfe,
			apierrors.NewServiceUnavailable("ServiceUnavailable: apiserver unreachable reading colliding PipelineRun"))

		result, err := reconciler.HandleAlreadyExists(ctx, wfe, "colliding-pr", alreadyExists)
		Expect(err).To(HaveOccurred(),
			"the unverified collision is a requeue decision surfaced as an error for controller-runtime backoff")
		Expect(result.RequeueAfter).To(BeZero(),
			"no explicit cadence: the reconcile error drives exponential backoff like the NotFound cache-lag lane")
		Expect(err.Error()).To(ContainSubstring("colliding-pr"))

		got := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(wfe), got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhasePending),
			"a verification read error on a backend the create proved exists is never terminal evidence")
		Expect(got.Status.FailureReason).To(BeEmpty(),
			"no terminal mark was applied at all — RaceConditionError is reserved for verified identity mismatches")
		Expect(persistRecorderEvents(reconciler)).To(ContainElement(
			And(ContainSubstring("CollisionUnverified"), ContainSubstring("ServiceUnavailable"))),
			"the same CollisionUnverified event carries the failure cause for diagnosis")
	})

	It("UT-WE-2806-002 [BR-WE-002]: AlreadyExists + Forbidden verification read also requeues — a failed read is never terminal evidence regardless of class", func() {
		ctx := context.Background()
		wfe := newPendingTektonWFE("wfe-2806-002-forbidden-read")
		reconciler, c := buildTransientReconciler(wfe,
			apierrors.NewForbidden(tektonv1.SchemeGroupVersion.WithResource("pipelineruns").GroupResource(), "colliding-pr", errors.New("rbac: reader denied")))

		_, err := reconciler.HandleAlreadyExists(ctx, wfe, "colliding-pr", alreadyExists)
		Expect(err).To(HaveOccurred(),
			"Job-lane parity (#2796 round 6): Forbidden is an UNVERIFIED collision — a permanently failing read keeps the WFE Pending and observable")

		got := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(wfe), got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhasePending))
		Expect(got.Status.FailureReason).To(BeEmpty())
		Expect(persistRecorderEvents(reconciler)).To(ContainElement(
			And(ContainSubstring("CollisionUnverified"), ContainSubstring("forbidden"))),
			"the same CollisionUnverified event carries the Forbidden cause for diagnosis")
	})

	It("UT-WE-2806-003 [BR-WE-002]: a VERIFIED foreign-owner PipelineRun still terminal-marks Deduplicated — terminal marks stay reserved for verified reads", func() {
		ctx := context.Background()
		scheme := runtime.NewScheme()
		Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(tektonv1.AddToScheme(scheme)).To(Succeed())
		wfe := newPendingTektonWFE("wfe-2806-003-verified-mismatch")
		foreignPR := &tektonv1.PipelineRun{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "colliding-pr",
				Namespace: "kubernaut-system",
				Labels: map[string]string{
					"kubernaut.ai/workflow-execution": "other-wfe",
					"kubernaut.ai/source-namespace":   "kubernaut-system",
				},
			},
		}
		foreignPR.SetGroupVersionKind(tektonv1.SchemeGroupVersion.WithKind("PipelineRun"))
		c := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(wfe, foreignPR).
			WithStatusSubresource(wfe).
			Build()
		reconciler := &WorkflowExecutionReconciler{
			Client:             c,
			APIReader:          c,
			Scheme:             scheme,
			Recorder:           record.NewFakeRecorder(10),
			StatusManager:      westatus.NewManager(c),
			PhaseManager:       wephase.NewManager(),
			AuditManager:       weaudit.NewManager(&recordingAuditStore2792{}, logr.Discard()),
			ExecutionNamespace: "kubernaut-system",
			ClientFactory:      staticClientFactory2796{c: staticClient2796{reader: c}},
		}

		result, err := reconciler.HandleAlreadyExists(ctx, wfe, "colliding-pr", alreadyExists)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeZero())

		got := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(wfe), got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhaseFailed),
			"a verified read of a foreign-owned PipelineRun IS terminal evidence (#190)")
		Expect(got.Status.FailureReason).To(Equal("Deduplicated"))
		Expect(got.Status.DeduplicatedBy).To(Equal("other-wfe"))
	})
})
