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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/adk/v2/model"
	adksession "google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/handler"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/requestid"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/sessiontranscript"
)

// stSourceStub answers the service's narrow session-store seam.
type stSourceStub struct {
	owner        string
	ownerErr     error
	events       []adksession.Event
	truncated    bool
	readErr      error
	resolveCalls int
	readCalls    int
	lastOwner    string
	lastCursor   string
}

func (s *stSourceStub) ResolveOwner(context.Context, string) (string, error) {
	s.resolveCalls++
	return s.owner, s.ownerErr
}

func (s *stSourceStub) ReadEvents(_ context.Context, _, owner string, _ time.Time, _ int, cursor string) ([]adksession.Event, map[string]int, bool, error) {
	s.readCalls++
	s.lastOwner = owner
	s.lastCursor = cursor
	return s.events, nil, s.truncated, s.readErr
}

type stAuthorizerStub struct {
	allow bool
	err   error
}

func (a *stAuthorizerStub) Check(context.Context, string, []string, string) (bool, error) {
	return a.allow, a.err
}

type stAuditRecorder struct{ events []*audit.Event }

func (r *stAuditRecorder) Emit(_ context.Context, event *audit.Event) {
	r.events = append(r.events, event)
}

func newSessionTranscriptHandler(source sessiontranscript.Source, authorizer sessiontranscript.Authorizer, auditor audit.Emitter) http.Handler {
	svc, err := sessiontranscript.NewService(sessiontranscript.Dependencies{
		Source: source, Authorizer: authorizer, Auditor: auditor, Logger: logr.Discard(),
	})
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	// Route through a pattern mux so {sessionID} path values are populated
	// exactly as the production router does (family: erMux/clusterMux).
	h := requestid.Middleware(handler.NewConsoleSessionTranscriptHandler(svc, logr.Discard()))
	mux := http.NewServeMux()
	mux.Handle("GET /api/v1/console/sessions/{sessionID}/events", h)
	return mux
}

func stGet(path string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, path, http.NoBody)
	return req.WithContext(auth.WithUserIdentity(req.Context(), &auth.UserIdentity{Username: "alice@corp", Groups: []string{"sre"}}))
}

func stEvent(inv string, ts time.Time, author, text string) adksession.Event {
	return adksession.Event{
		LLMResponse: model.LLMResponse{
			Content: &genai.Content{Role: "model", Parts: []*genai.Part{{Text: text}}},
		},
		Timestamp: ts, InvocationID: inv, Author: author,
	}
}

var _ = Describe("IT-AF-2903: Console session-transcript read route (#2903, BR-INTERACTIVE-013)", func() {
	var (
		source     *stSourceStub
		authorizer *stAuthorizerStub
		auditor    *stAuditRecorder
		read       http.Handler
	)

	BeforeEach(func() {
		source = &stSourceStub{owner: "alice@corp"}
		authorizer = &stAuthorizerStub{allow: true}
		auditor = &stAuditRecorder{}
		read = newSessionTranscriptHandler(source, authorizer, auditor)
	})

	serve := func(path string) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		read.ServeHTTP(recorder, stGet(path))
		return recorder
	}

	It("IT-AF-2903-001 [AU-2]: requires an authenticated identity", func() {
		recorder := httptest.NewRecorder()
		read.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/sessions/sess-1/events", http.NoBody))
		Expect(recorder.Code).To(Equal(http.StatusUnauthorized))
		Expect(recorder.Header().Get("Content-Type")).To(ContainSubstring("application/problem+json"))
	})

	It("IT-AF-2903-002 [AC-6]: SAR denial and ownership mismatch both serve a 403 state envelope with no events", func() {
		authorizer.allow = false
		recorder := serve("/api/v1/console/sessions/sess-1/events")
		Expect(recorder.Code).To(Equal(http.StatusForbidden))
		var envelope map[string]any
		Expect(json.Unmarshal(recorder.Body.Bytes(), &envelope)).To(Succeed())
		Expect(envelope).To(HaveKeyWithValue("state", "forbidden"))
		Expect(envelope).NotTo(HaveKey("events"), "a denied read never carries events")

		authorizer.allow = true
		source.owner = "bob@corp"
		recorder = serve("/api/v1/console/sessions/sess-1/events")
		Expect(recorder.Code).To(Equal(http.StatusForbidden))
		envelope = map[string]any{}
		Expect(json.Unmarshal(recorder.Body.Bytes(), &envelope)).To(Succeed())
		Expect(envelope).To(HaveKeyWithValue("state", "forbidden"))
		Expect(source.readCalls).To(Equal(0), "a non-owner never triggers a transcript read")
	})

	It("IT-AF-2903-002b [AU-2, AC-6]: a service-account denial is audited with the request's attribution", func() {
		request := httptest.NewRequest(http.MethodGet, "/api/v1/console/sessions/sess-sa/events?after=2026-12-21T12:00:00Z", http.NoBody)
		request = request.WithContext(auth.WithUserIdentity(request.Context(), &auth.UserIdentity{Username: "system:sa", Groups: []string{"sa"}, IsServiceAccount: true}))
		recorder := httptest.NewRecorder()
		read.ServeHTTP(recorder, request)
		Expect(recorder.Code).To(Equal(http.StatusForbidden))

		Expect(auditor.events).To(HaveLen(1), "the SA rejection is part of the read trail (CC7.2)")
		event := auditor.events[0]
		Expect(event.Type).To(Equal(audit.EventConsoleSessionTranscriptRead))
		Expect(event.UserID).To(Equal("system:sa"))
		Expect(event.Detail["result_state"]).To(Equal("forbidden"))
		Expect(event.Detail["session_fingerprint"]).To(HavePrefix("sha256:"),
			"the audited denial fingerprints the REQUESTED session id, not an empty string")
		for _, v := range event.Detail {
			Expect(v).NotTo(ContainSubstring("sess-sa"), "the raw session id never appears in audit details")
		}
		Expect(event.Detail["as_of"]).To(Equal("2026-12-21T12:00:00Z"),
			"the lenient after marker is attributed even though the query was never parsed")

		// CodeRabbit strengthening: the denial's fingerprint must match a
		// normal read's fingerprint for the SAME session (proving the
		// requested id was attributed, not an empty string), and a
		// different requested session must produce a different fingerprint.
		denialFingerprint := event.Detail["session_fingerprint"]
		normalRecorder := serve("/api/v1/console/sessions/sess-sa/events")
		Expect(normalRecorder.Code).To(Equal(http.StatusOK))
		Expect(auditor.events).To(HaveLen(2))
		Expect(auditor.events[1].Detail["session_fingerprint"]).To(Equal(denialFingerprint),
			"the SA denial and a normal read of the same session fingerprint identically")
		otherRecorder := serve("/api/v1/console/sessions/sess-other/events")
		Expect(otherRecorder.Code).To(Equal(http.StatusOK))
		Expect(auditor.events).To(HaveLen(3))
		Expect(auditor.events[2].Detail["session_fingerprint"]).NotTo(Equal(denialFingerprint),
			"a different requested session produces a different fingerprint")
	})

	It("IT-AF-2903-003 [SI-10]: invalid, duplicated, unsupported or supplied-but-empty parameters get a 400 problem envelope", func() {
		for _, query := range []string{
			"after=not-a-timestamp",
			"after=",
			"after=2026-12-21T12:00:00Z&tail=0",
			"tail=-1",
			"tail=501",
			"tail=abc",
			"tail=200&tail=100",
			"message_id=custom", // not part of the contract
			"after=%ZZ",         // malformed query encoding
		} {
			recorder := serve("/api/v1/console/sessions/sess-1/events?" + query)
			ExpectWithOffset(1, recorder.Code).To(Equal(http.StatusBadRequest), "query %q", query)
			ExpectWithOffset(1, recorder.Header().Get("Content-Type")).To(ContainSubstring("application/problem+json"), "query %q", query)
		}

		recorder := serve("/api/v1/console/sessions/bad%20id/events")
		Expect(recorder.Code).To(Equal(http.StatusBadRequest), "malformed session references are rejected")
		Expect(recorder.Header().Get("Content-Type")).To(ContainSubstring("application/problem+json"))
	})

	It("IT-AF-2903-004 [fail-closed]: a missing session serves a 404 state envelope, never an empty page", func() {
		source.ownerErr = fmt.Errorf("get session: %w", adksession.ErrNotFound)
		recorder := serve("/api/v1/console/sessions/sess-gone/events")
		Expect(recorder.Code).To(Equal(http.StatusNotFound))
		var envelope map[string]any
		Expect(json.Unmarshal(recorder.Body.Bytes(), &envelope)).To(Succeed())
		Expect(envelope).To(HaveKeyWithValue("state", "not_found"))
	})

	It("IT-AF-2903-005 [AC-6]: an authorizer infrastructure failure serves a 503 state envelope", func() {
		authorizer.err = errors.New("sar backend down")
		recorder := serve("/api/v1/console/sessions/sess-1/events")
		Expect(recorder.Code).To(Equal(http.StatusServiceUnavailable))
		var envelope map[string]any
		Expect(json.Unmarshal(recorder.Body.Bytes(), &envelope)).To(Succeed())
		Expect(envelope).To(HaveKeyWithValue("state", "unavailable"))
		Expect(source.resolveCalls).To(Equal(0), "the session source is never queried on authorizer error")
	})

	It("IT-AF-2903-005b [AU-9]: a HEAD request (Go 1.22 GET-pattern match) gets the in-handler 405 with an explicit Allow header", func() {
		// ocr-gate round-9: the method-pattern mux dispatches HEAD to
		// "GET" routes, so the 405 comes from the handler itself — and
		// must advertise Allow: GET (RFC 9110 §10.2.3) like every other
		// rejected method.
		req := httptest.NewRequest(http.MethodHead, "/api/v1/console/sessions/sess-1/events", http.NoBody)
		req = req.WithContext(auth.WithUserIdentity(req.Context(), &auth.UserIdentity{Username: "alice@corp", Groups: []string{"sre"}}))
		recorder := httptest.NewRecorder()
		newSessionTranscriptHandler(source, authorizer, auditor).ServeHTTP(recorder, req)
		Expect(recorder.Code).To(Equal(http.StatusMethodNotAllowed), "HEAD reaches the in-handler 405")
		Expect(recorder.Header().Get("Allow")).To(Equal(http.MethodGet),
			"the 405 must advertise the only allowed method")
		Expect(source.resolveCalls).To(Equal(0), "a rejected method never reaches the session source")
	})

	It("IT-AF-2903-006 [AU-2/AU-3]: an authorized owner read serves a 200 transcript page and emits exactly one read audit", func() {
		ts := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
		source.events = []adksession.Event{stEvent("inv-1", ts, "model", "RCA complete")}
		recorder := serve("/api/v1/console/sessions/sess-1/events")
		Expect(recorder.Code).To(Equal(http.StatusOK))

		var page map[string]any
		Expect(json.Unmarshal(recorder.Body.Bytes(), &page)).To(Succeed())
		Expect(page).To(HaveKeyWithValue("apiVersion", "console.kubernaut.ai/v1"))
		Expect(page).To(HaveKeyWithValue("kind", "SessionTranscriptList"))
		Expect(page).To(HaveKeyWithValue("state", "success"))
		Expect(page).To(HaveKeyWithValue("session_id", "sess-1"))
		Expect(page).To(HaveKeyWithValue("completeness", "complete"))
		events, ok := page["events"].([]any)
		Expect(ok).To(BeTrue())
		Expect(events).To(HaveLen(1))
		first, ok := events[0].(map[string]any)
		Expect(ok).To(BeTrue())
		Expect(first).To(HaveKeyWithValue("kind", "message"))
		Expect(first).To(HaveKey("message_id"), "message_id is always present")

		Expect(auditor.events).To(HaveLen(1), "exactly one read audit per HTTP read")
		Expect(auditor.events[0].Type).To(Equal(audit.EventConsoleSessionTranscriptRead))
	})

	It("IT-AF-2903-007 [honest limits]: zero events after the floor serves state=empty, not an error", func() {
		recorder := serve("/api/v1/console/sessions/sess-1/events")
		Expect(recorder.Code).To(Equal(http.StatusOK))
		var page map[string]any
		Expect(json.Unmarshal(recorder.Body.Bytes(), &page)).To(Succeed())
		Expect(page).To(HaveKeyWithValue("state", "empty"))
		Expect(page).To(HaveKeyWithValue("events", []any{}))
	})

	It("IT-AF-2903-008 [honest limits]: an over-budget projection fails closed 503 (retryable with a smaller tail)", func() {
		ts := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
		// Prose filler: the replay now applies the live redaction pass
		// (security.RedactText), and pure base64-shaped filler would be
		// wholly redacted (shrinking the body below the budget). Spaces
		// keep the text secret-free so the budget is exercised as intended.
		huge := strings.Repeat("filler prose for the response budget guard ", 18000)
		source.events = []adksession.Event{
			stEvent("inv-huge", ts, "user", huge),
			stEvent("inv-huge", ts.Add(time.Second), "model", huge),
			stEvent("inv-huge", ts.Add(2*time.Second), "model", huge),
		}
		recorder := serve("/api/v1/console/sessions/sess-1/events")
		Expect(recorder.Code).To(Equal(http.StatusServiceUnavailable))
		var envelope map[string]any
		Expect(json.Unmarshal(recorder.Body.Bytes(), &envelope)).To(Succeed())
		Expect(envelope).To(HaveKeyWithValue("state", "unavailable"))

		// A3 fix pin: exactly one audit event, and it records the SERVED
		// state (unavailable), never the projected success the client did
		// not receive. truncated=false too (ocr-gate round-13): the page
		// was never served, so the projection-level truncation flag must
		// not leak into the audit of an envelope.
		Expect(auditor.events).To(HaveLen(1), "exactly one read audit per HTTP read")
		Expect(auditor.events[0].Type).To(Equal(audit.EventConsoleSessionTranscriptRead))
		Expect(auditor.events[0].Detail["result_state"]).To(Equal("unavailable"),
			"the over-budget downgrade audits the served wire state")
		Expect(auditor.events[0].Detail["event_count"]).To(Equal("0"),
			"an over-budget response serves an envelope, not the page: zero events were served")
		Expect(auditor.events[0].Detail["truncated"]).To(Equal("false"),
			"an envelope was served, not a truncated page: the audit records the served outcome, not the source outcome")
	})
})
