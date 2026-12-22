package ds

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-logr/logr"

	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	"github.com/jordigilh/kubernaut/pkg/ogenx"
	"github.com/jordigilh/kubernaut/pkg/shared/scope"
)

// OgenClient implements the Client interface using the ogen-generated DS client.
// It wraps the generated client with resilience transport (CB + retry + metrics)
// injected via the http.Client passed at construction time.
type OgenClient struct {
	client *ogenclient.Client
	logger logr.Logger
}

// OgenClientConfig holds configuration for the ogen DS client adapter.
type OgenClientConfig struct {
	BaseURL   string
	Transport http.RoundTripper
	Timeout   time.Duration
	// Logger receives bounded warning-level diagnostics (e.g. per-event
	// attribution decode failures). Defaults to discard.
	Logger logr.Logger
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
	logger := cfg.Logger
	if logger.GetSink() == nil {
		logger = logr.Discard()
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

	return &OgenClient{client: client, logger: logger.WithName("ds-ogen")}, nil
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

// GetCorrelationEffectiveness queries the DS for the per-correlation
// (per-remediation) effectiveness score (#2766). The namespace scopes the
// DS event query to the resolved remediation request's namespace: RR names
// are unique only within a namespace, so an unscoped query could aggregate
// a same-name request's events from another namespace. A DS 404 — no
// component events for the correlation — is an explicit absence (nil,
// nil), never an error: the Console renders the effectiveness dimension
// nullable.
func (c *OgenClient) GetCorrelationEffectiveness(ctx context.Context, correlationID, namespace string) (*CorrelationEffectiveness, error) {
	params := ogenclient.GetEffectivenessScoreParams{
		CorrelationID: correlationID,
	}
	if namespace != "" {
		params.Namespace = ogenclient.NewOptString(namespace)
	}

	resp, err := c.client.GetEffectivenessScore(ctx, params)
	err = ogenx.ToError(resp, err)
	if err != nil {
		// A DS 404 arrives as ogen's convenient-error wrapper (or the
		// typed-response conversion inside ToError) carrying the status
		// code — the explicit-absence signal, never a runtime failure
		// (#2766). Every other failure surfaces as an error so the read
		// can degrade honestly to partial.
		var httpErr *ogenx.HTTPError
		if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotFound {
			return nil, nil //nolint:nilnil // DS 404 is an explicit absence, never an error
		}
		return nil, fmt.Errorf("ds: get correlation effectiveness: %w", err)
	}

	result, ok := resp.(*ogenclient.EffectivenessScoreResponse)
	if !ok {
		return nil, fmt.Errorf("ds: unexpected response type %T", resp)
	}

	report := &CorrelationEffectiveness{
		AssessmentStatus: string(result.AssessmentStatus),
	}
	computedAt := result.ComputedAt
	report.ComputedAt = &computedAt
	if result.Score.Set && !result.Score.Null {
		score := result.Score.Value
		report.Score = &score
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
	if resp.Pagination.Set && resp.Pagination.Value.Total.Set && resp.Pagination.Value.HasMore.Set {
		// All pagination members must be present before Total/HasMore are
		// trustworthy: a partially populated block must not be classified
		// from (#2749 review loop 2, finding 5).
		page.PaginationKnown = true
		page.Total = resp.Pagination.Value.Total.Value
		page.HasMore = resp.Pagination.Value.HasMore.Value
	}
	attributionFailures := 0
	for i := range resp.Data {
		projected, attributionErr := projectCorrelationAuditEvent(&resp.Data[i])
		if attributionErr != nil {
			attributionFailures++
			// Fail-open safety (#2749 review finding 7): attribution and
			// followup (#2899) decode failures must be observable, never
			// silent -- the event is still projected with empty allowlists.
			// The message string is kept from #2749 so existing alerting
			// keeps matching; the joined error carries both causes.
			c.logger.Error(attributionErr, "audit event attribution extraction failed",
				"event_type", resp.Data[i].EventType)
		}
		page.Events = append(page.Events, projected)
	}
	if attributionFailures > 0 {
		c.logger.Info("audit event attribution extraction degraded for page",
			"failed_events", attributionFailures, "page_events", len(resp.Data))
	}
	return page, nil
}

// attributionFields is the allowlist extracted from typed event_data payloads
// via a JSON round-trip. Only these keys leave the ds layer (AU-3 attribution,
// #2749 redaction): the raw payload is never surfaced.
type attributionFields struct {
	ActingUser        string `json:"acting_user"`
	CreatedBy         string `json:"created_by"`
	DelegatedUser     string `json:"delegated_user"`
	RrName            string `json:"rr_name"`
	IncidentID        string `json:"incident_id"`
	DecisionMessage   string `json:"decision_message"`
	OverrideRationale string `json:"override_rationale"`
	Reason            string `json:"reason"`
	PolicyHash        string `json:"policy_hash"`
	ResourceKind      string `json:"resource_kind"`
	ResourceName      string `json:"resource_name"`
}

// maxAttributionValueBytes bounds each extracted attribution value so a
// hostile or malformed payload cannot blow up the projection.
const maxAttributionValueBytes = 2048

// boundedAttributionValue truncates on a UTF-8 rune boundary so the
// projection never carries invalid UTF-8 that JSON encoding would silently
// coerce to U+FFFD (#2749 review findings). The whole prefix is validated:
// trailing bytes are removed only while the prefix itself is invalid.
func boundedAttributionValue(value string) string {
	if len(value) <= maxAttributionValueBytes {
		return value
	}
	cut := value[:maxAttributionValueBytes]
	for len(cut) > 0 && !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut
}

// maxFollowupTextBytes bounds the projected follow-up question/answer text
// so a hostile or malformed persisted row cannot blow up a Console page
// (#2899). Questions are already bounded at capture (8 KiB fallback); the
// bound is generous defense-in-depth, not the primary control. The bound
// INCLUDES the truncation marker, so the returned value never exceeds it.
const maxFollowupTextBytes = 64 << 10

// followupTruncationMarker labels text cut at the projection bound so the
// Console never renders a truncated answer as complete.
const followupTruncationMarker = "…[truncated]"

// boundedFollowupText truncates on a UTF-8 rune boundary with an explicit
// marker (mirrors boundedAttributionValue's boundary discipline, but
// budgeting the marker inside the bound so the result cannot exceed it).
func boundedFollowupText(value string) string {
	if len(value) <= maxFollowupTextBytes {
		return value
	}
	cut := value[:maxFollowupTextBytes-len(followupTruncationMarker)]
	for len(cut) > 0 && !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut + followupTruncationMarker
}

// followupPayloadFields is the allowlist extracted from the typed
// apifrontend.followup.* event_data payloads (#2899). Only these keys leave
// the ds layer; the refusal/disposal reason rides AuditAttribution.Reason.
type followupPayloadFields struct {
	Question           string `json:"question"`
	Answer             string `json:"answer"`
	ContextAsOf        string `json:"context_as_of"`
	McpSessionID       string `json:"mcp_session_id"`
	TerminalPhase      string `json:"terminal_phase"`
	BoundPrincipal     string `json:"bound_principal"`
	RequestedRRID      string `json:"requested_rr_id"`
	RefusalCorrelation string `json:"refusal_correlation"`
	FollowupExchangeID string `json:"followup_exchange_id"`
}

// followupFamilyPrefix gates extraction: only the five
// apifrontend.followup.* discriminator types may populate FollowupDetail, so
// payload keys that collide with other families' payloads (e.g. an
// aiagent "question") never leak.
const followupFamilyPrefix = "apifrontend.followup."

// extractFollowupDetail decodes the follow-up allowlist from one typed
// payload. Non-followup events return the zero value without a round-trip.
// A decode failure is returned so the caller can make the degradation
// observable; the event is still projected (never fabricated).
func extractFollowupDetail(raw []byte, eventType string) (FollowupDetail, error) {
	if !strings.HasPrefix(eventType, followupFamilyPrefix) {
		return FollowupDetail{}, nil
	}
	var fields followupPayloadFields
	if err := json.Unmarshal(raw, &fields); err != nil {
		return FollowupDetail{}, fmt.Errorf("decode followup allowlist: %w", err)
	}
	return FollowupDetail{
		Question:           boundedFollowupText(fields.Question),
		Answer:             boundedFollowupText(fields.Answer),
		ContextAsOf:        boundedAttributionValue(fields.ContextAsOf),
		McpSessionID:       boundedAttributionValue(fields.McpSessionID),
		TerminalPhase:      boundedAttributionValue(fields.TerminalPhase),
		BoundPrincipal:     boundedAttributionValue(fields.BoundPrincipal),
		RequestedRRID:      boundedAttributionValue(fields.RequestedRRID),
		RefusalCorrelation: boundedAttributionValue(fields.RefusalCorrelation),
		FollowupExchangeID: boundedAttributionValue(fields.FollowupExchangeID),
	}, nil
}

// extractAttribution decodes the allowlisted attribution keys from one typed
// event_data payload. A decode failure is returned so the caller can make
// the degradation observable; the event is still projected with empty
// attribution (never fabricated).
func extractAttribution(raw []byte) (AuditAttribution, error) {
	var fields attributionFields
	if err := json.Unmarshal(raw, &fields); err != nil {
		return AuditAttribution{}, fmt.Errorf("decode attribution allowlist: %w", err)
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
	return attribution, nil
}

// projectCorrelationAuditEvent maps one DS wire event onto the typed,
// redacted projection source. event_data, actor_ip, error_message and chain
// hashes are deliberately dropped (AU-9/ASVS 7.x redaction) — only the
// attribution and follow-up allowlists survive (#2899).
func projectCorrelationAuditEvent(e *ogenclient.AuditEvent) (CorrelationAuditEvent, error) {
	// One round-trip feeds both allowlists. A payload that cannot
	// round-trip still projects its shared columns: extraction is skipped
	// (both allowlists stay empty, never fabricated) and the marshal
	// cause is returned verbatim for observability — feeding nil to the
	// extractors would only mask it with an "unexpected end of JSON
	// input" decode error (OCR #2899 round 1).
	var (
		raw            []byte
		attribution    AuditAttribution
		followup       FollowupDetail
		attributionErr error
		followupErr    error
	)
	raw, marshalErr := json.Marshal(e.EventData)
	if marshalErr == nil {
		attribution, attributionErr = extractAttribution(raw)
		followup, followupErr = extractFollowupDetail(raw, e.EventType)
	}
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
		Attribution:   attribution,
		Followup:      followup,
	}
	if id, ok := e.EventID.Get(); ok {
		projected.EventID = id.String()
	}
	projected.ActorType = optStringValue(e.ActorType)
	projected.ActorID = optStringValue(e.ActorID)
	// Resource identity: the typed payload carries kind/name for signal-side
	// events; the wire resource_type/resource_id columns cover the rest.
	projected.ResourceKind = boundedAttributionValue(attribution.ResourceKind)
	if projected.ResourceKind == "" {
		projected.ResourceKind = projected.ResourceType
	}
	projected.ResourceName = boundedAttributionValue(attribution.ResourceName)
	if projected.ResourceName == "" {
		projected.ResourceName = boundedAttributionValue(projected.ResourceID)
	}
	if e.RetentionDays.Set && !e.RetentionDays.Null {
		days := e.RetentionDays.Value
		projected.RetentionDays = &days
	}
	if e.LegalHold.Set && !e.LegalHold.Null && e.LegalHold.Value {
		projected.LegalHold = true
	}
	// Surface every decode failure: a simultaneous attribution AND followup
	// extraction failure must both be observable (errors.Join keeps every
	// non-nil cause, including a marshal failure; fail-open safety still
	// projects the shared columns).
	return projected, errors.Join(marshalErr, attributionErr, followupErr)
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
