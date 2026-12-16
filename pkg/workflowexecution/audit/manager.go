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

// Package audit provides audit trail management for WorkflowExecution.
//
// This package implements BR-WE-005 (Audit Trail) by recording all workflow lifecycle
// events to the Data Storage service via the pkg/audit shared library.
//
// Audit Events:
// - execution.started: PipelineRun initiated (Gap #6, BR-AUDIT-005)
// - workflow.completed: PipelineRun succeeded
// - workflow.failed: PipelineRun failed or timed out
// - selection.completed: Workflow selected from spec (Gap #5, BR-AUDIT-005)
//
// Per ADR-032: Audit is MANDATORY for WorkflowExecution (P0 service).
// Per DD-AUDIT-004: Uses type-safe WorkflowExecutionAuditPayload structures.
//
// Per Controller Refactoring Pattern Library (P3: Audit Manager):
// - Extracted from internal/controller/workflowexecution/audit.go
// - Testable audit logic in isolation
// - Consistent package structure with other controllers
//
// Reference: docs/architecture/patterns/CONTROLLER_REFACTORING_PATTERN_LIBRARY.md
package audit

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/uuid"

	workflowexecutionv1alpha1 "github.com/jordigilh/kubernaut/api/workflowexecution/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/audit"
	api "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	sharedaudit "github.com/jordigilh/kubernaut/pkg/shared/audit" // BR-AUDIT-005 Gap #7: Standardized error details
	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"
)

// ServiceName is the canonical service identifier for audit events.
const ServiceName = "workflowexecution-controller"

func workflowExecutionAuditEventID(wfe *workflowexecutionv1alpha1.WorkflowExecution, eventType string) uuid.UUID {
	key := fmt.Sprintf("workflowexecution/%s/%s/%s/%s/%s/%s",
		wfe.Namespace,
		wfe.Name,
		wfe.UID,
		wfe.Spec.RemediationRequestRef.UID,
		wfe.Spec.ClusterID,
		eventType,
	)
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte(key))
}

// Event category for WorkflowExecution audit events (ADR-034 v1.5: Service-level category)
// Per ADR-034 v1.5: ALL events from WorkflowExecution controller use "workflowexecution" category
const (
	CategoryWorkflowExecution = "workflowexecution" // Per ADR-034 v1.5 (2026-01-08)
)

// Event actions for WorkflowExecution audit events (per DD-AUDIT-003)
const (
	ActionStarted        = "started"
	ActionCompleted      = "completed"
	ActionFailed         = "failed"
	ActionConfigReloaded = "reloaded"
	ActionConfigRejected = "rejected"
)

// errCodePipelineFailed is the default/generic error code used in audit
// ErrorDetails for pipeline failures whose FailureDetails.Reason maps to a
// retryable, non-specific failure (OOMKilled, ResourceExhausted,
// DeadlineExceeded, TaskFailed, or unknown).
const errCodePipelineFailed = "ERR_PIPELINE_FAILED"

const redactedAuditParameter = "[REDACTED]"

var sensitiveAuditParameterKey = regexp.MustCompile(`(?i)(^|[_-])(password|passwd|pass|secret|token|api[_-]?key|private[_-]?key|credential|auth|authorization|bearer|webhook)([_-]|$)`)

// sanitizeAuditParameters preserves parameter names and non-sensitive values
// for AU-3/CC7.2 reconstruction while preventing common credential-bearing
// parameter keys from being written to durable audit storage (ASVS V7.1.1,
// V7.2.1; AU-9/AU-11).
func sanitizeAuditParameters(parameters sharedtypes.TypedParameterMap) (api.WorkflowExecutionAuditPayloadParameters, error) {
	safeValues := make(sharedtypes.TypedParameterMap, len(parameters))
	for key, value := range parameters {
		if sensitiveAuditParameterKey.MatchString(key) {
			redacted := redactedAuditParameter
			safeValues[key] = sharedtypes.TypedParameterValue{Kind: "string", StringValue: &redacted}
			continue
		}
		safeValues[key] = value
	}
	values, err := audit.ToOgenParameterMap(safeValues)
	if err != nil {
		return nil, fmt.Errorf("convert execution audit parameters: %w", err)
	}
	return api.WorkflowExecutionAuditPayloadParameters(values), nil
}

// Event types for WorkflowExecution audit events (per ADR-034 v1.5 + OpenAPI spec)
// Per ADR-034 v1.5: ALL event types from WorkflowExecution controller use "workflowexecution" prefix
// These match the event_type enum values in data-storage-v1.yaml
const (
	EventTypeExecutionStarted   = "workflowexecution.execution.started"   // Gap #6 (BR-AUDIT-005) - PipelineRun created
	EventTypeCompleted          = "workflowexecution.workflow.completed"  // Per OpenAPI spec discriminator
	EventTypeFailed             = "workflowexecution.workflow.failed"     // Per OpenAPI spec discriminator
	EventTypeSelectionCompleted = "workflowexecution.selection.completed" // Gap #5 (BR-AUDIT-005) - Per ADR-034 v1.5
	// Phase transitions in the verbatim CRD vocabulary (Cancelling/Cancelled
	// have no dedicated events; no double-emission with terminal events per
	// the #1597 dedup discipline). Issue #2833 (crd_* discipline).
	EventTypePhaseTransitioned = "workflowexecution.phase.transitioned"

	// Config hot-reload audit-trail parity (GAP-11, Issue #2285): mirrors
	// gateway.config.{reloaded,rejected}'s component-based shape.
	EventTypeConfigReloaded = "workflowexecution.config.reloaded"
	EventTypeConfigRejected = "workflowexecution.config.rejected"
)

// Event category constant (from OpenAPI spec)
const (
	EventCategoryWorkflowExecution = "workflowexecution"
)

// Manager handles audit trail recording for WorkflowExecution lifecycle events.
//
// The Manager provides typed methods for each audit event type, ensuring
// consistent audit event structure across all workflow execution events.
//
// Usage:
//
//	auditMgr := audit.NewManager(auditStore, logger)
//	err := auditMgr.RecordExecutionWorkflowStarted(ctx, wfe, pipelineRunName, namespace)
type Manager struct {
	store              audit.AuditStore
	logger             logr.Logger
	executionNamespace string
}

// SetExecutionNamespace supplies the dedicated backend-resource namespace for
// terminal audit payloads, which only receive the WFE object directly.
func (m *Manager) SetExecutionNamespace(namespace string) {
	m.executionNamespace = namespace
}

// NewManager creates a new audit manager.
//
// Parameters:
// - store: AuditStore for writing audit events (from pkg/audit)
// - logger: Logger for audit operations
//
// The store may be nil to disable audit (graceful degradation), though
// per ADR-032 audit is MANDATORY for WorkflowExecution (P0 service).
func NewManager(store audit.AuditStore, logger logr.Logger) *Manager {
	return &Manager{
		store:  store,
		logger: logger,
	}
}

// storeMandatoryAudit verifies both enqueue and persistence. BufferedAuditStore
// intentionally exposes an asynchronous StoreAudit API, so lifecycle events
// must Flush before the controller records AuditRecorded=True; otherwise a
// later transport failure could silently acknowledge a missing compliance
// event (ADR-032, DD-AUDIT-010).
//
// Issue #2844 (round-6 review findings 1 & 2): StoreAuditVerified replaces
// the raw Store+Flush sequence. It additionally (a) catches the event being
// quarantined by a concurrent tick/foreign flush between Store and Flush
// (which made Flush's nil falsely certify a quarantined event), and (b)
// treats a Flush disclosure about OTHER events as verified, so one poison
// event in the shared lane cannot wedge every WFE audit condition. An error
// wrapping audit.ErrQuarantinedDuringFlush means THIS event is accepted
// loss — callers surface it terminally, they must not re-emit.
//
// CodeRabbit #2851 (comment 4935323317): a THIRD class exists alongside
// accepted loss — audit.ErrDeferredDuringFlush (a singleton 413: the event
// exceeds DataStorage's OPERATOR-CONFIGURABLE request-body cap). It is
// recoverable-pending, NOT accepted loss: the store keeps retrying it on
// its own cycle, and callers must NOT treat it via the quarantine
// terminality path. The deferred-lane EventID dedup collapses re-emissions
// of the same event, so requeue loops cannot fill the lane.
func (m *Manager) storeMandatoryAudit(ctx context.Context, event *api.AuditEventRequest) error {
	return audit.StoreAuditVerified(ctx, m.store, event)
}

// RecordWorkflowCompleted records a workflow.completed audit event.
//
// This event is emitted when a PipelineRun completes successfully.
func (m *Manager) RecordWorkflowCompleted(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution) error {
	return m.recordAuditEvent(ctx, wfe, EventTypeCompleted, "success")
}

// RecordWorkflowFailed records a workflow.failed audit event.
//
// This event is emitted when a PipelineRun fails or times out.
// BR-AUDIT-005 Gap #7: Now includes standardized error_details for SOC2 compliance.
func (m *Manager) RecordWorkflowFailed(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution) error {
	// Use custom audit event with error_details (Gap #7)
	return m.recordFailureAuditWithDetails(ctx, wfe)
}

// workflowExecutionTransitionEventID derives a deterministic event ID for a
// phase transition. Unlike workflowExecutionAuditEventID (keyed by event
// type, which is unique per terminal/start event), a WFE can emit multiple
// phase.transitioned events — the (previous, current) phase pair is part of
// the key so Cancelling and Cancelled transitions never collide (Issue #2833).
func workflowExecutionTransitionEventID(wfe *workflowexecutionv1alpha1.WorkflowExecution, previous, current string) uuid.UUID {
	key := fmt.Sprintf("workflowexecution/%s/%s/%s/%s/%s/phase.transitioned/%s/%s",
		wfe.Namespace,
		wfe.Name,
		wfe.UID,
		wfe.Spec.RemediationRequestRef.UID,
		wfe.Spec.ClusterID,
		previous,
		current,
	)
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte(key))
}

// buildPhaseTransitionedPayload builds the payload for a
// workflowexecution.phase.transitioned audit event: the shared identity plus
// the (previous, current) phase pair in verbatim CRD vocabulary (Issue #2833,
// crd_* discipline — the console projection pins reconstructed phase against
// the last-known CRD values verbatim).
func buildPhaseTransitionedPayload(wfe *workflowexecutionv1alpha1.WorkflowExecution, previous string) api.WorkflowExecutionAuditPayload {
	payload := buildWorkflowExecutionAuditPayload(wfe)
	payload.EventType = api.WorkflowExecutionAuditPayloadEventTypeWorkflowexecutionPhaseTransitioned
	// An empty previous phase (CR created directly in a phase) leaves
	// previous_phase unset — an absent value, never a fabricated one.
	if previous != "" {
		payload.PreviousPhase.SetTo(api.WorkflowExecutionAuditPayloadPreviousPhase(previous))
	}
	return payload
}

// RecordPhaseTransitioned records a workflowexecution.phase.transitioned
// audit event. Emitted at WFE phase transitions that have no dedicated
// terminal/start event (Cancelling, Cancelled — Issue #2833) so the full CRD
// phase trajectory is reconstructable after CR cleanup (BR-AUDIT-005,
// SOC2 CC7.2 reconstruction completeness; AU-3 record-content fidelity).
// Per the #1597 dedup discipline the caller MUST invoke this exactly once
// per committed transition, after the status update durably lands. The
// current phase of the pair is wfe.Status.Phase (the just-committed value).
func (m *Manager) RecordPhaseTransitioned(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution, previous string) error {
	return m.recordPhaseTransition(ctx, wfe, previous, wfe.Status.Phase)
}

// RecordPhaseTransitionedFor records a workflowexecution.phase.transitioned
// audit event for an EXPLICIT (previous, current) phase pair, decoupled from
// wfe.Status.Phase (Issue #2833 remediation A3/F-03, CodeRabbit #4905414488).
//
// The WFE controller's pending-flush rule calls this at the moment a NEW
// Cancelling/Cancelled commit is about to replace a still-failed pending
// PhaseTransitionAuditRecorded condition: the flush must re-emit the PENDING
// pair — previous = the predecessor recorded in the condition message,
// current = the phase that pending transition durably committed — while the
// in-memory wfe.Status.Phase already holds the NEW (not yet committed) phase,
// so RecordPhaseTransitioned would key the event on the WRONG pair and its
// condition write would prematurely commit the new phase. The event ID uses
// the same workflowExecutionTransitionEventID(previous, current) as the
// original commit's emission, so DS dedups a flush-vs-retry collision
// harmlessly.
//
// This entry point performs NO status or condition write of any kind: the
// caller remains the sole owner of status commits (DD-PERF-001 atomic-update
// discipline).
//
// AU-3 timing contract (review round 1, finding 4): the payload's status
// timing (started_at/completed_at/duration) is read verbatim from the passed
// WFE. Because the flush runs while the in-memory WFE may already hold the
// NEW transition's timing, the caller MUST pass a snapshot whose status
// timing matches the pending pair's commit era (see
// flushPendingTransitionAudit) — the event then stays pair-consistent.
func (m *Manager) RecordPhaseTransitionedFor(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution, previous, current string) error {
	return m.recordPhaseTransition(ctx, wfe, previous, current)
}

// recordPhaseTransition is the shared emitter for the transition-audit entry
// points: typed payload with the verbatim (previous, current) CRD pair,
// deterministic event ID keyed on that pair, mandatory store+flush
// (ADR-032).
func (m *Manager) recordPhaseTransition(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution, previous, current string) error {
	if m.store == nil {
		err := fmt.Errorf("AuditStore is nil - audit is MANDATORY per ADR-032")
		m.logger.Error(err, "CRITICAL: Cannot record audit event - manager misconfigured",
			"action", EventTypePhaseTransitioned,
			"wfe", wfe.Name,
		)
		return err
	}

	payload := buildPhaseTransitionedPayload(wfe, previous)
	// An explicit current (RecordPhaseTransitionedFor) overrides the
	// in-memory wfe.Status.Phase, which at flush time already holds the NEW
	// (uncommitted) destination of a later transition.
	payload.Phase = api.WorkflowExecutionAuditPayloadPhase(current)

	event := audit.NewAuditEventRequest()
	audit.SetEventType(event, EventTypePhaseTransitioned)
	audit.SetEventID(event, workflowExecutionTransitionEventID(wfe, previous, current))
	audit.SetEventCategory(event, CategoryWorkflowExecution)
	audit.SetEventAction(event, "transitioned") // "workflowexecution.phase.transitioned" → "transitioned"
	audit.SetEventOutcome(event, audit.OutcomeSuccess)
	audit.SetActor(event, "service", ServiceName)
	audit.SetResource(event, "WorkflowExecution", wfe.Name)
	audit.SetCorrelationID(event, wfe.Spec.RemediationRequestRef.Name)
	audit.SetNamespace(event, wfe.Namespace)
	// DD-AUDIT-003 v2.2: Fleet cluster provenance (CC8.1)
	if wfe.Spec.ClusterID != "" {
		audit.SetClusterID(event, wfe.Spec.ClusterID)
	}
	event.EventData = api.NewAuditEventRequestEventDataWorkflowexecutionPhaseTransitionedAuditEventRequestEventData(payload)

	if err := m.storeMandatoryAudit(ctx, event); err != nil {
		m.logger.Error(err, "CRITICAL: Failed to store mandatory audit event",
			"action", EventTypePhaseTransitioned,
			"wfe", wfe.Name,
			"previous", previous,
			"phase", current,
		)
		return fmt.Errorf("mandatory audit write failed per ADR-032: %w", err)
	}

	m.logger.V(2).Info("Phase transition audit event recorded",
		"action", EventTypePhaseTransitioned,
		"wfe", wfe.Name,
		"previous", previous,
		"phase", current,
	)
	return nil
}

// RecordWorkflowSelectionCompleted records a workflow.selection.completed audit event (Gap #5).
//
// This event is emitted immediately after workflow selection from spec.WorkflowRef,
// before PipelineRun creation. Per BR-AUDIT-005 Gap #5, this provides visibility
// into which workflow was selected for execution.
//
// Event Data Structure:
//   - selected_workflow_ref: {workflow_id, version, container_image}
func (m *Manager) RecordWorkflowSelectionCompleted(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution, workflowName string) error {
	// Build audit event with custom event_data for Gap #5
	if m.store == nil {
		err := fmt.Errorf("AuditStore is nil - audit is MANDATORY per ADR-032")
		m.logger.Error(err, "CRITICAL: Cannot record audit event - manager misconfigured",
			"action", EventTypeSelectionCompleted,
			"wfe", wfe.Name,
		)
		return err
	}

	event := audit.NewAuditEventRequest()
	audit.SetEventType(event, EventTypeSelectionCompleted)
	audit.SetEventID(event, workflowExecutionAuditEventID(wfe, EventTypeSelectionCompleted))
	audit.SetEventCategory(event, CategoryWorkflowExecution)
	audit.SetEventAction(event, "completed") // "workflowexecution.selection.completed" → "completed"
	audit.SetEventOutcome(event, audit.OutcomeSuccess)
	audit.SetActor(event, "service", ServiceName)
	audit.SetResource(event, "WorkflowExecution", wfe.Name)

	// Correlation ID: Use parent RemediationRequest name (BR-AUDIT-005)
	// Per DD-AUDIT-CORRELATION: WFE.Spec.RemediationRequestRef.Name is the authoritative source
	// Labels are NOT set by RemediationOrchestrator (verified in creator implementation)
	correlationID := wfe.Spec.RemediationRequestRef.Name
	audit.SetCorrelationID(event, correlationID)
	audit.SetNamespace(event, wfe.Namespace)
	// DD-AUDIT-003 v2.2: Fleet cluster provenance (CC8.1)
	if wfe.Spec.ClusterID != "" {
		audit.SetClusterID(event, wfe.Spec.ClusterID)
	}

	// Gap #5: Use structured audit payload (eliminates map[string]interface{})
	// Per DD-AUDIT-004: Zero unstructured data in audit events
	// Per OGEN-MIGRATION: Use ogen-generated type + union constructor
	// Handle empty phase (defaults to "Pending" per OpenAPI schema requirement)
	phase := wfe.Status.Phase
	if phase == "" {
		phase = "Pending" // Default phase when selection completes but WFE phase not yet set
	}
	payload := buildSelectionCompletedPayload(wfe, workflowName, phase)
	setExecutionResourceIdentity(&payload, wfe, "", "")
	// Use proper Gap #5 constructor (added to OpenAPI spec discriminator)
	event.EventData = api.NewAuditEventRequestEventDataWorkflowexecutionSelectionCompletedAuditEventRequestEventData(payload)

	if err := m.storeMandatoryAudit(ctx, event); err != nil {
		m.logger.Error(err, "CRITICAL: Failed to store mandatory audit event",
			"action", EventTypeSelectionCompleted,
			"wfe", wfe.Name,
		)
		return fmt.Errorf("mandatory audit write failed per ADR-032: %w", err)
	}

	m.logger.V(2).Info("Audit event recorded",
		"action", EventTypeSelectionCompleted,
		"wfe", wfe.Name,
		"outcome", "success",
	)
	return nil
}

// RecordExecutionWorkflowStarted records an execution.workflow.started audit event (Gap #6).
//
// This event is emitted immediately after PipelineRun creation succeeds,
// providing the PipelineRun reference for complete Request-Response reconstruction.
// Per BR-AUDIT-005 Gap #6, this links WorkflowExecution to Tekton PipelineRun.
//
// Event Data Structure:
//   - execution_ref: {api_version: "tekton.dev/v1", kind: "PipelineRun", name, namespace}
//
// Parameters:
//   - pipelineRunName: Name of the created PipelineRun
//   - pipelineRunNamespace: Namespace of the created PipelineRun
func (m *Manager) RecordExecutionWorkflowStarted(
	ctx context.Context,
	wfe *workflowexecutionv1alpha1.WorkflowExecution,
	pipelineRunName string,
	pipelineRunNamespace string,
) error {
	// Build audit event with custom event_data for Gap #6
	if m.store == nil {
		err := fmt.Errorf("AuditStore is nil - audit is MANDATORY per ADR-032")
		m.logger.Error(err, "CRITICAL: Cannot record audit event - manager misconfigured",
			"action", EventTypeExecutionStarted,
			"wfe", wfe.Name,
		)
		return err
	}

	event := audit.NewAuditEventRequest()
	audit.SetEventType(event, EventTypeExecutionStarted)
	audit.SetEventID(event, workflowExecutionAuditEventID(wfe, EventTypeExecutionStarted))
	audit.SetEventCategory(event, CategoryWorkflowExecution) // Per ADR-034 v1.5: workflowexecution category
	audit.SetEventAction(event, "started")                   // "workflowexecution.execution.started" → "started"
	audit.SetEventOutcome(event, audit.OutcomeSuccess)
	audit.SetActor(event, "service", ServiceName)
	audit.SetResource(event, "WorkflowExecution", wfe.Name)

	// Correlation ID: Use parent RemediationRequest name (BR-AUDIT-005)
	// Per DD-AUDIT-CORRELATION: WFE.Spec.RemediationRequestRef.Name is the authoritative source
	// Labels are NOT set by RemediationOrchestrator (verified in creator implementation)
	correlationID := wfe.Spec.RemediationRequestRef.Name
	audit.SetCorrelationID(event, correlationID)
	audit.SetNamespace(event, wfe.Namespace)
	// DD-AUDIT-003 v2.2: Fleet cluster provenance (CC8.1)
	if wfe.Spec.ClusterID != "" {
		audit.SetClusterID(event, wfe.Spec.ClusterID)
	}

	// Gap #6: Use structured audit payload (eliminates map[string]interface{})
	// Per DD-AUDIT-004: Zero unstructured data in audit events
	// Per OGEN-MIGRATION: Use ogen-generated type + union constructor
	payload, err := buildExecutionStartedPayloadChecked(wfe, pipelineRunName, pipelineRunNamespace)
	if err != nil {
		m.logger.Error(err, "CRITICAL: Failed to build execution-started audit payload", "wfe", wfe.Name)
		return fmt.Errorf("build execution-started audit payload: %w", err)
	}

	// Use proper Gap #6 constructor (added to OpenAPI spec discriminator)
	event.EventData = api.NewAuditEventRequestEventDataWorkflowexecutionExecutionStartedAuditEventRequestEventData(payload)

	if err := m.storeMandatoryAudit(ctx, event); err != nil {
		m.logger.Error(err, "CRITICAL: Failed to store mandatory audit event",
			"action", EventTypeExecutionStarted,
			"wfe", wfe.Name,
		)
		return fmt.Errorf("mandatory audit write failed per ADR-032: %w", err)
	}

	m.logger.V(2).Info("Audit event recorded",
		"action", EventTypeExecutionStarted,
		"wfe", wfe.Name,
		"pipelineRun", pipelineRunName,
		"outcome", "success",
	)
	return nil
}

// buildSelectionCompletedPayload builds the WorkflowExecutionAuditPayload for
// a selection.completed event (Gap #5), defaulting Phase to "Pending" when
// the WFE phase is not yet set. Extracted per the file's builder pattern so
// the payload contract is directly testable (C7).
func buildSelectionCompletedPayload(wfe *workflowexecutionv1alpha1.WorkflowExecution, workflowName, phase string) api.WorkflowExecutionAuditPayload {
	payload := api.WorkflowExecutionAuditPayload{
		WorkflowID:      wfe.Spec.WorkflowRef.WorkflowID,
		WorkflowVersion: wfe.Spec.WorkflowRef.Version,
		WorkflowName:    api.OptString{Value: workflowName, Set: workflowName != ""},
		ContainerImage:  wfe.Spec.WorkflowRef.ExecutionBundle,
		ExecutionName:   wfe.Name,
		Phase:           api.WorkflowExecutionAuditPayloadPhase(phase),
		TargetResource:  wfe.Spec.TargetResource,
	}
	// C7 (CodeRabbit oas_schemas_gen.go:45776 / #4911065797 root cause): the
	// creation timestamp is recorded from the FIRST event family too — the DS
	// history sort key prefers created_at and must be immutable from the
	// first sight of the execution, not move when a terminal event lands.
	if !wfe.CreationTimestamp.IsZero() {
		payload.CreatedAt.SetTo(wfe.CreationTimestamp.Time)
	}
	return payload
}

// setWorkflowIdentifiers sets payload.WorkflowName/ActionType.
// #1661 Change 11f: ActionType is read directly from the immutable,
// CRD-embedded wfe.Spec.WorkflowRef.ActionType snapshot (no Status mirror
// or resolve step involved -- it's known at WFE creation time, same as
// WorkflowID/Version/ExecutionBundle read elsewhere in this file).
// WorkflowName has no equivalent source anywhere upstream (WorkflowRef
// carries no display-name field; KA's autonomous selection path never
// emits one either) so it stays permanently unset on wfe.Status --
// WorkflowID remains the functional/join key for SOC2 CC8.1 reconstruction
// regardless (IT-AW-1111-001).
func setWorkflowIdentifiers(payload *api.WorkflowExecutionAuditPayload, wfe *workflowexecutionv1alpha1.WorkflowExecution) {
	// Issue #1661 Change 12: WorkflowName now lives on the CRD-embedded
	// execution snapshot (Spec.WorkflowRef.WorkflowName), same as its
	// sibling ActionType below -- Status.WorkflowName was never actually
	// set by production code (a dead field superseded by this Spec value;
	// see WorkflowExecutionStatus.WorkflowName's doc comment).
	if wfe.Spec.WorkflowRef.WorkflowName != "" {
		payload.WorkflowName.SetTo(wfe.Spec.WorkflowRef.WorkflowName)
	}
	if wfe.Spec.WorkflowRef.ActionType != "" {
		payload.ActionType.SetTo(wfe.Spec.WorkflowRef.ActionType)
	}
}

// buildExecutionStartedPayload builds the WorkflowExecutionAuditPayload for
// an execution.workflow.started event (Gap #6), defaulting Phase to
// "Pending" when the WFE phase is not yet set and including sanitized execution
// parameters for SOC2 chain of custody (Issue #103). Extracted from
// RecordExecutionWorkflowStarted (Wave 6 6e-ii GREEN: funlen remediation) —
// pure code motion, no behavior change.
func buildExecutionStartedPayload(wfe *workflowexecutionv1alpha1.WorkflowExecution, pipelineRunName string, resourceNamespaces ...string) api.WorkflowExecutionAuditPayload {
	payload, _ := buildExecutionStartedPayloadChecked(wfe, pipelineRunName, resourceNamespaces...)
	return payload
}

func buildExecutionStartedPayloadChecked(wfe *workflowexecutionv1alpha1.WorkflowExecution, pipelineRunName string, resourceNamespaces ...string) (api.WorkflowExecutionAuditPayload, error) {
	// Handle empty phase (defaults to "Pending" per OpenAPI schema requirement)
	phase := wfe.Status.Phase
	if phase == "" {
		phase = "Pending" // Default phase when execution starts but WFE phase not yet set
	}
	payload := api.WorkflowExecutionAuditPayload{
		WorkflowID:      wfe.Spec.WorkflowRef.WorkflowID,
		WorkflowVersion: wfe.Spec.WorkflowRef.Version,
		ContainerImage:  wfe.Spec.WorkflowRef.ExecutionBundle,
		ExecutionName:   wfe.Name,
		Phase:           api.WorkflowExecutionAuditPayloadPhase(phase),
		TargetResource:  wfe.Spec.TargetResource, // Already a string per CRD definition
	}
	// C7 (CodeRabbit oas_schemas_gen.go:45776): same rule as the selection
	// builder — created_at rides every WFE payload family from the start.
	if !wfe.CreationTimestamp.IsZero() {
		payload.CreatedAt.SetTo(wfe.CreationTimestamp.Time)
	}
	payload.PipelinerunName.SetTo(pipelineRunName)
	resourceNamespace := ""
	if len(resourceNamespaces) > 0 {
		resourceNamespace = resourceNamespaces[0]
	}
	setExecutionResourceIdentity(&payload, wfe, pipelineRunName, resourceNamespace)
	setWorkflowIdentifiers(&payload, wfe)

	// Add execution parameters for SOC2 chain of custody (Issue #103)
	if len(wfe.Spec.Parameters) > 0 {
		parameters, err := sanitizeAuditParameters(wfe.Spec.Parameters)
		if err != nil {
			return api.WorkflowExecutionAuditPayload{}, err
		}
		payload.Parameters.SetTo(parameters)
	}
	if wfe.Spec.ParameterEvidence != "" {
		payload.ParameterEvidence.SetTo(wfe.Spec.ParameterEvidence)
	}
	return payload, nil
}

// recordAuditEvent is the internal implementation for recording audit events.
//
// This method builds the audit event structure and writes it to the Data Storage Service.
// It handles all the common audit event fields and WFE-specific payload construction.
func (m *Manager) recordAuditEvent(
	ctx context.Context,
	wfe *workflowexecutionv1alpha1.WorkflowExecution,
	action string,
	outcome string,
) error {
	// Audit is MANDATORY per ADR-032: No graceful degradation allowed
	// ADR-032 Audit Mandate: "No Audit Loss - audit writes are MANDATORY, not best-effort"
	if m.store == nil {
		err := fmt.Errorf("AuditStore is nil - audit is MANDATORY per ADR-032")
		m.logger.Error(err, "CRITICAL: Cannot record audit event - manager misconfigured",
			"action", action,
			"wfe", wfe.Name,
		)
		// Return error to block business operation
		// ADR-032: "No Audit Loss" - audit write failures must be detected
		return err
	}

	// Build audit event per ADR-034 schema (DD-AUDIT-002 V2.0: OpenAPI types)
	event := audit.NewAuditEventRequest()
	// Event type = action (e.g., "workflowexecution.workflow.started")
	// Service context is provided by event_category and actor fields
	audit.SetEventType(event, action)
	audit.SetEventID(event, workflowExecutionAuditEventID(wfe, action))
	audit.SetEventCategory(event, CategoryWorkflowExecution)
	// Event action = just the action part (e.g., "started" from "workflow.started")
	// Split on "." and take the last part
	parts := strings.Split(action, ".")
	eventAction := parts[len(parts)-1] // Get last part after final dot
	audit.SetEventAction(event, eventAction)

	audit.SetEventOutcome(event, mapOutcomeToOgen(outcome))

	audit.SetActor(event, "service", ServiceName)
	audit.SetResource(event, "WorkflowExecution", wfe.Name)

	// Correlation ID: Use parent RemediationRequest name (BR-AUDIT-005)
	// Per DD-AUDIT-CORRELATION: WFE.Spec.RemediationRequestRef.Name is the authoritative source
	// Labels are NOT set by RemediationOrchestrator (verified in creator implementation)
	correlationID := wfe.Spec.RemediationRequestRef.Name
	audit.SetCorrelationID(event, correlationID)

	// Set namespace context
	audit.SetNamespace(event, wfe.Namespace)
	// DD-AUDIT-003 v2.2: Fleet cluster provenance (CC8.1)
	if wfe.Spec.ClusterID != "" {
		audit.SetClusterID(event, wfe.Spec.ClusterID)
	}

	// Build structured event data (type-safe per DD-AUDIT-004)
	// Eliminates map[string]interface{} per 02-go-coding-standards.mdc
	// Per OGEN-MIGRATION: Use ogen-generated type + union constructor
	payload, err := buildWorkflowExecutionAuditPayloadChecked(wfe, m.executionNamespace)
	if err != nil {
		m.logger.Error(err, "CRITICAL: Failed to build workflow-execution audit payload", "wfe", wfe.Name)
		return fmt.Errorf("build workflow-execution audit payload: %w", err)
	}

	// Set event data using ogen union constructor based on action
	// Per OGEN-MIGRATION: Direct assignment with union constructor for type safety
	switch action {
	case EventTypeFailed:
		event.EventData = api.NewAuditEventRequestEventDataWorkflowexecutionWorkflowFailedAuditEventRequestEventData(payload)
	default:
		// EventTypeCompleted and any other action default to "completed" (preserves prior behavior)
		event.EventData = api.NewAuditEventRequestEventDataWorkflowexecutionWorkflowCompletedAuditEventRequestEventData(payload)
	}

	// Store audit event - MANDATORY per ADR-032
	// ADR-032: "Write Verification - audit write failures must be detected and handled"
	if err := m.storeMandatoryAudit(ctx, event); err != nil {
		m.logger.Error(err, "CRITICAL: Failed to store mandatory audit event",
			"action", action,
			"wfe", wfe.Name,
		)
		// Return error per ADR-032 "No Audit Loss" - audit writes are MANDATORY
		return fmt.Errorf("mandatory audit write failed per ADR-032: %w", err)
	}

	m.logger.V(2).Info("Audit event recorded",
		"action", action,
		"wfe", wfe.Name,
		"outcome", outcome,
	)
	return nil
}

// mapOutcomeToOgen maps the internal outcome string ("success", "failure",
// "pending") to the ogen-generated audit outcome enum, defaulting to
// success for any unrecognized value (preserves prior recordAuditEvent
// behavior). Extracted from recordAuditEvent (Wave 6 6e-ii GREEN: funlen
// remediation) — pure code motion, no behavior change.
func mapOutcomeToOgen(outcome string) api.AuditEventRequestEventOutcome {
	switch outcome {
	case "failure":
		return audit.OutcomeFailure
	case "pending":
		return audit.OutcomePending
	default:
		return audit.OutcomeSuccess
	}
}

// buildWorkflowExecutionAuditPayload builds the common WorkflowExecutionAuditPayload
// fields shared by recordAuditEvent and recordFailureAuditWithDetails: identity
// (workflow/version/target/phase/image/name), timing (started/completed/duration),
// failure summary, PipelineRun linkage, and sanitized SOC2 chain-of-custody parameters
// (Issue #103). Extracted from recordAuditEvent (Wave 6 6e-ii GREEN: funlen
// remediation) — pure code motion, no behavior change.
func buildWorkflowExecutionAuditPayload(wfe *workflowexecutionv1alpha1.WorkflowExecution) api.WorkflowExecutionAuditPayload {
	payload, _ := buildWorkflowExecutionAuditPayloadChecked(wfe)
	return payload
}

func buildWorkflowExecutionAuditPayloadChecked(wfe *workflowexecutionv1alpha1.WorkflowExecution, resourceNamespaces ...string) (api.WorkflowExecutionAuditPayload, error) {
	payload := api.WorkflowExecutionAuditPayload{
		WorkflowID:      wfe.Spec.WorkflowRef.WorkflowID,
		WorkflowVersion: wfe.Spec.WorkflowRef.Version,
		TargetResource:  wfe.Spec.TargetResource,
		Phase:           api.WorkflowExecutionAuditPayloadPhase(wfe.Status.Phase),
		ContainerImage:  wfe.Spec.WorkflowRef.ExecutionBundle,
		ExecutionName:   wfe.Name,
	}
	setWorkflowIdentifiers(&payload, wfe)
	// Issue #2833: the recorded CR creation time must survive CR cleanup for
	// the console projection's created_at (BR-AUDIT-005 reconstruction,
	// FedRAMP AU-3 content fidelity).
	payload.CreatedAt.SetTo(wfe.CreationTimestamp.Time)
	resourceName := ""
	if wfe.Status.ExecutionRef != nil {
		resourceName = wfe.Status.ExecutionRef.Name
	}
	resourceNamespace := ""
	if len(resourceNamespaces) > 0 {
		resourceNamespace = resourceNamespaces[0]
	}
	setExecutionResourceIdentity(&payload, wfe, resourceName, resourceNamespace)

	if wfe.Status.StartTime != nil {
		payload.StartedAt.SetTo(wfe.Status.StartTime.Time)
	}
	if wfe.Status.CompletionTime != nil {
		payload.CompletedAt.SetTo(wfe.Status.CompletionTime.Time)
	}
	if wfe.Status.Duration != nil {
		payload.Duration.SetTo(wfe.Status.Duration.Duration.String())
	}

	if wfe.Status.FailureDetails != nil {
		payload.FailureReason.SetTo(api.WorkflowExecutionAuditPayloadFailureReason(wfe.Status.FailureDetails.Reason))
		payload.FailureMessage.SetTo(wfe.Status.FailureDetails.Message)
		if wfe.Status.FailureDetails.FailedTaskName != "" {
			payload.FailedTaskName.SetTo(wfe.Status.FailureDetails.FailedTaskName)
		}
		// Issue #2833: failed_step_name and was_execution_failure travel
		// verbatim from the CRD FailureDetails classification
		// (DD-CONTRACT-001 v1.3). was_execution_failure is ALWAYS serialized
		// when a failure was recorded — false is a recorded classification
		// (pre-execution failure), not an unknown.
		if wfe.Status.FailureDetails.FailedStepName != "" {
			payload.FailedStepName.SetTo(wfe.Status.FailureDetails.FailedStepName)
		}
		payload.WasExecutionFailure.SetTo(wfe.Status.FailureDetails.WasExecutionFailure)
	}

	if wfe.Status.ExecutionRef != nil {
		payload.PipelinerunName.SetTo(wfe.Status.ExecutionRef.Name)
	}

	// BR-WE-019 AC10 / DD-WE-008 Wiring Point C: surface PodFailurePolicy-
	// tolerated pod-failure retries in the audit trail. Omitted (rather than
	// 0) when no tolerated failures occurred, preserving today's payload
	// shape for the common case.
	if wfe.Status.ExecutionStatus != nil && wfe.Status.ExecutionStatus.RetryCount > 0 {
		payload.RetryCount.SetTo(int(wfe.Status.ExecutionStatus.RetryCount))
	}

	// Add execution parameters for SOC2 chain of custody (Issue #103)
	if len(wfe.Spec.Parameters) > 0 {
		parameters, err := sanitizeAuditParameters(wfe.Spec.Parameters)
		if err != nil {
			return api.WorkflowExecutionAuditPayload{}, err
		}
		payload.Parameters.SetTo(parameters)
	}
	if wfe.Spec.ParameterEvidence != "" {
		payload.ParameterEvidence.SetTo(wfe.Spec.ParameterEvidence)
	}
	return payload, nil
}

func setExecutionResourceIdentity(payload *api.WorkflowExecutionAuditPayload, wfe *workflowexecutionv1alpha1.WorkflowExecution, resourceName, resourceNamespace string) {
	var resourceKind string
	switch wfe.Spec.WorkflowRef.ExecutionEngine {
	case "job":
		resourceKind = "Job"
	case workflowexecutionv1alpha1.ExecutionEngineTekton:
		resourceKind = "PipelineRun"
	case "ansible":
		resourceKind = "AnsibleJob"
	default:
		resourceKind = wfe.Spec.WorkflowRef.ExecutionEngine
	}
	if resourceKind != "" {
		payload.ExecutionResourceKind.SetTo(resourceKind)
	}
	if resourceName != "" {
		payload.ExecutionResourceName.SetTo(resourceName)
	}
	if resourceNamespace != "" {
		payload.ExecutionResourceNamespace.SetTo(resourceNamespace)
	}
	if wfe.Spec.ClusterID != "" {
		payload.ExecutionClusterID.SetTo(wfe.Spec.ClusterID)
	}
	if rrUID, err := uuid.Parse(string(wfe.Spec.RemediationRequestRef.UID)); err == nil {
		payload.RemediationRequestUID.SetTo(rrUID)
	}
}

// buildFailureErrorDetails constructs the standardized SOC2 error_details
// (BR-AUDIT-005 Gap #7) from wfe.Status.FailureDetails: a human-readable
// message assembled from the failed task/step/message, and an error
// code/retry-possible pair derived from the structured FailureDetails.Reason
// enum (avoids string matching on the error message). Falls back to a
// generic "unknown error" detail when FailureDetails is absent (shouldn't
// happen, but handled gracefully). Extracted from recordFailureAuditWithDetails
// (Wave 6 6e-ii GREEN: funlen remediation) — pure code motion, no behavior change.
func buildFailureErrorDetails(wfe *workflowexecutionv1alpha1.WorkflowExecution) *sharedaudit.ErrorDetails {
	if wfe.Status.FailureDetails == nil {
		return sharedaudit.NewErrorDetails(
			"workflowexecution",
			errCodePipelineFailed,
			"Workflow execution failed with unknown error",
			true,
		)
	}

	// Construct error message from Tekton failure details
	errorMessage := fmt.Sprintf("Pipeline failed at task '%s'", wfe.Status.FailureDetails.FailedTaskName)
	if wfe.Status.FailureDetails.FailedStepName != "" {
		errorMessage += fmt.Sprintf(" step '%s'", wfe.Status.FailureDetails.FailedStepName)
	}
	if wfe.Status.FailureDetails.Message != "" {
		errorMessage += ": " + wfe.Status.FailureDetails.Message
	}

	// Determine error code based on FailureDetails.Reason (structured enum)
	// Uses Kubernetes-style reason code instead of string matching on error message
	errorCode := errCodePipelineFailed
	retryPossible := true // Pipeline failures may be transient

	switch wfe.Status.FailureDetails.Reason {
	case "ConfigurationError", "Forbidden":
		errorCode = "ERR_WORKFLOW_NOT_FOUND"
		retryPossible = false
	case "OOMKilled", "ResourceExhausted", "DeadlineExceeded":
		errorCode = errCodePipelineFailed
		retryPossible = true
	case "ImagePullBackOff":
		errorCode = "ERR_IMAGE_PULL"
		retryPossible = true
	case "TaskFailed":
		errorCode = errCodePipelineFailed
		retryPossible = !wfe.Status.FailureDetails.WasExecutionFailure
	}

	return sharedaudit.NewErrorDetails(
		"workflowexecution",
		errorCode,
		errorMessage,
		retryPossible,
	)
}

// recordFailureAuditWithDetails records a workflow.failed audit event with standardized error_details.
//
// This method implements BR-AUDIT-005 Gap #7: Standardized error details
// for SOC2 compliance and RR reconstruction.
//
// Error details are extracted from wfe.Status.FailureDetails which contains
// Tekton pipeline failure information (failed task, failed step, error message).
func (m *Manager) recordFailureAuditWithDetails(ctx context.Context, wfe *workflowexecutionv1alpha1.WorkflowExecution) error {
	if m.store == nil {
		err := fmt.Errorf("AuditStore is nil - audit is MANDATORY per ADR-032")
		m.logger.Error(err, "CRITICAL: Cannot record audit event - manager misconfigured",
			"action", EventTypeFailed,
			"wfe", wfe.Name,
		)
		return err
	}

	// Build error_details from FailureDetails (Gap #7)
	errorDetails := buildFailureErrorDetails(wfe)

	// Build audit event
	event := audit.NewAuditEventRequest()
	audit.SetEventType(event, EventTypeFailed)
	audit.SetEventID(event, workflowExecutionAuditEventID(wfe, EventTypeFailed))
	audit.SetEventCategory(event, CategoryWorkflowExecution)
	audit.SetEventAction(event, ActionFailed)
	audit.SetEventOutcome(event, audit.OutcomeFailure)
	audit.SetActor(event, "service", ServiceName)
	audit.SetResource(event, "WorkflowExecution", wfe.Name)

	// Correlation ID from RemediationRequestRef
	correlationID := wfe.Spec.RemediationRequestRef.Name
	audit.SetCorrelationID(event, correlationID)
	audit.SetNamespace(event, wfe.Namespace)
	// DD-AUDIT-003 v2.2: Fleet cluster provenance (CC8.1)
	if wfe.Spec.ClusterID != "" {
		audit.SetClusterID(event, wfe.Spec.ClusterID)
	}

	// Build structured event data (type-safe per DD-AUDIT-004)
	// Eliminates map[string]interface{} per 02-go-coding-standards.mdc
	// Per OGEN-MIGRATION: Use ogen-generated type + union constructor
	payload, err := buildWorkflowExecutionAuditPayloadChecked(wfe, m.executionNamespace)
	if err != nil {
		m.logger.Error(err, "CRITICAL: Failed to build failed workflow-execution audit payload", "wfe", wfe.Name)
		return fmt.Errorf("build failed workflow-execution audit payload: %w", err)
	}

	// BR-AUDIT-005 Gap #7: Standardized error_details for SOC2 compliance
	// **Refactoring**: 2026-01-22 - Use shared helper for type-safe component enum conversion
	if errorDetails != nil {
		optErrorDetails := sharedaudit.ToOgenOptErrorDetails(errorDetails)
		if details, ok := optErrorDetails.Get(); ok {
			payload.ErrorDetails.SetTo(details)
		}
	}

	// Set event data using ogen union constructor - always use "failed" for recordFailureAuditWithDetails
	// Per OGEN-MIGRATION: Direct assignment with union constructor for type safety
	event.EventData = api.NewAuditEventRequestEventDataWorkflowexecutionWorkflowFailedAuditEventRequestEventData(payload)

	// Store audit event
	if err := m.storeMandatoryAudit(ctx, event); err != nil {
		m.logger.Error(err, "CRITICAL: Failed to store mandatory audit event",
			"action", EventTypeFailed,
			"wfe", wfe.Name,
		)
		return fmt.Errorf("mandatory audit write failed per ADR-032: %w", err)
	}

	m.logger.V(2).Info("Failure audit event recorded with error_details",
		"wfe", wfe.Name,
		"error_code", errorDetails.Code,
	)
	return nil
}

// RecordConfigReloaded records a hot-reloadable component's reload outcome
// (GAP-11, Issue #2285: CA hot-reload audit-trail parity). component
// identifies which hot-reloadable component fired (e.g. "ca_cert" for the
// TLS_CA_FILE watcher); reloadErr is nil on success (emits
// workflowexecution.config.reloaded) or non-nil on rejection, in which case
// the previous configuration is kept in place (emits
// workflowexecution.config.rejected).
//
// Mirrors Gateway's EmitConfigReloadAudit shape (pkg/gateway/audit_emission.go),
// the shipped reference implementation for this exact event pair. Unlike the
// other Record* methods on Manager, this event is not tied to a specific
// WorkflowExecution resource (process-level config change), so resource
// fields reference "Config" instead.
func (m *Manager) RecordConfigReloaded(ctx context.Context, component string, reloadErr error) {
	if m.store == nil {
		m.logger.V(1).Info("AuditStore is nil, skipping config reload audit event", "component", component)
		return
	}

	event := audit.NewAuditEventRequest()
	audit.SetEventCategory(event, CategoryWorkflowExecution)
	audit.SetActor(event, "service", ServiceName)
	audit.SetResource(event, "Config", component)
	audit.SetCorrelationID(event, fmt.Sprintf("config-reload-%s-%d", component, time.Now().UnixNano()))

	if reloadErr != nil {
		audit.SetEventType(event, EventTypeConfigRejected)
		audit.SetEventAction(event, ActionConfigRejected)
		audit.SetEventOutcome(event, audit.OutcomeFailure)
		event.EventData = api.NewWorkflowExecutionConfigRejectedPayloadAuditEventRequestEventData(api.WorkflowExecutionConfigRejectedPayload{
			EventType:       api.WorkflowExecutionConfigRejectedPayloadEventTypeWorkflowexecutionConfigRejected,
			Component:       component,
			RejectionReason: reloadErr.Error(),
		})
	} else {
		audit.SetEventType(event, EventTypeConfigReloaded)
		audit.SetEventAction(event, ActionConfigReloaded)
		audit.SetEventOutcome(event, audit.OutcomeSuccess)
		event.EventData = api.NewWorkflowExecutionConfigReloadedPayloadAuditEventRequestEventData(api.WorkflowExecutionConfigReloadedPayload{
			EventType: api.WorkflowExecutionConfigReloadedPayloadEventTypeWorkflowexecutionConfigReloaded,
			Component: component,
		})
	}

	if err := m.storeMandatoryAudit(ctx, event); err != nil {
		m.logger.Error(err, "Failed to store config reload audit event", "component", component)
	}
}
