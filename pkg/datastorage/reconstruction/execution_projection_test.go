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
//	UT-DS-2833-010 outcome-less RO failure path carries no crd_outcome: marker names the field, not the events [CRITICAL, R1]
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
//	UT-DS-2833-026 the REAL start-then-cancel shape (started records Pending, cancel claims previous=Running) degrades partial with a phase_gap marker [CRITICAL, CR H1 #4906316305]
//	UT-DS-2833-027 a WFE previous_phase mismatch with a fabricated claimed edge fails the row closed [CRITICAL, CR H1 #4906316300]
//	UT-DS-2833-028 a dropped intervening EA transition degrades partial with a phase_gap marker [CRITICAL, CR H1 #4906316300]
//	UT-DS-2833-029 an EA mismatch with an illegal claimed edge fails the row closed [CRITICAL, CR H1]
//	UT-DS-2833-030 a namespace-only event on a shared-namespace two-cluster chain taints both rows (association count) [CR I1 #4906316296]
//	UT-DS-2833-031 a namespace-only event on a distinct-namespace chain (and a single-group chain) stays unmarked [CR I1 #4906316296]
//	UT-DS-2833-032 marker-row lifecycle evidence spanning two qualified identities withholds EA dims with the multi-identity reason [CR I2 #4906316292]
//	UT-DS-2833-033 the 1706 WFP-gap scenario degrades partial with a phase_gap marker under the accepted edge set [CR K1 #4906841706]
//	UT-DS-2833-034 every controller-committed transition pair validates against the accepted edge sets (table-driven) [CR K1 #4906841706/1720]
//	UT-DS-2833-035 a tied-timestamp WFE window with inverted event_id order reconstructs by chain linkage; a contradictory tie still fails closed [CR K2 #4906841708]
//	UT-DS-2833-036 the EA-lane twin: a tied-timestamp EM window with inverted event_id order reconstructs by chain linkage [CR K2 #4906841708]
//	UT-DS-2833-037 an ambiguous (multi-group) EA transition never disprove a qualified chain — full skip, provenance marker only [CR K3 #4906841714]
//	UT-DS-2833-038 a tied WFE burst whose first transition has an UNSET predecessor reorders by chain linkage (cancel-before-phase) [CR K2 #4907241813]
//	UT-DS-2833-039 an ambiguous EA member never blocks the qualified chain's tie reorder [CR K2 #4907241818]
//	UT-DS-2833-040 a first-visible transition with a SET previous_phase is edge-validated — an uncommittable pair fails closed even as a late-window entry [CR K1 #4907241824]
//	UT-DS-2833-041 a payload whose event_type disagrees with the audit row is unacceptable (skip-and-count) [C7 #4911065764]
//	UT-DS-2833-042 an EM phase.transitioned without its destination phase is unacceptable; initial transitions stay valid [C7 #4911065755]
//	UT-DS-2833-043 an RO event inside the tied EA window never blocks the qualified chain's reorder [C7 #4911065775]
//	UT-DS-2833-044 a chain whose events carry no created_at marks it missing; a terminal-created chain does not [C7 oas_schemas_gen.go:27495]
//	UT-DS-2833-045 EM-bearing chains name the missing FIELD in absence markers, never claim no EM event was recorded [C7 execution_projection.go:1923]
//	UT-DS-2833-046 the recorded workflow action type carries verbatim, first-wins; absent stays unmarked [C7 apifrontend-v1.yaml:3332]
//	UT-DS-2849-001 an inherited-completion chain reconstructs rr_application.crd_outcome as a valid CRD enum value equal to the last-known CRD outcome [#2849 AC-3]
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

	// wfeCRCreatedAt is the fixed CR creation timestamp the terminal
	// fixtures record (M15, C7: created_at rides the TERMINAL payload —
	// manager.go buildWorkflowExecutionAuditPayloadChecked — and the
	// complete-row test asserts the exact recorded value, independently of
	// the event timestamp; the start fixtures carry none, matching the
	// real producer shape).
	wfeCRCreatedAt := baseTimestamp.Add(-time.Minute)

	executionStarted := func(ts time.Time, name string, phase ogenclient.WorkflowExecutionAuditPayloadPhase) reconstruction.ExecutionChainEvent {
		// Real producer shape (manager.go buildExecutionStartedPayloadChecked,
		// :483-518): the execution.started payload carries identity and phase
		// but NO started_at — only terminal payloads fold Status.StartTime
		// (manager.go:663-664, #2833 Milestone D finding).
		return wfeEvent("workflowexecution.execution.started", ts, ogenclient.WorkflowExecutionAuditPayload{
			ExecutionName: name,
			Phase:         phase,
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
		// started_at/completed_at/duration (manager.go:663-671) AND the CR
		// creation timestamp (manager.go:692-695) — the ONLY family that
		// records created_at pre-C7-M5; the test asserts it exactly (M15).
		return wfeEvent("workflowexecution.workflow.completed", ts, ogenclient.WorkflowExecutionAuditPayload{
			ExecutionName: name,
			Phase:         ogenclient.WorkflowExecutionAuditPayloadPhaseCompleted,
			StartedAt:     ogenclient.NewOptDateTime(ts.Add(-150 * time.Second)),
			CompletedAt:   ogenclient.NewOptDateTime(ts),
			Duration:      ogenclient.NewOptString("2m30s"),
			CreatedAt:     ogenclient.NewOptDateTime(wfeCRCreatedAt),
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

	// buildRowsChain is the full-control variant (skips AND the retrieval
	// truncation flag — #2842 CodeRabbit F1 cases).
	buildRowsChain := func(chain reconstruction.ExecutionChain) []ogenclient.ExecutionHistoryProjection {
		return reconstruction.BuildExecutionHistoryRows("rr-test-123", chain, observedAt)
	}

	// fullChainEvents is the COMPLETE-lifecycle fixture (UT-001's chain): a
	// chain that projects a COMPLETE row — every recordable dimension is
	// carried. Shared with UT-DS-2833-009 so its skip marker is tested
	// against a complete control (M14, C7).
	fullChainEvents := func(execName string) []reconstruction.ExecutionChainEvent {
		return []reconstruction.ExecutionChainEvent{
			roEvent("remediation.workflow_created", baseTimestamp, func(p *ogenclient.RemediationOrchestratorAuditPayload) {
				p.TargetResource = ogenclient.NewOptString("prod/Deployment/payment-api")
			}),
			selectionCompleted(baseTimestamp.Add(time.Minute), execName),
			executionStarted(baseTimestamp.Add(2*time.Minute), execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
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
			// Real producer shape (manager.go BuildCompletionEvent):
			// crd_outcome rides the lifecycle.completed SUCCESS payload
			// (Outcome=Success, crd_outcome set when the CRD outcome is
			// known).
			roEvent("orchestrator.lifecycle.completed", baseTimestamp.Add(13*time.Minute), func(p *ogenclient.RemediationOrchestratorAuditPayload) {
				p.Outcome = ogenclient.NewOptRemediationOrchestratorAuditPayloadOutcome(
					ogenclient.RemediationOrchestratorAuditPayloadOutcomeSuccess)
				p.CrdOutcome = ogenclient.NewOptString("Remediated")
			}),
			emEvent("effectiveness.assessment.completed", baseTimestamp.Add(14*time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Reason = ogenclient.NewOptString("Full")
				p.SignalName = ogenclient.NewOptString("HighCPUUsage")
				p.CompletedAt = ogenclient.NewOptDateTime(baseTimestamp.Add(14 * time.Minute))
			}),
			workflowCompleted(baseTimestamp.Add(15*time.Minute), execName),
		}
	}

	It("UT-DS-2833-001 [BR-AUDIT-005, CC7.2, AU-3]: complete lifecycle reconstructs every recordable dimension with honest provenance", func() {
		const execName = "wfe-restart-001"
		events := fullChainEvents(execName)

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
		Expect(row.PhaseHistory).To(HaveLen(2))
		Expect(row.PhaseHistory[0].Phase).To(Equal(ogenclient.ExecutionHistoryPhaseEntryPhaseRunning))
		Expect(row.PhaseHistory[1].Phase).To(Equal(ogenclient.ExecutionHistoryPhaseEntryPhaseCompleted))

		By("Recorded timing fields — started_at folds from the TERMINAL payload (real-producer shape)")
		// M15 (C7): created_at asserts the EXACT recorded CR creation time
		// from the terminal payload, independently of the event timestamp.
		Expect(row.CreatedAt.IsSet()).To(BeTrue())
		Expect(row.CreatedAt.Value).To(Equal(wfeCRCreatedAt),
			"created_at is the CR creation timestamp recorded on the terminal payload, not the event timestamp")
		Expect(row.StartedAt.IsSet()).To(BeTrue(), "started_at must reconstruct from the terminal payload's recorded StartTime")
		Expect(row.StartedAt.Value).To(Equal(baseTimestamp.Add(15*time.Minute).Add(-150*time.Second)),
			"the terminal workflow.completed records StartedAt = completed_at - 2m30s")
		Expect(row.CompletedAt.IsSet()).To(BeTrue())
		Expect(row.Duration.Value).To(Equal("2m30s"))

		By("Verification dimensions reconstructed from EM/RO events")
		Expect(row.Verification.IsSet()).To(BeTrue())
		v := row.Verification.Value
		Expect(v.EaPhase.Value).To(Equal(ogenclient.ExecutionHistoryVerificationEaPhaseCompleted))
		Expect(v.AssessmentReason.Value).To(Equal("Full"))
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

	It("UT-DS-2849-001 [BR-AUDIT-005, #2833 AC-3, CC7.2, AU-3]: inherited-completion chain reconstructs rr_application.crd_outcome as a valid CRD enum value", func() {
		const execName = "wfe-inherited-001"
		events := []reconstruction.ExecutionChainEvent{
			selectionCompleted(baseTimestamp, execName),
			workflowCompleted(baseTimestamp.Add(time.Minute), execName),
			// Post-#2849 producer shape: the inherited-completion variant of
			// orchestrator.lifecycle.completed carries crd_outcome verbatim from
			// the CRD — "Remediated", the value
			// transitionToInheritedCompleted commits (terminal_transitions.go) —
			// never the event-level "InheritedCompleted" transition name. The
			// inherited-vs-direct distinction lives in the dedup-lineage
			// evidence (DuplicateOf/DeduplicatedByWE, K8s event reason), not in
			// crd_outcome. The reconstruction layer is lineage-blind — no
			// lifecycle event field encodes dedup lineage — so the fixture
			// intentionally carries only the producer's post-#2849 payload
			// shape; what this test pins is that a completion event on the
			// inherited path reconstructs a valid CRD enum value.
			roEvent("orchestrator.lifecycle.completed", baseTimestamp.Add(2*time.Minute), func(p *ogenclient.RemediationOrchestratorAuditPayload) {
				p.Outcome = ogenclient.NewOptRemediationOrchestratorAuditPayloadOutcome(
					ogenclient.RemediationOrchestratorAuditPayloadOutcomeSuccess)
				p.CrdOutcome = ogenclient.NewOptString("Remediated")
				p.DurationMs = ogenclient.NewOptInt64(150000) // manager.go:551 always sets it
			}),
		}

		rows := buildRows(events, nil)

		Expect(rows).To(HaveLen(1))
		row := rows[0]

		By("rr_application.crd_outcome equals the last-known CRD outcome — vocabulary fidelity")
		Expect(row.Verification.IsSet()).To(BeTrue(),
			"an RO lifecycle event was recorded, so rr_application evidence must reconstruct")
		crdOutcome := row.Verification.Value.RrApplication.Value.CrdOutcome.Value
		Expect(crdOutcome).To(Equal("Remediated"),
			"the reconstructed crd_outcome must equal the CRD-committed value, not a transition name (#2849 AC-3)")

		By("the reconstructed value is a valid RR CRD outcome enum member")
		validCRDOutcomes := []string{
			"Remediated", "NoActionRequired", "ManualReviewRequired",
			"VerificationTimedOut", "Inconclusive", "DryRun", // remediationrequest_types.go kubebuilder enum
		}
		Expect(validCRDOutcomes).To(ContainElement(crdOutcome),
			"reconstructed crd_outcome must be a valid CRD enum value (#2849 AC-3)")

		By("no missing_fields marker for crd_outcome — the event carried it")
		_, ok := missingField(row, "crd_outcome")
		Expect(ok).To(BeFalse(),
			"crd_outcome carried by the inherited-completion lifecycle.completed must not be marked missing")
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
		// M13 (C7): an unset OptBool also reads Value==false — assert the
		// PRESENCE flag so an explicitly recorded false is distinguished
		// from a dropped value.
		Expect(alert.Assessed.IsSet()).To(BeTrue(), "the recorded assessed=false flag must be present, not an unset zero")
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
				p.Reason = ogenclient.NewOptString("Full")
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
			Expect(row.Verification.Value.AssessmentReason.Value).To(Equal("Full"))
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
		// M14 (C7): the skip marker is tested against a COMPLETE control —
		// the same full chain minus the skip must project complete, so the
		// forced-partial assertion proves the skip alone flips completeness.
		events := fullChainEvents(execName)
		By("Control: the identical chain with no skips projects complete")
		control := buildRows(events, nil)
		Expect(control).To(HaveLen(1))
		Expect(control[0].Completeness).To(Equal(ogenclient.ExecutionHistoryProjectionCompletenessComplete),
			"the control chain must project complete so the skip alone is what flips the row")

		// The same chain whose terminal event was present in the trail but
		// failed strict decoding: the mapper cannot know the terminal
		// state, so the row must be partial with an explicit marker.
		skipped := map[string]int{"workflowexecution.workflow.completed": 1}

		rows := buildRows(events, skipped)
		Expect(rows).To(HaveLen(1))
		row := rows[0]

		By("The skipped event type is marked with the unacceptable-event count")
		mf, ok := missingField(row, "workflowexecution.workflow.completed")
		Expect(ok).To(BeTrue(), "the undecodable terminal event type must be a missing_fields marker")
		Expect(mf.Reason).To(ContainSubstring("1 audit event of this type present in the chain could not be accepted"))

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
			// Outcome-less failure shape (a pure failure records no CRD
			// outcome, so crd_outcome stays unset — #2843 producer fix:
			// BuildFailureEvent emits crd_outcome only when the CRD has one).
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
		Expect(ok).To(BeTrue(), "no lifecycle event carries crd_outcome on this outcome-less path — must be marked")
		Expect(mf.Reason).To(ContainSubstring("no lifecycle event carries crd_outcome"))
		Expect(mf.Reason).To(ContainSubstring("or events predate the #2843 producer fix"),
			"post-#2843, an absent crd_outcome is outcome-less OR pre-fix (AU-11 retention) — the reason must be hedge-qualified, never assert CRD-emptiness as certain")
		Expect(mf.Reason).NotTo(ContainSubstring("producer under-emission"),
			"the producer now emits crd_outcome whenever the CRD records an outcome (#2843)")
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
			// and NO assessment.completed event follows. K1b
			// (#4907241824): the recorded pair is the real cancellation
			// acknowledgement edge (cancellation.go:87-95) — first-visible
			// pairs are edge-validated too, so the fixture uses the
			// committable Cancelling→Cancelled instead of the previous
			// uncommittable Stabilizing→Cancelled compression.
			emEvent("effectiveness.phase.transitioned", cancelledAt, func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPhaseCancelled)
				p.PreviousPhase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPreviousPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPreviousPhaseCancelling)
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
		// J1 (#4906316288): the "start after a non-terminal Cancelling
		// remains valid" claim is pinned with a workflow.started fixture —
		// the real late-entry shape (reconstructTrajectory's terminal gate
		// is set only by a Cancelled transition; a started event after
		// non-terminal Cancelling was always valid and stays valid under
		// H1 — started events are never graph-validated, only mismatch-path
		// transitions are).
		startedAfterCancelling := []reconstruction.ExecutionChainEvent{
			executionStarted(baseTimestamp, execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			phaseTransitioned(baseTimestamp.Add(time.Minute), execName,
				ogenclient.WorkflowExecutionAuditPayloadPhaseRunning, ogenclient.WorkflowExecutionAuditPayloadPhaseCancelling),
			executionStarted(baseTimestamp.Add(2*time.Minute), execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
		}
		startedRows := buildRows(startedAfterCancelling, nil)
		Expect(startedRows[0].Error.IsSet()).To(BeFalse(),
			"a started event after a non-terminal Cancelling is a valid late entry, not a resurrection")
		Expect(startedRows[0].LatestPhase.Value).To(Equal(ogenclient.ExecutionHistoryProjectionLatestPhaseRunning))

		// Second control: the transition-fixture cancel-abort, REVERSED per
		// CR-4906841720 (C4 K1): Cancelling→Running is committed by NO
		// controller path (ValidTransitions[Cancelling] = {Cancelled} only,
		// and the cancellation lane never re-enters Running — the A4 guard
		// keeps terminal phases and no producer writes Running after
		// Cancelling). Under all-pairs validation against the accepted edge
		// set the recorded pair fails closed even though previous_phase
		// matches the known latest phase exactly. The C3 adjudication that
		// kept this fixture projecting ("exact-match events are never
		// graph-validated") is fixed per CR-4906841720.
		aborted := []reconstruction.ExecutionChainEvent{
			executionStarted(baseTimestamp, execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			phaseTransitioned(baseTimestamp.Add(time.Minute), execName,
				ogenclient.WorkflowExecutionAuditPayloadPhaseRunning, ogenclient.WorkflowExecutionAuditPayloadPhaseCancelling),
			phaseTransitioned(baseTimestamp.Add(2*time.Minute), execName,
				ogenclient.WorkflowExecutionAuditPayloadPhaseCancelling, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
		}
		abortedRows := buildRows(aborted, nil)
		Expect(abortedRows[0].Error.IsSet()).To(BeTrue(),
			"a recorded Cancelling→Running edge is committed by no controller path — contradictory even as an exact match (CR-4906841720)")
		Expect(abortedRows[0].Error.Value.Detail).To(ContainSubstring(
			"Cancelling→Running transition is not a legal WorkflowExecution phase transition"))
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
			CompletedAt: ogenclient.NewOptDateTime(baseTimestamp.Add(2 * time.Minute)),
		})
		completedA.EventType = "workflowexecution.workflow.completed"
		completedB := clusterBWFE(baseTimestamp.Add(3*time.Minute), ogenclient.WorkflowExecutionAuditPayload{
			ExecutionName: execName, Phase: ogenclient.WorkflowExecutionAuditPayloadPhaseCompleted,
			CompletedAt: ogenclient.NewOptDateTime(baseTimestamp.Add(3 * time.Minute)),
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
				p.Reason = ogenclient.NewOptString("Full")
			}),
		}

		rows := buildRows(events, nil)
		Expect(rows).To(HaveLen(1))
		row := rows[0]
		Expect(row.Error.IsSet()).To(BeFalse(), "reaching a terminal EA phase is the normal end of the lifecycle")
		Expect(row.LatestPhase.Value).To(Equal(ogenclient.ExecutionHistoryProjectionLatestPhaseRunning))
		v := row.Verification.Value
		Expect(v.EaPhase.Value).To(Equal(ogenclient.ExecutionHistoryVerificationEaPhaseCompleted))
		Expect(v.AssessmentReason.Value).To(Equal("Full"))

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
		// I1 (#4906316296) note: the fully-unqualified wildcard is the
		// NARROW case of the association-count rule — any lifecycle event
		// matching more than one group taints the same way; UT-030/031 pin
		// the rule's broad case.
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

	It("UT-DS-2833-026 [BR-AUDIT-005, CC7.2, AU-3, CR-H1-6305]: the REAL start-then-cancel shape degrades partial with a phase_gap marker, never contradictory", func() {
		// THE PRODUCTION DEFAULT PATH (#4906316305): the pending lane records
		// execution.started while the WFE is still Pending
		// (workflowexecution_pending.go:1104 emits before the Running
		// commit at :1120-1125; buildExecutionStartedPayloadChecked
		// defaults the empty phase to Pending), no audit event bridges
		// Pending→Running (emitPhaseTransition is a K8s-event breadcrumb
		// only), and the cancel commit records previous=Running
		// (cancellation.go:532 — the CRD's durable phase). Under the old
		// binary rule every start-then-cancel WFE failed closed; H1
		// classifies the mismatch as an explainable discontinuity (legal
		// path Pending→Running, legal edge Running→Cancelling).
		const execName = "wfe-real-cancel-001"
		events := []reconstruction.ExecutionChainEvent{
			executionStarted(baseTimestamp, execName, ogenclient.WorkflowExecutionAuditPayloadPhasePending),
			phaseTransitioned(baseTimestamp.Add(time.Minute), execName,
				ogenclient.WorkflowExecutionAuditPayloadPhaseRunning, ogenclient.WorkflowExecutionAuditPayloadPhaseCancelling),
		}

		rows := buildRows(events, nil)
		Expect(rows).To(HaveLen(1))
		row := rows[0]

		By("The row reconstructs — degraded, not destroyed")
		Expect(row.Error.IsSet()).To(BeFalse(),
			"a normal start-then-cancel is an explainable gap, not a contradiction")
		Expect(row.LatestPhase.Value).To(Equal(ogenclient.ExecutionHistoryProjectionLatestPhaseCancelling))
		Expect(row.PhaseHistory).To(HaveLen(2))
		Expect(row.PhaseHistory[0].Phase).To(Equal(ogenclient.ExecutionHistoryPhaseEntryPhasePending))
		Expect(row.PhaseHistory[1].Phase).To(Equal(ogenclient.ExecutionHistoryPhaseEntryPhaseCancelling))
		Expect(row.PhaseHistory[1].PreviousPhase.Value).To(Equal(
			ogenclient.ExecutionHistoryPhaseEntryPreviousPhaseRunning))

		By("The gap is explicit and additive (phase_trajectory itself is never overwritten)")
		mf, ok := missingField(row, "phase_gap")
		Expect(ok).To(BeTrue(), "the explainable discontinuity must carry the phase_gap marker")
		Expect(mf.Reason).To(Equal("intervening Pending→Running transition(s) absent from the audit trail"))
		_, trajMarked := missingField(row, "phase_trajectory")
		Expect(trajMarked).To(BeFalse(), "the trajectory IS present — only the gap is marked")

		By("The marker forces partial completeness (AU-3 honesty)")
		Expect(row.Completeness).To(Equal(ogenclient.ExecutionHistoryProjectionCompletenessPartial))
	})

	It("UT-DS-2833-027 [BR-AUDIT-005, CC7.2, CR-H1]: a WFE previous_phase mismatch with a fabricated claimed edge fails the row closed", func() {
		// Impossible class 1(b) of H1: recorded Pending, the transition
		// claims previous=Failed with an incoming Cancelling. Pending→Failed
		// IS a legal path (the traversal alone would degrade), but
		// ValidTransitions[Failed] is empty — no producer could emit
		// Failed→Cancelling, so the event is fabricated/corrupt and the row
		// fails closed.
		const execName = "wfe-fabricated-edge-001"
		events := []reconstruction.ExecutionChainEvent{
			executionStarted(baseTimestamp, execName, ogenclient.WorkflowExecutionAuditPayloadPhasePending),
			phaseTransitioned(baseTimestamp.Add(time.Minute), execName,
				ogenclient.WorkflowExecutionAuditPayloadPhaseFailed, ogenclient.WorkflowExecutionAuditPayloadPhaseCancelling),
		}

		rows := buildRows(events, nil)
		Expect(rows).To(HaveLen(1))
		row := rows[0]

		Expect(row.Error.IsSet()).To(BeTrue(), "Failed→Cancelling has no legal producer — impossible, not explainable")
		Expect(row.Error.Value.Code).To(Equal(ogenclient.ExecutionHistoryRowErrorCodeContradictoryEvents))
		Expect(row.Error.Value.Detail).To(ContainSubstring("not a legal WorkflowExecution phase transition"))
		Expect(row.LatestPhase.IsSet()).To(BeFalse())
		_, gapped := missingField(row, "phase_gap")
		Expect(gapped).To(BeFalse(), "class-1 failures never degrade with a gap marker")
		Expect(row.Completeness).To(Equal(ogenclient.ExecutionHistoryProjectionCompletenessPartial))

		By("Regression guard: the impossible-PATH class stays closed too (UT-004's shape)")
		noPath := []reconstruction.ExecutionChainEvent{
			executionStarted(baseTimestamp, execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			phaseTransitioned(baseTimestamp.Add(time.Minute), execName,
				ogenclient.WorkflowExecutionAuditPayloadPhasePending, ogenclient.WorkflowExecutionAuditPayloadPhaseCancelling),
		}
		noPathRows := buildRows(noPath, nil)
		Expect(noPathRows[0].Error.IsSet()).To(BeTrue(),
			"Running→Pending has no legal path — closed (UT-004's scenario, unchanged)")
	})

	It("UT-DS-2833-028 [BR-AUDIT-005, CC7.2, AU-3, CR-H1-6300]: a dropped intervening EA transition degrades partial with a phase_gap marker", func() {
		// The #4906316300 shape: recorded Stabilizing; the intervening
		// Stabilizing→Assessing transition was dropped; the next event
		// Assessing→Completed presents previous=Assessing. Legal path
		// Stabilizing→Assessing + legal edge Assessing→Completed = an
		// explainable discontinuity (one legal missing step), not an
		// impossible lifecycle.
		const execName = "wfe-ea-gap-001"
		events := []reconstruction.ExecutionChainEvent{
			executionStarted(baseTimestamp, execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			emEvent("effectiveness.phase.transitioned", baseTimestamp.Add(time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPhaseStabilizing)
				p.PreviousPhase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPreviousPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPreviousPhasePending)
			}),
			emEvent("effectiveness.phase.transitioned", baseTimestamp.Add(2*time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPhaseCompleted)
				p.PreviousPhase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPreviousPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPreviousPhaseAssessing)
			}),
		}

		rows := buildRows(events, nil)
		Expect(rows).To(HaveLen(1))
		row := rows[0]

		By("The row reconstructs — degraded, not destroyed")
		Expect(row.Error.IsSet()).To(BeFalse(), "one legal missing step is an explainable gap, not a contradiction")
		Expect(row.LatestPhase.Value).To(Equal(ogenclient.ExecutionHistoryProjectionLatestPhaseRunning))
		Expect(row.Verification.IsSet()).To(BeTrue())
		Expect(row.Verification.Value.EaPhase.Value).To(Equal(ogenclient.ExecutionHistoryVerificationEaPhaseCompleted))

		By("The gap is explicit, additive, and forces partial")
		mf, ok := missingField(row, "phase_gap")
		Expect(ok).To(BeTrue())
		Expect(mf.Reason).To(Equal("intervening Stabilizing→Assessing transition(s) absent from the audit trail"))
		Expect(row.Completeness).To(Equal(ogenclient.ExecutionHistoryProjectionCompletenessPartial))
	})

	It("UT-DS-2833-029 [BR-AUDIT-005, CC7.2, CR-H1]: an EA mismatch with an illegal claimed edge fails the row closed", func() {
		// EA class 1(b): recorded Pending, claimed previous=Cancelling
		// (legal path), incoming phase Completed — but Cancelling→Completed
		// is committed by NO controller path: the EA graph allows only
		// Cancelling→Cancelled, the cancellation path commits only that
		// (internal/controller/effectivenessmonitor/cancellation.go:87-96),
		// and reconcileParentCancellation (reconciler.go:219-223) owns a
		// controller-committed Cancelling EA before reconcileActive's
		// handleExpired can complete it, so expiry never commits from
		// Cancelling either.
		//
		// RE-PINNED per C4 K1 (CR-4906841706): this spec previously pinned
		// Stabilizing→Completed as the fabricated edge — but that edge IS
		// controller-committed (the ungated handleExpired completion,
		// reconcile_validity_phase.go:97-113 → completion.go:41-62), so
		// under the accepted edge set it is a class-2 gap, not a
		// contradiction (pinned by UT-DS-2833-033 below). Cancelling→Completed
		// is the genuinely uncommittable claimed edge.
		const execName = "wfe-ea-fabricated-001"
		events := []reconstruction.ExecutionChainEvent{
			executionStarted(baseTimestamp, execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			emEvent("effectiveness.phase.transitioned", baseTimestamp.Add(time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPhasePending)
			}),
			emEvent("effectiveness.phase.transitioned", baseTimestamp.Add(2*time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPhaseCompleted)
				p.PreviousPhase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPreviousPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPreviousPhaseCancelling)
			}),
		}

		rows := buildRows(events, nil)
		Expect(rows).To(HaveLen(1))
		Expect(rows[0].Error.IsSet()).To(BeTrue(), "Cancelling→Completed has no legal producer")
		Expect(rows[0].Error.Value.Detail).To(ContainSubstring("not a legal EffectivenessAssessment phase transition"))
		_, gapped := missingField(rows[0], "phase_gap")
		Expect(gapped).To(BeFalse(), "class-1 failures never degrade with a gap marker")
	})

	It("UT-DS-2833-030 [BR-AUDIT-005, AU-3, CR-I1-6296]: a namespace-only event on a shared-namespace two-cluster chain taints BOTH rows", func() {
		// The EM producer's real default shape (namespace always set,
		// cluster conditional): on a shared-namespace fleet chain a
		// namespace-only event matches BOTH groups via executionKey.matches
		// — its contribution may derive from either cluster, so both rows
		// carry the provenance marker with the association-count reason.
		// fleetTestNamespace is the fleet fixture's shared namespace (a
		// scoped constant per the goconst policy).
		const fleetTestNamespace = "prod"
		execName := "wfe-fleet-shared-ns-001"
		qualifiedWFE := func(cluster string, ts time.Time) reconstruction.ExecutionChainEvent {
			return reconstruction.ExecutionChainEvent{
				EventType: "workflowexecution.execution.started", Timestamp: ts,
				Namespace: fleetTestNamespace, ClusterID: cluster,
				WFE: &ogenclient.WorkflowExecutionAuditPayload{
					ExecutionName: execName, Phase: ogenclient.WorkflowExecutionAuditPayloadPhaseRunning,
				},
			}
		}
		namespaceOnlyHash := reconstruction.ExecutionChainEvent{
			EventType: "effectiveness.hash.computed", Timestamp: baseTimestamp.Add(3 * time.Minute),
			Namespace: fleetTestNamespace,
			EM: &ogenclient.EffectivenessAssessmentAuditPayload{
				PostRemediationSpecHash: ogenclient.NewOptString("sha256:post-ambiguous"),
			},
		}

		events := []reconstruction.ExecutionChainEvent{
			qualifiedWFE("cluster-a", baseTimestamp),
			qualifiedWFE("cluster-b", baseTimestamp.Add(time.Minute)),
			namespaceOnlyHash,
		}

		rows := buildRows(events, nil)
		Expect(rows).To(HaveLen(2))
		for _, row := range rows {
			Expect(row.Error.IsSet()).To(BeFalse())
			Expect(row.Verification.Value.Hash.Value.PostRemediationSpecHash.Value).To(Equal("sha256:post-ambiguous"),
				"the ambiguous event still associates with every matching group (D6)")
			mf, ok := missingField(row, "verification_provenance")
			Expect(ok).To(BeTrue(), "row %s: the namespace-only event matches both executions", row.ClusterID.Value)
			Expect(mf.Reason).To(ContainSubstring("matches more than one execution in this chain"))
			Expect(row.Completeness).To(Equal(ogenclient.ExecutionHistoryProjectionCompletenessPartial))
		}
	})

	It("UT-DS-2833-031 [BR-AUDIT-005, AU-3, CR-I1-6296]: a namespace-only event on a distinct-namespace chain (and a single-group chain) stays unmarked", func() {
		execName := "wfe-fleet-distinct-ns-001"
		qualifiedWFE := func(cluster, namespace string, ts time.Time) reconstruction.ExecutionChainEvent {
			return reconstruction.ExecutionChainEvent{
				EventType: "workflowexecution.execution.started", Timestamp: ts,
				Namespace: namespace, ClusterID: cluster,
				WFE: &ogenclient.WorkflowExecutionAuditPayload{
					ExecutionName: execName, Phase: ogenclient.WorkflowExecutionAuditPayloadPhaseRunning,
				},
			}
		}
		nsOnlyHash := func(namespace string, ts time.Time) reconstruction.ExecutionChainEvent {
			return reconstruction.ExecutionChainEvent{
				EventType: "effectiveness.hash.computed", Timestamp: ts,
				Namespace: namespace,
				EM: &ogenclient.EffectivenessAssessmentAuditPayload{
					PostRemediationSpecHash: ogenclient.NewOptString("sha256:post-" + namespace),
				},
			}
		}

		By("Distinct-namespace chain: namespace-only events are unambiguous (matches exactly one group)")
		distinct := []reconstruction.ExecutionChainEvent{
			qualifiedWFE("cluster-a", "ns-a", baseTimestamp),
			qualifiedWFE("cluster-b", "ns-b", baseTimestamp.Add(time.Minute)),
			nsOnlyHash("ns-a", baseTimestamp.Add(2*time.Minute)),
		}
		rows := buildRows(distinct, nil)
		Expect(rows).To(HaveLen(2))
		for _, row := range rows {
			_, marked := missingField(row, "verification_provenance")
			Expect(marked).To(BeFalse(),
				"row %s: a namespace-only event in a distinct-namespace chain matches exactly one execution", row.ClusterID.Value)
		}

		By("Single-group chain: one execution exists, nothing can be ambiguous (UT-001's world)")
		single := []reconstruction.ExecutionChainEvent{
			qualifiedWFE("cluster-a", "ns-a", baseTimestamp),
			nsOnlyHash("ns-a", baseTimestamp.Add(time.Minute)),
		}
		singleRows := buildRows(single, nil)
		Expect(singleRows).To(HaveLen(1))
		_, marked := missingField(singleRows[0], "verification_provenance")
		Expect(marked).To(BeFalse(),
			"single-group: one execution exists, a namespace-only event is not ambiguous")
		// (The row is honestly partial for unrelated reasons — no terminal,
		// no RO lifecycle events in this minimal fixture; UT-001 pins the
		// complete-row world with the full lifecycle.)
	})

	It("UT-DS-2833-032 [BR-AUDIT-005, AU-3, CR-I2-6292]: marker-row lifecycle evidence spanning two qualified identities withholds EA dims with the multi-identity reason", func() {
		// No WFE events anywhere (marker-only row), but two clusters'
		// qualified EA transitions share the correlation: chain-globally
		// they collide (A's Assessing→Completed then B's Stabilizing→Assessing
		// would read as post-terminal). I2 partitions by qualified
		// (cluster, namespace) tuples: multiple partitions → EA-derived
		// dimensions withheld with the multi-identity reason, no
		// contradiction, honest partial marker row.
		// fleetMultiIdentityNamespace is the shared fixture namespace (a
		// scoped constant per the goconst policy).
		const fleetMultiIdentityNamespace = "prod"
		qualifiedEMTransition := func(cluster, from, to string, ts time.Time) reconstruction.ExecutionChainEvent {
			ev := emEvent("effectiveness.phase.transitioned", ts, func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPhase(to))
				p.PreviousPhase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPreviousPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPreviousPhase(from))
			})
			ev.ClusterID = cluster
			ev.Namespace = fleetMultiIdentityNamespace
			return ev
		}

		multi := []reconstruction.ExecutionChainEvent{
			qualifiedEMTransition("cluster-a", "Assessing", "Completed", baseTimestamp),
			qualifiedEMTransition("cluster-b", "Stabilizing", "Assessing", baseTimestamp.Add(time.Minute)),
		}
		rows := buildRows(multi, nil)
		Expect(rows).To(HaveLen(1))
		row := rows[0]

		By("The cross-identity collision is an honest marker, not a contradiction")
		Expect(row.Error.IsSet()).To(BeFalse(),
			"evidence from two identities is a provenance problem, not a malformed chain")
		if row.Verification.IsSet() {
			Expect(row.Verification.Value.EaPhase.IsSet()).To(BeFalse(),
				"a folded EA phase would claim one identity's state")
		}

		By("EA-derived dimensions are withheld with the multi-identity reason (existing dimensions, no parallel vocabulary)")
		for _, dim := range []string{"ea_phase", "assessment_reason", "assessment_completed_at", "validity_deadline", "component_assessments", "hash", "signal"} {
			mf, ok := missingField(row, dim)
			Expect(ok).To(BeTrue(), "dimension %s must be withheld", dim)
			Expect(mf.Reason).To(Equal("lifecycle evidence spans multiple cluster/namespace identities; EA dimensions withheld"))
		}
		_, gapped := missingField(row, "phase_gap")
		Expect(gapped).To(BeFalse(), "multi-partition rows withhold EA dims entirely — no gap-marker interplay")
		Expect(row.Completeness).To(Equal(ogenclient.ExecutionHistoryProjectionCompletenessPartial))

		By("Single qualified tuple: unchanged — the EA phase still reconstructs (regression guard, UT-008's world + H1 inheritance)")
		single := []reconstruction.ExecutionChainEvent{
			qualifiedEMTransition("cluster-a", "Assessing", "Completed", baseTimestamp),
		}
		singleRows := buildRows(single, nil)
		Expect(singleRows).To(HaveLen(1))
		singleRow := singleRows[0]
		Expect(singleRow.Error.IsSet()).To(BeFalse())
		Expect(singleRow.Verification.Value.EaPhase.Value).To(Equal(ogenclient.ExecutionHistoryVerificationEaPhaseCompleted))
		_, withheld := missingField(singleRow, "ea_phase")
		Expect(withheld).To(BeFalse(), "a single identity is not withheld")
	})

	It("UT-DS-2833-033 [BR-AUDIT-005, CC7.2, CR-K1-4906841706]: the WFP-gap scenario degrades partial with a phase_gap marker under the accepted edge set", func() {
		// The 1706 scenario: a missing WFP→Stabilizing audit followed by a
		// controller-committed edge the CRD graph lacks. The async EA
		// records Pending→WFP; validity then expires while the durable
		// phase is Stabilizing (the WFP→Stabilizing commit was audited as
		// a K8s-event breadcrumb only), so handleExpired commits
		// Stabilizing→Completed with previous=Stabilizing
		// (reconcile_validity_phase.go:97-113 → completion.go:41-62).
		// Under the graph-only edge check this was a "fabricated edge"
		// contradiction; under the accepted edge set it is an explainable
		// discontinuity: a legal WFP→Stabilizing path + a
		// controller-committed Stabilizing→Completed edge.
		const execName = "wfe-ea-wfp-gap-001"
		events := []reconstruction.ExecutionChainEvent{
			executionStarted(baseTimestamp, execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			emEvent("effectiveness.phase.transitioned", baseTimestamp.Add(time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPhaseWaitingForPropagation)
			}),
			emEvent("effectiveness.phase.transitioned", baseTimestamp.Add(2*time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPhaseCompleted)
				p.PreviousPhase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPreviousPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPreviousPhaseStabilizing)
			}),
		}

		rows := buildRows(events, nil)
		Expect(rows).To(HaveLen(1))
		row := rows[0]

		By("The row degrades, never fails closed")
		Expect(row.Error.IsSet()).To(BeFalse(),
			"a legal path plus a controller-committed edge is an explainable discontinuity, not a contradiction")
		Expect(row.Verification.Value.EaPhase.Value).To(Equal(ogenclient.ExecutionHistoryVerificationEaPhaseCompleted))
		gap, gapped := missingField(row, "phase_gap")
		Expect(gapped).To(BeTrue())
		Expect(gap.Reason).To(Equal(
			"intervening WaitingForPropagation→Stabilizing transition(s) absent from the audit trail"))
		Expect(row.Completeness).To(Equal(ogenclient.ExecutionHistoryProjectionCompletenessPartial))
	})

	It("UT-DS-2833-034 [BR-AUDIT-005, CC7.2, CR-K1-4906841706/1720]: every controller-committed transition pair validates against the accepted edge sets (table-driven)", func() {
		// The K1 binding condition for the UT-017 flip (CR-4906841720):
		// every pair the producers emit must be in the accepted set. Each
		// row pins one pair as an EXACT match against a folded predecessor
		// — the path the C3 short-circuit left unvalidated. The WFE table
		// is exactly the pairs the cancellation lane commits as
		// phase.transitioned audit events (updateCancellationStatus,
		// cancellation.go:417-457 — other WFE transitions are K8s-event
		// breadcrumbs only and terminal events are never pair-validated);
		// the EA table is every edge emitPhaseTransitionAudit can commit
		// (graph-gated reconciler transitions + the ungated handleExpired
		// completions + the cancellation path). The legality-table shape
		// seeds the predecessor with a start/first-visible event whose
		// previous_phase is UNSET — the builder-design start shape is
		// never edge-validated (K1b, #4907241824 narrowed the exemption
		// to UNSET only; a SET previous_phase is edge-validated in every
		// position).
		const execName = "wfe-accepted-edges-001"
		wfeExact := func(from, to string) {
			events := []reconstruction.ExecutionChainEvent{
				executionStarted(baseTimestamp, execName, ogenclient.WorkflowExecutionAuditPayloadPhase(from)),
				phaseTransitioned(baseTimestamp.Add(time.Minute), execName,
					ogenclient.WorkflowExecutionAuditPayloadPhase(from),
					ogenclient.WorkflowExecutionAuditPayloadPhase(to)),
			}
			rows := buildRows(events, nil)
			Expect(rows[0].Error.IsSet()).To(BeFalse(),
				"WFE %s→%s is controller-committed and must validate as an exact match", from, to)
			Expect(string(rows[0].LatestPhase.Value)).To(Equal(to))
		}
		for _, pair := range [][2]string{
			{"Pending", "Cancelling"},
			{"Running", "Cancelling"},
			{"Cancelling", "Cancelled"},
			// K1 union additions (single-commit co-occurrence,
			// cancellation.go:56-57→308-311→425-457).
			{"Pending", "Cancelled"},
			{"Running", "Cancelled"},
		} {
			wfeExact(pair[0], pair[1])
		}

		eaExact := func(from, to string) {
			events := []reconstruction.ExecutionChainEvent{
				executionStarted(baseTimestamp, execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
				emEvent("effectiveness.phase.transitioned", baseTimestamp.Add(time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
					p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
						ogenclient.EffectivenessAssessmentAuditPayloadPhase(from))
				}),
				emEvent("effectiveness.phase.transitioned", baseTimestamp.Add(2*time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
					p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
						ogenclient.EffectivenessAssessmentAuditPayloadPhase(to))
					p.PreviousPhase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPreviousPhase(
						ogenclient.EffectivenessAssessmentAuditPayloadPreviousPhase(from))
				}),
			}
			rows := buildRows(events, nil)
			Expect(rows[0].Error.IsSet()).To(BeFalse(),
				"EA %s→%s is controller-committed and must validate as an exact match", from, to)
			Expect(string(rows[0].Verification.Value.EaPhase.Value)).To(Equal(to))
		}
		for _, pair := range [][2]string{
			{"Pending", "WaitingForPropagation"},
			{"Pending", "Stabilizing"},
			{"Pending", "Assessing"},
			{"Pending", "Cancelling"},
			{"Pending", "Failed"},
			// K1 union addition (ungated handleExpired, reconcile_validity_phase.go:97-113).
			{"Pending", "Completed"},
			{"WaitingForPropagation", "Stabilizing"},
			{"WaitingForPropagation", "Cancelling"},
			{"WaitingForPropagation", "Failed"},
			// K1 union addition.
			{"WaitingForPropagation", "Completed"},
			{"Stabilizing", "Assessing"},
			{"Stabilizing", "Cancelling"},
			{"Stabilizing", "Failed"},
			// K1 union addition.
			{"Stabilizing", "Completed"},
			{"Assessing", "Completed"},
			{"Assessing", "Cancelling"},
			{"Assessing", "Failed"},
			{"Cancelling", "Cancelled"},
		} {
			eaExact(pair[0], pair[1])
		}

		By("Negative control: WFP→Assessing is NOT accepted — CanTransition rejects it (reconcile_validity_phase.go:182), no producer commits it")
		wfpEvents := []reconstruction.ExecutionChainEvent{
			executionStarted(baseTimestamp, execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			emEvent("effectiveness.phase.transitioned", baseTimestamp.Add(time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPhaseWaitingForPropagation)
			}),
			emEvent("effectiveness.phase.transitioned", baseTimestamp.Add(2*time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPhaseAssessing)
				p.PreviousPhase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPreviousPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPreviousPhaseWaitingForPropagation)
			}),
		}
		wfpRows := buildRows(wfpEvents, nil)
		Expect(wfpRows[0].Error.IsSet()).To(BeTrue(),
			"WFP→Assessing is rejected by CanTransition — no controller path commits it")
		Expect(wfpRows[0].Error.Value.Detail).To(ContainSubstring(
			"not a legal EffectivenessAssessment phase transition"))
	})

	It("UT-DS-2833-035 [BR-AUDIT-005, CC7.2, CR-K2-4906841708]: a tied-timestamp WFE window with inverted event_id order reconstructs by chain linkage; a contradictory tie still fails closed", func() {
		// The A3-flush shape: Running→Cancelling is emitted immediately
		// before Cancelling→Cancelled in the SAME second. Retrieval orders
		// ties by event_id DESC (uuid v4 — random w.r.t. commit order), so
		// the chain can arrive inverted; the slice below carries the
		// events in that inverted retrieval order (the mapper's stable
		// ascending sort preserves it among ties). Without the K2
		// chain-linkage tie-break the Cancelling→Cancelled event folds
		// first (as a gap), marks the trajectory terminal, and the
		// Running→Cancelling event then reads as post-terminal — a false
		// fail-closed on a valid chain.
		const execName = "wfe-tied-window-001"
		tied := baseTimestamp.Add(time.Minute)
		events := []reconstruction.ExecutionChainEvent{
			executionStarted(baseTimestamp, execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			phaseTransitioned(tied, execName,
				ogenclient.WorkflowExecutionAuditPayloadPhaseCancelling, ogenclient.WorkflowExecutionAuditPayloadPhaseCancelled),
			phaseTransitioned(tied, execName,
				ogenclient.WorkflowExecutionAuditPayloadPhaseRunning, ogenclient.WorkflowExecutionAuditPayloadPhaseCancelling),
		}

		rows := buildRows(events, nil)
		Expect(rows).To(HaveLen(1))
		row := rows[0]

		By("The unique chain order restores the committed sequence")
		Expect(row.Error.IsSet()).To(BeFalse(),
			"a same-second Running→Cancelling→Cancelled pair is a valid commit burst, not a contradiction")
		Expect(row.PhaseHistory).To(HaveLen(3))
		Expect(string(row.PhaseHistory[1].Phase)).To(Equal("Cancelling"),
			"chain linkage orders Running→Cancelling before Cancelling→Cancelled despite the inverted tie")
		Expect(string(row.PhaseHistory[2].Phase)).To(Equal("Cancelled"))
		Expect(string(row.LatestPhase.Value)).To(Equal("Cancelled"))
		_, gapped := missingField(row, "phase_gap")
		Expect(gapped).To(BeFalse(), "the reordered chain is continuous — no gap marker")

		By("A genuinely contradictory tie keeps failing closed (whole-window uniqueness refused)")
		// Two events claim the SAME previous (Cancelling) with divergent
		// phases — no unique chain exists, so the retrieval order stands
		// and the fold fails closed on the post-terminal member.
		contradictory := []reconstruction.ExecutionChainEvent{
			executionStarted(baseTimestamp, execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			phaseTransitioned(baseTimestamp.Add(30*time.Second), execName,
				ogenclient.WorkflowExecutionAuditPayloadPhaseRunning, ogenclient.WorkflowExecutionAuditPayloadPhaseCancelling),
			phaseTransitioned(tied, execName,
				ogenclient.WorkflowExecutionAuditPayloadPhaseCancelling, ogenclient.WorkflowExecutionAuditPayloadPhaseCancelled),
			phaseTransitioned(tied, execName,
				ogenclient.WorkflowExecutionAuditPayloadPhaseCancelling, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
		}
		contradictoryRows := buildRows(contradictory, nil)
		Expect(contradictoryRows[0].Error.IsSet()).To(BeTrue(),
			"a forked tied window is non-unique — the existing fail-closed stands")
	})

	It("UT-DS-2833-036 [BR-AUDIT-005, CC7.2, CR-K2-4906841708]: the EA-lane twin — a tied-timestamp EM window with inverted event_id order reconstructs by chain linkage", func() {
		// The EM cancellation shape: two same-second reconciles commit
		// Assessing→Cancelling then Cancelling→Cancelled; the tie arrives
		// inverted (event_id DESC). Without the EA-lane tie-break the
		// Cancelling→Cancelled event folds first (as a gap), marks the EA
		// chain terminal, and Assessing→Cancelling then reads as
		// post-terminal — a false fail-closed on the qualified row.
		const execName = "wfe-ea-tied-window-001"
		tied := baseTimestamp.Add(2 * time.Minute)
		events := []reconstruction.ExecutionChainEvent{
			executionStarted(baseTimestamp, execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			emEvent("effectiveness.phase.transitioned", baseTimestamp.Add(time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPhaseAssessing)
			}),
			emEvent("effectiveness.phase.transitioned", tied, func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPhaseCancelled)
				p.PreviousPhase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPreviousPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPreviousPhaseCancelling)
			}),
			emEvent("effectiveness.phase.transitioned", tied, func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPhaseCancelling)
				p.PreviousPhase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPreviousPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPreviousPhaseAssessing)
			}),
		}

		rows := buildRows(events, nil)
		Expect(rows).To(HaveLen(1))
		row := rows[0]

		By("The unique chain order restores the committed EA sequence")
		Expect(row.Error.IsSet()).To(BeFalse(),
			"a same-second Assessing→Cancelling→Cancelled pair is a valid EM commit burst, not a contradiction")
		Expect(string(row.Verification.Value.EaPhase.Value)).To(Equal("Cancelled"),
			"chain linkage orders the EA transitions despite the inverted tie")
		_, gapped := missingField(row, "phase_gap")
		Expect(gapped).To(BeFalse(), "the reordered EA chain is continuous — no gap marker")
	})

	It("UT-DS-2833-037 [BR-AUDIT-005, CC7.2, AU-3, CR-K3-4906841714]: an ambiguous (multi-group) EA transition never disproves a qualified chain — full skip, provenance marker only", func() {
		// The thread's exact scenario: a shared-namespace two-cluster chain
		// where a namespace-only EA transition matches BOTH groups. Its
		// rules must never evaluate against group A's folded state — a
		// partial skip would poison A's latest phase or destroy A's
		// qualified row with a false contradictory_events. The tainted
		// transition skips the fold ENTIRELY: no ev.ea.phase write, no
		// completion fold, no terminal guard, no gap collection; only the
		// I1 verification_provenance marker survives.
		const fleetSharedNamespace = "prod"
		execName := "wfe-k3-shared-ns-001"
		qualifiedWFE := func(cluster string, ts time.Time) reconstruction.ExecutionChainEvent {
			return reconstruction.ExecutionChainEvent{
				EventType: "workflowexecution.execution.started", Timestamp: ts,
				Namespace: fleetSharedNamespace, ClusterID: cluster,
				WFE: &ogenclient.WorkflowExecutionAuditPayload{
					ExecutionName: execName, Phase: ogenclient.WorkflowExecutionAuditPayloadPhaseRunning,
				},
			}
		}
		qualifiedEMTransition := func(cluster, from, to string, ts time.Time) reconstruction.ExecutionChainEvent {
			ev := emEvent("effectiveness.phase.transitioned", ts, func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPhase(to))
				p.PreviousPhase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPreviousPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPreviousPhase(from))
			})
			ev.ClusterID = cluster
			return ev
		}

		events := []reconstruction.ExecutionChainEvent{
			qualifiedWFE("cluster-a", baseTimestamp),
			qualifiedWFE("cluster-b", baseTimestamp.Add(time.Minute)),
			// Group A's qualified terminal EA chain.
			qualifiedEMTransition("cluster-a", "Assessing", "Completed", baseTimestamp.Add(2*time.Minute)),
			// The namespace-only transition that would contradict A's
			// terminal state if folded (post-terminal, out-of-terminal
			// predecessor) — ambiguous across both groups. The event-level
			// provenance is namespace-only (recorded namespace, no
			// cluster): the EM producer's real default shape.
			func() reconstruction.ExecutionChainEvent {
				ev := emEvent("effectiveness.phase.transitioned", baseTimestamp.Add(3*time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
					p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
						ogenclient.EffectivenessAssessmentAuditPayloadPhaseAssessing)
					p.PreviousPhase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPreviousPhase(
						ogenclient.EffectivenessAssessmentAuditPayloadPreviousPhaseCompleted)
				})
				ev.Namespace = fleetSharedNamespace
				return ev
			}(),
		}

		rows := buildRows(events, nil)
		Expect(rows).To(HaveLen(2))
		byCluster := map[string]ogenclient.ExecutionHistoryProjection{}
		for _, row := range rows {
			byCluster[row.ClusterID.Value] = row
		}

		By("Group A's qualified terminal chain survives the ambiguous event")
		rowA := byCluster["cluster-a"]
		Expect(rowA.Error.IsSet()).To(BeFalse(),
			"an ambiguous EA transition never disproves a qualified chain (K3)")
		Expect(string(rowA.Verification.Value.EaPhase.Value)).To(Equal("Completed"),
			"A's own qualified evidence still folds")

		By("Both rows carry the multi-match provenance marker and stay partial")
		for _, row := range rows {
			mf, ok := missingField(row, "verification_provenance")
			Expect(ok).To(BeTrue(), "row %s: the ambiguous contribution taints", row.ClusterID.Value)
			Expect(mf.Reason).To(Equal("part of the verification evidence derives from an event whose recorded cluster/namespace provenance matches more than one execution in this chain — another execution's same-name evidence cannot be excluded"))
			Expect(row.Completeness).To(Equal(ogenclient.ExecutionHistoryProjectionCompletenessPartial))
		}

		By("Group B folds nothing from the ambiguous event — withheld, never absent (K3b, CR-4907241828)")
		rowB := byCluster["cluster-b"]
		mfB, eaMissingB := missingField(rowB, "ea_phase")
		Expect(eaMissingB).To(BeTrue(), "the ambiguous transition is B's only EA evidence and it is skipped entirely")
		Expect(mfB.Reason).To(Equal("the effectiveness phase transition read for this execution is provenance-ambiguous (its recorded cluster/namespace provenance matches more than one execution in this chain) — its EA state is withheld rather than published"))
		_, gapB := missingField(rowB, "phase_gap")
		Expect(gapB).To(BeFalse(), "a skipped event collects no gap")

		By("Regression guard: a QUALIFIED-only contradiction still fails closed (UT-023's world)")
		qualifiedContradiction := []reconstruction.ExecutionChainEvent{
			qualifiedWFE("cluster-a", baseTimestamp),
			qualifiedWFE("cluster-b", baseTimestamp.Add(time.Minute)),
			qualifiedEMTransition("cluster-a", "Assessing", "Completed", baseTimestamp.Add(2*time.Minute)),
			qualifiedEMTransition("cluster-a", "Completed", "Assessing", baseTimestamp.Add(3*time.Minute)),
		}
		qcRows := buildRows(qualifiedContradiction, nil)
		Expect(qcRows).To(HaveLen(2))
		for _, row := range qcRows {
			if row.ClusterID.Value == "cluster-a" {
				Expect(row.Error.IsSet()).To(BeTrue(),
					"a qualified post-terminal transition still fails the row closed")
				Expect(row.Error.Value.Detail).To(ContainSubstring("after the terminal EA phase"))
			} else {
				Expect(row.Error.IsSet()).To(BeFalse(),
					"the qualified contradiction stays scoped to its own group")
			}
		}
	})

	It("UT-DS-2833-038 [BR-AUDIT-005, CC7.2, CR-K2-4907241813]: a tied WFE burst whose first transition has an UNSET predecessor reorders by chain linkage (cancel-before-phase)", func() {
		// The cancel-before-phase shape: the WFE's first durable phase
		// write is Cancelling, so before.Phase == "" and the producer
		// omits previous_phase (manager.go:234-237). The A1 recovery
		// retry re-emits that pair in the same second as the
		// Cancelling→Cancelled acknowledgement; the event_id tie-break
		// retrieves the Cancelled event first and the burst fails closed
		// as a post-terminal contradiction. A single unset-predecessor
		// member is a valid chain HEAD (K2a); the window reorders.
		const execName = "wfe-tied-unset-head-001"
		tied := baseTimestamp.Add(time.Minute)
		unsetHead := func(ts time.Time, to ogenclient.WorkflowExecutionAuditPayloadPhase) reconstruction.ExecutionChainEvent {
			return wfeEvent("workflowexecution.phase.transitioned", ts, ogenclient.WorkflowExecutionAuditPayload{
				ExecutionName: execName,
				Phase:         to,
				// PreviousPhase deliberately unset: the builder-design
				// cancel-before-phase start shape.
			})
		}
		events := []reconstruction.ExecutionChainEvent{
			// Retrieval order: the Cancelled acknowledgement (larger
			// event_id) precedes the unset-predecessor Cancelling event.
			phaseTransitioned(tied, execName,
				ogenclient.WorkflowExecutionAuditPayloadPhaseCancelling, ogenclient.WorkflowExecutionAuditPayloadPhaseCancelled),
			unsetHead(tied, ogenclient.WorkflowExecutionAuditPayloadPhaseCancelling),
		}

		rows := buildRows(events, nil)
		Expect(rows).To(HaveLen(1))
		row := rows[0]

		By("The unset-predecessor head restores the committed order")
		Expect(row.Error.IsSet()).To(BeFalse(),
			"a same-second cancel-before-phase burst is a valid commit sequence, not a post-terminal contradiction")
		Expect(row.PhaseHistory).To(HaveLen(2))
		Expect(string(row.PhaseHistory[0].Phase)).To(Equal("Cancelling"),
			"the unset-predecessor event is the chain head despite the inverted tie")
		Expect(row.PhaseHistory[0].PreviousPhase.IsSet()).To(BeFalse(),
			"previous_phase stays unset in the response — the start shape travels verbatim")
		Expect(string(row.PhaseHistory[1].Phase)).To(Equal("Cancelled"))
		Expect(string(row.LatestPhase.Value)).To(Equal("Cancelled"))

		By("Two chain starts make the window non-unique — the retrieval order stands and fails closed")
		twoHeads := []reconstruction.ExecutionChainEvent{
			unsetHead(tied, ogenclient.WorkflowExecutionAuditPayloadPhaseCancelled),
			unsetHead(tied, ogenclient.WorkflowExecutionAuditPayloadPhaseCancelling),
		}
		twoHeadsRows := buildRows(twoHeads, nil)
		Expect(twoHeadsRows[0].Error.IsSet()).To(BeTrue(),
			"two unset-predecessor members leave no unique chain order — the fail-closed stands")
	})

	It("UT-DS-2833-039 [BR-AUDIT-005, CC7.2, AU-3, CR-K2-4907241818]: an ambiguous EA member never blocks the qualified chain's tie reorder", func() {
		// The fleet-parallel shape: cluster A's qualified
		// Assessing→Cancelling→Cancelled burst lands in the same stored
		// second as a namespace-only transition that matches BOTH
		// groups. The ambiguous member is inert for the fold (K3 full
		// skip) and must neither serve as a link nor block the window:
		// the QUALIFIED subset reorders on its own, so A's chain
		// reconstructs despite the inverted tie.
		const fleetSharedNamespace = "prod"
		execName := "wfe-k2b-shared-ns-001"
		qualifiedWFE := func(cluster string, ts time.Time) reconstruction.ExecutionChainEvent {
			return reconstruction.ExecutionChainEvent{
				EventType: "workflowexecution.execution.started", Timestamp: ts,
				Namespace: fleetSharedNamespace, ClusterID: cluster,
				WFE: &ogenclient.WorkflowExecutionAuditPayload{
					ExecutionName: execName, Phase: ogenclient.WorkflowExecutionAuditPayloadPhaseRunning,
				},
			}
		}
		qualifiedEMTransition := func(cluster, from, to string, ts time.Time) reconstruction.ExecutionChainEvent {
			ev := emEvent("effectiveness.phase.transitioned", ts, func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPhase(to))
				p.PreviousPhase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPreviousPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPreviousPhase(from))
			})
			ev.ClusterID = cluster
			return ev
		}
		namespaceOnly := func(from, to string, ts time.Time) reconstruction.ExecutionChainEvent {
			ev := emEvent("effectiveness.phase.transitioned", ts, func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPhase(to))
				p.PreviousPhase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPreviousPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPreviousPhase(from))
			})
			ev.Namespace = fleetSharedNamespace
			return ev
		}
		tied := baseTimestamp.Add(2 * time.Minute)

		events := []reconstruction.ExecutionChainEvent{
			qualifiedWFE("cluster-a", baseTimestamp),
			qualifiedWFE("cluster-b", baseTimestamp.Add(time.Minute)),
			// The tied window in inverted retrieval order: the ambiguous
			// member first (it happens to carry the largest event_id),
			// then A's Cancelled before A's Cancelling.
			namespaceOnly("Cancelling", "Cancelled", tied),
			qualifiedEMTransition("cluster-a", "Cancelling", "Cancelled", tied),
			qualifiedEMTransition("cluster-a", "Assessing", "Cancelling", tied),
		}

		rows := buildRows(events, nil)
		Expect(rows).To(HaveLen(2))
		byCluster := map[string]ogenclient.ExecutionHistoryProjection{}
		for _, row := range rows {
			byCluster[row.ClusterID.Value] = row
		}

		By("Group A's qualified chain reorders despite the ambiguous member in the window")
		rowA := byCluster["cluster-a"]
		Expect(rowA.Error.IsSet()).To(BeFalse(),
			"an ambiguous member must not block the qualified chain's reorder")
		Expect(string(rowA.Verification.Value.EaPhase.Value)).To(Equal("Cancelled"),
			"A's qualified Assessing→Cancelling→Cancelled burst reconstructs in committed order")

		By("The provenance marker and the withheld marker both stand")
		_, provenance := missingField(rowA, "verification_provenance")
		Expect(provenance).To(BeTrue(), "the ambiguous contribution still taints")
		rowB := byCluster["cluster-b"]
		mfB, eaMissingB := missingField(rowB, "ea_phase")
		Expect(eaMissingB).To(BeTrue())
		Expect(mfB.Reason).To(ContainSubstring("withheld rather than published"),
			"B's EA state is withheld, not absent")
	})

	It("UT-DS-2833-040 [BR-AUDIT-005, CC7.2, CR-K1-4907241824]: a first-visible transition with a SET previous_phase is edge-validated — an uncommittable pair fails closed even as a late-window entry", func() {
		// The window can hide a predecessor; it cannot make an
		// uncommittable recorded pair legal. previous_phase UNSET stays
		// exempt (the builder-design start shape).
		const execName = "wfe-first-visible-001"

		By("EA: a lone Cancelling→Completed transition is malformed even as the only visible event")
		eaEvents := []reconstruction.ExecutionChainEvent{
			executionStarted(baseTimestamp, execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			emEvent("effectiveness.phase.transitioned", baseTimestamp.Add(time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPhaseCompleted)
				p.PreviousPhase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPreviousPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPreviousPhaseCancelling)
			}),
		}
		eaRows := buildRows(eaEvents, nil)
		Expect(eaRows[0].Error.IsSet()).To(BeTrue(),
			"Cancelling→Completed is committed by no controller path — a hidden predecessor cannot legalize it")
		Expect(eaRows[0].Error.Value.Detail).To(ContainSubstring(
			"Cancelling→Completed transition is not a legal EffectivenessAssessment phase transition"))

		By("EA: a legitimate late-window pair (Stabilizing→Completed, the handleExpired union edge) stays accepted (UT-016's world)")
		legalEvents := []reconstruction.ExecutionChainEvent{
			executionStarted(baseTimestamp, execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			emEvent("effectiveness.phase.transitioned", baseTimestamp.Add(time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPhaseCompleted)
				p.PreviousPhase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPreviousPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPreviousPhaseStabilizing)
			}),
		}
		legalRows := buildRows(legalEvents, nil)
		Expect(legalRows[0].Error.IsSet()).To(BeFalse())
		Expect(string(legalRows[0].Verification.Value.EaPhase.Value)).To(Equal("Completed"))

		By("WFE: a lone Failed→Cancelling transition is malformed even as the only visible event")
		wfeEvents := []reconstruction.ExecutionChainEvent{
			phaseTransitioned(baseTimestamp, execName,
				ogenclient.WorkflowExecutionAuditPayloadPhaseFailed, ogenclient.WorkflowExecutionAuditPayloadPhaseCancelling),
		}
		wfeRows := buildRows(wfeEvents, nil)
		Expect(wfeRows[0].Error.IsSet()).To(BeTrue(),
			"Failed has no outgoing accepted edge — no controller path commits Failed→Cancelling")
		Expect(wfeRows[0].Error.Value.Detail).To(ContainSubstring(
			"Failed→Cancelling transition is not a legal WorkflowExecution phase transition"))

		By("WFE: previous_phase unset stays exempt — the builder-design start shape is never edge-validated")
		unsetStart := wfeEvent("workflowexecution.phase.transitioned", baseTimestamp, ogenclient.WorkflowExecutionAuditPayload{
			ExecutionName: execName,
			Phase:         ogenclient.WorkflowExecutionAuditPayloadPhaseCancelling,
		})
		unsetRows := buildRows([]reconstruction.ExecutionChainEvent{unsetStart}, nil)
		Expect(unsetRows[0].Error.IsSet()).To(BeFalse(),
			"the cancel-before-phase start shape has no pair to validate")
		Expect(string(unsetRows[0].LatestPhase.Value)).To(Equal("Cancelling"))
	})

	It("UT-DS-2833-043 [BR-AUDIT-005, CC7.2, C7-4911065775]: an RO event inside the tied EA window never blocks the qualified chain's reorder", func() {
		// The thread's scenario: an EA Assessing→Cancelling→Cancelled burst in
		// one stored second with an RO lifecycle event in the same second.
		// The RO member writes only RO evidence — it is inert for the EA
		// fold and must keep its slot without aborting the reorder (the
		// pre-C7 guard aborted the whole window and the qualified pair read
		// as contradictory).
		const execName = "wfe-ea-tied-ro-001"
		tied := baseTimestamp.Add(2 * time.Minute)
		events := []reconstruction.ExecutionChainEvent{
			executionStarted(baseTimestamp, execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			emEvent("effectiveness.phase.transitioned", baseTimestamp.Add(time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPhaseAssessing)
			}),
			// The RO event sharing the tied second — inert, keeps its slot.
			roEvent("orchestrator.lifecycle.transitioned", tied, func(p *ogenclient.RemediationOrchestratorAuditPayload) {
				p.ToPhase = ogenclient.NewOptString("Verifying")
			}),
			emEvent("effectiveness.phase.transitioned", tied, func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPhaseCancelled)
				p.PreviousPhase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPreviousPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPreviousPhaseCancelling)
			}),
			emEvent("effectiveness.phase.transitioned", tied, func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPhaseCancelling)
				p.PreviousPhase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPreviousPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPreviousPhaseAssessing)
			}),
		}

		rows := buildRows(events, nil)
		Expect(rows).To(HaveLen(1))
		row := rows[0]

		By("The qualified EA pair reorders into committed order despite the RO member")
		Expect(row.Error.IsSet()).To(BeFalse(),
			"an RO event in the tied window is inert for the EA fold — never a contradiction")
		Expect(string(row.Verification.Value.EaPhase.Value)).To(Equal("Cancelled"),
			"chain linkage orders the EA transitions despite the RO member in the window")
		_, gapped := missingField(row, "phase_gap")
		Expect(gapped).To(BeFalse(), "the reordered EA chain is continuous — no gap marker")

		By("The RO evidence still folds from its slot")
		Expect(row.Verification.Value.RrApplication.Value.OverallPhase.Value).To(Equal("Verifying"))
	})

	It("UT-DS-2833-044 [BR-AUDIT-005, CC7.2, C7-oas_schemas-27495]: a chain whose events carry no created_at marks it missing; a terminal-created chain does not", func() {
		const execName = "wfe-created-at-001"

		By("In-flight chain: no event carried the CR creation timestamp")
		inFlight := []reconstruction.ExecutionChainEvent{
			selectionCompleted(baseTimestamp, execName),
			executionStarted(baseTimestamp.Add(time.Minute), execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
		}
		rows := buildRows(inFlight, nil)
		Expect(rows).To(HaveLen(1))
		mf, ok := missingField(rows[0], "created_at")
		Expect(ok).To(BeTrue(), "an unset created_at must be marked, never silently omitted")
		Expect(mf.Reason).To(ContainSubstring("no workflowexecution event recorded the CR creation timestamp"))

		By("Terminal chain: the recorded CR creation time carries and no marker lands")
		complete := append(append([]reconstruction.ExecutionChainEvent{}, inFlight...),
			workflowCompleted(baseTimestamp.Add(2*time.Minute), execName))
		rows = buildRows(complete, nil)
		_, ok = missingField(rows[0], "created_at")
		Expect(ok).To(BeFalse(), "a recorded created_at carries no marker")
		Expect(rows[0].CreatedAt.Value).To(Equal(wfeCRCreatedAt))
	})

	It("UT-DS-2833-045 [BR-AUDIT-005, AU-3, C7-execution_projection-1923]: EM-bearing chains name the missing FIELD, never claim no EM event was recorded", func() {
		const execName = "wfe-emseen-001"
		events := []reconstruction.ExecutionChainEvent{
			executionStarted(baseTimestamp, execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			// An EM event exists (health assessment) but NO EA phase
			// transition was ever recorded.
			emEvent("effectiveness.health.assessed", baseTimestamp.Add(time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Assessed = ogenclient.NewOptBool(true)
				p.Score = ogenclient.NewOptNilFloat64(0.9)
			}),
		}

		rows := buildRows(events, nil)
		Expect(rows).To(HaveLen(1))
		row := rows[0]

		By("ea_phase names the missing field next to the row's own EM evidence")
		mf, ok := missingField(row, "ea_phase")
		Expect(ok).To(BeTrue())
		Expect(mf.Reason).To(ContainSubstring("effectiveness audit events were recorded but none carries an EA phase transition"))
		Expect(mf.Reason).NotTo(ContainSubstring("no effectiveness audit event recorded"),
			"the generic no-EM reason contradicts the row's own health assessment")

		By("The sibling EM-derived dimensions get field-specific reasons too")
		for _, dim := range []string{"assessment_reason", "assessment_completed_at", "validity_deadline", "hash", "signal"} {
			mf, ok := missingField(row, dim)
			Expect(ok).To(BeTrue())
			Expect(mf.Reason).To(ContainSubstring("effectiveness audit events were recorded but none carries"),
				"dimension %s must name the missing field", dim)
		}

		By("A chain with NO EM events at all keeps the generic no-EM reason (regression guard)")
		noEM := []reconstruction.ExecutionChainEvent{
			executionStarted(baseTimestamp, execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			workflowCompleted(baseTimestamp.Add(time.Minute), execName),
			roEvent("orchestrator.lifecycle.completed", baseTimestamp.Add(2*time.Minute), func(p *ogenclient.RemediationOrchestratorAuditPayload) {
				p.CrdOutcome = ogenclient.NewOptString("Remediated")
			}),
		}
		rows = buildRows(noEM, nil)
		mf, ok = missingField(rows[0], "ea_phase")
		Expect(ok).To(BeTrue())
		Expect(mf.Reason).To(ContainSubstring("no effectiveness audit event recorded"))
	})

	It("UT-DS-2833-046 [BR-AUDIT-005, AU-3, C7-apifrontend-3332]: the recorded workflow action type carries verbatim, first-wins; absent stays marked", func() {
		const execName = "wfe-action-type-001"

		By("A WFE event that recorded action_type carries it onto the row")
		withAction := []reconstruction.ExecutionChainEvent{
			selectionCompleted(baseTimestamp, execName),
			func() reconstruction.ExecutionChainEvent {
				ev := executionStarted(baseTimestamp.Add(time.Minute), execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning)
				ev.WFE.ActionType = ogenclient.NewOptString("ScaleReplicas")
				return ev
			}(),
			workflowCompleted(baseTimestamp.Add(2*time.Minute), execName),
		}
		rows := buildRows(withAction, nil)
		Expect(rows).To(HaveLen(1))
		Expect(rows[0].WorkflowActionType.Value).To(Equal("ScaleReplicas"),
			"the producer records WorkflowRef.ActionType (manager.go:511-512) — it must carry")

		By("No event recorded action_type: the DS row carries the absent-by-design marker (#4913101277)")
		without := []reconstruction.ExecutionChainEvent{
			selectionCompleted(baseTimestamp, execName),
			executionStarted(baseTimestamp.Add(time.Minute), execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			workflowCompleted(baseTimestamp.Add(2*time.Minute), execName),
		}
		rows = buildRows(without, nil)
		Expect(rows[0].WorkflowActionType.IsSet()).To(BeFalse())
		_, absentMarker := missingField(rows[0], "workflow.action_type")
		Expect(absentMarker).To(BeTrue(),
			"direct DS clients receive the same absence marker the Console mapping adds")

		By("A recorded action_type carries no marker; the marker never degrades completeness (absent-by-design)")
		withRows := buildRows(withAction, nil)
		_, recordedMarker := missingField(withRows[0], "workflow.action_type")
		Expect(recordedMarker).To(BeFalse(), "a recorded action type carries no absence marker")
	})

	It("UT-DS-2833-047 [BR-AUDIT-005, AU-3, C7-4913101293]: an ambiguous EA transition's recorded completion time is marked WITHHELD, never absent", func() {
		// The namespace-only ambiguous EA transition carries CompletedAt; its
		// K3 skip withholds the value — the assessment_completed_at marker
		// must say withheld, not that no event carried a timestamp.
		const fleetSharedNamespace = "prod"
		const c7FleetClusterA = "cluster-a"
		execName := "wfe-ea-withheld-completion-001"
		startedAt := func(cluster string, ts time.Time) reconstruction.ExecutionChainEvent {
			return reconstruction.ExecutionChainEvent{
				EventType: "workflowexecution.execution.started", Timestamp: ts,
				Namespace: fleetSharedNamespace, ClusterID: cluster,
				WFE: &ogenclient.WorkflowExecutionAuditPayload{
					ExecutionName: execName, Phase: ogenclient.WorkflowExecutionAuditPayloadPhaseRunning,
				},
			}
		}
		ambiguousWithCompletion := func() reconstruction.ExecutionChainEvent {
			ev := emEvent("effectiveness.phase.transitioned", baseTimestamp.Add(2*time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPhaseCancelled)
				p.CompletedAt = ogenclient.NewOptDateTime(baseTimestamp.Add(3 * time.Minute))
			})
			ev.Namespace = fleetSharedNamespace
			return ev
		}
		events := []reconstruction.ExecutionChainEvent{
			startedAt(c7FleetClusterA, baseTimestamp),
			startedAt("cluster-b", baseTimestamp.Add(time.Minute)),
			ambiguousWithCompletion(),
		}

		rows := buildRows(events, nil)
		Expect(rows).To(HaveLen(2))
		for _, row := range rows {
			mf, ok := missingField(row, "assessment_completed_at")
			Expect(ok).To(BeTrue())
			Expect(mf.Reason).To(ContainSubstring("withheld"),
				"the recorded completion time was READ but provenance-ambiguous — never claimed absent")
			Expect(mf.Reason).NotTo(ContainSubstring("none carries an assessment completion time"))
		}

		By("A later QUALIFIED completion fills the dimension and the withheld marker disappears")
		qualifiedCompletion := emEvent("effectiveness.assessment.completed", baseTimestamp.Add(4*time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
			p.Reason = ogenclient.NewOptString("Full")
			p.CompletedAt = ogenclient.NewOptDateTime(baseTimestamp.Add(4 * time.Minute))
		})
		qualifiedCompletion.ClusterID = c7FleetClusterA
		rows = buildRows(append(append([]reconstruction.ExecutionChainEvent{}, events...), qualifiedCompletion), nil)
		byCluster := map[string]ogenclient.ExecutionHistoryProjection{}
		for _, row := range rows {
			byCluster[row.ClusterID.Value] = row
		}
		Expect(byCluster[c7FleetClusterA].Verification.Value.AssessmentCompletedAt.IsSet()).To(BeTrue(),
			"the qualified completion fills the dimension")
		_, ok := missingField(byCluster[c7FleetClusterA], "assessment_completed_at")
		Expect(ok).To(BeFalse())
	})

	It("UT-DS-2833-049 [BR-AUDIT-005, AU-3, C7-round3-4914389299]: a marker row's action_type is finalized AFTER identity enrichment — recorded value and marker never coexist", func() {
		// An empty-execution-name WFE event (identity evidence) carrying
		// action_type: the marker-row lane must apply identity BEFORE the
		// absent-by-design finalization, or the row carries BOTH the
		// recorded value and the "no audit event carries it" marker.
		identityEvidence := func(withActionType bool) []reconstruction.ExecutionChainEvent {
			payload := ogenclient.WorkflowExecutionAuditPayload{
				WorkflowID:      "restart-deployment",
				WorkflowVersion: "v1.0.0",
				TargetResource:  "prod/Deployment/payment-api",
				Phase:           ogenclient.WorkflowExecutionAuditPayloadPhasePending,
			}
			if withActionType {
				payload.ActionType = ogenclient.NewOptString("ScaleReplicas")
			}
			ev := wfeEvent("workflowexecution.execution.started", baseTimestamp, payload)
			ev.WFE.ExecutionName = ""
			return []reconstruction.ExecutionChainEvent{ev}
		}

		By("Normal marker row: recorded action_type carries and no absence marker lands")
		rows := buildRows(identityEvidence(true), nil)
		Expect(rows).To(HaveLen(1))
		Expect(rows[0].WorkflowActionType.Value).To(Equal("ScaleReplicas"),
			"the empty-name identity event's recorded action type fills the row")
		_, marker := missingField(rows[0], "workflow.action_type")
		Expect(marker).To(BeFalse(), "a recorded action type must not also carry the absence marker")

		By("Contradictory marker row: same finalization ordering after the fail-closed path")
		single := append(append([]reconstruction.ExecutionChainEvent{}, identityEvidence(true)...),
			// An out-of-terminal EA pair (terminal predecessor) fails the
			// marker row closed through failRowClosed.
			emEvent("effectiveness.phase.transitioned", baseTimestamp.Add(time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPhaseAssessing)
				p.PreviousPhase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPreviousPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPreviousPhaseCancelled)
			}))
		rows = buildRows(single, nil)
		Expect(rows).To(HaveLen(1))
		Expect(rows[0].Error.IsSet()).To(BeTrue(), "the out-of-terminal pair fails the row closed")
		Expect(rows[0].WorkflowActionType.Value).To(Equal("ScaleReplicas"),
			"identity enrichment still applies to the contradictory marker row")
		_, marker = missingField(rows[0], "workflow.action_type")
		Expect(marker).To(BeFalse(), "the fail-closed path finalizes the marker after identity too")

		By("No recorded action_type: both paths keep the absence marker")
		rows = buildRows(identityEvidence(false), nil)
		_, marker = missingField(rows[0], "workflow.action_type")
		Expect(marker).To(BeTrue(), "a genuinely absent action type keeps the marker")
	})

	It("UT-DS-2833-048 [BR-AUDIT-005, CC7.2, C7-4913101229/#4913101263]: HasUndecodableWFEEvents reports the query-level identity-loss signal", func() {
		By("A skipped WFE event type reports identity loss")
		Expect(reconstruction.ExecutionChain{Skipped: map[string]int{"workflowexecution.execution.started": 1}}.HasUndecodableWFEEvents()).To(BeTrue())
		Expect(reconstruction.ExecutionChain{Skipped: map[string]int{"workflowexecution.workflow.completed": 2}}.HasUndecodableWFEEvents()).To(BeTrue())

		By("Skipped RO/EM event types do not lose WFE identity")
		Expect(reconstruction.ExecutionChain{Skipped: map[string]int{"orchestrator.lifecycle.completed": 1}}.HasUndecodableWFEEvents()).To(BeFalse())
		Expect(reconstruction.ExecutionChain{Skipped: map[string]int{"effectiveness.health.assessed": 1}}.HasUndecodableWFEEvents()).To(BeFalse())

		By("A clean chain reports no loss")
		Expect(reconstruction.ExecutionChain{}.HasUndecodableWFEEvents()).To(BeFalse())
		Expect(reconstruction.ExecutionChain{Skipped: map[string]int{}}.HasUndecodableWFEEvents()).To(BeFalse())
	})

	It("UT-DS-2833-050 [BR-AUDIT-005, CC7.2, C7-round4-4915496459]: a tied start+terminal pair is ordered by phase-path evidence, never by UUID alone", func() {
		const execName = "wfe-tied-start-fail-001"
		tied := baseTimestamp

		By("A same-second start(Pending)+failure with the failure first in retrieval order still reconstructs")
		startedFirst := []reconstruction.ExecutionChainEvent{
			executionStarted(tied, execName, ogenclient.WorkflowExecutionAuditPayloadPhasePending),
			workflowFailed(tied, execName),
		}
		rows := buildRows(startedFirst, nil)
		Expect(rows).To(HaveLen(1))
		Expect(rows[0].Error.IsSet()).To(BeFalse(),
			"start-first UUID order reconstructs the valid start→failure trajectory")
		Expect(string(rows[0].LatestPhase.Value)).To(Equal("Failed"))

		By("The inversion: the failure lands FIRST in retrieval order — phase-path evidence restores the committed order")
		failedFirst := []reconstruction.ExecutionChainEvent{
			workflowFailed(tied, execName),
			executionStarted(tied, execName, ogenclient.WorkflowExecutionAuditPayloadPhasePending),
		}
		rows = buildRows(failedFirst, nil)
		Expect(rows).To(HaveLen(1))
		Expect(rows[0].Error.IsSet()).To(BeFalse(),
			"Pending reaches Failed in the accepted graph — UUID order alone never fails the trajectory closed")
		Expect(rows[0].PhaseHistory).To(HaveLen(2))
		Expect(string(rows[0].PhaseHistory[0].Phase)).To(Equal("Pending"), "the start event leads")
		Expect(string(rows[0].PhaseHistory[1].Phase)).To(Equal("Failed"), "the terminal follows")

		By("A Running start + same-second completed pair reorders too (Pending→Running→Completed is reachable)")
		completedFirst := []reconstruction.ExecutionChainEvent{
			workflowCompleted(tied, execName),
			executionStarted(tied, execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
		}
		rows = buildRows(completedFirst, nil)
		Expect(rows).To(HaveLen(1))
		Expect(rows[0].Error.IsSet()).To(BeFalse())
		Expect(string(rows[0].PhaseHistory[0].Phase)).To(Equal("Running"))

		By("Genuinely contradictory ties keep the fail-closed discipline: two same-second terminals")
		twoTerminals := []reconstruction.ExecutionChainEvent{
			workflowCompleted(tied, execName),
			workflowFailed(tied, execName),
		}
		rows = buildRows(twoTerminals, nil)
		Expect(rows).To(HaveLen(1))
		Expect(rows[0].Error.IsSet()).To(BeTrue(),
			"two terminals in one second remain a contradiction — no start event carries order evidence")
	})

	It("UT-DS-2833-052 [BR-AUDIT-005, CC7.2, C7-round5-4916197929]: a tied selection+start+terminal window is ordered by the phase-path chain, never by UUID alone", func() {
		const execName = "wfe-tied-sel-start-fail-001"
		tied := baseTimestamp

		By("The three-event inversion: selection, start and failure share the stored second and the failure sorts first")
		failedFirst := []reconstruction.ExecutionChainEvent{
			workflowFailed(tied, execName),
			executionStarted(tied, execName, ogenclient.WorkflowExecutionAuditPayloadPhasePending),
			selectionCompleted(tied, execName),
		}
		rows := buildRows(failedFirst, nil)
		Expect(rows).To(HaveLen(1))
		Expect(rows[0].Error.IsSet()).To(BeFalse(),
			"selection(Pending)→start(Pending)→failed is the only legal chain per the CRD graph — UUID order alone never fails the trajectory closed")
		Expect(rows[0].PhaseHistory).To(HaveLen(2))
		Expect(string(rows[0].PhaseHistory[0].Phase)).To(Equal("Pending"), "the start event leads")
		Expect(string(rows[0].PhaseHistory[1].Phase)).To(Equal("Failed"), "the terminal follows")

		By("A fully shuffled three-way tie still restores the committed chain order")
		shuffled := []reconstruction.ExecutionChainEvent{
			executionStarted(tied, execName, ogenclient.WorkflowExecutionAuditPayloadPhasePending),
			workflowFailed(tied, execName),
			selectionCompleted(tied, execName),
		}
		rows = buildRows(shuffled, nil)
		Expect(rows).To(HaveLen(1))
		Expect(rows[0].Error.IsSet()).To(BeFalse(),
			"every permutation of the chain-orderable three-way tie reconstructs")
		Expect(string(rows[0].PhaseHistory[0].Phase)).To(Equal("Pending"))
		Expect(string(rows[0].PhaseHistory[1].Phase)).To(Equal("Failed"))

		By("A chain-orderable selection+start+completed window reorders too (Pending→Running→Completed is reachable)")
		completedShuffled := []reconstruction.ExecutionChainEvent{
			workflowCompleted(tied, execName),
			selectionCompleted(tied, execName),
			executionStarted(tied, execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
		}
		rows = buildRows(completedShuffled, nil)
		Expect(rows).To(HaveLen(1))
		Expect(rows[0].Error.IsSet()).To(BeFalse())
		Expect(string(rows[0].PhaseHistory[0].Phase)).To(Equal("Running"))
		Expect(string(rows[0].PhaseHistory[1].Phase)).To(Equal("Completed"))

		By("Genuinely contradictory three-way ties keep the fail-closed discipline: a start phase the terminal cannot follow")
		contradictory := []reconstruction.ExecutionChainEvent{
			workflowFailed(tied, execName),
			executionStarted(tied, execName, ogenclient.WorkflowExecutionAuditPayloadPhaseCompleted),
			selectionCompleted(tied, execName),
		}
		rows = buildRows(contradictory, nil)
		Expect(rows).To(HaveLen(1))
		Expect(rows[0].Error.IsSet()).To(BeTrue(),
			"a start recording a terminal phase the failure cannot follow is a genuine contradiction — no chain order exists, and the fail-closed discipline stands")
	})

	It("UT-DS-2833-055 [BR-AUDIT-005, CC7.2, C7-round5-4916597837]: a terminal event with a non-terminal phase is never chain evidence — the tie stays fail-closed", func() {
		const execName = "wfe-tied-malformed-terminal-001"
		tied := baseTimestamp

		malformedFailed := func() reconstruction.ExecutionChainEvent {
			// A workflow.failed row carrying phase Running: enum-valid
			// (Running is in the vocabulary) but a shape no producer path
			// commits — workflow.failed records Failed
			// (pkg/workflowexecution/audit/manager.go:553). Its phase must
			// not order a tie.
			return wfeEvent("workflowexecution.workflow.failed", tied, ogenclient.WorkflowExecutionAuditPayload{
				ExecutionName: execName,
				Phase:         ogenclient.WorkflowExecutionAuditPayloadPhaseRunning,
			})
		}

		By("Three-event tie: the malformed failure sorting first stays a contradiction, never reordered to publish latest_phase=Running")
		failedFirst := []reconstruction.ExecutionChainEvent{
			malformedFailed(),
			executionStarted(tied, execName, ogenclient.WorkflowExecutionAuditPayloadPhasePending),
			selectionCompleted(tied, execName),
		}
		rows := buildRows(failedFirst, nil)
		Expect(rows).To(HaveLen(1))
		Expect(rows[0].Error.IsSet()).To(BeTrue(),
			"the malformed terminal's phase is not chain evidence — the retrieval order stands and the start-after-terminal contradiction fails the row closed")

		By("Two-event tie: the same gate holds for the round-4 pair shape")
		pair := []reconstruction.ExecutionChainEvent{
			malformedFailed(),
			executionStarted(tied, execName, ogenclient.WorkflowExecutionAuditPayloadPhasePending),
		}
		rows = buildRows(pair, nil)
		Expect(rows).To(HaveLen(1))
		Expect(rows[0].Error.IsSet()).To(BeTrue(),
			"Pending→Running reorder on a workflow.failed event would publish the malformed phase as latest — gated")
	})

	It("UT-DS-2833-057 [BR-AUDIT-005, CC7.2, C7-round6-4916597837]: a terminal event with a non-terminal phase fails the FOLD path closed in both retrieval orders, for both terminal types", func() {
		const execName = "wfe-fold-malformed-terminal-001"
		tied := baseTimestamp
		later := baseTimestamp.Add(time.Minute)

		malformedFailed := func(ts time.Time) reconstruction.ExecutionChainEvent {
			// workflow.failed carrying phase Running: enum-valid but a
			// shape no producer path commits (manager.go:553 records
			// Failed). Reorder-path sibling: UT-DS-2833-055.
			return wfeEvent("workflowexecution.workflow.failed", ts, ogenclient.WorkflowExecutionAuditPayload{
				ExecutionName: execName,
				Phase:         ogenclient.WorkflowExecutionAuditPayloadPhaseRunning,
			})
		}
		malformedCompleted := func(ts time.Time) reconstruction.ExecutionChainEvent {
			// workflow.completed carrying phase Running: the completed
			// twin (manager.go:710 records Completed).
			return wfeEvent("workflowexecution.workflow.completed", ts, ogenclient.WorkflowExecutionAuditPayload{
				ExecutionName: execName,
				Phase:         ogenclient.WorkflowExecutionAuditPayloadPhaseRunning,
			})
		}
		started := func(ts time.Time) reconstruction.ExecutionChainEvent {
			return executionStarted(ts, execName, ogenclient.WorkflowExecutionAuditPayloadPhasePending)
		}

		assertFailClosed := func(rows []ogenclient.ExecutionHistoryProjection, because string) {
			ExpectWithOffset(1, rows).To(HaveLen(1))
			ExpectWithOffset(1, rows[0].Error.IsSet()).To(BeTrue(), because)
			ExpectWithOffset(1, rows[0].Error.Value.Code).To(Equal(
				ogenclient.ExecutionHistoryRowErrorCodeContradictoryEvents))
			ExpectWithOffset(1, rows[0].LatestPhase.IsSet()).To(BeFalse(),
				"a malformed terminal phase is never published as latest_phase")
		}

		By("Failed, start-first: a Pending start followed by workflow.failed(Running) — the fold must not publish latest_phase=Running")
		assertFailClosed(buildRows([]reconstruction.ExecutionChainEvent{started(later.Add(time.Second)), malformedFailed(later.Add(2 * time.Second))}, nil),
			"the fold path must validate the terminal event's phase against its type — the malformed phase is not trajectory evidence")

		By("Failed, terminal-first retrieval: the same shape fails closed whichever order retrieval returns")
		assertFailClosed(buildRows([]reconstruction.ExecutionChainEvent{malformedFailed(later.Add(2 * time.Second)), started(later.Add(time.Second))}, nil),
			"timestamp order makes the malformed failure terminal in the fold — the same type/phase gate applies")

		By("Completed, start-first: the completed twin of the same gate")
		assertFailClosed(buildRows([]reconstruction.ExecutionChainEvent{started(later.Add(time.Second)), malformedCompleted(later.Add(2 * time.Second))}, nil),
			"workflow.completed(Running) is equally malformed — the fold path validates both terminal types")

		By("Completed, terminal-first retrieval")
		assertFailClosed(buildRows([]reconstruction.ExecutionChainEvent{malformedCompleted(later.Add(2 * time.Second)), started(later.Add(time.Second))}, nil),
			"the completed twin fails closed in both retrieval orders")

		By("Tied start-first order reaches the same gate: the reorder path leaves a start-first tie untouched, the fold must still catch the malformed terminal")
		assertFailClosed(buildRows([]reconstruction.ExecutionChainEvent{started(tied), malformedFailed(tied)}, nil),
			"start-first tie + malformed terminal must fail closed — UT-DS-2833-055 covers only the failure-first tie")
		assertFailClosed(buildRows([]reconstruction.ExecutionChainEvent{started(tied), malformedCompleted(tied)}, nil),
			"the completed twin of the tied start-first shape")

		By("Well-formed terminals still fold: the gate must not over-close the real producer shapes")
		rows := buildRows([]reconstruction.ExecutionChainEvent{
			executionStarted(later, execName, ogenclient.WorkflowExecutionAuditPayloadPhasePending),
			workflowFailed(later.Add(time.Minute), execName),
		}, nil)
		Expect(rows).To(HaveLen(1))
		Expect(rows[0].Error.IsSet()).To(BeFalse(),
			"a workflow.failed carrying Failed is the real producer shape — never a contradiction")
		Expect(string(rows[0].LatestPhase.Value)).To(Equal("Failed"))
	})

	It("UT-DS-2833-058 [BR-AUDIT-005, AU-3, C7-round6-4917499667]: an accepted completion event always counts as a provenance contribution — the unattributable empty completion is disclosed", func() {
		// The completion event itself is completion evidence
		// (completionEventSeen, round 5 #4916597854) even when no optional
		// field was recorded. An ambiguous namespace-only EMPTY completion
		// folds into every matching group and produces phase_gap on both
		// rows — the verification_provenance marker must disclose the
		// unattributable contribution too, or the gap's cause is hidden.
		const fleetSharedNamespace = "prod"
		execName := "wfe-ambiguous-empty-completion-001"
		clusterA, clusterB := "fleet-cluster-a", "fleet-cluster-b"
		startedAt := func(cluster string, ts time.Time) reconstruction.ExecutionChainEvent {
			return reconstruction.ExecutionChainEvent{
				EventType: "workflowexecution.execution.started", Timestamp: ts,
				Namespace: fleetSharedNamespace, ClusterID: cluster,
				WFE: &ogenclient.WorkflowExecutionAuditPayload{
					ExecutionName: execName, Phase: ogenclient.WorkflowExecutionAuditPayloadPhaseRunning,
				},
			}
		}
		emptyCompletion := emEvent("effectiveness.assessment.completed", baseTimestamp.Add(2*time.Minute), nil)

		By("Two-group chain: the namespace-only empty completion taints BOTH rows it folds into")
		rows := buildRows([]reconstruction.ExecutionChainEvent{
			startedAt(clusterA, baseTimestamp),
			startedAt(clusterB, baseTimestamp.Add(time.Minute)),
			emptyCompletion,
		}, nil)
		Expect(rows).To(HaveLen(2))
		for _, row := range rows {
			_, gap := missingField(row, "phase_gap")
			Expect(gap).To(BeTrue(),
				"row %s: the accepted completion event is completion evidence without a terminal EA transition — the staleness gap discloses", row.ClusterID.Value)
			mf, ok := missingField(row, "verification_provenance")
			Expect(ok).To(BeTrue(),
				"row %s: the ambiguous empty completion still CONTRIBUTED (completionEventSeen) — the unattributable contribution must be disclosed", row.ClusterID.Value)
			Expect(mf.Reason).To(ContainSubstring("provenance"))
		}

		By("Single-group chain: the same namespace-only completion is unambiguous — gap yes, provenance marker no")
		singleRows := buildRows([]reconstruction.ExecutionChainEvent{
			startedAt(clusterA, baseTimestamp),
			emptyCompletion,
		}, nil)
		Expect(singleRows).To(HaveLen(1))
		_, marked := missingField(singleRows[0], "verification_provenance")
		Expect(marked).To(BeFalse(),
			"single-group: only one execution exists, the namespace-only completion is not ambiguous")

		By("A QUALIFIED completion on the two-group chain stays unchanged: value published, no provenance marker")
		qualified := emEvent("effectiveness.assessment.completed", baseTimestamp.Add(3*time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
			p.Reason = ogenclient.NewOptString("Full")
			p.CompletedAt = ogenclient.NewOptDateTime(baseTimestamp.Add(3 * time.Minute))
		})
		qualified.ClusterID = clusterA
		rows = buildRows([]reconstruction.ExecutionChainEvent{
			startedAt(clusterA, baseTimestamp),
			startedAt(clusterB, baseTimestamp.Add(time.Minute)),
			qualified,
		}, nil)
		Expect(rows).To(HaveLen(2))
		byCluster := map[string]ogenclient.ExecutionHistoryProjection{}
		for _, row := range rows {
			byCluster[row.ClusterID.Value] = row
		}
		Expect(byCluster[clusterA].Verification.Value.AssessmentReason.Value).To(Equal("Full"),
			"the qualified completion publishes its values unchanged")
		_, marked = missingField(byCluster[clusterA], "verification_provenance")
		Expect(marked).To(BeFalse(), "a qualified completion is never ambiguous")
	})

	It("UT-DS-2833-051 [BR-AUDIT-005, AU-3, C7-round4-4915496481]: completion evidence without a terminal EA phase discloses the staleness", func() {
		const execName = "wfe-ea-stale-phase-001"
		chain := []reconstruction.ExecutionChainEvent{
			executionStarted(baseTimestamp, execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			// The EM producer's log-only convention: the terminal transition
			// audit FAILED, so the last recorded transition is Assessing; the
			// completion commit still writes assessment.completed.
			emEvent("effectiveness.phase.transitioned", baseTimestamp.Add(time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPhaseAssessing)
				p.PreviousPhase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPreviousPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPreviousPhaseStabilizing)
			}),
			emEvent("effectiveness.assessment.completed", baseTimestamp.Add(2*time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Reason = ogenclient.NewOptString("Full")
				p.CompletedAt = ogenclient.NewOptDateTime(baseTimestamp.Add(2 * time.Minute))
			}),
		}

		rows := buildRows(chain, nil)
		Expect(rows).To(HaveLen(1))
		row := rows[0]

		By("The recorded completion fields survive and the recorded phase is NOT synthesized away")
		Expect(row.Verification.Value.AssessmentReason.Value).To(Equal("Full"))
		Expect(row.Verification.Value.AssessmentCompletedAt.IsSet()).To(BeTrue())
		Expect(string(row.Verification.Value.EaPhase.Value)).To(Equal("Assessing"),
			"the last RECORDED transition phase publishes verbatim — Completed is never synthesized")

		By("The staleness is disclosed with the phase_gap vocabulary and forces partial")
		mf, ok := missingField(row, "phase_gap")
		Expect(ok).To(BeTrue(), "completion without terminal transition evidence must be disclosed")
		Expect(mf.Reason).To(ContainSubstring("no terminal EA phase transition evidence was read"))
		Expect(row.Completeness).To(Equal(ogenclient.ExecutionHistoryProjectionCompletenessPartial))

		By("A terminal transition that the trail DOES record carries no staleness marker")
		terminalRecorded := append(append([]reconstruction.ExecutionChainEvent{}, chain[:2]...),
			emEvent("effectiveness.phase.transitioned", baseTimestamp.Add(2*time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPhaseCompleted)
				p.PreviousPhase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPreviousPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPreviousPhaseAssessing)
			}),
			chain[2])
		rows = buildRows(terminalRecorded, nil)
		for _, gap := range rows[0].MissingFields {
			Expect(gap.Reason).NotTo(ContainSubstring("no terminal EA phase transition evidence was read"),
				"a recorded terminal transition leaves no staleness marker")
		}
	})

	It("UT-DS-2833-056 [BR-AUDIT-005, AU-3, C7-round5-4916597854]: completion EVIDENCE without a recorded timestamp still discloses the stale EA phase", func() {
		const execName = "wfe-ea-stale-no-time-001"
		// The EM producer's log-only transition failure leaves the last
		// recorded phase Assessing; the completion commit writes
		// assessment.completed with Reason but — per the finding — the
		// optional CompletedAt may be absent. The EVENT is the completion
		// evidence; the timestamp's absence must not suppress the
		// staleness marker.
		chain := []reconstruction.ExecutionChainEvent{
			executionStarted(baseTimestamp, execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			emEvent("effectiveness.phase.transitioned", baseTimestamp.Add(time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Phase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPhaseAssessing)
				p.PreviousPhase = ogenclient.NewOptEffectivenessAssessmentAuditPayloadPreviousPhase(
					ogenclient.EffectivenessAssessmentAuditPayloadPreviousPhaseStabilizing)
			}),
			emEvent("effectiveness.assessment.completed", baseTimestamp.Add(2*time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Reason = ogenclient.NewOptString("Full")
				// CompletedAt deliberately NOT set.
			}),
		}

		rows := buildRows(chain, nil)
		Expect(rows).To(HaveLen(1))
		row := rows[0]

		By("The recorded reason publishes verbatim next to the recorded phase, and the timestamp stays absent")
		Expect(row.Verification.Value.AssessmentReason.Value).To(Equal("Full"))
		Expect(row.Verification.Value.AssessmentCompletedAt.IsSet()).To(BeFalse(),
			"an unrecorded completion time stays absent — never synthesized")
		Expect(string(row.Verification.Value.EaPhase.Value)).To(Equal("Assessing"))

		By("The stale phase is disclosed with the phase_gap vocabulary and forces partial")
		mf, ok := missingField(row, "phase_gap")
		Expect(ok).To(BeTrue(),
			"a completion event without a timestamp is still completion evidence — the stale Assessing phase must be disclosed")
		Expect(mf.Reason).To(ContainSubstring("no terminal EA phase transition evidence was read"))
		Expect(row.Completeness).To(Equal(ogenclient.ExecutionHistoryProjectionCompletenessPartial))
	})

	It("UT-RECON-2842-001 [BR-AUDIT-005, CC7.2]: a complete chain attaches the row-qualified DD-017 v2.1 weighted score — never a correlation aggregate", func() {
		const execName = "wfe-2842-score-001"
		rows := buildRows(fullChainEvents(execName), nil)
		Expect(rows).To(HaveLen(1))
		row := rows[0]

		By("The score derives from the row's own component evidence with the DD-017 v2.1 weights")
		Expect(row.Verification.IsSet()).To(BeTrue())
		eff := row.Verification.Value.Effectiveness
		Expect(eff.IsSet()).To(BeTrue(), "a chain whose component evidence was recorded and attributable carries the score")
		// (0.9*0.40 + 0.8*0.35 + 0.7*0.25) / (0.40+0.35+0.25) = 0.815
		Expect(eff.Value.Score.Value).To(BeNumerically("~", 0.815, 1e-9))
		Expect(eff.Value.AssessmentStatus).To(Equal("Full"), "the recorded completion reason carries verbatim as the status")
		Expect(eff.Value.ComputedAt).To(Equal(observedAt), "computed_at is the reconstruction time (read-time derivation)")

		By("No effectiveness missing_fields marker coexists with the attached score")
		_, marked := missingField(row, "effectiveness")
		Expect(marked).To(BeFalse())
		Expect(row.Completeness).To(Equal(ogenclient.ExecutionHistoryProjectionCompletenessComplete),
			"the score dimension does not degrade a complete row")
	})

	It("UT-RECON-2842-002 [BR-AUDIT-005, DD-017-v2.1]: partial component evidence redistributes weight; no reason and no score derives in_progress/no_data", func() {
		const execName = "wfe-2842-score-002"
		chain := []reconstruction.ExecutionChainEvent{
			executionStarted(baseTimestamp, execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			workflowCompleted(baseTimestamp.Add(5*time.Minute), execName),
			emEvent("effectiveness.health.assessed", baseTimestamp.Add(6*time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Assessed = ogenclient.NewOptBool(true)
				p.Score = ogenclient.NewOptNilFloat64(0.9)
			}),
		}
		rows := buildRows(chain, nil)
		Expect(rows).To(HaveLen(1))
		eff := rows[0].Verification.Value.Effectiveness
		Expect(eff.IsSet()).To(BeTrue())
		// Weight redistribution: health alone carries the full weight.
		Expect(eff.Value.Score.Value).To(BeNumerically("~", 0.9, 1e-9))
		Expect(eff.Value.AssessmentStatus).To(Equal("in_progress"),
			"component events exist but no assessment completion was recorded")

		By("A component event with no recorded score contributes no weight — no_data score stays null")
		chainNoScore := []reconstruction.ExecutionChainEvent{
			executionStarted(baseTimestamp, execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			workflowCompleted(baseTimestamp.Add(5*time.Minute), execName),
			emEvent("effectiveness.health.assessed", baseTimestamp.Add(6*time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Assessed = ogenclient.NewOptBool(false)
			}),
		}
		rows = buildRows(chainNoScore, nil)
		eff = rows[0].Verification.Value.Effectiveness
		Expect(eff.IsSet()).To(BeTrue())
		Expect(eff.Value.Score.Set).To(BeFalse(), "no scored component -> explicit null score, never a fabricated zero")
		Expect(eff.Value.AssessmentStatus).To(Equal("no_data"))
	})

	It("UT-RECON-2842-003 [BR-AUDIT-005, DD-EM-002-v1.1]: SpecDrift short-circuits the score to a RECORDED 0.0 and is terminal over later reasons", func() {
		const execName = "wfe-2842-score-003"
		chain := []reconstruction.ExecutionChainEvent{
			executionStarted(baseTimestamp, execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			workflowCompleted(baseTimestamp.Add(5*time.Minute), execName),
			emEvent("effectiveness.health.assessed", baseTimestamp.Add(6*time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Assessed = ogenclient.NewOptBool(true)
				p.Score = ogenclient.NewOptNilFloat64(0.9)
			}),
			emEvent("effectiveness.assessment.completed", baseTimestamp.Add(7*time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Reason = ogenclient.NewOptString("SpecDrift")
			}),
			// DD-EM-002 v1.1: SpecDrift is terminal and takes priority — a
			// later EA re-assessment completing "Full" must not overwrite it
			// (the live route's applyAssessmentCompletedEvent discipline).
			emEvent("effectiveness.assessment.completed", baseTimestamp.Add(8*time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Reason = ogenclient.NewOptString("Full")
			}),
		}
		rows := buildRows(chain, nil)
		Expect(rows).To(HaveLen(1))
		row := rows[0]
		eff := row.Verification.Value.Effectiveness
		Expect(eff.IsSet()).To(BeTrue())
		Expect(eff.Value.AssessmentStatus).To(Equal("SpecDrift"))
		Expect(eff.Value.Score.Value).To(BeNumerically("~", 0.0, 1e-9),
			"spec drift is attribution-invalid data: a recorded 0.0, never the component-weighted score and never null")
	})

	It("UT-RECON-2842-004 [BR-AUDIT-005, AU-3]: a chain with no EM evidence marks the score missing with the certain/uncertain reason pair", func() {
		const execName = "wfe-2842-score-004"
		chain := []reconstruction.ExecutionChainEvent{
			executionStarted(baseTimestamp, execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			workflowCompleted(baseTimestamp.Add(5*time.Minute), execName),
		}
		rows := buildRows(chain, nil)
		Expect(rows).To(HaveLen(1))
		mf, ok := missingField(rows[0], "effectiveness")
		Expect(ok).To(BeTrue())
		Expect(mf.Reason).To(Equal("no effectiveness audit event recorded"))
		Expect(rows[0].Completeness).To(Equal(ogenclient.ExecutionHistoryProjectionCompletenessPartial))

		By("A truncated retrieval weakens the claim to no-decodable-read (AU-3, #2833 R2 Finding 2)")
		truncatedChain := reconstruction.ExecutionChain{Events: chain, Truncated: true}
		rows = reconstruction.BuildExecutionHistoryRows("rr-test-123", truncatedChain, observedAt)
		mf, ok = missingField(rows[0], "effectiveness")
		Expect(ok).To(BeTrue())
		Expect(mf.Reason).To(Equal("no decodable effectiveness audit event read for this window/page"))
	})

	It("UT-RECON-2842-005 [BR-AUDIT-005, AU-3, review-2842-(b)+CodeRabbit-F1]: unqualified component evidence withholds the score whenever identity uniqueness is unproven", func() {
		// Two groups (fleet chain) + one fully-unqualified legacy EM
		// component event (cluster_id AND namespace empty — real producer
		// shape when ea.Spec.ClusterID == "" and no namespace): the wildcard
		// matches BOTH groups, so neither row's score can be proven free of
		// the other execution's evidence — WITHHELD with an explicit reason.
		const execName = "wfe-2842-score-005"
		mk := func(cluster string) []reconstruction.ExecutionChainEvent {
			return []reconstruction.ExecutionChainEvent{
				{
					EventType: "workflowexecution.execution.started", Timestamp: baseTimestamp,
					Namespace: "prod", ClusterID: cluster,
					WFE: &ogenclient.WorkflowExecutionAuditPayload{ExecutionName: execName, Phase: ogenclient.WorkflowExecutionAuditPayloadPhaseRunning},
				},
				{
					EventType: "workflowexecution.workflow.completed", Timestamp: baseTimestamp.Add(5 * time.Minute),
					Namespace: "prod", ClusterID: cluster,
					WFE: &ogenclient.WorkflowExecutionAuditPayload{ExecutionName: execName, Phase: ogenclient.WorkflowExecutionAuditPayloadPhaseCompleted},
				},
			}
		}
		legacyHealth := reconstruction.ExecutionChainEvent{
			EventType: "effectiveness.health.assessed", Timestamp: baseTimestamp.Add(6 * time.Minute),
			// No cluster, no namespace: the legacy unqualified wildcard.
			EM: &ogenclient.EffectivenessAssessmentAuditPayload{
				Assessed: ogenclient.NewOptBool(true),
				Score:    ogenclient.NewOptNilFloat64(0.9),
			},
		}
		var chain []reconstruction.ExecutionChainEvent
		chain = append(chain, mk("cluster-a")...)
		chain = append(chain, mk("cluster-b")...)
		chain = append(chain, legacyHealth)

		rows := buildRows(chain, nil)
		Expect(rows).To(HaveLen(2), "two clusters x same name = two rows")
		for _, row := range rows {
			Expect(row.Verification.Value.Effectiveness.IsSet()).To(BeFalse(),
				"a multi-group chain's tainted evidence must not publish a per-row score")
			mf, ok := missingField(row, "effectiveness")
			Expect(ok).To(BeTrue())
			Expect(mf.Reason).To(ContainSubstring("withheld"),
				"the marker says WITHHELD, never that no event was recorded (AU-3)")
			Expect(mf.Reason).To(ContainSubstring("legacy"))
			_, provenance := missingField(row, "verification_provenance")
			Expect(provenance).To(BeTrue(), "the taint rides the row alongside the existing provenance marker")
		}

		By("Single-group chain with PROVEN identity: the unqualified event attributes to the one execution by exhaustion — score published")
		single := append(append([]reconstruction.ExecutionChainEvent{}, mk("cluster-a")...), legacyHealth)
		rows = buildRows(single, nil)
		Expect(rows).To(HaveLen(1))
		Expect(rows[0].Verification.Value.Effectiveness.IsSet()).To(BeTrue(),
			"identity by exhaustion holds ONLY when every WFE event was read: one fully-read group means the wildcard event can only be this execution's evidence")
		Expect(rows[0].Verification.Value.Effectiveness.Value.Score.Value).To(BeNumerically("~", 0.9, 1e-9))

		By("CodeRabbit F1 case (a): single-group chain + a SKIPPED WFE event — the unread identity defeats exhaustion, score withheld")
		rows = buildRows(single, map[string]int{"workflowexecution.execution.started": 1})
		Expect(rows).To(HaveLen(1))
		Expect(rows[0].Verification.Value.Effectiveness.IsSet()).To(BeFalse(),
			"a skipped WFE event may carry another same-name execution's identity")
		mf, ok := missingField(rows[0], "effectiveness")
		Expect(ok).To(BeTrue())
		Expect(mf.Reason).To(ContainSubstring("cannot be uniquely confirmed"))

		By("CodeRabbit F1 case (b): single-group chain + a TRUNCATED retrieval — older identity evidence may be unread, score withheld")
		rows = buildRowsChain(reconstruction.ExecutionChain{Events: single, Truncated: true})
		Expect(rows).To(HaveLen(1))
		Expect(rows[0].Verification.Value.Effectiveness.IsSet()).To(BeFalse())
		mf, ok = missingField(rows[0], "effectiveness")
		Expect(ok).To(BeTrue())
		Expect(mf.Reason).To(ContainSubstring("cannot be uniquely confirmed"))

		By("CodeRabbit F1 marker-row case: zero decodable WFE identity + legacy evidence + skipped WFE event — score withheld on the marker row too")
		markerChain := []reconstruction.ExecutionChainEvent{legacyHealth}
		rows = buildRows(markerChain, map[string]int{"workflowexecution.execution.started": 1})
		Expect(rows).To(HaveLen(1), "no decodable WFE events: one honest marker row")
		Expect(rows[0].Verification.Value.Effectiveness.IsSet()).To(BeFalse(),
			"no execution identity at all + unread WFE evidence: the score has no attributable owner")
		mf, ok = missingField(rows[0], "effectiveness")
		Expect(ok).To(BeTrue())
		Expect(mf.Reason).To(ContainSubstring("cannot be uniquely confirmed"))

		By("CodeRabbit N1 case (d): a DECODED unnamed WFE sibling — invisible to groups and skips — also defeats exhaustion, score withheld")
		unnamedSibling := reconstruction.ExecutionChainEvent{
			EventType: "workflowexecution.execution.started", Timestamp: baseTimestamp.Add(3 * time.Minute),
			Namespace: "prod", ClusterID: "cluster-b",
			WFE: &ogenclient.WorkflowExecutionAuditPayload{ExecutionName: "", Phase: ogenclient.WorkflowExecutionAuditPayloadPhaseRunning},
		}
		withUnnamed := append(append([]reconstruction.ExecutionChainEvent{}, single...), unnamedSibling)
		rows = buildRows(withUnnamed, nil)
		Expect(rows).To(HaveLen(1), "the unnamed sibling forms no group — the named execution still projects")
		Expect(rows[0].Verification.Value.Effectiveness.IsSet()).To(BeFalse(),
			"the decoded-unnamed sibling may be another execution owning the wildcard observation (CodeRabbit N1)")
		mf, ok = missingField(rows[0], "effectiveness")
		Expect(ok).To(BeTrue())
		Expect(mf.Reason).To(ContainSubstring("cannot be uniquely confirmed"))

		By("CodeRabbit N1 marker-row pin: a chain of ONLY unnamed WFE events + legacy evidence — score withheld (previously published)")
		allUnnamed := []reconstruction.ExecutionChainEvent{unnamedSibling, legacyHealth}
		rows = buildRows(allUnnamed, nil)
		Expect(rows).To(HaveLen(1), "no named WFE events: one honest marker row")
		Expect(rows[0].Verification.Value.Effectiveness.IsSet()).To(BeFalse(),
			"every identity signal is unnamed — the wildcard observation has no attributable owner")
		mf, ok = missingField(rows[0], "effectiveness")
		Expect(ok).To(BeTrue())
		Expect(mf.Reason).To(ContainSubstring("cannot be uniquely confirmed"))

		By("CodeRabbit r3 case (e): NAMESPACE-ONLY health evidence + unnamed sibling — the partial wildcard withholds too")
		// The empty cluster axis wildcards in matches(), so the observation
		// may belong to the unnamed cluster-b sibling.
		const nsProd = "prod"
		nsOnlyHealth := reconstruction.ExecutionChainEvent{
			EventType: "effectiveness.health.assessed", Timestamp: baseTimestamp.Add(7 * time.Minute),
			// Real producer shape (manager.go:526-530): cluster_id is
			// recorded only when ea.Spec.ClusterID != "" — namespace-only
			// provenance is routine.
			Namespace: nsProd,
			EM: &ogenclient.EffectivenessAssessmentAuditPayload{
				Assessed: ogenclient.NewOptBool(true),
				Score:    ogenclient.NewOptNilFloat64(0.9),
			},
		}
		withNsOnly := append(append([]reconstruction.ExecutionChainEvent{}, mk("cluster-a")...), unnamedSibling, nsOnlyHealth)
		rows = buildRows(withNsOnly, nil)
		Expect(rows).To(HaveLen(1), "the unnamed sibling forms no group — the named execution still projects")
		Expect(rows[0].Verification.Value.Effectiveness.IsSet()).To(BeFalse(),
			"a partially-qualified score-relevant contribution under identity uncertainty has no provable owner (CodeRabbit r3)")
		mf, ok = missingField(rows[0], "effectiveness")
		Expect(ok).To(BeTrue())
		Expect(mf.Reason).To(ContainSubstring("without complete cluster/namespace provenance"))

		By("Control: FULLY-QUALIFIED health evidence + unnamed sibling still publishes (exact-provenance attribution)")
		qualifiedHealth := reconstruction.ExecutionChainEvent{
			EventType: "effectiveness.health.assessed", Timestamp: baseTimestamp.Add(8 * time.Minute),
			Namespace: nsProd, ClusterID: "cluster-a",
			EM: &ogenclient.EffectivenessAssessmentAuditPayload{
				Assessed: ogenclient.NewOptBool(true),
				Score:    ogenclient.NewOptNilFloat64(0.7),
			},
		}
		withQualified := append(append([]reconstruction.ExecutionChainEvent{}, mk("cluster-a")...), unnamedSibling, qualifiedHealth)
		rows = buildRows(withQualified, nil)
		Expect(rows).To(HaveLen(1))
		Expect(rows[0].Verification.Value.Effectiveness.IsSet()).To(BeTrue(),
			"complete provenance attributes exactly — the unnamed sibling cannot own this observation")
		Expect(rows[0].Verification.Value.Effectiveness.Value.Score.Value).To(BeNumerically("~", 0.7, 1e-9))

		By("CodeRabbit r4 windowed-control pin: fully-qualified evidence + WindowIncomplete still PUBLISHES (uncertainty alone never withholds)")
		windowQualified := append(append([]reconstruction.ExecutionChainEvent{}, mk("cluster-a")...), qualifiedHealth)
		rows = buildRowsChain(reconstruction.ExecutionChain{Events: windowQualified, WindowIncomplete: true})
		Expect(rows).To(HaveLen(1))
		Expect(rows[0].Verification.Value.Effectiveness.IsSet()).To(BeTrue(),
			"complete provenance attributes exactly even when the window excluded a sibling (CodeRabbit r4 fix prompt)")
		Expect(rows[0].Verification.Value.Effectiveness.Value.Score.Value).To(BeNumerically("~", 0.7, 1e-9))

		By("CodeRabbit r4 case: WINDOW-EXCLUDED identity evidence — an out-of-window WFE sibling defeats exhaustion the same way")
		windowIncompleteChain := append(append([]reconstruction.ExecutionChainEvent{}, mk("cluster-a")...), nsOnlyHealth)
		rows = buildRowsChain(reconstruction.ExecutionChain{Events: windowIncompleteChain, WindowIncomplete: true})
		Expect(rows).To(HaveLen(1))
		Expect(rows[0].Verification.Value.Effectiveness.IsSet()).To(BeFalse(),
			"the window hid a sibling execution's identity — the partial observation has no provable owner")
		mf, ok = missingField(rows[0], "effectiveness")
		Expect(ok).To(BeTrue())
		Expect(mf.Reason).To(ContainSubstring("cannot be uniquely confirmed"))

		By("CodeRabbit r3 multi-group pin: a partial contribution matching ONE group of a multi-group chain withholds under identity uncertainty")
		// Groups (cluster-a/prod) and (cluster-b/dev); a namespace-only
		// "prod" event matches only A (not ambiguous), and an unnamed WFE
		// sibling leaves identity unproven — the score withholds.
		var mgChain []reconstruction.ExecutionChainEvent
		mgChain = append(mgChain, mk("cluster-a")...)
		mgDev := []reconstruction.ExecutionChainEvent{
			{
				EventType: "workflowexecution.execution.started", Timestamp: baseTimestamp,
				Namespace: "dev", ClusterID: "cluster-b",
				WFE: &ogenclient.WorkflowExecutionAuditPayload{ExecutionName: execName, Phase: ogenclient.WorkflowExecutionAuditPayloadPhaseRunning},
			},
			{
				EventType: "workflowexecution.workflow.completed", Timestamp: baseTimestamp.Add(5 * time.Minute),
				Namespace: "dev", ClusterID: "cluster-b",
				WFE: &ogenclient.WorkflowExecutionAuditPayload{ExecutionName: execName, Phase: ogenclient.WorkflowExecutionAuditPayloadPhaseCompleted},
			},
		}
		mgChain = append(mgChain, mgDev...)
		mgChain = append(mgChain, unnamedSibling, nsOnlyHealth)
		rows = buildRows(mgChain, nil)
		Expect(rows).To(HaveLen(2))
		for _, row := range rows {
			Expect(row.Verification.Value.Effectiveness.IsSet()).To(BeFalse(),
				"no row may publish: the partial contribution's owner is unprovable, and the sibling row has no EM evidence at all")
			mf, ok = missingField(row, "effectiveness")
			Expect(ok).To(BeTrue())
			if row.Namespace.Value == nsProd {
				// The ns-only observation associated to this group: its
				// owner is unprovable under identity uncertainty.
				Expect(mf.Reason).To(ContainSubstring("cannot be uniquely confirmed"))
			} else {
				// The dev group matched no EM event: an honest absence.
				Expect(mf.Reason).To(ContainSubstring("no effectiveness audit event recorded"))
			}
		}
	})

	It("UT-RECON-2842-006 [BR-AUDIT-005, CC7.2, AC-4]: fleet clusters sharing RR+WFE names each carry their own cluster-qualified score", func() {
		// Cross-cluster isolation: cluster-a's health score must not leak
		// into cluster-b's row and vice versa — the score is computed from
		// each row's own provenance-qualified evidence slice.
		const execName = "wfe-2842-score-006"
		chainFor := func(cluster string, score float64) []reconstruction.ExecutionChainEvent {
			return []reconstruction.ExecutionChainEvent{
				{
					EventType: "workflowexecution.execution.started", Timestamp: baseTimestamp,
					Namespace: "prod", ClusterID: cluster,
					WFE: &ogenclient.WorkflowExecutionAuditPayload{ExecutionName: execName, Phase: ogenclient.WorkflowExecutionAuditPayloadPhaseRunning},
				},
				{
					EventType: "workflowexecution.workflow.completed", Timestamp: baseTimestamp.Add(5 * time.Minute),
					Namespace: "prod", ClusterID: cluster,
					WFE: &ogenclient.WorkflowExecutionAuditPayload{ExecutionName: execName, Phase: ogenclient.WorkflowExecutionAuditPayloadPhaseCompleted},
				},
				{
					EventType: "effectiveness.health.assessed", Timestamp: baseTimestamp.Add(6 * time.Minute),
					Namespace: "prod", ClusterID: cluster,
					EM: &ogenclient.EffectivenessAssessmentAuditPayload{
						Assessed: ogenclient.NewOptBool(true),
						Score:    ogenclient.NewOptNilFloat64(score),
					},
				},
			}
		}
		var chain []reconstruction.ExecutionChainEvent
		chain = append(chain, chainFor("cluster-a", 0.9)...)
		chain = append(chain, chainFor("cluster-b", 0.1)...)

		rows := buildRows(chain, nil)
		Expect(rows).To(HaveLen(2))
		scores := map[string]float64{}
		for _, row := range rows {
			eff := row.Verification.Value.Effectiveness
			Expect(eff.IsSet()).To(BeTrue())
			scores[row.ClusterID.Value] = eff.Value.Score.Value
		}
		Expect(scores["cluster-a"]).To(BeNumerically("~", 0.9, 1e-9))
		Expect(scores["cluster-b"]).To(BeNumerically("~", 0.1, 1e-9),
			"each cluster's row carries its OWN evidence's score — cross-cluster pollution is structurally impossible")
	})

	It("UT-RECON-2842-007 [BR-AUDIT-005, AU-3]: contradictory and multi-identity rows withhold the score with their row-level reasons", func() {
		const execName = "wfe-2842-score-007"
		contradiction := []reconstruction.ExecutionChainEvent{
			executionStarted(baseTimestamp, execName, ogenclient.WorkflowExecutionAuditPayloadPhaseRunning),
			workflowCompleted(baseTimestamp.Add(time.Minute), execName),
			workflowFailed(baseTimestamp.Add(2*time.Minute), execName),
			emEvent("effectiveness.health.assessed", baseTimestamp.Add(3*time.Minute), func(p *ogenclient.EffectivenessAssessmentAuditPayload) {
				p.Assessed = ogenclient.NewOptBool(true)
				p.Score = ogenclient.NewOptNilFloat64(0.9)
			}),
		}
		rows := buildRows(contradiction, nil)
		Expect(rows).To(HaveLen(1))
		row := rows[0]
		Expect(row.Error.IsSet()).To(BeTrue(), "sanity: the chain is contradictory")
		mf, ok := missingField(row, "effectiveness")
		Expect(ok).To(BeTrue())
		Expect(mf.Reason).To(Equal(row.Error.Value.Detail),
			"the contradiction reason withholds the derived score exactly as it withholds every other dimension")

		By("Marker-only row with multi-identity lifecycle evidence withholds EA-derived dimensions including the score")
		markerMulti := []reconstruction.ExecutionChainEvent{
			{
				EventType: "effectiveness.assessment.completed", Timestamp: baseTimestamp,
				Namespace: "prod", ClusterID: "cluster-a",
				EM: &ogenclient.EffectivenessAssessmentAuditPayload{Reason: ogenclient.NewOptString("Full")},
			},
			{
				EventType: "effectiveness.health.assessed", Timestamp: baseTimestamp.Add(time.Minute),
				Namespace: "other-ns", ClusterID: "cluster-b",
				EM: &ogenclient.EffectivenessAssessmentAuditPayload{
					Assessed: ogenclient.NewOptBool(true),
					Score:    ogenclient.NewOptNilFloat64(0.9),
				},
			},
		}
		rows = buildRows(markerMulti, nil)
		Expect(rows).To(HaveLen(1))
		mf, ok = missingField(rows[0], "effectiveness")
		Expect(ok).To(BeTrue())
		Expect(mf.Reason).To(ContainSubstring("withheld"))
		Expect(mf.Reason).To(ContainSubstring("identities"))
	})
})
