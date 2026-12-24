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

// Issue #2923 (BR-AUDIT-005 / SOC2 CC7.2 / FedRAMP AU-2/AU-3): AA observes
// a terminal AgentSession result that arrived after AA's own
// checkInvestigationTimeout backstop committed PhaseFailed, and records a
// dedicated late-result audit event. White-box cells in package aianalysis,
// driving the production Reconcile path end-to-end with the
// auditEventTypeCounter store spy (mirroring duplicate_audit_on_conflict_retry_test.go).
//
// Event-type and condition literals are pinned as wire strings deliberately
// (fixture ground-truth fidelity): the cells must fail if the emitted
// event_type ever drifts from the OpenAPI discriminator value.
package aianalysis

import (
	"context"
	"fmt"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentsessionv1 "github.com/jordigilh/kubernaut/api/agentsession/v1alpha1"
	aianalysisv1 "github.com/jordigilh/kubernaut/api/aianalysis/v1alpha1"
	aianalysispkg "github.com/jordigilh/kubernaut/pkg/aianalysis"
	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	aiaudit "github.com/jordigilh/kubernaut/pkg/aianalysis/audit"
	"github.com/jordigilh/kubernaut/pkg/aianalysis/metrics"
	"github.com/jordigilh/kubernaut/pkg/aianalysis/status"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
)

// lateResultEventTypeName pins the wire event_type of the #2923 event
// (OpenAPI discriminator value in api/openapi/data-storage-v1.yaml).
const lateResultEventTypeName = "aianalysis.analysis.late_result_observed"

// lateResultConditionTypeName pins the AIAnalysisStatus.Conditions entry
// that marks a recorded late-result observation (at-most-once idempotency).
const lateResultConditionTypeName = "LateResultObserved"

// lateResultTestScheme registers AIAnalysis + AgentSession for the
// terminal-branch cells.
func lateResultTestScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	Expect(clientgoscheme.AddToScheme(s)).To(Succeed())
	Expect(aianalysisv1.AddToScheme(s)).To(Succeed())
	Expect(agentsessionv1.AddToScheme(s)).To(Succeed())
	Expect(remediationv1.AddToScheme(s)).To(Succeed())
	return s
}

// newLateResultAnalysis builds a terminal-Failed analysis (backstop
// signature) whose finalizer is already present so a single Reconcile
// reaches the terminal branch. CodeRabbit PR #2929 review: the
// BackstopExceeded marker is required — set by checkInvestigationTimeout
// when it commits the timeout failure.
func newLateResultAnalysis(name string, uid types.UID) *aianalysisv1.AIAnalysis {
	completedAt := metav1.Now()
	return &aianalysisv1.AIAnalysis{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
			UID:       uid,
			Finalizers: []string{
				FinalizerName,
			},
		},
		Spec: aianalysisv1.AIAnalysisSpec{
			RemediationRequestRef: corev1.ObjectReference{Name: "rr-" + name, Namespace: "default"},
			RemediationID:         "rr-" + name,
		},
		Status: aianalysisv1.AIAnalysisStatus{
			Phase:       PhaseFailed,
			Reason:      aianalysisv1.ReasonTransientError,
			SubReason:   aianalysisv1.SubReasonTransientError,
			CompletedAt: &completedAt,
			Conditions: []metav1.Condition{{
				Type:               aianalysispkg.ConditionBackstopExceeded,
				Status:             metav1.ConditionTrue,
				Reason:             aianalysispkg.ReasonBackstopExceeded,
				Message:            "Investigation timed out after 25m0s (limit: 25m0s)",
				LastTransitionTime: metav1.Now(),
			}},
		},
	}
}

// newLateResultAgentSession builds the child AgentSession named per the
// creator's deterministic as-<rr> convention, controller-owned by analysis
// (Kind + Name + UID — the identity the terminal branch must validate).
func newLateResultAgentSession(analysis *aianalysisv1.AIAnalysis, phase agentsessionv1.AgentSessionPhase, ownerUID types.UID) *agentsessionv1.AgentSession {
	completedAt := metav1.Now()
	return &agentsessionv1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("as-%s", analysis.Spec.RemediationRequestRef.Name),
			Namespace: analysis.Namespace,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: aianalysisv1.GroupVersion.String(),
				Kind:       "AIAnalysis",
				Name:       analysis.Name,
				UID:        ownerUID,
				Controller: ptrToBoolTrueForLateResult(),
			}},
		},
		Status: agentsessionv1.AgentSessionStatus{
			Phase:       phase,
			SessionID:   "sess-late-1",
			CompletedAt: &completedAt,
		},
	}
}

func ptrToBoolTrueForLateResult() *bool {
	b := true
	return &b
}

// newLateResultReconciler builds a minimal AIAnalysisReconciler around a
// fake client and the store spy.
func newLateResultReconciler(k8sClient client.Client, spy *lateResultAuditSpy) *AIAnalysisReconciler {
	log := logr.Discard()
	r := &AIAnalysisReconciler{
		Client:        k8sClient,
		Scheme:        k8sClient.Scheme(),
		Recorder:      record.NewFakeRecorder(50),
		Log:           log,
		Metrics:       metrics.NewMetricsWithRegistry(prometheus.NewRegistry()),
		StatusManager: status.NewManager(k8sClient, k8sClient),
		AuditClient:   aiaudit.NewAuditClient(spy, log),
	}
	return r
}

// lateResultAuditSpy counts events by type and can be switched to failing
// (embedding the established auditEventTypeCounter, mirroring
// duplicate_audit_on_conflict_retry_test.go's store spy).
type lateResultAuditSpy struct {
	auditEventTypeCounter
	failStore atomic.Bool
}

// newLateResultAuditSpy initializes the embedded counter's map (embedding
// does not run newAuditEventTypeCounter; a zero-valued spy panics on the
// first StoreAudit).
func newLateResultAuditSpy() *lateResultAuditSpy {
	return &lateResultAuditSpy{auditEventTypeCounter: *newAuditEventTypeCounter()}
}

func (s *lateResultAuditSpy) StoreAudit(ctx context.Context, event *ogenclient.AuditEventRequest) error {
	if s.failStore.Load() {
		return apierrors.NewServerTimeout(schema.GroupResource{Group: "kubernaut.ai", Resource: "auditevents"}, "store", 1)
	}
	return s.auditEventTypeCounter.StoreAudit(ctx, event)
}

var _ = Describe("AIAnalysis late terminal result observation (#2923)", func() {
	It("UT-AA-2923-001: a late Completed AgentSession on a Failed analysis records exactly one late_result_observed event", func() {
		// RED on origin/main: no observation path exists, so the count is 0.
		ctx := context.Background()
		scheme := lateResultTestScheme()
		analysis := newLateResultAnalysis("ut-2923-001", "uid-2923-001")
		as := newLateResultAgentSession(analysis, agentsessionv1.AgentSessionPhaseCompleted, "uid-2923-001")
		spy := newLateResultAuditSpy()
		k8sClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&aianalysisv1.AIAnalysis{}).
			WithObjects(analysis, as).
			Build()
		r := newLateResultReconciler(k8sClient, spy)

		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(analysis)})
		Expect(err).NotTo(HaveOccurred())

		Expect(spy.countOf(lateResultEventTypeName)).To(Equal(int32(1)),
			"the deep-tail outcome must become a reconstructable audit event (BR-AUDIT-005 / CC7.2)")

		got := &aianalysisv1.AIAnalysis{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(analysis), got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(PhaseFailed), "the analysis stays Failed (truthful: it did give up)")
		cond := findLateResultCondition(got)
		Expect(cond).NotTo(BeNil(), "the at-most-once condition is recorded")
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	})

	It("UT-AA-2923-002: no event for a Completed analysis or a non-Completed session", func() {
		ctx := context.Background()

		// Completed analysis + Completed session: normal flow, no event.
		scheme := lateResultTestScheme()
		analysis := newLateResultAnalysis("ut-2923-002a", "uid-2923-002a")
		analysis.Status.Phase = PhaseCompleted
		analysis.Status.Reason = aianalysisv1.ReasonAnalysisCompleted
		as := newLateResultAgentSession(analysis, agentsessionv1.AgentSessionPhaseCompleted, "uid-2923-002a")
		spy := newLateResultAuditSpy()
		k8sClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&aianalysisv1.AIAnalysis{}).
			WithObjects(analysis, as).
			Build()
		r := newLateResultReconciler(k8sClient, spy)
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(analysis)})
		Expect(err).NotTo(HaveOccurred())
		Expect(spy.countOf(lateResultEventTypeName)).To(Equal(int32(0)),
			"a normal-flow Completed analysis records no late-result event")

		// Failed analysis + still-Investigating session: nothing terminal to observe.
		analysis2 := newLateResultAnalysis("ut-2923-002b", "uid-2923-002b")
		as2 := newLateResultAgentSession(analysis2, agentsessionv1.AgentSessionPhaseInvestigating, "uid-2923-002b")
		spy2 := newLateResultAuditSpy()
		k8sClient2 := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&aianalysisv1.AIAnalysis{}).
			WithObjects(analysis2, as2).
			Build()
		r2 := newLateResultReconciler(k8sClient2, spy2)
		_, err = r2.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(analysis2)})
		Expect(err).NotTo(HaveOccurred())
		Expect(spy2.countOf(lateResultEventTypeName)).To(Equal(int32(0)),
			"a non-terminal AgentSession records no late-result event")
	})

	It("UT-AA-2923-003: a second reconcile does not duplicate the event", func() {
		ctx := context.Background()
		scheme := lateResultTestScheme()
		analysis := newLateResultAnalysis("ut-2923-003", "uid-2923-003")
		as := newLateResultAgentSession(analysis, agentsessionv1.AgentSessionPhaseCompleted, "uid-2923-003")
		spy := newLateResultAuditSpy()
		k8sClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&aianalysisv1.AIAnalysis{}).
			WithObjects(analysis, as).
			Build()
		r := newLateResultReconciler(k8sClient, spy)

		for i := 0; i < 2; i++ {
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(analysis)})
			Expect(err).NotTo(HaveOccurred())
		}

		Expect(spy.countOf(lateResultEventTypeName)).To(Equal(int32(1)),
			"the Conditions marker makes emission at-most-once")
	})

	It("UT-AA-2923-004: a missing child, a foreign-owned child, or an empty correlation ref record nothing and error nowhere", func() {
		ctx := context.Background()
		scheme := lateResultTestScheme()

		// Missing child (never created before the failure, or cascade-deleted).
		analysis := newLateResultAnalysis("ut-2923-004a", "uid-2923-004a")
		spy := newLateResultAuditSpy()
		k8sClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&aianalysisv1.AIAnalysis{}).
			WithObjects(analysis).
			Build()
		r := newLateResultReconciler(k8sClient, spy)
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(analysis)})
		Expect(err).NotTo(HaveOccurred(), "a missing child is a benign no-op")
		Expect(spy.countOf(lateResultEventTypeName)).To(Equal(int32(0)))

		// Same-named child owned by a different AIAnalysis incarnation.
		analysis2 := newLateResultAnalysis("ut-2923-004b", "uid-2923-004b")
		as2 := newLateResultAgentSession(analysis2, agentsessionv1.AgentSessionPhaseCompleted, "uid-OTHER")
		spy2 := newLateResultAuditSpy()
		k8sClient2 := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&aianalysisv1.AIAnalysis{}).
			WithObjects(analysis2, as2).
			Build()
		r2 := newLateResultReconciler(k8sClient2, spy2)
		_, err = r2.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(analysis2)})
		Expect(err).NotTo(HaveOccurred())
		Expect(spy2.countOf(lateResultEventTypeName)).To(Equal(int32(0)),
			"a prior incarnation's same-named AgentSession cannot fire a spurious event")

		// Empty RemediationRequestRef: no deterministic child name to Get.
		analysis3 := newLateResultAnalysis("ut-2923-004c", "uid-2923-004c")
		analysis3.Spec.RemediationRequestRef = corev1.ObjectReference{}
		spy3 := newLateResultAuditSpy()
		k8sClient3 := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&aianalysisv1.AIAnalysis{}).
			WithObjects(analysis3).
			Build()
		r3 := newLateResultReconciler(k8sClient3, spy3)
		_, err = r3.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(analysis3)})
		Expect(err).NotTo(HaveOccurred())
		Expect(spy3.countOf(lateResultEventTypeName)).To(Equal(int32(0)))
	})

	It("UT-AA-2923-008: a transient AgentSession Get error requeues; the retry emits the event", func() {
		// OCR round 1: the deep-tail steady-state rationale applies to the
		// Get exactly as to the store call — a transient Get error at the
		// one observation moment must not permanently drop the event.
		ctx := context.Background()
		scheme := lateResultTestScheme()
		analysis := newLateResultAnalysis("ut-2923-008", "uid-2923-008")
		as := newLateResultAgentSession(analysis, agentsessionv1.AgentSessionPhaseCompleted, "uid-2923-008")
		spy := newLateResultAuditSpy()
		failGet := atomic.Bool{}
		failGet.Store(true)
		k8sClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&aianalysisv1.AIAnalysis{}).
			WithObjects(analysis, as).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*agentsessionv1.AgentSession); ok && failGet.Load() {
						return apierrors.NewServerTimeout(schema.GroupResource{Group: "kubernaut.ai", Resource: "agentsessions"}, "get", 1)
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}).
			Build()
		r := newLateResultReconciler(k8sClient, spy)

		res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(analysis)})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeNumerically(">", 0),
			"a transient Get error must requeue: nothing else re-enters the terminal branch in the deep-tail steady state")
		Expect(spy.countOf(lateResultEventTypeName)).To(Equal(int32(0)))

		failGet.Store(false)
		res, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(analysis)})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeZero())
		Expect(spy.countOf(lateResultEventTypeName)).To(Equal(int32(1)),
			"the retry after recovery emits the event exactly once")
	})

	It("UT-AA-2923-009: a Failed analysis without the backstop marker records no event (ordinary processed result)", func() {
		// CodeRabbit PR #2929 review (Minor): Failed+Completed does not
		// establish "late" — an ordinary processed-but-RCA-incomplete result
		// is deliberately committed as Failed by the response processor and
		// must not record a spurious forensic event. The BackstopExceeded
		// marker (set only by checkInvestigationTimeout) is the gate.
		ctx := context.Background()
		scheme := lateResultTestScheme()
		analysis := newLateResultAnalysis("ut-2923-009", "uid-2923-009")
		analysis.Status.Conditions = nil // processed-failure shape: no marker
		as := newLateResultAgentSession(analysis, agentsessionv1.AgentSessionPhaseCompleted, "uid-2923-009")
		spy := newLateResultAuditSpy()
		k8sClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&aianalysisv1.AIAnalysis{}).
			WithObjects(analysis, as).
			Build()
		r := newLateResultReconciler(k8sClient, spy)

		res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(analysis)})
		Expect(err).NotTo(HaveOccurred())
		Expect(spy.countOf(lateResultEventTypeName)).To(Equal(int32(0)),
			"an ordinary processed result must not produce a late-result forensic record")
		Expect(res.RequeueAfter).To(BeZero())
		got := &aianalysisv1.AIAnalysis{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(analysis), got)).To(Succeed())
		Expect(findLateResultCondition(got)).To(BeNil())
	})

	It("UT-AA-2923-006: a store failure requeues without setting the condition; the retry emits the event exactly once", func() {
		ctx := context.Background()
		scheme := lateResultTestScheme()
		analysis := newLateResultAnalysis("ut-2923-006", "uid-2923-006")
		as := newLateResultAgentSession(analysis, agentsessionv1.AgentSessionPhaseCompleted, "uid-2923-006")
		spy := newLateResultAuditSpy()
		spy.failStore.Store(true)
		k8sClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&aianalysisv1.AIAnalysis{}).
			WithObjects(analysis, as).
			Build()
		r := newLateResultReconciler(k8sClient, spy)

		// Adversarial-review finding 1: in the deep-tail steady state
		// (both objects terminal, no further predicate-passing event) the
		// ONLY retry trigger is the returned Result -- the store failure
		// must requeue.
		res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(analysis)})
		Expect(err).NotTo(HaveOccurred(), "an audit-store failure is fail-open: the reconcile must not error")
		Expect(res.RequeueAfter).To(BeNumerically(">", 0),
			"a store failure must requeue: nothing else re-enters the terminal branch in the deep-tail steady state")

		got := &aianalysisv1.AIAnalysis{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(analysis), got)).To(Succeed())
		Expect(findLateResultCondition(got)).To(BeNil(),
			"the condition is NOT set when the event was not stored (retry next requeue)")

		spy.failStore.Store(false)
		res, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(analysis)})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeZero(), "a successful emission stops the requeue cadence")
		Expect(spy.countOf(lateResultEventTypeName)).To(Equal(int32(1)),
			"the retry after recovery emits the event exactly once")
	})
})

func findLateResultCondition(analysis *aianalysisv1.AIAnalysis) *metav1.Condition {
	for i := range analysis.Status.Conditions {
		if analysis.Status.Conditions[i].Type == lateResultConditionTypeName {
			return &analysis.Status.Conditions[i]
		}
	}
	return nil
}
