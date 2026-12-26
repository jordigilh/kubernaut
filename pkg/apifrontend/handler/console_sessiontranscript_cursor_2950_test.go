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
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	adksession "google.golang.org/adk/v2/session"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/sessiontranscript"
)

// IT-AF-2950: the cursor query parameter on the Console
// session-transcript read route (#2950, BR-INTERACTIVE-013 amendment).
var _ = Describe("IT-AF-2950: transcript read cursor parameter (#2950)", func() {
	ts := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	validCursor := sessiontranscript.MessageID("inv-1", ts, 0)

	var source *stSourceStub

	BeforeEach(func() {
		source = &stSourceStub{owner: "alice@corp", events: []adksession.Event{
			stEvent("inv-1", ts, "model", "older turn"),
		}}
	})

	serve := func(auditor *stAuditRecorder, path string) *httptest.ResponseRecorder {
		read := newSessionTranscriptHandler(source, &stAuthorizerStub{allow: true}, auditor)
		recorder := httptest.NewRecorder()
		read.ServeHTTP(recorder, stGet(path))
		return recorder
	}

	It("IT-AF-2950-001 [BR-INTERACTIVE-013 SC-4a]: an authorized owner cursor read serves the older page with one audit event", func() {
		source.events = []adksession.Event{
			stEvent("inv-1", ts.Add(-time.Minute), "model", "older turn"),
		}
		auditor := &stAuditRecorder{}
		recorder := serve(auditor, "/api/v1/console/sessions/sess-1/events?cursor="+url.QueryEscape(validCursor))
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(source.lastCursor).To(Equal(validCursor), "the cursor reaches the store seam verbatim")

		body := decodeConsoleBody(recorder)
		events, ok := body["events"].([]any)
		Expect(ok).To(BeTrue())
		Expect(events).To(HaveLen(1), "the older page is served")
		first, ok := events[0].(map[string]any)
		Expect(ok).To(BeTrue())
		Expect(first).To(HaveKeyWithValue("text", "older turn"))
		Expect(body).To(HaveKeyWithValue("completeness", "complete"),
			"completeness=truncated only while older events remain")
		Expect(auditor.events).To(HaveLen(1), "one audit event per cursor read")
		Expect(auditor.events[0].Type).To(Equal(audit.EventConsoleSessionTranscriptRead))
	})

	It("IT-AF-2950-002 [SI-10]: malformed, empty-supplied and duplicated cursor values are 400 problem+json", func() {
		for _, path := range []string{
			"/api/v1/console/sessions/sess-1/events?cursor=",
			"/api/v1/console/sessions/sess-1/events?cursor=not-a-cursor",
			"/api/v1/console/sessions/sess-1/events?cursor=" + validCursor + "&cursor=" + validCursor,
			"/api/v1/console/sessions/sess-1/events?cursor=%ZZ",
		} {
			recorder := serve(&stAuditRecorder{}, path)
			Expect(recorder.Code).To(Equal(http.StatusBadRequest), "cursor query %q must be rejected", path)
			Expect(recorder.Header().Get("Content-Type")).To(ContainSubstring("application/problem+json"))
		}
		Expect(source.readCalls).To(Equal(0), "validation fails before the store is queried")
	})

	It("IT-AF-2950-003 [SC-4a]: a cursor the store cannot resolve serves the 404 state envelope", func() {
		source.readErr = fmt.Errorf("transcript read for session %q: %w", "sess-1", adksession.ErrNotFound)
		recorder := serve(&stAuditRecorder{}, "/api/v1/console/sessions/sess-1/events?cursor="+url.QueryEscape(validCursor))
		Expect(recorder.Code).To(Equal(http.StatusNotFound))
		body := decodeConsoleBody(recorder)
		Expect(body).To(HaveKeyWithValue("state", "not_found"),
			"an unresolvable cursor is an honest not_found, never an empty-but-successful page")
	})

	It("IT-AF-2950-004 [AU-2/CC7.2]: a cursor read emits exactly one audit event for the served outcome", func() {
		auditor := &stAuditRecorder{}
		read := newSessionTranscriptHandler(source, &stAuthorizerStub{allow: true}, auditor)
		recorder := httptest.NewRecorder()
		read.ServeHTTP(recorder, stGet("/api/v1/console/sessions/sess-1/events?cursor="+url.QueryEscape(validCursor)))

		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(auditor.events).To(HaveLen(1), "handler-owned audit boundary: exactly one event per cursor read")
		Expect(auditor.events[0].Type).To(Equal(audit.EventConsoleSessionTranscriptRead))
		Expect(auditor.events[0].Detail["result_state"]).To(Equal("success"))
		Expect(auditor.events[0].Detail["event_count"]).To(Equal("1"),
			"the handler must pass the served event count through the audit boundary")
		Expect(auditor.events[0].Detail["truncated"]).To(Equal("false"),
			"the handler must pass the served truncation flag through the audit boundary")
	})
})
