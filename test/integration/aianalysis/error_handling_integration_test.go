/*
Copyright 2025 Jordi Gil.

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

// Package aianalysis contains integration tests for AIAnalysis error handling.
//
// Business Requirements:
// - BR-AI-009: Error handling and recovery
// - BR-AI-050: Error audit trail completeness
//
// Test Strategy:
// - Tests BUSINESS LOGIC that emits audit events (not direct audit store calls)
// - Uses real DataStorage API for audit verification
// - Follows TESTING_GUIDELINES.md anti-pattern avoidance
//
// Authority:
// - docs/development/business-requirements/TESTING_GUIDELINES.md
package aianalysis

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	aianalysisv1 "github.com/jordigilh/kubernaut/api/aianalysis/v1alpha1"
	aaaudit "github.com/jordigilh/kubernaut/pkg/aianalysis/audit"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"
)

// ========================================
// ERROR HANDLING INTEGRATION TESTS
// ========================================
//
// These tests validate AIAnalysis error handling and audit trail completeness
// by triggering BUSINESS OPERATIONS that result in errors, then verifying
// audit events as side effects.
//
// ✅ CORRECT PATTERN: Create CRD → Wait for failure → Verify audit events
// ❌ WRONG PATTERN: Directly call auditStore.StoreAudit() (infrastructure testing)
//
// Reference: TESTING_GUIDELINES.md - "Anti-Pattern: Direct Audit Infrastructure Testing"

var _ = Describe("AIAnalysis Error Handling Integration", func() {
	var (
		testCtx    context.Context
		testCancel context.CancelFunc
		dsClient   *ogenclient.Client
	)

	BeforeEach(func() {
		testCtx, testCancel = context.WithTimeout(ctx, 120*time.Second)

		// DD-AUTH-014: Use authenticated OpenAPI client from suite setup
		// FIX: Creating unauthenticated client here caused HTTP 401 errors when querying audit events
		// dsClients is created in SynchronizedBeforeSuite with ServiceAccount token
		// Pattern follows notification/controller_audit_emission_test.go:70
		dsClient = dsClients.OpenAPIClient
	})

	AfterEach(func() {
		testCancel()
	})

	// ========================================
	// Scenario 1: Terminal Failure State Audit Trail
	// Business Requirement: BR-AI-050 (Error audit trail completeness)
	// Coverage Target: RecordAnalysisFailed() (audit.go:461) - currently 0.0%
	// ========================================
	Context("Terminal failure auditing - BR-AI-050", func() {
		It("should record analysis.failed audit event when investigation fails permanently", func() {
			// ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
			// Given: AIAnalysis with configuration that causes permanent failure
			// ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
			testID := fmt.Sprintf("terminal-failure-%d", time.Now().UnixNano())
			analysis := &aianalysisv1.AIAnalysis{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testID,
					Namespace: testNamespace,
				},
				Spec: aianalysisv1.AIAnalysisSpec{
					RemediationRequestRef: corev1.ObjectReference{
						Name:      fmt.Sprintf("test-rr-%s", testID),
						Namespace: testNamespace,
					},
					RemediationID: fmt.Sprintf("test-rr-%s", testID),
					AnalysisRequest: aianalysisv1.AnalysisRequest{
						SignalContext: aianalysisv1.SignalContextInput{
							// Use Mock LLM's no_workflow_found scenario
							// This triggers KA to return needs_human_review=true with
							// human_review_reason="workflow_not_found"
							SignalName:       "MOCK_NO_WORKFLOW_FOUND",
							Severity:         "critical",
							SignalMode:       "reactive",
							Environment:      "production",
							BusinessPriority: "P0",
							Fingerprint:      "test-fingerprint-" + testID,
							TargetResource: aianalysisv1.TargetResource{
								Namespace: testNamespace,
								Kind:      "Pod",
								Name:      "test-pod",
							},
						},
						AnalysisTypes: []aianalysisv1.AnalysisType{aianalysisv1.AnalysisTypeInvestigation},
					},
				},
			}

			GinkgoWriter.Printf("📝 Creating AIAnalysis %s to trigger terminal failure\n", analysis.Name)
			Expect(k8sClient.Create(testCtx, analysis)).To(Succeed())

			// ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
			// When: Controller processes and reaches terminal state
			// ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
			GinkgoWriter.Printf("⏳ Waiting for AIAnalysis to reach Completed state...\n")

			// Per #768: needs_human_review=true with human_review_reason="no_matching_workflows"
			// is a successful investigation — transitions to Completed phase with AnalysisCompleted reason
			Eventually(func() bool {
				var updated aianalysisv1.AIAnalysis
				if err := k8sClient.Get(testCtx, client.ObjectKeyFromObject(analysis), &updated); err != nil {
					return false
				}

				GinkgoWriter.Printf("  Current phase: %s, Reason: %s, SubReason: %s\n",
					updated.Status.Phase, updated.Status.Reason, updated.Status.SubReason)

				// Terminal state: Completed + AnalysisCompleted + NoMatchingWorkflows (#768)
				return updated.Status.Phase == aianalysisv1.PhaseCompleted &&
					updated.Status.Reason == "AnalysisCompleted" &&
					updated.Status.SubReason == "NoMatchingWorkflows"
			}, 90*time.Second, 2*time.Second).Should(BeTrue(),
				"AIAnalysis should reach Completed phase with AnalysisCompleted/NoMatchingWorkflows when no workflow found (#768)")

			// ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
			// Then: Audit trail includes appropriate audit events
			// ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
			correlationID := analysis.Spec.RemediationRequestRef.Name
			GinkgoWriter.Printf("🔍 Querying audit events for correlation_id=%s\n", correlationID)

			// Verify aiagent.response.complete event exists (KA returned needs_human_review=true)
			Eventually(func() bool {
				// NT Pattern: Flush audit buffer on each retry
				_ = auditStore.Flush(testCtx)

				// Query audit events via OpenAPI client (DD-API-001)
				eventCategory := ogenclient.NewOptString("aiagent") // ADR-034 v1.6: KA events use "aiagent" category
				eventType := ogenclient.NewOptString(string(ogenclient.AIAgentResponsePayloadAuditEventEventData))

				resp, err := dsClient.QueryAuditEvents(testCtx, ogenclient.QueryAuditEventsParams{
					CorrelationID: ogenclient.NewOptString(correlationID),
					EventCategory: eventCategory,
					EventType:     eventType,
				})

				if err != nil {
					GinkgoWriter.Printf("  ⚠️  Audit query failed: %v\n", err)
					return false
				}

				// Extract audit events from response
				if len(resp.Data) == 0 {
					GinkgoWriter.Printf("  ⏳ No aiagent.response.complete events yet\n")
					return false
				}

				GinkgoWriter.Printf("  ✅ Found %d aiagent.response.complete event(s)\n", len(resp.Data))

				// Verify event outcome (should be success - HTTP 200 from KA perspective)
				// Per kubernaut-agent/src/audit/events.py:413 - KA always returns outcome="success"
				// because the API request succeeded (HTTP 200), even when needs_human_review=true.
				// The "failure" is captured in the AIAnalysis audit event (analysis.failed), not the KA event.
				for _, event := range resp.Data {
					GinkgoWriter.Printf("    Event ID: %s, Outcome: %s\n",
						event.EventID.Value, event.EventOutcome)

					// Verify event outcome uses OpenAPI constant
					Expect(event.EventOutcome).To(Equal(ogenclient.AuditEventEventOutcomeSuccess),
						"aiagent.response.complete should have outcome=success (HTTP 200 from provider perspective)")
				}

				return true
			}, 90*time.Second, 500*time.Millisecond).Should(BeTrue(),
				"Controller should emit aiagent.response.complete audit event when KA returns needs_human_review=true")

			// Verify analysis.completed event exists (#768: no_matching_workflows is now Completed)
			Eventually(func() bool {
				eventCategory := ogenclient.NewOptString("analysis")
				eventType := ogenclient.NewOptString("aianalysis.analysis.completed")

				resp, err := dsClient.QueryAuditEvents(testCtx, ogenclient.QueryAuditEventsParams{
					CorrelationID: ogenclient.NewOptString(correlationID),
					EventCategory: eventCategory,
					EventType:     eventType,
				})

				if err != nil {
					GinkgoWriter.Printf("  ⚠️  Audit query failed: %v\n", err)
					return false
				}

				if len(resp.Data) == 0 {
					GinkgoWriter.Printf("  ⏳ No analysis.completed events yet\n")
					return false
				}

				GinkgoWriter.Printf("  ✅ Found %d analysis.completed event(s)\n", len(resp.Data))

				// Verify event data contains expected fields
				for _, event := range resp.Data {
					if !event.EventData.IsAIAnalysisAuditPayload() {
						GinkgoWriter.Printf("    ⚠️  Event data is not AIAnalysisAuditPayload\n")
						continue
					}

					payload, ok := event.EventData.GetAIAnalysisAuditPayload()
					Expect(ok).To(BeTrue(), "Should be able to extract AIAnalysisAuditPayload")

					GinkgoWriter.Printf("    Analysis: %s, Phase: %s, Reason: %s\n",
						payload.AnalysisName, payload.Phase, payload.Reason.Value)

					// #768: Phase is Completed with AnalysisCompleted reason
					Expect(string(payload.Phase)).To(Equal("Completed"),
						"Analysis should be in Completed phase (#768)")
					Expect(payload.Reason.Value).To(Equal("AnalysisCompleted"),
						"Reason should be AnalysisCompleted (#768)")
				}

				return true
			}, 30*time.Second, 2*time.Second).Should(BeTrue(),
				"Controller should emit analysis.completed audit event for no_matching_workflows (#768)")

			GinkgoWriter.Printf("✅ Terminal failure auditing test complete\n")
		})
	})

	// ========================================
	// NOTE: Generic error auditing moved to unit tests
	// See: pkg/aianalysis/audit/audit_test.go
	// Rationale: Integration tests cannot reliably trigger RecordError() call paths.
	// Unit tests with mock audit store provide better coverage and control.
	// Business Requirement: BR-AI-050 (Error audit trail completeness)
	// ========================================

	// ========================================
	// Scenario 3: Problem Resolved Path (No Workflow Needed)
	// Business Requirement: BR-KA-200 (Problem self-resolved)
	// Coverage Target: handleProblemResolvedFromIncident() (response_processor.go:401) - currently 0.0%
	// ========================================
	Context("Problem resolved path - BR-KA-200", func() {
		It("should handle problem_resolved from KA (no workflow needed)", func() {
			// ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
			// Given: AIAnalysis with signal that triggers problem_resolved response
			// ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
			testID := fmt.Sprintf("problem-resolved-%d", time.Now().UnixNano())
			analysis := &aianalysisv1.AIAnalysis{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testID,
					Namespace: testNamespace,
				},
				Spec: aianalysisv1.AIAnalysisSpec{
					RemediationRequestRef: corev1.ObjectReference{
						Name:      fmt.Sprintf("test-rr-%s", testID),
						Namespace: testNamespace,
					},
					RemediationID: fmt.Sprintf("test-rr-%s", testID),
					AnalysisRequest: aianalysisv1.AnalysisRequest{
						SignalContext: aianalysisv1.SignalContextInput{
							// Use Mock LLM's problem_resolved scenario
							// This triggers KA to return investigation_outcome="resolved"
							// with confidence >= 0.7 and selected_workflow=null
							SignalName:       "MOCK_PROBLEM_RESOLVED",
							Severity:         "info", // ADR-066: Use canonical severity (critical, high, warning, info)
							SignalMode:       "reactive",
							Environment:      "production",
							BusinessPriority: "P2",
							Fingerprint:      "test-fingerprint-" + testID,
							TargetResource: aianalysisv1.TargetResource{
								Namespace: testNamespace,
								Kind:      "Pod",
								Name:      "recovered-pod",
							},
						},
						AnalysisTypes: []aianalysisv1.AnalysisType{aianalysisv1.AnalysisTypeInvestigation},
					},
				},
			}

			GinkgoWriter.Printf("📝 Creating AIAnalysis %s to trigger problem_resolved path\n", analysis.Name)
			Expect(k8sClient.Create(testCtx, analysis)).To(Succeed())

			// ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
			// When: Controller processes and KA returns problem_resolved
			// ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
			GinkgoWriter.Printf("⏳ Waiting for AIAnalysis to reach Completed phase...\n")

			// The AIAnalysis should complete without creating a workflow
			Eventually(func() bool {
				var updated aianalysisv1.AIAnalysis
				if err := k8sClient.Get(testCtx, client.ObjectKeyFromObject(analysis), &updated); err != nil {
					return false
				}

				GinkgoWriter.Printf("  Current phase: %s, Reason: %s, SubReason: %s\n",
					updated.Status.Phase, updated.Status.Reason, updated.Status.SubReason)

				// Terminal state: Completed + WorkflowNotNeeded + ProblemResolved
				return updated.Status.Phase == aianalysisv1.PhaseCompleted &&
					updated.Status.Reason == "WorkflowNotNeeded" &&
					updated.Status.SubReason == "ProblemResolved"
			}, 90*time.Second, 2*time.Second).Should(BeTrue(),
				"AIAnalysis should reach Completed phase with WorkflowNotNeeded/ProblemResolved")

			// ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
			// Then: Verify status fields and audit trail
			// ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
			var finalAnalysis aianalysisv1.AIAnalysis
			Expect(k8sClient.Get(testCtx, client.ObjectKeyFromObject(analysis), &finalAnalysis)).To(Succeed())

			// Verify status fields (BR-KA-200 Outcome A)
			Expect(finalAnalysis.Status.Phase).To(Equal(aianalysisv1.PhaseCompleted),
				"Phase should be Completed")
			Expect(finalAnalysis.Status.Reason).To(Equal(aianalysisv1.ReasonWorkflowNotNeeded),
				"Reason should be WorkflowNotNeeded")
			Expect(finalAnalysis.Status.SubReason).To(Equal("ProblemResolved"),
				"SubReason should be ProblemResolved")
			Expect(finalAnalysis.Status.GetRCAResult().SelectedWorkflow).To(BeNil(),
				"SelectedWorkflow should be nil (no workflow needed)")
			Expect(finalAnalysis.Status.GetApproval().ApprovalRequired).To(BeFalse(),
				"ApprovalRequired should be false (no human review needed)")
			Expect(finalAnalysis.Status.CompletedAt).ToNot(BeNil(),
				"CompletedAt should be set")

			// Verify message indicates self-resolution
			Expect(finalAnalysis.Status.Message).To(ContainSubstring("self-resolved"),
				"Message should indicate problem self-resolved")

			correlationID := analysis.Spec.RemediationRequestRef.Name
			GinkgoWriter.Printf("🔍 Querying audit events for correlation_id=%s\n", correlationID)

			// Verify aiagent.response.complete event exists with success outcome
			Eventually(func() bool {
				// NT Pattern: Flush audit buffer on each retry
				_ = auditStore.Flush(testCtx)

				eventCategory := ogenclient.NewOptString("aiagent") // ADR-034 v1.6: KA events use "aiagent" category
				eventType := ogenclient.NewOptString(string(ogenclient.AIAgentResponsePayloadAuditEventEventData))

				resp, err := dsClient.QueryAuditEvents(testCtx, ogenclient.QueryAuditEventsParams{
					CorrelationID: ogenclient.NewOptString(correlationID),
					EventCategory: eventCategory,
					EventType:     eventType,
				})

				if err != nil {
					GinkgoWriter.Printf("  ⚠️  Audit query failed: %v\n", err)
					return false
				}

				if len(resp.Data) == 0 {
					GinkgoWriter.Printf("  ⏳ No aiagent.response.complete events yet\n")
					return false
				}

				GinkgoWriter.Printf("  ✅ Found %d aiagent.response.complete event(s)\n", len(resp.Data))

				// Verify event outcome (should be success for problem resolved)
				for _, event := range resp.Data {
					GinkgoWriter.Printf("    Event ID: %s, Outcome: %s\n",
						event.EventID.Value, event.EventOutcome)

					// Verify event outcome uses OpenAPI constant
					Expect(event.EventOutcome).To(Equal(ogenclient.AuditEventEventOutcomeSuccess),
						"aiagent.response.complete should have outcome=success when problem resolved")
				}

				return true
			}, 90*time.Second, 500*time.Millisecond).Should(BeTrue(),
				"Controller should emit aiagent.response.complete audit event when KA returns problem_resolved")

			// Verify analysis.complete event exists
			Eventually(func() bool {
				eventCategory := ogenclient.NewOptString("analysis")
				eventType := ogenclient.NewOptString("aianalysis.analysis.completed")

				resp, err := dsClient.QueryAuditEvents(testCtx, ogenclient.QueryAuditEventsParams{
					CorrelationID: ogenclient.NewOptString(correlationID),
					EventCategory: eventCategory,
					EventType:     eventType,
				})

				if err != nil {
					GinkgoWriter.Printf("  ⚠️  Audit query failed: %v\n", err)
					return false
				}

				if len(resp.Data) == 0 {
					GinkgoWriter.Printf("  ⏳ No analysis.completed events yet\n")
					return false
				}

				GinkgoWriter.Printf("  ✅ Found %d analysis.completed event(s)\n", len(resp.Data))

				// Verify event data contains expected fields
				for _, event := range resp.Data {
					if !event.EventData.IsAIAnalysisAuditPayload() {
						GinkgoWriter.Printf("    ⚠️  Event data is not AIAnalysisAuditPayload\n")
						continue
					}

					payload, ok := event.EventData.GetAIAnalysisAuditPayload()
					Expect(ok).To(BeTrue(), "Should be able to extract AIAnalysisAuditPayload")

					GinkgoWriter.Printf("    Analysis: %s, Phase: %s\n",
						payload.AnalysisName, payload.Phase)

					// Verify phase is Completed
					Expect(string(payload.Phase)).To(Equal("Completed"),
						"Analysis should be in Completed phase")
				}

				return true
			}, 30*time.Second, 2*time.Second).Should(BeTrue(),
				"Controller should emit analysis.completed audit event after problem_resolved path")

			GinkgoWriter.Printf("✅ Problem resolved path test complete\n")
		})

		// #301: Contradiction case — investigation_outcome=resolved + needs_human_review=true
		// KA parser Layer 1 fix should override contradictory needs_human_review to false,
		// and Go processor Layer 3 should bypass hasSubstantiveRCA via hasProblemResolvedSignal.
		It("should handle problem_resolved even when LLM contradicts with needs_human_review=true (#301)", func() {
			shortID := fmt.Sprintf("%d", time.Now().UnixNano()%1000000)
			testID := fmt.Sprintf("pr-contra-%s", shortID)
			analysis := &aianalysisv1.AIAnalysis{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testID,
					Namespace: testNamespace,
				},
				Spec: aianalysisv1.AIAnalysisSpec{
					RemediationRequestRef: corev1.ObjectReference{
						Name:      fmt.Sprintf("test-rr-%s", testID),
						Namespace: testNamespace,
					},
					RemediationID: fmt.Sprintf("test-rr-%s", testID),
					AnalysisRequest: aianalysisv1.AnalysisRequest{
						SignalContext: aianalysisv1.SignalContextInput{
							SignalName:       "MOCK_PROBLEM_RESOLVED_CONTRADICTION",
							Severity:         "info",
							SignalMode:       "reactive",
							Environment:      "production",
							BusinessPriority: "P2",
							Fingerprint:      fmt.Sprintf("fp-contra-%s", shortID),
							TargetResource: aianalysisv1.TargetResource{
								Namespace: testNamespace,
								Kind:      "Pod",
								Name:      "recovered-pod",
							},
						},
						AnalysisTypes: []aianalysisv1.AnalysisType{aianalysisv1.AnalysisTypeInvestigation},
					},
				},
			}

			GinkgoWriter.Printf("📝 Creating AIAnalysis %s to trigger problem_resolved_contradiction path (#301)\n", analysis.Name)
			Expect(k8sClient.Create(testCtx, analysis)).To(Succeed())

			Eventually(func() bool {
				var updated aianalysisv1.AIAnalysis
				if err := k8sClient.Get(testCtx, client.ObjectKeyFromObject(analysis), &updated); err != nil {
					return false
				}
				GinkgoWriter.Printf("  Current phase: %s, Reason: %s, SubReason: %s\n",
					updated.Status.Phase, updated.Status.Reason, updated.Status.SubReason)
				return updated.Status.Phase == aianalysisv1.PhaseCompleted &&
					updated.Status.Reason == "WorkflowNotNeeded" &&
					updated.Status.SubReason == "ProblemResolved"
			}, 90*time.Second, 2*time.Second).Should(BeTrue(),
				"#301: Parser should override contradictory needs_human_review=true when investigation_outcome=resolved")

			var finalAnalysis aianalysisv1.AIAnalysis
			Expect(k8sClient.Get(testCtx, client.ObjectKeyFromObject(analysis), &finalAnalysis)).To(Succeed())

			Expect(finalAnalysis.Status.Phase).To(Equal(aianalysisv1.PhaseCompleted))
			Expect(finalAnalysis.Status.Reason).To(Equal(aianalysisv1.ReasonWorkflowNotNeeded))
			Expect(finalAnalysis.Status.SubReason).To(Equal("ProblemResolved"))
			Expect(finalAnalysis.Status.GetReview().NeedsHumanReview).To(BeFalse(),
				"#301: needs_human_review should be false after parser contradiction override")
			Expect(finalAnalysis.Status.GetRCAResult().RootCauseAnalysis).NotTo(BeNil(),
				"RCA should be preserved")
			Expect(finalAnalysis.Status.GetRCAResult().RootCauseAnalysis.ContributingFactors).NotTo(BeEmpty(),
				"#301: Contributing factors should be preserved despite resolution")

			GinkgoWriter.Printf("✅ Problem resolved contradiction test complete (#301)\n")
		})
	})

	// ========================================
	// Scenario 5: analysis.failed DS Audit Event Persistence
	// Business Requirement: BR-AUDIT-005 (Complete audit trail)
	// Issue: #1111 / #1114 — previously uncovered at IT tier
	// ========================================
	Context("analysis.failed audit event persistence - #1111", func() {
		It("IT-AA-1111-001: should persist aianalysis.analysis.failed audit event to DS on permanent LLM failure", func() {
			testID := fmt.Sprintf("analysis-failed-%d", time.Now().UnixNano())
			analysis := &aianalysisv1.AIAnalysis{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testID,
					Namespace: testNamespace,
				},
				Spec: aianalysisv1.AIAnalysisSpec{
					RemediationRequestRef: corev1.ObjectReference{
						Name:      fmt.Sprintf("test-rr-%s", testID),
						Namespace: testNamespace,
					},
					RemediationID: fmt.Sprintf("test-rr-%s", testID),
					AnalysisRequest: aianalysisv1.AnalysisRequest{
						SignalContext: aianalysisv1.SignalContextInput{
							SignalName:       "MOCK_RCA_PERMANENT_ERROR",
							Severity:         "critical",
							SignalMode:       "reactive",
							Environment:      "production",
							BusinessPriority: "P1",
							Fingerprint:      "test-fingerprint-" + testID,
							TargetResource: aianalysisv1.TargetResource{
								Namespace: testNamespace,
								Kind:      "Pod",
								Name:      "test-pod-failed",
							},
							EnrichmentResults: sharedtypes.EnrichmentResults{},
						},
						AnalysisTypes: []aianalysisv1.AnalysisType{aianalysisv1.AnalysisTypeInvestigation},
					},
				},
			}

			defer func() { _ = k8sClient.Delete(testCtx, analysis) }()

			By("Creating AIAnalysis CRD with MOCK_RCA_PERMANENT_ERROR signal")
			Expect(k8sClient.Create(testCtx, analysis)).To(Succeed())

			By("Waiting for Failed phase (Mock LLM HTTP 500 → permanent error)")
			Eventually(func() string {
				var updated aianalysisv1.AIAnalysis
				if err := k8sClient.Get(testCtx, client.ObjectKeyFromObject(analysis), &updated); err != nil {
					return ""
				}
				GinkgoWriter.Printf("  Current phase: %s, Reason: %s\n",
					updated.Status.Phase, updated.Status.Reason)
				return updated.Status.Phase
			}, 90*time.Second, 2*time.Second).Should(Equal("Failed"),
				"AIAnalysis should reach Failed phase on MOCK_RCA_PERMANENT_ERROR")

			By("Querying DS for aianalysis.analysis.failed audit event")
			correlationID := analysis.Spec.RemediationRequestRef.Name

			Eventually(func() bool {
				_ = auditStore.Flush(testCtx)

				resp, err := dsClient.QueryAuditEvents(testCtx, ogenclient.QueryAuditEventsParams{
					CorrelationID: ogenclient.NewOptString(correlationID),
					EventType:     ogenclient.NewOptString(aaaudit.EventTypeAnalysisFailed),
				})
				if err != nil {
					GinkgoWriter.Printf("  ⚠️  Audit query failed: %v\n", err)
					return false
				}
				if len(resp.Data) == 0 {
					GinkgoWriter.Printf("  ⏳ No %s events yet\n", aaaudit.EventTypeAnalysisFailed)
					return false
				}

				GinkgoWriter.Printf("  ✅ Found %d %s event(s)\n", len(resp.Data), aaaudit.EventTypeAnalysisFailed)

				Expect(resp.Data).To(HaveLen(1),
					"Exactly one analysis.failed event expected per failed analysis")
				Expect(resp.Data[0].CorrelationID).To(Equal(correlationID))
				Expect(resp.Data[0].EventOutcome).To(Equal(ogenclient.AuditEventEventOutcomeFailure),
					"analysis.failed should have outcome=failure")

				return true
			}, 90*time.Second, 2*time.Second).Should(BeTrue(),
				fmt.Sprintf("DS should contain %s audit event for correlation_id=%s", aaaudit.EventTypeAnalysisFailed, correlationID))

			GinkgoWriter.Printf("✅ analysis.failed DS audit event persistence test complete\n")
		})
	})
})
