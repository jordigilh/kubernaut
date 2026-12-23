package handler_test

// console_audit_lifecycle_2899_test.go pins the #2899 OpenAPI contract
// interaction (CodeRabbit PR #2913 inline Major finding): the served
// follow-up event must satisfy the versioned AuditLifecycleEvent schema —
// a closed schema — now that the projection carries the follow-up
// transcript columns. Validates the served wire body with the 2020-12
// validator (the #2825 conformance-spec gap pattern).

import (
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/auditlifecycle"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ds"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/handler"
)

var _ = Describe("UT-AF-2899-009 [BR-API-001, SI-10]: follow-up columns satisfy the versioned Console schema", func() {
	serveFollowupPage := func() map[string]any {
		ts := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
		source := &auditLifecycleScanViewStub{readPage: ds.CorrelationAuditPage{
			Total:   1,
			HasMore: false,
			Events: []ds.CorrelationAuditEvent{{
				EventID: "0f4f79e4-7a8b-4b6e-9d2f-3c1b2a4d5e6f", Version: "1.0", Timestamp: ts,
				EventType: "apifrontend.followup.answer_delivered", Category: "apifrontend",
				Action: "answer_delivered", Outcome: "success", ActorType: "user", ActorID: "sre@corp",
				Followup: ds.FollowupDetail{
					Question:           "what happened?",
					Answer:             "it completed",
					ContextAsOf:        "2026-12-19T10:14:02Z",
					McpSessionID:       "sess-2899",
					FollowupExchangeID: "fuex-1111",
				},
			}},
		}}
		svc, err := auditlifecycle.NewService(auditlifecycle.Dependencies{
			Source: source, Authorizer: &auditLifecycleAuthorizerStub{allow: true},
			Auditor: &auditLifecycleAuditRecorder{}, Logger: logr.Discard(),
		})
		Expect(err).NotTo(HaveOccurred())
		read := handler.NewConsoleAuditLifecycleHandler(svc, logr.Discard())

		response := httptest.NewRecorder()
		read.ServeHTTP(response, auditLifecycleGet("/api/v1/console/audit/lifecycle?correlation_id=rr-2899"))
		Expect(response.Code).To(Equal(http.StatusOK))
		body := decodeConsoleBody(response)
		events, ok := body["events"].([]any)
		Expect(ok).To(BeTrue())
		Expect(events).To(HaveLen(1))
		return events[0].(map[string]any)
	}

	It("accepts the served follow-up event against the closed AuditLifecycleEvent schema", func() {
		doc := loadConsoleOpenAPI()
		eventSchema := doc.Components.Schemas["AuditLifecycleEvent"].Value
		event := serveFollowupPage()

		// The follow-up columns are present on the wire and declared.
		Expect(event["question"]).To(Equal("what happened?"))
		Expect(event["answer"]).To(Equal("it completed"))
		Expect(event["followup_exchange_id"]).To(Equal("fuex-1111"))

		Expect(eventSchema.VisitJSON(event, openapi3.EnableJSONSchema2020())).To(Succeed(),
			"a schema-enforcing Console client must be able to accept the page")
	})

	It("rejects an undocumented follow-up field — proving the schema stays closed", func() {
		doc := loadConsoleOpenAPI()
		eventSchema := doc.Components.Schemas["AuditLifecycleEvent"].Value
		event := serveFollowupPage()
		delete(event, "question")
		event["question_text"] = "undocumented"

		Expect(eventSchema.VisitJSON(event, openapi3.EnableJSONSchema2020())).NotTo(Succeed(),
			"additionalProperties:false must keep rejecting undocumented fields")
	})
})
