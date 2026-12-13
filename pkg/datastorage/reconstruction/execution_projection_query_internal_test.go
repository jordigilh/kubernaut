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
