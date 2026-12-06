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

package tools

import (
	"context"
	"sync"
	"time"

	"github.com/go-logr/logr"

	"github.com/jordigilh/kubernaut/internal/kubernautagent/audit"
	mcpinternal "github.com/jordigilh/kubernaut/internal/kubernautagent/mcp"
	"github.com/jordigilh/kubernaut/internal/kubernautagent/prompt"
	"github.com/jordigilh/kubernaut/internal/kubernautagent/session"
	katypes "github.com/jordigilh/kubernaut/pkg/kubernautagent/types"
)

// LLMMessage represents a single conversation message for the investigator.
type LLMMessage struct {
	Role    string
	Content string
}

// InvestigatorRunner is the interface for executing interactive LLM turns.
// Implemented by the real Investigator.RunInteractiveTurn via an adapter.
type InvestigatorRunner interface {
	RunInteractiveTurn(ctx context.Context, messages []LLMMessage, correlationID string) (string, error)
	// RunRCAExtraction appends a submit-RCA prompt to the conversation and
	// runs a single LLM call with submit_result as the only available tool.
	// Returns the parsed structured RCA as an InvestigationResult.
	RunRCAExtraction(ctx context.Context, messages []LLMMessage, correlationID string) (*katypes.InvestigationResult, error)
	// InvestigationTotals snapshots the cumulative per-RR accounting
	// (LLM turns, tool calls, prompt/completion/total tokens) across every
	// investigation leg for correlationID (#2387 Gap 2). Session assembly
	// points (discover_workflows Step 5, complete_no_action) converge their
	// final results onto these numbers. Raw provider counts, never costs.
	InvestigationTotals(ctx context.Context, correlationID string) katypes.InvestigationTotals
	// RunWorkflowDiscovery runs the autonomous Phase 3 pipeline (workflow
	// selection) using the structured RCA, signal context, and enrichment data.
	// Returns the full InvestigationResult including the selected workflow.
	RunWorkflowDiscovery(ctx context.Context, signal katypes.SignalContext, rcaResult *katypes.InvestigationResult, enrichData *prompt.EnrichmentData, correlationID string) (*katypes.InvestigationResult, error)
	// RunFullInvestigation executes the full autonomous RCA + workflow pipeline.
	// F4 (#1374): Used by handleStartAutonomous to wire real investigation logic.
	RunFullInvestigation(ctx context.Context, signal katypes.SignalContext) (*katypes.InvestigationResult, error)
}

// SignalContextResolver resolves the SignalContext for a given remediation ID.
// Used by discover_workflows and handleMessage to obtain the signal parameters
// needed for Phase 3 workflow discovery and interactive message context.
//
// Enrichment is handled internally by the investigator's enrichment pipeline
// (F5 #1374), so this interface only resolves the signal context.
type SignalContextResolver interface {
	ResolveSignalContext(ctx context.Context, rrID string) (*katypes.SignalContext, error)
}

// HTTPSessionCompleter bridges MCP tool completion to the HTTP session store.
// select_workflow and complete_no_action use this to transition the session
// from StatusUserDriving to StatusCompleted with the final InvestigationResult.
//
// ForceCompleteByRemediationID is a fallback for when FindUserDrivingByRemediationID
// returns not-found: the autonomous session may still be running (submitted after
// MCP start) or already completed (investigation finished before takeover). It
// locates the session by remediation ID regardless of status and forces completion.
type HTTPSessionCompleter interface {
	FindUserDrivingByRemediationID(rrID string) (string, bool)
	CompleteUserDriving(id string, result *katypes.InvestigationResult) error
	ForceCompleteByRemediationID(rrID string, result *katypes.InvestigationResult) error

	// PersistPendingDecisionResult attaches a preview InvestigationResult to a
	// still-UserDriving session so that a later CompleteUserDriving(id, nil)
	// -- as invoked by the inactivity-timeout/disconnect handlers -- preserves
	// the discovered-but-unconfirmed recommendation instead of finalizing as
	// has_workflow:false (#2019/#2020). See session.Store.SetPendingDecisionResult
	// for the full rationale.
	PersistPendingDecisionResult(id string, result *katypes.InvestigationResult)
}

// SessionMutexProvider exposes per-rrID mutexes for concurrency control.
// Shared by InvestigateTool, SelectWorkflowTool, and CompleteNoActionTool
// to prevent races on InteractiveSession state (DiscoveryResult, RCAResult).
type SessionMutexProvider interface {
	GetSessionMutex(rrID string) *sync.Mutex
}

// AutonomousSessionQuerier provides read-only lookups of autonomous
// investigation session state. Split out from AutonomousSessionManager for
// ISP (GO-ANTIPATTERN-AUDIT-2026-07-01 Phase 5) — none of these methods
// mutate session state.
type AutonomousSessionQuerier interface {
	FindByRemediationID(rrID string) (string, bool)
	// BR-INTERACTIVE-010: Find pending interactive session by remediation ID.
	FindPendingByRemediationID(rrID string) (string, bool)
	// BR-INTERACTIVE-010: Get RCA summary from latest completed session for context reconstruction.
	GetLatestRCASummaryByRemediationID(rrID string) (string, bool)
	// Get full RCA result from latest completed session for workflow discovery.
	GetLatestRCAResultByRemediationID(rrID string) (*katypes.InvestigationResult, bool)
	// #1384: Get the LazySink for a session so workflow_discovery can stream events.
	GetSessionLazySink(id string) (*session.LazySink, bool)
	// #2155: returns a channel that closes once the latest investigation
	// goroutine for rrID has fully finished mutating session state, letting
	// handleTakeover wait deterministically instead of retrying on a fixed
	// schedule. Always closes eventually (already-closed if there's nothing
	// to wait for).
	WaitForCompletionByRemediationID(rrID string) <-chan struct{}
}

// AutonomousSessionLifecycle provides suspension, user-driving transition,
// and start/subscribe control of autonomous investigation sessions. Used by
// handleTakeover to transition the running autonomous session to
// user-driven mode before acquiring the interactive Lease. Split out from
// AutonomousSessionManager for ISP (GO-ANTIPATTERN-AUDIT-2026-07-01 Phase 5).
//
// v1.5: TransitionToUserDriving replaces SuspendInvestigation in the takeover
// path (BR-INTERACTIVE-004, #774). It cancels the autonomous goroutine, sets
// StatusUserDriving, and writes identity metadata so the poll response carries
// acting_user / acting_user_groups to AA for Rego policy evaluation.
type AutonomousSessionLifecycle interface {
	CancelInvestigation(id string) error
	SuspendInvestigation(id string) error
	TransitionToUserDriving(id, username string, groups []string) error
	ForceTransitionToUserDriving(rrID, username string, groups []string) error
	// #1390: Upgrade a running autonomous session to interactive in-place.
	UpgradeToInteractive(id, username string, groups []string) error
	// BR-INTERACTIVE-010: Launch a deferred investigation for a pending session.
	LaunchDeferredInvestigation(id string) error
	// BR-MCP-002: Start an autonomous investigation and return the session ID.
	StartInvestigation(ctx context.Context, fn session.InvestigateFunc, metadata map[string]string) (string, error)
	// BR-MCP-003: Subscribe to the event channel for a running investigation, activating the LazySink.
	Subscribe(ctx context.Context, id string) (<-chan session.InvestigationEvent, error)
	// #2013: Emit a terminal session_ended event for a remediation ID's
	// user-driving session BEFORE the session completes, so AF's
	// WatchTerminalEvents (which has no timer-based safety net, #1438) is
	// notified promptly instead of relying on the 10-minute inactivity
	// timeout to eventually surface it.
	EmitSessionEndedByRR(rrID, reason string)
}

// AutonomousSessionManager composes the query and lifecycle role interfaces
// for InvestigateTool's single autoMgr dependency (*session.Manager in
// production). Kept as a named union — rather than inlining the two
// interfaces at the call site — so existing implementers/mocks (which
// already implement every method) need no changes (GO-ANTIPATTERN-AUDIT-2026-07-01
// Phase 5; see docs/architecture/audits for rationale).
type AutonomousSessionManager interface {
	AutonomousSessionQuerier
	AutonomousSessionLifecycle
}

// ClosedChan returns an already-closed channel. #2155: exported so test
// doubles implementing AutonomousSessionManager can return a no-op
// WaitForCompletionByRemediationID without each defining their own.
func ClosedChan() <-chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}

// RRExistenceChecker validates that a RemediationRequest exists before
// creating a Lease. Prevents orphaned Lease resources for non-existent RRs
// (HARM-004). Implemented by a thin K8s client wrapper at wiring time.
type RRExistenceChecker interface {
	RemediationRequestExists(ctx context.Context, rrID string) (bool, error)
}

// AgentSessionExistenceChecker reports whether an AgentSession CRD already
// exists for a given RemediationRequest ID. Used by
// upgradeOrCreateInteractiveSession (investigate_start.go) to distinguish a
// genuinely-fresh RR (no AgentSession anywhere -- createFreshInteractiveSession
// is the correct, only path) from one where AA has already created an
// AgentSession that KA's own dispatcher just hasn't registered into
// session.Manager yet (a race window, not a fresh-start case) -- see
// waitForRaceyDispatch's doc comment for the full incident this closes
// (#2189 CI evidence, E2E-FLEET-018). Implemented by a thin K8s client
// wrapper at wiring time, mirroring RRExistenceChecker's convention.
type AgentSessionExistenceChecker interface {
	AgentSessionExists(ctx context.Context, rrID string) (bool, error)
}

// runningSessionFinder reports whether KA has registered a running
// investigation for a remediation request. It is intentionally narrower than
// AutonomousSessionQuerier so completion guards can use the session.Manager
// lookup without expanding the HTTPSessionCompleter contract.
type runningSessionFinder interface {
	FindByRemediationID(rrID string) (string, bool)
}

// MessageRateLimiter enforces per-session rate limits on tool messages.
// Implemented by *mcp.SessionRateLimiter.
type MessageRateLimiter interface {
	Allow(sessionID string, messageSize int) error
}

// TimeoutTracker manages per-session inactivity timeouts.
// Implemented by *mcp.TimeoutManager.
type TimeoutTracker interface {
	StartTracking(sessionID string, notify func(msg string))
	ResetInactivity(sessionID string)
	StopTracking(sessionID string)
	// SetActiveCancel and ClearActiveCancel cascade session-inactivity
	// expiry into cancellation of an in-flight action's context (BR-KA-267,
	// #1949) — see withInactivityCancel below and mcp.TimeoutManager's
	// implementation for the full rationale.
	SetActiveCancel(sessionID string, cancel context.CancelFunc)
	ClearActiveCancel(sessionID string)
}

// AutoCloseTombstone tracks interactive sessions the backend recently
// auto-closed on its own, so a racing kubernaut_complete_no_action call can
// recognize "already resolved" instead of erroring (#2076, v1.6 clone of
// #2075). Implemented by *mcp.AutoCloseTombstone; written by
// autoCloseOnTerminalDiscovery (investigate_discovery.go), read by
// CompleteNoActionTool.Handle.
type AutoCloseTombstone interface {
	Mark(rrID string)
	WasRecentlyAutoClosed(rrID string) bool
}

// withInactivityCancel derives a cancellable context from ctx and registers
// its CancelFunc with the timeout tracker so that, if sessionID's inactivity
// timer expires while this action is still in flight, the action's context
// is actively torn down instead of the goroutine running unbounded past
// session expiry (BR-KA-267, #1949 — the TimeoutManager's inactivity clock
// previously had no way to reach into an in-flight tool call/LLM loop).
//
// The returned cleanup func MUST be called (via defer) by every caller once
// the guarded action completes, on every return path: it clears the
// registration first (so a session reused for a later, unrelated action
// never invokes a stale CancelFunc) and then cancels the derived context to
// free its resources.
func (t *InvestigateTool) withInactivityCancel(ctx context.Context, sessionID string) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	if t.timeoutTracker != nil {
		t.timeoutTracker.SetActiveCancel(sessionID, cancel)
	}
	return ctx, func() {
		if t.timeoutTracker != nil {
			t.timeoutTracker.ClearActiveCancel(sessionID)
		}
		cancel()
	}
}

// NopAutonomousManager is a no-op implementation for tests that exercise
// actions unrelated to autonomous session management (start, message, etc.).
type NopAutonomousManager struct{}

func (NopAutonomousManager) FindByRemediationID(string) (string, bool)                   { return "", false }
func (NopAutonomousManager) CancelInvestigation(string) error                            { return nil }
func (NopAutonomousManager) SuspendInvestigation(string) error                           { return nil }
func (NopAutonomousManager) TransitionToUserDriving(string, string, []string) error      { return nil }
func (NopAutonomousManager) ForceTransitionToUserDriving(string, string, []string) error { return nil }
func (NopAutonomousManager) UpgradeToInteractive(string, string, []string) error         { return nil }
func (NopAutonomousManager) FindPendingByRemediationID(string) (string, bool)            { return "", false }
func (NopAutonomousManager) LaunchDeferredInvestigation(string) error                    { return nil }
func (NopAutonomousManager) GetLatestRCASummaryByRemediationID(string) (string, bool) {
	return "", false
}
func (NopAutonomousManager) GetLatestRCAResultByRemediationID(string) (*katypes.InvestigationResult, bool) {
	return nil, false
}
func (NopAutonomousManager) StartInvestigation(context.Context, session.InvestigateFunc, map[string]string) (string, error) {
	return "", nil
}
func (NopAutonomousManager) Subscribe(context.Context, string) (<-chan session.InvestigationEvent, error) {
	// nolint:nilnil // no-op test double, never the production
	// AutonomousSessionManager (that's session.Manager) — nil channel/nil
	// error here just means this stub method is unused by the tests that
	// construct NopAutonomousManager (Issue #1546 Tier 2).
	return nil, nil
}
func (NopAutonomousManager) GetSessionLazySink(string) (*session.LazySink, bool) { return nil, false }
func (NopAutonomousManager) EmitSessionEndedByRR(string, string)                 {}
func (NopAutonomousManager) WaitForCompletionByRemediationID(string) <-chan struct{} {
	return ClosedChan()
}

// InvestigateTool handles the kubernaut_investigate MCP tool actions:
// start, message, complete, cancel, takeover, discover_workflows.
// BR-INTERACTIVE-001, BR-INTERACTIVE-004.
type InvestigateTool struct {
	sessions           mcpinternal.SessionManager
	runner             InvestigatorRunner
	recon              mcpinternal.ContextReconstructor
	autoMgr            AutonomousSessionManager
	httpCompleter      HTTPSessionCompleter
	signalResolver     SignalContextResolver
	rrChecker          RRExistenceChecker
	agentSessionExists AgentSessionExistenceChecker
	catalog            WorkflowCatalog
	metrics            ToolMetrics
	rateLimiter        MessageRateLimiter
	timeoutTracker     TimeoutTracker
	auditStore         audit.AuditStore
	autoCloseTombstone AutoCloseTombstone
	// discoverWatchdog bounds an interactive discover: if RunWorkflowDiscovery
	// has not completed within it, the watchdog goroutine terminal-closes the
	// session with the typed workflow_discovery_timeout reason (#2779).
	// Zero or negative means DefaultDiscoverWatchdogTimeout.
	discoverWatchdog time.Duration
	// sessionCloseOnce fences concurrent terminal closes for one session ID
	// (#2779): the watchdog and the handler's auto-close can race for a
	// slow-then-failing discover; entries live only for the close duration.
	sessionCloseOnce sync.Map
	logger           logr.Logger
	notifyFn         func(sessionID, msg string) // optional: delivers timeout warnings to client
	sessionMu        sync.Map                    // rrID -> *sync.Mutex (per-session serialization)
	reconHistory     sync.Map                    // rrID -> []LLMMessage (reconstructed context for LLM)
	interactiveTurns sync.Map                    // rrID -> struct{} (current session has a successful user turn)
	// cancelEvidence records rrIDs this process cancelled via an explicit
	// action=cancel (#2370 CodeRabbit AVNb9): the authoritative in-KA
	// evidence a later no-driver cancel retry checks before an AF-side
	// retry concludes "already cancelled by us". A transport-lost cancel
	// reply leaves the evidence behind; a cancel KA never received or
	// denied leaves none. Entries expire after cancelEvidenceTTL.
	cancelEvidence sync.Map // rrID -> cancelEvidenceEntry
}

// InvestigateOption configures optional dependencies for InvestigateTool.
type InvestigateOption func(*InvestigateTool)

// WithToolMetrics enables metrics recording on tool operations (PROD-01).
func WithToolMetrics(m ToolMetrics) InvestigateOption {
	return func(t *InvestigateTool) {
		if m != nil {
			t.metrics = m
		}
	}
}

// WithRateLimiter enables per-session message rate limiting (SEC-HIGH-01).
func WithRateLimiter(rl MessageRateLimiter) InvestigateOption {
	return func(t *InvestigateTool) {
		if rl != nil {
			t.rateLimiter = rl
		}
	}
}

// WithTimeoutTracker enables inactivity timeout tracking for sessions.
func WithTimeoutTracker(tt TimeoutTracker) InvestigateOption {
	return func(t *InvestigateTool) {
		if tt != nil {
			t.timeoutTracker = tt
		}
	}
}

// WithHTTPCompleter sets the HTTP session completer for bridging MCP complete
// to the HTTP session store. Without this, action:complete releases the MCP
// lease but does not update the HTTP session that the AA controller polls.
func WithHTTPCompleter(completer HTTPSessionCompleter) InvestigateOption {
	return func(t *InvestigateTool) {
		if completer != nil {
			t.httpCompleter = completer
		}
	}
}

// WithRRExistenceChecker enables pre-Lease validation that the target
// RemediationRequest exists (HARM-004: prevents orphaned Lease resources).
func WithRRExistenceChecker(checker RRExistenceChecker) InvestigateOption {
	return func(t *InvestigateTool) {
		if checker != nil {
			t.rrChecker = checker
		}
	}
}

// WithAgentSessionExistenceChecker enables the race guard in
// upgradeOrCreateInteractiveSession (investigate_start.go) that waits
// briefly for KA's own dispatcher to register an already-existing
// AgentSession into session.Manager, instead of immediately treating the RR
// as genuinely fresh and starting a duplicate, competing investigation.
func WithAgentSessionExistenceChecker(checker AgentSessionExistenceChecker) InvestigateOption {
	return func(t *InvestigateTool) {
		if checker != nil {
			t.agentSessionExists = checker
		}
	}
}

// WithNotifyFunc sets the callback for delivering timeout warnings to the client.
func WithNotifyFunc(fn func(sessionID, msg string)) InvestigateOption {
	return func(t *InvestigateTool) {
		if fn != nil {
			t.notifyFn = fn
		}
	}
}

// WithSignalContextResolver sets the resolver for obtaining SignalContext and
// EnrichmentData for Phase 3 workflow discovery.
func WithSignalContextResolver(resolver SignalContextResolver) InvestigateOption {
	return func(t *InvestigateTool) {
		if resolver != nil {
			t.signalResolver = resolver
		}
	}
}

// WithAuditStore enables audit event emission for interactive session lifecycle
// events (BR-INTERACTIVE-003, DD-INTERACTIVE-002).
func WithAuditStore(store audit.AuditStore, logger logr.Logger) InvestigateOption {
	return func(t *InvestigateTool) {
		if store != nil {
			t.auditStore = store
			t.logger = logger
		}
	}
}

// DefaultDiscoverWatchdogTimeout is the discover-level deadline (#2779):
// the healthy interactive discovery path completes in ~1.4s (live repro and
// CI; p99 single-digit seconds), so 30s is ~20x margin while still landing
// inside the console lane's 60s phase-label window — the session
// terminal-transitions visibly instead of zombieing until the 10-minute
// inactivity timeout.
const DefaultDiscoverWatchdogTimeout = 30 * time.Second

// WithDiscoverWatchdog overrides the discover-level watchdog deadline
// (#2779). A value <= 0 means DefaultDiscoverWatchdogTimeout — an explicit
// zero is NOT honored as "disable" and DOES reset any earlier option's
// value (stored unconditionally; the default is applied at use time in
// runWatchedDiscovery, per #2780 CodeRabbit). Tests shrink it to observe
// the timeout close deterministically.
//
// NOTE on the default's tension with other budgets (deliberate, #2779
// review finding 2): 30s is BELOW the configured ToolCallTimeout (60s
// default) and the alignment VerdictTimeout (30s). A legitimately slow
// single tool call can therefore be terminal-closed as
// workflow_discovery_timeout while still working. This is the accepted
// tradeoff: the console lane's 60s phase-label window requires the close
// to fire well inside it, the healthy observed p99 is single-digit
// seconds, and a typed terminal close is strictly better than the zombie
// the vanish class produces. Operators running legitimately slow
// discovery paths should raise it by constructing the tool with
// WithDiscoverWatchdog (currently test-only wiring; a first-class config
// field is the natural follow-up if operators need it).
func WithDiscoverWatchdog(d time.Duration) InvestigateOption {
	return func(t *InvestigateTool) {
		// #2780 CodeRabbit: store unconditionally — a later nonpositive
		// value resets to the default at use time instead of being ignored
		// next to an earlier positive option.
		t.discoverWatchdog = d
	}
}

// WithWorkflowCatalog injects the workflow catalog for enriching discovered
// workflow names in handleDiscoverWorkflows. DS is a hard dependency — KA does
// not start without it — so this option must always be provided in production.
func WithWorkflowCatalog(catalog WorkflowCatalog) InvestigateOption {
	return func(t *InvestigateTool) {
		t.catalog = catalog
	}
}

// WithInvestigateAutoCloseTombstone sets the tombstone that records
// sessions this tool auto-closes on its own (#2076, v1.6 clone of #2075),
// e.g. via no_matching_workflows, so a racing kubernaut_complete_no_action
// call can recognize the session as already resolved instead of erroring.
func WithInvestigateAutoCloseTombstone(tombstone AutoCloseTombstone) InvestigateOption {
	return func(t *InvestigateTool) {
		if tombstone != nil {
			t.autoCloseTombstone = tombstone
		}
	}
}

// NewInvestigateTool creates the tool handler with its dependencies.
// autoMgr is required — KA always runs with an autonomous session manager.
// Passing nil will panic to surface wiring bugs immediately.
func NewInvestigateTool(sessions mcpinternal.SessionManager, runner InvestigatorRunner, recon mcpinternal.ContextReconstructor, autoMgr AutonomousSessionManager, opts ...InvestigateOption) *InvestigateTool {
	if autoMgr == nil {
		panic("NewInvestigateTool: autoMgr must not be nil — KA requires an autonomous session manager")
	}
	t := &InvestigateTool{
		sessions: sessions,
		runner:   runner,
		recon:    recon,
		autoMgr:  autoMgr,
		logger:   logr.Discard(),
	}
	for _, opt := range opts {
		opt(t)
	}
	return t
}

// SubscribeEvents activates the LazySink for the given investigation session
// and returns the event channel. Used by registration.go to wire EventLogBridge
// for live event streaming via MCP LoggingMessage (BR-MCP-003).
func (t *InvestigateTool) SubscribeEvents(ctx context.Context, sessionID string) (<-chan session.InvestigationEvent, error) {
	return t.autoMgr.Subscribe(ctx, sessionID)
}

// getSessionMutex returns a per-rrID mutex for serializing concurrent requests.
func (t *InvestigateTool) getSessionMutex(rrID string) *sync.Mutex {
	val, _ := t.sessionMu.LoadOrStore(rrID, &sync.Mutex{})
	// LoadOrStore's stored value is always the *sync.Mutex{} literal above
	// (the only value ever stored into this map) -- a checked assertion
	// with a fallback would have to fabricate a *different* mutex, which
	// silently breaks the per-rrID mutual-exclusion guarantee this method
	// exists to provide, a worse failure mode than the panic it avoids.
	return val.(*sync.Mutex) //nolint:forcetypeassert
}

// GetSessionMutex implements SessionMutexProvider, exposing the per-rrID mutex
// for use by SelectWorkflowTool and CompleteNoActionTool.
func (t *InvestigateTool) GetSessionMutex(rrID string) *sync.Mutex {
	return t.getSessionMutex(rrID)
}

// Handle dispatches the input to the correct action handler.
func (t *InvestigateTool) Handle(ctx context.Context, input InvestigateInput, user mcpinternal.UserInfo) (InvestigateOutput, error) {
	if err := ValidateInput(input); err != nil {
		return InvestigateOutput{}, err
	}

	start := time.Now()
	output, err := t.dispatch(ctx, input, user)

	// PROD-01: Record command duration for all actions.
	if t.metrics != nil {
		t.metrics.RecordInteractiveCommandDuration("kubernaut_investigate", input.Action, time.Since(start).Seconds())
	}

	return output, err
}

func (t *InvestigateTool) dispatch(ctx context.Context, input InvestigateInput, user mcpinternal.UserInfo) (InvestigateOutput, error) {
	switch input.Action {
	case ActionStart:
		return t.handleStart(ctx, input, user)
	case ActionTakeover:
		return t.handleTakeover(ctx, input, user)
	case ActionMessage:
		return t.handleMessage(ctx, input, user)
	case ActionComplete:
		return t.handleComplete(input, user) //nolint:contextcheck // emitInteractiveCompleted uses audit.StoreBestEffort by design (ADR-038); see investigate_autonomous.go doc comment
	case ActionCancel:
		return t.handleCancel(input, user) //nolint:contextcheck // emitInteractiveCompleted uses audit.StoreBestEffort by design (ADR-038); see investigate_autonomous.go doc comment
	case ActionStatus:
		return t.handleStatus(input, user)
	case ActionReconnect:
		return t.handleReconnect(input, user)
	case ActionDiscoverWorkflows:
		return t.handleDiscoverWorkflows(ctx, input, user)
	case ActionStartAutonomous:
		return t.handleStartAutonomous(ctx, input, user)
	default:
		return InvestigateOutput{}, ErrInvalidAction
	}
}
