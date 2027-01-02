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
	"encoding/json"
	"errors"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/httputil"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ka"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ratelimit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/tools"
)

// =============================================================================
// #2853 (AF-CRIT-2 from #1351): AF-side per-user concurrent session cap.
//
// BR-RBAC-005, SOC2 AC-2 / FedRAMP AU-2.
//
// UserLimiter.AcquireSession is enforced on the kubernaut_investigate
// production path (both MCP-bridge and A2A lanes converge on
// HandleInvestigationMCPWithRegistry), AFTER the reconnect/takeover barriers
// (rejectKnownActiveSession preflight + KA's session_active race barrier), so
// a same-user reconnection handback never consumes a second slot.
//
// Wiring Manifest rows:
//   - SessionLimiter acquire  (UT-AF-1351-003, UT-AF-1351-005)
//   - SessionLimiter release — cleanup closure  (UT-AF-1351-004)
//   - SessionLimiter release — pooled path      (UT-AF-1351-007)
//   - reconnect does not re-acquire             (UT-AF-1351-006)
// =============================================================================

// newSessionCapLimiter builds a UserLimiter whose janitor cadence is inert for
// the test's lifetime, so only acquire/release calls move the counter.
func newSessionCapLimiter(maxSessions int) *ratelimit.UserLimiter {
	return ratelimit.NewUserLimiter(ratelimit.PerUserConfig{
		MaxConcurrentSessions: maxSessions,
		CleanupInterval:       time.Hour,
		MaxAge:                time.Hour,
	})
}

// sessionCapUserCtx returns a context carrying the given authenticated user,
// mirroring both production lanes (MCP bridge and A2A agent) which resolve the
// slot owner via auth.UserIdentityFromContext.
func sessionCapUserCtx(username string) context.Context {
	return auth.WithUserIdentity(context.Background(), &auth.UserIdentity{
		Username: username,
		Groups:   []string{"system:authenticated"},
	})
}

// liveSessionStartFn builds a StartInvestigationFn whose event channel never
// closes during the test: the non-blocking bridge goroutine holds the session
// slot until NonBlockingBridgeTTL, matching a live investigation.
func liveSessionStartFn(sessionID string) func(ctx context.Context, args ka.StartInvestigationArgs) (*ka.StartInvestigationResult, error) {
	eventCh := make(chan ka.InvestigationEvent, 10)
	return func(_ context.Context, _ ka.StartInvestigationArgs) (*ka.StartInvestigationResult, error) {
		return &ka.StartInvestigationResult{
			SessionID: sessionID,
			Status:    "autonomous_started",
			Events:    eventCh,
			Closer:    func() {},
		}, nil
	}
}

// immediateCleanupStartFn builds a StartInvestigationFn with no Events channel:
// HandleInvestigationMCPWithRegistry invokes cleanup synchronously, releasing
// the session slot right away (the "session ended at start" shape).
func immediateCleanupStartFn(sessionID string, closerCalled *int32) func(ctx context.Context, args ka.StartInvestigationArgs) (*ka.StartInvestigationResult, error) {
	return func(_ context.Context, _ ka.StartInvestigationArgs) (*ka.StartInvestigationResult, error) {
		return &ka.StartInvestigationResult{
			SessionID: sessionID,
			Status:    "autonomous_started",
			Closer:    func() { atomic.AddInt32(closerCalled, 1) },
		}, nil
	}
}

// sessionCapActionReconnect is KA's reconnect action name, deduplicated per
// goconst (shared with the other occurrences in this package's test files).
const sessionCapActionReconnect = "reconnect"

var _ = Describe("AF per-user concurrent session cap (#2853, AF-CRIT-2, BR-RBAC-005, AC-2)", func() {

	Describe("UT-AF-1351-003: investigate acquires a per-user session slot on start", func() {
		It("should count each started investigation against the user's cap", func() {
			limiter := newSessionCapLimiter(2)
			mockMCP := &ka.MockMCPClient{
				StartInvestigationFn: liveSessionStartFn("sess-cap-003"),
			}
			cfg := &tools.InvestigateConfig{
				MCPClient:      mockMCP,
				SessionLimiter: limiter,
			}
			ctx := sessionCapUserCtx("alice")

			_, err := tools.HandleInvestigationMCPWithRegistry(ctx, cfg,
				tools.InvestigateMCPArgs{RRID: "rr-cap-003a"}, false, "")
			Expect(err).NotTo(HaveOccurred())

			By("slot 1 of 2 is held; a second investigation for the same user succeeds")
			_, err = tools.HandleInvestigationMCPWithRegistry(ctx, cfg,
				tools.InvestigateMCPArgs{RRID: "rr-cap-003b"}, false, "")
			Expect(err).NotTo(HaveOccurred())

			By("a different user's slot budget is unaffected (per-user isolation)")
			_, err = tools.HandleInvestigationMCPWithRegistry(sessionCapUserCtx("bob"), cfg,
				tools.InvestigateMCPArgs{RRID: "rr-cap-003c"}, false, "")
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Describe("UT-AF-1351-005: N+1th investigation is rejected with a typed rate-limit error", func() {
		It("should return an error wrapping httputil.ErrRateLimited when the cap is exhausted", func() {
			limiter := newSessionCapLimiter(1)
			var startCalls int32
			mockMCP := &ka.MockMCPClient{
				StartInvestigationFn: liveSessionStartFn("sess-cap-005"),
			}
			recorder := &auditRecorder{}
			cfg := &tools.InvestigateConfig{
				MCPClient:      mockMCP,
				SessionLimiter: limiter,
				Auditor:        recorder,
			}
			ctx := sessionCapUserCtx("alice")

			_, err := tools.HandleInvestigationMCPWithRegistry(ctx, cfg,
				tools.InvestigateMCPArgs{RRID: "rr-cap-005a"}, false, "")
			Expect(err).NotTo(HaveOccurred())

			By("the refused call never starts a KA session (CWE-770: no lease to leak)")
			mockMCP.StartInvestigationFn = func(_ context.Context, _ ka.StartInvestigationArgs) (*ka.StartInvestigationResult, error) {
				atomic.AddInt32(&startCalls, 1)
				return &ka.StartInvestigationResult{
					SessionID: "sess-cap-005b",
					Status:    "autonomous_started",
				}, nil
			}
			_, err = tools.HandleInvestigationMCPWithRegistry(ctx, cfg,
				tools.InvestigateMCPArgs{RRID: "rr-cap-005b"}, false, "")
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, httputil.ErrRateLimited)).To(BeTrue(),
				"the refusal must carry the RFC 7807 rate-limited sentinel, got: %v", err)
			Expect(atomic.LoadInt32(&startCalls)).To(Equal(int32(0)),
				"a refused start must never invoke StartInvestigation — the cap check precedes it")

			By("the refusal emits an auditable rate-limit denial with actor attribution (AU-2/AC-2)")
			var denial *audit.Event
			for _, e := range recorder.events {
				if e.Type == audit.EventRateLimitDenied {
					denial = e
				}
			}
			Expect(denial).NotTo(BeNil(), "EventRateLimitDenied must be emitted on cap refusal")
			Expect(denial.UserID).To(Equal("alice"))
			Expect(denial.Detail["rr_id"]).To(Equal("rr-cap-005b"))
			Expect(denial.Detail["limit_type"]).To(Equal("user_session"),
				"#2991 (AU-3): the emitter must write the schema key limit_type so the persisted payload carries the tier")
			Expect(denial.Detail["limit_value"]).To(Equal("1"),
				"#2991 round 2 (AU-3 parity): the configured session cap must persist as limit_value")
		})
	})

	Describe("UT-AF-1351-004: the session slot is released on cleanup (session end)", func() {
		It("should free the slot when the investigation ends synchronously (no events channel)", func() {
			limiter := newSessionCapLimiter(1)
			var closerCalled int32
			mockMCP := &ka.MockMCPClient{
				StartInvestigationFn: immediateCleanupStartFn("sess-cap-004", &closerCalled),
			}
			cfg := &tools.InvestigateConfig{
				MCPClient:      mockMCP,
				SessionLimiter: limiter,
			}
			ctx := sessionCapUserCtx("alice")

			_, err := tools.HandleInvestigationMCPWithRegistry(ctx, cfg,
				tools.InvestigateMCPArgs{RRID: "rr-cap-004a"}, false, "")
			Expect(err).NotTo(HaveOccurred())

			By("the first slot was released on cleanup; a new investigation is admitted")
			_, err = tools.HandleInvestigationMCPWithRegistry(ctx, cfg,
				tools.InvestigateMCPArgs{RRID: "rr-cap-004b"}, false, "")
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Describe("UT-AF-1351-006: a same-user reconnect does not consume a second slot", func() {
		It("should return the session_active handback, not a rate-limit refusal, when the user's own live session is re-joined", func() {
			limiter := newSessionCapLimiter(1)
			mockMCP := &ka.MockMCPClient{
				StartInvestigationFn: liveSessionStartFn("sess-cap-006"),
			}
			cfg := &tools.InvestigateConfig{
				MCPClient:      mockMCP,
				SessionLimiter: limiter,
			}
			ctx := sessionCapUserCtx("alice")

			_, err := tools.HandleInvestigationMCPWithRegistry(ctx, cfg,
				tools.InvestigateMCPArgs{RRID: "rr-cap-006"}, false, "")
			Expect(err).NotTo(HaveOccurred())

			By("the status preflight reports alice's own live interactive session")
			mockMCP.InvokeActionFn = func(_ context.Context, args ka.InvokeActionArgs) (*ka.InvokeActionResult, error) {
				switch args.Action {
				case "status":
					return &ka.InvokeActionResult{
						Status:   "active",
						Response: `{"mode":"interactive","driver":"alice"}`,
					}, nil
				case sessionCapActionReconnect:
					// #2817 join-replay handback: KA re-presents alice's own
					// still-active session.
					return &ka.InvokeActionResult{
						Status:    "reconnected",
						SessionID: "sess-cap-006",
					}, nil
				default:
					return &ka.InvokeActionResult{}, nil
				}
			}

			By("the join is handed back the live session (never re-acquiring a slot at cap)")
			result, err := tools.HandleInvestigationMCPWithRegistry(ctx, cfg,
				tools.InvestigateMCPArgs{RRID: "rr-cap-006"}, false, "")
			Expect(err).NotTo(HaveOccurred())
			Expect(result.Status).To(SatisfyAny(Equal("session_replay"), Equal("session_active")))
			Expect(result.Status).NotTo(Equal("rate limited"))
			Expect(errors.Is(err, httputil.ErrRateLimited)).To(BeFalse())
		})
	})

	Describe("UT-AF-1351-007: the pooled slot is held while the pooled session is live and freed when it ends", func() {
		It("should hold the slot through a non-terminal blocking exit and free it when the watch ends", func() {
			limiter := newSessionCapLimiter(1)
			// Live (never-closing, empty) event channel: the blocking
			// collector exits via the (test-shortened) inactivity timeout —
			// a NON-terminal exit, so the slot must stay held — and the
			// pooled terminal watch stays alive on the still-open channel.
			eventCh := make(chan ka.InvestigationEvent, 10)
			mockMCP := &ka.MockMCPClient{
				StartInvestigationFn: func(_ context.Context, _ ka.StartInvestigationArgs) (*ka.StartInvestigationResult, error) {
					return &ka.StartInvestigationResult{
						SessionID: "sess-cap-007",
						Status:    "autonomous_started",
						Events:    eventCh,
						Closer:    func() {},
						Session:   &capPoolSession{},
					}, nil
				},
			}
			pool := ka.NewKASessionPool(ka.PoolConfig{
				Factory: func(_ context.Context) (ka.PoolSession, error) {
					return &capPoolSession{}, nil
				},
				MaxEntries: 10,
			})
			cfg := &tools.InvestigateConfig{
				MCPClient:      mockMCP,
				SessionLimiter: limiter,
				Pool:           pool,
			}
			ctx := sessionCapUserCtx("alice")

			oldTimeout := tools.BridgeInactivityTimeout
			tools.BridgeInactivityTimeout = 50 * time.Millisecond
			DeferCleanup(func() { tools.BridgeInactivityTimeout = oldTimeout })

			By("the blocking investigation exits non-terminal (inactivity) and hands off to the pool")
			result, err := tools.HandleInvestigationMCPWithRegistry(ctx, cfg,
				tools.InvestigateMCPArgs{RRID: "rr-cap-007a"}, true, "")
			Expect(err).NotTo(HaveOccurred())
			Expect(result.Status).To(Equal("timed_out"),
				"a non-terminal exit must not free the slot")

			By("the slot is still held after handoff: the next investigation for the same user is refused")
			_, err = tools.HandleInvestigationMCPWithRegistry(ctx, cfg,
				tools.InvestigateMCPArgs{RRID: "rr-cap-007b"}, false, "")
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, httputil.ErrRateLimited)).To(BeTrue(),
				"the pooled path must keep holding the slot while the watch is alive")

			By("the events channel closes; the terminal watch exits and releases the slot")
			close(eventCh)

			By("a new investigation for the same user is eventually admitted")
			Eventually(func() error {
				_, err := tools.HandleInvestigationMCPWithRegistry(ctx, cfg,
					tools.InvestigateMCPArgs{RRID: "rr-cap-007c"}, false, "")
				return err
			}, "5s", "50ms").ShouldNot(HaveOccurred())
		})
	})

	Describe("UT-AF-1351-008: the blocking collector observing a terminal exit frees the slot immediately", func() {
		It("should release the slot when the collector consumes the terminal event, keeping the pooled connection for reuse", func() {
			limiter := newSessionCapLimiter(1)
			// Buffered terminal event consumed by the BLOCKING collector —
			// the pooled watch never sees it (CodeRabbit #2927 round-2:
			// session_ended/complete are collector-consumed); the slot must
			// still be freed at once, not at idle eviction.
			eventCh := make(chan ka.InvestigationEvent, 10)
			eventCh <- ka.InvestigationEvent{Type: ka.EventTypeComplete, Data: json.RawMessage(`{}`)}
			var poolSession capPoolSession
			mockMCP := &ka.MockMCPClient{
				StartInvestigationFn: func(_ context.Context, _ ka.StartInvestigationArgs) (*ka.StartInvestigationResult, error) {
					return &ka.StartInvestigationResult{
						SessionID: "sess-cap-008",
						Status:    "autonomous_started",
						Events:    eventCh,
						Closer:    func() {},
						Session:   &poolSession,
					}, nil
				},
			}
			pool := ka.NewKASessionPool(ka.PoolConfig{
				Factory: func(_ context.Context) (ka.PoolSession, error) {
					return &capPoolSession{}, nil
				},
				MaxEntries: 10,
			})
			cfg := &tools.InvestigateConfig{
				MCPClient:      mockMCP,
				SessionLimiter: limiter,
				Pool:           pool,
			}
			ctx := sessionCapUserCtx("alice")

			By("the blocking investigation completes (collector-consumed terminal event)")
			result, err := tools.HandleInvestigationMCPWithRegistry(ctx, cfg,
				tools.InvestigateMCPArgs{RRID: "rr-cap-008a"}, true, "")
			Expect(err).NotTo(HaveOccurred())
			Expect(result.Status).To(Equal("completed"))

			By("the slot was freed at completion: the next investigation is admitted immediately")
			_, err = tools.HandleInvestigationMCPWithRegistry(ctx, cfg,
				tools.InvestigateMCPArgs{RRID: "rr-cap-008b"}, false, "")
			Expect(err).NotTo(HaveOccurred())

			By("the pooled session itself was NOT closed — it remains reusable for discover/select")
			Expect(poolSession.isClosed()).To(BeFalse())
		})
	})
})

// capPoolSession is a minimal ka.PoolSession test double for the pooled-path
// release tests.
type capPoolSession struct {
	closed int32
}

func (s *capPoolSession) CallTool(_ context.Context, _ *mcp.CallToolParams) (*mcp.CallToolResult, error) {
	return &mcp.CallToolResult{}, nil
}

func (s *capPoolSession) Ping(_ context.Context, _ *mcp.PingParams) error { return nil }

func (s *capPoolSession) Close() error { atomic.AddInt32(&s.closed, 1); return nil }

func (s *capPoolSession) isClosed() bool { return atomic.LoadInt32(&s.closed) > 0 }
