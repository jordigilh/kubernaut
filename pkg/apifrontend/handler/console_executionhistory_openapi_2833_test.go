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
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/ds"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/executionread"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/handler"
)

// IT-AF-2833-OPENAPI: the served Console execution-HISTORY reconstructions
// satisfy the versioned OpenAPI schemas (Issue #2833 Milestone C,
// BR-API-021, BR-AUDIT-005, FedRAMP SI-10). Every servable response body —
// history list, exact reconstruction, fail-closed state envelope and
// problem+json — is validated against the committed schema, and
// undocumented fields are proven to be rejected.
var _ = Describe("IT-AF-2833-OPENAPI: Console execution history OpenAPI contract", func() {
	const undocumentedFieldValue = "leaked"

	newHandler := func() http.Handler {
		score := 0.85
		computedAt := time.Date(2026, 12, 10, 8, 30, 0, 0, time.UTC)
		source := &erHistorySourceStub{pages: []ds.ExecutionHistoryPage{{
			Rows:   []ds.ExecutionHistoryRow{erHistoryRowFixture()},
			Window: erHistoryWindowFixture(),
		}}}
		return erHistoryMux(newExecutionHistoryHandler(allHistoryCapabilities(), &clusterAuditRecorder{}, source, &erEffectivenessStub{
			report: &ds.CorrelationEffectiveness{
				Score:            &score,
				AssessmentStatus: "Full",
				ComputedAt:       &computedAt,
			},
		}))
	}

	It("serves a list page satisfying the ConsoleExecutionHistoryListPage schema and rejecting undocumented fields", func() {
		doc := loadConsoleOpenAPI()
		schema := consoleResponseSchema(doc, "/api/v1/console/execution-history", "application/json", http.StatusOK)

		response := erGet(newHandler(), "/api/v1/console/execution-history")
		Expect(response.Code).To(Equal(http.StatusOK))

		body := decodeConsoleBody(response)
		Expect(body).To(HaveKeyWithValue("state", "success"))
		Expect(body).To(HaveKeyWithValue("source", "workflow-execution-history"))
		Expect(schema.VisitJSON(body)).To(Succeed(), "the served history list must match the documented schema")

		body["undocumented_field"] = undocumentedFieldValue
		Expect(schema.VisitJSON(body)).NotTo(Succeed())
	})

	It("serves an exact reconstruction satisfying the ConsoleExecutionHistoryDetail schema and rejecting undocumented fields", func() {
		doc := loadConsoleOpenAPI()
		schema := consoleResponseSchema(doc, "/api/v1/console/execution-history/{executionID}", "application/json", http.StatusOK)

		response := erGet(newHandler(), "/api/v1/console/execution-history/we-alpha")
		Expect(response.Code).To(Equal(http.StatusOK))

		body := decodeConsoleBody(response)
		Expect(body).To(HaveKeyWithValue("execution_id", "we-alpha"))
		Expect(schema.VisitJSON(body)).To(Succeed(), "the served reconstruction must match the documented schema")

		execution, ok := body["execution"].(map[string]any)
		Expect(ok).To(BeTrue())
		execution["undocumented_field"] = undocumentedFieldValue
		Expect(schema.VisitJSON(body)).NotTo(Succeed())
	})

	It("serves schema-valid fail-closed state envelopes and a problem+json 400", func() {
		doc := loadConsoleOpenAPI()
		forbiddenSchema := consoleResponseSchema(doc, "/api/v1/console/execution-history/{executionID}", "application/json", http.StatusForbidden)
		notFoundSchema := consoleResponseSchema(doc, "/api/v1/console/execution-history/{executionID}", "application/json", http.StatusNotFound)
		unavailableSchema := consoleResponseSchema(doc, "/api/v1/console/execution-history/{executionID}", "application/json", http.StatusServiceUnavailable)

		denied := erGet(erHistoryMux(newExecutionHistoryHandler(liveOnlyHistoryAuthorizer(), &clusterAuditRecorder{}, &erHistorySourceStub{}, nil)), "/api/v1/console/execution-history/we-alpha")
		Expect(denied.Code).To(Equal(http.StatusForbidden))
		Expect(forbiddenSchema.VisitJSON(decodeConsoleBody(denied))).To(Succeed())

		missing := erGet(erHistoryMux(newExecutionHistoryHandler(allHistoryCapabilities(), &clusterAuditRecorder{}, &erHistorySourceStub{}, nil)), "/api/v1/console/execution-history/we-gone")
		Expect(missing.Code).To(Equal(http.StatusNotFound))
		Expect(notFoundSchema.VisitJSON(decodeConsoleBody(missing))).To(Succeed())

		// An unwired DS source models a degraded deployment: every history
		// read fails closed state-only unavailable.
		unwired := executionHistoryServiceUnavailable()
		unavailable := erGet(erHistoryMux(unwired), "/api/v1/console/execution-history/we-alpha")
		Expect(unavailable.Code).To(Equal(http.StatusServiceUnavailable))
		Expect(unavailableSchema.VisitJSON(decodeConsoleBody(unavailable))).To(Succeed())

		invalid := erGet(erHistoryMux(newExecutionHistoryHandler(allHistoryCapabilities(), &clusterAuditRecorder{}, &erHistorySourceStub{}, nil)), "/api/v1/console/execution-history?tier1Window=banana")
		Expect(invalid.Code).To(Equal(http.StatusBadRequest))
		Expect(invalid.Header().Get("Content-Type")).To(ContainSubstring("application/problem+json"))
		// N3 (C7): the 400 body is validated against the documented
		// problem+json schema — a body omitting the required fields would
		// otherwise pass on status alone.
		problemSchema := consoleResponseSchema(doc, "/api/v1/console/execution-history", "application/problem+json", http.StatusBadRequest)
		Expect(problemSchema.VisitJSON(decodeConsoleBody(invalid))).To(Succeed(),
			"the 400 problem+json body must satisfy the documented ProblemDetail schema")
	})

	It("pins the source const: the live workflow-execution source never satisfies the history schema (dimensions must never merge)", func() {
		doc := loadConsoleOpenAPI()
		schema := consoleResponseSchema(doc, "/api/v1/console/execution-history", "application/json", http.StatusOK)

		// A live-family list body (source workflow-execution) must NOT
		// validate against the history list schema: the const source keeps
		// the Console's separately-qualified rendering honest.
		live := erMux(newExecutionReadHandler(&clusterAuthorizerStub{allow: true}, &clusterAuditRecorder{}, nil))
		response := erGet(live, "/api/v1/console/executions")
		Expect(response.Code).To(Equal(http.StatusOK))
		body := decodeConsoleBody(response)
		Expect(body).To(HaveKeyWithValue("source", "workflow-execution"))
		Expect(schema.VisitJSON(body)).NotTo(Succeed(), "a live read must never validate as a reconstruction")
	})
})

// executionHistoryServiceUnavailable models a deployment whose DS history
// source is unwired: every read fails closed state-only unavailable.
func executionHistoryServiceUnavailable() http.Handler {
	svc, err := executionread.NewService(executionread.Dependencies{
		ExecutionHistory: nil,
		Authorizer:       allHistoryCapabilities(),
		Auditor:          &clusterAuditRecorder{},
		Logger:           logr.Discard(),
		Namespace:        "kubernaut-system",
	})
	Expect(err).NotTo(HaveOccurred())
	return handler.NewConsoleExecutionHistoryHandler(svc, logr.Discard())
}
