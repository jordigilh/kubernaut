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

	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	"github.com/jordigilh/kubernaut/pkg/datastorage/effectiveness"
	eaphase "github.com/jordigilh/kubernaut/pkg/effectivenessmonitor/phase"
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

	// maxWFExecutionNameLength is the K8s object-name bound on the
	// WorkflowExecution CRD's metadata.name — the only value the real
	// producer records as execution_name (round 5, #4916597824). It bounds
	// the identity the projection accepts so the minted continuation cursor
	// can never exceed the Console's accepted cursor bound.
	maxWFExecutionNameLength = 253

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
	// missingDimWorkflowActionType is the action_type absence marker (C7
	// round 2, #4913101277): recorded values carry verbatim; absence is
	// marked for direct DS clients exactly as the Console mapping does.
	missingDimWorkflowActionType = "workflow.action_type"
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

	// missingDimEffectiveness (#2842): the row-qualified effectiveness
	// score. The marker fires when no EM evidence exists (certain/uncertain
	// reason pair) or when the recorded evidence is unattributable
	// (withheld wording, never an absence claim — AU-3).
	missingDimEffectiveness          = "effectiveness"
	reasonNoEffectiveness            = "no effectiveness audit event recorded"
	reasonNoEffectivenessUncertain   = "no decodable effectiveness audit event read for this window/page"
	reasonScoreWithheldLegacy        = "the effectiveness score is withheld: part of the component evidence derives from a legacy event without recorded cluster/namespace provenance — another cluster's same-name execution cannot be excluded"
	reasonScoreWithheldAmbiguous     = "the effectiveness score is withheld: part of the component evidence derives from an event whose recorded provenance matches more than one execution in this chain — another execution's evidence cannot be excluded"

	reasonNoWFEStarted          = "no workflowexecution.execution.started event recorded"
	reasonNoWFEStartedUncertain = "no decodable workflowexecution.execution.started event read for this window/page"
	reasonNoEMEvent             = "no effectiveness audit event recorded"
	reasonNoEMEventUncertain    = "no decodable effectiveness audit event read for this window/page"
	// M17 (#4911065744-adjacent, C7 review minor on execution_projection.go
	// :1923): when the evidence set DID fold effectiveness events but none
	// carried a given dimension, the marker must name the missing FIELD —
	// "no effectiveness audit event recorded" next to a row that carries an
	// EM health assessment contradicts the row's own evidence.
	reasonEMSeenNoPhase          = "effectiveness audit events were recorded but none carries an EA phase transition"
	reasonEMSeenNoPhaseUncertain = "no decodable effectiveness audit event read for this window/page carries an EA phase transition"
	reasonNoLifecycle            = "no orchestrator lifecycle event recorded"
	reasonNoLifecycleUncertain   = "no decodable orchestrator lifecycle event read for this window/page"
	reasonNoPhase                = "no phase-bearing workflowexecution event recorded"
	reasonNoPhaseUncertain       = "no decodable phase-bearing workflowexecution event read for this window/page"
	reasonNoStartTime            = "no WFE event recorded the execution start time"
	reasonNoStartTimeUncertain   = "no decodable WFE event read that recorded the execution start time"
	reasonNoCreatedAt            = "no workflowexecution event recorded the CR creation timestamp"
	reasonNoCreatedAtUncertain   = "no decodable workflowexecution event read that recorded the CR creation timestamp"
)

// missingDimCreatedAt is the created_at absence marker (C7 minor on
// oas_schemas_gen.go:27495 / #2833): the mapper left the field unset with no
// missing_fields entry, so the Console received neither a timestamp nor an
// explanation.
const missingDimCreatedAt = "created_at"

// Provenance-uncertainty marker for legacy unqualified evidence on
// multi-cluster chains (review R1 on D6, #4905414516): a fully-unqualified
// legacy event (no recorded cluster or namespace) associated with every
// execution group, so a dimension it wrote may derive from another
// cluster's same-name execution — the row says so instead of publishing
// the value as confidently scoped.
const (
	missingDimVerificationProvenance = "verification_provenance"
	reasonLegacyUnqualifiedEvidence  = "part of the verification evidence derives from a legacy event without recorded cluster/namespace provenance — another cluster's same-name execution cannot be excluded"
)

// Association-count taint (I1, #4906316296): in a multi-group chain an
// event whose recorded provenance matches MORE THAN ONE execution group is
// ambiguous even when it is partially qualified (e.g. namespace-only on a
// shared-namespace fleet chain) — its dimensions may derive from either
// execution. The fully-unqualified legacy wildcard above is the narrow
// case of this rule.
const reasonMultiMatchEvidence = "part of the verification evidence derives from an event whose recorded cluster/namespace provenance matches more than one execution in this chain — another execution's same-name evidence cannot be excluded"

// EA-phase withheld-by-ambiguity marker (K3b, #4907241828): when the only
// effectiveness phase transition read for an execution was skipped because
// its provenance is ambiguous, the ea_phase dimension is WITHHELD, not
// absent — the event was read; its state is unattributable, and the marker
// says so instead of asserting no event was recorded (AU-3 honesty).
const reasonEAPhaseWithheldAmbiguous = "the effectiveness phase transition read for this execution is provenance-ambiguous (its recorded cluster/namespace provenance matches more than one execution in this chain) — its EA state is withheld rather than published"

// reasonEACompletionWithheld names a WITHHELD recorded completion time on
// an ambiguous EA transition (C7 round 2, #4913101293) — the dimension was
// read but cannot be attributed, never that no event carried it.
const reasonEACompletionWithheld = "the EA transition read for this execution is provenance-ambiguous — its recorded completion time is withheld rather than published"

// reasonEACompletionPhaseGap (C7 round 4, #4915496481): completion evidence
// with no terminal phase-transition evidence — the recorded EA phase may be
// stale because the EM producer's transition-audit failure is log-only
// (events.go:82-85) while the completion audit still lands.
const reasonEACompletionPhaseGap = "an assessment completion is recorded but no terminal EA phase transition evidence was read — the recorded EA phase may be stale"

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
// and EA pkg/effectivenessmonitor/phase/types.go. C4 (K1, #4906841706/
// #4906841720 + K1b #4907241824): validation runs against the ACCEPTED
// edge sets — the CRD graphs UNION the edges the controllers commit
// outside the graph gates — and every recorded pair with a SET
// previous_phase is validated, exact matches and first-visible events
// included (a hidden predecessor cannot make an uncommittable pair legal).
// A pair no controller path can commit (WFE Cancelling→Running) is a
// contradiction even when previous_phase matches the known latest phase; a
// pair with previous_phase UNSET is the builder-design start shape and is
// never edge-validated (both producers omit empty previous_phase — WFE
// manager.go:234-237, EM manager.go:728-732).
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

	// K1 union sets (#4906841706): the accepted edge sets are the CRD graphs
	// UNION the edges the controllers actually commit through paths that
	// bypass the CRD transition gates. Both lanes exclude ""-predecessor
	// pairs (previous unset by builder design — the start-event control).
	//
	// WFE additions — exactly the two single-commit cancellation edges
	// (internal/controller/workflowexecution/cancellation.go:56-57 →
	// :308-311 → :425-457): the in-memory Cancelling→Cancelled collapse
	// lands as ONE status write auditing previous = before.Phase, so a
	// Pending or Running predecessor reaches Cancelled with no intervening
	// Cancelling event in the trail. Cancelling→Running is NOT accepted:
	// ValidTransitions[Cancelling] = {Cancelled} only and no producer path
	// re-enters Running (the A4 terminal guard keeps terminal phases).
	wfeAcceptedEdges = unionEdges(wfePhaseGraph, [][2]string{
		{"Pending", "Cancelled"},
		{"Running", "Cancelled"},
	})
	// EA additions — exactly the three ungated handleExpired completion
	// edges (internal/controller/effectivenessmonitor/
	// reconcile_validity_phase.go:97-113 → completion.go:41-62: validity
	// expiry completes from any pre-terminal durable phase). Cancelling is
	// NOT added: reconcileParentCancellation (reconciler.go:219-223) owns a
	// controller-committed Cancelling EA before reconcileActive can run, so
	// no controller path commits Cancelling→Completed. WFP→Assessing is NOT
	// added either: handleAssessingTransition's outer guard accepts WFP but
	// CanTransition (reconcile_validity_phase.go:182) rejects it.
	eaAcceptedEdges = unionEdges(eaPhaseGraph, [][2]string{
		{"Pending", "Completed"},
		{"WaitingForPropagation", "Completed"},
		{"Stabilizing", "Completed"},
	})

	// Package-level reachability memos: BFS transitive closures over the
	// two ACCEPTED graphs (≤9 nodes each), computed once. A memo is a fine
	// optimization per the approved plan.
	wfePhaseReach = newPhaseGraphReachability(wfeAcceptedEdges)
	eaPhaseReach  = newPhaseGraphReachability(eaAcceptedEdges)
)

// unionEdges returns the base graph plus the explicitly listed
// controller-committed additions (K1 union sets, #4906841706). Additions
// must be edges the base graph LACKS — a duplicate would silently append
// twice; the UT-DS-2833-034 pair tables pin every member edge exactly
// once, so a duplicated addition changes no behavior but should be caught
// in review.
func unionEdges(base map[string][]string, additions [][2]string) map[string][]string {
	merged := make(map[string][]string, len(base))
	for from, targets := range base {
		merged[from] = append([]string(nil), targets...)
	}
	for _, edge := range additions {
		merged[edge[0]] = append(merged[edge[0]], edge[1])
	}
	return merged
}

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

// ============================================================
// K2: tied-timestamp transition ordering by chain linkage
// ============================================================

// chainLinkNode is one tied-window member's linkage identity (K2,
// #4906841708): the recorded (previous_phase, phase) pair plus the event's
// position in the current (retrieval) order.
type chainLinkNode struct {
	previous string
	phase    string
	idx      int
}

// orderTiedWindow returns the unique chain order of one tied window, or nil
// when the window does not link into ONE unique chain (K2, #4906841708 +
// K2a #4907241813). The window is reorderable only when its members link
// into one unique chain: exactly one head — the member whose previous_phase
// is UNSET (the cancel-before-phase start shape; the producer omits empty
// previous_phase) or names no other member's phase — every other member's
// previous_phase is exactly one member's phase, every phase value is
// distinct, and the walk covers every member exactly once. Multiple
// unset-predecessor members (or an unset member alongside another unlinked
// member) mean no unique order → nil → the caller keeps the event_id order,
// where the existing fail-closed discipline handles genuinely contradictory
// ties. A single-event window is trivially unique and never reaches this
// function (pass-through, rev-3 MINOR 2).
func orderTiedWindow(nodes []chainLinkNode) []int {
	if len(nodes) < 2 {
		return nil
	}
	idxPhase, phaseIdx, prevIdx, ok := buildLinkIndex(nodes)
	if !ok {
		return nil
	}
	head, ok := findChainHead(nodes, phaseIdx)
	if !ok {
		return nil
	}
	return walkChain(nodes, head, idxPhase, prevIdx)
}

// buildLinkIndex indexes each member's (previous, phase) pair. It fails
// (ok=false) on any member without a recorded phase or any duplicate
// previous/phase value among linked members — both break whole-window
// uniqueness. An UNSET previous is allowed: it is never indexed ("" is no
// member's phase), so findChainHead treats that member as a head candidate
// — a single chain start (K2a, #4907241813); a second unset or unlinked
// member surfaces as a second head and rejects the window.
func buildLinkIndex(nodes []chainLinkNode) (idxPhase map[int]string, phaseIdx, prevIdx map[string]int, ok bool) {
	idxPhase = make(map[int]string, len(nodes))
	phaseIdx = make(map[string]int, len(nodes))
	prevIdx = make(map[string]int, len(nodes))
	for _, n := range nodes {
		if n.phase == "" {
			return nil, nil, nil, false
		}
		if _, dup := phaseIdx[n.phase]; dup {
			return nil, nil, nil, false
		}
		idxPhase[n.idx] = n.phase
		phaseIdx[n.phase] = n.idx
		if n.previous == "" {
			continue
		}
		if _, dup := prevIdx[n.previous]; dup {
			return nil, nil, nil, false
		}
		prevIdx[n.previous] = n.idx
	}
	return idxPhase, phaseIdx, prevIdx, true
}

// findChainHead returns the unique member whose previous_phase is unset or
// is no other member's phase — the committed-first event of the chain (a
// single chain start is a valid head, K2a #4907241813). Zero or multiple
// heads mean no unique order exists.
func findChainHead(nodes []chainLinkNode, phaseIdx map[string]int) (int, bool) {
	head := -1
	for _, n := range nodes {
		if _, linked := phaseIdx[n.previous]; linked {
			continue
		}
		if head != -1 {
			return -1, false
		}
		head = n.idx
	}
	if head == -1 {
		return -1, false
	}
	return head, true
}

// walkChain follows the linkage from the head (each member's previous_phase
// names its predecessor's phase) and returns the full order, or nil when
// the walk revisits a member or fails to cover the whole window.
func walkChain(nodes []chainLinkNode, head int, idxPhase map[int]string, prevIdx map[string]int) []int {
	order := make([]int, 0, len(nodes))
	seen := make(map[int]bool, len(nodes))
	cur := head
	for cur != -1 {
		if seen[cur] {
			return nil
		}
		seen[cur] = true
		order = append(order, cur)
		next, ok := prevIdx[idxPhase[cur]]
		if !ok {
			cur = -1
		} else {
			cur = next
		}
	}
	if len(order) != len(nodes) {
		return nil
	}
	return order
}

// forEachTiedWindow walks the maximal runs of equal timestamps in a
// timestamp-sorted slice and invokes fn with the window's [start, end)
// index range. Tied events are contiguous after the stable sort.
func forEachTiedWindow(n int, tsAt func(i int) time.Time, fn func(start, end int)) {
	i := 0
	for i < n {
		j := i + 1
		for j < n && tsAt(j).Equal(tsAt(i)) {
			j++
		}
		if j-i > 1 {
			fn(i, j)
		}
		i = j
	}
}

// orderTiedWFETransitions reorders same-timestamp tied windows of one
// execution group's events by chain linkage (K2, #4906841708 + K2a
// #4907241813): the A3 flush can emit Running→Cancelling immediately
// before committing and emitting Cancelling→Cancelled in the same second —
// or, for a WFE cancelled before any durable phase, the Cancelling event
// with UNSET previous_phase immediately before the Cancelling→Cancelled
// acknowledgement — and the retrieval tie-break (event_id, DESC — uuid v4
// random) can invert the committed order, making the older Cancelling
// event read as post-terminal (a false fail-closed). The window is
// reordered ONLY when every member is a phase.transitioned event that
// links into one unique chain (orderTiedWindow — a single unset-predecessor
// member is a valid head); any unlinked member (a started event, a second
// chain start) keeps the retrieval order. C7 round 4 (#4915496459): a
// transition-free window of exactly one start event and one terminal event
// is reordered by PHASE-PATH evidence — a same-second start+failure burst
// has no previous_phase pair to link, but the start event's phase snapshot
// must precede the terminal event's phase in the accepted graph; UUID order
// alone never decides it. WFE group events are never
// provenance-ambiguous (identity by construction), so no ambiguity gate is
// needed on this lane. Mutates the slice in place and returns it.
func orderTiedWFETransitions(events []ExecutionChainEvent) []ExecutionChainEvent {
	forEachTiedWindow(len(events), func(i int) time.Time { return events[i].Timestamp },
		func(start, end int) {
			if !windowHasTransition(events, start, end) {
				reorderTiedStartTerminalPair(events, start, end)
				return
			}
			reorderTiedTransitionWindow(events, start, end)
		})
	return events
}

// windowHasTransition reports whether a tied window holds any
// phase.transitioned member (the chain-linkage lane).
func windowHasTransition(events []ExecutionChainEvent, start, end int) bool {
	for k := start; k < end; k++ {
		if events[k].EventType == evtWFPhaseTransitioned && events[k].WFE != nil {
			return true
		}
	}
	return false
}

// reorderTiedTransitionWindow applies the K2 chain-linkage reorder to a
// transition-bearing tied window; any unlinked member keeps the retrieval
// order.
func reorderTiedTransitionWindow(events []ExecutionChainEvent, start, end int) {
	nodes := make([]chainLinkNode, 0, end-start)
	for k := start; k < end; k++ {
		p := events[k].WFE
		if events[k].EventType != evtWFPhaseTransitioned || p == nil {
			return
		}
		previous := ""
		if p.PreviousPhase.IsSet() {
			previous = string(p.PreviousPhase.Value)
		}
		nodes = append(nodes, chainLinkNode{previous: previous, phase: string(p.Phase), idx: k})
	}
	order := orderTiedWindow(nodes)
	if order == nil {
		return
	}
	window := make([]ExecutionChainEvent, 0, end-start)
	for _, idx := range order {
		window = append(window, events[idx])
	}
	copy(events[start:end], window)
}

// reorderTiedStartTerminalPair restores the committed order of a
// transition-free tied window, C7 round 4 (#4915496459) and round 5
// (#4916197929). Two shapes carry phase-path evidence — the ONLY ordering
// evidence a transition-free window holds (the random event_id tie-break
// never decides it):
//
//   - start+terminal (2 members): a WFE that starts and fails in the same
//     stored second carries no phase.transitioned pair to chain-link, and
//     the tie-break can put the failure first — replay would then reject
//     the start as post-terminal and fail the whole trajectory closed.
//     The reorder applies when the start event's recorded phase snapshot
//     REACHES the terminal event's phase through the accepted WFE graph.
//
//   - selection+start+terminal (3 members): the same burst can also carry
//     the selection.completed emitted at CR creation. selection→start→
//     terminal is the only legal chain per the CRD graph, so the window is
//     reordered when the three recorded phase snapshots chain in that
//     order: selection→start with equal-or-reachable phases (selection
//     records the CR's Pending at creation; start may record Pending or a
//     later phase — the accepted graph has no Pending→Pending edge, so
//     equality is the chain relation there) and start→terminal reachable.
//
// Any other shape (a second chain start, an unknown member type, a phase
// chain no controller path can commit) keeps the retrieval order, where the
// existing fail-closed discipline handles genuinely contradictory ties.
func reorderTiedStartTerminalPair(events []ExecutionChainEvent, start, end int) {
	members := end - start
	if members != 2 && members != 3 {
		return
	}
	selectionIdx, startIdx, terminalIdx, ok := classifyStartTerminalWindow(events, start, end, members)
	if !ok {
		return
	}
	if members == 3 {
		reorderTiedSelectionStartTerminal(events, start, end, selectionIdx, startIdx, terminalIdx)
		return
	}
	reorderTiedStartTerminal(events, start, startIdx, terminalIdx)
}

// classifyStartTerminalWindow locates the single selection / start /
// terminal members of a transition-free tied window. The 2-member shape
// holds exactly one start and one terminal; the 3-member shape adds
// exactly one selection. Any duplicate, unknown member type, nil WFE
// payload or missing mandatory member reports ok=false (keep retrieval
// order — the fail-closed discipline owns it).
func classifyStartTerminalWindow(events []ExecutionChainEvent, start, end, members int) (selectionIdx, startIdx, terminalIdx int, ok bool) {
	selectionIdx, startIdx, terminalIdx = -1, -1, -1
	for k := start; k < end; k++ {
		if events[k].WFE == nil {
			return -1, -1, -1, false
		}
		switch events[k].EventType {
		case evtWFSelectionCompleted:
			if members != 3 || selectionIdx != -1 {
				return -1, -1, -1, false
			}
			selectionIdx = k
		case evtWFExecutionStarted, evtWFStarted:
			if startIdx != -1 {
				return -1, -1, -1, false
			}
			startIdx = k
		case evtWFCompleted, evtWFFailed:
			if terminalIdx != -1 {
				return -1, -1, -1, false
			}
			terminalIdx = k
		default:
			return -1, -1, -1, false
		}
	}
	if startIdx == -1 || terminalIdx == -1 {
		return -1, -1, -1, false
	}
	// A selection member is mandatory in the 3-shape (the classify gate
	// above already forbids one in the 2-shape).
	if members == 3 && selectionIdx == -1 {
		return -1, -1, -1, false
	}
	return selectionIdx, startIdx, terminalIdx, true
}

// terminalPhaseMatchesEventType reports whether a terminal event's
// recorded phase matches its event type — the real producers record exactly
// these pairs (workflow.completed → Completed, manager.go:710;
// workflow.failed → Failed, manager.go:553; the cancellation collapse lands
// as a phase.transitioned, never a terminal event with phase Cancelled).
// A terminal event carrying any other phase is malformed: enum checks pass
// (Running is a valid enum value) but its phase is NOT chain evidence —
// reordering on it would move a malformed failure after the start and
// publish its phase as the row's latest (#4916597837).
func terminalPhaseMatchesEventType(eventType, phase string) bool {
	switch eventType {
	case evtWFCompleted:
		return phase == string(ogenclient.WorkflowExecutionAuditPayloadPhaseCompleted)
	case evtWFFailed:
		return phase == string(ogenclient.WorkflowExecutionAuditPayloadPhaseFailed)
	}
	return false
}

// reorderTiedStartTerminal applies the round-4 two-member phase-path
// reorder: the start event's recorded phase snapshot must REACH the
// terminal event's phase through the accepted WFE graph, and the terminal
// event's phase must match its type (round 5, #4916597837).
func reorderTiedStartTerminal(events []ExecutionChainEvent, start, startIdx, terminalIdx int) {
	startPhase := string(events[startIdx].WFE.Phase)
	terminalPhase := string(events[terminalIdx].WFE.Phase)
	if startPhase == "" || terminalPhase == "" {
		return
	}
	if !terminalPhaseMatchesEventType(events[terminalIdx].EventType, terminalPhase) {
		return
	}
	if !wfePhaseReach.fromTo(startPhase, terminalPhase) {
		return
	}
	if startIdx == start {
		return // already start-first
	}
	events[start], events[start+1] = events[start+1], events[start]
}

// reorderTiedSelectionStartTerminal applies the round-5 three-member
// phase-path chain reorder: selection→start→terminal is the only legal
// chain per the CRD graph, so the window is reordered when the three
// recorded phase snapshots chain in that order — selection→start with
// equal-or-reachable phases (selection records the CR's Pending at
// creation; start may record Pending or a later phase — the accepted
// graph has no Pending→Pending edge, so equality is the chain relation
// there) and start→terminal reachable.
func reorderTiedSelectionStartTerminal(events []ExecutionChainEvent, start, end, selectionIdx, startIdx, terminalIdx int) {
	selectionPhase := string(events[selectionIdx].WFE.Phase)
	startPhase := string(events[startIdx].WFE.Phase)
	terminalPhase := string(events[terminalIdx].WFE.Phase)
	if selectionPhase == "" || startPhase == "" || terminalPhase == "" {
		return
	}
	if !terminalPhaseMatchesEventType(events[terminalIdx].EventType, terminalPhase) {
		return
	}
	chainOrdered := (selectionPhase == startPhase || wfePhaseReach.fromTo(selectionPhase, startPhase)) &&
		wfePhaseReach.fromTo(startPhase, terminalPhase)
	if !chainOrdered {
		return
	}
	ordered := []ExecutionChainEvent{events[selectionIdx], events[startIdx], events[terminalIdx]}
	copy(events[start:end], ordered)
}
// orderTiedEATransitions is the EA-lane twin of orderTiedWFETransitions
// (K2, #4906841708 + K2b #4907241818): the EA lifecycle fold iterates
// tie-ordered events with the same inversion risk (EM Cancelling→Cancelled
// across two same-second reconciles → a false post-terminal contradiction).
// It operates on the evidence set's lifecycle events (the group lane at
// lifecycleEventsForGroup and the marker-only lane at
// wrapUnassociatedLifecycleEvents both flow through buildLifecycleEvidence).
// A multi-group-ambiguous event never SERVES AS A LINK (its phase fields
// may belong to another execution) but also never BLOCKS the window: it is
// inert for the fold (the K3 full skip), so the QUALIFIED subset is linked
// and reordered on its own while ambiguous members keep their window
// positions (K2b). EM non-transition members (assessment.completed) still
// abort the window — their position matters for scalar folds — while RO
// members are inert and never block it (C7, #4911065775). A single-event
// window is a trivial pass-through. Mutates the slice in
// place and returns it.
func orderTiedEATransitions(events []lifecycleEvidenceEvent) []lifecycleEvidenceEvent {
	forEachTiedWindow(len(events), func(i int) time.Time { return events[i].event.Timestamp },
		func(start, end int) {
			reorderEATiedWindow(events, start, end)
		})
	return events
}

// reorderEATiedWindow applies the K2b qualified-subset chain linkage to one
// tied window of the EA lane: RO members are INERT for the EA fold (they
// write only RO evidence, so their position cannot affect EA state) — they
// keep their window slots and are excluded from EA linkage (C7,
// #4911065775: an RO event must not block the reorder of a qualified EA
// cancellation pair in the same stored second). EM members that can update
// EA fields (assessment.completed, assessment.scheduled, ...) still abort
// the window — their position matters for the EA scalar folds. Ambiguous
// members keep their positions (they are inert for the fold, K3). When the
// non-RO, non-ambiguous subset forms one unique chain, it is reordered into
// chain order while every other member keeps its slot.
func reorderEATiedWindow(events []lifecycleEvidenceEvent, start, end int) {
	nodes := make([]chainLinkNode, 0, end-start)
	for k := start; k < end; k++ {
		associated := events[k]
		if associated.event.EM == nil {
			// RO member: inert for the EA fold — keeps its slot, never
			// participates in EA linkage and never blocks the window.
			continue
		}
		if associated.event.EventType != evtEMPhaseTransitioned {
			// EM member that can update EA fields: its position matters
			// for the scalar folds — abort the whole window.
			return
		}
		if associated.ambiguous {
			continue
		}
		p := associated.event.EM
		previous := ""
		if p.PreviousPhase.IsSet() {
			previous = string(p.PreviousPhase.Value)
		}
		nodes = append(nodes, chainLinkNode{previous: previous, phase: string(p.Phase.Value), idx: k})
	}
	order := orderTiedWindow(nodes)
	if order == nil {
		return
	}
	window := make([]lifecycleEvidenceEvent, 0, end-start)
	chainPos := 0
	for k := start; k < end; k++ {
		if events[k].event.EM == nil || events[k].ambiguous {
			window = append(window, events[k])
			continue
		}
		window = append(window, events[order[chainPos]])
		chainPos++
	}
	copy(events[start:end], window)
}

// classifyWFEPreviousMismatch classifies a WFE previous_phase mismatch
// against the accepted edge set (H1 + K1 #4906841706): impossible when (a)
// no accepted path exists from the recorded latest phase to the claimed
// previous phase, or (b) the claimed previous cannot legally transition to
// the event's new phase (an edge no controller path commits — e.g. claimed
// Failed with an incoming Cancelling: Pending→Failed is an accepted path but
// Failed has no outgoing accepted edge, so no producer could emit
// Failed→Cancelling). Explainable (accepted path AND accepted claimed edge)
// returns a non-empty gap reason instead.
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
	if !legalEdge(wfeAcceptedEdges, claimed, newPhase) {
		return "recorded previous_phase " + claimed +
			" does not match the known latest phase " + recorded +
			" and the claimed " + claimed + "→" + newPhase +
			" transition is not a legal WorkflowExecution phase transition", ""
	}
	return "", fmtPhaseGap(recorded, claimed)
}

// classifyEAPreviousMismatch is the EA-lane twin of
// classifyWFEPreviousMismatch over the EffectivenessAssessment accepted
// edge set (K1 #4906841706: the union set admits the ungated handleExpired
// completion edges the CRD graph lacks).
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
	if !legalEdge(eaAcceptedEdges, claimed, newPhase) {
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
	pairNoCreatedAt  = reasonPair{certain: reasonNoCreatedAt, uncertain: reasonNoCreatedAtUncertain}
)

// emMissingPair picks the missing-dimension reason pair for an
// effectiveness-derived dimension (M17, C7): when the evidence set folded NO
// EM event at all, the generic no-EM pair stands; when EM events were
// recorded but none carried this dimension, the reason names the missing
// FIELD (fieldCertain/fieldUncertain) — a "no event recorded" claim next to
// a row carrying EM evidence contradicts the row itself.
func emMissingPair(emSeen bool, fieldCertain, fieldUncertain string) reasonPair {
	if !emSeen {
		return pairNoEMEvent
	}
	return reasonPair{certain: fieldCertain, uncertain: fieldUncertain}
}

// qualified picks the pair's reason for the chain's certainty state.
func (p reasonPair) qualified(uncertain bool) string {
	if uncertain {
		return p.uncertain
	}
	return p.certain
}

// crd_outcome honesty (Major 4, #2833 round 1; producer fix #2843): the RO
// producer emits crd_outcome on every lifecycle terminal/verification path
// (pkg/remediationorchestrator/audit/manager.go — the #1037 Set: outcome
// != "" discipline) whenever the RR CRD records an Outcome. A chain whose
// lifecycle events carry no crd_outcome is therefore EITHER an
// outcome-less path (a pure failure — the CRD field is genuinely empty) OR
// events that predate the fix: audit retention is >= 7 years (AU-11), so
// pre-fix events remain queryable for years and the mapper cannot
// distinguish the two. The marker reason says exactly that — hedged, never
// asserting CRD-emptiness as certain.
const (
	missingDimCrdOutcome   = "crd_outcome"
	reasonNoCrdOutcome     = "no lifecycle event carries crd_outcome for the recorded path (CRD recorded no outcome, or events predate the #2843 producer fix)"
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
	// #2842 CodeRabbit F1/N1/r4: WFE-only identity uncertainty — skipped
	// WFE-family events (unread execution identity), DECODED unnamed WFE
	// events (identity read but unattributable to any group), a truncated
	// retrieval, or WINDOW-EXCLUDED identity evidence (a WFE sibling
	// outside the served bounds) defeat the single-group "identity by
	// exhaustion" attribution of unqualified/partially-qualified legacy
	// evidence, so the row-qualified effectiveness score must be withheld
	// for it.
	wfeIdentityUncertain := chainIdentityUnproven(chain)

	groups, identityEvents := groupExecutionEvents(ordered)

	// C7 (#4911065789): index the chain's lifecycle-evidence (RO/EM) event
	// positions ONCE — lifecycleEventsForGroup ran a full-chain scan and a
	// full-chain-capacity allocation per execution group, so a chain with
	// thousands of WFE events and thousands of groups allocated the whole
	// chain's size once per group (25M slots over one request on the
	// 5,000×5,000 shape). The index keeps per-group work proportional to
	// the lifecycle events that actually exist.
	lifecycleIdx := make([]int, 0, len(ordered))
	for i, event := range ordered {
		if event.RO == nil && event.EM == nil {
			continue
		}
		lifecycleIdx = append(lifecycleIdx, i)
	}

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
			lifecycle:            lifecycle,
			observedAt:           observedAt,
			existenceUncertain:   existenceUncertain,
			eaContradiction:      eaContradiction,
			eaWithheld:           eaWithheld,
			wfeIdentityUncertain: wfeIdentityUncertain,
		})
		applySelectionIdentity(&row, identityEvents)
		// C7 round 3 (#4914389299): finalize the absent-by-design markers
		// AFTER identity enrichment — the empty-name fallback retains
		// workflow identity evidence (including action_type), and a recorded
		// value must never coexist with its absence marker on the marker row
		// (both the normal and the contradictory path flow through here).
		appendAbsentByDesign(&row)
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
			lifecycleEventsForGroup(ordered, lifecycleIdx, groupAssociations, group), false)
		row := buildExecutionRow(correlationID, group, identityEvents, rowBuildContext{
			lifecycle:            lifecycle,
			observedAt:           observedAt,
			existenceUncertain:   existenceUncertain,
			eaContradiction:      eaContradiction,
			multiGroup:           multiGroup,
			wfeIdentityUncertain: wfeIdentityUncertain,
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
// ambiguous. lifecycleIdx carries the chain's RO/EM event positions (C7,
// #4911065789): the per-group pass runs over the lifecycle evidence only —
// never the WFE events — and the result's capacity is the EXACT number of
// matching events, never the full chain size.
func lifecycleEventsForGroup(events []ExecutionChainEvent, lifecycleIdx []int, groupAssociations []int, group executionGroup) []lifecycleEvidenceEvent {
	matching := 0
	for _, i := range lifecycleIdx {
		if group.key.matches(events[i].ClusterID, events[i].Namespace) {
			matching++
		}
	}
	if matching == 0 {
		return nil
	}
	associated := make([]lifecycleEvidenceEvent, 0, matching)
	for _, i := range lifecycleIdx {
		if !group.key.matches(events[i].ClusterID, events[i].Namespace) {
			continue
		}
		associated = append(associated, lifecycleEvidenceEvent{
			event:     events[i],
			ambiguous: groupAssociations[i] > 1,
		})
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
	// C7 (A6): the skip bucket also catches payloads whose event_type
	// disagrees with the audit row and phaseless EM transitions — the
	// reason must not claim pure undecodability for those.
	return fmt.Sprintf("%d audit %s of this type present in the chain could not be accepted (undecodable payload, payload/event-type disagreement, or a missing required field)", count, unit)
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
	// emSeen reports that at least one EffectivenessAssessment event was
	// folded into this evidence set (M17, C7): absence reasons for
	// EM-derived dimensions must then name the missing FIELD, never claim
	// no effectiveness event was recorded.
	emSeen bool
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
	// partiallyQualifiedTainted (#2842 CodeRabbit r3) reports that at
	// least one SCORE-RELEVANT contribution (EM component pair or
	// assessment completion reason) came from a partially-qualified event
	// (exactly one of cluster/namespace empty): the event wildcards that
	// axis in executionKey.matches, so under identity uncertainty the
	// score's attribution is unprovable. Set ONLY by
	// markPartialScoreContribution — hash/scheduled/transition/RO
	// contributions never feed the score and never set it.
	partiallyQualifiedTainted bool
	// eaWithheldAmbiguous reports that an EA phase transition in this
	// evidence set was skipped because its provenance is ambiguous (K3,
	// #4906841714): the event was READ, but its EA state is withheld
	// rather than published (K3b, #4907241828 — the ea_phase marker must
	// say withheld, never absent).
	eaWithheldAmbiguous bool
	// eaCompletionWithheldAmbiguous reports that an ambiguous EA
	// transition carried a RECORDED completion time that its skip
	// withheld (C7 round 2, #4913101293): when no qualified evidence
	// later fills the completion dimension, its marker must say WITHHELD,
	// never that no event carried the timestamp.
	eaCompletionWithheldAmbiguous bool
	// phaseGaps collects the H1 class-2 explainable-discontinuity reasons
	// (a legal-but-absent intervening EA transition): each becomes an
	// additive phase_gap missing_fields marker on the fed row, which is
	// forced partial while never overwriting the trajectory dimension.
	phaseGaps []string
}

// rrApplicationEvidence is the RemediationOrchestrator lifecycle chain state.
// lifecycleSeen distinguishes "no lifecycle events recorded" from "lifecycle
// events recorded but none carries crd_outcome" — distinct TRUE marker
// reasons (AU-3 honesty, #2833 round 1 Major 4). Since the #2843 producer
// fix, the latter means an outcome-less path OR pre-fix events (see the
// hedged reasonNoCrdOutcome); never a producer under-emission claim.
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
	// completionEventSeen reports that an effectiveness.assessment.completed
	// event was folded (round 5, #4916597854): completion EVIDENCE is the
	// event itself, distinct from its optional CompletedAt timestamp — a
	// completed event without a recorded time still proves the assessment
	// committed, so the stale-phase guard keys on this, not on the
	// timestamp's presence.
	completionEventSeen bool
	completionRsn       string
	validityUntil       time.Time
	validitySet         bool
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

	// K2 (#4906841708): order same-timestamp tied windows of EA transitions
	// by chain linkage BEFORE the fold — the retrieval tie-break (event_id,
	// DESC — uuid v4 random) can invert the committed order and make the
	// older event read as post-terminal.
	events = orderTiedEATransitions(events)

	for _, associated := range events {
		event := associated.event
		legacy := event.ClusterID == "" && event.Namespace == ""
		// partial (#2842 CodeRabbit r3): exactly one provenance axis empty —
		// the event wildcards that axis in executionKey.matches. Real
		// producer shape: EM events carry cluster_id only when
		// ea.Spec.ClusterID != "" (manager.go:527-531), so namespace-only
		// provenance is routine on hub-local deployments.
		partial := (event.ClusterID == "") != (event.Namespace == "")
		ambiguous := associated.ambiguous
		switch {
		case event.RO != nil:
			applyROEvent(ev, event.RO, event.EventType, legacy, ambiguous)
		case event.EM != nil:
			if contradiction := applyEMEvent(ev, event.EM, event.EventType, legacy, partial, ambiguous, skipEAPhaseTransitions); contradiction != "" {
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
		// Every RO terminal/verification path carries crd_outcome whenever
		// the RR CRD records an Outcome (#2843, the #1037 Set: outcome != ""
		// discipline); reading it from all four types stays consistent with
		// the producer. An unset value means either an outcome-less path (a
		// pure failure) or a pre-#2843 event — retention (AU-11) keeps both
		// queryable, and the marker reason names the hedge.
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
// is IMPOSSIBLE: no accepted path from the recorded phase to the claimed
// previous through the EA accepted edge set, or a claimed edge no
// controller path commits (H1 class 1). An EXACT match against the folded
// EA phase is edge-validated too (K1 #4906841720): a recorded pair outside
// the accepted set (Cancelling→Completed) is a contradiction even though
// previous_phase agrees. A mismatch with an accepted path AND an accepted
// claimed edge is an explainable discontinuity (H1 class 2, #4906316300: a
// dropped intervening transition): the event folds, the gap is collected on
// the evidence (ev.phaseGaps — additive phase_gap markers + forced-partial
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
	if contradiction := checkEAContinuity(ev, p); contradiction != "" {
		return contradiction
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

// checkEAContinuity validates one EA transition's recorded previous_phase
// against the folded EA phase (K1 #4906841720 + K1b #4907241824 + H1): an
// UNSET previous_phase is the builder-design start shape — never
// edge-validated; a SET previous_phase is edge-validated against the
// accepted set in every position — exact match (a recorded pair no
// controller path commits, Cancelling→Completed, is a contradiction even
// though previous_phase agrees), mismatch (three-way classification), and
// first-visible (a hidden predecessor cannot make an uncommittable pair
// legal; legitimate late-window entries like Stabilizing→Completed stay
// accepted). Class-2 gaps are collected on the evidence; a non-empty
// return is a contradiction.
func checkEAContinuity(ev *lifeEvidence, p *ogenclient.EffectivenessAssessmentAuditPayload) string {
	if !p.PreviousPhase.IsSet() {
		return ""
	}
	newPhase := ""
	if p.Phase.IsSet() {
		newPhase = string(p.Phase.Value)
	}
	claimed := string(p.PreviousPhase.Value)
	if ev.ea.phase == "" {
		// First-visible pair (K1b, #4907241824): the predecessor may live
		// outside the read window, but the PAIR itself must be committable.
		if !legalEdge(eaAcceptedEdges, claimed, newPhase) {
			return "the recorded EA " + claimed + "→" + newPhase +
				" transition is not a legal EffectivenessAssessment phase transition"
		}
		return ""
	}
	if claimed == ev.ea.phase {
		if !legalEdge(eaAcceptedEdges, ev.ea.phase, newPhase) {
			return "the recorded EA " + ev.ea.phase + "→" + newPhase +
				" transition is not a legal EffectivenessAssessment phase transition"
		}
		return ""
	}
	contradiction, gap := classifyEAPreviousMismatch(ev.ea.phase, claimed, newPhase)
	if contradiction != "" {
		return contradiction
	}
	ev.phaseGaps = append(ev.phaseGaps, gap)
	return ""
}

func applyEMEvent(ev *lifeEvidence, p *ogenclient.EffectivenessAssessmentAuditPayload, eventType string, legacy, partial, ambiguous bool, skipEAPhaseTransitions bool) string {
	// M17 (C7): any folded EM event makes the generic "no effectiveness
	// audit event recorded" reason false for every EM-derived dimension.
	ev.emSeen = true
	switch eventType {
	case evtEMPhaseTransitioned:
		// I2 multi-identity marker rows skip the EA transition chain: one
		// folded EA state cannot represent several identities, and the
		// EA-derived dimensions are withheld (attachLifecycleEvidence) —
		// so there is nothing to validate and nothing to taint here.
		if skipEAPhaseTransitions {
			return ""
		}
		// K3 (#4906841714): a multi-group-ambiguous EA transition skips
		// applyEAPhaseTransition ENTIRELY — no ev.ea.phase write, no
		// completion fold, no terminal-guard evaluation, no gap
		// collection. A partial skip would leave another execution's
		// phase in this group's folded latest, and the next QUALIFIED
		// transition would validate against a poisoned state — the exact
		// false-contradiction class K3 removes. Ambiguous evidence
		// validates nothing, proves nothing, writes nothing; only the I1
		// provenance marker survives (markProvenanceContribution with
		// wrote=true — the verification_provenance marker + forced
		// partial).
		return foldEAPhaseTransition(ev, p, legacy, ambiguous)
	case evtEMAssessmentCompleted:
		applyAssessmentCompleted(ev, p)
		// C7 round 6 (#4917499667): the event itself is completion evidence
		// (completionEventSeen, round 5 #4916597854) even when NO optional
		// field was recorded — every accepted completion event counts as a
		// provenance contribution. Otherwise an ambiguous namespace-only
		// empty completion folds into every matching group, produces the
		// phase_gap staleness marker on each row, and leaves the
		// unattributable contribution undisclosed (no verification_provenance).
		markProvenanceContribution(ev, legacy, ambiguous, true)
		// #2842 CodeRabbit r3: the completion reason feeds the score's
		// assessment_status — a partially-qualified contribution here makes
		// the score's attribution unprovable under identity uncertainty.
		// Keep in sync with the score inputs (attachEffectivenessScore).
		markPartialScoreContribution(ev, partial)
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
		// #2842 CodeRabbit r3: component pairs are the score's primary
		// input — a partially-qualified contribution here makes the score's
		// attribution unprovable under identity uncertainty. Keep in sync
		// with the score inputs (attachEffectivenessScore); a future EM
		// event type that feeds the score must register here too.
		markPartialScoreContribution(ev, partial)
	}
	return ""
}

// markPartialScoreContribution taints the evidence set when a SCORE-RELEVANT
// contribution (EM component pairs, assessment completion reason — the two
// inputs of attachEffectivenessScore) came from a partially-qualified event
// (exactly one provenance axis empty): the event wildcards that axis in
// executionKey.matches, so under identity uncertainty (an unnamed/skipped
// WFE sibling or truncation) the observation cannot be proven to belong to
// the attributed execution (#2842 CodeRabbit r3). Fully-qualified events
// never set it (exact-provenance attribution holds regardless of siblings);
// hash/scheduled/transition/RO contributions never set it (they do not feed
// the score).
func markPartialScoreContribution(ev *lifeEvidence, partial bool) {
	if partial {
		ev.partiallyQualifiedTainted = true
	}
}

// foldEAPhaseTransition folds one qualified EA transition (the
// evtEMPhaseTransitioned case of applyEMEvent, extracted per the
// cognitive-complexity budget): a multi-group-ambiguous event skips the
// fold entirely (K3, #4906841714); a qualified event runs the full
// transition discipline and taints on its recorded contributions.
func foldEAPhaseTransition(ev *lifeEvidence, p *ogenclient.EffectivenessAssessmentAuditPayload, legacy, ambiguous bool) string {
	if ambiguous {
		// K3b (#4907241828): the skip is a WITHHOLD, not an absence — the
		// ea_phase marker must never claim no event was recorded.
		ev.eaWithheldAmbiguous = true
		// C7 round 2 (#4913101293): a recorded completion time on the
		// withheld transition is withheld evidence too — when no qualified
		// evidence fills the dimension, its marker must say so.
		if p.CompletedAt.IsSet() {
			ev.eaCompletionWithheldAmbiguous = true
		}
		markProvenanceContribution(ev, legacy, ambiguous, true)
		return ""
	}
	if contradiction := applyEAPhaseTransition(ev, p); contradiction != "" {
		return contradiction
	}
	markProvenanceContribution(ev, legacy, ambiguous, p.Phase.IsSet() || p.CompletedAt.IsSet())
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
	// The event itself is completion evidence, independent of whether the
	// optional CompletedAt timestamp was recorded (round 5, #4916597854).
	ev.ea.completionEventSeen = true
	if p.Reason.IsSet() {
		// DD-EM-002 v1.1 (mirrors the live route's
		// applyAssessmentCompletedEvent discipline): SpecDrift is terminal
		// and takes priority over all later reasons — an EA re-assessment
		// completing "Full" after a SpecDrift completion must not
		// overwrite it, or the derived effectiveness score would report
		// component-weighted data the CRD already declared unreliable.
		if !effectiveness.IsSpecDrift(ev.ea.completionRsn) {
			ev.ea.completionRsn = p.Reason.Value
		}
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
			emComponentForEventType(eventType)),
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

// emComponentForEventType maps an effectiveness component-assessment event
// type to its verbatim component name (health, alert, metrics), or ""
// (C7 N1: unexported — the only caller is foldComponentEvent).
func emComponentForEventType(eventType string) string {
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
		// C7 round 3 (#4914389299): absent-by-design finalization happens in
		// the CALLER after applySelectionIdentity fills the identity
		// evidence — never inside the builder where the recorded action
		// type is not yet applied.
		return row
	}

	missing := &row.MissingFields
	addMissing(missing, missingDimExecutionName, pairNoWFEStarted.qualified(existenceUncertain))
	addMissing(missing, missingDimCreatedAt, pairNoCreatedAt.qualified(existenceUncertain))
	if !eaWithheld {
		// H1 class-2 gaps name the missing intervening EA transition(s);
		// multi-identity rows withhold the EA dims entirely instead (no
		// gap-marker interplay — I2).
		applyPhaseGapMarkers(missing, lifecycle.phaseGaps)
	}
	// #2842 CodeRabbit F1 (plan-review round-1 finding 1): the marker-row
	// path gets the SAME score-withhold rule as group rows — with no
	// decodable WFE identity at all, unqualified legacy evidence is even
	// LESS attributable than in the single-group case, and skipped,
	// decoded-unnamed or truncated WFE evidence means an unseen execution
	// may own it.
	// Precedence note: attachEffectivenessScore checks reasons.score BEFORE
	// reasons.ea, so a multi-identity marker row that is also
	// legacy-tainted-and-uncertain reports the unread-evidence reason; both
	// withhold, so only the wording differs from the I2-only case.
	attachLifecycleEvidence(&row, lifecycle, missing, withholdReasons{
		ea:    eaWithholdReason(eaWithheld),
		score: scoreTaintReason(lifecycle, false, ctx.wfeIdentityUncertain),
	}, existenceUncertain)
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
	// wfeIdentityUncertain (#2842 CodeRabbit F1/N1/r4) reports that this chain's
	// WFE identity evidence is NOT uniquely known: it skipped an
	// undecodable WFE-family event (another execution's identity may be
	// unread), carries a DECODED WFE event whose recorded identity had no
	// name (read but unattributable to any group), the retrieval hit its
	// cap (older events unread), or the WINDOW excluded identity evidence
	// (a WFE sibling outside the served bounds). It is
	// DELIBERATELY narrower than existenceUncertain (which folds in RO/EM
	// skips too): only WFE evidence carries execution identity, so only
	// WFE-side uncertainty defeats the single-group "identity by
	// exhaustion" attribution of unqualified legacy evidence.
	wfeIdentityUncertain bool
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
	// K2 (#4906841708): order same-timestamp tied windows of this group's
	// WFE transitions by chain linkage BEFORE the trajectory replay — the
	// retrieval tie-break (event_id, DESC — uuid v4 random) can invert the
	// committed order and fail a valid chain closed. Identity derivation is
	// order-insensitive among tied events (execution identity is immutable),
	// so the reorder is safe to apply to the whole group slice.
	groupEvents := orderTiedWFETransitions(group.events)
	row := ogenclient.ExecutionHistoryProjection{
		Source:        ogenclient.ExecutionHistoryProjectionSourceAuditReconstruction,
		ObservedAt:    observedAt,
		CorrelationID: correlationID,
		MissingFields: []ogenclient.ExecutionHistoryMissingField{},
		Completeness:  ogenclient.ExecutionHistoryProjectionCompletenessComplete,
	}
	missing := &row.MissingFields

	deriveExecutionIdentity(&row, groupEvents)
	applySelectionIdentity(&row, groupEvents)
	applySelectionIdentity(&row, identityEvents)

	// C7 (oas_schemas_gen.go:27495 / #2833): created_at is a recordable
	// dimension — when no event carried it, the row must say so instead of
	// silently omitting the field (marker forces partial via the shared
	// missing-fields rule).
	if !row.CreatedAt.IsSet() {
		addMissing(missing, missingDimCreatedAt, pairNoCreatedAt.qualified(existenceUncertain))
	}

	// Reconstruct the phase trajectory; a contradictory (class-1) chain
	// fails the row closed before any state is published, while H1 class-2
	// explainable gaps degrade the row with additive phase_gap markers. A
	// contradictory EA transition chain in the row's evidence set fails
	// the row closed too (D1 f2/f3, #4905414509) — the
	// trajectory-contradiction detail wins when both are contradictory.
	entries, contradiction, trajectoryGaps := reconstructTrajectory(groupEvents)
	if contradiction == "" {
		contradiction = eaContradiction
	}
	if contradiction != "" {
		failRowClosed(&row, contradiction, lifecycle, existenceUncertain)
		// C7 round 3 (#4914389299): the absent-by-design markers (including
		// workflow.action_type) are finalized AFTER the identity enrichment
		// above — a recorded action type must never coexist with its
		// absence marker on the fail-closed row either.
		appendAbsentByDesign(&row)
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

	applyTerminalEvidence(&row, groupEvents, missing, existenceUncertain)
	applyProvenanceTaintMarker(missing, lifecycle, multiGroup)
	attachLifecycleEvidence(&row, lifecycle, missing, withholdReasons{score: scoreTaintReason(lifecycle, multiGroup, ctx.wfeIdentityUncertain)}, existenceUncertain)
	appendAbsentByDesign(&row)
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
//
// GATE DIVERGENCE (#2842 CodeRabbit F1/N1/r3): the effectiveness SCORE
// withhold (scoreTaintReason) additionally fires on partially-qualified
// score-relevant contributions (partiallyQualifiedTainted) and on
// single-group chains whose WFE identity uniqueness is unproven (skipped
// or unnamed WFE events, truncation); this MARKER stays multiGroup-only
// with the legacy/ambiguous predicates because it describes the
// ATTRIBUTION of dimensions already published on the row, while the score
// is a derived single number whose wildcard contributions have no
// attribution at all when the one-group world itself is unproven.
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
	attachLifecycleEvidence(row, lifecycle, missing, withholdReasons{row: contradiction}, existenceUncertain)
	// C7 round 3 (#4914389299): appendAbsentByDesign is NOT called here —
	// the CALLERS finalize the absent-by-design markers after their identity
	// enrichment (applySelectionIdentity), so a recorded action_type can
	// never coexist with its absence marker on a fail-closed row.
}

// applySelectionIdentity fills workflow identity and target resource from any
// WFE event that carries them (selection.completed carries workflow identity
// without execution identity; later events repeat the same immutable values).
// C7 (CodeRabbit apifrontend-v1.yaml:3332): the producer records
// WorkflowRef.ActionType on the WFE event payloads (manager.go:511-512), so
// action_type is first-wins carriable evidence like the rest of the workflow
// identity — an event that did not record it never overwrites an earlier one.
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
		if !row.WorkflowActionType.IsSet() && p.ActionType.IsSet() {
			row.WorkflowActionType = p.ActionType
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
// Returns a non-empty contradiction when a terminal was already recorded,
// or when the event's recorded phase does not match its type — the same
// round-5 gate the tied-window reorder path applies
// (terminalPhaseMatchesEventType, #4916597837): a terminal event carrying a
// non-terminal phase is a shape no producer path commits, and its phase is
// not trajectory evidence. On the fold path there is no retrieval order
// left to preserve, so the malformed terminal fails the row closed instead
// of publishing its phase as latest_phase (C7 round 6, CodeRabbit residual
// on PRRT_kwDOP2u0hs7D7I_J).
func (f *trajectoryFold) foldTerminalEvent(eventType string, p *ogenclient.WorkflowExecutionAuditPayload, at time.Time) string {
	if f.terminal {
		return "more than one terminal workflow event recorded"
	}
	if !terminalPhaseMatchesEventType(eventType, string(p.Phase)) {
		return "terminal workflow event recorded with a phase that does not match its event type"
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
			if contradiction := fold.foldTerminalEvent(event.EventType, p, event.Timestamp); contradiction != "" {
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
// previous_phase against the known latest phase (H1, #4906316305 + K1
// #4906841720 + K1b #4907241824): an UNSET previous_phase is the
// builder-design start shape — never edge-validated; a SET previous_phase
// is edge-validated against the accepted edge set in every position — a
// recorded pair no controller path can commit (Cancelling→Running) is a
// contradiction whether it is an exact match, a mismatch, or the first
// visible event of the window (a hidden predecessor cannot make an
// uncommittable pair legal); a mismatch additionally runs the three-way
// classification (impossible: no accepted path from the recorded phase to
// the claimed previous; explainable: a legal intervening transition absent
// from the audit trail, e.g. production start-then-cancel — started
// records Pending, the cancel commit claims previous=Running with no
// bridging audit because the Running transition is a K8s-event breadcrumb
// only).
func checkTransitionContinuity(p *ogenclient.WorkflowExecutionAuditPayload, latest string) (contradiction, gap string) {
	if !p.PreviousPhase.IsSet() {
		return "", ""
	}
	claimed := string(p.PreviousPhase.Value)
	if latest == "" {
		// First-visible pair (K1b, #4907241824): the predecessor may live
		// outside the read window, but the PAIR itself must be committable.
		if !legalEdge(wfeAcceptedEdges, claimed, string(p.Phase)) {
			return "the recorded " + claimed + "→" + string(p.Phase) +
				" transition is not a legal WorkflowExecution phase transition", ""
		}
		return "", ""
	}
	if claimed == latest {
		// K1 (#4906841720): exact matches are edge-validated too — the
		// C3 short-circuit let a recorded illegal edge project cleanly.
		if !legalEdge(wfeAcceptedEdges, latest, string(p.Phase)) {
			return "the recorded " + latest + "→" + string(p.Phase) +
				" transition is not a legal WorkflowExecution phase transition", ""
		}
		return "", ""
	}
	return classifyWFEPreviousMismatch(latest, claimed, string(p.Phase))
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

// withholdReasons bundles the row-level evidence-withhold inputs of
// attachLifecycleEvidence (#2842: the score-withhold taint joined the two
// pre-existing reasons, and the anti-pattern parameter budget applies).
type withholdReasons struct {
	// row is the contradictory-row reason: every dimension is withheld.
	row string
	// ea is the I2 multi-identity marker-row reason: EA-derived dimensions
	// are withheld, the RO application evidence still attaches.
	ea string
	// score is the #2842 multi-group provenance-taint reason: the
	// row-qualified effectiveness score alone is withheld.
	score string
}

// chainIdentityUnproven reports whether the chain's WFE identity evidence
// is NOT uniquely known — the score-attribution gate's uncertainty input
// (#2842 CodeRabbit F1/N1/r4; extracted per the complexity budget):
// skipped WFE events, decoded-unnamed WFE events, a truncated retrieval,
// or window-excluded identity evidence each defeat attribution by
// exhaustion.
func chainIdentityUnproven(chain ExecutionChain) bool {
	return chain.HasUndecodableWFEEvents() || chain.HasUnnamedWFEEvents() || chain.Truncated || chain.WindowIncomplete
}

// attachLifecycleEvidence merges the correlation-level verification evidence
// into the row, turning each absent dimension into an explicit missing_fields
// marker. When reasons.row is non-empty (contradictory row), the evidence
// is withheld and every dimension is marked with that reason. When reasons.ea
// is non-empty (I2 multi-identity marker row), only the EA-derived dimensions
// are withheld with that reason — the RO application evidence still attaches.
// reasons.score (#2842) withholds the row-qualified effectiveness score alone
// (multi-group provenance taint).
func attachLifecycleEvidence(row *ogenclient.ExecutionHistoryProjection, ev *lifeEvidence, missing *[]ogenclient.ExecutionHistoryMissingField, reasons withholdReasons, existenceUncertain bool) {
	verification := ogenclient.ExecutionHistoryVerification{}
	anySet := false
	eaReason := reasons.row
	if eaReason == "" {
		eaReason = reasons.ea
	}

	anySet = attachEAEvidence(&verification, ev, missing, eaReason, existenceUncertain) || anySet
	anySet = attachComponentEvidence(&verification, ev, missing, eaReason, existenceUncertain) || anySet
	anySet = attachHashEvidence(&verification, ev, missing, eaReason, existenceUncertain) || anySet
	anySet = attachRREvidence(&verification, ev, missing, reasons.row, existenceUncertain) || anySet
	anySet = attachSignalEvidence(&verification, ev, missing, eaReason, existenceUncertain) || anySet
	anySet = attachEffectivenessScore(&verification, ev, missing, reasons, existenceUncertain, row.ObservedAt) || anySet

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
	anySet := attachEAPhaseDimension(v, ev, missing, withholdReason, existenceUncertain)

	anySet = attachOrMark(ev.ea.completionRsn != "", withholdReason, func() {
		v.AssessmentReason = ogenclient.NewOptString(ev.ea.completionRsn)
	}, missing, missingDimAssessment, emMissingPair(ev.emSeen,
		"effectiveness audit events were recorded but none carries an assessment reason",
		"no decodable effectiveness audit event read for this window/page carries an assessment reason"), existenceUncertain) || anySet

	switch {
	case ev.ea.completionSet:
		anySet = attachEACompletionTime(v, ev, missing, withholdReason) || anySet
	case ev.eaCompletionWithheldAmbiguous:
		// C7 round 2 (#4913101293): the dimension was READ but withheld as
		// provenance-ambiguous — the marker says withheld, never that no
		// event carried the timestamp.
		if withholdReason != "" {
			addMissing(missing, missingDimAssessmentAt, withholdReason)
		} else {
			addMissing(missing, missingDimAssessmentAt, reasonEACompletionWithheld)
		}
	default:
		anySet = attachOrMark(false, withholdReason, func() {}, missing, missingDimAssessmentAt, emMissingPair(ev.emSeen,
			"effectiveness audit events were recorded but none carries an assessment completion time",
			"no decodable effectiveness audit event read for this window/page carries an assessment completion time"), existenceUncertain) || anySet
	}

	anySet = attachOrMark(ev.ea.validitySet, withholdReason, func() {
		v.ValidityDeadline = ogenclient.NewOptDateTime(ev.ea.validityUntil)
	}, missing, missingDimDeadline, emMissingPair(ev.emSeen,
		"effectiveness audit events were recorded but none carries a validity deadline",
		"no decodable effectiveness audit event read for this window/page carries a validity deadline"), existenceUncertain) || anySet

	// C7 round 4 (#4915496481): the EM producer's phase-transition audit is
	// log-only on failure while the completion commit still writes
	// assessment.completed — a row can therefore carry the completion
	// reason/time with a stale last-recorded EA phase and no terminal
	// transition evidence. Round 5 (#4916597854): the completion EVIDENCE is
	// the assessment.completed event itself, not its optional CompletedAt
	// timestamp — a completed event with Reason but no recorded time still
	// proves the assessment committed, so the guard fires on either signal.
	// Disclose the staleness with the phase_gap
	// vocabulary (additive marker, forces partial); never synthesize
	// Completed and never overwrite the recorded phase.
	if withholdReason == "" && (ev.ea.completionSet || ev.ea.completionEventSeen) && !isTerminalEAPhase(ev.ea.phase) {
		addMissing(missing, missingDimPhaseGap, reasonEACompletionPhaseGap)
	}

	return anySet
}

// attachEACompletionTime attaches the recorded assessment completion time
// (C7 round 4: extracted to keep attachEAEvidence within the
// cognitive-complexity budget).
func attachEACompletionTime(v *ogenclient.ExecutionHistoryVerification, ev *lifeEvidence, missing *[]ogenclient.ExecutionHistoryMissingField, withholdReason string) bool {
	if withholdReason != "" {
		addMissing(missing, missingDimAssessmentAt, withholdReason)
		return false
	}
	v.AssessmentCompletedAt = ogenclient.NewOptDateTime(ev.ea.completionAt)
	return true
}

// attachEAPhaseDimension derives the EA lifecycle phase dimension (C7 round
// 4: extracted to keep attachEAEvidence within the complexity budget).
func attachEAPhaseDimension(v *ogenclient.ExecutionHistoryVerification, ev *lifeEvidence, missing *[]ogenclient.ExecutionHistoryMissingField, withholdReason string, existenceUncertain bool) bool {
	switch {
	case ev.ea.phase != "":
		if withholdReason != "" {
			addMissing(missing, missingDimEAPhase, withholdReason)
			return false
		}
		v.EaPhase = ogenclient.NewOptExecutionHistoryVerificationEaPhase(
			ogenclient.ExecutionHistoryVerificationEaPhase(ev.ea.phase))
		return true
	case ev.eaWithheldAmbiguous:
		// K3b (#4907241828): the EA transition was READ but withheld as
		// provenance-ambiguous — the marker says withheld, never absent.
		if withholdReason != "" {
			addMissing(missing, missingDimEAPhase, withholdReason)
		} else {
			addMissing(missing, missingDimEAPhase, reasonEAPhaseWithheldAmbiguous)
		}
	default:
		if withholdReason != "" {
			addMissing(missing, missingDimEAPhase, withholdReason)
		} else {
			addMissing(missing, missingDimEAPhase,
				emMissingPair(ev.emSeen, reasonEMSeenNoPhase, reasonEMSeenNoPhaseUncertain).qualified(existenceUncertain))
		}
	}
	return false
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
	}, missing, missingDimComponents, emMissingPair(ev.emSeen,
		"effectiveness audit events were recorded but none is a component assessment",
		"no decodable effectiveness audit event read for this window/page is a component assessment"), existenceUncertain)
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
	}, missing, missingDimHash, emMissingPair(ev.emSeen,
		"effectiveness audit events were recorded but none carries hash evidence",
		"no decodable effectiveness audit event read for this window/page carries hash evidence"), existenceUncertain)
}

// attachRREvidence derives the RemediationOrchestrator application-state
// evidence (overall phase + CRD outcome) with distinct, TRUE marker reasons:
// when lifecycle events exist but none carries crd_outcome, the marker says
// the FIELD was not carried — never that events are missing when they are
// not (AU-3, #2833 round 1 Major 4). Since the #2843 producer fix this
// state means an outcome-less path OR pre-fix events (AU-11 retention keeps
// pre-fix events queryable for years) — the reason is hedge-qualified, never
// asserting CRD-emptiness as certain. When the chain's events may exist
// unread, no-event claims weaken to no-decodable-read claims (#2833 round 2
// Finding 2).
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
	}, missing, missingDimSignal, emMissingPair(ev.emSeen,
		"effectiveness audit events were recorded but none carries signal evidence",
		"no decodable effectiveness audit event read for this window/page carries signal evidence"), existenceUncertain)
}

// attachEffectivenessScore derives the row-qualified DD-017 v2.1
// effectiveness score (#2842): the weighted score over exactly this row's
// provenance-qualified component evidence — never a correlation aggregate.
// Precedence: a contradictory row withholds everything (withholdReason);
// the multi-group provenance taint (scoreWithholdReason) and the I2
// multi-identity withhold (eaWithholdReason) withhold the score alone with
// their reasons. Untainted EM evidence attaches the block; no EM evidence
// at all marks the dimension with the certain/uncertain reason pair (AU-3).
//
// DECISION RECORD (#2842, adjudicated at plan approval): the
// cluster-qualified score query is implemented INSIDE the execution-history
// projection (this mapper) rather than as a clusterId param on the existing
// GET /api/v1/effectiveness/{correlation_id} route (the alternative the
// issue's review note (a) offered). The mapper-side shape is strictly
// stronger: it derives the score from exactly the events read for this row
// (eliminating the F3+F4 window-mismatch objection, not just the
// cross-cluster one), it inherits this mapper's provenance-association and
// taint discipline (legacy unqualified / multi-match ambiguity withheld
// with honest reasons), it serves LIST and detail rows without N+1
// per-correlation calls, and the DD-017 v2.1 formula is shared with the
// existing route through pkg/datastorage/effectiveness so the two read
// shapes can never drift apart.
func attachEffectivenessScore(v *ogenclient.ExecutionHistoryVerification, ev *lifeEvidence, missing *[]ogenclient.ExecutionHistoryMissingField, reasons withholdReasons, existenceUncertain bool, observedAt time.Time) bool {
	switch {
	case reasons.row != "":
		addMissing(missing, missingDimEffectiveness, reasons.row)
		return false
	case reasons.score != "":
		addMissing(missing, missingDimEffectiveness, reasons.score)
		return false
	case reasons.ea != "":
		addMissing(missing, missingDimEffectiveness, reasons.ea)
		return false
	case ev.emSeen:
		score, status := effectiveness.Score(ev.ea.completionRsn,
			componentObservation(ev.components, "health"),
			componentObservation(ev.components, "alert"),
			componentObservation(ev.components, "metrics"))
		block := ogenclient.ExecutionHistoryEffectiveness{
			AssessmentStatus: status,
			ComputedAt:       observedAt,
		}
		if score != nil {
			block.Score = ogenclient.NewOptNilFloat64(*score)
		}
		v.Effectiveness = ogenclient.NewOptExecutionHistoryEffectiveness(block)
		return true
	default:
		// Completeness invariant (#2842 review round 1, finding 3, restated
		// r4): for modes that read the chain COMPLETELY (correlation,
		// execution-name keyed), this marker only fires when NO EM event
		// was folded — such a row was already partial pre-#2842 (every
		// EM-derived recordable dimension carries its own "no effectiveness
		// audit event recorded" marker from the same fold). A WINDOWED
		// row's completeness is conditional on its retrieval window:
		// WindowIncomplete reflects ACTUAL unread identity evidence, so a
		// row it flips complete→partial was never honestly complete — the
		// window merely made it look so (CodeRabbit r4).
		addMissing(missing, missingDimEffectiveness,
			reasonPair{certain: reasonNoEffectiveness, uncertain: reasonNoEffectivenessUncertain}.qualified(existenceUncertain))
		return false
	}
}

// componentObservation extracts one component's recorded assessed/score
// pair from the folded evidence, in the shared scoring kernel's input
// shape (an unset Opt means not recorded — never a fabricated zero).
func componentObservation(components map[string]ogenclient.ExecutionHistoryComponentAssessment, component string) effectiveness.ComponentObservation {
	ca, ok := components[component]
	if !ok || !ca.Assessed.IsSet() || !ca.Assessed.Value {
		return effectiveness.ComponentObservation{}
	}
	observation := effectiveness.ComponentObservation{Assessed: true}
	if ca.Score.Set && !ca.Score.Null {
		score := ca.Score.Value
		observation.Score = &score
	}
	return observation
}

// reasonScoreWithheldUnproven (#2842 CodeRabbit F1/N1/r3/r4) is the withhold
// reason when a score-relevant contribution (component pair or completion
// reason) came from an event without complete cluster/namespace provenance
// (fully unqualified legacy, or partially qualified with one axis empty)
// and identity uniqueness is UNPROVEN: skipped or unnamed WFE events,
// window-excluded identity evidence, or a truncated retrieval mean another
// execution's identity may be unread, so the wildcard contribution cannot
// be attributed by exhaustion.
const reasonScoreWithheldUnproven = "the effectiveness score is withheld: part of the component/completion evidence derives from an event without complete cluster/namespace provenance (fully unqualified, or missing the cluster or the namespace) and this execution's identity cannot be uniquely confirmed (WFE identity evidence was skipped, carried no recorded name, excluded by the retrieval window, or the retrieval was truncated) — another execution's evidence cannot be excluded"

// scoreTaintReason returns the effectiveness-score withhold reason (#2842):
//   - multi-group chains with any unattributable contribution withhold with
//     their per-case reasons — fully-unqualified legacy and multi-match
//     ambiguity from #2837's taint discipline; additionally, a partially
//     qualified score-relevant contribution (one provenance axis empty)
//     under identity uncertainty withholds with the unproven reason
//     (CodeRabbit r3 F1: the exhaustion-defeat argument is lane-independent).
//   - single-group chains publish the score when identity is UNIQUELY
//     KNOWN (no skipped/unnamed WFE evidence, no truncation, no
//     window-excluded identity evidence): the wildcard contribution
//     attributes to the one execution by exhaustion.
//   - single-group chains with a legacy OR partially-qualified
//     score-relevant contribution AND unproven identity uniqueness
//     (wfeIdentityUncertain: a skipped WFE event, a decoded-unnamed WFE
//     event, window-excluded identity evidence, or a truncated retrieval)
//     withhold too — the unread evidence may carry another execution of
//     the same name (CodeRabbit #2842 F1/N1/r3/r4).
//
// NOTE the deliberate gate divergence from applyProvenanceTaintMarker: the
// provenance MARKER stays multiGroup-only (matching the verification
// dimensions' attribution discipline, review R1 on D6), while the SCORE —
// a derived single number over the whole evidence set — additionally
// requires proven identity uniqueness. ambiguousTainted still requires
// multiGroup by construction (an event matching >1 group implies groups).
func scoreTaintReason(lifecycle *lifeEvidence, multiGroup, wfeIdentityUncertain bool) string {
	if multiGroup {
		if lifecycle.legacyTainted {
			return reasonScoreWithheldLegacy
		}
		if lifecycle.ambiguousTainted {
			return reasonScoreWithheldAmbiguous
		}
		if lifecycle.partiallyQualifiedTainted && wfeIdentityUncertain {
			return reasonScoreWithheldUnproven
		}
		return ""
	}
	if (lifecycle.legacyTainted || lifecycle.partiallyQualifiedTainted) && wfeIdentityUncertain {
		return reasonScoreWithheldUnproven
	}
	return ""
}

// appendAbsentByDesign adds the always-absent dimensions with their honest
// reasons. They never degrade completeness and are never fabricated.
// C7 round 2 (#4913101277): workflow.action_type is marked at the DS layer
// too (the schema prose promises it) so direct DS clients receive the same
// marker the Console mapping adds — recorded values never carry it.
func appendAbsentByDesign(row *ogenclient.ExecutionHistoryProjection) {
	missing := &row.MissingFields
	addMissing(missing, missingDimCurrentSpecHash, reasonRequiresLive)
	addMissing(missing, missingDimSignalTarget, reasonNoEventCarriesIt)
	if !row.WorkflowActionType.IsSet() {
		addMissing(missing, missingDimWorkflowActionType, reasonNoEventCarriesIt)
	}
}

func addMissing(missing *[]ogenclient.ExecutionHistoryMissingField, dimension, reason string) {
	*missing = append(*missing, ogenclient.ExecutionHistoryMissingField{
		Dimension: dimension,
		Reason:    reason,
	})
}
