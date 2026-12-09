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

// #2817 scenario 1, grounding-gate interaction: the session_replay result
// shape must legitimately pass the #2047 fabrication guard, because the
// content it carries is KA's own stored finding fetched via the pollable
// #2029 session contract -- not model-authored narrative. The #1922
// session_active code, by contrast, must remain ungrounded.
//
// Authority: kubernaut#2817. FedRAMP: AU-3. SOC2: CC7.2.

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

var _ = Describe("Grounding gate x session_replay — #2817 [BR-AUDIT-005, BR-INTERACTIVE-004] (AU-3, CC7.2)", func() {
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
			"summary":    "Stored KA finding: CrashLoopBackOff from a failed readiness probe after rollout.",
			"rca":        map[string]any{"confidence": 0.92, "causal_chain": []any{"probe", "CrashLoopBackOff"}},
			"options":    []any{map[string]any{"workflow_id": "crashloop-rollback-v1", "name": "Rollback"}},
		}
	})

	It("UT-AF-2817-005: session_replay with KA's stored summary is grounded -- present_decision content is NOT overridden", func() {
		_, err := afterCB(toolCtx, fakeTool{name: "kubernaut_investigate"}, nil, map[string]any{
			"rr_id":      "rr-2817-replay",
			"session_id": "inv-2817",
			"status":     "session_replay",
			"replay":     true,
			"summary":    "Stored KA finding: CrashLoopBackOff from a failed readiness probe after rollout.",
			"rca":        map[string]any{"severity": "critical", "confidence": 0.92, "causal_chain": []any{"probe", "CrashLoopBackOff"}},
		}, nil)
		Expect(err).NotTo(HaveOccurred())

		grounded, err := state.Get(session.StateKeyGroundedContentAvailable)
		Expect(err).NotTo(HaveOccurred())
		Expect(grounded).To(BeTrue(),
			"session_replay carries KA's stored finding, so the guard must trust it for re-presentation")

		summary, err := state.Get(session.StateKeyGroundedSummary)
		Expect(err).NotTo(HaveOccurred())
		Expect(summary).To(Equal("Stored KA finding: CrashLoopBackOff from a failed readiness probe after rollout."))

		// End-to-end through the guard: present_decision's summary survives.
		_, err = beforeCB(toolCtx, fakeTool{name: "kubernaut_present_decision"}, presentArgs)
		Expect(err).NotTo(HaveOccurred())
		Expect(presentArgs["summary"]).To(ContainSubstring("Stored KA finding"),
			"the replayed stored finding must reach the AU-3 artifact un-replaced")
		Expect(presentArgs["options"]).To(BeEmpty(),
			"#2817 review M1: a replayed conversation with no live discovery must not present model-invented workflow options")
	})

	It("UT-AF-2817-007: a replayed conversation WITH live workflow discovery keeps its own options", func() {
		_, err := afterCB(toolCtx, fakeTool{name: "kubernaut_investigate"}, nil, map[string]any{
			"rr_id": "rr-2817-replay-disc", "status": "session_replay", "replay": true,
			"summary": "Stored KA finding.",
		}, nil)
		Expect(err).NotTo(HaveOccurred())

		_, err = afterCB(toolCtx, fakeTool{name: "kubernaut_discover_workflows"}, nil, map[string]any{
			"workflows": []any{map[string]any{"workflow_id": "wf-live", "name": "Restart"}},
		}, nil)
		Expect(err).NotTo(HaveOccurred())

		args := map[string]any{
			"session_id": "session-2817-disc",
			"summary":    "Stored KA finding.",
			"options":    []any{map[string]any{"workflow_id": "wf-live", "name": "Restart"}},
		}
		_, err = beforeCB(toolCtx, fakeTool{name: "kubernaut_present_decision"}, args)
		Expect(err).NotTo(HaveOccurred())
		Expect(args["options"]).NotTo(BeEmpty(),
			"this conversation's own live discovery is groundable; its options must pass through")
	})

	It("UT-AF-2817-009: a replayed join is NOT recorded as a driver entry (no KA lease, no driverActive)", func() {
		_, err := afterCB(toolCtx, fakeTool{name: "kubernaut_investigate"}, nil, map[string]any{
			"rr_id":   "rr-2817-driv",
			"status":  "session_replay",
			"replay":  true,
			"summary": "Stored KA finding.",
		}, nil)
		Expect(err).NotTo(HaveOccurred())

		// driverActive must remain unset: a joiner re-presents, it does not
		// drive (no KA lease). The key is only ever written by
		// recordDriverEntryState, so mapState's not-exist error IS the
		// success shape — assert it explicitly rather than passing vacuously.
		driverActive, getErr := state.Get(stateKeyDriverActive)
		if getErr != nil {
			Expect(getErr).To(MatchError(adksession.ErrStateKeyNotExist),
				"#2817: a replayed join must leave driver state untouched")
		} else {
			active, _ := driverActive.(bool)
			Expect(active).To(BeFalse(),
				"#2817: a joining conversation holds no lease; it must not be marked driverActive")
		}
	})

	It("UT-AF-2817-008: a non-replay grounded conversation keeps model options when no discovery is recorded (pre-existing #2047 posture unchanged)", func() {
		_, err := afterCB(toolCtx, fakeTool{name: "kubernaut_investigate"}, nil, map[string]any{
			"rr_id": "rr-2817-live", "session_id": "sess-live", "status": "completed",
			"summary": "Live investigation found the root cause.",
		}, nil)
		Expect(err).NotTo(HaveOccurred())

		args := map[string]any{
			"session_id": "session-2817-live",
			"summary":    "Live investigation found the root cause.",
			"options":    []any{map[string]any{"workflow_id": "wf-1", "name": "Restart"}},
		}
		_, err = beforeCB(toolCtx, fakeTool{name: "kubernaut_present_decision"}, args)
		Expect(err).NotTo(HaveOccurred())
		Expect(args["options"]).NotTo(BeEmpty(),
			"the replay-blanking rule must not leak into ordinary grounded conversations (#2047 regression pin)")
	})

	It("UT-AF-2817-006: session_active stays ungrounded (#1922 pin) so the guard treats the two codes differently", func() {
		_, err := afterCB(toolCtx, fakeTool{name: "kubernaut_investigate"}, nil, map[string]any{
			"rr_id":  "rr-2817-active",
			"status": "session_active",
			"error":  "investigation already in progress, driven by alice",
		}, nil)
		Expect(err).NotTo(HaveOccurred())

		grounded, err := state.Get(session.StateKeyGroundedContentAvailable)
		Expect(err).NotTo(HaveOccurred())
		Expect(grounded).To(BeFalse(),
			"session_active guidance carries no fresh content and must stay ungrounded")

		_, err = beforeCB(toolCtx, fakeTool{name: "kubernaut_present_decision"}, presentArgs)
		Expect(err).NotTo(HaveOccurred())
		Expect(presentArgs["summary"]).To(ContainSubstring(noGroundedContentSummary[:30]),
			"an ungrounded present_decision must still be replaced by the honest fallback")
	})
})
