package audit

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/uuid"

	sharedaudit "github.com/jordigilh/kubernaut/pkg/audit"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/audit"
)

const (
	eventTypePrefix               = "apifrontend."
	consoleResultStateUnavailable = "unavailable"
)

// EnumFallbackObserver receives containment-fallback observations drained
// by StoreAdapter.Emit after payload construction: each call means a
// producer value for a schema-required enum field was missing or not an
// allowed member and the lineage default was substituted (or the field
// skipped), keeping the AU-12 event persistable but semantically corrected —
// an emitter regression that must stay observable. metrics.Registry
// satisfies this structurally; a nil observer means log-only.
type EnumFallbackObserver interface {
	ObserveAuditEnumFallback(site, field string)
}

// StoreAdapterOption customizes a StoreAdapter at construction.
type StoreAdapterOption func(*StoreAdapter)

// WithEnumFallbackObserver wires the containment-fallback observer: the
// production wiring (cmd/apifrontend) passes the AF metrics.Registry, which
// satisfies EnumFallbackObserver structurally.
func WithEnumFallbackObserver(o EnumFallbackObserver) StoreAdapterOption {
	return func(a *StoreAdapter) { a.fallbackObserver = o }
}

// StoreAdapter bridges the AF-internal audit.Emitter interface to the shared
// pkg/audit.AuditStore, constructing per-event typed OpenAPI payloads.
type StoreAdapter struct {
	store            sharedaudit.AuditStore
	logger           logr.Logger
	fallbackObserver EnumFallbackObserver
}

// NewStoreAdapter creates a StoreAdapter wrapping the shared audit store.
func NewStoreAdapter(store sharedaudit.AuditStore, logger logr.Logger, opts ...StoreAdapterOption) *StoreAdapter {
	if logger.GetSink() == nil {
		logger = logr.Discard()
	}
	adapter := &StoreAdapter{store: store, logger: logger.WithName("audit-adapter")}
	for _, opt := range opts {
		opt(adapter)
	}
	return adapter
}

// Emit converts an AF Event to an AuditEventRequest with a typed payload
// and stores it via the shared AuditStore (non-blocking).
func (a *StoreAdapter) Emit(ctx context.Context, e *Event) {
	if e == nil {
		return
	}

	req := &ogenclient.AuditEventRequest{
		Version:        "1.0",
		EventType:      eventTypePrefix + string(e.Type),
		EventTimestamp: time.Now().UTC(),
		EventCategory:  ogenclient.AuditEventRequestEventCategoryApifrontend,
		EventAction:    eventAction(e.Type),
		EventOutcome:   eventOutcome(e),
		CorrelationID:  correlationID(e),
	}

	if e.UserID != "" {
		req.ActorType.SetTo("user")
		req.ActorID.SetTo(e.UserID)
	} else {
		req.ActorType.SetTo("service")
		req.ActorID.SetTo("apifrontend")
	}

	if e.SourceIP != "" {
		req.ActorIP.SetTo(e.SourceIP)
	}

	if e.ClusterID != "" {
		req.ClusterID.SetTo(e.ClusterID)
	}

	// Drain (and reset) whatever containment fallbacks the payload builders
	// record for this event, on every return path — the fallback must stay
	// observable even when the build or store call below fails.
	// req.CorrelationID is captured at defer time: the log line must join to
	// the persisted event's correlation id, never re-derive it (a second
	// correlationID(e) call would mint a fresh uuid for id-less events).
	defer a.observeContainmentFallbacks(e, req.CorrelationID)

	if !hasTypedPayload(e.Type) {
		a.logger.V(2).Info("skipping store for event without typed payload schema (logged only)",
			"event_type", req.EventType)
		return
	}
	var err error
	req.EventData, err = buildEventDataChecked(e)
	if err != nil {
		a.logger.Error(err, "failed to build typed audit payload", "event_type", req.EventType)
		return
	}

	if err := a.store.StoreAudit(ctx, req); err != nil {
		a.logger.Error(err, "failed to store audit event",
			"event_type", req.EventType,
			"correlation_id", req.CorrelationID)
	}
}

// Close delegates to the underlying AuditStore.
func (a *StoreAdapter) Close(_ context.Context) error {
	return a.store.Close()
}

func correlationID(e *Event) string {
	if e.CorrelationID != "" {
		return e.CorrelationID
	}
	if e.RequestID != "" {
		return e.RequestID
	}
	return uuid.New().String()
}

func detailStr(d map[string]string, key string) string {
	if d == nil {
		return ""
	}
	return d[key]
}

// detailInt returns the Detail value for key as int, defaulting to 0 — the
// numeric containment family (site detail_int): a malformed value is
// always a producer bug, and an absent key is a bug at the schema-required
// sites, so the default path records a containment-fallback observation on
// the event (log + af_audit_enum_fallback_total) instead of silently
// persisting a semantically different value (AU-3, SI-10). A negative value
// is the same corruption class: every detailInt field is a count, duration
// or threshold with no legitimate negative (a duration computed by
// subtraction can go negative on clock skew) — observed, 0 persisted. An
// out-of-range value (strconv.ErrRange) persists the 0 default too — never
// strconv's clamped value, which is equally fabricated. The optional
// sites (total_events, event_count, failure_threshold) guard key presence
// at the call site, so a legitimately absent optional count never records
// a fallback.
func detailInt(e *Event, key string) int {
	raw, present := e.Detail[key]
	if !present {
		recordContainmentFallback(e, containmentSiteDetailInt, key, "")
		return 0
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < 0 {
		recordContainmentFallback(e, containmentSiteDetailInt, key, raw)
		return 0
	}
	return v
}

// containmentFallback is one containment fallback taken while building an
// event's typed payload — enum (value not an allowed member) or numeric
// (value not a parseable number / required key absent): the producer value
// was missing or out of contract and the lineage default was substituted
// (or the field skipped) to keep the AU-12 event persistable — an emitter
// bug recorded as a semantically different value unless made observable
// (corruption detectability, AU-3, SI-10).
type containmentFallback struct {
	site  string
	field string
	raw   string
}

// Containment-site label values (the af_audit_enum_fallback_total "site"
// label): one per containment family in this file.
const (
	containmentSiteDetailEnum         = "detail_enum"
	containmentSiteDetailInt          = "detail_int"
	containmentSiteDegradedMarker     = "degraded_marker"
	containmentSiteAmbiguityReason    = "ambiguity_reason"
	containmentSiteConsoleResultState = "console_result_state"
)

// recordContainmentFallback appends a containment-fallback observation to
// the event. Deduplicated per (site, field, raw) within one event so the
// envelope classifier and the payload builder normalizing the same producer
// bug (e.g. tool_outcome) count once.
func recordContainmentFallback(e *Event, site, field, raw string) {
	for _, f := range e.containmentFallbacks {
		if f.site == site && f.field == field && f.raw == raw {
			return
		}
	}
	e.containmentFallbacks = append(e.containmentFallbacks, containmentFallback{site: site, field: field, raw: raw})
}

// observeContainmentFallbacks drains the per-event containment-fallback
// records: one log line (site, field, raw value, event type, correlation
// id) and one observer increment per fallback. Draining rather than just
// reading keeps a re-emitted *Event from double-counting; the correlation
// id is the caller's req value so the log joins to the persisted event
// instead of re-deriving (and re-generating) one.
func (a *StoreAdapter) observeContainmentFallbacks(e *Event, correlation string) {
	fallbacks := e.containmentFallbacks
	e.containmentFallbacks = nil
	for _, f := range fallbacks {
		a.logger.Info("audit containment fallback: producer value missing or out of contract, lineage default applied",
			"site", f.site,
			"field", f.field,
			"raw_value", f.raw,
			"event_type", eventTypePrefix+string(e.Type),
			"correlation_id", correlation)
		if a.fallbackObserver != nil {
			a.fallbackObserver.ObserveAuditEnumFallback(f.site, f.field)
		}
	}
}

// detailEnum returns the Detail value for key as enum type E when it is one
// of the generated enum's own allowed values, otherwise def (#2930: all
// consumers are schema-required fields, so a skipped field would drop the
// AU-12 event at persist-path validation exactly like the bare cast;
// validate-and-default per the ambiguityReasonValue DD-AF-012 precedent).
// The default path records a containment-fallback observation on the event
// so a producer bug stays observable (log + af_audit_enum_fallback_total)
// instead of silently persisting a semantically different value.
func detailEnum[E interface {
	AllValues() []E
	~string
}](e *Event, key string, def E) E {
	v := E(detailStr(e.Detail, key))
	for _, allowed := range def.AllValues() {
		if v == allowed {
			return v
		}
	}
	recordContainmentFallback(e, containmentSiteDetailEnum, key, string(v))
	return def
}

func detailStrSlice(d map[string]string, key string) []string {
	v := detailStr(d, key)
	if v == "" {
		return nil
	}
	return []string{v}
}

func errorDetails(e *Event) ogenclient.ErrorDetails {
	details := e.ErrorDetails
	if details == nil {
		message := detailStr(e.Detail, "error")
		if message == "" {
			message = "unknown audit failure"
		}
		details = sharedtypes.NewErrorDetails(
			"apifrontend", "ERR_INTERNAL_UNKNOWN", message, false,
		)
	}
	converted, ok := sharedtypes.ToOgenOptErrorDetails(details).Get()
	if !ok {
		return ogenclient.ErrorDetails{}
	}
	return converted
}

// registry/lookup-table pattern (DD-AUDIT-008): the typed-payload registry
// below and the builder registry (eventDataBuilders) are deliberately
// parallel maps over the same event-type set — two views of one registry,
// not duplicated logic.
//
//nolint:dupl // parallel registry maps over the same EventType set (DD-AUDIT-008)
var typedPayloadEvents = map[EventType]bool{
	EventAuthSuccess:                         true,
	EventAuthFailure:                         true,
	EventRateLimitDenied:                     true,
	EventCircuitBreakerTrip:                  true,
	EventJWTDelegation:                       true,
	EventSessionCreated:                      true,
	EventSessionPhaseChanged:                 true,
	EventSessionDeleted:                      true,
	EventSessionAutoCancelled:                true,
	EventSessionRetentionDeleted:             true,
	EventSessionCompleted:                    true,
	EventA2ATaskStarted:                      true,
	EventA2ATaskCompleted:                    true,
	EventA2ATaskFailed:                       true,
	EventMCPToolFailed:                       true,
	EventMCPSessionInit:                      true,
	EventConfigReloaded:                      true,
	EventConfigRejected:                      true,
	EventSeverityTriageCompleted:             true,
	EventSeverityTriageFailed:                true,
	EventSeverityTriageAmbiguous:             true,
	EventTriageStarted:                       true,
	EventTriageCompleted:                     true,
	EventRRCreated:                           true,
	EventRRDeduplicated:                      true,
	EventKADelegated:                         true,
	EventKAResultReceived:                    true,
	EventUserDecision:                        true,
	EventAuthAccessDenied:                    true,
	EventToolExecuted:                        true,
	EventWorkflowDiscovery:                   true,
	EventInteractiveSignalFailed:             true,
	EventConsolePolicyScopeRead:              true,
	EventConsoleManagedResourceListRead:      true,
	EventConsoleManagedResourceGetRead:       true,
	EventConsoleWorkflowListRead:             true,
	EventConsoleWorkflowGetRead:              true,
	EventConsolePolicyContextRead:            true,
	EventConsoleAuditLifecycleRead:           true,
	EventConsoleClusterListRead:              true,
	EventConsoleClusterGetRead:               true,
	EventConsoleRemediationCaseListRead:      true,
	EventConsoleRemediationCaseGetRead:       true,
	EventConsoleRemediationCaseWorkspaceRead: true,
	EventConsoleExecutionListRead:            true,
	EventConsoleExecutionGetRead:             true,
	EventConsoleExecutionVerificationRead:    true,
	EventConsoleExecutionHistoryListRead:     true,
	EventConsoleExecutionHistoryGetRead:      true,
	EventConsoleSessionTranscriptRead:        true,
	EventFollowupSessionStarted:              true,
	EventFollowupQueryReceived:               true,
	EventFollowupAnswerDelivered:             true,
	EventFollowupOutOfScopeRefused:           true,
	EventFollowupSessionDisposed:             true,
}

func hasTypedPayload(t EventType) bool {
	return typedPayloadEvents[t]
}

var failureEvents = map[EventType]bool{
	EventAuthFailure:             true,
	EventA2ATaskFailed:           true,
	EventMCPToolFailed:           true,
	EventSeverityTriageFailed:    true,
	EventConfigRejected:          true,
	EventAuthAccessDenied:        true,
	EventRateLimitDenied:         true,
	EventCircuitBreakerTrip:      true,
	EventSessionAutoCancelled:    true,
	EventSessionRetentionDeleted: true,
	EventInteractiveSignalFailed: true,
	// #2884: every follow-up refusal is a denial outcome (SAR denial,
	// principal mismatch, out-of-scope, gate rejection) — failure-filtered
	// audit queries must include them; started/delivered events stay
	// successes (CodeRabbit I2).
	EventFollowupOutOfScopeRefused: true,
}

func eventOutcome(e *Event) ogenclient.AuditEventRequestEventOutcome {
	// EventToolExecuted carries tool_outcome directly. EventKAResultReceived
	// honors it too (#2370 CodeRabbit F3): the browser-safe cancel route
	// emits ka.result_received with tool_outcome=failure on KA rejections
	// and downstream failures, and every pre-existing emitter sets
	// tool_outcome=success (or omits it) — so failures are now recorded as
	// failures while nothing else changes.
	if e.Type == EventToolExecuted || e.Type == EventKAResultReceived {
		toolOutcome := detailStr(e.Detail, "tool_outcome")
		if e.Type == EventToolExecuted {
			// #2930 (CodeRabbit PR #2944): classify from the same normalized
			// value the payload persists, so the envelope cannot claim
			// success over a payload normalized to failure.
			toolOutcome = string(detailEnum(e, "tool_outcome",
				ogenclient.ApifrontendToolExecutedPayloadToolOutcomeFailure))
		}
		switch toolOutcome {
		case string(ogenclient.ApifrontendToolExecutedPayloadToolOutcomeDenied),
			string(ogenclient.ApifrontendToolExecutedPayloadToolOutcomeFailure),
			string(ogenclient.ApifrontendToolExecutedPayloadToolOutcomeTimeout):
			return ogenclient.AuditEventRequestEventOutcomeFailure
		}
	}
	if failureEvents[e.Type] {
		return ogenclient.AuditEventRequestEventOutcomeFailure
	}
	if isConsoleReadFailure(e) {
		return ogenclient.AuditEventRequestEventOutcomeFailure
	}
	return ogenclient.AuditEventRequestEventOutcomeSuccess
}

const (
	// consoleReadSuccessState, consoleReadEmptyState and
	// consoleReadPartialState are the bounded Console result states that are
	// not read failures (partial = normal paging for the audit lifecycle
	// read).
	consoleReadSuccessState = "success"
	consoleReadEmptyState   = "empty"
	consoleReadPartialState = "partial"
)

// consoleReadFailedState is the shared honest-degradation predicate for the
// console read families that treat partial as a non-failure: paged
// audit-lifecycle reads, case reads, verification reads, and history
// reconstructions.
func consoleReadFailedState(state string) bool {
	return state != consoleReadSuccessState && state != consoleReadEmptyState && state != consoleReadPartialState
}

func isConsoleReadFailure(e *Event) bool {
	switch e.Type {
	case EventConsolePolicyScopeRead, EventConsoleManagedResourceListRead, EventConsoleManagedResourceGetRead,
		EventConsoleWorkflowListRead, EventConsoleWorkflowGetRead, EventConsolePolicyContextRead,
		EventConsoleClusterListRead, EventConsoleClusterGetRead,
		// #2903: the transcript read has no partial/stale semantics — only
		// success and empty are non-failure outcomes (truncated completeness
		// rides the payload, not the state).
		EventConsoleSessionTranscriptRead:
		// state is computed per arm (never for non-console events) so
		// consoleResultState's fallback observation only fires for events
		// whose contract carries a result_state.
		state := consoleResultState(e)
		return state != consoleReadSuccessState && state != consoleReadEmptyState
	case EventConsoleAuditLifecycleRead:
		// #2749 review finding 2: a partial page (has_more=true) is normal
		// paging behavior, not a failed read -- persisting it as failure
		// would corrupt the CC7.2 monitoring signal on every paged read.
		return consoleReadFailedState(consoleResultState(e))
	case EventConsoleRemediationCaseListRead, EventConsoleRemediationCaseGetRead, EventConsoleRemediationCaseWorkspaceRead:
		// #2757: a partial case read (degraded-optional DS attribution
		// enrichment) still served the primary K8s source -- the same
		// honest-degradation precedent as #2749's paged reads, not a
		// failed read.
		return consoleReadFailedState(consoleResultState(e))
	case EventConsoleExecutionListRead, EventConsoleExecutionGetRead, EventConsoleExecutionVerificationRead:
		// #2766: a partial verification read (degraded-optional DS
		// effectiveness enrichment) still served the primary K8s-recorded
		// states -- the same honest-degradation precedent as #2749/#2757,
		// not a failed read.
		return consoleReadFailedState(consoleResultState(e))
	case EventConsoleExecutionHistoryListRead, EventConsoleExecutionHistoryGetRead:
		// #2833 Milestone C: a partial reconstruction read (at least one
		// recordable dimension missing from the audit events, or a
		// degraded-optional DS effectiveness enrichment) still served the
		// reconstructed states -- the same honest-degradation precedent as
		// #2749/#2757/#2766, not a failed read.
		return consoleReadFailedState(consoleResultState(e))
	default:
		return false
	}
}

var actionMap = map[EventType]string{
	EventAuthSuccess:             "authenticated",
	EventAuthFailure:             "authentication_failed",
	EventRateLimitDenied:         "denied",
	EventSessionCreated:          "created",
	EventSessionDeleted:          "deleted",
	EventSessionPhaseChanged:     "phase_changed",
	EventSessionCompleted:        "completed",
	EventSessionAutoCancelled:    "auto_cancelled",
	EventSessionRetentionDeleted: "retention_deleted",
	EventA2ATaskStarted:          "started",
	EventA2ATaskCompleted:        "completed",
	EventA2ATaskFailed:           "failed",
	EventToolExecuted:            "executed",
	EventAuthAccessDenied:        "denied",
	EventMCPToolFailed:           "failed",
	EventMCPSessionInit:          "initialized",
	EventConfigReloaded:          "reloaded",
	EventConfigRejected:          "rejected",
	EventCircuitBreakerTrip:      "tripped",
	// EventImpersonation removed (ADR-022: impersonation deprecated)
	EventJWTDelegation:                       "delegated",
	EventSeverityTriageCompleted:             "completed",
	EventSeverityTriageFailed:                "failed",
	EventSeverityTriageAmbiguous:             "ambiguous",
	EventWorkflowDiscovery:                   "discovered",
	EventTriageStarted:                       "started",
	EventTriageCompleted:                     "completed",
	EventRRCreated:                           "created",
	EventRRDeduplicated:                      "deduplicated",
	EventKADelegated:                         "delegated",
	EventKAResultReceived:                    "received",
	EventUserDecision:                        "decided",
	EventAgentCardAccessed:                   "accessed",
	EventInvestigationTimeout:                "timed_out",
	EventInteractiveSignalFailed:             "failed",
	EventConsolePolicyScopeRead:              "read",
	EventConsoleManagedResourceListRead:      "read",
	EventConsoleManagedResourceGetRead:       "read",
	EventConsoleWorkflowListRead:             "read",
	EventConsoleWorkflowGetRead:              "read",
	EventConsolePolicyContextRead:            "read",
	EventConsoleAuditLifecycleRead:           "read",
	EventConsoleClusterListRead:              "read",
	EventConsoleClusterGetRead:               "read",
	EventConsoleRemediationCaseListRead:      "read",
	EventConsoleRemediationCaseGetRead:       "read",
	EventConsoleRemediationCaseWorkspaceRead: "read",
	EventConsoleExecutionListRead:            "read",
	EventConsoleExecutionGetRead:             "read",
	EventConsoleExecutionVerificationRead:    "read",
	EventConsoleExecutionHistoryListRead:     "read",
	EventConsoleExecutionHistoryGetRead:      "read",
	EventConsoleSessionTranscriptRead:        "read",
}

func eventAction(t EventType) string {
	if a, ok := actionMap[t]; ok {
		return a
	}
	return string(t)
}

// eventDataBuilder constructs a typed OpenAPI event-data payload for one
// EventType. See DD-AUDIT-008 (registry/lookup-table pattern) — this mirrors
// internal/kubernautagent/audit/ds_store.go's buildEventData, applying the
// same already-approved pattern to this package's own (distinct) dispatcher.
type eventDataBuilder func(e *Event) ogenclient.AuditEventRequestEventData

//nolint:dupl // parallel registry maps over the same EventType set (DD-AUDIT-008)
var eventDataBuilders = map[EventType]eventDataBuilder{
	EventAuthSuccess:                         buildAuthSuccessPayload,
	EventAuthFailure:                         buildAuthFailurePayload,
	EventRateLimitDenied:                     buildRateLimitDeniedPayload,
	EventCircuitBreakerTrip:                  buildCircuitBreakerTripPayload,
	EventJWTDelegation:                       buildJWTDelegationPayload,
	EventSessionCreated:                      buildSessionCreatedPayload,
	EventSessionPhaseChanged:                 buildSessionPhaseChangedPayload,
	EventSessionDeleted:                      buildSessionDeletedPayload,
	EventSessionAutoCancelled:                buildSessionAutoCancelledPayload,
	EventSessionRetentionDeleted:             buildSessionRetentionDeletedPayload,
	EventSessionCompleted:                    buildSessionCompletedPayload,
	EventA2ATaskStarted:                      buildA2ATaskStartedPayload,
	EventA2ATaskCompleted:                    buildA2ATaskCompletedPayload,
	EventA2ATaskFailed:                       buildA2ATaskFailedPayload,
	EventMCPToolFailed:                       buildMCPToolFailedPayload,
	EventMCPSessionInit:                      buildMCPSessionInitPayload,
	EventConfigReloaded:                      buildConfigReloadedPayload,
	EventConfigRejected:                      buildConfigRejectedPayload,
	EventSeverityTriageCompleted:             buildSeverityTriageCompletedPayload,
	EventSeverityTriageFailed:                buildSeverityTriageFailedPayload,
	EventSeverityTriageAmbiguous:             buildSeverityTriageAmbiguousPayload,
	EventTriageStarted:                       buildTriageStartedPayload,
	EventTriageCompleted:                     buildTriageCompletedPayload,
	EventRRCreated:                           buildRRCreatedPayload,
	EventRRDeduplicated:                      buildRRDeduplicatedPayload,
	EventKADelegated:                         buildKADelegatedPayload,
	EventKAResultReceived:                    buildKAResultReceivedPayload,
	EventUserDecision:                        buildUserDecisionPayload,
	EventAuthAccessDenied:                    buildAuthAccessDeniedPayload,
	EventToolExecuted:                        buildToolExecutedPayload,
	EventWorkflowDiscovery:                   buildWorkflowDiscoveryPayload,
	EventInteractiveSignalFailed:             buildInteractiveSignalFailedPayload,
	EventConsolePolicyScopeRead:              buildConsolePolicyScopeReadPayload,
	EventConsoleManagedResourceListRead:      buildConsoleManagedResourceListReadPayload,
	EventConsoleManagedResourceGetRead:       buildConsoleManagedResourceGetReadPayload,
	EventConsoleWorkflowListRead:             buildConsoleWorkflowListReadPayload,
	EventConsoleWorkflowGetRead:              buildConsoleWorkflowGetReadPayload,
	EventConsolePolicyContextRead:            buildConsolePolicyContextReadPayload,
	EventConsoleAuditLifecycleRead:           buildConsoleAuditLifecycleReadPayload,
	EventConsoleClusterListRead:              buildConsoleClusterListReadPayload,
	EventConsoleClusterGetRead:               buildConsoleClusterGetReadPayload,
	EventConsoleRemediationCaseListRead:      buildConsoleRemediationCaseListReadPayload,
	EventConsoleRemediationCaseGetRead:       buildConsoleRemediationCaseGetReadPayload,
	EventConsoleRemediationCaseWorkspaceRead: buildConsoleRemediationCaseWorkspaceReadPayload,
	EventConsoleExecutionListRead:            buildConsoleExecutionListReadPayload,
	EventConsoleExecutionGetRead:             buildConsoleExecutionGetReadPayload,
	EventConsoleExecutionVerificationRead:    buildConsoleExecutionVerificationReadPayload,
	EventConsoleExecutionHistoryListRead:     buildConsoleExecutionHistoryListReadPayload,
	EventConsoleExecutionHistoryGetRead:      buildConsoleExecutionHistoryGetReadPayload,
	EventConsoleSessionTranscriptRead:        buildConsoleSessionTranscriptReadPayload,
	EventFollowupSessionStarted:              buildFollowupSessionStartedPayload,
	EventFollowupQueryReceived:               buildFollowupQueryReceivedPayload,
	EventFollowupAnswerDelivered:             buildFollowupAnswerDeliveredPayload,
	EventFollowupOutOfScopeRefused:           buildFollowupOutOfScopeRefusedPayload,
	EventFollowupSessionDisposed:             buildFollowupSessionDisposedPayload,
}

func buildEventDataChecked(e *Event) (ogenclient.AuditEventRequestEventData, error) {
	if e.Type == EventToolExecuted {
		return buildToolExecutedPayloadChecked(e)
	}
	builder, ok := eventDataBuilders[e.Type]
	if !ok {
		return ogenclient.AuditEventRequestEventData{}, nil
	}
	return builder(e), nil
}

func buildAuthSuccessPayload(e *Event) ogenclient.AuditEventRequestEventData {
	d := e.Detail
	return ogenclient.NewApifrontendAuthSuccessPayloadAuditEventRequestEventData(ogenclient.ApifrontendAuthSuccessPayload{
		EventType:  ogenclient.ApifrontendAuthSuccessPayloadEventTypeApifrontendAuthSuccess,
		AuthMethod: detailEnum(e, "auth_method", ogenclient.ApifrontendAuthSuccessPayloadAuthMethodJwt),
		Issuer:     ogenclient.NewOptString(detailStr(d, "issuer")),
		Groups:     detailStrSlice(d, "groups"),
	})
}

func buildAuthFailurePayload(e *Event) ogenclient.AuditEventRequestEventData {
	d := e.Detail
	return ogenclient.NewApifrontendAuthFailurePayloadAuditEventRequestEventData(ogenclient.ApifrontendAuthFailurePayload{
		EventType:     ogenclient.ApifrontendAuthFailurePayloadEventTypeApifrontendAuthFailure,
		AuthMethod:    detailEnum(e, "auth_method", ogenclient.ApifrontendAuthFailurePayloadAuthMethodJwt),
		FailureReason: detailStr(d, "failure_reason"),
	})
}

func buildRateLimitDeniedPayload(e *Event) ogenclient.AuditEventRequestEventData {
	d := e.Detail
	return ogenclient.NewApifrontendRatelimitDeniedPayloadAuditEventRequestEventData(ogenclient.ApifrontendRatelimitDeniedPayload{
		EventType:  ogenclient.ApifrontendRatelimitDeniedPayloadEventTypeApifrontendRatelimitDenied,
		LimitType:  detailStr(d, "limit_type"),
		LimitValue: ogenclient.NewOptString(detailStr(d, "limit_value")),
	})
}

func buildCircuitBreakerTripPayload(e *Event) ogenclient.AuditEventRequestEventData {
	d := e.Detail
	payload := ogenclient.ApifrontendCircuitbreakerTripPayload{
		EventType:    ogenclient.ApifrontendCircuitbreakerTripPayloadEventTypeApifrontendCircuitbreakerTrip,
		CircuitName:  detailStr(d, "circuit_name"),
		FailureCount: detailInt(e, "failure_count"),
	}
	// failure_threshold is optional: present only when the emitter reports
	// its configured threshold so the trip's count and the config read side
	// by side (a recovery transition carries count 0 + the threshold).
	if _, ok := d["failure_threshold"]; ok {
		payload.Threshold = ogenclient.NewOptInt(detailInt(e, "failure_threshold"))
	}
	return ogenclient.NewApifrontendCircuitbreakerTripPayloadAuditEventRequestEventData(payload)
}

func buildJWTDelegationPayload(e *Event) ogenclient.AuditEventRequestEventData {
	d := e.Detail
	return ogenclient.NewApifrontendJWTDelegationPayloadAuditEventRequestEventData(ogenclient.ApifrontendJWTDelegationPayload{
		EventType:     ogenclient.ApifrontendJWTDelegationPayloadEventTypeApifrontendJwtDelegation,
		TargetService: detailStr(d, "target_service"),
	})
}

func buildSessionCreatedPayload(e *Event) ogenclient.AuditEventRequestEventData {
	d := e.Detail
	return ogenclient.NewApifrontendSessionCreatedPayloadAuditEventRequestEventData(ogenclient.ApifrontendSessionCreatedPayload{
		EventType:    ogenclient.ApifrontendSessionCreatedPayloadEventTypeApifrontendSessionCreated,
		SessionID:    detailStr(d, "session_id"),
		A2aTaskID:    detailStr(d, "a2a_task_id"),
		JoinMode:     detailEnum(e, "join_mode", ogenclient.ApifrontendSessionCreatedPayloadJoinModeStart),
		UserIdentity: detailStr(d, "user_identity"),
		RrRef:        ogenclient.NewOptString(detailStr(d, "rr_ref")),
	})
}

func buildSessionPhaseChangedPayload(e *Event) ogenclient.AuditEventRequestEventData {
	d := e.Detail
	p := ogenclient.ApifrontendSessionPhaseChangedPayload{
		EventType: ogenclient.ApifrontendSessionPhaseChangedPayloadEventTypeApifrontendSessionPhaseChanged,
		SessionID: detailStr(d, "session_id"),
		FromPhase: detailStr(d, "from_phase"),
		ToPhase:   detailStr(d, "to_phase"),
	}
	// Issue #2918: persist the statemachine recovery's degraded marker
	// ("unresolved" = transient-verification path, "true" =
	// committed-but-degraded) so the stored AU-12 trail distinguishes
	// confirmed, degraded-confirmed, and unresolved transitions. The
	// emission lands via PR #2908 (not yet merged at this branch's base);
	// this builder is the persistence contract that emission writes into.
	// Absent key leaves the field unset — never an empty string.
	// Containment follows the ambiguityReasonValue precedent (DD-AF-012):
	// the marker has no safe default semantic, so an out-of-contract value
	// (including "") is skipped and the AU-12 event for the transition stays
	// persistable. The skip is recorded so a producer bug does not
	// silently drop the degraded attribution from the stored trail.
	if v, ok := d["degraded"]; ok {
		switch ogenclient.ApifrontendSessionPhaseChangedPayloadDegraded(v) {
		case ogenclient.ApifrontendSessionPhaseChangedPayloadDegradedUnresolved,
			ogenclient.ApifrontendSessionPhaseChangedPayloadDegradedTrue:
			p.Degraded = ogenclient.NewOptApifrontendSessionPhaseChangedPayloadDegraded(
				ogenclient.ApifrontendSessionPhaseChangedPayloadDegraded(v))
		default:
			recordContainmentFallback(e, containmentSiteDegradedMarker, "degraded", v)
		}
	}
	return ogenclient.NewApifrontendSessionPhaseChangedPayloadAuditEventRequestEventData(p)
}

func buildSessionDeletedPayload(e *Event) ogenclient.AuditEventRequestEventData {
	d := e.Detail
	return ogenclient.NewApifrontendSessionDeletedPayloadAuditEventRequestEventData(ogenclient.ApifrontendSessionDeletedPayload{
		EventType: ogenclient.ApifrontendSessionDeletedPayloadEventTypeApifrontendSessionDeleted,
		SessionID: detailStr(d, "session_id"),
		Reason:    ogenclient.NewOptString(detailStr(d, "reason")),
	})
}

func buildSessionAutoCancelledPayload(e *Event) ogenclient.AuditEventRequestEventData {
	d := e.Detail
	return ogenclient.NewApifrontendSessionAutoCancelledPayloadAuditEventRequestEventData(ogenclient.ApifrontendSessionAutoCancelledPayload{
		EventType: ogenclient.ApifrontendSessionAutoCancelledPayloadEventTypeApifrontendSessionAutoCancelled,
		SessionID: detailStr(d, "session_id"),
	})
}

func buildSessionRetentionDeletedPayload(e *Event) ogenclient.AuditEventRequestEventData {
	d := e.Detail
	return ogenclient.NewApifrontendSessionRetentionDeletedPayloadAuditEventRequestEventData(ogenclient.ApifrontendSessionRetentionDeletedPayload{
		EventType: ogenclient.ApifrontendSessionRetentionDeletedPayloadEventTypeApifrontendSessionRetentionDeleted,
		SessionID: detailStr(d, "session_id"),
	})
}

func buildSessionCompletedPayload(e *Event) ogenclient.AuditEventRequestEventData {
	d := e.Detail
	return ogenclient.NewApifrontendSessionCompletedPayloadAuditEventRequestEventData(ogenclient.ApifrontendSessionCompletedPayload{
		EventType:       ogenclient.ApifrontendSessionCompletedPayloadEventTypeApifrontendSessionCompleted,
		SessionID:       detailStr(d, "session_id"),
		TerminalPhase:   detailEnum(e, "terminal_phase", ogenclient.ApifrontendSessionCompletedPayloadTerminalPhaseFailed),
		TotalDurationMs: detailInt(e, "total_duration_ms"),
	})
}

func buildA2ATaskStartedPayload(e *Event) ogenclient.AuditEventRequestEventData {
	d := e.Detail
	return ogenclient.NewApifrontendA2ATaskStartedPayloadAuditEventRequestEventData(ogenclient.ApifrontendA2ATaskStartedPayload{
		EventType: ogenclient.ApifrontendA2ATaskStartedPayloadEventTypeApifrontendA2aTaskStarted,
		SessionID: detailStr(d, "session_id"),
		TaskID:    detailStr(d, "task_id"),
	})
}

func buildA2ATaskCompletedPayload(e *Event) ogenclient.AuditEventRequestEventData {
	d := e.Detail
	payload := ogenclient.ApifrontendA2ATaskCompletedPayload{
		EventType: ogenclient.ApifrontendA2ATaskCompletedPayloadEventTypeApifrontendA2aTaskCompleted,
		SessionID: detailStr(d, "session_id"),
		TaskID:    detailStr(d, "task_id"),
	}
	if v := detailStr(d, "rr_name"); v != "" {
		payload.RrName = ogenclient.NewOptString(v)
	}
	if v := detailStr(d, "rr_namespace"); v != "" {
		payload.RrNamespace = ogenclient.NewOptString(v)
	}
	return ogenclient.NewApifrontendA2ATaskCompletedPayloadAuditEventRequestEventData(payload)
}

func buildA2ATaskFailedPayload(e *Event) ogenclient.AuditEventRequestEventData {
	d := e.Detail
	payload := ogenclient.ApifrontendA2ATaskFailedPayload{
		EventType:    ogenclient.ApifrontendA2ATaskFailedPayloadEventTypeApifrontendA2aTaskFailed,
		SessionID:    detailStr(d, "session_id"),
		TaskID:       detailStr(d, "task_id"),
		Error:        detailStr(d, "error"),
		ErrorDetails: errorDetails(e),
	}
	if v := detailStr(d, "rr_name"); v != "" {
		payload.RrName = ogenclient.NewOptString(v)
	}
	if v := detailStr(d, "rr_namespace"); v != "" {
		payload.RrNamespace = ogenclient.NewOptString(v)
	}
	return ogenclient.NewApifrontendA2ATaskFailedPayloadAuditEventRequestEventData(payload)
}

func buildMCPToolFailedPayload(e *Event) ogenclient.AuditEventRequestEventData {
	d := e.Detail
	return ogenclient.NewApifrontendMCPToolFailedPayloadAuditEventRequestEventData(ogenclient.ApifrontendMCPToolFailedPayload{
		EventType: ogenclient.ApifrontendMCPToolFailedPayloadEventTypeApifrontendMcpToolFailed,
		ToolName:  detailStr(d, "tool_name"),
		Error:     detailStr(d, "error"),
		SessionID: ogenclient.NewOptString(detailStr(d, "session_id")),
	})
}

func buildMCPSessionInitPayload(e *Event) ogenclient.AuditEventRequestEventData {
	d := e.Detail
	return ogenclient.NewApifrontendMCPSessionInitPayloadAuditEventRequestEventData(ogenclient.ApifrontendMCPSessionInitPayload{
		EventType:       ogenclient.ApifrontendMCPSessionInitPayloadEventTypeApifrontendMcpSessionInit,
		McpSessionID:    detailStr(d, "mcp_session_id"),
		ProtocolVersion: ogenclient.NewOptString(detailStr(d, "protocol_version")),
	})
}

// #2884 (BR-INTERACTIVE-012): the five follow-up lifecycle/Q&A payloads.
// Every text field arrives already sanitized at the emitter (the #2839
// lesson applied at the capture path); the builders only project it.

func buildFollowupSessionStartedPayload(e *Event) ogenclient.AuditEventRequestEventData {
	d := e.Detail
	return ogenclient.NewApifrontendFollowupSessionStartedPayloadAuditEventRequestEventData(ogenclient.ApifrontendFollowupSessionStartedPayload{
		EventType:     ogenclient.ApifrontendFollowupSessionStartedPayloadEventTypeApifrontendFollowupSessionStarted,
		RrID:          detailStr(d, "rr_id"),
		McpSessionID:  detailStr(d, "mcp_session_id"),
		TerminalPhase: ogenclient.NewOptString(detailStr(d, "terminal_phase")),
	})
}

func buildFollowupQueryReceivedPayload(e *Event) ogenclient.AuditEventRequestEventData {
	d := e.Detail
	return ogenclient.NewApifrontendFollowupQueryReceivedPayloadAuditEventRequestEventData(ogenclient.ApifrontendFollowupQueryReceivedPayload{
		EventType:    ogenclient.ApifrontendFollowupQueryReceivedPayloadEventTypeApifrontendFollowupQueryReceived,
		RrID:         detailStr(d, "rr_id"),
		Question:     detailStr(d, "question"),
		McpSessionID: ogenclient.NewOptString(detailStr(d, "mcp_session_id")),
		// #2899 amendment (kubernaut-console#407 round-13): per-exchange
		// correlation id generated at question-acceptance time; copied
		// verbatim onto the outcome event. Always set (family wire
		// shape) — empty means legacy/pre-acceptance rows, never
		// corruption.
		FollowupExchangeID: ogenclient.NewOptString(detailStr(d, "followup_exchange_id")),
	})
}

func buildFollowupAnswerDeliveredPayload(e *Event) ogenclient.AuditEventRequestEventData {
	d := e.Detail
	return ogenclient.NewApifrontendFollowupAnswerDeliveredPayloadAuditEventRequestEventData(ogenclient.ApifrontendFollowupAnswerDeliveredPayload{
		EventType:    ogenclient.ApifrontendFollowupAnswerDeliveredPayloadEventTypeApifrontendFollowupAnswerDelivered,
		RrID:         detailStr(d, "rr_id"),
		Question:     ogenclient.NewOptString(detailStr(d, "question")),
		Answer:       detailStr(d, "answer"),
		ContextAsOf:  detailStr(d, "context_as_of"),
		McpSessionID: ogenclient.NewOptString(detailStr(d, "mcp_session_id")),
		// #2899 amendment: copied verbatim from the paired query_received.
		FollowupExchangeID: ogenclient.NewOptString(detailStr(d, "followup_exchange_id")),
	})
}

func buildFollowupOutOfScopeRefusedPayload(e *Event) ogenclient.AuditEventRequestEventData {
	d := e.Detail
	return ogenclient.NewApifrontendFollowupOutOfScopeRefusedPayloadAuditEventRequestEventData(ogenclient.ApifrontendFollowupOutOfScopeRefusedPayload{
		EventType:      ogenclient.ApifrontendFollowupOutOfScopeRefusedPayloadEventTypeApifrontendFollowupOutOfScopeRefused,
		RrID:           detailStr(d, "rr_id"),
		Reason:         detailStr(d, "reason"),
		Question:       ogenclient.NewOptString(detailStr(d, "question")),
		McpSessionID:   ogenclient.NewOptString(detailStr(d, "mcp_session_id")),
		BoundPrincipal: ogenclient.NewOptString(detailStr(d, "bound_principal")),
		// Round-4 AB2: the as-of-terminal timestamp survives on
		// post-assembly refusals (unset on pre-assembly ones).
		ContextAsOf: ogenclient.NewOptString(detailStr(d, "context_as_of")),
		// Round-4 AB1: the requested target and the request-scoped
		// correlation make gate/mismatch denials self-describing and
		// queryable.
		RequestedRrID:      ogenclient.NewOptString(detailStr(d, "requested_rr_id")),
		RefusalCorrelation: ogenclient.NewOptString(detailStr(d, "refusal_correlation")),
		// #2899 amendment: present only when the refusal is the outcome
		// of an accepted exchange; pre-acceptance refusals serialize the
		// legacy empty shape.
		FollowupExchangeID: ogenclient.NewOptString(detailStr(d, "followup_exchange_id")),
	})
}

func buildFollowupSessionDisposedPayload(e *Event) ogenclient.AuditEventRequestEventData {
	d := e.Detail
	return ogenclient.NewApifrontendFollowupSessionDisposedPayloadAuditEventRequestEventData(ogenclient.ApifrontendFollowupSessionDisposedPayload{
		EventType:    ogenclient.ApifrontendFollowupSessionDisposedPayloadEventTypeApifrontendFollowupSessionDisposed,
		RrID:         detailStr(d, "rr_id"),
		McpSessionID: detailStr(d, "mcp_session_id"),
		Reason:       detailStr(d, "reason"),
	})
}

func buildConfigReloadedPayload(e *Event) ogenclient.AuditEventRequestEventData {
	d := e.Detail
	return ogenclient.NewApifrontendConfigReloadedPayloadAuditEventRequestEventData(ogenclient.ApifrontendConfigReloadedPayload{
		EventType:     ogenclient.ApifrontendConfigReloadedPayloadEventTypeApifrontendConfigReloaded,
		ConfigVersion: detailStr(d, "config_version"),
		// changed_keys identifies which hot-reloadable component was
		// reloaded (e.g. "ca_cert", GAP-11 Issue #2285) in addition to the
		// #1450 policy-config watcher's own reloads.
		ChangedKeys: detailStrSlice(d, "changed_keys"),
	})
}

func buildConfigRejectedPayload(e *Event) ogenclient.AuditEventRequestEventData {
	d := e.Detail
	return ogenclient.NewApifrontendConfigRejectedPayloadAuditEventRequestEventData(ogenclient.ApifrontendConfigRejectedPayload{
		EventType:       ogenclient.ApifrontendConfigRejectedPayloadEventTypeApifrontendConfigRejected,
		RejectionReason: detailStr(d, "rejection_reason"),
	})
}

func buildInteractiveSignalFailedPayload(e *Event) ogenclient.AuditEventRequestEventData {
	d := e.Detail
	return ogenclient.NewApifrontendInteractiveSignalFailedPayloadAuditEventRequestEventData(ogenclient.ApifrontendInteractiveSignalFailedPayload{
		EventType: ogenclient.ApifrontendInteractiveSignalFailedPayloadEventTypeApifrontendInteractiveSignalFailed,
		RrID:      detailStr(d, "rr_id"),
		Error:     detailStr(d, "error"),
	})
}

func buildConsoleWorkflowListReadPayload(e *Event) ogenclient.AuditEventRequestEventData {
	return ogenclient.NewApifrontendConsoleWorkflowListReadPayloadAuditEventRequestEventData(
		ogenclient.ApifrontendConsoleWorkflowListReadPayload{
			EventType:         ogenclient.ApifrontendConsoleWorkflowListReadPayloadEventTypeApifrontendConsoleWorkflowListRead,
			ClusterID:         optionalConsoleClusterID(e),
			ResultState:       ogenclient.ApifrontendConsoleWorkflowListReadPayloadResultState(consoleResultState(e)),
			FilterFingerprint: optionalOpaqueFingerprint(detailStr(e.Detail, "filter_fingerprint")),
			RequestID:         ogenclient.NewOptString(e.RequestID),
		},
	)
}

func buildConsoleWorkflowGetReadPayload(e *Event) ogenclient.AuditEventRequestEventData {
	return ogenclient.NewApifrontendConsoleWorkflowGetReadPayloadAuditEventRequestEventData(
		ogenclient.ApifrontendConsoleWorkflowGetReadPayload{
			EventType:           ogenclient.ApifrontendConsoleWorkflowGetReadPayloadEventTypeApifrontendConsoleWorkflowGetRead,
			ClusterID:           optionalConsoleClusterID(e),
			ResultState:         ogenclient.ApifrontendConsoleWorkflowGetReadPayloadResultState(consoleResultState(e)),
			ResourceFingerprint: opaqueFingerprint(detailStr(e.Detail, "resource_fingerprint")),
			RequestID:           ogenclient.NewOptString(e.RequestID),
		},
	)
}

func buildConsolePolicyContextReadPayload(e *Event) ogenclient.AuditEventRequestEventData {
	return ogenclient.NewApifrontendConsolePolicyContextReadPayloadAuditEventRequestEventData(
		ogenclient.ApifrontendConsolePolicyContextReadPayload{
			EventType:   ogenclient.ApifrontendConsolePolicyContextReadPayloadEventTypeApifrontendConsolePolicyContextRead,
			ClusterID:   optionalConsoleClusterID(e),
			ResultState: ogenclient.ApifrontendConsolePolicyContextReadPayloadResultState(consoleResultState(e)),
			RequestID:   ogenclient.NewOptString(e.RequestID),
		},
	)
}

func buildConsolePolicyScopeReadPayload(e *Event) ogenclient.AuditEventRequestEventData {
	return ogenclient.NewApifrontendConsolePolicyScopeReadPayloadAuditEventRequestEventData(
		ogenclient.ApifrontendConsolePolicyScopeReadPayload{
			EventType:         ogenclient.ApifrontendConsolePolicyScopeReadPayloadEventTypeApifrontendConsolePolicyScopeRead,
			ClusterID:         optionalConsoleClusterID(e),
			ResultState:       ogenclient.ApifrontendConsolePolicyScopeReadPayloadResultState(consoleResultState(e)),
			FilterFingerprint: optionalOpaqueFingerprint(detailStr(e.Detail, "filter_fingerprint")),
			RequestID:         ogenclient.NewOptString(e.RequestID),
		},
	)
}

func buildConsoleManagedResourceListReadPayload(e *Event) ogenclient.AuditEventRequestEventData {
	return ogenclient.NewApifrontendConsoleManagedResourceListReadPayloadAuditEventRequestEventData(
		ogenclient.ApifrontendConsoleManagedResourceListReadPayload{
			EventType:         ogenclient.ApifrontendConsoleManagedResourceListReadPayloadEventTypeApifrontendConsoleManagedResourceListRead,
			ClusterID:         optionalConsoleClusterID(e),
			ResultState:       ogenclient.ApifrontendConsoleManagedResourceListReadPayloadResultState(consoleResultState(e)),
			FilterFingerprint: optionalOpaqueFingerprint(detailStr(e.Detail, "filter_fingerprint")),
			RequestID:         ogenclient.NewOptString(e.RequestID),
		},
	)
}

func buildConsoleManagedResourceGetReadPayload(e *Event) ogenclient.AuditEventRequestEventData {
	return ogenclient.NewApifrontendConsoleManagedResourceGetReadPayloadAuditEventRequestEventData(
		ogenclient.ApifrontendConsoleManagedResourceGetReadPayload{
			EventType:           ogenclient.ApifrontendConsoleManagedResourceGetReadPayloadEventTypeApifrontendConsoleManagedResourceGetRead,
			ClusterID:           optionalConsoleClusterID(e),
			ResultState:         ogenclient.ApifrontendConsoleManagedResourceGetReadPayloadResultState(consoleResultState(e)),
			ResourceFingerprint: opaqueFingerprint(detailStr(e.Detail, "resource_fingerprint")),
			RequestID:           ogenclient.NewOptString(e.RequestID),
		},
	)
}

// buildConsoleAuditLifecycleReadPayload renders the #2749 console audit
// lifecycle read result. The queried correlation ID is fingerprinted, never
// echoed raw (CC7.2 read-event parity with the policyread payloads).
func buildConsoleAuditLifecycleReadPayload(e *Event) ogenclient.AuditEventRequestEventData {
	payload := ogenclient.ApifrontendConsoleAuditLifecycleReadPayload{
		EventType:   ogenclient.ApifrontendConsoleAuditLifecycleReadPayloadEventTypeApifrontendConsoleAuditLifecycleRead,
		ResultState: ogenclient.ApifrontendConsoleAuditLifecycleReadPayloadResultState(consoleResultState(e)),
		Truncated:   ogenclient.NewOptBool(detailStr(e.Detail, "truncated") == "true"),
		RequestID:   ogenclient.NewOptString(e.RequestID),
	}
	// total_events is optional in the payload schema, so only a present-but
	// malformed value records a containment fallback (detailInt observes
	// absent keys for required sites only). A present-but-zero count stays
	// unset — deliberately unlike the sibling event_count in
	// buildConsoleSessionTranscriptReadPayload, whose explicit zero is a
	// recorded fact: this slice's invariant is persisted values unchanged
	// for in-range values, and the total > 0 zero-drop is the pre-slice
	// behavior. Whether a zero-count lifecycle read should also persist as
	// a recorded fact is a producer-schema decision for the lifecycle-read
	// owner, not this observability slice.
	if _, ok := e.Detail["total_events"]; ok {
		if total := detailInt(e, "total_events"); total > 0 {
			payload.TotalEvents = ogenclient.NewOptInt64(int64(total))
		}
	}
	if fingerprint := detailStr(e.Detail, "correlation_fingerprint"); fingerprint != "" {
		payload.CorrelationFingerprint = ogenclient.NewOptString(opaqueFingerprint(fingerprint))
	}
	return ogenclient.NewApifrontendConsoleAuditLifecycleReadPayloadAuditEventRequestEventData(payload)
}

func buildConsoleSessionTranscriptReadPayload(e *Event) ogenclient.AuditEventRequestEventData {
	// #2903 (BR-INTERACTIVE-013, AU-2/AU-3, AC-6): the transcript read's
	// own audit trail. The session id is fingerprinted, never echoed raw;
	// as_of carries the inclusive timestamp floor the resync requested.
	payload := ogenclient.ApifrontendConsoleSessionTranscriptReadPayload{
		EventType:   ogenclient.ApifrontendConsoleSessionTranscriptReadPayloadEventTypeApifrontendConsoleSessionTranscriptRead,
		ResultState: ogenclient.ApifrontendConsoleSessionTranscriptReadPayloadResultState(consoleResultState(e)),
		Truncated:   ogenclient.NewOptBool(detailStr(e.Detail, "truncated") == "true"),
		RequestID:   ogenclient.NewOptString(e.RequestID),
	}
	if fingerprint := detailStr(e.Detail, "session_fingerprint"); fingerprint != "" {
		payload.SessionFingerprint = ogenclient.NewOptString(opaqueFingerprint(fingerprint))
	}
	if asOf := detailStr(e.Detail, "as_of"); asOf != "" {
		payload.AsOf = ogenclient.NewOptString(asOf)
	}
	// An explicit event_count=0 is a recorded fact (an over-budget or empty
	// read), not an absent one: set the optional field whenever the emitter
	// recorded a count, so a stored zero stays distinguishable from an
	// unrecorded count (#2903 CodeRabbit review).
	// event_count is optional (the presence guard keeps an absent count
	// unset — an explicit zero is a recorded fact); a present-but-malformed
	// count records a containment fallback via detailInt while still
	// persisting the recorded (corrupted) 0.
	if _, ok := e.Detail["event_count"]; ok {
		payload.EventCount = ogenclient.NewOptInt64(int64(detailInt(e, "event_count")))
	}
	return ogenclient.NewApifrontendConsoleSessionTranscriptReadPayloadAuditEventRequestEventData(payload)
}

func buildConsoleClusterListReadPayload(e *Event) ogenclient.AuditEventRequestEventData {
	return ogenclient.NewApifrontendConsoleClusterListReadPayloadAuditEventRequestEventData(
		ogenclient.ApifrontendConsoleClusterListReadPayload{
			EventType:   ogenclient.ApifrontendConsoleClusterListReadPayloadEventTypeApifrontendConsoleClusterListRead,
			ClusterID:   optionalConsoleClusterID(e),
			ResultState: ogenclient.ApifrontendConsoleClusterListReadPayloadResultState(consoleResultState(e)),
			RequestID:   ogenclient.NewOptString(e.RequestID),
		},
	)
}

func buildConsoleClusterGetReadPayload(e *Event) ogenclient.AuditEventRequestEventData {
	return ogenclient.NewApifrontendConsoleClusterGetReadPayloadAuditEventRequestEventData(
		ogenclient.ApifrontendConsoleClusterGetReadPayload{
			EventType:   ogenclient.ApifrontendConsoleClusterGetReadPayloadEventTypeApifrontendConsoleClusterGetRead,
			ClusterID:   optionalConsoleClusterID(e),
			ResultState: ogenclient.ApifrontendConsoleClusterGetReadPayloadResultState(consoleResultState(e)),
			RequestID:   ogenclient.NewOptString(e.RequestID),
		},
	)
}

func buildConsoleRemediationCaseListReadPayload(e *Event) ogenclient.AuditEventRequestEventData {
	return ogenclient.NewApifrontendConsoleRemediationCaseListReadPayloadAuditEventRequestEventData(
		ogenclient.ApifrontendConsoleRemediationCaseListReadPayload{
			EventType:   ogenclient.ApifrontendConsoleRemediationCaseListReadPayloadEventTypeApifrontendConsoleRemediationCaseListRead,
			RrName:      optionalConsoleRRName(e),
			ResultState: ogenclient.ApifrontendConsoleRemediationCaseListReadPayloadResultState(consoleResultState(e)),
			RequestID:   ogenclient.NewOptString(e.RequestID),
		},
	)
}

func buildConsoleRemediationCaseGetReadPayload(e *Event) ogenclient.AuditEventRequestEventData {
	return ogenclient.NewApifrontendConsoleRemediationCaseGetReadPayloadAuditEventRequestEventData(
		ogenclient.ApifrontendConsoleRemediationCaseGetReadPayload{
			EventType:   ogenclient.ApifrontendConsoleRemediationCaseGetReadPayloadEventTypeApifrontendConsoleRemediationCaseGetRead,
			RrName:      optionalConsoleRRName(e),
			ResultState: ogenclient.ApifrontendConsoleRemediationCaseGetReadPayloadResultState(consoleResultState(e)),
			RequestID:   ogenclient.NewOptString(e.RequestID),
		},
	)
}

func buildConsoleRemediationCaseWorkspaceReadPayload(e *Event) ogenclient.AuditEventRequestEventData {
	return ogenclient.NewApifrontendConsoleRemediationCaseWorkspaceReadPayloadAuditEventRequestEventData(
		ogenclient.ApifrontendConsoleRemediationCaseWorkspaceReadPayload{
			EventType:   ogenclient.ApifrontendConsoleRemediationCaseWorkspaceReadPayloadEventTypeApifrontendConsoleRemediationCaseWorkspaceRead,
			RrName:      optionalConsoleRRName(e),
			ResultState: ogenclient.ApifrontendConsoleRemediationCaseWorkspaceReadPayloadResultState(consoleResultState(e)),
			RequestID:   ogenclient.NewOptString(e.RequestID),
		},
	)
}

func buildConsoleExecutionListReadPayload(e *Event) ogenclient.AuditEventRequestEventData {
	return ogenclient.NewApifrontendConsoleExecutionListReadPayloadAuditEventRequestEventData(
		ogenclient.ApifrontendConsoleExecutionListReadPayload{
			EventType:         ogenclient.ApifrontendConsoleExecutionListReadPayloadEventTypeApifrontendConsoleExecutionListRead,
			ClusterID:         optionalConsoleClusterID(e),
			ResultState:       ogenclient.ApifrontendConsoleExecutionListReadPayloadResultState(consoleResultState(e)),
			FilterFingerprint: optionalOpaqueFingerprint(detailStr(e.Detail, "filter_fingerprint")),
			RequestID:         ogenclient.NewOptString(e.RequestID),
		},
	)
}

func buildConsoleExecutionGetReadPayload(e *Event) ogenclient.AuditEventRequestEventData {
	return ogenclient.NewApifrontendConsoleExecutionGetReadPayloadAuditEventRequestEventData(
		ogenclient.ApifrontendConsoleExecutionGetReadPayload{
			EventType:           ogenclient.ApifrontendConsoleExecutionGetReadPayloadEventTypeApifrontendConsoleExecutionGetRead,
			ClusterID:           optionalConsoleClusterID(e),
			ResultState:         ogenclient.ApifrontendConsoleExecutionGetReadPayloadResultState(consoleResultState(e)),
			ResourceFingerprint: opaqueFingerprint(detailStr(e.Detail, "resource_fingerprint")),
			RequestID:           ogenclient.NewOptString(e.RequestID),
		},
	)
}

func buildConsoleExecutionVerificationReadPayload(e *Event) ogenclient.AuditEventRequestEventData {
	return ogenclient.NewApifrontendConsoleExecutionVerificationReadPayloadAuditEventRequestEventData(
		ogenclient.ApifrontendConsoleExecutionVerificationReadPayload{
			EventType:           ogenclient.ApifrontendConsoleExecutionVerificationReadPayloadEventTypeApifrontendConsoleExecutionVerificationRead,
			ClusterID:           optionalConsoleClusterID(e),
			ResultState:         ogenclient.ApifrontendConsoleExecutionVerificationReadPayloadResultState(consoleResultState(e)),
			ResourceFingerprint: opaqueFingerprint(detailStr(e.Detail, "resource_fingerprint")),
			RequestID:           ogenclient.NewOptString(e.RequestID),
		},
	)
}

// buildConsoleExecutionHistoryListReadPayload records the #2833
// audit-reconstructed history LIST read. The clusterId request filter --
// when supplied -- is the cluster identity of the read; an unfiltered
// windowed read is dimension-less and records null (the emitRead boundary
// writes detail key "cluster_id" only for a filtered read).
func buildConsoleExecutionHistoryListReadPayload(e *Event) ogenclient.AuditEventRequestEventData {
	return ogenclient.NewApifrontendConsoleExecutionHistoryListReadPayloadAuditEventRequestEventData(
		ogenclient.ApifrontendConsoleExecutionHistoryListReadPayload{
			EventType:         ogenclient.ApifrontendConsoleExecutionHistoryListReadPayloadEventTypeApifrontendConsoleExecutionHistoryListRead,
			ClusterID:         optionalConsoleClusterID(e),
			ResultState:       ogenclient.ApifrontendConsoleExecutionHistoryListReadPayloadResultState(consoleResultState(e)),
			FilterFingerprint: optionalOpaqueFingerprint(detailStr(e.Detail, "filter_fingerprint")),
			RequestID:         ogenclient.NewOptString(e.RequestID),
		},
	)
}

func buildConsoleExecutionHistoryGetReadPayload(e *Event) ogenclient.AuditEventRequestEventData {
	return ogenclient.NewApifrontendConsoleExecutionHistoryGetReadPayloadAuditEventRequestEventData(
		ogenclient.ApifrontendConsoleExecutionHistoryGetReadPayload{
			EventType:           ogenclient.ApifrontendConsoleExecutionHistoryGetReadPayloadEventTypeApifrontendConsoleExecutionHistoryGetRead,
			ClusterID:           optionalConsoleClusterID(e),
			ResultState:         ogenclient.ApifrontendConsoleExecutionHistoryGetReadPayloadResultState(consoleResultState(e)),
			ResourceFingerprint: opaqueFingerprint(detailStr(e.Detail, "resource_fingerprint")),
			RequestID:           ogenclient.NewOptString(e.RequestID),
		},
	)
}

// optionalConsoleRRName carries the bounded remediation request name (the
// DS payload schema bounds rr_name at 253 characters); a rejected or
// over-long reference is recorded as null rather than echoed (mirroring
// the service-level emitRead bound), so an adversarial value cannot fail
// DataStorage-side validation and lose the AU-2/AU-3 record of the
// attempt itself.
func optionalConsoleRRName(e *Event) ogenclient.NilString {
	rrName := detailStr(e.Detail, "rr_name")
	if rrName == "" || len(rrName) > 253 {
		var result ogenclient.NilString
		result.SetToNull()
		return result
	}
	return ogenclient.NewNilString(rrName)
}

func consoleClusterID(e *Event) string {
	if e.ClusterID != "" {
		return e.ClusterID
	}
	return detailStr(e.Detail, "cluster_id")
}

func optionalConsoleClusterID(e *Event) ogenclient.NilString {
	clusterID := consoleClusterID(e)
	if clusterID == "" {
		var result ogenclient.NilString
		result.SetToNull()
		return result
	}
	return ogenclient.NewNilString(clusterID)
}

func consoleResultState(e *Event) string {
	state := detailStr(e.Detail, "result_state")
	if state == "" {
		// every console read emitter records an explicit result_state; an
		// absent one is a producer bug — the unavailable default is
		// recorded, never silent.
		recordContainmentFallback(e, containmentSiteConsoleResultState, "result_state", "")
		return consoleResultStateUnavailable
	}
	switch state {
	// CONTRACT NOTE (ocr-gate round-16): the transcript-read event's
	// result_state OpenAPI enum (api/openapi/data-storage-v1.yaml) permits
	// only [success, empty, unavailable, forbidden, not_found]. "partial"
	// and "stale" are kept in this pass-through for the OTHER console
	// read families this builder serves; the transcript read's state
	// vocabulary is pinned to the enum (inventory states emitted by
	// pkg/apifrontend/sessiontranscript), so they are unreachable for
	// this event type today. If a future transcript path ever emits one,
	// DS rejects the payload wholesale and the audit record is LOST
	// (AU-9) — extend the enum before extending the vocabulary.
	case "success", "empty", "partial", "stale", consoleResultStateUnavailable, "forbidden", "not_found":
		return state
	default:
		// same observability for an out-of-vocabulary value.
		recordContainmentFallback(e, containmentSiteConsoleResultState, "result_state", state)
		return consoleResultStateUnavailable
	}
}

func optionalOpaqueFingerprint(value string) ogenclient.OptString {
	if value == "" {
		return ogenclient.OptString{}
	}
	return ogenclient.NewOptString(opaqueFingerprint(value))
}

func opaqueFingerprint(value string) string {
	if len(value) > 128 || len(value) < len("sha256:") || value[:len("sha256:")] != "sha256:" {
		return "sha256:invalid"
	}
	return value
}

func buildSeverityTriageCompletedPayload(e *Event) ogenclient.AuditEventRequestEventData {
	d := e.Detail
	return ogenclient.NewApifrontendSeverityTriageCompletedPayloadAuditEventRequestEventData(ogenclient.ApifrontendSeverityTriageCompletedPayload{
		EventType:  ogenclient.ApifrontendSeverityTriageCompletedPayloadEventTypeApifrontendSeverityTriageCompleted,
		Severity:   detailStr(d, "severity"),
		SourceTier: detailStr(d, "source_tier"),
		APIGroup:   ogenclient.NewOptString(detailStr(d, "api_group")),
	})
}

// buildSeverityTriageAmbiguousPayload renders the #2658 ambiguity decision
// (BR-SEVERITY-001 AC-8): the reason selects the confirmation the agent must
// ask for, and the candidate API groups are what the user picks between.
// Unknown reasons fall back to cluster_scoped_only so an emission with a
// programming error never produces an invalid payload (which DS would reject
// wholesale, losing the audit record).
func buildSeverityTriageAmbiguousPayload(e *Event) ogenclient.AuditEventRequestEventData {
	d := e.Detail
	return ogenclient.NewApifrontendSeverityTriageAmbiguousPayloadAuditEventRequestEventData(ogenclient.ApifrontendSeverityTriageAmbiguousPayload{
		EventType:          ogenclient.ApifrontendSeverityTriageAmbiguousPayloadEventTypeApifrontendSeverityTriageAmbiguous,
		AmbiguityReason:    ambiguityReasonValue(e),
		APIGroup:           ogenclient.NewOptString(detailStr(d, "api_group")),
		Namespace:          ogenclient.NewOptString(detailStr(d, "namespace")),
		Kind:               ogenclient.NewOptString(detailStr(d, "kind")),
		Name:               ogenclient.NewOptString(detailStr(d, "name")),
		CandidateAlert:     ogenclient.NewOptString(detailStr(d, "candidate_alert")),
		CandidateSeverity:  ogenclient.NewOptString(detailStr(d, "candidate_severity")),
		CandidateAPIGroups: detailJSONStringSlice(d, "candidate_api_groups"),
	})
}

// ambiguityReasonValue maps the gate's reason string onto the OpenAPI enum,
// defaulting to cluster_scoped_only (the DD-AF-012 lineage value) so an
// unexpected value stays persistable. The default path records a
// containment-fallback observation so the correction is observable.
func ambiguityReasonValue(e *Event) ogenclient.ApifrontendSeverityTriageAmbiguousPayloadAmbiguityReason {
	reason := detailStr(e.Detail, "ambiguity_reason")
	switch ogenclient.ApifrontendSeverityTriageAmbiguousPayloadAmbiguityReason(reason) {
	case ogenclient.ApifrontendSeverityTriageAmbiguousPayloadAmbiguityReasonClusterScopedOnly,
		ogenclient.ApifrontendSeverityTriageAmbiguousPayloadAmbiguityReasonGroupUnscopable,
		ogenclient.ApifrontendSeverityTriageAmbiguousPayloadAmbiguityReasonAlertBelongsToSibling:
		return ogenclient.ApifrontendSeverityTriageAmbiguousPayloadAmbiguityReason(reason)
	default:
		recordContainmentFallback(e, containmentSiteAmbiguityReason, "ambiguity_reason", reason)
		return ogenclient.ApifrontendSeverityTriageAmbiguousPayloadAmbiguityReasonClusterScopedOnly
	}
}

// detailJSONStringSlice decodes a JSON string array carried in the Detail map
// (Detail values are strings, so list-shaped details are encoded by the
// emitter).
func detailJSONStringSlice(d map[string]string, key string) []string {
	raw := detailStr(d, key)
	if raw == "" {
		return nil
	}
	var values []string
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		return nil
	}
	return values
}

func buildSeverityTriageFailedPayload(e *Event) ogenclient.AuditEventRequestEventData {
	d := e.Detail
	payload := ogenclient.ApifrontendSeverityTriageFailedPayload{
		EventType:    ogenclient.ApifrontendSeverityTriageFailedPayloadEventTypeApifrontendSeverityTriageFailed,
		Error:        detailStr(d, "error"),
		ErrorDetails: errorDetails(e),
	}
	// #2787 (BR-AUDIT-005 / AU-3): the transport-vs-evidence discriminator
	// must survive the typed adapter or it is discarded before persistence.
	// Guarded form (A2A #1199 pattern): absent keys leave the OptStrings
	// unset — NewOptString("") would be Set with an empty value, persisting
	// "failed_tier": "" and friends for events that never carried them.
	if v := detailStr(d, "failed_tier"); v != "" {
		payload.FailedTier = ogenclient.NewOptString(v)
	}
	if v := detailStr(d, "tiers_eligible"); v != "" {
		payload.TiersEligible = ogenclient.NewOptString(v)
	}
	if v := detailStr(d, "rules_fetched"); v != "" {
		payload.RulesFetched = ogenclient.NewOptString(v)
	}
	if v := detailStr(d, "transport_failures"); v != "" {
		payload.TransportFailures = ogenclient.NewOptString(v)
	}
	return ogenclient.NewApifrontendSeverityTriageFailedPayloadAuditEventRequestEventData(payload)
}

func buildTriageStartedPayload(e *Event) ogenclient.AuditEventRequestEventData {
	d := e.Detail
	// #2716: the legacy `persona` field was removed from the audit contract
	// (DD-AUDIT-011). Actor attribution is carried by the parent audit
	// record's actor_id; kubernaut derives no persona in production code.
	return ogenclient.NewApifrontendTriageStartedPayloadAuditEventRequestEventData(ogenclient.ApifrontendTriageStartedPayload{
		EventType: ogenclient.ApifrontendTriageStartedPayloadEventTypeApifrontendTriageStarted,
		SessionID: detailStr(d, "session_id"),
	})
}

func buildTriageCompletedPayload(e *Event) ogenclient.AuditEventRequestEventData {
	d := e.Detail
	return ogenclient.NewApifrontendTriageCompletedPayloadAuditEventRequestEventData(ogenclient.ApifrontendTriageCompletedPayload{
		EventType:        ogenclient.ApifrontendTriageCompletedPayloadEventTypeApifrontendTriageCompleted,
		SessionID:        detailStr(d, "session_id"),
		TriageOutcome:    detailEnum(e, "triage_outcome", ogenclient.ApifrontendTriageCompletedPayloadTriageOutcomeError),
		TriageDurationMs: detailInt(e, "triage_duration_ms"),
	})
}

func buildRRCreatedPayload(e *Event) ogenclient.AuditEventRequestEventData {
	d := e.Detail
	return ogenclient.NewApifrontendRRCreatedPayloadAuditEventRequestEventData(ogenclient.ApifrontendRRCreatedPayload{
		EventType:   ogenclient.ApifrontendRRCreatedPayloadEventTypeApifrontendRrCreated,
		SessionID:   detailStr(d, "session_id"),
		RrName:      detailStr(d, "rr_name"),
		RrNamespace: detailStr(d, "rr_namespace"),
		// TargetKind/TargetName/SignalName (Issue #2043): previously never
		// populated even though the schema has required them since Issue
		// #1021 -- af_create_rr.go's Detail map used different key names
		// (kind/name, no signal_name at all), so these always persisted as
		// "" in event_data. SignalName specifically is what DataStorage's
		// reconstruction mapper needs for genesis-event parity with
		// gateway.signal.received.
		TargetKind:  detailStr(d, "target_kind"),
		TargetName:  detailStr(d, "target_name"),
		Fingerprint: detailStr(d, "fingerprint"),
		SignalName:  detailStr(d, "signal_name"),
	})
}

func buildRRDeduplicatedPayload(e *Event) ogenclient.AuditEventRequestEventData {
	d := e.Detail
	return ogenclient.NewApifrontendRRDeduplicatedPayloadAuditEventRequestEventData(ogenclient.ApifrontendRRDeduplicatedPayload{
		EventType:      ogenclient.ApifrontendRRDeduplicatedPayloadEventTypeApifrontendRrDeduplicated,
		SessionID:      detailStr(d, "session_id"),
		Fingerprint:    detailStr(d, "fingerprint"),
		ExistingRrName: detailStr(d, "existing_rr_name"),
	})
}

func buildKADelegatedPayload(e *Event) ogenclient.AuditEventRequestEventData {
	d := e.Detail
	return ogenclient.NewApifrontendKADelegatedPayloadAuditEventRequestEventData(ogenclient.ApifrontendKADelegatedPayload{
		EventType:       ogenclient.ApifrontendKADelegatedPayloadEventTypeApifrontendKaDelegated,
		SessionID:       detailStr(d, "session_id"),
		KaCorrelationID: detailStr(d, "ka_correlation_id"),
		DelegationType:  detailEnum(e, "delegation_type", ogenclient.ApifrontendKADelegatedPayloadDelegationTypeInteractive),
	})
}

func buildKAResultReceivedPayload(e *Event) ogenclient.AuditEventRequestEventData {
	d := e.Detail
	return ogenclient.NewApifrontendKAResultReceivedPayloadAuditEventRequestEventData(ogenclient.ApifrontendKAResultReceivedPayload{
		EventType:       ogenclient.ApifrontendKAResultReceivedPayloadEventTypeApifrontendKaResultReceived,
		SessionID:       detailStr(d, "session_id"),
		KaCorrelationID: detailStr(d, "ka_correlation_id"),
		ResultType:      detailEnum(e, "result_type", ogenclient.ApifrontendKAResultReceivedPayloadResultTypeRcaFailed),
	})
}

func buildUserDecisionPayload(e *Event) ogenclient.AuditEventRequestEventData {
	d := e.Detail
	return ogenclient.NewApifrontendUserDecisionPayloadAuditEventRequestEventData(ogenclient.ApifrontendUserDecisionPayload{
		EventType:  ogenclient.ApifrontendUserDecisionPayloadEventTypeApifrontendUserDecision,
		SessionID:  detailStr(d, "session_id"),
		Decision:   detailEnum(e, "decision", ogenclient.ApifrontendUserDecisionPayloadDecisionInvestigateMore),
		WorkflowID: ogenclient.NewOptString(detailStr(d, "workflow_id")),
	})
}

func buildAuthAccessDeniedPayload(e *Event) ogenclient.AuditEventRequestEventData {
	d := e.Detail
	return ogenclient.NewApifrontendAuthAccessDeniedPayloadAuditEventRequestEventData(ogenclient.ApifrontendAuthAccessDeniedPayload{
		EventType: ogenclient.ApifrontendAuthAccessDeniedPayloadEventTypeApifrontendAuthAccessDenied,
		ToolName:  detailStr(d, "tool_name"),
		UserRole:  detailStr(d, "user_role"),
		// #2500 contract: unknown/empty endpoint stays invalid — never
		// defaulted; the denial record must fail loudly, not record a
		// fabricated protocol (issue #2930 exempts this field).
		Endpoint:  ogenclient.ApifrontendAuthAccessDeniedPayloadEndpoint(detailStr(d, "endpoint")),
		// Required by the schema. SAR answers allow/deny, not policy roles;
		// serialize an empty array rather than inventing roles or sending null.
		RequiredRoles: []string{},
	})
}

func buildToolExecutedPayload(e *Event) ogenclient.AuditEventRequestEventData {
	payload, _ := buildToolExecutedPayloadChecked(e)
	return payload
}

func buildToolExecutedPayloadChecked(e *Event) (ogenclient.AuditEventRequestEventData, error) {
	d := e.Detail
	payload := ogenclient.ApifrontendToolExecutedPayload{
		EventType:           ogenclient.ApifrontendToolExecutedPayloadEventTypeApifrontendToolExecuted,
		SessionID:           detailStr(d, "session_id"),
		ToolName:            detailStr(d, "tool_name"),
		ExecutionDurationMs: detailInt(e, "execution_duration_ms"),
		ToolOutcome:         detailEnum(e, "tool_outcome", ogenclient.ApifrontendToolExecutedPayloadToolOutcomeFailure),
	}
	applyToolExecutedOptionalFields(&payload, d)
	if err := applyToolExecutedApprovalFields(&payload, e); err != nil {
		return ogenclient.AuditEventRequestEventData{}, err
	}
	return ogenclient.NewApifrontendToolExecutedPayloadAuditEventRequestEventData(payload), nil
}

func applyToolExecutedOptionalFields(payload *ogenclient.ApifrontendToolExecutedPayload, details map[string]string) {
	if value := detailStr(details, "target_resource"); value != "" {
		payload.TargetResource = ogenclient.NewOptString(value)
	}
	if value := detailStr(details, "target_namespace"); value != "" {
		payload.TargetNamespace = ogenclient.NewOptString(value)
	}
	if value := detailStr(details, "target_kind"); value != "" {
		payload.TargetKind = ogenclient.NewOptString(value)
	}
	if value := detailStr(details, "error_code"); value != "" {
		payload.ErrorCode = ogenclient.NewOptString(value)
	}
	// #2761 (AU-3): AuditableInput-derived identity — the addressed resource
	// (e.g. the RAR whose evidence was read) and its non-echo fingerprint.
	// Without this mapping the persisted tool_executed event loses the read's
	// subject even though the in-memory bridge event carries it.
	if value := detailStr(details, "resource_name"); value != "" {
		payload.ResourceName = ogenclient.NewOptString(value)
	}
	if value := detailStr(details, "correlation_fingerprint"); value != "" {
		payload.CorrelationFingerprint = ogenclient.NewOptString(value)
	}
	// #2808 (AU-12): the post-resolution enrichment — the fingerprint of the
	// correlation whose evidence stream was actually read. opaqueFingerprint
	// guards the shape (sha256: prefix, bounded length) exactly like the
	// #2749 lifecycle read payload mapping.
	if value := detailStr(details, "resolved_correlation_fingerprint"); value != "" {
		payload.ResolvedCorrelationFingerprint = ogenclient.NewOptString(opaqueFingerprint(value))
	}
}

func applyToolExecutedApprovalFields(payload *ogenclient.ApifrontendToolExecutedPayload, event *Event) error {
	approval := event.Approval
	if approval == nil {
		return nil
	}
	payload.WorkflowID = ogenclient.NewOptString(approval.WorkflowID)
	payload.ApprovalRequest = ogenclient.NewOptString(detailStr(event.Detail, "approval_request"))
	payload.ApprovalDecision = ogenclient.NewOptString(detailStr(event.Detail, "approval_decision"))
	if approval.OverrideRationale != nil {
		payload.OverrideRationale = ogenclient.NewOptString(*approval.OverrideRationale)
	}
	converted, err := convertToolExecutedApprovalParameters(approval)
	if err != nil {
		return err
	}
	payload.OriginalParameters = converted.original
	payload.OverrideParameters = converted.override
	payload.EffectiveParameters = converted.effective
	if approval.ParameterEvidence != "" {
		payload.ParameterEvidence = ogenclient.NewOptString(approval.ParameterEvidence)
	}
	return nil
}

type toolExecutedApprovalParameters struct {
	original  ogenclient.OptApifrontendToolExecutedPayloadOriginalParameters
	override  ogenclient.OptApifrontendToolExecutedPayloadOverrideParameters
	effective ogenclient.OptApifrontendToolExecutedPayloadEffectiveParameters
}

func convertToolExecutedApprovalParameters(approval *ApprovalAudit) (toolExecutedApprovalParameters, error) {
	var result toolExecutedApprovalParameters
	if approval.OriginalParameters != nil {
		values, err := sharedaudit.ToOgenParameterMap(approval.OriginalParameters)
		if err != nil {
			return result, fmt.Errorf("convert original approval parameters: %w", err)
		}
		result.original = ogenclient.NewOptApifrontendToolExecutedPayloadOriginalParameters(ogenclient.ApifrontendToolExecutedPayloadOriginalParameters(values))
	}
	if approval.OverrideParameters != nil {
		values, err := sharedaudit.ToOgenParameterMap(approval.OverrideParameters)
		if err != nil {
			return result, fmt.Errorf("convert override approval parameters: %w", err)
		}
		result.override = ogenclient.NewOptApifrontendToolExecutedPayloadOverrideParameters(ogenclient.ApifrontendToolExecutedPayloadOverrideParameters(values))
	}
	if approval.EffectiveParameters != nil {
		values, err := sharedaudit.ToOgenParameterMap(approval.EffectiveParameters)
		if err != nil {
			return result, fmt.Errorf("convert effective approval parameters: %w", err)
		}
		result.effective = ogenclient.NewOptApifrontendToolExecutedPayloadEffectiveParameters(ogenclient.ApifrontendToolExecutedPayloadEffectiveParameters(values))
	}
	return result, nil
}

func buildWorkflowDiscoveryPayload(e *Event) ogenclient.AuditEventRequestEventData {
	d := e.Detail
	return ogenclient.NewApifrontendWorkflowDiscoveryPayloadAuditEventRequestEventData(ogenclient.ApifrontendWorkflowDiscoveryPayload{
		EventType:     ogenclient.ApifrontendWorkflowDiscoveryPayloadEventTypeApifrontendWorkflowDiscovery,
		RrID:          detailStr(d, "rr_id"),
		WorkflowCount: detailInt(e, "workflow_count"),
	})
}
