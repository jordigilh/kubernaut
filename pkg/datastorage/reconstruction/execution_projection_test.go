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

// Unit tests for the audit-sourced execution-history projection mapper
// (Issue #2833 Milestone B; round 1 review fixes).
//
// Business Requirements:
//   - BR-AUDIT-005 v2.0: audit-sourced reconstruction (SOC2 CC7.2
//     reconstruction completeness; FedRAMP AU-3 record content)
//
// Test Plan scenario matrix (UT-DS-2833-*):
//
//	UT-DS-2833-001 complete lifecycle happy path (all dimensions derived) [CRITICAL]
//	UT-DS-2833-002 failed execution failure classification carried verbatim [CRITICAL]
//	UT-DS-2833-003 contradictory terminal events fail the row closed [CRITICAL]
//	UT-DS-2833-004 phase-trajectory discontinuity fails the row closed [CRITICAL]
//	UT-DS-2833-005 in-flight execution with no verification events -> honest partial row
//	UT-DS-2833-006 absent-by-design markers never fabricate values; assessed=false carries no score
//	UT-DS-2833-007 one correlation with two executions produces two independent rows
//	UT-DS-2833-008 correlation with no WFE events yields one honest marker row
//	UT-DS-2833-009 undecodable events in the chain make the row NEVER complete [CRITICAL, R1]
//	UT-DS-2833-010 RO failure path carries no crd_outcome: marker names the field, not the events [CRITICAL, R1]
//	UT-DS-2833-011 started event recorded after a terminal event fails the row closed [R1]
//	UT-DS-2833-012 identity-only chain (selection event alone) yields one honest identity row [R2]
//	UT-DS-2833-013 generic no-event reasons qualify when chain events may be dropped [R2]
//	UT-DS-2833-014 cancelled EA row gains its recorded completion from effectiveness.phase.transitioned [CR D1-f1]
//	UT-DS-2833-015 contradictory EA transition pair fails the row closed [CRITICAL, CR D1-f2/f3]
//	UT-DS-2833-016 first-visible late-window EA transition is accepted (honest late entry) [CR D1-f2/f3]
//	UT-DS-2833-017 a Cancelled transition marks the trajectory terminal: a later workflow.started fails the row closed [CRITICAL, CR D2]
//	UT-DS-2833-018 the transition-into-Cancelled payload folds recorded started_at/completed_at, never an invented duration or failure [CR D3]
//	UT-DS-2833-019 a payload that decodes but fails Validate() routes the skip-and-count path [CR D4, internal]
//	UT-DS-2833-020 correlation mode applies the clusterId predicate with aligned binds [CR D5, internal]
//	UT-DS-2833-021 two fleet clusters sharing RR+WFE names project as two independent rows with their own evidence [CRITICAL, CR D6]
//	UT-DS-2833-022 malformed percent-encoding is a 400 problem+json before scope selection [CR D7, server]
//	UT-DS-2833-023 an out-of-terminal EA transition (after a terminal phase, or claiming a terminal predecessor) fails the row closed [CRITICAL, CR review R1]
//	UT-DS-2833-024 a terminal-entering EA transition with no further lifecycle event is a valid row [CR review R1]
//	UT-DS-2833-025 legacy unqualified evidence on a multi-cluster chain marks the rows' provenance uncertainty [CR review R1, D6]
//
// Fixture ground truth fidelity (AGENTS.md review rule, #2833 round 2):
// selection.completed DOES carry execution identity (pkg/workflowexecution/
// audit/manager.go:348 sets ExecutionName: wfe.Name; manager.go:351's
// setExecutionResourceIdentity only leaves RESOURCE identity empty). RO
// crd_outcome seeds keep the real orchestrator.lifecycle.completed success
// payload shape; the failure path emits lifecycle.completed without
// crd_outcome.
package reconstruction_test

import (
	"time"

	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	"github.com/jordigilh/kubernaut/pkg/datastorage/reconstruction"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("BR-AUDIT-005: audit-sourced execution-history projection mapper (#2833 Milestone B)", func() {
	var (
		observedAt    time.Time
		baseTimestamp time.Time
	)

	BeforeEach(func() {
		observedAt = time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
		baseTimestamp = time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	})

	// missingField returns the marker for dimension, or ok=false when absent.
	missingField := func(row ogenclient.ExecutionHistoryProjection, dimension string) (ogenclient.ExecutionHistoryMissingField, bool) {
		for _, mf := range row.MissingFields {
			if mf.Dimension == dimension {
				return mf, true
			}
		}
		return ogenclient.ExecutionHistoryMissingField{}, false
	}

	// wfeEvent builds a chain event carrying a WorkflowExecution payload.
	wfeEvent := func(eventType string, ts time.Time, payload ogenclient.WorkflowExecutionAuditPayload) reconstruction.ExecutionChainEvent {
		return reconstruction.ExecutionChainEvent{
			EventType: eventType,
			Timestamp: ts,
			Namespace: "prod",
			ClusterID: "cluster-us-east-1",
			WFE:       &payload,
		}
	}

	selectionCompleted := func(ts time.Time, execName string) reconstruction.ExecutionChainEvent {
		// Real producer shape (manager.go:343-352): selection.completed
		// carries workflow identity AND the WFE name (ExecutionName:
		// wfe.Name at :348); only the execution RESOURCE identity is empty.
		return wfeEvent("workflowexecution.selection.completed", ts, ogenclient.WorkflowExecutionAuditPayload{
			WorkflowID:      "restart-deployment",
			WorkflowVersion: "v1.0.0",
			WorkflowName:    ogenclient.NewOptString("Restart Deployment"),
			TargetResource:  "prod/Deployment/payment-api",
			Phase:           ogenclient.WorkflowExecutionAuditPayloadPhasePending,
			ContainerImage:  "ghcr.io/kubernaut/kubectl-actions:v1.28",
			ExecutionName:   execName,
		})
	}

	executionStarted := func(ts time.Time, name string, phase ogenclient.WorkflowExecutionAuditPayloadPhase) reconstruction.ExecutionChainEvent {
		// Real producer shape (manager.go buildExecutionStartedPayloadChecked,
		// :483-518): the execution.started payload carries identity and phase
		// but NO started_at — only terminal payloads fold Status.StartTime
		// (manager.go:663-664, #2833 Milestone D finding).
		return wfeEvent("workflowexecution.execution.started", ts, ogenclient.WorkflowExecutionAuditPayload{
			ExecutionName: name,
			Phase:         phase,
			CreatedAt:     ogenclient.NewOptDateTime(ts.Add(-time.Minute)),
		})
	}

	phaseTransitioned := func(ts time.Time, name string, from, to ogenclient.WorkflowExecutionAuditPayloadPhase) reconstruction.ExecutionChainEvent {
		return wfeEvent("workflowexecution.phase.transitioned", ts, ogenclient.WorkflowExecutionAuditPayload{
			ExecutionName: name,
			Phase:         to,
			PreviousPhase: ogenclient.NewOptWorkflowExecutionAuditPayloadPreviousPhase(
				ogenclient.WorkflowExecutionAuditPayloadPreviousPhase(from)),
		})
	}

	workflowCompleted := func(ts time.Time, name string) reconstruction.ExecutionChainEvent {
		// Real producer shape: terminal payloads carry the recorded
		// started_at/completed_at/duration (manager.go:663-671).
		return wfeEvent("workflowexecution.workflow.completed", ts, ogenclient.WorkflowExecutionAuditPayload{
			ExecutionName: name,
			Phase:         ogenclient.WorkflowExecutionAuditPayloadPhaseCompleted,
			StartedAt:     ogenclient.NewOptDateTime(ts.Add(-150 * time.Second)),
			CompletedAt:   ogenclient.NewOptDateTime(ts),
			Duration:      ogenclient.NewOptString("2m30s"),
		})
	}

	workflowFailed := func(ts time.Time, name string) reconstruction.ExecutionChainEvent {
		p := ogenclient.WorkflowExecutionAuditPayload{
			ExecutionName:  name,
			Phase:          ogenclient.WorkflowExecutionAuditPayloadPhaseFailed,
			StartedAt:      ogenclient.NewOptDateTime(ts.Add(-30 * time.Second)),
			CompletedAt:    ogenclient.NewOptDateTime(ts),
			FailedTaskName: ogenclient.NewOptString("restart-task"),
			FailedStepName: ogenclient.NewOptString("kubectl-apply"),
			FailureMessage: ogenclient.NewOptString("step failed"),
		}
		p.FailureReason = ogenclient.NewOptWorkflowExecutionAuditPayloadFailureReason(
			ogenclient.WorkflowExecutionAuditPayloadFailureReasonTaskFailed)
		// Recorded false = pre-execution failure; a recorded classification,
		// not an unknown (#2833 DD-CONTRACT-001 v1.3). Also a real-producer
		// nit worth pinning: even this pre-execution failure shape carries a
		// recorded started_at on the terminal payload when StartTime is set.
		p.WasExecutionFailure = ogenclient.NewOptBool(false)
		return wfeEvent("workflowexecution.workflow.failed", ts, p)
	}

	roEvent := func(eventType string, ts time.Time, mutate func(*ogenclient.RemediationOrchestratorAuditPayload)) reconstruction.ExecutionChainEvent {
		p := ogenclient.RemediationOrchestratorAuditPayload{RrName: "rr-test-123", Namespace: "prod"}
		if mutate != nil {
			mutate(&p)
		}
		return reconstruction.ExecutionChainEvent{EventType: eventType, Timestamp: ts, RO: &p}
	}

	emEvent := func(eventType string, ts time.Time, mutate func(*ogenclient.EffectivenessAssessmentAuditPayload)) reconstruction.ExecutionChainEvent {
		p := ogenclient.EffectivenessAssessmentAuditPayload{CorrelationID: "rr-test-123", Namespace: "prod"}
		if mutate != nil {
			mutate(&p)
		}
		return reconstruction.ExecutionChainEvent{EventType: eventType, Timestamp: ts, EM: &p}
	}

	// buildRows is the mapper entry used by every scenario below: events
	// folded into an ExecutionChain (skips default to none).
	buildRows := func(events []reconstruction.ExecutionChainEvent, skipped map[string]int) []ogenclient.ExecutionHistoryProjection {
		return reconstruction.BuildExecutionHistoryRows("rr-test-123", reconstruction.ExecutionChain{
			Events:  events,
			Skipped: skipped,
		}, observedAt)
	}

	It("UT-DS-2833-001 [BR-AUDIT-005, CC7.2, AU-3]: complete lifecycle reconstructs every recordable dimension with honest provenance", func() {
		const execName = "wfe-restart-001"
		events := []reconstruction.ExecutionChainEvent{
			roEvent("remediation.workflow_created", baseTimestamp, func(p *ogenclient.RemediationOrchestratorAuditPayload) {
				p.TargetResource = ogenclient.NewOptString("prod/Deployment/payment-api")
			}),
			selectionCompleted(baseTimestamp.Add(time.Minute), execName),
			executionStarted(baseTimestamp.Add(2*time.Minute), execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			phaseTransitioned(baseTimestamp.Add(3*time.Minute), execName,
				ogenclient.WorkflowExecutionAuditPayloadPhaseRunning, ogenclient.WorkflowExecutionAuditPayloadPhaseCancelling),
			// Cancelling -> back to Running is a legal cancel-abort; keep the
			// chain realistic and terminate via Completed after a further transition.
			func() reconstruction.ExecutionChainEvent {
				ev := phaseTransitioned(baseTimestamp.Add(4*time.Minute), execName,
					ogenclient.WorkflowExecutionAuditPayloadPhaseCancelling, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning)
				return ev
			}(),
			roEvent("orchestrator.lifecycle.transitioned", baseTimestamp.Add(5*time.Minute), func(p *ogenclient.RemediationOrchestratorAuditPayload) {
				p.ToPhase = ogenclient.NewOptString("Verifying")
			}),
			emEvent("effectiveness.assessment.scheduled", baseTimestamp.Add(6*time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.ValidityDeadline = ogenclient.NewOptDateTime(baseTimestamp.Add(2 * time.Hour))
			}),
			emEvent("effectiveness.health.assessed", baseTimestamp.Add(7*time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Assessed = ogenclient.NewOptBool(true)
				p.Score = ogenclient.NewOptNilFloat64(0.9)
			}),
			emEvent("effectiveness.alert.assessed", baseTimestamp.Add(8*time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Assessed = ogenclient.NewOptBool(true)
				p.Score = ogenclient.NewOptNilFloat64(0.8)
				p.AlertResolution = ogenclient.NewOptEffectivenessAssessmentAuditPayloadAlertResolution(
					ogenclient.EffectivenessAssessmentAuditPayloadAlertResolution{
						AlertResolved: ogenclient.NewOptBool(true),
						ActiveCount:   ogenclient.NewOptInt32(0),
					})
			}),
			emEvent("effectiveness.metrics.assessed", baseTimestamp.Add(9*time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Assessed = ogenclient.NewOptBool(true)
				p.Score = ogenclient.NewOptNilFloat64(0.7)
			}),
			emEvent("effectiveness.hash.computed", baseTimestamp.Add(10*time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.PreRemediationSpecHash = ogenclient.NewOptString("sha256:pre")
				p.PostRemediationSpecHash = ogenclient.NewOptString("sha256:post")
				p.HashMatch = ogenclient.NewOptBool(false)
			}),
			emEvent("effectiveness.phase.transitioned", baseTimestamp.Add(11*time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPhaseAssessing)
				p.PreviousPhase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPreviousPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPreviousPhaseStabilizing)
			}),
			emEvent("effectiveness.phase.transitioned", baseTimestamp.Add(12*time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPhaseCompleted)
			}),
			// Real producer shape (manager.go:526-538): crd_outcome rides
			// the lifecycle.completed SUCCESS payload (Outcome=Success,
			// crd_outcome set when the CRD outcome is known).
			roEvent("orchestrator.lifecycle.completed", baseTimestamp.Add(13*time.Minute), func(p *ogenclient.RemediationOrchestratorAuditPayload) {
				p.Outcome = ogenclient.NewOptRemediationOrchestratorAuditPayloadOutcome(
					ogenclient.RemediationOrchestratorAuditPayloadOutcomeSuccess)
				p.CrdOutcome = ogenclient.NewOptString("Remediated")
			}),
			emEvent("effectiveness.assessment.completed", baseTimestamp.Add(14*time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Reason = ogenclient.NewOptString("full")
				p.SignalName = ogenclient.NewOptString("HighCPUUsage")
				p.CompletedAt = ogenclient.NewOptDateTime(baseTimestamp.Add(14 * time.Minute))
			}),
			workflowCompleted(baseTimestamp.Add(15*time.Minute), execName),
		}

		rows := buildRows(events, nil)

		Expect(rows).To(HaveLen(1))
		row := rows[0]

		By("Provenance: audit-reconstruction at reconstruction time (CC7.2)")
		Expect(row.Source).To(Equal(ogenclient.ExecutionHistoryProjectionSourceAuditReconstruction))
		Expect(row.ObservedAt).To(Equal(observedAt))
		Expect(row.CorrelationID).To(Equal("rr-test-123"))

		By("Execution identity (AU-3)")
		Expect(row.ExecutionName).To(Equal(ogenclient.NewOptString(execName)))
		Expect(row.Namespace).To(Equal(ogenclient.NewOptString("prod")))
		Expect(row.ClusterID).To(Equal(ogenclient.NewOptString("cluster-us-east-1")))
		Expect(row.WorkflowID).To(Equal(ogenclient.NewOptString("restart-deployment")))
		Expect(row.WorkflowVersion).To(Equal(ogenclient.NewOptString("v1.0.0")))
		Expect(row.WorkflowName.Value).To(Equal("Restart Deployment"))
		Expect(row.TargetResource).To(Equal(ogenclient.NewOptString("prod/Deployment/payment-api")))

		By("Phase trajectory, latest phase verbatim CRD vocabulary")
		Expect(row.LatestPhase.Value).To(Equal(ogenclient.ExecutionHistoryProjectionLatestPhaseCompleted))
		Expect(row.PhaseHistory).To(HaveLen(4))
		Expect(row.PhaseHistory[0].Phase).To(Equal(ogenclient.ExecutionHistoryPhaseEntryPhaseRunning))
		Expect(row.PhaseHistory[1].Phase).To(Equal(ogenclient.ExecutionHistoryPhaseEntryPhaseCancelling))
		Expect(row.PhaseHistory[1].PreviousPhase.Value).To(Equal(
			ogenclient.ExecutionHistoryPhaseEntryPreviousPhaseRunning))
		Expect(row.PhaseHistory[3].Phase).To(Equal(ogenclient.ExecutionHistoryPhaseEntryPhaseCompleted))

		By("Recorded timing fields — started_at folds from the TERMINAL payload (real-producer shape)")
		Expect(row.CreatedAt.IsSet()).To(BeTrue())
		Expect(row.StartedAt.IsSet()).To(BeTrue(), "started_at must reconstruct from the terminal payload's recorded StartTime")
		Expect(row.StartedAt.Value).To(Equal(baseTimestamp.Add(15*time.Minute).Add(-150*time.Second)),
			"the terminal workflow.completed records StartedAt = completed_at - 2m30s")
		Expect(row.CompletedAt.IsSet()).To(BeTrue())
		Expect(row.Duration.Value).To(Equal("2m30s"))

		By("Verification dimensions reconstructed from EM/RO events")
		Expect(row.Verification.IsSet()).To(BeTrue())
		v := row.Verification.Value
		Expect(v.EaPhase.Value).To(Equal(ogenclient.ExecutionHistoryVerificationEaPhaseCompleted))
		Expect(v.AssessmentReason.Value).To(Equal("full"))
		Expect(v.AssessmentCompletedAt.IsSet()).To(BeTrue())
		Expect(v.ValidityDeadline.IsSet()).To(BeTrue())
		Expect(v.ComponentAssessments).To(HaveLen(3))
		for _, ca := range v.ComponentAssessments {
			switch ca.Component {
			case ogenclient.ExecutionHistoryComponentAssessmentComponentHealth:
				Expect(ca.Assessed.Value).To(BeTrue())
				Expect(ca.Score.Value).To(Equal(0.9))
			case ogenclient.ExecutionHistoryComponentAssessmentComponentAlert:
				Expect(ca.Score.Value).To(Equal(0.8))
			case ogenclient.ExecutionHistoryComponentAssessmentComponentMetrics:
				Expect(ca.Score.Value).To(Equal(0.7))
			}
		}
		Expect(v.Hash.Value.PreRemediationSpecHash.Value).To(Equal("sha256:pre"))
		Expect(v.Hash.Value.PostRemediationSpecHash.Value).To(Equal("sha256:post"))
		Expect(v.Hash.Value.HashMatch.Value).To(BeFalse())
		Expect(v.RrApplication.Value.OverallPhase.Value).To(Equal("Verifying"))
		Expect(v.RrApplication.Value.CrdOutcome.Value).To(Equal("Remediated"))
		Expect(v.Signal.Value.Name.Value).To(Equal("HighCPUUsage"))
		Expect(v.Signal.Value.AlertResolved.Value).To(BeTrue())
		Expect(v.Signal.Value.ActiveCount.Value).To(Equal(int32(0)))

		By("Absent-by-design markers present with honest reasons, never fabricated values")
		mf, ok := missingField(row, "current_spec_hash")
		Expect(ok).To(BeTrue())
		Expect(mf.Reason).To(Equal("requires live assessment"))
		mf, ok = missingField(row, "signal_target")
		Expect(ok).To(BeTrue())
		Expect(mf.Reason).To(Equal("no audit event carries it"))

		By("Completeness: complete — absent-by-design markers do not degrade it")
		Expect(row.Completeness).To(Equal(ogenclient.ExecutionHistoryProjectionCompletenessComplete))
		Expect(row.Error.IsSet()).To(BeFalse())
	})

	It("UT-DS-2833-002 [BR-AUDIT-005, AU-3]: failed execution carries failure classification verbatim", func() {
		const execName = "wfe-fail-001"
		events := []reconstruction.ExecutionChainEvent{
			selectionCompleted(baseTimestamp, execName),
			executionStarted(baseTimestamp.Add(time.Minute), execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			workflowFailed(baseTimestamp.Add(2*time.Minute), execName),
		}

		rows := buildRows(events, nil)
		Expect(rows).To(HaveLen(1))
		row := rows[0]

		Expect(row.LatestPhase.Value).To(Equal(ogenclient.ExecutionHistoryProjectionLatestPhaseFailed))
		Expect(row.Failure.IsSet()).To(BeTrue())
		f := row.Failure.Value
		Expect(f.Reason.Value).To(Equal(ogenclient.ExecutionHistoryFailureReasonTaskFailed))
		Expect(f.FailedTaskName.Value).To(Equal("restart-task"))
		Expect(f.FailedStepName.Value).To(Equal("kubectl-apply"))
		Expect(f.FailureMessage.Value).To(Equal("step failed"))

		By("was_execution_failure=false is a recorded classification, not an unknown")
		Expect(f.WasExecutionFailure.IsSet()).To(BeTrue())
		Expect(f.WasExecutionFailure.Value).To(BeFalse())

		By("No verification events: honest markers, partial completeness, no fabricated values")
		Expect(row.Verification.IsSet()).To(BeFalse())
		for _, dim := range []string{"ea_phase", "assessment_reason", "validity_deadline", "hash", "component_assessments", "signal", "rr_application"} {
			_, ok := missingField(row, dim)
			Expect(ok).To(BeTrue(), "expected missing_fields marker for %s", dim)
		}
		mf, ok := missingField(row, "rr_application")
		Expect(ok).To(BeTrue())
		Expect(mf.Reason).To(Equal("no orchestrator lifecycle event recorded"),
			"with zero RO events the no-lifecycle reason is the TRUE one")
		Expect(row.Completeness).To(Equal(ogenclient.ExecutionHistoryProjectionCompletenessPartial))
	})

	It("UT-DS-2833-003 [BR-AUDIT-005, CC7.2]: contradictory terminal events fail the row closed", func() {
		const execName = "wfe-contradiction-001"
		events := []reconstruction.ExecutionChainEvent{
			executionStarted(baseTimestamp, execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			workflowCompleted(baseTimestamp.Add(time.Minute), execName),
			workflowFailed(baseTimestamp.Add(2*time.Minute), execName),
		}

		rows := buildRows(events, nil)
		Expect(rows).To(HaveLen(1))
		row := rows[0]

		By("Explicit per-row error state, fail closed")
		Expect(row.Error.IsSet()).To(BeTrue())
		Expect(row.Error.Value.Code).To(Equal(ogenclient.ExecutionHistoryRowErrorCodeContradictoryEvents))
		Expect(row.Error.Value.Detail).NotTo(BeEmpty())
		Expect(row.Completeness).To(Equal(ogenclient.ExecutionHistoryProjectionCompletenessPartial))

		By("Derived state is withheld, not guessed")
		Expect(row.LatestPhase.IsSet()).To(BeFalse())
		Expect(row.PhaseHistory).To(BeEmpty())
		Expect(row.Failure.IsSet()).To(BeFalse())
		Expect(row.Verification.IsSet()).To(BeFalse())
	})

	It("UT-DS-2833-004 [BR-AUDIT-005, CC7.2]: phase-trajectory discontinuity fails the row closed", func() {
		const execName = "wfe-discontinuity-001"
		events := []reconstruction.ExecutionChainEvent{
			executionStarted(baseTimestamp, execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			// Recorded transition FROM Pending, but the known latest phase is
			// Running — a contradictory (malformed) chain.
			phaseTransitioned(baseTimestamp.Add(time.Minute), execName,
				ogenclient.WorkflowExecutionAuditPayloadPhasePending, ogenclient.WorkflowExecutionAuditPayloadPhaseCancelling),
		}

		rows := buildRows(events, nil)
		Expect(rows).To(HaveLen(1))
		row := rows[0]

		Expect(row.Error.IsSet()).To(BeTrue())
		Expect(row.Error.Value.Code).To(Equal(ogenclient.ExecutionHistoryRowErrorCodeContradictoryEvents))
		Expect(row.LatestPhase.IsSet()).To(BeFalse())
		Expect(row.Completeness).To(Equal(ogenclient.ExecutionHistoryProjectionCompletenessPartial))
	})

	It("UT-DS-2833-005 [BR-AUDIT-005]: in-flight execution stays honest — Running phase, no fabricated terminal or verification data", func() {
		const execName = "wfe-inflight-001"
		events := []reconstruction.ExecutionChainEvent{
			selectionCompleted(baseTimestamp, execName),
			executionStarted(baseTimestamp.Add(time.Minute), execName, ogenclient.WorkflowExecutionAuditPayloadPhasePending),
			phaseTransitioned(baseTimestamp.Add(2*time.Minute), execName,
				ogenclient.WorkflowExecutionAuditPayloadPhasePending, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
		}

		rows := buildRows(events, nil)
		Expect(rows).To(HaveLen(1))
		row := rows[0]

		Expect(row.LatestPhase.Value).To(Equal(ogenclient.ExecutionHistoryProjectionLatestPhaseRunning))
		Expect(row.PhaseHistory).To(HaveLen(2))
		By("In-flight chains carry no terminal payload — started_at is honestly absent in production too")
		Expect(row.StartedAt.IsSet()).To(BeFalse(), "execution.started payloads carry no started_at (manager.go:483-518)")
		Expect(row.CompletedAt.IsSet()).To(BeFalse())
		Expect(row.Duration.IsSet()).To(BeFalse())
		Expect(row.Failure.IsSet()).To(BeFalse(), "absence of a terminal event is not a failure")
		Expect(row.Completeness).To(Equal(ogenclient.ExecutionHistoryProjectionCompletenessPartial))
	})

	It("UT-DS-2833-006 [BR-AUDIT-005, AU-3]: absent-by-design markers never fabricate values; an unscored component carries no score", func() {
		const execName = "wfe-unscored-001"
		events := []reconstruction.ExecutionChainEvent{
			executionStarted(baseTimestamp, execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			workflowCompleted(baseTimestamp.Add(time.Minute), execName),
			emEvent("effectiveness.health.assessed", baseTimestamp.Add(2*time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Assessed = ogenclient.NewOptBool(true)
				p.Score = ogenclient.NewOptNilFloat64(0.9)
			}),
			// Alert assessed but NOT scored: assessed=false with no score is
			// recorded data; the mapper must not invent a score.
			emEvent("effectiveness.alert.assessed", baseTimestamp.Add(3*time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Assessed = ogenclient.NewOptBool(false)
			}),
		}

		rows := buildRows(events, nil)
		Expect(rows).To(HaveLen(1))
		row := rows[0]
		Expect(row.Verification.IsSet()).To(BeTrue())
		byComponent := map[ogenclient.ExecutionHistoryComponentAssessmentComponent]ogenclient.ExecutionHistoryComponentAssessment{}
		for _, ca := range row.Verification.Value.ComponentAssessments {
			byComponent[ca.Component] = ca
		}
		alert, ok := byComponent[ogenclient.ExecutionHistoryComponentAssessmentComponentAlert]
		Expect(ok).To(BeTrue(), "alert component assessment must be carried even when unscored")
		Expect(alert.Assessed.Value).To(BeFalse())
		Expect(alert.Score.IsSet()).To(BeFalse(), "no score may be fabricated for an unscored component")
	})

	It("UT-DS-2833-007 [BR-AUDIT-005, CC7.2]: one correlation with two executions produces two independent rows sharing lifecycle verification dims", func() {
		events := []reconstruction.ExecutionChainEvent{
			executionStarted(baseTimestamp, "wfe-retry-000", ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			workflowFailed(baseTimestamp.Add(time.Minute), "wfe-retry-000"),
			executionStarted(baseTimestamp.Add(2*time.Minute), "wfe-retry-001", ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			workflowCompleted(baseTimestamp.Add(3*time.Minute), "wfe-retry-001"),
			emEvent("effectiveness.assessment.completed", baseTimestamp.Add(4*time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Reason = ogenclient.NewOptString("full")
			}),
		}

		rows := buildRows(events, nil)
		Expect(rows).To(HaveLen(2))

		byName := map[string]ogenclient.ExecutionHistoryProjection{}
		for _, row := range rows {
			byName[row.ExecutionName.Value] = row
		}
		first, ok := byName["wfe-retry-000"]
		Expect(ok).To(BeTrue())
		second, ok := byName["wfe-retry-001"]
		Expect(ok).To(BeTrue())

		Expect(first.LatestPhase.Value).To(Equal(ogenclient.ExecutionHistoryProjectionLatestPhaseFailed))
		Expect(second.LatestPhase.Value).To(Equal(ogenclient.ExecutionHistoryProjectionLatestPhaseCompleted))

		By("Correlation-level verification dims are shared by both rows")
		for _, row := range rows {
			Expect(row.Verification.IsSet()).To(BeTrue())
			Expect(row.Verification.Value.AssessmentReason.Value).To(Equal("full"))
		}

		By("One contradictory execution does not fail its sibling")
		third := executionStarted(baseTimestamp.Add(5*time.Minute), "wfe-retry-002", ogenclient.WorkflowExecutionAuditPayloadPhaseRunning)
		bad := workflowCompleted(baseTimestamp.Add(6*time.Minute), "wfe-retry-002")
		worse := workflowFailed(baseTimestamp.Add(7*time.Minute), "wfe-retry-002")
		rows2 := buildRows(append(append([]reconstruction.ExecutionChainEvent{}, events...), third, bad, worse), nil)
		Expect(rows2).To(HaveLen(3))
		errorRows := 0
		for _, row := range rows2 {
			if row.Error.IsSet() {
				errorRows++
			}
		}
		Expect(errorRows).To(Equal(1), "only the contradictory execution fails closed")
	})

	It("UT-DS-2833-008 [BR-AUDIT-005, CC7.2]: correlation with no WFE events yields one honest marker row", func() {
		events := []reconstruction.ExecutionChainEvent{
			roEvent("remediation.workflow_created", baseTimestamp, nil),
			emEvent("effectiveness.assessment.completed", baseTimestamp.Add(time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Reason = ogenclient.NewOptString("cancelled")
			}),
		}

		rows := buildRows(events, nil)
		Expect(rows).To(HaveLen(1))
		row := rows[0]

		Expect(row.ExecutionName.IsSet()).To(BeFalse())
		_, ok := missingField(row, "execution_name")
		Expect(ok).To(BeTrue(), "no WFE event carried the execution identity — must be marked, not dropped")
		Expect(row.Verification.IsSet()).To(BeTrue())
		Expect(row.Verification.Value.AssessmentReason.Value).To(Equal("cancelled"))
		Expect(row.Completeness).To(Equal(ogenclient.ExecutionHistoryProjectionCompletenessPartial))
	})

	It("UT-DS-2833-009 [BR-AUDIT-005, CC7.2, R1-Major-1]: a chain with undecodable events can NEVER project a complete row", func() {
		const execName = "wfe-undecodable-001"
		// An otherwise-fully-derivable chain whose terminal event was present
		// in the trail but failed strict decoding: the mapper cannot know the
		// terminal state, so the row must be partial with an explicit marker.
		events := []reconstruction.ExecutionChainEvent{
			selectionCompleted(baseTimestamp, execName),
			executionStarted(baseTimestamp.Add(time.Minute), execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			emEvent("effectiveness.health.assessed", baseTimestamp.Add(2*time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Assessed = ogenclient.NewOptBool(true)
				p.Score = ogenclient.NewOptNilFloat64(0.9)
			}),
		}
		skipped := map[string]int{"workflowexecution.workflow.completed": 1}

		rows := buildRows(events, skipped)
		Expect(rows).To(HaveLen(1))
		row := rows[0]

		By("The skipped event type is marked with the undecodable count")
		mf, ok := missingField(row, "workflowexecution.workflow.completed")
		Expect(ok).To(BeTrue(), "the undecodable terminal event type must be a missing_fields marker")
		Expect(mf.Reason).To(ContainSubstring("1 undecodable audit event"))

		By("The row is never complete, even though every decodable dimension derived")
		Expect(row.Completeness).To(Equal(ogenclient.ExecutionHistoryProjectionCompletenessPartial))
		Expect(row.Completeness).NotTo(Equal(ogenclient.ExecutionHistoryProjectionCompletenessComplete))
		Expect(row.Error.IsSet()).To(BeFalse(), "an unreadable event is a honesty marker, not a contradiction")

		By("A zero-skip chain of identical events stays unmarked (regression guard)")
		clean := buildRows(events, nil)
		_, ok = missingField(clean[0], "workflowexecution.workflow.completed")
		Expect(ok).To(BeFalse())
	})

	It("UT-DS-2833-010 [BR-AUDIT-005, AU-3, R1-Major-4]: RO failure path (lifecycle.completed, no crd_outcome) gets a TRUE field-level marker", func() {
		const execName = "wfe-ro-failure-001"
		events := []reconstruction.ExecutionChainEvent{
			executionStarted(baseTimestamp, execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			workflowFailed(baseTimestamp.Add(time.Minute), execName),
			// Real producer failure shape (manager.go BuildFailureEvent):
			// orchestrator.lifecycle.completed with Outcome=Failed and NO
			// crd_outcome; the RO never carries crd_outcome on this path.
			roEvent("orchestrator.lifecycle.completed", baseTimestamp.Add(2*time.Minute), func(p *ogenclient.RemediationOrchestratorAuditPayload) {
				p.Outcome = ogenclient.NewOptRemediationOrchestratorAuditPayloadOutcome(
					ogenclient.RemediationOrchestratorAuditPayloadOutcomeFailed)
			}),
		}

		rows := buildRows(events, nil)
		Expect(rows).To(HaveLen(1))
		row := rows[0]

		By("Nothing was recorded to attach: no verification object, no fabrication")
		Expect(row.Verification.IsSet()).To(BeFalse(),
			"the failure path records neither overall phase nor crd_outcome — an empty verification object would imply otherwise")

		By("overall_phase is marked with its own TRUE reason: transition events are genuinely absent")
		overallMF, overallOK := missingField(row, "overall_phase")
		Expect(overallOK).To(BeTrue(), "no transition event exists — overall_phase must be marked")
		Expect(overallMF.Reason).To(Equal("no orchestrator lifecycle transition event recorded"))
		_, rrMissing := missingField(row, "rr_application")
		Expect(rrMissing).To(BeFalse(), "lifecycle events exist — the no-lifecycle reason would be false")

		By("crd_outcome is marked missing with a reason naming the FIELD, not claiming no events exist")
		mf, ok := missingField(row, "crd_outcome")
		Expect(ok).To(BeTrue(), "the failure path emits no crd_outcome — must be marked")
		Expect(mf.Reason).To(ContainSubstring("no lifecycle event carries crd_outcome"))
		Expect(mf.Reason).NotTo(ContainSubstring("no orchestrator lifecycle event recorded"),
			"lifecycle events DO exist; claiming they are absent would be a false AU-3 reason")

		Expect(row.Completeness).To(Equal(ogenclient.ExecutionHistoryProjectionCompletenessPartial))
	})

	It("UT-DS-2833-011 [BR-AUDIT-005, CC7.2, R1-Minor-8]: a started event recorded after a terminal event fails the row closed", func() {
		const execName = "wfe-restart-after-terminal-001"
		events := []reconstruction.ExecutionChainEvent{
			executionStarted(baseTimestamp, execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			workflowFailed(baseTimestamp.Add(time.Minute), execName),
			executionStarted(baseTimestamp.Add(2*time.Minute), execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
		}

		rows := buildRows(events, nil)
		Expect(rows).To(HaveLen(1))
		row := rows[0]

		Expect(row.Error.IsSet()).To(BeTrue(), "[started, failed, started] is a contradictory chain")
		Expect(row.Error.Value.Code).To(Equal(ogenclient.ExecutionHistoryRowErrorCodeContradictoryEvents))
		Expect(row.Error.Value.Detail).To(ContainSubstring("after a terminal"))
		Expect(row.LatestPhase.IsSet()).To(BeFalse())
		Expect(row.Completeness).To(Equal(ogenclient.ExecutionHistoryProjectionCompletenessPartial))
	})

	It("UT-DS-2833-012 [BR-AUDIT-005, CC7.2, R2-Finding-1]: an identity-only chain (selection event alone) yields one honest identity row with no fabricated state", func() {
		// Real producer shape: selection.completed carries the WFE name
		// (manager.go:348). A lifecycle whose only WFE event is that
		// selection forms an identity-only execution row: identity present,
		// trajectory empty, terminal state unknown — never fabricated.
		const execName = "wfe-selection-only-001"
		events := []reconstruction.ExecutionChainEvent{
			selectionCompleted(baseTimestamp, execName),
		}

		rows := buildRows(events, nil)
		Expect(rows).To(HaveLen(1))
		row := rows[0]

		Expect(row.ExecutionName.Value).To(Equal(execName))
		Expect(row.WorkflowID.Value).To(Equal("restart-deployment"))
		Expect(row.TargetResource.Value).To(Equal("prod/Deployment/payment-api"))

		By("No phase or terminal state is fabricated from an identity-only event")
		Expect(row.LatestPhase.IsSet()).To(BeFalse())
		Expect(row.PhaseHistory).To(BeEmpty())
		Expect(row.StartedAt.IsSet()).To(BeFalse())
		Expect(row.CompletedAt.IsSet()).To(BeFalse())
		Expect(row.Failure.IsSet()).To(BeFalse())
		Expect(row.Error.IsSet()).To(BeFalse())

		By("The empty trajectory is marked missing, not implied absent")
		_, phaseOK := missingField(row, "phase_trajectory")
		Expect(phaseOK).To(BeTrue(), "an identity-only row must mark its empty trajectory")

		Expect(row.Completeness).To(Equal(ogenclient.ExecutionHistoryProjectionCompletenessPartial))
	})

	It("UT-DS-2833-013 [BR-AUDIT-005, AU-3, R2-Finding-2]: generic no-event reasons are qualified when the chain's events may have been dropped", func() {
		const execName = "wfe-qualified-001"
		events := []reconstruction.ExecutionChainEvent{
			selectionCompleted(baseTimestamp, execName),
			executionStarted(baseTimestamp.Add(time.Minute), execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
		}
		skipped := map[string]int{"effectiveness.health.assessed": 1}

		rows := buildRows(events, skipped)
		Expect(rows).To(HaveLen(1))
		row := rows[0]

		By("A chain with undecodable events qualifies its no-event claims: the events may exist unread")
		mf, ok := missingField(row, "ea_phase")
		Expect(ok).To(BeTrue())
		Expect(mf.Reason).To(ContainSubstring("no decodable effectiveness audit event read for this window/page"),
			"with Skipped>0 the certain reason would assert no event exists — potentially false (AU-3)")

		By("A clean chain keeps the certain, unqualified reason (regression guard)")
		cleanRows := buildRows(events, nil)
		cleanMF, cleanOK := missingField(cleanRows[0], "ea_phase")
		Expect(cleanOK).To(BeTrue())
		Expect(cleanMF.Reason).To(Equal("no effectiveness audit event recorded"))
	})

	It("UT-DS-2833-014 [BR-AUDIT-005, AU-3, CR-D1-f1]: a cancelled EA records its completion time on the phase.transitioned payload — the row folds it", func() {
		const execName = "wfe-ea-cancel-001"
		cancelledAt := baseTimestamp.Add(3 * time.Minute)
		events := []reconstruction.ExecutionChainEvent{
			executionStarted(baseTimestamp, execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			// EM cancellation path: the effectiveness.phase.transitioned
			// payload carries the recorded completed_at (Milestone A field)
			// and NO assessment.completed event follows.
			emEvent("effectiveness.phase.transitioned", cancelledAt, func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPhaseCancelled)
				p.PreviousPhase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPreviousPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPreviousPhaseStabilizing)
				p.CompletedAt = ogenclient.NewOptDateTime(cancelledAt)
			}),
		}

		rows := buildRows(events, nil)
		Expect(rows).To(HaveLen(1))
		row := rows[0]

		Expect(row.Verification.IsSet()).To(BeTrue())
		v := row.Verification.Value
		Expect(v.EaPhase.Value).To(Equal(ogenclient.ExecutionHistoryVerificationEaPhaseCancelled))
		Expect(v.AssessmentCompletedAt.IsSet()).To(BeTrue(), "the cancelled EA's recorded completion must reconstruct from the transition payload")
		Expect(v.AssessmentCompletedAt.Value).To(Equal(cancelledAt))
	})

	It("UT-DS-2833-015 [BR-AUDIT-005, CC7.2, CR-D1-f2/f3]: a contradictory EA transition pair fails the row closed", func() {
		const execName = "wfe-ea-contradiction-001"
		events := []reconstruction.ExecutionChainEvent{
			// Recorded EA chain: Stabilizing -> Assessing.
			emEvent("effectiveness.phase.transitioned", baseTimestamp, func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPhaseAssessing)
				p.PreviousPhase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPreviousPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPreviousPhaseStabilizing)
			}),
			// A second transition claims previous_phase=Stabilizing, but the
			// recorded EA phase is Assessing — a malformed chain.
			emEvent("effectiveness.phase.transitioned", baseTimestamp.Add(time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPhaseCompleted)
				p.PreviousPhase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPreviousPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPreviousPhaseStabilizing)
			}),
			executionStarted(baseTimestamp.Add(2*time.Minute), execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
		}

		rows := buildRows(events, nil)
		Expect(rows).To(HaveLen(1))
		row := rows[0]

		By("The row fails closed with the explicit per-row error state")
		Expect(row.Error.IsSet()).To(BeTrue())
		Expect(row.Error.Value.Code).To(Equal(ogenclient.ExecutionHistoryRowErrorCodeContradictoryEvents))
		Expect(row.Error.Value.Detail).To(ContainSubstring("EA previous_phase"))
		Expect(row.Completeness).To(Equal(ogenclient.ExecutionHistoryProjectionCompletenessPartial))

		By("The trajectory is withheld, never a best-effort projection")
		Expect(row.LatestPhase.IsSet()).To(BeFalse())
		Expect(row.PhaseHistory).To(BeEmpty())
	})

	It("UT-DS-2833-016 [BR-AUDIT-005, AU-3, CR-D1-f2/f3]: a first-visible late-window EA transition is accepted (honest late-window entry)", func() {
		const execName = "wfe-ea-late-001"
		events := []reconstruction.ExecutionChainEvent{
			// The window opened mid-lifecycle: the first visible transition
			// carries a predecessor that was never read. Its previous_phase
			// cannot be checked against anything — accepting it is the
			// honest reconstruction (the predecessor lives outside the
			// window), rejecting it would fabricate a contradiction.
			emEvent("effectiveness.phase.transitioned", baseTimestamp, func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPhaseCompleted)
				p.PreviousPhase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPreviousPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPreviousPhaseStabilizing)
			}),
			executionStarted(baseTimestamp.Add(time.Minute), execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
		}

		rows := buildRows(events, nil)
		Expect(rows).To(HaveLen(1))
		row := rows[0]

		Expect(row.Error.IsSet()).To(BeFalse(), "a late-window entry is honest, not contradictory")
		Expect(row.LatestPhase.Value).To(Equal(ogenclient.ExecutionHistoryProjectionLatestPhaseRunning))
		Expect(row.Verification.Value.EaPhase.Value).To(Equal(ogenclient.ExecutionHistoryVerificationEaPhaseCompleted))
	})

	It("UT-DS-2833-017 [BR-AUDIT-005, CC7.2, CR-D2]: applying a Cancelled transition marks the trajectory terminal — a later workflow.started fails the row closed", func() {
		const execName = "wfe-cancel-terminal-001"
		events := []reconstruction.ExecutionChainEvent{
			executionStarted(baseTimestamp, execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			phaseTransitioned(baseTimestamp.Add(time.Minute), execName,
				ogenclient.WorkflowExecutionAuditPayloadPhaseRunning, ogenclient.WorkflowExecutionAuditPayloadPhaseCancelling),
			phaseTransitioned(baseTimestamp.Add(2*time.Minute), execName,
				ogenclient.WorkflowExecutionAuditPayloadPhaseCancelling, ogenclient.WorkflowExecutionAuditPayloadPhaseCancelled),
			// A started event after the cancelled transition: previously the
			// mapper flipped the phase back to Running; now the malformed
			// chain fails the row closed (no fabricated resurrection).
			executionStarted(baseTimestamp.Add(3*time.Minute), execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
		}

		rows := buildRows(events, nil)
		Expect(rows).To(HaveLen(1))
		row := rows[0]

		Expect(row.Error.IsSet()).To(BeTrue(), "[started, Cancelled transition, started] is a contradictory chain")
		Expect(row.Error.Value.Code).To(Equal(ogenclient.ExecutionHistoryRowErrorCodeContradictoryEvents))
		Expect(row.Error.Value.Detail).To(ContainSubstring("after a terminal"))
		Expect(row.LatestPhase.IsSet()).To(BeFalse())
		Expect(row.Completeness).To(Equal(ogenclient.ExecutionHistoryProjectionCompletenessPartial))

		By("Regression guard: a Cancelling (non-terminal) transition followed by a start stays a legal cancel-abort")
		aborted := []reconstruction.ExecutionChainEvent{
			executionStarted(baseTimestamp, execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			phaseTransitioned(baseTimestamp.Add(time.Minute), execName,
				ogenclient.WorkflowExecutionAuditPayloadPhaseRunning, ogenclient.WorkflowExecutionAuditPayloadPhaseCancelling),
			phaseTransitioned(baseTimestamp.Add(2*time.Minute), execName,
				ogenclient.WorkflowExecutionAuditPayloadPhaseCancelling, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
		}
		abortedRows := buildRows(aborted, nil)
		Expect(abortedRows[0].Error.IsSet()).To(BeFalse())
		Expect(abortedRows[0].LatestPhase.Value).To(Equal(ogenclient.ExecutionHistoryProjectionLatestPhaseRunning))
	})

	It("UT-DS-2833-018 [BR-AUDIT-005, AU-3, CR-D3]: the transition-into-Cancelled payload folds recorded started_at/completed_at, never an invented duration or failure", func() {
		const execName = "wfe-cancel-timing-001"
		cancelledAt := baseTimestamp.Add(5 * time.Minute)
		startedAt := baseTimestamp.Add(time.Minute)
		events := []reconstruction.ExecutionChainEvent{
			executionStarted(startedAt, execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			phaseTransitioned(baseTimestamp.Add(2*time.Minute), execName,
				ogenclient.WorkflowExecutionAuditPayloadPhaseRunning, ogenclient.WorkflowExecutionAuditPayloadPhaseCancelling),
			func() reconstruction.ExecutionChainEvent {
				// Real producer shape: the cancellation path records
				// started_at/completed_at on the transition payload; no
				// duration and no failure classification ride it.
				return wfeEvent("workflowexecution.phase.transitioned", cancelledAt, ogenclient.WorkflowExecutionAuditPayload{
					ExecutionName: execName,
					Phase:         ogenclient.WorkflowExecutionAuditPayloadPhaseCancelled,
					PreviousPhase: ogenclient.NewOptWorkflowExecutionAuditPayloadPreviousPhase(
						ogenclient.WorkflowExecutionAuditPayloadPreviousPhaseCancelling),
					StartedAt:   ogenclient.NewOptDateTime(startedAt),
					CompletedAt: ogenclient.NewOptDateTime(cancelledAt),
				})
			}(),
		}

		rows := buildRows(events, nil)
		Expect(rows).To(HaveLen(1))
		row := rows[0]

		By("The recorded terminal timing reconstructs from the cancellation transition")
		Expect(row.LatestPhase.Value).To(Equal(ogenclient.ExecutionHistoryProjectionLatestPhaseCancelled))
		Expect(row.StartedAt.IsSet()).To(BeTrue())
		Expect(row.StartedAt.Value).To(Equal(startedAt))
		Expect(row.CompletedAt.IsSet()).To(BeTrue())
		Expect(row.CompletedAt.Value).To(Equal(cancelledAt))

		By("No duration or failure classification is invented for a cancellation")
		Expect(row.Duration.IsSet()).To(BeFalse())
		Expect(row.Failure.IsSet()).To(BeFalse(), "cancellation is not a failure; no event recorded one")
	})

	It("UT-DS-2833-021 [BR-AUDIT-005, CC7.2, CR-D6]: two fleet clusters sharing the same RR+WFE names project as two independent rows with their own evidence", func() {
		// Fleet shape (#4905414516): the same remediation runs on two
		// clusters, so the same correlation_id AND the same WFE name appear
		// twice with different cluster provenance. Execution grouping is
		// keyed on (cluster, namespace, executionName): two rows, each
		// carrying only its own cluster's chain and evidence — never one
		// merged, contradictory trajectory and never cross-cluster evidence
		// pollution.
		execName := "wfe-fleet-001"
		clusterAWFE := func(ts time.Time, payload ogenclient.WorkflowExecutionAuditPayload) reconstruction.ExecutionChainEvent {
			return reconstruction.ExecutionChainEvent{EventType: "workflowexecution.execution.started", Timestamp: ts, Namespace: "prod", ClusterID: "cluster-a", WFE: &payload}
		}
		clusterBWFE := func(ts time.Time, payload ogenclient.WorkflowExecutionAuditPayload) reconstruction.ExecutionChainEvent {
			return reconstruction.ExecutionChainEvent{EventType: "workflowexecution.execution.started", Timestamp: ts, Namespace: "prod", ClusterID: "cluster-b", WFE: &payload}
		}

		startedA := clusterAWFE(baseTimestamp, ogenclient.WorkflowExecutionAuditPayload{
			ExecutionName: execName, Phase: ogenclient.WorkflowExecutionAuditPayloadPhaseRunning,
		})
		startedB := clusterBWFE(baseTimestamp.Add(time.Minute), ogenclient.WorkflowExecutionAuditPayload{
			ExecutionName: execName, Phase: ogenclient.WorkflowExecutionAuditPayloadPhaseRunning,
		})
		completedA := clusterAWFE(baseTimestamp.Add(2*time.Minute), ogenclient.WorkflowExecutionAuditPayload{
			ExecutionName: execName, Phase: ogenclient.WorkflowExecutionAuditPayloadPhaseCompleted,
			CompletedAt:   ogenclient.NewOptDateTime(baseTimestamp.Add(2 * time.Minute)),
		})
		completedA.EventType = "workflowexecution.workflow.completed"
		completedB := clusterBWFE(baseTimestamp.Add(3*time.Minute), ogenclient.WorkflowExecutionAuditPayload{
			ExecutionName: execName, Phase: ogenclient.WorkflowExecutionAuditPayloadPhaseCompleted,
			CompletedAt:   ogenclient.NewOptDateTime(baseTimestamp.Add(3 * time.Minute)),
		})
		completedB.EventType = "workflowexecution.workflow.completed"

		// Per-cluster EM evidence, qualified by cluster provenance. Under
		// the correlation-global evidence fold each row would see BOTH
		// clusters' events; the composite association keeps them separate.
		clusterAEM := func(ts time.Time, mutate func(*ogenclient.EffectivenessAssessmentAuditPayload)) reconstruction.ExecutionChainEvent {
			ev := emEvent("effectiveness.hash.computed", ts, mutate)
			ev.ClusterID = "cluster-a"
			ev.Namespace = "prod"
			return ev
		}
		clusterBEM := func(ts time.Time, mutate func(*ogenclient.EffectivenessAssessmentAuditPayload)) reconstruction.ExecutionChainEvent {
			ev := emEvent("effectiveness.hash.computed", ts, mutate)
			ev.ClusterID = "cluster-b"
			ev.Namespace = "prod"
			return ev
		}

		events := []reconstruction.ExecutionChainEvent{
			startedA, startedB,
			clusterAEM(baseTimestamp.Add(4*time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.PostRemediationSpecHash = ogenclient.NewOptString("sha256:post-a")
			}),
			clusterBEM(baseTimestamp.Add(5*time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.PostRemediationSpecHash = ogenclient.NewOptString("sha256:post-b")
			}),
			completedA, completedB,
		}

		rows := buildRows(events, nil)
		Expect(rows).To(HaveLen(2), "two clusters x one execution = two rows, never one merged chain")

		byCluster := map[string]ogenclient.ExecutionHistoryProjection{}
		for _, row := range rows {
			Expect(row.Error.IsSet()).To(BeFalse(), "same-name events from different clusters must never be treated as one contradictory chain")
			byCluster[row.ClusterID.Value] = row
		}
		rowA, okA := byCluster["cluster-a"]
		rowB, okB := byCluster["cluster-b"]
		Expect(okA).To(BeTrue())
		Expect(okB).To(BeTrue())

		By("Each row reconstructs only its own cluster's trajectory")
		Expect(rowA.ExecutionName.Value).To(Equal(execName))
		Expect(rowB.ExecutionName.Value).To(Equal(execName))
		Expect(rowA.PhaseHistory).To(HaveLen(2))
		Expect(rowB.PhaseHistory).To(HaveLen(2))
		Expect(rowA.CompletedAt.Value).To(Equal(baseTimestamp.Add(2 * time.Minute)))
		Expect(rowB.CompletedAt.Value).To(Equal(baseTimestamp.Add(3 * time.Minute)))

		By("Each row carries only its own cluster's evidence — no cross-cluster pollution")
		Expect(rowA.Verification.Value.Hash.Value.PostRemediationSpecHash.Value).To(Equal("sha256:post-a"))
		Expect(rowB.Verification.Value.Hash.Value.PostRemediationSpecHash.Value).To(Equal("sha256:post-b"))
	})

	It("UT-DS-2833-023 [BR-AUDIT-005, CC7.2, CR-R1-MAJOR]: an out-of-terminal EA transition fails the row closed — after a terminal phase, or first-visible claiming a terminal predecessor", func() {
		By("The thread's exact scenario: Assessing→Completed accepted, then a later Completed→Assessing — previously a fabricated non-terminal EA phase")
		const execName = "wfe-ea-out-of-terminal-001"
		events := []reconstruction.ExecutionChainEvent{
			// First-visible terminal-entering transition: accepted (below).
			emEvent("effectiveness.phase.transitioned", baseTimestamp, func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPhaseCompleted)
				p.PreviousPhase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPreviousPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPreviousPhaseAssessing)
			}),
			executionStarted(baseTimestamp.Add(time.Minute), execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			// previous_phase=Completed MATCHES the recorded phase — the
			// mismatch rule alone accepts it; the terminal rule must not.
			emEvent("effectiveness.phase.transitioned", baseTimestamp.Add(2*time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPhaseAssessing)
				p.PreviousPhase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPreviousPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPreviousPhaseCompleted)
			}),
		}

		rows := buildRows(events, nil)
		Expect(rows).To(HaveLen(1))
		row := rows[0]
		Expect(row.Error.IsSet()).To(BeTrue(), "an EA transition leaving a terminal phase is a malformed chain")
		Expect(row.Error.Value.Code).To(Equal(ogenclient.ExecutionHistoryRowErrorCodeContradictoryEvents))
		Expect(row.Error.Value.Detail).To(ContainSubstring("terminal EA phase Completed"))
		Expect(row.Completeness).To(Equal(ogenclient.ExecutionHistoryProjectionCompletenessPartial))

		By("First-visible out-of-terminal: the earliest visible transition itself claims a terminal predecessor")
		firstVisible := []reconstruction.ExecutionChainEvent{
			executionStarted(baseTimestamp, execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			emEvent("effectiveness.phase.transitioned", baseTimestamp.Add(2*time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPhaseAssessing)
				p.PreviousPhase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPreviousPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPreviousPhaseCompleted)
			}),
		}
		rows2 := buildRows(firstVisible, nil)
		Expect(rows2[0].Error.IsSet()).To(BeTrue(), "Completed→Assessing has no legal producer even as a late-window entry")
		Expect(rows2[0].Error.Value.Detail).To(ContainSubstring("out-of-terminal"))
	})

	It("UT-DS-2833-024 [BR-AUDIT-005, AU-3, CR-R1]: a terminal-entering EA transition with no further lifecycle event is a valid row", func() {
		const execName = "wfe-ea-terminal-ok-001"
		events := []reconstruction.ExecutionChainEvent{
			executionStarted(baseTimestamp, execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			// Terminal-entering transitions (Completed, Failed, Cancelled)
			// with matching/nonterminal predecessors stay valid —
			// including the first-visible late-window shape.
			emEvent("effectiveness.phase.transitioned", baseTimestamp.Add(time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPhaseCompleted)
				p.PreviousPhase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPreviousPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPreviousPhaseAssessing)
			}),
			emEvent("effectiveness.assessment.completed", baseTimestamp.Add(2*time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Reason = ogenclient.NewOptString("full")
			}),
		}

		rows := buildRows(events, nil)
		Expect(rows).To(HaveLen(1))
		row := rows[0]
		Expect(row.Error.IsSet()).To(BeFalse(), "reaching a terminal EA phase is the normal end of the lifecycle")
		Expect(row.LatestPhase.Value).To(Equal(ogenclient.ExecutionHistoryProjectionLatestPhaseRunning))
		v := row.Verification.Value
		Expect(v.EaPhase.Value).To(Equal(ogenclient.ExecutionHistoryVerificationEaPhaseCompleted))
		Expect(v.AssessmentReason.Value).To(Equal("full"))

		By("Non-terminal EA phases never trip the terminal rule (regression guard, late-window first-visible Stabilizing→Assessing)")
		late := []reconstruction.ExecutionChainEvent{
			executionStarted(baseTimestamp, execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			emEvent("effectiveness.phase.transitioned", baseTimestamp.Add(time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPhaseAssessing)
				p.PreviousPhase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPreviousPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPreviousPhaseStabilizing)
			}),
		}
		lateRows := buildRows(late, nil)
		Expect(lateRows[0].Error.IsSet()).To(BeFalse())
		Expect(lateRows[0].Verification.Value.EaPhase.Value).To(Equal(ogenclient.ExecutionHistoryVerificationEaPhaseAssessing))
	})

	It("UT-DS-2833-025 [BR-AUDIT-005, AU-3, CR-R1-D6]: legacy unqualified evidence on a multi-cluster chain marks the rows' provenance uncertainty", func() {
		// The D6 wildcard association routes a fully-unqualified legacy EM
		// event (no recorded cluster or namespace) to EVERY group. Its
		// dimensions cannot be attributed to either cluster, so each row
		// must carry the explicit verification_provenance marker and can
		// never be complete — never a confidently-scoped foreign dimension.
		execName := "wfe-fleet-legacy-001"
		qualifiedWFE := func(cluster string, ts time.Time, payload ogenclient.WorkflowExecutionAuditPayload) reconstruction.ExecutionChainEvent {
			return reconstruction.ExecutionChainEvent{
				EventType: "workflowexecution.execution.started", Timestamp: ts,
				Namespace: "prod", ClusterID: cluster, WFE: &payload,
			}
		}
		qualifiedEM := func(cluster, hash string, ts time.Time) reconstruction.ExecutionChainEvent {
			return reconstruction.ExecutionChainEvent{
				EventType: "effectiveness.hash.computed", Timestamp: ts,
				Namespace: "prod", ClusterID: cluster,
				EM: &ogenclient.EffectivenessAssessmentAuditPayload{
					PostRemediationSpecHash: ogenclient.NewOptString(hash),
				},
			}
		}

		events := []reconstruction.ExecutionChainEvent{
			qualifiedWFE("cluster-a", baseTimestamp, ogenclient.WorkflowExecutionAuditPayload{
				ExecutionName: execName, Phase: ogenclient.WorkflowExecutionAuditPayloadPhaseRunning}),
			qualifiedWFE("cluster-b", baseTimestamp.Add(time.Minute), ogenclient.WorkflowExecutionAuditPayload{
				ExecutionName: execName, Phase: ogenclient.WorkflowExecutionAuditPayloadPhaseRunning}),
			qualifiedEM("cluster-a", "sha256:post-a", baseTimestamp.Add(2*time.Minute)),
			qualifiedEM("cluster-b", "sha256:post-b", baseTimestamp.Add(3*time.Minute)),
			// The legacy event: no ClusterID and no Namespace anywhere —
			// associates with BOTH groups under the wildcard rule.
			emEvent("effectiveness.hash.computed", baseTimestamp.Add(4*time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.PreRemediationSpecHash = ogenclient.NewOptString("sha256:pre-legacy-unqualified")
			}),
		}

		rows := buildRows(events, nil)
		Expect(rows).To(HaveLen(2))
		for _, row := range rows {
			Expect(row.Error.IsSet()).To(BeFalse())
			mf, ok := missingField(row, "verification_provenance")
			Expect(ok).To(BeTrue(), "row %s: the legacy unqualified contribution must be explicitly flagged", row.ClusterID.Value)
			Expect(mf.Reason).To(ContainSubstring("legacy event without recorded cluster/namespace provenance"))
			Expect(row.Completeness).To(Equal(ogenclient.ExecutionHistoryProjectionCompletenessPartial),
				"provenance uncertainty can never stand on a complete row")
		}

		By("Regression guard: the same legacy event on a SINGLE-group chain stays unmarked (the attribution is unambiguous — UT-001 keeps a complete row)")
		single := []reconstruction.ExecutionChainEvent{
			qualifiedWFE("cluster-a", baseTimestamp, ogenclient.WorkflowExecutionAuditPayload{
				ExecutionName: execName, Phase: ogenclient.WorkflowExecutionAuditPayloadPhaseRunning}),
			emEvent("effectiveness.hash.computed", baseTimestamp.Add(time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.PostRemediationSpecHash = ogenclient.NewOptString("sha256:post-legacy")
			}),
		}
		singleRows := buildRows(single, nil)
		Expect(singleRows).To(HaveLen(1))
		_, marked := missingField(singleRows[0], "verification_provenance")
		Expect(marked).To(BeFalse(), "single-group: only one execution exists, the legacy event is not ambiguous")
	})
})
