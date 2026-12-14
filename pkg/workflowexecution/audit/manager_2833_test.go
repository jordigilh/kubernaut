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

package audit

// Issue #2833: post-CR-cleanup reconstruction capture deltas.
//
// BR-AUDIT-005 v2.0 mandates that the WorkflowExecution status projection be
// reconstructable from audit_events alone after CR cleanup (SOC2 CC7.2
// reconstruction completeness; FedRAMP AU-3 content of audit records).
// These UTs prove the capture fields the console projection requires:
// created_at, was_execution_failure, failed_step_name, and the
// Cancelling/Cancelled phase-transition events (the phases that previously
// had no dedicated audit events).

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	workflowexecutionv1alpha1 "github.com/jordigilh/kubernaut/api/workflowexecution/v1alpha1"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
)

var _ = Describe("Issue #2833 capture deltas — buildWorkflowExecutionAuditPayload (BR-AUDIT-005, AU-3, SOC2 CC7.2)", func() {
	createdTime := metav1.NewTime(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))

	newWFE := func(failureDetails *workflowexecutionv1alpha1.FailureDetails) *workflowexecutionv1alpha1.WorkflowExecution {
		wfe := &workflowexecutionv1alpha1.WorkflowExecution{}
		wfe.Name = "wfe-2833-test"
		wfe.CreationTimestamp = createdTime
		wfe.Status.Phase = workflowexecutionv1alpha1.PhaseFailed
		wfe.Status.FailureDetails = failureDetails
		return wfe
	}

	It("UT-WFE-2833-001: sets payload.CreatedAt from the recorded CR creationTimestamp", func() {
		wfe := newWFE(nil)

		payload := buildWorkflowExecutionAuditPayload(wfe)

		Expect(payload.CreatedAt.IsSet()).To(BeTrue(),
			"BUSINESS OUTCOME: reconstruction of a deleted WFE needs the recorded creation time (CC7.2); a missing created_at makes the projection unrenderable")
		Expect(payload.CreatedAt.Value).To(Equal(createdTime.Time))
	})

	It("UT-WFE-2833-002: records was_execution_failure=true when the workflow ran and failed", func() {
		wfe := newWFE(&workflowexecutionv1alpha1.FailureDetails{
			Reason:              workflowexecutionv1alpha1.FailureReasonOOMKilled,
			WasExecutionFailure: true,
		})

		payload := buildWorkflowExecutionAuditPayload(wfe)

		Expect(payload.WasExecutionFailure.IsSet()).To(BeTrue(),
			"was_execution_failure must be captured from the CRD FailureDetails classification (DD-CONTRACT-001 v1.3)")
		Expect(payload.WasExecutionFailure.Value).To(BeTrue(),
			"true = the workflow ran and failed (post-CR-cleanup reconstruction must distinguish ran-and-failed from pre-execution failure)")
	})

	It("UT-WFE-2833-003: serializes was_execution_failure=false as a recorded classification, never an unknown", func() {
		wfe := newWFE(&workflowexecutionv1alpha1.FailureDetails{
			Reason:              workflowexecutionv1alpha1.FailureReasonImagePullBackOff,
			WasExecutionFailure: false,
		})

		payload := buildWorkflowExecutionAuditPayload(wfe)

		Expect(payload.WasExecutionFailure.IsSet()).To(BeTrue(),
			"false is a recorded classification (pre-execution failure), not an absent value — the projection always serializes it")
		Expect(payload.WasExecutionFailure.Value).To(BeFalse())
	})

	It("UT-WFE-2833-004: leaves was_execution_failure unset when no failure was recorded (success path)", func() {
		wfe := newWFE(nil)
		wfe.Status.Phase = workflowexecutionv1alpha1.PhaseCompleted

		payload := buildWorkflowExecutionAuditPayload(wfe)

		Expect(payload.WasExecutionFailure.IsSet()).To(BeFalse(),
			"no spurious classification on the success path — absence of FailureDetails means the dimension was never classified")
	})

	It("UT-WFE-2833-005: records failed_step_name verbatim from FailureDetails", func() {
		wfe := newWFE(&workflowexecutionv1alpha1.FailureDetails{
			Reason:         workflowexecutionv1alpha1.FailureReasonTaskFailed,
			FailedTaskName: "run-kubectl",
			FailedStepName: "apply-manifest",
		})

		payload := buildWorkflowExecutionAuditPayload(wfe)

		Expect(payload.FailedStepName.IsSet()).To(BeTrue(),
			"the console projection requires failed_step; previously only failed_task was captured (Issue #2833 gap)")
		Expect(payload.FailedStepName.Value).To(Equal("apply-manifest"))
		Expect(payload.FailedTaskName.Value).To(Equal("run-kubectl"))
	})
})

var _ = Describe("Issue #2833 — buildPhaseTransitionedPayload (CRD-vocabulary transitions, BR-AUDIT-005, crd_* discipline)", func() {
	It("UT-WFE-2833-006: carries the Cancelling transition in verbatim CRD vocabulary with the previous phase", func() {
		wfe := &workflowexecutionv1alpha1.WorkflowExecution{}
		wfe.Name = "wfe-cancel-transition"
		wfe.Status.Phase = workflowexecutionv1alpha1.PhaseCancelling

		payload := buildPhaseTransitionedPayload(wfe, "Running")

		Expect(payload.EventType).To(Equal(
			ogenclient.WorkflowExecutionAuditPayloadEventTypeWorkflowexecutionPhaseTransitioned),
			"dedicated transition event — Cancelling had no audit event before #2833")
		Expect(string(payload.Phase)).To(Equal("Cancelling"),
			"verbatim CRD vocabulary, never a lossy mapping (#1033 sin)")
		Expect(payload.PreviousPhase.IsSet()).To(BeTrue())
		Expect(string(payload.PreviousPhase.Value)).To(Equal("Running"))
		Expect(payload.ExecutionName).To(Equal("wfe-cancel-transition"),
			"identity preserved so reconstruction can bind transitions to the execution row")
	})
})

var _ = Describe("Issue #2837 C7 — created_at on every WFE payload family (CodeRabbit oas_schemas_gen.go:45776, BR-AUDIT-005, CC7.2)", func() {
	createdTime := metav1.NewTime(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))

	newStartedWFE := func() *workflowexecutionv1alpha1.WorkflowExecution {
		wfe := &workflowexecutionv1alpha1.WorkflowExecution{}
		wfe.Name = "wfe-c7-created-at"
		wfe.Namespace = "prod"
		wfe.CreationTimestamp = createdTime
		wfe.Spec.WorkflowRef.ExecutionEngine = "job"
		wfe.Status.Phase = workflowexecutionv1alpha1.PhaseRunning
		return wfe
	}

	It("UT-WFE-2833-116: the execution.started payload records the CR creation timestamp", func() {
		payload, err := buildExecutionStartedPayloadChecked(newStartedWFE(), "pr-1", "prod")
		Expect(err).NotTo(HaveOccurred())
		Expect(payload.CreatedAt.IsSet()).To(BeTrue(),
			"the DS history sort key prefers created_at and must be immutable from the FIRST sight of the execution (C7 #4911065797)")
		Expect(payload.CreatedAt.Value).To(Equal(createdTime.Time))
	})

	It("UT-WFE-2833-117: the selection.completed payload records the CR creation timestamp", func() {
		wfe := newStartedWFE()
		payload := buildSelectionCompletedPayload(wfe, "Restart Deployment", "Pending")
		Expect(payload.CreatedAt.IsSet()).To(BeTrue(),
			"selection.completed is the FIRST event family of a WFE — the pagination key must be stable from it (C7)")
		Expect(payload.CreatedAt.Value).To(Equal(createdTime.Time))
		Expect(payload.ExecutionName).To(Equal("wfe-c7-created-at"))
	})
})
