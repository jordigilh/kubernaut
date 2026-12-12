package handler_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/go-logr/logr"

	rwv1alpha1 "github.com/jordigilh/kubernaut/api/remediationworkflow/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auditlifecycle"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ds"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/handler"
)

// UT-AF-2825-SCHEMA-001/002/003 (#2825 OAS tightening, console#315 CodeRabbit
// findings 1/2/5): the versions of the spec that the repo's shared
// conformance specs CANNOT prove. kin-openapi's legacy VisitJSON ignores the
// 2020-09 keywords (contains, if/then) and const — verified against
// kin-openapi v0.153.0 — so these specs validate the served wire bodies with
// the 2020-12 validator explicitly, plus the legacy-validable required
// constraint on the workflow detail body. Targeted only: enabling 2020 mode
// file-wide would newly enforce const everywhere and is deliberately out of
// scope (BR-API-021, SI-10).

// auditLifecycleScanViewStub serves the two distinct questions the service
// asks of its source: the caller's page read (which reports has_more=true)
// and the MaxPageLimit case-uniqueness scan (which must terminate). Serving
// the same page for both would loop the scan to MaxCaseScanPages and fail
// the read closed (rar_evidence_test.go:81 precedent).
type auditLifecycleScanViewStub struct {
	readPage ds.CorrelationAuditPage
}

func (s *auditLifecycleScanViewStub) QueryCorrelationAuditEvents(_ context.Context, query ds.CorrelationAuditQuery) (ds.CorrelationAuditPage, error) {
	if query.Limit >= auditlifecycle.MaxPageLimit {
		// The case-uniqueness scan view: bounded, terminal.
		return ds.CorrelationAuditPage{Total: len(s.readPage.Events), PaginationKnown: true}, nil
	}
	page := s.readPage
	page.PaginationKnown = true
	return page, nil
}

func shallowCopyMapAny(value any) any {
	source, ok := value.(map[string]any)
	ExpectWithOffset(1, ok).To(BeTrue())
	copied := make(map[string]any, len(source))
	for key, item := range source {
		copied[key] = item
	}
	return copied
}

var _ = Describe("BR-API-021: Console OAS tightening (#2825 schema constraints)", func() {
	It("UT-AF-2825-SCHEMA-001 [BR-API-021, SI-10]: the engines array carries exactly one entry per engine, either order", func() {
		doc := loadConsoleOpenAPI()
		router := newPolicyContextRouter(&policyContextHTTPAuthorizer{allowed: true}, &policyContextHTTPSource{configs: policyContextHTTPConfigs()}, &consoleAuditRecorder{}, &auth.UserIdentity{Username: "alice"})
		response := doPolicyContextRequest(router, http.MethodGet, consolePolicyContextPath)
		Expect(response.Code).To(Equal(http.StatusOK))
		body := decodeConsoleBody(response)
		engines, ok := body["engines"].([]any)
		Expect(ok).To(BeTrue(), "the served policy-context body carries the engines array")
		Expect(engines).To(HaveLen(2))

		enginesSchema := doc.Components.Schemas["PolicyContextPage"].Value.Properties["engines"].Value
		By("accepting the served body")
		Expect(enginesSchema.VisitJSON(engines, openapi3.EnableJSONSchema2020())).To(Succeed())

		By("accepting the engines in the reverse order")
		reversed := []any{engines[1], engines[0]}
		Expect(enginesSchema.VisitJSON(reversed, openapi3.EnableJSONSchema2020())).To(Succeed())

		By("rejecting a duplicate engine type")
		duplicated := []any{engines[0], shallowCopyMapAny(engines[0])}
		Expect(enginesSchema.VisitJSON(duplicated, openapi3.EnableJSONSchema2020())).NotTo(Succeed(), "two same-type engine entries violate the exactly-one-per-engine contract")

		By("ignoring the constraint under the legacy validator — proving why this spec exists")
		// Legacy VisitJSON ignores contains: it must still accept the
		// duplicated array. If this ever FAILS, the shared conformance
		// helper was switched to 2020 mode wholesale and this pinned
		// assumption broke.
		Expect(enginesSchema.VisitJSON(duplicated)).To(Succeed())
	})

	It("UT-AF-2825-SCHEMA-002 [BR-API-021, SI-10]: has_more requires a present, token-shaped next_cursor", func() {
		doc := loadConsoleOpenAPI()
		ts := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		source := &auditLifecycleScanViewStub{readPage: ds.CorrelationAuditPage{
			Total:   60,
			HasMore: true,
			Events: []ds.CorrelationAuditEvent{{
				EventID: "0f4f79e4-7a8b-4b6e-9d2f-3c1b2a4d5e6f", Version: "1.0", Timestamp: ts,
				EventType: "orchestrator.approval.decided", Category: "approval", Action: "decided", Outcome: "success",
				ActorType: "service", ActorID: "authwebhook",
			}},
		}}
		svc, err := auditlifecycle.NewService(auditlifecycle.Dependencies{
			Source: source, Authorizer: &auditLifecycleAuthorizerStub{allow: true}, Auditor: &auditLifecycleAuditRecorder{}, Logger: logr.Discard(),
		})
		Expect(err).NotTo(HaveOccurred())
		read := handler.NewConsoleAuditLifecycleHandler(svc, logr.Discard())

		response := httptest.NewRecorder()
		read.ServeHTTP(response, auditLifecycleGet("/api/v1/console/audit/lifecycle?correlation_id=rr-123"))
		Expect(response.Code).To(Equal(http.StatusOK))
		body := decodeConsoleBody(response)
		paging, ok := body["paging"].(map[string]any)
		Expect(ok).To(BeTrue())
		Expect(paging["has_more"]).To(BeTrue(), "the served fixture pins the positive direction (every pre-existing audit fixture is terminal)")

		pagingSchema := doc.Components.Schemas["AuditLifecyclePaging"].Value
		By("accepting the served has_more page with its token-shaped cursor")
		Expect(paging["next_cursor"]).To(Equal("50"), "the default-limit read page carries the bare decimal offset token")
		Expect(pagingSchema.VisitJSON(paging, openapi3.EnableJSONSchema2020())).To(Succeed())

		By("rejecting has_more without a cursor")
		orphaned := shallowCopyMapAny(paging)
		delete(orphaned.(map[string]any), "next_cursor")
		Expect(pagingSchema.VisitJSON(orphaned, openapi3.EnableJSONSchema2020())).NotTo(Succeed())

		By("rejecting an empty-string cursor when has_more is true")
		emptyCursor := shallowCopyMapAny(paging)
		emptyCursor.(map[string]any)["next_cursor"] = ""
		Expect(pagingSchema.VisitJSON(emptyCursor, openapi3.EnableJSONSchema2020())).NotTo(Succeed())

		By("accepting a terminal page without a cursor")
		terminal := map[string]any{"total": float64(1), "limit": float64(50), "offset": float64(50), "has_more": false}
		Expect(pagingSchema.VisitJSON(terminal, openapi3.EnableJSONSchema2020())).To(Succeed())
	})

	It("UT-AF-2825-SCHEMA-003 [BR-API-021, SI-10]: the workflow detail 200 body must carry the stored record", func() {
		doc := loadConsoleOpenAPI()
		source := &workflowSourceStub{workflows: []rwv1alpha1.RemediationWorkflow{workflowReadFixture()}}
		router, _ := workflowReadRouter(&workflowAuthorizerStub{allowed: true}, source, &workflowAuditRecorder{}, &auth.UserIdentity{Username: "alice"})

		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/workflows/e68cd334-be72-507b-bb81-4ac21dd7bc01", http.NoBody))
		Expect(recorder.Code).To(Equal(http.StatusOK))
		body := decodeConsoleBody(recorder)

		schema := consoleResponseSchema(doc, "/api/v1/console/workflows/{workflowId}", "application/json", http.StatusOK)
		By("accepting the served detail body")
		Expect(schema.VisitJSON(body)).To(Succeed())

		By("rejecting a success body without the workflow record")
		withoutRecord := shallowCopyMapAny(body)
		delete(withoutRecord.(map[string]any), "workflow")
		Expect(schema.VisitJSON(withoutRecord)).NotTo(Succeed(), "a 200 body omitting the stored record violates the required constraint")
	})
})
