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

package fullpipeline

import (
	"context"
	"encoding/json"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/test/infrastructure"
)

// E2E-KA-2769-001 (#2769, BR-INTERACTIVE-010, FedRAMP AU-2/AU-3, SOC2 CC7.2):
// the interactive discovery TERMINAL-FAILURE journey, driven through
// production KA MCP wiring. Positioning (coverage-matrix correction): the
// interactive happy-path journey is already well covered through AF —
// A2A lanes 08/15/17/18 (interactive transcript, streaming, full
// auto-chained remediation, consent gates) and the AF-lane MCP tests
// (discover_workflows, session resilience, RBAC) — and directly via
// E2E-KA-DISC. None of those drives discovery to a typed terminal FAILURE:
// this spec adds that leg. A discovery that exhausts self-correction must
// terminate the interactive session with a typed terminal event — never
// zombie in "Decision pending" until the blunt inactivity timeout, which is
// what the console live lane observed in run 47252842506.
//
// The mock scenario (interactive_discovery_exhaustion_2769) submits the real
// seeded workflow with permanently invalid parameters, so validator.SelfCorrect
// exhausts its budget and discovery concludes in the typed human-review state
// that autoCloseOnTerminalDiscovery must close.
var _ = Describe("E2E-KA-2769: interactive discovery terminal-state safety", Label("e2e", "fullpipeline", "interactive", "2769"), func() {
	It("E2E-KA-2769-001: exhausted interactive discovery terminates the session with a typed terminal event", func() {
		By("Creating a direct RR with the isolated exhaustion signal")
		rrName, err := infrastructure.CreateDirectRRWithSignal(ctx, namespace, "fp-int-2769-001", "InteractiveDiscoveryExhaustion2769")
		Expect(err).NotTo(HaveOccurred())

		By("Setting up the real interactive MCP session (console mocked)")
		setup, err := infrastructure.SetupMCPSession(ctx, namespace, "fp-int-2769-001-sa", kubeconfigPath, GinkgoWriter)
		Expect(err).NotTo(HaveOccurred())
		defer setup.Cleanup()

		By("Taking over the RR")
		takeoverCtx, takeoverCancel := context.WithTimeout(ctx, 60*time.Second)
		defer takeoverCancel()
		result, err := infrastructure.CallInvestigate(takeoverCtx, setup.Session, map[string]any{
			"rr_id":  rrName,
			"action": "takeover",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.IsError).To(BeFalse(), "takeover should succeed")

		By("Calling discover_workflows through production MCP wiring")
		var discoveryText string
		Eventually(func(g Gomega) {
			discoverCtx, discoverCancel := context.WithTimeout(ctx, 90*time.Second)
			defer discoverCancel()
			result, callErr := infrastructure.CallInvestigate(discoverCtx, setup.Session, map[string]any{
				"rr_id":  rrName,
				"action": "discover_workflows",
			})
			g.Expect(callErr).NotTo(HaveOccurred())
			g.Expect(result.IsError).To(BeFalse(), "discover_workflows must respond even when selection exhausts")
			discoveryText = infrastructure.ExtractToolResultText(result)
			g.Expect(discoveryText).To(ContainSubstring("workflows_discovered"))
		}, timeout, 5*time.Second).Should(Succeed())

		By("Asserting the discovery concluded in the typed human-review state, not a recommendation")
		var discoveryPayload struct {
			Response string `json:"response"`
		}
		Expect(json.Unmarshal([]byte(discoveryText), &discoveryPayload)).To(Succeed())
		Expect(discoveryPayload.Response).NotTo(BeEmpty(), "discover_workflows must return a response payload")
		// The typed exhaustion outcome: the mock submits the real workflow with
		// permanently invalid parameters, so the selection is exhausted and
		// demoted to a rejected proposal (selection_assessment.proposed_workflow_id)
		// — never presented as a recommendation.
		Expect(discoveryPayload.Response).To(ContainSubstring("proposed_workflow_id"),
			"self-correction exhaustion must surface the demoted proposal, not a recommendation")
		Expect(discoveryPayload.Response).NotTo(ContainSubstring("recommended"),
			"the exhausted selection must not surface a recommendation payload")

		By("Asserting the RR leaves Analyzing (the terminal close propagates, no zombie)")
		Eventually(func(g Gomega) string {
			phaseCmd := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfigPath,
				"get", "remediationrequest", rrName, "-n", namespace,
				"-o", "jsonpath={.status.overallPhase}")
			out, cmdErr := phaseCmd.CombinedOutput()
			g.Expect(cmdErr).NotTo(HaveOccurred(), "kubectl get RR: %s", string(out))
			return strings.TrimSpace(string(out))
		}, timeout, 5*time.Second).ShouldNot(Equal("Analyzing"),
			"#2769: the terminal auto-close must propagate so the RR leaves Analyzing "+
				"instead of zombieing in Decision pending until the inactivity timeout")

		By("Asserting the session is no longer selectable after the terminal close")
		// The auto-close is fire-and-forget (response precedes teardown, mirroring
		// #2013), so the lease release can trail the RR phase transition by
		// moments: poll for the released-session outcome. Note: do NOT gate this
		// on the AgentSession CRD reaching a terminal phase — AA may cascade-
		// delete the AgentSession on terminal (BR-INTERACTIVE-010 SC-9) rather
		// than phase it, so a phase poll can fail on NotFound.
		Eventually(func(g Gomega) string {
			// Fresh per-iteration deadline: the poll itself may run for minutes,
			// so a single shared context would expire and mask the outcome
			// (#2771 CodeRabbit). MCP tool errors arrive as IsError results with
			// the message in the content, not as transport errors — read the
			// result text, not the Go error.
			selectCtx, selectCancel := context.WithTimeout(ctx, 30*time.Second)
			defer selectCancel()
			// Selection is its own MCP tool (kubernaut_select_workflow) —
			// kubernaut_investigate's schema rejects a workflow_id argument,
			// which would mask the released-session outcome with a schema
			// validation error.
			result, selectErr := infrastructure.CallSelectWorkflow(selectCtx, setup.Session, map[string]any{
				"rr_id":       rrName,
				"workflow_id": "wf-any-2769",
			})
			if selectErr != nil {
				return selectErr.Error()
			}
			return infrastructure.ExtractToolResultText(result)
		}, timeout, 2*time.Second).Should(ContainSubstring("No active interactive session"),
			"#2769 (CodeRabbit): select_workflow must eventually fail with the released-session "+
				"error (no_session) — an active session would instead fail with invalid_workflow "+
				"for an unknown workflow ID")
	})
})
