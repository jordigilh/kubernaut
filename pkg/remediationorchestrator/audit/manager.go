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

// Package audit provides audit event manager for Remediation Orchestrator.
//
// Business Requirements:
// - BR-STORAGE-001: Complete audit trail with no data loss
// - DD-AUDIT-003: All services must emit audit events
//
// Authority: ADR-034 (Unified Audit Table), DD-AUDIT-002 (Audit Shared Library)
// Pattern: CONTROLLER_REFACTORING_PATTERN_LIBRARY.md §7 (Audit Manager P3)
package audit

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"

	"github.com/jordigilh/kubernaut/pkg/audit"
	sharedaudit "github.com/jordigilh/kubernaut/pkg/shared/audit" // BR-AUDIT-005 Gap #7: Standardized error details
	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"
)

// ServiceName is the canonical service identifier for audit events.
// Follows naming convention: "<service>-controller" (consistent with notification-controller, signalprocessing-controller)
const ServiceName = "remediationorchestrator-controller"

// Event category for RO audit events (ADR-034 v1.2: Service-level category)
const (
	CategoryOrchestration = "orchestration" // Service-level identifier per ADR-034 v1.2
)

// Event type constants for RemediationOrchestrator audit events (from OpenAPI spec)
const (
	EventTypeLifecycleStarted      = "orchestrator.lifecycle.started"
	EventTypeLifecycleCreated      = "orchestrator.lifecycle.created" // Gap #8: BR-AUDIT-005 (TimeoutConfig capture)
	EventTypeLifecycleCompleted    = "orchestrator.lifecycle.completed"
	EventTypeLifecycleFailed       = "orchestrator.lifecycle.failed"
	EventTypeLifecycleTransitioned = "orchestrator.lifecycle.transitioned" // Replaces "orchestrator.phase.transitioned"
	EventTypeApprovalRequested     = "orchestrator.approval.requested"
	EventTypeApprovalApproved      = "orchestrator.approval.approved"
	EventTypeApprovalRejected      = "orchestrator.approval.rejected"
	EventTypeApprovalCancelled     = "orchestrator.approval.cancelled"
	EventTypeManualReview          = "orchestrator.remediation.manual_review"
	EventTypeRoutingBlocked        = "orchestrator.routing.blocked"

	// #280: Verifying phase audit events
	EventTypeLifecycleVerifyingStarted      = "orchestrator.lifecycle.verifying_started"
	EventTypeLifecycleVerificationCompleted = "orchestrator.lifecycle.verification_completed"
	EventTypeLifecycleVerificationTimedOut  = "orchestrator.lifecycle.verification_timed_out"

	// Config hot-reload audit-trail parity (GAP-11, Issue #2285): mirrors
	// gateway.config.{reloaded,rejected}'s component-based shape.
	EventTypeConfigReloaded = "orchestrator.config.reloaded"
	EventTypeConfigRejected = "orchestrator.config.rejected"
)

// CancellationLifecycleEventParams describes one correlated cancellation
// lifecycle observation. Cancellation stages reuse the typed lifecycle
// transition payload so existing reconstruction queries remain compatible.
type CancellationLifecycleEventParams struct {
	CorrelationID string
	Namespace     string
	RRName        string
	RRUID         string
	RequestID     string
	ClusterName   string
	Stage         string
	FromPhase     string
	ToPhase       string
	FailurePhase  string
	Failure       error
	ActorType     string
	ActorID       string
}

// Event category constant (from OpenAPI spec)
const (
	EventCategoryOrchestration = "orchestration"
)

// Event actions for RO audit events (per DD-AUDIT-003)
const (
	ActionStarted           = "started"
	ActionCreated           = "created"
	ActionTransitioned      = "transitioned"
	ActionCompleted         = "completed"
	ActionFailed            = "failed"
	ActionApprovalRequested = "approval_requested"
	ActionApproved          = "approved"
	ActionRejected          = "rejected"
	ActionCancelled         = "cancelled"
	ActionExpired           = "expired"
	ActionManualReview      = "manual_review_required"
	ActionBlocked           = "blocked"   // Routing blocked (DD-RO-002)
	ActionUnblocked         = "unblocked" // Routing unblocked (future)
	ActionConfigReloaded    = "reloaded"
	ActionConfigRejected    = "rejected"
)

// TimeoutConfig mirrors remediationv1alpha1.TimeoutConfig for audit purposes.
// This avoids importing the entire remediation API package into the audit manager.
// Per BR-AUDIT-005 Gap #8: Captures timeout configuration for RR reconstruction.
type TimeoutConfig struct {
	Global     *metav1.Duration
	Processing *metav1.Duration
	Analyzing  *metav1.Duration
	Executing  *metav1.Duration
}

// Manager provides audit event building for RO.
// Per CONTROLLER_REFACTORING_PATTERN_LIBRARY.md §7 (Audit Manager Pattern P3)
type Manager struct {
	serviceName string
}

// NewManager creates a new Manager instance.
func NewManager(serviceName string) *Manager {
	return &Manager{
		serviceName: serviceName,
	}
}

// LifecycleStartedData is the event_data for lifecycle started events.
// Per DD-AUDIT-003: orchestrator.lifecycle.started (P1)
type LifecycleStartedData struct {
	RRName    string `json:"rr_name"`
	Namespace string `json:"namespace"`
}

// BuildRemediationCreatedEvent builds an audit event for RR creation with timeout config (Gap #8).
// Per BR-AUDIT-005 v2.0 Gap #8: Captures TimeoutConfig for RR reconstruction.
// Per ADR-034 v1.2: Uses orchestrator.lifecycle.created naming convention.
// This event is emitted when RemediationRequest is FIRST reconciled by Orchestrator.
//
// Event Data includes:
// - timeout_config: {global, processing, analyzing, executing} (from status, populated by RO)
// - rr_name: RemediationRequest name
// - namespace: Kubernetes namespace
//
// DD-AUDIT-002 V2.0: Uses OpenAPI types directly
func (m *Manager) BuildRemediationCreatedEvent(
	correlationID string,
	namespace string,
	rrName string,
	clusterName string,
	timeoutConfig *TimeoutConfig,
) (*api.AuditEventRequest, error) {
	// Build audit event (DD-AUDIT-002 V2.0: OpenAPI types)
	event := audit.NewAuditEventRequest()
	audit.SetEventType(event, EventTypeLifecycleCreated) // Gap #8: Per ADR-034 v1.2 naming convention
	audit.SetEventCategory(event, CategoryOrchestration)
	audit.SetEventAction(event, "created")
	audit.SetEventOutcome(event, audit.OutcomeSuccess)
	audit.SetActor(event, "service", m.serviceName)
	audit.SetResource(event, "RemediationRequest", rrName)
	audit.SetCorrelationID(event, correlationID)
	audit.SetNamespace(event, namespace)
	// DD-AUDIT-003 v2.2: Fleet cluster provenance (CC8.1)
	if clusterName != "" {
		audit.SetClusterID(event, clusterName)
	}

	// Gap #8: Build timeout_config structure for audit
	// Convert TimeoutConfig to OptTimeoutConfig (ogen union type)
	var timeoutConfigOpt api.OptTimeoutConfig
	if timeoutConfig != nil {
		// Build TimeoutConfig structure with all fields as OptString
		tc := api.TimeoutConfig{}
		if timeoutConfig.Global != nil && timeoutConfig.Global.Duration > 0 {
			tc.Global.SetTo(timeoutConfig.Global.Duration.String())
		}
		if timeoutConfig.Processing != nil && timeoutConfig.Processing.Duration > 0 {
			tc.Processing.SetTo(timeoutConfig.Processing.Duration.String())
		}
		if timeoutConfig.Analyzing != nil && timeoutConfig.Analyzing.Duration > 0 {
			tc.Analyzing.SetTo(timeoutConfig.Analyzing.Duration.String())
		}
		if timeoutConfig.Executing != nil && timeoutConfig.Executing.Duration > 0 {
			tc.Executing.SetTo(timeoutConfig.Executing.Duration.String())
		}
		timeoutConfigOpt.SetTo(tc)
	}

	// Use ogen union constructor (OGEN-MIGRATION)
	payload := api.RemediationOrchestratorAuditPayload{
		EventType:     api.RemediationOrchestratorAuditPayloadEventTypeOrchestratorLifecycleCreated, // Gap #8: Corrected per ADR-034
		RrName:        rrName,
		Namespace:     namespace,
		TimeoutConfig: timeoutConfigOpt, // Gap #8: Capture TimeoutConfig for RR reconstruction
	}
	event.EventData = api.NewAuditEventRequestEventDataOrchestratorLifecycleCreatedAuditEventRequestEventData(payload)

	return event, nil
}

// BuildLifecycleStartedEvent builds an audit event for remediation lifecycle started.
// Per DD-AUDIT-003: orchestrator.lifecycle.started (P1)
// DD-AUDIT-002 V2.0: Uses OpenAPI types directly
func (m *Manager) BuildLifecycleStartedEvent(
	correlationID string,
	namespace string,
	rrName string,
	clusterName string,
) (*api.AuditEventRequest, error) {
	// Build audit event (DD-AUDIT-002 V2.0: OpenAPI types)
	event := audit.NewAuditEventRequest()
	audit.SetEventType(event, EventTypeLifecycleStarted)
	audit.SetEventCategory(event, CategoryOrchestration)
	audit.SetEventAction(event, ActionStarted)
	audit.SetEventOutcome(event, audit.OutcomePending) // Lifecycle started, outcome not yet determined
	audit.SetActor(event, "service", m.serviceName)
	audit.SetResource(event, "RemediationRequest", rrName)
	audit.SetCorrelationID(event, correlationID)
	audit.SetNamespace(event, namespace)
	// DD-AUDIT-003 v2.2: Fleet cluster provenance (CC8.1)
	if clusterName != "" {
		audit.SetClusterID(event, clusterName)
	}

	// Use ogen union constructor (OGEN-MIGRATION)
	payload := api.RemediationOrchestratorAuditPayload{
		EventType: api.RemediationOrchestratorAuditPayloadEventTypeOrchestratorLifecycleStarted,
		RrName:    rrName,
		Namespace: namespace,
	}
	event.EventData = api.NewAuditEventRequestEventDataOrchestratorLifecycleStartedAuditEventRequestEventData(payload)

	return event, nil
}

// BuildLifecycleVerifyingStartedEvent builds an audit event for the Verifying phase start (#280).
// Emitted when RR transitions from Executing to Verifying after successful WFE completion.
func (m *Manager) BuildLifecycleVerifyingStartedEvent(
	correlationID string,
	namespace string,
	rrName string,
	clusterName string,
) (*api.AuditEventRequest, error) {
	event := audit.NewAuditEventRequest()
	audit.SetEventType(event, EventTypeLifecycleVerifyingStarted)
	audit.SetEventCategory(event, CategoryOrchestration)
	audit.SetEventAction(event, "verifying_started")
	audit.SetEventOutcome(event, audit.OutcomePending)
	audit.SetActor(event, "service", m.serviceName)
	audit.SetResource(event, "RemediationRequest", rrName)
	audit.SetCorrelationID(event, correlationID)
	audit.SetNamespace(event, namespace)
	// DD-AUDIT-003 v2.2: Fleet cluster provenance (CC8.1)
	if clusterName != "" {
		audit.SetClusterID(event, clusterName)
	}

	payload := api.RemediationOrchestratorAuditPayload{
		EventType: api.RemediationOrchestratorAuditPayloadEventTypeOrchestratorLifecycleVerifyingStarted,
		RrName:    rrName,
		Namespace: namespace,
	}
	event.EventData = api.NewAuditEventRequestEventDataOrchestratorLifecycleVerifyingStartedAuditEventRequestEventData(payload)

	return event, nil
}

// BuildLifecycleVerificationCompletedEvent builds an audit event for Verifying -> Completed (#280).
// Emitted when EA reaches terminal phase and RR transitions from Verifying to Completed.
// Issue #2843 (BR-AUDIT-005, crd_* discipline): outcome is the RR CRD's
// recorded completion Outcome (Remediated/Inconclusive/…), carried verbatim
// in crd_outcome so post-cleanup reconstruction never depends on the
// success-path lifecycle.completed event alone.
//
//nolint:dupl // intentionally parallel to BuildLifecycleVerificationTimedOutEvent (same envelope, distinct event type/action/outcome)
func (m *Manager) BuildLifecycleVerificationCompletedEvent(
	correlationID string,
	namespace string,
	rrName string,
	clusterName string,
	eaName string,
	outcome string,
	durationMs int64,
) (*api.AuditEventRequest, error) {
	event := audit.NewAuditEventRequest()
	audit.SetEventType(event, EventTypeLifecycleVerificationCompleted)
	audit.SetEventCategory(event, CategoryOrchestration)
	audit.SetEventAction(event, ActionCompleted)
	audit.SetEventOutcome(event, audit.OutcomeSuccess)
	audit.SetActor(event, "service", m.serviceName)
	audit.SetResource(event, "RemediationRequest", rrName)
	audit.SetCorrelationID(event, correlationID)
	audit.SetNamespace(event, namespace)
	// DD-AUDIT-003 v2.2: Fleet cluster provenance (CC8.1)
	if clusterName != "" {
		audit.SetClusterID(event, clusterName)
	}

	payload := api.RemediationOrchestratorAuditPayload{
		EventType:  api.RemediationOrchestratorAuditPayloadEventTypeOrchestratorLifecycleVerificationCompleted,
		RrName:     rrName,
		Namespace:  namespace,
		EaName:     api.NewOptString(eaName),
		DurationMs: api.NewOptInt64(durationMs),
		// Issue #2843: capture the CRD outcome verbatim; an empty outcome
		// stays unset — never fabricated (AU-3).
		CrdOutcome: api.OptString{Value: outcome, Set: outcome != ""},
	}
	event.EventData = api.NewAuditEventRequestEventDataOrchestratorLifecycleVerificationCompletedAuditEventRequestEventData(payload)

	return event, nil
}

// BuildLifecycleVerificationTimedOutEvent builds an audit event for Verifying timeout (#280).
// Emitted when VerificationDeadline expires and RR transitions to Completed with VerificationTimedOut.
// Issue #2843 (BR-AUDIT-005, crd_* discipline): crdOutcome is the RR CRD's
// recorded completion Outcome ("VerificationTimedOut" on this path — the
// handler commits it before emitting), carried verbatim in crd_outcome.
//
//nolint:dupl // intentionally parallel to BuildLifecycleVerificationCompletedEvent (same envelope, distinct event type/action/outcome)
func (m *Manager) BuildLifecycleVerificationTimedOutEvent(
	correlationID string,
	namespace string,
	rrName string,
	clusterName string,
	eaName string,
	crdOutcome string,
	durationMs int64,
) (*api.AuditEventRequest, error) {
	event := audit.NewAuditEventRequest()
	audit.SetEventType(event, EventTypeLifecycleVerificationTimedOut)
	audit.SetEventCategory(event, CategoryOrchestration)
	audit.SetEventAction(event, ActionExpired)
	audit.SetEventOutcome(event, audit.OutcomeFailure)
	audit.SetActor(event, "service", m.serviceName)
	audit.SetResource(event, "RemediationRequest", rrName)
	audit.SetCorrelationID(event, correlationID)
	audit.SetNamespace(event, namespace)
	// DD-AUDIT-003 v2.2: Fleet cluster provenance (CC8.1)
	if clusterName != "" {
		audit.SetClusterID(event, clusterName)
	}

	payload := api.RemediationOrchestratorAuditPayload{
		EventType:  api.RemediationOrchestratorAuditPayloadEventTypeOrchestratorLifecycleVerificationTimedOut,
		RrName:     rrName,
		Namespace:  namespace,
		EaName:     api.NewOptString(eaName),
		DurationMs: api.NewOptInt64(durationMs),
		// Issue #2843: capture the CRD outcome verbatim; an empty outcome
		// stays unset — never fabricated (AU-3).
		CrdOutcome: api.OptString{Value: crdOutcome, Set: crdOutcome != ""},
	}
	event.EventData = api.NewAuditEventRequestEventDataOrchestratorLifecycleVerificationTimedOutAuditEventRequestEventData(payload)

	return event, nil
}

// PhaseTransitionData is the event_data for phase transition events.
// Per DD-AUDIT-003: orchestrator.phase.transitioned (P1)
type PhaseTransitionData struct {
	FromPhase string `json:"from_phase"`
	ToPhase   string `json:"to_phase"`
	Namespace string `json:"namespace"`
	RRName    string `json:"rr_name"`
}

// PhaseTransitionEventParams identifies a phase transition for audit
// construction. RRUID and RequestID make cancellation retries idempotent while
// remaining optional for historical non-cancellation transitions.
type PhaseTransitionEventParams struct {
	CorrelationID string
	Namespace     string
	RRName        string
	ClusterName   string
	FromPhase     string
	ToPhase       string
	RRUID         string
	RequestID     string
}

// BuildPhaseTransitionEvent builds an audit event for phase transitions.
// Per DD-AUDIT-003: orchestrator.phase.transitioned (P1)
// DD-AUDIT-002 V2.0: Uses OpenAPI types directly
func (m *Manager) BuildPhaseTransitionEvent(params PhaseTransitionEventParams) (*api.AuditEventRequest, error) {
	// Build audit event (DD-AUDIT-002 V2.0: OpenAPI types)
	event := audit.NewAuditEventRequest()
	audit.SetEventID(event, uuid.NewSHA1(uuid.NameSpaceURL, []byte(fmt.Sprintf(
		"remediationorchestrator/phase-transition/%s/%s/%s/%s/%s/%s/%s/%s",
		params.Namespace, params.RRName, params.RRUID, params.RequestID, EventTypeLifecycleTransitioned, params.FromPhase, params.ToPhase, params.CorrelationID,
	))))
	audit.SetEventType(event, EventTypeLifecycleTransitioned)
	audit.SetEventCategory(event, CategoryOrchestration)
	audit.SetEventAction(event, ActionTransitioned)
	audit.SetEventOutcome(event, audit.OutcomeSuccess)
	audit.SetActor(event, "service", m.serviceName)
	audit.SetResource(event, "RemediationRequest", params.RRName)
	audit.SetCorrelationID(event, params.CorrelationID)
	audit.SetNamespace(event, params.Namespace)
	// DD-AUDIT-003 v2.2: Fleet cluster provenance (CC8.1)
	if params.ClusterName != "" {
		audit.SetClusterID(event, params.ClusterName)
	}

	// Event data (DD-AUDIT-002 V2.2: Direct struct assignment, zero unstructured data)
	payload := api.RemediationOrchestratorAuditPayload{
		EventType: api.RemediationOrchestratorAuditPayloadEventTypeOrchestratorLifecycleTransitioned,
		FromPhase: api.OptString{Value: params.FromPhase, Set: true},
		ToPhase:   api.OptString{Value: params.ToPhase, Set: true},
		Namespace: params.Namespace,
		RrName:    params.RRName,
	}
	event.EventData = api.NewAuditEventRequestEventDataOrchestratorLifecycleTransitionedAuditEventRequestEventData(payload)

	return event, nil
}

// BuildCancellationLifecycleEvent builds an idempotent lifecycle transition
// audit event for a cancellation observation. Identity includes the stage and
// logical content, so identical retries deduplicate while changed observations
// retain their evidence without conflicting with DD-AUDIT-010 payload binding.
func (m *Manager) BuildCancellationLifecycleEvent(params CancellationLifecycleEventParams) (*api.AuditEventRequest, error) {
	outcome := "success"
	if params.Failure != nil {
		outcome = "failure"
	}
	event := audit.NewAuditEventRequest()
	audit.SetEventType(event, EventTypeLifecycleTransitioned)
	audit.SetEventCategory(event, CategoryOrchestration)
	audit.SetEventAction(event, ActionTransitioned)
	audit.SetEventOutcome(event, audit.OutcomeSuccess)
	if params.Failure != nil {
		audit.SetEventAction(event, ActionFailed)
		audit.SetEventOutcome(event, audit.OutcomeFailure)
	}
	actorType, actorID := params.ActorType, params.ActorID
	if actorType == "" {
		actorType = "service"
	}
	if actorID == "" {
		actorID = m.serviceName
	}
	audit.SetActor(event, actorType, actorID)
	audit.SetResource(event, "RemediationRequest", params.RRName)
	audit.SetCorrelationID(event, params.CorrelationID)
	audit.SetNamespace(event, params.Namespace)
	if params.ClusterName != "" {
		audit.SetClusterID(event, params.ClusterName)
	}
	payload := api.RemediationOrchestratorAuditPayload{
		EventType: api.RemediationOrchestratorAuditPayloadEventTypeOrchestratorLifecycleTransitioned,
		FromPhase: api.OptString{Value: params.FromPhase, Set: true},
		ToPhase:   api.OptString{Value: params.ToPhase, Set: true},
		Namespace: params.Namespace,
		RrName:    params.RRName,
	}
	if params.Failure != nil {
		classification := ClassifyError(params.Failure)
		errorMessage := fmt.Sprintf("cancellation stage %q failed: %s", params.Stage, params.Failure.Error())
		payload.Outcome = api.OptRemediationOrchestratorAuditPayloadOutcome{
			Value: api.RemediationOrchestratorAuditPayloadOutcomeFailed,
			Set:   true,
		}
		payload.FailurePhase = ToOptFailurePhase(params.FailurePhase)
		payload.FailureReason = ToOptFailureReason("InfrastructureError")
		payload.ErrorDetails = toOptErrorDetails(sharedaudit.NewErrorDetails(
			"remediationorchestrator",
			classification.Code,
			errorMessage,
			classification.RetryPossible,
		))
		payload.Message = api.OptString{Value: params.Failure.Error(), Set: true}
	}
	event.EventData = api.NewAuditEventRequestEventDataOrchestratorLifecycleTransitionedAuditEventRequestEventData(payload)
	// BR-AUDIT-005: a failed status write can replay this stage after concurrent
	// phase progress; retries can also observe different failures or attribution.
	// Match DataStorage's logical-content contract, not the observation timestamp.
	logicalEvent := *event
	logicalEvent.EventID.SetTo(uuid.Nil)
	logicalEvent.EventTimestamp = time.Time{}
	logicalPayload, err := json.Marshal(&logicalEvent)
	if err != nil {
		return nil, fmt.Errorf("marshal cancellation audit identity: %w", err)
	}
	audit.SetEventID(event, uuid.NewSHA1(uuid.NameSpaceURL, []byte(fmt.Sprintf(
		"remediationorchestrator/cancellation/%s/%s/%s/%s/%s/%s/%s",
		params.Namespace, params.RRName, params.RRUID, params.RequestID, params.Stage, outcome, logicalPayload,
	))))
	return event, nil
}

// CompletionData is the event_data for remediation lifecycle completion events.
// Per DD-AUDIT-003: orchestrator.lifecycle.completed (P1)
type CompletionData struct {
	Outcome       string `json:"outcome"`
	DurationMs    int64  `json:"duration_ms"`
	Namespace     string `json:"namespace"`
	RRName        string `json:"rr_name"`
	FailurePhase  string `json:"failure_phase,omitempty"`
	FailureReason string `json:"failure_reason,omitempty"`
}

// BuildCompletionEvent builds an audit event for remediation lifecycle completion.
// Per DD-AUDIT-003: orchestrator.lifecycle.completed (P1)
// DD-AUDIT-002 V2.0: Uses OpenAPI types directly
func (m *Manager) BuildCompletionEvent(
	correlationID string,
	namespace string,
	rrName string,
	clusterName string,
	outcome string,
	durationMs int64,
) (*api.AuditEventRequest, error) {
	// Build audit event (DD-AUDIT-002 V2.0: OpenAPI types)
	event := audit.NewAuditEventRequest()
	audit.SetEventType(event, EventTypeLifecycleCompleted)
	audit.SetEventCategory(event, CategoryOrchestration)
	audit.SetEventAction(event, ActionCompleted)
	audit.SetEventOutcome(event, audit.OutcomeSuccess)
	audit.SetActor(event, "service", m.serviceName)
	audit.SetResource(event, "RemediationRequest", rrName)
	audit.SetCorrelationID(event, correlationID)
	audit.SetNamespace(event, namespace)
	// DD-AUDIT-003 v2.2: Fleet cluster provenance (CC8.1)
	if clusterName != "" {
		audit.SetClusterID(event, clusterName)
	}
	audit.SetDuration(event, int(durationMs))

	// Event data (DD-AUDIT-002 V2.2: Direct struct assignment, zero unstructured data)
	// Note: `outcome` parameter is CRD-level (Remediated/NoActionRequired/ManualReviewRequired/Inconclusive)
	// but OpenAPI enum expects ["Success", "Failed", "Pending"] - always use "Success" for completion events.
	// Issue #722: crd_outcome carries the actual CRD-level outcome for KA correlation.
	payload := api.RemediationOrchestratorAuditPayload{
		EventType:  api.RemediationOrchestratorAuditPayloadEventTypeOrchestratorLifecycleCompleted,
		Outcome:    api.OptRemediationOrchestratorAuditPayloadOutcome{Value: api.RemediationOrchestratorAuditPayloadOutcomeSuccess, Set: true},
		DurationMs: api.OptInt64{Value: durationMs, Set: true},
		Namespace:  namespace,
		RrName:     rrName,
		CrdOutcome: api.OptString{Value: outcome, Set: outcome != ""},
	}
	event.EventData = api.NewAuditEventRequestEventDataOrchestratorLifecycleCompletedAuditEventRequestEventData(payload)

	return event, nil
}

// FailureEventParams carries the failure-event construction inputs.
// Extracted per AGENTS.md's 8+-param Options-pattern rule when Issue #2843
// added CrdOutcome (an 8th parameter).
type FailureEventParams struct {
	CorrelationID string
	Namespace     string
	RRName        string
	ClusterName   string
	FailurePhase  string
	FailureErr    error
	DurationMs    int64
	// CrdOutcome is the RR CRD's recorded completion Outcome, carried
	// verbatim in crd_outcome (Issue #2843, crd_* discipline). Empty on pure
	// failure paths — the CRD field is genuinely empty, so crd_outcome stays
	// unset rather than fabricated (AU-3). Set e.g. ManualReviewRequired when
	// an approval-creation failure records a terminal outcome.
	CrdOutcome string
}

// BuildFailureEvent builds an audit event for remediation lifecycle failure.
// Per DD-AUDIT-003: orchestrator.lifecycle.completed (P1) with failure outcome
// DD-AUDIT-002 V2.0: Uses OpenAPI types directly
// BR-AUDIT-005 Gap #7: Now includes standardized error_details for SOC2 compliance
// Issue #2843 (BR-AUDIT-005, crd_* discipline): captures the CRD completion
// Outcome in crd_outcome when the failure path records one.
//
// F-6 SOC2 Audit Fix: Changed failureErr from string to error type.
// Uses ClassifyError for typed error classification instead of string matching.
func (m *Manager) BuildFailureEvent(params FailureEventParams) (*api.AuditEventRequest, error) {
	correlationID, namespace, rrName := params.CorrelationID, params.Namespace, params.RRName
	failurePhase, failureErr, durationMs := params.FailurePhase, params.FailureErr, params.DurationMs

	// F-6: Use typed error classification instead of strings.Contains
	classification := ClassifyError(failureErr)

	failureReason := ""
	if failureErr != nil {
		failureReason = failureErr.Error()
	}

	// BR-AUDIT-005 Gap #7: Build standardized error_details
	// Include error code in message for SOC2 traceability (AE-INT-4 assertion)
	errorMessage := fmt.Sprintf("Remediation failed at phase '%s' [%s]: %s", failurePhase, classification.Code, failureReason)

	errorDetails := sharedaudit.NewErrorDetails(
		"remediationorchestrator",
		classification.Code,
		errorMessage,
		classification.RetryPossible,
	)

	// Build audit event (DD-AUDIT-002 V2.0: OpenAPI types)
	event := audit.NewAuditEventRequest()
	audit.SetEventType(event, EventTypeLifecycleCompleted)
	audit.SetEventCategory(event, CategoryOrchestration)
	audit.SetEventAction(event, ActionCompleted)
	audit.SetEventOutcome(event, audit.OutcomeFailure)
	audit.SetActor(event, "service", m.serviceName)
	audit.SetResource(event, "RemediationRequest", rrName)
	audit.SetCorrelationID(event, correlationID)
	audit.SetNamespace(event, namespace)
	// DD-AUDIT-003 v2.2: Fleet cluster provenance (CC8.1)
	if params.ClusterName != "" {
		audit.SetClusterID(event, params.ClusterName)
	}
	audit.SetDuration(event, int(durationMs))

	// Use structured audit payload (eliminates map[string]interface{})
	// Per DD-AUDIT-004: Zero unstructured data in audit events
	payload := api.RemediationOrchestratorAuditPayload{
		EventType:     api.RemediationOrchestratorAuditPayloadEventTypeOrchestratorLifecycleCompleted, // DD-AUDIT-003: lifecycle.completed with failure outcome
		RrName:        rrName,
		Namespace:     namespace,
		Outcome:       api.OptRemediationOrchestratorAuditPayloadOutcome{Value: api.RemediationOrchestratorAuditPayloadOutcomeFailed, Set: true},
		DurationMs:    api.OptInt64{Value: durationMs, Set: true},
		FailurePhase:  ToOptFailurePhase(failurePhase),
		FailureReason: ToOptFailureReason(failureReason),
		ErrorDetails:  toOptErrorDetails(errorDetails), // Gap #7: Standardized error_details for SOC2 compliance
		// Issue #2843: capture the CRD outcome verbatim; an empty outcome
		// stays unset — never fabricated (AU-3).
		CrdOutcome: api.OptString{Value: params.CrdOutcome, Set: params.CrdOutcome != ""},
	}
	event.EventData = api.NewAuditEventRequestEventDataOrchestratorLifecycleCompletedAuditEventRequestEventData(payload) // DD-AUDIT-003: Use lifecycle.completed discriminator

	return event, nil
}

// ApprovalData is the event_data for approval-related events.
type ApprovalData struct {
	RARName       string `json:"rar_name"`
	RRName        string `json:"rr_name"`
	Namespace     string `json:"namespace"`
	Decision      string `json:"decision,omitempty"`
	DecidedBy     string `json:"decided_by,omitempty"`
	Message       string `json:"message,omitempty"`
	RequiredBy    string `json:"required_by,omitempty"`
	WorkflowID    string `json:"workflow_id,omitempty"`
	ConfidenceStr string `json:"confidence,omitempty"`
}

// ApprovalEventContext carries the audit-event envelope shared by the
// approval-related Build*Event builders (correlation, resource scoping, and
// RAR identity). Extracted per AGENTS.md's 8+-param Options-pattern rule.
type ApprovalEventContext struct {
	CorrelationID      string
	Namespace          string
	RRName             string
	ClusterID          string
	RARName            string
	WorkflowID         string
	OriginalParameters sharedtypes.TypedParameterMap
	OverrideParameters sharedtypes.TypedParameterMap
	ParameterEvidence  string
	OverrideRationale  *string
}

// BuildApprovalRequestedEvent builds an audit event for approval requested.
// Related to ADR-040 (RemediationApprovalRequest)
// DD-AUDIT-002 V2.0: Uses OpenAPI types directly
func (m *Manager) BuildApprovalRequestedEvent(
	evtCtx ApprovalEventContext,
	workflowID string,
	confidence string,
	requiredBy time.Time,
) (*api.AuditEventRequest, error) {
	correlationID, namespace, rrName, clusterID, rarName :=
		evtCtx.CorrelationID, evtCtx.Namespace, evtCtx.RRName, evtCtx.ClusterID, evtCtx.RARName
	// Build audit event (DD-AUDIT-002 V2.0: OpenAPI types)
	event := audit.NewAuditEventRequest()
	audit.SetEventType(event, EventTypeApprovalRequested)
	audit.SetEventCategory(event, CategoryOrchestration)
	audit.SetEventAction(event, ActionApprovalRequested)
	audit.SetEventOutcome(event, audit.OutcomePending) // Approval outcome is pending until decision made
	audit.SetActor(event, "service", m.serviceName)
	audit.SetResource(event, "RemediationApprovalRequest", rarName)
	audit.SetCorrelationID(event, correlationID)
	audit.SetNamespace(event, namespace)
	// DD-AUDIT-003 v2.2: Fleet cluster provenance (CC8.1)
	if clusterID != "" {
		audit.SetClusterID(event, clusterID)
	}

	// Event data (DD-AUDIT-002 V2.2: Direct struct assignment, zero unstructured data)
	payload := api.RemediationOrchestratorAuditPayload{
		EventType:     api.RemediationOrchestratorAuditPayloadEventTypeOrchestratorApprovalRequested, // Fixed: was lifecycle.transitioned
		RarName:       api.OptString{Value: rarName, Set: true},
		RrName:        rrName,
		Namespace:     namespace,
		RequiredBy:    api.OptDateTime{Value: requiredBy, Set: true},
		WorkflowID:    api.OptString{Value: workflowID, Set: true},
		ConfidenceStr: api.OptString{Value: confidence, Set: true},
	}
	if evtCtx.OverrideParameters != nil {
		values, err := audit.ToOgenParameterMap(evtCtx.OverrideParameters)
		if err != nil {
			return nil, fmt.Errorf("convert approval override parameters: %w", err)
		}
		payload.OverrideParameters = api.NewOptRemediationOrchestratorAuditPayloadOverrideParameters(api.RemediationOrchestratorAuditPayloadOverrideParameters(values))
	}
	if evtCtx.ParameterEvidence != "" {
		payload.ParameterEvidence = api.NewOptString(evtCtx.ParameterEvidence)
	}
	event.EventData = api.NewAuditEventRequestEventDataOrchestratorApprovalRequestedAuditEventRequestEventData(payload)

	return event, nil
}

// BuildApprovalDecisionEvent builds an audit event for approval decision.
// Related to ADR-040 (RemediationApprovalRequest)
// DD-AUDIT-002 V2.0: Uses OpenAPI types directly
//
// REFACTOR-RO-AUD-001: Refactored to use ApprovalDecisionMapping type (eliminates triple switch)
// REFACTOR-RO-AUD-002: Refactored to use DetermineActor helper
func (m *Manager) BuildApprovalDecisionEvent(
	evtCtx ApprovalEventContext,
	decision string,
	decidedBy string,
	message string,
) (*api.AuditEventRequest, error) {
	correlationID, namespace, rrName, clusterID, rarName :=
		evtCtx.CorrelationID, evtCtx.Namespace, evtCtx.RRName, evtCtx.ClusterID, evtCtx.RARName

	// REFACTOR-RO-AUD-001: Get decision mapping (replaces triple switch statement)
	mapping, _ := GetApprovalDecisionMapping(decision)

	// REFACTOR-RO-AUD-002: Determine actor using extracted helper
	actorType, actorID := DetermineActor(decidedBy, m.serviceName)

	// Build audit event (DD-AUDIT-002 V2.0: OpenAPI types)
	event := audit.NewAuditEventRequest()
	audit.SetEventType(event, string(mapping.PayloadEventType))
	audit.SetEventCategory(event, CategoryOrchestration)
	audit.SetEventAction(event, mapping.Action)
	audit.SetEventOutcome(event, mapping.Outcome)
	audit.SetActor(event, actorType, actorID)
	audit.SetResource(event, "RemediationApprovalRequest", rarName)
	audit.SetCorrelationID(event, correlationID)
	audit.SetNamespace(event, namespace)
	// DD-AUDIT-003 v2.2: Fleet cluster provenance (CC8.1)
	if clusterID != "" {
		audit.SetClusterID(event, clusterID)
	}

	// Event data (DD-AUDIT-002 V2.2: Direct struct assignment, zero unstructured data)
	payload := api.RemediationOrchestratorAuditPayload{
		EventType: mapping.PayloadEventType,
		RarName:   api.OptString{Value: rarName, Set: true},
		RrName:    rrName,
		Namespace: namespace,
		Decision:  ToOptDecision(decision),
		// Note: DecidedBy and Message are intentionally NOT in payload per ADR-034 v1.7
		// Two-Event Pattern: DecidedBy is captured by AuthWebhook (webhook category event)
		// Orchestration event focuses on WHAT/WHY (business context), not WHO (attribution)
	}
	if evtCtx.WorkflowID != "" {
		payload.WorkflowID = api.NewOptString(evtCtx.WorkflowID)
	}
	if err := addApprovalDecisionParameters(&payload, evtCtx); err != nil {
		return nil, err
	}
	if evtCtx.ParameterEvidence != "" {
		payload.ParameterEvidence = api.NewOptString(evtCtx.ParameterEvidence)
	}
	if evtCtx.OverrideRationale != nil {
		payload.OverrideRationale = api.NewOptString(*evtCtx.OverrideRationale)
	}

	// REFACTOR-RO-AUD-001: Use mapping discriminator wrapper (replaces switch statement)
	event.EventData = mapping.DiscriminatorWrapper(payload)

	return event, nil
}

func addApprovalDecisionParameters(payload *api.RemediationOrchestratorAuditPayload, evtCtx ApprovalEventContext) error {
	if evtCtx.OriginalParameters != nil {
		originalValues, err := audit.ToOgenParameterMap(evtCtx.OriginalParameters)
		if err != nil {
			return fmt.Errorf("convert original approval parameters: %w", err)
		}
		original := make(api.RemediationOrchestratorAuditPayloadOriginalParameters, len(evtCtx.OriginalParameters))
		effective := make(api.RemediationOrchestratorAuditPayloadEffectiveParameters, len(evtCtx.OriginalParameters))
		for name, value := range originalValues {
			original[name] = value
			effective[name] = value
		}
		if evtCtx.OverrideParameters != nil {
			overrideValues, err := audit.ToOgenParameterMap(evtCtx.OverrideParameters)
			if err != nil {
				return fmt.Errorf("convert approval override parameters: %w", err)
			}
			for name, value := range overrideValues {
				effective[name] = value
			}
		}
		payload.OriginalParameters = api.NewOptRemediationOrchestratorAuditPayloadOriginalParameters(original)
		payload.EffectiveParameters = api.NewOptRemediationOrchestratorAuditPayloadEffectiveParameters(effective)
	}
	if evtCtx.OverrideParameters == nil {
		return nil
	}
	values, err := audit.ToOgenParameterMap(evtCtx.OverrideParameters)
	if err != nil {
		return fmt.Errorf("convert approval override parameters: %w", err)
	}
	changes := make(api.RemediationOrchestratorAuditPayloadOverrideParameters, len(evtCtx.OverrideParameters))
	for name, value := range values {
		changes[name] = value
	}
	payload.OverrideParameters = api.NewOptRemediationOrchestratorAuditPayloadOverrideParameters(changes)
	return nil
}

// ManualReviewData is the event_data for manual review required events.
type ManualReviewData struct {
	RRName        string `json:"rr_name"`
	Namespace     string `json:"namespace"`
	Reason        string `json:"reason"`
	SubReason     string `json:"sub_reason,omitempty"`
	NotificationN string `json:"notification_name,omitempty"`
}

// BuildManualReviewEvent builds an audit event for manual review required.
// Related to BR-ORCH-036 (Manual Review Notifications)
// DD-AUDIT-002 V2.0: Uses OpenAPI types directly
func (m *Manager) BuildManualReviewEvent(
	correlationID string,
	namespace string,
	rrName string,
	clusterName string,
	reason string,
	subReason string,
	notificationName string,
) (*api.AuditEventRequest, error) {
	// Build audit event (DD-AUDIT-002 V2.0: OpenAPI types)
	event := audit.NewAuditEventRequest()
	audit.SetEventType(event, EventTypeManualReview)
	audit.SetEventCategory(event, CategoryOrchestration)
	audit.SetEventAction(event, ActionManualReview)
	audit.SetEventOutcome(event, audit.OutcomePending)
	audit.SetActor(event, "service", m.serviceName)
	audit.SetResource(event, "RemediationRequest", rrName)
	audit.SetCorrelationID(event, correlationID)
	audit.SetNamespace(event, namespace)
	// DD-AUDIT-003 v2.2: Fleet cluster provenance (CC8.1)
	if clusterName != "" {
		audit.SetClusterID(event, clusterName)
	}
	audit.SetSeverity(event, "warning")

	// Event data (DD-AUDIT-002 V2.2: Direct struct assignment, zero unstructured data)
	// F-3 SOC2 Fix: Use matching discriminator so outer event_type == EventData.Type
	payload := api.RemediationOrchestratorAuditPayload{
		EventType:        api.RemediationOrchestratorAuditPayloadEventTypeOrchestratorRemediationManualReview,
		RrName:           rrName,
		Namespace:        namespace,
		Reason:           api.OptString{Value: reason, Set: true},
		SubReason:        api.OptString{Value: subReason, Set: true},
		NotificationName: api.OptString{Value: notificationName, Set: true},
	}
	event.EventData = api.NewAuditEventRequestEventDataOrchestratorRemediationManualReviewAuditEventRequestEventData(payload)

	return event, nil
}

// RoutingBlockedData is the event_data for routing blocked events.
// Per DD-RO-002: Routing Engine blocking conditions
// Per ADR-032 §1: All phase transitions must be audited
type RoutingBlockedData struct {
	BlockReason         string  `json:"block_reason"`
	BlockMessage        string  `json:"block_message"`
	FromPhase           string  `json:"from_phase"`
	ToPhase             string  `json:"to_phase"`
	WorkflowID          string  `json:"workflow_id,omitempty"`
	TargetResource      string  `json:"target_resource"`
	RequeueAfterSeconds int     `json:"requeue_after_seconds"`
	BlockedUntil        *string `json:"blocked_until,omitempty"`
	BlockingWFE         string  `json:"blocking_wfe,omitempty"`
	DuplicateOf         string  `json:"duplicate_of,omitempty"`
	ConsecutiveFailures int32   `json:"consecutive_failures,omitempty"`
	BackoffSeconds      int     `json:"backoff_seconds,omitempty"`
	RecentWFE           string  `json:"recent_wfe,omitempty"`
}

// BuildRoutingBlockedEvent builds an audit event for routing blocked decisions.
// Per DD-RO-002: Centralized Routing Engine blocking conditions
// Per ADR-032 §1: All phase transitions must be audited (Pending/Analyzing → Blocked)
// DD-AUDIT-002 V2.0: Uses OpenAPI types directly
func (m *Manager) BuildRoutingBlockedEvent(
	correlationID string,
	namespace string,
	rrName string,
	clusterName string,
	fromPhase string,
	blockData *RoutingBlockedData,
) (*api.AuditEventRequest, error) {
	if blockData == nil {
		return nil, fmt.Errorf("routing blocked data is required")
	}
	// Build audit event (DD-AUDIT-002 V2.0: OpenAPI types)
	event := audit.NewAuditEventRequest()
	audit.SetEventType(event, EventTypeRoutingBlocked)
	audit.SetEventCategory(event, CategoryOrchestration)
	audit.SetEventAction(event, ActionBlocked)
	audit.SetEventOutcome(event, audit.OutcomePending)
	audit.SetActor(event, "service", m.serviceName)
	audit.SetResource(event, "RemediationRequest", rrName)
	audit.SetCorrelationID(event, correlationID)
	audit.SetNamespace(event, namespace)
	// DD-AUDIT-003 v2.2: Fleet cluster provenance (CC8.1)
	if clusterName != "" {
		audit.SetClusterID(event, clusterName)
	}

	// Event data (DD-AUDIT-002 V2.2: Direct struct assignment, zero unstructured data)
	// F-3 SOC2 Fix: Use matching discriminator so outer event_type == EventData.Type
	// BR-AUDIT-005: preserve the full routing-blocked decision so the event alone
	// reconstructs why routing stopped (AUDIT_EVENT_CATALOG Known Gap #4).
	fromPhaseValue := blockData.FromPhase
	if fromPhaseValue == "" {
		fromPhaseValue = fromPhase
	}
	payload := api.RemediationOrchestratorAuditPayload{
		EventType:           api.RemediationOrchestratorAuditPayloadEventTypeOrchestratorRoutingBlocked,
		RrName:              rrName,
		Namespace:           namespace,
		FromPhase:           api.NewOptString(fromPhaseValue),
		ToPhase:             api.NewOptString(blockData.ToPhase),
		BlockReason:         api.NewOptString(blockData.BlockReason),
		BlockMessage:        api.NewOptString(blockData.BlockMessage),
		RequeueAfterSeconds: api.NewOptInt(blockData.RequeueAfterSeconds),
		BackoffSeconds:      api.NewOptInt(blockData.BackoffSeconds),
		TargetResource:      api.NewOptString(blockData.TargetResource),
	}
	// Optional routing evidence is omitted when absent so the audit record
	// preserves the distinction between "not applicable" and an empty value.
	if blockData.ConsecutiveFailures > 0 {
		payload.ConsecutiveFailures = api.NewOptInt32(blockData.ConsecutiveFailures)
	}
	if blockData.WorkflowID != "" {
		payload.WorkflowID = api.NewOptString(blockData.WorkflowID)
	}
	if blockData.BlockingWFE != "" {
		payload.BlockingWfe = api.NewOptString(blockData.BlockingWFE)
	}
	if blockData.DuplicateOf != "" {
		payload.DuplicateOf = api.NewOptString(blockData.DuplicateOf)
	}
	if blockData.RecentWFE != "" {
		payload.RecentWfe = api.NewOptString(blockData.RecentWFE)
	}
	if blockData.BlockedUntil != nil {
		blockedUntil, err := time.Parse(time.RFC3339, *blockData.BlockedUntil)
		if err != nil {
			return nil, fmt.Errorf("parse routing blocked deadline: %w", err)
		}
		payload.BlockedUntil = api.NewOptDateTime(blockedUntil)
	}
	event.EventData = api.NewAuditEventRequestEventDataOrchestratorRoutingBlockedAuditEventRequestEventData(payload)

	return event, nil
}

// EventTypeRemediationWorkflowCreated is the event type for pre-remediation hash capture.
// Per DD-EM-002: RO emits this event before creating the WorkflowExecution CRD.
const EventTypeRemediationWorkflowCreated = "remediation.workflow_created"

// EventTypeEACreated is the event type for EA creation with propagation delay breakdown.
// Per Issue #277: The RO owns the propagation delay data and emits it in this event.
const EventTypeEACreated = "orchestrator.ea.created"

// ActionEACreated is the event action for EA creation events.
const ActionEACreated = "ea_created"

// ActionWorkflowCreated is the event action for workflow creation events.
const ActionWorkflowCreated = "workflow_created"

// RemediationWorkflowCreatedData holds the pre-remediation context for audit.
type RemediationWorkflowCreatedData struct {
	PreRemediationSpecHash string
	TargetResource         string
	WorkflowID             string
	// DD-KA-2496: selected snapshot metadata, not RCA/approval confidence.
	WorkflowName                string
	WorkflowSelectionConfidence *float64
	WorkflowVersion             string
	ActionType                  string
	SignalType                  string
	SignalFingerprint           string
}

// BuildRemediationWorkflowCreatedEvent builds an audit event capturing the
// pre-remediation spec hash before workflow execution begins (DD-EM-002).
// Issue #722: Accepts RemediationWorkflowCreatedData struct for clean parameterization.
func (m *Manager) BuildRemediationWorkflowCreatedEvent(
	correlationID string,
	namespace string,
	rrName string,
	clusterName string,
	data RemediationWorkflowCreatedData,
) (*api.AuditEventRequest, error) {
	event := audit.NewAuditEventRequest()
	audit.SetEventType(event, EventTypeRemediationWorkflowCreated)
	audit.SetEventCategory(event, CategoryOrchestration)
	audit.SetEventAction(event, ActionWorkflowCreated)
	audit.SetEventOutcome(event, audit.OutcomeSuccess)
	audit.SetActor(event, "service", m.serviceName)
	audit.SetResource(event, "RemediationRequest", rrName)
	audit.SetCorrelationID(event, correlationID)
	audit.SetNamespace(event, namespace)
	// DD-AUDIT-003 v2.2: Fleet cluster provenance (CC8.1)
	if clusterName != "" {
		audit.SetClusterID(event, clusterName)
	}

	payload := api.RemediationOrchestratorAuditPayload{
		EventType:              api.RemediationOrchestratorAuditPayloadEventTypeRemediationWorkflowCreated,
		RrName:                 rrName,
		Namespace:              namespace,
		PreRemediationSpecHash: api.OptString{Value: data.PreRemediationSpecHash, Set: true},
		TargetResource:         api.OptString{Value: data.TargetResource, Set: true},
		WorkflowID:             api.OptString{Value: data.WorkflowID, Set: true},
	}

	if data.WorkflowVersion != "" {
		payload.WorkflowVersion = api.OptString{Value: data.WorkflowVersion, Set: true}
	}
	if data.WorkflowName != "" {
		payload.WorkflowName.SetTo(data.WorkflowName)
	}
	if data.WorkflowSelectionConfidence != nil {
		payload.WorkflowSelectionConfidence.SetTo(*data.WorkflowSelectionConfidence)
	}
	if data.ActionType != "" {
		payload.ActionType = api.OptString{Value: data.ActionType, Set: true}
	}
	if data.SignalType != "" {
		payload.SignalType = api.OptString{Value: data.SignalType, Set: true}
	}
	if data.SignalFingerprint != "" {
		payload.SignalFingerprint = api.OptString{Value: data.SignalFingerprint, Set: true}
	}

	event.EventData = api.NewAuditEventRequestEventDataRemediationWorkflowCreatedAuditEventRequestEventData(payload)

	return event, nil
}

// EACreatedData holds the propagation delay breakdown for the orchestrator.ea.created audit event.
// Issue #277: The RO is the source of truth for propagation delays; EM no longer carries them.
type EACreatedData struct {
	EAName                 string
	HashComputeDelay       time.Duration
	AlertCheckDelay        time.Duration
	GitOpsSyncDelay        time.Duration
	OperatorReconcileDelay time.Duration
	IsGitOpsManaged        bool
	IsCRD                  bool
}

// BuildEACreatedEvent builds the orchestrator.ea.created audit event with propagation delay
// breakdown. Emitted by the RO after successfully creating an EffectivenessAssessment.
// Issue #277: Shifts propagation delay audit responsibility from EM to RO.
func (m *Manager) BuildEACreatedEvent(
	correlationID string,
	namespace string,
	rrName string,
	clusterName string,
	data EACreatedData,
) (*api.AuditEventRequest, error) {
	event := audit.NewAuditEventRequest()
	audit.SetEventType(event, EventTypeEACreated)
	audit.SetEventCategory(event, CategoryOrchestration)
	audit.SetEventAction(event, ActionEACreated)
	audit.SetEventOutcome(event, audit.OutcomeSuccess)
	audit.SetActor(event, "service", m.serviceName)
	audit.SetResource(event, "EffectivenessAssessment", data.EAName)
	audit.SetCorrelationID(event, correlationID)
	audit.SetNamespace(event, namespace)
	// DD-AUDIT-003 v2.2: Fleet cluster provenance (CC8.1)
	if clusterName != "" {
		audit.SetClusterID(event, clusterName)
	}

	payload := api.RemediationOrchestratorAuditPayload{
		EventType: api.RemediationOrchestratorAuditPayloadEventTypeOrchestratorEaCreated,
		RrName:    rrName,
		Namespace: namespace,
		EaName:    api.OptString{Value: data.EAName, Set: true},
	}

	if data.HashComputeDelay > 0 {
		payload.HashComputeDelay = api.OptString{Value: data.HashComputeDelay.String(), Set: true}
	}
	if data.AlertCheckDelay > 0 {
		payload.AlertCheckDelay = api.OptString{Value: data.AlertCheckDelay.String(), Set: true}
	}
	if data.GitOpsSyncDelay > 0 {
		payload.GitopsSyncDelay = api.OptString{Value: data.GitOpsSyncDelay.String(), Set: true}
	}
	if data.OperatorReconcileDelay > 0 {
		payload.OperatorReconcileDelay = api.OptString{Value: data.OperatorReconcileDelay.String(), Set: true}
	}
	payload.IsGitopsManaged = api.OptBool{Value: data.IsGitOpsManaged, Set: true}
	payload.IsCrd = api.OptBool{Value: data.IsCRD, Set: true}

	event.EventData = api.NewAuditEventRequestEventDataOrchestratorEaCreatedAuditEventRequestEventData(payload)

	return event, nil
}

// ========================================
// OGEN-MIGRATION: Helper functions for type conversion
// ========================================

// ToOptFailurePhase converts a FailurePhase string to the ogen DS audit enum type.
// DS API supports 4 failure phases; Configuration and Blocked are CRD-only (no DS mapping).
func ToOptFailurePhase(phase string) api.OptRemediationOrchestratorAuditPayloadFailurePhase {
	if phase == "" {
		return api.OptRemediationOrchestratorAuditPayloadFailurePhase{}
	}

	var result api.OptRemediationOrchestratorAuditPayloadFailurePhase
	switch phase {
	case "SignalProcessing":
		result.SetTo(api.RemediationOrchestratorAuditPayloadFailurePhaseSignalProcessing)
	case "AIAnalysis":
		result.SetTo(api.RemediationOrchestratorAuditPayloadFailurePhaseAIAnalysis)
	case "WorkflowExecution":
		result.SetTo(api.RemediationOrchestratorAuditPayloadFailurePhaseWorkflowExecution)
	case "Approval":
		result.SetTo(api.RemediationOrchestratorAuditPayloadFailurePhaseApproval)
	}
	return result
}

// toOptFailureReason converts string to ogen enum type.
func ToOptFailureReason(reason string) api.OptRemediationOrchestratorAuditPayloadFailureReason {
	if reason == "" {
		return api.OptRemediationOrchestratorAuditPayloadFailureReason{}
	}

	var result api.OptRemediationOrchestratorAuditPayloadFailureReason
	switch reason {
	case "Timeout":
		result.SetTo(api.RemediationOrchestratorAuditPayloadFailureReasonTimeout)
	case "ValidationError":
		result.SetTo(api.RemediationOrchestratorAuditPayloadFailureReasonValidationError)
	case "InfrastructureError":
		result.SetTo(api.RemediationOrchestratorAuditPayloadFailureReasonInfrastructureError)
	case "ApprovalRejected":
		result.SetTo(api.RemediationOrchestratorAuditPayloadFailureReasonApprovalRejected)
	case "Unknown":
		result.SetTo(api.RemediationOrchestratorAuditPayloadFailureReasonUnknown)
	}
	return result
}

// toOptDecision converts string to ogen enum type.
func ToOptDecision(decision string) api.OptRemediationOrchestratorAuditPayloadDecision {
	if decision == "" {
		return api.OptRemediationOrchestratorAuditPayloadDecision{}
	}

	var result api.OptRemediationOrchestratorAuditPayloadDecision
	switch decision {
	case "Approved":
		result.SetTo(api.RemediationOrchestratorAuditPayloadDecisionApproved)
	case "Rejected":
		result.SetTo(api.RemediationOrchestratorAuditPayloadDecisionRejected)
	case "Pending":
		result.SetTo(api.RemediationOrchestratorAuditPayloadDecisionPending)
	case "Cancelled":
		result.SetTo(api.RemediationOrchestratorAuditPayloadDecisionCancelled)
	}
	return result
}

// toOptErrorDetails converts sharedaudit.ErrorDetails to api.OptErrorDetails.
//
// **Refactoring**: 2026-01-22 - Use shared helper from pkg/shared/audit/ogen_helpers.go
// **Authority**: api/openapi/data-storage-v1.yaml (ErrorDetails schema)
func toOptErrorDetails(errorDetails *sharedaudit.ErrorDetails) api.OptErrorDetails {
	// Use shared helper for type-safe conversion
	// **Pattern**: Eliminates switch statement duplication across services
	return sharedaudit.ToOgenOptErrorDetails(errorDetails)
}

// BuildConfigReloadedEvent builds an audit event for a successful
// hot-reloadable component reload (GAP-11, Issue #2285: CA hot-reload
// audit-trail parity). component identifies which hot-reloadable component
// fired (e.g. "ca_cert" for the TLS_CA_FILE watcher).
//
// Mirrors Gateway's EmitConfigReloadAudit shape (pkg/gateway/audit_emission.go),
// the shipped reference implementation for this exact event pair. Unlike the
// other Build*Event methods, this event is not tied to a specific
// RemediationRequest resource (process-level config change), so resource
// fields reference "Config" instead.
func (m *Manager) BuildConfigReloadedEvent(component string) *api.AuditEventRequest {
	event := audit.NewAuditEventRequest()
	audit.SetEventType(event, EventTypeConfigReloaded)
	audit.SetEventCategory(event, CategoryOrchestration)
	audit.SetEventAction(event, ActionConfigReloaded)
	audit.SetEventOutcome(event, audit.OutcomeSuccess)
	audit.SetActor(event, "service", m.serviceName)
	audit.SetResource(event, "Config", component)
	audit.SetCorrelationID(event, fmt.Sprintf("config-reload-%s-%d", component, time.Now().UnixNano()))
	event.EventData = api.NewRemediationOrchestratorConfigReloadedPayloadAuditEventRequestEventData(api.RemediationOrchestratorConfigReloadedPayload{
		EventType: api.RemediationOrchestratorConfigReloadedPayloadEventTypeOrchestratorConfigReloaded,
		Component: component,
	})
	return event
}

// BuildConfigRejectedEvent builds an audit event for a rejected
// hot-reloadable component reload (GAP-11, Issue #2285), where the previous
// configuration is kept in place. See BuildConfigReloadedEvent for the
// success counterpart.
func (m *Manager) BuildConfigRejectedEvent(component string, reloadErr error) *api.AuditEventRequest {
	event := audit.NewAuditEventRequest()
	audit.SetEventType(event, EventTypeConfigRejected)
	audit.SetEventCategory(event, CategoryOrchestration)
	audit.SetEventAction(event, ActionConfigRejected)
	audit.SetEventOutcome(event, audit.OutcomeFailure)
	audit.SetActor(event, "service", m.serviceName)
	audit.SetResource(event, "Config", component)
	audit.SetCorrelationID(event, fmt.Sprintf("config-reload-%s-%d", component, time.Now().UnixNano()))
	event.EventData = api.NewRemediationOrchestratorConfigRejectedPayloadAuditEventRequestEventData(api.RemediationOrchestratorConfigRejectedPayload{
		EventType:       api.RemediationOrchestratorConfigRejectedPayloadEventTypeOrchestratorConfigRejected,
		Component:       component,
		RejectionReason: reloadErr.Error(),
	})
	return event
}
