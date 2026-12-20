package followup

// timeline.go implements tools.FollowupTimelineSource over the DS
// correlation audit read — the same unified audit store the console's #2749
// lifecycle read consumes (CC7.2 reconstruction contract). Shared by the
// production wiring (cmd/apifrontend) and the integration tests (#2884
// CodeRabbit round-2 plan, docs/tests/2884/CODERABBIT_ROUND2_PLAN.md).
// It lives in its own package because it bridges ds.Client and the tools
// timeline contract, which import each other.
//
// Discipline (mirroring #2749's auditlifecycle.Service):
//   - Whole-correlation case-uniqueness scan from offset 0 (resolveCase
//     pattern, service.go:195-234): a correlation spanning more than one
//     linked CaseRef fails closed (refs equal to the correlation id are
//     excluded first — resolveCase parity, service.go:199), and so does an
//     untrustworthy pagination block (!PaginationKnown, service.go:218-219).
//   - Short-page stop (CodeRabbit round-4, thread 4991002356): the scan
//     pages the WHOLE correlation (event_timestamp DESC, event_id DESC —
//     pinned at audit_events_builder.go:199-200) and stops only when a page
//     returns fewer than FollowupTimelinePageLimit rows — HasMore/Total are
//     not trusted for the stop decision (DS counts Total before the page
//     select; a concurrent insert can leave a full page with HasMore=false).
//     EventID dedup handles insert-induced re-serves (duplicates, never
//     skips). A decreasing Total between pages fails closed: counts are
//     monotone under inserts, so a shrink means rows were deleted mid-scan
//     (retention purge) and the as-of-terminal evidence set is incomplete.
//     Strictly after the terminal timestamp, only the
//     terminalTransitionEventTypes family is admitted (terminal-boundary
//     association).
//   - Fail-closed scan bound: 100 pages × 200 events = 20,000 events,
//     mirroring #2749's MaxCaseScanPages × MaxPageLimit exactly. When all
//     100 pages are full, one gated confirming fetch distinguishes
//     exactly-at-bound (empty → assembles) from beyond-bound (any row →
//     typed error, never silent truncation).

import (
	"context"
	"fmt"
	"strings"
	"time"

	roaudit "github.com/jordigilh/kubernaut/pkg/remediationorchestrator/audit"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/ds"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/tools"
)

// FollowupTimelinePageLimit is the fixed page size for the follow-up
// timeline scan (matches #2749's MaxPageLimit).
const FollowupTimelinePageLimit = 200

// FollowupTimelineMaxPages bounds the scan (matches #2749's
// MaxCaseScanPages; 100 × 200 = 20,000 events).
const FollowupTimelineMaxPages = 100

// FollowupTerminalGraceWindow bounds how long after the RR's CompletedAt
// the terminal transition's own audit events are still associated with the
// terminal snapshot. The RO emits those events in the same reconcile pass
// that commits the terminal status (verifying_handler.go:122-128 and :195-197,
// effectiveness_tracking.go:160-172), so a bounded window admits them while
// excluding unrelated later events.
const FollowupTerminalGraceWindow = 5 * time.Minute

// terminalTransitionEventTypes are the audit event types the RO emits
// synchronously AFTER committing terminal status (verifying_handler.go:122-128
// and :197; audit_events.go:272/:299/:447; BuildFailureEvent shares
// EventTypeLifecycleCompleted so every terminal outcome — Remediated,
// NoActionRequired, Failed, DryRun, VerificationTimedOut — is covered).
// Only these types are associated with the terminal boundary inside the grace
// window (CodeRabbit round-3, thread 4990075063): an unrelated correlation
// event inside the window is excluded. orchestrator.lifecycle.transitioned is
// deliberately absent — it is shared by every phase transition and
// cancellation stage (blocking.go:300, cancellation.go:161/:423,
// terminal_transitions.go:313), so a type-level rule cannot separate a
// terminal transition from an unrelated one.
var terminalTransitionEventTypes = map[string]bool{
	roaudit.EventTypeLifecycleCompleted:             true,
	roaudit.EventTypeLifecycleVerificationCompleted: true,
	roaudit.EventTypeLifecycleVerificationTimedOut:  true,
}

// ErrFollowupTimelineScanBound is returned when the correlation exceeds
// the bounded scan (fail-closed, consistent with #2749's StateUnavailable).
var ErrFollowupTimelineScanBound = fmt.Errorf("correlation exceeds the follow-up timeline scan bound")

// ErrFollowupTimelinePaginationUnknown is returned when the DS pagination
// metadata is untrustworthy mid-scan (fail-closed).
var ErrFollowupTimelinePaginationUnknown = fmt.Errorf("follow-up timeline scan received untrustworthy pagination metadata")

// ErrFollowupTimelineCaseConflict is returned when the correlation spans
// more than one linked case (fail-closed, mirroring #2749's spanning-cases rule).
var ErrFollowupTimelineCaseConflict = fmt.Errorf("correlation spans multiple cases; the follow-up timeline refuses assembly")

// ErrFollowupTimelineShrankMidScan is returned when the correlation's event
// count decreases between two pages of the same scan. Counts are monotone
// under inserts, so a shrink means rows were deleted mid-scan (a retention
// purge): fixed offsets shift retained rows into already-read windows and
// they would be silently skipped (CodeRabbit round-4 AB3, fresh-eyes
// corrected trace) — the as-of-terminal evidence set is incomplete, so the
// scan fails closed instead of assembling it.
var ErrFollowupTimelineShrankMidScan = fmt.Errorf("correlation shrank between pages; the evidence set changed mid-scan")

// CorrelationFollowupTimeline implements tools.FollowupTimelineSource over
// a ds.Client.
type CorrelationFollowupTimeline struct {
	client ds.Client
}

// NewCorrelationFollowupTimeline constructs the shared timeline adapter.
func NewCorrelationFollowupTimeline(client ds.Client) *CorrelationFollowupTimeline {
	return &CorrelationFollowupTimeline{client: client}
}

// FollowupTimeline assembles the as-of-terminal timeline for a remediation.
// notAfter is the RR's recorded terminal timestamp (Status.CompletedAt); the
// grace window extends it for the terminal transition's own events, and only
// the terminalTransitionEventTypes family is admitted strictly after notAfter
// (terminal-boundary association). The whole-correlation case scan requires
// paging the entire correlation (bounded), so the cutoff filters which events
// are ACCUMULATED, not when paging stops — mirroring #2749's resolveCase
// discipline. Stop rule (CodeRabbit round-4, thread 4991002356): a page is
// terminal only when it returns FEWER than FollowupTimelinePageLimit rows —
// HasMore/Total are not trusted (DS counts Total before the page select; a
// concurrent insert can leave a full page with HasMore=false). When all
// FollowupTimelineMaxPages pages are full, one gated confirming fetch
// distinguishes exactly-at-bound (empty page → success) from beyond-bound
// (any row → ErrFollowupTimelineScanBound).
func (t *CorrelationFollowupTimeline) FollowupTimeline(ctx context.Context, rrID string, notAfter time.Time) ([]tools.FollowupTimelineEvent, error) {
	cutoff := notAfter
	if !cutoff.IsZero() {
		cutoff = cutoff.Add(FollowupTerminalGraceWindow)
	}

	scan := &timelineScan{
		rrID:     rrID,
		notAfter: notAfter,
		cutoff:   cutoff,
		seen:     make(map[string]bool),
		events:   make([]tools.FollowupTimelineEvent, 0),
		caseRefs: make(map[string]bool),
	}
	for page := 0; page < FollowupTimelineMaxPages; page++ {
		result, err := t.queryPage(ctx, rrID, page)
		if err != nil {
			return nil, err
		}
		scan.absorb(result)
		if len(result.Events) < FollowupTimelinePageLimit {
			return scan.finish()
		}
	}
	// Every data page was full: one gated, non-absorbing confirm fetch. An
	// empty page proves the correlation is exactly at the bound; any row
	// means it exceeds 20,000 events — fail closed, never silent truncation.
	confirm, err := t.queryPage(ctx, rrID, FollowupTimelineMaxPages)
	if err != nil {
		return nil, err
	}
	if len(confirm.Events) > 0 {
		return nil, ErrFollowupTimelineScanBound
	}
	return scan.finish()
}

// queryPage fetches one fixed-size correlation page and enforces the
// fail-closed pagination-trust gate shared by data and confirm fetches.
func (t *CorrelationFollowupTimeline) queryPage(ctx context.Context, rrID string, page int) (ds.CorrelationAuditPage, error) {
	result, err := t.client.QueryCorrelationAuditEvents(ctx, ds.CorrelationAuditQuery{
		CorrelationID: rrID,
		Limit:         FollowupTimelinePageLimit,
		Offset:        page * FollowupTimelinePageLimit,
	})
	if err != nil {
		return ds.CorrelationAuditPage{}, fmt.Errorf("query correlation audit events: %w", err)
	}
	if !result.PaginationKnown {
		// Fail closed: the stop conditions depend on trustworthy pagination
		// metadata (#2749 review finding 4 precedent).
		return ds.CorrelationAuditPage{}, ErrFollowupTimelinePaginationUnknown
	}
	return result, nil
}

// timelineScan carries one correlation scan's accumulator state.
type timelineScan struct {
	rrID     string
	notAfter time.Time
	cutoff   time.Time
	seen     map[string]bool
	events   []tools.FollowupTimelineEvent
	caseRefs map[string]bool
	scanErr  error
	// total tracking for the mid-scan deletion tripwire (AB3).
	totalSeen bool
	total     int
}

// checkShrink is the mid-scan deletion tripwire (round-4 AB3, corrected
// trace): counts are monotone under inserts (a stale count only lags behind,
// it never exceeds a later count), so a strict decrease between two pages of
// the SAME scan means rows were deleted mid-scan — a retention purge.
// Fixed-offset paging would silently skip the shifted rows (dedup only
// discards); the scan fails closed instead.
func (s *timelineScan) checkShrink(result ds.CorrelationAuditPage) {
	if !result.PaginationKnown {
		return
	}
	if s.totalSeen && result.Total < s.total {
		s.scanErr = ErrFollowupTimelineShrankMidScan
	}
	s.total = result.Total
	s.totalSeen = true
}

// absorb folds one page's events into the scan accumulator.
func (s *timelineScan) absorb(result ds.CorrelationAuditPage) {
	s.checkShrink(result)
	for _, ev := range result.Events {
		// Whole-correlation case uniqueness: evaluated for every event,
		// independent of the cutoff window (uniqueness is a property of
		// the correlation, not the window). Refs equal to the correlation
		// id are excluded before the uniqueness check — resolveCase parity
		// (auditlifecycle/service.go:199; CodeRabbit round-4 AB4): a
		// self-referencing ref is the correlation's own id, not a second
		// case.
		if ev.Attribution.CaseRef != "" && ev.Attribution.CaseRef != s.rrID {
			s.caseRefs[ev.Attribution.CaseRef] = true
			if len(s.caseRefs) > 1 {
				s.scanErr = ErrFollowupTimelineCaseConflict
			}
		}
		if strings.HasPrefix(ev.EventType, "apifrontend.followup.") {
			// The follow-up class's own Q&A must not feed back into
			// later questions' assembled context. Match the full
			// persisted prefix exactly (fresh-eyes edge 2: a substring
			// match would also drop future console.followup_* or
			// ka.followup_* types from other services).
			continue
		}
		if !s.cutoff.IsZero() && ev.Timestamp.After(s.cutoff) {
			continue
		}
		if !s.notAfter.IsZero() && ev.Timestamp.After(s.notAfter) && !terminalTransitionEventTypes[ev.EventType] {
			// Inside the grace window but not associated with the terminal
			// transition: excluded (CodeRabbit round-3, thread 4990075063).
			// Events at or before CompletedAt are admitted regardless of type.
			continue
		}
		if s.seen[ev.EventID] {
			// Prepend-shift dedup: a concurrent insert newer than the
			// cutoff shifted this row onto a later page — duplicates,
			// never skips.
			continue
		}
		s.seen[ev.EventID] = true
		s.events = append(s.events, tools.FollowupTimelineEvent{
			EventType:  ev.EventType,
			ActorID:    ev.ActorID,
			ObservedAt: ev.Timestamp.UTC().Format(time.RFC3339),
			Summary:    ev.Action + " " + ev.Outcome,
		})
	}
}

// finish returns the accumulated events or the fail-closed scan error.
func (s *timelineScan) finish() ([]tools.FollowupTimelineEvent, error) {
	if s.scanErr != nil {
		return nil, s.scanErr
	}
	return s.events, nil
}
