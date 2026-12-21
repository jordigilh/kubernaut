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
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/adk/v2/model"
	adksession "google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

// IT-AF-2903-OPENAPI: the served Console session-transcript projections
// satisfy the versioned OpenAPI schemas (Issue #2903, BR-INTERACTIVE-013,
// pinned spec commit c84b591c7, FedRAMP SI-10). Every servable response
// body — transcript page, fail-closed state envelope and problem+json — is
// validated against the committed schema, and undocumented fields are
// proven to be rejected. The spec is the declared single source of truth
// for the kubernaut-console adapter (kubernaut-console#402).
var _ = Describe("IT-AF-2903-OPENAPI: Console session-transcript contract conformance", func() {
	const undocumentedFieldValue = "leaked"
	const path = "/api/v1/console/sessions/{sessionID}/events"

	ts := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

	serve := func(handler http.Handler, requestPath string) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, stGet(requestPath))
		return recorder
	}

	transcriptEvents := func() []adksession.Event {
		return []adksession.Event{
			{
				LLMResponse: model.LLMResponse{Content: &genai.Content{Role: "user", Parts: []*genai.Part{
					{Text: "what is wrong with prod?"},
				}}},
				Timestamp: ts, InvocationID: "inv-1", Author: "user",
			},
		}
	}

	It("serves a transcript page satisfying the SessionTranscriptPage schema and rejecting undocumented fields", func() {
		doc := loadConsoleOpenAPI()
		schema := consoleResponseSchema(doc, path, "application/json", http.StatusOK)

		source := &stSourceStub{owner: "alice@corp", events: transcriptEvents()}
		recorder := serve(newSessionTranscriptHandler(source, &stAuthorizerStub{allow: true}, &stAuditRecorder{}),
			"/api/v1/console/sessions/sess-1/events")
		Expect(recorder.Code).To(Equal(http.StatusOK))

		body := decodeConsoleBody(recorder)
		Expect(body).To(HaveKeyWithValue("state", "success"))
		Expect(body).To(HaveKeyWithValue("kind", "SessionTranscriptList"))
		Expect(schema.VisitJSON(body)).To(Succeed(), "the served page must match the documented schema")

		body["undocumented_field"] = undocumentedFieldValue
		Expect(schema.VisitJSON(body)).NotTo(Succeed())
	})

	It("serves a truncated page satisfying the completeness vocabulary", func() {
		doc := loadConsoleOpenAPI()
		schema := consoleResponseSchema(doc, path, "application/json", http.StatusOK)

		source := &stSourceStub{owner: "alice@corp", events: transcriptEvents(), truncated: true}
		recorder := serve(newSessionTranscriptHandler(source, &stAuthorizerStub{allow: true}, &stAuditRecorder{}),
			"/api/v1/console/sessions/sess-1/events")
		Expect(recorder.Code).To(Equal(http.StatusOK))

		body := decodeConsoleBody(recorder)
		Expect(body).To(HaveKeyWithValue("completeness", "truncated"))
		Expect(schema.VisitJSON(body)).To(Succeed())
	})

	It("serves 403/404/503 state envelopes and the 400 problem+json satisfying their documented schemas", func() {
		doc := loadConsoleOpenAPI()
		forbidden := consoleResponseSchema(doc, path, "application/json", http.StatusForbidden)
		notFound := consoleResponseSchema(doc, path, "application/json", http.StatusNotFound)
		unavailable := consoleResponseSchema(doc, path, "application/json", http.StatusServiceUnavailable)
		problem := consoleResponseSchema(doc, path, "application/problem+json", http.StatusBadRequest)

		// 403: capability denied.
		source := &stSourceStub{owner: "alice@corp"}
		rec403 := serve(newSessionTranscriptHandler(source, &stAuthorizerStub{allow: false}, &stAuditRecorder{}),
			"/api/v1/console/sessions/sess-1/events")
		Expect(rec403.Code).To(Equal(http.StatusForbidden))
		body403 := decodeConsoleBody(rec403)
		Expect(body403).To(HaveKeyWithValue("state", "forbidden"))
		Expect(forbidden.VisitJSON(body403)).To(Succeed())

		// 404: missing session (process-bound store loss included).
		missing := &stSourceStub{owner: "alice@corp", ownerErr: fmt.Errorf("get: %w", adksession.ErrNotFound)}
		rec404 := serve(newSessionTranscriptHandler(missing, &stAuthorizerStub{allow: true}, &stAuditRecorder{}),
			"/api/v1/console/sessions/sess-gone/events")
		Expect(rec404.Code).To(Equal(http.StatusNotFound))
		body404 := decodeConsoleBody(rec404)
		Expect(body404).To(HaveKeyWithValue("state", "not_found"))
		Expect(notFound.VisitJSON(body404)).To(Succeed())

		// 503: authorizer infrastructure failure (fail-closed).
		rec503 := serve(newSessionTranscriptHandler(source, &stAuthorizerStub{err: errors.New("sar down")}, &stAuditRecorder{}),
			"/api/v1/console/sessions/sess-1/events")
		Expect(rec503.Code).To(Equal(http.StatusServiceUnavailable))
		body503 := decodeConsoleBody(rec503)
		Expect(body503).To(HaveKeyWithValue("state", "unavailable"))
		Expect(unavailable.VisitJSON(body503)).To(Succeed())

		// 400: invalid query parameter.
		rec400 := serve(newSessionTranscriptHandler(source, &stAuthorizerStub{allow: true}, &stAuditRecorder{}),
			"/api/v1/console/sessions/sess-1/events?tail=501")
		Expect(rec400.Code).To(Equal(http.StatusBadRequest))
		Expect(problem.VisitJSON(decodeConsoleBody(rec400))).To(Succeed())
	})
})
