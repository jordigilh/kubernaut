package audit

import (
	"context"
	"time"

	sharedaudit "github.com/jordigilh/kubernaut/pkg/shared/audit"
	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"
)

// EventType classifies audit events for L3 forensic analysis.
type EventType string

// EventType values for SOC2-compatible audit classification.
const (
	EventAuthSuccess        EventType = "auth.success"
	EventAuthFailure        EventType = "auth.failure"
	EventRateLimitDenied    EventType = "ratelimit.denied"
	EventCircuitBreakerTrip EventType = "circuitbreaker.trip"

	EventJWTDelegation EventType = "jwt.delegation"

	EventSessionCreated          EventType = "session.created"
	EventSessionDeleted          EventType = "session.deleted"
	EventSessionPhaseChanged     EventType = "session.phase_changed"
	EventSessionAutoCancelled    EventType = "session.auto_cancelled"
	EventSessionRetentionDeleted EventType = "session.retention_deleted"

	EventA2ATaskStarted   EventType = "a2a.task_started"
	EventA2ATaskCompleted EventType = "a2a.task_completed"
	EventA2ATaskFailed    EventType = "a2a.task_failed"
	EventA2AStreamOpened  EventType = "a2a.stream_opened"
	EventA2AStreamClosed  EventType = "a2a.stream_closed"
	EventMCPToolFailed    EventType = "mcp.tool_failed"
	EventMCPSessionInit   EventType = "mcp.session_init"
	EventMCPSessionClosed EventType = "mcp.session_closed"

	EventSeverityTriageCompleted EventType = "severity_triage.completed"
	EventSeverityTriageFailed    EventType = "severity_triage.failed"
	// EventSeverityTriageAmbiguous fires when Tier 1's only correlating
	// evidence is a cluster-scoped alert with no verified relationship to
	// the target resource -- the agent must ask the user to confirm before
	// a RemediationRequest is created (DD-AF-012, #2027/#2028).
	EventSeverityTriageAmbiguous EventType = "severity_triage.ambiguous"

	EventWorkflowDiscovery EventType = "workflow.discovery"

	EventConfigReloaded EventType = "config.reloaded"
	EventConfigRejected EventType = "config.rejected"

	// AU-2: Pre-flight startup diagnostics (SI-10 / AC-6)
	EventPreflightCRDCheck  EventType = "preflight.crd_check"
	EventPreflightRBACCheck EventType = "preflight.rbac_check"

	// Consolidated from rbac.denied + mcp.tool_denied (Issue #1156)
	EventAuthAccessDenied EventType = "auth.access_denied"
	// Consolidated from tool.invoked + mcp.tool_invoked (Issue #1156)
	EventToolExecuted EventType = "tool.executed"

	// AU-2/AU-3: Agent card discovery audit (Issue #1259)
	EventAgentCardAccessed EventType = "discovery.agent_card_accessed"

	// New from Issue #1021 catalog (Issue #1156)
	EventSessionCompleted EventType = "session.completed"
	EventTriageStarted    EventType = "triage.started"
	EventTriageCompleted  EventType = "triage.completed"
	EventRRCreated        EventType = "rr.created"
	EventRRDeduplicated   EventType = "rr.deduplicated"
	// AU-3/AU-12: AF tool-layer scope rejection (Issue #2025/#2022, ADR-053
	// Addendum "Point 3"). Parallel to RO's orchestrator.routing.blocked,
	// giving agent-initiated RR-creation rejections the same audit visibility
	// that signal-initiated ones (deliberately) lack at Gateway (ADR-053
	// Decision #7).
	EventRRScopeRejected      EventType = "rr.scope_rejected"
	EventKADelegated          EventType = "ka.delegated"
	EventKAResultReceived     EventType = "ka.result_received"
	EventUserDecision         EventType = "user.decision"
	EventInvestigationTimeout EventType = "investigation.timeout"

	// EventInteractiveSignalFailed (#2289, AU-2/AU-3) fires when
	// SignalInteractive (IS CRD creation) still fails after exhausting
	// bounded retries and the caller fails closed -- neither the new RR
	// (buildPreCreateISHooks) nor the interactive attach
	// (signalInteractiveSession) is allowed to proceed without the
	// consent-gating guarantee IS CRD creation is meant to provide
	// (DD-INTERACTIVE-002, BR-INTERACTIVE-010).
	EventInteractiveSignalFailed EventType = "interactive_signal.failed"

	// AF-managed terminal-remediation follow-up session lifecycle (#2884,
	// BR-INTERACTIVE-012). AU-2/AU-3: every follow-up Q&A exchange and
	// lifecycle step is audit-captured with actor attribution and rr_id
	// correlation; SOC2 CC7.2 reconstruction joins on the correlation id.
	// Sanitization is applied BEFORE every audit write (the #2839 lesson at
	// the capture path). AU-2 event set: started, received, delivered,
	// refused, disposed.
	EventFollowupSessionStarted    EventType = "followup.session_started"
	EventFollowupQueryReceived     EventType = "followup.query_received"
	EventFollowupAnswerDelivered   EventType = "followup.answer_delivered"
	EventFollowupOutOfScopeRefused EventType = "followup.out_of_scope_refused"
	EventFollowupSessionDisposed   EventType = "followup.session_disposed"

	// Authenticated, read-only Console projections (Issue #2584,
	// BR-AUDIT-005, DD-AF-018).
	EventConsolePolicyScopeRead         EventType = "console.policy_scope_read"
	EventConsoleManagedResourceListRead EventType = "console.managed_resource_list_read"
	EventConsoleManagedResourceGetRead  EventType = "console.managed_resource_get_read"
	EventConsoleWorkflowListRead        EventType = "console.workflow_list_read"
	EventConsoleWorkflowGetRead         EventType = "console.workflow_get_read"
	// EventConsolePolicyContextRead is the two-engine policy-context read
	// (Issue #2772): per-engine revision, threshold, health, capped Rego
	// source and bounded recorded evaluations.
	EventConsolePolicyContextRead EventType = "console.policy_context_read"

	// Authenticated, read-only Console correlation-ID lifecycle audit read
	// (Issue #2749, BR-AUDIT-005 reconstruction, AU-2/AU-3/AU-9, AC-6).
	EventConsoleAuditLifecycleRead EventType = "console.audit_lifecycle_read"

	// Authenticated, read-only Console fleet-registry cluster projections
	// (Issue #2750, BR-API-021, DD-AF-020; AU-2/AU-3 attribution, AC-6
	// scoped capability).
	EventConsoleClusterListRead EventType = "console.cluster_list_read"
	EventConsoleClusterGetRead  EventType = "console.cluster_get_read"

	// Authenticated, read-only Console remediation-case projections
	// (Issue #2757, BR-API-021/BR-CRD-001, BR-AUDIT-005; AU-2/AU-3
	// attribution, AC-6 scoped capability). The workspace relationship is
	// a subresource read under the get capability.
	EventConsoleRemediationCaseListRead      EventType = "console.remediation_case_list_read"
	EventConsoleRemediationCaseGetRead       EventType = "console.remediation_case_get_read"
	EventConsoleRemediationCaseWorkspaceRead EventType = "console.remediation_case_workspace_read"

	// Authenticated, read-only Console execution-history and
	// verification/outcome projections (Issue #2766, BR-API-021/BR-CRD-001,
	// BR-AUDIT-005; AU-2/AU-3 attribution, AC-6 scoped capability). The
	// verification read is a subresource read under the get capability.
	EventConsoleExecutionListRead         EventType = "console.execution_list_read"
	EventConsoleExecutionGetRead          EventType = "console.execution_get_read"
	EventConsoleExecutionVerificationRead EventType = "console.execution_verification_read"

	// Authenticated, read-only Console audit-reconstructed
	// execution-HISTORY projections (Issue #2833 Milestone C,
	// BR-API-021/BR-AUDIT-005 v2.0; AU-2/AU-3 attribution, AC-6 scoped
	// capabilities). Deliberately DISTINCT from the live CR read events
	// above: a reconstruction must never be conflated with a live read in
	// the CC7.2 remediation-reconstruction trail.
	EventConsoleExecutionHistoryListRead EventType = "console.execution_history_list_read"
	EventConsoleExecutionHistoryGetRead  EventType = "console.execution_history_get_read"

	// Authenticated, read-only Console session-transcript as-of read
	// (Issue #2903, BR-INTERACTIVE-013; AU-2/AU-3 attribution, AC-6 narrow
	// kubernaut_get_session_transcript capability + session ownership).
	EventConsoleSessionTranscriptRead EventType = "console.session_transcript_read"
)

// Event represents a SOC2-compatible audit event.
type Event struct {
	Timestamp     time.Time                 `json:"timestamp"`
	Type          EventType                 `json:"type"`
	CorrelationID string                    `json:"correlation_id,omitempty"`
	RequestID     string                    `json:"request_id,omitempty"`
	UserID        string                    `json:"user_id,omitempty"`
	SourceIP      string                    `json:"source_ip,omitempty"`
	ClusterID     string                    `json:"cluster_id,omitempty"`
	Detail        map[string]string         `json:"detail,omitempty"`
	ErrorDetails  *sharedaudit.ErrorDetails `json:"error_details,omitempty"`
	Approval      *ApprovalAudit            `json:"approval,omitempty"`

	// containmentFallbacks (#2946, BR-AUDIT-005/AU-3/SI-10) accumulates the
	// enum-containment fallbacks the typed-payload builders take while
	// constructing this event's payload (missing/out-of-contract producer
	// values defaulted per the #2930/#2918/DD-AF-012 precedent). Unexported:
	// written only by this package's builders and drained (reset) by
	// StoreAdapter.Emit, which logs each fallback and counts it on the AF
	// registry — a fallback must never be silent.
	containmentFallbacks []containmentFallback
}

// ApprovalAudit carries a reviewed approval snapshot to the typed audit adapter.
type ApprovalAudit struct {
	WorkflowID          string
	OriginalParameters  sharedtypes.TypedParameterMap
	OverrideParameters  sharedtypes.TypedParameterMap
	EffectiveParameters sharedtypes.TypedParameterMap
	ParameterEvidence   string
	OverrideRationale   *string
}

// Emitter is the interface for writing audit events.
// All callers should treat Emit as non-blocking; implementations must not
// propagate errors to the caller or block the request path.
type Emitter interface {
	Emit(ctx context.Context, event *Event)
}

// ClosableEmitter extends Emitter with lifecycle management for implementations
// that buffer events (e.g. StoreAdapter). Callers that only need fire-and-forget
// should depend on Emitter; shutdown orchestration depends on ClosableEmitter.
type ClosableEmitter interface {
	Emitter
	Close(ctx context.Context) error
}
