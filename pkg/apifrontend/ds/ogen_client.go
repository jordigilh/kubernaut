package ds

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	"github.com/jordigilh/kubernaut/pkg/ogenx"
	"github.com/jordigilh/kubernaut/pkg/shared/scope"
)

// OgenClient implements the Client interface using the ogen-generated DS client.
// It wraps the generated client with resilience transport (CB + retry + metrics)
// injected via the http.Client passed at construction time.
type OgenClient struct {
	client *ogenclient.Client
}

// OgenClientConfig holds configuration for the ogen DS client adapter.
type OgenClientConfig struct {
	BaseURL   string
	Transport http.RoundTripper
	Timeout   time.Duration
}

// NewOgenClient creates a new DS client backed by the ogen-generated API client.
// The resilience transport (circuit breaker + retry) should be injected via cfg.Transport.
func NewOgenClient(cfg OgenClientConfig) (*OgenClient, error) {
	if cfg.BaseURL == "" {
		return nil, fmt.Errorf("ds: baseURL cannot be empty")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 10 * time.Second
	}

	transport := cfg.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}

	httpClient := &http.Client{
		Transport: transport,
		Timeout:   cfg.Timeout,
	}

	client, err := ogenclient.NewClient(cfg.BaseURL, ogenclient.WithClient(httpClient))
	if err != nil {
		return nil, fmt.Errorf("ds: create ogen client: %w", err)
	}

	return &OgenClient{client: client}, nil
}

// GetRemediationHistory queries the DS for remediation history.
func (c *OgenClient) GetRemediationHistory(ctx context.Context, opts HistoryOpts) ([]HistoricalRemediation, error) {
	params := ogenclient.GetRemediationHistoryContextParams{
		TargetKind:       opts.Kind,
		TargetName:       opts.Name,
		TargetNamespace:  opts.Namespace,
		TargetApiVersion: scope.WireAPIVersion(opts.APIVersion),
		CurrentSpecHash:  opts.SpecHash,
	}
	if opts.Since != "" {
		params.Tier1Window = ogenclient.NewOptString(opts.Since)
	}

	resp, err := c.client.GetRemediationHistoryContext(ctx, params)
	err = ogenx.ToError(resp, err)
	if err != nil {
		return nil, fmt.Errorf("ds: get remediation history: %w", err)
	}

	result, ok := resp.(*ogenclient.RemediationHistoryContext)
	if !ok {
		return nil, fmt.Errorf("ds: unexpected response type %T", resp)
	}

	remediations := make([]HistoricalRemediation, 0, len(result.Tier1.Chain))
	for i := range result.Tier1.Chain {
		r := &result.Tier1.Chain[i]
		remediations = append(remediations, HistoricalRemediation{
			ID:        r.RemediationUID,
			Namespace: opts.Namespace,
			Phase:     r.Outcome.Value,
			CreatedAt: r.CompletedAt.Format(time.RFC3339),
			Workflow:  r.ActionType.Value,
		})
	}
	return remediations, nil
}

// GetEffectiveness queries the DS for workflow effectiveness scores.
func (c *OgenClient) GetEffectiveness(ctx context.Context, opts EffectivenessOpts) (*EffectivenessReport, error) {
	params := ogenclient.GetEffectivenessScoreParams{
		CorrelationID: opts.WorkflowID,
	}

	resp, err := c.client.GetEffectivenessScore(ctx, params)
	err = ogenx.ToError(resp, err)
	if err != nil {
		return nil, fmt.Errorf("ds: get effectiveness: %w", err)
	}

	result, ok := resp.(*ogenclient.EffectivenessScoreResponse)
	if !ok {
		return nil, fmt.Errorf("ds: unexpected response type %T", resp)
	}

	report := &EffectivenessReport{
		WorkflowID: opts.WorkflowID,
	}
	if result.Score.Set && !result.Score.Null {
		report.SuccessRate = result.Score.Value
	}
	return report, nil
}

// GetAuditTrail queries the DS for audit events matching the given options.
func (c *OgenClient) GetAuditTrail(ctx context.Context, opts AuditTrailOpts) ([]AuditEvent, error) {
	params := ogenclient.QueryAuditEventsParams{
		Limit: ogenclient.NewOptInt(200),
	}
	if opts.RRID != "" {
		params.CorrelationID = ogenclient.NewOptString(opts.RRID)
	}
	if opts.EventType != "" {
		params.EventType = ogenclient.NewOptString(opts.EventType)
	}

	resp, err := c.client.QueryAuditEvents(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("ds: query audit events: %w", err)
	}

	events := make([]AuditEvent, 0, len(resp.Data))
	for i := range resp.Data {
		e := &resp.Data[i]
		events = append(events, AuditEvent{
			Timestamp: e.EventTimestamp.Format(time.RFC3339),
			EventType: e.EventType,
			Actor:     e.ActorID.Value,
			Detail:    e.EventAction,
		})
	}
	return events, nil
}

// Compile-time interface check.
var _ Client = (*OgenClient)(nil)

// DefaultCorrelationAuditLimit is the page size sent to DS when the caller
// does not bound the query (#2749: bounded paging, honest completeness).
const DefaultCorrelationAuditLimit = 50

// QueryCorrelationAuditEvents returns one bounded, newest-first page of
// correlation-scoped audit events with pagination metadata. DS orders by
// event_timestamp DESC, event_id DESC (audit_events_builder.go), which this
// contract pins across pages. Fail-closed: an empty correlation ID is
// rejected before any request is issued (BR-AUDIT-005 -- an unfiltered
// query must never run).
func (c *OgenClient) QueryCorrelationAuditEvents(ctx context.Context, opts CorrelationAuditQuery) (CorrelationAuditPage, error) {
	if opts.CorrelationID == "" {
		return CorrelationAuditPage{}, fmt.Errorf("ds: correlation id is required for a correlation audit query")
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = DefaultCorrelationAuditLimit
	}
	if limit > 1000 {
		limit = 1000 // DS hard maximum (page size 1-1000)
	}
	offset := opts.Offset
	if offset < 0 {
		offset = 0
	}

	params := ogenclient.QueryAuditEventsParams{
		CorrelationID: ogenclient.NewOptString(opts.CorrelationID),
		Limit:         ogenclient.NewOptInt(limit),
		Offset:        ogenclient.NewOptInt(offset),
	}

	resp, err := c.client.QueryAuditEvents(ctx, params)
	err = ogenx.ToError(resp, err)
	if err != nil {
		return CorrelationAuditPage{}, fmt.Errorf("ds: query correlation audit events: %w", err)
	}

	page := CorrelationAuditPage{
		Events: make([]CorrelationAuditEvent, 0, len(resp.Data)),
		Limit:  limit,
		Offset: offset,
	}
	if resp.Pagination.Set {
		if resp.Pagination.Value.Total.Set {
			page.Total = resp.Pagination.Value.Total.Value
		}
		if resp.Pagination.Value.HasMore.Set {
			page.HasMore = resp.Pagination.Value.HasMore.Value
		}
	}
	for i := range resp.Data {
		page.Events = append(page.Events, projectCorrelationAuditEvent(&resp.Data[i]))
	}
	return page, nil
}

// attributionFields is the allowlist extracted from typed event_data payloads
// via a JSON round-trip. Only these keys leave the ds layer (AU-3 attribution,
// #2749 redaction): the raw payload is never surfaced.
type attributionFields struct {
	ActingUser       string `json:"acting_user"`
	CreatedBy        string `json:"created_by"`
	DelegatedUser    string `json:"delegated_user"`
	RrName           string `json:"rr_name"`
	IncidentID       string `json:"incident_id"`
	DecisionMessage  string `json:"decision_message"`
	OverrideRationale string `json:"override_rationale"`
	Reason           string `json:"reason"`
	PolicyHash       string `json:"policy_hash"`
	ResourceKind     string `json:"resource_kind"`
	ResourceName     string `json:"resource_name"`
}

// maxAttributionValueBytes bounds each extracted attribution value so a
// hostile or malformed payload cannot blow up the projection.
const maxAttributionValueBytes = 2048

func boundedAttributionValue(value string) string {
	if len(value) > maxAttributionValueBytes {
		return value[:maxAttributionValueBytes]
	}
	return value
}

// extractAttribution decodes the allowlisted attribution keys from one typed
// event_data payload. A decode failure yields empty attribution (the event is
// still projected; attribution is best-effort per-field, never fabricated).
func extractAttribution(data ogenclient.AuditEventEventData) AuditAttribution {
	raw, err := json.Marshal(data)
	if err != nil {
		return AuditAttribution{}
	}
	var fields attributionFields
	if err := json.Unmarshal(raw, &fields); err != nil {
		return AuditAttribution{}
	}

	attribution := AuditAttribution{
		Initiator: boundedAttributionValue(fields.CreatedBy),
		Reviewer:  boundedAttributionValue(fields.DelegatedUser),
	}
	switch {
	case fields.ActingUser != "":
		attribution.ActingUser = boundedAttributionValue(fields.ActingUser)
	case fields.CreatedBy != "":
		attribution.ActingUser = boundedAttributionValue(fields.CreatedBy)
	case fields.DelegatedUser != "":
		attribution.ActingUser = boundedAttributionValue(fields.DelegatedUser)
	}
	switch {
	case fields.DecisionMessage != "":
		attribution.Reason = boundedAttributionValue(fields.DecisionMessage)
	case fields.OverrideRationale != "":
		attribution.Reason = boundedAttributionValue(fields.OverrideRationale)
	case fields.Reason != "":
		attribution.Reason = boundedAttributionValue(fields.Reason)
	}
	attribution.Policy = boundedAttributionValue(fields.PolicyHash)
	attribution.ResourceKind = boundedAttributionValue(fields.ResourceKind)
	attribution.ResourceName = boundedAttributionValue(fields.ResourceName)
	// CaseRef: rr_name and incident_id both reference the remediation case
	// (DD-AUDIT-CORRELATION-002); incident_id wins as the explicit
	// remediation_id reference.
	attribution.CaseRef = boundedAttributionValue(fields.RrName)
	if fields.IncidentID != "" {
		attribution.CaseRef = boundedAttributionValue(fields.IncidentID)
	}
	return attribution
}

// projectCorrelationAuditEvent maps one DS wire event onto the typed,
// redacted projection source. event_data, actor_ip, error_message and chain
// hashes are deliberately dropped (AU-9/ASVS 7.x redaction).
func projectCorrelationAuditEvent(e *ogenclient.AuditEvent) CorrelationAuditEvent {
	projected := CorrelationAuditEvent{
		Version:       e.Version,
		Timestamp:     e.EventTimestamp.UTC(),
		EventType:     e.EventType,
		Category:      string(e.EventCategory),
		Action:        e.EventAction,
		Outcome:       string(e.EventOutcome),
		CorrelationID: e.CorrelationID,
		ResourceType:  optStringValue(e.ResourceType),
		ResourceID:    optStringValue(e.ResourceID),
		Namespace:     optNilStringValue(e.Namespace),
		ClusterID:     optNilStringValue(e.ClusterID),
		Severity:      optNilStringValue(e.Severity),
		Attribution:   extractAttribution(e.EventData),
	}
	if id, ok := e.EventID.Get(); ok {
		projected.EventID = id.String()
	}
	projected.ActorType = optStringValue(e.ActorType)
	projected.ActorID = optStringValue(e.ActorID)
	// Resource identity: the typed payload carries kind/name for signal-side
	// events; the wire resource_type/resource_id columns cover the rest.
	projected.ResourceKind = boundedAttributionValue(projected.Attribution.ResourceKind)
	if projected.ResourceKind == "" {
		projected.ResourceKind = projected.ResourceType
	}
	projected.ResourceName = boundedAttributionValue(projected.Attribution.ResourceName)
	if e.RetentionDays.Set && !e.RetentionDays.Null {
		days := e.RetentionDays.Value
		projected.RetentionDays = &days
	}
	if e.LegalHold.Set && !e.LegalHold.Null && e.LegalHold.Value {
		projected.LegalHold = true
	}
	return projected
}

func optStringValue(v ogenclient.OptString) string {
	if v.Set {
		return v.Value
	}
	return ""
}

func optNilStringValue(v ogenclient.OptNilString) string {
	if v.Set && !v.Null {
		return v.Value
	}
	return ""
}
