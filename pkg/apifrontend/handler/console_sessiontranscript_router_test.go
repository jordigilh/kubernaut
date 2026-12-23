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
	"net/http"
	"net/http/httptest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/handler"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/metrics"
)

var _ = Describe("IT-AF-2903-ROUTER: Console session-transcript router wiring", func() {
	newRouter := func(authMiddleware func(http.Handler) http.Handler) http.Handler {
		router, err := handler.NewRouter(handler.RouterConfig{
			MetricsRegistry: metrics.NewRegistry(),
			A2AHandler:      http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
			MCPHandler:      http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
			PublicRoutes: handler.PublicRouteConfig{
				AgentCardHandler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
				BackendContract:  handler.BackendContractConfig{Incarnation: testBackendIncarnation},
			},
			AuthMiddleware:                  authMiddleware,
			ReadyChecker:                    func() bool { return true },
			ConsoleSessionTranscriptHandler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }),
		})
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		return router
	}

	It("IT-AF-2903-ROUTER-001: registers the session-transcript route in the authenticated middleware tier (GET only, AU-9)", func() {
		router := newRouter(func(next http.Handler) http.Handler { return next })

		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/sessions/sess-1/events", http.NoBody))
		Expect(recorder.Code).To(Equal(http.StatusNoContent), "the GET route must dispatch")

		// AU-9: no mutation surface. The method-pattern mux rejects every
		// other method with 405 before the handler runs.
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, httptest.NewRequest(method, "/api/v1/console/sessions/sess-1/events", http.NoBody))
			Expect(recorder.Code).To(Equal(http.StatusMethodNotAllowed), "method %s", method)
		}

		// ocr-gate round-9: HEAD matches the "GET" pattern (Go 1.22
		// semantics), so it is NOT auto-rejected by the mux — it
		// dispatches into the authenticated tier, and the real
		// handler's in-handler 405 + Allow header is the rejection
		// (pinned in IT-AF-2903-005b). With this stub the dispatch
		// itself is observable as the stub's 204.
		headRecorder := httptest.NewRecorder()
		router.ServeHTTP(headRecorder, httptest.NewRequest(http.MethodHead, "/api/v1/console/sessions/sess-1/events", http.NoBody))
		Expect(headRecorder.Code).To(Equal(http.StatusNoContent), "HEAD dispatches into the authenticated tier; the handler rejects it in-handler")
	})

	It("IT-AF-2903-ROUTER-002: keeps the session-transcript route behind the configured authentication middleware", func() {
		authCalls := 0
		router := newRouter(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				authCalls++
				next.ServeHTTP(w, r)
			})
		})

		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/sessions/sess-1/events", http.NoBody))
		Expect(recorder.Code).To(Equal(http.StatusNoContent))
		Expect(authCalls).To(Equal(1), "the route must sit behind the auth middleware")
	})

	It("IT-AF-2903-ROUTER-003: omits the route entirely when no handler is wired (fail-closed degradation)", func() {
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
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/sessions/sess-1/events", http.NoBody))
		Expect(recorder.Code).To(Equal(http.StatusNotFound), "an unwired route must not exist")
	})
})
