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

package ds

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	"github.com/jordigilh/kubernaut/pkg/ogenx"
)

// DS execution-history paging bounds (Issue #2833 Milestone B/C): the DS
// route bounds one page at 200 rows and defaults to 50. The AF console
// seam re-issues the same bounds rather than inventing its own.
const (
	// ExecutionHistoryDefaultLimit is the page size sent to DS when the
	// caller does not bound the query (parameter omitted on the wire, so
	// the DS default applies).
	ExecutionHistoryDefaultLimit = 50
	// ExecutionHistoryMaxLimit is DS's hard page maximum.
	ExecutionHistoryMaxLimit = 200
)

// ExecutionHistoryQuery is the bounded query for the DS audit-reconstructed
// execution-history projection (GET /api/v1/remediation-history/executions,
// Issue #2833 Milestone B). A non-empty CorrelationID selects the
// exact-identity reconstruction mode; a non-empty ExecutionID selects the
// name-keyed mode (#2842 — the detail read's single keyed lookup,
// composable with CorrelationID); both empty selects the windowed LIST
// mode. Zero windows mean "omit the parameter" so the DS defaults
// (tier1 24h, tier2 2160h) apply.
type ExecutionHistoryQuery struct {
	CorrelationID string
	ExecutionID   string
	Tier1Window   time.Duration
	Tier2Window   time.Duration
	ClusterID     string
	Limit         int
	// Cursor is the opaque server-issued DS cursor; empty is the first page.
	Cursor string
}

// ExecutionHistoryWindow is the echoed effective window actually served
// (AU-11): the bounds of what DS queried, never an implied total.
// EventsTruncated reports whether the DS audit-event query hit its
// retrieval cap — when true the page must not be read as the complete
// in-window population (#2833 R1).
type ExecutionHistoryWindow struct {
	Tier1Window     string
	Tier2Window     string
	EffectiveWindow string
	Applied         bool
	EventsTruncated bool
	// IdentityLoss (C7 round 2): any in-scope chain skipped WFE-family
	// events whose payload could not be accepted — the unread events may
	// carry an execution identity the consumer cannot see.
	IdentityLoss bool
	Since        *time.Time
	Until        *time.Time
}

// ExecutionHistoryMissingDimension is one per-dimension absence marker with
// its honest reason (e.g. current_spec_hash / "requires live assessment").
type ExecutionHistoryMissingDimension struct {
	Dimension string
	Reason    string
}

// ExecutionHistoryPhaseStep is one reconstructed phase-trajectory entry.
type ExecutionHistoryPhaseStep struct {
	Phase         string
	PreviousPhase string
	Timestamp     time.Time
}

// ExecutionHistoryComponentPair is one recorded per-component
// assessed/score pair (health/alert/metrics), verbatim.
type ExecutionHistoryComponentPair struct {
	Component string
	// Assessed carries the RECORDED assessed flag verbatim: nil means the
	// payload did not record it (C6, CodeRabbit history.go:842-thread) — an
	// absent flag must never surface as a recorded false classification.
	Assessed *bool
	Score    *float64
}

// ExecutionHistoryFailureRecord is the failure classification reconstructed
// from the workflow.failed event. The recorded free-text failure_message is
// deliberately NOT carried past this layer: the Console execution read
// contract redacts free-text failure output (CodeRabbit #2776 precedent).
type ExecutionHistoryFailureRecord struct {
	Reason              string
	FailedTask          string
	FailedStep          string
	WasExecutionFailure *bool
}

// ExecutionHistoryHashEvidence is the hash-computation evidence from
// effectiveness.hash.computed events (note: reconstruction carries the
// pre-remediation hash and the match flag, never a current-spec hash —
// that requires a live assessment).
type ExecutionHistoryHashEvidence struct {
	PreRemediationSpecHash  string
	PostRemediationSpecHash string
	HashMatch               *bool
}

// ExecutionHistoryRRApplication is the RemediationRequest application-state
// evidence from orchestrator.lifecycle events, verbatim.
type ExecutionHistoryRRApplication struct {
	OverallPhase string
	CrdOutcome   string
}

// ExecutionHistorySignalEvidence is the signal-state evidence from the
// alert component assessment events.
type ExecutionHistorySignalEvidence struct {
	Name          string
	AlertResolved *bool
	ActiveCount   *int32
}

// ExecutionHistoryEffectiveness is the row-qualified effectiveness score
// (#2842): the DD-017 v2.1 weighted score derived from exactly the
// provenance-qualified component evidence this row was reconstructed
// from. Score is nil when no component score was recorded (an explicit
// absence, never a zero); SpecDrift is a recorded 0.0.
type ExecutionHistoryEffectiveness struct {
	Score            *float64
	AssessmentStatus string
	ComputedAt       time.Time
}

// ExecutionHistoryVerification is the verification-dimension evidence
// reconstructed from EffectivenessAssessment and RemediationOrchestrator
// audit events. Absent dimensions are carried on the row's MissingFields,
// never fabricated.
type ExecutionHistoryVerification struct {
	EaPhase               string
	AssessmentReason      string
	AssessmentCompletedAt *time.Time
	ValidityDeadline      *time.Time
	ComponentAssessments  []ExecutionHistoryComponentPair
	Hash                  *ExecutionHistoryHashEvidence
	RRApplication         *ExecutionHistoryRRApplication
	Signal                *ExecutionHistorySignalEvidence
	// Effectiveness is the row-qualified score (#2842): present only when
	// the row's component evidence was recorded and attributable; a
	// tainted or empty evidence set leaves the row's MissingFields marker
	// instead.
	Effectiveness *ExecutionHistoryEffectiveness
}

// ExecutionHistoryRow is the sanitized, redacted DS reconstruction row as
// consumed by the Console history projection. It intentionally drops the
// recorded free-text failure message (AU-9/ASVS redaction, #2776
// precedent) and carries every unreconstructed dimension as an explicit
// MissingFields marker instead of a zero value.
type ExecutionHistoryRow struct {
	Source          string // provenance const "audit-reconstruction"
	ObservedAt      time.Time
	CorrelationID   string
	ExecutionName   string
	Namespace       string
	ClusterID       string
	WorkflowID      string
	WorkflowVersion string
	WorkflowName    string
	// WorkflowActionType is the recorded WorkflowRef.ActionType, verbatim
	// (C7: the WFE producer records it on selection/started events —
	// manager.go:511-512; empty when no event carried it).
	WorkflowActionType string
	TargetResource     string
	LatestPhase        string
	PhaseHistory       []ExecutionHistoryPhaseStep
	CreatedAt          *time.Time
	StartedAt          *time.Time
	CompletedAt        *time.Time
	Duration           string
	Failure            *ExecutionHistoryFailureRecord
	Verification       *ExecutionHistoryVerification
	MissingFields      []ExecutionHistoryMissingDimension
	Completeness       string // "complete" or "partial"
	// ErrorCode/ErrorDetail carry the explicit contradictory-chain row
	// error (code "contradictory-events"); the row fails closed with these
	// set and derived dimensions withheld by DS.
	ErrorCode   string
	ErrorDetail string
}

// ExecutionHistoryPage is one bounded page of reconstruction rows plus the
// echoed window (AU-11) and the opaque continuation cursor.
type ExecutionHistoryPage struct {
	Rows       []ExecutionHistoryRow
	NextCursor string
	Window     ExecutionHistoryWindow
}

// ErrInvalidExecutionHistoryQuery marks a DS CALLER-INPUT rejection on the
// execution-history route (HTTP 400: bad cursor syntax, window inversions —
// F2, #4905419864). Transport and server failures stay ordinary errors so
// the Console history seam can fail closed unavailable for those; this
// sentinel alone maps to a Console 400.
var ErrInvalidExecutionHistoryQuery = errors.New("ds: invalid execution history query")

// executionHistoryQueryParams maps the bounded Console query onto the ogen
// wire params: omitted bounds (zero windows, zero limit, empty cursor) stay
// omitted so the DS defaults apply; limit is clamped to the DS maximum.
func executionHistoryQueryParams(opts ExecutionHistoryQuery) ogenclient.ListExecutionHistoryParams {
	params := ogenclient.ListExecutionHistoryParams{}
	if opts.CorrelationID != "" {
		params.CorrelationId = ogenclient.NewOptString(opts.CorrelationID)
	}
	if opts.ExecutionID != "" {
		params.ExecutionId = ogenclient.NewOptString(opts.ExecutionID)
	}
	if opts.Tier1Window > 0 {
		params.Tier1Window = ogenclient.NewOptString(opts.Tier1Window.String())
	}
	if opts.Tier2Window > 0 {
		params.Tier2Window = ogenclient.NewOptString(opts.Tier2Window.String())
	}
	if opts.ClusterID != "" {
		params.ClusterId = ogenclient.NewOptString(opts.ClusterID)
	}
	limit := opts.Limit
	if limit > 0 {
		if limit > ExecutionHistoryMaxLimit {
			limit = ExecutionHistoryMaxLimit
		}
		params.Limit = ogenclient.NewOptInt32(int32(limit))
	}
	if opts.Cursor != "" {
		params.Cursor = ogenclient.NewOptString(opts.Cursor)
	}
	return params
}

// ListExecutionHistory queries the DS audit-reconstructed execution-history
// projection through the ogen client (Issue #2833 Milestone C: the Console
// history routes' backend read). It fails closed on every DS error; an
// empty rows slice means no audit events matched the query. A DS 400 is a
// caller-input rejection (F2, #4905419864) and wraps the
// ErrInvalidExecutionHistoryQuery sentinel; every other failure is an
// ordinary error (the Console seam fails closed unavailable for those).
func (c *OgenClient) ListExecutionHistory(ctx context.Context, opts ExecutionHistoryQuery) (ExecutionHistoryPage, error) {
	resp, err := c.client.ListExecutionHistory(ctx, executionHistoryQueryParams(opts))
	err = ogenx.ToError(resp, err)
	if err != nil {
		// Discriminated via the ogen HTTPError status already used in this
		// adapter (GetCorrelationEffectiveness's 404 twin): the very
		// defects the Console query validation exists to catch before the
		// call.
		var httpErr *ogenx.HTTPError
		if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusBadRequest {
			return ExecutionHistoryPage{}, fmt.Errorf("%w: %w", ErrInvalidExecutionHistoryQuery, err)
		}
		return ExecutionHistoryPage{}, fmt.Errorf("ds: list execution history: %w", err)
	}

	result, ok := resp.(*ogenclient.ExecutionHistoryResponse)
	if !ok {
		return ExecutionHistoryPage{}, fmt.Errorf("ds: unexpected response type %T", resp)
	}

	page := ExecutionHistoryPage{
		Rows: make([]ExecutionHistoryRow, 0, len(result.Rows)),
		Window: ExecutionHistoryWindow{
			Tier1Window:     result.Window.Tier1Window,
			Tier2Window:     result.Window.Tier2Window,
			EffectiveWindow: result.Window.EffectiveWindow,
			Applied:         result.Window.Applied,
			EventsTruncated: result.Window.EventsTruncated,
			IdentityLoss:    result.Window.IdentityLoss,
		},
	}
	if result.Window.Since.Set {
		since := result.Window.Since.Value
		page.Window.Since = &since
	}
	if result.Window.Until.Set {
		until := result.Window.Until.Value
		page.Window.Until = &until
	}
	if result.NextCursor.Set {
		page.NextCursor = result.NextCursor.Value
	}
	for i := range result.Rows {
		page.Rows = append(page.Rows, projectExecutionHistoryRow(&result.Rows[i]))
	}
	return page, nil
}

// projectExecutionHistoryRow maps one DS wire row onto the typed, redacted
// projection consumed by the Console history read. Free-text failure
// output is dropped here (AU-9/ASVS redaction); every value is carried
// verbatim otherwise — the ds layer never synthesizes a dimension.
func projectExecutionHistoryRow(row *ogenclient.ExecutionHistoryProjection) ExecutionHistoryRow {
	projected := ExecutionHistoryRow{
		Source:             string(row.Source),
		ObservedAt:         row.ObservedAt,
		CorrelationID:      row.CorrelationID,
		ExecutionName:      optStringValue(row.ExecutionName),
		Namespace:          optStringValue(row.Namespace),
		ClusterID:          optStringValue(row.ClusterID),
		WorkflowID:         optStringValue(row.WorkflowID),
		WorkflowVersion:    optStringValue(row.WorkflowVersion),
		WorkflowName:       optStringValue(row.WorkflowName),
		WorkflowActionType: optStringValue(row.WorkflowActionType),
		TargetResource:     optStringValue(row.TargetResource),
		Completeness:       string(row.Completeness),
	}
	if row.LatestPhase.Set {
		projected.LatestPhase = string(row.LatestPhase.Value)
	}
	projected.PhaseHistory = make([]ExecutionHistoryPhaseStep, 0, len(row.PhaseHistory))
	for i := range row.PhaseHistory {
		entry := row.PhaseHistory[i]
		step := ExecutionHistoryPhaseStep{
			Phase:     string(entry.Phase),
			Timestamp: entry.Timestamp,
		}
		if entry.PreviousPhase.Set {
			step.PreviousPhase = string(entry.PreviousPhase.Value)
		}
		projected.PhaseHistory = append(projected.PhaseHistory, step)
	}
	projected.CreatedAt = optDateTimePtr(row.CreatedAt)
	projected.StartedAt = optDateTimePtr(row.StartedAt)
	projected.CompletedAt = optDateTimePtr(row.CompletedAt)
	projected.Duration = optStringValue(row.Duration)
	if row.Failure.Set {
		projected.Failure = projectExecutionHistoryFailure(&row.Failure.Value)
	}
	if row.Verification.Set {
		projected.Verification = projectExecutionHistoryVerification(&row.Verification.Value)
	}
	for i := range row.MissingFields {
		projected.MissingFields = append(projected.MissingFields, ExecutionHistoryMissingDimension{
			Dimension: row.MissingFields[i].Dimension,
			Reason:    row.MissingFields[i].Reason,
		})
	}
	if row.Error.Set {
		projected.ErrorCode = string(row.Error.Value.Code)
		projected.ErrorDetail = row.Error.Value.Detail
	}
	return projected
}

// projectExecutionHistoryFailure redacts the recorded free-text failure
// message and carries the bounded DD-CONTRACT-001 classification verbatim.
func projectExecutionHistoryFailure(failure *ogenclient.ExecutionHistoryFailure) *ExecutionHistoryFailureRecord {
	record := &ExecutionHistoryFailureRecord{
		FailedTask: optStringValue(failure.FailedTaskName),
		FailedStep: optStringValue(failure.FailedStepName),
	}
	if failure.Reason.Set {
		record.Reason = string(failure.Reason.Value)
	}
	if failure.WasExecutionFailure.Set {
		wasExecutionFailure := failure.WasExecutionFailure.Value
		record.WasExecutionFailure = &wasExecutionFailure
	}
	return record
}

func projectExecutionHistoryVerification(verification *ogenclient.ExecutionHistoryVerification) *ExecutionHistoryVerification {
	projected := &ExecutionHistoryVerification{}
	if verification.EaPhase.Set {
		projected.EaPhase = string(verification.EaPhase.Value)
	}
	projected.AssessmentReason = optStringValue(verification.AssessmentReason)
	projected.AssessmentCompletedAt = optDateTimePtr(verification.AssessmentCompletedAt)
	projected.ValidityDeadline = optDateTimePtr(verification.ValidityDeadline)
	for i := range verification.ComponentAssessments {
		pair := verification.ComponentAssessments[i]
		projectedPair := ExecutionHistoryComponentPair{Component: string(pair.Component)}
		if pair.Assessed.Set {
			// C6 (CodeRabbit history.go:842-thread): carry the PRESENCE of
			// the recorded flag — nil means absent, never a fabricated
			// recorded-false.
			assessed := pair.Assessed.Value
			projectedPair.Assessed = &assessed
		}
		if pair.Score.Set && !pair.Score.Null {
			score := pair.Score.Value
			projectedPair.Score = &score
		}
		projected.ComponentAssessments = append(projected.ComponentAssessments, projectedPair)
	}
	if verification.Hash.Set {
		hash := &ExecutionHistoryHashEvidence{
			PreRemediationSpecHash:  optStringValue(verification.Hash.Value.PreRemediationSpecHash),
			PostRemediationSpecHash: optStringValue(verification.Hash.Value.PostRemediationSpecHash),
		}
		if verification.Hash.Value.HashMatch.Set {
			hashMatch := verification.Hash.Value.HashMatch.Value
			hash.HashMatch = &hashMatch
		}
		projected.Hash = hash
	}
	if verification.RrApplication.Set {
		projected.RRApplication = &ExecutionHistoryRRApplication{
			OverallPhase: optStringValue(verification.RrApplication.Value.OverallPhase),
			CrdOutcome:   optStringValue(verification.RrApplication.Value.CrdOutcome),
		}
	}
	if verification.Signal.Set {
		signal := &ExecutionHistorySignalEvidence{Name: optStringValue(verification.Signal.Value.Name)}
		if verification.Signal.Value.AlertResolved.Set {
			alertResolved := verification.Signal.Value.AlertResolved.Value
			signal.AlertResolved = &alertResolved
		}
		if verification.Signal.Value.ActiveCount.Set {
			activeCount := verification.Signal.Value.ActiveCount.Value
			signal.ActiveCount = &activeCount
		}
		projected.Signal = signal
	}
	if verification.Effectiveness.Set {
		effectiveness := &ExecutionHistoryEffectiveness{
			AssessmentStatus: verification.Effectiveness.Value.AssessmentStatus,
			ComputedAt:       verification.Effectiveness.Value.ComputedAt,
		}
		if verification.Effectiveness.Value.Score.Set && !verification.Effectiveness.Value.Score.Null {
			score := verification.Effectiveness.Value.Score.Value
			effectiveness.Score = &score
		}
		projected.Effectiveness = effectiveness
	}
	return projected
}

func optDateTimePtr(value ogenclient.OptDateTime) *time.Time {
	if !value.Set {
		return nil
	}
	httpDate := value.Value
	return &httpDate
}
