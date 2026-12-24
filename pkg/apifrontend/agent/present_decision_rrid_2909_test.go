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
	"context"
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/session"
)

// #2909 (BR-INTERACTIVE-013; follow-up to #2908/#2903): the stored
// kubernaut_present_decision FunctionCall args carry the session's
// server-owned RR identity in args["rr_id"], so the transcript read's
// payload.approval_ref projection is trustworthy at the source. The model's
// ambient rr_id hint is tolerated for strict ADK schema compatibility but is
// IGNORED by HandlePresentDecision -- enforceGroundingGuard must overwrite
// (or drop) it before the args are yielded/stored, exactly as it already
// substitutes args["rca"] with KA's reported facts (#2071).
//
// Source seam: session.StateKeyActiveRRID -- the identity storeActiveRRID
// persists from the kubernaut_investigate/kubernaut_reconnect RESPONSE
// (server/KA-owned, never model-authored), the same session-state seam
// canonicalGroundedRCA substitutes RCA from.
var _ = Describe("present_decision rr_id grounding guard (#2909, BR-INTERACTIVE-013)", func() {
	presentDecisionArgs := func(rrID any) map[string]any {
		args := map[string]any{
			"session_id": "sess-2909",
			"summary":    "Root cause identified: memory pressure.",
			"rca": map[string]any{
				"severity": "critical", "confidence": 0.9,
				"target": "Deployment/checkout", "tool_calls_count": 3, "llm_turns": 2,
			},
			"options": []any{},
		}
		if rrID != nil {
			args["rr_id"] = rrID
		}
		return args
	}

	DescribeTable("UT-AF-2909-001..003: enforceGroundingGuard overwrites the ambient rr_id hint with the server-owned identity (SI-10, BR-INTERACTIVE-013)",
		func(grounded bool, modelHint any, expectedRRID any) {
			state := newMapState()
			if grounded {
				Expect(state.Set(session.StateKeyGroundedContentAvailable, true)).To(Succeed())
			}
			Expect(state.Set(stateKeyActiveRRID, "rr-server-2909")).To(Succeed())

			guardCtx := statefulToolContext{
				fakeToolContext: fakeToolContext{Context: context.Background()},
				state:           state,
			}
			args := presentDecisionArgs(modelHint)
			enforceGroundingGuard(guardCtx, args)

			if expectedRRID == nil {
				Expect(args).NotTo(HaveKey("rr_id"))
			} else {
				Expect(args["rr_id"]).To(Equal(expectedRRID))
			}
		},
		Entry("UT-AF-2909-001: grounded path replaces a hallucinated hint", true, "rr-hallucinated-2909", "rr-server-2909"),
		Entry("UT-AF-2909-002: grounded path injects the identity when the hint is missing", true, nil, "rr-server-2909"),
		Entry("UT-AF-2909-003: ungrounded path still grounds identity (independent of content grounding)", false, "rr-hallucinated-2909", "rr-server-2909"),
	)

	It("UT-AF-2909-004: no server identity -> unverified hint removed so approval_ref stays absent (SI-10)", func() {
		state := newMapState()
		Expect(state.Set(session.StateKeyGroundedContentAvailable, true)).To(Succeed())
		// StateKeyActiveRRID never set: no approval work recorded in this session.

		guardCtx := statefulToolContext{
			fakeToolContext: fakeToolContext{Context: context.Background()},
			state:           state,
		}
		args := presentDecisionArgs("rr-fabricated-2909")
		enforceGroundingGuard(guardCtx, args)

		Expect(args).NotTo(HaveKey("rr_id"),
			"an unverified model hint must not survive into the stored args the transcript projects")
	})

	It("UT-AF-2909-005: non-string stored identity treated as absent (hint removed, SI-10)", func() {
		state := newMapState()
		Expect(state.Set(session.StateKeyGroundedContentAvailable, true)).To(Succeed())
		Expect(state.Set(stateKeyActiveRRID, 42)).To(Succeed())

		guardCtx := statefulToolContext{
			fakeToolContext: fakeToolContext{Context: context.Background()},
			state:           state,
		}
		args := presentDecisionArgs("rr-fabricated-2909")
		enforceGroundingGuard(guardCtx, args)

		Expect(args).NotTo(HaveKey("rr_id"))
	})

	It("UT-AF-2909-006: sanitizePresentDecisionResponse grounds rr_id on the raw FunctionCall.Args the transcript projects (AU-3)", func() {
		state := newMapState()
		Expect(state.Set(session.StateKeyGroundedContentAvailable, true)).To(Succeed())
		Expect(state.Set(stateKeyActiveRRID, "rr-server-2909")).To(Succeed())

		callbackCtx := &statefulCallbackContext{
			stubCallbackContext: &stubCallbackContext{Context: context.Background()},
			state:               state,
		}
		resp := &model.LLMResponse{
			Content: &genai.Content{
				Role: "model",
				Parts: []*genai.Part{
					{FunctionCall: &genai.FunctionCall{Name: presentDecisionTool, Args: presentDecisionArgs("rr-hallucinated-2909")}},
				},
			},
		}

		out, err := sanitizePresentDecisionResponse(callbackCtx, resp, nil)

		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(BeNil())
		Expect(resp.Content.Parts[0].FunctionCall.Args["rr_id"]).To(Equal("rr-server-2909"),
			"the SAME args map ADK stores and the transcript read projects must carry the verified identity")
	})

	It("UT-AF-2909-007: matching hint is left as-is (idempotent, no spurious rewrite)", func() {
		state := newMapState()
		Expect(state.Set(session.StateKeyGroundedContentAvailable, true)).To(Succeed())
		Expect(state.Set(stateKeyActiveRRID, "rr-server-2909")).To(Succeed())

		guardCtx := statefulToolContext{
			fakeToolContext: fakeToolContext{Context: context.Background()},
			state:           state,
		}
		args := presentDecisionArgs("rr-server-2909")
		enforceGroundingGuard(guardCtx, args)

		Expect(args["rr_id"]).To(Equal("rr-server-2909"))
	})

	It("IT-AF-2909-001: through the production before-callback, a wrong hint is replaced with the investigate response's rr_id (wiring)", func() {
		state := newMapState()
		ctx := context.Background()
		toolCtx := statefulToolContext{fakeToolContext: fakeToolContext{Context: ctx}, state: state}
		before, after := NewPhaseGuardForTest()

		_, err := after(toolCtx, fakeTool{name: investigateTool}, map[string]any{"interaction_mode": session.InteractionModeFullRemediation}, map[string]any{
			"session_id": "sess-2909", "rr_id": "rr-authoritative-2909", "status": "completed",
			"summary": "Memory pressure", "rca": map[string]any{"severity": "critical", "confidence": 0.9, "rca_summary": "Memory pressure"},
		}, nil)
		Expect(err).NotTo(HaveOccurred())

		args := presentDecisionArgs("rr-wrong-hint-2909")
		_, err = before(toolCtx, fakeTool{name: presentDecisionTool}, args)
		Expect(err).NotTo(HaveOccurred())
		Expect(args["rr_id"]).To(Equal("rr-authoritative-2909"),
			"the stored present_decision args must carry the identity the investigate RESPONSE reported, not the model's hint")
	})

	It("IT-AF-2909-002: through the production before-callback, a missing hint is injected from state (wiring)", func() {
		state := newMapState()
		ctx := context.Background()
		toolCtx := statefulToolContext{fakeToolContext: fakeToolContext{Context: ctx}, state: state}
		before, after := NewPhaseGuardForTest()

		_, err := after(toolCtx, fakeTool{name: investigateTool}, map[string]any{"interaction_mode": session.InteractionModeFullRemediation}, map[string]any{
			"session_id": "sess-2909b", "rr_id": "rr-authoritative-2909b", "status": "completed",
			"summary": "Memory pressure", "rca": map[string]any{"severity": "critical", "confidence": 0.9, "rca_summary": "Memory pressure"},
		}, nil)
		Expect(err).NotTo(HaveOccurred())

		args := presentDecisionArgs(nil)
		_, err = before(toolCtx, fakeTool{name: presentDecisionTool}, args)
		Expect(err).NotTo(HaveOccurred())
		Expect(args["rr_id"]).To(Equal("rr-authoritative-2909b"))
	})

	It("IT-AF-2909-003: a FAILED driver-entry call never populates or overwrites the trusted identity (CodeRabbit inline, #2931)", func() {
		state := newMapState()
		ctx := context.Background()
		toolCtx := statefulToolContext{fakeToolContext: fakeToolContext{Context: ctx}, state: state}
		before, after := NewPhaseGuardForTest()

		// Earlier successful investigate establishes rr-authoritative-2909.
		_, err := after(toolCtx, fakeTool{name: investigateTool}, map[string]any{"interaction_mode": session.InteractionModeFullRemediation}, map[string]any{
			"session_id": "sess-2909c", "rr_id": "rr-authoritative-2909", "status": "completed",
			"summary": "Memory pressure", "rca": map[string]any{"severity": "critical", "confidence": 0.9, "rca_summary": "Memory pressure"},
		}, nil)
		Expect(err).NotTo(HaveOccurred())

		// Failed retargeting investigate for a different RR: response carries
		// no rr_id and an error -- must NOT touch the stored identity
		// (phaseGuardAfterTool's !isSuccess early return precedes
		// storeActiveRRID).
		_, err = after(toolCtx, fakeTool{name: investigateTool}, nil, map[string]any{"error": "investigation failed"}, errors.New("investigation failed"))
		Expect(err).NotTo(HaveOccurred())

		args := presentDecisionArgs(nil)
		_, err = before(toolCtx, fakeTool{name: presentDecisionTool}, args)
		Expect(err).NotTo(HaveOccurred())
		Expect(args["rr_id"]).To(Equal("rr-authoritative-2909"),
			"only confirmed-successful driver-entry calls may populate the trusted identity")
	})

	It("IT-AF-2909-004: a session_expired reconnect (graceful, nil error) never populates the trusted identity (CodeRabbit inline r5040755757, SI-10)", func() {
		state := newMapState()
		ctx := context.Background()
		toolCtx := statefulToolContext{fakeToolContext: fakeToolContext{Context: ctx}, state: state}
		before, after := NewPhaseGuardForTest()

		// HandleReconnect's #1472 shape: RR missing or terminal -> graceful
		// result, NO error field, nil Go error, no rr_id echoed.
		_, err := after(toolCtx, fakeTool{name: "kubernaut_reconnect"}, map[string]any{"rr_id": "rr-rejected-2909"}, map[string]any{
			"status":  "session_expired",
			"message": "Investigation session expired: remediation request \"rr-rejected-2909\" no longer exists. Start a new investigation.",
		}, nil)
		Expect(err).NotTo(HaveOccurred())

		args := presentDecisionArgs(nil)
		_, err = before(toolCtx, fakeTool{name: presentDecisionTool}, args)
		Expect(err).NotTo(HaveOccurred())
		Expect(args).NotTo(HaveKey("rr_id"),
			"the rejected reconnect target must not become the decision's approval_ref: no session was established")
	})

	It("IT-AF-2909-005: a session_expired retarget reconnect does not overwrite an established identity", func() {
		state := newMapState()
		ctx := context.Background()
		toolCtx := statefulToolContext{fakeToolContext: fakeToolContext{Context: ctx}, state: state}
		before, after := NewPhaseGuardForTest()

		_, err := after(toolCtx, fakeTool{name: investigateTool}, map[string]any{"interaction_mode": session.InteractionModeFullRemediation}, map[string]any{
			"session_id": "sess-2909d", "rr_id": "rr-authoritative-2909", "status": "completed",
			"summary": "Memory pressure", "rca": map[string]any{"severity": "critical", "confidence": 0.9, "rca_summary": "Memory pressure"},
		}, nil)
		Expect(err).NotTo(HaveOccurred())

		// Reconnect to a terminal RR rejected gracefully: prior identity survives.
		_, err = after(toolCtx, fakeTool{name: "kubernaut_reconnect"}, map[string]any{"rr_id": "rr-terminal-2909"}, map[string]any{
			"status": "session_expired", "message": "Investigation session expired: remediation request is in terminal phase.",
		}, nil)
		Expect(err).NotTo(HaveOccurred())

		args := presentDecisionArgs(nil)
		_, err = before(toolCtx, fakeTool{name: presentDecisionTool}, args)
		Expect(err).NotTo(HaveOccurred())
		Expect(args["rr_id"]).To(Equal("rr-authoritative-2909"))
	})

	It("IT-AF-2909-006: a SUCCESSFUL reconnect that omits rr_id still records the input identity (fallback preserved)", func() {
		state := newMapState()
		ctx := context.Background()
		toolCtx := statefulToolContext{fakeToolContext: fakeToolContext{Context: ctx}, state: state}
		before, after := NewPhaseGuardForTest()

		// kubernaut_reconnect takes rr_id as input but does not echo it in
		// the response (storeActiveRRID fallback) -- a genuine (non-expired)
		// result must still establish the identity.
		_, err := after(toolCtx, fakeTool{name: "kubernaut_reconnect"}, map[string]any{"rr_id": "rr-live-2909"}, map[string]any{
			"session_id": "sess-2909e", "status": "active", "message": "Reconnected.",
		}, nil)
		Expect(err).NotTo(HaveOccurred())

		args := presentDecisionArgs(nil)
		_, err = before(toolCtx, fakeTool{name: presentDecisionTool}, args)
		Expect(err).NotTo(HaveOccurred())
		Expect(args["rr_id"]).To(Equal("rr-live-2909"))
	})
})
