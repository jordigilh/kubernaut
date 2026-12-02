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
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
)

// correlationIDPattern bounds the accepted correlation ID (#2749, SI-10):
// remediation names are DNS-1123-like; this is deliberately permissive for
// UUID-based names but rejects injection-bearing input.
const correlationIDAllowed = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-"

const maxCorrelationIDLength = 253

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
	if strings.Trim(query.CorrelationID, correlationIDAllowed) != "" {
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
		parsed, parseErr := strconv.Atoi(query.Cursor)
		if parseErr != nil || parsed < 0 {
			return 0, 0, fmt.Errorf("%w: cursor is not a valid forward cursor", ErrInvalidQuery)
		}
		offset = parsed
	}
	return offset, limit, nil
}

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
		result := Page{}
		s.emitRead(ctx, user, query.CorrelationID, inventory.StateUnavailable, 0, false)
		return result, stateError(inventory.StateUnavailable, fmt.Errorf("audit read authorization check failed: %w", err))
	}
	if !allowed {
		s.emitRead(ctx, user, query.CorrelationID, inventory.StateForbidden, 0, false)
		return Page{}, stateError(inventory.StateForbidden, fmt.Errorf("audit read capability %s denied", AuditReadCapability))
	}

	page, err := s.deps.Source.QueryCorrelationAuditEvents(ctx, ds.CorrelationAuditQuery{
		CorrelationID: query.CorrelationID,
		Limit:         limit,
		Offset:        offset,
	})
	if err != nil {
		s.emitRead(ctx, user, query.CorrelationID, inventory.StateUnavailable, 0, false)
		return Page{}, stateError(inventory.StateUnavailable, fmt.Errorf("audit lifecycle query failed: %w", err))
	}

	if page.Total == 0 {
		// Zero matching events: the correlation is unresolvable from audit
		// traces. Fail closed to not_found; never fall back to a broader
		// query and never return another record's events.
		s.emitRead(ctx, user, query.CorrelationID, inventory.StateNotFound, 0, false)
		return Page{}, stateError(inventory.StateNotFound, fmt.Errorf("no audit events for correlation id"))
	}

	caseID, ok := deriveCaseID(query.CorrelationID, page.Events)
	if !ok {
		// The correlation spans multiple remediation cases: fail closed to
		// not_found rather than return a mixed or partial set.
		s.emitRead(ctx, user, query.CorrelationID, inventory.StateNotFound, page.Total, false)
		return Page{}, stateError(inventory.StateNotFound, fmt.Errorf("correlation id spans multiple remediation cases"))
	}

	result := projectPage(query.CorrelationID, caseID, page, offset, limit)

	s.emitRead(ctx, user, query.CorrelationID, result.State, page.Total, result.Truncated)
	return result, nil
}

// deriveCaseID resolves the single remediation case the correlation's events
// belong to. Payload case refs (rr_name / incident_id) that equal the
// correlation ID are "self" references (DD-AUDIT-CORRELATION-002). More than
// one distinct non-self case ref means the correlation spans cases: the
// caller must fail closed. Events without a case ref inherit the derived
// case.
func deriveCaseID(correlationID string, events []ds.CorrelationAuditEvent) (string, bool) {
	refs := map[string]struct{}{}
	for _, event := range events {
		if ref := event.Attribution.CaseRef; ref != "" && ref != correlationID {
			refs[ref] = struct{}{}
		}
	}
	switch len(refs) {
	case 0:
		return correlationID, true
	case 1:
		for ref := range refs {
			return ref, true
		}
		return correlationID, true
	default:
		return "", false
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
		Time:          source.Timestamp.UTC().Format(time.RFC3339),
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
	}
}

// relatedResource renders the related-resource identity: the typed payload's
// kind/name when present, otherwise the wire resource columns.
func relatedResource(source ds.CorrelationAuditEvent) string {
	kind, name := source.ResourceKind, source.ResourceName
	if kind == "" && name == "" {
		kind, name = source.ResourceType, source.ResourceID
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

// emitRead records the console audit read itself (CC7.2). The correlation ID
// is fingerprinted, never echoed raw, mirroring the policyread read events.
func (s *Service) emitRead(ctx context.Context, user, correlationID string, state inventory.State, total int, truncated bool) {
	if s.deps.Auditor == nil {
		return
	}
	s.deps.Auditor.Emit(ctx, &audit.Event{
		Type:          audit.EventConsoleAuditLifecycleRead,
		CorrelationID: correlationID,
		UserID:        user,
		Detail: map[string]string{
			"result_state":           string(state),
			"correlation_fingerprint": correlationFingerprint(correlationID),
			"total_events":           strconv.Itoa(total),
			"truncated":              strconv.FormatBool(truncated),
		},
	})
}

func correlationFingerprint(correlationID string) string {
	sum := sha256.Sum256([]byte("audit-lifecycle:" + correlationID))
	return "sha256:" + hex.EncodeToString(sum[:])
}
