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

// Integration tests for the audit-sourced execution-history projection
// query: GET /api/v1/remediation-history/executions (Issue #2833 Milestone B).
//
// Business Requirements:
//   - BR-AUDIT-005 v2.0: audit-sourced reconstruction
//
// Controls:
//   - SOC2 CC7.2: complete lifecycle reconstruction from audit traces alone
//   - FedRAMP AU-3: reconstructed record content (failure classification,
//     verification dimensions, provenance markers)
//   - FedRAMP AU-11: the response echoes the window bounds actually served
//     and never implies a total
//   - FedRAMP SI-10: invalid parameters fail closed with 400 problem+json
//
// Test Plan scenario matrix (IT-DS-2833-*):
//
//	IT-DS-2833-010 exact-identity mode serves a fully reconstructed row (CC7.2)
//	IT-DS-2833-031 a Cancelling→Completed trajectory fails closed — no controller path commits it (C7, M18)
//	IT-DS-2833-020 windowed LIST bounds rows and echoes served bounds (AU-11)
//	IT-DS-2833-030 invalid parameters fail closed with 400 problem+json (SI-10)
//	IT-DS-2833-040 clusterId fleet filter scopes rows (Issue #1802)
//	IT-DS-2833-050 opaque-cursor pagination pages rows without a total
//	IT-DS-2833-060 retrieval-cap truncation signals events_truncated (AU-11, R1)
//	IT-DS-2833-070 pagination reaches zero-time marker rows without a 400 cursor (R1)
//	IT-DS-2833-080 corrupt event_data flows through the skip path to honest rows (R2)
//	IT-DS-2833-090 identity-bearing zero-time cursor pages without a 400 (R3)
//	IT-DS-2833-110 a terminal event landing mid-sequence never re-serves the execution behind its own cursor (C7, #4911065797)
//	IT-DS-2833-100 fleet: two clusters sharing RR+WFE names return two rows; correlation+cluster filters one (CR D5/D6)
//	IT-DS-2842-010 name-keyed mode resolves ONE execution's complete row across correlations — no window, no scan (#2842)
//	IT-DS-2842-020 keyed mode composes the clusterId fleet scope and the correlation composition; the row-qualified score rides the wire (#2842)
//	IT-DS-2842-030 a malformed executionId fails closed 400 problem+json before any query (#2842, SI-10)
//	IT-DS-2842-040 each fleet cluster's row carries its OWN cluster-qualified effectiveness score (#2842, CC7.2/AC-4)
//	IT-DS-2842-050 a keyed read pages across same-name rows with bounds-less cursors and window.applied=false (#2842, AU-11)
//	IT-DS-2842-060 a lost-identity correlation stays in the keyed candidate set and fails the miss closed via identity_loss (#2842, CodeRabbit F3, AU-3)
//	IT-DS-2842-070 bulk unnamed noise cannot starve a recent named target under the retrieval cap (#2842, CodeRabbit F3, AU-11)
//	IT-DS-2842-080 window-excluded identity evidence withholds wildcard scores in the windowed LIST (#2842, CodeRabbit r4, AU-3)
//
// Fixture ground truth fidelity (AGENTS.md review rule, #2833 round 2): the
// WFE selection.completed seed carries the WFE name (real producer shape,
// pkg/workflowexecution/audit/manager.go:348 ExecutionName: wfe.Name — only
// the execution RESOURCE identity is empty at :351; the round-1 'no
// execution identity' claim was wrong and is reverted), and RO crd_outcome
// seeds use the real orchestrator.lifecycle.completed success payload shape
// (pkg/remediationorchestrator/audit/manager.go). Post-#2843 the
// verification_* events carry crd_outcome whenever the CRD records an
// Outcome; the pre-fix chain shape these seeds model (AU-11 retention keeps
// such events queryable for years) is why the mapper still tolerates its
// absence on those paths.
//
// Infrastructure: real PostgreSQL from suite_test.go (db, logger) plus an
// in-process DataStorage server over httptest (the production dispatch path:
// chi route registered in server_routes.go).
package datastorage

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	dsconfig "github.com/jordigilh/kubernaut/pkg/datastorage/config"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	"github.com/jordigilh/kubernaut/pkg/datastorage/server"
)

var _ = Describe("BR-AUDIT-005: execution-history projection integration tests (#2833 Milestone B)",
	Label("integration", "execution-history"), func() {
		// clusterBFleetID is the second fleet cluster identity used by the
		// fleet-shape specs (goconst: one constant for every occurrence).
		const clusterBFleetID = "cluster-b"
		var (
			ts      *httptest.Server
			srv     *server.Server
			testCtx context.Context
			seeded  []string // correlation IDs seeded by the current spec
		)

		BeforeEach(func() {
			GinkgoHelper()
			testCtx = context.Background()
			seeded = nil

			pgHost := os.Getenv("POSTGRES_HOST")
			if pgHost == "" {
				pgHost = localhost
			}
			pgPort := os.Getenv("POSTGRES_PORT")
			if pgPort == "" {
				pgPort = "15433"
			}
			dbConnStr := fmt.Sprintf(
				"host=%s port=%s user=slm_user password=test_password dbname=action_history sslmode=disable options='-c search_path=public'",
				pgHost, pgPort,
			)

			redisHost := os.Getenv("REDIS_HOST")
			if redisHost == "" {
				redisHost = localhost
			}
			redisPort := os.Getenv("REDIS_PORT")
			if redisPort == "" {
				redisPort = "16379"
			}

			// Issue #2854: the production auth pair from the suite's envtest
			// harness (real TokenReview + SAR), replacing the mock seam.
			appCfg := &dsconfig.Config{
				Server: dsconfig.ServerConfig{
					SignerCertDir: datastorageIntegrationSigningCertDirOrDie(),
				},
				Database: dsconfig.DatabaseConfig{
					MaxOpenConns:    5,
					MaxIdleConns:    2,
					ConnMaxLifetime: "1m",
					ConnMaxIdleTime: "1m",
				},
			}

			// C7 round 2 (#4913101312): declare err locally and ASSIGN the outer
			// srv — the previous `srv, err :=` declared a shadowed local, left the
			// outer srv nil, and every AfterEach shutdown block was skipped.
			var err error
			srv, err = server.NewServer(server.ServerDeps{
				DBConnStr: dbConnStr,
				RedisAddr: fmt.Sprintf("%s:%s", redisHost, redisPort),
				// C7 round 4 (#4915496495): isolate this server's Shutdown DLQ
				// drain from the suite Redis's DB-0 stream other specs assert on.
				RedisDB:       1,
				RedisPassword: "",
				Logger:        logger,
				AppConfig:     appCfg,
				ServerConfig: &server.Config{
					Port:         18099,
					ReadTimeout:  30 * time.Second,
					WriteTimeout: 30 * time.Second,
					TLS:          datastorageIntegrationTLSConfig(),
				},
				DLQMaxLen:     100,
				Authenticator: suiteAuthenticator,
				Authorizer:    suiteAuthorizer,
				AuthNamespace: dsAuthNamespace,
			})
			Expect(err).ToNot(HaveOccurred())
			ts = httptest.NewServer(srv.Handler())
		})

		AfterEach(func() {
			if ts != nil {
				ts.Close()
			}
			// C7 (M19) + round 2 (#4913101300): close the production Server's
			// internal audit writer — httptest.Server.Close only closes the
			// test listener. The shutdown error is REPORTED only after the
			// fixture deletion below, so a failed shutdown (e.g. a DLQ drain
			// error) can never strand seeded rows for later windowed specs.
			var shutdownErr error
			if srv != nil {
				shutdownErr = srv.Shutdown(context.Background())
			}
			// The specs share the public schema; the windowed LIST specs must
			// not observe rows seeded by sibling specs, so each spec removes
			// the audit events it inserted.
			for _, correlationID := range seeded {
				_, err := db.ExecContext(context.Background(),
					"DELETE FROM audit_events WHERE correlation_id = $1", correlationID)
				Expect(err).ToNot(HaveOccurred())
			}
			Expect(shutdownErr).NotTo(HaveOccurred())
		})

		authedGet := func(path string) *http.Response {
			GinkgoHelper()
			req, err := http.NewRequest(http.MethodGet, ts.URL+path, nil)
			ExpectWithOffset(1, err).ToNot(HaveOccurred())
			req.Header.Set("Authorization", "Bearer "+suiteAuthToken)
			resp, err := http.DefaultClient.Do(req)
			ExpectWithOffset(1, err).ToNot(HaveOccurred())
			return resp
		}

		// insertExecutionEvent inserts one audit_events row with the payload's
		// required fields satisfied for the payload family's strict ogen
		// decoder (verified against the OpenAPI required lists for
		// WorkflowExecutionAuditPayload, RemediationOrchestratorAuditPayload,
		// and EffectivenessAssessmentAuditPayload — fixture ground-truth
		// fidelity).
		insertExecutionEvent := func(eventType, category, correlationID, namespace, clusterID string, payload map[string]interface{}, ts time.Time) {
			GinkgoHelper()
			payloadJSON, err := json.Marshal(payload)
			Expect(err).ToNot(HaveOccurred())
			_, err = db.ExecContext(testCtx,
				`INSERT INTO audit_events (
					event_id, event_date, event_timestamp, event_type, event_version,
					event_category, event_action, event_outcome, correlation_id,
					resource_type, resource_id, actor_id, actor_type,
					retention_days, is_sensitive, event_data, namespace, cluster_id
				) VALUES (
					$1, $2, $3, $4, '1.0',
					$5, 'create', 'success', $6,
					'test', 'test', 'test', 'system',
					2555, false, $7, $8, $9
				)`,
				uuid.New(), ts.Format("2006-01-02"), ts, eventType,
				category, correlationID, payloadJSON, namespace, clusterID,
			)
			Expect(err).ToNot(HaveOccurred(), "Failed to insert audit event: %s", eventType)
		}

		// insertionBase is a fluent seed helper carrying the identity of one
		// remediation lifecycle under test.
		type seedLifecycle struct {
			correlationID string
			namespace     string
			clusterID     string
			execName      string
		}

		newLifecycle := func() seedLifecycle {
			testID := generateTestID()
			correlationID := "rr-2833-" + testID[len("test-"):]
			seeded = append(seeded, correlationID)
			return seedLifecycle{
				correlationID: correlationID,
				namespace:     "prod",
				clusterID:     "cluster-a",
				execName:      "wfe-2833-" + testID[len("test-"):],
			}
		}

		executionName := func(lc seedLifecycle, suffix string) string {
			return lc.execName + suffix
		}

		// seedFullChain writes the complete audit chain of one successful
		// execution (selection -> started -> transitioned -> completed) plus
		// the correlation-level verification events. noCRStateExists is the
		// point: no WorkflowExecution CR exists anywhere — the row must be
		// reconstructable from the audit trail alone (CC7.2).
		seedFullChain := func(lc seedLifecycle, execName string, base time.Time) {
			GinkgoHelper()
			insertExecutionEvent("workflowexecution.selection.completed", "workflowexecution", lc.correlationID, lc.namespace, lc.clusterID,
				map[string]interface{}{
					// Real producer shape (#2833 round 2 Finding 1):
					// selection.completed carries execution identity too
					// (manager.go:348 ExecutionName: wfe.Name); only the
					// execution RESOURCE identity is left empty (:351).
					"event_type":       "workflowexecution.selection.completed",
					"workflow_id":      "restart-deployment",
					"workflow_version": "v1.0.0",
					"workflow_name":    "Restart Deployment",
					"target_resource":  "prod/Deployment/payment-api",
					"phase":            "Pending",
					"container_image":  "ghcr.io/kubernaut/kubectl-actions:v1.28",
					"execution_name":   execName,
				}, base)
			insertExecutionEvent("workflowexecution.execution.started", "workflowexecution", lc.correlationID, lc.namespace, lc.clusterID,
				map[string]interface{}{
					// Real producer shape (#2833 Milestone D): execution.started
					// carries identity/phase but NO started_at (manager.go:483-518);
					// started_at rides the terminal payloads (:663-664).
					// C7 round 2 (#4913101317): the normal creation lane emits
					// the start audit while the WFE is PENDING and commits
					// Running only after the audit succeeds
					// (workflowexecution_pending.go:1097-1124) — the fixture
					// records that production shape. The illegal
					// Cancelling→Completed shape remains the negative spec
					// (IT-DS-2833-031).
					"event_type":       "workflowexecution.execution.started",
					"workflow_id":      "restart-deployment",
					"workflow_version": "v1.0.0",
					"target_resource":  "prod/Deployment/payment-api",
					"phase":            "Pending",
					"container_image":  "ghcr.io/kubernaut/kubectl-actions:v1.28",
					"execution_name":   execName,
					"created_at":       base.Format(time.RFC3339),
				}, base.Add(time.Minute))
			insertExecutionEvent("workflowexecution.workflow.completed", "workflowexecution", lc.correlationID, lc.namespace, lc.clusterID,
				map[string]interface{}{
					// Real producer shape: the terminal payload carries the
					// recorded started_at/completed_at/duration (manager.go:663-671).
					"event_type":       "workflowexecution.workflow.completed",
					"workflow_id":      "restart-deployment",
					"workflow_version": "v1.0.0",
					"target_resource":  "prod/Deployment/payment-api",
					"phase":            "Completed",
					"container_image":  "ghcr.io/kubernaut/kubectl-actions:v1.28",
					"execution_name":   execName,
					"started_at":       base.Add(time.Minute).Format(time.RFC3339),
					"completed_at":     base.Add(3 * time.Minute).Format(time.RFC3339),
					"duration":         "3m0s",
				}, base.Add(3*time.Minute))

			insertExecutionEvent("remediation.workflow_created", "remediation", lc.correlationID, lc.namespace, lc.clusterID,
				map[string]interface{}{
					"event_type":                "remediation.workflow_created",
					"rr_name":                   lc.correlationID,
					"namespace":                 lc.namespace,
					"target_resource":           "prod/Deployment/payment-api",
					"pre_remediation_spec_hash": "sha256:pre-" + lc.correlationID,
				}, base)
			insertExecutionEvent("orchestrator.lifecycle.transitioned", "remediation", lc.correlationID, lc.namespace, lc.clusterID,
				map[string]interface{}{
					"event_type": "orchestrator.lifecycle.transitioned",
					"rr_name":    lc.correlationID,
					"namespace":  lc.namespace,
					"to_phase":   "Remediated",
				}, base.Add(4*time.Minute))
			// Real producer shape (R1 Major 4): crd_outcome rides the
			// orchestrator.lifecycle.completed SUCCESS payload
			// (manager.go:526-538); verification_* events never carry it.
			insertExecutionEvent("orchestrator.lifecycle.completed", "remediation", lc.correlationID, lc.namespace, lc.clusterID,
				map[string]interface{}{
					"event_type":  "orchestrator.lifecycle.completed",
					"rr_name":     lc.correlationID,
					"namespace":   lc.namespace,
					"outcome":     "Success",
					"crd_outcome": "Remediated",
				}, base.Add(5*time.Minute))

			insertExecutionEvent("effectiveness.assessment.scheduled", "effectiveness", lc.correlationID, lc.namespace, lc.clusterID,
				map[string]interface{}{
					"event_type":        "effectiveness.assessment.scheduled",
					"correlation_id":    lc.correlationID,
					"namespace":         lc.namespace,
					"component":         "scheduled",
					"validity_deadline": base.Add(6 * time.Hour).Format(time.RFC3339),
				}, base.Add(4*time.Minute))
			insertExecutionEvent("effectiveness.health.assessed", "effectiveness", lc.correlationID, lc.namespace, lc.clusterID,
				map[string]interface{}{
					"event_type":     "effectiveness.health.assessed",
					"correlation_id": lc.correlationID,
					"namespace":      lc.namespace,
					"component":      "health",
					"assessed":       true,
					"score":          0.9,
				}, base.Add(5*time.Minute))
			insertExecutionEvent("effectiveness.alert.assessed", "effectiveness", lc.correlationID, lc.namespace, lc.clusterID,
				map[string]interface{}{
					"event_type":     "effectiveness.alert.assessed",
					"correlation_id": lc.correlationID,
					"namespace":      lc.namespace,
					"component":      "alert",
					"assessed":       true,
					"score":          0.8,
					"alert_resolution": map[string]interface{}{
						"alert_resolved": true,
						"active_count":   0,
					},
				}, base.Add(5*time.Minute))
			insertExecutionEvent("effectiveness.metrics.assessed", "effectiveness", lc.correlationID, lc.namespace, lc.clusterID,
				map[string]interface{}{
					"event_type":     "effectiveness.metrics.assessed",
					"correlation_id": lc.correlationID,
					"namespace":      lc.namespace,
					"component":      "metrics",
					"assessed":       true,
					"score":          0.7,
				}, base.Add(5*time.Minute))
			insertExecutionEvent("effectiveness.hash.computed", "effectiveness", lc.correlationID, lc.namespace, lc.clusterID,
				map[string]interface{}{
					"event_type":                 "effectiveness.hash.computed",
					"correlation_id":             lc.correlationID,
					"namespace":                  lc.namespace,
					"component":                  "hash",
					"pre_remediation_spec_hash":  "sha256:pre-" + lc.correlationID,
					"post_remediation_spec_hash": "sha256:post-" + lc.correlationID,
					"hash_match":                 false,
				}, base.Add(6*time.Minute))
			insertExecutionEvent("effectiveness.phase.transitioned", "effectiveness", lc.correlationID, lc.namespace, lc.clusterID,
				map[string]interface{}{
					"event_type":     "effectiveness.phase.transitioned",
					"correlation_id": lc.correlationID,
					"namespace":      lc.namespace,
					"component":      "lifecycle",
					"phase":          "Completed",
					"previous_phase": "Assessing",
				}, base.Add(7*time.Minute))
			insertExecutionEvent("effectiveness.assessment.completed", "effectiveness", lc.correlationID, lc.namespace, lc.clusterID,
				map[string]interface{}{
					"event_type":     "effectiveness.assessment.completed",
					"correlation_id": lc.correlationID,
					"namespace":      lc.namespace,
					"component":      "completed",
					"reason":         "Full",
					"signal_name":    "HighCPUUsage",
					"completed_at":   base.Add(7 * time.Minute).Format(time.RFC3339),
				}, base.Add(7*time.Minute))
		}

		// seedEMOnlyChain writes lifecycle evidence with NO WorkflowExecution
		// events — the honest marker-row shape (zero recorded execution time).
		// The completion reason uses real CRD vocabulary
		// (AssessmentReasonExpired, effectivenessassessment_types.go:77) —
		// #2842 surfaces it verbatim as Effectiveness.AssessmentStatus on
		// single-identity marker rows, so the fixture must be
		// producer-shaped (review round 2, B1).
		seedEMOnlyChain := func(lc seedLifecycle, ts time.Time) {
			GinkgoHelper()
			insertExecutionEvent("effectiveness.assessment.completed", "effectiveness", lc.correlationID, lc.namespace, lc.clusterID,
				map[string]interface{}{
					"event_type":     "effectiveness.assessment.completed",
					"correlation_id": lc.correlationID,
					"namespace":      lc.namespace,
					"component":      "completed",
					"reason":         "Expired",
				}, ts)
		}

		// insertBulkAssessmentEvents seeds many identical decodable
		// effectiveness.assessment.completed rows in one statement (unnest
		// batch insert), used to push the audit-event query past its
		// retrieval cap (R1 Major 2).
		insertBulkAssessmentEvents := func(lc seedLifecycle, count int, newest time.Time) {
			GinkgoHelper()
			payloadJSON, err := json.Marshal(map[string]interface{}{
				"event_type":     "effectiveness.assessment.completed",
				"correlation_id": lc.correlationID,
				"namespace":      lc.namespace,
				"component":      "completed",
				"reason":         "Full",
			})
			Expect(err).ToNot(HaveOccurred())

			ids := make([]string, count)
			dates := make([]string, count)
			stamps := make([]time.Time, count)
			for i := 0; i < count; i++ {
				ids[i] = uuid.New().String()
				stamps[i] = newest.Add(-time.Duration(i) * 700 * time.Millisecond)
				dates[i] = stamps[i].Format("2006-01-02")
			}

			_, err = db.ExecContext(testCtx, `INSERT INTO audit_events (
					event_id, event_date, event_timestamp, event_type, event_version,
					event_category, event_action, event_outcome, correlation_id,
					resource_type, resource_id, actor_id, actor_type,
					retention_days, is_sensitive, event_data, namespace, cluster_id
				)
				SELECT s.id::uuid, s.d::date, s.ts, 'effectiveness.assessment.completed', '1.0',
					'effectiveness', 'assess', 'success', $1,
					'test', 'test', 'system', 'service',
					2555, false, $2::jsonb, $3, $4
				FROM unnest($5::text[], $6::text[], $7::timestamptz[]) AS s(id, d, ts)`,
				lc.correlationID, payloadJSON, lc.namespace, lc.clusterID, ids, dates, stamps)
			Expect(err).ToNot(HaveOccurred(), "bulk insert of %d audit events failed", count)
		}

		It("IT-DS-2833-010 [BR-AUDIT-005, CC7.2, AU-3]: exact-identity mode serves a fully reconstructed row from audit events alone", func() {
			GinkgoHelper()
			lc := newLifecycle()
			now := time.Now().UTC()
			seedFullChain(lc, executionName(lc, ""), now.Add(-10*time.Minute))
			// No WorkflowExecution CR exists anywhere — the projection row
			// below is reconstructed solely from audit_events (CC7.2).

			resp := authedGet("/api/v1/remediation-history/executions?correlationId=" + lc.correlationID)
			defer resp.Body.Close()
			Expect(resp.StatusCode).To(Equal(http.StatusOK))

			// Decode through the generated response type: wire-shape symmetry
			// with our own request builder for this API (fixture fidelity).
			var body ogenclient.ExecutionHistoryResponse
			Expect(json.NewDecoder(resp.Body).Decode(&body)).To(Succeed())

			Expect(body.Rows).To(HaveLen(1))
			row := body.Rows[0]

			Expect(string(row.Source)).To(Equal("audit-reconstruction"))
			Expect(row.CorrelationID).To(Equal(lc.correlationID))
			Expect(row.ExecutionName.Value).To(Equal(executionName(lc, "")))
			Expect(row.Namespace.Value).To(Equal("prod"))
			Expect(row.ClusterID.Value).To(Equal("cluster-a"))
			Expect(row.WorkflowID.Value).To(Equal("restart-deployment"))
			Expect(row.TargetResource.Value).To(Equal("prod/Deployment/payment-api"))

			Expect(string(row.LatestPhase.Value)).To(Equal("Completed"))
			// C7 round 2 (#4913101317): the full-chain trajectory is the
			// production shape — the start audit records PENDING (the phase
			// the WFE held while the audit was written) directly followed by
			// the terminal workflow.completed. The illegal Cancelling→Completed
			// shape lives in the negative spec (IT-DS-2833-031).
			Expect(row.PhaseHistory).To(HaveLen(2))
			Expect(string(row.PhaseHistory[0].Phase)).To(Equal("Pending"))
			Expect(string(row.PhaseHistory[1].Phase)).To(Equal("Completed"))
			Expect(row.Duration.Value).To(Equal("3m0s"))

			// AU-3: verification dimensions from the EM/RO chain.
			Expect(row.Verification.IsSet()).To(BeTrue())
			v := row.Verification.Value
			Expect(string(v.EaPhase.Value)).To(Equal("Completed"))
			Expect(v.AssessmentReason.Value).To(Equal("Full"))
			Expect(v.ValidityDeadline.IsSet()).To(BeTrue())
			Expect(v.Hash.Value.PostRemediationSpecHash.Value).To(Equal("sha256:post-" + lc.correlationID))
			Expect(v.Hash.Value.HashMatch.Value).To(BeFalse())
			Expect(v.RrApplication.Value.OverallPhase.Value).To(Equal("Remediated"))
			Expect(v.RrApplication.Value.CrdOutcome.Value).To(Equal("Remediated"))
			Expect(v.Signal.Value.Name.Value).To(Equal("HighCPUUsage"))
			Expect(v.Signal.Value.AlertResolved.Value).To(BeTrue())
			Expect(v.ComponentAssessments).To(HaveLen(3))

			// Honest absent-by-design markers, complete reconstruction.
			dims := map[string]string{}
			for _, mf := range row.MissingFields {
				dims[mf.Dimension] = mf.Reason
			}
			Expect(dims).To(HaveKeyWithValue("current_spec_hash", "requires live assessment"))
			Expect(dims).To(HaveKeyWithValue("signal_target", "no audit event carries it"))
			Expect(string(row.Completeness)).To(Equal("complete"))
			Expect(row.Error.IsSet()).To(BeFalse())

			// Correlation mode applies no window (AU-11 honesty).
			Expect(body.Window.Applied).To(BeFalse())
			Expect(body.Window.EventsTruncated).To(BeFalse(), "a single small lifecycle cannot hit the retrieval cap")
			Expect(body.Window.IdentityLoss).To(BeFalse(), "a fully decodable lifecycle loses no identity evidence (C7 round 2)")
			Expect(body.NextCursor.IsSet()).To(BeFalse())
		})

		It("IT-DS-2833-031 [BR-AUDIT-005, CC7.2, C7-M18]: a Cancelling→Completed trajectory fails closed — no controller path commits it", func() {
			GinkgoHelper()
			lc := newLifecycle()
			now := time.Now().UTC()
			base := now.Add(-10 * time.Minute)
			execName := executionName(lc, "")

			// The cancellation lane commits Running→Cancelling; Cancelling can
			// legally lead only to Cancelled (phase/types.go:111). A recorded
			// Cancelling→Completed pair is committed by no controller path and
			// must fail the row closed with the contradictory-events error.
			insertExecutionEvent("workflowexecution.execution.started", "workflowexecution", lc.correlationID, lc.namespace, lc.clusterID,
				map[string]interface{}{
					"event_type":       "workflowexecution.execution.started",
					"workflow_id":      "restart-deployment",
					"workflow_version": "v1.0.0",
					"target_resource":  "prod/Deployment/payment-api",
					"phase":            "Running",
					"container_image":  "ghcr.io/kubernaut/kubectl-actions:v1.28",
					"execution_name":   execName,
				}, base)
			insertExecutionEvent("workflowexecution.phase.transitioned", "workflowexecution", lc.correlationID, lc.namespace, lc.clusterID,
				map[string]interface{}{
					"event_type":       "workflowexecution.phase.transitioned",
					"workflow_id":      "restart-deployment",
					"workflow_version": "v1.0.0",
					"target_resource":  "prod/Deployment/payment-api",
					"phase":            "Cancelling",
					"previous_phase":   "Running",
					"container_image":  "ghcr.io/kubernaut/kubectl-actions:v1.28",
					"execution_name":   execName,
				}, base.Add(time.Minute))
			insertExecutionEvent("workflowexecution.phase.transitioned", "workflowexecution", lc.correlationID, lc.namespace, lc.clusterID,
				map[string]interface{}{
					"event_type":       "workflowexecution.phase.transitioned",
					"workflow_id":      "restart-deployment",
					"workflow_version": "v1.0.0",
					"target_resource":  "prod/Deployment/payment-api",
					"phase":            "Completed",
					"previous_phase":   "Cancelling",
					"container_image":  "ghcr.io/kubernaut/kubectl-actions:v1.28",
					"execution_name":   execName,
				}, base.Add(2*time.Minute))

			resp := authedGet("/api/v1/remediation-history/executions?correlationId=" + lc.correlationID)
			defer resp.Body.Close()
			Expect(resp.StatusCode).To(Equal(http.StatusOK))

			var body ogenclient.ExecutionHistoryResponse
			Expect(json.NewDecoder(resp.Body).Decode(&body)).To(Succeed())
			Expect(body.Rows).To(HaveLen(1))
			row := body.Rows[0]
			Expect(row.Error.IsSet()).To(BeTrue(),
				"the illegal Cancelling→Completed pair fails the row closed — never a best-effort trajectory")
			Expect(string(row.Error.Value.Code)).To(Equal("contradictory-events"))
			Expect(string(row.Completeness)).To(Equal("partial"))
		})

		It("IT-DS-2833-020 [BR-AUDIT-005, AU-11]: windowed LIST bounds rows to the effective window and echoes the bounds actually served", func() {
			GinkgoHelper()
			now := time.Now().UTC()

			recent := newLifecycle()
			seedFullChain(recent, executionName(recent, ""), now.Add(-10*time.Minute))

			old := newLifecycle()
			seedFullChain(old, executionName(old, "-old"), now.Add(-48*time.Hour))

			resp := authedGet("/api/v1/remediation-history/executions?tier1Window=30m&tier2Window=2h")
			defer resp.Body.Close()
			Expect(resp.StatusCode).To(Equal(http.StatusOK))

			var rawBody map[string]json.RawMessage
			Expect(json.NewDecoder(resp.Body).Decode(&rawBody)).To(Succeed())

			// AU-11: never imply a total. The response carries only the
			// window echo and the page — no count of any kind.
			Expect(rawBody).To(HaveLen(2))
			Expect(rawBody).To(HaveKey("rows"))
			Expect(rawBody).To(HaveKey("window"))

			var body ogenclient.ExecutionHistoryResponse
			Expect(json.Unmarshal(rawBody["rows"], &body.Rows)).To(Succeed())
			Expect(json.Unmarshal(rawBody["window"], &body.Window)).To(Succeed())

			// Assert on this spec's correlations only (the suite DB is
			// shared): the in-window execution appears, the 48h-old one —
			// beyond the 2h effective window — must not.
			owned := map[string]bool{recent.correlationID: true, old.correlationID: true}
			ownedRows := []ogenclient.ExecutionHistoryProjection{}
			for _, row := range body.Rows {
				if owned[row.CorrelationID] {
					ownedRows = append(ownedRows, row)
				}
			}
			Expect(ownedRows).To(HaveLen(1), "the 48h-old execution must fall outside the 2h effective window")
			Expect(ownedRows[0].CorrelationID).To(Equal(recent.correlationID))

			Expect(body.Window.Applied).To(BeTrue())
			Expect(body.Window.Tier1Window).To(Equal("30m0s"))
			Expect(body.Window.Tier2Window).To(Equal("2h0m0s"))
			Expect(body.Window.EffectiveWindow).To(Equal("2h0m0s"))
			Expect(body.Window.Since.IsSet()).To(BeTrue())
			Expect(body.Window.Until.IsSet()).To(BeTrue())
			since := body.Window.Since.Value
			Expect(since).To(BeTemporally("~", now.Add(-2*time.Hour), time.Minute))
		})

		It("IT-DS-2833-030 [BR-AUDIT-005, SI-10]: invalid parameters fail closed with 400 problem+json", func() {
			GinkgoHelper()
			for path, detailPart := range map[string]string{
				"/api/v1/remediation-history/executions?tier1Window=banana":         "tier1Window",
				"/api/v1/remediation-history/executions?limit=0":                    "limit",
				"/api/v1/remediation-history/executions?cursor=%21%21":              "cursor",
				"/api/v1/remediation-history/executions?correlationId=INVALID_NAME": "correlationId",
				// CR-D7 (#4905414532): malformed percent-encoding rejects
				// 400 BEFORE scope selection — the strict RawQuery parse
				// never serves a request whose real content was silently
				// discarded.
				"/api/v1/remediation-history/executions?correlationId=rr-x%2": "malformed query encoding",
			} {
				resp := authedGet(path)
				Expect(resp.StatusCode).To(Equal(http.StatusBadRequest), "path: %s", path)
				Expect(resp.Header.Get("Content-Type")).To(ContainSubstring("application/problem+json"))
				var problem struct {
					Type   string `json:"type"`
					Title  string `json:"title"`
					Status int    `json:"status"`
					Detail string `json:"detail"`
				}
				Expect(json.NewDecoder(resp.Body).Decode(&problem)).To(Succeed())
				Expect(resp.Body.Close()).To(Succeed())
				Expect(problem.Status).To(Equal(400))
				// Fail-closed problem shapes: schema-constrainable params
				// (limit, correlationId pattern) reject at the OpenAPI
				// validation gate with a generic detail; free-form params
				// (duration strings, opaque cursors) reject in the handler
				// with the offending parameter named. Both are 400
				// problem+json fail-closed responses (SI-10).
				Expect(problem.Type).To(SatisfyAny(
					ContainSubstring("invalid-parameter"),
					ContainSubstring("validation-error"),
				), "path: %s", path)
				if strings.Contains(problem.Type, "validation-error") {
					continue
				}
				Expect(problem.Detail).To(ContainSubstring(detailPart), "path: %s", path)
			}
		})

		It("IT-DS-2833-040 [BR-AUDIT-005]: clusterId fleet filter scopes rows to the recorded cluster provenance", func() {
			GinkgoHelper()
			now := time.Now().UTC()

			onClusterA := newLifecycle()
			seedFullChain(onClusterA, executionName(onClusterA, ""), now.Add(-10*time.Minute))

			onClusterB := newLifecycle()
			onClusterB.clusterID = clusterBFleetID
			seedFullChain(onClusterB, executionName(onClusterB, ""), now.Add(-10*time.Minute))

			resp := authedGet("/api/v1/remediation-history/executions?tier1Window=30m&tier2Window=2h&clusterId=" + clusterBFleetID)
			defer resp.Body.Close()
			Expect(resp.StatusCode).To(Equal(http.StatusOK))

			var body ogenclient.ExecutionHistoryResponse
			Expect(json.NewDecoder(resp.Body).Decode(&body)).To(Succeed())

			// Assert on this spec's cluster-b correlation only (suite DB is
			// shared): the cluster-a execution must be excluded by the
			// fleet filter.
			ownedRows := []ogenclient.ExecutionHistoryProjection{}
			for _, row := range body.Rows {
				if row.CorrelationID == onClusterB.correlationID {
					ownedRows = append(ownedRows, row)
				}
			}
			Expect(ownedRows).To(HaveLen(1))
			Expect(ownedRows[0].ClusterID.Value).To(Equal(clusterBFleetID))
		})

		It("IT-DS-2833-050 [BR-AUDIT-005, AU-11]: opaque-cursor pagination pages rows without implying a total", func() {
			GinkgoHelper()
			now := time.Now().UTC()

			// Seed enough executions in ONE lifecycle to exceed one page.
			// #2856: the seeds sit at the newest in-window timestamps so
			// the 5000-event retrieval cap (newest-first; IT-DS-2833-060
			// and IT-DS-2842-070 bulk-seed from parallel processes against
			// this same shared schema) cannot evict their events during
			// this spec's traversal; relative order among the three is
			// preserved. Note: seedFullChain offsets event timestamps
			// past base, so with near-now bases the started/completed
			// events land after the window's `until` bound and each row
			// projects from selection.completed alone — an identity-bearing
			// zero-time row (the IT-DS-2833-090 shape) that sorts last;
			// the spec asserts only reachability and page multiplicity,
			// both unaffected. Timed-row cursor pagination coverage stays
			// via IT-DS-2833-110 and the IT-DS-2842-050 paged spec.
			lc := newLifecycle()
			seedFullChain(lc, executionName(lc, "-1"), now.Add(-3*time.Second))
			seedFullChain(lc, executionName(lc, "-2"), now.Add(-2*time.Second))
			seedFullChain(lc, executionName(lc, "-3"), now.Add(-1*time.Second))

			// Iterate the pagination sequence until all three tracked
			// executions are served (the suite DB is shared, so sibling
			// specs in other parallel ginkgo processes legitimately
			// interleave rows — #2856: the full traversal is not bounded
			// by this spec's own rows, and the cursor walk is monotone
			// over the deterministic sort, so served executions cannot be
			// legitimately re-served). AU-11: the only discoverability
			// mechanism is next_cursor — no total is ever served. The
			// page-count guard below is a runaway-cursor guard, not a
			// correctness bound.
			seenExecutions := map[string]bool{}
			pages := 0
			nextCursor := ""
			for {
				path := "/api/v1/remediation-history/executions?tier1Window=30m&tier2Window=2h&limit=2"
				if nextCursor != "" {
					path += "&cursor=" + nextCursor
				}
				page := authedGet(path)
				Expect(page.StatusCode).To(Equal(http.StatusOK))

				var body ogenclient.ExecutionHistoryResponse
				Expect(json.NewDecoder(page.Body).Decode(&body)).To(Succeed())
				Expect(page.Body.Close()).To(Succeed())
				pages++

				Expect(body.Rows).ToNot(BeEmpty())
				for _, row := range body.Rows {
					if row.CorrelationID == lc.correlationID {
						seenExecutions[row.ExecutionName.Value] = true
					}
				}

				if len(seenExecutions) == 3 {
					// All three tracked executions served; remaining pages are
					// sibling-spec rows.
					break
				}
				if !body.NextCursor.IsSet() {
					break
				}
				nextCursor = body.NextCursor.Value
				Expect(pages).To(BeNumerically("<", 500), "pagination must terminate (runaway cursor or sibling-spec seeding starved the tracked executions)")
			}

			Expect(seenExecutions).To(HaveLen(3), "all three executions must be reachable via cursor pagination")
			Expect(pages).To(BeNumerically(">=", 2), "three executions at limit=2 require more than one page")
		})

		It("IT-DS-2833-110 [BR-AUDIT-005, AU-11, C7-4911065797]: a terminal event landing mid-sequence never re-serves the execution behind its own cursor", func() {
			GinkgoHelper()
			now := time.Now().UTC()

			// C7: the pagination key prefers created_at, and every WFE event
			// family now records the SAME CR creation timestamp (M5 producer
			// fix), so the key is immutable from the first sight of the
			// execution. Before the fix, a start event carried no created_at
			// (key = started_at) and the later terminal event moved the key
			// earlier (created_at = CR creation time), re-serving the row.
			lc := newLifecycle()
			base := now.Add(-10 * time.Minute)
			// created_at round-trips through RFC3339 (second precision) —
			// truncate so the exact-equality assertion below is stable.
			crCreatedAt := base.Truncate(time.Second)
			execName := executionName(lc, "")
			olderName := executionName(lc, "-older")
			startedEvent := func(name string, createdAt time.Time, ts time.Time) {
				GinkgoHelper()
				insertExecutionEvent("workflowexecution.execution.started", "workflowexecution", lc.correlationID, lc.namespace, lc.clusterID,
					map[string]interface{}{
						"event_type":       "workflowexecution.execution.started",
						"workflow_id":      "restart-deployment",
						"workflow_version": "v1.0.0",
						"target_resource":  "prod/Deployment/payment-api",
						"phase":            "Running",
						"container_image":  "ghcr.io/kubernaut/kubectl-actions:v1.28",
						"execution_name":   name,
						"created_at":       createdAt.Format(time.RFC3339),
					}, ts)
			}
			startedEvent(execName, crCreatedAt, base)
			// A second, older execution in the same lifecycle: the page
			// sequence needs more than one row so a cursor is actually
			// minted on page 1.
			startedEvent(olderName, crCreatedAt.Add(-10*time.Minute), base.Add(-10*time.Minute))

			By("Page 1 serves the in-flight execution and mints a cursor")
			path := "/api/v1/remediation-history/executions?correlationId=" + lc.correlationID + "&limit=1"
			first := authedGet(path)
			var firstBody ogenclient.ExecutionHistoryResponse
			Expect(json.NewDecoder(first.Body).Decode(&firstBody)).To(Succeed())
			Expect(first.Body.Close()).To(Succeed())
			Expect(firstBody.Rows).To(HaveLen(1))
			Expect(firstBody.Rows[0].ExecutionName.Value).To(Equal(execName))
			Expect(firstBody.Rows[0].CreatedAt.Value).To(BeTemporally("==", crCreatedAt),
				"the start event carries the CR creation timestamp (M5)")

			By("The execution completes after page 1 — the terminal event carries the SAME CR creation timestamp")
			insertExecutionEvent("workflowexecution.workflow.completed", "workflowexecution", lc.correlationID, lc.namespace, lc.clusterID,
				map[string]interface{}{
					"event_type":       "workflowexecution.workflow.completed",
					"workflow_id":      "restart-deployment",
					"workflow_version": "v1.0.0",
					"target_resource":  "prod/Deployment/payment-api",
					"phase":            "Completed",
					"container_image":  "ghcr.io/kubernaut/kubectl-actions:v1.28",
					"execution_name":   execName,
					"created_at":       crCreatedAt.Format(time.RFC3339),
					"started_at":       base.Format(time.RFC3339),
					"completed_at":     now.Add(-5 * time.Minute).Format(time.RFC3339),
					"duration":         "5m0s",
				}, now.Add(-5*time.Minute))

			By("The continuation skips the already-served execution — its key never moved")
			Expect(firstBody.NextCursor.IsSet()).To(BeTrue())
			second := authedGet(path + "&cursor=" + firstBody.NextCursor.Value)
			var secondBody ogenclient.ExecutionHistoryResponse
			Expect(json.NewDecoder(second.Body).Decode(&secondBody)).To(Succeed())
			Expect(second.Body.Close()).To(Succeed())
			served := map[string]bool{}
			for _, row := range secondBody.Rows {
				served[row.ExecutionName.Value] = true
			}
			Expect(served).To(HaveKeyWithValue(olderName, true),
				"the older execution follows on the continuation page")
			Expect(served).NotTo(HaveKey(execName),
				"an execution whose key is immutable must never reappear behind its own cursor")
		})

		It("IT-DS-2833-060 [BR-AUDIT-005, AU-11, R1-Major-2]: retrieval-cap truncation keeps the NEWEST events and signals events_truncated", func() {
			GinkgoHelper()
			now := time.Now().UTC()

			// A real chain that must still reconstruct from the newest events.
			keep := newLifecycle()
			seedFullChain(keep, executionName(keep, ""), now.Add(-10*time.Minute))

			// Bulk in-window events that exceed the audit-event retrieval cap.
			bulk := newLifecycle()
			insertBulkAssessmentEvents(bulk, 5000, now.Add(-2*time.Second))

			resp := authedGet("/api/v1/remediation-history/executions?tier1Window=30m&tier2Window=2h")
			defer resp.Body.Close()
			Expect(resp.StatusCode).To(Equal(http.StatusOK))

			var body ogenclient.ExecutionHistoryResponse
			Expect(json.NewDecoder(resp.Body).Decode(&body)).To(Succeed())

			By("AU-11: the window echoes the truncation instead of implying completeness")
			Expect(body.Window.EventsTruncated).To(BeTrue(), "more in-window events than the retrieval cap must surface events_truncated")

			By("The NEWEST events were retained: the recent chain still reconstructs")
			kept := 0
			for _, row := range body.Rows {
				if row.CorrelationID == keep.correlationID {
					kept++
					Expect(string(row.LatestPhase.Value)).To(Equal("Completed"),
						"the retained newest events must still reconstruct the terminal phase")
				}
			}
			Expect(kept).To(Equal(1))
		})

		It("IT-DS-2833-070 [BR-AUDIT-005, R1-Major-3]: pagination reaches zero-time marker rows without a 400 cursor", func() {
			GinkgoHelper()
			now := time.Now().UTC()

			// A timed row sorts first; marker-only chains have zero recorded
			// execution times and sort last — the page boundary can fall on
			// them, and the minted cursor must remain decodable. CR-D6
			// (#4905414516): the cursor identity now carries the composite
			// (cluster, namespace, executionName) key; marker rows record no
			// cluster/execution identity, so their zero-time key still
			// separates by correlation alone.
			timed := newLifecycle()
			seedFullChain(timed, executionName(timed, ""), now.Add(-10*time.Minute))

			markerA := newLifecycle()
			seedEMOnlyChain(markerA, now.Add(-1*time.Second))

			markerB := newLifecycle()
			seedEMOnlyChain(markerB, now.Add(-500*time.Millisecond))

			// Flake #2856 (same class as IT-DS-2833-090): this windowed LIST
			// pages over the suite's shared public schema, so sibling specs in
			// other parallel ginkgo processes can concurrently seed in-window
			// rows. A hard 20-page cap let those rows exhaust the traversal
			// before the zero-time marker rows — which sort LAST — were served.
			// Page until NextCursor is unset OR both markers are reached: the
			// cursor walk is monotone over the deterministic sort, so served
			// markers cannot be legitimately re-served and the exactly-once
			// counters stay meaningful. The marker seeds sit at the newest
			// in-window timestamps so the 5000-event retrieval cap (newest-first,
			// IT-DS-2833-060's bulk seed runs in a parallel process) cannot evict
			// their events during this spec's traversal. The 500-page bound is a
			// runaway-cursor guard only.
			reached := map[string]int{}
			nextCursor := ""
			for page := 0; ; page++ {
				if page >= 500 {
					Fail("paged 500 requests without reaching both zero-time marker rows or exhausting the cursor (runaway cursor, or sibling-spec seeding/retrieval-cap eviction starved the marker rows)")
				}
				path := "/api/v1/remediation-history/executions?tier1Window=30m&tier2Window=2h&limit=1"
				if nextCursor != "" {
					path += "&cursor=" + nextCursor
				}
				resp := authedGet(path)
				Expect(resp.StatusCode).To(Equal(http.StatusOK), "page %d: a server-minted cursor must never 400", page)

				var body ogenclient.ExecutionHistoryResponse
				Expect(json.NewDecoder(resp.Body).Decode(&body)).To(Succeed())
				Expect(resp.Body.Close()).To(Succeed())

				for _, row := range body.Rows {
					switch row.CorrelationID {
					case markerA.correlationID, markerB.correlationID:
						reached[row.CorrelationID]++
						Expect(row.ExecutionName.IsSet()).To(BeFalse(), "marker rows carry no execution identity")
					}
				}

				if !body.NextCursor.IsSet() {
					break
				}
				if len(reached) == 2 {
					// Both marker rows served where the deterministic sort places
					// them; remaining pages are sibling-spec rows.
					break
				}
				nextCursor = body.NextCursor.Value
			}

			Expect(reached).To(HaveLen(2), "both zero-time marker rows must be reachable via cursor pagination")
			for _, count := range reached {
				Expect(count).To(Equal(1), "a marker row must be served exactly once across pages")
			}
		})

		It("IT-DS-2833-080 [BR-AUDIT-005, CC7.2, R2-Finding-3]: corrupt event_data flows through skip accounting to honest partial rows", func() {
			GinkgoHelper()
			now := time.Now().UTC()

			// Correlation A: a fully decodable in-flight chain PLUS a
			// workflow.completed row whose event_data is valid JSON but the
			// wrong payload shape — the ogen strict decoder must reject it,
			// the query must count it, and the row must be partial with the
			// per-type marker (never a silently complete row).
			corrupt := newLifecycle()
			insertExecutionEvent("workflowexecution.execution.started", "workflowexecution", corrupt.correlationID, corrupt.namespace, corrupt.clusterID,
				map[string]interface{}{
					"event_type":       "workflowexecution.execution.started",
					"workflow_id":      "restart-deployment",
					"workflow_version": "v1.0.0",
					"target_resource":  "prod/Deployment/payment-api",
					"phase":            "Running",
					"container_image":  "ghcr.io/kubernaut/kubectl-actions:v1.28",
					"execution_name":   executionName(corrupt, ""),
					"created_at":       now.Add(-6 * time.Minute).Format(time.RFC3339),
					"started_at":       now.Add(-6 * time.Minute).Format(time.RFC3339),
				}, now.Add(-6*time.Minute))
			insertExecutionEvent("workflowexecution.workflow.completed", "workflowexecution", corrupt.correlationID, corrupt.namespace, corrupt.clusterID,
				map[string]interface{}{
					// Valid JSON, wrong shape: passes jsonb, fails the strict
					// ogen required-field decoding.
					"unrelated": "shape",
				}, now.Add(-5*time.Minute))

			resp := authedGet("/api/v1/remediation-history/executions?correlationId=" + corrupt.correlationID)
			defer resp.Body.Close()
			Expect(resp.StatusCode).To(Equal(http.StatusOK))

			var body ogenclient.ExecutionHistoryResponse
			Expect(json.NewDecoder(resp.Body).Decode(&body)).To(Succeed())
			Expect(body.Rows).To(HaveLen(1))
			row := body.Rows[0]

			By("The decodable events still project; the corrupt terminal does not fabricate a state")
			Expect(row.ExecutionName.Value).To(Equal(executionName(corrupt, "")))
			Expect(string(row.LatestPhase.Value)).To(Equal("Running"))

			By("The corrupt event type is marked and the row can never be complete")
			dims := map[string]string{}
			for _, mf := range row.MissingFields {
				dims[mf.Dimension] = mf.Reason
			}
			Expect(dims).To(HaveKeyWithValue("workflowexecution.workflow.completed",
				ContainSubstring("1 audit event of this type present in the chain could not be accepted")))
			Expect(string(row.Completeness)).To(Equal("partial"))
			// C7 round 2 (#4913101229/#4913101263): the query-level signal — a
			// skipped WFE event anywhere in the served population flags
			// identity-evidence loss, query-scoped and page-order-independent.
			Expect(body.Window.IdentityLoss).To(BeTrue(), "the corrupt WFE event loses identity evidence for the population")

			By("A chain with ONLY undecodable events still yields its honest marker row")
			skipOnly := newLifecycle()
			insertExecutionEvent("workflowexecution.execution.started", "workflowexecution", skipOnly.correlationID, skipOnly.namespace, skipOnly.clusterID,
				map[string]interface{}{
					"unrelated": "shape",
				}, now.Add(-4*time.Minute))

			resp2 := authedGet("/api/v1/remediation-history/executions?correlationId=" + skipOnly.correlationID)
			defer resp2.Body.Close()
			Expect(resp2.StatusCode).To(Equal(http.StatusOK))

			var body2 ogenclient.ExecutionHistoryResponse
			Expect(json.NewDecoder(resp2.Body).Decode(&body2)).To(Succeed())
			Expect(body2.Rows).To(HaveLen(1))
			markerRow := body2.Rows[0]

			Expect(markerRow.ExecutionName.IsSet()).To(BeFalse(), "no decodable event carries the execution identity")
			skipDims := map[string]string{}
			for _, mf := range markerRow.MissingFields {
				skipDims[mf.Dimension] = mf.Reason
			}
			Expect(skipDims).To(HaveKeyWithValue("workflowexecution.execution.started",
				ContainSubstring("1 audit event of this type present in the chain could not be accepted")))
			// The generic execution_name marker is qualified: the started
			// event exists in the trail, unread (AU-3, R2 Finding 2).
			Expect(skipDims).To(HaveKeyWithValue("execution_name",
				"no decodable workflowexecution.execution.started event read for this window/page"))
			Expect(string(markerRow.Completeness)).To(Equal("partial"))
		})

		It("IT-DS-2833-090 [BR-AUDIT-005, R3-Major, R4-strengthened]: the server's own identity-bearing zero-time cursor re-requests 200, never 400", func() {
			GinkgoHelper()
			now := time.Now().UTC()

			// A timed full chain sorts first; a selection-only chain yields
			// the UT-DS-2833-012 row shape: ExecutionName+Namespace set, no
			// recorded time (the real producer's selection payload carries no
			// created_at) — its zero-time sort key carries identity.
			timed := newLifecycle()
			seedFullChain(timed, executionName(timed, ""), now.Add(-10*time.Minute))

			// TWO identity-only zero-time rows, with DETERMINISTIC names so
			// the tracked identity row is guaranteed NOT to be the last row
			// (R4 Major: with the identity row last, pageExecutionHistoryRows
			// never mints its cursor and the regression guard was vacuous —
			// the reviewer mutation-proved it). CR-D6 (#4905414516): the
			// zero-time tie-break is now the composite key (cluster, then
			// namespace, then execution name); all seeds share cluster
			// "cluster-a" and namespace "prod", so the deterministic
			// execution names remain the operative tie-break —
			// "...-aaa-ident" sorts before "...-zzz-trailing".
			identityOnly := newLifecycle()
			identityExecName := "wfe-2833-90-aaa-ident"
			insertSelectionEvent := func(lc seedLifecycle, name string, ts time.Time) {
				GinkgoHelper()
				insertExecutionEvent("workflowexecution.selection.completed", "workflowexecution", lc.correlationID, lc.namespace, lc.clusterID,
					map[string]interface{}{
						"event_type":       "workflowexecution.selection.completed",
						"workflow_id":      "restart-deployment",
						"workflow_version": "v1.0.0",
						"workflow_name":    "Restart Deployment",
						"target_resource":  "prod/Deployment/payment-api",
						"phase":            "Pending",
						"container_image":  "ghcr.io/kubernaut/kubectl-actions:v1.28",
						"execution_name":   name,
					}, ts)
			}
			insertSelectionEvent(identityOnly, identityExecName, now.Add(-1*time.Second))

			trailing := newLifecycle()
			insertSelectionEvent(trailing, "wfe-2833-90-zzz-trailing", now.Add(-500*time.Millisecond))

			// Pages (limit=1) across the zero-time rows: the page ending on
			// the tracked identity row MINTS its zero-flagged
			// identity-bearing cursor, and the NEXT request decodes it — that
			// re-request is the page that 400s under the rejected mutant
			// (re-added zero-cursor shape rejection); clean code serves 200
			// everywhere and each row exactly once.
			//
			// Flake #2856: this windowed LIST pages over the suite's shared
			// public schema, so sibling specs in other parallel ginkgo
			// processes can concurrently seed rows inside the window. A hard
			// 20-page cap let those rows exhaust the traversal before the
			// tracked identity row was served (servedIdentityRow==0). Instead,
			// page until NextCursor is unset OR both tracked rows have been
			// served: cursor pagination is monotonic over the deterministic
			// composite sort (cluster, namespace, execution name), so once
			// the tracked rows are served, later pages contain only rows
			// sorting after them and cannot legitimately re-serve either one
			// — the exactly-once counters below remain meaningful. The tracked
			// seeds sit at the newest in-window timestamps so the 5000-event
			// retrieval cap (which scans newest-first, IT-DS-2833-060's bulk
			// seed runs in a parallel process against this same schema)
			// cannot evict their events from any page's re-query during
			// this spec's traversal. The
			// 500-page safety bound is a runaway-cursor guard: it should be
			// unreachable under correct code, but if sibling seeding ever
			// starves the tracked rows anyway, failing here is diagnosable
			// rather than a silent truncation.
			servedIdentityRow := 0
			servedTrailingRow := 0
			nextCursor := ""
			for page := 0; ; page++ {
				if page >= 500 {
					Fail("paged 500 requests without serving both tracked zero-time rows or exhausting the cursor (runaway cursor, or sibling-spec seeding/retrieval-cap eviction starved the tracked rows)")
				}
				path := "/api/v1/remediation-history/executions?tier1Window=30m&tier2Window=2h&limit=1"
				if nextCursor != "" {
					path += "&cursor=" + nextCursor
				}
				resp := authedGet(path)
				Expect(resp.StatusCode).To(Equal(http.StatusOK),
					"page %d: the server's own minted cursor must never 400 (R3 Major)", page)

				var body ogenclient.ExecutionHistoryResponse
				Expect(json.NewDecoder(resp.Body).Decode(&body)).To(Succeed())
				Expect(resp.Body.Close()).To(Succeed())

				for _, row := range body.Rows {
					switch row.CorrelationID {
					case identityOnly.correlationID:
						servedIdentityRow++
						Expect(row.ExecutionName.Value).To(Equal(identityExecName))
						Expect(row.Namespace.Value).To(Equal(identityOnly.namespace))
						Expect(row.LatestPhase.IsSet()).To(BeFalse(), "identity-only row: no recorded execution state")
					case trailing.correlationID:
						servedTrailingRow++
					}
				}

				if !body.NextCursor.IsSet() {
					break
				}
				if servedIdentityRow > 0 && servedTrailingRow > 0 {
					// Both tracked rows served exactly where the deterministic
					// sort places them; remaining pages are sibling-spec rows.
					break
				}
				nextCursor = body.NextCursor.Value
			}

			Expect(servedIdentityRow).To(Equal(1), "the identity-bearing zero-time row must be reachable exactly once via its own cursor")
			Expect(servedTrailingRow).To(Equal(1), "the trailing zero-time row must also be served exactly once (cursor path exercised past the identity row)")
		})

		It("IT-DS-2833-100 [BR-AUDIT-005, CC7.2, CR-D5/D6]: fleet — two clusters sharing RR+WFE names return two independent rows; correlation+cluster scopes to one", func() {
			GinkgoHelper()
			now := time.Now().UTC()

			// ONE correlation whose remediation ran on TWO clusters with the
			// SAME WFE name (fleet shape, #4905414516): the composite
			// (cluster, namespace, executionName) identity keys two rows;
			// under the execution-name-only grouping this seed was ONE
			// merged, contradictory chain.
			lc := newLifecycle()
			const fleetExecName = "wfe-2833-fleet-same-name"
			seedFullChain(lc, fleetExecName, now.Add(-10*time.Minute))

			onClusterB := lc
			onClusterB.clusterID = clusterBFleetID
			seedFullChain(onClusterB, fleetExecName, now.Add(-9*time.Minute))

			By("Correlation mode: both cluster copies appear as two independent, error-free rows")
			resp := authedGet("/api/v1/remediation-history/executions?correlationId=" + lc.correlationID)
			defer resp.Body.Close()
			Expect(resp.StatusCode).To(Equal(http.StatusOK))

			var body ogenclient.ExecutionHistoryResponse
			Expect(json.NewDecoder(resp.Body).Decode(&body)).To(Succeed())

			ownedRows := []ogenclient.ExecutionHistoryProjection{}
			for _, row := range body.Rows {
				if row.CorrelationID == lc.correlationID {
					ownedRows = append(ownedRows, row)
				}
			}
			Expect(ownedRows).To(HaveLen(2), "two clusters x same execution name = two rows")
			byCluster := map[string]ogenclient.ExecutionHistoryProjection{}
			for _, row := range ownedRows {
				Expect(row.Error.IsSet()).To(BeFalse(), "distinct clusters are distinct executions, never one contradictory chain")
				Expect(row.ExecutionName.Value).To(Equal(fleetExecName))
				Expect(string(row.LatestPhase.Value)).To(Equal("Completed"))
				byCluster[row.ClusterID.Value] = row
			}
			Expect(byCluster).To(HaveLen(2))
			Expect(byCluster).To(HaveKey("cluster-a"))
			Expect(byCluster).To(HaveKey(clusterBFleetID))

			By("CR-D5: correlation mode applies the clusterId predicate — exact+cluster scopes to the one copy")
			scoped := authedGet("/api/v1/remediation-history/executions?correlationId=" + lc.correlationID + "&clusterId=" + clusterBFleetID)
			defer scoped.Body.Close()
			Expect(scoped.StatusCode).To(Equal(http.StatusOK))

			var scopedBody ogenclient.ExecutionHistoryResponse
			Expect(json.NewDecoder(scoped.Body).Decode(&scopedBody)).To(Succeed())
			scopedOwned := []ogenclient.ExecutionHistoryProjection{}
			for _, row := range scopedBody.Rows {
				if row.CorrelationID == lc.correlationID {
					scopedOwned = append(scopedOwned, row)
				}
			}
			Expect(scopedOwned).To(HaveLen(1), "the clusterId predicate filters the same-name cluster-a copy out")
			Expect(scopedOwned[0].ClusterID.Value).To(Equal(clusterBFleetID))
		})

		It("IT-DS-2842-010 [BR-AUDIT-005, CC7.2, AU-11]: name-keyed mode resolves ONE execution's complete row across correlations — no window, no scan", func() {
			GinkgoHelper()
			now := time.Now().UTC()

			// Two lifecycles: the named target lands OUTSIDE any realistic
			// tier-1/tier-2 window (older than the 2160h default) to prove
			// keyed mode is UNBOUNDED like correlation mode — a regression
			// that applied the window would drop the target and fail
			// HaveLen(1); lc2 carries a different name INSIDE the window as
			// the name-exclusion control (CodeRabbit #2842 F4).
			lc1 := newLifecycle()
			target := executionName(lc1, "-target")
			seedFullChain(lc1, target, now.Add(-2200*time.Hour))
			lc2 := newLifecycle()
			seedFullChain(lc2, executionName(lc2, ""), now.Add(-2000*time.Hour))

			resp := authedGet("/api/v1/remediation-history/executions?executionId=" + target)
			defer resp.Body.Close()
			Expect(resp.StatusCode).To(Equal(http.StatusOK))

			var body ogenclient.ExecutionHistoryResponse
			Expect(json.NewDecoder(resp.Body).Decode(&body)).To(Succeed())
			Expect(body.Rows).To(HaveLen(1), "only the named execution's row is served")
			row := body.Rows[0]
			Expect(row.ExecutionName.Value).To(Equal(target))
			Expect(row.CorrelationID).To(Equal(lc1.correlationID))
			Expect(string(row.LatestPhase.Value)).To(Equal("Completed"))
			Expect(row.Error.IsSet()).To(BeFalse())
			By("The whole correlation chain fed reconstruction: verification dimensions are present")
			Expect(row.Verification.IsSet()).To(BeTrue())
			Expect(row.Verification.Value.ComponentAssessments).To(HaveLen(3), "the RO/EM verification events (no execution_name) stayed in scope")
			Expect(body.Window.Applied).To(BeFalse(), "keyed mode is unbounded — no window is claimed (AU-11)")
			Expect(body.Window.EventsTruncated).To(BeFalse())

			By("A name absent from every correlation is a confirmed empty keyed read")
			gone := authedGet("/api/v1/remediation-history/executions?executionId=wfe-2842-no-such-execution")
			defer gone.Body.Close()
			Expect(gone.StatusCode).To(Equal(http.StatusOK))
			var goneBody ogenclient.ExecutionHistoryResponse
			Expect(json.NewDecoder(gone.Body).Decode(&goneBody)).To(Succeed())
			Expect(goneBody.Rows).To(BeEmpty())
			Expect(goneBody.Window.Applied).To(BeFalse())
		})

		It("IT-DS-2842-020 [BR-AUDIT-005, AC-4]: keyed mode composes the clusterId fleet scope and the correlation composition", func() {
			GinkgoHelper()
			now := time.Now().UTC()

			// One correlation, two clusters, one shared execution name.
			lc := newLifecycle()
			const fleetExecName = "wfe-2842-fleet-same-name"
			seedFullChain(lc, fleetExecName, now.Add(-10*time.Minute))
			onClusterB := lc
			onClusterB.clusterID = clusterBFleetID
			seedFullChain(onClusterB, fleetExecName, now.Add(-9*time.Minute))

			By("Keyed without cluster: both same-name copies are served")
			resp := authedGet("/api/v1/remediation-history/executions?executionId=" + fleetExecName)
			defer resp.Body.Close()
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			var body ogenclient.ExecutionHistoryResponse
			Expect(json.NewDecoder(resp.Body).Decode(&body)).To(Succeed())
			Expect(body.Rows).To(HaveLen(2))
			clusters := map[string]bool{}
			for _, row := range body.Rows {
				Expect(row.ExecutionName.Value).To(Equal(fleetExecName))
				clusters[row.ClusterID.Value] = true
			}
			Expect(clusters).To(HaveLen(2), "the same name on two clusters resolves as two independent rows")

			By("Keyed + clusterId: only the named cluster's copy is served")
			scoped := authedGet("/api/v1/remediation-history/executions?executionId=" + fleetExecName + "&clusterId=" + clusterBFleetID)
			defer scoped.Body.Close()
			Expect(scoped.StatusCode).To(Equal(http.StatusOK))
			var scopedBody ogenclient.ExecutionHistoryResponse
			Expect(json.NewDecoder(scoped.Body).Decode(&scopedBody)).To(Succeed())
			Expect(scopedBody.Rows).To(HaveLen(1))
			Expect(scopedBody.Rows[0].ClusterID.Value).To(Equal(clusterBFleetID))
			// #2842: the row-qualified score rides the wire with the row.
			Expect(scopedBody.Rows[0].Verification.Value.Effectiveness.IsSet()).To(BeTrue())
			Expect(scopedBody.Rows[0].Verification.Value.Effectiveness.Value.Score.Value).To(BeNumerically("~", 0.815, 1e-9))
			Expect(scopedBody.Rows[0].Verification.Value.Effectiveness.Value.AssessmentStatus).To(Equal("Full"))

			By("Keyed + correlationId: the chain read stays correlation-exact and only the named row is served")
			composed := authedGet("/api/v1/remediation-history/executions?executionId=" + fleetExecName + "&correlationId=" + lc.correlationID)
			defer composed.Body.Close()
			Expect(composed.StatusCode).To(Equal(http.StatusOK))
			var composedBody ogenclient.ExecutionHistoryResponse
			Expect(json.NewDecoder(composed.Body).Decode(&composedBody)).To(Succeed())
			Expect(composedBody.Rows).To(HaveLen(2), "both same-name rows of the correlation carry the name; the filter keeps them")
			for _, row := range composedBody.Rows {
				Expect(row.ExecutionName.Value).To(Equal(fleetExecName))
			}
		})

		It("IT-DS-2842-040 [BR-AUDIT-005, CC7.2, AC-4]: each fleet cluster's row carries its OWN cluster-qualified effectiveness score", func() {
			GinkgoHelper()
			now := time.Now().UTC()

			// Two clusters sharing the RR+WFE name, each with its OWN
			// health evidence (different scores): the row-qualified score
			// must derive from each row's provenance slice — cross-cluster
			// pollution is structurally impossible.
			lc := newLifecycle()
			const fleetExecName = "wfe-2842-score-fleet"
			seedCluster := func(clusterID string, score float64, base time.Time) {
				// Real producer shape (fixture ground-truth fidelity, AGENTS.md):
				// the strict ogen decoder + Validate() require the payload's
				// schema-required fields; the shapes mirror seedFullChain's
				// execution.started and health.assessed seeds.
				insertExecutionEvent("workflowexecution.execution.started", "workflowexecution", lc.correlationID, "prod", clusterID,
					map[string]interface{}{
						"event_type":       "workflowexecution.execution.started",
						"workflow_id":      "restart-deployment",
						"workflow_version": "v1.0.0",
						"target_resource":  "prod/Deployment/payment-api",
						"phase":            "Running",
						"container_image":  "ghcr.io/kubernaut/kubectl-actions:v1.28",
						"execution_name":   fleetExecName,
						"created_at":       base.Format(time.RFC3339),
					}, base)
				insertExecutionEvent("effectiveness.health.assessed", "effectiveness", lc.correlationID, "prod", clusterID,
					map[string]interface{}{
						"event_type":     "effectiveness.health.assessed",
						"correlation_id": lc.correlationID,
						"namespace":      "prod",
						"component":      "health",
						"assessed":       true,
						"score":          score,
					}, base.Add(time.Minute))
			}
			seedCluster("cluster-a", 0.9, now.Add(-10*time.Minute))
			seedCluster(clusterBFleetID, 0.1, now.Add(-9*time.Minute))

			resp := authedGet("/api/v1/remediation-history/executions?executionId=" + fleetExecName)
			defer resp.Body.Close()
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			var body ogenclient.ExecutionHistoryResponse
			Expect(json.NewDecoder(resp.Body).Decode(&body)).To(Succeed())
			Expect(body.Rows).To(HaveLen(2))

			scores := map[string]float64{}
			for _, row := range body.Rows {
				eff := row.Verification.Value.Effectiveness
				Expect(eff.IsSet()).To(BeTrue(), "each cluster's row carries its own score")
				Expect(eff.Value.AssessmentStatus).To(Equal("in_progress"))
				Expect(eff.Value.ComputedAt.IsZero()).To(BeFalse())
				scores[row.ClusterID.Value] = eff.Value.Score.Value
			}
			Expect(scores["cluster-a"]).To(BeNumerically("~", 0.9, 1e-9))
			Expect(scores[clusterBFleetID]).To(BeNumerically("~", 0.1, 1e-9),
				"the cluster-b row must reflect cluster-b's OWN evidence — a cluster-a score must never leak in")
		})

		It("IT-DS-2842-050 [BR-AUDIT-005, AU-11, review-2842-B3]: a keyed read pages across same-name rows without bounds on the cursor and window.applied=false on every page", func() {
			GinkgoHelper()
			now := time.Now().UTC()

			// Three correlations each carrying a same-name execution: the
			// keyed read must page them newest-first with the standard
			// opaque cursor, minted WITHOUT window bounds (keyed mode is
			// unbounded), and never imply a total.
			seededCorrelations := make([]string, 0, 3)
			for i := 0; i < 3; i++ {
				lc := newLifecycle()
				seededCorrelations = append(seededCorrelations, lc.correlationID)
				seedFullChain(lc, "wfe-2842-paged", now.Add(-time.Duration(10-i)*time.Minute))
			}

			path := "/api/v1/remediation-history/executions?executionId=wfe-2842-paged&limit=2"
			resp := authedGet(path)
			defer resp.Body.Close()
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			var first ogenclient.ExecutionHistoryResponse
			Expect(json.NewDecoder(resp.Body).Decode(&first)).To(Succeed())
			Expect(first.Rows).To(HaveLen(2))
			Expect(first.Window.Applied).To(BeFalse(), "keyed mode claims no window on page 1 (AU-11)")
			Expect(first.NextCursor.Set).To(BeTrue(), "more same-name rows exist — a continuation is minted")

			resp2 := authedGet(path + "&cursor=" + first.NextCursor.Value)
			defer resp2.Body.Close()
			Expect(resp2.StatusCode).To(Equal(http.StatusOK))
			var second ogenclient.ExecutionHistoryResponse
			Expect(json.NewDecoder(resp2.Body).Decode(&second)).To(Succeed())
			Expect(second.Rows).To(HaveLen(1), "the third same-name row serves on the continuation page")
			Expect(second.Window.Applied).To(BeFalse())
			Expect(second.NextCursor.Set).To(BeFalse(), "no more rows — no continuation")

			By("The served population is exactly the named execution across the seeded correlations, newest-first")
			served := append(append([]ogenclient.ExecutionHistoryProjection{}, first.Rows...), second.Rows...)
			Expect(served).To(HaveLen(3))
			correlations := make([]string, 0, 3)
			for _, row := range served {
				Expect(row.ExecutionName.Value).To(Equal("wfe-2842-paged"))
				correlations = append(correlations, row.CorrelationID)
			}
			Expect(correlations).To(ConsistOf(seededCorrelations))
			// Precision (review round 3, D1): the seeds land at -10/-9/-8
			// minutes, so newest-first is an ORDERED claim — pin the exact
			// sequence, not just distinctness.
			Expect(correlations).To(Equal([]string{
				seededCorrelations[2], seededCorrelations[1], seededCorrelations[0],
			}), "newest-first: the -8m correlation serves first, the -10m one last")

			By("The minted continuation cursor carries no window bounds (keyed mode is unbounded)")
			decoded, err := base64.RawURLEncoding.DecodeString(first.NextCursor.Value)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(decoded)).NotTo(ContainSubstring(`"s":`), "no Since bound on a keyed-mode cursor")
			Expect(string(decoded)).NotTo(ContainSubstring(`"u":`), "no Until bound on a keyed-mode cursor")
		})

		It("IT-DS-2842-060 [BR-AUDIT-005, AU-3, CodeRabbit-2842-F3]: a lost-identity correlation stays in the keyed candidate set and fails the miss closed via identity_loss", func() {
			GinkgoHelper()
			now := time.Now().UTC()

			// A correlation whose ONLY WFE event decodes with an EMPTY
			// execution_name (schema-required but not minLength-bound): the
			// arm-2 subquery keeps it in the candidate set, the unnamed row
			// is projected and filtered, and the miss discloses the
			// unattributable identity — never a confirmed absence.
			unnamed := newLifecycle()
			insertExecutionEvent("workflowexecution.execution.started", "workflowexecution", unnamed.correlationID, "prod", "cluster-a",
				map[string]interface{}{
					"event_type":       "workflowexecution.execution.started",
					"workflow_id":      "restart-deployment",
					"workflow_version": "v1.0.0",
					"target_resource":  "prod/Deployment/payment-api",
					"phase":            "Running",
					"container_image":  "ghcr.io/kubernaut/kubectl-actions:v1.28",
					"execution_name":   "",
					"created_at":       now.Add(-10 * time.Minute).Format(time.RFC3339),
				}, now.Add(-10*time.Minute))

			resp := authedGet("/api/v1/remediation-history/executions?executionId=wfe-2842-no-such-name")
			defer resp.Body.Close()
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			var body ogenclient.ExecutionHistoryResponse
			Expect(json.NewDecoder(resp.Body).Decode(&body)).To(Succeed())
			Expect(body.Rows).To(BeEmpty(), "the unnamed row cannot match a keyed read")
			Expect(body.Window.IdentityLoss).To(BeTrue(),
				"the candidate population carries execution identity evidence that cannot be attributed — the miss must be UNPROVABLE, never a confirmed not_found (AU-3)")

			By("The same correlation does not poison a found read: a named match elsewhere still serves")
			named := newLifecycle()
			seedFullChain(named, "wfe-2842-named-sibling", now.Add(-5*time.Minute))
			found := authedGet("/api/v1/remediation-history/executions?executionId=wfe-2842-named-sibling")
			defer found.Body.Close()
			Expect(found.StatusCode).To(Equal(http.StatusOK))
			var foundBody ogenclient.ExecutionHistoryResponse
			Expect(json.NewDecoder(found.Body).Decode(&foundBody)).To(Succeed())
			Expect(foundBody.Rows).To(HaveLen(1))
			Expect(foundBody.Rows[0].ExecutionName.Value).To(Equal("wfe-2842-named-sibling"))
		})

		It("IT-DS-2842-070 [BR-AUDIT-005, AU-11, CodeRabbit-2842-F3]: bulk unnamed noise cannot starve a recent named target under the retrieval cap", func() {
			GinkgoHelper()
			now := time.Now().UTC()

			// A recent named target, plus ONE correlation carrying at least
			// cap-many unnamed (decode-failing, execution_name-absent) WFE
			// events older than the target: arm 2 admits the noise
			// correlation, the 5000-event cap cuts it, and newest-first
			// ordering still serves the target — with events_truncated=true
			// so the page never claims completeness (AU-11).
			target := newLifecycle()
			targetName := executionName(target, "")
			seedFullChain(target, targetName, now.Add(-5*time.Minute))

			noise := newLifecycle()
			payloadJSON, err := json.Marshal(map[string]interface{}{
				// Real producer shape MINUS execution_name: the strict ogen
				// decoder rejects the payload (execution_name is
				// schema-required), so every row is a skip — the NULL-name
				// arm-2 population.
				"event_type":       "workflowexecution.execution.started",
				"workflow_id":      "restart-deployment",
				"workflow_version": "v1.0.0",
				"target_resource":  "prod/Deployment/payment-api",
				"phase":            "Running",
				"container_image":  "ghcr.io/kubernaut/kubectl-actions:v1.28",
			})
			Expect(err).NotTo(HaveOccurred())

			const noiseCount = 5000 // == executionHistoryEventsCap
			ids := make([]string, noiseCount)
			dates := make([]string, noiseCount)
			stamps := make([]time.Time, noiseCount)
			for i := 0; i < noiseCount; i++ {
				ids[i] = uuid.New().String()
				stamps[i] = now.Add(-6 * time.Minute).Add(-time.Duration(i) * time.Second)
				dates[i] = stamps[i].Format("2006-01-02")
			}
			_, err = db.ExecContext(testCtx, `INSERT INTO audit_events (
					event_id, event_date, event_timestamp, event_type, event_version,
					event_category, event_action, event_outcome, correlation_id,
					resource_type, resource_id, actor_id, actor_type,
					retention_days, is_sensitive, event_data, namespace, cluster_id
				)
				SELECT s.id::uuid, s.d::date, s.ts, 'workflowexecution.execution.started', '1.0',
					'workflowexecution', 'create', 'success', $1,
					'test', 'test', 'system', 'service',
					2555, false, $2::jsonb, $3, $4
				FROM unnest($5::text[], $6::text[], $7::timestamptz[]) AS s(id, d, ts)`,
				noise.correlationID, payloadJSON, noise.namespace, noise.clusterID, ids, dates, stamps)
			Expect(err).NotTo(HaveOccurred())

			resp := authedGet("/api/v1/remediation-history/executions?executionId=" + targetName)
			defer resp.Body.Close()
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			var body ogenclient.ExecutionHistoryResponse
			Expect(json.NewDecoder(resp.Body).Decode(&body)).To(Succeed())
			Expect(body.Rows).To(HaveLen(1), "newest-first ordering keeps the recent named target readable above the older noise")
			Expect(body.Rows[0].ExecutionName.Value).To(Equal(targetName))
			Expect(body.Window.EventsTruncated).To(BeTrue(),
				"the cap cut the noise mid-population — the page must never claim completeness (AU-11)")
			Expect(body.Window.IdentityLoss).To(BeTrue(), "the unread noise carries unattributable identity evidence")
		})

		It("IT-DS-2842-080 [BR-AUDIT-005, AU-3, CodeRabbit-r4]: window-excluded identity evidence withholds wildcard scores in the windowed LIST", func() {
			GinkgoHelper()
			now := time.Now().UTC()

			// CodeRabbit r4 counterexample: WFE B (cluster-b/prod) BEFORE the
			// window, WFE A (cluster-a/prod) inside, and B's namespace-only
			// health 0.9 inside. The windowed read projects only A with no
			// uncertainty signal — pre-fix it published B's score on A; the
			// unbounded correlation read saw B and withheld as ambiguous.
			lc := newLifecycle()
			const execB = "wfe-2842-window-sibling"
			insertExecutionEvent("workflowexecution.execution.started", "workflowexecution", lc.correlationID, "prod", "cluster-b",
				map[string]interface{}{
					"event_type":       "workflowexecution.execution.started",
					"workflow_id":      "restart-deployment",
					"workflow_version": "v1.0.0",
					"target_resource":  "prod/Deployment/payment-api",
					"phase":            "Running",
					"container_image":  "ghcr.io/kubernaut/kubectl-actions:v1.28",
					"execution_name":   execB,
					"created_at":       now.Add(-20 * time.Minute).Format(time.RFC3339),
				}, now.Add(-20*time.Minute))
			insertExecutionEvent("workflowexecution.workflow.completed", "workflowexecution", lc.correlationID, "prod", "cluster-b",
				map[string]interface{}{
					"event_type":       "workflowexecution.workflow.completed",
					"workflow_id":      "restart-deployment",
					"workflow_version": "v1.0.0",
					"target_resource":  "prod/Deployment/payment-api",
					"phase":            "Completed",
					"container_image":  "ghcr.io/kubernaut/kubectl-actions:v1.28",
					"execution_name":   execB,
					"started_at":       now.Add(-20 * time.Minute).Format(time.RFC3339),
					"completed_at":     now.Add(-18 * time.Minute).Format(time.RFC3339),
					"duration":         "2m0s",
				}, now.Add(-18*time.Minute))
			// A lands inside a narrow window; B's events sit outside the
			// LOWER bound. The effective LIST bound is the tier-2 window
			// alone (tier1Window is validated but not applied as a row
			// filter): tier2Window=10m → Since = now-10m excludes B
			// (-18m/-20m) and includes A (-5m/-3m) plus the health
			// observation (-2m).
			const execA = "wfe-2842-window-target"
			insertExecutionEvent("workflowexecution.execution.started", "workflowexecution", lc.correlationID, "prod", "cluster-a",
				map[string]interface{}{
					"event_type":       "workflowexecution.execution.started",
					"workflow_id":      "restart-deployment",
					"workflow_version": "v1.0.0",
					"target_resource":  "prod/Deployment/payment-api",
					"phase":            "Running",
					"container_image":  "ghcr.io/kubernaut/kubectl-actions:v1.28",
					"execution_name":   execA,
					"created_at":       now.Add(-5 * time.Minute).Format(time.RFC3339),
				}, now.Add(-5*time.Minute))
			insertExecutionEvent("workflowexecution.workflow.completed", "workflowexecution", lc.correlationID, "prod", "cluster-a",
				map[string]interface{}{
					"event_type":       "workflowexecution.workflow.completed",
					"workflow_id":      "restart-deployment",
					"workflow_version": "v1.0.0",
					"target_resource":  "prod/Deployment/payment-api",
					"phase":            "Completed",
					"container_image":  "ghcr.io/kubernaut/kubectl-actions:v1.28",
					"execution_name":   execA,
					"started_at":       now.Add(-5 * time.Minute).Format(time.RFC3339),
					"completed_at":     now.Add(-3 * time.Minute).Format(time.RFC3339),
					"duration":         "2m0s",
				}, now.Add(-3*time.Minute))
			// The namespace-only health observation (B's, but attributable
			// to either execution through the cluster wildcard) lands INSIDE
			// the window.
			insertExecutionEvent("effectiveness.health.assessed", "effectiveness", lc.correlationID, "prod", "",
				map[string]interface{}{
					"event_type":     "effectiveness.health.assessed",
					"correlation_id": lc.correlationID,
					"namespace":      "prod",
					"component":      "health",
					"assessed":       true,
					"score":          0.9,
				}, now.Add(-2*time.Minute))

			By("Windowed LIST (tier2Window=10m excludes B): the score is withheld on A — the window hid a sibling")
			resp := authedGet("/api/v1/remediation-history/executions?tier1Window=5m&tier2Window=10m")
			defer resp.Body.Close()
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			var body ogenclient.ExecutionHistoryResponse
			Expect(json.NewDecoder(resp.Body).Decode(&body)).To(Succeed())
			ownedRows := []ogenclient.ExecutionHistoryProjection{}
			for _, row := range body.Rows {
				if row.CorrelationID == lc.correlationID {
					ownedRows = append(ownedRows, row)
				}
			}
			Expect(ownedRows).To(HaveLen(1), "only A is inside the window")
			Expect(ownedRows[0].ExecutionName.Value).To(Equal(execA))
			Expect(ownedRows[0].Verification.Value.Effectiveness.IsSet()).To(BeFalse(),
				"the window-excluded sibling B may own the ns-only health observation (CodeRabbit r4)")
			markerFound := false
			for _, mf := range ownedRows[0].MissingFields {
				if mf.Dimension == "effectiveness" {
					Expect(mf.Reason).To(ContainSubstring("cannot be uniquely confirmed"))
					markerFound = true
				}
			}
			Expect(markerFound).To(BeTrue())

			By("Correlation mode (unbounded) reads B too: the same evidence withholds as multi-group partial")
			corr := authedGet("/api/v1/remediation-history/executions?correlationId=" + lc.correlationID)
			defer corr.Body.Close()
			var corrBody ogenclient.ExecutionHistoryResponse
			Expect(json.NewDecoder(corr.Body).Decode(&corrBody)).To(Succeed())
			corrOwned := []ogenclient.ExecutionHistoryProjection{}
			for _, row := range corrBody.Rows {
				if row.CorrelationID == lc.correlationID {
					corrOwned = append(corrOwned, row)
				}
			}
			Expect(corrOwned).To(HaveLen(2), "both executions read unbounded")
			for _, row := range corrOwned {
				Expect(row.Verification.Value.Effectiveness.IsSet()).To(BeFalse(),
					"list and detail agree: the observation has no provable owner")
			}

			By("Control: a fully-qualified single-execution chain keeps its score (its WFE identity events are all in-window; uncertainty alone never withholds)")
			control := newLifecycle()
			seedFullChain(control, executionName(control, ""), now.Add(-5*time.Minute))
			ctrlResp := authedGet("/api/v1/remediation-history/executions?tier1Window=5m&tier2Window=10m")
			defer ctrlResp.Body.Close()
			var ctrlBody ogenclient.ExecutionHistoryResponse
			Expect(json.NewDecoder(ctrlResp.Body).Decode(&ctrlBody)).To(Succeed())
			for _, row := range ctrlBody.Rows {
				if row.CorrelationID == control.correlationID {
					Expect(row.Verification.Value.Effectiveness.IsSet()).To(BeTrue(),
						"a fully-read chain with complete provenance publishes its score")
					Expect(row.Verification.Value.Effectiveness.Value.Score.Value).To(BeNumerically("~", 0.815, 1e-9))
				}
			}
		})

		It("IT-DS-2842-030 [BR-AUDIT-005, SI-10]: a malformed executionId fails closed 400 problem+json before any query", func() {
			GinkgoHelper()
			// The OpenAPI validation middleware (SI-11: raw schema errors are
			// logged, not exposed) rejects pattern/maxLength violations
			// before the handler; the handler-level validation messages are
			// pinned by UT-DS-2842-004. Both must be 400 problem+json.
			for _, raw := range []string{
				"executionId=INVALID_NAME",
				"executionId=" + strings.Repeat("w", 254),
			} {
				resp := authedGet("/api/v1/remediation-history/executions?" + raw)
				body, readErr := io.ReadAll(resp.Body)
				Expect(readErr).NotTo(HaveOccurred(), "a failed body read must not masquerade as a passing validation check")
				Expect(resp.Body.Close()).To(Succeed())
				Expect(resp.StatusCode).To(Equal(http.StatusBadRequest))
				Expect(resp.Header.Get("Content-Type")).To(ContainSubstring("application/problem+json"))
				Expect(string(body)).To(ContainSubstring("validation"))
			}
		})
	})
