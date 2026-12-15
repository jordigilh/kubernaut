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

package audit_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"

	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	prodaudit "github.com/jordigilh/kubernaut/pkg/remediationorchestrator/audit"
	"github.com/jordigilh/kubernaut/test/shared/validators"
)

func TestAuditManager(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Remediation Orchestrator Audit Manager Suite")
}

var _ = Describe("Audit Manager", func() {
	var manager *prodaudit.Manager

	BeforeEach(func() {
		manager = prodaudit.NewManager(prodaudit.ServiceName)
	})

	// Helper to convert AuditEventRequest to AuditEvent for validation
	// Both types share core audit fields
	toAuditEvent := func(req *ogenclient.AuditEventRequest) ogenclient.AuditEvent {
		event := ogenclient.AuditEvent{
			ActorID:       req.ActorID,
			ActorType:     req.ActorType,
			CorrelationID: req.CorrelationID,
			DurationMs:    req.DurationMs,
			EventAction:   req.EventAction,
			EventCategory: ogenclient.AuditEventEventCategory(req.EventCategory),
			EventOutcome:  ogenclient.AuditEventEventOutcome(req.EventOutcome),
			EventType:     req.EventType,
			Namespace:     req.Namespace,
			ResourceID:    req.ResourceID,
			ResourceType:  req.ResourceType,
			Severity:      req.Severity,
		}

		// Convert EventData discriminated union from Request to Event types
		// Map the discriminator and copy the payload
		if payload, ok := req.EventData.GetRemediationOrchestratorAuditPayload(); ok {
			// Map RequestEventDataType → EventEventDataType discriminator
			var eventDataType ogenclient.AuditEventEventDataType
			switch req.EventData.Type {
			case ogenclient.AuditEventRequestEventDataOrchestratorLifecycleStartedAuditEventRequestEventData:
				eventDataType = ogenclient.AuditEventEventDataOrchestratorLifecycleStartedAuditEventEventData
			case ogenclient.AuditEventRequestEventDataOrchestratorLifecycleTransitionedAuditEventRequestEventData:
				eventDataType = ogenclient.AuditEventEventDataOrchestratorLifecycleTransitionedAuditEventEventData
			case ogenclient.AuditEventRequestEventDataOrchestratorLifecycleCompletedAuditEventRequestEventData:
				eventDataType = ogenclient.AuditEventEventDataOrchestratorLifecycleCompletedAuditEventEventData
			case ogenclient.AuditEventRequestEventDataOrchestratorLifecycleFailedAuditEventRequestEventData:
				eventDataType = ogenclient.AuditEventEventDataOrchestratorLifecycleFailedAuditEventEventData
			case ogenclient.AuditEventRequestEventDataOrchestratorApprovalRequestedAuditEventRequestEventData:
				eventDataType = ogenclient.AuditEventEventDataOrchestratorApprovalRequestedAuditEventEventData
			case ogenclient.AuditEventRequestEventDataOrchestratorApprovalApprovedAuditEventRequestEventData:
				eventDataType = ogenclient.AuditEventEventDataOrchestratorApprovalApprovedAuditEventEventData
			case ogenclient.AuditEventRequestEventDataOrchestratorApprovalRejectedAuditEventRequestEventData:
				eventDataType = ogenclient.AuditEventEventDataOrchestratorApprovalRejectedAuditEventEventData
			case ogenclient.AuditEventRequestEventDataOrchestratorApprovalCancelledAuditEventRequestEventData:
				eventDataType = ogenclient.AuditEventEventDataOrchestratorApprovalCancelledAuditEventEventData
			case ogenclient.AuditEventRequestEventDataOrchestratorRemediationManualReviewAuditEventRequestEventData:
				eventDataType = ogenclient.AuditEventEventDataOrchestratorRemediationManualReviewAuditEventEventData
			case ogenclient.AuditEventRequestEventDataOrchestratorRoutingBlockedAuditEventRequestEventData:
				eventDataType = ogenclient.AuditEventEventDataOrchestratorRoutingBlockedAuditEventEventData
			case ogenclient.AuditEventRequestEventDataRemediationWorkflowCreatedAuditEventRequestEventData:
				eventDataType = ogenclient.AuditEventEventDataRemediationWorkflowCreatedAuditEventEventData
			case ogenclient.AuditEventRequestEventDataOrchestratorLifecycleVerifyingStartedAuditEventRequestEventData:
				eventDataType = ogenclient.AuditEventEventDataOrchestratorLifecycleVerifyingStartedAuditEventEventData
			case ogenclient.AuditEventRequestEventDataOrchestratorLifecycleVerificationCompletedAuditEventRequestEventData:
				eventDataType = ogenclient.AuditEventEventDataOrchestratorLifecycleVerificationCompletedAuditEventEventData
			case ogenclient.AuditEventRequestEventDataOrchestratorLifecycleVerificationTimedOutAuditEventRequestEventData:
				eventDataType = ogenclient.AuditEventEventDataOrchestratorLifecycleVerificationTimedOutAuditEventEventData
			default:
				// Unknown or not-yet-implemented event type - skip EventData conversion
				return event
			}
			event.EventData.SetRemediationOrchestratorAuditPayload(eventDataType, payload)
		}

		return event
	}

	Describe("NewManager", func() {
		It("should create manager with correct service name", func() {
			m := prodaudit.NewManager("test-service")
			event, err := m.BuildLifecycleStartedEvent("corr-1", "ns", "rr-1", "")
			Expect(err).ToNot(HaveOccurred(), "Manager must be functional after construction")
			Expect(event.Version).To(Equal("1.0"))
		})

	})

	// ========================================
	// BuildLifecycleStartedEvent Tests
	// Per DD-AUDIT-003: orchestrator.lifecycle.started (P1)
	// Per V1.0 Maturity: Using validators.ValidateAuditEvent for consistent validation
	// ========================================
	Describe("BuildLifecycleStartedEvent", func() {
		It("should build complete orchestrator.lifecycle.started event with all required fields", func() {
			event, err := manager.BuildLifecycleStartedEvent(
				"correlation-123",
				"default",
				"rr-test-001",
				"",
			)
			Expect(err).ToNot(HaveOccurred())

			// V1.0 Maturity: Use validators.ValidateAuditEvent for structured validation
			validators.ValidateAuditEvent(toAuditEvent(event), validators.ExpectedAuditEvent{
				// Required fields
				EventType:     prodaudit.EventTypeLifecycleStarted,
				EventCategory: ogenclient.AuditEventEventCategoryOrchestration,
				EventAction:   "started",
				EventOutcome:  ptr.To(ogenclient.AuditEventEventOutcomePending),
				CorrelationID: "correlation-123",

				// Optional fields
				Namespace:    ptr.To("default"),
				ActorType:    ptr.To("service"),
				ActorID:      ptr.To(prodaudit.ServiceName),
				ResourceType: ptr.To("RemediationRequest"),
				ResourceID:   ptr.To("rr-test-001"),

				// EventData validation
				EventDataFields: map[string]interface{}{
					"rr_name":   "rr-test-001",
					"namespace": "default",
				},
			})
		})

		It("should respect custom namespace", func() {
			event, err := manager.BuildLifecycleStartedEvent(
				"correlation-456",
				"production",
				"rr-prod-001",
				"",
			)
			Expect(err).ToNot(HaveOccurred())

			validators.ValidateAuditEvent(toAuditEvent(event), validators.ExpectedAuditEvent{
				EventType:     prodaudit.EventTypeLifecycleStarted,
				EventCategory: ogenclient.AuditEventEventCategoryOrchestration,
				EventAction:   "started",
				EventOutcome:  ptr.To(ogenclient.AuditEventEventOutcomePending),
				CorrelationID: "correlation-456",
				Namespace:     ptr.To("production"),
				ResourceID:    ptr.To("rr-prod-001"),
				EventDataFields: map[string]interface{}{
					"rr_name":   "rr-prod-001",
					"namespace": "production",
				},
			})
		})
	})

	// ========================================
	// Verifying Phase Audit Event Tests (#280)
	// F-3 SOC2 Fix: outer event_type must match EventData discriminator
	// ========================================
	Describe("BuildLifecycleVerifyingStartedEvent (#280)", func() {
		It("should build event with correct type and F-3 discriminator consistency", func() {
			event, err := manager.BuildLifecycleVerifyingStartedEvent(
				"corr-verify-001", "default", "rr-verify-001", "",
			)
			Expect(err).ToNot(HaveOccurred())
			Expect(event.EventType).To(Equal(prodaudit.EventTypeLifecycleVerifyingStarted))
			Expect(event.EventType).To(Equal(string(event.EventData.Type)),
				"F-3 SOC2: outer event_type must match EventData discriminator")
		})
	})

	Describe("BuildLifecycleVerificationCompletedEvent (#280)", func() {
		It("should build event with correct type and F-3 discriminator consistency", func() {
			event, err := manager.BuildLifecycleVerificationCompletedEvent(
				"corr-verify-002", "default", "rr-verify-002", "", "ea-verify-002", "Verified", 5000,
			)
			Expect(err).ToNot(HaveOccurred())
			Expect(event.EventType).To(Equal(prodaudit.EventTypeLifecycleVerificationCompleted))
			Expect(event.EventType).To(Equal(string(event.EventData.Type)),
				"F-3 SOC2: outer event_type must match EventData discriminator")
		})
	})

	Describe("BuildLifecycleVerificationTimedOutEvent (#280)", func() {
		It("should build event with correct type and F-3 discriminator consistency", func() {
			event, err := manager.BuildLifecycleVerificationTimedOutEvent(
				"corr-verify-003", "default", "rr-verify-003", "", "ea-verify-003", "", 30000,
			)
			Expect(err).ToNot(HaveOccurred())
			Expect(event.EventType).To(Equal(prodaudit.EventTypeLifecycleVerificationTimedOut))
			Expect(event.EventType).To(Equal(string(event.EventData.Type)),
				"F-3 SOC2: outer event_type must match EventData discriminator")
		})
	})

	// ========================================
	// BuildPhaseTransitionEvent Tests
	// Per DD-AUDIT-003: orchestrator.phase.transitioned (P1)
	// Per V1.0 Maturity: Using validators.ValidateAuditEvent for consistent validation
	// ========================================
	Describe("BuildPhaseTransitionEvent", func() {
		It("UT-AUDIT-2588-008: assigns a stable event ID for repeated phase-transition builds", func() {
			params := prodaudit.PhaseTransitionEventParams{
				CorrelationID: "correlation-2588",
				Namespace:     "default",
				RRName:        "rr-transition-2588",
				FromPhase:     "Executing",
				ToPhase:       "Cancelling",
				RRUID:         "rr-uid-2588",
				RequestID:     "default/rr-transition-2588:cancellation",
			}
			first, err := manager.BuildPhaseTransitionEvent(params)
			Expect(err).NotTo(HaveOccurred())
			second, err := manager.BuildPhaseTransitionEvent(params)
			Expect(err).NotTo(HaveOccurred())
			Expect(first.EventID.Set).To(BeTrue())
			Expect(second.EventID.Set).To(BeTrue())
			Expect(first.EventID.Value).To(Equal(second.EventID.Value))
		})

		It("should build complete orchestrator.lifecycle.transitioned event with all required fields", func() {
			event, err := manager.BuildPhaseTransitionEvent(prodaudit.PhaseTransitionEventParams{
				CorrelationID: "correlation-123",
				Namespace:     "default",
				RRName:        "rr-test-001",
				FromPhase:     "Analyzing",
				ToPhase:       "Executing",
			})
			Expect(err).ToNot(HaveOccurred())

			validators.ValidateAuditEvent(toAuditEvent(event), validators.ExpectedAuditEvent{
				EventType:     prodaudit.EventTypeLifecycleTransitioned,
				EventCategory: ogenclient.AuditEventEventCategoryOrchestration,
				EventAction:   "transitioned",
				EventOutcome:  ptr.To(ogenclient.AuditEventEventOutcomeSuccess),
				CorrelationID: "correlation-123",
				Namespace:     ptr.To("default"),
				ResourceID:    ptr.To("rr-test-001"),
				EventDataFields: map[string]interface{}{
					"from_phase": "Analyzing",
					"to_phase":   "Executing",
				},
			})
		})

		It("should handle all common phase transitions", func() {
			transitions := []struct {
				from string
				to   string
			}{
				{"Pending", "Processing"},
				{"Processing", "Analyzing"},
				{"Analyzing", "AwaitingApproval"},
				{"Analyzing", "Executing"},
				{"AwaitingApproval", "Executing"},
				{"Executing", "Verifying"},
				{"Verifying", "Completed"},
			}

			for _, t := range transitions {
				event, err := manager.BuildPhaseTransitionEvent(prodaudit.PhaseTransitionEventParams{
					CorrelationID: "correlation-123",
					Namespace:     "default",
					RRName:        "rr-test-001",
					FromPhase:     t.from,
					ToPhase:       t.to,
				})
				Expect(err).ToNot(HaveOccurred())

				validators.ValidateAuditEvent(toAuditEvent(event), validators.ExpectedAuditEvent{
					EventType:     prodaudit.EventTypeLifecycleTransitioned,
					EventCategory: ogenclient.AuditEventEventCategoryOrchestration,
					EventAction:   "transitioned",
					EventOutcome:  ptr.To(ogenclient.AuditEventEventOutcomeSuccess),
					CorrelationID: "correlation-123",
					EventDataFields: map[string]interface{}{
						"from_phase": t.from,
						"to_phase":   t.to,
					},
				})
			}
		})
	})

	Describe("BuildCancellationLifecycleEvent", func() {
		// BR-AUDIT-005 / DD-AUDIT-010: a retry may observe concurrent phase
		// progress or a different failure, but must not poison the audit batch
		// by binding changed logical content to an already claimed event ID.
		DescribeTable("UT-AUDIT-2588-010: distinguishes changed cancellation observations while deduplicating identical retries",
			func(change func(*prodaudit.CancellationLifecycleEventParams)) {
				params := prodaudit.CancellationLifecycleEventParams{
					CorrelationID: "rr-cancel-replay", Namespace: "system", RRName: "rr-cancel-replay",
					RRUID: "rr-cancel-replay-uid", RequestID: "system/rr-cancel-replay:cancellation",
					Stage: "request", FromPhase: "Pending", ToPhase: "Cancelling",
				}
				first, err := manager.BuildCancellationLifecycleEvent(params)
				Expect(err).NotTo(HaveOccurred())
				change(&params)
				changed, err := manager.BuildCancellationLifecycleEvent(params)
				Expect(err).NotTo(HaveOccurred())
				replayed, err := manager.BuildCancellationLifecycleEvent(params)
				Expect(err).NotTo(HaveOccurred())
				Expect(changed.EventID.Value).NotTo(Equal(first.EventID.Value), "different logical content must never reuse an audit ID")
				Expect(replayed.EventID.Value).To(Equal(changed.EventID.Value), "identical observations must remain idempotent")
				Expect(changed.CorrelationID).To(Equal(first.CorrelationID))
			},
			Entry("phase progressed after an unsuccessful cancellation status update", func(p *prodaudit.CancellationLifecycleEventParams) { p.FromPhase = "Processing" }),
			Entry("actor attribution changed", func(p *prodaudit.CancellationLifecycleEventParams) { p.ActorID = "kubernetes-api" }),
		)

		It("UT-AUDIT-2588-011: retains distinct failure evidence without conflicting IDs (BR-AUDIT-005)", func() {
			params := prodaudit.CancellationLifecycleEventParams{
				CorrelationID: "rr-cancel-failures", Namespace: "system", RRName: "rr-cancel-failures",
				RRUID: "rr-cancel-failures-uid", RequestID: "system/rr-cancel-failures:cancellation",
				Stage: "child.workflowexecution.failed", FromPhase: "cancellation.workflowexecution.requested",
				ToPhase: "cancellation.workflowexecution.failed", FailurePhase: "WorkflowExecution",
				Failure: errors.New("backend lookup timed out"),
			}
			first, err := manager.BuildCancellationLifecycleEvent(params)
			Expect(err).NotTo(HaveOccurred())
			params.Failure = errors.New("backend access denied")
			second, err := manager.BuildCancellationLifecycleEvent(params)
			Expect(err).NotTo(HaveOccurred())
			replayed, err := manager.BuildCancellationLifecycleEvent(params)
			Expect(err).NotTo(HaveOccurred())
			Expect(second.EventID.Value).NotTo(Equal(first.EventID.Value))
			Expect(replayed.EventID.Value).To(Equal(second.EventID.Value))
			payload, ok := second.EventData.GetRemediationOrchestratorAuditPayload()
			Expect(ok).To(BeTrue())
			Expect(payload.ErrorDetails.Value.Message).To(ContainSubstring("backend access denied"))
		})

		It("UT-AUDIT-2588-001: builds a correlated, deterministic typed event", func() {
			params := prodaudit.CancellationLifecycleEventParams{
				CorrelationID: "rr-cancel-audit",
				Namespace:     "system",
				RRName:        "rr-cancel-audit",
				RRUID:         "rr-cancel-audit-uid-1",
				Stage:         "backend.workflowexecution.termination_verified",
				FromPhase:     "cancellation.workflowexecution.stop_requested",
				ToPhase:       "cancellation.workflowexecution.termination_verified",
				ActorType:     "service",
				ActorID:       prodaudit.ServiceName,
			}
			first, err := manager.BuildCancellationLifecycleEvent(params)
			Expect(err).NotTo(HaveOccurred())
			second, err := manager.BuildCancellationLifecycleEvent(params)
			Expect(err).NotTo(HaveOccurred())

			Expect(first.EventID.Set).To(BeTrue())
			Expect(first.EventID.Value).To(Equal(second.EventID.Value))
			Expect(first.EventType).To(Equal(prodaudit.EventTypeLifecycleTransitioned))
			Expect(first.CorrelationID).To(Equal(params.CorrelationID))
			Expect(first.ActorType.Value).To(Equal("service"))
			Expect(first.ActorID.Value).To(Equal(prodaudit.ServiceName))
			Expect(string(first.EventData.Type)).To(Equal(first.EventType))

			secondRequestIdentity := params
			secondRequestIdentity.RRUID = "rr-cancel-audit-uid-2"
			third, err := manager.BuildCancellationLifecycleEvent(secondRequestIdentity)
			Expect(err).NotTo(HaveOccurred())
			Expect(third.EventID.Value).NotTo(Equal(first.EventID.Value))
		})

		It("UT-AUDIT-2588-002: builds a correlated failure event with standardized error details", func() {
			event, err := manager.BuildCancellationLifecycleEvent(prodaudit.CancellationLifecycleEventParams{
				CorrelationID: "rr-cancel-failure",
				Namespace:     "system",
				RRName:        "rr-cancel-failure",
				RRUID:         "rr-cancel-failure-uid",
				RequestID:     "system/rr-cancel-failure:cancellation",
				Stage:         "cancellation.workflowexecution.stop.failed",
				FromPhase:     "cancellation.workflowexecution.stop_requested",
				ToPhase:       "cancellation.workflowexecution.failed",
				FailurePhase:  "WorkflowExecution",
				Failure:       errors.New("backend termination could not be verified"),
				ActorType:     "service",
				ActorID:       prodaudit.ServiceName,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(event.EventOutcome).To(Equal(ogenclient.AuditEventRequestEventOutcomeFailure))
			Expect(event.EventAction).To(Equal(prodaudit.ActionFailed))
			payload, ok := event.EventData.GetRemediationOrchestratorAuditPayload()
			Expect(ok).To(BeTrue())
			Expect(payload.Outcome.Value).To(Equal(ogenclient.RemediationOrchestratorAuditPayloadOutcomeFailed))
			Expect(payload.ErrorDetails.Set).To(BeTrue())
			Expect(payload.ErrorDetails.Value.Message).To(ContainSubstring("backend termination could not be verified"))
			Expect(event.CorrelationID).To(Equal("rr-cancel-failure"))
		})
	})

	// ========================================
	// BuildCompletionEvent Tests
	// Per DD-AUDIT-003: orchestrator.lifecycle.completed (P1)
	// Per V1.0 Maturity: Using validators.ValidateAuditEvent for consistent validation
	// ========================================
	Describe("BuildCompletionEvent", func() {
		It("should build complete orchestrator.lifecycle.completed event with all required fields", func() {
			event, err := manager.BuildCompletionEvent(
				"correlation-123",
				"default",
				"rr-test-001",
				"",
				"Remediated",
				5000,
			)
			Expect(err).ToNot(HaveOccurred())

			validators.ValidateAuditEvent(toAuditEvent(event), validators.ExpectedAuditEvent{
				EventType:     prodaudit.EventTypeLifecycleCompleted,
				EventCategory: ogenclient.AuditEventEventCategoryOrchestration,
				EventAction:   "completed",
				EventOutcome:  ptr.To(ogenclient.AuditEventEventOutcomeSuccess),
				CorrelationID: "correlation-123",
				Namespace:     ptr.To("default"),
				ResourceID:    ptr.To("rr-test-001"),
				EventDataFields: map[string]interface{}{
					"outcome": "Remediated",
				},
			})

			// DurationMs is not part of validators.ExpectedAuditEvent, validate separately
			Expect(event.DurationMs.IsSet()).To(BeTrue())
			Expect(event.DurationMs.Value).To(Equal(5000))
		})

		It("should include correct duration and handle different outcomes", func() {
			event, err := manager.BuildCompletionEvent(
				"correlation-456",
				"production",
				"rr-prod-001",
				"",
				"NoActionRequired",
				12345,
			)
			Expect(err).ToNot(HaveOccurred())

			validators.ValidateAuditEvent(toAuditEvent(event), validators.ExpectedAuditEvent{
				EventType:     prodaudit.EventTypeLifecycleCompleted,
				EventCategory: ogenclient.AuditEventEventCategoryOrchestration,
				EventAction:   "completed",
				EventOutcome:  ptr.To(ogenclient.AuditEventEventOutcomeSuccess),
				CorrelationID: "correlation-456",
				Namespace:     ptr.To("production"),
				ResourceID:    ptr.To("rr-prod-001"),
				EventDataFields: map[string]interface{}{
					"outcome": "NoActionRequired",
				},
			})

			Expect(event.DurationMs.IsSet()).To(BeTrue())
			Expect(event.DurationMs.Value).To(Equal(12345))
		})
	})

	// ========================================
	// BuildFailureEvent Tests
	// Per DD-AUDIT-003: orchestrator.lifecycle.completed (P1) with failure outcome
	// Per V1.0 Maturity: Using validators.ValidateAuditEvent for consistent validation
	// ========================================
	Describe("BuildFailureEvent", func() {
		It("should build complete orchestrator.lifecycle.completed event with failure outcome", func() {
			gr := schema.GroupResource{Group: "kubernaut.ai", Resource: "remediationrequests"}
			event, err := manager.BuildFailureEvent(prodaudit.FailureEventParams{
				CorrelationID: "correlation-123",
				Namespace:     "default",
				RRName:        "rr-test-001",
				FailurePhase:  string(remediationv1.FailurePhaseWorkflowExecution),
				FailureErr:    apierrors.NewForbidden(gr, "rr-test-001", fmt.Errorf("RBAC permission denied")),
				DurationMs:    5000,
			})
			Expect(err).ToNot(HaveOccurred())

			validators.ValidateAuditEvent(toAuditEvent(event), validators.ExpectedAuditEvent{
				EventType:     prodaudit.EventTypeLifecycleCompleted,
				EventCategory: ogenclient.AuditEventEventCategoryOrchestration,
				EventAction:   "completed",
				EventOutcome:  ptr.To(ogenclient.AuditEventEventOutcomeFailure),
				CorrelationID: "correlation-123",
				Namespace:     ptr.To("default"),
				ResourceID:    ptr.To("rr-test-001"),
				EventDataFields: map[string]interface{}{
					"outcome":       "Failed",
					"failure_phase": string(remediationv1.FailurePhaseWorkflowExecution),
				},
			})

			// Verify error_details.message contains the K8s error message
			eventDataBytes, _ := json.Marshal(event.EventData)
			var eventData map[string]interface{}
			_ = json.Unmarshal(eventDataBytes, &eventData)
			errorDetails := eventData["error_details"].(map[string]interface{})
			Expect(errorDetails["message"]).To(ContainSubstring("RBAC permission denied"))

			Expect(event.DurationMs.IsSet()).To(BeTrue())
			Expect(event.DurationMs.Value).To(Equal(5000))
		})

		// BR-AUDIT-005 Gap #7: Validate ErrorDetails structure in failure events
		It("should emit audit event with standardized ErrorDetails structure (Gap #7)", func() {
			event, err := manager.BuildFailureEvent(prodaudit.FailureEventParams{
				CorrelationID: "correlation-789",
				Namespace:     "production",
				RRName:        "rr-prod-002",
				FailurePhase:  string(remediationv1.FailurePhaseSignalProcessing),
				FailureErr:    apierrors.NewTimeoutError("timeout while enriching alert", 30),
				DurationMs:    15000,
			})
			Expect(err).ToNot(HaveOccurred())

			// Convert to map for EventData validation
			eventDataBytes, _ := json.Marshal(event.EventData)
			var eventData map[string]interface{}
			_ = json.Unmarshal(eventDataBytes, &eventData)

			// Validate error_details field exists (DD-ERROR-001)
			Expect(eventData).To(HaveKey("error_details"), "Should contain error_details field (Gap #7)")

			errorDetails, ok := eventData["error_details"].(map[string]interface{})
			Expect(ok).To(BeTrue(), "error_details should be a map")

			// Validate ErrorDetails structure per DD-ERROR-001
			Expect(errorDetails).To(HaveKey("code"), "Should have error code")
			Expect(errorDetails).To(HaveKey("message"), "Should have error message")
			Expect(errorDetails).To(HaveKey("component"), "Should have component name")
			Expect(errorDetails).To(HaveKey("retry_possible"), "Should have retry_possible indicator")

			// Validate values
			Expect(errorDetails["component"]).To(Equal("remediationorchestrator"), "Should identify remediationorchestrator component")
			Expect(errorDetails["code"]).To(MatchRegexp("^ERR_"), "Error code should start with ERR_")
			Expect(errorDetails["message"]).To(ContainSubstring(string(remediationv1.FailurePhaseSignalProcessing)), "Message should include failure phase")
			Expect(errorDetails["message"]).To(ContainSubstring("timeout"), "Message should include failure reason")
			Expect(errorDetails["retry_possible"]).To(BeAssignableToTypeOf(false), "retry_possible should be boolean")

			// Validate timeout errors are marked as retryable (business logic)
			Expect(errorDetails["code"]).To(Equal("ERR_TIMEOUT_REMEDIATION"), "Timeout errors should use ERR_TIMEOUT_REMEDIATION code")
			Expect(errorDetails["retry_possible"]).To(BeTrue(), "Timeout errors should be retryable")
		})

		It("should handle different failure phases and reasons with correct duration", func() {
			event, err := manager.BuildFailureEvent(prodaudit.FailureEventParams{
				CorrelationID: "correlation-456",
				Namespace:     "production",
				RRName:        "rr-prod-001",
				FailurePhase:  string(remediationv1.FailurePhaseSignalProcessing),
				FailureErr:    apierrors.NewTimeoutError("Enrichment timeout", 30),
				DurationMs:    10000,
			})
			Expect(err).ToNot(HaveOccurred())

			validators.ValidateAuditEvent(toAuditEvent(event), validators.ExpectedAuditEvent{
				EventType:     prodaudit.EventTypeLifecycleCompleted,
				EventCategory: ogenclient.AuditEventEventCategoryOrchestration,
				EventAction:   "completed",
				EventOutcome:  ptr.To(ogenclient.AuditEventEventOutcomeFailure),
				CorrelationID: "correlation-456",
				Namespace:     ptr.To("production"),
				ResourceID:    ptr.To("rr-prod-001"),
				EventDataFields: map[string]interface{}{
					"outcome":       "Failed",
					"failure_phase": string(remediationv1.FailurePhaseSignalProcessing),
				},
			})

			// Verify error_details.message contains the timeout error message
			eventDataBytes, _ := json.Marshal(event.EventData)
			var eventData map[string]interface{}
			_ = json.Unmarshal(eventDataBytes, &eventData)
			errorDetails := eventData["error_details"].(map[string]interface{})
			Expect(errorDetails["message"]).To(ContainSubstring("Enrichment timeout"))

			Expect(event.DurationMs.IsSet()).To(BeTrue())
			Expect(event.DurationMs.Value).To(Equal(10000))
		})

		// BR-AUDIT-005 Gap #7: Error Code Mapping Unit Tests
		// Per DD-TEST-008: Error code mapping belongs in unit tests, not integration tests
		// F-6: Error code mapping now uses typed errors via ClassifyError
		Context("Gap #7: Error Code Mapping Logic", func() {
			It("should map apierrors.IsInvalid to ERR_INVALID_CONFIG", func() {
				gk := schema.GroupKind{Group: "kubernaut.ai", Kind: "RemediationRequest"}
				event, err := manager.BuildFailureEvent(prodaudit.FailureEventParams{
					CorrelationID: "correlation-001",
					Namespace:     "default",
					RRName:        "rr-test",
					FailurePhase:  string(remediationv1.FailurePhaseConfiguration),
					FailureErr:    apierrors.NewInvalid(gk, "rr-test", nil),
					DurationMs:    1000,
				})
				Expect(err).ToNot(HaveOccurred())

				eventDataBytes, _ := json.Marshal(event.EventData)
				var eventData map[string]interface{}
				_ = json.Unmarshal(eventDataBytes, &eventData)

				errorDetails := eventData["error_details"].(map[string]interface{})
				Expect(errorDetails["code"]).To(Equal("ERR_INVALID_CONFIG"), "Invalid K8s input should map to ERR_INVALID_CONFIG")
				Expect(errorDetails["retry_possible"]).To(BeFalse(), "Invalid config is permanent error")
				Expect(errorDetails["component"]).To(Equal("remediationorchestrator"))
			})

			It("should map apierrors.IsForbidden to ERR_K8S_FORBIDDEN", func() {
				gr := schema.GroupResource{Group: "kubernaut.ai", Resource: "signalprocessings"}
				event, err := manager.BuildFailureEvent(prodaudit.FailureEventParams{
					CorrelationID: "correlation-002",
					Namespace:     "default",
					RRName:        "rr-test",
					FailurePhase:  string(remediationv1.FailurePhaseSignalProcessing),
					FailureErr:    apierrors.NewForbidden(gr, "sp-test", fmt.Errorf("RBAC denied")),
					DurationMs:    1000,
				})
				Expect(err).ToNot(HaveOccurred())

				eventDataBytes, _ := json.Marshal(event.EventData)
				var eventData map[string]interface{}
				_ = json.Unmarshal(eventDataBytes, &eventData)

				errorDetails := eventData["error_details"].(map[string]interface{})
				Expect(errorDetails["code"]).To(Equal("ERR_K8S_FORBIDDEN"), "K8s forbidden should map to ERR_K8S_FORBIDDEN")
				Expect(errorDetails["retry_possible"]).To(BeFalse(), "RBAC errors are permanent")
			})

			It("should map unknown errors to ERR_INTERNAL_ORCHESTRATION", func() {
				event, err := manager.BuildFailureEvent(prodaudit.FailureEventParams{
					CorrelationID: "correlation-003",
					Namespace:     "default",
					RRName:        "rr-test",
					FailurePhase:  "unknown",
					FailureErr:    fmt.Errorf("unexpected panic in reconciler"),
					DurationMs:    1000,
				})
				Expect(err).ToNot(HaveOccurred())

				eventDataBytes, _ := json.Marshal(event.EventData)
				var eventData map[string]interface{}
				_ = json.Unmarshal(eventDataBytes, &eventData)

				errorDetails := eventData["error_details"].(map[string]interface{})
				Expect(errorDetails["code"]).To(Equal("ERR_INTERNAL_ORCHESTRATION"), "Unknown errors should map to ERR_INTERNAL_ORCHESTRATION")
				Expect(errorDetails["retry_possible"]).To(BeFalse(), "DD-ERROR-001: unrecognized errors default to non-retryable")
				Expect(errorDetails["message"]).To(ContainSubstring("unexpected panic"))
			})

			It("should map apierrors.IsNotFound to ERR_K8S_NOT_FOUND", func() {
				gr := schema.GroupResource{Group: "kubernaut.ai", Resource: "workflowexecutions"}
				event, err := manager.BuildFailureEvent(prodaudit.FailureEventParams{
					CorrelationID: "correlation-004",
					Namespace:     "default",
					RRName:        "rr-test",
					FailurePhase:  string(remediationv1.FailurePhaseWorkflowExecution),
					FailureErr:    apierrors.NewNotFound(gr, "wfe-test"),
					DurationMs:    1000,
				})
				Expect(err).ToNot(HaveOccurred())

				eventDataBytes, _ := json.Marshal(event.EventData)
				var eventData map[string]interface{}
				_ = json.Unmarshal(eventDataBytes, &eventData)

				errorDetails := eventData["error_details"].(map[string]interface{})
				Expect(errorDetails["code"]).To(Equal("ERR_K8S_NOT_FOUND"), "K8s not found should map to ERR_K8S_NOT_FOUND")
				Expect(errorDetails["retry_possible"]).To(BeTrue(), "K8s not found errors are retryable")
				Expect(errorDetails["message"]).To(ContainSubstring("not found"))
			})
		})
	})

	// ========================================
	// BuildApprovalRequestedEvent Tests
	// Related to ADR-040 (RemediationApprovalRequest)
	// ========================================
	// ========================================
	// BuildApprovalRequestedEvent Tests
	// Related to ADR-040 (RemediationApprovalRequest)
	// Per V1.0 Maturity: Using validators.ValidateAuditEvent for consistent validation
	// ========================================
	Describe("BuildApprovalRequestedEvent", func() {
		It("should build complete orchestrator.approval.requested event with all required fields", func() {
			requiredBy := time.Now().Add(24 * time.Hour)
			event, err := manager.BuildApprovalRequestedEvent(
				prodaudit.ApprovalEventContext{
					CorrelationID: "correlation-123",
					Namespace:     "default",
					RRName:        "rr-test-001",
					RARName:       "rar-rr-test-001",
				},
				"wf-scale-deployment",
				"85%",
				requiredBy,
			)
			Expect(err).ToNot(HaveOccurred())

			validators.ValidateAuditEvent(toAuditEvent(event), validators.ExpectedAuditEvent{
				EventType:     prodaudit.EventTypeApprovalRequested,
				EventCategory: ogenclient.AuditEventEventCategoryOrchestration,
				EventAction:   "approval_requested",
				EventOutcome:  ptr.To(ogenclient.AuditEventEventOutcomePending),
				CorrelationID: "correlation-123",
				Namespace:     ptr.To("default"),
				ResourceType:  ptr.To("RemediationApprovalRequest"),
				ResourceID:    ptr.To("rar-rr-test-001"),
				EventDataFields: map[string]interface{}{
					"rar_name":    "rar-rr-test-001",
					"rr_name":     "rr-test-001",
					"workflow_id": "wf-scale-deployment",
					"confidence":  "85%",
				},
			})
		})
	})

	// ========================================
	// BuildApprovalDecisionEvent Tests
	// Related to ADR-040 (RemediationApprovalRequest)
	// ========================================
	Describe("BuildApprovalDecisionEvent", func() {
		It("should build approved event with correct type", func() {
			event, err := manager.BuildApprovalDecisionEvent(
				prodaudit.ApprovalEventContext{
					CorrelationID: "correlation-123",
					Namespace:     "default",
					RRName:        "rr-test-001",
					RARName:       "rar-rr-test-001",
				},
				"Approved",
				"operator@example.com",
				"Looks good",
			)
			Expect(err).ToNot(HaveOccurred())
			Expect(event.EventType).To(Equal(prodaudit.EventTypeApprovalApproved))
			Expect(event.EventOutcome).To(Equal(ogenclient.AuditEventRequestEventOutcome("success")))
		})

		It("should build rejected event with correct type", func() {
			event, err := manager.BuildApprovalDecisionEvent(
				prodaudit.ApprovalEventContext{
					CorrelationID: "correlation-123",
					Namespace:     "default",
					RRName:        "rr-test-001",
					RARName:       "rar-rr-test-001",
				},
				"Rejected",
				"admin@example.com",
				"Too risky",
			)
			Expect(err).ToNot(HaveOccurred())
			Expect(event.EventType).To(Equal(prodaudit.EventTypeApprovalRejected))
			Expect(event.EventOutcome).To(Equal(ogenclient.AuditEventRequestEventOutcome("failure")))
		})

		It("UT-AUDIT-2588-009: should build cancelled event with service actor and correlation", func() {
			event, err := manager.BuildApprovalDecisionEvent(
				prodaudit.ApprovalEventContext{
					CorrelationID: "rr-cancel-audit",
					Namespace:     "default",
					RRName:        "rr-cancel-audit",
					ClusterID:     "prod-east-1",
					RARName:       "rar-rr-cancel-audit",
				},
				"Cancelled",
				"system",
				"parent RemediationRequest cancellation",
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(event.EventType).To(Equal(prodaudit.EventTypeApprovalCancelled))
			Expect(event.EventAction).To(Equal(prodaudit.ActionCancelled))
			Expect(event.EventOutcome).To(Equal(ogenclient.AuditEventRequestEventOutcome("failure")))
			Expect(event.CorrelationID).To(Equal("rr-cancel-audit"))
			Expect(event.ActorType.Value).To(Equal("service"))
			Expect(event.ActorID.Value).To(Equal(prodaudit.ServiceName))
		})

		It("should build expired event with correct type", func() {
			event, err := manager.BuildApprovalDecisionEvent(
				prodaudit.ApprovalEventContext{
					CorrelationID: "correlation-123",
					Namespace:     "default",
					RRName:        "rr-test-001",
					RARName:       "rar-rr-test-001",
				},
				"Expired",
				"system",
				"Approval deadline passed",
			)
			Expect(err).ToNot(HaveOccurred())
			// M-4: Expired uses PayloadEventType (orchestrator.approval.rejected)
			// because there is no separate "expired" discriminator in the OpenAPI spec
			Expect(event.EventType).To(Equal(prodaudit.EventTypeApprovalRejected))
			Expect(event.EventOutcome).To(Equal(ogenclient.AuditEventRequestEventOutcome("failure")))
		})

		It("should set actor type to user for non-system decisions", func() {
			event, err := manager.BuildApprovalDecisionEvent(
				prodaudit.ApprovalEventContext{
					CorrelationID: "correlation-123",
					Namespace:     "default",
					RRName:        "rr-test-001",
					RARName:       "rar-rr-test-001",
				},
				"Approved",
				"operator@example.com",
				"LGTM",
			)
			Expect(err).ToNot(HaveOccurred())
			Expect(event.ActorType.Value).To(Equal("user"))
			Expect(event.ActorID.Value).To(Equal("operator@example.com"))
		})

		It("should set actor type to service for system decisions", func() {
			event, err := manager.BuildApprovalDecisionEvent(
				prodaudit.ApprovalEventContext{
					CorrelationID: "correlation-123",
					Namespace:     "default",
					RRName:        "rr-test-001",
					RARName:       "rar-rr-test-001",
				},
				"Expired",
				"system",
				"Timeout",
			)
			Expect(err).ToNot(HaveOccurred())
			Expect(event.ActorType.Value).To(Equal("service"))
			Expect(event.ActorID.Value).To(Equal(prodaudit.ServiceName))
		})
	})

	// ========================================
	// BuildManualReviewEvent Tests
	// Related to BR-ORCH-036 (Manual Review Notifications)
	// ========================================
	Describe("BuildManualReviewEvent", func() {
		It("should build event with orchestrator prefix", func() {
			event, err := manager.BuildManualReviewEvent(
				"correlation-123",
				"default",
				"rr-test-001",
				"",
				"WorkflowResolutionFailed",
				"NoMatchingWorkflow",
				"nr-manual-review-001",
			)
			Expect(err).ToNot(HaveOccurred())
			Expect(event.EventType).To(Equal(prodaudit.EventTypeManualReview))
		})

		It("should set event outcome to pending", func() {
			event, err := manager.BuildManualReviewEvent(
				"correlation-123",
				"default",
				"rr-test-001",
				"",
				"InvestigationInconclusive",
				"LLMUncertain",
				"nr-manual-review-001",
			)
			Expect(err).ToNot(HaveOccurred())
			Expect(event.EventOutcome).To(Equal(ogenclient.AuditEventRequestEventOutcome("pending")))
		})

		It("should set severity to warning", func() {
			event, err := manager.BuildManualReviewEvent(
				"correlation-123",
				"default",
				"rr-test-001",
				"",
				"ExhaustedRetries",
				"MaxRetriesReached",
				"nr-manual-review-001",
			)
			Expect(err).ToNot(HaveOccurred())
			Expect(event.Severity.IsSet()).To(BeTrue(), "Severity must be set for manual review events")
			Expect(event.Severity.Value).To(Equal("warning"))
		})

		It("should include reason and sub-reason in event data", func() {
			event, err := manager.BuildManualReviewEvent(
				"correlation-123",
				"default",
				"rr-test-001",
				"",
				"WorkflowResolutionFailed",
				"MultipleWorkflowsMatched",
				"nr-manual-review-001",
			)
			Expect(err).ToNot(HaveOccurred())

			var data prodaudit.ManualReviewData
			// EventData is map[string]interface{} in OpenAPI spec, marshal then unmarshal
			eventDataBytes, _ := json.Marshal(event.EventData)
			err = json.Unmarshal(eventDataBytes, &data)
			Expect(err).ToNot(HaveOccurred())
			Expect(data.Reason).To(Equal("WorkflowResolutionFailed"))
			Expect(data.SubReason).To(Equal("MultipleWorkflowsMatched"))
			Expect(data.NotificationN).To(Equal("nr-manual-review-001"))
		})
	})

	// ========================================
	// BuildRoutingBlockedEvent Tests
	// Per DD-RO-002: Routing Engine blocking conditions
	// F-3 SOC2 Fix: event_type consistency validation
	// ========================================
	Describe("BuildRoutingBlockedEvent", func() {
		DescribeTable("should set correct audit event fields",
			func(fieldName string, validate func(event *ogenclient.AuditEventRequest)) {
				blockData := &prodaudit.RoutingBlockedData{
					BlockReason:    "CooldownActive",
					BlockMessage:   "Cooldown period active for this resource",
					FromPhase:      "Pending",
					ToPhase:        "Blocked",
					TargetResource: "deployment/nginx",
				}
				event, err := manager.BuildRoutingBlockedEvent(
					"corr-routing-001",
					"production",
					"rr-blocked-001",
					"",
					"Pending",
					blockData,
				)
				Expect(err).ToNot(HaveOccurred())
				validate(event)
			},
			Entry("event_type = orchestrator.routing.blocked",
				"event_type",
				func(event *ogenclient.AuditEventRequest) {
					Expect(event.EventType).To(Equal(prodaudit.EventTypeRoutingBlocked))
				},
			),
			Entry("event_category = orchestration",
				"event_category",
				func(event *ogenclient.AuditEventRequest) {
					Expect(event.EventCategory).To(Equal(ogenclient.AuditEventRequestEventCategory("orchestration")))
				},
			),
			Entry("event_outcome = pending",
				"event_outcome",
				func(event *ogenclient.AuditEventRequest) {
					Expect(event.EventOutcome).To(Equal(ogenclient.AuditEventRequestEventOutcome("pending")))
				},
			),
			Entry("correlation_id set correctly",
				"correlation_id",
				func(event *ogenclient.AuditEventRequest) {
					Expect(event.CorrelationID).To(Equal("corr-routing-001"))
				},
			),
			Entry("namespace set correctly",
				"namespace",
				func(event *ogenclient.AuditEventRequest) {
					namespace, hasNamespace := event.Namespace.Get()
					Expect(hasNamespace).To(BeTrue())
					Expect(namespace).To(Equal("production"))
				},
			),
			Entry("resource_id set to RR name",
				"resource_id",
				func(event *ogenclient.AuditEventRequest) {
					resourceID, hasResourceID := event.ResourceID.Get()
					Expect(hasResourceID).To(BeTrue())
					Expect(resourceID).To(Equal("rr-blocked-001"))
				},
			),
			Entry("F-3 consistency: outer event_type matches EventData discriminator",
				"consistency",
				func(event *ogenclient.AuditEventRequest) {
					Expect(event.EventType).To(Equal(string(event.EventData.Type)),
						"F-3 SOC2 Fix: outer event_type must match EventData discriminator")
				},
			),
		)

		// UT-RO-AUDIT-2663-001 proves the complete routing-blocked payload is
		// reconstructable from the persisted event alone (AUDIT_EVENT_CATALOG
		// Known Gap #4). BR-AUDIT-005 reconstruction, SOC2 CC7.2 monitoring,
		// FedRAMP AU-3 audit-record content, OWASP ASVS 7.1.2 structured records.
		It("UT-RO-AUDIT-2663-001: preserves the complete RoutingBlockedData payload [BR-AUDIT-005, SOC2 CC7.2, FedRAMP AU-3, OWASP ASVS 7.1.2]", func() {
			blockedUntil := "2026-11-12T10:11:12Z"
			blockData := &prodaudit.RoutingBlockedData{
				BlockReason:         "CooldownActive",
				BlockMessage:        "cooldown is active",
				FromPhase:           "Analyzing",
				ToPhase:             "Blocked",
				WorkflowID:          "workflow-1",
				TargetResource:      "payments/Deployment/api",
				RequeueAfterSeconds: 30,
				BlockedUntil:        &blockedUntil,
				BlockingWFE:         "wfe-1",
				DuplicateOf:         "rr-original",
				ConsecutiveFailures: 2,
				BackoffSeconds:      15,
				RecentWFE:           "wfe-0",
			}

			event, err := manager.BuildRoutingBlockedEvent("corr-routing-full", "production", "rr-blocked-001", "cluster-a", "Pending", blockData)
			Expect(err).ToNot(HaveOccurred())

			payload, ok := event.EventData.GetRemediationOrchestratorAuditPayload()
			Expect(ok).To(BeTrue(), "event_data must carry the typed routing-blocked payload")

			Expect(payload.FromPhase.Value).To(Equal("Analyzing"),
				"blockData.FromPhase must win over the legacy fromPhase parameter")
			Expect(payload.ToPhase.Value).To(Equal("Blocked"))
			Expect(payload.BlockReason.Value).To(Equal("CooldownActive"))
			Expect(payload.BlockMessage.Value).To(Equal("cooldown is active"))
			Expect(payload.WorkflowID.Value).To(Equal("workflow-1"))
			Expect(payload.TargetResource.Value).To(Equal("payments/Deployment/api"))
			Expect(payload.RequeueAfterSeconds.Value).To(Equal(30))
			Expect(payload.BlockedUntil.Value.Format(time.RFC3339)).To(Equal(blockedUntil))
			Expect(payload.BlockingWfe.Value).To(Equal("wfe-1"))
			Expect(payload.DuplicateOf.Value).To(Equal("rr-original"))
			Expect(payload.ConsecutiveFailures.Value).To(Equal(int32(2)))
			Expect(payload.BackoffSeconds.Value).To(Equal(15))
			Expect(payload.RecentWfe.Value).To(Equal("wfe-0"))
		})

		// UT-RO-AUDIT-2663-002: a nil payload must fail closed rather than
		// persist an event that cannot support AU-3 reconstruction.
		It("UT-RO-AUDIT-2663-002: rejects nil block data [BR-AUDIT-005, FedRAMP AU-3]", func() {
			event, err := manager.BuildRoutingBlockedEvent("corr-routing-nil", "production", "rr-blocked-002", "", "Pending", nil)
			Expect(err).To(HaveOccurred())
			Expect(event).To(BeNil())
		})

		// UT-RO-AUDIT-2663-003: an unparseable deadline is an integrity error,
		// never a silently dropped AU-3 field.
		It("UT-RO-AUDIT-2663-003: rejects malformed blocked_until [BR-AUDIT-005, SOC2 CC7.2, FedRAMP AU-3]", func() {
			blockedUntil := "not-a-timestamp"
			blockData := &prodaudit.RoutingBlockedData{
				BlockReason:  "ExponentialBackoff",
				BlockMessage: "backoff active",
				FromPhase:    "Pending",
				ToPhase:      "Blocked",
				BlockedUntil: &blockedUntil,
			}

			event, err := manager.BuildRoutingBlockedEvent("corr-routing-bad-time", "production", "rr-blocked-003", "", "Pending", blockData)
			Expect(err).To(HaveOccurred())
			Expect(event).To(BeNil())
		})

		// UT-RO-AUDIT-2663-005: absent optional evidence stays absent rather
		// than being persisted as an empty value (AU-3 content accuracy).
		It("UT-RO-AUDIT-2663-005: omits optional routing fields that are not applicable [BR-AUDIT-005, FedRAMP AU-3]", func() {
			blockData := &prodaudit.RoutingBlockedData{
				BlockReason:         "UnmanagedResource",
				BlockMessage:        "resource is outside Kubernaut scope",
				FromPhase:           "Pending",
				ToPhase:             "Blocked",
				TargetResource:      "payments/Pod/api",
				RequeueAfterSeconds: 5,
			}

			event, err := manager.BuildRoutingBlockedEvent("corr-routing-optional", "production", "rr-blocked-005", "", "Pending", blockData)
			Expect(err).ToNot(HaveOccurred())

			payload, ok := event.EventData.GetRemediationOrchestratorAuditPayload()
			Expect(ok).To(BeTrue())
			Expect(payload.WorkflowID.IsSet()).To(BeFalse(), "workflow_id is not applicable to a scope block")
			Expect(payload.BlockingWfe.IsSet()).To(BeFalse())
			Expect(payload.DuplicateOf.IsSet()).To(BeFalse())
			Expect(payload.RecentWfe.IsSet()).To(BeFalse())
			Expect(payload.BlockedUntil.IsSet()).To(BeFalse())
			Expect(payload.ConsecutiveFailures.IsSet()).To(BeFalse(),
				"a zero count means not applicable, so it must not be persisted")
			Expect(payload.BlockReason.Value).To(Equal("UnmanagedResource"))
			Expect(payload.TargetResource.Value).To(Equal("payments/Pod/api"))
		})

		// UT-RO-AUDIT-2663-004: legacy callers that only supply fromPhase still
		// produce a complete transition record (backward-compatible wiring).
		It("UT-RO-AUDIT-2663-004: falls back to the fromPhase argument when block data omits it [BR-AUDIT-005, FedRAMP AU-3]", func() {
			blockData := &prodaudit.RoutingBlockedData{
				BlockReason:  "ResourceBusy",
				BlockMessage: "resource busy",
				ToPhase:      "Blocked",
			}

			event, err := manager.BuildRoutingBlockedEvent("corr-routing-fallback", "production", "rr-blocked-004", "", "Analyzing", blockData)
			Expect(err).ToNot(HaveOccurred())

			payload, ok := event.EventData.GetRemediationOrchestratorAuditPayload()
			Expect(ok).To(BeTrue())
			Expect(payload.FromPhase.Value).To(Equal("Analyzing"))
		})
	})

	// ========================================
	// BuildRemediationWorkflowCreatedEvent Tests
	// Per DD-EM-002: Pre-remediation spec hash capture
	// Per ADR-EM-001 v1.5: RO emits remediation.workflow_created audit event
	// ========================================
	Describe("BuildRemediationWorkflowCreatedEvent", func() {
		It("should produce event with event_type = remediation.workflow_created", func() {
			event, err := manager.BuildRemediationWorkflowCreatedEvent(
				"correlation-hash-001",
				"default",
				"rr-hash-001",
				"",
				prodaudit.RemediationWorkflowCreatedData{
					PreRemediationSpecHash: "sha256:abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890",
					TargetResource:         "default/apps/v1/Deployment/nginx",
					WorkflowID:             "wf-scale-001",
					WorkflowVersion:        "1.0.0",
					ActionType:             "ScaleReplicas",
				},
			)
			Expect(err).ToNot(HaveOccurred())
			Expect(event.EventType).To(Equal("remediation.workflow_created"))
		})

		It("should include pre_remediation_spec_hash, target_resource, workflow_id, workflow_version in payload", func() {
			event, err := manager.BuildRemediationWorkflowCreatedEvent(
				"correlation-hash-002",
				"production",
				"rr-hash-002",
				"",
				prodaudit.RemediationWorkflowCreatedData{
					PreRemediationSpecHash: "sha256:1111111111111111111111111111111111111111111111111111111111111111",
					TargetResource:         "production/apps/v1/Deployment/api-server",
					WorkflowID:             "wf-restart-pods",
					WorkflowVersion:        "2.1.0",
					ActionType:             "RestartPod",
				},
			)
			Expect(err).ToNot(HaveOccurred())

			// Extract payload from EventData
			eventDataBytes, _ := json.Marshal(event.EventData)
			var eventData map[string]interface{}
			_ = json.Unmarshal(eventDataBytes, &eventData)

			Expect(eventData["pre_remediation_spec_hash"]).To(Equal("sha256:1111111111111111111111111111111111111111111111111111111111111111"))
			Expect(eventData["target_resource"]).To(Equal("production/apps/v1/Deployment/api-server"))
			Expect(eventData["workflow_id"]).To(Equal("wf-restart-pods"))
			Expect(eventData["workflow_version"]).To(Equal("2.1.0"))
		})

		It("should set event_type discriminator mapping correctly", func() {
			event, err := manager.BuildRemediationWorkflowCreatedEvent(
				"correlation-hash-003",
				"default",
				"rr-hash-003",
				"",
				prodaudit.RemediationWorkflowCreatedData{
					PreRemediationSpecHash: "sha256:abcdef",
					TargetResource:         "default/core/v1/Pod/test",
					WorkflowID:             "wf-test",
					WorkflowVersion:        "1.0.0",
					ActionType:             "ScaleReplicas",
				},
			)
			Expect(err).ToNot(HaveOccurred())

			// F-3 SOC2 Fix: outer event_type must match EventData discriminator
			Expect(event.EventType).To(Equal(string(event.EventData.Type)),
				"outer event_type must match EventData discriminator")
		})

		It("should handle empty workflow version gracefully", func() {
			event, err := manager.BuildRemediationWorkflowCreatedEvent(
				"correlation-hash-004",
				"default",
				"rr-hash-004",
				"",
				prodaudit.RemediationWorkflowCreatedData{
					PreRemediationSpecHash: "sha256:abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890",
					TargetResource:         "default/apps/v1/Deployment/nginx",
					WorkflowID:             "wf-scale-001",
					ActionType:             "ScaleReplicas",
				},
			)
			Expect(err).ToNot(HaveOccurred())
			Expect(event.Version).To(Equal("1.0"), "Event must have valid version even with empty workflow version")

			// Event should still be valid even with empty version
			eventDataBytes, _ := json.Marshal(event.EventData)
			var eventData map[string]interface{}
			_ = json.Unmarshal(eventDataBytes, &eventData)

			// Workflow version should be absent or empty since it was not set
			// The ogen OptString with empty string won't be serialized
			Expect(eventData["pre_remediation_spec_hash"]).To(Equal("sha256:abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"))
		})
	})

	// ========================================
	// Event Validation Tests
	// Per DD-AUDIT-002: All events must pass validation
	// ========================================
	Describe("Event Validation", func() {
		It("should create events that pass validation", func() {
			// Test all event builders produce valid events
			events := []*struct {
				name  string
				build func() error
			}{
				{
					name: "LifecycleStarted",
					build: func() error {
						_, err := manager.BuildLifecycleStartedEvent("corr", "ns", "rr", "")
						if err != nil {
							return err
						}
						// NOTE: OpenAPI types don't have Validate() method (DD-AUDIT-002 V2.0.1)
						// Validation is done through OpenAPI schema validation in pkg/audit
						return nil
					},
				},
				{
					name: "PhaseTransition",
					build: func() error {
						_, err := manager.BuildPhaseTransitionEvent(prodaudit.PhaseTransitionEventParams{
							CorrelationID: "corr",
							Namespace:     "ns",
							RRName:        "rr",
							FromPhase:     "Pending",
							ToPhase:       "Processing",
						})
						if err != nil {
							return err
						}
						// NOTE: OpenAPI types don't have Validate() method (DD-AUDIT-002 V2.0.1)
						// Validation is done through OpenAPI schema validation in pkg/audit
						return nil
					},
				},
				{
					name: "Completion",
					build: func() error {
						_, err := manager.BuildCompletionEvent("corr", "ns", "rr", "", "Remediated", 1000)
						if err != nil {
							return err
						}
						// NOTE: OpenAPI types don't have Validate() method (DD-AUDIT-002 V2.0.1)
						// Validation is done through OpenAPI schema validation in pkg/audit
						return nil
					},
				},
				{
					name: "Failure",
					build: func() error {
						_, err := manager.BuildFailureEvent(prodaudit.FailureEventParams{
							CorrelationID: "corr",
							Namespace:     "ns",
							RRName:        "rr",
							FailurePhase:  "phase",
							FailureErr:    fmt.Errorf("reason"),
							DurationMs:    1000,
						})
						if err != nil {
							return err
						}
						// NOTE: OpenAPI types don't have Validate() method (DD-AUDIT-002 V2.0.1)
						// Validation is done through OpenAPI schema validation in pkg/audit
						return nil
					},
				},
				{
					name: "ApprovalRequested",
					build: func() error {
						_, err := manager.BuildApprovalRequestedEvent(
							prodaudit.ApprovalEventContext{CorrelationID: "corr", Namespace: "ns", RRName: "rr", RARName: "rar"},
							"wf", "85%", time.Now())
						if err != nil {
							return err
						}
						// NOTE: OpenAPI types don't have Validate() method (DD-AUDIT-002 V2.0.1)
						// Validation is done through OpenAPI schema validation in pkg/audit
						return nil
					},
				},
				{
					name: "ApprovalDecision",
					build: func() error {
						_, err := manager.BuildApprovalDecisionEvent(
							prodaudit.ApprovalEventContext{CorrelationID: "corr", Namespace: "ns", RRName: "rr", RARName: "rar"},
							"Approved", "user", "msg")
						if err != nil {
							return err
						}
						// NOTE: OpenAPI types don't have Validate() method (DD-AUDIT-002 V2.0.1)
						// Validation is done through OpenAPI schema validation in pkg/audit
						return nil
					},
				},
				{
					name: "ManualReview",
					build: func() error {
						_, err := manager.BuildManualReviewEvent("corr", "ns", "rr", "", "reason", "sub", "notif")
						if err != nil {
							return err
						}
						// NOTE: OpenAPI types don't have Validate() method (DD-AUDIT-002 V2.0.1)
						// Validation is done through OpenAPI schema validation in pkg/audit
						return nil
					},
				},
				{
					name: "RoutingBlocked",
					build: func() error {
						blockData := &prodaudit.RoutingBlockedData{
							BlockReason:  "CooldownActive",
							BlockMessage: "Cooldown period active",
							FromPhase:    "Pending",
							ToPhase:      "Blocked",
						}
						_, err := manager.BuildRoutingBlockedEvent("corr", "ns", "rr", "", "Pending", blockData)
						if err != nil {
							return err
						}
						return nil
					},
				},
				{
					name: "RemediationWorkflowCreated",
					build: func() error {
						_, err := manager.BuildRemediationWorkflowCreatedEvent("corr", "ns", "rr", "", prodaudit.RemediationWorkflowCreatedData{
							PreRemediationSpecHash: "sha256:abc",
							TargetResource:         "ns/Deploy/x",
							WorkflowID:             "wf",
							WorkflowVersion:        "1.0",
							ActionType:             "ScaleReplicas",
						})
						if err != nil {
							return err
						}
						return nil
					},
				},
			}

			for _, e := range events {
				err := e.build()
				Expect(err).ToNot(HaveOccurred(), "Event %s should pass validation", e.name)
			}
		})
	})

	// ========================================
	// Issue #722: Signal context and CRD outcome in audit events
	// BR-ORCH-042: RO audit data completeness for KA correlation
	// ========================================
	Describe("BuildRemediationWorkflowCreatedEvent signal context (Issue #722)", func() {
		It("UT-RO-722-004: should include signal_type and signal_fingerprint in payload", func() {
			event, err := manager.BuildRemediationWorkflowCreatedEvent(
				"corr-722-004",
				"default",
				"rr-722-004",
				"",
				prodaudit.RemediationWorkflowCreatedData{
					PreRemediationSpecHash: "sha256:prehash",
					TargetResource:         "default/apps/v1/Deployment/api-server",
					WorkflowID:             "wf-scale-replicas",
					WorkflowVersion:        "v2.1",
					ActionType:             "ScaleReplicas",
					SignalType:             "alert",
					SignalFingerprint:      "sha256:a1b2c3d4",
				},
			)
			Expect(err).ToNot(HaveOccurred())

			payload, ok := event.EventData.GetRemediationOrchestratorAuditPayload()
			Expect(ok).To(BeTrue(), "EventData must contain RO payload")
			Expect(payload.SignalType.Value).To(Equal("alert"),
				"signal_type must be populated from RR signal context")
			Expect(payload.SignalFingerprint.Value).To(Equal("sha256:a1b2c3d4"),
				"signal_fingerprint must be populated from RR signal context")
		})
	})

	// ========================================
	// Producer crd_outcome capture on failure/verification paths (Issue #2843)
	// BR-AUDIT-005 v2.0; SOC2 CC7.2 (reconstruction completeness), FedRAMP
	// AU-3 (record content), OWASP ASVS 7.1.2 (log record completeness).
	// The #1033→#1037 crd_* discipline: capture the literal CRD vocabulary
	// on every lifecycle terminal path, not only the success path.
	// ========================================
	Describe("Producer crd_outcome capture (Issue #2843)", func() {
		It("UT-RO-2843-001: verification_completed carries crd_outcome verbatim [BR-AUDIT-005, AU-3]", func() {
			event, err := manager.BuildLifecycleVerificationCompletedEvent(
				"corr-2843-001", "default", "rr-2843-001", "", "ea-2843-001", "Remediated", 8000,
			)
			Expect(err).ToNot(HaveOccurred())
			payload, ok := event.EventData.GetRemediationOrchestratorAuditPayload()
			Expect(ok).To(BeTrue())
			Expect(payload.CrdOutcome.IsSet()).To(BeTrue(),
				"verification_completed must carry crd_outcome when the RR CRD records an Outcome")
			Expect(payload.CrdOutcome.Value).To(Equal("Remediated"),
				"crd_outcome must carry the CRD vocabulary verbatim (crd_* discipline)")
		})

		It("UT-RO-2843-001b: verification_completed leaves crd_outcome unset for an empty CRD outcome [AU-3]", func() {
			event, err := manager.BuildLifecycleVerificationCompletedEvent(
				"corr-2843-001b", "default", "rr-2843-001b", "", "ea-2843-001b", "", 8000,
			)
			Expect(err).ToNot(HaveOccurred())
			payload, ok := event.EventData.GetRemediationOrchestratorAuditPayload()
			Expect(ok).To(BeTrue())
			Expect(payload.CrdOutcome.IsSet()).To(BeFalse(),
				"an empty CRD outcome must remain an unset crd_outcome — never fabricated")
		})

		It("UT-RO-2843-002: verification_timed_out carries crd_outcome verbatim [BR-AUDIT-005, AU-3]", func() {
			event, err := manager.BuildLifecycleVerificationTimedOutEvent(
				"corr-2843-002", "default", "rr-2843-002", "", "ea-2843-002", "VerificationTimedOut", 30000,
			)
			Expect(err).ToNot(HaveOccurred())
			payload, ok := event.EventData.GetRemediationOrchestratorAuditPayload()
			Expect(ok).To(BeTrue())
			Expect(payload.CrdOutcome.IsSet()).To(BeTrue(),
				"verification_timed_out must carry crd_outcome (RR commits VerificationTimedOut before emission)")
			Expect(payload.CrdOutcome.Value).To(Equal("VerificationTimedOut"))
		})

		It("UT-RO-2843-002b: verification_timed_out leaves crd_outcome unset for an empty CRD outcome [AU-3]", func() {
			event, err := manager.BuildLifecycleVerificationTimedOutEvent(
				"corr-2843-002b", "default", "rr-2843-002b", "", "ea-2843-002b", "", 30000,
			)
			Expect(err).ToNot(HaveOccurred())
			payload, ok := event.EventData.GetRemediationOrchestratorAuditPayload()
			Expect(ok).To(BeTrue())
			Expect(payload.CrdOutcome.IsSet()).To(BeFalse())
		})

		It("UT-RO-2843-003: failure path carries crd_outcome verbatim when the CRD records one [BR-AUDIT-005, AU-3]", func() {
			event, err := manager.BuildFailureEvent(prodaudit.FailureEventParams{
				CorrelationID: "corr-2843-003",
				Namespace:     "default",
				RRName:        "rr-2843-003",
				FailurePhase:  string(remediationv1.FailurePhaseApproval),
				FailureErr:    fmt.Errorf("RAR_CREATE_COLLISION"),
				DurationMs:    9000,
				CrdOutcome:    "ManualReviewRequired",
			})
			Expect(err).ToNot(HaveOccurred())
			payload, ok := event.EventData.GetRemediationOrchestratorAuditPayload()
			Expect(ok).To(BeTrue())
			Expect(payload.CrdOutcome.IsSet()).To(BeTrue(),
				"the failure path must carry crd_outcome when the RR CRD records an Outcome (e.g. ManualReviewRequired)")
			Expect(payload.CrdOutcome.Value).To(Equal("ManualReviewRequired"))
			Expect(payload.Outcome.Value).To(Equal(ogenclient.RemediationOrchestratorAuditPayloadOutcomeFailed),
				"OpenAPI-level outcome must stay Failed (backward-compat discipline, UT-RO-1033-005)")
		})

		It("UT-RO-2843-003b: failure path leaves crd_outcome unset when the CRD outcome is empty [AU-3]", func() {
			event, err := manager.BuildFailureEvent(prodaudit.FailureEventParams{
				CorrelationID: "corr-2843-003b",
				Namespace:     "default",
				RRName:        "rr-2843-003b",
				FailurePhase:  string(remediationv1.FailurePhaseWorkflowExecution),
				FailureErr:    fmt.Errorf("workflow failed"),
				DurationMs:    9000,
			})
			Expect(err).ToNot(HaveOccurred())
			payload, ok := event.EventData.GetRemediationOrchestratorAuditPayload()
			Expect(ok).To(BeTrue())
			Expect(payload.CrdOutcome.IsSet()).To(BeFalse(),
				"a pure failure with no CRD outcome must remain unset — the CRD field is genuinely empty")
			Expect(payload.ErrorDetails.IsSet()).To(BeTrue(), "failure evidence must stay intact")
		})
	})

	Describe("BuildCompletionEvent CRD outcome (Issue #722)", func() {
		It("UT-RO-722-005: should include crd_outcome reflecting actual RR outcome", func() {
			event, err := manager.BuildCompletionEvent(
				"corr-722-005",
				"default",
				"rr-722-005",
				"",
				"Inconclusive",
				12000,
			)
			Expect(err).ToNot(HaveOccurred())

			payload, ok := event.EventData.GetRemediationOrchestratorAuditPayload()
			Expect(ok).To(BeTrue(), "EventData must contain RO payload")
			Expect(payload.CrdOutcome.Value).To(Equal("Inconclusive"),
				"crd_outcome must reflect actual CRD-level outcome, not hardcoded Success")
		})
	})
})

// ========================================
// BuildConfigReloadedEvent / BuildConfigRejectedEvent (GAP-11, Issue #2285)
// ========================================
// BR-AUDIT-002 / DD-AUDIT-003: CA-cert hot-reload audit-trail parity with
// Gateway's shipped gateway.config.{reloaded,rejected} events.
var _ = Describe("Audit Manager — Config reload events (GAP-11, Issue #2285)", func() {
	var manager *prodaudit.Manager

	BeforeEach(func() {
		manager = prodaudit.NewManager(prodaudit.ServiceName)
	})

	It("UT-RO-2285-001: builds orchestrator.config.reloaded on successful reload", func() {
		event := manager.BuildConfigReloadedEvent("ca_cert")

		Expect(event.EventType).To(Equal(prodaudit.EventTypeConfigReloaded))
		Expect(event.EventOutcome).To(Equal(ogenclient.AuditEventRequestEventOutcomeSuccess))

		payload, ok := event.EventData.GetRemediationOrchestratorConfigReloadedPayload()
		Expect(ok).To(BeTrue())
		Expect(payload.Component).To(Equal("ca_cert"))
	})

	It("UT-RO-2285-002: builds orchestrator.config.rejected with reason on failed reload", func() {
		reloadErr := fmt.Errorf("invalid PEM content")
		event := manager.BuildConfigRejectedEvent("ca_cert", reloadErr)

		Expect(event.EventType).To(Equal(prodaudit.EventTypeConfigRejected))
		Expect(event.EventOutcome).To(Equal(ogenclient.AuditEventRequestEventOutcomeFailure))

		payload, ok := event.EventData.GetRemediationOrchestratorConfigRejectedPayload()
		Expect(ok).To(BeTrue())
		Expect(payload.Component).To(Equal("ca_cert"))
		Expect(payload.RejectionReason).To(Equal("invalid PEM content"))
	})
})
