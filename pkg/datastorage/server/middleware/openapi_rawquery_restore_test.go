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

// Unit tests for the OpenAPI validation middleware's RawQuery restore
// (Issue #2837, CR remediation lane D7, real-chain ITR round).
//
// Business Requirements:
//   - BR-STORAGE-034 (request validation) / FedRAMP SI-10: the validation
//     gate must never sanitize a malformed query into a served request
//
// Test Plan scenario matrix (UT-DS-2833-*):
//
//	UT-DS-2833-026 handlers receive the ORIGINAL RawQuery after validation — kin-openapi's default-injection rewrite is undone [CR D7]
package middleware_test

import (
	"net/http"
	"net/http/httptest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/datastorage/server/middleware"
	kubelog "github.com/jordigilh/kubernaut/pkg/log"
)

var _ = Describe("BR-STORAGE-034/SI-10: OpenAPI middleware RawQuery restore (#2837 CR D7)", func() {
	var (
		validator *middleware.OpenAPIValidator
		handler   http.Handler
		seenQuery string
	)

	BeforeEach(func() {
		var err error
		validator, err = middleware.NewOpenAPIValidator(kubelog.NewLogger(kubelog.DefaultOptions()), nil)
		Expect(err).NotTo(HaveOccurred())

		seenQuery = ""
		next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seenQuery = r.URL.RawQuery
			w.WriteHeader(http.StatusOK)
		})
		handler = validator.Middleware(next)
	})

	serve := func(rawQuery string) *httptest.ResponseRecorder {
		// Path-only request, exactly like the production chi dispatch hands
		// the middleware (no scheme/host) — the executions route carries
		// defaults-eligible query parameters (limit, tier1Window,
		// tier2Window), which is what triggers kin-openapi@v0.153.0's
		// RawQuery rewrite in validate_request.go:221-223.
		r := httptest.NewRequest(http.MethodGet, "/api/v1/remediation-history/executions?"+rawQuery, http.NoBody)
		r.URL.RawQuery = rawQuery
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}

	It("UT-DS-2833-026 [BR-STORAGE-034, SI-10, CR-D7]: handlers receive the original RawQuery after kin validation — malformed escapes survive, defaults are not injected", func() {
		By("A malformed percent-escape arrives at the handler UNTOUCHED (kin's lenient Query() would have dropped it)")
		recorder := serve("correlationId=rr-x%2")
		Expect(recorder.Code).To(Equal(http.StatusOK), "the malformed pair is dropped leniently by kin — validation passes; the HANDLER now rejects it")
		Expect(seenQuery).To(Equal("correlationId=rr-x%2"),
			"the restore must undo kin-openapi's defaults-injection RawQuery rewrite: the handler sees the client's bytes and its strict parse 400s (IT-DS-2833-030)")

		By("A query with no sent parameters reaches the handler with NO injected schema defaults")
		recorder = serve("")
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(seenQuery).To(Equal(""),
			"kin would have rewritten this to injected limit/tier1Window/tier2Window defaults — handlers apply their own defaults at parse time")

		By("A well-formed query round-trips verbatim (regression guard)")
		recorder = serve("correlationId=rr-alpha&limit=3")
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(seenQuery).To(Equal("correlationId=rr-alpha&limit=3"))
	})
})
