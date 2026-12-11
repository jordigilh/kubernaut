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

// #2817 session-join replay x grounding gate (round-5 review B1): the
// same-user reconnect handback deliberately carries NO content — the
// findings live in the reconnected live session. Grounding therefore
// arrives through the discover-side writer: a successful
// kubernaut_discover_workflows run on the reconnected session flips
// grounded to true (exactly like a fresh investigation's complete-event
// summary) and present_decision's options pass; presenting BEFORE that
// discovery stays fully blanked — the #2047 fabrication guard still holds.
//
// Business requirements: BR-INTERACTIVE-010 (the handback is the allowed
// same-user reconnection), BR-AUDIT-005 (AU-3: no content without tool
// evidence). FedRAMP: AU-3. SOC2: CC7.2.

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"google.golang.org/adk/v2/agent"
	adksession "google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/session"
)

var _ = Describe("Grounding gate x session_replay handback — #2817 [BR-INTERACTIVE-010, BR-AUDIT-005] (AU-3, CC7.2)", func() {
	var (
		state       *mapState
		toolCtx     agent.Context
		beforeCB    func(agent.Context, tool.Tool, map[string]any) (map[string]any, error)
		afterCB     func(agent.Context, tool.Tool, map[string]any, map[string]any, error) (map[string]any, error)
		presentArgs map[string]any
	)

	BeforeEach(func() {
		state = newMapState()
		ctx := auth.WithUserIdentity(context.Background(), &auth.UserIdentity{
			Username: "bob", Groups: []string{"sre"},
		})
		toolCtx = statefulToolContext{
			fakeToolContext: fakeToolContext{Context: ctx},
			state:           state,
		}
		beforeCB, afterCB = NewPhaseGuardForTest()
		presentArgs = map[string]any{
			"session_id": "session-2817",
			"summary":    "Re-presented pending decision: rollback is available for this deployment.",
			"options":    []any{map[string]any{"workflow_id": "wf-restart", "name": "Restart"}},
		}
	})

	handbackResp := func() map[string]any {
		// The REAL post-pivot wire shape: the reconnect handback carries no
		// summary and no rca — only the status, session and replay marker.
		return map[string]any{
			"rr_id":      "rr-2817-replay",
			"session_id": "sess-driver-2817",
			"status":     "session_replay",
			"replay":     true,
		}
	}

	discoveryResp := func() map[string]any {
		return map[string]any{
			"workflows": []any{map[string]any{"workflow_id": "wf-restart", "name": "Restart"}},
		}
	}

	It("UT-AF-2817-005: the handback alone does NOT ground; present_decision stays fully blanked (the RCA fallback cannot re-appear)", func() {
		_, err := afterCB(toolCtx, fakeTool{name: "kubernaut_investigate"}, nil, handbackResp(), nil)
		Expect(err).NotTo(HaveOccurred())

		grounded, err := state.Get(session.StateKeyGroundedContentAvailable)
		Expect(err).NotTo(HaveOccurred())
		Expect(grounded).To(BeFalse(),
			"B1: the handback carries no content; grounding it would license a fabricated narrative")

		_, err = beforeCB(toolCtx, fakeTool{name: "kubernaut_present_decision"}, presentArgs)
		Expect(err).NotTo(HaveOccurred())
		Expect(presentArgs["summary"]).To(ContainSubstring(noGroundedContentSummary[:30]),
			"presenting before re-discovery must fall to the honest fallback")
		Expect(presentArgs["options"]).To(BeEmpty())
	})

	It("UT-AF-2817-006: a successful discover_workflows on the reconnected session grounds present_decision (options pass, summary survives)", func() {
		_, err := afterCB(toolCtx, fakeTool{name: "kubernaut_investigate"}, nil, handbackResp(), nil)
		Expect(err).NotTo(HaveOccurred())

		_, err = afterCB(toolCtx, fakeTool{name: "kubernaut_discover_workflows"}, nil, discoveryResp(), nil)
		Expect(err).NotTo(HaveOccurred())

		grounded, err := state.Get(session.StateKeyGroundedContentAvailable)
		Expect(err).NotTo(HaveOccurred())
		Expect(grounded).To(BeTrue(),
			"B1 fix: successful rediscovery on the live session is the joiner's legitimate tool evidence")

		driverActive, derr := state.Get(stateKeyDriverActive)
		Expect(derr).NotTo(HaveOccurred())
		active, _ := driverActive.(bool)
		Expect(active).To(BeTrue(), "A1: the handback conversation is the recorded driver")

		provenance, err := state.Get(session.StateKeyGroundedReplay)
		Expect(err).NotTo(HaveOccurred())
		Expect(provenance).To(BeTrue(), "provenance records the handback grounding path for traceability")

		_, err = beforeCB(toolCtx, fakeTool{name: "kubernaut_present_decision"}, presentArgs)
		Expect(err).NotTo(HaveOccurred())
		Expect(presentArgs["summary"]).To(ContainSubstring("Re-presented pending decision"),
			"after grounding rediscovery the re-presented decision survives")
		Expect(presentArgs["options"]).NotTo(BeEmpty(),
			"the options came from the successful live-session discovery, so they pass")
	})

	It("UT-AF-2817-007: discovery never grounds a NON-handback conversation — the arm flag is the writer's only trigger", func() {
		// Same conversation, but the investigate was scope-rejected (not a
		// handback), so the arm flag stays false and even a genuinely
		// successful kubernaut_discover_workflows run cannot ground.
		_, err := afterCB(toolCtx, fakeTool{name: "kubernaut_investigate"}, nil, map[string]any{
			"rr_id": "rr-2817-live", "session_id": "sess-live", "status": "unmanaged",
		}, nil)
		Expect(err).NotTo(HaveOccurred())

		_, err = afterCB(toolCtx, fakeTool{name: "kubernaut_discover_workflows"}, nil, discoveryResp(), nil)
		Expect(err).NotTo(HaveOccurred())

		armed, err := state.Get(session.StateKeyReplayReconnected)
		Expect(err).NotTo(HaveOccurred())
		Expect(armed).To(BeFalse(), "the arm flag is only set by a session_replay handback")

		grounded, err := state.Get(session.StateKeyGroundedContentAvailable)
		Expect(err).NotTo(HaveOccurred())
		Expect(grounded).To(BeFalse(),
			"the discover-side writer must never fire without the handback arm (#2047 regression pin)")

		_, err = beforeCB(toolCtx, fakeTool{name: "kubernaut_present_decision"}, presentArgs)
		Expect(err).NotTo(HaveOccurred())
		Expect(presentArgs["summary"]).To(ContainSubstring(noGroundedContentSummary[:30]),
			"a scope-rejected investigate followed by successful discovery must not ground")
	})

	It("UT-AF-2817-008: the handback IS recorded as a driver entry — the same-user reconnection re-acquired the live session (A1)", func() {
		_, err := afterCB(toolCtx, fakeTool{name: "kubernaut_investigate"}, nil, handbackResp(), nil)
		Expect(err).NotTo(HaveOccurred())

		driverActive, getErr := state.Get(stateKeyDriverActive)
		Expect(getErr).NotTo(HaveOccurred())
		active, _ := driverActive.(bool)
		Expect(active).To(BeTrue(),
			"A1: the handback conversation holds the session — discover/present must be admitted afterwards")

		rrID, getErr := state.Get(stateKeyActiveRRID)
		Expect(getErr).NotTo(HaveOccurred())
		Expect(rrID).To(Equal("rr-2817-replay"), "the driver entry stashes the handback's rr_id")

		sessID, getErr := state.Get(stateKeyActiveSession)
		Expect(getErr).NotTo(HaveOccurred())
		Expect(sessID).To(Equal("sess-driver-2817"), "the driver entry stashes the reconnected session id")
	})
	// UT-AF-2817-014 (plan A1, RED-first): the full two-layer gate walk after a
	// handback — driverActive (A1) + the genuine-turn checkpoint clear
	// (clearCheckpointFlags clears BOTH phase flags, reinvoking_runner.go:313-336,
	// invoked once per turn by reinvokingRunner.Run at :92-100) — admits the
	// discover before-callback, and successful discovery then grounds a
	// present_decision whose content passes.
	It("UT-AF-2817-014: after a handback and the genuine-turn checkpoint clear, discovery is admitted and grounds the re-presented decision", func() {
		_, err := afterCB(toolCtx, fakeTool{name: "kubernaut_investigate"}, nil, handbackResp(), nil)
		Expect(err).NotTo(HaveOccurred())

		// recordInteractionMode set Phase2Blocked=true (interactive default) for
		// a handback without interaction_mode. NEGATIVE pre-step (CR2-N4,
		// r4882241461): with the checkpoint flag still set, the discover
		// before-callback must BLOCK — it returns a non-nil result map
		// ({"error": errCheckpointBlocked}, nil error) which short-circuits
		// the actual tool call (phaseGuardBefore contract :160-164). Only
		// after the modeled genuine-turn clear (both flags, exactly as
		// clearCheckpointFlags does) is the call admitted with a nil result.
		gateArgs := map[string]any{"rr_id": "rr-2817-replay"}
		blockedResult, berr := beforeCB(toolCtx, fakeTool{name: "kubernaut_discover_workflows"}, gateArgs)
		Expect(berr).NotTo(HaveOccurred())
		Expect(blockedResult).To(Equal(map[string]any{"error": errCheckpointBlocked}),
			"with Phase2Blocked set, discovery is short-circuited by the checkpoint gate")
		Expect(gateArgs["rr_id"]).To(Equal("rr-2817-replay"),
			"the caller's args carry rr_id already, so injectStoredRRID is a no-op on this path")

		Expect(state.Set(session.StateKeyPhase2Blocked, false)).To(Succeed())
		Expect(state.Set(session.StateKeyPhase3Blocked, false)).To(Succeed())

		discoverArgs := map[string]any{"rr_id": "rr-2817-replay"}
		admittedResult, err := beforeCB(toolCtx, fakeTool{name: "kubernaut_discover_workflows"}, discoverArgs)
		Expect(err).NotTo(HaveOccurred(),
			"both gate layers open: driverActive (A1) + cleared Phase2Blocked")
		Expect(admittedResult).To(BeNil(),
			"an admitted call passthrough is (nil, nil) — no short-circuit result")

		// Successful discovery on the reconnected live session grounds.
		_, err = afterCB(toolCtx, fakeTool{name: "kubernaut_discover_workflows"}, discoverArgs, discoveryResp(), nil)
		Expect(err).NotTo(HaveOccurred())

		args := map[string]any{
			"session_id": "sess-driver-2817",
			"summary":    "Re-presented pending decision: rollback is available for this deployment.",
			"options":    []any{map[string]any{"workflow_id": "wf-restart", "name": "Restart"}},
		}
		_, err = beforeCB(toolCtx, fakeTool{name: "kubernaut_present_decision"}, args)
		Expect(err).NotTo(HaveOccurred())
		Expect(args["summary"]).To(ContainSubstring("Re-presented pending decision"),
			"the full A1+B1 chain lets the joiner re-present the grounded decision")
		Expect(args["options"]).NotTo(BeEmpty(),
			"options pass: discovery succeeded, so blankReplayedOptionsWithoutDiscovery does not blank")
	})

	// UT-AF-2817-015 (plan A2, RED-first): a TIMED-OUT discovery is not phase
	// progress — the checkpoint must early-return before every side effect, and
	// the handback must stay ungrounded. A genuine zero-workflow discovery still
	// grounds (the joiner performed the call). The UT also pins the
	// completion-recovery delta: pre-fix the timeout persisted an EMPTY
	// discovery that discoveryFromState would read; post-fix it stays nil (the
	// designed "no discovery" shape) — do not "fix" it back.
	It("UT-AF-2817-015: a timed-out discovery does not ground the handback and leaves no discovery state; a zero-workflow discovery still grounds", func() {
		_, err := afterCB(toolCtx, fakeTool{name: "kubernaut_investigate"}, nil, handbackResp(), nil)
		Expect(err).NotTo(HaveOccurred())

		timedOutDiscovery := map[string]any{
			"workflows": []any{}, "count": int64(0), "timed_out": true,
		}
		_, err = afterCB(toolCtx, fakeTool{name: "kubernaut_discover_workflows"}, nil, timedOutDiscovery, nil)
		Expect(err).NotTo(HaveOccurred())

		grounded, err := state.Get(session.StateKeyGroundedContentAvailable)
		Expect(err).NotTo(HaveOccurred())
		Expect(grounded).To(BeFalse(), "A2: a timed-out discovery is not grounding evidence")

		succeeded, err := state.Get(session.StateKeyDiscoverWorkflowsSucceeded)
		Expect(err).NotTo(HaveOccurred())
		Expect(succeeded).To(BeFalse(), "A2: a timeout is not a successful discovery (#2098 ordering stays blocked)")

		result, rerr := state.Get(session.StateKeyDiscoveryResult)
		if rerr == nil {
			Expect(result).To(BeNil(), "A2: no empty-discovery persistence — discoveryFromState reads nil, not a fake empty result")
		} else {
			Expect(rerr).To(MatchError(adksession.ErrStateKeyNotExist), "A2: the discovery-result key is never written on a timeout")
		}

		armed, err := state.Get(session.StateKeyReplayReconnected)
		Expect(err).NotTo(HaveOccurred())
		Expect(armed).To(BeTrue(), "A2: the reconnection arm survives a timeout — the genuine retry can still ground")

		presentArgs := map[string]any{"session_id": "sess-driver-2817", "summary": "x", "options": []any{}}
		_, err = beforeCB(toolCtx, fakeTool{name: "kubernaut_present_decision"}, presentArgs)
		Expect(err).NotTo(HaveOccurred())
		Expect(presentArgs["summary"]).To(ContainSubstring(noGroundedContentSummary[:30]),
			"presenting after a timed-out rediscovery falls to the honest fallback")

		By("A genuine zero-workflow discovery still grounds")
		zeroWorkflows := map[string]any{"workflows": []any{}, "count": int64(0)}
		_, err = afterCB(toolCtx, fakeTool{name: "kubernaut_discover_workflows"}, nil, zeroWorkflows, nil)
		Expect(err).NotTo(HaveOccurred())
		g2, err := state.Get(session.StateKeyGroundedContentAvailable)
		Expect(err).NotTo(HaveOccurred())
		Expect(g2).To(BeTrue(), "a genuine zero-workflow discovery is legitimate evidence — it grounds")
	}) // UT-AF-2817-016 (#2817 round 2, CodeRabbit r4882241469): the
	// discover-side grounding writer is BOUND to the reconnected RR. A
	// successful discovery of a DIFFERENT rr_id while the handback arm is
	// set does NOT ground (real tool evidence about another RR must not
	// unlock this conversation's present_decision), and the arm STAYS
	// armed so the genuine rediscovery of the right RR can still ground.
	It("UT-AF-2817-016: a discovery of a different RR does not ground the handback, and the arm survives for the genuine rediscovery", func() {
		_, err := afterCB(toolCtx, fakeTool{name: "kubernaut_investigate"}, nil, handbackResp(), nil)
		Expect(err).NotTo(HaveOccurred())

		By("Discovering a DIFFERENT RR while armed: no grounding, arm kept, response overridden")
		otherArgs := map[string]any{"rr_id": "rr-someone-else"}
		override16, err16 := afterCB(toolCtx, fakeTool{name: "kubernaut_discover_workflows"}, otherArgs, discoveryResp(), nil)
		Expect(err16).NotTo(HaveOccurred())
		Expect(override16).To(Equal(map[string]any{"error": errReplayDiscoveryMismatch}),
			"#2817 round 5: the mismatched discovery's RESPONSE is replaced — the model never sees the foreign workflows")
		grounded, gerr := state.Get(session.StateKeyGroundedContentAvailable)
		Expect(gerr).NotTo(HaveOccurred())
		Expect(grounded).To(BeFalse(),
			"a discovery of another RR is not this conversation's grounding evidence")
		armed, aerr := state.Get(session.StateKeyReplayReconnected)
		Expect(aerr).NotTo(HaveOccurred())
		Expect(armed).To(BeTrue(), "the arm survives the mismatch — the genuine retry can still ground")

		By("The mismatched discovery writes NOTHING (round-3 checkpoint identity guard, r4882943745)")
		// (a) DiscoverWorkflowsSucceeded exists as FALSE (recordInteractionMode
		// pre-set it at the handback) and must STAY false.
		succeeded, serr16 := state.Get(session.StateKeyDiscoverWorkflowsSucceeded)
		Expect(serr16).NotTo(HaveOccurred())
		Expect(succeeded).To(BeFalse(),
			"the mismatched discovery must not flip the #2098 ordering flag")
		// (b) DiscoveryResult carries NO foreign result — its sole writer is
		// the checkpoint; the round-5 handback clear leaves the key nil (or
		// absent on a fresh session — both shapes prove nothing was written
		// by the mismatched call).
		drVal, drErr := state.Get(session.StateKeyDiscoveryResult)
		if drErr != nil {
			Expect(drErr).To(MatchError(adksession.ErrStateKeyNotExist),
				"the mismatched discovery must not persist a DiscoveryResult")
		} else {
			Expect(drVal).To(BeNil(),
				"the mismatched discovery must not persist a DiscoveryResult (nil after the handback clear)")
		}
		// (c) Phase3Blocked is ABSENT — nothing else in this flow writes it,
		// so its absence is the guard's PLACEMENT PROOF: the return happens
		// before the FIRST checkpoint write (phase_guard.go :657), covering
		// the partial-write regression UT-018's equality checks cannot catch.
		_, p3Err := state.Get(session.StateKeyPhase3Blocked)
		Expect(p3Err).To(MatchError(adksession.ErrStateKeyNotExist),
			"the guard returns before the first checkpoint write")

		By("The genuine rediscovery of the handback RR grounds")
		rightArgs := map[string]any{"rr_id": "rr-2817-replay"}
		_, err = afterCB(toolCtx, fakeTool{name: "kubernaut_discover_workflows"}, rightArgs, discoveryResp(), nil)
		Expect(err).NotTo(HaveOccurred())
		grounded2, g2err := state.Get(session.StateKeyGroundedContentAvailable)
		Expect(g2err).NotTo(HaveOccurred())
		Expect(grounded2).To(BeTrue(),
			"the matching rediscovery is the reconnected session's legitimate tool evidence")
	})

	// UT-AF-2817-017 (impl-review F2): a session-terminal tool clears the
	// reconnection arm AND its rr_id stash, so a later reconnect in the same
	// chat (which does NOT rewrite the stash — only kubernaut_investigate
	// does) cannot inherit a stale arm and ground on an unbound discovery.
	It("UT-AF-2817-017: a terminal tool clears the replay arm and its rr_id stash", func() {
		_, err := afterCB(toolCtx, fakeTool{name: "kubernaut_investigate"}, nil, handbackResp(), nil)
		Expect(err).NotTo(HaveOccurred())
		armed, aerr := state.Get(session.StateKeyReplayReconnected)
		Expect(aerr).NotTo(HaveOccurred())
		Expect(armed).To(BeTrue())
		_, err = afterCB(toolCtx, fakeTool{name: "kubernaut_complete_no_action"}, nil, map[string]any{}, nil)
		Expect(err).NotTo(HaveOccurred())

		armed2, a2err := state.Get(session.StateKeyReplayReconnected)
		Expect(a2err).NotTo(HaveOccurred())
		Expect(armed2).To(BeFalse(), "the terminal tool consumes the reconnection arm")
		stash, serr := state.Get(session.StateKeyReplayReconnectedRRID)
		Expect(serr).NotTo(HaveOccurred())
		Expect(stash).To(Equal(""), "the rr_id stash is cleared with the arm")
	})

	// UT-AF-2817-018 (#2817 round 3, CodeRabbit r4882943745): the CHECKPOINT
	// is bound to the conversation's replay identity even AFTER the initial
	// grounding consumed the arm. Following a grounded rediscovery of RR A, a
	// discovery of a DIFFERENT RR B must not replace the selection context,
	// DiscoveryResult, or phase state — B-derived options must never flow
	// into a decision presented for A.
	It("UT-AF-2817-018: after grounded rediscovery, a mismatched discovery leaves the checkpoint unchanged", func() {
		_, err := afterCB(toolCtx, fakeTool{name: "kubernaut_investigate"}, nil, handbackResp(), nil)
		Expect(err).NotTo(HaveOccurred())
		rightArgs := map[string]any{"rr_id": "rr-2817-replay"}
		_, err = afterCB(toolCtx, fakeTool{name: "kubernaut_discover_workflows"}, rightArgs, discoveryResp(), nil)
		Expect(err).NotTo(HaveOccurred())
		grounded, gerr := state.Get(session.StateKeyGroundedContentAvailable)
		Expect(gerr).NotTo(HaveOccurred())
		Expect(grounded).To(BeTrue(), "the matching rediscovery grounds and consumes the arm")
		persisted, perr := state.Get(session.StateKeyDiscoveryResult)
		Expect(perr).NotTo(HaveOccurred())
		succeeded, serr2 := state.Get(session.StateKeyDiscoverWorkflowsSucceeded)
		Expect(serr2).NotTo(HaveOccurred())
		Expect(succeeded).To(BeTrue())

		By("Discovering a DIFFERENT RR after grounding: every checkpoint write is skipped")
		foreign := discoveryResp()
		foreign["rr_id"] = "rr-someone-else"
		override18, err18 := afterCB(toolCtx, fakeTool{name: "kubernaut_discover_workflows"}, map[string]any{"rr_id": "rr-someone-else"}, foreign, nil)
		Expect(err18).NotTo(HaveOccurred())
		Expect(override18).To(Equal(map[string]any{"error": errReplayDiscoveryMismatch}),
			"#2817 round 5: on the grounded path too, the foreign response is overridden")
		persisted2, p2err := state.Get(session.StateKeyDiscoveryResult)
		Expect(p2err).NotTo(HaveOccurred())
		Expect(persisted2).To(Equal(persisted),
			"the foreign rediscovery must not replace the grounded conversation's DiscoveryResult")
		grounded2, g2err := state.Get(session.StateKeyGroundedContentAvailable)
		Expect(g2err).NotTo(HaveOccurred())
		Expect(grounded2).To(BeTrue(), "grounding for the original RR survives the foreign discovery")

		By("A repeating MATCHING rediscovery still updates the checkpoint (no lockout)")
		matched := discoveryResp()
		matched["count"] = int64(7)
		_, err = afterCB(toolCtx, fakeTool{name: "kubernaut_discover_workflows"}, map[string]any{"rr_id": "rr-2817-replay"}, matched, nil)
		Expect(err).NotTo(HaveOccurred())
		persisted3, p3err := state.Get(session.StateKeyDiscoveryResult)
		Expect(p3err).NotTo(HaveOccurred())
		Expect(persisted3).To(Equal(matched), "a matching rediscovery writes its result normally")
	}) // UT-AF-2817-019 (#2817 round 4, CodeRabbit r4888383104): a MISMATCHED
	// discover_workflows is rejected BEFORE it runs in a replay-governed
	// conversation — the model never sees the foreign RR's workflow list.
	// Matching, injected (omitted-id) and re-targeted discoveries stay
	// admitted; a both-mismatched-and-blocked call returns errCheckpointBlocked
	// (the UT-014 contract has priority — plan-review F2 ordering).
	It("UT-AF-2817-019: a mismatched discovery is short-circuited before the tool runs; matching, injected and re-targeted discovers are admitted", func() {
		_, err := afterCB(toolCtx, fakeTool{name: "kubernaut_investigate"}, nil, handbackResp(), nil)
		Expect(err).NotTo(HaveOccurred())
		// Post-handback default: Phase2Blocked=true (recordInteractionMode).

		By("Mismatched with the checkpoint flag still set: errCheckpointBlocked wins (F2 ordering)")
		blockedRes, berr := beforeCB(toolCtx, fakeTool{name: "kubernaut_discover_workflows"}, map[string]any{"rr_id": "rr-someone-else"})
		Expect(berr).NotTo(HaveOccurred())
		Expect(blockedRes).To(Equal(map[string]any{"error": errCheckpointBlocked}),
			"the checkpoint flag dominates the replay mismatch (a blocked call never executes)")

		// Model the genuine user turn's checkpoint clear (clearCheckpointFlags
		// semantics) before the admission cases.
		Expect(state.Set(session.StateKeyPhase2Blocked, false)).To(Succeed())
		Expect(state.Set(session.StateKeyPhase3Blocked, false)).To(Succeed())

		By("Mismatched after the clear: short-circuited with errReplayDiscoveryMismatch, nil error")
		res, rerr := beforeCB(toolCtx, fakeTool{name: "kubernaut_discover_workflows"}, map[string]any{"rr_id": "rr-someone-else"})
		Expect(rerr).NotTo(HaveOccurred())
		Expect(res).To(Equal(map[string]any{"error": errReplayDiscoveryMismatch}),
			"the foreign discovery never runs; the model is directed to kubernaut_investigate")

		By("Matching rr_id: admitted ((nil, nil))")
		resM, Merr := beforeCB(toolCtx, fakeTool{name: "kubernaut_discover_workflows"}, map[string]any{"rr_id": "rr-2817-replay"})
		Expect(Merr).NotTo(HaveOccurred())
		Expect(resM).To(BeNil())

		By("Omitted rr_id: the stored-id injection makes it matching — admitted, and grounds")
		omitted := map[string]any{}
		resO, Oerr := beforeCB(toolCtx, fakeTool{name: "kubernaut_discover_workflows"}, omitted)
		Expect(Oerr).NotTo(HaveOccurred())
		Expect(resO).To(BeNil(), "the injected handback rr_id matches the stash")
		Expect(omitted["rr_id"]).To(Equal("rr-2817-replay"))
		_, gerr19 := afterCB(toolCtx, fakeTool{name: "kubernaut_discover_workflows"}, omitted, discoveryResp(), nil)
		Expect(gerr19).NotTo(HaveOccurred())
		grounded19, gg := state.Get(session.StateKeyGroundedContentAvailable)
		Expect(gg).NotTo(HaveOccurred())
		Expect(grounded19).To(BeTrue(), "the injected-id rediscovery grounds")

		By("Re-targeted via a genuine investigate: the stash rewrites and the foreign discovery is admitted (guard inert)")
		_, ierr := afterCB(toolCtx, fakeTool{name: "kubernaut_investigate"}, map[string]any{"rr_id": "rr-2817-replay"},
			map[string]any{"rr_id": "rr-2817-replay", "session_id": "sess-driver-2817", "status": "investigation_started"}, nil)
		Expect(ierr).NotTo(HaveOccurred())
		// The genuine investigate re-armed Phase2Blocked (interactive default);
		// model the genuine user turn's clear once more before the admission probe.
		Expect(state.Set(session.StateKeyPhase2Blocked, false)).To(Succeed())
		Expect(state.Set(session.StateKeyPhase3Blocked, false)).To(Succeed())
		resF, Ferr := beforeCB(toolCtx, fakeTool{name: "kubernaut_discover_workflows"}, map[string]any{"rr_id": "rr-someone-else"})
		Expect(Ferr).NotTo(HaveOccurred())
		Expect(resF).To(BeNil(),
			"a non-handback investigate rewrote the stash to empty — the model may discover any RR it investigates")
	})

	// UT-AF-2817-020 (#2817 round 4, plan-review F1c): the cross-RR reconnect
	// corner. A bare kubernaut_reconnect(B) rewrites StateKeyActiveRRID
	// without rewriting the handback stash — a driver-entry tool, so the
	// after-callback carries it — and the model's next omitted-id discovery
	// gets B injected. The before-callback must short-circuit it with
	// errReplayDiscoveryMismatch: cross-RR reconnect is a misuse (reconnect
	// requires the same driver session) and letting discover(B) run here is
	// the very foreign-options leak this round closes.
	It("UT-AF-2817-020: after a cross-RR reconnect, the injected-id mismatch discovery is short-circuited", func() {
		_, err := afterCB(toolCtx, fakeTool{name: "kubernaut_investigate"}, nil, handbackResp(), nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(state.Set(session.StateKeyPhase2Blocked, false)).To(Succeed())
		Expect(state.Set(session.StateKeyPhase3Blocked, false)).To(Succeed())

		_, rerr := afterCB(toolCtx, fakeTool{name: "kubernaut_reconnect"}, map[string]any{"rr_id": "rr-other-driver"},
			map[string]any{"session_id": "sess-driver-2817"}, nil)
		Expect(rerr).NotTo(HaveOccurred())
		active, aerr := state.Get(stateKeyActiveRRID)
		Expect(aerr).NotTo(HaveOccurred())
		Expect(active).To(Equal("rr-other-driver"),
			"the bare reconnect rewrote the active rr_id (the reconnect corner)")

		omitted := map[string]any{}
		res, berr := beforeCB(toolCtx, fakeTool{name: "kubernaut_discover_workflows"}, omitted)
		Expect(berr).NotTo(HaveOccurred())
		Expect(res).To(Equal(map[string]any{"error": errReplayDiscoveryMismatch}),
			"the injected RECONNECT target mismatches the handback stash: the discovery is rejected, not leaked")
		stash, serr := state.Get(session.StateKeyReplayReconnectedRRID)
		Expect(serr).NotTo(HaveOccurred())
		Expect(stash).To(Equal("rr-2817-replay"),
			"the stash still names the handback RR — the reconnect did not rebind the replay identity")
	}) // UT-AF-2817-021 (#2817 round 5, CodeRabbit r4890374714): the RACE shape.
	// ADK runs one model response's tool calls concurrently, so a discover(B)
	// emitted beside an investigate(A) can be admitted by the before-callback
	// (conversation not yet replay-governed) and deliver its response after
	// the handback armed the conversation. The after-callback revalidates
	// against CURRENT state and OVERRIDES the mismatched response with the
	// same rejection map the before-callback produces. Both replay-governed
	// morphs (armed, replay-grounded) covered; matching passes unchanged.
	It("UT-AF-2817-021: the discovery after-callback overrides a mismatched response under current replay state", func() {
		By("Armed path: the foreign discovery's response is replaced")
		_, err := afterCB(toolCtx, fakeTool{name: "kubernaut_investigate"}, nil, handbackResp(), nil)
		Expect(err).NotTo(HaveOccurred())
		ovr, aerr := afterCB(toolCtx, fakeTool{name: "kubernaut_discover_workflows"},
			map[string]any{"rr_id": "rr-someone-else"}, discoveryResp(), nil)
		Expect(aerr).NotTo(HaveOccurred())
		Expect(ovr).To(Equal(map[string]any{"error": errReplayDiscoveryMismatch}),
			"the race's foreign workflow list never reaches the model on the armed path")

		By("Grounded path: after a matching grounded rediscovery, the foreign response is replaced too")
		match, merr := afterCB(toolCtx, fakeTool{name: "kubernaut_discover_workflows"},
			map[string]any{"rr_id": "rr-2817-replay"}, discoveryResp(), nil)
		Expect(merr).NotTo(HaveOccurred())
		Expect(match).To(BeNil(), "the matching discovery passes through unchanged")
		ovr2, aerr2 := afterCB(toolCtx, fakeTool{name: "kubernaut_discover_workflows"},
			map[string]any{"rr_id": "rr-someone-else"}, discoveryResp(), nil)
		Expect(aerr2).NotTo(HaveOccurred())
		Expect(ovr2).To(Equal(map[string]any{"error": errReplayDiscoveryMismatch}),
			"the race's foreign workflow list never reaches the model on the grounded path")

		By("A non-replay conversation is untouched: no override, no error")
		_, ierr := afterCB(toolCtx, fakeTool{name: "kubernaut_investigate"}, map[string]any{"rr_id": "rr-2817-replay"},
			map[string]any{"rr_id": "rr-2817-replay", "session_id": "sess-driver-2817", "status": "investigation_started"}, nil)
		Expect(ierr).NotTo(HaveOccurred())
		pass, perr := afterCB(toolCtx, fakeTool{name: "kubernaut_discover_workflows"},
			map[string]any{"rr_id": "rr-someone-else"}, discoveryResp(), nil)
		Expect(perr).NotTo(HaveOccurred())
		Expect(pass).To(BeNil(),
			"a non-handback investigate rewrote the stash to empty — foreign discovery responses pass with no override")
	})

	// UT-AF-2817-022 (#2817 round 5, plan-review minor-2a/2b): a discovery of
	// another RR that completed BEFORE the handback left its
	// StateKeyDiscoveryResult in state; the completion coordinator pairs that
	// key with the ACTIVE rr_id in recovery artifacts, so B's options could
	// ride an artifact tagged to A. The RECONNECTED handback branch clears it
	// (Set(key, nil) — adksession has no Delete); a normal re-investigation
	// (non-handback) must NOT clear it.
	It("UT-AF-2817-022: a reconnected handback clears a stale foreign DiscoveryResult; a normal re-investigation keeps it", func() {
		// Seed a foreign discovery result as the serial-ordering race would.
		Expect(state.Set(session.StateKeyDiscoveryResult, map[string]any{"rr_id": "rr-someone-else"})).To(Succeed())

		By("Handback: the stale result is cleared")
		_, err := afterCB(toolCtx, fakeTool{name: "kubernaut_investigate"}, nil, handbackResp(), nil)
		Expect(err).NotTo(HaveOccurred())
		cleared, cerr := state.Get(session.StateKeyDiscoveryResult)
		if cerr != nil {
			Expect(cerr).To(MatchError(adksession.ErrStateKeyNotExist),
				"the handback cleared the stale foreign discovery result")
		} else {
			Expect(cleared).To(BeNil(), "the handback clears the stale foreign discovery result (Set key nil)")
		}

		By("Normal re-investigation: a legitimate discovery result survives")
		_, derr := afterCB(toolCtx, fakeTool{name: "kubernaut_discover_workflows"},
			map[string]any{"rr_id": "rr-2817-replay"}, discoveryResp(), nil)
		Expect(derr).NotTo(HaveOccurred())
		kept, kerr := state.Get(session.StateKeyDiscoveryResult)
		Expect(kerr).NotTo(HaveOccurred())
		Expect(kept).NotTo(BeNil(), "the matching discovery persisted its result")
		_, ierr := afterCB(toolCtx, fakeTool{name: "kubernaut_investigate"}, map[string]any{"rr_id": "rr-2817-replay"},
			map[string]any{"rr_id": "rr-2817-replay", "session_id": "sess-driver-2817", "status": "investigation_started"}, nil)
		Expect(ierr).NotTo(HaveOccurred())
		kept2, k2err := state.Get(session.StateKeyDiscoveryResult)
		if k2err != nil {
			Expect(k2err).To(MatchError(adksession.ErrStateKeyNotExist))
		} else {
			Expect(kept2).NotTo(BeNil(),
				"a NON-handback re-investigation does not clear the live session's discovery result")
		}
	})
})
