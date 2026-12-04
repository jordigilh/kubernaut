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
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	"github.com/jordigilh/kubernaut/test/infrastructure"
)

// E2E-KA-2769-001 (#2769, BR-INTERACTIVE-010, FedRAMP AU-2/AU-3, SOC2 CC7.2):
// the interactive remediation journey driven through production MCP wiring
// with the console mocked (the E2E-FP interactive lane split). A discovery
// that exhausts self-correction must terminate the interactive session with
// a typed terminal event — never zombie in "Decision pending" until the
// blunt inactivity timeout, which is what the console live lane observed in
// run 47252842506.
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
		var discoveryPayload map[string]interface{}
		Expect(json.Unmarshal([]byte(discoveryText), &discoveryPayload)).To(Succeed())
		response, ok := discoveryPayload["response"].(string)
		Expect(ok).To(BeTrue(), "discover_workflows response must be serialized JSON")
		Expect(response).NotTo(ContainSubstring("oomkill-increase-memory"),
			"the exhausted selection must not surface a recommendation payload")

		By("Querying the durable session_ended terminal event by RR correlation ID")
		Eventually(func(g Gomega) {
			resp, queryErr := dataStorageClient.QueryAuditEvents(ctx, ogenclient.QueryAuditEventsParams{
				CorrelationID: ogenclient.NewOptString(rrName),
				Limit:         ogenclient.NewOptInt(200),
			})
			g.Expect(queryErr).NotTo(HaveOccurred())

			foundTerminal := false
			for _, event := range resp.Data {
				if strings.Contains(strings.ToLower(event.EventType), "session_ended") {
					foundTerminal = true
					break
				}
			}
			g.Expect(foundTerminal).To(BeTrue(),
				"#2769: an exhausted interactive discovery must emit a terminal session_ended event "+
					"(autoCloseOnTerminalDiscovery) instead of zombieing until the inactivity timeout")
		}, timeout, 2*time.Second).Should(Succeed())

		By("Asserting the session is no longer selectable after the terminal close")
		selectCtx, selectCancel := context.WithTimeout(ctx, 30*time.Second)
		defer selectCancel()
		_, selectErr := infrastructure.CallInvestigate(selectCtx, setup.Session, map[string]any{
			"rr_id":        rrName,
			"action":       "select_workflow",
			"workflow_id":  "wf-any-2769",
		})
		Expect(selectErr).To(HaveOccurred(),
			"select_workflow must fail after the terminal auto-close released the session")
	})
})
