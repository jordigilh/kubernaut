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

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	isv1alpha1 "github.com/jordigilh/kubernaut/api/investigationsession/v1alpha1"
	rrv1alpha1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/handler"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/remediationcase"
)

// IT-AF-2757-OPENAPI: the served Console remediation-case projections
// satisfy the versioned OpenAPI schemas (Issue #2757, BR-API-021, FedRAMP
// SI-10). Every servable response body — list, case, workspace, fail-closed
// state envelope and problem+json — is validated against the committed
// schema, and undocumented fields are proven to be rejected.
var _ = Describe("IT-AF-2757-OPENAPI: Console remediation case OpenAPI contract", func() {
	const undocumentedFieldValue = "leaked"

	newHandler := func() http.Handler {
		rr := rcRR("rr-alpha")
		sessions := []isv1alpha1.InvestigationSession{*rcSession(rr, "is-rr-alpha", isv1alpha1.SessionPhaseActive)}
		return rcMux(newRemediationCaseHandler(&clusterAuthorizerStub{allow: true}, []rrv1alpha1.RemediationRequest{*rr}, sessions, &clusterAuditRecorder{}))
	}

	// newUnwiredHandler models a deployment whose request source is
	// unwired: every read fails closed state-only unavailable.
	newUnwiredHandler := func() http.Handler {
		svc, err := remediationcase.NewService(remediationcase.Dependencies{
			Authorizer: &clusterAuthorizerStub{allow: true},
			Auditor:    &clusterAuditRecorder{},
			Logger:     logr.Discard(),
			Namespace:  "kubernaut-system",
		})
		Expect(err).NotTo(HaveOccurred())
		return rcMux(handler.NewConsoleRemediationCaseHandler(svc, logr.Discard()))
	}

	It("serves a list page satisfying the ConsoleRemediationCaseListPage schema and rejecting undocumented fields", func() {
		doc := loadConsoleOpenAPI()
		schema := consoleResponseSchema(doc, "/api/v1/console/remediation-cases", "application/json", http.StatusOK)

		response := rcGet(newHandler(), "/api/v1/console/remediation-cases")
		Expect(response.Code).To(Equal(http.StatusOK))

		body := decodeConsoleBody(response)
		Expect(body).To(HaveKeyWithValue("state", "success"))
		Expect(body).To(HaveKeyWithValue("source", "remediation-request"))
		Expect(schema.VisitJSON(body)).To(Succeed(), "the served list must match the documented schema")

		body["undocumented_field"] = undocumentedFieldValue
		Expect(schema.VisitJSON(body)).NotTo(Succeed())
	})

	It("serves a case record satisfying the ConsoleRemediationCaseDetail schema and rejecting undocumented fields", func() {
		doc := loadConsoleOpenAPI()
		schema := consoleResponseSchema(doc, "/api/v1/console/remediation-cases/{rrID}", "application/json", http.StatusOK)

		response := rcGet(newHandler(), "/api/v1/console/remediation-cases/rr-alpha")
		Expect(response.Code).To(Equal(http.StatusOK))

		body := decodeConsoleBody(response)
		Expect(body).To(HaveKeyWithValue("state", "success"))
		caseRecord, ok := body["case"].(map[string]any)
		Expect(ok).To(BeTrue())
		Expect(caseRecord).To(HaveKeyWithValue("id", "rr-alpha"))
		Expect(schema.VisitJSON(body)).To(Succeed(), "the served case must match the documented schema")

		By("The state/completeness pair constraint rejects success+partial (#2763 round-3 finding 2)")
		const partialCompleteness = "partial"
		mismatched := decodeConsoleBody(response)
		mismatched["completeness"] = partialCompleteness
		Expect(schema.VisitJSON(mismatched)).NotTo(Succeed(),
			"completeness=partial is only valid together with state=partial; a success+partial body violates the contract")
		mismatchedPartial := decodeConsoleBody(response)
		mismatchedPartial["state"] = partialCompleteness
		mismatchedPartial["completeness"] = partialCompleteness
		Expect(schema.VisitJSON(mismatchedPartial)).To(Succeed(), "the (partial, partial) pair stays valid")

		caseRecord["undocumented_field"] = undocumentedFieldValue
		Expect(schema.VisitJSON(body)).NotTo(Succeed())
	})

	It("serves a workspace envelope satisfying the ConsoleRemediationCaseWorkspaceDetail schema", func() {
		doc := loadConsoleOpenAPI()
		schema := consoleResponseSchema(doc, "/api/v1/console/remediation-cases/{rrID}/workspace", "application/json", http.StatusOK)

		response := rcGet(newHandler(), "/api/v1/console/remediation-cases/rr-alpha/workspace")
		Expect(response.Code).To(Equal(http.StatusOK))

		body := decodeConsoleBody(response)
		Expect(body).To(HaveKeyWithValue("state", "success"))
		Expect(body).To(HaveKeyWithValue("rr_id", "rr-alpha"))
		Expect(schema.VisitJSON(body)).To(Succeed(), "the served workspace envelope must match the documented schema")
	})

	It("serves schema-valid fail-closed state envelopes and a problem+json 400", func() {
		doc := loadConsoleOpenAPI()
		forbiddenSchema := consoleResponseSchema(doc, "/api/v1/console/remediation-cases/{rrID}", "application/json", http.StatusForbidden)
		notFoundSchema := consoleResponseSchema(doc, "/api/v1/console/remediation-cases/{rrID}", "application/json", http.StatusNotFound)
		unavailableSchema := consoleResponseSchema(doc, "/api/v1/console/remediation-cases", "application/json", http.StatusServiceUnavailable)
		problemSchema := consoleResponseSchema(doc, "/api/v1/console/remediation-cases", "application/problem+json", http.StatusBadRequest)

		rr := rcRR("rr-alpha")
		forbidden := rcGet(rcMux(newRemediationCaseHandler(&clusterAuthorizerStub{allow: false}, []rrv1alpha1.RemediationRequest{*rr}, nil, &clusterAuditRecorder{})), "/api/v1/console/remediation-cases/rr-alpha")
		Expect(forbidden.Code).To(Equal(http.StatusForbidden))
		forbiddenBody := decodeConsoleBody(forbidden)
		Expect(forbiddenBody).To(HaveKeyWithValue("state", "forbidden"))
		Expect(forbiddenSchema.VisitJSON(forbiddenBody)).To(Succeed())

		notFound := rcGet(newHandler(), "/api/v1/console/remediation-cases/no-such-rr")
		Expect(notFound.Code).To(Equal(http.StatusNotFound))
		notFoundBody := decodeConsoleBody(notFound)
		Expect(notFoundBody).To(HaveKeyWithValue("state", "not_found"))
		Expect(notFoundSchema.VisitJSON(notFoundBody)).To(Succeed())

		unavailable := rcGet(rcMux(newRemediationCaseHandler(&clusterAuthorizerStub{allow: true}, nil, nil, &clusterAuditRecorder{})), "/api/v1/console/remediation-cases?phase=everything")
		Expect(unavailable.Code).To(Equal(http.StatusBadRequest))
		problemBody := decodeConsoleBody(unavailable)
		Expect(problemBody).To(HaveKeyWithValue("title", "Invalid request"))
		Expect(problemSchema.VisitJSON(problemBody)).To(Succeed())

		nilSource := rcGet(newUnwiredHandler(), "/api/v1/console/remediation-cases")
		Expect(nilSource.Code).To(Equal(http.StatusServiceUnavailable))
		unavailableBody := decodeConsoleBody(nilSource)
		Expect(unavailableBody).To(HaveKeyWithValue("state", "unavailable"))
		Expect(unavailableSchema.VisitJSON(unavailableBody)).To(Succeed())
	})

	It("documents the fail-closed statuses for all three operations", func() {
		doc := loadConsoleOpenAPI()
		for _, path := range []string{
			"/api/v1/console/remediation-cases",
			"/api/v1/console/remediation-cases/{rrID}",
			"/api/v1/console/remediation-cases/{rrID}/workspace",
		} {
			item := doc.Paths.Find(path)
			Expect(item).NotTo(BeNil(), "path %s must be declared", path)
			Expect(item.Get).NotTo(BeNil())
			Expect(item.Get.Responses.Status(http.StatusForbidden)).NotTo(BeNil(), "403 must be documented for %s", path)
			Expect(item.Get.Responses.Status(http.StatusServiceUnavailable)).NotTo(BeNil(), "503 must be documented for %s", path)
		}
	})
})
