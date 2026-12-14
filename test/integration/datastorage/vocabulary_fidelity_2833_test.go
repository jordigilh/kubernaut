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

// VOCABULARY-FIDELITY REGRESSIONS (Issue #2833 Milestone D, AC 3 — the
// #1037-style lossy-mapping guard). Table-driven tests over the
// reconstruction output pinning phase/outcome strings == the CRD enum
// source-of-truth constants VERBATIM, for:
//
//   - the six-value WFE phase enum across transition events,
//   - the eight-value EA phase enum,
//   - the ten-value WFE FailureReason enum,
//   - the RR crd_outcome vocabulary (Remediation / ManualReviewRequired —
//     the only values with exported constants in api/remediation/v1alpha1;
//     the remaining enum values exist only as string literals in production
//     code and are deliberately NOT re-declared here).
//
// The asserted constants are IMPORTED from the api/ packages — never
// re-declared — so any lossy mapping creeping into the mapper (or the
// producer payload builders) breaks the string identity and fails here.
// Every row travels the full producer -> store -> DS ingest -> PostgreSQL
// -> route path of the journey harness (no hand-written payloads).
//
// Business Requirements:
//   - BR-AUDIT-005 v2.0: reconstruction fidelity of the CRD vocabulary
//
// Controls:
//   - FedRAMP AU-3: reconstructed record content in the verbatim CRD
//     vocabulary
//   - SOC2 CC7.2: the reconstruction never silently renames CRD state
//
// Test Plan scenario matrix:
//
//	IT-RECON-2833-050 the six-value WFE phase enum reconstructs verbatim
//	IT-RECON-2833-051 the eight-value EA phase enum reconstructs verbatim
//	IT-RECON-2833-052 the ten-value FailureReason enum reconstructs verbatim
//	IT-RECON-2833-053 the RR crd_outcome vocabulary reconstructs verbatim
package datastorage

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	eav1 "github.com/jordigilh/kubernaut/api/effectivenessassessment/v1alpha1"
	rrv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	wfev1 "github.com/jordigilh/kubernaut/api/workflowexecution/v1alpha1"
)

var _ = Describe("BR-AUDIT-005: CRD vocabulary-fidelity regressions (#2833 Milestone D)",
	Label("integration", "execution-history", "vocabulary-fidelity"), func() {
		var (
			h      *recon2833Harness
			seeded []string
		)

		BeforeEach(func() {
			GinkgoHelper()
			seeded = nil
			h = newRecon2833Harness()
		})

		AfterEach(func() {
			// C7 round 3 (#4914389316): deletion before the close-error
			// assertion, mirroring the sibling teardown's ordering.
			closeErr := h.Close()
			for _, correlationID := range seeded {
				_, err := db.ExecContext(context.Background(),
					"DELETE FROM audit_events WHERE correlation_id = $1", correlationID)
				Expect(err).ToNot(HaveOccurred())
			}
			Expect(closeErr).NotTo(HaveOccurred())
		})

		newCorrelation := func(prefix string) string {
			correlation := prefix + "-" + generateTestID()[len("test-"):]
			seeded = append(seeded, correlation)
			return correlation
		}

		newWFE := func(correlation, execName string, base time.Time) *wfev1.WorkflowExecution {
			return recon2833WFE(execName, correlation, "prod", "cluster-a",
				"prod/apps/v1/Deployment/payment-api", base)
		}

		startRunning := func(ctx context.Context, wfe *wfev1.WorkflowExecution) {
			GinkgoHelper()
			wfe.Status.Phase = wfev1.PhaseRunning
			wfe.Status.ExecutionRef = &corev1.LocalObjectReference{Name: "pipelinerun-" + wfe.Name}
			wfe.Status.StartTime = &metav1.Time{Time: wfe.CreationTimestamp.Add(1 * time.Minute)}
			Expect(h.wfe.RecordExecutionWorkflowStarted(ctx, wfe, wfe.Status.ExecutionRef.Name, "kubernaut-exec")).To(Succeed())
		}

		It("IT-RECON-2833-050 [BR-AUDIT-005, AU-3]: the six-value WFE phase enum reconstructs verbatim across transition and terminal events", func() {
			GinkgoHelper()
			ctx := context.Background()
			correlation := newCorrelation("rr-vocab-wfe")
			base := h.orderedBase()

			// One correlation, six executions — one per CRD enum value, each
			// reaching its phase through the real producer path (started
			// event, phase.transitioned events, or terminal events).
			pending := newWFE(correlation, "vocab-wfe-pending", base)
			pending.Status.Phase = wfev1.PhasePending
			pending.Status.ExecutionRef = &corev1.LocalObjectReference{Name: "pipelinerun-vocab-wfe-pending"}
			Expect(h.wfe.RecordExecutionWorkflowStarted(ctx, pending, pending.Status.ExecutionRef.Name, "kubernaut-exec")).To(Succeed())

			running := newWFE(correlation, "vocab-wfe-running", base)
			startRunning(ctx, running)

			cancelling := newWFE(correlation, "vocab-wfe-cancelling", base)
			startRunning(ctx, cancelling)
			cancelling.Status.Phase = wfev1.PhaseCancelling
			Expect(h.wfe.RecordPhaseTransitioned(ctx, cancelling, wfev1.PhaseRunning)).To(Succeed())

			cancelled := newWFE(correlation, "vocab-wfe-cancelled", base)
			startRunning(ctx, cancelled)
			cancelled.Status.Phase = wfev1.PhaseCancelling
			Expect(h.wfe.RecordPhaseTransitioned(ctx, cancelled, wfev1.PhaseRunning)).To(Succeed())
			cancelled.Status.Phase = wfev1.PhaseCancelled
			Expect(h.wfe.RecordPhaseTransitioned(ctx, cancelled, wfev1.PhaseCancelling)).To(Succeed())

			completed := newWFE(correlation, "vocab-wfe-completed", base)
			startRunning(ctx, completed)
			completed.Status.Phase = wfev1.PhaseCompleted
			completed.Status.CompletionTime = &metav1.Time{Time: base.Add(3 * time.Minute)}
			Expect(h.wfe.RecordWorkflowCompleted(ctx, completed)).To(Succeed())

			failed := newWFE(correlation, "vocab-wfe-failed", base)
			startRunning(ctx, failed)
			failed.Status.Phase = wfev1.PhaseFailed
			failed.Status.FailureDetails = &wfev1.FailureDetails{
				FailedTaskName:      "task",
				Reason:              wfev1.FailureReasonTaskFailed,
				Message:             "task failed",
				WasExecutionFailure: true,
			}
			Expect(h.wfe.RecordWorkflowFailed(ctx, failed)).To(Succeed())

			body := h.historyRowsFor(correlation)
			Expect(body.Rows).To(HaveLen(6))
			phases := map[string]string{}
			for _, row := range body.Rows {
				phases[row.ExecutionName.Value] = string(row.LatestPhase.Value)
			}
			// The RECONSTRUCTED strings equal the imported CRD constants —
			// any lossy mapping (renaming, lowercasing, truncation) fails.
			Expect(phases).To(SatisfyAll(
				HaveKeyWithValue("vocab-wfe-pending", wfev1.PhasePending),
				HaveKeyWithValue("vocab-wfe-running", wfev1.PhaseRunning),
				HaveKeyWithValue("vocab-wfe-cancelling", wfev1.PhaseCancelling),
				HaveKeyWithValue("vocab-wfe-cancelled", wfev1.PhaseCancelled),
				HaveKeyWithValue("vocab-wfe-completed", wfev1.PhaseCompleted),
				HaveKeyWithValue("vocab-wfe-failed", wfev1.PhaseFailed),
			))
		})

		It("IT-RECON-2833-051 [BR-AUDIT-005, AU-3]: the eight-value EA phase enum reconstructs verbatim", func() {
			GinkgoHelper()
			ctx := context.Background()
			base := h.orderedBase()

			// Eight correlations — the EA phase evidence is correlation-level
			// and last-wins, so each enum value needs its own lifecycle.
			//
			// K1b (CodeRabbit #4907241824): a recorded pair with a SET
			// previous_phase is edge-validated against the accepted set
			// even as a first-visible event, so each enum value is
			// reached through a controller-committable predecessor
			// (graph or handleExpired union edge). Pending has no legal
			// incoming edge — its journey uses the builder-design start
			// shape (previous_phase unset, manager.go:728-732). The enum
			// value under test is the reconstructed phase, not the pair.
			eaPhases := []string{
				eav1.PhasePending,
				eav1.PhaseWaitingForPropagation,
				eav1.PhaseStabilizing,
				eav1.PhaseAssessing,
				eav1.PhaseCancelling,
				eav1.PhaseCompleted,
				eav1.PhaseFailed,
				eav1.PhaseCancelled,
			}
			eaPredecessors := map[string]string{
				eav1.PhasePending:               "",
				eav1.PhaseWaitingForPropagation: eav1.PhasePending,
				eav1.PhaseStabilizing:           eav1.PhaseWaitingForPropagation,
				eav1.PhaseAssessing:             eav1.PhaseStabilizing,
				eav1.PhaseCancelling:            eav1.PhaseAssessing,
				eav1.PhaseCompleted:             eav1.PhaseAssessing,
				eav1.PhaseFailed:                eav1.PhaseAssessing,
				eav1.PhaseCancelled:             eav1.PhaseCancelling,
			}
			for _, phase := range eaPhases {
				correlation := newCorrelation("rr-vocab-ea")
				ea := recon2833EA("ea-vocab", correlation, "prod", "cluster-a", base)
				ea.Status.Phase = phase
				Expect(h.em.RecordPhaseTransitioned(ctx, ea, eaPredecessors[phase])).To(Succeed())

				body := h.historyRowsFor(correlation)
				Expect(body.Rows).To(HaveLen(1))
				row := body.Rows[0]
				Expect(row.Verification.IsSet()).To(BeTrue(), "phase %s: the marker row carries the EA lifecycle evidence", phase)
				Expect(string(row.Verification.Value.EaPhase.Value)).To(Equal(phase),
					"the reconstructed EA phase must equal the imported CRD constant verbatim")
			}
		})

		It("IT-RECON-2833-052 [BR-AUDIT-005, AU-3]: the ten-value FailureReason enum reconstructs verbatim, with the recorded was_execution_failure classification", func() {
			GinkgoHelper()
			ctx := context.Background()
			base := h.orderedBase()

			reasons := []struct {
				reason      string
				wasExecFail bool
			}{
				{wfev1.FailureReasonOOMKilled, true},
				{wfev1.FailureReasonDeadlineExceeded, true},
				{wfev1.FailureReasonForbidden, false},
				{wfev1.FailureReasonResourceExhausted, false},
				{wfev1.FailureReasonConfigurationError, false},
				{wfev1.FailureReasonImagePullBackOff, false},
				{wfev1.FailureReasonTaskFailed, true},
				{wfev1.FailureReasonUnsupportedEngine, false},
				{wfev1.FailureReasonUnknown, true},
				{wfev1.FailureReasonDeduplicated, false},
			}
			for _, entry := range reasons {
				correlation := newCorrelation("rr-vocab-fr")
				execName := "vocab-fr-" + generateTestID()[len("test-"):]
				wfe := newWFE(correlation, execName, base)
				startRunning(ctx, wfe)
				wfe.Status.Phase = wfev1.PhaseFailed
				wfe.Status.FailureDetails = &wfev1.FailureDetails{
					FailedTaskName:      "task",
					Reason:              entry.reason,
					Message:             "boom",
					WasExecutionFailure: entry.wasExecFail,
				}
				Expect(h.wfe.RecordWorkflowFailed(ctx, wfe)).To(Succeed())

				body := h.historyRowsFor(correlation)
				Expect(body.Rows).To(HaveLen(1))
				row := body.Rows[0]
				Expect(row.Failure.IsSet()).To(BeTrue(), "reason %s: the failure classification must reconstruct", entry.reason)
				failure := row.Failure.Value
				Expect(string(failure.Reason.Value)).To(Equal(entry.reason),
					"the reconstructed failure reason must equal the imported CRD constant verbatim")
				Expect(failure.WasExecutionFailure.IsSet()).To(BeTrue(), "reason %s: the flag must be recorded", entry.reason)
				Expect(failure.WasExecutionFailure.Value).To(Equal(entry.wasExecFail),
					"reason %s: false and true are both recorded classifications", entry.reason)
			}
		})

		It("IT-RECON-2833-053 [BR-AUDIT-005, AU-3]: the RR crd_outcome vocabulary reconstructs verbatim from the imported constants", func() {
			GinkgoHelper()
			ctx := context.Background()

			// OutcomeRemediated and OutcomeManualReviewRequired are the only
			// crd_outcome values with exported constants in
			// api/remediation/v1alpha1; the remaining enum members
			// (NoActionRequired, VerificationTimedOut, Inconclusive, DryRun)
			// exist only as string literals in production code — importing
			// them would require re-declaring the constants here, which this
			// regression family forbids. The verbatim-echo path is identical
			// for every value (mapper copies crd_outcome without
			// transformation), and the completion journey
			// (IT-RECON-2833-010) exercises one of them end to end.
			outcomes := []string{rrv1.OutcomeRemediated, rrv1.OutcomeManualReviewRequired}
			for _, outcome := range outcomes {
				correlation := newCorrelation("rr-vocab-outcome")
				completed, err := h.ro.BuildCompletionEvent(correlation, "prod", correlation, "cluster-a", outcome, 1000)
				Expect(err).ToNot(HaveOccurred())
				h.storeROEvent(ctx, completed)

				body := h.historyRowsFor(correlation)
				Expect(body.Rows).To(HaveLen(1))
				row := body.Rows[0]
				Expect(row.Verification.IsSet()).To(BeTrue())
				rrApp := row.Verification.Value.RrApplication.Value
				Expect(rrApp.CrdOutcome.Value).To(Equal(outcome),
					"the reconstructed crd_outcome must equal the imported CRD constant verbatim")

				dims := map[string]string{}
				for _, mf := range row.MissingFields {
					dims[mf.Dimension] = mf.Reason
				}
				Expect(dims).To(SatisfyAll(
					HaveKeyWithValue("overall_phase", "no orchestrator lifecycle transition event recorded"),
					HaveKeyWithValue("execution_name", "no workflowexecution.execution.started event recorded"),
				), "with only a completion event, the honest markers name exactly what is absent")
			}
		})
	})
