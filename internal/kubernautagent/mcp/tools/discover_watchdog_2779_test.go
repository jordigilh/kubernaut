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

package tools_test

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/internal/kubernautagent/prompt"
	mcpinternal "github.com/jordigilh/kubernaut/internal/kubernautagent/mcp"
	mcptools "github.com/jordigilh/kubernaut/internal/kubernautagent/mcp/tools"
	katypes "github.com/jordigilh/kubernaut/pkg/kubernautagent/types"
)

// hangingInvestigatorRunner models the #2779 vanish class at the unit tier:
// RunWorkflowDiscovery never returns — the handler goroutine is gone or
// wedged past every caller-visible bound (live dump: handler goroutine
// absent, SDK reader idle; gate brackets: discover #2 logs stored-RCA and
// then nothing). The discover-level watchdog must convert this into #2771's
// typed terminal class: session_ended with workflow_discovery_timeout,
// #1438 ordering, lease release — never a zombie until the blunt
// inactivity timeout.
type hangingInvestigatorRunner struct {
	mockInvestigatorRunner
	block chan struct{}
}

func (r *hangingInvestigatorRunner) RunWorkflowDiscovery(ctx context.Context, _ katypes.SignalContext, _ *katypes.InvestigationResult, _ *prompt.EnrichmentData, _ string) (*katypes.InvestigationResult, error) {
	select {
	case <-r.block:
		return nil, context.Canceled
	case <-ctx.Done():
		// The watchdog's context deadline also bounds the runner call
		// (belt-and-braces for ctx-aware blocks); the watchdog goroutine
		// owns the terminal close either way.
		return nil, ctx.Err()
	}
}

// IT-KA-2779-001 (#2779, BR-INTERACTIVE-010, BR-KA-267/#1949, AU-2/AU-3):
// an interactive discover whose handler never returns still
// terminal-transitions the session within the discover-level watchdog
// bound.
var _ = Describe("#2779: discover-level watchdog converts a vanished discover into a typed terminal close", func() {
	It("IT-KA-2779-001: a hanging discover closes the session with workflow_discovery_timeout and #1438 ordering", func() {
		order := &orderRecorder{}
		completer := &orderedHTTPCompleter{foundID: "http-sess-2779-001", found: true, order: order}
		autoMgr := &mockAutoMgrDW2013{
			rcaResult: &katypes.InvestigationResult{RCASummary: "OOM crash"},
			order:     order,
		}
		sessionMgr := &mockSessionManager{
			isActive: true,
			getDriverResult: &mcpinternal.InteractiveSession{
				SessionID:  "sess-2779-001",
				ActingUser: mcpinternal.UserInfo{Username: "alice"},
			},
		}
		runner := &hangingInvestigatorRunner{
			mockInvestigatorRunner: mockInvestigatorRunner{},
			block:                  make(chan struct{}),
		}
		defer close(runner.block)
		recon := &mockContextReconstructor{}

		tool := mcptools.NewInvestigateTool(sessionMgr, runner, recon, autoMgr,
			mcptools.WithHTTPCompleter(completer),
			mcptools.WithWorkflowCatalog(&mockWorkflowCatalog{}),
			mcptools.WithDiscoverWatchdog(150*time.Millisecond),
		)

		// The handler never returns (vanish class); drive it in the
		// background and assert the watchdog's terminal transition.
		go func() {
			_, _ = tool.Handle(context.Background(), mcptools.InvestigateInput{
				RRID:   "rr-2779-001",
				Action: mcptools.ActionDiscoverWorkflows,
			}, mcpinternal.UserInfo{Username: "alice"})
		}()

		By("the watchdog fires within its bound and terminal-closes the session")
		Eventually(func(g Gomega) {
			calls := autoMgr.getEmitCalls()
			g.Expect(calls).To(HaveLen(1))
			g.Expect(calls[0].RRID).To(Equal("rr-2779-001"))
			g.Expect(calls[0].Reason).To(Equal("workflow_discovery_timeout"),
				"#2779: the vanish must convert to the typed timeout close")
		}, 2*time.Second, 25*time.Millisecond).Should(Succeed())

		Eventually(func(g Gomega) {
			id, result := completer.getCompleted()
			g.Expect(id).To(Equal("http-sess-2779-001"))
			g.Expect(result).NotTo(BeNil())
			g.Expect(result.HumanReviewNeeded).To(BeTrue(),
				"the completed session must carry a typed failure result")
		}, 2*time.Second, 25*time.Millisecond).Should(Succeed())

		Eventually(func(g Gomega) {
			id, reason := sessionMgr.getReleased()
			g.Expect(id).To(Equal("sess-2779-001"))
			g.Expect(reason).To(Equal("workflow_discovery_timeout"))
		}, 2*time.Second, 25*time.Millisecond).Should(Succeed())

		Expect(order.snapshot()).To(Equal([]string{"emit_session_ended", "complete_user_driving"}),
			"#1438: session_ended must be emitted BEFORE the HTTP session completes")
	})

	It("IT-KA-2779-002: a discover completing within the bound never triggers the watchdog (regression guard)", func() {
		autoMgr := &mockAutoMgrDW2013{
			rcaResult: &katypes.InvestigationResult{RCASummary: "OOM crash"},
		}
		completer := &orderedHTTPCompleter{foundID: "http-sess-2779-002", found: true}
		sessionMgr := &mockSessionManager{
			isActive: true,
			getDriverResult: &mcpinternal.InteractiveSession{
				SessionID:  "sess-2779-002",
				ActingUser: mcpinternal.UserInfo{Username: "alice"},
			},
		}
		runner := &mockInvestigatorRunner{
			workflowDiscoveryResult: &katypes.InvestigationResult{
				RCASummary:  "OOM crash",
				WorkflowID: "wf-recommended-2779",
				Confidence: 0.9,
			},
		}
		recon := &mockContextReconstructor{}

		tool := mcptools.NewInvestigateTool(sessionMgr, runner, recon, autoMgr,
			mcptools.WithHTTPCompleter(completer),
			mcptools.WithWorkflowCatalog(&mockWorkflowCatalog{
				workflow: &mcptools.CatalogWorkflow{WorkflowID: "wf-recommended-2779", WorkflowName: "Mock Workflow"},
			}),
			mcptools.WithDiscoverWatchdog(10*time.Second),
		)

		output, err := tool.Handle(context.Background(), mcptools.InvestigateInput{
			RRID:   "rr-2779-002",
			Action: mcptools.ActionDiscoverWorkflows,
		}, mcpinternal.UserInfo{Username: "alice"})
		Expect(err).NotTo(HaveOccurred())
		Expect(output.Status).To(Equal("workflows_discovered"))

		Consistently(func(g Gomega) {
			g.Expect(autoMgr.getEmitCalls()).To(BeEmpty(),
				"a healthy discover must never fire the watchdog close")
			id, _ := sessionMgr.getReleased()
			g.Expect(id).To(BeEmpty())
		}).WithTimeout(300 * time.Millisecond).WithPolling(50 * time.Millisecond).Should(Succeed())
	})
})
