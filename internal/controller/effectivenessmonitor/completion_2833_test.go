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

package controller

// Issue #2833 remediation E1 (CodeRabbit #4905419860, BR-AUDIT-005, SOC2
// CC7.2, FedRAMP AU-2/AU-3): the EM completion paths
// (completeAssessment/completeAssessmentWithReason/failAssessment) previously
// captured fromPhase := ea.Status.Phase at method entry — but
// runComponentPipeline early-completes in the SAME reconcile that set
// Assessing only in memory, so the audit fabricated "Assessing" as the
// predecessor of a transition that never durably landed, and a fresh EA
// reported a predecessor it never recorded. The specs pin the CALLER wiring:
// the durable reconcile-entry phase (rctx.rawPhase) must be threaded into the
// completion paths — a fresh EA emits previous_phase unset; a durably
// committed Assessing reports Assessing.

import (
	"context"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	eav1 "github.com/jordigilh/kubernaut/api/effectivenessassessment/v1alpha1"
	emaudit "github.com/jordigilh/kubernaut/pkg/effectivenessmonitor/audit"
	emclient "github.com/jordigilh/kubernaut/pkg/effectivenessmonitor/client"
	emmetrics "github.com/jordigilh/kubernaut/pkg/effectivenessmonitor/metrics"
)

// noExecutionDSQuerier reports that no workflow ever started, driving
// runComponentPipeline into the no_execution early-completion path
// (ADR-EM-001 §5) — the exact reachable path E1 fixes.
type noExecutionDSQuerier struct{}

func (noExecutionDSQuerier) QueryPreRemediationHash(context.Context, string) (string, error) {
	return "", nil
}

func (noExecutionDSQuerier) HasWorkflowStarted(context.Context, string) (bool, error) {
	return false, nil
}

func (noExecutionDSQuerier) HasWorkflowCompleted(context.Context, string) (bool, error) {
	return false, nil
}

var _ emclient.DataStorageQuerier = noExecutionDSQuerier{}

var _ = Describe("Completion-path transition audits report the DURABLE predecessor (Issue #2833 E1, BR-AUDIT-005, CC7.2)", func() {
	var (
		ctx context.Context
	)

	BeforeEach(func() {
		ctx = context.Background()
	})

	// runEarlyCompletionReconcile reproduces the reachable E1 path: the EA
	// enters the reconcile at the given durable phase, the Assessing
	// transition is prepared in-memory (handleAssessingTransition,
	// pendingTransition), and runComponentPipeline early-completes
	// (no_execution) in the SAME reconcile — the intermediate Assessing phase
	// never durably lands before the terminal commit.
	runEarlyCompletionReconcile := func(durablePhase string) (*spyTransitionStore, *Reconciler, error) {
		ea := &eav1.EffectivenessAssessment{
			ObjectMeta: metav1.ObjectMeta{Name: "ea-e1-2833", Namespace: "default"},
			Spec:       eav1.EffectivenessAssessmentSpec{CorrelationID: "rr-e1-2833"},
			Status:     eav1.EffectivenessAssessmentStatus{Phase: durablePhase},
		}
		scheme := runtime.NewScheme()
		Expect(eav1.AddToScheme(scheme)).To(Succeed())
		store := &spyTransitionStore{}
		r := &Reconciler{
			Client:       fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(ea).Build(),
			AuditManager: emaudit.NewManager(store, logr.Discard()),
			Recorder:     record.NewFakeRecorder(8),
			Metrics:      emmetrics.NewMetricsWithRegistry(prometheus.NewRegistry()),
			DSQuerier:    noExecutionDSQuerier{},
		}
		Expect(r.Client.Create(ctx, ea)).To(Succeed())

		currentPhase := ea.Status.Phase
		if currentPhase == "" {
			currentPhase = eav1.PhasePending
		}
		rctx := &reconcileContext{
			ea:           ea,
			currentPhase: currentPhase,
			// rawPhase: the recorded value BEFORE the ""→Pending normalization
			// (Issue #2833 review finding #4).
			rawPhase: ea.Status.Phase,
		}

		// Same-reconcile in-memory Assessing transition (Step 6).
		if _, done, err := r.handleAssessingTransition(ctx, rctx); done {
			return store, r, err
		}
		// Early completion in the SAME reconcile (Steps 6b-7b).
		_, _, err := r.runComponentPipeline(ctx, rctx)
		return store, r, err
	}

	It("UT-EM-2833-010: fresh-EA early completion emits previous_phase UNSET — the in-memory Assessing never durably landed", func() {
		store, r, err := runEarlyCompletionReconcile("")

		Expect(err).NotTo(HaveOccurred())
		var got eav1.EffectivenessAssessment
		Expect(r.Client.Get(ctx, types.NamespacedName{Namespace: "default", Name: "ea-e1-2833"}, &got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(eav1.PhaseCompleted),
			"the early-completion commit is terminal")

		Expect(store.transitionEventCount()).To(Equal(1),
			"#1597 invariant: exactly ONE transition event for the co-occurring commit")
		payload, ok := store.transitionEvent().EventData.GetEffectivenessAssessmentAuditPayload()
		Expect(ok).To(BeTrue())
		Expect(string(payload.Phase.Value)).To(Equal(eav1.PhaseCompleted))
		Expect(payload.PreviousPhase.IsSet()).To(BeFalse(),
			"BUSINESS OUTCOME: a fresh EA that never durably recorded a phase emits previous_phase UNSET — the same-reconcile in-memory Assessing is NOT a durable predecessor (never a fabricated value)")
	})

	It("UT-EM-2833-011: durably-committed Assessing early completion reports previous_phase Assessing", func() {
		store, r, err := runEarlyCompletionReconcile(eav1.PhaseAssessing)

		Expect(err).NotTo(HaveOccurred())
		var got eav1.EffectivenessAssessment
		Expect(r.Client.Get(ctx, types.NamespacedName{Namespace: "default", Name: "ea-e1-2833"}, &got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(eav1.PhaseCompleted))

		Expect(store.transitionEventCount()).To(Equal(1))
		payload, ok := store.transitionEvent().EventData.GetEffectivenessAssessmentAuditPayload()
		Expect(ok).To(BeTrue())
		Expect(string(payload.PreviousPhase.Value)).To(Equal(eav1.PhaseAssessing),
			"the DURABLE reconcile-entry phase is the audited predecessor — the reconstruction reflects what the EA actually recorded")
	})
})
