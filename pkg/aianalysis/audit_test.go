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

// audit_test contains unit tests for AIAnalysis audit client.
//
// Business Requirements:
// - BR-AI-050: Error audit trail completeness
//
// Test Strategy:
// - Unit tests with mock audit store for RecordError functionality
// - Tests event structure, correlation ID handling, and payload construction
package aianalysis_test

import (
	"context"
	"errors"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	aianalysisv1 "github.com/jordigilh/kubernaut/api/aianalysis/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/aianalysis"
	"github.com/jordigilh/kubernaut/pkg/aianalysis/audit"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
)

// ========================================
// Mock Audit Store
// ========================================

// mockAuditStore implements audit.AuditStore interface for testing
type mockAuditStore struct {
	StoredEvents []*ogenclient.AuditEventRequest
	StoreError   error
	FlushError   error
}

// newMockAuditStore creates a new mock audit store
func newMockAuditStore() *mockAuditStore {
	return &mockAuditStore{
		StoredEvents: make([]*ogenclient.AuditEventRequest, 0),
	}
}

// StoreAudit implements audit.AuditStore interface
func (m *mockAuditStore) StoreAudit(ctx context.Context, event *ogenclient.AuditEventRequest) error {
	if m.StoreError != nil {
		return m.StoreError
	}
	m.StoredEvents = append(m.StoredEvents, event)
	return nil
}

// Flush implements audit.AuditStore interface
func (m *mockAuditStore) Flush(ctx context.Context) error {
	return m.FlushError
}

// Close implements audit.AuditStore interface
func (m *mockAuditStore) Close() error {
	return nil
}

// ========================================
// Unit Tests
// ========================================

var _ = Describe("AuditClient RecordError", func() {
	var (
		mockStore   *mockAuditStore
		auditClient *audit.AuditClient
		analysis    *aianalysisv1.AIAnalysis
		ctx         context.Context
	)

	BeforeEach(func() {
		mockStore = newMockAuditStore()
		auditClient = audit.NewAuditClient(mockStore, logr.Discard())
		ctx = context.Background()

		analysis = &aianalysisv1.AIAnalysis{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-analysis",
				Namespace: "default",
			},
			Spec: aianalysisv1.AIAnalysisSpec{
				RemediationRequestRef: corev1.ObjectReference{
					Name:      "test-rr",
					Namespace: "default",
				},
				RemediationID: "test-remediation-id",
			},
		}
	})

	Context("Basic error recording", func() {
		It("should emit aianalysis.error event with correct structure", func() {
			// Given: An error during Investigating phase
			testErr := errors.New("KA request timeout")

			// When: RecordError is called
			auditClient.RecordError(ctx, analysis, "Investigating", testErr)

			// Then: Audit store receives exactly one event
			Expect(mockStore.StoredEvents).To(HaveLen(1), "Should store exactly one audit event")
			event := mockStore.StoredEvents[0]

			// Verify event metadata
			Expect(event.EventType).To(Equal(audit.EventTypeError),
				"Event type should be aianalysis.error.occurred")
			Expect(event.EventCategory).To(Equal(ogenclient.AuditEventRequestEventCategoryAnalysis),
				"Event category should be 'analysis'")
			Expect(event.EventAction).To(Equal("error"),
				"Event action should be 'error'")
			Expect(event.EventOutcome).To(Equal(ogenclient.AuditEventRequestEventOutcomeFailure),
				"Event outcome should be 'failure'")

			// Verify actor information
			Expect(event.ActorType.Value).To(Equal("service"),
				"Actor type should be 'service'")
			Expect(event.ActorID.Value).To(Equal("aianalysis-controller"),
				"Actor ID should be 'aianalysis-controller'")

			// Verify resource information
			Expect(event.ResourceType.Value).To(Equal("AIAnalysis"),
				"Resource type should be 'AIAnalysis'")
			Expect(event.ResourceID.Value).To(Equal("test-analysis"),
				"Resource ID should match analysis name")

			// Verify namespace
			Expect(event.Namespace.Value).To(Equal("default"),
				"Namespace should be 'default'")
		})

		It("UT-AUDIT-2588-006: includes standardized error_details in the error payload", func() {
			// Given: An error with specific message
			testErr := errors.New("KA connection refused")

			// When: RecordError is called
			auditClient.RecordError(ctx, analysis, "Analyzing", testErr)

			// Then: Event data contains correct payload
			event := mockStore.StoredEvents[0]

			// Verify payload structure using OpenAPI discriminated union
			Expect(event.EventData.IsAIAnalysisErrorPayload()).To(BeTrue(),
				"EventData should be AIAnalysisErrorPayload type")

			payload, ok := event.EventData.GetAIAnalysisErrorPayload()
			Expect(ok).To(BeTrue(), "Should be able to extract AIAnalysisErrorPayload")

			// Verify payload fields
			Expect(payload.Phase).To(Equal("Analyzing"),
				"Phase should match the provided phase")
			Expect(payload.ErrorMessage).To(Equal("KA connection refused"),
				"Error message should match the error text")
			Expect(payload.ErrorDetails.Code).To(Equal("ERR_UPSTREAM_FAILURE"))
			Expect(payload.ErrorDetails.Component).To(Equal(ogenclient.ErrorDetailsComponentAianalysis))
			Expect(payload.ErrorDetails.Message).To(Equal("KA connection refused"))
			Expect(payload.ErrorDetails.RetryPossible).To(BeTrue())
		})

		It("should use correlation_id from RemediationRequestRef.Name", func() {
			// Given: Analysis with RemediationRequestRef
			testErr := errors.New("test error")

			// When: RecordError is called
			auditClient.RecordError(ctx, analysis, "Investigating", testErr)

			// Then: Correlation ID matches RemediationRequestRef.Name
			event := mockStore.StoredEvents[0]
			Expect(event.CorrelationID).To(Equal("test-rr"),
				"Correlation ID should be RemediationRequestRef.Name per DD-AUDIT-CORRELATION-001")
		})

		It("should fall back to RemediationID when RemediationRequestRef is empty", func() {
			// Given: Analysis without RemediationRequestRef but with RemediationID
			analysis.Spec.RemediationRequestRef.Name = ""
			testErr := errors.New("test error")

			// When: RecordError is called
			auditClient.RecordError(ctx, analysis, "Pending", testErr)

			// Then: Correlation ID falls back to RemediationID
			event := mockStore.StoredEvents[0]
			Expect(event.CorrelationID).To(Equal("test-remediation-id"),
				"Correlation ID should fall back to RemediationID when RemediationRequestRef is empty")
		})
	})

	Context("Error recording for different phases", func() {
		It("should record error in Pending phase", func() {
			testErr := errors.New("initialization error")
			auditClient.RecordError(ctx, analysis, "Pending", testErr)

			Expect(mockStore.StoredEvents).To(HaveLen(1))
			payload, _ := mockStore.StoredEvents[0].EventData.GetAIAnalysisErrorPayload()
			Expect(payload.Phase).To(Equal("Pending"))
		})

		It("should record error in Investigating phase", func() {
			testErr := errors.New("KA timeout")
			auditClient.RecordError(ctx, analysis, "Investigating", testErr)

			Expect(mockStore.StoredEvents).To(HaveLen(1))
			payload, _ := mockStore.StoredEvents[0].EventData.GetAIAnalysisErrorPayload()
			Expect(payload.Phase).To(Equal("Investigating"))
		})

		It("should record error in Analyzing phase", func() {
			testErr := errors.New("Rego policy evaluation failed")
			auditClient.RecordError(ctx, analysis, "Analyzing", testErr)

			Expect(mockStore.StoredEvents).To(HaveLen(1))
			payload, _ := mockStore.StoredEvents[0].EventData.GetAIAnalysisErrorPayload()
			Expect(payload.Phase).To(Equal("Analyzing"))
		})
	})

	Context("Error types and messages", func() {
		It("should capture timeout errors", func() {
			testErr := errors.New("context deadline exceeded")
			auditClient.RecordError(ctx, analysis, "Investigating", testErr)

			payload, _ := mockStore.StoredEvents[0].EventData.GetAIAnalysisErrorPayload()
			Expect(payload.ErrorMessage).To(ContainSubstring("context deadline exceeded"))
		})

		It("should capture HTTP errors", func() {
			testErr := errors.New("HTTP 503 Service Unavailable")
			auditClient.RecordError(ctx, analysis, "Investigating", testErr)

			payload, _ := mockStore.StoredEvents[0].EventData.GetAIAnalysisErrorPayload()
			Expect(payload.ErrorMessage).To(ContainSubstring("503"))
		})

		It("should capture validation errors", func() {
			testErr := errors.New("invalid workflow parameter: memory limit exceeds maximum")
			auditClient.RecordError(ctx, analysis, "Analyzing", testErr)

			payload, _ := mockStore.StoredEvents[0].EventData.GetAIAnalysisErrorPayload()
			Expect(payload.ErrorMessage).To(ContainSubstring("invalid workflow parameter"))
		})

		It("UT-AUDIT-2588-007: classifies cancellation retry exhaustion as non-retryable", func() {
			auditClient.RecordError(ctx, analysis, "Cancellation", errors.New("AgentSession cancellation retry budget exhausted; manual review required"))

			payload, _ := mockStore.StoredEvents[0].EventData.GetAIAnalysisErrorPayload()
			Expect(payload.ErrorDetails.Code).To(Equal("ERR_CANCELLATION_RETRY_EXHAUSTED"))
			Expect(payload.ErrorDetails.RetryPossible).To(BeFalse())
		})
	})

	// ========================================
	// UT-AUDIT-2885 / BR-AUDIT-005 (issue #2885, CodeRabbit PR #2901 review):
	// the TimesOutAt deadline force-cancel's audit errors must classify as
	// ERR_UPSTREAM_TIMEOUT, not degrade to ERR_UPSTREAM_FAILURE. Both AA
	// cancellation paths carry the curated "…its TimesOutAt deadline"
	// wording (no literal lowercase "timeout"), so the generic substring
	// case at classifyAnalysisFailureError misses them. Probes assert the
	// STORED AUDIT PAYLOAD's error_details (Code + RetryPossible + Message),
	// not just the handler-side error text.
	// ========================================
	var _ = Describe("AuditClient RecordAnalysisFailed timeout classification (#2885)", func() {
		var (
			mockStore   *mockAuditStore
			auditClient *audit.AuditClient
			analysis    *aianalysisv1.AIAnalysis
			ctx         context.Context
		)

		BeforeEach(func() {
			mockStore = newMockAuditStore()
			auditClient = audit.NewAuditClient(mockStore, logr.Discard())
			ctx = context.Background()
			analysis = &aianalysisv1.AIAnalysis{
				ObjectMeta: metav1.ObjectMeta{Name: "test-analysis-2885", Namespace: "default"},
				Spec: aianalysisv1.AIAnalysisSpec{
					RemediationRequestRef: corev1.ObjectReference{Name: "test-rr", Namespace: "default"},
					RemediationID:         "test-remediation-2885",
				},
			}
		})

		failedPayload := func() (ogenclient.AIAnalysisAuditPayload, bool) {
			Expect(mockStore.StoredEvents).To(HaveLen(1))
			return mockStore.StoredEvents[0].EventData.GetAIAnalysisAuditPayload()
		}

		It("UT-AUDIT-2885-001: classifies the Cancelled-path deadline error as ERR_UPSTREAM_TIMEOUT", func() {
			// The exact string handleSessionCancelled builds for a
			// TimesOutAt force-cancel (investigating.go, #2885 branch).
			Expect(auditClient.RecordAnalysisFailed(ctx, analysis,
				errors.New("KA session cancelled: investigation exceeded its TimesOutAt deadline"))).To(Succeed())

			payload, ok := failedPayload()
			Expect(ok).To(BeTrue())
			Expect(payload.ErrorDetails.Value.Code).To(Equal("ERR_UPSTREAM_TIMEOUT"),
				"#2885 CodeRabbit finding: deadline force-cancels must keep the timeout classification in error_details.code")
			Expect(payload.ErrorDetails.Value.RetryPossible).To(BeTrue(),
				"same transient taxonomy as the existing upstream-timeout row")
			Expect(payload.ErrorDetails.Value.Message).To(Equal("KA session cancelled: investigation exceeded its TimesOutAt deadline"),
				"the audit message is preserved verbatim")
		})

		It("UT-AUDIT-2885-002: classifies the Failed-path deadline error as ERR_UPSTREAM_TIMEOUT (sibling site)", func() {
			// Sibling: handleSessionFailed wraps KA's curated
			// Status.Error ("investigation exceeded its TimesOutAt
			// deadline", cancelOnTimeout's direct Failed write).
			Expect(auditClient.RecordAnalysisFailed(ctx, analysis,
				errors.New("KA session failed: investigation exceeded its TimesOutAt deadline"))).To(Succeed())

			payload, ok := failedPayload()
			Expect(ok).To(BeTrue())
			Expect(payload.ErrorDetails.Value.Code).To(Equal("ERR_UPSTREAM_TIMEOUT"))
			Expect(payload.ErrorDetails.Value.RetryPossible).To(BeTrue())
		})

		It("UT-AUDIT-2885-003: does not over-match a bare TimesOutAt mention without the deadline phrase", func() {
			// Rejected shape: "TimesOutAt" alone (prefix without
			// "deadline") must not classify as a timeout.
			Expect(auditClient.RecordAnalysisFailed(ctx, analysis,
				errors.New("KA session failed: malformed TimesOutAt"))).To(Succeed())

			payload, ok := failedPayload()
			Expect(ok).To(BeTrue())
			Expect(payload.ErrorDetails.Value.Code).To(Equal("ERR_UPSTREAM_FAILURE"))
			Expect(payload.ErrorDetails.Value.RetryPossible).To(BeTrue())
		})

		It("UT-AUDIT-2885-004: the shared RecordError surface classifies the deadline error identically", func() {
			// classifyAnalysisFailureError is shared with RecordError;
			// no production RecordError caller carries this wording
			// today (swept: cancellation.go hits the retry-budget
			// branch), but the shared classifier must stay consistent.
			auditClient.RecordError(ctx, analysis, "Investigating",
				errors.New("KA session cancelled: investigation exceeded its TimesOutAt deadline"))

			Expect(mockStore.StoredEvents).To(HaveLen(1))
			payload, _ := mockStore.StoredEvents[0].EventData.GetAIAnalysisErrorPayload()
			Expect(payload.ErrorDetails.Code).To(Equal("ERR_UPSTREAM_TIMEOUT"))
			Expect(payload.ErrorDetails.RetryPossible).To(BeTrue())
		})

		It("UT-AUDIT-2885-005: classifies AA's own 'timed out after' self-enforcement message as ERR_UPSTREAM_TIMEOUT", func() {
			// #2885 area review (sibling): checkInvestigationTimeout's
			// pre-existing message contains "timed out" (not "timeout")
			// and previously degraded to ERR_UPSTREAM_FAILURE -- same
			// business cause (Spec.TimesOutAt exceeded), same taxonomy.
			Expect(auditClient.RecordAnalysisFailed(ctx, analysis,
				errors.New("investigation timed out after 25m0s (limit: TimesOutAt 2026-12-21T00:00:00Z)"))).To(Succeed())

			payload, ok := failedPayload()
			Expect(ok).To(BeTrue())
			Expect(payload.ErrorDetails.Value.Code).To(Equal("ERR_UPSTREAM_TIMEOUT"))
			Expect(payload.ErrorDetails.Value.RetryPossible).To(BeTrue())
		})
	})

	Context("Graceful degradation", func() {
		It("should not fail reconciliation when audit store fails", func() {
			// Given: Mock store that returns error
			mockStore.StoreError = errors.New("audit store unavailable")
			testErr := errors.New("KA error")

			// When: RecordError is called
			// Then: Should not panic (fire-and-forget pattern)
			Expect(func() {
				auditClient.RecordError(ctx, analysis, "Investigating", testErr)
			}).NotTo(Panic(), "RecordError should not panic on audit store failure")

			// Verify attempt was made (event not stored due to mock error)
			Expect(mockStore.StoredEvents).To(BeEmpty(), "Event should not be stored when StoreError is set")
		})
	})

	Context("Multiple error recordings", func() {
		It("should record multiple errors independently", func() {
			// Given: Multiple errors in different phases
			err1 := errors.New("error 1")
			err2 := errors.New("error 2")
			err3 := errors.New("error 3")

			// When: Multiple errors are recorded
			auditClient.RecordError(ctx, analysis, "Pending", err1)
			auditClient.RecordError(ctx, analysis, "Investigating", err2)
			auditClient.RecordError(ctx, analysis, "Analyzing", err3)

			// Then: All errors are stored independently
			Expect(mockStore.StoredEvents).To(HaveLen(3), "Should store all three error events")

			// Verify each event has correct phase
			payload1, _ := mockStore.StoredEvents[0].EventData.GetAIAnalysisErrorPayload()
			Expect(payload1.Phase).To(Equal("Pending"))

			payload2, _ := mockStore.StoredEvents[1].EventData.GetAIAnalysisErrorPayload()
			Expect(payload2.Phase).To(Equal("Investigating"))

			payload3, _ := mockStore.StoredEvents[2].EventData.GetAIAnalysisErrorPayload()
			Expect(payload3.Phase).To(Equal("Analyzing"))
		})
	})
})

// ========================================
// Unit Tests: RecordRegoEvaluation Outcome Mapping (Issue #262)
// ========================================
// BR-AI-050: Audit trail correctness - outcome strings must map to correct OpenAPI EventOutcome enum.
// This test captures the bug where "approved" fell through to OutcomePending because it was
// missing from the switch statement's OutcomeSuccess cases.
var _ = Describe("AuditClient RecordRegoEvaluation outcome mapping", func() {
	var (
		mockStore   *mockAuditStore
		auditClient *audit.AuditClient
		analysis    *aianalysisv1.AIAnalysis
		ctx         context.Context
	)

	BeforeEach(func() {
		mockStore = newMockAuditStore()
		auditClient = audit.NewAuditClient(mockStore, logr.Discard())
		ctx = context.Background()

		analysis = &aianalysisv1.AIAnalysis{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-analysis-rego",
				Namespace: "default",
			},
			Spec: aianalysisv1.AIAnalysisSpec{
				RemediationRequestRef: corev1.ObjectReference{
					Name:      "test-rr",
					Namespace: "default",
				},
			},
		}
	})

	type outcomeCase struct {
		outcome         string
		expectedOutcome ogenclient.AuditEventRequestEventOutcome
		description     string
	}

	DescribeTable("should map outcome string to correct EventOutcome enum",
		func(tc outcomeCase) {
			auditClient.RecordRegoEvaluation(ctx, analysis, tc.outcome, false, 50, "test reason", "")

			Expect(mockStore.StoredEvents).To(HaveLen(1), "Should store exactly one audit event")
			event := mockStore.StoredEvents[0]
			Expect(event.EventOutcome).To(Equal(tc.expectedOutcome),
				"Outcome %q should map to %v", tc.outcome, tc.expectedOutcome)

			payload, ok := event.EventData.GetAIAnalysisRegoEvaluationPayload()
			Expect(ok).To(BeTrue(), "EventData should be AIAnalysisRegoEvaluationPayload")
			Expect(payload.Outcome).To(Equal(tc.outcome), "Payload outcome should match input")
		},
		Entry("auto_approved → Success", outcomeCase{
			outcome:         aianalysis.OutcomeAutoApproved,
			expectedOutcome: ogenclient.AuditEventRequestEventOutcomeSuccess,
			description:     "auto-approved Rego decisions are successful",
		}),
		Entry("requires_approval → Success", outcomeCase{
			outcome:         aianalysis.OutcomeRequiresApproval,
			expectedOutcome: ogenclient.AuditEventRequestEventOutcomeSuccess,
			description:     "requires-approval is a valid policy decision, hence success",
		}),
		Entry("allow → Success", outcomeCase{
			outcome:         aianalysis.OutcomeAllow,
			expectedOutcome: ogenclient.AuditEventRequestEventOutcomeSuccess,
		}),
		Entry("success → Success", outcomeCase{
			outcome:         aianalysis.OutcomeSuccess,
			expectedOutcome: ogenclient.AuditEventRequestEventOutcomeSuccess,
		}),
		Entry("deny → Failure", outcomeCase{
			outcome:         aianalysis.OutcomeDeny,
			expectedOutcome: ogenclient.AuditEventRequestEventOutcomeFailure,
		}),
		Entry("failure → Failure", outcomeCase{
			outcome:         aianalysis.OutcomeFailure,
			expectedOutcome: ogenclient.AuditEventRequestEventOutcomeFailure,
		}),
		Entry("unknown string → Pending", outcomeCase{
			outcome:         "something_unexpected",
			expectedOutcome: ogenclient.AuditEventRequestEventOutcomePending,
			description:     "unknown outcomes fall through to pending",
		}),
	)

	It("should preserve degraded flag in payload", func() {
		auditClient.RecordRegoEvaluation(ctx, analysis, aianalysis.OutcomeAutoApproved, true, 100, "degraded mode", "")

		Expect(mockStore.StoredEvents).To(HaveLen(1))
		payload, ok := mockStore.StoredEvents[0].EventData.GetAIAnalysisRegoEvaluationPayload()
		Expect(ok).To(BeTrue())
		Expect(payload.Degraded).To(BeTrue(), "Degraded flag should be preserved")
		Expect(payload.DurationMs).To(Equal(int32(100)), "Duration should be preserved")
		Expect(payload.Reason).To(Equal("degraded mode"), "Reason should be preserved")
	})

	// Issue #2005 (follow-up to #1981): the audit trail must carry the pinned
	// policy hash so a Rego evaluation event can be attributed to the exact
	// policy bundle revision from the audit event alone (BR-AI-030).
	It("UT-AI-2005-001: should include PolicyHash in payload when provided", func() {
		const expectedHash = "a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f9"
		auditClient.RecordRegoEvaluation(ctx, analysis, aianalysis.OutcomeAutoApproved, false, 50, "policy allows", expectedHash)

		Expect(mockStore.StoredEvents).To(HaveLen(1))
		payload, ok := mockStore.StoredEvents[0].EventData.GetAIAnalysisRegoEvaluationPayload()
		Expect(ok).To(BeTrue())
		hash, hasHash := payload.PolicyHash.Get()
		Expect(hasHash).To(BeTrue(), "BR-AI-030: audit trail must carry the policy hash when provided")
		Expect(hash).To(Equal(expectedHash))
	})

	It("UT-AI-2005-002: should omit PolicyHash when no policy was loaded", func() {
		auditClient.RecordRegoEvaluation(ctx, analysis, "error", true, 50, "no policy loaded", "")

		Expect(mockStore.StoredEvents).To(HaveLen(1))
		payload, ok := mockStore.StoredEvents[0].EventData.GetAIAnalysisRegoEvaluationPayload()
		Expect(ok).To(BeTrue())
		_, hasHash := payload.PolicyHash.Get()
		Expect(hasHash).To(BeFalse(), "no hash to attribute when no policy was loaded")
	})
})

// ========================================
// Unit Tests: RecordConfigReloaded (GAP-11, Issue #2285)
// ========================================
// BR-AUDIT-002 / DD-AUDIT-003: CA-cert hot-reload audit-trail parity with
// Gateway's shipped gateway.config.{reloaded,rejected} events.
var _ = Describe("AuditClient RecordConfigReloaded", func() {
	var (
		mockStore   *mockAuditStore
		auditClient *audit.AuditClient
		ctx         context.Context
	)

	BeforeEach(func() {
		mockStore = newMockAuditStore()
		auditClient = audit.NewAuditClient(mockStore, logr.Discard())
		ctx = context.Background()
	})

	It("UT-AI-2285-001: should emit aianalysis.config.reloaded on successful reload", func() {
		auditClient.RecordConfigReloaded(ctx, "ca_cert", nil)

		Expect(mockStore.StoredEvents).To(HaveLen(1))
		event := mockStore.StoredEvents[0]
		Expect(event.EventType).To(Equal(audit.EventTypeConfigReloaded))
		Expect(event.EventOutcome).To(Equal(ogenclient.AuditEventRequestEventOutcomeSuccess))

		Expect(event.EventData.IsAIAnalysisConfigReloadedPayload()).To(BeTrue())
		payload, ok := event.EventData.GetAIAnalysisConfigReloadedPayload()
		Expect(ok).To(BeTrue())
		Expect(payload.Component).To(Equal("ca_cert"))
	})

	It("UT-AI-2285-002: should emit aianalysis.config.rejected with reason on failed reload", func() {
		reloadErr := errors.New("invalid PEM content")
		auditClient.RecordConfigReloaded(ctx, "ca_cert", reloadErr)

		Expect(mockStore.StoredEvents).To(HaveLen(1))
		event := mockStore.StoredEvents[0]
		Expect(event.EventType).To(Equal(audit.EventTypeConfigRejected))
		Expect(event.EventOutcome).To(Equal(ogenclient.AuditEventRequestEventOutcomeFailure))

		Expect(event.EventData.IsAIAnalysisConfigRejectedPayload()).To(BeTrue())
		payload, ok := event.EventData.GetAIAnalysisConfigRejectedPayload()
		Expect(ok).To(BeTrue())
		Expect(payload.Component).To(Equal("ca_cert"))
		Expect(payload.RejectionReason).To(Equal("invalid PEM content"))
	})
})
