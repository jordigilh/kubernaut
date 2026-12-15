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
	"sync"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	workflowexecutionv1alpha1 "github.com/jordigilh/kubernaut/api/workflowexecution/v1alpha1"
	pkgaudit "github.com/jordigilh/kubernaut/pkg/audit"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	weconditions "github.com/jordigilh/kubernaut/pkg/workflowexecution"
	weaudit "github.com/jordigilh/kubernaut/pkg/workflowexecution/audit"
)

// Issue #2844 (round-6 adversarial review finding 2, MAJOR): a quarantined
// phase-transition event is accepted loss whose re-emission is futile (the
// deterministic event ID repeats the same non-retryable rejection). The
// cancel lane must escalate to the terminal TransitionAuditQuarantined alarm
// instead of requeueing forever — one poison event cannot wedge the
// Cancelling/Cancelled commit or hold deletion indefinitely.
//
// BR-AUDIT-005 / ADR-032 / SOC2 CC7.2 (observable loss) / FedRAMP AU-9.
// The ONLY external dependency mocked is the DataStorage boundary; the real
// BufferedAuditStore and real WFE audit manager run the production path.

// rejectingDSClient2844 fails every batch write with a non-retryable 400.
type rejectingDSClient2844 struct {
	mu      sync.Mutex
	batches int
}

func (c *rejectingDSClient2844) StoreBatch(_ context.Context, _ []*ogenclient.AuditEventRequest) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.batches++
	return pkgaudit.NewHTTPError(400, "schema violation: terminal event rejected")
}

var _ = Describe("Phase-transition audit quarantine terminal alarm (Issue #2844, BR-AUDIT-005)", func() {
	var ctx context.Context

	newQuarantineReconciler := func() (*WorkflowExecutionReconciler, *workflowexecutionv1alpha1.WorkflowExecution, *rejectingDSClient2844) {
		dsClient := &rejectingDSClient2844{}
		store, err := pkgaudit.NewBufferedStore(dsClient, pkgaudit.Config{
			BufferSize:    100,
			BatchSize:     100,
			FlushInterval: 10 * time.Second, // no tick interference: the explicit flush is the only writer trigger
			MaxRetries:    1,
		}, "workflowexecution-controller", logr.Discard())
		Expect(err).ToNot(HaveOccurred())

		wfe := &workflowexecutionv1alpha1.WorkflowExecution{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "wfe-quarantine-2844",
				Namespace: "default",
				UID:       types.UID("quarantine-uid-2844"),
			},
			Spec: workflowexecutionv1alpha1.WorkflowExecutionSpec{
				RemediationRequestRef: corev1.ObjectReference{
					Name: "rr-quarantine-2844",
					UID:  "rr-uid-2844",
				},
				TargetResource: "default/apps/v1/Deployment/test-app",
				ClusterID:      "cluster-2844",
			},
			Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{
				Phase: workflowexecutionv1alpha1.PhaseRunning,
			},
		}

		scheme := runtime.NewScheme()
		Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())
		reconciler := &WorkflowExecutionReconciler{
			Client:       fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(wfe).Build(),
			AuditManager: weaudit.NewManager(store, logr.Discard()),
			Recorder:     record.NewFakeRecorder(8),
		}
		Expect(reconciler.Client.Create(ctx, wfe)).To(Succeed())
		return reconciler, wfe, dsClient
	}

	BeforeEach(func() {
		ctx = context.Background()
	})

	// UT-WFE-2844-030: a Cancelling transition whose mandatory audit event is
	// 4xx-rejected commits WITHOUT being held and lands the terminal
	// TransitionAuditQuarantined alarm — no infinite requeue loop.
	It("UT-WFE-2844-030: commits the transition and raises the terminal alarm when the audit event is quarantined", func() {
		reconciler, wfe, _ := newQuarantineReconciler()

		fetched := wfe.DeepCopy()
		Expect(reconciler.Client.Get(ctx, types.NamespacedName{Name: wfe.Name, Namespace: wfe.Namespace}, fetched)).To(Succeed())
		before := fetched.DeepCopy().Status
		fetched.Status.Phase = workflowexecutionv1alpha1.PhaseCancelling

		// The commit is NOT held: the quarantine alarm replaces the retry loop.
		Expect(reconciler.updateCancellationStatus(ctx, fetched, before)).To(Succeed(),
			"a quarantined event is accepted loss — the transition must not be held hostage to a futile retry")

		updated := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(reconciler.Client.Get(ctx, types.NamespacedName{Name: wfe.Name, Namespace: wfe.Namespace}, updated)).To(Succeed())
		Expect(updated.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhaseCancelling))
		cond := weconditions.GetCondition(updated, weconditions.ConditionTransitionAuditRecorded)
		Expect(cond).ToNot(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(weconditions.ReasonTransitionAuditQuarantined),
			"the persistent condition reason IS the alarm (mirrors ReasonTransitionAuditUnrecoverable)")
		Expect(cond.Message).To(Equal(workflowexecutionv1alpha1.PhaseRunning),
			"the pre-transition phase is preserved for forensics despite the terminal reason")

		// The warning event is the operator-facing alarm.
		recorder := reconciler.Recorder.(*record.FakeRecorder)
		var events []string
	EventLoop:
		for {
			select {
			case e := <-recorder.Events:
				events = append(events, e)
			default:
				break EventLoop
			}
		}
		Expect(events).To(ContainElement(ContainSubstring("PhaseTransitionAuditQuarantined")))
	})

	// UT-WFE-2844-031: the hoisted retry treats the terminal quarantine alarm
	// as done — no re-emission, no wedge.
	It("UT-WFE-2844-031: retryUnrecordedTransitionAudit does not re-emit a terminally quarantined transition", func() {
		reconciler, wfe, dsClient := newQuarantineReconciler()

		fetched := wfe.DeepCopy()
		Expect(reconciler.Client.Get(ctx, types.NamespacedName{Name: wfe.Name, Namespace: wfe.Namespace}, fetched)).To(Succeed())
		before := fetched.DeepCopy().Status
		fetched.Status.Phase = workflowexecutionv1alpha1.PhaseCancelling
		Expect(reconciler.updateCancellationStatus(ctx, fetched, before)).To(Succeed())

		attemptsBefore := dsClient.batches

		updated := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(reconciler.Client.Get(ctx, types.NamespacedName{Name: wfe.Name, Namespace: wfe.Namespace}, updated)).To(Succeed())
		Expect(reconciler.retryUnrecordedTransitionAudit(ctx, updated, logr.Discard())).To(Succeed(),
			"the terminal alarm short-circuits the retry — a deterministic ID would repeat the same rejection")

		Expect(dsClient.batches).To(Equal(attemptsBefore),
			"no re-emission happens for a terminally quarantined event")
	})
})
