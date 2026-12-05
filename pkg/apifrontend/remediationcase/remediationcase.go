/*
Copyright 2026 Jordi Gil.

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

// Package remediationcase implements the authenticated, read-only Console
// remediation-case projection described by issue #2757 (BR-API-021,
// BR-CRD-001, BR-AUDIT-005, BR-AUTH-001). It projects RemediationRequest
// records — list, exact case read, and the verified InvestigationSession
// workspace relationship — and fails closed on every unavailable input:
// it never substitutes another record for an unknown reference, never
// fabricates a total, and never exposes session identities beyond the
// documented allowlist.
package remediationcase

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	isv1alpha1 "github.com/jordigilh/kubernaut/api/investigationsession/v1alpha1"
	rrv1alpha1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ds"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/policyread"
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
)

const (
	// ListCapability is the named SAR capability authorizing the Console
	// remediation-case list read (#2757, AC-6).
	ListCapability = "kubernaut_list_remediation_cases"
	// GetCapability is the named SAR capability authorizing one exact
	// Console remediation-case read and its workspace relationship
	// subresource.
	GetCapability = "kubernaut_get_remediation_case"
	// SourceName is the provenance string surfaced in every response
	// envelope; the Console renders it verbatim.
	SourceName = "remediation-request"
	// DefaultLimit is the page size applied when no limit is requested.
	DefaultLimit = 50
	// MaxLimit bounds one list page.
	MaxLimit = 200
	// maxRRIDLength bounds an accepted rr_id path or filter value (SI-10).
	maxRRIDLength = 253
	// auditEnrichmentEventCap bounds the single DataStorage correlation
	// query used for attribution enrichment (auditlifecycle bound
	// precedent, #2749).
	auditEnrichmentEventCap = 200
	// DefaultOperationTimeout bounds one backend read (K8s request
	// source, session cache, DS enrichment) so a stalled upstream cannot
	// hold a Console read open (workflowread/policyread pattern).
	DefaultOperationTimeout = 15 * time.Second
)

// Verification outcomes for the workspace relationship.
const (
	VerificationVerified   = "verified"
	VerificationUnverified = "unverified"
	VerificationMissing    = "missing"
)

// rrGVKAPIVersion/rrGVKKind are the RemediationRequest ownerReference
// identity the IS-specific verification predicate matches against.
const (
	rrOwnerAPIVersion = "kubernaut.ai/v1alpha1"
	rrOwnerKind       = "RemediationRequest"
)

// ErrInvalidQuery marks a malformed Console remediation-case request. The
// handler maps it to RFC 7807 400, distinct from every fail-closed read
// state (SI-10).
var ErrInvalidQuery = errors.New("invalid console remediation case query")

// ErrInvalidRRID reports a malformed remediation-case reference. It is a
// permanent caller defect (SI-10), never a retryable state.
var ErrInvalidRRID = errors.New("invalid remediation case id")

// RequestSource is the narrow RemediationRequest read seam consumed by the
// projection. The bounded policy-read client backs it in production.
type RequestSource interface {
	// ListRequests returns every RemediationRequest in the namespace,
	// unordered.
	ListRequests(ctx context.Context, namespace string) ([]rrv1alpha1.RemediationRequest, error)
	// GetRequest returns the exact RemediationRequest, or nil when no
	// record with that name exists in the namespace.
	GetRequest(ctx context.Context, namespace, name string) (*rrv1alpha1.RemediationRequest, error)
}

// SessionSource is the narrow InvestigationSession read seam (workspace
// relationship). It lists sessions by the FieldIndexRRName index and gates
// reads on cache readiness.
type SessionSource interface {
	// ListSessions returns every InvestigationSession in the namespace
	// whose spec.remediationRequestRef.name matches rrName.
	ListSessions(ctx context.Context, namespace, rrName string) ([]isv1alpha1.InvestigationSession, error)
	// Ready reports whether the session cache can serve reads: either the
	// one-shot startup sync flagged it healthy, or a bounded fresh
	// WaitForCacheSync succeeds (recoverable slow start).
	Ready(ctx context.Context) bool
}

// AuditSource is the narrow DataStorage seam consumed by the degraded-
// optional attribution enrichment. It is intentionally narrower than
// ds.Client.
type AuditSource interface {
	QueryCorrelationAuditEvents(ctx context.Context, opts ds.CorrelationAuditQuery) (ds.CorrelationAuditPage, error)
}

// Authorizer performs the named Console capability SAR. auth.SARChecker
// implements it.
type Authorizer interface {
	Check(ctx context.Context, user string, groups []string, capability string) (bool, error)
}

// Dependencies are the narrow source and authorization seams used by
// Service. The RR request source and session source are REQUIRED seams:
// when nil, the corresponding read fails closed state-only unavailable,
// never a local fallback. The Audit source is deliberately OPTIONAL: a
// nil DS client is the valid nil-DS deployment — the case read stays
// success with the RR-recorded attribution and an explicit
// audit_recorded not-recorded marker (only a RUNTIME DS failure degrades
// the read to partial).
type Dependencies struct {
	Requests   RequestSource
	Sessions   SessionSource
	Audit      AuditSource
	Authorizer Authorizer
	Auditor    audit.Emitter
	Logger     logr.Logger
	Namespace  string
	// OperationTimeout bounds one backend read (K8s request source,
	// session cache, DS enrichment). Zero selects DefaultOperationTimeout
	// (workflowread/policyread pattern).
	OperationTimeout time.Duration
}

// Service owns the Console remediation-case projection boundary.
type Service struct {
	dependencies Dependencies
}

// NewService creates a read-only Console remediation-case projection
// service. Construction never fails: unwired sources fail every read
// closed at read time (state-only unavailable).
func NewService(deps Dependencies) (*Service, error) {
	if deps.Logger.GetSink() == nil {
		deps.Logger = logr.Discard()
	}
	if deps.OperationTimeout <= 0 {
		deps.OperationTimeout = DefaultOperationTimeout
	}
	return &Service{dependencies: deps}, nil
}

// Filters are the validated v1 server-side list filters.
type Filters struct {
	Phase  string
	Kind   string
	Name   string
	Limit  int
	Cursor string
}

// CaseAlertSummary is the RR-spec-sourced alert scope carried by one list
// row. Values come from the recorded RR spec only — never inferred from
// the target.
type CaseAlertSummary struct {
	SignalName string `json:"signal_name"`
	Severity   string `json:"severity,omitempty"`
	SignalType string `json:"signal_type,omitempty"`
}

// CaseSummary is one sanitized list row.
type CaseSummary struct {
	ID          string           `json:"id"`
	Namespace   string           `json:"namespace"`
	Name        string           `json:"name"`
	Phase       string           `json:"phase,omitempty"`
	Kind        string           `json:"kind,omitempty"`
	Target      string           `json:"target,omitempty"`
	Alert       CaseAlertSummary `json:"alert"`
	StartedAt   *time.Time       `json:"started_at,omitempty"`
	CompletedAt *time.Time       `json:"completed_at,omitempty"`
}

// CasePaging is the honest list paging block: no fabricated total.
type CasePaging struct {
	Limit      int    `json:"limit"`
	NextCursor string `json:"next_cursor,omitempty"`
	HasMore    bool   `json:"has_more"`
}

// CaseListPage is the typed list response envelope (snake_case,
// ConsoleReadState vocabulary).
type CaseListPage struct {
	State        inventory.State             `json:"state"`
	RequestID    string                      `json:"request_id,omitempty"`
	Message      string                      `json:"message,omitempty"`
	Source       string                      `json:"source"`
	ObservedAt   time.Time                   `json:"observed_at"`
	Completeness inventory.CompletenessState `json:"completeness"`
	Cases        []CaseSummary               `json:"cases"`
	Paging       CasePaging                  `json:"paging"`
}

// AlertScope is the full RR-spec-sourced alert scope of the case read.
type AlertScope struct {
	SignalName        string            `json:"signal_name"`
	Severity          string            `json:"severity,omitempty"`
	SignalType        string            `json:"signal_type,omitempty"`
	SignalSource      string            `json:"signal_source,omitempty"`
	SignalFingerprint string            `json:"signal_fingerprint,omitempty"`
	SignalLabels      map[string]string `json:"signal_labels,omitempty"`
}

// TargetRef is the sanitized target resource identity.
type TargetRef struct {
	Kind       string `json:"kind,omitempty"`
	Name       string `json:"name,omitempty"`
	Namespace  string `json:"namespace,omitempty"`
	APIVersion string `json:"api_version,omitempty"`
}

// CaseSpec is the recorded spec projection of the case read.
type CaseSpec struct {
	Kind         string     `json:"kind,omitempty"`
	Target       TargetRef  `json:"target"`
	TargetType   string     `json:"target_type,omitempty"`
	ClusterID    string     `json:"cluster_id,omitempty"`
	Alert        AlertScope `json:"alert"`
	FiringTime   *time.Time `json:"firing_time,omitempty"`
	ReceivedTime *time.Time `json:"received_time,omitempty"`
}

// PhaseProgressRead carries the recorded per-phase timestamps.
type PhaseProgressRead struct {
	ProcessingStartTime  *time.Time `json:"processing_start_time,omitempty"`
	AnalyzingStartTime   *time.Time `json:"analyzing_start_time,omitempty"`
	ExecutingStartTime   *time.Time `json:"executing_start_time,omitempty"`
	VerificationDeadline *time.Time `json:"verification_deadline,omitempty"`
}

// ConditionRead is one sanitized metav1.Condition.
type ConditionRead struct {
	Type               string     `json:"type"`
	Status             string     `json:"status"`
	Reason             string     `json:"reason,omitempty"`
	Message            string     `json:"message,omitempty"`
	LastTransitionTime *time.Time `json:"last_transition_time,omitempty"`
}

// CompletionStatusRead carries the terminal outcome attribution.
type CompletionStatusRead struct {
	Outcome              string `json:"outcome,omitempty"`
	FailurePhase         string `json:"failure_phase,omitempty"`
	FailureReason        string `json:"failure_reason,omitempty"`
	RequiresManualReview bool   `json:"requires_manual_review,omitempty"`
	TimeoutPhase         string `json:"timeout_phase,omitempty"`
}

// CaseLifecycle is the recorded lifecycle projection.
type CaseLifecycle struct {
	OverallPhase     string               `json:"overall_phase,omitempty"`
	PhaseProgress    PhaseProgressRead    `json:"phase_progress"`
	Conditions       []ConditionRead      `json:"conditions"`
	StartedAt        *time.Time           `json:"started_at,omitempty"`
	CompletedAt      *time.Time           `json:"completed_at,omitempty"`
	CompletionStatus CompletionStatusRead `json:"completion_status"`
}

// OperatorAuditRead is the mutation attribution (last modifier) from
// Status.OperatorAudit (BR-AUTH-001). It claims nothing about recorded
// decision history broadly.
type OperatorAuditRead struct {
	LastModifiedBy string     `json:"last_modified_by,omitempty"`
	LastModifiedAt *time.Time `json:"last_modified_at,omitempty"`
}

// AuditRecordedRead is the bounded DataStorage enrichment projection.
type AuditRecordedRead struct {
	Initiator   string   `json:"initiator,omitempty"`
	ActingUsers []string `json:"acting_users"`
	Truncated   bool     `json:"truncated"`
}

// CaseAttribution projects the recorded attribution surfaces. OperatorAudit
// is nil when no operator mutation is recorded — the explicit not-recorded
// marker — and AuditRecorded is present only when the bounded DS
// enrichment succeeded.
type CaseAttribution struct {
	OperatorAudit *OperatorAuditRead `json:"operator_audit"`
	AuditRecorded *AuditRecordedRead `json:"audit_recorded,omitempty"`
	NotRecorded   []string           `json:"not_recorded,omitempty"`
}

// CaseRecord is the typed exact-case projection.
type CaseRecord struct {
	ID          string          `json:"id"`
	Namespace   string          `json:"namespace"`
	Name        string          `json:"name"`
	Spec        CaseSpec        `json:"spec"`
	Lifecycle   CaseLifecycle   `json:"lifecycle"`
	Attribution CaseAttribution `json:"attribution"`
}

// CaseDetail is the typed exact-reference response envelope.
type CaseDetail struct {
	State        inventory.State             `json:"state"`
	RequestID    string                      `json:"request_id,omitempty"`
	Message      string                      `json:"message,omitempty"`
	Source       string                      `json:"source"`
	ObservedAt   time.Time                   `json:"observed_at"`
	Freshness    inventory.Freshness         `json:"freshness"`
	Completeness inventory.CompletenessState `json:"completeness"`
	Case         CaseRecord                  `json:"case"`
}

// WorkspaceVerification states how the relationship was resolved.
type WorkspaceVerification struct {
	Outcome string `json:"outcome"`
	Method  string `json:"method"`
}

// WorkspaceRecord exposes ONLY the documented allowlist: session name,
// phase and creation time. It is present ONLY when the verification
// outcome is verified — unverified and missing outcomes withhold all
// session data (AC-6). Never Spec.UserIdentity (JWT sub/groups), never
// the lease holder.
type WorkspaceRecord struct {
	SessionName string     `json:"session_name"`
	Phase       string     `json:"phase,omitempty"`
	CreatedAt   *time.Time `json:"created_at,omitempty"`
}

// WorkspaceDetail is the typed workspace-relationship envelope. It echoes
// the requested rr_id (exact-identity binding) and ALWAYS carries the
// verification outcome (verified|unverified|missing) on a successful
// read; Workspace carries session data only when verified. Denied or
// unresolvable reads return state-only envelopes with no data and no
// counts (AC-6) — Verification is a pointer with omitempty so those
// envelopes never serialize a zero-value (empty-outcome) verification
// object that would violate the wire enum.
type WorkspaceDetail struct {
	State        inventory.State        `json:"state"`
	RequestID    string                 `json:"request_id,omitempty"`
	Message      string                 `json:"message,omitempty"`
	Source       string                 `json:"source"`
	ObservedAt   time.Time              `json:"observed_at"`
	RRID         string                 `json:"rr_id"`
	Verification *WorkspaceVerification `json:"verification,omitempty"`
	Workspace    *WorkspaceRecord       `json:"workspace,omitempty"`
}

// ListCases returns one authorized, sanitized, filtered and paged list of
// remediation cases. The offset cursor is best-effort over a re-listed
// snapshot: concurrent inserts/deletes may skip or duplicate across pages,
// has_more never claims completeness, and no total is fabricated. The
// stale state is never emitted (direct K8s reads are observed-now).
func (s *Service) ListCases(ctx context.Context, user *auth.UserIdentity, filters Filters) (page CaseListPage, err error) {
	state := inventory.StateUnavailable
	defer func() {
		if !policyread.AuditBoundaryRequested(ctx) {
			s.emitRead(ctx, user, audit.EventConsoleRemediationCaseListRead, "", state)
		}
	}()

	if err := ValidateFilters(filters); err != nil {
		// The service reports the fail-safe wire state; the HTTP handler
		// owns the RFC 7807 400 mapping for this permanent caller defect
		// (SI-10), distinct from every fail-closed read state.
		return stateOnlyList(inventory.StateUnavailable), err
	}
	if err := s.authorize(ctx, user, ListCapability); err != nil {
		state = policyread.StateOf(err)
		return stateOnlyList(state), err
	}

	requests, err := s.listRequests(ctx)
	if err != nil {
		state = policyread.StateOf(err)
		return stateOnlyList(state), err
	}

	rows := make([]CaseSummary, 0, len(requests))
	for i := range requests {
		rows = append(rows, summaryFor(&requests[i]))
	}
	rows = applyFilters(rows, filters)
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].Namespace != rows[j].Namespace {
			return rows[i].Namespace < rows[j].Namespace
		}
		return rows[i].Name < rows[j].Name
	})

	page, err = s.slicePage(rows, filters)
	if err != nil {
		state = policyread.StateOf(err)
		return stateOnlyList(state), err
	}
	state = page.State
	return page, nil
}

// slicePage applies the offset cursor. has_more is conservative: a full
// page always reports has_more=true because further-row existence is
// unknown across a re-list (page drift); an empty page with has_more=false
// is the only successful-empty on a non-first page.
func (s *Service) slicePage(rows []CaseSummary, filters Filters) (CaseListPage, error) {
	offset, err := decodeCursor(filters.Cursor)
	if err != nil {
		return CaseListPage{}, fmt.Errorf("%w: %s", ErrInvalidQuery, err.Error())
	}
	limit := filters.Limit
	if limit <= 0 {
		limit = DefaultLimit
	}
	if limit > MaxLimit {
		limit = MaxLimit
	}

	end := offset + limit
	if end > len(rows) {
		end = len(rows)
	}
	page := CaseListPage{
		State:        inventory.StateSuccess,
		Source:       SourceName,
		ObservedAt:   time.Now().UTC(),
		Completeness: inventory.CompletenessComplete,
		Cases:        []CaseSummary{},
		Paging:       CasePaging{Limit: limit},
	}
	if offset < end {
		page.Cases = rows[offset:end]
	}
	page.Paging.HasMore = len(page.Cases) >= limit
	if page.Paging.HasMore {
		page.Paging.NextCursor = encodeCursor(offset + limit)
	}
	if len(page.Cases) == 0 && offset == 0 {
		// First page of an empty (filtered) collection: state empty. An
		// exhausted cursor past the end stays a success page (drift).
		page.State = inventory.StateEmpty
	}
	return page, nil
}

// GetCase returns the exact typed case projection for one referenced
// RemediationRequest. The rr_id is validated before authorization and any
// backend call (SI-10); an unknown reference fails closed not_found and
// never falls back to another record; the resolved case id must equal the
// requested rr_id (exact-identity binding). Attribution enrichment from
// DataStorage is degraded-optional and bounded.
func (s *Service) GetCase(ctx context.Context, user *auth.UserIdentity, rrID string) (detail CaseDetail, err error) {
	state := inventory.StateUnavailable
	defer func() {
		if !policyread.AuditBoundaryRequested(ctx) {
			s.emitRead(ctx, user, audit.EventConsoleRemediationCaseGetRead, rrID, state)
		}
	}()

	if err := ValidateRRID(rrID); err != nil {
		return stateOnlyDetail(inventory.StateUnavailable), err
	}
	if err := s.authorize(ctx, user, GetCapability); err != nil {
		state = policyread.StateOf(err)
		return stateOnlyDetail(state), err
	}

	rr, err := s.getRequest(ctx, rrID)
	if err != nil {
		state = policyread.StateOf(err)
		return stateOnlyDetail(state), err
	}
	if rr == nil {
		state = inventory.StateNotFound
		return stateOnlyDetail(state), &policyread.StateError{State: inventory.StateNotFound, Err: inventory.ErrNotFound}
	}
	// Exact-identity binding: the resolved record must be the requested
	// reference, never a substitution (consumer requirement).
	if rr.Name != rrID {
		state = inventory.StateNotFound
		return stateOnlyDetail(state), &policyread.StateError{State: inventory.StateNotFound, Err: inventory.ErrNotFound}
	}

	observedAt := time.Now().UTC()
	detail = CaseDetail{
		State:        inventory.StateSuccess,
		Source:       SourceName,
		ObservedAt:   observedAt,
		Freshness:    inventory.Freshness{State: inventory.FreshnessFresh, AsOf: observedAt},
		Completeness: inventory.CompletenessComplete,
		Case:         caseRecordFor(rr),
	}

	auditRecorded, degraded := s.enrichAttribution(ctx, rr)
	if auditRecorded != nil {
		detail.Case.Attribution.AuditRecorded = auditRecorded
	} else if s.dependencies.Audit == nil {
		// Explicit not-recorded marker for the DS attribution surface in a
		// nil-DS deployment (#2763 review finding): the primary K8s source
		// fully served the read (success), and the enrichment is omitted —
		// not failed (a runtime failure degrades to partial below).
		detail.Case.Attribution.NotRecorded = append(detail.Case.Attribution.NotRecorded, "audit_recorded")
	}
	if degraded {
		// completeness=partial only ever appears together with
		// state=partial (UT-AF-2757-CASE-009 invariant).
		detail.State = inventory.StatePartial
		detail.Completeness = inventory.CompletenessPartial
	}
	state = detail.State
	return detail, nil
}

// enrichAttribution runs the single bounded DataStorage correlation query
// (correlation_id = RR name, 200-event cap), binding the joined events to
// the current RR's namespace identity. A nil audit source is the
// deliberate nil-DS deployment: the primary K8s source fully served the
// read (success, explicit audit_recorded not-recorded marker). A runtime
// failure or an untrustworthy pagination block degrades the read to
// partial with the RR-recorded data intact.
//
// Identity binding (#2763 review finding): the correlation_id is the RR
// NAME (the Gateway's correlation convention), and DS stores no object
// UID on events, so the strongest available binding is name+namespace.
// Events carrying a DIFFERENT namespace are provably another RR's (same
// name, different namespace) and are excluded. Residual limitation,
// documented here and on the wire schema: retained events from a
// same-name recreated RR in the same namespace cannot be distinguished by
// DS — the enrichment never claims UID-level attribution.
func (s *Service) enrichAttribution(ctx context.Context, rr *rrv1alpha1.RemediationRequest) (*AuditRecordedRead, bool) {
	if s.dependencies.Audit == nil {
		return nil, false
	}
	operationCtx, cancel := context.WithTimeout(ctx, s.dependencies.OperationTimeout)
	defer cancel()
	page, err := s.dependencies.Audit.QueryCorrelationAuditEvents(operationCtx, ds.CorrelationAuditQuery{
		CorrelationID: rr.Name,
		Limit:         auditEnrichmentEventCap,
		Offset:        0,
	})
	if err != nil {
		s.dependencies.Logger.Error(err, "Console remediation-case attribution enrichment failed; serving RR-recorded attribution only", "rr_name", rr.Name)
		return nil, true
	}
	if !page.PaginationKnown {
		s.dependencies.Logger.Error(nil, "Console remediation-case attribution enrichment returned no pagination metadata; serving RR-recorded attribution only", "rr_name", rr.Name)
		return nil, true
	}
	recorded := &AuditRecordedRead{
		ActingUsers: []string{},
		Truncated:   page.HasMore,
	}
	acting := map[string]struct{}{}
	for i := range page.Events {
		event := &page.Events[i]
		if event.Namespace != rr.Namespace {
			// Same correlation name in another namespace — or an event
			// with an EMPTY namespace, whose provenance is unknown — is
			// provably not attributable to this case and is excluded
			// (#2763 CodeRabbit follow-up: empty-namespace events).
			continue
		}
		if recorded.Initiator == "" && event.Attribution.Initiator != "" {
			recorded.Initiator = event.Attribution.Initiator
		}
		if event.Attribution.ActingUser != "" {
			acting[event.Attribution.ActingUser] = struct{}{}
		}
	}
	for actingUser := range acting {
		recorded.ActingUsers = append(recorded.ActingUsers, actingUser)
	}
	sort.Strings(recorded.ActingUsers)
	return recorded, page.HasMore
}

// GetWorkspace returns the verified InvestigationSession relationship for
// one referenced RemediationRequest. The rr_id is validated and authorized
// like the case read; the envelope echoes the requested rr_id and ALWAYS
// carries the verification outcome: verified (with session data),
// unverified (no ownerRef match, forged/stale reference, or ambiguity —
// no session data) or missing (no candidate sessions). Verification uses
// the IS-specific predicate (ownerRef GVK+Name+UID against the RR, no
// Controller requirement — real IS ownerRefs are non-controller).
// Disambiguation: a single candidate resolves directly; with multiple
// candidates exactly one non-terminal (Active/Disconnected) session wins
// and is then verified by the predicate; every other multiple is
// ambiguous and stays unverified.
func (s *Service) GetWorkspace(ctx context.Context, user *auth.UserIdentity, rrID string) (detail WorkspaceDetail, err error) {
	state := inventory.StateUnavailable
	defer func() {
		if !policyread.AuditBoundaryRequested(ctx) {
			s.emitRead(ctx, user, audit.EventConsoleRemediationCaseWorkspaceRead, rrID, state)
		}
	}()

	if err := ValidateRRID(rrID); err != nil {
		return stateOnlyWorkspace(inventory.StateUnavailable, rrID), err
	}
	if err := s.authorize(ctx, user, GetCapability); err != nil {
		state = policyread.StateOf(err)
		return stateOnlyWorkspace(state, rrID), err
	}

	rr, err := s.getRequest(ctx, rrID)
	if err != nil {
		state = policyread.StateOf(err)
		return stateOnlyWorkspace(state, rrID), err
	}
	if rr == nil || rr.Name != rrID {
		// Fail closed not_found, never another record's data.
		state = inventory.StateNotFound
		return stateOnlyWorkspace(state, rrID), &policyread.StateError{State: inventory.StateNotFound, Err: inventory.ErrNotFound}
	}

	sessions, err := s.listSessions(ctx, rrID)
	if err != nil {
		state = policyread.StateOf(err)
		return stateOnlyWorkspace(state, rrID), err
	}

	observedAt := time.Now().UTC()
	detail = WorkspaceDetail{
		State:      inventory.StateSuccess,
		Source:     SourceName,
		ObservedAt: observedAt,
		RRID:       rrID,
	}
	winner := resolveWorkspaceSession(sessions)
	switch {
	case len(sessions) == 0:
		// No candidate sessions index-resolve for this RR: the affordance
		// does not exist (distinct from an unresolvable one).
		detail.Verification = &WorkspaceVerification{Outcome: VerificationMissing, Method: "no-candidate-sessions"}
	case winner == nil:
		// Ambiguity withholds the affordance even when a candidate would
		// verify individually (AC-6: no data, no counts).
		detail.Verification = &WorkspaceVerification{Outcome: VerificationUnverified, Method: "ambiguous-candidate-sessions"}
	case ownerReferenceMatches(winner, rr):
		detail.Verification = &WorkspaceVerification{Outcome: VerificationVerified, Method: "owner-reference-gvk-name-uid"}
		detail.Workspace = workspaceRecordFor(winner)
	default:
		// The disambiguated winner fails the predicate: a no-ownerRef
		// (best-effort backfill gap), forged or stale ownerReference never
		// verifies and never leaks session data.
		detail.Verification = &WorkspaceVerification{Outcome: VerificationUnverified, Method: "owner-reference-unverified"}
	}
	state = detail.State
	return detail, nil
}

// resolveWorkspaceSession applies the disambiguation rule: a single
// candidate resolves directly; with multiple candidates exactly one
// non-terminal (Active/Disconnected) session wins — the takeover shape.
// Every other shape — no candidates, multiple non-terminal candidates, or
// an all-terminal multiple — resolves to nil and withholds the workspace
// data (AC-6: no data, no counts). The verification outcome itself is
// then decided by the IS-specific predicate.
func resolveWorkspaceSession(sessions []isv1alpha1.InvestigationSession) *isv1alpha1.InvestigationSession {
	switch {
	case len(sessions) == 1:
		return &sessions[0]
	case len(sessions) > 1:
		winner := -1
		for i := range sessions {
			if isNonTerminalPhase(sessions[i].Status.Phase) {
				if winner >= 0 {
					// Multiple non-terminal candidates: ambiguous.
					return nil
				}
				winner = i
			}
		}
		if winner >= 0 {
			return &sessions[winner]
		}
		// All-terminal multiple candidates: ambiguous.
		return nil
	}
	return nil
}

// ownerReferenceMatches is the IS-specific verification predicate: the
// session carries an ownerReference whose APIVersion, Kind, Name and UID
// match the referenced RemediationRequest. No Controller requirement
// (deliberate divergence from approvalRequestOwner: the IS creators set
// non-controller ownerRefs). ALL ownerReferences are scanned — a matching
// ref anywhere in the list verifies (adversarial review finding 6: a
// first-GVK-ref short-circuit would ignore a later matching ref). A
// session with no ownerRef, a mismatched GVK/name, or a stale/forged UID
// never verifies.
func ownerReferenceMatches(session *isv1alpha1.InvestigationSession, rr *rrv1alpha1.RemediationRequest) bool {
	if session == nil || rr == nil || len(session.OwnerReferences) == 0 {
		return false
	}
	for i := range session.OwnerReferences {
		ownerRef := &session.OwnerReferences[i]
		if ownerRef.APIVersion == rrOwnerAPIVersion && ownerRef.Kind == rrOwnerKind &&
			ownerRef.Name == rr.Name && ownerRef.UID == rr.UID {
			return true
		}
	}
	return false
}

func isNonTerminalPhase(phase isv1alpha1.SessionPhase) bool {
	return phase == isv1alpha1.SessionPhaseActive || phase == isv1alpha1.SessionPhaseDisconnected
}

func workspaceRecordFor(session *isv1alpha1.InvestigationSession) *WorkspaceRecord {
	record := &WorkspaceRecord{
		SessionName: session.Name,
		Phase:       string(session.Status.Phase),
	}
	if !session.CreationTimestamp.IsZero() {
		created := session.CreationTimestamp.UTC()
		record.CreatedAt = &created
	}
	return record
}

// EmitReadAudit records the final outcome of an HTTP-served Console
// remediation-case read, mirroring clusterread.Service.EmitReadAudit: the
// handler emits exactly one event for the final HTTP outcome.
func (s *Service) EmitReadAudit(ctx context.Context, user *auth.UserIdentity, eventType audit.EventType, rrID string, state inventory.State) {
	s.emitRead(ctx, user, eventType, rrID, state)
}

func (s *Service) authorize(ctx context.Context, user *auth.UserIdentity, capability string) error {
	if user == nil || user.Username == "" {
		return &policyread.StateError{State: inventory.StateForbidden, Err: errors.New("authentication required")}
	}
	if user.IsServiceAccount {
		return &policyread.StateError{State: inventory.StateForbidden, Err: errors.New("service account is not permitted on Console reads")}
	}
	if s.dependencies.Authorizer == nil {
		return &policyread.StateError{State: inventory.StateUnavailable, Err: errors.New("console authorizer unavailable")}
	}
	allowed, err := s.dependencies.Authorizer.Check(ctx, user.Username, user.Groups, capability)
	if err != nil {
		// Fail closed on authorizer errors: an authorization infrastructure
		// failure must never degrade into an allowed read (AC-6).
		return &policyread.StateError{State: inventory.StateUnavailable, Err: fmt.Errorf("console capability check: %w", err)}
	}
	if !allowed {
		return &policyread.StateError{State: inventory.StateForbidden, Err: errors.New("console capability denied")}
	}
	return nil
}

func (s *Service) listRequests(ctx context.Context) ([]rrv1alpha1.RemediationRequest, error) {
	if s.dependencies.Requests == nil {
		return nil, &policyread.StateError{State: inventory.StateUnavailable, Err: errors.New("remediation request source unavailable")}
	}
	if s.dependencies.Namespace == "" {
		return nil, &policyread.StateError{State: inventory.StateUnavailable, Err: errors.New("remediation request namespace unconfigured")}
	}
	operationCtx, cancel := context.WithTimeout(ctx, s.dependencies.OperationTimeout)
	defer cancel()
	requests, err := s.dependencies.Requests.ListRequests(operationCtx, s.dependencies.Namespace)
	if err != nil {
		return nil, &policyread.StateError{State: inventory.StateUnavailable, Err: fmt.Errorf("list remediation requests: %w", err)}
	}
	return requests, nil
}

func (s *Service) getRequest(ctx context.Context, rrID string) (*rrv1alpha1.RemediationRequest, error) {
	if s.dependencies.Requests == nil {
		return nil, &policyread.StateError{State: inventory.StateUnavailable, Err: errors.New("remediation request source unavailable")}
	}
	if s.dependencies.Namespace == "" {
		return nil, &policyread.StateError{State: inventory.StateUnavailable, Err: errors.New("remediation request namespace unconfigured")}
	}
	operationCtx, cancel := context.WithTimeout(ctx, s.dependencies.OperationTimeout)
	defer cancel()
	rr, err := s.dependencies.Requests.GetRequest(operationCtx, s.dependencies.Namespace, rrID)
	if err != nil {
		return nil, &policyread.StateError{State: inventory.StateUnavailable, Err: fmt.Errorf("get remediation request: %w", err)}
	}
	return rr, nil
}

func (s *Service) listSessions(ctx context.Context, rrName string) ([]isv1alpha1.InvestigationSession, error) {
	if s.dependencies.Sessions == nil {
		return nil, &policyread.StateError{State: inventory.StateUnavailable, Err: errors.New("investigation session source unavailable")}
	}
	if s.dependencies.Namespace == "" {
		return nil, &policyread.StateError{State: inventory.StateUnavailable, Err: errors.New("investigation session namespace unconfigured")}
	}
	// The readiness gate's fresh WaitForCacheSync attempt shares the
	// operation deadline: a stalled cache sync fails the read closed
	// rather than holding it open.
	operationCtx, cancel := context.WithTimeout(ctx, s.dependencies.OperationTimeout)
	defer cancel()
	if !s.dependencies.Sessions.Ready(operationCtx) {
		return nil, &policyread.StateError{State: inventory.StateUnavailable, Err: errors.New("investigation session cache not ready")}
	}
	sessions, err := s.dependencies.Sessions.ListSessions(operationCtx, s.dependencies.Namespace, rrName)
	if err != nil {
		return nil, &policyread.StateError{State: inventory.StateUnavailable, Err: fmt.Errorf("list investigation sessions: %w", err)}
	}
	return sessions, nil
}

// ValidateRRID bounds the accepted rr_id path value (SI-10): remediation
// names are DNS-1123-like; injection-bearing input is rejected before
// authorization and any backend call.
func ValidateRRID(rrID string) error {
	if rrID == "" {
		return fmt.Errorf("%w: empty", ErrInvalidRRID)
	}
	if len(rrID) > maxRRIDLength {
		return fmt.Errorf("%w: exceeds %d characters", ErrInvalidRRID, maxRRIDLength)
	}
	// Bare dot references are path-traversal-shaped and never valid
	// names; dot-containing names (rr.alpha) stay accepted (#2763
	// re-review finding 6).
	if rrID == "." || rrID == ".." {
		return fmt.Errorf("%w: bare dot reference", ErrInvalidRRID)
	}
	for _, r := range rrID {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '.', r == '_':
		default:
			return fmt.Errorf("%w: unsupported character %q", ErrInvalidRRID, r)
		}
	}
	return nil
}

// ValidateFilters checks the server-side list filters (SI-10): bounded
// phase/kind/name values, limit within 1..MaxLimit (0 = default), cursor a
// well-formed opaque forward cursor.
func ValidateFilters(filters Filters) error {
	if filters.Phase != "" && !validPhase(filters.Phase) {
		return fmt.Errorf("%w: phase must be a canonical remediation phase", ErrInvalidQuery)
	}
	if filters.Kind != "" && !boundedToken(filters.Kind) {
		return fmt.Errorf("%w: kind must be a bounded resource kind", ErrInvalidQuery)
	}
	if filters.Name != "" {
		if err := ValidateRRID(filters.Name); err != nil {
			return fmt.Errorf("%w: name must be a bounded remediation request name", ErrInvalidQuery)
		}
	}
	if filters.Limit < 0 || filters.Limit > MaxLimit {
		return fmt.Errorf("%w: limit must be between 0 and %d", ErrInvalidQuery, MaxLimit)
	}
	if _, err := decodeCursor(filters.Cursor); err != nil {
		return fmt.Errorf("%w: cursor is invalid", ErrInvalidQuery)
	}
	return nil
}

func validPhase(phase string) bool {
	switch rrv1alpha1.RemediationPhase(phase) {
	case rrv1alpha1.PhasePending, rrv1alpha1.PhaseProcessing, rrv1alpha1.PhaseAnalyzing,
		rrv1alpha1.PhaseAwaitingApproval, rrv1alpha1.PhaseExecuting, rrv1alpha1.PhaseVerifying,
		rrv1alpha1.PhaseBlocked, rrv1alpha1.PhaseCancelling, rrv1alpha1.PhaseCompleted,
		rrv1alpha1.PhaseFailed, rrv1alpha1.PhaseTimedOut, rrv1alpha1.PhaseSkipped,
		rrv1alpha1.PhaseCancelled:
		return true
	}
	return false
}

// boundedToken accepts a PascalCase-ish Kubernetes kind token with
// charset sanity but NO length cap: the list returns stored target kinds
// whose CRD field carries no length limit, so the filter must accept
// every projectable kind (#2763 round-3 finding 12).
func boundedToken(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '.':
		default:
			return false
		}
	}
	return true
}

func applyFilters(rows []CaseSummary, filters Filters) []CaseSummary {
	if filters.Phase == "" && filters.Kind == "" && filters.Name == "" {
		return rows
	}
	kept := rows[:0]
	for _, row := range rows {
		if filters.Phase != "" && row.Phase != filters.Phase {
			continue
		}
		if filters.Kind != "" && row.Kind != filters.Kind {
			continue
		}
		if filters.Name != "" && row.Name != filters.Name {
			continue
		}
		kept = append(kept, row)
	}
	return kept
}

// summaryFor projects one list row from the recorded RR.
func summaryFor(rr *rrv1alpha1.RemediationRequest) CaseSummary {
	return CaseSummary{
		ID:          rr.Name,
		Namespace:   rr.Namespace,
		Name:        rr.Name,
		Phase:       string(rr.Status.OverallPhase),
		Kind:        rr.Spec.TargetResource.Kind,
		Target:      targetDisplay(rr),
		Alert:       CaseAlertSummary{SignalName: rr.Spec.SignalName, Severity: rr.Spec.Severity, SignalType: rr.Spec.SignalType},
		StartedAt:   timePtr(rr.Status.StartTime),
		CompletedAt: timePtr(rr.Status.CompletedAt),
	}
}

func targetDisplay(rr *rrv1alpha1.RemediationRequest) string {
	target := rr.Spec.TargetResource
	switch {
	case target.Kind != "" && target.Name != "":
		return target.Kind + "/" + target.Name
	case target.Name != "":
		return target.Name
	default:
		return target.Kind
	}
}

// caseRecordFor projects the full typed case read. The alert scope is
// sourced from the RR spec only — a target-only RR yields an empty alert
// scope with provenance, never an inference from the target.
func caseRecordFor(rr *rrv1alpha1.RemediationRequest) CaseRecord {
	progress := rr.Status.GetPhaseProgress()
	record := CaseRecord{
		ID:        rr.Name,
		Namespace: rr.Namespace,
		Name:      rr.Name,
		Spec: CaseSpec{
			Kind:       rr.Spec.TargetResource.Kind,
			Target:     TargetRef{Kind: rr.Spec.TargetResource.Kind, Name: rr.Spec.TargetResource.Name, Namespace: rr.Spec.TargetResource.Namespace, APIVersion: rr.Spec.TargetResource.APIVersion},
			TargetType: rr.Spec.TargetType,
			ClusterID:  rr.Spec.ClusterID,
			Alert: AlertScope{
				SignalName:        rr.Spec.SignalName,
				Severity:          rr.Spec.Severity,
				SignalType:        rr.Spec.SignalType,
				SignalSource:      rr.Spec.SignalSource,
				SignalFingerprint: rr.Spec.SignalFingerprint,
				SignalLabels:      rr.Spec.SignalLabels,
			},
			FiringTime:   timePtr(&rr.Spec.FiringTime),
			ReceivedTime: timePtr(&rr.Spec.ReceivedTime),
		},
		Lifecycle: CaseLifecycle{
			OverallPhase:  string(rr.Status.OverallPhase),
			PhaseProgress: PhaseProgressRead{ProcessingStartTime: timePtr(progress.ProcessingStartTime), AnalyzingStartTime: timePtr(progress.AnalyzingStartTime), ExecutingStartTime: timePtr(progress.ExecutingStartTime), VerificationDeadline: timePtr(progress.VerificationDeadline)},
			Conditions:    conditionsFor(rr),
			StartedAt:     timePtr(rr.Status.StartTime),
			CompletedAt:   timePtr(rr.Status.CompletedAt),
		},
	}
	if completion := rr.Status.GetCompletionStatus(); completion != nil {
		record.Lifecycle.CompletionStatus = CompletionStatusRead{
			Outcome:              completion.Outcome,
			RequiresManualReview: completion.RequiresManualReview,
		}
		if completion.FailurePhase != nil {
			record.Lifecycle.CompletionStatus.FailurePhase = string(*completion.FailurePhase)
		}
		if completion.FailureReason != nil {
			record.Lifecycle.CompletionStatus.FailureReason = *completion.FailureReason
		}
		if completion.TimeoutPhase != nil {
			record.Lifecycle.CompletionStatus.TimeoutPhase = string(*completion.TimeoutPhase)
		}
	}
	if operatorAudit := rr.Status.OperatorAudit; operatorAudit != nil && (operatorAudit.LastModifiedBy != "" || operatorAudit.LastModifiedAt != nil) {
		record.Attribution.OperatorAudit = &OperatorAuditRead{
			LastModifiedBy: operatorAudit.LastModifiedBy,
			LastModifiedAt: timePtr(operatorAudit.LastModifiedAt),
		}
	} else {
		// Explicit not-recorded marker: the RR records no operator
		// mutation (distinct from not_found).
		record.Attribution.NotRecorded = []string{"operator_audit"}
	}
	return record
}

func conditionsFor(rr *rrv1alpha1.RemediationRequest) []ConditionRead {
	conditions := make([]ConditionRead, 0, len(rr.Status.Conditions))
	for i := range rr.Status.Conditions {
		condition := &rr.Status.Conditions[i]
		conditions = append(conditions, ConditionRead{
			Type:               condition.Type,
			Status:             string(condition.Status),
			Reason:             condition.Reason,
			Message:            condition.Message,
			LastTransitionTime: timePtr(&condition.LastTransitionTime)})
	}
	return conditions
}

func timePtr(source *metav1.Time) *time.Time {
	if source == nil || source.IsZero() {
		return nil
	}
	value := source.UTC()
	return &value
}

func encodeCursor(offset int) string {
	return "v1:" + strconv.Itoa(offset)
}

func decodeCursor(cursor string) (int, error) {
	if cursor == "" {
		return 0, nil
	}
	if !strings.HasPrefix(cursor, "v1:") {
		return 0, errors.New("cursor prefix is invalid")
	}
	// Require a nonempty ASCII-digits-only suffix before converting:
	// strconv.Atoi alone also accepts signed offsets like "+1" and "-1"
	// (#2763 review finding 6).
	offsetDigits := strings.TrimPrefix(cursor, "v1:")
	if offsetDigits == "" {
		return 0, errors.New("cursor offset is empty")
	}
	for i := 0; i < len(offsetDigits); i++ {
		if offsetDigits[i] < '0' || offsetDigits[i] > '9' {
			return 0, errors.New("cursor offset is not a forward offset")
		}
	}
	offset, err := strconv.Atoi(offsetDigits)
	if err != nil || offset < 0 {
		return 0, errors.New("cursor offset is invalid")
	}
	if offset == 0 {
		// A SUPPLIED cursor must advance past the first page: server-issued
		// continuations always encode an offset of at least one row, so
		// v1:0 is a malformed hand-crafted cursor, not a first-page
		// request (an omitted cursor is the first page, #2763 round-3
		// finding 13).
		return 0, errors.New("cursor offset must advance past the first page")
	}
	return offset, nil
}

func stateOnlyList(state inventory.State) CaseListPage {
	return CaseListPage{State: state, Source: SourceName, Completeness: inventory.CompletenessPartial}
}

func stateOnlyDetail(state inventory.State) CaseDetail {
	return CaseDetail{State: state, Source: SourceName, Completeness: inventory.CompletenessPartial}
}

// stateOnlyWorkspace builds the fail-closed envelope used on error paths.
// The handler serializes these reads through the generic
// consoleStateEnvelope, but WorkspaceDetail itself must also stay
// enum-safe if ever marshaled directly: Verification stays nil (omitempty)
// so no zero-value {"outcome":"","method":""} object can reach the wire.
func stateOnlyWorkspace(state inventory.State, rrID string) WorkspaceDetail {
	return WorkspaceDetail{State: state, Source: SourceName, RRID: rrID}
}

func (s *Service) emitRead(ctx context.Context, user *auth.UserIdentity, eventType audit.EventType, rrID string, state inventory.State) {
	if s.dependencies.Auditor == nil {
		return
	}
	detail := map[string]string{
		"result_state": string(state),
		"operation":    "read",
	}
	// A malformed rr_id (adversarial input) is recorded without the
	// reference rather than dropped: echoing it would fail DataStorage-
	// side payload validation and lose the AU-2/AU-3 record of the
	// attempt itself.
	if rrID != "" && ValidateRRID(rrID) == nil {
		detail["rr_name"] = rrID
	}
	// Correlation decision (adversarial review finding 7, #2757): like
	// every Console read audit (#2749/#2750), this event correlates by the
	// REQUEST id, not the RR name — a read-audit event joining the
	// business correlation's audit stream would append events to the very
	// correlation it reads and make unknown correlations "resolvable" from
	// their own read events. Console-read reconstruction by remediation_id
	// is therefore served by the typed payload's rr_name detail field
	// (BR-AUDIT-005 forensic join), not the correlation_id column.
	event := &audit.Event{Type: eventType, RequestID: policyread.RequestIDFromContext(ctx), CorrelationID: policyread.RequestIDFromContext(ctx), Detail: detail}
	if user != nil {
		event.UserID = user.Username
	}
	s.dependencies.Auditor.Emit(ctx, event)
}
