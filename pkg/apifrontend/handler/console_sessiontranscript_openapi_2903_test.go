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
		// C1 (#2903 adversarial): every documented kind must validate
		// against the pinned schema — tool_call with args object,
		// tool_result with a response object AND a nil response (the
		// oneOf must never see null), and a decision payload.
		watchCall := &genai.Part{FunctionCall: &genai.FunctionCall{
			Name: "kubernaut_watch", Args: map[string]any{"rr_id": "rr-1"},
		}}
		watchResult := &genai.Part{FunctionResponse: &genai.FunctionResponse{
			Name: "kubernaut_watch", Response: map[string]any{"status": "running"},
		}}
		watchNilResult := &genai.Part{FunctionResponse: &genai.FunctionResponse{
			Name: "kubernaut_watch", Response: nil,
		}}
		decision := &genai.Part{FunctionCall: &genai.FunctionCall{
			Name: "kubernaut_present_decision",
			Args: map[string]any{
				"session_id": "sess-1",
				"summary":    "Restart deployment",
				"rca":        map[string]any{"causal_chain": []any{"leak"}, "tool_calls_count": float64(2)},
				"options":    []any{map[string]any{"name": "Restart", "description": "Rollout restart"}},
				"rr_id":      "rr-alpha",
			},
		}}
		event := func(ts time.Time, parts ...*genai.Part) adksession.Event {
			return adksession.Event{
				LLMResponse: model.LLMResponse{Content: &genai.Content{Role: "model", Parts: parts}},
				Timestamp:   ts, InvocationID: "inv-1", Author: "model",
			}
		}
		return []adksession.Event{
			event(ts, &genai.Part{Text: "what is wrong with prod?"}),
			event(ts.Add(time.Second), watchCall),
			event(ts.Add(2*time.Second), watchResult),
			event(ts.Add(3*time.Second), watchNilResult),
			event(ts.Add(4*time.Second), decision),
		}
	}

	It("IT-AF-2903-OPENAPI-001: serves a transcript page satisfying the SessionTranscriptPage schema and rejecting undocumented fields", func() {
		doc := loadConsoleOpenAPI()
		schema := consoleResponseSchema(doc, path, "application/json", http.StatusOK)

		source := &stSourceStub{owner: "alice@corp", events: transcriptEvents()}
		recorder := serve(newSessionTranscriptHandler(source, &stAuthorizerStub{allow: true}, &stAuditRecorder{}),
			"/api/v1/console/sessions/sess-1/events")
		Expect(recorder.Code).To(Equal(http.StatusOK))

		body := decodeConsoleBody(recorder)
		Expect(body).To(HaveKeyWithValue("state", "success"))
		Expect(body).To(HaveKeyWithValue("kind", "SessionTranscriptList"))
		events, ok := body["events"].([]any)
		Expect(ok).To(BeTrue())
		Expect(events).To(HaveLen(5), "message, tool_call, tool_result, nil-response tool_result, decision")
		Expect(schema.VisitJSON(body)).To(Succeed(),
			"every documented kind — including a nil tool_response degraded to a payload-less tool_result — must match the pinned schema")

		// The nil-response tool_result (4th event) must omit the payload
		// entirely — serving tool_result: null would fail the oneOf.
		nilResult, ok := events[3].(map[string]any)
		Expect(ok).To(BeTrue())
		Expect(nilResult).To(HaveKeyWithValue("kind", "tool_result"))
		Expect(nilResult).NotTo(HaveKey("payload"), "a nil stored response must omit the payload, never serve tool_result: null")
		withResult, ok := events[2].(map[string]any)
		Expect(ok).To(BeTrue())
		withResultPayload, ok := withResult["payload"].(map[string]any)
		Expect(ok).To(BeTrue())
		Expect(withResultPayload).To(HaveKey("tool_result"))

		body["undocumented_field"] = undocumentedFieldValue
		Expect(schema.VisitJSON(body)).NotTo(Succeed())
	})

	It("IT-AF-2903-OPENAPI-002: serves a truncated page satisfying the completeness vocabulary", func() {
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

	It("IT-AF-2903-OPENAPI-003: serves 403/404/503 state envelopes and the 400 problem+json satisfying their documented schemas", func() {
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
