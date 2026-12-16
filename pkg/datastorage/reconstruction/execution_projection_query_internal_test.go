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

// Internal unit tests for the execution-history projection query's
// unexported decode and SQL-builder seam (Issue #2833, CR remediation
// lanes D4/D5).
//
// Business Requirements:
//   - BR-AUDIT-005 v2.0: audit-sourced reconstruction (CC7.2 partial-trail
//     honesty; AU-3 record content)
//
// Test Plan scenario matrix (UT-DS-2833-*):
//
//	UT-DS-2833-019 a payload that decodes but fails Validate() routes the skip-and-count path [CR D4]
//	UT-DS-2833-020 correlation mode applies the clusterId predicate with aligned binds [CR D5]
package reconstruction

import (
	"database/sql"
	"strings"
	"time"

	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	"github.com/jordigilh/kubernaut/pkg/shared/assets"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("BR-AUDIT-005: execution-history projection query internal seam (#2833 CR lanes D4/D5)", func() {
	timestamp := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	It("UT-DS-2833-019 [BR-AUDIT-005, CC7.2, CR-D4]: an event that decodes but fails Validate() is undecodable, routed to skip-and-count", func() {
		// Real producer shape for workflowexecution.execution.started, but
		// with a phase outside the CRD vocabulary: the strict ogen decoder
		// accepts any string for the enum-typed field; only the generated
		// Validate() catches the violation (D4, #4905414506).
		corruptEnum := []byte(`{
			"event_type": "workflowexecution.execution.started",
			"workflow_id": "restart-deployment",
			"workflow_version": "v1.0.0",
			"target_resource": "prod/Deployment/payment-api",
			"phase": "NotARealPhase",
			"container_image": "ghcr.io/kubernaut/kubectl-actions:v1.28",
			"execution_name": "wfe-validate-001",
			"created_at": "` + timestamp.Format(time.RFC3339) + `"
		}`)

		_, decoded, decodeErr := decodeExecutionHistoryEvent(
			evtWFExecutionStarted, timestamp, sql.NullString{String: "prod", Valid: true},
			sql.NullString{String: "cluster-a", Valid: true}, corruptEnum)
		Expect(decoded).To(BeFalse(), "a payload failing Validate() must never be accepted into the chain")
		Expect(decodeErr).To(HaveOccurred())
		Expect(decodeErr.Error()).To(ContainSubstring("payload validation failed"))

		By("Regression guard: the same payload with a valid in-vocabulary phase decodes")
		valid := []byte(strings.Replace(string(corruptEnum), "NotARealPhase", "Running", 1))
		event, decoded, decodeErr := decodeExecutionHistoryEvent(
			evtWFExecutionStarted, timestamp, sql.NullString{String: "prod", Valid: true},
			sql.NullString{String: "cluster-a", Valid: true}, valid)
		Expect(decodeErr).NotTo(HaveOccurred())
		Expect(decoded).To(BeTrue())
		Expect(event.WFE.ExecutionName).To(Equal("wfe-validate-001"))

		By("The same discipline holds for every payload family (EM family shown)")
		emPayload := []byte(`{
			"event_type": "effectiveness.phase.transitioned",
			"correlation_id": "rr-test-123",
			"namespace": "prod",
			"component": "lifecycle",
			"phase": "AlsoNotARealPhase"
		}`)
		_, decoded, decodeErr = decodeExecutionHistoryEvent(
			evtEMPhaseTransitioned, timestamp, sql.NullString{}, sql.NullString{}, emPayload)
		Expect(decoded).To(BeFalse())
		Expect(decodeErr).To(HaveOccurred(), "the EM family validates too — never a blind copy of the destination phase")
	})

	It("UT-DS-2833-041 [BR-AUDIT-005, CC7.2, C7-4911065764]: a payload whose event_type disagrees with the audit row is unacceptable, routed to skip-and-count", func() {
		// A workflow.completed audit ROW carrying a valid same-family
		// execution.started payload (phase Pending) decodes and passes
		// generated Validate() — each enum is individually valid — but the
		// projector dispatches on the ROW's event type and would fold the
		// started payload's Pending as a terminal event.
		mismatched := []byte(`{
			"event_type": "workflowexecution.execution.started",
			"workflow_id": "restart-deployment",
			"workflow_version": "v1.0.0",
			"target_resource": "prod/Deployment/payment-api",
			"phase": "Pending",
			"container_image": "ghcr.io/kubernaut/kubectl-actions:v1.28",
			"execution_name": "wfe-mismatch-001"
		}`)
		_, decoded, decodeErr := decodeExecutionHistoryEvent(
			evtWFCompleted, timestamp, sql.NullString{String: "prod", Valid: true},
			sql.NullString{String: "cluster-a", Valid: true}, mismatched)
		Expect(decoded).To(BeFalse(), "a payload/event-type disagreement must never enter the chain")
		Expect(decodeErr).To(HaveOccurred())
		Expect(decodeErr.Error()).To(ContainSubstring("disagrees with the audit row's event_type"))

		By("The same discipline holds for the RO family")
		roMismatch := []byte(`{
			"event_type": "orchestrator.lifecycle.failed",
			"rr_name": "rr-test-123",
			"namespace": "prod"
		}`)
		_, decoded, decodeErr = decodeExecutionHistoryEvent(
			evtROLifecycleCompleted, timestamp, sql.NullString{}, sql.NullString{}, roMismatch)
		Expect(decoded).To(BeFalse())
		Expect(decodeErr).To(HaveOccurred())

		By("Regression guard: an AGREEING payload still decodes (union-tag shape the real producer writes)")
		agreeing := []byte(strings.Replace(string(mismatched), `"workflowexecution.execution.started"`, `"workflowexecution.workflow.completed"`, 1))
		agreeing = []byte(strings.Replace(string(agreeing), `"phase": "Pending"`, `"phase": "Completed"`, 1))
		event, decoded, decodeErr := decodeExecutionHistoryEvent(
			evtWFCompleted, timestamp, sql.NullString{String: "prod", Valid: true},
			sql.NullString{String: "cluster-a", Valid: true}, agreeing)
		Expect(decodeErr).NotTo(HaveOccurred())
		Expect(decoded).To(BeTrue())
		Expect(event.WFE.Phase).To(Equal(ogenclient.WorkflowExecutionAuditPayloadPhaseCompleted))
	})

	It("UT-DS-2833-053 [BR-AUDIT-005, SI-10, C7-round5-4916597824]: an execution_name beyond the K8s CRD bound is unacceptable, routed to skip-and-count", func() {
		// The real WFE producer records the CRD's metadata.name (K8s API
		// bound: 253 chars, DNS subdomain — pkg/workflowexecution/audit/
		// manager.go:494/:553/:710). A longer name can only come from a
		// non-K8s writer through the loosely-typed JSONB ingest; accepting
		// it would mint a continuation cursor exceeding the Console's
		// accepted bound (16384) and 400 the page sequence on replay.
		oversized := []byte(`{
			"event_type": "workflowexecution.execution.started",
			"workflow_id": "restart-deployment",
			"workflow_version": "v1.0.0",
			"target_resource": "prod/Deployment/payment-api",
			"phase": "Running",
			"container_image": "ghcr.io/kubernaut/kubectl-actions:v1.28",
			"execution_name": "` + strings.Repeat("w", 254) + `"
		}`)
		_, decoded, decodeErr := decodeExecutionHistoryEvent(
			evtWFExecutionStarted, timestamp, sql.NullString{String: "prod", Valid: true},
			sql.NullString{String: "cluster-a", Valid: true}, oversized)
		Expect(decoded).To(BeFalse(), "an over-bound execution_name must never enter the chain — the window discloses it via identity_loss")
		Expect(decodeErr).To(HaveOccurred())
		Expect(decodeErr.Error()).To(ContainSubstring("execution_name exceeds 253 characters"))

		By("Regression guard: the same payload at exactly the 253-char bound decodes")
		atBound := []byte(strings.Replace(string(oversized), strings.Repeat("w", 254), strings.Repeat("w", 253), 1))
		event, decoded, decodeErr := decodeExecutionHistoryEvent(
			evtWFExecutionStarted, timestamp, sql.NullString{String: "prod", Valid: true},
			sql.NullString{String: "cluster-a", Valid: true}, atBound)
		Expect(decodeErr).NotTo(HaveOccurred())
		Expect(decoded).To(BeTrue())
		Expect(event.WFE.ExecutionName).To(HaveLen(253))
	})

	It("UT-DS-2833-042 [BR-AUDIT-005, CC7.2, C7-4911065755]: an EM phase.transitioned without its destination phase is unacceptable; the initial-transition shape stays valid", func() {
		// Both phase and previous_phase omitted: generated validation passes
		// (Phase is optional on the EM payload) and the fold would silently
		// keep the previous EA phase while the row still claims completeness.
		phaseless := []byte(`{
			"event_type": "effectiveness.phase.transitioned",
			"correlation_id": "rr-test-123",
			"namespace": "prod",
			"component": "lifecycle"
		}`)
		_, decoded, decodeErr := decodeExecutionHistoryEvent(
			evtEMPhaseTransitioned, timestamp, sql.NullString{}, sql.NullString{}, phaseless)
		Expect(decoded).To(BeFalse(), "a phaseless transition must never fold")
		Expect(decodeErr).To(HaveOccurred())
		Expect(decodeErr.Error()).To(ContainSubstring("no destination phase"))

		By("Regression guard: a legitimate initial transition (phase set, previous_phase unset) decodes")
		initial := []byte(`{
			"event_type": "effectiveness.phase.transitioned",
			"correlation_id": "rr-test-123",
			"namespace": "prod",
			"component": "lifecycle",
			"phase": "Assessing"
		}`)
		event, decoded, decodeErr := decodeExecutionHistoryEvent(
			evtEMPhaseTransitioned, timestamp, sql.NullString{}, sql.NullString{}, initial)
		Expect(decodeErr).NotTo(HaveOccurred())
		Expect(decoded).To(BeTrue())
		Expect(event.EM.Phase.IsSet()).To(BeTrue())

		By("Regression guard: an assessment.completed event (no phase required) still decodes")
		completed := []byte(`{
			"event_type": "effectiveness.assessment.completed",
			"correlation_id": "rr-test-123",
			"namespace": "prod",
			"component": "lifecycle",
			"reason": "Full"
		}`)
		_, decoded, decodeErr = decodeExecutionHistoryEvent(
			evtEMAssessmentCompleted, timestamp, sql.NullString{}, sql.NullString{}, completed)
		Expect(decodeErr).NotTo(HaveOccurred())
		Expect(decoded).To(BeTrue())
	})

	It("UT-DS-2842-001 [BR-AUDIT-005, CC7.2]: executionId keyed mode narrows candidate correlations via the execution-name subquery and applies no window", func() {
		// Issue #2842 (DS-lane follow-up from #2837): the AF detail
		// resolution needs a name-keyed unbounded query. The subquery keeps
		// the WHOLE correlation chain in scope (RO/EM verification evidence
		// carries no execution_name) so the named execution's row still
		// reconstructs completely; the handler filters the projected rows
		// by execution_name.
		compact := func(sql string) string { return strings.Join(strings.Fields(sql), " ") }

		By("executionId alone: the UNION subquery binds $2 (name) + $3 (WFE-family types) on arm 1 and keeps unnamed-WFE correlations via arm 2; no window predicate applies")
		keyed := compact(executionHistorySQL(ExecutionHistoryQuery{ExecutionID: "wfe-alpha-001"}))
		Expect(keyed).To(ContainSubstring("AND correlation_id IN ( SELECT correlation_id FROM audit_events WHERE event_type = ANY($3::text[]) AND event_data->>'execution_name' = $2 UNION SELECT correlation_id FROM audit_events WHERE event_type IN (" + sqlNameBearingTypeList() + ") AND (event_data->>'execution_name' IS NULL OR event_data->>'execution_name' = ''"),
			"arm 1 narrows by name; arm 2 (CodeRabbit F3+N2) keeps lost-identity correlations readable, restricted to the six name-bearing types (block.cleared stays out)")
		Expect(keyed).NotTo(ContainSubstring("LIKE 'workflowexecution.%'"),
			"a bare prefix would admit the healthy block.cleared event type (CodeRabbit N2)")
		Expect(keyed).NotTo(ContainSubstring("event_timestamp >="), "keyed mode is unbounded like correlation mode")
		args := executionHistorySQLArgs(ExecutionHistoryQuery{ExecutionID: "wfe-alpha-001"})
		Expect(args).To(HaveLen(3), "$1 event types, $2 execution name, $3 WFE-family types")
		Expect(args[1]).To(Equal("wfe-alpha-001"))
		Expect(args[2]).To(Equal([]string{
			"workflowexecution.selection.completed",
			"workflowexecution.execution.started",
			"workflowexecution.workflow.started",
			"workflowexecution.phase.transitioned",
			"workflowexecution.workflow.completed",
			"workflowexecution.workflow.failed",
		}), "the subquery scans only the name-bearing WFE family — its candidate set cannot diverge from the mapper's identity set")

		By("Regression guard: windowed LIST mode is unchanged when no identity key is given")
		windowed := compact(executionHistorySQL(ExecutionHistoryQuery{ClusterID: "cluster-b"}))
		Expect(windowed).NotTo(ContainSubstring("correlation_id IN ("))
		Expect(windowed).To(ContainSubstring("event_timestamp >= $2 AND event_timestamp < $3"))
	})

	It("UT-DS-2842-002 [BR-AUDIT-005, AC-4]: keyed mode composes the clusterId fleet scope on both the subquery and the outer predicate with one bind", func() {
		compact := func(sql string) string { return strings.Join(strings.Fields(sql), " ") }
		scoped := compact(executionHistorySQL(ExecutionHistoryQuery{ExecutionID: "wfe-alpha-001", ClusterID: "cluster-b"}))
		Expect(scoped).To(ContainSubstring("SELECT correlation_id FROM audit_events WHERE event_type = ANY($4::text[]) AND event_data->>'execution_name' = $2 AND cluster_id = $3"))
		Expect(scoped).To(ContainSubstring("SELECT correlation_id FROM audit_events WHERE event_type IN (" + sqlNameBearingTypeList() + ") AND (event_data->>'execution_name' IS NULL OR event_data->>'execution_name' = '') AND cluster_id = $3"))
		Expect(scoped).To(ContainSubstring("WHERE event_type = ANY($1::text[]) AND correlation_id IN"))
		// $3 is referenced once per UNION arm plus once on the outer query.
		Expect(strings.Count(scoped, "cluster_id = $3")).To(Equal(3), "both UNION arms and the outer predicate reuse one $3 bind")
		// $3 is REUSED (subquery + outer); $4 is the WFE-family filter.
		args := executionHistorySQLArgs(ExecutionHistoryQuery{ExecutionID: "wfe-alpha-001", ClusterID: "cluster-b"})
		Expect(args).To(HaveLen(4))
		Expect(args[1]).To(Equal("wfe-alpha-001"))
		Expect(args[2]).To(Equal("cluster-b"))
	})

	It("UT-DS-2842-007 [BR-AUDIT-005, review-guard]: the arm-2 partial-index predicate in the embedded migration 021 matches the generated SQL type list verbatim", func() {
		// The planner proves idx_audit_events_wfe_unnamed usable for the
		// keyed subquery's arm 2 ONLY because the two predicates are
		// literally identical. The identity is enforced by nothing else — a
		// diverging edit on either side would silently degrade the arm to a
		// non-indexed scan. Guard it (implementation-review observation,
		// #2850 CodeRabbit round 2).
		migration, err := assets.MigrationsFS.ReadFile("migrations/021_audit_events_execution_name_index.sql")
		Expect(err).NotTo(HaveOccurred())
		text := string(migration)
		Expect(text).To(ContainSubstring("event_type IN (" + sqlNameBearingTypeList() + ")"),
			"the index predicate's IN list must be byte-identical to the generated arm-2 SQL list")
		Expect(text).To(ContainSubstring("(event_data->>'execution_name' IS NULL OR event_data->>'execution_name' = '')"),
			"the unnamed-name predicate must match the arm-2 SQL verbatim")
		Expect(text).NotTo(ContainSubstring("LIKE 'workflowexecution.%'"),
			"the N2 fix removed the bare prefix from the index predicate")
	})

	It("UT-DS-2842-008 [BR-AUDIT-005, CodeRabbit-r4]: the window-excluded identity probe mirrors the main query's cluster predicate and bind layout", func() {
		compact := func(sql string) string { return strings.Join(strings.Fields(sql), " ") }

		By("Unscoped windowed probe: both bounds, WFE-family types, no cluster predicate")
		probe := compact(windowExcludedIdentitySQL(false))
		Expect(probe).To(ContainSubstring("SELECT correlation_id FROM audit_events WHERE correlation_id = ANY($1::text[]) AND event_type = ANY($2::text[]) AND (event_timestamp < $3 OR event_timestamp >= $4) GROUP BY correlation_id"))
		Expect(probe).NotTo(ContainSubstring("cluster_id"))

		By("Cluster-scoped probe: the SAME cluster predicate the main query applies")
		scoped := compact(windowExcludedIdentitySQL(true))
		Expect(scoped).To(ContainSubstring("AND cluster_id = $5"))
	})

	It("UT-DS-2842-009 [BR-AUDIT-005, CodeRabbit-r4]: identity modes never run the probe — the PRODUCTION mode predicate, not a copy", func() {
		// Pins windowedMode (the same function applyWindowIdentityProbe
		// gates on) so a future refactor cannot silently probe unbounded
		// reads.
		Expect(windowedMode(ExecutionHistoryQuery{CorrelationID: "rr-a"})).To(BeFalse())
		Expect(windowedMode(ExecutionHistoryQuery{ExecutionID: "wfe-a"})).To(BeFalse())
		Expect(windowedMode(ExecutionHistoryQuery{CorrelationID: "rr-a", ExecutionID: "wfe-a"})).To(BeFalse())
		Expect(windowedMode(ExecutionHistoryQuery{Since: time.Now(), Until: time.Now().Add(time.Hour)})).To(BeTrue())
	})

	It("UT-DS-2842-003 [BR-AUDIT-005, CC7.2]: executionId with correlationId keeps the exact-identity chain read; the name filter stays row-level", func() {
		combined := executionHistorySQL(ExecutionHistoryQuery{CorrelationID: "rr-alpha", ExecutionID: "wfe-alpha-001"})
		Expect(combined).To(ContainSubstring("AND correlation_id = $2"))
		Expect(combined).NotTo(ContainSubstring("correlation_id IN ("), "one correlation needs no subquery — the chain is already bounded")
		args := executionHistorySQLArgs(ExecutionHistoryQuery{CorrelationID: "rr-alpha", ExecutionID: "wfe-alpha-001"})
		Expect(args).To(HaveLen(2))
		Expect(args[1]).To(Equal("rr-alpha"))
	})

	It("UT-DS-2833-020 [BR-AUDIT-005, CR-D5]: correlation mode applies the clusterId predicate with aligned binds", func() {
		By("correlationId + clusterId: both predicates bind ($2 correlation, $3 cluster)")
		scoped := executionHistorySQL(ExecutionHistoryQuery{CorrelationID: "rr-alpha", ClusterID: "cluster-b"})
		Expect(scoped).To(ContainSubstring("AND correlation_id = $2"))
		Expect(scoped).To(ContainSubstring("AND cluster_id = $3"))
		args := executionHistorySQLArgs(ExecutionHistoryQuery{CorrelationID: "rr-alpha", ClusterID: "cluster-b"})
		Expect(args).To(HaveLen(3), "$1 event types, $2 correlation, $3 cluster — the bind alignment is the fix")
		Expect(args[1]).To(Equal("rr-alpha"))
		Expect(args[2]).To(Equal("cluster-b"))

		By("correlationId without clusterId: the unfiltered exact-correlation read is unchanged")
		exactArgs := executionHistorySQLArgs(ExecutionHistoryQuery{CorrelationID: "rr-alpha"})
		Expect(exactArgs).To(HaveLen(2))
		Expect(strings.Count(executionHistorySQL(ExecutionHistoryQuery{CorrelationID: "rr-alpha"}), "cluster_id = $")).To(Equal(0),
			"no cluster predicate in the unfiltered exact-correlation mode")

		By("Regression guard: windowed LIST mode keeps its $2/$3 binds plus optional $4 cluster")
		windowed := executionHistorySQL(ExecutionHistoryQuery{ClusterID: "cluster-b"})
		Expect(windowed).To(ContainSubstring("event_timestamp >= $2 AND event_timestamp < $3"))
		Expect(windowed).To(ContainSubstring("AND cluster_id = $4"))
	})
})
