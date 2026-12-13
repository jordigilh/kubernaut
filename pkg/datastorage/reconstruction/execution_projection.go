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

// Audit-sourced execution-history projection mapper (Issue #2833 Milestone B).
//
// Business Requirement: BR-AUDIT-005 v2.0 — reconstruction from audit traces.
// SOC2 CC7.2 (reconstruction completeness), FedRAMP AU-3 (record content).
//
// Derive, never fabricate: every dimension absent from the audit events
// present lands in the row's missing_fields with an honest reason, never as
// a zero value. Absent-by-design dimensions (current_spec_hash requires a
// live assessment; signal_target when no event carries it) are always
// marked and never degrade completeness. A contradictory (impossible)
// event chain fails the row closed with an explicit per-row error state,
// while an explainable discontinuity (H1: a previous_phase mismatch with a
// legal path and a legal claimed edge) degrades the row to partial with an
// additive phase_gap marker naming the absent intervening transition.
// Events that were present in the trail but failed strict decoding pin
// the chain as partial (#2833 round 1, Major 1).
package reconstruction

import (
	"fmt"
	"sort"
	"time"

	eaphase "github.com/jordigilh/kubernaut/pkg/effectivenessmonitor/phase"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	wfephase "github.com/jordigilh/kubernaut/pkg/workflowexecution/phase"
)

// Audit event types consumed by the execution-history projection. Shared by
// the mapper and the query so the closed event set stays in one place.
const (
	evtWFSelectionCompleted = "workflowexecution.selection.completed"
	evtWFExecutionStarted   = "workflowexecution.execution.started"
	evtWFStarted            = "workflowexecution.workflow.started"
	evtWFPhaseTransitioned  = "workflowexecution.phase.transitioned"
	evtWFCompleted          = "workflowexecution.workflow.completed"
	evtWFFailed             = "workflowexecution.workflow.failed"

	evtROWorkflowCreated          = "remediation.workflow_created"
	evtROLifecycleTransitioned    = "orchestrator.lifecycle.transitioned"
	evtROLifecycleCompleted       = "orchestrator.lifecycle.completed"
	evtROLifecycleFailed          = "orchestrator.lifecycle.failed"
	evtROLifecycleVerifyCompleted = "orchestrator.lifecycle.verification_completed"
	evtROLifecycleVerifyTimedOut  = "orchestrator.lifecycle.verification_timed_out"
	evtEMHealthAssessed           = "effectiveness.health.assessed"
	evtEMAlertAssessed            = "effectiveness.alert.assessed"
	evtEMMetricsAssessed          = "effectiveness.metrics.assessed"
	evtEMHashComputed             = "effectiveness.hash.computed"
	evtEMAssessmentScheduled      = "effectiveness.assessment.scheduled"
	evtEMAssessmentCompleted      = "effectiveness.assessment.completed"
	evtEMPhaseTransitioned        = "effectiveness.phase.transitioned"
)

// Absent-by-design dimension markers (ratified per-dimension-marker policy,
// #2833): they are always listed in missing_fields but never degrade
// completeness and are never fabricated with zero values.
const (
	missingDimCurrentSpecHash = "current_spec_hash"
	reasonRequiresLive        = "requires live assessment"
	missingDimSignalTarget    = "signal_target"
	reasonNoEventCarriesIt    = "no audit event carries it"
)

// Missing-dimension markers for recordable dimensions; each of these makes
// the row partial when absent. Each no-event reason has a pair: the certain
// claim (no such event recorded) and the qualified claim used when the
// chain's events may exist unread — strict-decode skips or retrieval-cap
// truncation — where asserting nonexistence would be false (AU-3, #2833
// round 2 Finding 2).
const (
	missingDimExecutionName = "execution_name"
	missingDimPhaseTraj     = "phase_trajectory"
	missingDimFailure       = "failure"
	missingDimEAPhase       = "ea_phase"
	missingDimAssessment    = "assessment_reason"
	missingDimAssessmentAt  = "assessment_completed_at"
	missingDimDeadline      = "validity_deadline"
	missingDimComponents    = "component_assessments"
	missingDimHash          = "hash"
	missingDimRRApplication = "rr_application"
	missingDimSignal        = "signal"

	reasonNoWFEStarted          = "no workflowexecution.execution.started event recorded"
	reasonNoWFEStartedUncertain = "no decodable workflowexecution.execution.started event read for this window/page"
	reasonNoEMEvent             = "no effectiveness audit event recorded"
	reasonNoEMEventUncertain    = "no decodable effectiveness audit event read for this window/page"
	reasonNoLifecycle           = "no orchestrator lifecycle event recorded"
	reasonNoLifecycleUncertain  = "no decodable orchestrator lifecycle event read for this window/page"
	reasonNoPhase               = "no phase-bearing workflowexecution event recorded"
	reasonNoPhaseUncertain      = "no decodable phase-bearing workflowexecution event read for this window/page"
	reasonNoStartTime           = "no WFE event recorded the execution start time"
	reasonNoStartTimeUncertain  = "no decodable WFE event read that recorded the execution start time"
)

// Provenance-uncertainty marker for legacy unqualified evidence on
// multi-cluster chains (review R1 on D6, #4905414516): a fully-unqualified
// legacy event (no recorded cluster or namespace) associated with every
// execution group, so a dimension it wrote may derive from another
// cluster's same-name execution — the row says so instead of publishing
// the value as confidently scoped.
const (
	missingDimVerificationProvenance = "verification_provenance"
	reasonLegacyUnqualifiedEvidence   = "part of the verification evidence derives from a legacy event without recorded cluster/namespace provenance — another cluster's same-name execution cannot be excluded"
)

// Association-count taint (I1, #4906316296): in a multi-group chain an
// event whose recorded provenance matches MORE THAN ONE execution group is
// ambiguous even when it is partially qualified (e.g. namespace-only on a
// shared-namespace fleet chain) — its dimensions may derive from either
// execution. The fully-unqualified legacy wildcard above is the narrow
// case of this rule.
const reasonMultiMatchEvidence = "part of the verification evidence derives from an event whose recorded cluster/namespace provenance matches more than one execution in this chain — another execution's same-name evidence cannot be excluded"

// Explainable phase-gap marker (H1, #4906316300/#4906316305): a
// previous_phase mismatch with a legal path AND a legal claimed edge is an
// explainable discontinuity — intervening transition(s) were dropped or
// never emitted — not an impossible lifecycle. The event folds and the row
// degrades to partial with this additive marker; the trajectory dimension
// itself is never overwritten (the trajectory IS present, with the gap
// named).
const (
	missingDimPhaseGap = "phase_gap"
)

// Multi-identity marker-row withholding (I2, #4906316292): a marker-only
// row whose lifecycle evidence spans multiple qualified cluster/namespace
// identities folds EA state that may belong to either identity; the
// EA-derived dimensions are withheld with this reason instead of published
// as one identity's state.
const reasonMultiIdentityEvidence = "lifecycle evidence spans multiple cluster/namespace identities; EA dimensions withheld"

// fmtPhaseGap renders the class-2 gap reason naming the recorded/claimed
// pair (AU-3 honesty: the gap is explicit, the pair is named).
func fmtPhaseGap(recorded, claimed string) string {
	return "intervening " + recorded + "→" + claimed + " transition(s) absent from the audit trail"
}

// ============================================================
// H1: CRD transition-graph imports + three-way classification
// ============================================================

// The real CRD state machines, imported from their single sources of truth
// (H1, #4906316300/#4906316305): WFE pkg/workflowexecution/phase/types.go
// and EA pkg/effectivenessmonitor/phase/types.go. The graphs are only
// consulted on the MISMATCH path — exact-match events' own edges are never
// validated (the aborted cancel-abort control pins a Cancelling→Running
// chain that stays legal to reconstruct).
func graphAsStringMap[T ~string](transitions map[T][]T) map[string][]string {
	graph := make(map[string][]string, len(transitions))
	for from, targets := range transitions {
		copyTargets := make([]string, 0, len(targets))
		for _, target := range targets {
			copyTargets = append(copyTargets, string(target))
		}
		graph[string(from)] = copyTargets
	}
	return graph
}

var (
	wfePhaseGraph = graphAsStringMap(wfephase.ValidTransitions)
	eaPhaseGraph  = graphAsStringMap(eaphase.ValidTransitions)

	// Package-level reachability memos: BFS transitive closures over the
	// two graphs (≤9 nodes each), computed once. A memo is a fine
	// optimization per the approved plan.
	wfePhaseReach = newPhaseGraphReachability(wfePhaseGraph)
	eaPhaseReach  = newPhaseGraphReachability(eaPhaseGraph)
)

// legalEdge reports whether the graph allows the direct edge from→to.
func legalEdge(graph map[string][]string, from, to string) bool {
	for _, target := range graph[from] {
		if target == to {
			return true
		}
	}
	return false
}

// phaseGraphReachability memoizes the BFS transitive closure of one
// transition graph: which target phases are reachable from each source
// phase through one or more legal edges (O(V+E) per source).
type phaseGraphReachability struct {
	reachable map[string]map[string]bool
}

func newPhaseGraphReachability(graph map[string][]string) *phaseGraphReachability {
	r := &phaseGraphReachability{reachable: make(map[string]map[string]bool, len(graph))}
	for source := range graph {
		seen := make(map[string]bool, len(graph))
		queue := append([]string(nil), graph[source]...)
		for len(queue) > 0 {
			target := queue[0]
			queue = queue[1:]
			if seen[target] {
				continue
			}
			seen[target] = true
			queue = append(queue, graph[target]...)
		}
		r.reachable[source] = seen
	}
	return r
}

// fromTo reports whether target is reachable from source through one or
// more legal edges. Unknown sources are unreachable (defensive: an unknown
// recorded phase can never explain a mismatch).
func (r *phaseGraphReachability) fromTo(source, target string) bool {
	targets, ok := r.reachable[source]
	if !ok {
		return false
	}
	return targets[target]
}

// classifyWFEPreviousMismatch classifies a WFE previous_phase mismatch
// against the real CRD graph (H1): impossible when (a) no legal path
// exists from the recorded latest phase to the claimed previous phase, or
// (b) the claimed previous cannot legally transition to the event's new
// phase (a fabricated edge — e.g. claimed Failed with an incoming
// Cancelling: Pending→Failed is a legal path but ValidTransitions[Failed]
// is empty, so no producer could emit Failed→Cancelling). Explainable
// (legal path AND legal edge) returns a non-empty gap reason instead.
func classifyWFEPreviousMismatch(recorded, claimed, newPhase string) (contradiction, gap string) {
	if !wfePhaseReach.fromTo(recorded, claimed) {
		return "recorded previous_phase " + claimed +
			" does not match the known latest phase " + recorded +
			" and no legal " + recorded + "→" + claimed +
			" transition path exists in the WorkflowExecution phase graph", ""
	}
	// C3 review round-1 finding F2: an empty new phase on the mismatch path
	// cannot be edge-checked, so it cannot earn the degrade class — fail
	// closed. Not producible by the real producers (buildPhaseTransitionedPayload
	// always sets Phase) — defensive hardening.
	if newPhase == "" {
		return "phase.transitioned payload carries previous_phase=" + claimed +
			" against the known latest phase " + recorded +
			" without recording its new phase — impossible to verify a legal transition", ""
	}
	if !legalEdge(wfePhaseGraph, claimed, newPhase) {
		return "recorded previous_phase " + claimed +
			" does not match the known latest phase " + recorded +
			" and the claimed " + claimed + "→" + newPhase +
			" transition is not a legal WorkflowExecution phase transition", ""
	}
	return "", fmtPhaseGap(recorded, claimed)
}

// classifyEAPreviousMismatch is the EA-lane twin of
// classifyWFEPreviousMismatch over the EffectivenessAssessment graph.
func classifyEAPreviousMismatch(recorded, claimed, newPhase string) (contradiction, gap string) {
	if !eaPhaseReach.fromTo(recorded, claimed) {
		return "recorded EA previous_phase " + claimed +
			" does not match the recorded EA phase " + recorded +
			" and no legal " + recorded + "→" + claimed +
			" transition path exists in the EffectivenessAssessment phase graph", ""
	}
	// C3 review round-1 finding F2: an empty new phase fails closed —
	// cannot be edge-checked, cannot earn the degrade class. Defensive
	// hardening (the real EM producer always sets Phase).
	if newPhase == "" {
		return "EA phase.transitioned payload carries previous_phase=" + claimed +
			" against the recorded EA phase " + recorded +
			" without recording its new phase — impossible to verify a legal transition", ""
	}
	if !legalEdge(eaPhaseGraph, claimed, newPhase) {
		return "recorded EA previous_phase " + claimed +
			" does not match the recorded EA phase " + recorded +
			" and the claimed " + claimed + "→" + newPhase +
			" transition is not a legal EffectivenessAssessment phase transition", ""
	}
	return "", fmtPhaseGap(recorded, claimed)
}

// reasonPair couples a certain no-event reason with its window/page-uncertain
// variant (picked when the chain has skips or truncation).
type reasonPair struct {
	certain   string
	uncertain string
}

var (
	pairNoWFEStarted = reasonPair{certain: reasonNoWFEStarted, uncertain: reasonNoWFEStartedUncertain}
	pairNoEMEvent    = reasonPair{certain: reasonNoEMEvent, uncertain: reasonNoEMEventUncertain}
	pairNoPhase      = reasonPair{certain: reasonNoPhase, uncertain: reasonNoPhaseUncertain}
	pairNoStartTime  = reasonPair{certain: reasonNoStartTime, uncertain: reasonNoStartTimeUncertain}
)

// qualified picks the pair's reason for the chain's certainty state.
func (p reasonPair) qualified(uncertain bool) string {
	if uncertain {
		return p.uncertain
	}
	return p.certain
}

// crd_outcome honesty (Major 4, #2833 round 1): the RO producer emits
// crd_outcome ONLY on the lifecycle.completed success path (outcome != ”,
// pkg/remediationorchestrator/audit/manager.go:535). The failure path and
// the verification events carry no crd_outcome, so the marker must say the
// FIELD was not carried on the recorded path — not that no lifecycle event
// exists.
const (
	missingDimCrdOutcome   = "crd_outcome"
	reasonNoCrdOutcome     = "no lifecycle event carries crd_outcome for the recorded path (RO producer under-emission, see #2833)"
	missingDimOverallPhase = "overall_phase"
	reasonNoROTransition   = "no orchestrator lifecycle transition event recorded"
)

// ExecutionChainEvent is one audit event relevant to execution-history
// reconstruction, already decoded into its typed payload family. Exactly one
// of WFE/RO/EM is non-nil, selected by the event family of EventType.
type ExecutionChainEvent struct {
	EventType string
	Timestamp time.Time
	Namespace string
	ClusterID string
	WFE       *ogenclient.WorkflowExecutionAuditPayload
	RO        *ogenclient.RemediationOrchestratorAuditPayload
	EM        *ogenclient.EffectivenessAssessmentAuditPayload
}

// BuildExecutionHistoryRows reconstructs sanitized execution-history
// projection rows for one remediation lifecycle (correlation) from its audit
// events. Events are processed in timestamp order; WFE events are grouped by
// their composite identity (cluster, namespace, executionName — D6,
// #4905414516), and correlation-level RO/EM evidence (verification
// dimensions) associates to each execution by its recorded provenance, so
// fleet clusters sharing the same RR+WFE names project as independent rows
// carrying their own evidence. A correlation with no WFE events still yields
// one honest marker row.
//
// Events that were present in the trail but failed strict decoding are
// counted per type on chain.Skipped: every row of such a chain carries a
// missing_fields marker per skipped type and is never complete (CC7.2 — a
// partially readable trail must never project as fully reconstructed,
// #2833 round 1 Major 1).
//
// The returned rows are ordered newest-execution-first (by the first event
// timestamp of each execution, descending) so the caller can paginate with a
// stable order.
func BuildExecutionHistoryRows(correlationID string, chain ExecutionChain, observedAt time.Time) []ogenclient.ExecutionHistoryProjection {
	ordered := make([]ExecutionChainEvent, len(chain.Events))
	copy(ordered, chain.Events)
	sort.SliceStable(ordered, func(i, j int) bool {
		return ordered[i].Timestamp.Before(ordered[j].Timestamp)
	})

	// Chain events may exist unread (strict-decode skips) or may have been
	// dropped by the retrieval cap: generic "no event recorded" reasons must
	// be qualified so they never assert a false absence (AU-3, #2833 R2).
	existenceUncertain := len(chain.Skipped) > 0 || chain.Truncated

	groups, identityEvents := groupExecutionEvents(ordered)

	// I1 (#4906316296): count each lifecycle event's group associations
	// across the whole chain — in a multi-group chain an event matching
	// more than one group taints its contributions with the explicit
	// provenance-uncertainty marker (the fully-unqualified legacy wildcard
	// is the narrow case: it matches every group).
	groupAssociations := make([]int, len(ordered))
	for i, event := range ordered {
		if event.RO == nil && event.EM == nil {
			continue
		}
		for _, group := range groups {
			if group.key.matches(event.ClusterID, event.Namespace) {
				groupAssociations[i]++
			}
		}
	}

	if len(groups) == 0 {
		// No execution identity anywhere: all correlation-level evidence
		// belongs to the one honest marker row. I2 (#4906316292): qualified
		// lifecycle evidence spanning more than one (cluster, namespace)
		// identity cannot fold into one EA state — EA-derived dimensions
		// are withheld with the multi-identity reason instead of colliding
		// (and the EA transition chain is not run chain-globally, so
		// cross-identity transitions cannot read as contradictions).
		eaWithheld := lifecycleSpansMultipleIdentities(ordered)
		lifecycle, eaContradiction := buildLifecycleEvidence(
			wrapUnassociatedLifecycleEvents(ordered), eaWithheld)
		row := buildMarkerOnlyRow(correlationID, rowBuildContext{
			lifecycle:          lifecycle,
			observedAt:         observedAt,
			existenceUncertain: existenceUncertain,
			eaContradiction:    eaContradiction,
			eaWithheld:         eaWithheld,
		})
		applySelectionIdentity(&row, identityEvents)
		applyUndecodableMarkers(&row, chain)
		return []ogenclient.ExecutionHistoryProjection{row}
	}

	// Row and its group's sort key travel together so the newest-first
	// order stays keyed on the composite group identity (D6).
	type rowWithKey struct {
		row ogenclient.ExecutionHistoryProjection
		key executionKey
		at  time.Time
	}
	keyed := make([]rowWithKey, 0, len(groups))
	multiGroup := len(groups) > 1
	for _, group := range groups {
		// Each execution's evidence set is its own (cluster, namespace)
		// slice of the correlation's RO/EM events: the ev.ea singleton and
		// the D1 f2/f3 EA-transition discipline apply inside the set, so a
		// same-name request on another cluster neither pollutes this row's
		// verification dimensions nor can contradict its EA chain.
		lifecycle, eaContradiction := buildLifecycleEvidence(
			lifecycleEventsForGroup(ordered, groupAssociations, group), false)
		row := buildExecutionRow(correlationID, group, identityEvents, rowBuildContext{
			lifecycle:          lifecycle,
			observedAt:         observedAt,
			existenceUncertain: existenceUncertain,
			eaContradiction:    eaContradiction,
			multiGroup:         multiGroup,
		})
		applyUndecodableMarkers(&row, chain)
		keyed = append(keyed, rowWithKey{row: row, key: group.key, at: group.firstEventAt})
	}

	sort.SliceStable(keyed, func(i, j int) bool {
		return keyed[i].at.After(keyed[j].at)
	})
	rows := make([]ogenclient.ExecutionHistoryProjection, 0, len(keyed))
	for _, entry := range keyed {
		rows = append(rows, entry.row)
	}
	return rows
}

// lifecycleEvidenceEvent couples one RO/EM lifecycle event with its
// association-based provenance ambiguity (I1, #4906316296): ambiguous
// reports that the event matched more than one execution group in its
// chain, so any dimension it writes cannot be attributed to a single
// execution.
type lifecycleEvidenceEvent struct {
	event     ExecutionChainEvent
	ambiguous bool
}

// wrapUnassociatedLifecycleEvents wraps every RO/EM event of a chain that
// has no execution groups (marker-only row): with no groups there is
// nothing to be ambiguous across.
func wrapUnassociatedLifecycleEvents(events []ExecutionChainEvent) []lifecycleEvidenceEvent {
	wrapped := make([]lifecycleEvidenceEvent, 0, len(events))
	for _, event := range events {
		if event.RO == nil && event.EM == nil {
			continue
		}
		wrapped = append(wrapped, lifecycleEvidenceEvent{event: event})
	}
	return wrapped
}

// lifecycleSpansMultipleIdentities (I2, #4906316292) partitions the
// lifecycle evidence by its distinct QUALIFIED (cluster, namespace)
// tuples: qualified events (recorded cluster and/or namespace) each
// identify the identity their evidence belongs to; unqualified leftovers
// never create a partition, and the marker row publishes no identity
// dimensions (execution_name is explicitly marked missing), so there is
// no attributable identity for their evidence to pollute — I1's taint
// only asserts on multi-group execution rows, which this lane has none
// of (C3 review round-1 finding F1: the prior citation was inaccurate).
// More than one qualified partition means the marker row's single folded
// EA state would mix identities.
func lifecycleSpansMultipleIdentities(events []ExecutionChainEvent) bool {
	partitions := make(map[string]bool, 2)
	for _, event := range events {
		if event.RO == nil && event.EM == nil {
			continue
		}
		if event.ClusterID == "" && event.Namespace == "" {
			continue
		}
		partitions[event.ClusterID+"\x00"+event.Namespace] = true
	}
	return len(partitions) > 1
}

// lifecycleEventsForGroup selects the correlation-level RO/EM events that
// associate with one execution group's composite identity (D6, #4905414516):
// qualified events (recorded cluster and/or namespace) associate only with
// their exact provenance; fully-unqualified events associate with every
// group (legacy payloads whose identity was never recorded).
// groupAssociations is aligned with events and carries each event's
// chain-wide group association count (I1): >1 marks the association
// ambiguous.
func lifecycleEventsForGroup(events []ExecutionChainEvent, groupAssociations []int, group executionGroup) []lifecycleEvidenceEvent {
	associated := make([]lifecycleEvidenceEvent, 0, len(events))
	for i, event := range events {
		if event.RO == nil && event.EM == nil {
			continue
		}
		if group.key.matches(event.ClusterID, event.Namespace) {
			associated = append(associated, lifecycleEvidenceEvent{
				event:     event,
				ambiguous: groupAssociations[i] > 1,
			})
		}
	}
	return associated
}

// applyUndecodableMarkers pins the honesty contract for chains that had
// present-but-undecodable audit events: one missing_fields marker per
// skipped event type (reason carries the count), and the row can never be
// complete (#2833 round 1 Major 1, CC7.2).
func applyUndecodableMarkers(row *ogenclient.ExecutionHistoryProjection, chain ExecutionChain) {
	if len(chain.Skipped) == 0 {
		return
	}
	row.Completeness = ogenclient.ExecutionHistoryProjectionCompletenessPartial
	missing := &row.MissingFields
	// Deterministic order: iterate the closed event-type set first, then any
	// unknown extras.
	for _, eventType := range sortedSkippedTypes(chain.Skipped) {
		addMissing(missing, eventType, fmtUndecodableReason(chain.Skipped[eventType]))
	}
}

// sortedSkippedTypes returns the skipped event types in deterministic order
// (closed-set order first, then unknown extras sorted). Uses the hoisted
// package-level set (#2833 round 2 Finding 6).
func sortedSkippedTypes(skipped map[string]int) []string {
	ordered := make([]string, 0, len(skipped))
	for _, eventType := range executionHistoryEventTypes {
		if _, ok := skipped[eventType]; ok {
			ordered = append(ordered, eventType)
		}
	}
	extras := make([]string, 0, len(skipped))
	for eventType := range skipped {
		if !executionHistoryEventTypesSet[eventType] {
			extras = append(extras, eventType)
		}
	}
	sort.Strings(extras)
	return append(ordered, extras...)
}

func fmtUndecodableReason(count int) string {
	unit := "events"
	if count == 1 {
		unit = "event"
	}
	return fmt.Sprintf("%d undecodable audit %s of this type present in the chain", count, unit)
}

// lifeEvidence holds correlation-level verification evidence reconstructed
// from RO and EM events. Every field may be unset; the row assembler turns
// unset fields into missing_fields markers. Decomposed into focused
// sub-structs per the god-struct split of the Go anti-pattern checklist
// (GO-ANTIPATTERN-AUDIT Wave 7, #2833).
type lifeEvidence struct {
	rr         rrApplicationEvidence
	ea         eaLifecycleEvidence
	components map[string]ogenclient.ExecutionHistoryComponentAssessment
	hash       hashEvidence
	signal     signalEvidence
	// legacyTainted reports that at least one value this evidence set
	// carries was written by a fully-unqualified legacy event (no recorded
	// cluster AND no recorded namespace) — review-round-1 minor on D6
	// (#4905414516): on a multi-cluster chain such an event's dimensions
	// cannot be attributed to THIS cluster, so the row must say so.
	legacyTainted bool
	// ambiguousTainted reports that at least one value this evidence set
	// carries was written by an event whose provenance matched more than
	// one execution group in the chain (I1, #4906316296) — e.g. a
	// namespace-only event on a shared-namespace fleet chain.
	ambiguousTainted bool
	// phaseGaps collects the H1 class-2 explainable-discontinuity reasons
	// (a legal-but-absent intervening EA transition): each becomes an
	// additive phase_gap missing_fields marker on the fed row, which is
	// forced partial while never overwriting the trajectory dimension.
	phaseGaps []string
}

// rrApplicationEvidence is the RemediationOrchestrator lifecycle chain state.
// lifecycleSeen distinguishes "no lifecycle events recorded" from "lifecycle
// events recorded but crd_outcome not emitted on this path" — distinct TRUE
// marker reasons (AU-3 honesty, #2833 round 1 Major 4).
type rrApplicationEvidence struct {
	overallPhase  string
	crdOutcome    string
	lifecycleSeen bool
}

// eaLifecycleEvidence is the EffectivenessAssessment lifecycle evidence.
type eaLifecycleEvidence struct {
	phase         string
	completionAt  time.Time
	completionSet bool
	completionRsn string
	validityUntil time.Time
	validitySet   bool
}

// hashEvidence is the effectiveness.hash.computed recorded state.
type hashEvidence struct {
	pre      string
	post     string
	matchSet bool
	match    bool
}

// signalEvidence is the recorded signal/alert resolution state.
type signalEvidence struct {
	name        string
	alertResolv bool
	alertResSet bool
	activeCount int32
	activeSet   bool
}

func newLifeEvidence() *lifeEvidence {
	return &lifeEvidence{components: make(map[string]ogenclient.ExecutionHistoryComponentAssessment, 3)}
}

// buildLifecycleEvidence folds one evidence set's RO/EM events (in order)
// into the shared verification evidence. Later events win for scalar dims.
// A contradictory EA transition chain (D1 f2/f3, #4905414509) returns a
// non-empty contradiction description: the row(s) fed by this evidence set
// must fail closed instead of projecting a trajectory nobody recorded.
// Contributions from fully-unqualified legacy events (no recorded cluster
// or namespace) mark the evidence legacy-tainted, and contributions from
// events matching more than one group (I1) mark it ambiguous-tainted, so
// multi-cluster rows can carry the explicit provenance-uncertainty marker
// (review R1 on D6). skipEAPhaseTransitions (I2) suppresses the EA
// transition chain discipline entirely — used for marker-only rows whose
// qualified lifecycle evidence spans multiple cluster/namespace identities,
// where one folded EA state would mix identities and cross-identity
// transitions would read as contradictions.
func buildLifecycleEvidence(events []lifecycleEvidenceEvent, skipEAPhaseTransitions bool) (*lifeEvidence, string) {
	ev := newLifeEvidence()

	for _, associated := range events {
		event := associated.event
		legacy := event.ClusterID == "" && event.Namespace == ""
		ambiguous := associated.ambiguous
		switch {
		case event.RO != nil:
			applyROEvent(ev, event.RO, event.EventType, legacy, ambiguous)
		case event.EM != nil:
			if contradiction := applyEMEvent(ev, event.EM, event.EventType, legacy, ambiguous, skipEAPhaseTransitions); contradiction != "" {
				return ev, contradiction
			}
		}
	}
	return ev, ""
}

func applyROEvent(ev *lifeEvidence, p *ogenclient.RemediationOrchestratorAuditPayload, eventType string, legacy, ambiguous bool) {
	wrote := false
	if isROLifecycleEvent(eventType) {
		ev.rr.lifecycleSeen = true
		wrote = true
	}
	switch eventType {
	case evtROLifecycleTransitioned:
		if p.ToPhase.IsSet() {
			ev.rr.overallPhase = p.ToPhase.Value
			wrote = true
		}
	case evtROLifecycleCompleted, evtROLifecycleFailed, evtROLifecycleVerifyCompleted, evtROLifecycleVerifyTimedOut:
		// Only the lifecycle.completed success path carries crd_outcome in
		// production (pkg/remediationorchestrator/audit/manager.go:535);
		// reading it from the other types must not imply they ever supply it.
		if p.CrdOutcome.IsSet() {
			ev.rr.crdOutcome = p.CrdOutcome.Value
			wrote = true
		}
	}
	markProvenanceContribution(ev, legacy, ambiguous, wrote)
}

// isROLifecycleEvent reports whether the event type belongs to the
// orchestrator lifecycle chain (as opposed to e.g. remediation.workflow_created).
func isROLifecycleEvent(eventType string) bool {
	switch eventType {
	case evtROLifecycleTransitioned, evtROLifecycleCompleted, evtROLifecycleFailed,
		evtROLifecycleVerifyCompleted, evtROLifecycleVerifyTimedOut:
		return true
	}
	return false
}

// isTerminalEAPhase reports whether the verbatim EA CRD phase is terminal:
// the assessment lifecycle ends at Completed, Failed or Cancelled — no
// transition may leave them (review-round-1 MAJOR on #4905414509).
func isTerminalEAPhase(phase string) bool {
	switch phase {
	case string(ogenclient.EffectivenessAssessmentAuditPayloadPhaseCompleted),
		string(ogenclient.EffectivenessAssessmentAuditPayloadPhaseFailed),
		string(ogenclient.EffectivenessAssessmentAuditPayloadPhaseCancelled):
		return true
	}
	return false
}

// applyEAPhaseTransition validates and folds one effectiveness.phase.
// transitioned payload (D1 f2/f3, #4905414509, + review-round-1 MAJOR, +
// H1 #4906316300): the same three-way classification the WFE trajectory
// enforces — including its terminal rule. No recorded EA phase yet means
// any first-visible transition with a non-terminal predecessor is accepted
// (an honest late-window entry — its predecessor lives outside the read
// window); the chain fails closed when (a) a transition arrives after the
// EA already reached a terminal phase (Completed/Failed/Cancelled), (b) a
// first-visible transition claims a TERMINAL predecessor — an
// out-of-terminal transition (e.g. Completed→Assessing) never has a legal
// producer, inside or outside the window, or (c) a previous_phase mismatch
// is IMPOSSIBLE: no legal path from the recorded phase to the claimed
// previous through the EA CRD graph, or a fabricated claimed edge (H1
// class 1). A mismatch with a legal path AND a legal claimed edge is an
// explainable discontinuity (H1 class 2, #4906316300: a dropped
// intervening transition): the event folds, the gap is collected on the
// evidence (ev.phaseGaps — additive phase_gap markers + forced-partial
// row, never a destroyed one). Returns a non-empty contradiction
// description on failure.
func applyEAPhaseTransition(ev *lifeEvidence, p *ogenclient.EffectivenessAssessmentAuditPayload) string {
	if ev.ea.phase != "" && isTerminalEAPhase(ev.ea.phase) {
		return "EA phase transition recorded after the terminal EA phase " + ev.ea.phase
	}
	if p.PreviousPhase.IsSet() && isTerminalEAPhase(string(p.PreviousPhase.Value)) {
		return "recorded EA previous_phase " + string(p.PreviousPhase.Value) +
			" is a terminal phase — an out-of-terminal EA transition is a malformed chain"
	}
	if p.PreviousPhase.IsSet() && ev.ea.phase != "" &&
		string(p.PreviousPhase.Value) != ev.ea.phase {
		newPhase := ""
		if p.Phase.IsSet() {
			newPhase = string(p.Phase.Value)
		}
		contradiction, gap := classifyEAPreviousMismatch(ev.ea.phase, string(p.PreviousPhase.Value), newPhase)
		if contradiction != "" {
			return contradiction
		}
		ev.phaseGaps = append(ev.phaseGaps, gap)
	}
	if p.Phase.IsSet() {
		ev.ea.phase = string(p.Phase.Value)
	}
	// D1 f1 (#4905414509): the EM cancellation path records the completion
	// time on the phase.transitioned payload — fold it in addition to
	// assessment.completed so cancelled rows carry their recorded
	// completion (AU-3).
	if p.CompletedAt.IsSet() {
		ev.ea.completionAt = p.CompletedAt.Value
		ev.ea.completionSet = true
	}
	return ""
}

func applyEMEvent(ev *lifeEvidence, p *ogenclient.EffectivenessAssessmentAuditPayload, eventType string, legacy, ambiguous bool, skipEAPhaseTransitions bool) string {
	switch eventType {
	case evtEMPhaseTransitioned:
		// I2 multi-identity marker rows skip the EA transition chain: one
		// folded EA state cannot represent several identities, and the
		// EA-derived dimensions are withheld (attachLifecycleEvidence) —
		// so there is nothing to validate and nothing to taint here.
		if skipEAPhaseTransitions {
			return ""
		}
		if contradiction := applyEAPhaseTransition(ev, p); contradiction != "" {
			return contradiction
		}
		markProvenanceContribution(ev, legacy, ambiguous, p.Phase.IsSet() || p.CompletedAt.IsSet())
	case evtEMAssessmentCompleted:
		applyAssessmentCompleted(ev, p)
		markProvenanceContribution(ev, legacy, ambiguous,
			p.Reason.IsSet() || p.CompletedAt.IsSet() || p.SignalName.IsSet())
	case evtEMAssessmentScheduled:
		if p.ValidityDeadline.IsSet() {
			ev.ea.validityUntil = p.ValidityDeadline.Value
			ev.ea.validitySet = true
			markProvenanceContribution(ev, legacy, ambiguous, true)
		}
	case evtEMHashComputed:
		wrote := p.PreRemediationSpecHash.IsSet() || p.PostRemediationSpecHash.IsSet() || p.HashMatch.IsSet()
		if wrote {
			ev.hash = foldHashEvent(ev.hash, p)
			markProvenanceContribution(ev, legacy, ambiguous, true)
		}
	case evtEMHealthAssessed, evtEMAlertAssessed, evtEMMetricsAssessed:
		// A component event always creates (or overwrites) a component
		// entry, so it always contributes.
		foldComponentEvent(ev, p, eventType)
		markProvenanceContribution(ev, legacy, ambiguous, true)
	}
	return ""
}

// markProvenanceContribution taints the evidence set when a contribution
// came from an event whose attribution is ambiguous (review R1 on D6,
// #4905414516 + I1 #4906316296): a fully-unqualified legacy event (no
// recorded cluster or namespace — the wildcard narrow case) legacy-taints;
// an event matching more than one execution group in the chain
// ambiguous-taints. On a multi-execution chain such values cannot be
// attributed to THIS execution.
func markProvenanceContribution(ev *lifeEvidence, legacy, ambiguous, wrote bool) {
	if !wrote {
		return
	}
	if legacy {
		ev.legacyTainted = true
	}
	if ambiguous {
		ev.ambiguousTainted = true
	}
}

func applyAssessmentCompleted(ev *lifeEvidence, p *ogenclient.EffectivenessAssessmentAuditPayload) {
	if p.Reason.IsSet() {
		ev.ea.completionRsn = p.Reason.Value
	}
	if p.CompletedAt.IsSet() {
		ev.ea.completionAt = p.CompletedAt.Value
		ev.ea.completionSet = true
	}
	if p.SignalName.IsSet() {
		ev.signal.name = p.SignalName.Value
	}
}

// foldHashEvent folds one hash.computed payload into the hash evidence.
func foldHashEvent(hash hashEvidence, p *ogenclient.EffectivenessAssessmentAuditPayload) hashEvidence {
	if p.PreRemediationSpecHash.IsSet() {
		hash.pre = p.PreRemediationSpecHash.Value
	}
	if p.PostRemediationSpecHash.IsSet() {
		hash.post = p.PostRemediationSpecHash.Value
	}
	if p.HashMatch.IsSet() {
		hash.match = p.HashMatch.Value
		hash.matchSet = true
	}
	return hash
}

// foldComponentEvent folds one component-assessment payload into the
// component map (latest wins per component) and the signal evidence (alert
// component only).
func foldComponentEvent(ev *lifeEvidence, p *ogenclient.EffectivenessAssessmentAuditPayload, eventType string) {
	ca := ogenclient.ExecutionHistoryComponentAssessment{
		Component: ogenclient.ExecutionHistoryComponentAssessmentComponent(
			EMComponentForEventType(eventType)),
	}
	if p.Assessed.IsSet() {
		ca.Assessed = p.Assessed
	}
	if p.Score.IsSet() {
		ca.Score = p.Score
	}
	ev.components[string(ca.Component)] = ca

	if eventType != evtEMAlertAssessed || !p.AlertResolution.IsSet() {
		return
	}
	res := p.AlertResolution.Value
	if res.AlertResolved.IsSet() {
		ev.signal.alertResolv = res.AlertResolved.Value
		ev.signal.alertResSet = true
	}
	if res.ActiveCount.IsSet() {
		ev.signal.activeCount = res.ActiveCount.Value
		ev.signal.activeSet = true
	}
}

// EMComponentForEventType maps an effectiveness component-assessment event
// type to its verbatim component name (health, alert, metrics), or "".
func EMComponentForEventType(eventType string) string {
	switch eventType {
	case evtEMHealthAssessed:
		return "health"
	case evtEMAlertAssessed:
		return "alert"
	case evtEMMetricsAssessed:
		return "metrics"
	}
	return ""
}

// executionKey is the composite execution identity of an execution group:
// (cluster, namespace, executionName) — the same RR/WFE names may exist on
// several fleet clusters, and events that differ in provenance can never
// be one execution's chain (D6, #4905414516).
type executionKey struct {
	clusterID     string
	namespace     string
	executionName string
}

// wire is the deterministic map/buffer key form of the composite identity.
func (k executionKey) wire() string {
	return k.clusterID + "\x00" + k.namespace + "\x00" + k.executionName
}

// matches reports whether one correlation-level RO/EM evidence event
// belongs to this execution's evidence set. A fully-unqualified evidence
// event (no recorded cluster or namespace — legacy/pre-migration payloads)
// associates with every group; a qualified event associates only with its
// exact provenance (D6, #4905414516). Review R1 (minor): the wildcard
// association was adjudicated the best of three options, and its residual
// ambiguity is mitigated, not hidden — every contribution an unqualified
// event writes taints the evidence set (buildLifecycleEvidence), and any
// multi-group row built from tainted evidence carries the explicit
// verification_provenance missing_fields marker so the unattributable
// dimensions are never published as confidently cluster-scoped.
func (k executionKey) matches(eventClusterID, eventNamespace string) bool {
	if eventClusterID != "" && eventClusterID != k.clusterID {
		return false
	}
	if eventNamespace != "" && eventNamespace != k.namespace {
		return false
	}
	return true
}

// executionGroup is the set of WFE events belonging to one WorkflowExecution
// (grouped by its composite identity), plus the group's first event
// timestamp for ordering.
type executionGroup struct {
	key          executionKey
	firstEventAt time.Time
	events       []ExecutionChainEvent
}

// groupExecutionEvents partitions WFE family events by the composite
// execution identity (cluster, namespace, executionName — D6, #4905414516:
// two fleet clusters sharing the same RR+WFE names produce two independent
// executions, never one merged and contradictory chain), preserving
// timestamp order inside each group, and returns the groups in first-event
// order. The current producer sets ExecutionName on every WFE payload —
// including workflowexecution.selection.completed
// (pkg/workflowexecution/audit/manager.go:348) — so production chains group
// every WFE event. WFE events WITHOUT an execution name are returned
// separately as identityEvents: a defensive path for corrupted or
// pre-migration payloads whose workflow identity is still real signal (#2833
// round 2 Finding 1).
func groupExecutionEvents(events []ExecutionChainEvent) ([]executionGroup, []ExecutionChainEvent) {
	var order []executionKey
	var identityEvents []ExecutionChainEvent
	groups := make(map[string]*executionGroup, 2)

	for _, event := range events {
		if event.WFE == nil {
			continue
		}
		if event.WFE.ExecutionName == "" {
			identityEvents = append(identityEvents, event)
			continue
		}
		key := executionKey{
			clusterID:     event.ClusterID,
			namespace:     event.Namespace,
			executionName: event.WFE.ExecutionName,
		}
		group, ok := groups[key.wire()]
		if !ok {
			group = &executionGroup{key: key, firstEventAt: event.Timestamp}
			groups[key.wire()] = group
			order = append(order, key)
		}
		group.events = append(group.events, event)
	}

	result := make([]executionGroup, 0, len(order))
	for _, key := range order {
		result = append(result, *groups[key.wire()])
	}
	return result, identityEvents
}

// buildMarkerOnlyRow produces the honest single row for a correlation that
// has lifecycle evidence but no WorkflowExecution events at all: identity
// dimensions are marked missing rather than fabricated (CC7.2). A
// contradictory EA transition chain fails the row closed (D1 f2/f3). When
// the qualified lifecycle evidence spans multiple cluster/namespace
// identities (I2, #4906316292), the EA-derived dimensions are withheld
// with the multi-identity reason instead of published as one identity's
// state. Single-identity marker rows inherit H1's degradation: any
// explainable EA gap collected during folding lands as an additive
// phase_gap marker on this partial row.
func buildMarkerOnlyRow(correlationID string, ctx rowBuildContext) ogenclient.ExecutionHistoryProjection {
	lifecycle, observedAt := ctx.lifecycle, ctx.observedAt
	existenceUncertain, eaContradiction, eaWithheld := ctx.existenceUncertain, ctx.eaContradiction, ctx.eaWithheld
	row := ogenclient.ExecutionHistoryProjection{
		Source:        ogenclient.ExecutionHistoryProjectionSourceAuditReconstruction,
		ObservedAt:    observedAt,
		CorrelationID: correlationID,
		MissingFields: []ogenclient.ExecutionHistoryMissingField{},
		Completeness:  ogenclient.ExecutionHistoryProjectionCompletenessPartial,
	}

	if eaContradiction != "" {
		failRowClosed(&row, eaContradiction, lifecycle, existenceUncertain)
		return row
	}

	missing := &row.MissingFields
	addMissing(missing, missingDimExecutionName, pairNoWFEStarted.qualified(existenceUncertain))
	if !eaWithheld {
		// H1 class-2 gaps name the missing intervening EA transition(s);
		// multi-identity rows withhold the EA dims entirely instead (no
		// gap-marker interplay — I2).
		applyPhaseGapMarkers(missing, lifecycle.phaseGaps)
	}
	attachLifecycleEvidence(&row, lifecycle, missing, "", eaWithholdReason(eaWithheld), existenceUncertain)
	appendAbsentByDesign(missing)
	return row
}

// rowBuildContext bundles the per-correlation row-building inputs so the
// builders stay under the argument-limit anti-pattern threshold (revive;
// Go anti-pattern checklist: 8+ parameters).
type rowBuildContext struct {
	lifecycle          *lifeEvidence
	observedAt         time.Time
	existenceUncertain bool
	eaContradiction    string
	// eaWithheld reports that the marker row's qualified lifecycle evidence
	// spans multiple cluster/namespace identities (I2, #4906316292): the
	// EA-derived dimensions are withheld with the multi-identity reason.
	eaWithheld bool
	// multiGroup reports that the chain carries more than one execution:
	// only then can an ambiguous (I1) or fully-unqualified legacy evidence
	// event be unattributable across same-name executions, so only then
	// does its taint mark the row (review R1 on D6, #4905414516).
	multiGroup bool
}

// eaWithholdReason picks the I2 multi-identity withhold reason for the
// EA-derived marker dimensions, or none.
func eaWithholdReason(eaWithheld bool) string {
	if eaWithheld {
		return reasonMultiIdentityEvidence
	}
	return ""
}

// applyPhaseGapMarkers adds one additive phase_gap marker per collected H1
// class-2 explainable-discontinuity reason (H1, #4906316300/6305). The
// markers make the row partial via the shared missing-fields completeness
// rule; the trajectory/EA-phase dimensions themselves are never
// overwritten (the row keeps its reconstructed state, with the gap named).
func applyPhaseGapMarkers(missing *[]ogenclient.ExecutionHistoryMissingField, gaps []string) {
	for _, gap := range gaps {
		addMissing(missing, missingDimPhaseGap, gap)
	}
}

// buildExecutionRow reconstructs one execution's trajectory and merges the
// shared lifecycle evidence into a projection row. identityEvents is the
// defensive correlation-level WFE identity evidence (payloads without an
// execution name — see groupExecutionEvents) shared by every row of the
// correlation.
func buildExecutionRow(correlationID string, group executionGroup, identityEvents []ExecutionChainEvent, ctx rowBuildContext) ogenclient.ExecutionHistoryProjection {
	lifecycle, observedAt := ctx.lifecycle, ctx.observedAt
	existenceUncertain, eaContradiction, multiGroup := ctx.existenceUncertain, ctx.eaContradiction, ctx.multiGroup
	row := ogenclient.ExecutionHistoryProjection{
		Source:        ogenclient.ExecutionHistoryProjectionSourceAuditReconstruction,
		ObservedAt:    observedAt,
		CorrelationID: correlationID,
		MissingFields: []ogenclient.ExecutionHistoryMissingField{},
		Completeness:  ogenclient.ExecutionHistoryProjectionCompletenessComplete,
	}
	missing := &row.MissingFields

	deriveExecutionIdentity(&row, group.events)
	applySelectionIdentity(&row, group.events)
	applySelectionIdentity(&row, identityEvents)

	// Reconstruct the phase trajectory; a contradictory (class-1) chain
	// fails the row closed before any state is published, while H1 class-2
	// explainable gaps degrade the row with additive phase_gap markers. A
	// contradictory EA transition chain in the row's evidence set fails
	// the row closed too (D1 f2/f3, #4905414509) — the
	// trajectory-contradiction detail wins when both are contradictory.
	entries, contradiction, trajectoryGaps := reconstructTrajectory(group.events)
	if contradiction == "" {
		contradiction = eaContradiction
	}
	if contradiction != "" {
		failRowClosed(&row, contradiction, lifecycle, existenceUncertain)
		return row
	}

	if len(entries) > 0 {
		row.LatestPhase = ogenclient.NewOptExecutionHistoryProjectionLatestPhase(
			ogenclient.ExecutionHistoryProjectionLatestPhase(entries[len(entries)-1].Phase))
	} else {
		// Identity-only execution (e.g. the lifecycle's sole WFE event is
		// selection.completed): with no phase-bearing event there is no
		// trajectory — mark it, never imply absence (#2833 R2 Finding 1).
		addMissing(&row.MissingFields, missingDimPhaseTraj, pairNoPhase.qualified(existenceUncertain))
	}
	row.PhaseHistory = entries

	// H1 class-2 degradation: every explainable discontinuity — in the WFE
	// trajectory or the evidence set's EA chain — lands as an additive
	// phase_gap marker; missing_fields non-empty forces partial via the
	// shared completeness rule. Never overwrite the phase_trajectory
	// dimension (the trajectory IS present, with the gap named).
	applyPhaseGapMarkers(missing, trajectoryGaps)
	applyPhaseGapMarkers(missing, lifecycle.phaseGaps)

	applyTerminalEvidence(&row, group.events, missing, existenceUncertain)
	applyProvenanceTaintMarker(missing, lifecycle, multiGroup)
	attachLifecycleEvidence(&row, lifecycle, missing, "", "", existenceUncertain)
	appendAbsentByDesign(missing)
	return row
}

// deriveExecutionIdentity derives the execution identity dimensions from
// all WFE events of the group; first recorded value wins (execution
// identity is created once and is immutable).
func deriveExecutionIdentity(row *ogenclient.ExecutionHistoryProjection, events []ExecutionChainEvent) {
	for _, event := range events {
		p := event.WFE
		if !row.ExecutionName.IsSet() && p.ExecutionName != "" {
			row.ExecutionName = ogenclient.NewOptString(p.ExecutionName)
		}
		if !row.Namespace.IsSet() && event.Namespace != "" {
			row.Namespace = ogenclient.NewOptString(event.Namespace)
		}
		if !row.ClusterID.IsSet() && event.ClusterID != "" {
			row.ClusterID = ogenclient.NewOptString(event.ClusterID)
		}
		if !row.CreatedAt.IsSet() && p.CreatedAt.IsSet() {
			row.CreatedAt = p.CreatedAt
		}
	}
}

// applyProvenanceTaintMarker publishes the explicit provenance-uncertainty
// marker for multi-execution rows whose evidence set mixed qualified
// provenance with at least one unattributable contribution (review R1 on
// D6, #4905414516 + I1, #4906316296): a fully-unqualified legacy event
// (wildcard narrow case) or an event matching more than one group in the
// chain. Only multi-group chains can be tainted (single-group gate
// unchanged — UT-001's world).
func applyProvenanceTaintMarker(missing *[]ogenclient.ExecutionHistoryMissingField, lifecycle *lifeEvidence, multiGroup bool) {
	if !multiGroup || (!lifecycle.legacyTainted && !lifecycle.ambiguousTainted) {
		return
	}
	// The row's evidence may carry another execution's same-name value. The
	// uncertainty is explicit (and the row can never be complete while it
	// stands).
	reason := reasonLegacyUnqualifiedEvidence
	if !lifecycle.legacyTainted {
		reason = reasonMultiMatchEvidence
	}
	addMissing(missing, missingDimVerificationProvenance, reason)
}

// failRowClosed publishes the explicit per-row error state for a
// contradictory (malformed) chain. Derived state (trajectory, terminal
// fields, failure) stays withheld; lifecycle evidence would be misleading
// next to an unusable execution state, so it is withheld too and every
// dimension is marked missing with the contradiction reason.
func failRowClosed(row *ogenclient.ExecutionHistoryProjection, contradiction string, lifecycle *lifeEvidence, existenceUncertain bool) {
	row.Error = ogenclient.NewOptExecutionHistoryRowError(ogenclient.ExecutionHistoryRowError{
		Code:   ogenclient.ExecutionHistoryRowErrorCodeContradictoryEvents,
		Detail: contradiction,
	})
	row.Completeness = ogenclient.ExecutionHistoryProjectionCompletenessPartial
	missing := &row.MissingFields
	addMissing(missing, missingDimPhaseTraj, contradiction)
	addMissing(missing, missingDimFailure, contradiction)
	attachLifecycleEvidence(row, lifecycle, missing, contradiction, "", existenceUncertain)
	appendAbsentByDesign(missing)
}

// applySelectionIdentity fills workflow identity and target resource from any
// WFE event that carries them (selection.completed carries workflow identity
// without execution identity; later events repeat the same immutable values).
func applySelectionIdentity(row *ogenclient.ExecutionHistoryProjection, events []ExecutionChainEvent) {
	for _, event := range events {
		p := event.WFE
		if !row.WorkflowID.IsSet() && p.WorkflowID != "" {
			row.WorkflowID = ogenclient.NewOptString(p.WorkflowID)
		}
		if !row.WorkflowVersion.IsSet() && p.WorkflowVersion != "" {
			row.WorkflowVersion = ogenclient.NewOptString(p.WorkflowVersion)
		}
		if !row.WorkflowName.IsSet() && p.WorkflowName.IsSet() {
			row.WorkflowName = p.WorkflowName
		}
		if !row.TargetResource.IsSet() && p.TargetResource != "" {
			row.TargetResource = ogenclient.NewOptString(p.TargetResource)
		}
	}
}

// trajectoryFold is the mutable replay state of reconstructTrajectory
// (extracted to keep the replayer under the cognitive-complexity budget).
type trajectoryFold struct {
	entries  []ogenclient.ExecutionHistoryPhaseEntry
	gaps     []string
	latest   string
	terminal bool
}

// foldTransition folds one phase.transitioned event: the H1 three-way
// continuity classification, then the entry append, the latest-phase
// update and the D2 terminal mark. Returns a non-empty contradiction for
// class-1 failures.
func (f *trajectoryFold) foldTransition(p *ogenclient.WorkflowExecutionAuditPayload, at time.Time) string {
	if f.terminal {
		return "phase transition recorded after a terminal workflow event"
	}
	contradiction, gap := checkTransitionContinuity(p, f.latest)
	if contradiction != "" {
		return contradiction
	}
	if gap != "" {
		f.gaps = append(f.gaps, gap)
	}
	f.entries = append(f.entries, buildPhaseTrajectoryEntry(p, at))
	f.latest = string(p.Phase)
	// D2 (#4905414523): Cancelled is a terminal state. Applying a
	// Cancelled transition marks the trajectory terminal, so a later
	// workflow.started fails the row closed instead of flipping the
	// phase back to Running (a fabricated resurrection).
	if p.Phase == ogenclient.WorkflowExecutionAuditPayloadPhaseCancelled {
		f.terminal = true
	}
	return ""
}

// foldTerminalEvent folds one terminal workflow.completed/failed event.
// Returns a non-empty contradiction when a terminal was already recorded.
func (f *trajectoryFold) foldTerminalEvent(p *ogenclient.WorkflowExecutionAuditPayload, at time.Time) string {
	if f.terminal {
		return "more than one terminal workflow event recorded"
	}
	f.entries = append(f.entries, ogenclient.ExecutionHistoryPhaseEntry{
		Phase:     ogenclient.ExecutionHistoryPhaseEntryPhase(p.Phase),
		Timestamp: at,
	})
	f.latest = string(p.Phase)
	f.terminal = true
	return ""
}

// reconstructTrajectory replays the execution's WFE phase-bearing events in
// order and returns the trajectory entries. Class-1 contradictions (second
// terminal event, any event after a terminal, impossible previous_phase
// mismatch — H1) return a non-empty contradiction description; class-2
// explainable mismatches (H1, #4906316305: a legal-but-absent intervening
// transition, e.g. the production start-then-cancel shape where started
// records Pending and the cancel commit claims previous=Running) are
// returned as gap reasons instead — the event folds and the row degrades
// to partial with an explicit phase_gap marker.
func reconstructTrajectory(events []ExecutionChainEvent) ([]ogenclient.ExecutionHistoryPhaseEntry, string, []string) {
	fold := trajectoryFold{entries: make([]ogenclient.ExecutionHistoryPhaseEntry, 0, 4)}

	for _, event := range events {
		p := event.WFE

		switch event.EventType {
		case evtWFExecutionStarted, evtWFStarted:
			if fold.terminal {
				return fold.entries, "workflow started event recorded after a terminal workflow event", fold.gaps
			}
			fold.entries = append(fold.entries, ogenclient.ExecutionHistoryPhaseEntry{
				Phase:     ogenclient.ExecutionHistoryPhaseEntryPhase(p.Phase),
				Timestamp: event.Timestamp,
			})
			fold.latest = string(p.Phase)

		case evtWFPhaseTransitioned:
			if contradiction := fold.foldTransition(p, event.Timestamp); contradiction != "" {
				return fold.entries, contradiction, fold.gaps
			}

		case evtWFCompleted, evtWFFailed:
			if contradiction := fold.foldTerminalEvent(p, event.Timestamp); contradiction != "" {
				return fold.entries, contradiction, fold.gaps
			}
		}
	}

	return fold.entries, "", fold.gaps
}

// buildPhaseTrajectoryEntry builds one trajectory entry from a
// phase.transitioned payload; previous_phase is carried verbatim when the
// event recorded one.
func buildPhaseTrajectoryEntry(p *ogenclient.WorkflowExecutionAuditPayload, at time.Time) ogenclient.ExecutionHistoryPhaseEntry {
	entry := ogenclient.ExecutionHistoryPhaseEntry{
		Phase:     ogenclient.ExecutionHistoryPhaseEntryPhase(p.Phase),
		Timestamp: at,
	}
	if p.PreviousPhase.IsSet() {
		entry.PreviousPhase = ogenclient.NewOptExecutionHistoryPhaseEntryPreviousPhase(
			ogenclient.ExecutionHistoryPhaseEntryPreviousPhase(p.PreviousPhase.Value))
	}
	return entry
}

// checkTransitionContinuity classifies a phase.transitioned event's recorded
// previous_phase against the known latest phase (H1, #4906316305): an exact
// match is never graph-validated (the CRD graph only arbitrates MISMATCHES
// — an exact-match pair was recorded by a real producer commit and the
// aborted Cancelling→Running control pins that discipline); a mismatch is
// either impossible (contradiction — no legal path from the recorded phase
// to the claimed previous, or a fabricated claimed edge) or an explainable
// discontinuity (gap reason — a legal intervening transition absent from
// the audit trail, e.g. production start-then-cancel: started records
// Pending, the cancel commit claims previous=Running with no bridging
// audit because the Running transition is a K8s-event breadcrumb only).
func checkTransitionContinuity(p *ogenclient.WorkflowExecutionAuditPayload, latest string) (contradiction, gap string) {
	if !p.PreviousPhase.IsSet() || latest == "" {
		return "", ""
	}
	if string(p.PreviousPhase.Value) == latest {
		return "", ""
	}
	return classifyWFEPreviousMismatch(latest, string(p.PreviousPhase.Value), string(p.Phase))
}

// applyTerminalEvidence copies the recorded terminal timing and failure
// classification from the terminal event. Absent terminal evidence is NOT a
// failure: an in-flight execution simply has no completed_at/duration yet.
func applyTerminalEvidence(row *ogenclient.ExecutionHistoryProjection, events []ExecutionChainEvent, missing *[]ogenclient.ExecutionHistoryMissingField, existenceUncertain bool) {
	terminalSeen := false
	for _, event := range events {
		p := event.WFE
		switch event.EventType {
		case evtWFExecutionStarted, evtWFStarted:
			foldStartTime(row, p)
		case evtWFPhaseTransitioned:
			// D3 (#4905414529): the transition-into-Cancelled payload is
			// terminal timing evidence — fold its recorded started_at/
			// completed_at, but never invent a duration or a failure
			// classification (only workflow.failed records a failure).
			if p.Phase == ogenclient.WorkflowExecutionAuditPayloadPhaseCancelled {
				foldCancelledTransitionTiming(row, p)
				terminalSeen = true
			}
		case evtWFCompleted, evtWFFailed:
			terminalSeen = foldTerminalEvidence(row, event, p) || terminalSeen
		}
	}

	if terminalSeen && !row.StartedAt.IsSet() {
		addMissing(missing, "started_at", pairNoStartTime.qualified(existenceUncertain))
	}
}

// foldStartTime carries the recorded execution start time (first wins).
func foldStartTime(row *ogenclient.ExecutionHistoryProjection, p *ogenclient.WorkflowExecutionAuditPayload) {
	if !row.StartedAt.IsSet() && p.StartedAt.IsSet() {
		row.StartedAt = p.StartedAt
	}
}

// foldCancelledTransitionTiming folds ONLY the recorded start/completion
// times from a transition-into-Cancelled payload (first wins). No duration
// and no failure classification is derived or invented — cancellation is
// not a failure and no recorded duration accompanies it (D3, #4905414529).
func foldCancelledTransitionTiming(row *ogenclient.ExecutionHistoryProjection, p *ogenclient.WorkflowExecutionAuditPayload) {
	if !row.StartedAt.IsSet() && p.StartedAt.IsSet() {
		row.StartedAt = p.StartedAt
	}
	if !row.CompletedAt.IsSet() && p.CompletedAt.IsSet() {
		row.CompletedAt = p.CompletedAt
	}
}

// foldTerminalEvidence carries the recorded terminal timing and, for
// workflow.failed, the verbatim failure classification. Returns true when a
// terminal event was observed. Real-producer gap fixed (#2833 Milestone D
// finding): the terminal payloads (workflow.completed/failed) are the ONLY
// WFE events carrying started_at — buildWorkflowExecutionAuditPayloadChecked
// folds Status.StartTime (manager.go:663-664) while the execution.started
// builder leaves StartedAt unset (manager.go:483-518) — so started_at is
// folded from terminal evidence in addition to the started events.
func foldTerminalEvidence(row *ogenclient.ExecutionHistoryProjection, event ExecutionChainEvent, p *ogenclient.WorkflowExecutionAuditPayload) bool {
	if !row.StartedAt.IsSet() && p.StartedAt.IsSet() {
		row.StartedAt = p.StartedAt
	}
	if !row.CompletedAt.IsSet() && p.CompletedAt.IsSet() {
		row.CompletedAt = p.CompletedAt
	}
	if !row.Duration.IsSet() && p.Duration.IsSet() {
		row.Duration = p.Duration
	}
	if event.EventType == evtWFFailed && !row.Failure.IsSet() {
		row.Failure = ogenclient.NewOptExecutionHistoryFailure(buildFailure(p))
	}
	return true
}

// buildFailure carries the recorded failure classification verbatim (AU-3).
// was_execution_failure=false is a recorded classification (pre-execution
// failure), carried as-is, not an unknown.
func buildFailure(p *ogenclient.WorkflowExecutionAuditPayload) ogenclient.ExecutionHistoryFailure {
	failure := ogenclient.ExecutionHistoryFailure{}
	if p.FailureReason.IsSet() {
		failure.Reason = ogenclient.NewOptExecutionHistoryFailureReason(
			ogenclient.ExecutionHistoryFailureReason(p.FailureReason.Value))
	}
	failure.FailedTaskName = p.FailedTaskName
	failure.FailedStepName = p.FailedStepName
	if p.WasExecutionFailure.IsSet() {
		failure.WasExecutionFailure = p.WasExecutionFailure
	}
	failure.FailureMessage = p.FailureMessage
	return failure
}

// attachLifecycleEvidence merges the correlation-level verification evidence
// into the row, turning each absent dimension into an explicit missing_fields
// marker. When withholdReason is non-empty (contradictory row), the evidence
// is withheld and every dimension is marked with that reason. When
// eaWithholdReason is non-empty (I2 multi-identity marker row), only the
// EA-derived dimensions are withheld with that reason — the RO application
// evidence still attaches.
func attachLifecycleEvidence(row *ogenclient.ExecutionHistoryProjection, ev *lifeEvidence, missing *[]ogenclient.ExecutionHistoryMissingField, withholdReason, eaWithholdReason string, existenceUncertain bool) {
	verification := ogenclient.ExecutionHistoryVerification{}
	anySet := false
	eaReason := withholdReason
	if eaReason == "" {
		eaReason = eaWithholdReason
	}

	anySet = attachEAEvidence(&verification, ev, missing, eaReason, existenceUncertain) || anySet
	anySet = attachComponentEvidence(&verification, ev, missing, eaReason, existenceUncertain) || anySet
	anySet = attachHashEvidence(&verification, ev, missing, eaReason, existenceUncertain) || anySet
	anySet = attachRREvidence(&verification, ev, missing, withholdReason, existenceUncertain) || anySet
	anySet = attachSignalEvidence(&verification, ev, missing, eaReason, existenceUncertain) || anySet

	if anySet {
		row.Verification = ogenclient.NewOptExecutionHistoryVerification(verification)
	}

	// Any genuinely-missing recordable dimension makes the row partial.
	if len(*missing) > 0 {
		row.Completeness = ogenclient.ExecutionHistoryProjectionCompletenessPartial
	}
}

// attachOrMark is the shared derive-or-mark helper for lifecycle dimensions:
// attach() runs when the dimension was recorded; otherwise the row records
// an explicit missing_fields marker from the reason pair — the certain claim
// normally, the window/page-uncertain variant when chain events may exist
// unread (withholdReason overrides both for contradictory rows).
func attachOrMark(recorded bool, withholdReason string, attach func(), missing *[]ogenclient.ExecutionHistoryMissingField, dimension string, pair reasonPair, existenceUncertain bool) bool {
	if withholdReason != "" {
		addMissing(missing, dimension, withholdReason)
		return false
	}
	if recorded {
		attach()
		return true
	}
	addMissing(missing, dimension, pair.qualified(existenceUncertain))
	return false
}

// attachEAEvidence derives the EffectivenessAssessment lifecycle dimensions.
func attachEAEvidence(v *ogenclient.ExecutionHistoryVerification, ev *lifeEvidence, missing *[]ogenclient.ExecutionHistoryMissingField, withholdReason string, existenceUncertain bool) bool {
	anySet := attachOrMark(ev.ea.phase != "", withholdReason, func() {
		v.EaPhase = ogenclient.NewOptExecutionHistoryVerificationEaPhase(
			ogenclient.ExecutionHistoryVerificationEaPhase(ev.ea.phase))
	}, missing, missingDimEAPhase, pairNoEMEvent, existenceUncertain)

	anySet = attachOrMark(ev.ea.completionRsn != "", withholdReason, func() {
		v.AssessmentReason = ogenclient.NewOptString(ev.ea.completionRsn)
	}, missing, missingDimAssessment, pairNoEMEvent, existenceUncertain) || anySet

	anySet = attachOrMark(ev.ea.completionSet, withholdReason, func() {
		v.AssessmentCompletedAt = ogenclient.NewOptDateTime(ev.ea.completionAt)
	}, missing, missingDimAssessmentAt, pairNoEMEvent, existenceUncertain) || anySet

	anySet = attachOrMark(ev.ea.validitySet, withholdReason, func() {
		v.ValidityDeadline = ogenclient.NewOptDateTime(ev.ea.validityUntil)
	}, missing, missingDimDeadline, pairNoEMEvent, existenceUncertain) || anySet

	return anySet
}

// attachComponentEvidence derives the recorded per-component assessments in
// the verbatim component order (health, alert, metrics).
func attachComponentEvidence(v *ogenclient.ExecutionHistoryVerification, ev *lifeEvidence, missing *[]ogenclient.ExecutionHistoryMissingField, withholdReason string, existenceUncertain bool) bool {
	return attachOrMark(len(ev.components) > 0, withholdReason, func() {
		components := make([]ogenclient.ExecutionHistoryComponentAssessment, 0, 3)
		for _, component := range []string{"health", "alert", "metrics"} {
			if ca, ok := ev.components[component]; ok {
				components = append(components, ca)
			}
		}
		v.ComponentAssessments = components
	}, missing, missingDimComponents, pairNoEMEvent, existenceUncertain)
}

// attachHashEvidence derives the recorded hash-computation evidence.
func attachHashEvidence(v *ogenclient.ExecutionHistoryVerification, ev *lifeEvidence, missing *[]ogenclient.ExecutionHistoryMissingField, withholdReason string, existenceUncertain bool) bool {
	recorded := ev.hash.pre != "" || ev.hash.post != "" || ev.hash.matchSet
	return attachOrMark(recorded, withholdReason, func() {
		hash := ogenclient.ExecutionHistoryHashComparison{}
		if ev.hash.pre != "" {
			hash.PreRemediationSpecHash = ogenclient.NewOptString(ev.hash.pre)
		}
		if ev.hash.post != "" {
			hash.PostRemediationSpecHash = ogenclient.NewOptString(ev.hash.post)
		}
		if ev.hash.matchSet {
			hash.HashMatch = ogenclient.NewOptBool(ev.hash.match)
		}
		v.Hash = ogenclient.NewOptExecutionHistoryHashComparison(hash)
	}, missing, missingDimHash, pairNoEMEvent, existenceUncertain)
}

// attachRREvidence derives the RemediationOrchestrator application-state
// evidence (overall phase + CRD outcome) with distinct, TRUE marker reasons:
// when lifecycle events exist but none carries crd_outcome (the real RO
// producer's failure/verification paths), the marker says the FIELD was not
// carried — never that events are missing when they are not (AU-3, #2833
// round 1 Major 4). When the chain's events may exist unread, no-event
// claims weaken to no-decodable-read claims (#2833 round 2 Finding 2).
func attachRREvidence(v *ogenclient.ExecutionHistoryVerification, ev *lifeEvidence, missing *[]ogenclient.ExecutionHistoryMissingField, withholdReason string, existenceUncertain bool) bool {
	if withholdReason != "" {
		addMissing(missing, missingDimRRApplication, withholdReason)
		return false
	}

	recorded := ev.rr.overallPhase != "" || ev.rr.crdOutcome != ""
	if recorded {
		rrApp := ogenclient.ExecutionHistoryRRApplication{}
		if ev.rr.overallPhase != "" {
			rrApp.OverallPhase = ogenclient.NewOptString(ev.rr.overallPhase)
		}
		if ev.rr.crdOutcome != "" {
			rrApp.CrdOutcome = ogenclient.NewOptString(ev.rr.crdOutcome)
		}
		v.RrApplication = ogenclient.NewOptExecutionHistoryRRApplication(rrApp)
	}

	switch {
	case !ev.rr.lifecycleSeen:
		addMissing(missing, missingDimRRApplication,
			reasonPair{certain: reasonNoLifecycle, uncertain: reasonNoLifecycleUncertain}.qualified(existenceUncertain))
	case ev.rr.crdOutcome == "":
		if existenceUncertain {
			addMissing(missing, missingDimCrdOutcome,
				"no decodable lifecycle event read for this window/page that carries crd_outcome")
		} else {
			addMissing(missing, missingDimCrdOutcome, reasonNoCrdOutcome)
		}
	}
	if ev.rr.lifecycleSeen && ev.rr.overallPhase == "" {
		addMissing(missing, missingDimOverallPhase,
			reasonPair{certain: reasonNoROTransition, uncertain: "no decodable orchestrator lifecycle transition event read for this window/page"}.qualified(existenceUncertain))
	}

	return recorded
}

// attachSignalEvidence derives the recorded signal-state evidence.
func attachSignalEvidence(v *ogenclient.ExecutionHistoryVerification, ev *lifeEvidence, missing *[]ogenclient.ExecutionHistoryMissingField, withholdReason string, existenceUncertain bool) bool {
	recorded := ev.signal.name != "" || ev.signal.alertResSet || ev.signal.activeSet
	return attachOrMark(recorded, withholdReason, func() {
		signal := ogenclient.ExecutionHistorySignal{}
		if ev.signal.name != "" {
			signal.Name = ogenclient.NewOptString(ev.signal.name)
		}
		if ev.signal.alertResSet {
			signal.AlertResolved = ogenclient.NewOptBool(ev.signal.alertResolv)
		}
		if ev.signal.activeSet {
			signal.ActiveCount = ogenclient.NewOptInt32(ev.signal.activeCount)
		}
		v.Signal = ogenclient.NewOptExecutionHistorySignal(signal)
	}, missing, missingDimSignal, pairNoEMEvent, existenceUncertain)
}

// appendAbsentByDesign adds the always-absent dimensions with their honest
// reasons. They never degrade completeness and are never fabricated.
func appendAbsentByDesign(missing *[]ogenclient.ExecutionHistoryMissingField) {
	addMissing(missing, missingDimCurrentSpecHash, reasonRequiresLive)
	addMissing(missing, missingDimSignalTarget, reasonNoEventCarriesIt)
}

func addMissing(missing *[]ogenclient.ExecutionHistoryMissingField, dimension, reason string) {
	*missing = append(*missing, ogenclient.ExecutionHistoryMissingField{
		Dimension: dimension,
		Reason:    reason,
	})
}
