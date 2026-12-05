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

// IT-AF-2766-OPENAPI: the served Console execution-history projections
// satisfy the versioned OpenAPI schemas (Issue #2766, BR-API-021, FedRAMP
// SI-10). Every servable response body — list, execution, verification,
// fail-closed state envelope and problem+json — is validated against the
// committed schema, and undocumented fields are proven to be rejected.
var _ = Describe("IT-AF-2766-OPENAPI: Console execution read OpenAPI contract", func() {
	const undocumentedFieldValue = "leaked"

	newHandler := func() http.Handler {
		score := 0.85
		computedAt := time.Date(2026, 12, 3, 9, 30, 0, 0, time.UTC)
		return erMux(newExecutionReadHandler(&clusterAuthorizerStub{allow: true}, &clusterAuditRecorder{}, &erEffectivenessStub{report: &ds.CorrelationEffectiveness{
			Score:            &score,
			AssessmentStatus: "Full",
			ComputedAt:       &computedAt,
		}}))
	}

	It("serves a list page satisfying the ConsoleExecutionListPage schema and rejecting undocumented fields", func() {
		doc := loadConsoleOpenAPI()
		schema := consoleResponseSchema(doc, "/api/v1/console/executions", "application/json", http.StatusOK)

		response := erGet(newHandler(), "/api/v1/console/executions")
		Expect(response.Code).To(Equal(http.StatusOK))

		body := decodeConsoleBody(response)
		Expect(body).To(HaveKeyWithValue("state", "success"))
		Expect(body).To(HaveKeyWithValue("source", "workflow-execution"))
		Expect(schema.VisitJSON(body)).To(Succeed(), "the served list must match the documented schema")

		body["undocumented_field"] = undocumentedFieldValue
		Expect(schema.VisitJSON(body)).NotTo(Succeed())
	})

	It("serves an execution record satisfying the ConsoleExecutionDetail schema and rejecting undocumented fields", func() {
		doc := loadConsoleOpenAPI()
		schema := consoleResponseSchema(doc, "/api/v1/console/executions/{executionID}", "application/json", http.StatusOK)

		response := erGet(newHandler(), "/api/v1/console/executions/we-alpha")
		Expect(response.Code).To(Equal(http.StatusOK))

		body := decodeConsoleBody(response)
		Expect(body).To(HaveKeyWithValue("state", "success"))
		execution, ok := body["execution"].(map[string]any)
		Expect(ok).To(BeTrue())
		Expect(execution).To(HaveKeyWithValue("id", "we-alpha"))
		Expect(schema.VisitJSON(body)).To(Succeed(), "the served execution must match the documented schema")

		execution["undocumented_field"] = undocumentedFieldValue
		Expect(schema.VisitJSON(body)).NotTo(Succeed())
	})

	It("serves a verification record satisfying the ConsoleExecutionVerificationDetail schema and rejecting undocumented fields", func() {
		doc := loadConsoleOpenAPI()
		schema := consoleResponseSchema(doc, "/api/v1/console/executions/{executionID}/verification", "application/json", http.StatusOK)

		response := erGet(newHandler(), "/api/v1/console/executions/we-alpha/verification")
		Expect(response.Code).To(Equal(http.StatusOK))

		body := decodeConsoleBody(response)
		Expect(body).To(HaveKeyWithValue("state", "success"))
		Expect(body).To(HaveKeyWithValue("execution_id", "we-alpha"))
		Expect(schema.VisitJSON(body)).To(Succeed(), "the served verification record must match the documented schema")

		verification, ok := body["verification"].(map[string]any)
		Expect(ok).To(BeTrue())
		verification["undocumented_field"] = undocumentedFieldValue
		Expect(schema.VisitJSON(body)).NotTo(Succeed())
	})

	It("validates an explicit null DS effectiveness score against the OpenAPI 3.1 union type", func() {
		doc := loadConsoleOpenAPI()
		schema := consoleResponseSchema(doc, "/api/v1/console/executions/{executionID}/verification", "application/json", http.StatusOK)

		// A DS 200 with a null score serializes "score": null; the 3.1
		// union type [number, "null"] must accept it (CodeRabbit #2776).
		computedAt := time.Date(2026, 12, 3, 9, 30, 0, 0, time.UTC)
		handler := erMux(newExecutionReadHandler(&clusterAuthorizerStub{allow: true}, &clusterAuditRecorder{}, &erEffectivenessStub{report: &ds.CorrelationEffectiveness{
			Score:            nil,
			AssessmentStatus: "no_data",
			ComputedAt:       &computedAt,
		}}))
		response := erGet(handler, "/api/v1/console/executions/we-alpha/verification")
		Expect(response.Code).To(Equal(http.StatusOK))

		body := decodeConsoleBody(response)
		verification, ok := body["verification"].(map[string]any)
		Expect(ok).To(BeTrue())
		effectiveness, ok := verification["effectiveness"].(map[string]any)
		Expect(ok).To(BeTrue())
		Expect(effectiveness).To(HaveKey("score"))
		Expect(effectiveness["score"]).To(BeNil(), "an explicit null DS score serializes as JSON null")
		Expect(schema.VisitJSON(body)).To(Succeed(), "an explicit null DS score must validate against the union type")
	})

	It("serves schema-valid fail-closed state envelopes and a problem+json 400", func() {
		doc := loadConsoleOpenAPI()
		forbiddenSchema := consoleResponseSchema(doc, "/api/v1/console/executions/{executionID}", "application/json", http.StatusForbidden)
		notFoundSchema := consoleResponseSchema(doc, "/api/v1/console/executions/{executionID}", "application/json", http.StatusNotFound)
		unavailableSchema := consoleResponseSchema(doc, "/api/v1/console/executions/{executionID}", "application/json", http.StatusServiceUnavailable)

		denied := erGet(erMux(newExecutionReadHandler(&clusterAuthorizerStub{allow: false}, &clusterAuditRecorder{}, nil)), "/api/v1/console/executions/we-alpha")
		Expect(denied.Code).To(Equal(http.StatusForbidden))
		Expect(forbiddenSchema.VisitJSON(decodeConsoleBody(denied))).To(Succeed())

		missing := erGet(erMux(newExecutionReadHandler(&clusterAuthorizerStub{allow: true}, &clusterAuditRecorder{}, nil)), "/api/v1/console/executions/we-gone")
		Expect(missing.Code).To(Equal(http.StatusNotFound))
		Expect(notFoundSchema.VisitJSON(decodeConsoleBody(missing))).To(Succeed())

		// An unwired source models a degraded deployment: every read
		// fails closed state-only unavailable.
		unwired := executionReadServiceUnavailable()
		unavailable := erGet(erMux(unwired), "/api/v1/console/executions/we-alpha")
		Expect(unavailable.Code).To(Equal(http.StatusServiceUnavailable))
		Expect(unavailableSchema.VisitJSON(decodeConsoleBody(unavailable))).To(Succeed())

		invalid := erGet(erMux(newExecutionReadHandler(&clusterAuthorizerStub{allow: true}, &clusterAuditRecorder{}, nil)), "/api/v1/console/executions?workflowId=not-a-uuid")
		Expect(invalid.Code).To(Equal(http.StatusBadRequest))
		Expect(invalid.Header().Get("Content-Type")).To(ContainSubstring("application/problem+json"))
	})
})

// executionReadServiceUnavailable models a deployment whose sources are
// unwired: every read fails closed state-only unavailable.
func executionReadServiceUnavailable() http.Handler {
	svc, err := executionread.NewService(executionread.Dependencies{
		Authorizer: &clusterAuthorizerStub{allow: true},
		Auditor:    &clusterAuditRecorder{},
		Logger:     logr.Discard(),
		Namespace:  "kubernaut-system",
	})
	Expect(err).NotTo(HaveOccurred())
	return handler.NewConsoleExecutionReadHandler(svc, logr.Discard())
}
