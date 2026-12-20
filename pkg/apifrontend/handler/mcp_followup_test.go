package handler_test

// mcp_followup_test.go covers the AF-managed terminal-remediation follow-up
// session class (#2884, BR-INTERACTIVE-012) at the handler tier: the class
// dispatch, the fail-closed initialize gate chain, the reuse registry
// lifecycle (claim/bind/rollback/evict), the restricted tool grant, the
// started/disposed audit events with reason discrimination, the
// synthesized-DELETE lifetime-cap reaper, and the per-tool SAR gate.
// Cells: UT-AF-2884-001..005, 008, 011..013, 015..019 (TP-2884 §3).

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/handler"
	toolspkg "github.com/jordigilh/kubernaut/pkg/apifrontend/tools"
)

// followupDisposeReason mirrors the handler's hint constants for test
// assertions (the constants are unexported; the value is the contract).
func followupDisposeReason(reason string) string { return reason }

// stubFollowupResolver stubs the terminal-RR gate.
type stubFollowupResolver struct {
	phases map[string]string
}

// terminalRR builds a terminal RemediationRequest fixture for the typed
// fake client (ADR-057: controller namespace).
func terminalRR(namespace, name string) *remediationv1.RemediationRequest {
	completed := metav1.Now()
	return &remediationv1.RemediationRequest{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: remediationv1.RemediationRequestSpec{
			TargetResource: remediationv1.ResourceIdentifier{
				Kind:      "Deployment",
				Name:      "api-server",
				Namespace: "payments",
			},
		},
		Status: remediationv1.RemediationRequestStatus{
			OverallPhase: remediationv1.RemediationPhase("Completed"),
			CompletedAt:  &completed,
		},
	}
}

func (r *stubFollowupResolver) ResolveTerminalRR(_ context.Context, rrID string) (string, error) {
	if phase, ok := r.phases[rrID]; ok {
		if toolspkg.IsTerminalPhase(phase) {
			return phase, nil
		}
		return "", fmt.Errorf("remediation %q is not terminal (phase %q)", rrID, phase)
	}
	return "", fmt.Errorf("remediation %q not found", rrID)
}

// stubFollowupAnswerer records prompts and returns canned answers.
type stubFollowupAnswerer struct {
	mu        sync.Mutex
	prompts   []toolspkg.FollowupAnswerRequest
	answer    toolspkg.FollowupAnswer
	answerErr error
}

func (a *stubFollowupAnswerer) AnswerFollowup(_ context.Context, req toolspkg.FollowupAnswerRequest) (toolspkg.FollowupAnswer, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.prompts = append(a.prompts, req)
	return a.answer, a.answerErr
}

// followupTestStack assembles a production-shaped MCP handler with the
// follow-up class configured.
type followupTestStack struct {
	handler   http.Handler
	auditor   *fakeAuditor
	answerer  *stubFollowupAnswerer
	authorzr  *flippableAuthorizer
	resolver  *stubFollowupResolver
	cfg       *handler.FollowupConfig
	capOption time.Duration
}

func newFollowupTestStack() *followupTestStack {
	s := &followupTestStack{
		auditor:  &fakeAuditor{},
		answerer: &stubFollowupAnswerer{answer: toolspkg.FollowupAnswer{Text: "The remediation completed successfully."}},
		authorzr: &flippableAuthorizer{allowed: true},
		resolver: &stubFollowupResolver{phases: map[string]string{"rr-terminal-001": "Completed"}},
	}
	return s
}

func (s *followupTestStack) build() http.Handler {
	return s.buildWithTimeout(30 * time.Minute)
}

// bridgeCfg returns the bridge block the stack's build uses, so ad-hoc
// handler constructions (e.g. the disabled-gate cell) can carry an ACTIVE
// bridge and isolate the dispatcher's own gate (round-7 R7-2b).
func (s *followupTestStack) bridgeCfg() *handler.MCPBridgeConfig {
	return &handler.MCPBridgeConfig{
		K8sClient:   nil,
		TypedClient: nil,
		Namespace:   "kubernaut-system",
		Authorizer:  s.authorzr,
		Auditor:     s.auditor,
		Logger:      logr.Discard(),
		ToolTimeout: 2 * time.Second,
	}
}

func (s *followupTestStack) buildWithTimeout(sessionTimeout time.Duration) http.Handler {
	s.cfg = &handler.FollowupConfig{
		Enabled:     true,
		LifetimeCap: s.capOption,
		Resolver:    s.resolver,
		Authorizer:  s.authorzr,
		Auditor:     s.auditor,
		QueryDeps: toolspkg.FollowupConfig{
			K8sClient: newBridgeTypedClient(terminalRR("kubernaut-system", "rr-terminal-001")),
			Namespace: "kubernaut-system",
			Timeline: &stubTimeline{
				events: []toolspkg.FollowupTimelineEvent{
					{EventType: "workflow.executed", ActorID: "agent", ObservedAt: "2026-12-19T10:14:02Z", Summary: "execute completed"},
				},
			},
			Answerer: s.answerer,
			Auditor:  s.auditor,
		},
	}
	h, err := handler.NewMCPHandler(handler.MCPConfig{
		ServerName:    "kubernaut-apifrontend",
		ServerVersion: "v0.1.0",
		Enabled:       true,
		Bridge: &handler.MCPBridgeConfig{
			K8sClient:   nil,
			TypedClient: nil,
			Namespace:   "kubernaut-system",
			Authorizer:  s.authorzr,
			Auditor:     s.auditor,
			Logger:      logr.Discard(),
			ToolTimeout: 2 * time.Second,
		},
		Auditor:        s.auditor,
		Followup:       s.cfg,
		SessionTimeout: sessionTimeout,
	})
	Expect(err).NotTo(HaveOccurred())
	s.handler = h
	return h
}

// stubTimeline stubs the correlation audit timeline source.
type stubTimeline struct {
	events []toolspkg.FollowupTimelineEvent
	err    error
}

func (t *stubTimeline) FollowupTimeline(_ context.Context, _ string, _ time.Time) ([]toolspkg.FollowupTimelineEvent, error) {
	return t.events, t.err
}

// mcpInitializeFollowup performs the follow-up initialize handshake with the
// _meta discriminator; returns (recorder, sessionID).
func mcpInitializeFollowup(h http.Handler, rrID string, user *auth.UserIdentity) (*httptest.ResponseRecorder, string) {
	initReq := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "kubernaut-console", "version": "1.0"},
			"_meta": map[string]any{
				"kubernaut_session_type":     "followup",
				"kubernaut_followup_context": map[string]any{"rr_id": rrID},
			},
		},
	}
	rec := mcpPost(h, "", initReq, user)
	return rec, rec.Header().Get("Mcp-Session-Id")
}

// mcpListTools sends tools/list on a session.
func mcpListTools(h http.Handler, sessionID string, user *auth.UserIdentity) (int, string) {
	reqBody := map[string]any{"jsonrpc": "2.0", "id": 3, "method": "tools/list", "params": map[string]any{}}
	rec := mcpPost(h, sessionID, reqBody, user)
	return rec.Code, rec.Body.String()
}

// mcpDelete disposes a session.
func mcpDelete(h http.Handler, sessionID string, user *auth.UserIdentity) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodDelete, "/mcp", http.NoBody)
	req.Header.Set("Mcp-Session-Id", sessionID)
	if user != nil {
		req = req.WithContext(auth.WithUserIdentity(req.Context(), user))
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// postToolWithUser sends a tools/call with an explicit JSON-RPC id and
// identity (round-7 R7-1b/R7-4: id echo on the session-bound refusal path
// and per-request group changes under a constant username).
func postToolWithUser(h http.Handler, sessionID string, args map[string]any, id any, user *auth.UserIdentity) *httptest.ResponseRecorder {
	callReq := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      toolspkg.FollowupQueryToolName,
			"arguments": args,
		},
	}
	return mcpPost(h, sessionID, callReq, user)
}

// notTerminalPhase is the non-terminal phase the resolver stub returns for
// gate-refusal probes (goconst: three uses).
const notTerminalPhase = "Investigating"

func followupUser() *auth.UserIdentity {
	return &auth.UserIdentity{Username: "sre@corp", Groups: []string{"sre"}}
}

func (f *fakeAuditor) eventsOfType(t audit.EventType) []*audit.Event {
	var out []*audit.Event
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, ev := range f.events {
		if ev.Type == t {
			out = append(out, ev)
		}
	}
	return out
}

// flippableAuthorizer grants until flipped to deny (per-call gate test).
// Round-7 R7-4: the grant also requires the "sre" group — every existing
// cell uses followupUser() (groups ["sre"]), so flip semantics are
// preserved, and the group-revocation cell can drop the group while the
// username stays constant.
type flippableAuthorizer struct {
	mu      sync.Mutex
	allowed bool
}

func (a *flippableAuthorizer) Check(_ context.Context, _ string, groups []string, _ string) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.allowed {
		return false, nil
	}
	for _, g := range groups {
		if g == "sre" {
			return true, nil
		}
	}
	return false, nil
}

func (a *flippableAuthorizer) deny()  { a.mu.Lock(); a.allowed = false; a.mu.Unlock() }
func (a *flippableAuthorizer) allow() { a.mu.Lock(); a.allowed = true; a.mu.Unlock() }

var _ = Describe("AF follow-up session class (#2884, BR-INTERACTIVE-012)", func() {
	var (
		stack *followupTestStack
		h     http.Handler
		user  *auth.UserIdentity
	)

	BeforeEach(func() {
		stack = newFollowupTestStack()
		h = stack.build()
		user = followupUser()
	})

	It("UT-AF-2884-001: follow-up initialize for a terminal rr_id is accepted, session bound, started event emitted once", func() {
		rec, sessionID := mcpInitializeFollowup(h, "rr-terminal-001", user)
		Expect(rec.Code).To(Equal(http.StatusOK))
		Expect(sessionID).NotTo(BeEmpty())

		started := stack.auditor.eventsOfType(audit.EventFollowupSessionStarted)
		Expect(started).To(HaveLen(1))
		Expect(started[0].CorrelationID).To(Equal("rr-terminal-001"))
		Expect(started[0].UserID).To(Equal("sre@corp"))
		Expect(started[0].Detail["session_class"]).To(Equal("followup"))
		Expect(started[0].Detail["terminal_phase"]).To(Equal("Completed"))
	})

	It("UT-AF-2884-002: non-terminal rr_id is rejected fail-closed, audited, no session retained", func() {
		stack.resolver.phases["rr-active-001"] = notTerminalPhase
		rec, sessionID := mcpInitializeFollowup(h, "rr-active-001", user)
		Expect(rec.Code).To(Equal(http.StatusBadRequest))
		Expect(sessionID).To(BeEmpty())
		Expect(rec.Body.String()).To(ContainSubstring("not terminal"))

		refusals := stack.auditor.eventsOfType(audit.EventFollowupOutOfScopeRefused)
		Expect(refusals).To(HaveLen(1))
		Expect(refusals[0].Detail["reason"]).To(Equal("not_terminal"))
		// Round-4 AB1: the gate refusal correlates under the namespaced
		// request-scoped id — never the unverified caller-supplied rr_id,
		// which must not receive denial rows into its evidence history.
		Expect(refusals[0].CorrelationID).To(Equal("followup_init:1"),
			"numeric JSON-RPC id 1 namespaces verbatim")
		Expect(refusals[0].CorrelationID).NotTo(Equal("rr-active-001"))
		Expect(refusals[0].Detail["rr_id"]).To(Equal("rr-active-001"),
			"the requested target stays in the payload for forensic joins")
		Expect(refusals[0].Detail["refusal_correlation"]).To(Equal(refusals[0].CorrelationID))

		// No session retained: a valid re-initialize for a terminal rr_id works.
		rec2, sid2 := mcpInitializeFollowup(h, "rr-terminal-001", user)
		Expect(rec2.Code).To(Equal(http.StatusOK))
		Expect(sid2).NotTo(BeEmpty())
	})

	It("UT-AF-2884-003: absent session_type stays on the interactive class (stub path byte-identical)", func() {
		// Interactive initialize (no _meta) works unchanged.
		sid := mcpInitialize(h, user)
		Expect(sid).NotTo(BeEmpty())

		// Unknown session_type value also stays interactive.
		initReq := map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "initialize",
			"params": map[string]any{
				"protocolVersion": "2025-03-26",
				"capabilities":    map[string]any{},
				"clientInfo":      map[string]any{"name": "c", "version": "1"},
				"_meta":           map[string]any{"kubernaut_session_type": "unknown-class"},
			},
		}
		rec := mcpPost(h, "", initReq, user)
		Expect(rec.Code).To(Equal(http.StatusOK))
		Expect(rec.Header().Get("Mcp-Session-Id")).NotTo(BeEmpty())
	})

	It("UT-AF-2884-005: second initialize for the same (principal, rr_id) is a typed rejection carrying the existing session id", func() {
		_, sid := mcpInitializeFollowup(h, "rr-terminal-001", user)
		Expect(sid).NotTo(BeEmpty())

		rec2, sid2 := mcpInitializeFollowup(h, "rr-terminal-001", user)
		Expect(rec2.Code).To(Equal(http.StatusBadRequest))
		Expect(sid2).To(BeEmpty())
		Expect(rec2.Body.String()).To(ContainSubstring(sid))
		Expect(rec2.Body.String()).To(ContainSubstring("already exists"))

		// Round-4 AB1: claim-conflict refusals fire AFTER the terminal-RR
		// gate verified the rr_id, so they KEEP the verified correlation
		// (the round-2 I5 contract: reuse conflicts stay in the
		// remediation's reconstructable history).
		refusals := stack.auditor.eventsOfType(audit.EventFollowupOutOfScopeRefused)
		Expect(refusals).To(HaveLen(1))
		Expect(refusals[0].Detail["reason"]).To(Equal("session_exists"))
		Expect(refusals[0].CorrelationID).To(Equal("rr-terminal-001"))
	})

	It("UT-AF-2884-008: the follow-up tool set contains exactly kubernaut_followup_query; lifecycle/write tools absent", func() {
		_, sid := mcpInitializeFollowup(h, "rr-terminal-001", user)
		code, body := mcpListTools(h, sid, user)
		Expect(code).To(Equal(http.StatusOK))
		Expect(body).To(ContainSubstring(toolspkg.FollowupQueryToolName))
		Expect(body).NotTo(ContainSubstring("kubernaut_investigate\""))
		Expect(body).NotTo(ContainSubstring("kubernaut_message"))
		Expect(body).NotTo(ContainSubstring("kubernaut_approve"))
		Expect(body).NotTo(ContainSubstring("kubernaut_cancel"))

		// Excluded tool calls fail as unknown tool (fail-closed surface).
		_, callBody := mcpCallTool(h, sid, "kubernaut_investigate", map[string]any{"rr_id": "rr-terminal-001"}, user)
		Expect(callBody).To(ContainSubstring("unknown tool"))
	})

	It("UT-AF-2884-011: SAR gate fails closed without a grant (initialize + per-call), denials audited", func() {
		// Initialize-time denial.
		stack.authorzr.deny()
		rec, sid := mcpInitializeFollowup(h, "rr-terminal-001", user)
		Expect(rec.Code).To(Equal(http.StatusBadRequest))
		Expect(sid).To(BeEmpty())
		Expect(rec.Body.String()).To(ContainSubstring("not granted"))
		refusals := stack.auditor.eventsOfType(audit.EventFollowupOutOfScopeRefused)
		Expect(refusals).To(HaveLen(1))
		Expect(refusals[0].Detail["reason"]).To(Equal("sar_denied"))

		// Per-call denial: a session established under a grant that is
		// revoked before the next tool call fails closed (AC-6) and the
		// denial is audited (AU-12, parity with the interactive denyRBAC).
		stack.authorzr.allow()
		_, sid2 := mcpInitializeFollowup(h, "rr-terminal-001", user)
		Expect(sid2).NotTo(BeEmpty())
		stack.authorzr.deny()
		_, body := mcpCallTool(h, sid2, toolspkg.FollowupQueryToolName,
			map[string]any{"rr_id": "rr-terminal-001", "question": "what happened?"}, user)
		Expect(body).To(ContainSubstring("not granted"))

		perCallRefusals := stack.auditor.eventsOfType(audit.EventFollowupOutOfScopeRefused)
		foundPerCall := false
		for _, ev := range perCallRefusals {
			if ev.Detail["reason"] == "sar_denied" && ev.CorrelationID == "rr-terminal-001" {
				foundPerCall = true
			}
		}
		Expect(foundPerCall).To(BeTrue(), "the per-call SAR denial must be audited with rr_id correlation")
	})

	It("UT-AF-2884-012: client DELETE teardown audits followup_session_disposed with the client_delete hint and index-sourced principal", func() {
		_, sid := mcpInitializeFollowup(h, "rr-terminal-001", user)

		// Client dispose: hint recorded, teardown fires the disposed event
		// (the SDK's DELETE success code is 204 No Content).
		rec := mcpDelete(h, sid, user)
		Expect(rec.Code).To(Equal(http.StatusNoContent))

		disposed := stack.auditor.eventsOfType(audit.EventFollowupSessionDisposed)
		Expect(disposed).To(HaveLen(1))
		Expect(disposed[0].Detail["reason"]).To(Equal("client_delete"))
		Expect(disposed[0].CorrelationID).To(Equal("rr-terminal-001"))
		Expect(disposed[0].UserID).To(Equal("sre@corp"))
	})

	It("UT-AF-2884-012b: idle-TTL teardown (no client action) audits followup_session_disposed with the honest unknown default", func() {
		// Tiny idle timeout so the SDK's idle timer fires within the test
		// budget; no DELETE, no lifetime cap — the disposed event must carry
		// the unattributed-teardown default.
		shortIdle := stack.buildWithTimeout(2 * time.Second)

		_, sid := mcpInitializeFollowup(shortIdle, "rr-terminal-001", user)
		Expect(sid).NotTo(BeEmpty())

		Eventually(func() int {
			return len(stack.auditor.eventsOfType(audit.EventFollowupSessionDisposed))
		}, 15*time.Second, 500*time.Millisecond).Should(BeNumerically(">=", 1))

		disposed := stack.auditor.eventsOfType(audit.EventFollowupSessionDisposed)
		Expect(disposed[0].Detail["reason"]).To(Equal("unknown"),
			"an un-hinted teardown must not claim a specific cause it cannot verify")
		Expect(disposed[0].CorrelationID).To(Equal("rr-terminal-001"))
	})

	It("UT-AF-2884-018: follow-up disabled in config is rejected fail-closed with a typed error; interactive class unaffected", func() {
		// Round-7 R7-2b: the stack carries an ACTIVE bridge so the
		// rejection isolates the dispatcher's own disabled gate — not the
		// inactive-bridge term of the same condition. The positive cap
		// makes the construction exercise the reaper guard (flag pinned
		// by UT-AF-2884-018b in mcp_followup_internal_test.go).
		disabledCfg := *stack.cfg
		disabledCfg.Enabled = false
		disabledCfg.LifetimeCap = time.Hour
		disabledH, err := handler.NewMCPHandler(handler.MCPConfig{
			ServerName:     "kubernaut-apifrontend",
			ServerVersion:  "v0.1.0",
			Enabled:        true,
			Auditor:        stack.auditor,
			Bridge:         stack.bridgeCfg(),
			Followup:       &disabledCfg,
			SessionTimeout: 30 * time.Minute,
		})
		Expect(err).NotTo(HaveOccurred())

		rec, sid := mcpInitializeFollowup(disabledH, "rr-terminal-001", user)
		Expect(rec.Code).To(Equal(http.StatusBadRequest))
		Expect(sid).To(BeEmpty())
		Expect(rec.Body.String()).To(ContainSubstring("not available"))

		refusals := stack.auditor.eventsOfType(audit.EventFollowupOutOfScopeRefused)
		Expect(refusals).ToNot(BeEmpty())
		Expect(refusals[len(refusals)-1].Detail["reason"]).To(Equal("followup_unavailable"))

		// Interactive class unaffected on the same handler (bridge active).
		interactiveSid := mcpInitialize(disabledH, user)
		Expect(interactiveSid).NotTo(BeEmpty())
	})

	It("UT-AF-2884-013: the lifetime-cap reaper synthesizes the DELETE teardown with reason lifetime_cap", func() {
		stack.capOption = 400 * time.Millisecond
		h = stack.build()
		if stoppable, ok := h.(handler.StoppableFollowupReaper); ok {
			DeferCleanup(stoppable.StopFollowupReaper)
		}
		_, sid := mcpInitializeFollowup(h, "rr-terminal-001", user)
		Expect(sid).NotTo(BeEmpty())

		// The reaper tick is at least 1s; wait for the synthesized teardown.
		Eventually(func() int {
			return len(stack.auditor.eventsOfType(audit.EventFollowupSessionDisposed))
		}, 8*time.Second, 250*time.Millisecond).Should(BeNumerically(">=", 1))

		disposed := stack.auditor.eventsOfType(audit.EventFollowupSessionDisposed)
		Expect(disposed[0].Detail["reason"]).To(Equal("lifetime_cap"))
		// The reaper's DELETE must not be relabeled client_delete.
		Expect(disposed[0].Detail["reason"]).NotTo(Equal("client_delete"))
	})

	It("UT-AF-2884-013b: the lazy lifetime-cap backstop refuses queries on an expired session before the reaper tick", func() {
		// Tiny cap; the reaper is stopped via the exported teardown hook so
		// only the lazy backstop can refuse (CodeRabbit: control the reaper).
		stack.capOption = 300 * time.Millisecond
		h = stack.build()
		if stoppable, ok := h.(handler.StoppableFollowupReaper); ok {
			stoppable.StopFollowupReaper()
			DeferCleanup(stoppable.StopFollowupReaper)
		}
		_, sid := mcpInitializeFollowup(h, "rr-terminal-001", user)
		Expect(sid).NotTo(BeEmpty())

		time.Sleep(400 * time.Millisecond)

		_, body := mcpCallTool(h, sid, toolspkg.FollowupQueryToolName,
			map[string]any{"rr_id": "rr-terminal-001", "question": "still there?"}, user)
		Expect(body).To(ContainSubstring("exceeded its lifetime cap"))

		stack.answerer.mu.Lock()
		prompts := len(stack.answerer.prompts)
		stack.answerer.mu.Unlock()
		Expect(prompts).To(Equal(0), "no context may be assembled for an expired session")

		refusals := stack.auditor.eventsOfType(audit.EventFollowupOutOfScopeRefused)
		foundCapRefusal := false
		for _, ev := range refusals {
			if ev.Detail["reason"] == "lifetime_cap_expired" {
				foundCapRefusal = true
			}
		}
		Expect(foundCapRefusal).To(BeTrue(), "the expired-cap refusal must be audited")
	})

	It("UT-AF-2884-014b [AU-3]: a different principal replaying a known session id is rejected and audited", func() {
		_, sid := mcpInitializeFollowup(h, "rr-terminal-001", user)

		other := &auth.UserIdentity{Username: "other@corp", Groups: []string{"sre"}}
		_, body := mcpCallTool(h, sid, toolspkg.FollowupQueryToolName,
			map[string]any{"rr_id": "rr-terminal-001", "question": "what happened?"}, other)
		Expect(body).To(ContainSubstring("belongs to another principal"))

		stack.answerer.mu.Lock()
		prompts := len(stack.answerer.prompts)
		stack.answerer.mu.Unlock()
		Expect(prompts).To(Equal(0), "no context may be assembled for a replaying principal")

		refusals := stack.auditor.eventsOfType(audit.EventFollowupOutOfScopeRefused)
		foundMismatch := false
		for _, ev := range refusals {
			if ev.Detail["reason"] == "principal_mismatch" {
				foundMismatch = true
				Expect(ev.UserID).To(Equal("other@corp"))
				// I5: the refusal retains the remediation correlation.
				Expect(ev.CorrelationID).To(Equal("rr-terminal-001"))
				Expect(ev.Detail["rr_id"]).To(Equal("rr-terminal-001"))
				Expect(ev.Detail["bound_principal"]).To(Equal("sre@corp"))
			}
		}
		Expect(foundMismatch).To(BeTrue(), "the ownership rejection must be audited")

		// A mismatched DELETE is rejected too — and must NOT leave a
		// client_delete hint on a session it was refused to delete (a
		// later idle teardown would otherwise be misattributed).
		mismatchDelete := mcpDelete(h, sid, other)
		Expect(mismatchDelete.Code).To(Equal(http.StatusBadRequest))
		Expect(mismatchDelete.Body.String()).To(ContainSubstring("belongs to another principal"))

		// The rightful principal is unaffected afterwards: dispose still
		// carries the honest un-hinted reason, not client_delete.
		Expect(mcpDelete(h, sid, user).Code).To(Equal(http.StatusNoContent))
		Eventually(func() int {
			return len(stack.auditor.eventsOfType(audit.EventFollowupSessionDisposed))
		}, 2*time.Second, 100*time.Millisecond).Should(Equal(1))
		disposed := stack.auditor.eventsOfType(audit.EventFollowupSessionDisposed)
		Expect(disposed[0].Detail["reason"]).To(Equal(followupDisposeReason("client_delete")),
			"the rightful principal's own DELETE records the hint it earned")
	})

	It("UT-AF-2884-014c [I6/A6, AC-6]: interactive sessions are bound to their principal and DELETE enforces ownership", func() {
		// Interactive initialize (no _meta) under the granted user.
		interactiveSid := mcpInitialize(h, user)
		Expect(interactiveSid).NotTo(BeEmpty())

		// Owner disposal works.
		ownerDelete := mcpDelete(h, interactiveSid, user)
		Expect(ownerDelete.Code).To(Equal(http.StatusNoContent))

		// Re-initialize and prove cross-principal DELETE is refused.
		interactiveSid2 := mcpInitialize(h, user)
		other := &auth.UserIdentity{Username: "other@corp", Groups: []string{"sre"}}
		mismatch := mcpDelete(h, interactiveSid2, other)
		Expect(mismatch.Code).To(Equal(http.StatusBadRequest))
		Expect(mismatch.Body.String()).To(ContainSubstring("belongs to another principal"))

		refusals := stack.auditor.eventsOfType(audit.EventFollowupOutOfScopeRefused)
		foundInteractive := false
		for _, ev := range refusals {
			if ev.Detail["reason"] == "principal_mismatch" && ev.Detail["mcp_session_id"] == interactiveSid2 {
				foundInteractive = true
				Expect(ev.Detail["session_class"]).To(Equal("interactive"))
				Expect(ev.Detail["bound_principal"]).To(Equal("sre@corp"))
			}
		}
		Expect(foundInteractive).To(BeTrue(), "the interactive ownership rejection must be audited")

		// The session still works for the owner afterwards (not terminated
		// by the refused DELETE) — and the bound principal was not altered.
		ownerDelete2 := mcpDelete(h, interactiveSid2, user)
		Expect(ownerDelete2.Code).To(Equal(http.StatusNoContent))
	})

	It("UT-AF-2884-014d [I6]: interactive ownership is enforced even when follow-up is unconfigured (Followup == nil)", func() {
		noFollowupH, err := handler.NewMCPHandler(handler.MCPConfig{
			ServerName:    "kubernaut-apifrontend",
			ServerVersion: "v0.1.0",
			Enabled:       true,
			Auditor:       stack.auditor,
		})
		Expect(err).NotTo(HaveOccurred())
		if stoppable, ok := noFollowupH.(handler.StoppableFollowupReaper); ok {
			DeferCleanup(stoppable.StopFollowupReaper)
		}

		interactiveSid := mcpInitialize(noFollowupH, user)
		Expect(interactiveSid).NotTo(BeEmpty())

		other := &auth.UserIdentity{Username: "other@corp", Groups: []string{"sre"}}
		mismatch := mcpDelete(noFollowupH, interactiveSid, other)
		Expect(mismatch.Code).To(Equal(http.StatusBadRequest),
			"the always-on dispatcher enforces ownership even with Followup == nil")
		Expect(mismatch.Body.String()).To(ContainSubstring("belongs to another principal"))

		// Unknown session ids pass through to the SDK (404), and a Stop
		// without a started reaper must not deadlock (N1).
		unknown := mcpDelete(noFollowupH, "no-such-session", user)
		Expect(unknown.Code).To(Equal(http.StatusNotFound))
		if stoppable, ok := noFollowupH.(handler.StoppableFollowupReaper); ok {
			stoppable.StopFollowupReaper()
		}
	})

	It("UT-AF-2884-015: stub path (Bridge == nil) rejects follow-up fail-closed; interactive behavior unchanged", func() {
		cfg := *stack.cfg
		stubH, err := handler.NewMCPHandler(handler.MCPConfig{
			ServerName:    "kubernaut-apifrontend",
			ServerVersion: "v0.1.0",
			Enabled:       true,
			Auditor:       stack.auditor,
			Followup:      &cfg,
		})
		Expect(err).NotTo(HaveOccurred())

		rec, sid := mcpInitializeFollowup(stubH, "rr-terminal-001", user)
		Expect(rec.Code).To(Equal(http.StatusBadRequest))
		Expect(sid).To(BeEmpty())
		Expect(rec.Body.String()).To(ContainSubstring("not available"))

		// Interactive stub path unchanged: initialize works, tools/list is
		// the interactive stub set.
		interactiveSid := mcpInitialize(stubH, user)
		Expect(interactiveSid).NotTo(BeEmpty())
		_, body := mcpListTools(stubH, interactiveSid, user)
		Expect(body).To(ContainSubstring("kubernaut_list_remediations"))
	})

	It("UT-AF-2884-016: concurrent duplicate initializes create exactly one session; the loser gets a typed rejection", func() {
		var wg sync.WaitGroup
		results := make(chan int, 2)
		for range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				rec, _ := mcpInitializeFollowup(h, "rr-terminal-001", user)
				results <- rec.Code
			}()
		}
		wg.Wait()
		close(results)
		codes := []int{}
		for c := range results {
			codes = append(codes, c)
		}
		Expect(codes).To(ContainElement(http.StatusOK))
		Expect(codes).To(ContainElement(http.StatusBadRequest))
		accepted := 0
		for _, c := range codes {
			if c == http.StatusOK {
				accepted++
			}
		}
		Expect(accepted).To(Equal(1), "exactly one session may be created (atomic claim)")

		started := stack.auditor.eventsOfType(audit.EventFollowupSessionStarted)
		Expect(started).To(HaveLen(1))
	})

	It("UT-AF-2884-017: re-initialize after disposal succeeds (registry evicted via the teardown path)", func() {
		_, sid := mcpInitializeFollowup(h, "rr-terminal-001", user)
		Expect(mcpDelete(h, sid, user).Code).To(Equal(http.StatusNoContent))
		Eventually(func() int {
			return len(stack.auditor.eventsOfType(audit.EventFollowupSessionDisposed))
		}, 2*time.Second, 100*time.Millisecond).Should(Equal(1))

		// Repeated DELETE after disposal: stable 404, no dispose-audit spam.
		Expect(mcpDelete(h, sid, user).Code).To(Equal(http.StatusNotFound))
		Eventually(func() int {
			return len(stack.auditor.eventsOfType(audit.EventFollowupSessionDisposed))
		}, 2*time.Second, 100*time.Millisecond).Should(Equal(1))

		rec, sid2 := mcpInitializeFollowup(h, "rr-terminal-001", user)
		Expect(rec.Code).To(Equal(http.StatusOK))
		Expect(sid2).NotTo(BeEmpty())
		Expect(sid2).NotTo(Equal(sid))
	})

	It("UT-AF-2884-019: an initialize that fails after the claim does not block the (principal, rr_id) pair", func() {
		// A follow-up initialize the SDK refuses after session-creating
		// dispatch (missing Accept header -> transport-level 406, no
		// Mcp-Session-Id): the wrapper's request-scoped rollback must evict
		// the placeholder so the pair is never blocked (the SDK's
		// initialize-failed SessionClosed at streamable.go:764-769 is the
		// convergence backstop for other failure modes).
		badInit := map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "initialize",
			"params": map[string]any{
				"protocolVersion": "2025-03-26",
				"capabilities":    map[string]any{},
				"clientInfo":      map[string]any{"name": "c", "version": "1"},
				"_meta": map[string]any{
					"kubernaut_session_type":     "followup",
					"kubernaut_followup_context": map[string]any{"rr_id": "rr-terminal-001"},
				},
			},
		}
		data, _ := json.Marshal(badInit)
		req := httptest.NewRequest("POST", "/mcp", bytes.NewReader(data))
		req.Header.Set("Content-Type", "application/json")
		// No Accept header: the SDK's streamable transport rejects with 406
		// before assigning a session id.
		req = req.WithContext(auth.WithUserIdentity(req.Context(), user))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		Expect(rec.Header().Get("Mcp-Session-Id")).To(BeEmpty())
		// No session header means no bind: no false started event either.
		Expect(stack.auditor.eventsOfType(audit.EventFollowupSessionStarted)).To(BeEmpty())

		Eventually(func() int {
			rec2, sid2 := mcpInitializeFollowup(h, "rr-terminal-001", user)
			if rec2.Code == http.StatusOK && sid2 != "" {
				return 1
			}
			return 0
		}, 3*time.Second, 100*time.Millisecond).Should(Equal(1), "the (principal, rr_id) pair must not be blocked by a failed initialize")
	})

	It("UT-AF-2884-019b: a typed initialize failure that still assigns a session id emits no started event and does not block the pair", func() {
		// clientInfo as a number: the transport assigns the session id
		// (streamable.go:1860-1862) BEFORE the typed RPC handler rejects the
		// params — the exact false-started race CodeRabbit flagged.
		typedBad := map[string]any{
			"jsonrpc": "2.0",
			"id":      9,
			"method":  "initialize",
			"params": map[string]any{
				"protocolVersion": "2025-03-26",
				"capabilities":    map[string]any{},
				"clientInfo":      123,
				"_meta": map[string]any{
					"kubernaut_session_type":     "followup",
					"kubernaut_followup_context": map[string]any{"rr_id": "rr-terminal-001"},
				},
			},
		}
		data, _ := json.Marshal(typedBad)
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(data))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req = req.WithContext(auth.WithUserIdentity(req.Context(), user))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		// The SDK may or may not surface the session id on the error
		// response; either way no started event may be emitted.
		Expect(stack.auditor.eventsOfType(audit.EventFollowupSessionStarted)).To(BeEmpty(),
			"a typed initialize failure must not emit a false started event")

		// The pair is not blocked: a valid initialize succeeds right after
		// (the SDK's initialize-failure cleanup evicted the binding).
		Eventually(func() int {
			rec2, sid2 := mcpInitializeFollowup(h, "rr-terminal-001", user)
			if rec2.Code == http.StatusOK && sid2 != "" {
				return 1
			}
			return 0
		}, 3*time.Second, 100*time.Millisecond).Should(Equal(1))
	})

	// mcpInitializeFollowupRaw performs a follow-up initialize with an
	// explicit JSON-RPC id (round-4 AB1 normalization probes; round-7
	// R7-1b id-echo probes — the rr_id is always the non-terminal fixture).
	mcpInitializeFollowupRaw := func(h http.Handler, id any, user *auth.UserIdentity) *httptest.ResponseRecorder {
		initReq := map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"method":  "initialize",
			"params": map[string]any{
				"protocolVersion": "2025-03-26",
				"capabilities":    map[string]any{},
				"clientInfo":      map[string]any{"name": "c", "version": "1"},
				"_meta": map[string]any{
					"kubernaut_session_type":     "followup",
					"kubernaut_followup_context": map[string]any{"rr_id": "rr-active-001"},
				},
			},
		}
		return mcpPost(h, "", initReq, user)
	}

	It("UT-AF-2884-025 [round-7 R7-1b]: typed initialize rejections echo the client's request id byte-for-byte (no float64 rounding, no HTML escaping)", func() {
		stack.resolver.phases["rr-active-001"] = notTerminalPhase

		// Gate-refusal path (peek-extracted id): a large integer id must
		// not round-trip through float64.
		rec := mcpInitializeFollowupRaw(h, 9007199254740993, user)
		Expect(rec.Code).To(Equal(http.StatusBadRequest))
		Expect(rec.Body.String()).To(ContainSubstring(`"id":9007199254740993`),
			"the integer id echoes verbatim — 9007199254740992 would be float64 precision loss")
		Expect(rec.Body.String()).NotTo(ContainSubstring("9007199254740992"))

		// String id with an HTML-escapable character: the token round-trips
		// byte-for-byte. The request body is hand-built so the TEST's own
		// marshal cannot pre-escape the token (the fidelity under test is
		// the SERVER's encoder).
		rawBody := `{"jsonrpc":"2.0","id":"we<ird","method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"c","version":"1"},"_meta":{"kubernaut_session_type":"followup","kubernaut_followup_context":{"rr_id":"rr-active-001"}}}}`
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(rawBody))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(auth.WithUserIdentity(req.Context(), user))
		rec2 := httptest.NewRecorder()
		h.ServeHTTP(rec2, req)
		Expect(rec2.Code).To(Equal(http.StatusBadRequest))
		Expect(rec2.Body.String()).To(ContainSubstring(`"id":"we<ird"`),
			"the raw token survives unescaped through the server's encoder")
		Expect(rec2.Body.String()).NotTo(ContainSubstring(`\u003c`))
	})

	It("UT-AF-2884-026 [round-7 R7-1b/R7-4]: session-bound refusals echo the id via reqIDFromRequest; a revoked group denies the same username mid-session", func() {
		_, sid := mcpInitializeFollowup(h, "rr-terminal-001", user)
		Expect(sid).NotTo(BeEmpty())

		// Same username, unchanged groups: allowed (the tool call succeeds).
		okRec := postToolWithUser(h, sid, map[string]any{"rr_id": "rr-terminal-001", "question": "what?"},
			"we<ird-id", &auth.UserIdentity{Username: "sre@corp", Groups: []string{"sre"}})
		Expect(okRec.Code).To(Equal(http.StatusOK))

		// Same username, granting group REMOVED on the current request: the
		// dispatcher's current-identity SAR re-run denies and audits — and
		// the typed envelope echoes the request id from the session-bound
		// refusal path (reqIDFromRequest, not the initialize peek).
		refusalsBefore := len(stack.auditor.eventsOfType(audit.EventFollowupOutOfScopeRefused))
		deniedRec := postToolWithUser(h, sid, map[string]any{"rr_id": "rr-terminal-001", "question": "what?"},
			9007199254740993, &auth.UserIdentity{Username: "sre@corp", Groups: nil})
		Expect(deniedRec.Code).To(Equal(http.StatusBadRequest))
		Expect(deniedRec.Body.String()).To(ContainSubstring("not granted"))
		Expect(deniedRec.Body.String()).To(ContainSubstring(`"id":9007199254740993`),
			"the session-bound refusal echoes the id verbatim")

		refusals := stack.auditor.eventsOfType(audit.EventFollowupOutOfScopeRefused)
		Expect(len(refusals)).To(BeNumerically(">", refusalsBefore))
		last := refusals[len(refusals)-1]
		Expect(last.Detail["reason"]).To(Equal("sar_denied"))
		Expect(last.UserID).To(Equal("sre@corp"),
			"same username, group removed: the denial is attributed to the current identity")
	})

	It("UT-AF-2884-021 [round-4 AB1]: gate refusals correlate under the namespaced request id — string ids unquote, null and over-length ids fall back", func() {
		stack.resolver.phases["rr-active-001"] = notTerminalPhase

		// String id: unquoted and namespaced; a client choosing a real
		// rr_id as its id still cannot touch that remediation's history.
		rec := mcpInitializeFollowupRaw(h, "rr-terminal-001", user)
		Expect(rec.Code).To(Equal(http.StatusBadRequest))
		refusals := stack.auditor.eventsOfType(audit.EventFollowupOutOfScopeRefused)
		Expect(refusals).To(HaveLen(1))
		Expect(refusals[0].CorrelationID).To(Equal("followup_init:rr-terminal-001"),
			"the namespace prevents collision with the real rr_id correlation")

		// Null id: request-scoped UUID fallback, always queryable.
		rec2 := mcpInitializeFollowupRaw(h, nil, user)
		Expect(rec2.Code).To(Equal(http.StatusBadRequest))
		refusals2 := stack.auditor.eventsOfType(audit.EventFollowupOutOfScopeRefused)
		Expect(refusals2).To(HaveLen(2))
		Expect(refusals2[1].CorrelationID).To(HavePrefix("followup_init:"))
		Expect(refusals2[1].CorrelationID).NotTo(ContainSubstring("null"))
		Expect(len(refusals2[1].CorrelationID)).To(BeNumerically("<=", 255),
			"the namespaced correlation must fit the correlation_id VARCHAR(255)")

		// Over-length id: UUID fallback so the denial insert cannot fail.
		rec3 := mcpInitializeFollowupRaw(h, strings.Repeat("x", 300), user)
		Expect(rec3.Code).To(Equal(http.StatusBadRequest))
		refusals3 := stack.auditor.eventsOfType(audit.EventFollowupOutOfScopeRefused)
		Expect(refusals3).To(HaveLen(3))
		Expect(refusals3[2].CorrelationID).To(HavePrefix("followup_init:"))
		Expect(refusals3[2].CorrelationID).NotTo(ContainSubstring("xxxx"),
			"an id whose namespaced form would exceed the column falls back to a UUID")
		Expect(len(refusals3[2].CorrelationID)).To(BeNumerically("<=", 255))
	})

	It("UT-AF-2884-010 [AC-4]: session_id never forwards to KA; the query answers over the follow-up path only", func() {
		_, sid := mcpInitializeFollowup(h, "rr-terminal-001", user)
		code, body := mcpCallTool(h, sid, toolspkg.FollowupQueryToolName,
			map[string]any{"rr_id": "rr-terminal-001", "question": "what was the outcome?"}, user)
		Expect(code).To(Equal(http.StatusOK))
		Expect(body).To(ContainSubstring("The remediation completed successfully."))

		stack.answerer.mu.Lock()
		Expect(stack.answerer.prompts).To(HaveLen(1))
		prompt := stack.answerer.prompts[0].ContextPrompt
		stack.answerer.mu.Unlock()
		Expect(prompt).To(ContainSubstring("rr-terminal-001"))
		Expect(prompt).NotTo(ContainSubstring(sid), "AC-4: the KA session id must never reach the follow-up answerer prompt")
	})

	It("UT-AF-2884-014 [AC-4/AC-6]: a query whose rr_id differs from the session binding is refused and audited", func() {
		stack.resolver.phases["rr-other-002"] = "Completed"
		_, sid := mcpInitializeFollowup(h, "rr-terminal-001", user)

		_, body := mcpCallTool(h, sid, toolspkg.FollowupQueryToolName,
			map[string]any{"rr_id": "rr-other-002", "question": "what happened here?"}, user)
		Expect(body).To(ContainSubstring("does not match"))

		stack.answerer.mu.Lock()
		prompts := len(stack.answerer.prompts)
		stack.answerer.mu.Unlock()
		Expect(prompts).To(Equal(0), "no context may be assembled for the foreign RR")

		refusals := stack.auditor.eventsOfType(audit.EventFollowupOutOfScopeRefused)
		Expect(refusals).ToNot(BeEmpty())
		found := false
		for _, ev := range refusals {
			if ev.Detail["reason"] == "rr_id_mismatch" {
				found = true
			}
		}
		Expect(found).To(BeTrue(), "the mismatch refusal must be audited")
	})

	It("UT-AF-2884-009 [AU-2/AU-3, ASVS V7]: Q&A events carry rr_id correlation, principal and sanitized text", func() {
		_, sid := mcpInitializeFollowup(h, "rr-terminal-001", user)
		secret := "password=supersecret123"
		_, body := mcpCallTool(h, sid, toolspkg.FollowupQueryToolName,
			map[string]any{"rr_id": "rr-terminal-001", "question": "what happened? " + secret}, user)
		Expect(body).To(ContainSubstring("completed successfully"))

		received := stack.auditor.eventsOfType(audit.EventFollowupQueryReceived)
		Expect(received).To(HaveLen(1))
		Expect(received[0].CorrelationID).To(Equal("rr-terminal-001"))
		Expect(received[0].UserID).To(Equal("sre@corp"))
		Expect(received[0].Detail["question"]).NotTo(ContainSubstring("supersecret123"),
			"sanitization must be applied BEFORE the audit write (#2839 lesson)")

		delivered := stack.auditor.eventsOfType(audit.EventFollowupAnswerDelivered)
		Expect(delivered).To(HaveLen(1))
		Expect(delivered[0].Detail["answer"]).To(ContainSubstring("completed successfully"))
	})

	It("UT-AF-2884-007 [AC-6]: an out-of-scope question is refused; no answer is delivered to the client", func() {
		stack.answerer.answer = toolspkg.FollowupAnswer{OutOfScope: true}
		h = stack.build()
		_, sid := mcpInitializeFollowup(h, "rr-terminal-001", user)
		_, body := mcpCallTool(h, sid, toolspkg.FollowupQueryToolName,
			map[string]any{"rr_id": "rr-terminal-001", "question": "what is the weather?"}, user)
		Expect(body).To(ContainSubstring("outside the recorded scope"))
		Expect(body).NotTo(ContainSubstring("The remediation completed successfully."))

		refusals := stack.auditor.eventsOfType(audit.EventFollowupOutOfScopeRefused)
		Expect(refusals).ToNot(BeEmpty())
	})
})
