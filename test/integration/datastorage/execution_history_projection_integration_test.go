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
//	IT-DS-2833-020 windowed LIST bounds rows and echoes served bounds (AU-11)
//	IT-DS-2833-030 invalid parameters fail closed with 400 problem+json (SI-10)
//	IT-DS-2833-040 clusterId fleet filter scopes rows (Issue #1802)
//	IT-DS-2833-050 opaque-cursor pagination pages rows without a total
//
// Infrastructure: real PostgreSQL from suite_test.go (db, logger) plus an
// in-process DataStorage server over httptest (the production dispatch path:
// chi route registered in server_routes.go).
package datastorage

import (
	"context"
	"encoding/json"
	"fmt"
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
	"github.com/jordigilh/kubernaut/pkg/shared/auth"
)

var _ = Describe("BR-AUDIT-005: execution-history projection integration tests (#2833 Milestone B)",
	Label("integration", "execution-history"), func() {
		var (
			ts      *httptest.Server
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

			const testToken = "it-2833-token"
			const testUser = "system:serviceaccount:datastorage-test:it-2833"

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

			srv, err := server.NewServer(server.ServerDeps{
				DBConnStr:     dbConnStr,
				RedisAddr:     fmt.Sprintf("%s:%s", redisHost, redisPort),
				RedisPassword: "",
				Logger:        logger,
				AppConfig:     appCfg,
				ServerConfig: &server.Config{
					Port:         18099,
					ReadTimeout:  30 * time.Second,
					WriteTimeout: 30 * time.Second,
					TLS:          datastorageIntegrationTLSConfig(),
				},
				DLQMaxLen: 100,
				Authenticator: &auth.MockAuthenticator{
					ValidUsers: map[string]string{
						testToken: testUser,
					},
				},
				Authorizer: &auth.MockAuthorizer{
					AllowedUsers: map[string]bool{
						testUser: true,
					},
				},
				AuthNamespace: "datastorage-test",
			})
			Expect(err).ToNot(HaveOccurred())
			ts = httptest.NewServer(srv.Handler())
		})

		AfterEach(func() {
			if ts != nil {
				ts.Close()
			}
			// The specs share the public schema; the windowed LIST specs must
			// not observe rows seeded by sibling specs, so each spec removes
			// the audit events it inserted.
			for _, correlationID := range seeded {
				_, err := db.ExecContext(context.Background(),
					"DELETE FROM audit_events WHERE correlation_id = $1", correlationID)
				Expect(err).ToNot(HaveOccurred())
			}
		})

		authedGet := func(path string) *http.Response {
			GinkgoHelper()
			req, err := http.NewRequest(http.MethodGet, ts.URL+path, nil)
			ExpectWithOffset(1, err).ToNot(HaveOccurred())
			req.Header.Set("Authorization", "Bearer it-2833-token")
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
					"event_type":       "workflowexecution.execution.started",
					"workflow_id":      "restart-deployment",
					"workflow_version": "v1.0.0",
					"target_resource":  "prod/Deployment/payment-api",
					"phase":            "Running",
					"container_image":  "ghcr.io/kubernaut/kubectl-actions:v1.28",
					"execution_name":   execName,
					"created_at":       base.Format(time.RFC3339),
					"started_at":       base.Add(time.Minute).Format(time.RFC3339),
				}, base.Add(time.Minute))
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
				}, base.Add(2*time.Minute))
			insertExecutionEvent("workflowexecution.workflow.completed", "workflowexecution", lc.correlationID, lc.namespace, lc.clusterID,
				map[string]interface{}{
					"event_type":       "workflowexecution.workflow.completed",
					"workflow_id":      "restart-deployment",
					"workflow_version": "v1.0.0",
					"target_resource":  "prod/Deployment/payment-api",
					"phase":            "Completed",
					"container_image":  "ghcr.io/kubernaut/kubectl-actions:v1.28",
					"execution_name":   execName,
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
			insertExecutionEvent("orchestrator.lifecycle.verification_completed", "remediation", lc.correlationID, lc.namespace, lc.clusterID,
				map[string]interface{}{
					"event_type":  "orchestrator.lifecycle.verification_completed",
					"rr_name":     lc.correlationID,
					"namespace":   lc.namespace,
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
					"reason":         "full",
					"signal_name":    "HighCPUUsage",
					"completed_at":   base.Add(7 * time.Minute).Format(time.RFC3339),
				}, base.Add(7*time.Minute))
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
			Expect(row.PhaseHistory).To(HaveLen(3))
			Expect(string(row.PhaseHistory[0].Phase)).To(Equal("Running"))
			Expect(string(row.PhaseHistory[1].Phase)).To(Equal("Cancelling"))
			Expect(string(row.PhaseHistory[1].PreviousPhase.Value)).To(Equal("Running"))
			Expect(row.Duration.Value).To(Equal("3m0s"))

			// AU-3: verification dimensions from the EM/RO chain.
			Expect(row.Verification.IsSet()).To(BeTrue())
			v := row.Verification.Value
			Expect(string(v.EaPhase.Value)).To(Equal("Completed"))
			Expect(v.AssessmentReason.Value).To(Equal("full"))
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
			Expect(body.NextCursor.IsSet()).To(BeFalse())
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
			onClusterB.clusterID = "cluster-b"
			seedFullChain(onClusterB, executionName(onClusterB, ""), now.Add(-10*time.Minute))

			resp := authedGet("/api/v1/remediation-history/executions?tier1Window=30m&tier2Window=2h&clusterId=cluster-b")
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
			Expect(ownedRows[0].ClusterID.Value).To(Equal("cluster-b"))
		})

		It("IT-DS-2833-050 [BR-AUDIT-005, AU-11]: opaque-cursor pagination pages rows without implying a total", func() {
			GinkgoHelper()
			now := time.Now().UTC()

			// Seed enough executions in ONE lifecycle to exceed one page.
			lc := newLifecycle()
			seedFullChain(lc, executionName(lc, "-1"), now.Add(-30*time.Minute))
			seedFullChain(lc, executionName(lc, "-2"), now.Add(-20*time.Minute))
			seedFullChain(lc, executionName(lc, "-3"), now.Add(-10*time.Minute))

			// Iterate the whole pagination sequence (the suite DB is shared,
			// so other correlations' rows may interleave; count only this
			// spec's lifecycle). AU-11: the only discoverability mechanism
			// is next_cursor — no total is ever served.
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

				if !body.NextCursor.IsSet() {
					break
				}
				nextCursor = body.NextCursor.Value
				Expect(pages).To(BeNumerically("<", 10), "pagination must terminate")
			}

			Expect(seenExecutions).To(HaveLen(3), "all three executions must be reachable via cursor pagination")
			Expect(pages).To(BeNumerically(">=", 2), "three executions at limit=2 require more than one page")
		})
	})
