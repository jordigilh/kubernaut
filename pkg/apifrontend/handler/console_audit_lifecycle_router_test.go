package handler_test

import (
	"net/http"
	"net/http/httptest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/handler"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/metrics"
)

var _ = Describe("IT-AF-2749-009: Console audit lifecycle router wiring", func() {
	newRouter := func(authMiddleware func(http.Handler) http.Handler) http.Handler {
		router, err := handler.NewRouter(handler.RouterConfig{
			MetricsRegistry: metrics.NewRegistry(),
			A2AHandler:      http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
			MCPHandler:      http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
			PublicRoutes: handler.PublicRouteConfig{
				AgentCardHandler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
				BackendContract:  handler.BackendContractConfig{Incarnation: testBackendIncarnation},
			},
			AuthMiddleware:               authMiddleware,
			ReadyChecker:                 func() bool { return true },
			ConsoleAuditLifecycleHandler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }),
		})
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		return router
	}

	It("registers the audit lifecycle route in the authenticated middleware tier (GET only, AU-9)", func() {
		router := newRouter(func(next http.Handler) http.Handler { return next })

		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/audit/lifecycle?correlation_id=rr-123", http.NoBody))
		Expect(recorder.Code).To(Equal(http.StatusNoContent), "the GET route must dispatch")

		// AU-9: no mutation surface. The method-pattern mux rejects every
		// other method with 405 before the handler runs.
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, httptest.NewRequest(method, "/api/v1/console/audit/lifecycle?correlation_id=rr-123", http.NoBody))
			ExpectWithOffset(1, recorder.Code).To(Equal(http.StatusMethodNotAllowed), "method %s", method)
		}
	})

	It("keeps the audit lifecycle route behind the configured authentication middleware", func() {
		authCalls := 0
		router := newRouter(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				authCalls++
				next.ServeHTTP(w, r)
			})
		})

		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/audit/lifecycle?correlation_id=rr-123", http.NoBody))
		Expect(recorder.Code).To(Equal(http.StatusNoContent))
		Expect(authCalls).To(Equal(1), "the route must sit behind the auth middleware")
	})

	It("omits the route entirely when no handler is wired (fail-closed degradation)", func() {
		router, err := handler.NewRouter(handler.RouterConfig{
			MetricsRegistry: metrics.NewRegistry(),
			A2AHandler:      http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
			MCPHandler:      http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
			PublicRoutes: handler.PublicRouteConfig{
				AgentCardHandler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
				BackendContract:  handler.BackendContractConfig{Incarnation: testBackendIncarnation},
			},
			AuthMiddleware: func(next http.Handler) http.Handler { return next },
			ReadyChecker:   func() bool { return true },
		})
		Expect(err).NotTo(HaveOccurred())

		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/audit/lifecycle?correlation_id=rr-123", http.NoBody))
		Expect(recorder.Code).To(Equal(http.StatusNotFound), "an unwired route must not exist")
	})
})
