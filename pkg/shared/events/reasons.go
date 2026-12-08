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

// Package events defines the authoritative Kubernetes Event reason constants
// for all Kubernaut CRD controllers.
//
// DD-EVENT-001: Controller Kubernetes Event Registry
//
// All controllers MUST use constants from this package instead of inline strings.
// All events MUST use corev1.EventTypeNormal or corev1.EventTypeWarning (not raw strings).
//
// Naming convention:
//   - Constant: EventReason + PascalCase reason (e.g., EventReasonWorkflowCompleted)
//   - Reason string: PascalCase, verb-noun pattern (e.g., "WorkflowCompleted")
//   - Warning events: failures, errors, conditions requiring operator attention
//   - Normal events: phase transitions, successful completions, informational lifecycle
package events

// ============================================================
// AIAnalysis Controller Events
// ============================================================

const (
	// EventReasonAIAnalysisCreated is emitted when an AIAnalysis transitions
	// from Pending to Investigating (processing started).
	EventReasonAIAnalysisCreated = "AIAnalysisCreated"

	// EventReasonInvestigationComplete is emitted when the investigation phase
	// succeeds and the AIAnalysis transitions to Analyzing.
	EventReasonInvestigationComplete = "InvestigationComplete"

	// EventReasonAnalysisCompleted is emitted when analysis completes successfully
	// (terminal state).
	EventReasonAnalysisCompleted = "AnalysisCompleted"

	// EventReasonAnalysisFailed is emitted when analysis fails (terminal state).
	// Type: Warning
	EventReasonAnalysisFailed = "AnalysisFailed"

	// EventReasonSessionCreated is emitted when a KA investigation session
	// is submitted and accepted (issue #64: session-based pull design).
	EventReasonSessionCreated = "SessionCreated"

	// EventReasonSessionLost is emitted when a KA session is lost (404 on poll,
	// typically due to KA restart) and regeneration is attempted.
	// Type: Warning
	EventReasonSessionLost = "SessionLost"

	// EventReasonSessionRegenerationExceeded is emitted when the maximum number
	// of session regenerations (MaxSessionRegenerations) is exceeded, causing
	// the AIAnalysis to transition to Failed with escalation notification.
	// Type: Warning
	EventReasonSessionRegenerationExceeded = "SessionRegenerationExceeded"

	// EventReasonUserDriving is emitted when a user takes over an interactive
	// session via MCP dynamic takeover (DD-INTERACTIVE-002).
	// The KA investigation pauses while the user drives.
	EventReasonUserDriving = "UserDriving"

	// EventReasonSessionAdopted is emitted when AA adopts a KA session that
	// AF correlated onto this RR's InvestigationSession after AA's own
	// tracked session went stale (e.g. a reconnect/takeover following a
	// timeout) (issue #2030 Part B).
	// FedRAMP SI-4 (System Monitoring): surfaces the correlation change as an
	// observable event rather than a silent internal state swap.
	// FedRAMP AU-2/AU-3 (Audit Events / Content): paired with the durable
	// RecordAIAgentCall("session_adopted") audit record so the adoption --
	// and the fact that a real, completed investigation was not discarded --
	// is traceable after the fact, not just visible in logs.
	EventReasonSessionAdopted = "SessionAdopted"

	// EventReasonApprovalRequired is emitted when human approval is required
	// for workflow execution (low confidence or policy mandate).
	EventReasonApprovalRequired = "ApprovalRequired"

	// EventReasonHumanReviewRequired is emitted when KA flags the investigation
	// for human review (needs_human_review=true).
	// Type: Warning
	EventReasonHumanReviewRequired = "HumanReviewRequired"
)

// ============================================================
// WorkflowExecution Controller Events
// ============================================================

const (
	// EventReasonExecutionCreated is emitted when the execution resource
	// (Job or PipelineRun) is created in the target namespace.
	EventReasonExecutionCreated = "ExecutionCreated"

	// EventReasonLockReleased is emitted when the target resource lock
	// is released after the cooldown period.
	EventReasonLockReleased = "LockReleased"

	// EventReasonWorkflowExecutionDeleted is emitted when WorkflowExecution
	// cleanup completes (finalizer processing).
	EventReasonWorkflowExecutionDeleted = "WorkflowExecutionDeleted"

	// EventReasonPipelineRunCreated is emitted when a PipelineRun is created
	// or an existing one is adopted.
	EventReasonPipelineRunCreated = "PipelineRunCreated"

	// EventReasonFleetExecutionWait is emitted when a WorkflowExecution with
	// an existing (or possibly existing) execution backend requeues because
	// fleet execution is disabled (#2792): the wait is bounded and resolves
	// once fleet access returns.
	EventReasonFleetExecutionWait = "FleetExecutionWait"

	// EventReasonCollisionUnverified is emitted when a create-collision
	// requeues because the colliding backend could not be VERIFIED (the
	// verification read could not be performed: NotFound from informer lag
	// or a deletion race, or a read error such as ServiceUnavailable) — an
	// unverified collision is never terminal evidence, so the WFE requeues
	// until the read converges or the identity check runs (#2796).
	// The recorder's EventCorrelator rate-limits the repetition.
	EventReasonCollisionUnverified = "CollisionUnverified"

	// EventReasonWorkflowCompleted is emitted when the workflow execution
	// succeeds (Job/PipelineRun completed successfully).
	EventReasonWorkflowCompleted = "WorkflowCompleted"

	// EventReasonWorkflowFailed is emitted when the workflow execution fails.
	// Type: Warning
	EventReasonWorkflowFailed = "WorkflowFailed"

	// EventReasonWorkflowValidated is emitted when the workflow spec passes
	// pre-execution validation.
	EventReasonWorkflowValidated = "WorkflowValidated"

	// EventReasonWorkflowValidationFailed is emitted when the workflow spec
	// fails pre-execution validation.
	// Type: Warning
	EventReasonWorkflowValidationFailed = "WorkflowValidationFailed"

	// EventReasonCleanupFailed is emitted when execution resource cleanup
	// fails during terminal reconciliation or finalizer processing.
	// Type: Warning
	// Priority: P4
	EventReasonCleanupFailed = "CleanupFailed"
)

// ============================================================
// RemediationOrchestrator Controller Events
// ============================================================

const (
	// EventReasonRemediationCreated is emitted when a new RemediationRequest
	// is accepted by the orchestrator.
	EventReasonRemediationCreated = "RemediationCreated"

	// EventReasonRemediationCompleted is emitted when the remediation lifecycle
	// completes successfully (terminal state).
	EventReasonRemediationCompleted = "RemediationCompleted"

	// EventReasonRemediationFailed is emitted when the remediation lifecycle fails.
	// Type: Warning
	EventReasonRemediationFailed = "RemediationFailed"

	// EventReasonRemediationTimeout is emitted when the remediation exceeds its
	// configured timeout.
	// Type: Warning
	EventReasonRemediationTimeout = "RemediationTimeout"

	// EventReasonEscalatedToManualReview is emitted when an unrecoverable failure
	// triggers escalation notification to operators.
	// Type: Warning
	EventReasonEscalatedToManualReview = "EscalatedToManualReview"

	// EventReasonNotificationCreated is emitted when a NotificationRequest CRD
	// is created by the orchestrator.
	EventReasonNotificationCreated = "NotificationCreated"

	// EventReasonEffectivenessAssessmentCreated is emitted when an EffectivenessAssessment CRD
	// is created by the orchestrator after successful remediation completion (ADR-EM-001).
	// Type: Normal
	// Priority: P2
	EventReasonEffectivenessAssessmentCreated = "EffectivenessAssessmentCreated"

	// EventReasonCooldownActive is emitted when a remediation is skipped because
	// the target resource is under active cooldown.
	EventReasonCooldownActive = "CooldownActive"

	// EventReasonApprovalGranted is emitted when a RemediationApprovalRequest
	// is approved and the remediation transitions to Executing.
	// Priority: P2
	EventReasonApprovalGranted = "ApprovalGranted"

	// EventReasonApprovalRejected is emitted when a RemediationApprovalRequest
	// is rejected and the remediation transitions to Failed.
	// Type: Warning
	// Priority: P2
	EventReasonApprovalRejected = "ApprovalRejected"

	// EventReasonApprovalExpired is emitted when a RemediationApprovalRequest
	// exceeds its deadline without a decision.
	// Type: Warning
	// Priority: P2
	EventReasonApprovalExpired = "ApprovalExpired"

	// EventReasonConsecutiveFailureBlocked is emitted when a target resource
	// is blocked due to consecutive remediation failures exceeding the threshold.
	// Type: Warning
	// Priority: P2
	EventReasonConsecutiveFailureBlocked = "ConsecutiveFailureBlocked"

	// EventReasonIneffectiveChainDetected is emitted when a routing block is
	// escalated to manual review because remediation has been ineffective.
	// Type: Warning
	// Priority: P2
	EventReasonIneffectiveChainDetected = "IneffectiveChainDetected"

	// EventReasonDuplicateBlocked is emitted when a RemediationRequest is
	// blocked because another RR with the same signal fingerprint is
	// already active; this RR will inherit the original's outcome
	// (DD-RO-002-ADDENDUM, Issue #1546 exhaustive-linter follow-up).
	// Type: Normal (expected coordination, not a failure)
	// Priority: P3
	EventReasonDuplicateBlocked = "DuplicateBlocked"

	// EventReasonResourceBusyBlocked is emitted when a RemediationRequest is
	// blocked because another WorkflowExecution is already running against
	// the same target resource (DD-RO-002, DD-WE-001, Issue #1546
	// exhaustive-linter follow-up).
	// Type: Normal (expected coordination, not a failure)
	// Priority: P3
	EventReasonResourceBusyBlocked = "ResourceBusyBlocked"

	// EventReasonUnmanagedResourceBlocked is emitted when a RemediationRequest
	// is blocked because its target resource/namespace lacks the
	// kubernaut.ai/managed=true label, or scope validation itself failed
	// (BR-SCOPE-001, FR-SCOPE-003, Issue #1546 exhaustive-linter follow-up).
	// Unlike DuplicateBlocked/ResourceBusyBlocked, this warrants operator
	// attention: it usually means a resource is missing required labeling.
	// Type: Warning
	// Priority: P2
	EventReasonUnmanagedResourceBlocked = "UnmanagedResourceBlocked"

	// EventReasonInheritedCompleted is emitted when a deduplicated RR inherits
	// Completed from the original WorkflowExecution (Issue #190).
	// Type: Normal
	EventReasonInheritedCompleted = "InheritedCompleted"

	// EventReasonInheritedFailed is emitted when a deduplicated RR inherits
	// Failed from the original WorkflowExecution or when the reference is dangling (Issue #190).
	// Type: Warning
	EventReasonInheritedFailed = "InheritedFailed"

	// EventReasonOperatorOverride is emitted when an operator overrides the
	// AI-recommended workflow and/or parameters via RAR approval (Issue #594).
	// Type: Normal
	EventReasonOperatorOverride = "OperatorOverride"
)

// ============================================================
// SignalProcessing Controller Events
// ============================================================

const (
	// EventReasonPolicyEvaluationFailed is emitted when a Rego policy fails
	// to map the external severity.
	// Type: Warning
	EventReasonPolicyEvaluationFailed = "PolicyEvaluationFailed"

	// EventReasonSignalProcessed is emitted when signal enrichment and
	// classification complete successfully.
	EventReasonSignalProcessed = "SignalProcessed"

	// EventReasonSignalEnriched is emitted when K8s context enrichment
	// completes for a signal.
	EventReasonSignalEnriched = "SignalEnriched"

	// EventReasonEnrichmentDegraded is emitted when K8s context enrichment
	// returns partial or degraded results (e.g., API timeout, missing resources).
	// Type: Warning
	// Priority: P4
	EventReasonEnrichmentDegraded = "EnrichmentDegraded"

	// EventReasonUnsupportedTargetType is emitted when a non-kubernetes targetType
	// is received. Enrichment proceeds in degraded mode.
	// Type: Warning
	EventReasonUnsupportedTargetType = "UnsupportedTargetType"

	// EventReasonEnrichmentFailed is emitted when K8s enrichment fails completely.
	// Type: Warning
	EventReasonEnrichmentFailed = "EnrichmentFailed"

	// EventReasonProcessingTimedOut is emitted when SignalProcessing
	// self-enforces RO's authoritative Spec.TimesOutAt deadline
	// (DD-TIMEOUT-002 / Issue #2176) and fails as a result.
	// Type: Warning
	EventReasonProcessingTimedOut = "ProcessingTimedOut"
)

// ============================================================
// Notification Controller Events
// ============================================================

const (
	// EventReasonReconcileStarted is emitted when notification reconciliation begins.
	EventReasonReconcileStarted = "ReconcileStarted"

	// EventReasonNotificationSent is emitted when a notification is delivered
	// successfully to the target channel.
	EventReasonNotificationSent = "NotificationSent"

	// EventReasonNotificationFailed is emitted when notification delivery fails.
	// Type: Warning
	EventReasonNotificationFailed = "NotificationFailed"

	// EventReasonNotificationPartiallySent is emitted when some notification channels
	// succeeded but others failed terminally.
	// Priority: P1
	EventReasonNotificationPartiallySent = "NotificationPartiallySent"

	// EventReasonNotificationRetrying is emitted when notification delivery is
	// retrying after a transient failure.
	// Priority: P3
	EventReasonNotificationRetrying = "NotificationRetrying"

	// EventReasonCircuitBreakerOpen is emitted when a delivery channel's circuit
	// breaker is tripped, temporarily disabling the channel.
	// Type: Warning
	// Priority: P2
	EventReasonCircuitBreakerOpen = "CircuitBreakerOpen"
)

// ============================================================
// Effectiveness Monitor Controller Events
// ============================================================

const (
	// EventReasonAssessmentStarted is emitted when an EffectivenessAssessment
	// transitions from Pending to Assessing (assessment processing begins).
	// Priority: P1
	EventReasonAssessmentStarted = "AssessmentStarted"

	// EventReasonEffectivenessAssessed is emitted when the Effectiveness Monitor
	// completes a post-remediation assessment. The EM emits raw component scores
	// via audit events; the overall effectiveness determination is computed by
	// DataStorage on demand (separation of concerns).
	// Type: Normal
	// Priority: P1
	// DD-017 v2.0: Level 1 Automated Assessment
	EventReasonEffectivenessAssessed = "EffectivenessAssessed"

	// EventReasonAssessmentExpired is emitted when the validity window expires
	// before the assessment can collect sufficient data. The EA is completed
	// with reason "expired" and whatever partial data was collected.
	// Type: Warning
	// Priority: P1
	// ADR-EM-001: Validity window enforcement
	EventReasonAssessmentExpired = "AssessmentExpired"

	// EventReasonComponentAssessed is emitted when an individual component
	// (health, alert, metrics, hash) completes its assessment. The component
	// name is included in the event message for differentiation.
	// Type: Normal (success) or Warning (error)
	// Priority: P2
	EventReasonComponentAssessed = "ComponentAssessed"

	// EventReasonSpecDriftDetected is emitted when the target resource's .spec
	// has changed since the post-remediation hash was computed (DD-EM-002 v1.1).
	// The assessment is invalidated and completed with reason "spec_drift".
	// Type: Warning
	// Priority: P2
	EventReasonSpecDriftDetected = "SpecDriftDetected"
)

// ============================================================
// Shared Events (used by multiple controllers)
// ============================================================

const (
	// EventReasonPhaseTransition is emitted on any CRD phase transition.
	// Used by all controllers for generic phase change observability.
	EventReasonPhaseTransition = "PhaseTransition"
)
