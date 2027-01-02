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

package handler_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/handler"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ka"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/metrics"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/requestid"

	isv1alpha1 "github.com/jordigilh/kubernaut/api/investigationsession/v1alpha1"
	rrv1alpha1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
)

// fakeCancelFinalizer implements both the plain and force finalizer
// contracts for #2370 CodeRabbit F4 assertions.
type fakeCancelFinalizer struct {
	forceCalls      int
	plainCalls      int
	lastRR          string
	lastPhase       isv1alpha1.SessionPhase
	finalizeCtxDone bool
}

func (f *fakeCancelFinalizer) FinalizeSessionByRR(_ context.Context, _, rrName string, phase isv1alpha1.SessionPhase) error {
	f.plainCalls++
	f.lastRR = rrName
	f.lastPhase = phase
	return nil
}

func (f *fakeCancelFinalizer) ForceFinalizeSessionsByRR(ctx context.Context, _, rrName string, phase isv1alpha1.SessionPhase) error {
	f.forceCalls++
	f.lastRR = rrName
	f.lastPhase = phase
	f.finalizeCtxDone = ctx.Err() != nil
	return nil
}

// plainCancelFinalizer implements only the plain contract, proving the
// handler's fallback.
type plainCancelFinalizer struct {
	calls     int
	lastPhase isv1alpha1.SessionPhase
}

func (f *plainCancelFinalizer) FinalizeSessionByRR(_ context.Context, _, _ string, phase isv1alpha1.SessionPhase) error {
	f.calls++
	f.lastPhase = phase
	return nil
}

// #2370 (BR-API-022): browser-safe, idempotent interactive-investigation
// cancellation. Unit tier proves the business contract of the route handler;
// the KA-side active-driver authorization and session-release semantics it
// delegates to are proven by the KA suites (UT-KA-703-K07/K12, UT-KA-2370).
var _ = Describe("#2370 Console investigation cancellation", func() {
	var (
		invokedRRID   string
		invokedAction string
		kaError       error
		auditor       *fakeAuditor
		testUser      *auth.UserIdentity
		finalizer     *fakeCancelFinalizer
	)

	newCancelHandler := func(withRR bool, rrPhase rrv1alpha1.RemediationPhase, authorizer auth.ToolAuthorizer) http.Handler {
		invokedRRID = ""
		invokedAction = ""
		kaError = nil
		auditor = &fakeAuditor{}
		testUser = &auth.UserIdentity{Username: "sre@kubernaut.ai", Groups: []string{"sre"}}
		finalizer = &fakeCancelFinalizer{}

		typedClient := newBridgeTypedClient()
		if withRR {
			rr := rcRR("rr-2370")
			rr.Status.OverallPhase = rrPhase
			typedClient = newBridgeTypedClient(rr)
		}

		kaClient := &ka.MockMCPClient{
			InvokeActionFn: func(_ context.Context, args ka.InvokeActionArgs) (*ka.InvokeActionResult, error) {
				invokedRRID = args.RRID
				invokedAction = args.Action
				if kaError != nil {
					return nil, kaError
				}
				return &ka.InvokeActionResult{SessionID: "mcp-sess-2370", Status: "cancelled"}, nil
			},
		}
		return handler.NewConsoleInvestigationCancelHandler(kaClient, typedClient, "kubernaut-system", authorizer, finalizer, auditor, logr.Discard())
	}

	cancelPost := func(h http.Handler, target string) *httptest.ResponseRecorder {
		// PathValue only resolves through a ServeMux carrying the route
		// pattern, so the handler is always exercised through its mux.
		// requestid.Middleware mirrors the production router tier so the
		// audit RequestID assertion (CodeRabbit F2) sees a real ID.
		mux := http.NewServeMux()
		mux.Handle("POST /api/v1/console/investigations/{rrID}/cancel", requestid.Middleware(h))
		req := httptest.NewRequest(http.MethodPost, target, http.NoBody)
		req.Header.Set("X-Request-ID", "req-2370-test")
		req = req.WithContext(auth.WithUserIdentity(req.Context(), testUser))
		recorder := httptest.NewRecorder()
		mux.ServeHTTP(recorder, req)
		return recorder
	}

	Describe("UT-AF-2370-001: authenticated success", func() {
		It("cancels via KA with rr_id and action=cancel, returning 200 cancelled", func() {
			h := newCancelHandler(true, rrv1alpha1.PhaseExecuting, &allowAllAuthorizer{})
			response := cancelPost(h, "/api/v1/console/investigations/rr-2370/cancel")

			Expect(response.Code).To(Equal(http.StatusOK))
			Expect(response.Body.String()).To(ContainSubstring(`"status":"cancelled"`))
			Expect(response.Body.String()).To(ContainSubstring(`"idempotent":false`))
			Expect(invokedRRID).To(Equal("rr-2370"))
			Expect(invokedAction).To(Equal("cancel"))

			events := auditor.Events()
			Expect(events).To(HaveLen(1))
			Expect(events[0].Type).To(Equal(audit.EventKAResultReceived))
			Expect(events[0].UserID).To(Equal("sre@kubernaut.ai"))
			Expect(events[0].Detail["rr_id"]).To(Equal("rr-2370"))
			Expect(events[0].Detail["result_type"]).To(Equal("cancelled"))
			Expect(events[0].Detail["tool_outcome"]).To(Equal("success"))
			Expect(events[0].CorrelationID).To(Equal("rr-2370"), "audit events must carry the RR correlation (CodeRabbit F2)")
		})
	})

	Describe("UT-AF-2370-002: wrong user is rejected without changing the session", func() {
		It("maps KA's session_active rejection to 403 and audits the failure", func() {
			h := newCancelHandler(true, rrv1alpha1.PhaseExecuting, &allowAllAuthorizer{})
			kaError = ka.NewToolError("session_active", "Investigation is being driven by another user (map[driver:bob@example.com])")

			response := cancelPost(h, "/api/v1/console/investigations/rr-2370/cancel")

			Expect(response.Code).To(Equal(http.StatusForbidden))
			Expect(response.Body.String()).NotTo(ContainSubstring("bob@example.com"),
				"the other driver's identity must not be echoed to the caller")
			events := auditor.Events()
			Expect(events).To(HaveLen(1))
			Expect(events[0].Detail["tool_outcome"]).To(Equal("failure"))
		})
	})

	Describe("UT-AF-2370-003: unknown RR fails closed", func() {
		It("returns 404 without invoking KA", func() {
			h := newCancelHandler(false, rrv1alpha1.PhaseExecuting, &allowAllAuthorizer{})
			response := cancelPost(h, "/api/v1/console/investigations/rr-2370/cancel")

			Expect(response.Code).To(Equal(http.StatusNotFound))
			Expect(invokedRRID).To(BeEmpty(), "KA must not be invoked for an unknown RR")
		})
	})

	Describe("UT-AF-2370-004: terminal RR still cancels an active driver (CodeRabbit F8)", func() {
		It("invokes KA for a terminal RR and cancels the still-active driver", func() {
			h := newCancelHandler(true, rrv1alpha1.PhaseCompleted, &allowAllAuthorizer{})
			response := cancelPost(h, "/api/v1/console/investigations/rr-2370/cancel")

			Expect(response.Code).To(Equal(http.StatusOK))
			Expect(response.Body.String()).To(ContainSubstring(`"status":"cancelled"`))
			Expect(response.Body.String()).To(ContainSubstring(`"idempotent":false`))
			Expect(invokedRRID).To(Equal("rr-2370"),
				"a terminal RR's still-active interactive driver must be cancelled, not skipped")
			Expect(finalizer.forceCalls).To(Equal(1), "a successful cancel must finalize the IS as Cancelled")
		})

		It("returns the idempotent 200 for a terminal RR with no driver (KA not_found)", func() {
			h := newCancelHandler(true, rrv1alpha1.PhaseCompleted, &allowAllAuthorizer{})
			kaError = ka.NewToolError("not_found", "No active investigation found for this remediation")

			response := cancelPost(h, "/api/v1/console/investigations/rr-2370/cancel")

			Expect(response.Code).To(Equal(http.StatusOK))
			Expect(response.Body.String()).To(ContainSubstring(`"idempotent":true`))
			Expect(invokedRRID).To(Equal("rr-2370"))
			Expect(finalizer.forceCalls).To(Equal(0), "no driver acted: no IS finalization on the idempotent path")
			events := auditor.Events()
			Expect(events).To(HaveLen(1))
			Expect(events[0].Detail["status"]).To(Equal("already_cancelled"))
			Expect(events[0].CorrelationID).To(Equal("rr-2370"), "audit events must carry the RR correlation (CodeRabbit F2)")
			Expect(events[0].RequestID).To(Equal("req-2370-test"), "audit events must carry the request correlation (CodeRabbit F2)")
		})
	})

	Describe("UT-AF-2370-005: repeated cancellation is idempotent", func() {
		It("maps KA's typed not_found no-active-driver error to 200 idempotent", func() {
			h := newCancelHandler(true, rrv1alpha1.PhaseExecuting, &allowAllAuthorizer{})
			kaError = ka.NewToolError("not_found", "No active investigation found for this remediation")

			response := cancelPost(h, "/api/v1/console/investigations/rr-2370/cancel")

			Expect(response.Code).To(Equal(http.StatusOK))
			Expect(response.Body.String()).To(ContainSubstring(`"status":"cancelled"`))
			Expect(response.Body.String()).To(ContainSubstring(`"idempotent":true`))
			events := auditor.Events()
			Expect(events).To(HaveLen(1))
			Expect(events[0].Detail["tool_outcome"]).To(Equal("success"))
		})

		It("still classifies KA's rr_not_found as 404, not idempotent success", func() {
			h := newCancelHandler(true, rrv1alpha1.PhaseExecuting, &allowAllAuthorizer{})
			kaError = ka.NewToolError("rr_not_found", "RemediationRequest not found")

			response := cancelPost(h, "/api/v1/console/investigations/rr-2370/cancel")

			Expect(response.Code).To(Equal(http.StatusNotFound))
		})
	})

	Describe("UT-AF-2370-006: unauthenticated request is rejected", func() {
		It("returns 401 when no user identity is in the context", func() {
			h := newCancelHandler(true, rrv1alpha1.PhaseExecuting, &allowAllAuthorizer{})
			mux := http.NewServeMux()
			mux.Handle("POST /api/v1/console/investigations/{rrID}/cancel", h)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/console/investigations/rr-2370/cancel", http.NoBody)
			recorder := httptest.NewRecorder()
			mux.ServeHTTP(recorder, req)

			Expect(recorder.Code).To(Equal(http.StatusUnauthorized))
			Expect(invokedRRID).To(BeEmpty())
		})
	})

	Describe("UT-AF-2370-007: malformed references fail closed (SI-10)", func() {
		It("rejects an uppercase rr_id with 400", func() {
			h := newCancelHandler(true, rrv1alpha1.PhaseExecuting, &allowAllAuthorizer{})
			response := cancelPost(h, "/api/v1/console/investigations/RR-Bad/cancel")
			Expect(response.Code).To(Equal(http.StatusBadRequest))
		})

		It("rejects any query parameter with 400", func() {
			h := newCancelHandler(true, rrv1alpha1.PhaseExecuting, &allowAllAuthorizer{})
			response := cancelPost(h, "/api/v1/console/investigations/rr-2370/cancel?force=true")
			Expect(response.Code).To(Equal(http.StatusBadRequest))
		})
	})

	Describe("UT-AF-2370-009: authorization parity with the MCP bridge (AC-6, #2370 review finding 1)", func() {
		It("denies 403 before the RR read when the per-tool SAR rejects the cancel capability", func() {
			// withRR=false: the RR does not exist. A denial that ran
			// after the RR read would surface 404 instead, leaking
			// existence to an unauthorized caller.
			h := newCancelHandler(false, rrv1alpha1.PhaseExecuting, &dualAuthorizer{toolAllowed: false, consoleAllowed: true})
			response := cancelPost(h, "/api/v1/console/investigations/rr-2370/cancel")

			Expect(response.Code).To(Equal(http.StatusForbidden))
			Expect(invokedRRID).To(BeEmpty())
			events := auditor.Events()
			Expect(events).To(HaveLen(1))
			Expect(events[0].Type).To(Equal(audit.EventAuthAccessDenied))
			Expect(events[0].UserID).To(Equal("sre@kubernaut.ai"))
			Expect(events[0].Detail["user_role"]).To(Equal("sre"),
				"#2991 (AU-3): the JWT's group claims must persist as user_role")
		})

		It("denies 403 when the console-access gate rejects the caller", func() {
			h := newCancelHandler(false, rrv1alpha1.PhaseExecuting, &dualAuthorizer{toolAllowed: true, consoleAllowed: false})
			response := cancelPost(h, "/api/v1/console/investigations/rr-2370/cancel")

			Expect(response.Code).To(Equal(http.StatusForbidden))
			Expect(invokedRRID).To(BeEmpty())
			Expect(auditor.Events()).To(HaveLen(1))
		})

		It("fails closed 403 when no authorizer is configured", func() {
			h := newCancelHandler(true, rrv1alpha1.PhaseExecuting, nil)
			response := cancelPost(h, "/api/v1/console/investigations/rr-2370/cancel")

			Expect(response.Code).To(Equal(http.StatusForbidden))
			Expect(invokedRRID).To(BeEmpty())
		})
	})

	Describe("UT-AF-2370-010: KA-side RBAC denial maps to 403", func() {
		It("classifies KA's forbidden error as 403, not the generic 503", func() {
			h := newCancelHandler(true, rrv1alpha1.PhaseExecuting, &allowAllAuthorizer{})
			kaError = ka.NewToolError("forbidden", "Access denied: insufficient RBAC permissions")

			response := cancelPost(h, "/api/v1/console/investigations/rr-2370/cancel")

			Expect(response.Code).To(Equal(http.StatusForbidden))
			events := auditor.Events()
			Expect(events).To(HaveLen(1))
			Expect(events[0].Detail["tool_outcome"]).To(Equal("failure"))
		})
	})

	Describe("UT-AF-2370-013: transport errors never classify as idempotent success (CodeRabbit F7)", func() {
		It("maps a plain transport error containing no tool code to 503", func() {
			h := newCancelHandler(true, rrv1alpha1.PhaseExecuting, &allowAllAuthorizer{})
			kaError = fmt.Errorf("MCP call kubernaut_investigate: connection refused by bearer-token transport")

			response := cancelPost(h, "/api/v1/console/investigations/rr-2370/cancel")

			Expect(response.Code).To(Equal(http.StatusServiceUnavailable),
				"a transport failure must fail closed, never the idempotent 200")
			events := auditor.Events()
			Expect(events).To(HaveLen(1))
			Expect(events[0].Detail["tool_outcome"]).To(Equal("failure"))
			Expect(events[0].Detail["status"]).To(Equal("unavailable"))
		})
	})

	Describe("UT-AF-2370-014: successful cancel finalizes the IS as Cancelled (CodeRabbit F4)", func() {
		It("force-finalizes the RR's session to Cancelled after a successful cancel", func() {
			h := newCancelHandler(true, rrv1alpha1.PhaseExecuting, &allowAllAuthorizer{})
			response := cancelPost(h, "/api/v1/console/investigations/rr-2370/cancel")

			Expect(response.Code).To(Equal(http.StatusOK))
			Expect(finalizer.forceCalls).To(Equal(1))
			Expect(finalizer.lastRR).To(Equal("rr-2370"))
			Expect(finalizer.lastPhase).To(Equal(isv1alpha1.SessionPhaseCancelled))
			Expect(finalizer.plainCalls).To(Equal(0), "the force finalizer must be preferred when implemented")
		})

		It("does not finalize on denial or idempotent outcomes", func() {
			h := newCancelHandler(true, rrv1alpha1.PhaseExecuting, &allowAllAuthorizer{})
			kaError = ka.NewToolError("session_active", "Investigation is being driven by another user")
			cancelPost(h, "/api/v1/console/investigations/rr-2370/cancel")
			Expect(finalizer.forceCalls).To(Equal(0), "a denied cancel must leave the session unchanged")

			kaError = ka.NewToolError("not_found", "No active investigation found for this remediation")
			cancelPost(h, "/api/v1/console/investigations/rr-2370/cancel")
			Expect(finalizer.forceCalls).To(Equal(0), "the idempotent path performs no driver action to finalize")
		})

		It("falls back to the plain finalizer when the force variant is not implemented", func() {
			auditor = &fakeAuditor{}
			testUser = &auth.UserIdentity{Username: "sre@kubernaut.ai", Groups: []string{"sre"}}
			plain := &plainCancelFinalizer{}
			h := handler.NewConsoleInvestigationCancelHandler(
				&ka.MockMCPClient{InvokeActionFn: func(_ context.Context, _ ka.InvokeActionArgs) (*ka.InvokeActionResult, error) {
					return &ka.InvokeActionResult{SessionID: "mcp-sess-2370", Status: "cancelled"}, nil
				}},
				newBridgeTypedClient(rcRR("rr-2370")),
				"kubernaut-system",
				&allowAllAuthorizer{},
				plain,
				auditor,
				logr.Discard(),
			)
			response := cancelPost(h, "/api/v1/console/investigations/rr-2370/cancel")

			Expect(response.Code).To(Equal(http.StatusOK))
			Expect(plain.calls).To(Equal(1))
			Expect(plain.lastPhase).To(Equal(isv1alpha1.SessionPhaseCancelled))
		})
	})

	Describe("UT-AF-2370-025: finalization survives client disconnect (CodeRabbit round 2)", func() {
		It("runs the IS finalizer on a context detached from the cancelled request", func() {
			auditor = &fakeAuditor{}
			testUser = &auth.UserIdentity{Username: "sre@kubernaut.ai", Groups: []string{"sre"}}
			finalizer = &fakeCancelFinalizer{}

			reqCtx, cancelReq := context.WithCancel(context.Background())
			kaClient := &ka.MockMCPClient{
				InvokeActionFn: func(_ context.Context, _ ka.InvokeActionArgs) (*ka.InvokeActionResult, error) {
					// The browser tears the connection down the moment
					// the unload POST is answered — simulate the request
					// context dying right after KA succeeds.
					cancelReq()
					return &ka.InvokeActionResult{SessionID: "mcp-sess-2370", Status: "cancelled"}, nil
				},
			}
			h := handler.NewConsoleInvestigationCancelHandler(kaClient, newBridgeTypedClient(rcRR("rr-2370")), "kubernaut-system", &allowAllAuthorizer{}, finalizer, auditor, logr.Discard())

			mux := http.NewServeMux()
			mux.Handle("POST /api/v1/console/investigations/{rrID}/cancel", h)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/console/investigations/rr-2370/cancel", http.NoBody)
			req = req.WithContext(auth.WithUserIdentity(reqCtx, testUser))
			recorder := httptest.NewRecorder()
			mux.ServeHTTP(recorder, req)

			Expect(recorder.Code).To(Equal(http.StatusOK))
			Expect(finalizer.forceCalls).To(Equal(1),
				"the IS finalization must still run after the client disconnects")
			Expect(finalizer.finalizeCtxDone).To(BeFalse(),
				"the finalizer must receive a context detached from the cancelled request, not r.Context()")
		})
	})

	Describe("UT-AF-2370-026: a committed cancel whose reply was lost is finalized on retry (CodeRabbit AUrHP/AVNb9)", func() {
		It("finalizes when KA answers the retry from committed-cancel evidence, and only then", func() {
			h := newCancelHandler(true, rrv1alpha1.PhaseExecuting, &allowAllAuthorizer{})

			By("first attempt: KA commits but the reply is lost (transport error)")
			kaError = fmt.Errorf("MCP call kubernaut_investigate: connection reset mid-reply")
			response := cancelPost(h, "/api/v1/console/investigations/rr-2370/cancel")
			Expect(response.Code).To(Equal(http.StatusServiceUnavailable))
			Expect(finalizer.forceCalls).To(Equal(0), "an unacknowledged cancel must not finalize on the error path")

			By("retry: KA answers from its committed-cancel evidence (idempotent success)")
			kaError = nil
			response = cancelPost(h, "/api/v1/console/investigations/rr-2370/cancel")
			Expect(response.Code).To(Equal(http.StatusOK))
			Expect(response.Body.String()).To(ContainSubstring(`"idempotent":false`),
				"KA's evidence-backed answer is a real success result")
			Expect(finalizer.forceCalls).To(Equal(1),
				"the retry is the only repair path for a lost cancel reply: it must finalize Cancelled")
			Expect(finalizer.lastRR).To(Equal("rr-2370"))
		})

		It("does not finalize when KA reports not_found without committed-cancel evidence", func() {
			h := newCancelHandler(true, rrv1alpha1.PhaseExecuting, &allowAllAuthorizer{})

			By("first attempt fails before KA receives the request")
			kaError = fmt.Errorf("MCP call kubernaut_investigate: connection refused")
			response := cancelPost(h, "/api/v1/console/investigations/rr-2370/cancel")
			Expect(response.Code).To(Equal(http.StatusServiceUnavailable))

			By("retry: the driver completed or expired on its own — KA has no cancel evidence")
			kaError = ka.NewToolError("not_found", "No active investigation found for this remediation")
			response = cancelPost(h, "/api/v1/console/investigations/rr-2370/cancel")
			Expect(response.Code).To(Equal(http.StatusOK))
			Expect(response.Body.String()).To(ContainSubstring(`"idempotent":true`))
			Expect(finalizer.forceCalls).To(Equal(0),
				"an unresolved attempt is not proof of cancellation: the investigation's own terminal record stands")
		})

		It("does not finalize after a denial even when the driver later finishes", func() {
			h := newCancelHandler(true, rrv1alpha1.PhaseExecuting, &allowAllAuthorizer{})

			kaError = ka.NewToolError("session_active", "Investigation is being driven by another user")
			response := cancelPost(h, "/api/v1/console/investigations/rr-2370/cancel")
			Expect(response.Code).To(Equal(http.StatusForbidden))

			kaError = ka.NewToolError("not_found", "No active investigation found for this remediation")
			response = cancelPost(h, "/api/v1/console/investigations/rr-2370/cancel")
			Expect(response.Code).To(Equal(http.StatusOK))
			Expect(finalizer.forceCalls).To(Equal(0),
				"a denied cancel must not be retroactively recorded as a cancellation")
		})
	})

	Describe("UT-AF-2370-008: downstream failure fails closed", func() {
		It("maps an unclassified KA error to 503 and audits the failure", func() {
			h := newCancelHandler(true, rrv1alpha1.PhaseExecuting, &allowAllAuthorizer{})
			kaError = ka.NewToolError("internal_error", "Internal service error")

			response := cancelPost(h, "/api/v1/console/investigations/rr-2370/cancel")

			Expect(response.Code).To(Equal(http.StatusServiceUnavailable))
			events := auditor.Events()
			Expect(events).To(HaveLen(1))
			Expect(events[0].Detail["tool_outcome"]).To(Equal("failure"))
		})

		It("fails closed 503 when the KA client is not wired", func() {
			auditor = &fakeAuditor{}
			testUser = &auth.UserIdentity{Username: "sre@kubernaut.ai"}
			h := handler.NewConsoleInvestigationCancelHandler(nil, newBridgeTypedClient(rcRR("rr-2370")), "kubernaut-system", &allowAllAuthorizer{}, nil, auditor, logr.Discard())
			response := cancelPost(h, "/api/v1/console/investigations/rr-2370/cancel")
			Expect(response.Code).To(Equal(http.StatusServiceUnavailable))
		})
	})
})

var _ = Describe("#2370 Console investigation cancellation router wiring", func() {
	newRouter := func(authMiddleware func(http.Handler) http.Handler, consoleHandler http.Handler) http.Handler {
		router, err := handler.NewRouter(handler.RouterConfig{
			MetricsRegistry: metrics.NewRegistry(),
			A2AHandler:      http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
			MCPHandler:      http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
			PublicRoutes: handler.PublicRouteConfig{
				AgentCardHandler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
				BackendContract:  handler.BackendContractConfig{Incarnation: testBackendIncarnation},
			},
			AuthMiddleware:                    authMiddleware,
			ReadyChecker:                      func() bool { return true },
			ConsoleInvestigationCancelHandler: consoleHandler,
		})
		Expect(err).NotTo(HaveOccurred())
		return router
	}

	It("IT-AF-2370-R01 [BR-API-022]: registers the cancellation route in the authenticated middleware tier", func() {
		consoleHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})
		router := newRouter(func(next http.Handler) http.Handler { return next }, consoleHandler)

		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/v1/console/investigations/rr-alpha/cancel", http.NoBody))
		Expect(recorder.Code).To(Equal(http.StatusNoContent), "the cancellation route should dispatch")
	})

	It("IT-AF-2370-R02 [BR-API-022]: keeps the cancellation route behind the configured authentication middleware", func() {
		projectionReached := 0
		consoleHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			projectionReached++
			w.WriteHeader(http.StatusOK)
		})
		router := newRouter(func(http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusUnauthorized)
			})
		}, consoleHandler)

		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/v1/console/investigations/rr-alpha/cancel", http.NoBody))
		Expect(recorder.Code).To(Equal(http.StatusUnauthorized), "the auth middleware must gate the cancellation route")
		Expect(projectionReached).To(Equal(0), "the cancellation route may not reach the handler without passing the auth chain")
	})

	It("IT-AF-2370-R03 [BR-API-022]: rejects non-POST methods with 405 before the handler runs", func() {
		projectionReached := 0
		consoleHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			projectionReached++
			w.WriteHeader(http.StatusOK)
		})
		router := newRouter(func(next http.Handler) http.Handler { return next }, consoleHandler)

		for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, httptest.NewRequest(method, "/api/v1/console/investigations/rr-alpha/cancel", http.NoBody))
			Expect(recorder.Code).To(Equal(http.StatusMethodNotAllowed), "%s must be rejected with 405", method)
		}
		Expect(projectionReached).To(Equal(0))
	})
})
