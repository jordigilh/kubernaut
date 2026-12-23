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

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	adksession "google.golang.org/adk/v2/session"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/session"
)

// IT-AF-2903-WIRING: the Console session-transcript as-of read (#2903,
// BR-INTERACTIVE-013) is wired into the production router from the real
// session-infra seams. Proves the full dispatch chain — auth middleware,
// route registration, handler construction — by driving an authenticated
// GET through buildRouterConfig's router and observing the fail-closed
// not_found envelope for an unknown session (AC-6, CC7.2).
var _ = Describe("#2903 Console session-transcript wiring", func() {
	It("IT-AF-2903-WIRING-001 [BR-INTERACTIVE-013 SC-1]: an authenticated GET reaches the route and fails closed not_found for unknown sessions", func() {
		scheme := rrWiringScheme()
		sessionSvc := session.NewCRDSessionService(
			adksession.InMemoryService(),
			nil,
			scheme,
			"kubernaut-system",
		)

		auditor := &collectingAuditor{}
		params := testRouterBuildParams(&allowAllToolAuthorizer{})
		healthy := newSessionReadiness()
		healthy.markHealthyIfRunning()
		params.HDeps.SessInfra = &sessionInfra{
			SessionService: sessionSvc,
			Healthy:        healthy,
			StopFunc:       func() {},
		}
		params.HDeps.Auditor = auditor
		params.AuthMiddleware = func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next.ServeHTTP(w, r.WithContext(auth.WithUserIdentity(r.Context(),
					&auth.UserIdentity{Username: "alice@example.com", Groups: []string{"sre"}})))
			})
		}

		_, router, err := buildRouterConfig(params)
		Expect(err).NotTo(HaveOccurred())

		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
			"/api/v1/console/sessions/sess-never-created/events", http.NoBody))

		Expect(rec.Code).To(Equal(http.StatusNotFound),
			"an unknown session fails closed not_found through the production wiring")
		var envelope map[string]any
		Expect(json.Unmarshal(rec.Body.Bytes(), &envelope)).To(Succeed(),
			"the wired route must serve the typed state envelope, not the mux 404")
		Expect(envelope).To(HaveKeyWithValue("state", "not_found"))
	})
})
