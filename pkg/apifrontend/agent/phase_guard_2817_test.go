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

	It("UT-AF-2817-008: the handback is NOT recorded as a driver entry (no lease change, no driverActive)", func() {
		_, err := afterCB(toolCtx, fakeTool{name: "kubernaut_investigate"}, nil, handbackResp(), nil)
		Expect(err).NotTo(HaveOccurred())

		driverActive, getErr := state.Get(stateKeyDriverActive)
		if getErr != nil {
			Expect(getErr).To(MatchError(adksession.ErrStateKeyNotExist),
				"#2817: the handback records the reconnection, not a fresh driver entry")
		} else {
			active, _ := driverActive.(bool)
			Expect(active).To(BeFalse())
		}
	})
})
