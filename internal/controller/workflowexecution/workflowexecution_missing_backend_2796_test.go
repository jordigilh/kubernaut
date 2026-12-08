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
	batchv1 "k8s.io/api/batch/v1"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"k8s.io/apimachinery/pkg/api/meta"

	workflowexecutionv1alpha1 "github.com/jordigilh/kubernaut/api/workflowexecution/v1alpha1"
	remediationworkflowv1 "github.com/jordigilh/kubernaut/api/remediationworkflow/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/shared/contenthash"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"
	weaudit "github.com/jordigilh/kubernaut/pkg/workflowexecution/audit"
	weconditions "github.com/jordigilh/kubernaut/pkg/workflowexecution"
	wephase "github.com/jordigilh/kubernaut/pkg/workflowexecution/phase"
	westatus "github.com/jordigilh/kubernaut/pkg/workflowexecution/status"
	weexecutor "github.com/jordigilh/kubernaut/pkg/workflowexecution/executor"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/jordigilh/kubernaut/pkg/audit"
)

// failingAuditStore2796 rejects every write so the started-audit retry path
// is observable (#2796, CodeRabbit 7A1GDQ).
type failingAuditStore2796 struct{}

func (s *failingAuditStore2796) StoreAudit(_ context.Context, _ *ogenclient.AuditEventRequest) error {
	return errors.New("datastorage unavailable")
}

func (s *failingAuditStore2796) Flush(_ context.Context) error { return nil }

func (s *failingAuditStore2796) Close() error { return nil }

// staticClient2796 wraps a fixed client as the factory's ExecutorClient so
// the pending-lane existence check reads through it while APIReader reads
// through a different (authoritative) client.
type staticClient2796 struct {
	reader client.Client
}

func (c staticClient2796) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	return c.reader.Get(ctx, key, obj, opts...)
}

func (c staticClient2796) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	return c.reader.List(ctx, list, opts...)
}

func (c staticClient2796) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	return c.reader.Create(ctx, obj, opts...)
}

func (c staticClient2796) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	return c.reader.Delete(ctx, obj, opts...)
}

type staticClientFactory2796 struct {
	c weexecutor.ExecutorClient
}

func (f staticClientFactory2796) ClientFor(context.Context, string) (weexecutor.ExecutorClient, error) {
	return f.c, nil
}

// UT-WE-2792-017 pins the externally-deleted backend confirmation contract
// (#2796, CodeRabbit 7A1GDJ/7A1GDQ): a single NotFound through the
// execution client is never authoritative — hub identities confirm via the
// uncached APIReader in-reconcile, remote identities across reconciles at
// least backendNotFoundConfirmDelay apart — and the mandatory started audit
// is retried before any terminal mark.
var _ = Describe("Missing-backend confirmation contract (#2796)", func() {
	newPendingJobWFE := func(name, clusterID string) *workflowexecutionv1alpha1.WorkflowExecution {
		return &workflowexecutionv1alpha1.WorkflowExecution{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "kubernaut-system"},
			Spec: workflowexecutionv1alpha1.WorkflowExecutionSpec{
				TargetResource: "default/apps/v1/Deployment/web",
				ClusterID:      clusterID,
				WorkflowRef: workflowexecutionv1alpha1.WorkflowRef{
					WorkflowSnapshot: sharedtypes.WorkflowSnapshot{ExecutionEngine: "job"},
				},
			},
			Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{
				Phase:       workflowexecutionv1alpha1.PhasePending,
				ExecutionRef: &corev1.LocalObjectReference{Name: name + "-job"},
			},
		}
	}

	// buildReconciler wires a reconciler whose execution client reads
	// through factoryReader (what the existence check sees) while APIReader
	// reads through authoritativeReader (what the hub confirmation sees).
	buildReconciler := func(wfe *workflowexecutionv1alpha1.WorkflowExecution, factoryReader, authoritativeReader client.Client, auditFail bool) *WorkflowExecutionReconciler {
		scheme := runtime.NewScheme()
		Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(batchv1.AddToScheme(scheme)).To(Succeed())
		c := authoritativeReader
		if c == nil {
			c = fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(wfe).
				WithStatusSubresource(wfe).
				Build()
		}
		store := audit.AuditStore(&recordingAuditStore2792{})
		if auditFail {
			store = &failingAuditStore2796{}
		}
		return &WorkflowExecutionReconciler{
			Client:             c,
			APIReader:          c,
			Scheme:             scheme,
			Recorder:           record.NewFakeRecorder(10),
			StatusManager:      westatus.NewManager(c),
			PhaseManager:       wephase.NewManager(),
			AuditManager:       weaudit.NewManager(store, logr.Discard()),
			ExecutionNamespace: "kubernaut-system",
			ClientFactory:      staticClientFactory2796{c: staticClient2796{reader: factoryReader}},
		}
	}

	factoryWithoutJob := func(scheme *runtime.Scheme) client.Client {
		return fake.NewClientBuilder().WithScheme(scheme).Build()
	}

	It("UT-WE-2792-017a: hub informer-cache lag does not terminal-mark — the authoritative read finds the backend", func() {
		ctx := context.Background()
		scheme := runtime.NewScheme()
		Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(batchv1.AddToScheme(scheme)).To(Succeed())
		wfe := newPendingJobWFE("wfe-017-hub-lag", "")
		job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "wfe-017-hub-lag-job", Namespace: "kubernaut-system"}}
		authoritative := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(wfe, job).
			WithStatusSubresource(wfe).
			Build()
		reconciler := buildReconciler(wfe, factoryWithoutJob(scheme), authoritative, false)

		exists, result, err, shouldReturn := reconciler.checkPendingJobResource(ctx, wfe, "wfe-017-hub-lag-job", logr.Discard())
		Expect(err).NotTo(HaveOccurred())
		Expect(shouldReturn).To(BeFalse())
		Expect(exists).To(BeTrue(),
			"the backend is present on the authoritative read: informer lag must not fail the WFE")
		Expect(result).To(Equal(ctrl.Result{}))

		var got workflowexecutionv1alpha1.WorkflowExecution
		Expect(authoritative.Get(ctx, client.ObjectKeyFromObject(wfe), &got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhasePending),
			"no terminal mark on cache lag")
	})

	It("UT-WE-2792-017b: a confirmed hub absence terminal-marks only after the started-audit retry succeeds", func() {
		ctx := context.Background()
		scheme := runtime.NewScheme()
		Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(batchv1.AddToScheme(scheme)).To(Succeed())
		wfe := newPendingJobWFE("wfe-017-hub-gone", "")
		authoritative := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(wfe).
			WithStatusSubresource(wfe).
			Build()
		reconciler := buildReconciler(wfe, factoryWithoutJob(scheme), authoritative, false)

		_, _, err, shouldReturn := reconciler.checkPendingJobResource(ctx, wfe, "wfe-017-hub-gone-job", logr.Discard())
		Expect(shouldReturn).To(BeTrue())
		Expect(err).NotTo(HaveOccurred(),
			"the terminal mark is a decision, not an error")

		var got workflowexecutionv1alpha1.WorkflowExecution
		Expect(authoritative.Get(ctx, client.ObjectKeyFromObject(wfe), &got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhaseFailed),
			"an authoritative absence terminal-marks after the audit retry")
	})

	It("UT-WE-2792-017c: a failed started-audit retry keeps the WFE Pending instead of terminal-marking", func() {
		ctx := context.Background()
		scheme := runtime.NewScheme()
		Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(batchv1.AddToScheme(scheme)).To(Succeed())
		wfe := newPendingJobWFE("wfe-017-audit-fail", "")
		authoritative := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(wfe).
			WithStatusSubresource(wfe).
			Build()
		reconciler := buildReconciler(wfe, factoryWithoutJob(scheme), authoritative, true)

		_, _, err, shouldReturn := reconciler.checkPendingJobResource(ctx, wfe, "wfe-017-audit-fail-job", logr.Discard())
		Expect(shouldReturn).To(BeTrue())
		Expect(err).To(HaveOccurred(),
			"the audit retry failure is a requeue error, not a terminal decision")

		var got workflowexecutionv1alpha1.WorkflowExecution
		Expect(authoritative.Get(ctx, client.ObjectKeyFromObject(wfe), &got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhasePending),
			"the mandatory started audit must not be skipped by a terminal mark")
	})

	It("UT-WE-2792-017d: a remote NotFound requires a second observation after the confirm delay", func() {
		ctx := context.Background()
		scheme := runtime.NewScheme()
		Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(batchv1.AddToScheme(scheme)).To(Succeed())
		wfe := newPendingJobWFE("wfe-017-remote", "prod-east")
		authoritative := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(wfe).
			WithStatusSubresource(wfe).
			Build()
		reconciler := buildReconciler(wfe, factoryWithoutJob(scheme), authoritative, false)

		By("first observation: record the condition and requeue")
		_, result, err, shouldReturn := reconciler.checkPendingJobResource(ctx, wfe, "wfe-017-remote-job", logr.Discard())
		Expect(shouldReturn).To(BeTrue())
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(backendNotFoundConfirmDelay),
			"the confirmation is spaced across reconciles")

		var got workflowexecutionv1alpha1.WorkflowExecution
		Expect(authoritative.Get(ctx, client.ObjectKeyFromObject(wfe), &got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhasePending),
			"a single remote NotFound never terminal-marks")
		cond := condOf(&got)
		Expect(cond).NotTo(BeNil(), "the first observation is persisted")

		By("second observation before the delay elapsed: still requeueing")
		wfe.Status.Conditions = got.Status.Conditions
		_, result, err, shouldReturn = reconciler.checkPendingJobResource(ctx, wfe, "wfe-017-remote-job", logr.Discard())
		Expect(shouldReturn).To(BeTrue())
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeNumerically(">", 0))

		By("second observation after the delay: promote to the persisted second observation, not yet terminal")
		stale := metav1.NewTime(time.Now().Add(-backendNotFoundConfirmDelay - time.Second))
		cond.LastTransitionTime = stale
		wfe.Status.Conditions = got.Status.Conditions
		_, result, err, shouldReturn = reconciler.checkPendingJobResource(ctx, wfe, "wfe-017-remote-job", logr.Discard())
		Expect(shouldReturn).To(BeTrue())
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(shortObservationRequeue),
			"the promotion requeues short for the confirming observation")
		Expect(authoritative.Get(ctx, client.ObjectKeyFromObject(wfe), &got)).To(Succeed())
		promoted := condOf(&got)
		Expect(promoted).NotTo(BeNil())
		Expect(promoted.Reason).To(Equal(reasonSecondNotFoundObservation),
			"the second observation is persisted before it is relied upon")
		Expect(got.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhasePending),
			"the promotion is not a terminal decision")

		By("third observation sees the persisted second observation: terminal after the audit retry")
		wfe2 := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(authoritative.Get(ctx, client.ObjectKeyFromObject(wfe), wfe2)).To(Succeed())
		_, _, err, shouldReturn = reconciler.checkPendingJobResource(ctx, wfe2, "wfe-017-remote-job", logr.Discard())
		Expect(shouldReturn).To(BeTrue())
		Expect(err).NotTo(HaveOccurred())
		Expect(authoritative.Get(ctx, client.ObjectKeyFromObject(wfe), &got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhaseFailed))
	})
})

func condOf(wfe *workflowexecutionv1alpha1.WorkflowExecution) *metav1.Condition {
	for i := range wfe.Status.Conditions {
		if wfe.Status.Conditions[i].Type == weconditions.ConditionBackendNotFoundObserved {
			return &wfe.Status.Conditions[i]
		}
	}
	return nil
}

// UT-WE-2792-017e/017f close the two gaps found by the #2796
// implementation review: the confirmation must restart after the backend
// reappeared (a cleared condition is no observation), and the Tekton
// hub-lag path must not fall through into a create/collision terminal
// mark.
var _ = Describe("Missing-backend confirmation contract, review round 2 (#2796)", func() {
	newTektonWFE := func(name, clusterID string, refName string) *workflowexecutionv1alpha1.WorkflowExecution {
		wfe := &workflowexecutionv1alpha1.WorkflowExecution{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "kubernaut-system"},
			Spec: workflowexecutionv1alpha1.WorkflowExecutionSpec{
				TargetResource: "default/apps/v1/Deployment/web",
				ClusterID:      clusterID,
				WorkflowRef: workflowexecutionv1alpha1.WorkflowRef{
					WorkflowSnapshot: sharedtypes.WorkflowSnapshot{ExecutionEngine: "tekton"},
				},
			},
			Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{
				Phase:       workflowexecutionv1alpha1.PhasePending,
				ExecutionRef: &corev1.LocalObjectReference{Name: refName},
			},
		}
		return wfe
	}

	It("UT-WE-2792-017e: a reappear-then-disappear sequence restarts the confirmation from scratch", func() {
		ctx := context.Background()
		scheme := runtime.NewScheme()
		Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(batchv1.AddToScheme(scheme)).To(Succeed())
		Expect(tektonv1.AddToScheme(scheme)).To(Succeed())
		wfe := newTektonWFE("wfe-017e-reappear", "prod-east", "wfe-017e-reappear-pr")
		c := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(wfe).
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
			ClientFactory:      staticClientFactory2796{c: staticClient2796{reader: fake.NewClientBuilder().WithScheme(scheme).Build()}},
		}

		// First disappearance: first observation recorded, requeue.
		_, result, err, shouldReturn := reconciler.recordPendingSelectionAudit(ctx, wfe, logr.Discard())
		Expect(shouldReturn).To(BeTrue())
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(backendNotFoundConfirmDelay))

		// The backend reappears: the condition is cleared (False, timestamp
		// moved to the clear time), then ages well past the delay.
		Expect(reconciler.clearBackendNotFoundObserved(ctx, wfe)).To(Succeed())
		got := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(wfe), got)).To(Succeed())
		cond := condOf(got)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		cond.LastTransitionTime = metav1.NewTime(time.Now().Add(-backendNotFoundConfirmDelay - time.Minute))

		// A FRESH NotFound must restart from the first observation — not
		// confirm off the stale (cleared) condition's aged timestamp.
		wfe2 := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(wfe), wfe2)).To(Succeed())
		wfe2.Status.Conditions = got.Status.Conditions
		_, result, err, shouldReturn = reconciler.recordPendingSelectionAudit(ctx, wfe2, logr.Discard())
		Expect(shouldReturn).To(BeTrue())
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(backendNotFoundConfirmDelay),
			"a cleared condition is no observation: the confirmation restarts, never confirms off the stale timestamp")
		final := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(wfe), final)).To(Succeed())
		Expect(final.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhasePending),
			"no terminal mark off a single fresh NotFound")
	})

	It("UT-WE-2792-017f: a Tekton hub cache-lag NotFound continues with the resource marked existing — no create, no terminal mark", func() {
		ctx := context.Background()
		scheme := runtime.NewScheme()
		Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(tektonv1.AddToScheme(scheme)).To(Succeed())
		wfe := newTektonWFE("wfe-017f-hub-lag", "", "wfe-017f-hub-lag-pr")
		// The Tekton existence check probes the target-derived resource name
		// (weexecutor.ExecutionResourceName), not the ExecutionRef name.
		pr := &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{
			Name:      weexecutor.ExecutionResourceName(wfe.Spec.TargetResource),
			Namespace: "kubernaut-system",
		}}
		// The authoritative (APIReader) client HAS the PipelineRun; the
		// factory's client (stale cache) does not.
		authoritative := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(wfe, pr).
			WithStatusSubresource(wfe).
			Build()
		staleFactoryReader := fake.NewClientBuilder().WithScheme(scheme).Build()
		reconciler := &WorkflowExecutionReconciler{
			Client:             authoritative,
			APIReader:          authoritative,
			Scheme:             scheme,
			Recorder:           record.NewFakeRecorder(10),
			StatusManager:      westatus.NewManager(authoritative),
			PhaseManager:       wephase.NewManager(),
			AuditManager:       weaudit.NewManager(&recordingAuditStore2792{}, logr.Discard()),
			ExecutionNamespace: "kubernaut-system",
			ClientFactory:      staticClientFactory2796{c: staticClient2796{reader: staleFactoryReader}},
		}

		_, _, err, shouldReturn := reconciler.recordPendingSelectionAudit(ctx, wfe, logr.Discard())
		Expect(err).NotTo(HaveOccurred())
		Expect(shouldReturn).To(BeFalse(),
			"a disproven NotFound continues the pending flow, it does not terminal-mark or error")

		got := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(authoritative.Get(ctx, client.ObjectKeyFromObject(wfe), got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhasePending),
			"the hub-lag path never terminal-marks a WFE whose backend exists")
	})
})

// UT-WE-2792-017g drives the FULL pending reconcile through the cache-lag
// sequence (#2796, CodeRabbit 7A1GDJ): the stale execution client reports
// NotFound for a backend the authoritative reader can see, at BOTH the
// existence check and the post-AlreadyExists collision verification. The
// WFE must never reach a terminal RaceConditionError/Unknown mark.
var _ = Describe("Full pending-reconcile cache-lag sequence (#2796)", func() {
	It("UT-WE-2792-017g: a stale-cache NotFound at the existence check AND the collision verification never terminal-marks", func() {
		ctx := context.Background()
		scheme := runtime.NewScheme()
		Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(remediationworkflowv1.AddToScheme(scheme)).To(Succeed())
		Expect(tektonv1.AddToScheme(scheme)).To(Succeed())
		Expect(corev1.AddToScheme(scheme)).To(Succeed())

		wfe := &workflowexecutionv1alpha1.WorkflowExecution{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "wfe-017g-cache-lag",
				Namespace: "default",
				UID:       "uid-wfe-017g",
			},
			Spec: workflowexecutionv1alpha1.WorkflowExecutionSpec{
				TargetResource: "default/apps/v1/Deployment/cache-lag",
				ClusterID:      "",
				WorkflowRef: workflowexecutionv1alpha1.WorkflowRef{
					WorkflowSnapshot: sharedtypes.WorkflowSnapshot{
						Version:         "v1",
						ExecutionBundle: "ghcr.io/kubernaut/workflows/restart:v1.0.0",
						ExecutionEngine: "tekton",
					},
				},
				Parameters: sharedtypes.TypedParameterMap{},
			},
			Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{
				Phase:       workflowexecutionv1alpha1.PhasePending,
				ExecutionRef: &corev1.LocalObjectReference{Name: "cache-lag-pr"},
			},
		}
		rw := &remediationworkflowv1.RemediationWorkflow{ObjectMeta: metav1.ObjectMeta{Name: "rw-017g", Namespace: "default"}}
		content, err := contenthash.MarshalCleanCRDContent(rw)
		Expect(err).NotTo(HaveOccurred())
		rw.Status.WorkflowID = contenthash.DeterministicUUID(contenthash.ComputeContentHash(string(content)))
		wfe.Spec.WorkflowRef.WorkflowID = rw.Status.WorkflowID

		// The backend exists (with our owner labels) in the authoritative
		// store; the stale cache lane cannot see it.
		pr := &tektonv1.PipelineRun{
			ObjectMeta: metav1.ObjectMeta{
				Name:      weexecutor.ExecutionResourceName(wfe.Spec.TargetResource),
				Namespace: "kubernaut-workflows",
				Labels: map[string]string{
					"kubernaut.ai/workflow-execution": wfe.Name,
					"kubernaut.ai/source-namespace":   wfe.Namespace,
				},
			},
		}

		authoritative := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(wfe, rw, pr).
			WithStatusSubresource(wfe).
			WithIndex(&workflowexecutionv1alpha1.WorkflowExecution{}, "spec.targetResource", func(obj client.Object) []string {
				return []string{obj.(*workflowexecutionv1alpha1.WorkflowExecution).Spec.TargetResource}
			}).
			WithIndex(&remediationworkflowv1.RemediationWorkflow{}, "status.workflowId", func(obj client.Object) []string {
				return []string{obj.(*remediationworkflowv1.RemediationWorkflow).Status.WorkflowID}
			}).
			Build()
		staleReader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(wfe, rw).Build()

		registry := weexecutor.NewRegistry()
		tektonExec := weexecutor.NewTektonExecutor(authoritative)
		registry.Register(tektonExec.Engine(), tektonExec)

		reconciler := &WorkflowExecutionReconciler{
			Client:             authoritative,
			APIReader:          authoritative,
			Scheme:             scheme,
			Recorder:           record.NewFakeRecorder(20),
			StatusManager:      westatus.NewManager(authoritative),
			PhaseManager:       wephase.NewManager(),
			AuditManager:       weaudit.NewManager(&recordingAuditStore2792{}, logr.Discard()),
			ExecutionNamespace: "kubernaut-workflows",
			CatalogNamespace:   "default",
			CooldownPeriod:     5 * time.Minute,
			ExecutorRegistry:   registry,
			ClientFactory:      staticClientFactory2796{c: staticClient2796{reader: staleReader}},
		}

		_, reconcileErr := reconciler.reconcilePending(ctx, wfe)
		Expect(reconcileErr).NotTo(HaveOccurred(),
			"the cache-lag sequence resolves through authoritative reads, never an error")

		persisted := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(authoritative.Get(ctx, client.ObjectKeyFromObject(wfe), persisted)).To(Succeed())
		if persisted.Status.Phase == workflowexecutionv1alpha1.PhaseFailed {
			Fail(fmt.Sprintf("a live backend seen through a stale cache must never terminal-mark; reason=%s message=%s events=%v",
				persisted.Status.FailureReason, persisted.Status.FailureDetails.Message, persistRecorderEvents(reconciler)))
		}
		if persisted.Status.FailureDetails != nil {
			Expect(persisted.Status.FailureDetails.Reason).NotTo(BeElementOf("RaceConditionError", "Unknown", "ConfigurationError"),
				"the collision lane must classify from the authoritative read, not the stale one")
		}
		// Either the backend was adopted (progress, with the normal
		// status-poll requeue) or the reconcile requeued — both are correct
		// non-terminal outcomes.
		Expect(persisted.Status.ExecutionRef).NotTo(BeNil())
	})
})

func persistRecorderEvents(r *WorkflowExecutionReconciler) []string {
	rec := r.Recorder.(*record.FakeRecorder)
	var out []string
	for {
		select {
		case e := <-rec.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

// UT-WE-2792-017h/i close the round-3 gaps (#2796, CodeRabbit 7A1GDJ): a
// failed condition clear must not let a later single NotFound confirm off
// the stale timestamp, and the Job executor's post-AlreadyExists
// verification NotFound must preserve the collision classification.
var _ = Describe("Confirmation reset across reconciles and Job create-collision (#2796)", func() {
	It("UT-WE-2792-017h: a stale first observation left by a failed clear promotes — a single fresh NotFound never confirms", func() {
		ctx := context.Background()
		scheme := runtime.NewScheme()
		Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(tektonv1.AddToScheme(scheme)).To(Succeed())
		wfe := &workflowexecutionv1alpha1.WorkflowExecution{
			ObjectMeta: metav1.ObjectMeta{Name: "wfe-017h-failed-clear", Namespace: "kubernaut-system"},
			Spec: workflowexecutionv1alpha1.WorkflowExecutionSpec{
				TargetResource: "default/apps/v1/Deployment/web",
				ClusterID:      "prod-east",
				WorkflowRef: workflowexecutionv1alpha1.WorkflowRef{
					WorkflowSnapshot: sharedtypes.WorkflowSnapshot{ExecutionEngine: "tekton"},
				},
			},
			Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{
				Phase:       workflowexecutionv1alpha1.PhasePending,
				ExecutionRef: &corev1.LocalObjectReference{Name: "wfe-017h-failed-clear-pr"},
				// A first observation left behind by a FAILED clear: True,
				// aged well past the delay.
				Conditions: []metav1.Condition{{
					Type:               weconditions.ConditionBackendNotFoundObserved,
					Status:             metav1.ConditionTrue,
					Reason:             reasonFirstNotFoundObservation,
					LastTransitionTime: metav1.NewTime(time.Now().Add(-backendNotFoundConfirmDelay - time.Minute)),
				}},
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(wfe).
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
			ClientFactory:      staticClientFactory2796{c: staticClient2796{reader: fake.NewClientBuilder().WithScheme(scheme).Build()}},
		}

		By("a fresh NotFound against the stale first observation: promote, never confirm")
		_, result, err, shouldReturn := reconciler.recordPendingSelectionAudit(ctx, wfe, logr.Discard())
		Expect(shouldReturn).To(BeTrue())
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(shortObservationRequeue),
			"the stale observation promotes to a persisted second observation — the deletion is NOT confirmed yet")

		got := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(wfe), got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhasePending),
			"a single fresh NotFound after a failed clear never terminal-marks")
		promoted := condOf(got)
		Expect(promoted).NotTo(BeNil())
		Expect(promoted.Reason).To(Equal(reasonSecondNotFoundObservation))

		By("the next NotFound sees the persisted second observation and confirms")
		wfe2 := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(wfe), wfe2)).To(Succeed())
		_, _, err, shouldReturn = reconciler.recordPendingSelectionAudit(ctx, wfe2, logr.Discard())
		Expect(shouldReturn).To(BeTrue())
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(wfe), got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhaseFailed),
			"confirmation requires a NotFound reconcile that OBSERVES the persisted second observation")
	})

	It("UT-WE-2792-017i: a Job executor verification NotFound preserves the collision classification — requeue, never terminal", func() {
		ctx := context.Background()
		scheme := runtime.NewScheme()
		Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(batchv1.AddToScheme(scheme)).To(Succeed())

		wfe := &workflowexecutionv1alpha1.WorkflowExecution{
			ObjectMeta: metav1.ObjectMeta{Name: "wfe-017i-job-collision", Namespace: "kubernaut-system"},
			Spec: workflowexecutionv1alpha1.WorkflowExecutionSpec{
				TargetResource: "default/apps/v1/Deployment/web",
				ClusterID:      "prod-east",
				WorkflowRef: workflowexecutionv1alpha1.WorkflowRef{
					WorkflowSnapshot: sharedtypes.WorkflowSnapshot{ExecutionEngine: "job"},
				},
				RemediationRequestRef: corev1.ObjectReference{Name: "rr-017i", UID: "uid-rr-017i"},
			},
			Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{
				Phase: workflowexecutionv1alpha1.PhasePending,
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(wfe).
			WithStatusSubresource(wfe).
			Build()

		// The Job executor's client: Create reports AlreadyExists (the Job
		// exists server-side) but the verification Get reads a stale cache
		// and returns NotFound.
		laggingExecutorClient := &laggingJobClient2796{}
		executorFactory := staticClientFactory2796{c: laggingExecutorClient}
		jobExecutor := weexecutor.NewJobExecutorWithFactory(executorFactory)
		registry := weexecutor.NewRegistry()
		registry.Register(jobExecutor.Engine(), jobExecutor)

		reconciler := &WorkflowExecutionReconciler{
			Client:             c,
			APIReader:          c,
			Scheme:             scheme,
			Recorder:           record.NewFakeRecorder(10),
			StatusManager:      westatus.NewManager(c),
			PhaseManager:       wephase.NewManager(),
			AuditManager:       weaudit.NewManager(&recordingAuditStore2792{}, logr.Discard()),
			ExecutionNamespace: "kubernaut-system",
			ExecutorRegistry:   registry,
			// The collision lane's owner lookup ALSO reads the stale cache
			// and requeues on NotFound.
			ClientFactory: staticClientFactory2796{c: staticClient2796{reader: fake.NewClientBuilder().WithScheme(scheme).Build()}},
		}

		_, _, createErr, shouldReturn := reconciler.createPendingExecutionResource(
			ctx, wfe, "wfe-017i-job-collision-job", weexecutor.CreateOptions{}, logr.Discard())
		Expect(shouldReturn).To(BeTrue())
		Expect(createErr).To(HaveOccurred(),
			"the unresolvable collision requeues through the owner-lookup error, never terminal-marks")
		Expect(createErr.Error()).To(ContainSubstring("owner classification"),
			"the collision classification is preserved: the flow reached the owner lookup, not the Unknown mark")

		got := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(wfe), got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhasePending),
			"a Job whose create collided but whose verification read lagged is never terminal-marked")
	})
})

// laggingJobClient2796 models a stale cache lane for the Job executor:
// Create reports the server-side AlreadyExists, the verification Get reads
// a lagging cache and returns NotFound.
type laggingJobClient2796 struct{}

func (laggingJobClient2796) Get(_ context.Context, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
	return apierrors.NewNotFound(batchv1.Resource("jobs"), "lagging")
}

func (laggingJobClient2796) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	return nil
}

func (laggingJobClient2796) Create(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
	return apierrors.NewAlreadyExists(batchv1.Resource("jobs"), obj.GetName())
}

func (laggingJobClient2796) Delete(_ context.Context, _ client.Object, _ ...client.DeleteOption) error {
	return nil
}

// UT-WE-2792-017j drives the ACTUAL failed-clear sequence (#2796,
// CodeRabbit 7A1GDJ round 3): the backend is found but the condition-clear
// status write fails server-side, the error propagates as a requeue, and
// the stale True condition persists — the next fresh NotFound must promote,
// never confirm.
var _ = Describe("Failed condition clear across reconciles (#2796)", func() {
	It("UT-WE-2792-017j: a failed clear write propagates and leaves a stale First that only promotes", func() {
		ctx := context.Background()
		scheme := runtime.NewScheme()
		Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(tektonv1.AddToScheme(scheme)).To(Succeed())

		wfe := &workflowexecutionv1alpha1.WorkflowExecution{
			ObjectMeta: metav1.ObjectMeta{Name: "wfe-017j-failed-clear", Namespace: "kubernaut-system"},
			Spec: workflowexecutionv1alpha1.WorkflowExecutionSpec{
				TargetResource: "default/apps/v1/Deployment/web",
				ClusterID:      "prod-east",
				WorkflowRef: workflowexecutionv1alpha1.WorkflowRef{
					WorkflowSnapshot: sharedtypes.WorkflowSnapshot{ExecutionEngine: "tekton"},
				},
			},
			Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{
				Phase:       workflowexecutionv1alpha1.PhasePending,
				ExecutionRef: &corev1.LocalObjectReference{Name: "wfe-017j-failed-clear-pr"},
				Conditions: []metav1.Condition{{
					Type:               weconditions.ConditionBackendNotFoundObserved,
					Status:             metav1.ConditionTrue,
					Reason:             reasonFirstNotFoundObservation,
					LastTransitionTime: metav1.NewTime(time.Now().Add(-backendNotFoundConfirmDelay - time.Minute)),
				}},
			},
		}

		// The factory lane FINDS the backend (a PR named for the target in
		// the execution namespace), so the found-path attempts the clear;
		// the interceptor on the WFE store rejects the clear's status write
		// (a real server-side failure, not a stub).
		pr := &tektonv1.PipelineRun{ObjectMeta: metav1.ObjectMeta{
			Name:      weexecutor.ExecutionResourceName(wfe.Spec.TargetResource),
			Namespace: "kubernaut-system",
		}}
		factoryReader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pr).Build()
		clearRejected := false
		c := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(wfe).
			WithStatusSubresource(wfe).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					updated := obj.(*workflowexecutionv1alpha1.WorkflowExecution)
					if meta.FindStatusCondition(updated.Status.Conditions, weconditions.ConditionBackendNotFoundObserved) != nil &&
						meta.FindStatusCondition(updated.Status.Conditions, weconditions.ConditionBackendNotFoundObserved).Status == metav1.ConditionFalse {
						clearRejected = true
						return fmt.Errorf("etcdserver: request timed out")
					}
					return c.SubResource(subResourceName).Update(ctx, obj, opts...)
				},
			}).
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
			ClientFactory:      staticClientFactory2796{c: staticClient2796{reader: factoryReader}},
		}

		By("the backend is found but the clear write fails: the error propagates as a requeue")
		_, _, err, shouldReturn := reconciler.recordPendingSelectionAudit(ctx, wfe, logr.Discard())
		Expect(shouldReturn).To(BeTrue())
		Expect(err).To(HaveOccurred(),
			"a failed clear is a requeue error, never silently continued")
		Expect(err.Error()).To(ContainSubstring("persist backend NotFound observation clear"))
		Expect(clearRejected).To(BeTrue(), "the interceptor actually rejected the clear write")

		By("the stale True First condition persists server-side")
		got := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(wfe), got)).To(Succeed())
		stale := condOf(got)
		Expect(stale).NotTo(BeNil())
		Expect(stale.Status).To(Equal(metav1.ConditionTrue))
		Expect(stale.Reason).To(Equal(reasonFirstNotFoundObservation))
		Expect(got.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhasePending))
	})
})

// UT-WE-2792-017k/017l pin the own-backend collision contract (#2796,
// CodeRabbit 7A1GDJ rounds 4/5): the owner label alone authorizes nothing.
// An UNVERIFIED collision (the executor's verification read returned
// NotFound — cache lag or a deletion race while the create proved the Job
// exists server-side) requeues WITHOUT BOUND: it is never terminal
// evidence, and Unknown is reserved for a VERIFIED identity mismatch. A
// verified mismatch runs the bounded OwnBackendCollisionObserved protocol:
// first observation requeues (the next reconcile's existence check performs
// the real identity verification and adopts on a match), a second spaced
// observation falls back to the Unknown mark.
//
// Production-divergence note (fixture ground truth): in production both
// lanes draw clients from ONE shared ClientFactory, but the divergence this
// fixture models is reachable in both modes — remote lanes construct a
// fresh remoteClient per ClientFor call (client_factory.go), and hub lanes
// share one cached client whose informer warms BETWEEN the executor's
// verification Get (T1) and the collision-lane's owner-lookup Get (T2>T1).
// Repeated lag is possible (a broken/disconnected watch on hub; the MCP
// gateway's read-consistency for remote lanes is not established from the
// controller), which is exactly why the unverified class never
// terminal-marks.
var _ = Describe("Own-backend Job collision (#2796)", func() {
	buildCollisionWFE := func(name string) *workflowexecutionv1alpha1.WorkflowExecution {
		return &workflowexecutionv1alpha1.WorkflowExecution{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "kubernaut-system"},
			Spec: workflowexecutionv1alpha1.WorkflowExecutionSpec{
				TargetResource: "default/apps/v1/Deployment/web",
				ClusterID:      "prod-east",
				WorkflowRef: workflowexecutionv1alpha1.WorkflowRef{
					WorkflowSnapshot: sharedtypes.WorkflowSnapshot{
						ExecutionEngine: "job",
						// The declared bundle image: the 017l fixture Job
						// carries a different image so the identity check
						// fails for a genuine, VERIFIED mismatch.
						ExecutionBundle: "ghcr.io/kubernaut/workflows/restart:v1.0.0",
					},
				},
				RemediationRequestRef: corev1.ObjectReference{Name: "rr-" + name, UID: types.UID("uid-" + name)},
			},
			Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{
				Phase: workflowexecutionv1alpha1.PhasePending,
			},
		}
	}

// warmedCollisionLane returns a factory client whose Get finds a Job
// with the given owner label — the informer warmed between the
// executor's lagging verification read and this lookup.
	warmedCollisionLane := func(scheme *runtime.Scheme, ownerLabel, name string) client.Client {
		job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "kubernaut-system",
			// The lookup reads only the workflow-execution label today; the
			// fixture carries both owner labels so it cannot silently pass if
			// the lookup grows a second label requirement (#2796
			// fixture-fidelity rule).
			Labels: map[string]string{
				"kubernaut.ai/workflow-execution": ownerLabel,
				"kubernaut.ai/source-namespace":   "kubernaut-system",
			},
		}}
		job.SetGroupVersionKind(batchv1.SchemeGroupVersion.WithKind("Job"))
		return fake.NewClientBuilder().WithScheme(scheme).WithObjects(job).Build()
	}

	// mismatchedJobClient2796 models the VERIFIED-mismatch executor lane:
	// Create reports AlreadyExists and the verification Get SUCCEEDS, but
	// the served Job's image differs from the WFE's declared bundle — a
	// genuine identity mismatch, not lag.
	mismatchedJobClient2796 := func(name, ownerLabel string) weexecutor.ExecutorClient {
		return &servingJobClient2796{job: &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "kubernaut-system",
				Labels: map[string]string{
					"kubernaut.ai/workflow-execution": ownerLabel,
					"kubernaut.ai/source-namespace":   "kubernaut-system",
				},
			},
			Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "executor", Image: "ghcr.io/other/mismatched:v9"}},
			}}},
		}}
	}

	buildReconciler := func(c client.Client, executorClient weexecutor.ExecutorClient, factoryReader client.Client, scheme *runtime.Scheme) *WorkflowExecutionReconciler {
		registry := weexecutor.NewRegistry()
		jobExecutor := weexecutor.NewJobExecutorWithFactory(staticClientFactory2796{c: executorClient})
		registry.Register(jobExecutor.Engine(), jobExecutor)
		return &WorkflowExecutionReconciler{
			Client:             c,
			APIReader:          c,
			Scheme:             scheme,
			Recorder:           record.NewFakeRecorder(10),
			StatusManager:      westatus.NewManager(c),
			PhaseManager:       wephase.NewManager(),
			AuditManager:       weaudit.NewManager(&recordingAuditStore2792{}, logr.Discard()),
			ExecutionNamespace: "kubernaut-system",
			ExecutorRegistry:   registry,
			ClientFactory:      staticClientFactory2796{c: staticClient2796{reader: factoryReader}},
		}
	}

	It("UT-WE-2792-017k: an UNVERIFIED own-labeled collision requeues without bound — never the Unknown terminal", func() {
		ctx := context.Background()
		scheme := runtime.NewScheme()
		Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(batchv1.AddToScheme(scheme)).To(Succeed())
		wfe := buildCollisionWFE("wfe-017k-own-collision")
		jobName, err := weexecutor.ResolveJobExecutionResourceName(wfe)
		Expect(err).NotTo(HaveOccurred())
		c := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(wfe).
			WithStatusSubresource(wfe).
			Build()
		reconciler := buildReconciler(c, laggingJobClient2796{}, warmedCollisionLane(scheme, wfe.Name, jobName), scheme)

		_, result, createErr, shouldReturn := reconciler.createPendingExecutionResource(
			ctx, wfe, jobName, weexecutor.CreateOptions{}, logr.Discard())
		Expect(shouldReturn).To(BeTrue())
		Expect(createErr).NotTo(HaveOccurred(),
			"the unverified own-labeled collision is a requeue decision, not an error")
		Expect(result.RequeueAfter).To(Equal(backendNotFoundConfirmDelay),
			"the unverified collision requeues at the confirmation cadence")

		got := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(wfe), got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhasePending),
			"an unverified collision is never terminal evidence")
		Expect(meta.FindStatusCondition(got.Status.Conditions, weconditions.ConditionOwnBackendCollisionObserved)).To(BeNil(),
			"the bounded protocol is reserved for VERIFIED mismatches")
		Expect(persistRecorderEvents(reconciler)).To(ContainElement(ContainSubstring("CollisionUnverified")),
			"the unverified requeue emits a rate-limited Warning event for operators")

		By("regression: a DIFFERENT WFE's owner label still terminal-marks Deduplicated")
		foreignWFE := buildCollisionWFE("wfe-017k-foreign-owner")
		foreignName, err := weexecutor.ResolveJobExecutionResourceName(foreignWFE)
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Create(ctx, foreignWFE)).To(Succeed())
		foreignReconciler := buildReconciler(c, laggingJobClient2796{}, warmedCollisionLane(scheme, "some-other-wfe", foreignName), scheme)
		_, _, foreignErr, foreignReturn := foreignReconciler.createPendingExecutionResource(
			ctx, foreignWFE, foreignName, weexecutor.CreateOptions{}, logr.Discard())
		Expect(foreignReturn).To(BeTrue())
		Expect(foreignErr).NotTo(HaveOccurred())
		foreignGot := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(foreignWFE), foreignGot)).To(Succeed())
		Expect(foreignGot.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhaseFailed))
		Expect(foreignGot.Status.FailureReason).To(Equal("Deduplicated"))

		By("regression: an empty owner label still terminal-marks Unknown")
		unlabeledWFE := buildCollisionWFE("wfe-017k-unlabeled")
		unlabeledName, err := weexecutor.ResolveJobExecutionResourceName(unlabeledWFE)
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Create(ctx, unlabeledWFE)).To(Succeed())
		unlabeledJob := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: unlabeledName, Namespace: "kubernaut-system"}}
		unlabeledJob.SetGroupVersionKind(batchv1.SchemeGroupVersion.WithKind("Job"))
		unlabeledReconciler := buildReconciler(c, laggingJobClient2796{}, fake.NewClientBuilder().WithScheme(scheme).WithObjects(unlabeledJob).Build(), scheme)
		_, _, unlabeledErr, unlabeledReturn := unlabeledReconciler.createPendingExecutionResource(
			ctx, unlabeledWFE, unlabeledName, weexecutor.CreateOptions{}, logr.Discard())
		Expect(unlabeledReturn).To(BeTrue())
		Expect(unlabeledErr).NotTo(HaveOccurred())
		unlabeledGot := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(unlabeledWFE), unlabeledGot)).To(Succeed())
		Expect(unlabeledGot.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhaseFailed))
		Expect(unlabeledGot.Status.FailureReason).To(Equal("Unknown"))
	})

	It("UT-WE-2792-017k-b: a REPEATED unverified collision still requeues — a live Job is never left behind by repeated lag", func() {
		ctx := context.Background()
		scheme := runtime.NewScheme()
		Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(batchv1.AddToScheme(scheme)).To(Succeed())
		wfe := buildCollisionWFE("wfe-017k-repeated-lag")
		jobName, err := weexecutor.ResolveJobExecutionResourceName(wfe)
		Expect(err).NotTo(HaveOccurred())
		c := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(wfe).
			WithStatusSubresource(wfe).
			Build()
		reconciler := buildReconciler(c, laggingJobClient2796{}, warmedCollisionLane(scheme, wfe.Name, jobName), scheme)

		By("first cycle through the real create path: unverified requeue")
		_, result, createErr, shouldReturn := reconciler.createPendingExecutionResource(
			ctx, wfe, jobName, weexecutor.CreateOptions{}, logr.Discard())
		Expect(shouldReturn).To(BeTrue())
		Expect(createErr).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(backendNotFoundConfirmDelay))

		By("second cycle, the lag REPEATS (CodeRabbit round 5): still a requeue, never Unknown")
		fresh := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(wfe), fresh)).To(Succeed())
		_, result, createErr, shouldReturn = reconciler.createPendingExecutionResource(
			ctx, fresh, jobName, weexecutor.CreateOptions{}, logr.Discard())
		Expect(shouldReturn).To(BeTrue())
		Expect(createErr).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(backendNotFoundConfirmDelay),
			"repeated lag requeues without bound: Unknown is reserved for a verified mismatch")
		got := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(wfe), got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhasePending),
			"a live Job is never left behind by a repeated verification lag")
	})

	It("UT-WE-2792-017l: a VERIFIED own-label mismatch runs the bounded protocol — first observation requeues, second terminal-marks", func() {
		ctx := context.Background()
		scheme := runtime.NewScheme()
		Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(batchv1.AddToScheme(scheme)).To(Succeed())
		wfe := buildCollisionWFE("wfe-017l-verified-mismatch")
		jobName, err := weexecutor.ResolveJobExecutionResourceName(wfe)
		Expect(err).NotTo(HaveOccurred())
		c := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(wfe).
			WithStatusSubresource(wfe).
			Build()
		// Both the executor's verification read and the collision-lane
		// owner lookup see the SAME mismatched own-labeled Job — the
		// identity check runs and fails (image differs from the WFE's
		// declared bundle).
		mismatched := mismatchedJobClient2796(jobName, wfe.Name)
		reconciler := buildReconciler(c, mismatched, warmedCollisionLane(scheme, wfe.Name, jobName), scheme)

		By("first observation: the bounded protocol requeues")
		_, result, createErr, shouldReturn := reconciler.createPendingExecutionResource(
			ctx, wfe, jobName, weexecutor.CreateOptions{}, logr.Discard())
		Expect(shouldReturn).To(BeTrue())
		Expect(createErr).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(backendNotFoundConfirmDelay),
			"the verified mismatch requeues through the bounded protocol")
		got := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(wfe), got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhasePending))
		collision := meta.FindStatusCondition(got.Status.Conditions, weconditions.ConditionOwnBackendCollisionObserved)
		Expect(collision).NotTo(BeNil(), "the first verified-mismatch observation is persisted")

		By("second observation after the delay: the Unknown terminal mark — the loop is bounded")
		aged := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(wfe), aged)).To(Succeed())
		cond := meta.FindStatusCondition(aged.Status.Conditions, weconditions.ConditionOwnBackendCollisionObserved)
		cond.LastTransitionTime = metav1.NewTime(time.Now().Add(-backendNotFoundConfirmDelay - time.Minute))
		Expect(c.Status().Update(ctx, aged)).To(Succeed())
		fresh := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(wfe), fresh)).To(Succeed())
		_, _, createErr, shouldReturn = reconciler.createPendingExecutionResource(
			ctx, fresh, jobName, weexecutor.CreateOptions{}, logr.Discard())
		Expect(shouldReturn).To(BeTrue())
		Expect(createErr).NotTo(HaveOccurred())
		Expect(c.Get(ctx, client.ObjectKeyFromObject(wfe), got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhaseFailed),
			"a permanently mismatched own-labeled occupant eventually terminal-marks")
		Expect(got.Status.FailureReason).To(Equal("Unknown"))
	})
})

// servingJobClient2796 serves a fixed Job for every Get and AlreadyExists
// for every Create — the VERIFIED-mismatch executor lane.
type servingJobClient2796 struct {
	job *batchv1.Job
}

func (s *servingJobClient2796) Get(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	*obj.(*batchv1.Job) = *s.job
	return nil
}

func (s *servingJobClient2796) List(_ context.Context, _ client.ObjectList, _ ...client.ListOption) error {
	return nil
}

func (s *servingJobClient2796) Create(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
	return apierrors.NewAlreadyExists(batchv1.Resource("jobs"), obj.GetName())
}

func (s *servingJobClient2796) Delete(_ context.Context, _ client.Object, _ ...client.DeleteOption) error {
	return nil
}

// UT-WE-2792-017m pins the transient verification-read-error contract
// (#2796, CodeRabbit 7A1GDJ round 6): a Create AlreadyExists followed by a
// ServiceUnavailable verification read is an UNVERIFIED collision — the WFE
// stays Pending on a requeue, never the Unknown terminal mark.
var _ = Describe("Transient verification read error after create collision (#2796)", func() {
	It("UT-WE-2792-017m: AlreadyExists + ServiceUnavailable verification read requeues — never Unknown", func() {
		ctx := context.Background()
		scheme := runtime.NewScheme()
		Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())
		Expect(batchv1.AddToScheme(scheme)).To(Succeed())

		wfe := &workflowexecutionv1alpha1.WorkflowExecution{
			ObjectMeta: metav1.ObjectMeta{Name: "wfe-017m-transient-read", Namespace: "kubernaut-system"},
			Spec: workflowexecutionv1alpha1.WorkflowExecutionSpec{
				TargetResource: "default/apps/v1/Deployment/web",
				ClusterID:      "prod-east",
				WorkflowRef: workflowexecutionv1alpha1.WorkflowRef{
					WorkflowSnapshot: sharedtypes.WorkflowSnapshot{
						ExecutionEngine: "job",
						ExecutionBundle: "ghcr.io/kubernaut/workflows/restart:v1.0.0",
					},
				},
				RemediationRequestRef: corev1.ObjectReference{Name: "rr-wfe-017m", UID: types.UID("uid-wfe-017m")},
			},
			Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{
				Phase: workflowexecutionv1alpha1.PhasePending,
			},
		}
		jobName, err := weexecutor.ResolveJobExecutionResourceName(wfe)
		Expect(err).NotTo(HaveOccurred())
		c := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(wfe).
			WithStatusSubresource(wfe).
			Build()

		// The executor's lane: Create reports AlreadyExists (server truth
		// the Job exists); the verification Get fails with a REAL
		// apierrors ServiceUnavailable class.
		registry := weexecutor.NewRegistry()
		jobExecutor := weexecutor.NewJobExecutorWithFactory(staticClientFactory2796{c: &failingReadJobClient2796{}})
		registry.Register(jobExecutor.Engine(), jobExecutor)

		// The collision lane's reader is warm and finds the own-labeled Job.
		warmJob := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: "kubernaut-system",
			Labels: map[string]string{
				"kubernaut.ai/workflow-execution": wfe.Name,
				"kubernaut.ai/source-namespace":   "kubernaut-system",
			},
		}}
		warmJob.SetGroupVersionKind(batchv1.SchemeGroupVersion.WithKind("Job"))
		reconciler := &WorkflowExecutionReconciler{
			Client:             c,
			APIReader:          c,
			Scheme:             scheme,
			Recorder:           record.NewFakeRecorder(10),
			StatusManager:      westatus.NewManager(c),
			PhaseManager:       wephase.NewManager(),
			AuditManager:       weaudit.NewManager(&recordingAuditStore2792{}, logr.Discard()),
			ExecutionNamespace: "kubernaut-system",
			ExecutorRegistry:   registry,
			ClientFactory:      staticClientFactory2796{c: staticClient2796{reader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(warmJob).Build()}},
		}

		_, result, createErr, shouldReturn := reconciler.createPendingExecutionResource(
			ctx, wfe, jobName, weexecutor.CreateOptions{}, logr.Discard())
		Expect(shouldReturn).To(BeTrue())
		Expect(createErr).NotTo(HaveOccurred(),
			"the unverified collision is a requeue decision, not an error")
		Expect(result.RequeueAfter).To(Equal(backendNotFoundConfirmDelay))

		got := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(wfe), got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhasePending),
			"a verification read error on a backend the create proved exists is never terminal evidence")
		Expect(meta.FindStatusCondition(got.Status.Conditions, weconditions.ConditionOwnBackendCollisionObserved)).To(BeNil(),
			"the bounded protocol is reserved for VERIFIED mismatches — its presence here would mean the unverified gate was bypassed")
		Expect(persistRecorderEvents(reconciler)).To(ContainElement(ContainSubstring("ServiceUnavailable")),
			"the CollisionUnverified event carries the failure cause for diagnosis")
	})
})

// failingReadJobClient2796 models the transient verification-read-error
// executor lane: Create reports the server-side AlreadyExists; the
// verification Get fails with a real apierrors ServiceUnavailable. The
// message text deliberately carries the "ServiceUnavailable:" token —
// StatusError.Error() renders only the custom message, so without the
// token the class is invisible to the event/cause assertions.
type failingReadJobClient2796 struct{}

func (failingReadJobClient2796) Get(_ context.Context, key client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
	return apierrors.NewServiceUnavailable(fmt.Sprintf("ServiceUnavailable: apiserver unreachable reading %s", key.Name))
}

func (failingReadJobClient2796) List(_ context.Context, _ client.ObjectList, _ ...client.ListOption) error {
	return nil
}

func (failingReadJobClient2796) Create(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
	return apierrors.NewAlreadyExists(batchv1.Resource("jobs"), obj.GetName())
}

func (failingReadJobClient2796) Delete(_ context.Context, _ client.Object, _ ...client.DeleteOption) error {
	return nil
}
