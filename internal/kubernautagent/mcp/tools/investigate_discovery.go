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

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jordigilh/kubernaut/internal/kubernautagent/investigator"
	mcpinternal "github.com/jordigilh/kubernaut/internal/kubernautagent/mcp"
	"github.com/jordigilh/kubernaut/internal/kubernautagent/session"
	katypes "github.com/jordigilh/kubernaut/pkg/kubernautagent/types"
	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"
)

func (t *InvestigateTool) handleDiscoverWorkflows(ctx context.Context, input InvestigateInput, user mcpinternal.UserInfo) (InvestigateOutput, error) {
	mu := t.getSessionMutex(input.RRID)
	mu.Lock()
	defer mu.Unlock()

	sess, authErr := t.authorizeActiveDriver(input.RRID, user)
	if authErr != nil {
		return InvestigateOutput{}, authErr
	}
	if t.catalog == nil {
		return InvestigateOutput{}, fmt.Errorf("workflow catalog not configured: cannot enrich discovery names")
	}

	// Reset inactivity timer before the (potentially long) LLM calls.
	t.sessions.TouchActivity(input.RRID)
	if t.timeoutTracker != nil {
		t.timeoutTracker.ResetInactivity(sess.SessionID)
	}

	// BR-KA-267, #1949: cascade session-inactivity expiry into cancellation
	// of this handler's in-flight context, so a stuck dependency call (e.g.
	// a catalog read or LLM tool dispatch) cannot outlive the interactive
	// session's stated inactivity bound and leak a goroutine.
	var cancelInactivity func()
	ctx, cancelInactivity = t.withInactivityCancel(ctx, sess.SessionID)
	defer cancelInactivity()

	// Step 1: Resolve the authoritative signal context. Conversation-based RCA
	// extraction needs the signal name to select the correct provider scenario
	// and target cross-resource findings reliably.
	signal, err := t.resolveDiscoverySignal(ctx, input.RRID)
	if err != nil {
		return InvestigateOutput{}, err
	}

	// Step 2: Obtain the structured RCA result for Phase 3 workflow discovery.
	rcaResult, err := t.resolveRCAForDiscovery(ctx, input.RRID, sess.SessionID, user, signal)
	if err != nil {
		return InvestigateOutput{}, err
	}

	// Step 3: Enrich context with the HTTP investigation session so that
	// workflow discovery can emit audit events with session_id and stream
	// events to the subscriber (#1384: Bug A fix).
	ctx = t.enrichLiveEventContext(ctx, input.RRID, "discover_workflows")

	// Step 4 (#2779): run Phase 3 workflow discovery under the
	// discover-level watchdog. See runWatchedDiscovery for the arm/disarm
	// semantics — the returned disarm must be invoked on the success path
	// only.
	workflowResult, disarmWatchdog, err := t.runWatchedDiscovery(ctx, input.RRID, sess, signal, rcaResult)
	if err != nil {
		return InvestigateOutput{}, err
	}

	// #2013: When discovery concludes with no_matching_workflows, nothing
	// else in the system ever terminates this interactive session unless a
	// human/agent explicitly calls complete_no_action — it sits "active"
	// until KA's blunt 10-minute inactivity timeout eventually tears it
	// down, and that inactivity teardown is the only thing that emits the
	// session_ended terminal event AF's WatchTerminalEvents (no timer-based
	// safety net, #1438) is waiting on. Auto-close here so the console's
	// "Investigating" phase resolves promptly instead of hanging for up to
	// 10 minutes (BR-INTERACTIVE-010, AU-3, SI-4).
	//
	// #2769: the same zombie applies to every typed terminal discovery
	// FAILURE — a failed or human-review workflow discovery (self-correction
	// exhausted, catalog unavailable, gate rejection) leaves the console
	// stuck on "Decision pending" with nothing selectable until the blunt
	// inactivity timeout. Auto-close those too, with a distinct reason so
	// the terminal event remains diagnosable (AU-3).
	t.autoCloseOnTerminalDiscovery(input.RRID, sess.SessionID, workflowResult)
	t.persistPendingDecision(input.RRID, workflowResult)

	// Step 5: Store results on the interactive session.
	// Store the post-gate result, not the pre-validation extraction snapshot.
	// RunWorkflowDiscovery may independently verify the RCA target against the
	// target cluster and carries that server-owned provenance only on its
	// returned result. Keeping the older snapshot would let select_workflow
	// assemble a stale target after discovery had already passed through the
	// safety gate.
	sess.RCAResult = workflowResult
	// #2387 Gap 2: converge the stored RCA onto the cumulative per-RR
	// totals (message + extraction + Phase 3 legs, plus any prior
	// autonomous legs in takeover flows). SET semantics: the scope is the
	// single source of truth and always supersedes older numbers, so this
	// cannot double-count. select_workflow's buildFinalResult copies this
	// RCA verbatim, so the final selection inherits the totals with no
	// further wiring.
	investigator.ApplyTotals(sess.RCAResult, t.runner.InvestigationTotals(ctx, input.RRID))
	sess.DiscoveryResult = extractDiscoveryResult(workflowResult)

	// Step 6: Populate discovery target visibility fields (#1437).
	populateDiscoveryTargets(sess.DiscoveryResult, signal, workflowResult.RemediationTarget)

	// Enrich workflow names from catalog.
	t.enrichDiscoveryNames(ctx, sess.DiscoveryResult)

	// Reset inactivity timer after the LLM calls complete.
	t.sessions.TouchActivity(input.RRID)
	if t.timeoutTracker != nil {
		t.timeoutTracker.ResetInactivity(sess.SessionID)
	}

	// Build the JSON response for the user.
	discoveryJSON, err := json.Marshal(sess.DiscoveryResult)
	if err != nil {
		// #2779: marshal failure is a terminal outcome of this discover —
		// close and disarm like the runner-error path (acquireSessionMu=true
		// for the same r2-3 reason: the handler is alive and about to
		// return).
		disarmWatchdog()
		t.closeInteractiveSessionAsync(input.RRID, sess.SessionID,
			"workflow_discovery_failed:marshal_error", nil, true)
		return InvestigateOutput{}, fmt.Errorf("marshal discovery result: %w", err)
	}

	// #2779: success path — the discover produced an outcome (the
	// auto-close/persist steps above decided the session's fate), so the
	// watchdog is disarmed here and ONLY here (plus the terminal error
	// returns). A handler that vanishes before reaching this line leaves
	// the watchdog armed, and its 30s close converts the vanish into the
	// typed terminal class.
	disarmWatchdog()

	return InvestigateOutput{
		SessionID: sess.SessionID,
		Status:    "workflows_discovered",
		Response:  string(discoveryJSON),
	}, nil
}

// autoCloseOnTerminalDiscovery releases the interactive session when
// discovery concludes in a terminal state with nothing selectable (#2013
// no_matching_workflows; #2769 typed failures). No-op for every other
// outcome (a legitimate recommendation leaves the session active so the
// user can select a workflow).
//
// Mirrors completeSelectionAsync's (select_workflow.go) fire-and-forget
// goroutine pattern so the discover_workflows response reaches the caller
// before session teardown closes the transport, with one addition: the
// #1438 ordering invariant requires EmitSessionEndedByRR to fire BEFORE
// CompleteHTTPSession/Release, so EventLogBridge can forward the terminal
// event to AF before the channel closes -- see cmd/kubernautagent/routes.go's
// inactivity-timeout and disconnect handlers, the only other two call sites,
// both carrying the identical ordering comment.
func (t *InvestigateTool) autoCloseOnTerminalDiscovery(rrID, sessionID string, workflowResult *katypes.InvestigationResult) {
	reason := terminalDiscoveryCloseReason(workflowResult)
	if reason == "" {
		return
	}
	t.closeInteractiveSessionAsync(rrID, sessionID, reason, workflowResult, true)
}

// closeInteractiveSessionAsync is the shared terminal-close sequence
// (#2013/#2769/#2779): session_ended with #1438 ordering, HTTP completion,
// tombstone, lease release. With acquireSessionMu, the goroutine re-acquires
// the per-RR session mutex first (KA-HIGH-3 TOCTOU guard between response
// delivery and cleanup) — correct for closes initiated by the handler's own
// completion path, where the handler has already returned and released it.
// The #2779 watchdog passes acquireSessionMu=false: the watchdog exists
// precisely because the handler holding that mutex vanished or wedged, so
// waiting for the mutex would reproduce the hang; a late-arriving response
// to a closed transport is the accepted degradation of the timeout case.
func (t *InvestigateTool) closeInteractiveSessionAsync(rrID, sessionID, reason string, result *katypes.InvestigationResult, acquireSessionMu bool) {
	if t.httpCompleter == nil {
		// #2769 review: check the completer BEFORE StopTracking — stopping
		// the inactivity tracker and then bailing would leave an active
		// session with no tracker and no janitor untrack.
		return
	}
	if t.timeoutTracker != nil {
		t.timeoutTracker.StopTracking(sessionID)
	}
	autoMgr := t.autoMgr
	completer := t.httpCompleter
	sessions := t.sessions
	tombstone := t.autoCloseTombstone
	logger := t.logger
	go func() {
		// #2779 review findings 4 + r2-2: the close must be idempotent per
		// session — the watchdog and the handler's own auto-close can both
		// fire for a slow-then-failing discover. LoadOrStore on the session
		// ID fences CONCURRENT starts; the deferred delete keeps the map
		// bounded but re-opens a sequential window, so the driver-active
		// gate below is the second fence: once the lease is released, a
		// late close (e.g. the handler's auto-close arriving after the
		// watchdog already closed) finds no active driver and exits before
		// emitting anything.
		if _, alreadyClosing := t.sessionCloseOnce.LoadOrStore(sessionID, struct{}{}); alreadyClosing {
			return
		}
		defer t.sessionCloseOnce.Delete(sessionID)
		// #2780 CodeRabbit major + r2-2: gate on the driver being THIS
		// session, not merely an active driver — a stale watchdog (its
		// session released out-of-band by the janitor/drainer/disconnect,
		// then a new takeover for the same RR) must not close the
		// replacement session. GetDriver covers both the inactive case and
		// the session-identity mismatch.
		if t.sessions != nil {
			driver, driverErr := t.sessions.GetDriver(rrID)
			if driverErr != nil || driver == nil || driver.SessionID != sessionID {
				return
			}
		}

		if acquireSessionMu {
			// KA-HIGH-3: re-acquire the session mutex to prevent TOCTOU between
			// response delivery and HTTP/lease cleanup.
			mu := t.getSessionMutex(rrID)
			mu.Lock()
			defer mu.Unlock()
		}

		autoMgr.EmitSessionEndedByRR(rrID, reason)
		CompleteHTTPSession(completer, rrID, result, logger, reason)
		// #2076 (v1.6 clone of #2075): mark BEFORE releasing the lease, so a
		// complete_no_action call that observes IsDriverActive==false can
		// never find a tombstone miss for a release that already happened
		// by the time it checks.
		if tombstone != nil {
			tombstone.Mark(rrID)
		}
		if releaseErr := sessions.Release(sessionID, reason); releaseErr != nil {
			if !errors.Is(releaseErr, mcpinternal.ErrSessionNotFound) {
				logger.Error(releaseErr, "failed to release MCP lease", "session_id", sessionID)
			}
		}
	}()
}

// runWatchedDiscovery runs Phase 3 workflow discovery under the #2779
// discover-level watchdog (#2779 review finding 1: extracted so the handler
// stays within funlen).
//
// Arm/disarm semantics: the live dump and the post-#2771 gate-bracket
// evidence show the discover handler can VANISH without failing (handler
// goroutine absent, SDK reader idle, no gate entry on discover #2) — no
// result ever comes back, so #2771's typed terminal auto-close never fires
// and the session zombies until the 10-minute inactivity timeout. The
// watchdog is a separate goroutine (it must survive the handler — the
// vanish is precisely the handler going away) that terminal-closes the
// session with workflow_discovery_timeout if the runner has not completed
// within the bound. The same deadline also bounds the runner context
// (belt-and-braces for ctx-aware blocks, whose error return then flows the
// typed-failure path).
//
// CRITICAL: the watchdog may ONLY be disarmed on exit paths that have
// already established a terminal/selectable outcome. A vanished handler
// goroutine runs its defers while going away — a deferred close would
// disarm the watchdog for precisely the vanish shape the live dump
// documents. The error path here terminal-closes with the typed
// runner-error reason (previously the error path performed no close at
// all) and disarms; the SUCCESS path's disarm is returned to the caller,
// which must invoke it only after the auto-close/persist steps have
// decided the session's fate.
func (t *InvestigateTool) runWatchedDiscovery(ctx context.Context, rrID string, sess *mcpinternal.InteractiveSession, signal katypes.SignalContext, rcaResult *katypes.InvestigationResult) (*katypes.InvestigationResult, func(), error) {
	watchdog := t.discoverWatchdog
	if watchdog <= 0 {
		watchdog = DefaultDiscoverWatchdogTimeout
	}
	t.logger.Info("discover watchdog armed",
		"rr_id", rrID, "session_id", sess.SessionID, "bound", watchdog.String())
	discoverDone := make(chan struct{})
	go t.runDiscoverWatchdog(rrID, sess.SessionID, discoverDone, watchdog)

	discoverCtx, discoverCancel := context.WithTimeout(ctx, watchdog)
	workflowResult, err := t.runner.RunWorkflowDiscovery(discoverCtx, signal, rcaResult, nil, rrID)
	// #2780 CodeRabbit minor: check the deadline BEFORE cancel() resets
	// discoverCtx.Err(). A runner that returns a nil-error cancelled result
	// (Cancelled=true, status started) on deadline would otherwise flow the
	// success path, disarm the watchdog, and leave the session active until
	// the blunt inactivity timeout — the zombie the watchdog exists to
	// prevent. A deadline expiry is uniformly the typed timeout close,
	// whether the runner returned nil or an error.
	deadlineExceeded := discoverCtx.Err() == context.DeadlineExceeded
	discoverCancel()
	if err != nil || deadlineExceeded {
		// #2779 review r2-3: acquireSessionMu=true — the handler is alive
		// here and releases the mutex on return within microseconds, so the
		// close goroutine briefly waits and the typed error response still
		// reaches the caller before teardown (matching the #2769 auto-close
		// shape). Only the watchdog uses false, where the mutex holder is
		// the thing that vanished.
		close(discoverDone)
		if deadlineExceeded {
			t.closeInteractiveSessionAsync(rrID, sess.SessionID, "workflow_discovery_timeout",
				typedDiscoveryTimeoutResult(), true)
			return nil, nil, fmt.Errorf("workflow discovery exceeded the discover-level deadline (%s)", watchdog)
		}
		// #2780 CodeRabbit minor: publish a typed failed result, never nil —
		// Store.CompleteUserDriving keeps a stored preview when passed nil,
		// so a failed rerun would complete the session with an EARLIER
		// run's recommendation under a failure close reason.
		t.closeInteractiveSessionAsync(rrID, sess.SessionID,
			"workflow_discovery_failed:"+sanitizeCloseReasonSuffix(err.Error()),
			typedDiscoveryFailedResult(err), true)
		return nil, nil, fmt.Errorf("workflow discovery failed: %w", err)
	}
	disarm := func() { close(discoverDone) }
	return workflowResult, disarm, nil
}

// typedDiscoveryTimeoutResult is the typed failure result the watchdog and
// the deadline-expiry close publish (#2779/#2780): human review, typed
// timeout reason, failed discovery status — never nil, which would let
// Store.CompleteUserDriving retain an earlier run's preview.
func typedDiscoveryTimeoutResult() *katypes.InvestigationResult {
	return &katypes.InvestigationResult{
		RCASummary:              "workflow discovery did not complete within the discover-level deadline",
		HumanReviewNeeded:       true,
		HumanReviewReason:       "workflow_discovery_timeout",
		TerminalOutcome:         sharedtypes.TerminalOutcomeWorkflowDiscoveryFailed,
		WorkflowDiscoveryStatus: sharedtypes.WorkflowDiscoveryStatusFailed,
	}
}

// typedDiscoveryFailedResult is the runner-error close's typed result
// (#2780 CodeRabbit minor): describes the failure instead of publishing an
// earlier run's recommendation.
func typedDiscoveryFailedResult(err error) *katypes.InvestigationResult {
	return &katypes.InvestigationResult{
		RCASummary:              "workflow discovery failed: " + sanitizeCloseReasonSuffix(err.Error()),
		HumanReviewNeeded:       true,
		HumanReviewReason:       "workflow_discovery_failed",
		TerminalOutcome:         sharedtypes.TerminalOutcomeWorkflowDiscoveryFailed,
		WorkflowDiscoveryStatus: sharedtypes.WorkflowDiscoveryStatusFailed,
	}
}

// runDiscoverWatchdog is the #2779 discover-level watchdog goroutine. It
// must run OUTSIDE the handler: the vanish class is exactly the handler
// goroutine going away, so an in-handler timer would die with it. On
// discoverDone (normal completion or handler return) it exits silently; on
// the deadline it terminal-closes the session with the typed
// workflow_discovery_timeout reason through the same #1438-ordered close
// sequence #2771 shipped for typed failures.
func (t *InvestigateTool) runDiscoverWatchdog(rrID, sessionID string, discoverDone <-chan struct{}, bound time.Duration) {
	timer := time.NewTimer(bound)
	defer timer.Stop()
	select {
	case <-discoverDone:
		return
	case <-timer.C:
	}
	t.logger.Info("discover watchdog expired, terminal-closing interactive session",
		"rr_id", rrID, "session_id", sessionID, "bound", bound.String())
	t.closeInteractiveSessionAsync(rrID, sessionID, "workflow_discovery_timeout",
		typedDiscoveryTimeoutResult(), false)
}

// terminalDiscoveryCloseReason classifies a workflow-discovery result into
// the session-close reason an auto-close should carry, or "" when discovery
// leaves something selectable (or is not terminal) and the session must stay
// active (#2013, #2769).
//
// Failure taxonomy (#2769 review): a populated WorkflowID on a FAILED result
// is not selectable (markWorkflowDiscoveryFailed keeps the field on the
// catalog-unavailable and self-correction-exhausted paths), so HumanReviewNeeded
// alone is sufficient to close those. Alternatives that survived a failure
// are still presented by the discovery response, so a result carrying them
// keeps the session alive. Transient infrastructure failures
// (catalog_unavailable) also close: the alternative is the #2013-class
// zombie until the blunt inactivity timeout, and the terminal reason
// carries the cause so the console can prompt a re-investigate.
func terminalDiscoveryCloseReason(workflowResult *katypes.InvestigationResult) string {
	if workflowResult == nil {
		return ""
	}
	if workflowResult.HumanReviewNeeded && workflowResult.HumanReviewReason == "no_matching_workflows" {
		return "no_matching_workflows"
	}
	nothingSelectable := workflowResult.WorkflowID == "" && len(workflowResult.AlternativeWorkflows) == 0
	terminalFailure := workflowResult.WorkflowDiscoveryStatus == sharedtypes.WorkflowDiscoveryStatusFailed ||
		workflowResult.WorkflowDiscoveryStatus == sharedtypes.WorkflowDiscoveryStatusSkippedDueToFailure
	if terminalFailure && len(workflowResult.AlternativeWorkflows) == 0 &&
		(workflowResult.HumanReviewNeeded || nothingSelectable) {
		// Vocabulary coupling (#2769 review): the HumanReviewReason literal
		// is appended as the close-reason suffix and surfaces in
		// session_ended events, AF phase strings, and session.Reason —
		// consumers treat it as free-form (verified), but new reason
		// literals inherit this path. The reason is parser-extracted LLM
		// output, so sanitize before embedding (ASVS V8: no log forging
		// via reason strings — strip control characters, cap length).
		reason := "workflow_discovery_failed"
		if suffix := sanitizeCloseReasonSuffix(workflowResult.HumanReviewReason); suffix != "" {
			reason += ":" + suffix
		}
		return reason
	}
	return typedTerminalCloseReason(workflowResult, nothingSelectable)
}

// typedTerminalCloseReason maps the non-failure typed terminal outcomes onto
// their close reasons.
//
// #2746: the rca_incomplete short-circuits in RunWorkflowDiscoveryFromRCA
// reach this discover in more than one shape, and the close predicate must
// match the PRESENTATION predicate (extractDiscoveryResult presents a
// recommendation only for completed_selected results), not the raw
// WorkflowID: (a) the pre-selection API-version validation gate's exhaustion
// exit (apiVersionGateExhaustion) sets HumanReviewNeeded with reason
// rca_incomplete, clears the workflow fields (ClearWorkflowSelectionFields),
// and markRCAIncomplete then types the result not_started/rca_incomplete;
// (b) the POST-selection revalidate gate (revalidateFinalizedWorkflowTarget)
// can exhaust the same way on a result whose status is already
// completed_selected — the gate clears the workflow fields but leaves the
// status, so a status-keyed predicate misses it. Both shapes have nothing
// presentable (no recommendation survives the presentation gate, no
// alternatives) and nothing retries inside this discover — the same zombie
// class as #2013/#2769 until the blunt inactivity timeout. HumanReviewNeeded
// is deliberately NOT excluded: a human-review decision with nothing
// presentable has no selection to offer, and #2769 already auto-closes
// human-review typed failures for the same reason. Terminal-close with the
// typed reason so the session_ended event (AU-2/AU-3) carries the taxonomy
// and the console can prompt a re-investigate.
func typedTerminalCloseReason(workflowResult *katypes.InvestigationResult, nothingSelectable bool) string {
	// #2746 review r3 finding 2: the rca_incomplete taxonomy is server-owned
	// on TerminalOutcome (investigation_outcome maps llm_parsing_error and
	// non-started human-review results to TerminalOutcomeRCAIncomplete even
	// when the HumanReviewReason literal differs or is empty), so key on
	// either signal — the reason literal alone misses the loop-exhaustion and
	// parsing-error shapes.
	if workflowResult.HumanReviewNeeded &&
		(workflowResult.HumanReviewReason == katypes.HumanReviewReasonRCAIncomplete ||
			workflowResult.TerminalOutcome == sharedtypes.TerminalOutcomeRCAIncomplete) &&
		len(workflowResult.AlternativeWorkflows) == 0 &&
		nothingPresentable(workflowResult) {
		return "workflow_discovery_rca_incomplete"
	}
	// #2769 review: completed_no_match without the no_matching_workflows
	// reason (problem_resolved / not-actionable) is equally terminal with
	// nothing selectable — previously the same zombie class.
	if workflowResult.WorkflowDiscoveryStatus == sharedtypes.WorkflowDiscoveryStatusCompletedNoMatch &&
		nothingSelectable && !workflowResult.HumanReviewNeeded {
		return "workflow_discovery_no_match"
	}
	return ""
}

// nothingPresentable mirrors extractDiscoveryResult's presentation gate: a
// result presents a recommendation only when a workflow was selected AND the
// discovery completed that selection. A result that kept a stale WorkflowID
// without completed_selected (a stored RCA short-circuit, #2745 keep-workflow
// semantics) presents nothing, so it is terminal-with-nothing-presentable for
// close purposes even though its raw WorkflowID is non-empty.
func nothingPresentable(workflowResult *katypes.InvestigationResult) bool {
	return workflowResult.WorkflowID == "" ||
		workflowResult.WorkflowDiscoveryStatus != sharedtypes.WorkflowDiscoveryStatusCompletedSelected
}

// sanitizeCloseReasonSuffix makes an LLM-extracted HumanReviewReason (or a
// wrapped runner error chain) safe to embed in session-close reasons,
// session_ended events, AF phase strings, and session.Reason: printable
// ASCII only — control characters AND non-ASCII runes are dropped, so
// newline injection via ASCII controls or Unicode line separators
// (U+0085/U+2028/U+2029) cannot forge log/event lines (ASVS V8) — capped at
// a bounded length. Empty input yields the empty suffix.
func sanitizeCloseReasonSuffix(reason string) string {
	if reason == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range reason {
		if r < 0x20 || r > 0x7e {
			continue
		}
		b.WriteRune(r)
		if b.Len() >= 64 {
			break
		}
	}
	return b.String()
}

// persistPendingDecision preserves a discovered-and-about-to-be-presented
// workflow recommendation as a pending decision (#2019/#2020), so that if
// the interactive session's inactivity timeout fires before anything (human
// or automation) answers, CompleteHTTPSession's hardcoded nil result
// (cmd/kubernautagent/routes.go) preserves this preview instead of silently
// finalizing as has_workflow:false. If the user does respond
// (select_workflow/complete_no_action), that explicit
// CompleteUserDriving(id, result) call overwrites this preview with the
// confirmed outcome, since Store.CompleteUserDriving only skips the
// overwrite when passed a nil result.
//
// No-op for terminal auto-close outcomes (#2013 no_matching_workflows,
// #2769 workflow_discovery_failed, #2746 workflow_discovery_rca_incomplete)
// -- those are proactively closed by autoCloseOnTerminalDiscovery instead of
// leaving a decision pending.
func (t *InvestigateTool) persistPendingDecision(rrID string, workflowResult *katypes.InvestigationResult) {
	if terminalDiscoveryCloseReason(workflowResult) != "" {
		return
	}
	if t.httpCompleter == nil {
		return
	}
	httpSessionID, found := t.httpCompleter.FindUserDrivingByRemediationID(rrID)
	if !found {
		return
	}
	preview := *workflowResult
	// #2746 review r2 finding 2: the inactivity timeout preserves this
	// preview verbatim, so a stale WorkflowID that the presentation gate
	// (extractDiscoveryResult) refused to present — a retained selection
	// without completed_selected — must not leak into the finalized RR as an
	// executable workflow the select gate would reject with
	// invalid_workflow. Strip the execution identity (and its workflow-level
	// rationale, which describes the stripped workflow) from such previews;
	// the RCA summary stays for display.
	//
	// Deliberate asymmetry with the CRD boundary (#2746 review r5 finding 3):
	// this strip fires for an EMPTY status too (an untyped legacy preview
	// carries no confirmation), while the AgentSession mapping's
	// applyTypedOutcomeFallback normalizes an empty-status retained WorkflowID
	// to completed_selected (a legacy stored selection remains selectable
	// there). The pair is intentional — the preview is an unconfirmed timeout
	// fallback, the CRD normalizes legacy shapes — do not "fix" one to match
	// the other without re-tracing both contracts.
	if preview.WorkflowID != "" &&
		preview.WorkflowDiscoveryStatus != sharedtypes.WorkflowDiscoveryStatusCompletedSelected {
		// Mirror investigator.ClearWorkflowSelectionFields' execution-identity
		// sweep (review r4 finding 3): every field that could execute or
		// identify the stale workflow goes, not just the headline trio.
		// Display-only RCA fields (summary, alternatives, repeat reasoning)
		// stay.
		preview.WorkflowID = ""
		preview.WorkflowName = ""
		preview.ExecutionBundle = ""
		preview.ExecutionBundleDigest = ""
		preview.ServiceAccountName = ""
		preview.ExecutionEngine = ""
		preview.EngineConfig = nil
		preview.ExecutionClusterID = ""
		preview.WorkflowRationale = ""
		preview.WorkflowVersion = ""
		preview.WorkflowSelectionConfidence = nil
		preview.ActionType = ""
		preview.Dependencies = nil
		preview.Resources = nil
		preview.DeclaredParameterNames = nil
		preview.ParameterSchema = nil
		preview.Parameters = nil
	}
	preview.HumanReviewNeeded = true
	preview.HumanReviewReason = katypes.HumanReviewReasonDecisionExpired
	t.httpCompleter.PersistPendingDecisionResult(httpSessionID, &preview)
}

// authorizeActiveDriver verifies the requesting user is the active driver of
// the interactive session for rrID, returning ErrCodeNotDriving /
// ErrCodeSessionExpired / ErrCodeSessionActive as appropriate. Shared by the
// message/reconnect/discover_workflows actions, which all reject non-drivers
// identically.
func (t *InvestigateTool) authorizeActiveDriver(rrID string, user mcpinternal.UserInfo) (*mcpinternal.InteractiveSession, error) {
	if !t.sessions.IsDriverActive(rrID) {
		return nil, ErrCodeNotDriving
	}

	sess, err := t.sessions.GetDriver(rrID)
	if err != nil {
		if errors.Is(err, mcpinternal.ErrSessionExpired) {
			return nil, ErrCodeSessionExpired
		}
		return nil, ErrCodeNotDriving
	}
	if sess == nil {
		return nil, ErrCodeNotDriving
	}

	if sess.ActingUser.Username != user.Username {
		return nil, ErrCodeSessionActive.WithDetail("driver", sess.ActingUser.Username)
	}

	return sess, nil
}

// resolveRCAForDiscovery obtains the structured RCA result used for Phase 3
// workflow discovery.
//
// Preferred path when no user-driven turn has completed: reuse the full
// InvestigationResult already produced by the autonomous Phase 1 RCA and
// stored in the session manager. This preserves the complete
// RemediationTarget (Kind, APIVersion, Name, Namespace) that the LLM emitted
// during the original investigation.
//
// Once the current interactive session has processed a user turn, the
// conversation takes precedence over that stored result. The user may have
// supplied new evidence or corrected the autonomous RCA, including a
// cross-resource remediation target.
//
// Fallback: if no stored result exists (e.g. pure interactive session),
// reconstruct conversation from audit traces and re-extract RCA.
//
// Caching contract (#2746): the stored-RCA reuse means a discover_workflows
// response can be derived from a stored recommendation without a fresh
// catalog query when Phase 3 short-circuits (authoritative human-review
// decision, or target verification failure). Such results are typed
// (WorkflowDiscoveryStatus not_started / terminal rca_incomplete) and
// extractDiscoveryResult presents no recommendation for them, so the select
// gate is never satisfied by a stale stored workflow_id.
//
// Dead end (#2259): when neither a stored RCA nor any reconstructable
// conversation exists, self-heal via triggerFreshInvestigationForDiscovery
// instead of failing permanently -- see that function's doc comment for why.
func (t *InvestigateTool) resolveRCAForDiscovery(ctx context.Context, rrID, sessionID string, user mcpinternal.UserInfo, signal katypes.SignalContext) (*katypes.InvestigationResult, error) {
	_, hasInteractiveTurn := t.interactiveTurns.Load(rrID)
	if !hasInteractiveTurn {
		if storedResult, ok := t.autoMgr.GetLatestRCAResultByRemediationID(rrID); ok && storedResult != nil {
			t.logger.Info("discover_workflows: using stored RCA result from autonomous investigation",
				"rr_id", rrID,
				"rca_target_kind", storedResult.RemediationTarget.Kind,
				"rca_target_api_version", storedResult.RemediationTarget.APIVersion,
				"rca_target_name", storedResult.RemediationTarget.Name)
			return storedResult, nil
		}
	} else {
		t.logger.Info("discover_workflows: using current interactive conversation instead of stored RCA",
			"rr_id", rrID)
	}

	messages := t.buildMessagesWithContext(rrID, "")
	if len(messages) > 0 && messages[len(messages)-1].Content == "" {
		messages = messages[:len(messages)-1]
	}
	if len(messages) == 0 {
		reconCount := t.storeReconstructedContext(ctx, rrID, sessionID)
		t.logger.Info("discover_workflows: reconHistory was empty, reconstructed from audit traces",
			"rr_id", rrID, "recon_turns", reconCount)
		messages = t.buildMessagesWithContext(rrID, "")
		if len(messages) > 0 && messages[len(messages)-1].Content == "" {
			messages = messages[:len(messages)-1]
		}
	}

	if len(messages) == 0 {
		t.logger.Info("discover_workflows: no conversation context available after reconstruction, self-healing via a fresh investigation (#2259)",
			"rr_id", rrID)
		return t.triggerFreshInvestigationForDiscovery(ctx, rrID, user)
	}

	messages = prependSignalContextForRCAExtraction(messages, signal)
	rcaResult, err := t.runner.RunRCAExtraction(ctx, messages, rrID)
	if err != nil {
		return nil, fmt.Errorf("rca extraction failed: %w", err)
	}

	// Preserve a structured remediation target from the extraction. The Phase 3
	// investigator reconciles it through SyncSignalFromRCA, which validates the
	// target identifiers and keeps the signal target when the extracted target
	// is absent or invalid. Clearing it here loses legitimate cross-resource RCA
	// targets (for example, an AuthorizationPolicy behind a Pod alert) before
	// workflow catalog matching can use the correct GVK.
	return rcaResult, nil
}

// prependSignalContextForRCAExtraction restores the authoritative signal
// metadata that is present in the autonomous investigator's system prompt but
// absent from reconstructed interactive user/assistant turns. Without it, a
// provider cannot reliably associate a user-driven message with its signal
// scenario, which can replace a cross-resource RCA target with a generic one.
func prependSignalContextForRCAExtraction(messages []LLMMessage, signal katypes.SignalContext) []LLMMessage {
	if signal.Name == "" && signal.ResourceKind == "" && signal.ResourceName == "" && signal.ResourceAPIVersion == "" {
		return messages
	}

	contextMessage := LLMMessage{
		Role: "system",
		Content: fmt.Sprintf(
			"Authoritative signal context for RCA extraction:\n"+
				"signal_name: %q\n"+
				"severity: %q\n"+
				"resource_kind: %q\n"+
				"resource_api_version: %q\n"+
				"resource_name: %q\n"+
				"namespace: %q",
			signal.Name,
			signal.Severity,
			signal.ResourceKind,
			signal.ResourceAPIVersion,
			signal.ResourceName,
			signal.Namespace,
		),
	}

	withContext := make([]LLMMessage, 0, len(messages)+1)
	withContext = append(withContext, contextMessage)
	return append(withContext, messages...)
}

// triggerFreshInvestigationForDiscovery self-heals the #2259 dead end:
// resolveRCAForDiscovery reaches here only when neither a stored RCA result
// nor any reconstructable audit trail exists for rrID. The most likely
// cause is a takeover (handleTakeover) that raced ahead of the autonomous
// investigation's first LLM call -- TransitionToUserDriving cancels that
// goroutine synchronously (session/manager_interactive.go), so it exits
// before emitting a single aiagent.llm.request/response audit event,
// leaving nothing for DSContextReconstructor to ever reconstruct. Retrying
// discover_workflows against that state can never succeed on its own; it is
// a permanent dead end unless something runs a real investigation.
//
// This reuses createFreshInteractiveSession (investigate_autonomous.go), the
// same already-shipped, E2E-validated pipeline the action=start fallback
// chain uses for a genuinely-fresh RR: a real RunFullInvestigation call
// followed by UpgradeToInteractive. Reusing it means the fix requires zero
// changes to any of TransitionToUserDriving's cancellation call sites, and
// guarantees a fresh, correlation_id-keyed audit trail afterward (BR-AUDIT-005,
// SOC2 CC7.2) -- exactly what the cancelled-before-anything path lacked.
//
// Idempotency: the per-rrID session mutex held by handleDiscoverWorkflows
// (getSessionMutex) already serializes every discover_workflows/takeover
// call for the same rrID, so no other caller can race in here. The
// FindByRemediationID/FindPendingByRemediationID check below is a defensive
// second guard against launching a duplicate self-heal investigation when
// this function is entered more than once for the same rrID (e.g. a
// client-side retry that lands after the mutex was briefly released between
// calls): if one is already in flight, this call waits on it instead of
// starting another.
//
// Returns a distinguishable, retriable error (never the old "no conversation
// context available" wording, which implied a permanent dead end) when ctx
// is cancelled/inactivity-times-out before the investigation completes, or
// when the fresh investigation produced no result at all.
func (t *InvestigateTool) triggerFreshInvestigationForDiscovery(ctx context.Context, rrID string, user mcpinternal.UserInfo) (*katypes.InvestigationResult, error) {
	if _, running := t.autoMgr.FindByRemediationID(rrID); !running {
		if _, pending := t.autoMgr.FindPendingByRemediationID(rrID); !pending {
			t.createFreshInteractiveSession(ctx, rrID, user)
		}
	}

	select {
	case <-t.autoMgr.WaitForCompletionByRemediationID(rrID):
	case <-ctx.Done():
		return nil, fmt.Errorf("rca extraction failed: self-healing investigation still in progress, retry discover_workflows: %w", ctx.Err())
	}

	if result, ok := t.autoMgr.GetLatestRCAResultByRemediationID(rrID); ok && result != nil {
		t.logger.Info("discover_workflows: self-healed via a fresh investigation after a dead-context reconstruction (#2259)",
			"rr_id", rrID)
		return result, nil
	}

	return nil, fmt.Errorf("rca extraction failed: self-healing investigation produced no result, retry discover_workflows")
}

// resolveDiscoverySignal resolves the signal context for Phase 3 workflow
// discovery and returns resolution failures to the MCP caller.
func (t *InvestigateTool) resolveDiscoverySignal(ctx context.Context, rrID string) (katypes.SignalContext, error) {
	var signal katypes.SignalContext
	if t.signalResolver == nil {
		return signal, nil
	}
	resolved, resolveErr := t.signalResolver.ResolveSignalContext(ctx, rrID)
	if resolveErr != nil {
		t.logger.Error(resolveErr, "signal context resolution failed",
			"rr_id", rrID, "error", resolveErr)
		return signal, fmt.Errorf("resolve signal context: %w", resolveErr)
	} else if resolved != nil {
		signal = *resolved
	}
	return signal, nil
}

// enrichLiveEventContext attaches the HTTP investigation session ID (and its
// lazy audit sink, when available) to ctx so the calling interactive action
// emits audit events with session_id and streams live KA events to any
// subscriber. Originally added for discover_workflows (#1384: Bug A fix);
// reused by handleMessage (#1639) so kubernaut_message turns get the same
// live-streaming wiring — action is used only for the debug log line
// (e.g. "discover_workflows", "message").
func (t *InvestigateTool) enrichLiveEventContext(ctx context.Context, rrID, action string) context.Context {
	if t.httpCompleter == nil {
		return ctx
	}
	httpSessionID, found := t.httpCompleter.FindUserDrivingByRemediationID(rrID)
	if !found {
		return ctx
	}
	ctx = session.WithSessionID(ctx, httpSessionID)
	if ls, ok := t.autoMgr.GetSessionLazySink(httpSessionID); ok {
		ctx = session.WithLazySink(ctx, ls)
	}
	t.logger.V(1).Info(action+": enriched context with HTTP session",
		"rr_id", rrID, "http_session_id", httpSessionID)
	return ctx
}

// populateDiscoveryTargets fills in the SignalTarget/SearchedTarget
// visibility fields on dr (#1437). SignalTarget is always the original alert
// resource. SearchedTarget is the resource actually searched against the
// catalog — sourced from the RCA-resolved remediation target, falling back
// to the signal target when empty (e.g. fallback RCA path).
func populateDiscoveryTargets(dr *mcpinternal.WorkflowDiscoveryResult, signal katypes.SignalContext, rt katypes.RemediationTarget) {
	signalTarget := &mcpinternal.DiscoveryTargetInfo{
		APIVersion: signal.ResourceAPIVersion,
		Kind:       signal.ResourceKind,
		Name:       signal.ResourceName,
		Namespace:  signal.Namespace,
	}
	dr.SignalTarget = signalTarget

	if rt.Kind == "" {
		dr.SearchedTarget = signalTarget
		return
	}
	dr.SearchedTarget = &mcpinternal.DiscoveryTargetInfo{
		APIVersion: rt.APIVersion,
		Kind:       rt.Kind,
		Name:       rt.Name,
		Namespace:  rt.Namespace,
	}
}

// extractDiscoveryResult builds a WorkflowDiscoveryResult from the Phase 3
// InvestigationResult, separating the selected workflow from alternatives.
func extractDiscoveryResult(result *katypes.InvestigationResult) *mcpinternal.WorkflowDiscoveryResult {
	if result == nil {
		return &mcpinternal.WorkflowDiscoveryResult{}
	}

	dr := &mcpinternal.WorkflowDiscoveryResult{
		LiveSelectionContext: katypes.LiveSelectionFromResult(result),
		FullResult:           result,
	}

	// #2746: only a result whose discovery COMPLETED a selection may present a
	// recommendation. The stored-RCA Phase 3 short-circuits return without a
	// fresh catalog query: the authoritative human-review route returns the
	// stored result unchanged (a prior cycle's result can still carry its
	// WorkflowID under #2745 keep-workflow semantics), and the target
	// API-version validation gate's exhaustion exit clears the workflow fields
	// entirely — both typed not_started/started/empty rather than
	// completed_selected. Presenting a retained WorkflowID here would
	// re-present the previous cycle's recommendation as this run's discovery:
	// the select gate (v1.5 strict gating, BR-WORKFLOW-004) reads this field,
	// so a stale Recommended would restrict selection to the stale workflow_id
	// (invalid_workflow for everything else). A completed_selected result —
	// including a same-session takeover's stored selection (#1425,
	// UT-KA-DW-012) — still presents. Failed/skipped statuses were already
	// excluded (#2769 CodeRabbit major); this generalizes the gate to every
	// non-completed status.
	if result.WorkflowID != "" &&
		result.WorkflowDiscoveryStatus == sharedtypes.WorkflowDiscoveryStatusCompletedSelected {
		dr.Recommended = &mcpinternal.DiscoveredWorkflow{
			WorkflowID:      result.WorkflowID,
			ExecutionBundle: result.ExecutionBundle,
			Name:            result.WorkflowName,
			Rationale:       result.WorkflowRationale,
			Parameters:      cloneParameterMap(result.Parameters),
		}
		if result.WorkflowSelectionConfidence != nil {
			dr.Recommended.Confidence = *result.WorkflowSelectionConfidence
		}
	}

	if len(result.AlternativeWorkflows) > 0 {
		dr.Alternatives = make([]mcpinternal.DiscoveredWorkflow, 0, len(result.AlternativeWorkflows))
		for _, alt := range result.AlternativeWorkflows {
			dr.Alternatives = append(dr.Alternatives, mcpinternal.DiscoveredWorkflow{
				WorkflowID:      alt.WorkflowID,
				ExecutionBundle: alt.ExecutionBundle,
				Confidence:      alt.Confidence,
				Rationale:       alt.Rationale,
				Parameters:      cloneParameterMap(alt.Parameters),
			})
		}
	}

	return dr
}

// enrichDiscoveryNames resolves human-readable workflow names from the catalog
// for each discovered workflow. Lookup failures are logged but do not fail the
// operation (the workflow is still usable by ID).
func (t *InvestigateTool) enrichDiscoveryNames(ctx context.Context, dr *mcpinternal.WorkflowDiscoveryResult) {
	if dr == nil {
		return
	}
	if dr.Recommended != nil {
		dr.Recommended.Name = t.resolveWorkflowName(ctx, dr.Recommended.WorkflowID)
	}
	for i := range dr.Alternatives {
		dr.Alternatives[i].Name = t.resolveWorkflowName(ctx, dr.Alternatives[i].WorkflowID)
	}
}

func (t *InvestigateTool) resolveWorkflowName(ctx context.Context, workflowID string) string {
	if workflowID == "" {
		return ""
	}
	wf, err := t.catalog.GetWorkflowByID(ctx, workflowID)
	if err != nil {
		t.logger.V(1).Info("catalog lookup failed for workflow name enrichment",
			"workflow_id", workflowID, "error", err)
		return ""
	}
	// #2769: defense-in-depth for WorkflowCatalog implementations that follow
	// the cache layer's (nil, nil) not-found convention
	// (workflowcatalog/cache.go). In production the catalog's
	// discovery-cache layer converts not-found to ErrNotFound before it
	// reaches this interface (workflowcatalog/discovery_cache.go), but a
	// discovery result can carry a workflow ID any implementation may not
	// resolve — name enrichment is cosmetic, so degrade to the raw ID,
	// never crash the session.
	if wf == nil {
		t.logger.V(1).Info("workflow not found in catalog for name enrichment; keeping workflow_id",
			"workflow_id", workflowID)
		return ""
	}
	return wf.WorkflowName
}
