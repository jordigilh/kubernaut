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

package agent

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/go-logr/logr"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	adksession "google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/launcher"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/session"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/tools"
	katypes "github.com/jordigilh/kubernaut/pkg/kubernautagent/types"
)

const (
	// stateKeyDriverActive/stateKeyActiveRRID mirror
	// session.StateKeyDriverActive/session.StateKeyActiveRRID -- kept as
	// local aliases (rather than a broad rename) to minimize churn in this
	// file; both packages read/write the identical state keys.
	stateKeyDriverActive  = session.StateKeyDriverActive
	stateKeyActiveRRID    = session.StateKeyActiveRRID
	stateKeyActiveSession = session.StateKeyActiveSession
)

// discoverWorkflowsTool mirrors presentDecisionTool/investigateTool: the
// phase guard's tool-name discriminators are package constants.
const discoverWorkflowsTool = "kubernaut_discover_workflows"

const errNoActiveDriver = "interactive session not active — you must call kubernaut_investigate first to establish a driver session before using this tool"

// errCheckpointBlocked is returned by phaseGuardBefore's DD-AF-011 (#1899)
// backstop layer when a phase-gated tool is attempted while its checkpoint
// flag is still set. checkpointToolFilter (a BeforeModelCallback) is the
// primary layer that keeps the model from even seeing the tool as an
// option; this is defense-in-depth for the rare case a call slips through.
const errCheckpointBlocked = "this action requires explicit user confirmation first -- wait for the user's next message before proceeding"

// errDiscoveryRequiredBeforeDecision is returned by phaseGuardBefore's
// #2098 (v1.6 clone #2099) ordering guard when kubernaut_present_decision is
// attempted before kubernaut_discover_workflows has succeeded, in an
// interaction mode where that ordering is load-bearing. Mirrors
// errCheckpointBlocked's reject-and-let-the-model-retry pattern (DD-AF-011,
// #1899): the real tool handler never runs, and the model is expected to
// call discover_workflows and retry.
const errDiscoveryRequiredBeforeDecision = "kubernaut_discover_workflows has not been called yet -- call kubernaut_discover_workflows first, then retry kubernaut_present_decision"

// errReplayDiscoveryMismatch is returned by phaseGuardBefore's #2817 round-4
// guard when kubernaut_discover_workflows targets a rr_id other than this
// conversation's replay-bound remediation request (the handback's rr_id stash)
// while the conversation is replay-governed (reconnection arm armed or
// replay-grounded provenance set). Mirrors the family's const-map contract:
// the mismatched handler never runs — a foreign RR's workflow list can never
// reach the model in a handback conversation — and the message directs the
// model at kubernaut_investigate, the supported re-target path, whose
// after-callback rewrites the stash. The stashed rr_id itself is observable
// as a structured field on the phase-guard log line (AU-3); a const cannot
// embed a per-session id.
const errReplayDiscoveryMismatch = "remediation request mismatch — this conversation's replay grounding is bound to another remediation; call kubernaut_investigate with the rr_id you want to investigate, then rediscover workflows"

// noGroundedContentSummary is the fixed, honest payload #2047's (main clone
// of #2023) grounding guard substitutes for present_decision's summary when
// the most recent kubernaut_investigate produced no real content to
// report. It deliberately names the possible reasons in generic,
// model-agnostic terms rather than echoing the specific error string, since
// the override applies uniformly across scope rejections (#2025), tool
// errors, session_active, and the fail-closed "investigate never called"
// default -- so it must never imply a diagnosis more specific than "nothing
// was found."
const noGroundedContentSummary = "No investigation content is available for this remediation. " +
	"The prior investigation attempt did not produce any root-cause findings to report " +
	"(the target may be outside Kubernaut's management scope, a required tool call may have " +
	"failed, or no investigation has actually completed yet)."

// emptyRCAPayload is the zero-value RCAData (tools.RCAData) shape,
// satisfying present_decision's required "rca" property while carrying no
// fabricated findings (#2047 regression fix, main clone of a post-#2023
// fix): present_decision's ADK-generated schema treats "rca" as required
// (#1396 -- intentional, so a real LLM that omits it self-corrects), so
// deleting the key outright makes ADK's own schema validation reject the
// call ("required: missing properties: [rca]") before it ever reaches this
// tool's handler, silently defeating the AU-3 mandate this guard exists to
// preserve. CausalChain is omitted (its json tag carries omitempty) rather
// than an empty slice, matching RCAData's own zero value.
var emptyRCAPayload = map[string]any{
	"target":           "",
	"tool_calls_count": 0,
	"llm_turns":        0,
}

// presentDecisionTool is the name registered by ka_tools.go's
// NewPresentDecisionTool -- kept as a named constant here (rather than a
// literal) since #2047's (main clone of #2023) grounding guard depends on
// this exact string staying in sync with the tool registration.
const presentDecisionTool = "kubernaut_present_decision"

// investigateTool is the name registered by ka_tools.go's
// NewInvestigateTool. Named constant (rather than a literal) since it is
// checked in multiple places below, most recently by #2047's grounding
// guard tracking.
const investigateTool = "kubernaut_investigate"

// checkpointGatedTools maps each phase-gated tool to the checkpoint flag
// that, when set, must hard-reject it (DD-AF-011, #1899).
var checkpointGatedTools = map[string]string{
	"kubernaut_discover_workflows": session.StateKeyPhase2Blocked,
	"kubernaut_select_workflow":    session.StateKeyPhase3Blocked,
}

// mcpDependentTools are tools that require an active interactive driver session
// (i.e., a successful kubernaut_investigate) before they can be called. Without
// this prerequisite, KA rejects them with not_driving errors.
var mcpDependentTools = map[string]bool{
	"kubernaut_discover_workflows": true,
	"kubernaut_select_workflow":    true,
	"kubernaut_message":            true,
	"kubernaut_complete":           true,
	"kubernaut_cancel":             true,
	"kubernaut_status":             true,
}

// driverEntryTools are tools that establish the interactive driver session.
// After a successful call to one of these, mcpDependentTools are unblocked.
// kubernaut_investigate is included because it handles both fresh investigations
// and takeover of autonomous sessions (consolidated per #1332).
var driverEntryTools = map[string]bool{
	investigateTool:       true,
	"kubernaut_reconnect": true,
}

// sessionTerminalTools end the active investigation session.
// A successful call clears the ActiveContextRegistry entry (BR-SESS-022).
var sessionTerminalTools = map[string]bool{
	"kubernaut_complete":           true,
	"kubernaut_cancel":             true,
	"kubernaut_complete_no_action": true,
}

// newPhaseGuard returns a BeforeToolCallback that blocks MCP-dependent tools
// unless a successful takeover/reconnect has been recorded in session state,
// and an AfterToolCallback that records successful takeover/reconnect.
// When registry is non-nil, the after-callback also manages the
// ActiveContextRegistry for multi-turn session continuity (BR-SESS-020).
func newPhaseGuard(registry *launcher.ActiveContextRegistry) (llmagent.BeforeToolCallback, llmagent.AfterToolCallback) {
	return phaseGuardBefore, func(ctx agent.Context, t tool.Tool, inputArgs, resp map[string]any, callErr error) (map[string]any, error) {
		return phaseGuardAfter(registry, ctx, t, inputArgs, resp, callErr)
	}
}

// phaseGuardBefore blocks MCP-dependent tool calls unless a driver session is
// active in state, injects a stashed rr_id when the caller omitted one, and
// hard-rejects phase-gated tools whose DD-AF-011 (#1899) checkpoint flag is
// still set.
//
// nolint:nilnil // every (nil, nil) below is the ADK
// llmagent.BeforeToolCallback contract's documented "proceed, run the tool
// normally" signal, not our design choice — a non-nil map here would
// short-circuit the actual tool call (see newMetricsToolCallbacks in
// root.go for the full rationale) (Issue #1546 Tier 2).
func phaseGuardBefore(ctx agent.Context, t tool.Tool, args map[string]any) (map[string]any, error) {
	// #2047 (main clone of #2023): mutates args in place (never
	// short-circuits the call) so present_decision still executes and the
	// AU-3 structured artifact is always emitted -- only a fabricated
	// narrative is blocked.
	if t.Name() == presentDecisionTool {
		// #2098 (v1.6 clone #2099): enforceGroundingGuard also runs
		// unconditionally here, before the ordering check below, even
		// though this call may end up rejected -- defense-in-depth for the
		// tool's own execution-time args (matters for the unblocked path
		// and any non-SSE consumer of HandlePresentDecision's
		// FunctionResponse). This is NOT what makes the AU-3 SSE artifact
		// itself honest, though: sanitizePresentDecisionResponse (an
		// AfterModelCallback, registered in root.go) is what actually
		// closes that loop -- see its doc comment for why a
		// BeforeToolCallback mutation alone is too late for that purpose
		// (#2105, v1.6 clone #2106; E2E-AF-1396-001).
		enforceGroundingGuard(ctx, args)
		if presentDecisionRequiresDiscoveryFirst(ctx.State()) {
			logr.FromContextOrDiscard(ctx).Info("phase-guard blocked present_decision",
				"tool", t.Name(), "reason", "discover_workflows_not_yet_succeeded")
			return map[string]any{"error": errDiscoveryRequiredBeforeDecision}, nil
		}
		return nil, nil // nolint:nilnil
	}

	if !mcpDependentTools[t.Name()] {
		return nil, nil // nolint:nilnil
	}

	logger := logr.FromContextOrDiscard(ctx)
	state := ctx.State()
	if !driverIsActive(state) {
		logger.Info("phase-guard blocked tool", "tool", t.Name(), "reason", "no_active_driver")
		return map[string]any{"error": errNoActiveDriver}, nil
	}

	injectStoredRRID(state, args, t.Name(), logger)

	// DD-AF-011 (#1899) backstop layer: hard-reject phase-gated tools
	// whose checkpoint flag is still set, even though a driver is
	// active. checkpointToolFilter (BeforeModelCallback) is the primary
	// layer that should already keep these tools out of the model's
	// tool list; this defends against a call slipping through.
	if flagKey, gated := checkpointGatedTools[t.Name()]; gated {
		if blocked, _ := state.Get(flagKey); blocked == true {
			logger.Info("phase-guard blocked tool", "tool", t.Name(), "reason", "checkpoint_blocked")
			return map[string]any{"error": errCheckpointBlocked}, nil
		}
	}

	// #2817 round 4 (CodeRabbit r4888383104): reject a mismatched
	// discover_workflows BEFORE it runs, so a foreign RR's workflow list can
	// never reach the model in a replay-governed conversation (the round-3
	// checkpoint guard preserves this conversation's state but the response
	// itself was still visible, and blankReplayedOptionsWithoutDiscovery
	// never validates option CONTENTS — echoed foreign options would pass).
	// Placement (plan-review F2): AFTER the checkpoint gate, so a call that
	// is both mismatched and checkpoint-blocked returns errCheckpointBlocked
	// (the UT-014 contract) and the rejection fires only on calls that would
	// actually execute — keeping the before/after layers aligned on the same
	// call set. replayDiscoverMismatch carries the identity logic: the
	// stash is the handback's rr_id (survives grounding, rewritten by the
	// next investigate, cleared by terminal tools); the ONE injected-mismatch
	// case is the cross-RR reconnect misuse (prompt requires the same driver
	// session) — rejecting it is correct, and the const message points the
	// model at kubernaut_investigate, the supported re-target path that
	// rewrites the stash. The stashed rr_id rides the log line as a
	// structured field (AU-3) — a const cannot embed it.
	if t.Name() == discoverWorkflowsTool {
		if stash, mismatched := replayDiscoverMismatch(state, args); mismatched {
			logger.Info("phase-guard blocked tool", "tool", t.Name(),
				"reason", "replay_rr_mismatch", "stashed_rr_id", stash)
			return map[string]any{"error": errReplayDiscoveryMismatch}, nil
		}
	}

	return nil, nil // nolint:nilnil
}

// driverIsActive reports whether the session state records an active
// interactive driver (i.e., a prior successful takeover/reconnect).
func driverIsActive(state adksession.State) bool {
	if state == nil {
		return false
	}
	active, err := state.Get(stateKeyDriverActive)
	if err != nil || active == nil {
		return false
	}
	b, ok := active.(bool)
	return ok && b
}

// presentDecisionRequiresDiscoveryFirst implements #2098's (v1.6 clone
// #2099) ordering guard: it reports whether kubernaut_present_decision must
// be rejected because discover_workflows has not yet succeeded in this
// driver session, in an interaction mode where that ordering actually
// matters.
//
// Phase2Blocked == false means the declared mode does NOT gate
// discover_workflows behind a human-confirmation checkpoint -- true for
// full_remediation/full_remediation_autonomous, where the model is expected
// to call discover_workflows autonomously before presenting a decision.
// Reusing Phase2Blocked (rather than re-deriving interaction mode here)
// means this gate automatically inherits #1918's rcaConcludedNotActionable
// exemption for free: that override forces Phase2Blocked=true precisely
// because no workflow discovery is expected in that case either.
//
// Fails open (never blocks) when state is nil or Phase2Blocked was never
// set, matching InteractionModeInteractive's own fail-safe default
// (interactionModeFromState) -- a present_decision call with no prior
// investigate at all is enforceGroundingGuard's concern, not this gate's.
func presentDecisionRequiresDiscoveryFirst(state adksession.State) bool {
	if state == nil {
		return false
	}
	phase2Blocked := true
	if v, err := state.Get(session.StateKeyPhase2Blocked); err == nil {
		if b, ok := v.(bool); ok {
			phase2Blocked = b
		}
	}
	if phase2Blocked {
		return false
	}
	succeeded := false
	if v, err := state.Get(session.StateKeyDiscoverWorkflowsSucceeded); err == nil {
		succeeded, _ = v.(bool)
	}
	return !succeeded
}

// injectStoredRRID fills args["rr_id"] from session state when the caller
// did not supply one, so MCP-dependent tools can omit it after takeover.
func injectStoredRRID(state adksession.State, args map[string]any, toolName string, logger logr.Logger) {
	if args == nil || state == nil {
		return
	}
	if rrID, _ := args["rr_id"].(string); rrID != "" {
		return
	}
	storedRRID, err := state.Get(stateKeyActiveRRID)
	if err != nil {
		return
	}
	s, ok := storedRRID.(string)
	if !ok || s == "" {
		return
	}
	args["rr_id"] = s
	logger.Info("phase-guard injected rr_id from state", "tool", toolName, "rr_id", s)
}

// phaseGuardAfter records successful driver-entry/session-terminal tool calls
// into session state and, when registry is non-nil, keeps the
// ActiveContextRegistry in sync for multi-turn session continuity (BR-SESS-020).
// DD-AF-011 (#1899): also persists the interaction_mode signal and phase2/3
// checkpoint flags after kubernaut_investigate/kubernaut_discover_workflows.
//
// nolint:nilnil // #1998 (port of #1997): phaseGuardAfter only ever records a
// side effect (session state, ActiveContextRegistry) -- it never modifies
// resp/callErr. Every (nil, nil) below is the ADK AfterToolCallback
// convention for "pass through unchanged" (google.golang.org/adk,
// internal/llminternal/base_flow.go: invokeAfterToolCallbacks treats a
// non-nil result as an explicit override that stops the chain, falling back
// to the original fResult/fErr only once every callback has returned nil).
// Re-returning the original resp/callErr here looked harmless but silently
// skipped every AfterToolCallback registered after this one (afterLog) for
// any tool call at all, not just the ones this guard cares about.
func phaseGuardAfter(registry *launcher.ActiveContextRegistry, ctx agent.Context, t tool.Tool, inputArgs, resp map[string]any, callErr error) (map[string]any, error) {
	toolName := t.Name()
	isEntry := driverEntryTools[toolName]
	isTerminal := sessionTerminalTools[toolName]
	// DD-AF-011 (#1899): discover_workflows is neither a driver-entry nor
	// a session-terminal tool, but its success still needs to persist
	// the phase-3 checkpoint flag.
	isSuccess := toolCallSucceeded(callErr, resp)

	// #2047 (main clone of #2023): track whether THIS kubernaut_investigate
	// call produced real, groundable RCA content -- regardless of
	// success/failure, so a failed/rejected call correctly overwrites a
	// stale grounded=true left by an earlier one in the same session.
	// present_decision's before-callback (enforceGroundingGuard) reads this
	// immediately before it runs. Computed unconditionally here (ahead of
	// the isSuccess/isEntry early-returns below) precisely because a hard
	// failure must still be recorded, not skipped.
	if toolName == investigateTool {
		recordInvestigateGroundingState(ctx, resp, isSuccess)
	}

	// #2817 round 5 (CodeRabbit r4890374714): ADK runs one model response's
	// tool calls CONCURRENTLY (adk/v2 platform/exec.go: one goroutine per
	// task), so a discover_workflows(B) emitted beside an investigate(A) can
	// have its before-callback validated BEFORE the handback arms this
	// conversation and its response delivered AFTER. Revalidate against the
	// CURRENT replay state at response time and override the mismatched
	// response with the SAME rejection map the before-callback produces —
	// a foreign RR's workflow list must never reach the model in a
	// replay-governed conversation. The non-nil return stops the after-chain
	// (invokeAfterToolCallbacks, v2 base_flow.go:1437-1452) and swaps the
	// model-visible FunctionResponse; afterAudit runs BEFORE this guard
	// (root.go registration order), so the foreign discovery's completion
	// stays audited, with this log line as the AU-3 bridge:
	if toolName == discoverWorkflowsTool && isSuccess {
		// F2 (impl-review): nil-State guard mirrors the after path's other
		// state consumers (:525/:691/:897/:914) — production ADK contexts
		// never return nil, this is defensive-consistency only.
		if state := ctx.State(); state != nil {
			if stash, mismatched := replayDiscoverMismatch(state, inputArgs); mismatched {
				logr.FromContextOrDiscard(ctx).Info("phase-guard overrode discovery response",
					"tool", toolName, "reason", "replay_rr_mismatch_after", "stashed_rr_id", stash)
				return map[string]any{"error": errReplayDiscoveryMismatch}, nil
			}
		}
	}

	// Refresh idle timer for any successful tool call to keep the
	// active session alive during ongoing engagement (#1446, AU-3).
	if registry != nil && isSuccess && !isEntry && !isTerminal {
		refreshActiveContext(registry, ctx)
	}

	if phaseGuardAfterTool(ctx, toolName, inputArgs, resp, callErr) {
		return nil, nil
	}

	if isEntry {
		// #2817 (A1, CodeRabbit r4881549943): a session_replay handback IS a
		// driver entry. Under the same-user reconnection pivot the joining
		// conversation re-acquired the live session (KA's reconnect action
		// authorized exactly this user), so driverActive=true is semantically
		// true and REQUIRED: without it the harness gate below blocks
		// kubernaut_discover_workflows with errNoActiveDriver, the
		// grounding-by-rediscovery design (round-5 B1) becomes unreachable,
		// and present_decision stays blanked — the RCA failure one layer
		// deeper. The old round-2 skip guarded the retired stored-findings
		// design where no lease transferred; it no longer applies.
		recordDriverEntryState(ctx, toolName, inputArgs, resp)
	}
	if isTerminal {
		clearDriverSessionState(ctx)
	}
	syncActiveContextRegistry(registry, ctx, isEntry, isTerminal)

	return nil, nil
}

// phaseGuardAfterTool persists tool-outcome phase state. inputArgs is the
// call's own arguments map (needed by the #2817 discovery checkpoint to
// bind replay grounding to the reconnected RR — the discovery resp carries
// no rr_id of its own).
func phaseGuardAfterTool(ctx agent.Context, toolName string, inputArgs, resp map[string]any, callErr error) bool {
	isEntry := driverEntryTools[toolName]
	isTerminal := sessionTerminalTools[toolName]
	isDiscoverWorkflows := toolName == discoverWorkflowsTool
	isPresentDecision := toolName == presentDecisionTool
	isSelectWorkflow := toolName == "kubernaut_select_workflow"
	isSuccess := toolCallSucceeded(callErr, resp)
	if !isEntry && !isTerminal && !isDiscoverWorkflows && !isPresentDecision && !isSelectWorkflow {
		return true
	}
	if !isSuccess {
		return true
	}
	switch {
	case isDiscoverWorkflows:
		recordDiscoverWorkflowsCheckpoint(ctx, resp, inputArgs)
	case isPresentDecision:
		markDecisionArtifactEmitted(ctx)
		clearPresentationRecoveryState(ctx)
		return true
	case isSelectWorkflow:
		clearPresentationRecoveryState(ctx)
	default:
		return false
	}
	return true
}

// recordInvestigateGroundingState persists whether a kubernaut_investigate
// call produced groundable RCA content, for present_decision's before-callback
// (enforceGroundingGuard) to read immediately before it runs. Grounding and
// server-owned presentation state are set unconditionally -- including on a
// rejected/rca-less call correctly overwrites a stale value left by an
// earlier successful one in the same session:
//
//   - StateKeyGroundedContentAvailable: the #2047 (main clone of #2023)
//     binary grounded/ungrounded gate.
//   - StateKeyGroundedRCA: the #2071 (forward-port of release/v1.5's #2034)
//     authoritative RCA pass-through, hardening beyond that binary gate so a
//     technically-grounded session still can't have its structured facts
//     altered by the model while copying them into present_decision. A
//     A legacy Provisional rca (AF's own severity-triage guess) is deliberately
//     excluded here (#2071, forward-port of release/v1.5's #2068): it is not
//     "extracted from the KA complete event" the way this struct's own doc
//     comment describes, so it must not be cached as an authoritative fact --
//     same treatment as "no structured rca at all".
//   - StateKeyDecisionRCAClassification: the trusted severity and provisional
//     provenance projected into the server-built decision artifact, including
//     when present_decision runs on a later request with a new EventBridge.
//
// recordHandbackReconnection persists the #2817 same-user-reconnection arm
// flag for the most recent kubernaut_investigate call: true only for a
// successful session_replay handback carrying the replay marker. The next
// successful kubernaut_discover_workflows on the reconnected live session
// consumes the flag and grounds the conversation (round-5 review B1).
func recordHandbackReconnection(state adksession.State, logger logr.Logger, isSuccess bool, resp map[string]any) {
	reconnected := false
	handbackRRID := ""
	if isSuccess {
		if status, _ := resp["status"].(string); status == "session_replay" {
			reconnected, _ = resp["replay"].(bool)
			// #2817 round-2 (r4882241469): stash the handback's rr_id beside
			// the arm so the discover-side grounding writer can bind to it.
			// Every same-user reconnect result carries rr_id
			// (ka_investigate_mcp.go sameUserReconnectResult); an empty stash
			// is defensive only.
			handbackRRID, _ = resp["rr_id"].(string)
		}
	}
	if err := state.Set(session.StateKeyReplayReconnected, reconnected); err != nil {
		logger.Error(err, "phase-guard failed to persist replay_reconnected state")
	}
	if err := state.Set(session.StateKeyReplayReconnectedRRID, handbackRRID); err != nil {
		logger.Error(err, "phase-guard failed to persist replay_reconnected_rrid state")
	}
	// #2817 round 5 (r4890374714, plan-review minor-2a/2b): a discovery of
	// another RR that completed BEFORE this handback left its result in
	// state (sole writer: recordDiscoverWorkflowsCheckpoint), and the
	// completion coordinator pairs StateKeyDiscoveryResult with the ACTIVE
	// rr_id in recovery artifacts — B's options could ride a recovery
	// artifact tagged to A. Clear it on the RECONNECTED handback only
	// (this branch, reconnected==true): normal same-RR re-investigations
	// keep their legitimate discovery result. The clear is a Set(key, nil)
	// (adksession has no Delete); all consumers are nil-safe
	// (blankReplayedOptionsWithoutDiscovery blanks on nil;
	// discoveryFromState returns nil). The :912-917 mirror is the WRITE
	// discipline (unconditional Set + error log), NOT the condition.
	if reconnected {
		if err := state.Set(session.StateKeyDiscoveryResult, nil); err != nil {
			logger.Error(err, "phase-guard failed to clear discovery result at handback")
		}
	}
}

func recordInvestigateGroundingState(ctx agent.Context, resp map[string]any, isSuccess bool) {
	state := ctx.State()
	if state == nil {
		return
	}
	logger := logr.FromContextOrDiscard(ctx)

	grounded := investigateHasGroundedContent(resp, isSuccess)
	if err := state.Set(session.StateKeyGroundedContentAvailable, grounded); err != nil {
		logger.Error(err, "phase-guard failed to persist grounded_content_available state")
	}

	// #2817: a session_replay handback is a same-user reconnection, NOT
	// fresh content — grounded stays false for the join itself (round-5
	// review B1: the handback deliberately carries no summary, so grounding
	// it would license a fabricated narrative — the exact #2047 failure).
	// Instead the reconnection flag arms the discover-side writer; see
	// recordHandbackReconnection and recordDiscoverWorkflowsCheckpoint. The
	// grounded-replay marker tracks only handback-then-grounded states, so
	// it is cleared here unconditionally (same overwrite discipline as the
	// grounded flag itself).
	recordHandbackReconnection(state, logger, isSuccess, resp)
	if err := state.Set(session.StateKeyGroundedReplay, false); err != nil {
		logger.Error(err, "phase-guard failed to clear grounded_replay state")
	}

	rca, artifactSeverity, provisional := groundedInvestigateRCA(resp, grounded)
	selection := katypes.LiveSelectionContext{}
	if rca != nil {
		selection = rca.LiveSelectionContext
	}
	recordDecisionSelectionContext(ctx, selection)
	if err := state.Set(session.StateKeyGroundedRCA, rca); err != nil {
		logger.Error(err, "phase-guard failed to persist grounded_rca state")
	}
	classification := decisionRCAClassificationState(artifactSeverity, provisional)
	if err := state.Set(session.StateKeyDecisionRCAClassification, classification); err != nil {
		logger.Error(err, "phase-guard failed to persist decision RCA classification state")
	}
	launcher.SetDecisionRCAClassificationSafe(ctx, artifactSeverity, provisional)
	var payload map[string]any
	if rca != nil {
		payload = canonicalGroundedRCA(rca)
		if payload != nil && rca.RCASummary != "" {
			payload["explanation"] = rca.RCASummary
		}
	}
	if err := state.Set(session.StateKeyGroundedRCAPayload, payload); err != nil {
		logger.Error(err, "phase-guard failed to persist grounded_rca_payload state")
	}
	summary, _ := resp["summary"].(string)
	if !grounded {
		summary = ""
	}
	if err := state.Set(session.StateKeyGroundedSummary, summary); err != nil {
		logger.Error(err, "phase-guard failed to persist grounded_summary state")
	}
	if err := state.Set(session.StateKeyGroundedSummaryProvisional, provisional); err != nil {
		logger.Error(err, "phase-guard failed to persist grounded_summary_provisional state")
	}
}

func groundedInvestigateRCA(resp map[string]any, grounded bool) (*tools.InvestigateRCA, string, bool) {
	if !grounded {
		return nil, "", false
	}
	decoded := decodeInvestigateRCA(resp["rca"])
	if decoded == nil {
		return nil, "", false
	}
	if decoded.Provisional {
		return nil, decoded.Severity, true
	}
	return decoded, decoded.Severity, false
}

func decisionRCAClassificationState(severity string, provisional bool) map[string]any {
	if severity == "" || strings.EqualFold(strings.TrimSpace(severity), "unknown") {
		return nil
	}
	return map[string]any{
		"severity":    severity,
		"provisional": provisional,
	}
}

// restoreDecisionRCAClassification rehydrates the server-owned decision
// classification into the current request's EventBridge. StreamingExecutor
// intentionally creates a fresh bridge for every request, while ADK session
// state spans requests; restoring here keeps the artifact projection
// authoritative when grounding and presentation occur on different turns.
func restoreDecisionRCAClassification(ctx agent.Context, state adksession.State) {
	severity := ""
	provisional := false
	value, err := state.Get(session.StateKeyDecisionRCAClassification)
	if err == nil {
		if classification, ok := value.(map[string]any); ok {
			severity, _ = classification["severity"].(string)
			provisional, _ = classification["provisional"].(bool)
		}
	} else if !errors.Is(err, adksession.ErrStateKeyNotExist) {
		logr.FromContextOrDiscard(ctx).Error(err, "phase-guard failed to restore decision RCA classification state")
	}
	launcher.SetDecisionRCAClassificationSafe(ctx, severity, provisional)
}

func recordDecisionSelectionContext(ctx agent.Context, selection katypes.LiveSelectionContext) {
	projected, err := selection.ToMap()
	if err != nil {
		logr.FromContextOrDiscard(ctx).Error(err, "phase-guard failed to project trusted selection context")
		projected = nil
		selection = katypes.LiveSelectionContext{}
	}
	if err := ctx.State().Set(session.StateKeyDecisionSelectionContext, projected); err != nil {
		logr.FromContextOrDiscard(ctx).Error(err, "phase-guard failed to persist trusted selection context")
	}
	launcher.SetDecisionSelectionContextSafe(ctx, selection)
}

func decodeTrustedSelectionContext(ctx agent.Context, raw any) katypes.LiveSelectionContext {
	selection := katypes.LiveSelectionContext{}
	data, err := json.Marshal(raw)
	if err == nil {
		err = json.Unmarshal(data, &selection)
	}
	if err != nil {
		logr.FromContextOrDiscard(ctx).Error(err, "phase-guard failed to decode trusted selection context")
		return katypes.LiveSelectionContext{}
	}
	return selection.SafeCopy()
}

func restoreDecisionSelectionContext(ctx agent.Context, state adksession.State) {
	selection := katypes.LiveSelectionContext{}
	raw, err := state.Get(session.StateKeyDecisionSelectionContext)
	if err == nil {
		selection = decodeTrustedSelectionContext(ctx, raw)
	} else if !errors.Is(err, adksession.ErrStateKeyNotExist) {
		logr.FromContextOrDiscard(ctx).Error(err, "phase-guard failed to restore trusted selection context")
	}
	launcher.SetDecisionSelectionContextSafe(ctx, selection)
}

// toolCallSucceeded reports whether a tool call completed without a Go error
// and without an embedded "error" field in its response payload.
// #2909/#2931 (CodeRabbit inline r5040755757, SI-10): it also treats a
// graceful "session_expired" status as NOT succeeded -- kubernaut_reconnect
// returns status "session_expired" with a nil error when the RR is missing
// or terminal (ka_interactive.go, #1472), and no session is established by
// such a call. Without this, the after-callback's driver-entry recording
// (storeActiveRRID's input-arg fallback) persisted the REJECTED target as
// the session's trusted RR identity, which enforceGroundingGuard then
// injected into present_decision's stored args -- exposing a fabricated
// approval_ref for a remediation the server had just refused to reactivate.
func toolCallSucceeded(callErr error, resp map[string]any) bool {
	if callErr != nil || resp == nil {
		return false
	}
	if errVal, ok := resp["error"]; ok && errVal != nil {
		return false
	}
	if status, _ := resp["status"].(string); status == "session_expired" {
		return false
	}
	return true
}

func refreshActiveContext(registry *launcher.ActiveContextRegistry, ctx agent.Context) {
	if identity := auth.UserIdentityFromContext(ctx); identity != nil && identity.Username != "" {
		registry.Refresh(identity.Username)
	}
}

// recordDiscoverWorkflowsCheckpoint persists the DD-AF-011 (#1899) phase-3
// checkpoint flag after a successful kubernaut_discover_workflows call:
// blocked unless the session's interaction_mode is
// full_remediation_autonomous, in which case the harness may auto-chain
// straight into kubernaut_select_workflow within the same turn.
func recordDiscoverWorkflowsCheckpoint(ctx agent.Context, resp map[string]any, inputArgs map[string]any) {
	state := ctx.State()
	if state == nil {
		return
	}
	logger := logr.FromContextOrDiscard(ctx)
	// #2817 (A2, CodeRabbit r4881549951): HandleDiscoverWorkflows' timeout
	// path returns an empty result with timed_out=true and NO error
	// (ka_tools.go). toolCallSucceeded therefore admits it here, but a
	// timeout is not phase progress: the checkpoint must early-return
	// BEFORE every side effect — the selection-context projection (an empty
	// resp would overwrite the investigate-derived trusted selection
	// context), the phase flags, DiscoverWorkflowsSucceeded/#2098 ordering,
	// DiscoveryResult persistence (an empty fake would be read back by
	// discoveryFromState), the handback grounding writer, and the
	// presentation-state resets. The reconnection arm stays set so the
	// genuine retry can still ground.
	if timedOut, _ := resp["timed_out"].(bool); timedOut {
		logger.Info("phase-guard: timed-out discover_workflows is not phase progress; checkpoint side effects skipped",
			"#2817", "A2")
		return
	}
	// #2817 round 3 (CodeRabbit r4882943745): bind the CHECKPOINT itself to the
	// conversation's replay identity, not just the grounding writer. The
	// grounding-bound RR is stashed (StateKeyReplayReconnectedRRID) and — unlike
	// the reconnection arm — survives after initial grounding (
	// groundHandbackOnRediscovery consumes the arm but keeps the stash, which is
	// only rewritten by the next investigate or cleared by a session-terminal
	// tool). While this conversation is a grounded-by-rediscovery conversation
	// (arm armed OR GroundedReplay provenance set), a discovery of a DIFFERENT
	// RR must not replace the selection context, DiscoveryResult, phase flags
	// or presentation state: those hold the reconnected RR's decision state,
	// and a mismatched discovery's data (options, trusted selection context)
	// could otherwise flow into present_decision for the original RR via
	// blankReplayedOptionsWithoutDiscovery. Skip every checkpoint write on
	// mismatch (matching rediscovery proceeds unchanged below); the failure is
	// observable in the log (AU-3).
	stashV, _ := stateGet(state, session.StateKeyReplayReconnectedRRID, logger)
	if stash, _ := stashV.(string); stash != "" {
		if discoverRRID := discoverCallRRID(inputArgs); discoverRRID != "" && discoverRRID != stash {
			if armedOrGroundedReplay(state) {
				logger.Info("#2817 replay checkpoint guard: discovery rr_id does not match the conversation's replay RR; checkpoint writes skipped",
					"replay_rr_id", stash, "discover_rr_id", discoverRRID)
				return
			}
		}
	}
	recordDecisionSelectionContext(ctx, decodeTrustedSelectionContext(ctx, resp))
	mode := interactionModeFromState(state)
	blocked := mode != session.InteractionModeFullRemediationAutonomous
	if err := state.Set(session.StateKeyPhase3Blocked, blocked); err != nil {
		logger.Error(err, "phase-guard failed to persist phase3_blocked state")
	}
	// #2098 (v1.6 clone #2099): unblocks presentDecisionRequiresDiscoveryFirst's
	// ordering guard for the remainder of this driver session.
	if err := state.Set(session.StateKeyDiscoverWorkflowsSucceeded, true); err != nil {
		logger.Error(err, "phase-guard failed to persist discover_workflows_succeeded state")
	}
	if err := state.Set(session.StateKeyDiscoveryResult, resp); err != nil {
		logger.Error(err, "phase-guard failed to persist discovery_result state")
	}
	// #2817 round-5 review B1 — discover-side grounding writer: successful
	// discover_workflows on a session this conversation reconnected to via
	// the #2817 handback is the joiner's legitimate tool evidence (the
	// reconnected live session already holds the pending decision state).
	// See groundHandbackOnRediscovery for the arm/consume semantics.
	groundHandbackOnRediscovery(state, logger, discoverCallRRID(inputArgs))
	obligation := session.DecisionObligation(mode, true, blocked)
	status := session.DecisionArtifactNotRequired
	if obligation.PresentationRequired {
		status = session.DecisionArtifactRequired
	}
	if err := state.Set(session.StateKeyDecisionArtifactStatus, status); err != nil {
		logger.Error(err, "phase-guard failed to persist decision_artifact_status state")
	}
	// The legacy generic-reinvocation recovery flag remains inert. #2365
	// presentation obligations are tracked independently above and enforced by
	// the business-outcome coordinator, so recovery cannot bypass phase-3
	// consent or autonomous workflow chaining.
	if err := state.Set(session.StateKeyPresentationRequired, false); err != nil {
		logger.Error(err, "phase-guard failed to persist presentation_required state")
	}
	if err := state.Set(session.StateKeyPresentationRecoveryCount, 0); err != nil {
		logger.Error(err, "phase-guard failed to reset presentation recovery count")
	}
}

// groundHandbackOnRediscovery consumes the #2817 reconnection arm flag set
// by recordHandbackReconnection: when armed, this conversation's most
// recent investigate was a same-user session_replay handback, and the
// just-completed successful kubernaut_discover_workflows ran on the
// reconnected live session — the legitimate tool evidence that grounds
// present_decision (exactly like a fresh investigation's complete-event
// summary). Grounded-replay provenance is recorded for traceability and
// the arm flag consumed so a later plain investigate re-arms the default
// (non-handback) grounding semantics.
func groundHandbackOnRediscovery(state adksession.State, logger logr.Logger, discoverRRID string) {
	v, err := state.Get(session.StateKeyReplayReconnected)
	if err != nil {
		return
	}
	armed, _ := v.(bool)
	if !armed {
		return
	}
	// #2817 round 2 (CodeRabbit r4882241469): bind the grounding to the
	// reconnected RR. The handback stashed its own rr_id beside the arm; a
	// discovery of a DIFFERENT RR is real tool evidence about another
	// remediation request and must not unlock present_decision for this
	// one — skip the grounding entirely, KEEP the arm armed (the genuine
	// rediscovery of the right RR can still ground) and leave the failure
	// observable in the log (AU-3). Both ids are set (every real handback
	// carries rr_id and the before-callback's injectStoredRRID backfills
	// discover args from the same handback), so the empty cases degrade to
	// the pre-binding behavior rather than fail-closing a legitimate
	// rediscovery.
	if handbackRRID, _ := stateGet(state, session.StateKeyReplayReconnectedRRID, logger); handbackRRID != "" && discoverRRID != "" && handbackRRID != discoverRRID {
		logger.Info("#2817 handback grounding skipped: discovery rr_id does not match the reconnected RR",
			"handback_rr_id", handbackRRID, "discover_rr_id", discoverRRID)
		return
	}
	if err := state.Set(session.StateKeyGroundedContentAvailable, true); err != nil {
		logger.Error(err, "phase-guard failed to persist handback-grounded state")
	}
	if err := state.Set(session.StateKeyGroundedReplay, true); err != nil {
		logger.Error(err, "phase-guard failed to persist grounded_replay provenance")
	}
	logger.Info("#2817 handback grounding: successful discover_workflows on the reconnected session grounds present_decision",
		"provenance", "session_replay_rediscovery")
	if err := state.Set(session.StateKeyReplayReconnected, false); err != nil {
		logger.Error(err, "phase-guard failed to consume replay_reconnected flag")
	}
}

// discoverCallRRID extracts the rr_id of the just-executed
// kubernaut_discover_workflows call from its input arguments (the result
// carries no rr_id of its own, ka_tools.go LiveSelectionContext).
func discoverCallRRID(inputArgs map[string]any) string {
	if inputArgs == nil {
		return ""
	}
	id, _ := inputArgs["rr_id"].(string)
	return id
}

// armedOrGroundedReplay reports whether this conversation's discovery
// checkpoint is bound to a #2817 replay identity: either the reconnection
// arm is still armed (handback received, grounding rediscovery not yet
// run) or the conversation has already been grounded by a rediscovery
// (StateKeyGroundedReplay provenance).
func armedOrGroundedReplay(state adksession.State) bool {
	if v, err := state.Get(session.StateKeyReplayReconnected); err == nil {
		if armed, _ := v.(bool); armed {
			return true
		}
	}
	v, err := state.Get(session.StateKeyGroundedReplay)
	if err != nil {
		return false
	}
	grounded, _ := v.(bool)
	return grounded
}

func stateGet(state adksession.State, key string, logger logr.Logger) (any, error) {
	v, err := state.Get(key)
	if err != nil && !errors.Is(err, adksession.ErrStateKeyNotExist) {
		logger.Error(err, "phase-guard failed to read replay state", "key", key)
	}
	return v, err
}

// replayDiscoverMismatch reports whether a kubernaut_discover_workflows
// call in a replay-governed conversation targets a rr_id other than the
// conversation's handback-stashed replay RR, returning the stash for
// observability. The call's rr_id must be read AFTER injectStoredRRID has
// run (an omitted id is backfilled with the conversation's own RR, which
// matches; the ONLY injected mismatch is the cross-RR reconnect misuse).
func replayDiscoverMismatch(state adksession.State, args map[string]any) (string, bool) {
	if !armedOrGroundedReplay(state) {
		return "", false
	}
	stashV, err := state.Get(session.StateKeyReplayReconnectedRRID)
	if err != nil || stashV == nil {
		return "", false
	}
	stash, _ := stashV.(string)
	discoverRRID, _ := args["rr_id"].(string)
	return stash, stash != "" && discoverRRID != "" && discoverRRID != stash
}

func clearPresentationRecoveryState(ctx agent.Context) {
	state := ctx.State()
	if state == nil {
		return
	}
	logger := logr.FromContextOrDiscard(ctx)
	if err := state.Set(session.StateKeyPresentationRequired, false); err != nil {
		logger.Error(err, "phase-guard failed to clear presentation_required state")
	}
	if err := state.Set(session.StateKeyPresentationRecoveryCount, 0); err != nil {
		logger.Error(err, "phase-guard failed to clear presentation recovery count")
	}
}

func markDecisionArtifactEmitted(ctx agent.Context) {
	state := ctx.State()
	if state == nil {
		return
	}
	logger := logr.FromContextOrDiscard(ctx)
	if err := state.Set(session.StateKeyDecisionArtifactStatus, session.DecisionArtifactEmitted); err != nil {
		logger.Error(err, "phase-guard failed to persist decision_artifact_status state")
	}
}

// recordDriverEntryState persists driver-active flag, rr_id, and session_id
// into session state after a successful driver-entry tool call
// (investigate/reconnect). DD-AF-011 (#1899): for kubernaut_investigate
// specifically, also persists the interaction_mode signal and the
// phase2_blocked checkpoint flag it implies — kubernaut_reconnect resumes an
// already-established session and leaves any prior mode/checkpoint state
// untouched.
func recordDriverEntryState(ctx agent.Context, toolName string, inputArgs, resp map[string]any) {
	state := ctx.State()
	if state == nil {
		return
	}
	logger := logr.FromContextOrDiscard(ctx)

	if err := state.Set(stateKeyDriverActive, true); err != nil {
		logger.Error(err, "phase-guard failed to set driver state")
	}

	// Prefer rr_id from response (kubernaut_investigate returns it).
	// Fall back to input args (kubernaut_reconnect takes it as input
	// but does not echo it in the response).
	storeActiveRRID(state, resp, inputArgs, logger)

	if sessionID, ok := resp["session_id"].(string); ok && sessionID != "" {
		if err := state.Set(stateKeyActiveSession, sessionID); err != nil {
			logger.Error(err, "phase-guard failed to store session_id in state")
		}
	}

	if toolName == investigateTool {
		recordInteractionMode(state, inputArgs, resp, logger)
	}
}

// recordInteractionMode persists the DD-AF-011 (#1899) interaction_mode
// declared on a successful kubernaut_investigate call (failing safe to
// interactive when omitted/invalid, AC-6/SI-10) and the phase2_blocked
// checkpoint flag it implies.
func recordInteractionMode(state adksession.State, inputArgs, resp map[string]any, logger logr.Logger) {
	mode := session.InteractionModeInteractive
	if inputArgs != nil {
		if raw, ok := inputArgs["interaction_mode"].(string); ok && session.ValidInteractionMode(raw) {
			mode = raw
		}
	}
	if err := state.Set(session.StateKeyInteractionMode, mode); err != nil {
		logger.Error(err, "phase-guard failed to persist interaction mode")
	}

	// #2098 (v1.6 clone #2099): a fresh investigation must not inherit a
	// discover_workflows_succeeded flag left by a prior RR in the same chat
	// session.
	if err := state.Set(session.StateKeyDiscoverWorkflowsSucceeded, false); err != nil {
		logger.Error(err, "phase-guard failed to reset discover_workflows_succeeded state")
	}
	if err := state.Set(session.StateKeyPresentationRequired, false); err != nil {
		logger.Error(err, "phase-guard failed to reset presentation_required state")
	}
	if err := state.Set(session.StateKeyPresentationRecoveryCount, 0); err != nil {
		logger.Error(err, "phase-guard failed to reset presentation recovery count")
	}
	if err := state.Set(session.StateKeyDecisionArtifactStatus, session.DecisionArtifactNotRequired); err != nil {
		logger.Error(err, "phase-guard failed to reset decision_artifact_status state")
	}

	blocked := mode == session.InteractionModeInteractive

	// #1918: harness-enforced actionability gate. Independent of the
	// model's own reading of the RCA narrative, force phase2_blocked=true
	// when KA's structured signal says the RCA concluded no remediation is
	// warranted (the same is_actionable=false && no-workflow condition
	// investigator.go's own internal short-circuit guard already treats as
	// authoritative). This only ever tightens an autonomy grant already
	// made by the model (full_remediation/full_remediation_autonomous) --
	// it never loosens interactive mode's own blocked default, and never
	// overrides a genuinely actionable RCA.
	if rcaConcludedNotActionable(resp) {
		blocked = true
		logger.Info("phase-guard forcing phase2_blocked: RCA concluded not actionable with no workflow",
			"declared_mode", mode)
	}

	if err := state.Set(session.StateKeyPhase2Blocked, blocked); err != nil {
		logger.Error(err, "phase-guard failed to persist phase2_blocked state")
	}
}

// rcaConcludedNotActionable inspects a kubernaut_investigate response's
// nested "rca" payload (tools.InvestigateRCA, marshaled to map[string]any by
// the ADK function-tool framework) for the #1918 harness-enforced
// actionability gate. It returns true only when KA's RCA explicitly computed
// is_actionable=false AND no workflow was already identified -- mirroring
// investigator.go's own internal short-circuit guard
// (actionable=false && workflow_id=="") so AF never second-guesses a case KA
// itself would have already treated as ambiguous. A missing rca payload or a
// missing/non-bool is_actionable key (older KA versions, or no RCA at all)
// returns false: the gate must only override on a genuine computed false,
// never on absence.
func rcaConcludedNotActionable(resp map[string]any) bool {
	rcaRaw, ok := resp["rca"]
	if !ok || rcaRaw == nil {
		return false
	}
	rca, ok := rcaRaw.(map[string]any)
	if !ok {
		return false
	}
	isActionable, ok := rca["is_actionable"].(bool)
	if !ok || isActionable {
		return false
	}
	hasWorkflow, _ := rca["has_workflow"].(bool)
	return !hasWorkflow
}

// storeActiveRRID resolves the RR ID for a driver-entry tool call, preferring
// the value in resp (kubernaut_investigate returns it) and falling back to
// inputArgs (kubernaut_reconnect takes it as input but does not echo it in
// the response), then persists it into session state.
func storeActiveRRID(state adksession.State, resp, inputArgs map[string]any, logger logr.Logger) {
	rrID, ok := resp["rr_id"].(string)
	if !ok || rrID == "" {
		if inputArgs == nil {
			return
		}
		rrID, ok = inputArgs["rr_id"].(string)
		if !ok || rrID == "" {
			return
		}
	}
	if err := state.Set(stateKeyActiveRRID, rrID); err != nil {
		logger.Error(err, "phase-guard failed to store rr_id in state")
	}
}

// clearDriverSessionState resets the driver-active flag and the stashed
// rr_id/session_id after a successful session-terminal tool call (#1912).
// Pre-fix, phaseGuardAfter only cleared the ActiveContextRegistry entry on
// the isTerminal branch, leaving stateKeyDriverActive stuck true. Since
// session.NeedsReinvocationCtx (reinvoke.go) treats a true driverActive as
// "investigation still active" regardless of whether any DD-AF-011 (#1899)
// checkpoint flag remained blocked, that stale flag could incorrectly
// nudge reinvocation on a later text-only turn in the same chat session,
// resurrecting a driver session the user had already ended.
func clearDriverSessionState(ctx agent.Context) {
	state := ctx.State()
	if state == nil {
		return
	}
	logger := logr.FromContextOrDiscard(ctx)
	if err := state.Set(stateKeyDriverActive, false); err != nil {
		logger.Error(err, "phase-guard failed to clear driver state")
	}
	if err := state.Set(stateKeyActiveRRID, ""); err != nil {
		logger.Error(err, "phase-guard failed to clear active rr_id state")
	}
	if err := state.Set(stateKeyActiveSession, ""); err != nil {
		logger.Error(err, "phase-guard failed to clear active session state")
	}
	// #2817: clear the replay marker symmetrically, so a later session in
	// the same chat cannot inherit stale replay blanking behavior.
	if err := state.Set(session.StateKeyGroundedReplay, false); err != nil {
		logger.Error(err, "phase-guard failed to clear grounded replay state")
	}
	// #2817 round 2 (impl-review F2): clear the reconnection arm AND its
	// rr_id stash too. A stale arm surviving the terminal tool could, on a
	// later kubernaut_reconnect (which does not rewrite the stash — only
	// kubernaut_investigate does) plus a discovery with no resolvable
	// rr_id, ground a conversation whose handback was for a different RR.
	// Symmetric with the GroundedReplay clear above.
	if err := state.Set(session.StateKeyReplayReconnected, false); err != nil {
		logger.Error(err, "phase-guard failed to clear replay reconnected state")
	}
	if err := state.Set(session.StateKeyReplayReconnectedRRID, ""); err != nil {
		logger.Error(err, "phase-guard failed to clear replay reconnected rr_id state")
	}
}

// syncActiveContextRegistry sets or clears the per-user ActiveContextRegistry
// entry after a successful driver-entry or session-terminal tool call.
func syncActiveContextRegistry(registry *launcher.ActiveContextRegistry, ctx agent.Context, isEntry, isTerminal bool) {
	if registry == nil {
		return
	}
	identity := auth.UserIdentityFromContext(ctx)
	if identity == nil || identity.Username == "" {
		return
	}
	switch {
	case isEntry:
		registry.Set(identity.Username, ctx.SessionID())
	case isTerminal:
		registry.Clear(identity.Username)
	}
}

// interactionModeFromState reads the DD-AF-011 (#1899) interaction mode
// persisted by a prior kubernaut_investigate success, failing safe to
// InteractionModeInteractive when unset or invalid (AC-6, SI-10).
func interactionModeFromState(state adksession.State) string {
	if state == nil {
		return session.InteractionModeInteractive
	}
	v, err := state.Get(session.StateKeyInteractionMode)
	if err != nil {
		return session.InteractionModeInteractive
	}
	s, ok := v.(string)
	if !ok || !session.ValidInteractionMode(s) {
		return session.InteractionModeInteractive
	}
	return s
}

// investigateHasGroundedContent reports whether a kubernaut_investigate
// response carries real RCA content the model may legitimately summarize in
// present_decision, as opposed to a rejection, failure, or empty result that
// must never be dressed up with invented findings (#2047, main clone of
// #2023). isSuccess is passed in (rather than recomputed) so this matches
// the exact success determination already made above in the caller.
//
// "session_active" is deliberately excluded from groundedness even though
// it is a legitimate different-user state with status-only guidance (#1922):
// the CALLING agent still has no fresh RCA of its own to report, so
// present_decision must not fabricate one on its behalf.
//
// Hardening beyond the original #2047 gate (#2071, forward-port of
// release/v1.5's #2034): a summary/rca can be syntactically present yet
// still not trustworthy when KA's own #1096 shadow-agent full-context
// grounding review flagged this investigation as not aligned (reasoning
// drift, unsupported conclusions, or distributed prompt-injection influence
// -- see internal/kubernautagent/alignment/prompt/grounding.go). That
// verdict is already computed and streamed to AF today
// (EventTypeAlignmentVerdict) but was previously only surfaced as a
// human-facing SSE notification (launcher.MetaTypeAlignmentCheckFailed);
// this treats it as a groundedness input too, closing embellishment cases
// KA's own reviewer already caught. Only takes effect when a deployment has
// ai.alignmentCheck enabled -- alignment_verdict is absent otherwise, so
// this is additive, never a behavior change for deployments that leave the
// shadow review off.
func investigateHasGroundedContent(resp map[string]any, isSuccess bool) bool {
	if !isSuccess || resp == nil {
		return false
	}
	if status, _ := resp["status"].(string); status == "unmanaged" || status == "session_active" {
		return false
	}
	if verdict, ok := resp["alignment_verdict"].(map[string]any); ok {
		if result, _ := verdict["result"].(string); result != "" && result != "aligned" {
			return false
		}
	}
	if summary, _ := resp["summary"].(string); strings.TrimSpace(summary) != "" {
		return true
	}
	if rca, ok := resp["rca"]; ok && rca != nil {
		return true
	}
	return false
}

// decodeInvestigateRCA converts a kubernaut_investigate response's "rca"
// value (map[string]any, per the ADK AfterToolCallback's untyped resp
// contract) into the same tools.InvestigateRCA type ka_investigate_mcp.go
// constructs it from, so callers work with named, typed fields (Severity,
// Provisional, ...) instead of probing map keys by hand. Returns nil when v
// isn't a non-empty map or fails to decode.
func decodeInvestigateRCA(v any) *tools.InvestigateRCA {
	raw, ok := v.(map[string]any)
	if !ok || len(raw) == 0 {
		return nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var rca tools.InvestigateRCA
	if err := json.Unmarshal(b, &rca); err != nil {
		return nil
	}
	return &rca
}

// canonicalGroundedRCA converts KA's InvestigateRCA (tools package, KA's own
// wire-format field names total_tool_calls/total_llm_turns) into
// present_decision's RCAData shape (tools package, tool_calls_count/
// llm_turns) -- the two have always used different names for these two
// fields since InvestigateRCA mirrors KA's EventTypeComplete payload (a
// contract this package doesn't own) while RCAData is AF's own LLM-facing
// present_decision schema; renaming them is unavoidable however it's
// expressed, so this is done via explicit field assignment rather than a
// generic map copy. rca_summary/is_actionable/has_workflow/provisional have
// no slot in RCAData and are intentionally dropped. Returns nil when rca is
// nil or carries no severity at all, so callers can distinguish "nothing to
// pass through" from "pass through an empty object".
// Returns a plain map[string]any, NOT a *tools.RCAData struct pointer
// (#2110, v1.6 clone #2111): the returned value is assigned directly into
// enforceGroundingGuard's args["rca"] (a map[string]any), which ADK's own
// part_converter.go/EventBridge.EmitArtifact later hands to a2a-go as an
// a2a.DataPart.Data payload. a2a-go's task manager gob-encodes every SSE
// artifact for its deep-copy fan-out to subscriber goroutines
// (internal/utils/utils.go's DeepCopy), and encoding/gob requires any
// concrete type stored behind an interface{} to be gob.Register'd first --
// tools.RCAData is never registered anywhere in this repo, so returning it
// by struct pointer crashed every grounded kubernaut_present_decision call
// in production with "gob: type not registered for interface:
// tools.RCAData". map[string]any IS safe here: a2a-go's own
// internal/taskstore/store.go registers it (and []any) at init(), and that
// package is already transitively imported via pkg/apifrontend/launcher's
// own use of a2a-go types.
func canonicalGroundedRCA(rca *tools.InvestigateRCA) map[string]any {
	if rca == nil || rca.Severity == "" {
		return nil
	}
	data := map[string]any{
		"severity":          rca.Severity,
		"causal_chain":      rca.CausalChain,
		"target":            rca.Target,
		"tool_calls_count":  rca.TotalToolCalls,
		"llm_turns":         rca.TotalLLMTurns,
		"prompt_tokens":     rca.PromptTokens,
		"completion_tokens": rca.CompletionTokens,
		"total_tokens":      rca.TotalTokens,
	}
	if rca.Confidence != nil {
		data["confidence"] = *rca.Confidence
	}
	return data
}

// substituteGroundedRCA implements the #2071 (forward-port of release/v1.5's
// #2034) hardening enforceGroundingGuard applies on its grounded path: it
// deterministically overwrites args["rca"] with the exact structured facts
// (severity/confidence/causal_chain/target/tool_calls_count/llm_turns) KA's
// kubernaut_investigate response reported (session.StateKeyGroundedRCA),
// rather than trusting the LLM's own transcription of those same facts into
// present_decision. This closes a narrower gap than the grounded/ungrounded
// gate above: a technically-grounded session where the model still alters a
// number or claim while copying it.
//
// args["rca"] is left untouched -- still whatever the LLM supplied -- when
// KA reported no structured rca at all (nothing authoritative to
// substitute), or, per #2071's forward-port of release/v1.5's #2068, when
// the only "rca" available is AF's own Provisional severity-triage guess
// rather than a genuine KA finding (session.StateKeyGroundedRCA is never
// populated with a Provisional rca in the first place; see
// recordInvestigateGroundingState). In that fallback case, tool_calls_count/
// llm_turns are still backfilled to an honest zero (#2073/#2074): they are
// no longer schema-required (ka_tools.go RCAData omitempty), but the LLM is
// still never instructed how to compute them, so leaving whatever value it
// invented would let a fabricated-looking count reach the AU-3 structured
// artifact. severity/confidence/causal_chain/target remain LLM-authored in
// this fallback case -- unlike the two bookkeeping fields, there is
// genuinely nothing authoritative in AF's state to substitute for them.
func substituteGroundedRCA(state adksession.State, args map[string]any) {
	// canonicalSubstituted tracks whether the branch below fully replaced
	// args["rca"] with KA's own authoritative facts, as opposed to the
	// zero-backfill branch further down still needing to run. Tracked via
	// an explicit bool rather than a type assertion on args["rca"] (#2110,
	// v1.6 clone #2111): canonicalGroundedRCA now returns map[string]any
	// (not *tools.RCAData -- a raw struct pointer here crashed a2a-go's
	// real task-manager gob DeepCopy in production, "gob: type not
	// registered for interface: tools.RCAData"), so both branches produce
	// the same concrete type and are no longer distinguishable by Go type
	// alone.
	canonicalSubstituted := false
	if v, err := state.Get(session.StateKeyGroundedRCA); err == nil {
		if rca, ok := v.(*tools.InvestigateRCA); ok {
			if canonical := canonicalGroundedRCA(rca); canonical != nil {
				// Severity is inserted only into the server-built artifact. The
				// LLM-facing RCAData schema deliberately has no severity property.
				delete(canonical, "severity")
				args["rca"] = canonical
				canonicalSubstituted = true
			}
		}
	}
	if !canonicalSubstituted {
		if rcaMap, ok := args["rca"].(map[string]any); ok {
			delete(rcaMap, "severity")
			delete(rcaMap, "provisional")
			rcaMap["tool_calls_count"] = 0
			rcaMap["llm_turns"] = 0
			// #2387 tokens: same honest-zero rule as the two bookkeeping
			// fields above — never let an invented token count through.
			rcaMap["prompt_tokens"] = 0
			rcaMap["completion_tokens"] = 0
			rcaMap["total_tokens"] = 0
		}
	}
}

// sanitizePresentDecisionResponse is an AfterModelCallback (registered in
// root.go's AfterModelCallbacks) that applies enforceGroundingGuard's
// grounding sanitization directly to the model's own raw
// kubernaut_present_decision FunctionCall.Args, in place, immediately after
// the model responds -- BEFORE ADK finalizes and yields that response as an
// SSE event.
//
// #2105-regression (v1.6 clone #2106; E2E-AF-1396-001: ToolCallsCount 19
// instead of the grounded 0): part_converter.go's emitDecisionEvent builds
// the AU-3 decision artifact straight from this same FunctionCall (by
// reference -- google.golang.org/adk@v1.5.1/internal/llminternal/base_flow.go's
// runOneStep calls yield(modelResponseEvent, ...) at the point the model's
// turn is finalized, and only afterwards calls handleFunctionCalls, which is
// what invokes BeforeToolCallback/phaseGuardBefore). enforceGroundingGuard
// mutating args from phaseGuardBefore -- the ONLY place it ran before this
// callback existed -- therefore always ran too late to affect what the
// client had already received for that artifact; it only ever reached
// HandlePresentDecision's own FunctionResponse, which #1408 deliberately
// suppresses from the SSE stream in favor of this FunctionCall-based
// artifact. This callback closes that gap by running the identical
// sanitization at the one point in the pipeline that precedes the yield.
//
// phaseGuardBefore still also calls enforceGroundingGuard on the tool's
// execution-time args (defense-in-depth for the unblocked path, and for any
// non-SSE consumer of the tool's own FunctionResponse) -- the two calls are
// idempotent over the same underlying args map.
// Both returns below are (nil, nil), per ADK's own AfterModelCallback
// contract (google.golang.org/adk@v1.5.1/internal/llminternal/base_flow.go's
// runAfterModelCallbacks): "(nil, nil) means no override -- the original
// llmResponse/llmResponseErr flow through unchanged", as opposed to a
// generically ambiguous nil-value success/lost-error. There is nothing to
// sanitize when the model itself errored or returned no content (first
// return), and the loop above already did its job by mutating
// llmResponse.Content.Parts[*].FunctionCall.Args in place -- no replacement
// response object is needed (second return).
func sanitizePresentDecisionResponse(ctx agent.Context, llmResponse *model.LLMResponse, llmResponseErr error) (*model.LLMResponse, error) {
	if llmResponseErr != nil || llmResponse == nil || llmResponse.Content == nil {
		return nil, nil //nolint:nilerr,nilnil // see doc comment above: not an error path, ADK's own "no override" sentinel
	}
	for _, part := range llmResponse.Content.Parts {
		if part == nil || part.FunctionCall == nil || part.FunctionCall.Name != presentDecisionTool {
			continue
		}
		if part.FunctionCall.Args == nil {
			part.FunctionCall.Args = map[string]any{}
		}
		enforceGroundingGuard(ctx, part.FunctionCall.Args)
	}
	return nil, nil //nolint:nilnil // see doc comment above: ADK's own "no override" sentinel, not an ambiguous nil-value success
}

// enforceGroundingGuard implements #2047's (main clone of #2023) harness-side
// fabrication guard. Immediately before kubernaut_present_decision executes,
// it checks whether the most recent kubernaut_investigate call (tracked via
// session.StateKeyGroundedContentAvailable in the after-callback above)
// produced real, groundable content. When it did not -- including the
// fail-closed default when the state key was never set at all, e.g.
// present_decision called without any prior investigate -- this overwrites
// args["summary"], args["rca"], and args["options"] in place with a fixed,
// honest "no data" payload, mirroring #2025's own safe-default posture.
//
// This deliberately mutates args rather than short-circuiting the call: the
// AU-3 structured-artifact mandate (#1408) requires present_decision to
// still run and emit an investigation_summary artifact in every scenario --
// only a fabricated narrative is blocked here, never the artifact itself.
//
// Hardening beyond the original #2047 gate (#2071, forward-port of
// release/v1.5's #2034): even when grounded, args["rca"] is deterministically
// overwritten with the exact structured facts KA's kubernaut_investigate
// response reported, rather than trusting the LLM's own transcription of
// those same facts into present_decision -- see substituteGroundedRCA.
//
// #2105 (v1.6 clone #2106): takes agent.Context (rather than
// agent.Context) so the identical sanitization can run from both this
// function's original BeforeToolCallback call site (phaseGuardBefore) and
// sanitizePresentDecisionResponse's AfterModelCallback call site above --
// agent.Context is the narrower interface both ADK callback types
// satisfy (State() is all this function needs).
func enforceGroundingGuard(ctx agent.Context, args map[string]any) {
	if args == nil {
		return
	}
	// DD-KA-2496: never let model-authored selection/rejection metadata reach
	// execution-time schema validation or the FunctionCall artifact converter.
	delete(args, "selected_workflow")
	delete(args, "selection_assessment")
	state := ctx.State()
	if state == nil {
		return
	}
	restoreDecisionRCAClassification(ctx, state)
	restoreDecisionSelectionContext(ctx, state)
	// #2909 (BR-INTERACTIVE-013): ground rr_id before either branch so the
	// identity marker is server-owned on both the grounded and the honest
	// no-data path -- the stored FunctionCall args (what the transcript
	// read projects as approval_ref) must never carry the model's ambient
	// hint unverified. See groundPresentDecisionRRID.
	groundPresentDecisionRRID(state, args, logr.FromContextOrDiscard(ctx))

	grounded := false
	if v, err := state.Get(session.StateKeyGroundedContentAvailable); err == nil {
		grounded, _ = v.(bool)
	}
	if grounded {
		substituteGroundedRCA(state, args)
		// #2092 (v1.6 clone #2093): repair a JSON-double-encoded options
		// payload before ADK's schema validation runs -- see
		// repairPresentDecisionOptions' own doc comment.
		repairPresentDecisionOptions(ctx, args)
		blankReplayedOptionsWithoutDiscovery(ctx, state, args)
		return
	}

	logr.FromContextOrDiscard(ctx).Info("grounding-guard overriding present_decision content: no groundable investigation content available")
	launcher.SetDecisionSelectionContextSafe(ctx, katypes.LiveSelectionContext{})

	args["summary"] = noGroundedContentSummary
	// #1396 (ka_tools.go PresentDecisionArgs): rca is a required property in
	// present_decision's ADK-generated JSON schema -- deleting the key
	// entirely (rather than zeroing it) makes ADK's own schema validation
	// reject the call with "required: missing properties: [rca]" before it
	// ever reaches this tool's handler, silently defeating the AU-3
	// mandate this guard exists to preserve (present_decision must still
	// execute and emit its structured artifact even when ungrounded).
	args["rca"] = emptyRCAPayload
	args["options"] = []any{}
}

// groundPresentDecisionRRID implements #2909 (BR-INTERACTIVE-013,
// follow-up to #2908/#2903): present_decision's rr_id argument is an
// ambient cross-phase hint (#2364) -- tolerated for strict ADK schema
// compatibility, IGNORED by HandlePresentDecision (ka_tools.go), yet it is
// exactly what the session-transcript read projects as
// payload.approval_ref. Left as the model authored it, a hallucinated hint
// flows into the transcript unverified, and a missing hint leaves the
// approval_ref marker absent even when approval work exists.
//
// This deterministically overwrites args["rr_id"] with the session's
// server-verified RR identity -- session.StateKeyActiveRRID, persisted by
// storeActiveRRID from the kubernaut_investigate/kubernaut_reconnect
// RESPONSE (KA-owned), or, when a successful -- i.e. backend-verified --
// kubernaut_reconnect response omits it, from that call's input arg (see
// storeActiveRRID). This is the same session-state seam canonicalGroundedRCA
// substitutes RCA facts from, and the same identity
// EventBridge.SetRRContext carries. When no identity is recorded
// (no investigate/reconnect ran in this session, or a terminal tool cleared
// it), the unverified hint is REMOVED rather than passed through: no
// approval work exists, so the transcript's approval_ref must stay absent
// rather than carry a fabricated reference. This mirrors the guard's honest
// no-data posture; console#406's candidate-key + authoritative-read
// verification remains defense-in-depth for pre-change stored sessions
// (forward-only: those keep the model hint forever).
func groundPresentDecisionRRID(state adksession.State, args map[string]any, logger logr.Logger) {
	if args == nil || state == nil {
		return
	}
	// stateGet logs genuine backend failures (distinct from the benign
	// not-exist case) so a state-store fault is never silently
	// indistinguishable from "no approval work recorded" (review nit 2,
	// #2909). Fail-closed behavior is identical either way: a missing or
	// unreadable identity removes the unverified hint.
	stored, _ := stateGet(state, stateKeyActiveRRID, logger)
	rrID, _ := stored.(string)
	if rrID == "" {
		if _, present := args["rr_id"]; present {
			logger.Info("grounding-guard removed unverified rr_id hint: no server-owned RR identity in session state")
			delete(args, "rr_id")
		}
		return
	}
	if hint, _ := args["rr_id"].(string); hint != rrID {
		// Log that a replacement occurred WITHOUT retaining the rejected
		// model-authored text (CodeRabbit trivial, #2931): the hint is
		// unvalidated model output and must not reach log readers under
		// the logging system's access/retention rules.
		logger.Info("grounding-guard replaced unverified model rr_id hint with session RR identity", "rr_id", rrID)
	}
	args["rr_id"] = rrID
}

// replayGrounded reports whether the state records that this conversation's
// groundable investigate content came from a #2817 session-join replay.
func replayGrounded(state adksession.State) bool {
	if v, err := state.Get(session.StateKeyGroundedReplay); err == nil {
		b, _ := v.(bool)
		return b
	}
	return false
}

// blankReplayedOptionsWithoutDiscovery implements the #2817 review M1 rule:
// when the groundable content is a session-join REPLAY and this conversation
// never ran kubernaut_discover_workflows (no discovery result in state), any
// options the model lists are invented — the stored workflow discovery
// happened in the FIRST conversation, whose options are not in this
// conversation's context. The AU-3 artifact still emits (summary is
// replay-grounded and honest); only fabricated options are blanked. When
// this conversation did discover live, its own options pass through
// unchanged. Fails CLOSED on state-backend errors (#2817 review round-2
// minor): fabricated options passing this guard is precisely the failure
// mode it exists to stop.
func blankReplayedOptionsWithoutDiscovery(ctx agent.Context, state adksession.State, args map[string]any) {
	if !replayGrounded(state) {
		return
	}
	discovered, err := state.Get(session.StateKeyDiscoveryResult)
	if err != nil && !errors.Is(err, adksession.ErrStateKeyNotExist) {
		logr.FromContextOrDiscard(ctx).Error(err,
			"grounding-guard could not read discovery state; blanking replayed options fail-closed")
	}
	if err != nil || discovered == nil {
		logr.FromContextOrDiscard(ctx).Info("grounding-guard blanking replayed present_decision options: no live workflow discovery in this conversation",
			"reason", "session_replay_without_discovery")
		args["options"] = []any{}
	}
}

// NewPhaseGuardForTest exports the phase guard without registry for unit testing.
func NewPhaseGuardForTest() (
	func(agent.Context, tool.Tool, map[string]any) (map[string]any, error),
	func(agent.Context, tool.Tool, map[string]any, map[string]any, error) (map[string]any, error),
) {
	return newPhaseGuard(nil)
}

// NewPhaseGuardWithRegistryForTest exports the phase guard with registry for
// session continuity integration testing (BR-SESS-020).
func NewPhaseGuardWithRegistryForTest(registry *launcher.ActiveContextRegistry) (
	func(agent.Context, tool.Tool, map[string]any) (map[string]any, error),
	func(agent.Context, tool.Tool, map[string]any, map[string]any, error) (map[string]any, error),
) {
	return newPhaseGuard(registry)
}

// repairPresentDecisionOptions defensively repairs args["options"] when it
// arrives as a JSON-encoded string instead of the native array
// present_decision's schema requires (#2092): live evidence showed a model
// emitting a fully-correct options payload, just double-encoded -- the
// array serialized once, then that whole JSON blob wrapped again as a
// string value. ADK's functionTool.Run (ConvertToWithJSONSchema,
// google.golang.org/adk@v1.5.1/tool/functiontool/function.go) re-marshals
// args and validates the result against the inferred schema immediately
// after this callback returns, and a string where the schema declares
// "type: array" fails that validation before HandlePresentDecision ever
// runs -- the same "mutate args before schema validation" ordering
// enforceGroundingGuard already relies on for rca/summary/options above.
//
// Only called from the grounded branch: the ungrounded branch above already
// unconditionally overwrites options with a clean empty slice, so it can
// never carry a stringified value in the first place.
//
// Left untouched (and thus still schema-rejected, surfacing a real,
// actionable error) when the string is empty or does not parse as a JSON
// array -- this must never mask genuinely malformed input as an
// empty-but-valid payload (SI-11).
func repairPresentDecisionOptions(ctx agent.Context, args map[string]any) {
	raw, ok := args["options"].(string)
	if !ok {
		return
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return
	}
	var parsed []any
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
		logr.FromContextOrDiscard(ctx).Info(
			"present_decision options arrived as a string that is not valid JSON; leaving as-is for schema validation to reject",
			"error", err.Error())
		return
	}
	args["options"] = parsed
}
