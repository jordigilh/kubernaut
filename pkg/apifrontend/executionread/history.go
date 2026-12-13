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

// history.go implements the audit-reconstructed Console execution-HISTORY
// sibling reads (Issue #2833 Milestone C, BR-API-021, BR-AUDIT-005 v2.0 —
// SOC2 CC7.2 reconstruction provenance, FedRAMP AC-6 least privilege,
// AU-11 window honesty, SI-10 input validation, OWASP ASVS V4.1/V4.3
// deny-by-default per-route capabilities).
//
// These reads are deliberately SEPARATE from the live CR reads in this
// package: the envelope source const is "workflow-execution-history" (the
// Console renders live and reconstructed records as separately qualified
// dimensions and must never merge them), and the authorizing capabilities
// are distinct (kubernaut_list_workflow_execution_history /
// kubernaut_get_workflow_execution_history) so a live-only grant can never
// widen a reconstruction read and vice versa (negative-test proven).
//
// Provenance: rows are reconstructed solely from the DS audit trail
// (Milestone B's GET /api/v1/remediation-history/executions). observed_at
// is the time of reconstruction. No dimension is ever fabricated: every
// dimension that could not be reconstructed is carried as an explicit
// missing_fields marker ("dimension: reason"). The effectiveness score is
// NEVER attached on this seam (F3+F4, #4905419868/#4905419870): the DS
// score query is cluster-unqualified while the row scan is windowed, so
// each reconstructed row carries the explicit absence marker instead
// until the cluster-qualified DS query (the recorded DS-lane follow-up)
// ships — the LIVE execution read keeps its effectiveness dimension
// (current_spec_hash requires a live assessment and is therefore always
// marked missing on a reconstruction).

package executionread

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ds"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/projection"
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
)

const (
	// HistoryListCapability is the named SAR capability authorizing the
	// Console audit-reconstructed execution-history LIST read (#2833,
	// AC-6). It is deliberately distinct from the live list capability
	// (ASVS V4.1 deny-by-default: the live capability must NOT open the
	// reconstruction route and vice versa).
	HistoryListCapability = "kubernaut_list_workflow_execution_history"
	// HistoryGetCapability is the named SAR capability authorizing one
	// exact audit-reconstructed execution-history read (detail plus the
	// verification dimensions carried by the reconstruction row).
	HistoryGetCapability = "kubernaut_get_workflow_execution_history"
	// HistorySourceName is the provenance string surfaced in every
	// history response envelope. It is NEVER "workflow-execution" — the
	// Console renders live and reconstructed records as separately
	// qualified dimensions and must never merge them.
	HistorySourceName = "workflow-execution-history"
	// HistoryDefaultLimit is the page size applied when no limit is
	// requested (the DS Milestone B default, echoed in the paging block).
	HistoryDefaultLimit = ds.ExecutionHistoryDefaultLimit
	// HistoryMaxLimit bounds one list page (the DS Milestone B maximum).
	HistoryMaxLimit = ds.ExecutionHistoryMaxLimit
	// DefaultHistoryTier1Window is the DS default tier-1 window bound,
	// used by AF validation to reject a tier1Window that would exceed the
	// effective tier-2 window (SI-10 fail closed before the DS call).
	DefaultHistoryTier1Window = 24 * time.Hour
	// DefaultHistoryTier2Window is the DS default tier-2 (effective LIST)
	// window bound used by the same validation.
	DefaultHistoryTier2Window = 2160 * time.Hour
	// maxHistoryCorrelationIDLength bounds an accepted correlationId
	// filter value (SI-10): correlation ids are RemediationRequest names.
	maxHistoryCorrelationIDLength = 253
	// maxHistoryClusterIDLength bounds an accepted clusterId filter value
	// (SI-10): fleet cluster identities are DNS-like names.
	maxHistoryClusterIDLength = 253
	// maxHistoryCursorLength bounds an accepted opaque cursor (SI-10).
	maxHistoryCursorLength = 512
	// maxHistoryDetailScanPages bounds the exact-read resolution scan:
	// the DS route exposes only the LIST/correlation query (no
	// execution-id-keyed lookup exists yet), so the exact read resolves
	// the id by scanning windowed DS pages until a matching
	// execution_name row is found. The bound keeps a hostile or degraded
	// backend from holding the read open; exhausting it fails closed
	// unavailable (never a fabricated not_found).
	maxHistoryDetailScanPages = 25

	// reasonEffectivenessSeam is the honest absence reason for the
	// effectiveness dimension on the reconstruction seam (F3+F4,
	// #4905419868/#4905419870): the DS score query is cluster-unqualified
	// while the reconstruction row scan is windowed, so no reconstructed
	// row can be proven safe from cross-cluster/window score pollution
	// until the cluster-qualified DS score query (the recorded DS-lane
	// follow-up) ships. The score stays absent-by-seam — the LIVE read
	// keeps its ConsoleExecutionEffectiveness dimension.
	reasonEffectivenessSeam = "cluster-unqualified effectiveness seam — see DS follow-up"
	// dimEffectiveness is the marked dimension name.
	dimEffectiveness = "effectiveness"
)

// historyEffectivenessSeamMarker is the structured per-dimension marker
// carried by every reconstructed row's missing_fields ("dimension:
// reason" — the schema-supported form).
const historyEffectivenessSeamMarker = dimEffectiveness + ": " + reasonEffectivenessSeam

// ErrInvalidHistoryQuery marks a malformed Console history request. The
// handler maps it to RFC 7807 400, distinct from every fail-closed read
// state (SI-10).
var ErrInvalidHistoryQuery = errors.New("invalid console execution history query")

// ExecutionHistorySource is the narrow DataStorage audit-reconstruction
// seam consumed by the history reads. It is intentionally narrower than
// ds.Client; the production *ds.OgenClient satisfies it.
type ExecutionHistorySource interface {
	// ListExecutionHistory returns one bounded page of audit-reconstructed
	// execution-history rows from the DS route (Milestone B), with the
	// echoed effective window (AU-11) and the opaque continuation cursor.
	ListExecutionHistory(ctx context.Context, opts ds.ExecutionHistoryQuery) (ds.ExecutionHistoryPage, error)
}

// HistoryFilters are the validated v1 server-side history list filters.
// Zero windows mean "DS default"; a zero limit means "DS default page
// size"; an empty cursor is the first page.
type HistoryFilters struct {
	CorrelationID string
	Tier1Window   time.Duration
	Tier2Window   time.Duration
	ClusterID     string
	Limit         int
	Cursor        string
}

// HistoryWindowRead is the echoed effective window actually served (AU-11:
// the bounds of what was reconstructed, never an implied total).
// events_truncated propagates the DS audit-event retrieval-cap signal:
// when true, the page was built from the newest retained events and must
// not be read as the complete in-window population (#2833 review round 1).
type HistoryWindowRead struct {
	Tier1Window     string     `json:"tier1_window"`
	Tier2Window     string     `json:"tier2_window"`
	EffectiveWindow string     `json:"effective_window"`
	Applied         bool       `json:"applied"`
	EventsTruncated bool       `json:"events_truncated"`
	Since           *time.Time `json:"since,omitempty"`
	Until           *time.Time `json:"until,omitempty"`
}

// HistoryPagingRead is the honest history paging block: the effective page
// size used, the opaque DS continuation when more rows exist, and no
// fabricated total.
type HistoryPagingRead struct {
	Limit      int    `json:"limit"`
	NextCursor string `json:"next_cursor,omitempty"`
	HasMore    bool   `json:"has_more"`
}

// HistoryWorkflowRead is the reconstructed workflow snapshot reference.
// action_type is deliberately absent: no audit event in the reconstruction
// set carries it, so it is surfaced as a per-row missing_fields marker
// instead of a fabricated value.
type HistoryWorkflowRead struct {
	WorkflowID   string `json:"workflow_id,omitempty"`
	WorkflowName string `json:"workflow_name,omitempty"`
	Version      string `json:"version,omitempty"`
}

// HistoryTargetRead is the reconstructed target identity of the execution.
type HistoryTargetRead struct {
	Resource  string `json:"resource"`
	ClusterID string `json:"cluster_id,omitempty"`
}

// HistoryPhaseStepRead is one reconstructed phase-trajectory entry, in
// event order.
type HistoryPhaseStepRead struct {
	Phase         string     `json:"phase"`
	PreviousPhase string     `json:"previous_phase,omitempty"`
	Timestamp     *time.Time `json:"timestamp,omitempty"`
}

// HistoryFailureRead is the sanitized reconstructed failure projection.
// The recorded free-text failure message is never surfaced (the live
// execution read's #2776 redaction precedent); was_execution_failure is
// carried only when the audit event recorded it — an unset flag is an
// unknown, never a fabricated false.
type HistoryFailureRead struct {
	Reason              string `json:"reason,omitempty"`
	FailedTask          string `json:"failed_task,omitempty"`
	FailedStep          string `json:"failed_step,omitempty"`
	WasExecutionFailure *bool  `json:"was_execution_failure,omitempty"`
}

// HistoryRowError is the explicit contradictory-chain row error carried
// verbatim from the DS reconstruction (the row fails closed: DS withholds
// the derived dimensions and AF never back-fills them).
type HistoryRowError struct {
	Code   string `json:"code"`
	Detail string `json:"detail"`
}

// HistoryLifecycleRead is the reconstructed EffectivenessAssessment
// lifecycle dimension, verbatim CRD vocabulary.
type HistoryLifecycleRead struct {
	Phase            string     `json:"phase"`
	AssessmentReason string     `json:"assessment_reason,omitempty"`
	CompletedAt      *time.Time `json:"completed_at,omitempty"`
	ValidityDeadline *time.Time `json:"validity_deadline,omitempty"`
}

// HistoryApplicationRead is the reconstructed RemediationRequest
// application-state dimension. The CRD-level outcome is carried verbatim
// (crd_outcome -> outcome).
type HistoryApplicationRead struct {
	OverallPhase string `json:"overall_phase,omitempty"`
	Outcome      string `json:"outcome,omitempty"`
}

// HistoryHashRead is the reconstructed hash-comparison evidence. The
// current-spec hash requires a live assessment and is therefore NEVER part
// of a reconstruction (always a missing_fields marker).
type HistoryHashRead struct {
	PreRemediationSpecHash  string `json:"pre_remediation_spec_hash,omitempty"`
	PostRemediationSpecHash string `json:"post_remediation_spec_hash,omitempty"`
	HashMatch               *bool  `json:"hash_match,omitempty"`
}

// HistoryComponentsRead projects the recorded per-component
// assessed/score pairs (health/alert/metrics) onto the same
// separately-qualified component-score vocabulary the live read uses.
type HistoryComponentsRead struct {
	Health  ComponentScoreRead `json:"health"`
	Hash    HistoryHashRead    `json:"hash"`
	Alert   ComponentScoreRead `json:"alert"`
	Metrics ComponentScoreRead `json:"metrics"`
}

// HistoryAssessmentRead is the separately qualified reconstructed
// assessment dimension.
type HistoryAssessmentRead struct {
	AssessmentReason string                `json:"assessment_reason,omitempty"`
	Components       HistoryComponentsRead `json:"components"`
}

// HistorySignalRead is the reconstructed signal (alert resolution)
// dimension: the alert component's assessed/score pair plus the recorded
// signal evidence, never merged into one status.
type HistorySignalRead struct {
	ComponentScoreRead
	Name          string `json:"name,omitempty"`
	AlertResolved *bool  `json:"alert_resolved,omitempty"`
	ActiveCount   *int32 `json:"active_count,omitempty"`
}

// HistoryVerificationRead is the separately qualified reconstructed
// verification dimension set. Every dimension is independently sourced and
// optional: an absent dimension is carried on the row's missing_fields,
// never coerced. Effectiveness is schema-declared but NEVER populated on a
// reconstruction (F3+F4, #4905419868/#4905419870) — the history lane's
// enrichment path is removed and the dimension surfaces as the explicit
// row marker; the field stays because the Console schema declares it and
// the live lane's ConsoleExecutionEffectiveness keeps its own surface.
type HistoryVerificationRead struct {
	Lifecycle     *HistoryLifecycleRead   `json:"lifecycle,omitempty"`
	Application   *HistoryApplicationRead `json:"application,omitempty"`
	Assessment    *HistoryAssessmentRead  `json:"assessment,omitempty"`
	Effectiveness *EffectivenessRead      `json:"effectiveness,omitempty"`
	Signal        *HistorySignalRead      `json:"signal,omitempty"`
	Recovery      *ComponentScoreRead     `json:"recovery,omitempty"`
}

// HistoryRow is one sanitized audit-reconstructed execution row mapped
// onto the Console execution vocabulary wherever reconstructable. Identity
// is required: rows without a reconstructable execution name cannot be
// identified by the Console and are skipped by the list (the page degrades
// to partial, never silently shrinking the history).
type HistoryRow struct {
	ID            string                   `json:"id"`
	Namespace     string                   `json:"namespace,omitempty"`
	ClusterID     string                   `json:"cluster_id,omitempty"`
	CorrelationID string                   `json:"correlation_id,omitempty"`
	Workflow      *HistoryWorkflowRead     `json:"workflow,omitempty"`
	Target        *HistoryTargetRead       `json:"target,omitempty"`
	Phase         string                   `json:"phase,omitempty"`
	PhaseHistory  []HistoryPhaseStepRead   `json:"phase_history,omitempty"`
	CreatedAt     *time.Time               `json:"created_at,omitempty"`
	StartedAt     *time.Time               `json:"started_at,omitempty"`
	CompletedAt   *time.Time               `json:"completed_at,omitempty"`
	Duration      string                   `json:"duration,omitempty"`
	Failure       *HistoryFailureRead      `json:"failure,omitempty"`
	Error         *HistoryRowError         `json:"error,omitempty"`
	Verification  *HistoryVerificationRead `json:"verification,omitempty"`
	// Completeness mirrors the DS row: complete = every recordable
	// dimension was reconstructed from the events present; partial = at
	// least one recordable dimension is missing or the row carries an
	// error.
	Completeness  string   `json:"completeness"`
	MissingFields []string `json:"missing_fields,omitempty"`
}

// ExecutionHistoryListPage is the typed history list response envelope.
// The stale freshness state never applies to a reconstruction (it is not a
// live CR read), so the envelope carries no freshness block at all — the
// observed_at timestamp IS the reconstruction time (CC7.2 provenance).
type ExecutionHistoryListPage struct {
	State        inventory.State             `json:"state"`
	RequestID    string                      `json:"request_id,omitempty"`
	Message      string                      `json:"message,omitempty"`
	Source       string                      `json:"source"`
	ObservedAt   time.Time                   `json:"observed_at"`
	Completeness inventory.CompletenessState `json:"completeness"`
	Executions   []HistoryRow                `json:"executions"`
	Window       HistoryWindowRead           `json:"window"`
	Paging       HistoryPagingRead           `json:"paging"`
}

// ExecutionHistoryDetail is the typed exact history read response
// envelope: the detail and verification dimensions travel together on one
// reconstructed row (the reconstruction is a single DS unit — the live
// family's detail/verification split exists because the live read resolves
// the K8s chain per read).
type ExecutionHistoryDetail struct {
	State         inventory.State             `json:"state"`
	RequestID     string                      `json:"request_id,omitempty"`
	Message       string                      `json:"message,omitempty"`
	Source        string                      `json:"source"`
	ObservedAt    time.Time                   `json:"observed_at"`
	Completeness  inventory.CompletenessState `json:"completeness"`
	MissingFields []string                    `json:"missing_fields,omitempty"`
	ExecutionID   string                      `json:"execution_id"`
	Execution     *HistoryRow                 `json:"execution,omitempty"`
}

// ListExecutionHistory returns one authorized, sanitized, filtered and
// paged list of audit-reconstructed execution-history rows. Rows are
// reconstructions from the DS audit trail only — deleted
// WorkflowExecutions appear as long as their audit events survive within
// the effective window. The response echoes the effective window actually
// served (AU-11) and never implies a total. The per-row effectiveness
// score is never part of a reconstruction (F3+F4, #4905419870): every row
// carries the explicit seam marker; an unidentifiable row (no
// reconstructable execution name) degrades the page to partial instead of
// silently shrinking it.
func (s *Service) ListExecutionHistory(ctx context.Context, user *auth.UserIdentity, filters HistoryFilters) (page ExecutionHistoryListPage, err error) {
	state := inventory.StateUnavailable
	// F1 (#4905414502, AU-2): the rejected read's audit event is emitted
	// WITHOUT the invalid cluster_id (the deferred payload builder keeps
	// filter_fingerprint + result_state — the typed audit record would
	// reject an unvalidated cluster identity and drop the event, making a
	// rejected read unauditable). The identity is re-armed only after the
	// filters validate.
	auditClusterID := ""
	defer func() {
		if !projection.AuditBoundaryRequested(ctx) {
			s.emitHistoryRead(ctx, user, audit.EventConsoleExecutionHistoryListRead, state, historyFilterFingerprint(filters), "", auditClusterID)
		}
	}()

	if err := ValidateHistoryFilters(filters); err != nil {
		// The service reports the fail-safe wire state; the HTTP handler
		// owns the RFC 7807 400 mapping for this permanent caller defect
		// (SI-10), distinct from every fail-closed read state.
		return stateOnlyHistoryList(inventory.StateUnavailable), err
	}
	// The filters validated: the cluster identity is trusted audit material
	// again (F1 — rejected reads audit without it, valid reads carry it).
	auditClusterID = filters.ClusterID
	if err := s.authorize(ctx, user, HistoryListCapability); err != nil {
		state = projection.StateOf(err)
		return stateOnlyHistoryList(state), err
	}
	if s.dependencies.ExecutionHistory == nil {
		err = &projection.StateError{State: inventory.StateUnavailable, Err: errors.New("execution history source unavailable")}
		state = inventory.StateUnavailable
		return stateOnlyHistoryList(state), err
	}

	operationCtx, cancel := context.WithTimeout(ctx, s.dependencies.OperationTimeout)
	defer cancel()
	backendPage, err := s.dependencies.ExecutionHistory.ListExecutionHistory(operationCtx, ds.ExecutionHistoryQuery{
		CorrelationID: filters.CorrelationID,
		Tier1Window:   filters.Tier1Window,
		Tier2Window:   filters.Tier2Window,
		ClusterID:     filters.ClusterID,
		Limit:         filters.Limit,
		Cursor:        filters.Cursor,
	})
	if err != nil {
		// F2 (#4905419864): a DS caller-input rejection (bad cursor syntax,
		// window inversions the Console could not pre-validate — e.g. a
		// drift between the two validations) is a permanent caller defect:
		// it maps to ErrInvalidHistoryQuery so the handler answers RFC 7807
		// 400, distinct from every fail-closed read state. Transport and
		// server failures stay unavailable.
		if errors.Is(err, ds.ErrInvalidExecutionHistoryQuery) {
			s.dependencies.Logger.Info("DataStorage execution-history query rejected as invalid for Console history list read",
				"error", err.Error())
			err = &projection.StateError{State: inventory.StateUnavailable,
				Err: fmt.Errorf("%w: datastorage rejected the history query: %w", ErrInvalidHistoryQuery, err)}
			state = inventory.StateUnavailable
			return stateOnlyHistoryList(state), err
		}
		s.dependencies.Logger.Error(err, "DataStorage execution-history reconstruction unavailable for Console history list read")
		err = &projection.StateError{State: inventory.StateUnavailable, Err: fmt.Errorf("list execution history: %w", err)}
		state = inventory.StateUnavailable
		return stateOnlyHistoryList(state), err
	}

	rows, skipped, anyPartial := projectHistoryRows(backendPage.Rows)
	completeness := inventory.CompletenessComplete
	if skipped > 0 || anyPartial {
		completeness = inventory.CompletenessPartial
	}

	// observed_at is the reconstruction time carried by the DS rows (all
	// rows of one DS request share it); an empty page observes now.
	observedAt := time.Now().UTC()
	for i := range backendPage.Rows {
		if !backendPage.Rows[i].ObservedAt.IsZero() {
			observedAt = backendPage.Rows[i].ObservedAt
			break
		}
	}

	limit := filters.Limit
	if limit <= 0 {
		limit = HistoryDefaultLimit
	}
	page = ExecutionHistoryListPage{
		State:        historyListState(len(rows), skipped, backendPage.Window.EventsTruncated, filters),
		Source:       HistorySourceName,
		ObservedAt:   observedAt,
		Completeness: completeness,
		Executions:   rows,
		Window:       historyWindowFor(backendPage.Window),
		Paging: HistoryPagingRead{
			Limit:      limit,
			NextCursor: backendPage.NextCursor,
			HasMore:    backendPage.NextCursor != "",
		},
	}
	state = page.State
	return page, nil
}

// projectHistoryRows maps the DS reconstruction rows onto the sanitized
// Console rows. Rows without a reconstructable execution name cannot be
// identified by the Console and are skipped (counted, never silently
// shrinking the history); anyPartial reports whether a served row carries
// a row error or missing recordable dimensions.
func projectHistoryRows(backendRows []ds.ExecutionHistoryRow) (rows []HistoryRow, skipped int, anyPartial bool) {
	rows = make([]HistoryRow, 0, len(backendRows))
	for i := range backendRows {
		row := &backendRows[i]
		if row.ExecutionName == "" {
			skipped++
			continue
		}
		mapped := historyRowFor(row)
		if mapped.Completeness == string(inventory.CompletenessPartial) || mapped.Error != nil {
			anyPartial = true
		}
		rows = append(rows, mapped)
	}
	return rows, skipped, anyPartial
}

// historyListState classifies an empty first page (AU-11: the page never
// claims windowed-population completeness it cannot prove):
//   - a first page with no identifiable rows and nothing skipped is a
//     CONFIRMED empty reconstruction (correlation mode: no audit events
//     exist for that lifecycle; windowed mode: nothing existed to
//     reconstruct in the served population);
//   - a first page that skipped unidentifiable rows stays success — the
//     population existed but cannot be projected (an incomplete read,
//     reported through completeness partial, not a confirmed empty);
//   - a truncated retrieval (window.events_truncated=true — the DS
//     audit-event query hit its retrieval cap and older in-window events
//     were not read) can NEVER confirm an empty population: zero rows in
//     the newest-retained slice is not evidence the window was empty
//     (#2833 review round 1);
//   - every continuation page stays success (page drift).
func historyListState(rowCount, skipped int, eventsTruncated bool, filters HistoryFilters) inventory.State {
	if filters.Cursor != "" || rowCount > 0 {
		return inventory.StateSuccess
	}
	if eventsTruncated {
		return inventory.StateSuccess
	}
	if skipped == 0 {
		return inventory.StateEmpty
	}
	return inventory.StateSuccess
}

// GetExecutionHistory returns the exact audit-reconstructed history row for
// one referenced execution (detail plus the verification dimensions).
// Authorization runs before id classification so a denied caller can never
// use the not_found path as an existence oracle. Because the DS route
// exposes no execution-id-keyed lookup, the id is resolved by scanning the
// windowed DS LIST (bounded by maxHistoryDetailScanPages, OR-ing the
// window.events_truncated retrieval-cap signal across ALL pages — F7,
// #4905419873) and matching the execution name exactly; an id absent from
// the effective reconstruction window fails closed not_found, an exhausted
// scan budget fails closed unavailable, and a truncated exhausted scan
// fails closed unavailable too (the unread older events may carry the id —
// never a fabricated not_found) — never a fabricated row. When several
// reconstructions share the execution name (cross-namespace namesakes), the
// newest row (DS newest-first order) is served; the DS row's own
// contradictory-chain error is carried verbatim.
func (s *Service) GetExecutionHistory(ctx context.Context, user *auth.UserIdentity, executionID string) (detail ExecutionHistoryDetail, err error) {
	state := inventory.StateUnavailable
	defer func() {
		if !projection.AuditBoundaryRequested(ctx) {
			s.emitHistoryRead(ctx, user, audit.EventConsoleExecutionHistoryGetRead, state, "", resourceFingerprint(executionID), "")
		}
	}()

	if err := s.authorize(ctx, user, HistoryGetCapability); err != nil {
		state = projection.StateOf(err)
		return stateOnlyHistoryDetail(state), err
	}
	if err := ValidateExecutionID(executionID); err != nil {
		// A malformed id is a permanent caller defect (SI-10): the handler
		// maps it to RFC 7807 400, the same bounded state every sibling
		// Console read uses for rejected requests.
		return stateOnlyHistoryDetail(inventory.StateUnavailable), err
	}
	if s.dependencies.ExecutionHistory == nil {
		err = &projection.StateError{State: inventory.StateUnavailable, Err: errors.New("execution history source unavailable")}
		state = inventory.StateUnavailable
		return stateOnlyHistoryDetail(state), err
	}

	row, scanTruncated, err := s.findHistoryRow(ctx, executionID)
	if err != nil {
		state = projection.StateOf(err)
		if state == "" {
			state = inventory.StateUnavailable
		}
		return stateOnlyHistoryDetail(state), err
	}
	if row == nil {
		// F7 (#4905419873): a truncated scan can never prove absence — the
		// unread older events (dropped by the DS retrieval cap on ANY
		// scanned page) may carry the requested execution. Exhaustion with
		// no match and any truncation fails closed unavailable (the
		// 503-family), never a fabricated 404. A non-truncated clean miss
		// keeps the exact-identity not_found.
		if scanTruncated {
			state = inventory.StateUnavailable
			return stateOnlyHistoryDetail(state), &projection.StateError{
				State: inventory.StateUnavailable,
				Err:   errors.New("execution history reconstruction window was truncated: the execution cannot be proven absent"),
			}
		}
		// Exact-identity binding: no reconstruction inside the effective
		// window carries this execution name. Never a substitution.
		state = inventory.StateNotFound
		return stateOnlyHistoryDetail(state), &projection.StateError{State: inventory.StateNotFound, Err: inventory.ErrNotFound}
	}

	mappedRow := historyRowFor(row)
	detail = ExecutionHistoryDetail{
		State:        inventory.StateSuccess,
		Source:       HistorySourceName,
		ObservedAt:   row.ObservedAt,
		Completeness: inventory.CompletenessComplete,
		ExecutionID:  executionID,
		Execution:    &mappedRow,
	}

	// A contradictory reconstruction carries its explicit row error
	// verbatim; the read degrades to partial (the derived dimensions were
	// withheld by DS and are never back-filled).
	if detail.Execution.Error != nil || detail.Execution.Completeness == string(inventory.CompletenessPartial) {
		detail.Completeness = inventory.CompletenessPartial
	}
	// F3+F4 (#4905419868/#4905419870): the history lane NEVER attaches an
	// effectiveness score — the DS score query is cluster-unqualified while
	// the row scan is windowed, so no row on this seam can be proven safe
	// from cross-cluster/window pollution. Every reconstructed detail row
	// carries the explicit absence marker instead, until the cluster-
	// qualified DS score query (the recorded DS-lane follow-up) ships and
	// the seam can pass the cluster. Never fabricated.
	detail.MissingFields = append(detail.MissingFields, historyEffectivenessSeamMarker)
	if detail.Completeness == inventory.CompletenessPartial {
		// completeness=partial appears together with state=partial on an
		// exact read (#2757 invariant): a reconstruction with withheld or
		// missing dimensions is an incomplete record, not a failed read.
		detail.State = inventory.StatePartial
	}
	state = detail.State
	return detail, nil
}

// findHistoryRow resolves one execution id against the windowed DS LIST
// reconstruction (bounded scan; newest-first match). A nil row means the
// id does not exist inside the effective window; an exhausted scan budget
// fails closed unavailable. F7 (#4905419873): window.events_truncated is
// OR-ed across ALL scanned pages (the retrieval-cap signal is per DS
// query, not last-page) — on cursor exhaustion with no match and any
// truncation, the resolution returns the truncated flag so the caller can
// fail closed unavailable instead of fabricating a not_found: the unread
// older events may carry the requested execution.
//
// Follow-up (adjudicated, #2833 round 1): the DS remediation-history
// executions route could expose an executionId query parameter so this
// resolution becomes a single keyed DS query instead of a client-side
// bounded scan — tracked for the DS lane, not implemented here.
func (s *Service) findHistoryRow(ctx context.Context, executionID string) (row *ds.ExecutionHistoryRow, eventsTruncated bool, err error) {
	operationCtx, cancel := context.WithTimeout(ctx, s.dependencies.OperationTimeout)
	defer cancel()
	cursor := ""
	for scanPage := 0; scanPage < maxHistoryDetailScanPages; scanPage++ {
		backendPage, listErr := s.dependencies.ExecutionHistory.ListExecutionHistory(operationCtx, ds.ExecutionHistoryQuery{
			Limit:  ds.ExecutionHistoryMaxLimit,
			Cursor: cursor,
		})
		if listErr != nil {
			return nil, false, &projection.StateError{State: inventory.StateUnavailable, Err: fmt.Errorf("resolve execution history: %w", listErr)}
		}
		// The cap signal is per DS query: any truncated page keeps the
		// whole scan from claiming the window was fully read (AU-11).
		eventsTruncated = eventsTruncated || backendPage.Window.EventsTruncated
		for i := range backendPage.Rows {
			if backendPage.Rows[i].ExecutionName == executionID {
				return &backendPage.Rows[i], eventsTruncated, nil
			}
		}
		if backendPage.NextCursor == "" {
			return nil, eventsTruncated, nil //nolint:nilnil // exhausted window: the honest not-found signal, never an error
		}
		cursor = backendPage.NextCursor
	}
	return nil, eventsTruncated, &projection.StateError{
		State: inventory.StateUnavailable,
		Err:   errors.New("history resolution scan budget exhausted before the execution was resolved"),
	}
}

// historyRowFor maps one DS reconstruction row onto the sanitized Console
// history row. Every value is carried verbatim or explicitly omitted with
// a missing_fields marker; the AF layer never synthesizes a dimension.
func historyRowFor(row *ds.ExecutionHistoryRow) HistoryRow {
	mapped := HistoryRow{
		ID:            row.ExecutionName,
		Namespace:     row.Namespace,
		ClusterID:     row.ClusterID,
		CorrelationID: row.CorrelationID,
		Phase:         row.LatestPhase,
		Duration:      row.Duration,
		CreatedAt:     row.CreatedAt,
		StartedAt:     row.StartedAt,
		CompletedAt:   row.CompletedAt,
		Completeness:  row.Completeness,
	}
	if row.WorkflowID != "" || row.WorkflowName != "" || row.WorkflowVersion != "" {
		// action_type is never reconstructable from the audit events: it
		// is surfaced as an explicit marker, never fabricated.
		mapped.Workflow = &HistoryWorkflowRead{
			WorkflowID:   row.WorkflowID,
			WorkflowName: row.WorkflowName,
			Version:      row.WorkflowVersion,
		}
	}
	if row.TargetResource != "" {
		mapped.Target = &HistoryTargetRead{Resource: row.TargetResource, ClusterID: row.ClusterID}
	}
	if len(row.PhaseHistory) > 0 {
		mapped.PhaseHistory = make([]HistoryPhaseStepRead, 0, len(row.PhaseHistory))
		for i := range row.PhaseHistory {
			step := row.PhaseHistory[i]
			mappedStep := HistoryPhaseStepRead{Phase: step.Phase, PreviousPhase: step.PreviousPhase}
			if !step.Timestamp.IsZero() {
				timestamp := step.Timestamp.UTC()
				mappedStep.Timestamp = &timestamp
			}
			mapped.PhaseHistory = append(mapped.PhaseHistory, mappedStep)
		}
	}
	if row.Failure != nil {
		failure := &HistoryFailureRead{
			Reason:              row.Failure.Reason,
			FailedTask:          row.Failure.FailedTask,
			FailedStep:          row.Failure.FailedStep,
			WasExecutionFailure: row.Failure.WasExecutionFailure,
		}
		mapped.Failure = failure
	}
	if row.ErrorCode != "" {
		mapped.Error = &HistoryRowError{Code: row.ErrorCode, Detail: row.ErrorDetail}
	}
	if row.Verification != nil {
		mapped.Verification = historyVerificationFor(row.Verification)
	}
	mapped.MissingFields = historyMarkersFor(row, mapped)
	if mapped.Completeness == "" {
		mapped.Completeness = string(inventory.CompletenessPartial)
	}
	return mapped
}

// historyVerificationFor projects the reconstructed verification evidence
// onto the separately qualified Console dimensions. Absent dimensions are
// simply omitted here; their markers come from the row's DS missing_fields
// (never back-filled). F5 (#4905419877): the component results (assessment
// components and signal) are created only from component-event presence —
// the EA phase or assessment reason alone is lifecycle evidence, never a
// component result; a recorded assessed:false retains its recorded value.
// F6 (#4905419879): recovery is presence-based on health evidence — a
// recorded health pair yields recovery:{assessed:false} for a recorded
// not-assessed outcome, and absent health evidence yields unknown (omitted).
func historyVerificationFor(verification *ds.ExecutionHistoryVerification) *HistoryVerificationRead {
	projected := &HistoryVerificationRead{}
	if verification.EaPhase != "" {
		projected.Lifecycle = &HistoryLifecycleRead{
			Phase:            verification.EaPhase,
			AssessmentReason: verification.AssessmentReason,
			CompletedAt:      verification.AssessmentCompletedAt,
			ValidityDeadline: verification.ValidityDeadline,
		}
	}
	if verification.RRApplication != nil {
		projected.Application = &HistoryApplicationRead{
			OverallPhase: verification.RRApplication.OverallPhase,
			Outcome:      verification.RRApplication.CrdOutcome,
		}
	}
	alert, alertPresent := historyComponentPair(verification, "alert")
	health, healthPresent := historyComponentPair(verification, "health")
	metrics, metricsPresent := historyComponentPair(verification, "metrics")
	if alertPresent || healthPresent || metricsPresent || verification.Hash != nil {
		components := HistoryComponentsRead{
			Health:  health,
			Hash:    HistoryHashRead{},
			Alert:   alert,
			Metrics: metrics,
		}
		if verification.Hash != nil {
			components.Hash = HistoryHashRead{
				PreRemediationSpecHash:  verification.Hash.PreRemediationSpecHash,
				PostRemediationSpecHash: verification.Hash.PostRemediationSpecHash,
				HashMatch:               verification.Hash.HashMatch,
			}
		}
		projected.Assessment = &HistoryAssessmentRead{
			AssessmentReason: verification.AssessmentReason,
			Components:       components,
		}
	}
	if verification.Signal != nil || alertPresent {
		signal := HistorySignalRead{ComponentScoreRead: alert}
		if verification.Signal != nil {
			signal.Name = verification.Signal.Name
			signal.AlertResolved = verification.Signal.AlertResolved
			signal.ActiveCount = verification.Signal.ActiveCount
		}
		projected.Signal = &signal
	}
	if healthPresent {
		// F6: recovery mirrors the recorded health evidence verbatim —
		// including an honest assessed:false; no health evidence means the
		// recovery dimension is unknown and stays omitted.
		recovery := health
		projected.Recovery = &recovery
	}
	return projected
}

// historyComponentPair extracts one recorded component pair (health, alert
// or metrics) from the reconstructed evidence, verbatim, reporting whether
// a component event recorded it at all. presence is component-event
// presence (the DS mapper only creates a pair from a
// effectiveness.*.assessed event — F5, #4905419877): a recorded
// assessed:false pair returns {assessed:false} (a recorded fact, never
// upgraded to an unknown and never fabricated a score); an unrecorded
// component returns ok=false so its callers never create a component
// result from lifecycle evidence alone.
func historyComponentPair(verification *ds.ExecutionHistoryVerification, component string) (read ComponentScoreRead, present bool) {
	for i := range verification.ComponentAssessments {
		pair := &verification.ComponentAssessments[i]
		if pair.Component != component {
			continue
		}
		if !pair.Assessed {
			return ComponentScoreRead{Assessed: false}, true
		}
		if pair.Score != nil && (*pair.Score < 0 || *pair.Score > 1) {
			// Out-of-range stored score: assessed but unrepresentable —
			// same rule as the live read, never clamped (#2776).
			return ComponentScoreRead{Assessed: true}, true
		}
		return ComponentScoreRead{Assessed: true, Score: pair.Score}, true
	}
	return ComponentScoreRead{}, false
}

// historyMarkersFor renders the row's per-dimension absence markers: the
// DS reconstruction markers carried verbatim ("dimension: reason"), plus
// the AF-derived markers for dimensions of the reused Console vocabulary
// that no audit event can carry (workflow.action_type) — deduplicated by
// dimension so a DS-marked dimension is never double-marked.
func historyMarkersFor(row *ds.ExecutionHistoryRow, mapped HistoryRow) []string {
	markers := make([]string, 0, len(row.MissingFields)+2)
	seen := map[string]bool{}
	for i := range row.MissingFields {
		marker := row.MissingFields[i].Dimension + ": " + row.MissingFields[i].Reason
		markers = append(markers, marker)
		seen[row.MissingFields[i].Dimension] = true
	}
	add := func(dimension, reason string) {
		if seen[dimension] {
			return
		}
		markers = append(markers, dimension+": "+reason)
		seen[dimension] = true
	}
	if mapped.Workflow != nil {
		// The reused workflow-ref vocabulary expects an action type; no
		// reconstruction event carries one.
		add("workflow.action_type", "no audit event carries it")
	}
	if mapped.Workflow == nil {
		add("workflow", "no audit event carries it")
	}
	if mapped.Target == nil {
		add("target", "no audit event carries it")
	}
	// F3+F4 (#4905419868/#4905419870): the history lane never attaches an
	// effectiveness score — every reconstructed row carries the explicit
	// seam marker (the live read keeps its effectiveness dimension).
	add(dimEffectiveness, reasonEffectivenessSeam)
	sort.Strings(markers)
	return markers
}

// ValidateHistoryFilters checks the server-side history list filters
// (SI-10): bounded correlation-id value (RemediationRequest-name shape,
// the DS pattern), positive windows with tier1 < effective tier2 (the DS
// two-tier rule enforced before the call so a DS 400 can never surface as
// a backend failure), bounded cluster id, limit within 0..HistoryMaxLimit
// (0 = DS default), and a bounded base64url-shaped opaque cursor.
func ValidateHistoryFilters(filters HistoryFilters) error {
	if err := validateHistoryCorrelationID(filters.CorrelationID); err != nil {
		return err
	}
	if err := validateHistoryWindows(filters.Tier1Window, filters.Tier2Window); err != nil {
		return err
	}
	if err := validateHistoryClusterID(filters.ClusterID); err != nil {
		return err
	}
	if filters.Limit < 0 || filters.Limit > HistoryMaxLimit {
		return fmt.Errorf("%w: limit must be between 0 and %d", ErrInvalidHistoryQuery, HistoryMaxLimit)
	}
	return validateHistoryCursor(filters.Cursor)
}

// isLowercaseNameByte is the accepted character set of a lowercase
// DNS-1123-like RemediationRequest name (the DS correlationId pattern).
func isLowercaseNameByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-'
}

// isClusterNameByte extends the lowercase name set with the dot separators
// fleet cluster identities carry.
func isClusterNameByte(c byte) bool {
	return isLowercaseNameByte(c) || c == '.'
}

// isOpaqueCursorByte is the base64url character set of the DS opaque
// pagination cursor.
func isOpaqueCursorByte(c byte) bool {
	return c >= 'A' && c <= 'Z' || isLowercaseNameByte(c) || c == '_'
}

func validateHistoryCorrelationID(correlationID string) error {
	if correlationID == "" {
		return nil
	}
	if len(correlationID) > maxHistoryCorrelationIDLength {
		return fmt.Errorf("%w: correlation id exceeds %d characters", ErrInvalidHistoryQuery, maxHistoryCorrelationIDLength)
	}
	for i := 0; i < len(correlationID); i++ {
		if !isLowercaseNameByte(correlationID[i]) {
			return fmt.Errorf("%w: correlation id must be a lowercase RemediationRequest name", ErrInvalidHistoryQuery)
		}
	}
	return nil
}

func validateHistoryWindows(tier1, tier2 time.Duration) error {
	if tier1 < 0 || tier2 < 0 {
		return fmt.Errorf("%w: windows must be positive durations", ErrInvalidHistoryQuery)
	}
	// The effective LIST window defaults to the DS tier-2 default when no
	// tier2Window is supplied; an explicit tier1Window must stay below it
	// so the DS two-tier rule can never fail behind a backend call.
	effectiveTier2 := tier2
	if effectiveTier2 <= 0 {
		effectiveTier2 = DefaultHistoryTier2Window
	}
	if tier1 > 0 && tier1 >= effectiveTier2 {
		return fmt.Errorf("%w: tier1Window must be smaller than the effective tier2Window", ErrInvalidHistoryQuery)
	}
	return nil
}

func validateHistoryClusterID(clusterID string) error {
	if clusterID == "" {
		return nil
	}
	if len(clusterID) > maxHistoryClusterIDLength {
		return fmt.Errorf("%w: cluster id exceeds %d characters", ErrInvalidHistoryQuery, maxHistoryClusterIDLength)
	}
	for i := 0; i < len(clusterID); i++ {
		if !isClusterNameByte(clusterID[i]) {
			return fmt.Errorf("%w: cluster id must be a DNS-like cluster name", ErrInvalidHistoryQuery)
		}
	}
	return nil
}

func validateHistoryCursor(cursor string) error {
	if cursor == "" {
		return nil
	}
	if len(cursor) > maxHistoryCursorLength {
		return fmt.Errorf("%w: cursor exceeds %d characters", ErrInvalidHistoryQuery, maxHistoryCursorLength)
	}
	for i := 0; i < len(cursor); i++ {
		if !isOpaqueCursorByte(cursor[i]) {
			return fmt.Errorf("%w: cursor is not a valid opaque continuation", ErrInvalidHistoryQuery)
		}
	}
	return nil
}

func historyWindowFor(window ds.ExecutionHistoryWindow) HistoryWindowRead {
	return HistoryWindowRead{
		Tier1Window:     window.Tier1Window,
		Tier2Window:     window.Tier2Window,
		EffectiveWindow: window.EffectiveWindow,
		Applied:         window.Applied,
		EventsTruncated: window.EventsTruncated,
		Since:           window.Since,
		Until:           window.Until,
	}
}

func historyFilterFingerprint(filters HistoryFilters) string {
	return fingerprint(strings.Join([]string{
		filters.CorrelationID,
		filters.Tier1Window.String(),
		filters.Tier2Window.String(),
		filters.ClusterID,
		fmt.Sprintf("%d", filters.Limit),
		filters.Cursor,
	}, "\x00"))
}

func stateOnlyHistoryList(state inventory.State) ExecutionHistoryListPage {
	return ExecutionHistoryListPage{State: state}
}

func stateOnlyHistoryDetail(state inventory.State) ExecutionHistoryDetail {
	return ExecutionHistoryDetail{State: state}
}

// emitHistoryRead records one history read outcome. A clusterId-filtered
// list read is cluster-qualified (the reconstruction scope, Issue #1802);
// every other history read is dimension-less and records no cluster
// identity (#2793 pattern).
func (s *Service) emitHistoryRead(ctx context.Context, user *auth.UserIdentity, eventType audit.EventType, state inventory.State, filterHash, resourceHash, clusterID string) {
	if s.dependencies.Auditor == nil {
		return
	}
	detail := map[string]string{
		"result_state": string(state),
		"operation":    "read",
	}
	if filterHash != "" {
		detail["filter_fingerprint"] = filterHash
	}
	if resourceHash != "" {
		detail["resource_fingerprint"] = resourceHash
	}
	if clusterID != "" {
		detail["cluster_id"] = clusterID
	}
	requestID := projection.RequestIDFromContext(ctx)
	event := &audit.Event{Type: eventType, RequestID: requestID, CorrelationID: requestID, Detail: detail}
	if user != nil {
		event.UserID = user.Username
	}
	s.dependencies.Auditor.Emit(ctx, event)
}

// EmitHistoryReadAudit records the final outcome of an HTTP-served
// history read, mirroring the handler-audit boundary so malformed
// requests and serialization failures are audited with their true wire
// state. F1 (#4905414502, AU-2): a cluster_id that failed validation is
// omitted from the typed record (the event keeps filter_fingerprint +
// result_state) so the audit trail still records the rejected read — an
// audit payload carrying an unvalidated cluster identity would be
// rejected and the read would go unauditable.
func (s *Service) EmitHistoryReadAudit(ctx context.Context, user *auth.UserIdentity, eventType audit.EventType, filters HistoryFilters, id string, state inventory.State) {
	filterHash := ""
	resourceHash := ""
	if id != "" {
		resourceHash = resourceFingerprint(id)
	} else {
		filterHash = historyFilterFingerprint(filters)
	}
	auditClusterID := filters.ClusterID
	if auditClusterID != "" && validateHistoryClusterID(auditClusterID) != nil {
		auditClusterID = ""
	}
	s.emitHistoryRead(ctx, user, eventType, state, filterHash, resourceHash, auditClusterID)
}
