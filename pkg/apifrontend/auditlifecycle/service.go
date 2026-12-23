package auditlifecycle

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ds"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/lifecyclephase"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/requestid"
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
)

// correlationIDPattern bounds the accepted correlation ID (#2749, SI-10):
// remediation names are DNS-1123-like; this is deliberately permissive for
// UUID-based names but rejects injection-bearing input.
const correlationIDAllowed = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-"

const maxCorrelationIDLength = 253

// validateCursor rejects anything outside the documented opaque-cursor wire
// pattern ^[0-9]+$ (SI-10 / #2749 review finding 6: strconv.Atoi alone also
// accepts forms like "+5"). Exported as ValidateCursor so the RAR-scoped
// evidence tool (#2761) shares one SI-10 validator instead of a divergent copy.
func ValidateCursor(cursor string) (int, error) {
	for i := 0; i < len(cursor); i++ {
		if cursor[i] < '0' || cursor[i] > '9' {
			return 0, fmt.Errorf("%w: cursor is not a valid forward cursor", ErrInvalidQuery)
		}
	}
	parsed, err := strconv.Atoi(cursor)
	if err != nil || parsed < 0 {
		return 0, fmt.Errorf("%w: cursor is not a valid forward cursor", ErrInvalidQuery)
	}
	return parsed, nil
}

// ValidCorrelationID reports whether an id can address the audit-lifecycle
// read (the target of a Console case link). It is the single validator shared
// with the link issuer so a server-issued link is never born un-followable.
func ValidCorrelationID(id string) bool {
	if id == "" || len(id) > maxCorrelationIDLength {
		return false
	}
	return strings.Trim(id, correlationIDAllowed) == ""
}

// ValidateQuery checks the client query (SI-10): correlation ID required and
// bounded, limit within 1-200 (default 50), cursor a well-formed opaque
// forward cursor.
func ValidateQuery(query Query) (offset int, limit int, err error) {
	if query.CorrelationID == "" {
		return 0, 0, fmt.Errorf("%w: correlation_id is required", ErrInvalidQuery)
	}
	if len(query.CorrelationID) > maxCorrelationIDLength {
		return 0, 0, fmt.Errorf("%w: correlation_id exceeds %d characters", ErrInvalidQuery, maxCorrelationIDLength)
	}
	if !ValidCorrelationID(query.CorrelationID) {
		return 0, 0, fmt.Errorf("%w: correlation_id contains unsupported characters", ErrInvalidQuery)
	}

	limit = query.Limit
	if limit == 0 {
		limit = DefaultPageLimit
	}
	if limit < 1 || limit > MaxPageLimit {
		return 0, 0, fmt.Errorf("%w: limit must be between 1 and %d", ErrInvalidQuery, MaxPageLimit)
	}

	offset = 0
	if query.Cursor != "" {
		offset, err = ValidateCursor(query.Cursor)
		if err != nil {
			return 0, 0, err
		}
	}
	return offset, limit, nil
}

// MaxCaseScanPages bounds the whole-correlation case-uniqueness scan: the
// correlation is resolved from offset 0 at a fixed scan page size
// (MaxPageLimit), decoupled from the client's paging choice, so a foreign
// case ref on any page fails the read on every page and the derived case_id
// is identical on every page. 100 pages x 200 events = 20,000 events; a
// correlation whose scan cannot complete within the bound fails closed to
// unavailable.
const MaxCaseScanPages = 100

// Read serves one bounded lifecycle page for the correlation ID. Fail-closed
// order: validate (SI-10), authorize (AC-6), query, then classify. A
// correlation ID with zero events, one that cannot be resolved, or one whose
// events span multiple remediation cases returns not_found -- never another
// record's events and never a partial set (BR-AUDIT-005).
func (s *Service) Read(ctx context.Context, user string, groups []string, query Query) (Page, error) {
	offset, limit, err := ValidateQuery(query)
	if err != nil {
		return Page{}, err
	}

	allowed, err := s.deps.Authorizer.Check(ctx, user, groups, AuditReadCapability)
	if err != nil {
		// Fail closed on authorizer errors: an authorization infrastructure
		// failure must never degrade into an allowed or ambiguous read.
		s.emitRead(ctx, user, query.CorrelationID, inventory.StateUnavailable, 0, false)
		return Page{}, stateError(inventory.StateUnavailable, fmt.Errorf("audit read authorization check failed: %w", err))
	}
	if !allowed {
		s.emitRead(ctx, user, query.CorrelationID, inventory.StateForbidden, 0, false)
		return Page{}, stateError(inventory.StateForbidden, fmt.Errorf("audit read capability %s denied", AuditReadCapability))
	}

	result, err := ReadPage(ctx, s.deps.Source, query.CorrelationID, offset, limit)
	// ReadPage returns the served page's Total even on error (partial Page),
	// so the error-path read-audit keeps emitting the real total_events
	// (UT-AF-2749-021 pin).
	s.emitRead(ctx, user, query.CorrelationID, stateOfPage(err, result), result.Paging.Total, result.Truncated)
	return result, err
}

// stateOfPage classifies a ReadPage outcome for read-audit emission: the
// error's state when present, otherwise the page's own state.
func stateOfPage(err error, page Page) inventory.State {
	if err != nil {
		return StateOf(err)
	}
	return page.State
}

// ReadPage serves one bounded lifecycle page for the correlation ID from
// source with NO capability check: each caller authorizes at its own boundary
// (the Console route via AuditReadCapability; the RAR-scoped evidence tool via
// the MCP RBAC guard's per-tool SAR, #2761/DD-AF-020). On error the returned
// Page is partial and carries the served page's Total, so callers can audit
// the real total_events on failure paths. Fail-closed semantics: zero events,
// an unresolvable correlation, or one spanning multiple remediation cases
// returns not_found -- never another record's events and never a partial set
// (BR-AUDIT-005).
func ReadPage(ctx context.Context, source Source, correlationID string, offset, limit int) (Page, error) {
	page, err := source.QueryCorrelationAuditEvents(ctx, ds.CorrelationAuditQuery{
		CorrelationID: correlationID,
		Limit:         limit,
		Offset:        offset,
	})
	if err != nil {
		return Page{}, stateError(inventory.StateUnavailable, fmt.Errorf("audit lifecycle query failed: %w", err))
	}

	// Pagination metadata is optional on the DS wire: when absent, total and
	// has_more are not trustworthy, so the read cannot be classified
	// honestly. Events present -> unavailable; no events -> fail closed to
	// not_found (never another record's events).
	if !page.PaginationKnown {
		if len(page.Events) > 0 {
			// The partial Page carries the served Total on this error path —
			// an intentional delta from the pre-extraction Console route
			// (which emitted total=0 here): a read that saw events audits the
			// count it saw (CC7.2 signal fidelity). Pinned by UT-AF-2761-005c.
			return Page{Paging: Paging{Total: page.Total}}, stateError(inventory.StateUnavailable, fmt.Errorf("audit lifecycle pagination metadata missing"))
		}
		return Page{}, stateError(inventory.StateNotFound, fmt.Errorf("no audit events for correlation id"))
	}

	if page.Total == 0 && len(page.Events) == 0 {
		// Zero matching events: the correlation is unresolvable from audit
		// traces. Fail closed to not_found; never fall back to a broader
		// query and never return another record's events.
		return Page{}, stateError(inventory.StateNotFound, fmt.Errorf("no audit events for correlation id"))
	}

	caseID, err := resolveCase(ctx, source, correlationID, page)
	if err != nil {
		// A scan failure or bound exhaustion is unavailable, a spanning
		// correlation is not_found (CC7.2 signal fidelity). The partial page
		// carries the served Total for the error-path read audit.
		return Page{Paging: Paging{Total: page.Total}}, err
	}

	return projectPage(correlationID, caseID, page, offset, limit), nil
}

// resolveCase derives the single remediation case for the whole correlation
// and fails closed when it spans cases. The scan always starts at offset 0
// with a fixed page size (MaxPageLimit), independent of which page the
// client asked for and with which limit: case uniqueness and the derived
// case_id are therefore identical on every page of the same correlation
// (#2749 review loop 2, findings 1-3). The served page's own case refs are
// included in the uniqueness set as well (CodeRabbit review): a served page
// from a marginally different snapshot than the scan must not bypass the
// check.
func resolveCase(ctx context.Context, source Source, correlationID string, served ds.CorrelationAuditPage) (string, error) {
	refs := map[string]struct{}{}
	collectRefs := func(events []ds.CorrelationAuditEvent) {
		for _, event := range events {
			if ref := event.Attribution.CaseRef; ref != "" && ref != correlationID {
				refs[ref] = struct{}{}
			}
		}
	}
	collectRefs(served.Events)
	if len(refs) > 1 {
		return "", stateError(inventory.StateNotFound, fmt.Errorf("correlation id spans multiple remediation cases"))
	}

	offset := 0
	for scanned := 0; scanned < MaxCaseScanPages; scanned++ {
		next, err := source.QueryCorrelationAuditEvents(ctx, ds.CorrelationAuditQuery{
			CorrelationID: correlationID,
			Limit:         MaxPageLimit,
			Offset:        offset,
		})
		if err != nil {
			return "", stateError(inventory.StateUnavailable, fmt.Errorf("audit lifecycle case scan failed: %w", err))
		}
		if !next.PaginationKnown {
			return "", stateError(inventory.StateUnavailable, fmt.Errorf("audit lifecycle case scan pagination metadata missing"))
		}
		collectRefs(next.Events)
		if len(refs) > 1 {
			return "", stateError(inventory.StateNotFound, fmt.Errorf("correlation id spans multiple remediation cases"))
		}
		if !next.HasMore {
			return deriveCaseID(correlationID, refs)
		}
		offset += MaxPageLimit
	}
	// The bounded scan could not verify case uniqueness for the whole
	// correlation: fail closed rather than serve an unverified page.
	return "", stateError(inventory.StateUnavailable, fmt.Errorf("correlation exceeds the case-uniqueness scan bound"))
}

func deriveCaseID(correlationID string, refs map[string]struct{}) (string, error) {
	switch len(refs) {
	case 1:
		for ref := range refs {
			return ref, nil
		}
		return correlationID, nil
	case 0:
		return correlationID, nil
	default:
		return "", stateError(inventory.StateNotFound, fmt.Errorf("correlation id spans multiple remediation cases"))
	}
}

// projectPage builds the sanitized, redacted projection with honest paging,
// completeness and retention signals. Ordering is server-side newest-first
// (event_timestamp DESC, event_id DESC) and stays pinned across pages.
func projectPage(correlationID, caseID string, page ds.CorrelationAuditPage, offset, limit int) Page {
	events := make([]Event, 0, len(page.Events))
	retention := Retention{}
	for _, source := range page.Events {
		events = append(events, projectEvent(source))
		if source.RetentionDays != nil && (retention.MinRetentionDays == nil || *source.RetentionDays < *retention.MinRetentionDays) {
			days := *source.RetentionDays
			retention.MinRetentionDays = &days
		}
		if source.LegalHold {
			retention.HasLegalHold = true
		}
	}

	state, completeness := pageState(page, events)
	paging := Paging{
		Total:   page.Total,
		Limit:   limit,
		Offset:  offset,
		HasMore: page.HasMore,
	}
	if page.HasMore {
		paging.NextCursor = strconv.Itoa(offset + limit)
	}

	return Page{
		APIVersion:    APIVersion,
		Kind:          Kind,
		State:         state,
		CorrelationID: correlationID,
		CaseID:        caseID,
		Completeness:  completeness,
		Truncated:     page.HasMore,
		Retention:     retention,
		Paging:        paging,
		Events:        events,
	}
}

// pageState classifies the page: partial while more pages exist (a single
// page never implies completeness), empty when the offset is past the end of
// a resolvable correlation.
func pageState(page ds.CorrelationAuditPage, events []Event) (inventory.State, inventory.CompletenessState) {
	if page.HasMore {
		return inventory.StatePartial, inventory.CompletenessPartial
	}
	if len(events) == 0 {
		return inventory.StateEmpty, inventory.CompletenessComplete
	}
	return inventory.StateSuccess, inventory.CompletenessComplete
}

// projectEvent maps one typed source event onto the redacted wire event.
// actor_type "user" marks the real acting human (AF StoreAdapter); anything
// else is a service identity. When both actor.name (human) and the payload
// acting_user are present they are the same identity by construction; the
// payload value may additionally be set for service actors acting on a
// human's behalf (delegation).
func projectEvent(source ds.CorrelationAuditEvent) Event {
	actor := Actor{
		Kind: ActorKindService,
		Name: source.ActorID,
	}
	if source.ActorType == "user" {
		actor.Kind = ActorKindHuman
	}
	return Event{
		ID:            source.EventID,
		Version:       source.Version,
		Time:          source.Timestamp.UTC().Format(time.RFC3339Nano),
		Phase:         lifecyclephase.Resolve(source.EventType),
		Category:      source.Category,
		Type:          source.EventType,
		Action:        source.Action,
		Outcome:       source.Outcome,
		Actor:         actor,
		ActingUser:    source.Attribution.ActingUser,
		Initiator:     source.Attribution.Initiator,
		Reviewer:      source.Attribution.Reviewer,
		Reason:        sanitizeReason(source.Attribution.Reason),
		PolicyRef:     sanitizeReason(source.Attribution.Policy),
		Resource:      relatedResource(source),
		Severity:      source.Severity,
		ClusterID:     source.ClusterID,
		Namespace:     source.Namespace,
		LegalHold:     source.LegalHold,
		RetentionDays: source.RetentionDays,
		// #2899: the follow-up family's typed payload columns ride the
		// wire verbatim (already sanitized at the emitter); per-type
		// optionality is enforced by the omitempty wire shape.
		Question:           source.Followup.Question,
		Answer:             source.Followup.Answer,
		ContextAsOf:        source.Followup.ContextAsOf,
		McpSessionID:       source.Followup.McpSessionID,
		TerminalPhase:      source.Followup.TerminalPhase,
		BoundPrincipal:     source.Followup.BoundPrincipal,
		RequestedRRID:      source.Followup.RequestedRRID,
		RefusalCorrelation: source.Followup.RefusalCorrelation,
		FollowupExchangeID: source.Followup.FollowupExchangeID,
	}
}

// relatedResource renders the related-resource identity: the typed payload's
// kind/name when present, otherwise the wire resource_type/resource_id
// columns (#2749 review finding 3: the wire resource_id backfills the name,
// not just the kind).
func relatedResource(source ds.CorrelationAuditEvent) string {
	kind, name := source.ResourceKind, source.ResourceName
	if kind == "" {
		kind = source.ResourceType
	}
	if name == "" {
		name = source.ResourceID
	}
	switch {
	case kind != "" && name != "":
		return kind + "/" + name
	case name != "":
		return name
	default:
		return kind
	}
}

// EmitInvalidRead records an authenticated read attempt that failed query
// validation (CodeRabbit review, CC7.2): the request never reached the audit
// store, but the rejected attempt is part of the read trail. Mirrors the
// policyread invalid-filter path (state-only unavailable envelope).
func (s *Service) EmitInvalidRead(ctx context.Context, user, correlationID string) {
	s.emitRead(ctx, user, correlationID, inventory.StateUnavailable, 0, false)
}

// emitRead records the console audit read itself (CC7.2). The correlation ID
// is fingerprinted, never echoed raw, mirroring the policyread read events.
// The middleware-supplied request ID is carried for HTTP-response
// correlation (#2749 review loop 3, finding 2). The event's own
// correlation_id is the REQUEST id (policyread convention): a read-audit
// event must never join the business correlation's audit stream, otherwise
// reading a correlation would append events to it and an unknown correlation
// would become "resolvable" from its own read events (CodeRabbit re-review).
func (s *Service) emitRead(ctx context.Context, user, correlationID string, state inventory.State, total int, truncated bool) {
	if s.deps.Auditor == nil {
		return
	}
	s.deps.Auditor.Emit(ctx, &audit.Event{
		Type:          audit.EventConsoleAuditLifecycleRead,
		CorrelationID: requestid.FromContext(ctx),
		RequestID:     requestid.FromContext(ctx),
		UserID:        user,
		Detail: map[string]string{
			"result_state":            string(state),
			"correlation_fingerprint": CorrelationFingerprint(correlationID),
			"total_events":            strconv.Itoa(total),
			"truncated":               strconv.FormatBool(truncated),
		},
	})
}

// CorrelationFingerprint renders the non-echo fingerprint for a remediation
// correlation (#2749): a sha256 over a fixed domain prefix, never the raw
// correlation id. Exported for #2808 so the evidence-read tool_executed trail
// can carry the same fingerprint as this service's read events, making the
// two trails joinable per correlation (AU-12/CC7.2) without echoing raw ids.
func CorrelationFingerprint(correlationID string) string {
	sum := sha256.Sum256([]byte("audit-lifecycle:" + correlationID))
	return "sha256:" + hex.EncodeToString(sum[:])
}
