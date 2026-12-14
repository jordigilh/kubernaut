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

// Issue #2833 (BR-AUDIT-005, SOC2 CC7.2 reconstruction completeness,
// FedRAMP AU-2/AU-3): the Cancelling/Cancelled WFE phase transitions
// previously had NO audit events — a compensating-cancelled execution was
// invisible in the durable record once its CR was cleaned up, and the
// console execution projection was unreconstructable for exactly the
// executions most likely to be disputed (cancelled remediations).
//
// This IT proves the WIRING: the controller's real cancellation flow commits
// the Cancelling transition and emits workflowexecution.phase.transitioned
// through the production reconciler path into DataStorage, carrying the
// phase pair in verbatim CRD vocabulary.

import (
	"context"
	"fmt"
	"net/http"
	"time"

	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"knative.dev/pkg/apis"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	workflowexecutionv1alpha1 "github.com/jordigilh/kubernaut/api/workflowexecution/v1alpha1"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	weaudit "github.com/jordigilh/kubernaut/pkg/workflowexecution/audit"
	"github.com/jordigilh/kubernaut/test/infrastructure"
)

var _ = Describe("WorkflowExecution phase-transition audit IT (Issue #2833, BR-AUDIT-005, CC7.2)", Label("audit", "flow"), func() {
	var workflowID string
	BeforeEach(func() { workflowID = trustedWorkflowFixture("Phase transition audit fixture", "tekton") })

	// Data Storage health URL from WE integration infrastructure (DD-TEST-002);
	// the authenticated API client comes from dsClients (DD-AUTH-014).
	dataStorageHealthURL := fmt.Sprintf("http://127.0.0.1:%d", infrastructure.WEIntegrationHealthPort)

	var dsClient *ogenclient.Client

	BeforeEach(func() {
		httpClient := &http.Client{Timeout: 5 * time.Second}
		resp, err := httpClient.Get(dataStorageHealthURL + "/readyz")
		if err != nil || resp.StatusCode != http.StatusOK {
			Fail("REQUIRED: Data Storage not available for phase-transition audit IT (DD-AUDIT-003)")
		}
		_ = resp.Body.Close()

		// DD-AUTH-014: the suite's authenticated OpenAPI client (created in
		// SynchronizedBeforeSuite with the ServiceAccount token and the
		// integration CA) — a bare NewClient here fails TLS verification
		// against the self-signed DS cert (found in the first IT run).
		dsClient = dsClients.OpenAPIClient
	})

	It("IT-WFE-2833-001: emits workflowexecution.phase.transitioned with the verbatim Cancelling phase when the parent is deleted (orphaned cancellation path)", func() {
		// BUSINESS SCENARIO (the compensation path the projection lost before #2833):
		// A controller-owned WFE whose parent RemediationRequest disappears MUST
		// enter Cancelling — and that transition MUST be durably audited so the
		// execution remains reconstructable after CR cleanup.

		// A5 (#4905419881): the test-owned finalizer pins the envtest
		// PipelineRun so RequestStop's deletion can never complete. Pinned +
		// condition-less, the tekton executor reports VerifyStopped=Unknown
		// forever (a terminal Succeeded condition would report Stopped even
		// while deletion is pending — tekton.go's VerifyStopped), so the
		// durably committed phase is GUARANTEED Cancelling: the assertion is
		// deterministic, not a race against the Cancelled progression.
		const prPinFinalizer = "kubernaut.ai/test-phase-audit-pin"

		By("1. Creating a test namespace")
		testNs := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("we-phase-audit-%d", time.Now().UnixNano())},
		}
		Expect(k8sClient.Create(ctx, testNs)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, testNs) }()

		By("2. Creating WorkflowExecution with a live parent (BUSINESS LOGIC TRIGGER)")
		wfeName := fmt.Sprintf("phase-audit-wfe-%d", time.Now().UnixNano())
		wfe := &workflowexecutionv1alpha1.WorkflowExecution{
			ObjectMeta: metav1.ObjectMeta{
				Name:       wfeName,
				Namespace:  testNs.Name,
				Generation: 1,
			},
			Spec: workflowexecutionv1alpha1.WorkflowExecutionSpec{
				RemediationRequestRef: corev1.ObjectReference{
					APIVersion: "remediation.kubernaut.ai/v1alpha1",
					Kind:       "RemediationRequest",
					Name:       "test-rr-" + wfeName,
					Namespace:  testNs.Name,
				},
				WorkflowRef: workflowexecutionv1alpha1.WorkflowRef{
					WorkflowSnapshot: sharedtypes.WorkflowSnapshot{
						WorkflowID:      workflowID,
						WorkflowName:    "test-workflow",
						ActionType:      "RestartPod",
						Version:         "v1.0.0",
						ExecutionBundle: "ghcr.io/kubernaut/workflows/test@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
						ExecutionEngine: "tekton",
					},
				},
				TargetResource: fmt.Sprintf("%s/apps/v1/Deployment/test-app", testNs.Name),
				Parameters:     sharedtypes.TypedParameterMap{},
			},
		}
		Expect(createWorkflowExecutionWithActiveParent(ctx, wfe)).To(Succeed())
		correlationID := "test-rr-" + wfeName

		By("3. Waiting for the controller to durably reach the Running phase")
		// Running is the deterministic pre-transition phase this IT asserts in
		// step 7: the backend is a fake envtest PipelineRun that never
		// completes, so the WFE stays Running until the parent delete.
		Eventually(func() string {
			var updated workflowexecutionv1alpha1.WorkflowExecution
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: wfe.Name, Namespace: wfe.Namespace}, &updated); err != nil {
				return ""
			}
			return updated.Status.Phase
		}, 15*time.Second, 500*time.Millisecond).Should(Equal(workflowexecutionv1alpha1.PhaseRunning),
			"Controller should durably start the workflow execution before cancellation")

		By("3b. Pinning the fake PipelineRun with a test-owned finalizer (A5 determinism)")
		// The fake envtest PipelineRun must never acquire a terminal
		// Succeeded condition: with one, the tekton executor reports Stopped
		// even while deletion is pending and the Cancelling window collapses.
		// Condition-less + finalizer-pinned yields VerifyStopped=Unknown.
		pr, err := waitForPipelineRunCreation(wfe.Name, 15*time.Second)
		Expect(err).NotTo(HaveOccurred(), "the fake PipelineRun must exist before the parent delete")
		Expect(pr.Status.GetCondition(apis.ConditionSucceeded)).To(BeNil(),
			"PRECONDITION (A5): the fake PipelineRun must be condition-less — a terminal Succeeded condition collapses the deterministic Cancelling window")
		controllerutil.AddFinalizer(pr, prPinFinalizer)
		Expect(k8sClient.Update(ctx, pr)).To(Succeed())
		DeferCleanup(func() {
			pinned := &tektonv1.PipelineRun{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: pr.Name, Namespace: pr.Namespace}, pinned); err != nil {
				Expect(client.IgnoreNotFound(err)).To(Succeed())
				return
			}
			controllerutil.RemoveFinalizer(pinned, prPinFinalizer)
			Expect(k8sClient.Update(ctx, pinned)).To(Succeed())
		})

		By("4. Deleting the parent RemediationRequest (orphaned cancellation trigger)")
		parent := &remediationv1.RemediationRequest{
			ObjectMeta: metav1.ObjectMeta{Name: correlationID, Namespace: testNs.Name},
		}
		Expect(k8sClient.Delete(ctx, parent)).To(Succeed())

		By("5. Waiting for the WFE to durably commit the Cancelling phase (BUSINESS LOGIC)")
		// A5: the pinned, condition-less PipelineRun makes the backend
		// stop-verification report Unknown on every retry, so the committed
		// phase is guaranteed Cancelling — never a race against the Cancelled
		// progression that an unpinned fixture allowed.
		Eventually(func() string {
			var updated workflowexecutionv1alpha1.WorkflowExecution
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: wfe.Name, Namespace: wfe.Namespace}, &updated); err != nil {
				return ""
			}
			return updated.Status.Phase
		}, 20*time.Second, 500*time.Millisecond).Should(Equal(workflowexecutionv1alpha1.PhaseCancelling),
			"BR-WE compensation: an orphaned WFE MUST durably commit the Cancelling phase while its pinned backend is not yet verified stopped")

		By("6. Querying Data Storage for the phase.transitioned audit event (SIDE EFFECT)")
		flushAuditBuffer()
		var transitionEvents []ogenclient.AuditEvent
		Eventually(func() int {
			resp, err := dsClient.QueryAuditEvents(context.Background(), ogenclient.QueryAuditEventsParams{
				EventType:     ogenclient.NewOptString(weaudit.EventTypePhaseTransitioned),
				EventCategory: ogenclient.NewOptString("workflowexecution"),
				CorrelationID: ogenclient.NewOptString(correlationID),
			})
			if err != nil {
				GinkgoWriter.Printf("Failed to query audit events: %v\n", err)
				return 0
			}
			transitionEvents = resp.Data
			return len(transitionEvents)
		}, 20*time.Second, 1*time.Second).Should(BeNumerically(">=", 1),
			"BR-AUDIT-005 (Issue #2833): the Cancelling transition MUST be durably audited — without it, cancelled executions are unreconstructable after CR cleanup (CC7.2)")

		By("7. Validating the Cancelling transition event carries verbatim CRD vocabulary")
		// A5: the pin guarantees the Cancelling commit, but select the event
		// by its PAIR as defense-in-depth — never by list position; the
		// durable proof of the orphaned-cancellation transition is the pair
		// itself.
		var cancellingEvent *ogenclient.AuditEvent
		for i := range transitionEvents {
			p, ok := transitionEvents[i].EventData.GetWorkflowExecutionAuditPayload()
			if !ok {
				continue
			}
			if string(p.Phase) == workflowexecutionv1alpha1.PhaseCancelling &&
				p.PreviousPhase.IsSet() &&
				string(p.PreviousPhase.Value) == workflowexecutionv1alpha1.PhaseRunning {
				cancellingEvent = &transitionEvents[i]
				break
			}
		}
		Expect(cancellingEvent).NotTo(BeNil(),
			"the Running→Cancelling pair MUST be durably recorded regardless of how far the cancellation progressed afterwards")
		Expect(cancellingEvent.EventCategory).To(Equal(ogenclient.AuditEventEventCategoryWorkflowexecution))
		Expect(cancellingEvent.EventAction).To(Equal("transitioned"))
		Expect(cancellingEvent.CorrelationID).To(Equal(correlationID))
		Expect(cancellingEvent.EventType).To(Equal(weaudit.EventTypePhaseTransitioned))

		// AU-3 wire-level content check: the phase pair itself must carry the
		// CRD vocabulary verbatim on this event (review finding #5: the DS
		// middleware proves schema-validity of SOME enum value — not that
		// THIS transition is the recorded pair).
		payload, ok := cancellingEvent.EventData.GetWorkflowExecutionAuditPayload()
		Expect(ok).To(BeTrue(), "event data must decode as the WorkflowExecutionAuditPayload union member")
		Expect(string(payload.Phase)).To(Equal(workflowexecutionv1alpha1.PhaseCancelling),
			"crd_* discipline: the audited phase must equal the committed CRD value verbatim")
		Expect(string(payload.PreviousPhase.Value)).To(Equal(workflowexecutionv1alpha1.PhaseRunning),
			"reconstruction fidelity: previous_phase must match the phase the CR durably recorded before cancellation (Running for this fixture)")
		Expect(payload.CreatedAt.IsSet()).To(BeTrue(),
			"created_at must survive CR cleanup for the projection (BR-AUDIT-005)")
	})
})
