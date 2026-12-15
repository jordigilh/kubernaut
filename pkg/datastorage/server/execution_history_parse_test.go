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

// Internal unit tests for the execution-history handler's request-parse
// seam (Issue #2833, CR remediation lane D7).
//
// Business Requirements:
//   - BR-AUDIT-005 v2.0 (FedRAMP SI-10: information input validation)
//
// Test Plan scenario matrix (UT-DS-2833-*):
//
//	UT-DS-2833-022 malformed percent-encoding is a 400 problem+json before scope selection [CR D7]
//
// DX note: in-package (white-box) because parseExecutionHistoryRequest is
// unexported; same convention as shutdown_test.go.
package server

import (
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// (Registered on the existing Server Shutdown Suite in shutdown_test.go:
// Ginkgo permits one RunSpecs per test binary.)

var _ = Describe("BR-AUDIT-005/SI-10: execution-history request parse (#2833 CR lane D7)", func() {
	newParseRecorder := func(rawQuery string) (*httptest.ResponseRecorder, *http.Request) {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/remediation-history/executions?"+rawQuery, http.NoBody)
		return httptest.NewRecorder(), r
	}

	It("UT-DS-2833-022 [BR-AUDIT-005, SI-10, CR-D7]: malformed percent-encoding is a 400 problem+json before scope selection", func() {
		h := &Handler{logger: logr.Discard()}

		By("A lone percent byte is undecodable — the strict parse rejects it")
		w, r := newParseRecorder("tier1Window=1h%")
		req, ok := h.parseExecutionHistoryRequest(w, r)
		Expect(ok).To(BeFalse())
		Expect(req).To(Equal(executionHistoryRequest{}), "no parsed state may leak from a rejected request")
		Expect(w.Code).To(Equal(http.StatusBadRequest))
		Expect(w.Header().Get("Content-Type")).To(ContainSubstring("application/problem+json"))
		Expect(w.Body.String()).To(ContainSubstring("malformed query encoding"))

		By("An invalid escape is rejected even when a valid correlationId precedes it (rejection runs before scope selection)")
		w, r = newParseRecorder("correlationId=rr-alpha&clusterId=cluster-a%zz")
		_, ok = h.parseExecutionHistoryRequest(w, r)
		Expect(ok).To(BeFalse())
		Expect(w.Code).To(Equal(http.StatusBadRequest))

		By("Regression guard: an omitted correlationId and an explicitly-empty cursor stay valid (first-page windowed LIST)")
		w, r = newParseRecorder("cursor=")
		req, ok = h.parseExecutionHistoryRequest(w, r)
		Expect(ok).To(BeTrue(), "an explicitly-empty cursor is the first page, not a malformed request")
		Expect(req.correlationID).To(BeEmpty())
		Expect(req.cursor).To(Equal(executionHistoryCursor{}))

		By("Regression guard: a well-formed request parses unchanged")
		w, r = newParseRecorder("correlationId=rr-alpha&tier1Window=1h&tier2Window=2h&limit=10")
		req, ok = h.parseExecutionHistoryRequest(w, r)
		Expect(ok).To(BeTrue())
		Expect(req.correlationID).To(Equal("rr-alpha"))
		Expect(req.limit).To(Equal(10))
	})

	It("UT-DS-2842-004 [BR-AUDIT-005, SI-10]: executionId parses as a WorkflowExecution name or fails closed 400 problem+json", func() {
		h := &Handler{logger: logr.Discard()}

		By("A well-formed executionId parses (dotted subdomain shape included)")
		w, r := newParseRecorder("executionId=wfe-alpha-001")
		req, ok := h.parseExecutionHistoryRequest(w, r)
		Expect(ok).To(BeTrue())
		Expect(req.executionID).To(Equal("wfe-alpha-001"))
		Expect(w.Code).To(Equal(http.StatusOK))

		By("An uppercase name is rejected (SI-10: a malformed id is never a real WFE name)")
		w, r = newParseRecorder("executionId=WFE-Alpha")
		_, ok = h.parseExecutionHistoryRequest(w, r)
		Expect(ok).To(BeFalse())
		Expect(w.Code).To(Equal(http.StatusBadRequest))
		Expect(w.Header().Get("Content-Type")).To(ContainSubstring("application/problem+json"))
		Expect(w.Body.String()).To(ContainSubstring("not a valid WorkflowExecution name"))

		By("An over-bound name is rejected before any query (253 = the K8s CRD metadata.name bound)")
		w, r = newParseRecorder("executionId="+strings.Repeat("w", 254))
		_, ok = h.parseExecutionHistoryRequest(w, r)
		Expect(ok).To(BeFalse())
		Expect(w.Code).To(Equal(http.StatusBadRequest))

		By("An explicitly-empty executionId stays the windowed LIST first page")
		w, r = newParseRecorder("executionId=")
		req, ok = h.parseExecutionHistoryRequest(w, r)
		Expect(ok).To(BeTrue())
		Expect(req.executionID).To(BeEmpty())
	})
})
