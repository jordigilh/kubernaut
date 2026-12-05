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

	mcpinternal "github.com/jordigilh/kubernaut/internal/kubernautagent/mcp"
	mcptools "github.com/jordigilh/kubernaut/internal/kubernautagent/mcp/tools"
	"github.com/jordigilh/kubernaut/internal/kubernautagent/prompt"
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
//
// Fixture fidelity note (#2779 review finding 6): this fake models the
// ctx-aware WEDGE (returns on ctx.Done), not the pure vanish (goroutine
// gone — never returns even after ctx cancel). The watchdog fires on the
// wall-clock deadline regardless of runner behavior, which is what the
// assertion proves; the pure-vanish shape needs no runner cooperation by
// construction (the watchdog goroutine survives the handler). In the pure
// vanish the handler goroutine leaks forever — unfixable by design; the
// watchdog's job is the session's terminal transition, not the goroutine's.
type hangingInvestigatorRunner struct {
	mockInvestigatorRunner
	block chan struct{}
}

func (r *hangingInvestigatorRunner) RunWorkflowDiscovery(_ context.Context, _ katypes.SignalContext, _ *katypes.InvestigationResult, _ *prompt.EnrichmentData, _ string) (*katypes.InvestigationResult, error) {
	// Pure wedge: ignores the discover context entirely (models the shape
	// where ctx-awareness fails — closest unit-tier stand-in for the
	// vanish). This also keeps the test deterministic: the runner never
	// returns, so the watchdog's close is the ONLY one that fires (no race
	// with the error-path close). The error-return close is covered by
	// UT-KA-2779-003 below.
	<-r.block
	return nil, context.Canceled
}

// failingInvestigatorRunner models an errored discover (ctx-aware block or
// runner failure) for UT-KA-2779-002: the error return must terminal-close
// the session (#2779 review finding 1(a) — previously the error path
// performed no close at all).
type failingInvestigatorRunner struct {
	mockInvestigatorRunner
}

func (r *failingInvestigatorRunner) RunWorkflowDiscovery(_ context.Context, _ katypes.SignalContext, _ *katypes.InvestigationResult, _ *prompt.EnrichmentData, _ string) (*katypes.InvestigationResult, error) {
	return nil, context.DeadlineExceeded
}

// UT-KA-2779-001 (#2779, BR-INTERACTIVE-010, BR-KA-267/#1949, AU-2/AU-3):
// an interactive discover whose handler never returns still
// terminal-transitions the session within the discover-level watchdog
// bound.
var _ = Describe("#2779: discover-level watchdog converts a vanished discover into a typed terminal close", func() {
	It("UT-KA-2779-001: a hanging discover closes the session with workflow_discovery_timeout and #1438 ordering", func() {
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

		By("the close is idempotent — no second session_ended races in")
		Consistently(func(g Gomega) {
			g.Expect(autoMgr.getEmitCalls()).To(HaveLen(1),
				"#2779 review finding 4: the once-guard must fence double closes")
		}).WithTimeout(300 * time.Millisecond).WithPolling(50 * time.Millisecond).Should(Succeed())
	})

	It("UT-KA-2779-002: an errored discover terminal-closes with the typed runner-error reason", func() {
		autoMgr := &mockAutoMgrDW2013{
			rcaResult: &katypes.InvestigationResult{RCASummary: "OOM crash"},
		}
		completer := &orderedHTTPCompleter{foundID: "http-sess-2779-003", found: true}
		sessionMgr := &mockSessionManager{
			isActive: true,
			getDriverResult: &mcpinternal.InteractiveSession{
				SessionID:  "sess-2779-003",
				ActingUser: mcpinternal.UserInfo{Username: "alice"},
			},
		}
		runner := &failingInvestigatorRunner{}
		recon := &mockContextReconstructor{}

		tool := mcptools.NewInvestigateTool(sessionMgr, runner, recon, autoMgr,
			mcptools.WithHTTPCompleter(completer),
			mcptools.WithWorkflowCatalog(&mockWorkflowCatalog{}),
			mcptools.WithDiscoverWatchdog(10*time.Second),
		)

		_, err := tool.Handle(context.Background(), mcptools.InvestigateInput{
			RRID:   "rr-2779-003",
			Action: mcptools.ActionDiscoverWorkflows,
		}, mcpinternal.UserInfo{Username: "alice"})
		Expect(err).To(HaveOccurred(), "the runner error surfaces to the MCP caller")

		Eventually(func(g Gomega) {
			calls := autoMgr.getEmitCalls()
			g.Expect(calls).To(HaveLen(1))
			g.Expect(calls[0].Reason).To(ContainSubstring("workflow_discovery_failed:"),
				"#2779 review finding 1(a): an errored discover must terminal-close the session")
		}, 2*time.Second, 25*time.Millisecond).Should(Succeed())
	})

	It("UT-KA-2779-003: a discover completing within the bound never triggers the watchdog (regression guard)", func() {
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
				RCASummary: "OOM crash",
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
