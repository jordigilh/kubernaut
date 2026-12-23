// Package ds provides the Data Store client interface and mock implementation.
package ds

import (
	"context"
	"time"
)

// Client defines the interface for Data Store operations.
//
// Issue #1677 Phase 2g (DD-WORKFLOW-019): ListWorkflows (backed by DS's now-
// retired GET /api/v1/workflows) was removed from this interface. The
// kubernaut_list_workflows tool is KA-backed now -- see HandleListWorkflowsKA
// (ka_tools.go) and ka.MCPClient.ListWorkflows.
type Client interface {
	GetRemediationHistory(ctx context.Context, opts HistoryOpts) ([]HistoricalRemediation, error)
	GetEffectiveness(ctx context.Context, opts EffectivenessOpts) (*EffectivenessReport, error)
	GetAuditTrail(ctx context.Context, opts AuditTrailOpts) ([]AuditEvent, error)
	// QueryCorrelationAuditEvents returns one bounded page of correlation-
	// scoped audit events with pagination metadata (#2749). Implementations
	// MUST fail closed on an empty CorrelationID: an unfiltered query must
	// never be issued (BR-AUDIT-005).
	QueryCorrelationAuditEvents(ctx context.Context, opts CorrelationAuditQuery) (CorrelationAuditPage, error)
}

// HistoryOpts are the query options for remediation history.
type HistoryOpts struct {
	Namespace string
	Kind      string
	Name      string
	Since     string
	SpecHash  string
	// APIVersion is the target's apiVersion (#2658). The client derives the
	// required targetApiVersion wire value from it: the canonical apiVersion
	// ("apps/v1", "v1"), or "unresolved" when it is absent/unparseable.
	APIVersion string
}

// HistoricalRemediation is a past remediation record from the Data Store.
type HistoricalRemediation struct {
	ID        string `json:"id"`
	Namespace string `json:"namespace"`
	Phase     string `json:"phase"`
	CreatedAt string `json:"created_at"`
	Workflow  string `json:"workflow,omitempty"`
}

// EffectivenessOpts are the query options for effectiveness scores.
type EffectivenessOpts struct {
	WorkflowID string
	Namespace  string
}

// EffectivenessReport contains workflow effectiveness metrics.
type EffectivenessReport struct {
	WorkflowID  string  `json:"workflow_id,omitempty"`
	SuccessRate float64 `json:"success_rate"`
	AvgDuration string  `json:"avg_duration,omitempty"`
	SampleSize  int     `json:"sample_size"`
}

// CorrelationEffectiveness is the per-correlation (per-remediation) DS
// effectiveness projection (GET /api/v1/effectiveness/{correlation_id},
// DD-017 v2.1). Score is the nullable weighted score: nil when DS has no
// component scores for the correlation — an explicit absence, never a
// zero-value (#2766).
type CorrelationEffectiveness struct {
	Score            *float64   `json:"score"`
	AssessmentStatus string     `json:"assessment_status"`
	ComputedAt       *time.Time `json:"computed_at,omitempty"`
}

// AuditTrailOpts are the query options for audit trail.
type AuditTrailOpts struct {
	RRID      string
	EventType string
}

// AuditEvent represents a single audit trail entry.
type AuditEvent struct {
	Timestamp string `json:"timestamp"`
	EventType string `json:"event_type"`
	Actor     string `json:"actor"`
	Detail    string `json:"detail,omitempty"`
}

// CorrelationAuditQuery is the bounded query for correlation-scoped audit
// events (#2749). CorrelationID is required: the implementation must never
// issue an unfiltered query (fail-closed, BR-AUDIT-005).
type CorrelationAuditQuery struct {
	CorrelationID string
	Limit         int
	Offset        int
}

// AuditAttribution carries the allowlisted per-event human-attribution fields
// extracted from typed event_data payloads (AU-3, BR-INTERACTIVE-005). Raw
// payloads are never surfaced; only these named fields leave the ds layer.
type AuditAttribution struct {
	// ActingUser is the real acting human (acting_user, created_by or
	// delegated_user payload fields, WithActingUser lineage).
	ActingUser string
	// Initiator is the identity that initiated the flow (created_by).
	Initiator string
	// Reviewer is the human a decision was delegated to (delegated_user).
	Reviewer string
	// Reason is a bounded decision/failure rationale (decision_message,
	// override_rationale, reason).
	Reason string
	// Policy is a policy provenance hash (policy_hash).
	Policy string
	// ResourceKind and ResourceName carry the payload-declared related
	// resource identity (resource_kind/resource_name) for signal-side
	// events that have no wire resource columns set.
	ResourceKind string
	ResourceName string
	// CaseRef is the remediation case reference carried by the payload
	// (rr_name or incident_id), used for the spanning-cases fail-closed rule.
	CaseRef string
}

// FollowupDetail carries the allowlisted apifrontend.followup.* typed
// payload columns extracted for the Console transcript projection (#2899,
// BR-INTERACTIVE-012 / BR-AUDIT-005 CC7.2 parity, AU-2/AU-3). Only these
// named fields leave the ds layer; the raw payload is never surfaced
// (AU-9/ASVS 7.x redaction). The zero value — on lifecycle-shaped or
// pre-upgrade rows — means the columns are absent, never corrupted.
type FollowupDetail struct {
	// Question is the sanitized question text (query_received,
	// answer_delivered, out_of_scope_refused when supplied).
	Question string
	// Answer is the sanitized answer text (answer_delivered).
	Answer string
	// ContextAsOf labels the recorded context the answer/refusal came
	// from (answer_delivered; post-assembly refusals).
	ContextAsOf string
	// McpSessionID links records to the follow-up MCP session (#2887 A1).
	McpSessionID string
	// TerminalPhase is the RR's terminal phase at initialize time
	// (session_started).
	TerminalPhase string
	// BoundPrincipal is the principal a refusal addressed (#2887 I3).
	BoundPrincipal string
	// RequestedRRID is the caller-supplied rr_id refused verification
	// (round-4 AB1).
	RequestedRRID string
	// RefusalCorrelation is the request-scoped denial correlation
	// (round-4 AB1).
	RefusalCorrelation string
	// FollowupExchangeID pairs one query_received with its at-most-one
	// outcome (#2899 amendment, kubernaut-console#407 round-13). Empty
	// on lifecycle events, pre-acceptance refusals and pre-upgrade rows.
	FollowupExchangeID string
}

// CorrelationAuditEvent is the typed projection source for one audit event.
// It intentionally excludes event_data, actor_ip, error_message and chain
// hashes: the Console lifecycle read is a redacted projection (AU-9/ASVS 7.x).
type CorrelationAuditEvent struct {
	EventID       string
	Version       string
	Timestamp     time.Time
	EventType     string
	Category      string
	Action        string
	Outcome       string
	ActorType     string
	ActorID       string
	ResourceType  string
	ResourceID    string
	ResourceKind  string
	ResourceName  string
	CorrelationID string
	Namespace     string
	ClusterID     string
	Severity      string
	RetentionDays *int
	LegalHold     bool
	Attribution   AuditAttribution
	// Followup carries the follow-up family's typed payload columns; the
	// zero value means the event is not an apifrontend.followup.* row (or
	// predates the column).
	Followup FollowupDetail
}

// CorrelationAuditPage is one bounded page of correlation-scoped events with
// the DS pagination metadata the Console needs for honest completeness
// signals (#2749: a single page must never imply completeness).
type CorrelationAuditPage struct {
	Events  []CorrelationAuditEvent
	Total   int
	Limit   int
	Offset  int
	HasMore bool
	// PaginationKnown reports whether DS returned pagination metadata. When
	// false, Total and HasMore are not trustworthy and callers must not
	// classify the read from them (fail-closed #2749 review finding 4).
	PaginationKnown bool
}

// MockClient is a test double for the DS Client interface.
type MockClient struct {
	GetRemediationHistoryFn       func(ctx context.Context, opts HistoryOpts) ([]HistoricalRemediation, error)
	GetEffectivenessFn            func(ctx context.Context, opts EffectivenessOpts) (*EffectivenessReport, error)
	GetAuditTrailFn               func(ctx context.Context, opts AuditTrailOpts) ([]AuditEvent, error)
	QueryCorrelationAuditEventsFn func(ctx context.Context, opts CorrelationAuditQuery) (CorrelationAuditPage, error)
}

// GetRemediationHistory delegates to the mock function.
func (m *MockClient) GetRemediationHistory(ctx context.Context, opts HistoryOpts) ([]HistoricalRemediation, error) {
	return m.GetRemediationHistoryFn(ctx, opts)
}

// GetEffectiveness delegates to the mock function.
func (m *MockClient) GetEffectiveness(ctx context.Context, opts EffectivenessOpts) (*EffectivenessReport, error) {
	return m.GetEffectivenessFn(ctx, opts)
}

// GetAuditTrail delegates to the mock function.
func (m *MockClient) GetAuditTrail(ctx context.Context, opts AuditTrailOpts) ([]AuditEvent, error) {
	return m.GetAuditTrailFn(ctx, opts)
}

// QueryCorrelationAuditEvents delegates to the mock function.
func (m *MockClient) QueryCorrelationAuditEvents(ctx context.Context, opts CorrelationAuditQuery) (CorrelationAuditPage, error) {
	return m.QueryCorrelationAuditEventsFn(ctx, opts)
}

// Compile-time interface check.
var _ Client = (*MockClient)(nil)
