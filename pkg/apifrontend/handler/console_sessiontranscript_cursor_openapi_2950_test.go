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
	"net/http/httptest"
	"net/url"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	adksession "google.golang.org/adk/v2/session"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/sessiontranscript"
)

// IT-AF-2950-OPENAPI: the cursor page and the cursor parameter satisfy
// the amended pinned spec (FedRAMP SI-10). The spec is the declared
// single source of truth for the kubernaut-console adapter.
var _ = Describe("IT-AF-2950-OPENAPI: cursor contract conformance", func() {
	const path = "/api/v1/console/sessions/{sessionID}/events"

	It("IT-AF-2950-OPENAPI-001: the spec declares the cursor parameter and a served cursor page satisfies the SessionTranscriptPage schema", func() {
		doc := loadConsoleOpenAPI()
		item := doc.Paths.Find(path)
		Expect(item).NotTo(BeNil())
		var cursorSeen bool
		for _, param := range item.Get.Parameters {
			if param.Value != nil && param.Value.Name == "cursor" {
				cursorSeen = true
				Expect(param.Value.In).To(Equal("query"))
				Expect(param.Value.Required).To(BeFalse())
				Expect(param.Value.Schema).NotTo(BeNil())
				// The param must carry the named schema (DD-AF-024): the
				// wire shape lives on TranscriptCursor, never inline —
				// message_id stays fully opaque.
				Expect(param.Value.Schema.Ref).To(Equal("#/components/schemas/TranscriptCursor"),
					"the cursor param must reference the named TranscriptCursor schema")
				// The pinned SI-10 shape: dropping or loosening the
				// pattern must fail here, not surface to the console
				// adapter as an unbounded string.
				Expect(param.Value.Schema.Value.Pattern).To(Equal(`^st-[0-9a-f]{32}$`),
					"the spec must pin the cursor to the wire message_id shape")
			}
		}
		Expect(cursorSeen).To(BeTrue(), "the spec must declare the cursor query parameter")

		schema := consoleResponseSchema(doc, path, "application/json", http.StatusOK)
		ts := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
		source := &stSourceStub{owner: "alice@corp", events: []adksession.Event{
			stEvent("inv-1", ts, "model", "older turn"),
		}}
		read := newSessionTranscriptHandler(source, &stAuthorizerStub{allow: true}, &stAuditRecorder{})
		cursor := sessiontranscript.MessageID("inv-1", ts, 0)
		recorder := httptest.NewRecorder()
		read.ServeHTTP(recorder, stGet("/api/v1/console/sessions/sess-1/events?cursor="+url.QueryEscape(cursor)))
		Expect(recorder.Code).To(Equal(http.StatusOK))
		body := decodeConsoleBody(recorder)
		Expect(schema.VisitJSON(body)).To(Succeed(),
			"a cursor page is a SessionTranscriptPage — no new response shape exists")
	})
})
