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
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/internal/kubernautagent/audit"
	mcpinternal "github.com/jordigilh/kubernaut/internal/kubernautagent/mcp"
	"github.com/jordigilh/kubernaut/internal/kubernautagent/mcp/tools"
	"github.com/jordigilh/kubernaut/internal/kubernautagent/prompt"
	"github.com/jordigilh/kubernaut/internal/kubernautagent/session"
	katypes "github.com/jordigilh/kubernaut/pkg/kubernautagent/types"
)

// recordingAuditStore captures audit events for assertion in regression tests.
type recordingAuditStore struct {
	events []*audit.AuditEvent
	mu     sync.Mutex
}

func (r *recordingAuditStore) StoreAudit(_ context.Context, event *audit.AuditEvent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
	return nil
}

// takeoverAutoMgr mocks the AutonomousSessionManager interface for takeover tests.
type takeoverAutoMgr struct {
	findResult       string
	findOK           bool
	cancelErr        error
	suspendErr       error
	transitionErr    error
	cancelCalled     atomic.Int32
	suspendCalled    atomic.Int32
	transitionCalled atomic.Int32
	cancelDelay      time.Duration

	// waitCh, if set, is returned by WaitForCompletionByRemediationID
	// instead of an already-closed channel (#2155), letting tests simulate
	// a still-finishing autonomous investigation that handleTakeover must
	// wait on.
	waitCh <-chan struct{}
}

func (m *takeoverAutoMgr) FindByRemediationID(_ string) (string, bool) {
	return m.findResult, m.findOK
}

func (m *takeoverAutoMgr) CancelInvestigation(_ string) error {
	m.cancelCalled.Add(1)
	if m.cancelDelay > 0 {
		time.Sleep(m.cancelDelay)
	}
	return m.cancelErr
}

func (m *takeoverAutoMgr) SuspendInvestigation(_ string) error {
	m.suspendCalled.Add(1)
	if m.cancelDelay > 0 {
		time.Sleep(m.cancelDelay)
	}
	if m.suspendErr != nil {
		return m.suspendErr
	}
	return m.cancelErr
}

func (m *takeoverAutoMgr) TransitionToUserDriving(_ string, _ string, _ []string) error {
	m.transitionCalled.Add(1)
	if m.cancelDelay > 0 {
		time.Sleep(m.cancelDelay)
	}
	if m.transitionErr != nil {
		return m.transitionErr
	}
	return nil
}

func (m *takeoverAutoMgr) ForceTransitionToUserDriving(_ string, _ string, _ []string) error {
	return nil
}
func (m *takeoverAutoMgr) UpgradeToInteractive(_ string, _ string, _ []string) error {
	return nil
}

func (m *takeoverAutoMgr) FindPendingByRemediationID(_ string) (string, bool) { return "", false }
func (m *takeoverAutoMgr) LaunchDeferredInvestigation(_ string) error         { return nil }
func (m *takeoverAutoMgr) GetLatestRCASummaryByRemediationID(_ string) (string, bool) {
	return "", false
}
func (m *takeoverAutoMgr) GetLatestRCAResultByRemediationID(_ string) (*katypes.InvestigationResult, bool) {
	return nil, false
}
func (m *takeoverAutoMgr) StartInvestigation(_ context.Context, _ session.InvestigateFunc, _ map[string]string) (string, error) {
	return "", nil
}
func (m *takeoverAutoMgr) Subscribe(_ context.Context, _ string) (<-chan session.InvestigationEvent, error) {
	return nil, nil
}
func (m *takeoverAutoMgr) EmitSessionEndedByRR(_, _ string)                      {}
func (m *takeoverAutoMgr) GetSessionLazySink(_ string) (*session.LazySink, bool) { return nil, false }
func (m *takeoverAutoMgr) WaitForCompletionByRemediationID(_ string) <-chan struct{} {
	if m.waitCh != nil {
		return m.waitCh
	}
	return tools.ClosedChan()
}

// takeoverSessMgr mocks mcpinternal.SessionManager for takeover tests.
type takeoverSessMgr struct {
	takeoverSession *mcpinternal.InteractiveSession
	takeoverErr     error
	releaseErr      error
	driverSession   *mcpinternal.InteractiveSession
	driverActive    bool
	releaseCalled   atomic.Int32
}

func (m *takeoverSessMgr) Takeover(_ context.Context, _ string, _ mcpinternal.UserInfo) (*mcpinternal.InteractiveSession, error) {
	return m.takeoverSession, m.takeoverErr
}

func (m *takeoverSessMgr) Release(_ string, _ string) error {
	m.releaseCalled.Add(1)
	return m.releaseErr
}

func (m *takeoverSessMgr) GetDriver(_ string) (*mcpinternal.InteractiveSession, error) {
	return m.driverSession, nil
}

func (m *takeoverSessMgr) IsDriverActive(_ string) bool {
	return m.driverActive
}

func (m *takeoverSessMgr) TouchActivity(_ string)                                {}
func (m *takeoverSessMgr) StoreSignalContext(_ string, _ *katypes.SignalContext) {}
func (m *takeoverSessMgr) GetSignalContext(_ string) *katypes.SignalContext      { return nil }

// recordingToolMetrics captures metric calls for assertion.
type recordingToolMetrics struct {
	takeoverOutcomes []string
	sessionStarted   int
	sessionEnded     int
	leaseContentions int
	commandDurations []float64
	mu               sync.Mutex
}

func (m *recordingToolMetrics) RecordInteractiveSessionStarted() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessionStarted++
}

func (m *recordingToolMetrics) RecordInteractiveSessionEnded() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessionEnded++
}

func (m *recordingToolMetrics) RecordInteractiveCommandDuration(_, _ string, d float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.commandDurations = append(m.commandDurations, d)
}

func (m *recordingToolMetrics) RecordInteractiveTakeover(outcome string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.takeoverOutcomes = append(m.takeoverOutcomes, outcome)
}

func (m *recordingToolMetrics) RecordInteractiveLeaseContention() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.leaseContentions++
}

// takeoverRunner mocks tools.InvestigatorRunner for takeover tests.
type takeoverRunner struct {
	response string
	err      error
	delay    time.Duration
	called   atomic.Int32
}

func (m *takeoverRunner) RunInteractiveTurn(_ context.Context, _ []tools.LLMMessage, _ string) (string, error) {
	m.called.Add(1)
	if m.delay > 0 {
		time.Sleep(m.delay)
	}
	return m.response, m.err
}

func (m *takeoverRunner) RunRCAExtraction(_ context.Context, _ []tools.LLMMessage, _ string) (*katypes.InvestigationResult, error) {
	return &katypes.InvestigationResult{RCASummary: "mock RCA"}, nil
}

func (m *takeoverRunner) InvestigationTotals(_ context.Context, _ string) katypes.InvestigationTotals {
	return katypes.InvestigationTotals{}
}

func (m *takeoverRunner) RunWorkflowDiscovery(_ context.Context, _ katypes.SignalContext, _ *katypes.InvestigationResult, _ *prompt.EnrichmentData, _ string) (*katypes.InvestigationResult, error) {
	return &katypes.InvestigationResult{RCASummary: "mock RCA", WorkflowID: "mock-wf"}, nil
}

func (m *takeoverRunner) RunFullInvestigation(_ context.Context, _ katypes.SignalContext) (*katypes.InvestigationResult, error) {
	return &katypes.InvestigationResult{RCASummary: "mock RCA"}, nil
}

// takeoverRecon mocks mcpinternal.ContextReconstructor for takeover tests.
type takeoverRecon struct {
	turns []mcpinternal.ConversationTurn
	err   error
}

func (m *takeoverRecon) Reconstruct(_ context.Context, _ string, _ string) ([]mcpinternal.ConversationTurn, error) {
	return m.turns, m.err
}

var _ = Describe("kubernaut_investigate — Dynamic Takeover (PR4, BR-INTERACTIVE-004)", func() {

	var (
		autoMgr   *takeoverAutoMgr
		sessMgr   *takeoverSessMgr
		runner    *takeoverRunner
		recon     *takeoverRecon
		tool      *tools.InvestigateTool
		ctx       context.Context
		testUser  mcpinternal.UserInfo
		otherUser mcpinternal.UserInfo
	)

	BeforeEach(func() {
		testUser = mcpinternal.UserInfo{Username: "alice@example.com", Groups: []string{"sre"}}
		otherUser = mcpinternal.UserInfo{Username: "bob@example.com", Groups: []string{"dev"}}
		autoMgr = &takeoverAutoMgr{
			findResult: "auto-session-123",
			findOK:     true,
		}
		sessMgr = &takeoverSessMgr{
			takeoverSession: &mcpinternal.InteractiveSession{
				SessionID:     "interactive-session-456",
				CorrelationID: "rr-001",
				ActingUser:    testUser,
				StartedAt:     time.Now(),
			},
			driverActive: true,
			driverSession: &mcpinternal.InteractiveSession{
				SessionID:     "interactive-session-456",
				CorrelationID: "rr-001",
				ActingUser:    testUser,
			},
		}
		runner = &takeoverRunner{response: "LLM response here"}
		recon = &takeoverRecon{}
		tool = tools.NewInvestigateTool(sessMgr, runner, recon, autoMgr)
		ctx = context.Background()
	})

	Describe("UT-KA-TAKE-001: Takeover timing race — TransitionToUserDriving returns ErrSessionTerminal after lease acquired", func() {
		It("should succeed with takeover_started when autonomous session is already terminal (H4: lease-first)", func() {
			autoMgr.transitionErr = session.ErrSessionTerminal

			input := tools.InvestigateInput{
				RRID:   "rr-001",
				Action: tools.ActionTakeover,
			}
			out, err := tool.Handle(ctx, input, testUser)
			Expect(err).NotTo(HaveOccurred(), "H4: ErrSessionTerminal after lease acquired is not an error")
			Expect(out.Status).To(Equal("takeover_started"))
			Expect(out.SessionID).NotTo(BeEmpty())
			Expect(autoMgr.transitionCalled.Load()).To(Equal(int32(1)))
		})
	})

	Describe("UT-KA-TAKE-004: Concurrent takeover rejection — second takeover gets ErrLeaseHeld", func() {
		It("should return ErrCodeSessionActive when Lease is held by another driver", func() {
			sessMgr.takeoverErr = mcpinternal.ErrLeaseHeld

			input := tools.InvestigateInput{
				RRID:   "rr-001",
				Action: tools.ActionTakeover,
			}
			_, err := tool.Handle(ctx, input, otherUser)
			Expect(err).To(HaveOccurred())

			var mcpErr *tools.MCPError
			Expect(errors.As(err, &mcpErr)).To(BeTrue(), "error should be *MCPError")
			Expect(mcpErr.Code).To(Equal("session_active"))
			Expect(mcpErr.Details).To(HaveKey("driver"))
		})
	})

	Describe("UT-KA-TAKE-005: Explicit takeover required — action=message without prior takeover returns structured error", func() {
		It("should return ErrCodeNotDriving when no takeover has been performed", func() {
			sessMgr.driverActive = false
			sessMgr.driverSession = nil

			input := tools.InvestigateInput{
				RRID:    "rr-002",
				Action:  tools.ActionMessage,
				Message: "hello",
			}
			_, err := tool.Handle(ctx, input, testUser)
			Expect(err).To(HaveOccurred())

			var mcpErr *tools.MCPError
			Expect(errors.As(err, &mcpErr)).To(BeTrue(), "error should be *MCPError")
			Expect(mcpErr.Code).To(Equal("not_driving"))
		})
	})

	Describe("UT-KA-SESS-001: Session hijacking — different user cannot send message on another's session", func() {
		It("should reject message from non-driver user", func() {
			sessMgr.driverSession = &mcpinternal.InteractiveSession{
				SessionID:     "interactive-session-456",
				CorrelationID: "rr-001",
				ActingUser:    testUser,
			}

			input := tools.InvestigateInput{
				RRID:    "rr-001",
				Action:  tools.ActionMessage,
				Message: "I'm not the driver",
			}
			_, err := tool.Handle(ctx, input, otherUser)
			Expect(err).To(HaveOccurred())

			var mcpErr *tools.MCPError
			Expect(errors.As(err, &mcpErr)).To(BeTrue(), "error should be *MCPError")
			Expect(mcpErr.Code).To(Equal("session_active"))
		})
	})

	Describe("UT-KA-SESS-003: Concurrent lock contention — two messages serialize (second waits)", func() {
		It("should serialize concurrent messages on the same session via mutex", func() {
			runner.delay = 50 * time.Millisecond

			input := tools.InvestigateInput{
				RRID:    "rr-001",
				Action:  tools.ActionMessage,
				Message: "msg",
			}

			var wg sync.WaitGroup
			var order []int
			var orderMu sync.Mutex

			wg.Add(2)
			go func() {
				defer wg.Done()
				_, _ = tool.Handle(ctx, input, testUser)
				orderMu.Lock()
				order = append(order, 1)
				orderMu.Unlock()
			}()

			time.Sleep(5 * time.Millisecond) // Ensure first call enters mutex first
			go func() {
				defer wg.Done()
				_, _ = tool.Handle(ctx, input, testUser)
				orderMu.Lock()
				order = append(order, 2)
				orderMu.Unlock()
			}()

			wg.Wait()
			Expect(runner.called.Load()).To(Equal(int32(2)), "both calls should have been processed")
			Expect(order).To(Equal([]int{1, 2}), "second call should wait for first to complete")
		})
	})

	Describe("UT-KA-SESS-007: Double-complete returns not_found on second call", func() {
		It("should return structured not_found error when session already released", func() {
			sessMgr.releaseErr = nil

			input := tools.InvestigateInput{
				RRID:   "rr-001",
				Action: tools.ActionComplete,
			}

			// First complete succeeds
			out, err := tool.Handle(ctx, input, testUser)
			Expect(err).NotTo(HaveOccurred())
			Expect(out.Status).To(Equal("completed"))

			// After release, driver is no longer active
			sessMgr.driverActive = false
			sessMgr.driverSession = nil
			sessMgr.releaseErr = mcpinternal.ErrSessionNotFound

			// Second complete: session already released → structured error
			_, err = tool.Handle(ctx, input, testUser)
			Expect(err).To(HaveOccurred())
			var mcpErr *tools.MCPError
			Expect(errors.As(err, &mcpErr)).To(BeTrue())
			Expect(mcpErr.Code).To(Equal("not_found"))
		})
	})

	Describe("UT-KA-SESS-008: Message on completed session returns a typed no-session error", func() {
		It("should return structured not_driving error for message after session completes", func() {
			sessMgr.driverActive = false
			sessMgr.driverSession = nil

			input := tools.InvestigateInput{
				RRID:    "rr-001",
				Action:  tools.ActionMessage,
				Message: "hello",
			}
			_, err := tool.Handle(ctx, input, testUser)
			Expect(err).To(HaveOccurred())

			var mcpErr *tools.MCPError
			Expect(errors.As(err, &mcpErr)).To(BeTrue())
			Expect(mcpErr.Code).To(Equal("not_driving"))
		})
	})

	Describe("UT-KA-ERR-001: Structured errors contain code + human message + details", func() {
		It("should produce errors satisfying the error interface with structured fields", func() {
			mcpErr := &tools.MCPError{
				Code:    "session_active",
				Message: "Investigation is being driven by another user",
				Details: map[string]string{"driver": "alice@example.com"},
			}

			Expect(mcpErr.Error()).To(ContainSubstring("session_active"))
			Expect(mcpErr.Error()).To(ContainSubstring("Investigation is being driven by another user"))
			Expect(mcpErr.Code).To(Equal("session_active"))
			Expect(mcpErr.Message).NotTo(BeEmpty())
			Expect(mcpErr.Details["driver"]).To(Equal("alice@example.com"))
		})
	})

	// --- #1026: Failure-path metric emissions (BR-MONITORING-003) ---

	Describe("UT-KA-1026-001: handleStart emits start_failed when Lease held", func() {
		It("should emit RecordInteractiveTakeover(start_failed) on ErrLeaseHeld", func() {
			metrics := &recordingToolMetrics{}
			sessMgr.takeoverErr = mcpinternal.ErrLeaseHeld
			toolWithMetrics := tools.NewInvestigateTool(sessMgr, runner, recon, autoMgr,
				tools.WithToolMetrics(metrics),
			)

			input := tools.InvestigateInput{RRID: "rr-001", Action: tools.ActionStart}
			_, err := toolWithMetrics.Handle(ctx, input, testUser)
			Expect(err).To(HaveOccurred())

			Expect(metrics.takeoverOutcomes).To(ContainElement("start_failed"))
			Expect(metrics.leaseContentions).To(Equal(1))
		})
	})

	Describe("UT-KA-1026-002: handleStart emits start_failed on generic Takeover error", func() {
		It("should emit RecordInteractiveTakeover(start_failed) on generic session error", func() {
			metrics := &recordingToolMetrics{}
			sessMgr.takeoverErr = errors.New("k8s API unavailable")
			toolWithMetrics := tools.NewInvestigateTool(sessMgr, runner, recon, autoMgr,
				tools.WithToolMetrics(metrics),
			)

			input := tools.InvestigateInput{RRID: "rr-001", Action: tools.ActionStart}
			_, err := toolWithMetrics.Handle(ctx, input, testUser)
			Expect(err).To(HaveOccurred())

			Expect(metrics.takeoverOutcomes).To(ContainElement("start_failed"))
		})
	})

	Describe("UT-KA-1026-006: handleStart emits start_failed on ErrMaxSessionsReached", func() {
		It("should emit RecordInteractiveTakeover(start_failed) on max sessions", func() {
			metrics := &recordingToolMetrics{}
			sessMgr.takeoverErr = mcpinternal.ErrMaxSessionsReached
			toolWithMetrics := tools.NewInvestigateTool(sessMgr, runner, recon, autoMgr,
				tools.WithToolMetrics(metrics),
			)

			input := tools.InvestigateInput{RRID: "rr-001", Action: tools.ActionStart}
			_, err := toolWithMetrics.Handle(ctx, input, testUser)
			Expect(err).To(HaveOccurred())

			var mcpErr *tools.MCPError
			Expect(errors.As(err, &mcpErr)).To(BeTrue())
			Expect(mcpErr.Code).To(Equal("max_sessions"))
			Expect(metrics.takeoverOutcomes).To(ContainElement("start_failed"))
		})
	})

	Describe("UT-KA-1026-003: handleTakeover emits takeover_race_lost when Lease held", func() {
		It("should emit RecordInteractiveTakeover(takeover_race_lost) on ErrLeaseHeld", func() {
			metrics := &recordingToolMetrics{}
			sessMgr.takeoverErr = mcpinternal.ErrLeaseHeld
			toolWithMetrics := tools.NewInvestigateTool(sessMgr, runner, recon, autoMgr,
				tools.WithToolMetrics(metrics),
			)

			input := tools.InvestigateInput{RRID: "rr-001", Action: tools.ActionTakeover}
			_, err := toolWithMetrics.Handle(ctx, input, testUser)
			Expect(err).To(HaveOccurred())

			Expect(metrics.takeoverOutcomes).To(ContainElement("takeover_race_lost"))
			Expect(metrics.leaseContentions).To(Equal(1))
		})
	})

	Describe("UT-KA-1026-004: handleTakeover emits takeover_failed on generic Takeover error", func() {
		It("should emit RecordInteractiveTakeover(takeover_failed) on generic session error", func() {
			metrics := &recordingToolMetrics{}
			sessMgr.takeoverErr = errors.New("k8s API unavailable")
			toolWithMetrics := tools.NewInvestigateTool(sessMgr, runner, recon, autoMgr,
				tools.WithToolMetrics(metrics),
			)

			input := tools.InvestigateInput{RRID: "rr-001", Action: tools.ActionTakeover}
			_, err := toolWithMetrics.Handle(ctx, input, testUser)
			Expect(err).To(HaveOccurred())

			Expect(metrics.takeoverOutcomes).To(ContainElement("takeover_failed"))
		})
	})

	Describe("UT-KA-1026-005: handleTakeover emits takeover_failed when TransitionToUserDriving fails (non-terminal)", func() {
		It("should emit RecordInteractiveTakeover(takeover_failed) when transition fails", func() {
			metrics := &recordingToolMetrics{}
			autoMgr.transitionErr = errors.New("context manager unavailable")
			toolWithMetrics := tools.NewInvestigateTool(sessMgr, runner, recon, autoMgr,
				tools.WithToolMetrics(metrics),
			)

			input := tools.InvestigateInput{RRID: "rr-001", Action: tools.ActionTakeover}
			_, err := toolWithMetrics.Handle(ctx, input, testUser)
			Expect(err).To(HaveOccurred())

			Expect(metrics.takeoverOutcomes).To(ContainElement("takeover_failed"))
			Expect(metrics.sessionStarted).To(Equal(0), "session should not be counted as started on failure")
		})
	})

	// Regression test: H3 — handleComplete must emit interactive.completed audit
	// even when Release returns ErrSessionNotFound (race with timeout/disconnect).
	// Bug: early-return skipped emitInteractiveCompleted, leaving no audit trail
	// for sessions that were auto-released between driver validation and complete.
	Describe("UT-KA-TAKE-H3: Complete emits audit when Release returns ErrSessionNotFound (H3 regression)", func() {
		It("should emit interactive.completed audit even when session was already released", func() {
			auditRecorder := &recordingAuditStore{}
			toolWithAudit := tools.NewInvestigateTool(sessMgr, runner, recon, autoMgr,
				tools.WithAuditStore(auditRecorder, logr.Discard()),
			)

			// Session is active and driver is correct user — but Release will fail.
			sessMgr.releaseErr = mcpinternal.ErrSessionNotFound

			input := tools.InvestigateInput{
				RRID:   "rr-001",
				Action: tools.ActionComplete,
			}
			out, err := toolWithAudit.Handle(ctx, input, testUser)
			Expect(err).NotTo(HaveOccurred(), "H3: ErrSessionNotFound on Release should not propagate")
			Expect(out.Status).To(Equal("completed"))

			// H3 FIX: audit must be emitted with reason "complete_already_released"
			Expect(auditRecorder.events).NotTo(BeEmpty(),
				"H3: interactive.completed audit must be emitted even on ErrSessionNotFound")
			found := false
			for _, e := range auditRecorder.events {
				if e.EventType == "aiagent.interactive.completed" {
					Expect(e.Data["reason"]).To(Equal("complete_already_released"))
					found = true
				}
			}
			Expect(found).To(BeTrue(), "should find aiagent.interactive.completed event with reason=complete_already_released")
		})
	})

	// #2155: proves the AU-2/CC8.1-mapped aiagent.interactive.started audit
	// event (docs/services/kubernaut-agent/security/AUDIT_EVENT_CATALOG.md)
	// is unaffected by the completion-signal wait handleTakeover now performs
	// before reconstructing context. emitInteractiveStarted runs before the
	// (possibly-waiting) reconstruction call, so its session_id/acting_user
	// attribution must be correct regardless of how long that wait takes.
	Describe("UT-KA-2155-AUDIT-001: interactive.started audit (AU-2/CC8.1) is correctly attributed even when reconstruction waits on the completion signal", func() {
		It("should emit aiagent.interactive.started with correct session_id/acting_user while still waiting for the signal to close", func() {
			auditRecorder := &recordingAuditStore{}
			waitCh := make(chan struct{})
			autoMgr.waitCh = waitCh
			delayedRecon := &takeoverRecon{
				turns: []mcpinternal.ConversationTurn{
					{Role: "assistant", Content: "prior RCA landed just before the signal closed"},
				},
			}
			toolWithAudit := tools.NewInvestigateTool(sessMgr, runner, delayedRecon, autoMgr,
				tools.WithAuditStore(auditRecorder, logr.Discard()),
			)

			go func() {
				time.Sleep(20 * time.Millisecond)
				close(waitCh)
			}()

			input := tools.InvestigateInput{
				RRID:   "rr-001",
				Action: tools.ActionTakeover,
			}
			out, err := toolWithAudit.Handle(ctx, input, testUser)
			Expect(err).NotTo(HaveOccurred())
			Expect(out.Status).To(Equal("takeover_started"))
			Expect(out.Response).To(MatchRegexp(`[1-9]\d* prior turns reconstructed`),
				"#2155: the wait must have observed the result that landed once the signal closed")

			found := false
			for _, e := range auditRecorder.events {
				if e.EventType == audit.EventTypeInteractiveStarted {
					found = true
					Expect(e.SessionID).To(Equal("interactive-session-456"),
						"AU-2/CC8.1: interactive.started must carry the correct session_id even though reconstruction waited")
					Expect(e.ActingUser).To(Equal(testUser.Username),
						"AU-2/CC8.1: interactive.started must attribute the correct acting_user even though reconstruction waited")
					Expect(e.CorrelationID).To(Equal("rr-001"))
				}
			}
			Expect(found).To(BeTrue(), "aiagent.interactive.started must be emitted on takeover regardless of the completion-signal wait outcome")
		})
	})
})
