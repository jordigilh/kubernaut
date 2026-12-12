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

// Package executionread implements the authenticated, read-only Console
// execution-history and verification/outcome projection described by issue
// #2766 (BR-API-021, BR-CRD-001, BR-AUDIT-005, BR-AUTH-001, DD-AF-020).
// It projects WorkflowExecution, RemediationRequest and
// EffectivenessAssessment records — list, exact execution read, and the
// separately qualified verification/outcome read — and fails closed on
// every unavailable input: it never substitutes another record for an
// unknown reference, never coerces a missing value to a default, and never
// aggregates component scores into a total. The read source is the etcd
// CRD chain (DD-WORKFLOW-018): a WorkflowExecution CR is the immutable
// recorded execution event (ADR-001 spec immutability), so post-completion
// records are the CRs themselves and freshness is observed-now.
package executionread

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	eav1alpha1 "github.com/jordigilh/kubernaut/api/effectivenessassessment/v1alpha1"
	rrv1alpha1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	wev1alpha1 "github.com/jordigilh/kubernaut/api/workflowexecution/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ds"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/projection"
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
)

const (
	// ListCapability is the named SAR capability authorizing the Console
	// execution-history list read (#2766, AC-6). It is deliberately
	// distinct from approval, audit and catalog rights.
	ListCapability = "kubernaut_list_workflow_executions"
	// GetCapability is the named SAR capability authorizing one exact
	// Console execution read and its verification/outcome subresource.
	GetCapability = "kubernaut_get_workflow_execution"
	// SourceName is the provenance string surfaced in every response
	// envelope; the Console renders it verbatim.
	SourceName = "workflow-execution"
	// DefaultLimit is the page size applied when no limit is requested.
	DefaultLimit = 100
	// MaxLimit bounds one list page.
	MaxLimit = 500
	// maxExecutionIDLength bounds an accepted execution id path or filter
	// value (SI-10).
	maxExecutionIDLength = 253
	// maxWorkflowIDLength bounds an accepted workflow-id filter value
	// (SI-10); catalog ids are 36-char UUIDs.
	maxWorkflowIDLength = 64
	// DefaultOperationTimeout bounds one backend read (K8s request
	// sources, DS effectiveness) so a stalled upstream cannot hold a
	// Console read open (workflowread/policyread pattern).
	DefaultOperationTimeout = 15 * time.Second
)

// ErrInvalidQuery marks a malformed Console execution-history request. The
// handler maps it to RFC 7807 400, distinct from every fail-closed read
// state (SI-10).
var ErrInvalidQuery = errors.New("invalid console execution query")

// ErrInvalidExecutionID reports a malformed execution reference. It is a
// permanent caller defect (SI-10), never a retryable state.
var ErrInvalidExecutionID = errors.New("invalid execution id")

// ExecutionSource is the narrow WorkflowExecution read seam consumed by
// the projection. The bounded policy-read client backs it in production.
// DD-AF-023: the WFE CR status is AF's sole execution surface — this seam
// (and the whole projection) never reads the executed object
// (Job/PipelineRun in kubernaut-workflows); extending the visible execution
// state means extending the WFE CR status, not this read set.
type ExecutionSource interface {
	// ListExecutions returns every WorkflowExecution in the namespace,
	// unordered. A non-empty workflowID is a server-side filter hint the
	// implementation SHOULD honor (the K8s source passes it as a field
	// selector over the CRD's selectable spec.workflowRef.workflowId field,
	// bounding the traversal); the service always re-applies the exact
	// filter in memory, so sources that ignore the hint stay correct.
	ListExecutions(ctx context.Context, namespace, workflowID string) ([]wev1alpha1.WorkflowExecution, error)
	// GetExecution returns the exact WorkflowExecution, or nil when no
	// record with that name exists in the namespace.
	GetExecution(ctx context.Context, namespace, name string) (*wev1alpha1.WorkflowExecution, error)
}

// CaseSource is the narrow RemediationRequest read seam used to resolve
// the verification chain (execution -> parent case).
type CaseSource interface {
	// GetRequest returns the exact RemediationRequest, or nil when no
	// record with that name exists.
	GetRequest(ctx context.Context, namespace, name string) (*rrv1alpha1.RemediationRequest, error)
}

// AssessmentSource is the narrow EffectivenessAssessment read seam used to
// resolve the verification chain (case -> assessment).
type AssessmentSource interface {
	// GetAssessment returns the exact EffectivenessAssessment, or nil
	// when no record with that name exists.
	GetAssessment(ctx context.Context, namespace, name string) (*eav1alpha1.EffectivenessAssessment, error)
}

// EffectivenessSource is the narrow DataStorage per-correlation
// effectiveness seam. It is intentionally narrower than ds.Client; the
// production *ds.OgenClient satisfies it.
type EffectivenessSource interface {
	// GetCorrelationEffectiveness returns the per-correlation DS
	// effectiveness projection, scoped to the resolved remediation
	// request's namespace, or nil when DS has no data for the correlation
	// (explicit absence, never an error).
	GetCorrelationEffectiveness(ctx context.Context, correlationID, namespace string) (*ds.CorrelationEffectiveness, error)
}

// Authorizer performs the named Console capability SAR. auth.SARChecker
// implements it.
type Authorizer interface {
	Check(ctx context.Context, user string, groups []string, capability string) (bool, error)
}

// Dependencies are the narrow source and authorization seams used by
// Service. The K8s sources are REQUIRED seams: when nil, the corresponding
// read fails closed state-only unavailable, never a local fallback. The
// effectiveness source is deliberately OPTIONAL: a nil DS client is the
// valid nil-DS deployment — the verification read stays success with the
// K8s-recorded states and an explicit missing_fields marker (only a
// RUNTIME DS failure degrades the read to partial).
type Dependencies struct {
	Executions    ExecutionSource
	Cases         CaseSource
	Assessments   AssessmentSource
	Effectiveness EffectivenessSource
	Authorizer    Authorizer
	Auditor       audit.Emitter
	Logger        logr.Logger
	Namespace     string
	// OperationTimeout bounds one backend read. Zero selects
	// DefaultOperationTimeout (workflowread/policyread pattern).
	OperationTimeout time.Duration
}

// Service owns the Console execution-history projection boundary.
type Service struct {
	dependencies Dependencies
}

// NewService creates a read-only Console execution-history projection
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

// StateOf returns the bounded read state for handler classification
// (projection.StateError vocabulary).
func StateOf(err error) inventory.State {
	return projection.StateOf(err)
}

// Filters are the validated v1 server-side list filters.
type Filters struct {
	WorkflowID string
	Limit      int
	Cursor     string
}

// WorkflowRefRead is the recorded workflow snapshot reference carried by
// every execution row. Values come from the immutable
// Spec.WorkflowRef snapshot only (DD-WORKFLOW-018) — never the legacy
// status name and never the current catalog.
type WorkflowRefRead struct {
	WorkflowID   string `json:"workflow_id"`
	WorkflowName string `json:"workflow_name"`
	ActionType   string `json:"action_type"`
	Version      string `json:"version"`
}

// ExecutionTargetRead is the recorded target identity of the execution.
type ExecutionTargetRead struct {
	// Resource is the canonical target resource identity string
	// (#2658), recorded verbatim at creation.
	Resource string `json:"resource"`
	// ClusterID is the recorded execution cluster; empty means the local
	// hub cluster.
	ClusterID string `json:"cluster_id,omitempty"`
}

// ExecutionSummary is one sanitized list row.
type ExecutionSummary struct {
	ID            string              `json:"id"`
	Namespace     string              `json:"namespace"`
	Workflow      WorkflowRefRead     `json:"workflow"`
	Target        ExecutionTargetRead `json:"target"`
	Phase         string              `json:"phase,omitempty"`
	CorrelationID string              `json:"correlation_id,omitempty"`
	CreatedAt     *time.Time          `json:"created_at,omitempty"`
	StartedAt     *time.Time          `json:"started_at,omitempty"`
	CompletedAt   *time.Time          `json:"completed_at,omitempty"`
}

// ExecutionPaging is the honest list paging block: no fabricated total.
type ExecutionPaging struct {
	Limit      int    `json:"limit"`
	NextCursor string `json:"next_cursor,omitempty"`
	HasMore    bool   `json:"has_more"`
}

// ExecutionListPage is the typed list response envelope. Freshness is a
// per-page observation marker (observed-now direct K8s reads); it does
// not imply a snapshot across pages.
type ExecutionListPage struct {
	State        inventory.State             `json:"state"`
	RequestID    string                      `json:"request_id,omitempty"`
	Message      string                      `json:"message,omitempty"`
	Source       string                      `json:"source"`
	ObservedAt   time.Time                   `json:"observed_at"`
	Freshness    inventory.Freshness         `json:"freshness"`
	Completeness inventory.CompletenessState `json:"completeness"`
	Executions   []ExecutionSummary          `json:"executions"`
	Paging       ExecutionPaging             `json:"paging"`
}

// FailureRead is the sanitized structured failure projection. Only the
// bounded DD-CONTRACT-001 classification fields are exposed — never raw
// logs, bundle contents or credentials, and deliberately never the free-
// text controller message, which can carry raw step failure output
// (CodeRabbit #2776: the read must not return unredacted failure text).
type FailureRead struct {
	Reason              string `json:"reason"`
	FailedTask          string `json:"failed_task,omitempty"`
	FailedStep          string `json:"failed_step,omitempty"`
	WasExecutionFailure bool   `json:"was_execution_failure"`
}

// ExecutionRecord is the typed exact-execution projection.
type ExecutionRecord struct {
	ID            string              `json:"id"`
	Namespace     string              `json:"namespace"`
	Workflow      WorkflowRefRead     `json:"workflow"`
	Target        ExecutionTargetRead `json:"target"`
	Phase         string              `json:"phase,omitempty"`
	CorrelationID string              `json:"correlation_id,omitempty"`
	CreatedAt     *time.Time          `json:"created_at,omitempty"`
	StartedAt     *time.Time          `json:"started_at,omitempty"`
	CompletedAt   *time.Time          `json:"completed_at,omitempty"`
	Duration      string              `json:"duration,omitempty"`
	Failure       *FailureRead        `json:"failure,omitempty"`
}

// ExecutionDetail is the typed exact-reference response envelope.
type ExecutionDetail struct {
	State        inventory.State             `json:"state"`
	RequestID    string                      `json:"request_id,omitempty"`
	Message      string                      `json:"message,omitempty"`
	Source       string                      `json:"source"`
	ObservedAt   time.Time                   `json:"observed_at"`
	Freshness    inventory.Freshness         `json:"freshness"`
	Completeness inventory.CompletenessState `json:"completeness"`
	Execution    ExecutionRecord             `json:"execution"`
}

// VerificationLifecycle is the EA-recorded lifecycle state, preserved
// verbatim (pending/propagation/stabilization/assessing/completed/failed
// semantics are the EA's own phase vocabulary).
type VerificationLifecycle struct {
	Phase            string     `json:"phase"`
	AssessmentReason string     `json:"assessment_reason,omitempty"`
	CompletedAt      *time.Time `json:"completed_at,omitempty"`
	ValidityDeadline *time.Time `json:"validity_deadline,omitempty"`
}

// ApplicationRead is the RR-recorded application state. "Completed" on the
// execution never implies application or recovery — this state comes from
// the parent case record alone.
type ApplicationRead struct {
	OverallPhase string `json:"overall_phase,omitempty"`
	Outcome      string `json:"outcome,omitempty"`
}

// ComponentScoreRead is one independently supplied assessment component.
// The score is omitted when the component was not assessed OR when the
// recorded value is outside the published 0–1 contract range (an
// out-of-range stored score is unqualified — assessed but unrepresentable
// — never clamped; CodeRabbit #2776).
type ComponentScoreRead struct {
	Assessed bool     `json:"assessed"`
	Score    *float64 `json:"score,omitempty"`
}

// HashComponentRead is the recorded spec-hash comparison data. The raw
// recorded hash values are exposed verbatim; the API never computes drift.
type HashComponentRead struct {
	Computed                bool   `json:"computed"`
	PostRemediationSpecHash string `json:"post_remediation_spec_hash,omitempty"`
	CurrentSpecHash         string `json:"current_spec_hash,omitempty"`
}

// AssessmentComponentsRead projects the EA component details. No total is
// computed or carried: per-component scores only (screen contract
// outcomes.verification).
type AssessmentComponentsRead struct {
	Health  ComponentScoreRead `json:"health"`
	Hash    HashComponentRead  `json:"hash"`
	Alert   ComponentScoreRead `json:"alert"`
	Metrics ComponentScoreRead `json:"metrics"`
}

// AssessmentRead is the separately qualified assessment state.
type AssessmentRead struct {
	AssessmentReason string                   `json:"assessment_reason,omitempty"`
	Components       AssessmentComponentsRead `json:"components"`
}

// EffectivenessRead is the separately qualified DS per-correlation
// effectiveness state. It is present only when the DS seam produced a
// projection; a nil DS deployment surfaces the absence through
// missing_fields instead (nullable DS effectiveness).
type EffectivenessRead struct {
	Score            *float64   `json:"score"`
	AssessmentStatus string     `json:"assessment_status,omitempty"`
	ComputedAt       *time.Time `json:"computed_at,omitempty"`
}

// TargetRefRead is the sanitized EA target identity.
type TargetRefRead struct {
	Kind       string `json:"kind,omitempty"`
	Name       string `json:"name,omitempty"`
	Namespace  string `json:"namespace,omitempty"`
	APIVersion string `json:"api_version,omitempty"`
}

// VerificationRecord is the typed verification/outcome projection: the
// lifecycle, application, assessment and effectiveness states are
// separately qualified and independently sourced — never merged into one
// status and never aggregated.
type VerificationRecord struct {
	ExecutionID       string                `json:"execution_id"`
	CorrelationID     string                `json:"correlation_id"`
	Lifecycle         VerificationLifecycle `json:"lifecycle"`
	Application       ApplicationRead       `json:"application"`
	Assessment        AssessmentRead        `json:"assessment"`
	Effectiveness     *EffectivenessRead    `json:"effectiveness,omitempty"`
	Signal            ComponentScoreRead    `json:"signal"`
	Recovery          ComponentScoreRead    `json:"recovery"`
	SignalTarget      *TargetRefRead        `json:"signal_target,omitempty"`
	RemediationTarget *TargetRefRead        `json:"remediation_target,omitempty"`
}

// VerificationDetail is the typed verification response envelope.
type VerificationDetail struct {
	State         inventory.State             `json:"state"`
	RequestID     string                      `json:"request_id,omitempty"`
	Message       string                      `json:"message,omitempty"`
	Source        string                      `json:"source"`
	ObservedAt    time.Time                   `json:"observed_at"`
	Completeness  inventory.CompletenessState `json:"completeness"`
	MissingFields []string                    `json:"missing_fields,omitempty"`
	ExecutionID   string                      `json:"execution_id"`
	Verification  *VerificationRecord         `json:"verification,omitempty"`
}

// ListExecutions returns one authorized, sanitized, filtered and paged
// list of recorded workflow executions. The offset cursor is best-effort
// over a re-listed snapshot: concurrent inserts/deletes may skip or
// duplicate across pages, has_more never claims completeness, and no
// total is fabricated. The stale state is never emitted (direct K8s
// reads are observed-now).
func (s *Service) ListExecutions(ctx context.Context, user *auth.UserIdentity, filters Filters) (page ExecutionListPage, err error) {
	state := inventory.StateUnavailable
	defer func() {
		if !projection.AuditBoundaryRequested(ctx) {
			s.emitRead(ctx, user, audit.EventConsoleExecutionListRead, state, filterFingerprint(filters), "")
		}
	}()

	if err := ValidateFilters(filters); err != nil {
		// The service reports the fail-safe wire state; the HTTP handler
		// owns the RFC 7807 400 mapping for this permanent caller defect
		// (SI-10), distinct from every fail-closed read state.
		return stateOnlyList(inventory.StateUnavailable), err
	}
	if err := s.authorize(ctx, user, ListCapability); err != nil {
		state = projection.StateOf(err)
		return stateOnlyList(state), err
	}

	executions, err := s.listExecutions(ctx, filters.WorkflowID)
	if err != nil {
		state = projection.StateOf(err)
		return stateOnlyList(state), err
	}

	// Completeness is scoped to the population the request defines
	// (CodeRabbit #2776): with a workflowId filter, records that do not
	// match the exact id — including unprojectable ones with no recorded
	// workflow id — are outside the filtered population and must not
	// degrade completeness. The raw-record pre-filter enforces that scope
	// before projection; applyWorkflowFilter below stays as defense in
	// depth for sources that ignore the filter hint.
	if filters.WorkflowID != "" {
		executions = filterExecutionsByWorkflowID(executions, filters.WorkflowID)
	}
	rows, skipped := projectExecutions(executions)
	rows = applyWorkflowFilter(rows, filters)
	sortExecutions(rows)

	page, err = s.slicePage(rows, skipped, filters)
	if err != nil {
		state = projection.StateOf(err)
		return stateOnlyList(state), err
	}
	state = page.State
	return page, nil
}

// slicePage applies the offset cursor. has_more is conservative: a full
// page always reports has_more=true because further-row existence is
// unknown across a re-list (page drift); an empty page with has_more=false
// is the only successful-empty on a non-first page.
func (s *Service) slicePage(rows []ExecutionSummary, skipped int, filters Filters) (ExecutionListPage, error) {
	offset, err := decodeCursor(filters.Cursor)
	if err != nil {
		return ExecutionListPage{}, fmt.Errorf("%w: %s", ErrInvalidQuery, err.Error())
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
	observedAt := time.Now().UTC()
	page := ExecutionListPage{
		State:        inventory.StateSuccess,
		Source:       SourceName,
		ObservedAt:   observedAt,
		Freshness:    inventory.Freshness{State: inventory.FreshnessFresh, AsOf: observedAt},
		Completeness: inventory.CompletenessComplete,
		Executions:   []ExecutionSummary{},
		Paging:       ExecutionPaging{Limit: limit},
	}
	if skipped > 0 {
		// A source record without a resolvable identity (empty recorded
		// workflow id) cannot be projected or resolved by the console.
		// Reporting partial keeps the page honest instead of silently
		// shrinking the history (workflowread pattern).
		page.Completeness = inventory.CompletenessPartial
	}
	if offset < end {
		page.Executions = rows[offset:end]
	}
	page.Paging.HasMore = len(page.Executions) >= limit
	if page.Paging.HasMore {
		page.Paging.NextCursor = encodeCursor(offset + limit)
	}
	if len(page.Executions) == 0 && offset == 0 && skipped == 0 {
		// First page of an empty (filtered) collection: state empty. An
		// exhausted cursor past the end stays a success page (drift).
		page.State = inventory.StateEmpty
	}
	return page, nil
}

// GetExecution returns the exact typed projection for one referenced
// WorkflowExecution. Authorization runs before id classification so a
// denied caller can never use the not_found path as an existence oracle;
// an unknown reference fails closed not_found and never falls back to
// another record.
func (s *Service) GetExecution(ctx context.Context, user *auth.UserIdentity, executionID string) (detail ExecutionDetail, err error) {
	state := inventory.StateUnavailable
	defer func() {
		if !projection.AuditBoundaryRequested(ctx) {
			s.emitRead(ctx, user, audit.EventConsoleExecutionGetRead, state, "", resourceFingerprint(executionID))
		}
	}()

	if err := s.authorize(ctx, user, GetCapability); err != nil {
		state = projection.StateOf(err)
		return stateOnlyDetail(state), err
	}
	if err := ValidateExecutionID(executionID); err != nil {
		// A malformed id is a permanent caller defect (SI-10): the handler
		// maps it to RFC 7807 400 and audits it as unavailable, the same
		// bounded state every sibling Console read uses for rejected
		// requests (#2766 review round 1).
		return stateOnlyDetail(inventory.StateUnavailable), err
	}

	execution, err := s.getExecution(ctx, executionID)
	if err != nil {
		state = projection.StateOf(err)
		return stateOnlyDetail(state), err
	}
	if execution == nil || execution.Name != executionID {
		// Exact-identity binding: the resolved record must be the
		// requested reference, never a substitution.
		state = inventory.StateNotFound
		return stateOnlyDetail(state), &projection.StateError{State: inventory.StateNotFound, Err: inventory.ErrNotFound}
	}
	if execution.Spec.WorkflowRef.WorkflowID == "" {
		// Identity qualification: an execution without a recorded
		// workflow snapshot id cannot satisfy the required snapshot
		// schema — the list path skips it, and the exact read must not
		// serve it as a complete record either (CodeRabbit #2776).
		state = inventory.StateNotFound
		return stateOnlyDetail(state), &projection.StateError{State: inventory.StateNotFound, Err: inventory.ErrNotFound}
	}

	observedAt := time.Now().UTC()
	state = inventory.StateSuccess
	return ExecutionDetail{
		State:        inventory.StateSuccess,
		Source:       SourceName,
		ObservedAt:   observedAt,
		Freshness:    inventory.Freshness{State: inventory.FreshnessFresh, AsOf: observedAt},
		Completeness: inventory.CompletenessComplete,
		Execution:    recordFor(execution),
	}, nil
}

// GetVerification returns the separately qualified verification/outcome
// read for one referenced WorkflowExecution. The chain
// execution -> RemediationRequest -> EffectivenessAssessment is resolved
// by exact references only; a missing or out-of-scope link fails closed
// not_found, never falling back to another record. The DS effectiveness
// dimension is degraded-optional: a nil DS deployment surfaces an
// explicit missing_fields marker, a runtime DS failure degrades to
// partial, and the primary K8s-recorded states are always served.
func (s *Service) GetVerification(ctx context.Context, user *auth.UserIdentity, executionID string) (detail VerificationDetail, err error) {
	state := inventory.StateUnavailable
	defer func() {
		if !projection.AuditBoundaryRequested(ctx) {
			s.emitRead(ctx, user, audit.EventConsoleExecutionVerificationRead, state, "", resourceFingerprint(executionID))
		}
	}()

	if err := s.authorize(ctx, user, GetCapability); err != nil {
		state = projection.StateOf(err)
		return stateOnlyVerification(state), err
	}
	if err := ValidateExecutionID(executionID); err != nil {
		// A malformed id is a permanent caller defect (SI-10): the handler
		// maps it to RFC 7807 400 and audits it as unavailable, the same
		// bounded state every sibling Console read uses for rejected
		// requests (#2766 review round 1).
		return stateOnlyVerification(inventory.StateUnavailable), err
	}

	execution, err := s.getExecution(ctx, executionID)
	if err != nil {
		state = projection.StateOf(err)
		return stateOnlyVerification(state), err
	}
	if execution != nil && execution.Name == executionID && execution.Spec.WorkflowRef.WorkflowID == "" {
		// Identity qualification, symmetric with the list and detail
		// routes: an execution without a recorded workflow snapshot id is
		// not qualified to serve any projection (CodeRabbit #2776).
		state = inventory.StateNotFound
		return stateOnlyVerification(state), &projection.StateError{State: inventory.StateNotFound, Err: inventory.ErrNotFound}
	}
	rr, ea, err := s.resolveVerificationChain(ctx, execution, executionID)
	if err != nil {
		state = projection.StateOf(err)
		if state == "" {
			state = inventory.StateUnavailable
		}
		return stateOnlyVerification(state), err
	}

	observedAt := time.Now().UTC()
	detail = VerificationDetail{
		State:        inventory.StateSuccess,
		Source:       SourceName,
		ObservedAt:   observedAt,
		Completeness: inventory.CompletenessComplete,
		ExecutionID:  executionID,
		Verification: verificationRecordFor(execution, rr, ea),
	}

	correlationID := ea.Spec.CorrelationID
	if correlationID == "" {
		correlationID = rr.Name
	}
	effectiveness, degraded := s.readEffectiveness(ctx, correlationID, rr.Namespace)
	switch {
	case effectiveness != nil:
		detail.Verification.Effectiveness = effectiveness
	case s.dependencies.Effectiveness == nil:
		// Explicit not-recorded marker for the DS effectiveness surface
		// in a nil-DS deployment: the primary K8s sources fully served
		// the read (success), and the dimension is omitted — not failed
		// (a runtime failure degrades to partial below).
		detail.MissingFields = append(detail.MissingFields, "effectiveness")
	case degraded:
		detail.MissingFields = append(detail.MissingFields, "effectiveness")
	default:
		// DS answered with no data for the correlation: explicit absence.
		detail.MissingFields = append(detail.MissingFields, "effectiveness")
	}
	if degraded {
		// completeness=partial only ever appears together with
		// state=partial (#2757 invariant pattern).
		detail.State = inventory.StatePartial
		detail.Completeness = inventory.CompletenessPartial
	}
	state = detail.State
	return detail, nil
}

// resolveVerificationChain resolves the exact-reference chain
// execution -> RemediationRequest -> EffectivenessAssessment. An unknown
// reference at any link — or a record that is not the exact requested
// reference (substitution guard) — fails closed not_found; a source error
// fails closed unavailable. A nil execution return is not reachable here:
// the caller resolves the execution first.
// chainRefScope enforces ADR-057 namespace scoping for one recorded chain
// reference: an empty namespace falls back to the projection's namespace,
// a namespace outside it fails closed (out of scope, never a widened
// read).
func (s *Service) chainRefScope(namespace string) (string, error) {
	if namespace == "" {
		return s.dependencies.Namespace, nil
	}
	if namespace != s.dependencies.Namespace {
		return "", &projection.StateError{State: inventory.StateNotFound, Err: inventory.ErrNotFound}
	}
	return namespace, nil
}

func (s *Service) resolveVerificationChain(ctx context.Context, execution *wev1alpha1.WorkflowExecution, executionID string) (*rrv1alpha1.RemediationRequest, *eav1alpha1.EffectivenessAssessment, error) {
	notFound := func() error {
		return &projection.StateError{State: inventory.StateNotFound, Err: inventory.ErrNotFound}
	}
	if execution == nil || execution.Name != executionID {
		return nil, nil, notFound()
	}
	rrRef := execution.Spec.RemediationRequestRef
	if rrRef.Name == "" {
		// An execution without a recorded parent reference cannot have a
		// qualified verification record: fail closed, never guess.
		return nil, nil, notFound()
	}
	rrNamespace, err := s.chainRefScope(rrRef.Namespace)
	if err != nil {
		return nil, nil, err
	}
	rr, err := s.getRequest(ctx, rrNamespace, rrRef.Name)
	if err != nil {
		return nil, nil, err
	}
	if rr == nil || rr.Name != rrRef.Name {
		return nil, nil, notFound()
	}
	if rrRef.UID != "" && rr.UID != rrRef.UID {
		// The execution recorded the parent RR's UID; a same-name RR that
		// was recreated is a different object, and its assessment must
		// never be attributed to this execution (CodeRabbit #2776). A
		// ref without a recorded UID keeps the name-only behavior.
		return nil, nil, notFound()
	}
	eaRef := rr.Status.GetPhaseProgress().EffectivenessAssessmentRef
	if eaRef == nil || eaRef.Name == "" {
		// No recorded assessment for the exact case: the verification
		// read has nothing qualified to serve (related assessment stays
		// exact, never another case's).
		return nil, nil, notFound()
	}
	eaNamespace, err := s.chainRefScope(eaRef.Namespace)
	if err != nil {
		return nil, nil, err
	}
	ea, err := s.getAssessment(ctx, eaNamespace, eaRef.Name)
	if err != nil {
		return nil, nil, err
	}
	if err := verifyAssessmentChainLink(ea, eaRef.Name, rr); err != nil {
		return nil, nil, err
	}
	return rr, ea, nil
}

// verifyAssessmentChainLink applies the exact-identity and integrity
// guards on the resolved assessment link: the record must be the exact
// referenced EA, carry a recorded lifecycle phase (an EM-unreconciled EA
// is not yet qualified to serve — coercing an empty phase would fabricate
// a state), record the same remediation correlation as the resolved
// parent case (a different correlation is a broken chain whose
// effectiveness data must never be attributed to this execution), and be
// controlled by the resolved RR (the EA creator reuses an existing
// ea-<rr.Name> object without ownership checks, so a stale EA from an
// earlier same-name RR incarnation must be rejected by its controller
// ownerReference UID — CodeRabbit #2776).
func verifyAssessmentChainLink(ea *eav1alpha1.EffectivenessAssessment, eaRefName string, rr *rrv1alpha1.RemediationRequest) error {
	if ea == nil || ea.Name != eaRefName {
		return &projection.StateError{State: inventory.StateNotFound, Err: inventory.ErrNotFound}
	}
	if ea.Status.Phase == "" {
		// The EA exists but the Effectiveness Monitor has not yet recorded
		// a lifecycle phase; an empty phase is outside the published enum
		// (CodeRabbit #2776).
		return &projection.StateError{State: inventory.StateNotFound, Err: inventory.ErrNotFound}
	}
	if ea.Spec.CorrelationID != "" && ea.Spec.CorrelationID != rr.Name {
		// The linked assessment records a different remediation
		// correlation than the resolved parent case (CodeRabbit #2776).
		// An empty legacy correlation stays accepted and falls back to
		// the RR name at the DS query.
		return &projection.StateError{State: inventory.StateNotFound, Err: inventory.ErrNotFound}
	}
	controller := metav1.GetControllerOf(ea)
	if controller == nil || controller.UID != rr.UID {
		// The EA must be controlled by the resolved RR: the creator sets a
		// controller ownerReference on every EA it creates, so a missing
		// or mismatched controller UID means a legacy or stale (earlier
		// same-name incarnation) EA — unqualified for this read. Fail
		// closed, never attribute another incarnation's assessment
		// (CodeRabbit #2776).
		return &projection.StateError{State: inventory.StateNotFound, Err: inventory.ErrNotFound}
	}
	return nil
}

// readEffectiveness runs the single bounded DS per-correlation
// effectiveness query, scoped to the resolved RR's namespace so a
// same-name request in another namespace cannot pollute the score. A nil
// source is the valid nil-DS deployment (not degraded); a runtime failure
// is degraded (partial); a nil report with no error is an explicit DS
// absence.
func (s *Service) readEffectiveness(ctx context.Context, correlationID, namespace string) (*EffectivenessRead, bool) {
	if s.dependencies.Effectiveness == nil {
		return nil, false
	}
	operationCtx, cancel := context.WithTimeout(ctx, s.dependencies.OperationTimeout)
	defer cancel()
	report, err := s.dependencies.Effectiveness.GetCorrelationEffectiveness(operationCtx, correlationID, namespace)
	if err != nil {
		s.dependencies.Logger.Error(err, "DataStorage correlation effectiveness unavailable for Console verification read; the effectiveness dimension will be reported missing")
		return nil, true
	}
	if report == nil {
		return nil, false
	}
	return &EffectivenessRead{
		Score:            report.Score,
		AssessmentStatus: report.AssessmentStatus,
		ComputedAt:       report.ComputedAt,
	}, false
}

// verificationRecordFor projects the separately qualified states from the
// three recorded records. No value is synthesized, inferred or aggregated.
func verificationRecordFor(execution *wev1alpha1.WorkflowExecution, rr *rrv1alpha1.RemediationRequest, ea *eav1alpha1.EffectivenessAssessment) *VerificationRecord {
	application := ApplicationRead{OverallPhase: string(rr.Status.OverallPhase)}
	if completion := rr.Status.GetCompletionStatus(); completion != nil {
		application.Outcome = completion.Outcome
	}
	record := &VerificationRecord{
		ExecutionID:   execution.Name,
		CorrelationID: rr.Name,
		Lifecycle: VerificationLifecycle{
			Phase:            ea.Status.Phase,
			AssessmentReason: ea.Status.AssessmentReason,
			CompletedAt:      timePtr(ea.Status.CompletedAt),
			ValidityDeadline: timePtr(ea.Status.ValidityDeadline),
		},
		Application: application,
		Assessment: AssessmentRead{
			AssessmentReason: ea.Status.AssessmentReason,
			Components: AssessmentComponentsRead{
				Health: componentScore(ea.Status.Components.HealthAssessed, ea.Status.Components.HealthScore),
				Hash: HashComponentRead{
					Computed:                ea.Status.Components.HashComputed,
					PostRemediationSpecHash: ea.Status.Components.PostRemediationSpecHash,
					CurrentSpecHash:         ea.Status.Components.CurrentSpecHash,
				},
				Alert:   componentScore(ea.Status.Components.AlertAssessed, ea.Status.Components.AlertScore),
				Metrics: componentScore(ea.Status.Components.MetricsAssessed, ea.Status.Components.MetricsScore),
			},
		},
		// Signal and recovery are independently supplied from the EA's
		// own alert and health components — never derived from the
		// execution phase or the RR outcome.
		Signal:   componentScore(ea.Status.Components.AlertAssessed, ea.Status.Components.AlertScore),
		Recovery: componentScore(ea.Status.Components.HealthAssessed, ea.Status.Components.HealthScore),
	}
	record.SignalTarget = targetRefFor(ea.Spec.SignalTarget)
	record.RemediationTarget = targetRefFor(ea.Spec.RemediationTarget)
	return record
}

func targetRefFor(target eav1alpha1.TargetResource) *TargetRefRead {
	if target.Kind == "" && target.Name == "" {
		return nil
	}
	return &TargetRefRead{
		Kind:       target.Kind,
		Name:       target.Name,
		Namespace:  target.Namespace,
		APIVersion: target.APIVersion,
	}
}

func componentScore(assessed bool, score *float64) ComponentScoreRead {
	if !assessed {
		return ComponentScoreRead{Assessed: false}
	}
	if score != nil && (*score < 0 || *score > 1) {
		// The EA CRD does not bound the stored score to the published 0–1
		// contract range; an out-of-range value is unqualified: keep the
		// assessed marker (it was assessed) and omit the unrepresentable
		// score — never clamp it (CodeRabbit #2776).
		return ComponentScoreRead{Assessed: true}
	}
	return ComponentScoreRead{Assessed: true, Score: score}
}

// projectExecutions maps stored CRD records onto the sanitized
// projection. Records without a resolvable identity (empty recorded
// workflow id) are skipped and counted so the page can report partial
// completeness instead of silently shrinking the history.
func projectExecutions(executions []wev1alpha1.WorkflowExecution) ([]ExecutionSummary, int) {
	rows := make([]ExecutionSummary, 0, len(executions))
	skipped := 0
	for i := range executions {
		execution := &executions[i]
		if execution.Spec.WorkflowRef.WorkflowID == "" {
			skipped++
			continue
		}
		rows = append(rows, summaryFor(execution))
	}
	return rows, skipped
}

func summaryFor(execution *wev1alpha1.WorkflowExecution) ExecutionSummary {
	return ExecutionSummary{
		ID:            execution.Name,
		Namespace:     execution.Namespace,
		Workflow:      workflowRefFor(execution),
		Target:        ExecutionTargetRead{Resource: execution.Spec.TargetResource, ClusterID: execution.Spec.ClusterID},
		Phase:         execution.Status.Phase,
		CorrelationID: execution.Spec.RemediationRequestRef.Name,
		CreatedAt:     timePtr(&execution.CreationTimestamp),
		StartedAt:     timePtr(execution.Status.StartTime),
		CompletedAt:   timePtr(execution.Status.CompletionTime),
	}
}

func recordFor(execution *wev1alpha1.WorkflowExecution) ExecutionRecord {
	record := ExecutionRecord{
		ID:            execution.Name,
		Namespace:     execution.Namespace,
		Workflow:      workflowRefFor(execution),
		Target:        ExecutionTargetRead{Resource: execution.Spec.TargetResource, ClusterID: execution.Spec.ClusterID},
		Phase:         execution.Status.Phase,
		CorrelationID: execution.Spec.RemediationRequestRef.Name,
		CreatedAt:     timePtr(&execution.CreationTimestamp),
		StartedAt:     timePtr(execution.Status.StartTime),
		CompletedAt:   timePtr(execution.Status.CompletionTime),
	}
	if execution.Status.Duration != nil {
		record.Duration = execution.Status.Duration.Duration.String()
	}
	if failure := execution.Status.FailureDetails; failure != nil {
		record.Failure = &FailureRead{
			Reason:              failure.Reason,
			FailedTask:          failure.FailedTaskName,
			FailedStep:          failure.FailedStepName,
			WasExecutionFailure: failure.WasExecutionFailure,
		}
	}
	return record
}

// workflowRefFor projects the immutable recorded snapshot reference. The
// workflow name comes from the recorded spec snapshot, never the
// unpopulated legacy status name or the current catalog (DD-WORKFLOW-018,
// screen contract executions.detail).
func workflowRefFor(execution *wev1alpha1.WorkflowExecution) WorkflowRefRead {
	return WorkflowRefRead{
		WorkflowID:   execution.Spec.WorkflowRef.WorkflowID,
		WorkflowName: execution.Spec.WorkflowRef.WorkflowName,
		ActionType:   execution.Spec.WorkflowRef.ActionType,
		Version:      execution.Spec.WorkflowRef.Version,
	}
}

// filterExecutionsByWorkflowID narrows the raw records to the filtered
// population (exact recorded workflow id match) before projection, so
// records outside the population never affect the completeness signal.
func filterExecutionsByWorkflowID(executions []wev1alpha1.WorkflowExecution, workflowID string) []wev1alpha1.WorkflowExecution {
	kept := make([]wev1alpha1.WorkflowExecution, 0, len(executions))
	for i := range executions {
		if executions[i].Spec.WorkflowRef.WorkflowID == workflowID {
			kept = append(kept, executions[i])
		}
	}
	return kept
}

func applyWorkflowFilter(rows []ExecutionSummary, filters Filters) []ExecutionSummary {
	if filters.WorkflowID == "" {
		return rows
	}
	kept := rows[:0]
	for _, row := range rows {
		if row.Workflow.WorkflowID == filters.WorkflowID {
			kept = append(kept, row)
		}
	}
	return kept
}

// sortExecutions orders the history newest-first (creation timestamp
// descending, then name ascending for a stable total order across
// re-lists).
func sortExecutions(rows []ExecutionSummary) {
	sort.SliceStable(rows, func(i, j int) bool {
		iTime, jTime := rows[i].CreatedAt, rows[j].CreatedAt
		if iTime != nil && jTime != nil && !iTime.Equal(*jTime) {
			return iTime.After(*jTime)
		}
		if (iTime == nil) != (jTime == nil) {
			return iTime == nil
		}
		if rows[i].Namespace != rows[j].Namespace {
			return rows[i].Namespace < rows[j].Namespace
		}
		return rows[i].ID < rows[j].ID
	})
}

func (s *Service) authorize(ctx context.Context, user *auth.UserIdentity, capability string) error {
	if user == nil || user.Username == "" {
		return &projection.StateError{State: inventory.StateForbidden, Err: errors.New("authentication required")}
	}
	if user.IsServiceAccount {
		return &projection.StateError{State: inventory.StateForbidden, Err: errors.New("service account is not permitted on Console reads")}
	}
	if s.dependencies.Authorizer == nil {
		return &projection.StateError{State: inventory.StateUnavailable, Err: errors.New("console authorizer unavailable")}
	}
	allowed, err := s.dependencies.Authorizer.Check(ctx, user.Username, user.Groups, capability)
	if err != nil {
		return &projection.StateError{State: inventory.StateUnavailable, Err: err}
	}
	if !allowed {
		return &projection.StateError{State: inventory.StateForbidden, Err: errors.New("console capability denied")}
	}
	return nil
}

func (s *Service) listExecutions(ctx context.Context, workflowID string) ([]wev1alpha1.WorkflowExecution, error) {
	if s.dependencies.Executions == nil {
		return nil, &projection.StateError{State: inventory.StateUnavailable, Err: errors.New("execution history source unavailable")}
	}
	operationCtx, cancel := context.WithTimeout(ctx, s.dependencies.OperationTimeout)
	defer cancel()
	executions, err := s.dependencies.Executions.ListExecutions(operationCtx, s.dependencies.Namespace, workflowID)
	if err != nil {
		return nil, &projection.StateError{State: inventory.StateUnavailable, Err: fmt.Errorf("list workflow executions: %w", err)}
	}
	return executions, nil
}

func (s *Service) getExecution(ctx context.Context, name string) (*wev1alpha1.WorkflowExecution, error) {
	if s.dependencies.Executions == nil {
		return nil, &projection.StateError{State: inventory.StateUnavailable, Err: errors.New("execution history source unavailable")}
	}
	operationCtx, cancel := context.WithTimeout(ctx, s.dependencies.OperationTimeout)
	defer cancel()
	execution, err := s.dependencies.Executions.GetExecution(operationCtx, s.dependencies.Namespace, name)
	if err != nil {
		return nil, &projection.StateError{State: inventory.StateUnavailable, Err: fmt.Errorf("get workflow execution: %w", err)}
	}
	return execution, nil
}

func (s *Service) getRequest(ctx context.Context, namespace, name string) (*rrv1alpha1.RemediationRequest, error) {
	if s.dependencies.Cases == nil {
		return nil, &projection.StateError{State: inventory.StateUnavailable, Err: errors.New("remediation case source unavailable")}
	}
	if namespace == "" {
		namespace = s.dependencies.Namespace
	}
	operationCtx, cancel := context.WithTimeout(ctx, s.dependencies.OperationTimeout)
	defer cancel()
	rr, err := s.dependencies.Cases.GetRequest(operationCtx, namespace, name)
	if err != nil {
		return nil, &projection.StateError{State: inventory.StateUnavailable, Err: fmt.Errorf("get remediation request: %w", err)}
	}
	return rr, nil
}

func (s *Service) getAssessment(ctx context.Context, namespace, name string) (*eav1alpha1.EffectivenessAssessment, error) {
	if s.dependencies.Assessments == nil {
		return nil, &projection.StateError{State: inventory.StateUnavailable, Err: errors.New("effectiveness assessment source unavailable")}
	}
	if namespace == "" {
		namespace = s.dependencies.Namespace
	}
	operationCtx, cancel := context.WithTimeout(ctx, s.dependencies.OperationTimeout)
	defer cancel()
	ea, err := s.dependencies.Assessments.GetAssessment(operationCtx, namespace, name)
	if err != nil {
		return nil, &projection.StateError{State: inventory.StateUnavailable, Err: fmt.Errorf("get effectiveness assessment: %w", err)}
	}
	return ea, nil
}

// ValidateExecutionID bounds the accepted execution id path value (SI-10):
// execution names are DNS-1123-like; injection-bearing input is rejected
// before any backend call.
func ValidateExecutionID(executionID string) error {
	if executionID == "" {
		return fmt.Errorf("%w: empty", ErrInvalidExecutionID)
	}
	if len(executionID) > maxExecutionIDLength {
		return fmt.Errorf("%w: exceeds %d characters", ErrInvalidExecutionID, maxExecutionIDLength)
	}
	// Bare dot references are path-traversal-shaped and never valid
	// names; dot-containing names stay accepted (#2763 pattern).
	if executionID == "." || executionID == ".." {
		return fmt.Errorf("%w: bare dot reference", ErrInvalidExecutionID)
	}
	for _, r := range executionID {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '.', r == '_':
		default:
			return fmt.Errorf("%w: unsupported character %q", ErrInvalidExecutionID, r)
		}
	}
	return nil
}

// ValidateWorkflowID bounds the accepted workflow-id filter value (SI-10):
// catalog ids are hex-and-dash content-hash UUIDs.
func ValidateWorkflowID(workflowID string) error {
	if workflowID == "" {
		return fmt.Errorf("%w: workflow id is empty", ErrInvalidQuery)
	}
	if len(workflowID) > maxWorkflowIDLength {
		return fmt.Errorf("%w: workflow id exceeds %d characters", ErrInvalidQuery, maxWorkflowIDLength)
	}
	for _, r := range workflowID {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') && (r < 'A' || r > 'F') && r != '-' {
			return fmt.Errorf("%w: workflow id must be a hexadecimal catalog id", ErrInvalidQuery)
		}
	}
	return nil
}

// ValidateFilters checks the server-side list filters (SI-10): bounded
// workflow-id value, limit within 0..MaxLimit (0 = default), cursor a
// well-formed opaque forward cursor.
func ValidateFilters(filters Filters) error {
	if filters.WorkflowID != "" {
		if err := ValidateWorkflowID(filters.WorkflowID); err != nil {
			return err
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
	// Reject noncanonical offsets with a leading zero (v1:01): the
	// published request pattern accepts only canonical server-issued
	// cursors, so the server must agree with the schema (CodeRabbit
	// #2776).
	if len(offsetDigits) > 1 && offsetDigits[0] == '0' {
		return 0, errors.New("cursor offset is not canonical")
	}
	offset, err := strconv.Atoi(offsetDigits)
	if err != nil || offset < 1 {
		// A nonempty cursor must be a forward offset: v1:0 is rejected
		// because an omitted cursor is the first page (published contract,
		// #2766 review round 1).
		return 0, errors.New("cursor offset is not a forward offset")
	}
	return offset, nil
}

func timePtr(source *metav1.Time) *time.Time {
	if source == nil || source.IsZero() {
		return nil
	}
	value := source.UTC()
	return &value
}

func stateOnlyList(state inventory.State) ExecutionListPage {
	return ExecutionListPage{State: state}
}

func stateOnlyDetail(state inventory.State) ExecutionDetail {
	return ExecutionDetail{State: state}
}

func stateOnlyVerification(state inventory.State) VerificationDetail {
	return VerificationDetail{State: state}
}

func filterFingerprint(filters Filters) string {
	return fingerprint(strings.Join([]string{filters.WorkflowID, strconv.Itoa(filters.Limit), filters.Cursor}, "\x00"))
}

func resourceFingerprint(id string) string {
	return fingerprint(id)
}

func fingerprint(value string) string {
	digest := sha256.Sum256([]byte(value))
	return "sha256:" + hex.EncodeToString(digest[:])
}

func (s *Service) emitRead(ctx context.Context, user *auth.UserIdentity, eventType audit.EventType, state inventory.State, filterHash, resourceHash string) {
	if s.dependencies.Auditor == nil {
		return
	}
	// #2793: the execution-history reads have no cluster dimension in their
	// contract, so the audit event records no cluster identity.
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
	requestID := projection.RequestIDFromContext(ctx)
	event := &audit.Event{Type: eventType, RequestID: requestID, CorrelationID: requestID, Detail: detail}
	if user != nil {
		event.UserID = user.Username
	}
	s.dependencies.Auditor.Emit(ctx, event)
}

// EmitReadAudit records the final outcome of an HTTP-served Console read,
// mirroring the handler-audit boundary so malformed requests and
// serialization failures are audited with their true wire state.
func (s *Service) EmitReadAudit(ctx context.Context, user *auth.UserIdentity, eventType audit.EventType, filters Filters, id string, state inventory.State) {
	filterHash := ""
	resourceHash := ""
	if id != "" {
		resourceHash = resourceFingerprint(id)
	} else {
		filterHash = filterFingerprint(filters)
	}
	s.emitRead(ctx, user, eventType, state, filterHash, resourceHash)
}
