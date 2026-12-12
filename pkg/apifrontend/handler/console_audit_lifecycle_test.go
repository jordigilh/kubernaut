package handler_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auditlifecycle"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ds"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/handler"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/requestid"
)

// auditLifecycleSourceStub answers the service's narrow DS seam.
type auditLifecycleSourceStub struct {
	page ds.CorrelationAuditPage
	err  error
}

func (s *auditLifecycleSourceStub) QueryCorrelationAuditEvents(_ context.Context, _ ds.CorrelationAuditQuery) (ds.CorrelationAuditPage, error) {
	// The stub models a DS that always returns pagination metadata.
	s.page.PaginationKnown = true
	return s.page, s.err
}

// auditLifecycleAuthorizerStub answers the narrow capability check.
type auditLifecycleAuthorizerStub struct {
	allow bool
	err   error
}

func (a *auditLifecycleAuthorizerStub) Check(_ context.Context, _ string, _ []string, _ string) (bool, error) {
	return a.allow, a.err
}

type auditLifecycleAuditRecorder struct{ events []*audit.Event }

func (r *auditLifecycleAuditRecorder) Emit(_ context.Context, event *audit.Event) {
	r.events = append(r.events, event)
}

func newAuditLifecycleHandler(source auditlifecycle.Source, authorizer auditlifecycle.Authorizer, auditor audit.Emitter) http.Handler {
	svc, err := auditlifecycle.NewService(auditlifecycle.Dependencies{
		Source: source, Authorizer: authorizer, Auditor: auditor, Logger: logr.Discard(),
	})
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return requestid.Middleware(handler.NewConsoleAuditLifecycleHandler(svc, logr.Discard()))
}

func auditLifecycleGet(path string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, path, http.NoBody)
	return req.WithContext(auth.WithUserIdentity(req.Context(), &auth.UserIdentity{Username: "auditor@corp", Groups: []string{"l3-audit"}}))
}

var _ = Describe("IT-AF-2749: Console audit lifecycle read route", func() {
	var (
		source     *auditLifecycleSourceStub
		authorizer *auditLifecycleAuthorizerStub
		auditor    *auditLifecycleAuditRecorder
		read       http.Handler
	)

	BeforeEach(func() {
		source = &auditLifecycleSourceStub{}
		authorizer = &auditLifecycleAuthorizerStub{allow: true}
		auditor = &auditLifecycleAuditRecorder{}
		read = newAuditLifecycleHandler(source, authorizer, auditor)
	})

	auditLifecycleSuccessPage := func() ds.CorrelationAuditPage {
		ts := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		return ds.CorrelationAuditPage{
			Total: 1,
			Events: []ds.CorrelationAuditEvent{
				{
					EventID: "0f4f79e4-7a8b-4b6e-9d2f-3c1b2a4d5e6f", Version: "1.0", Timestamp: ts,
					EventType: "orchestrator.approval.decided", Category: "approval", Action: "decided", Outcome: "success",
					ActorType: "service", ActorID: "authwebhook",
					Attribution: ds.AuditAttribution{ActingUser: "alice@corp", Reviewer: "alice@corp", Reason: "ok"},
				},
			},
		}
	}

	It("IT-AF-2749-001 [AU-2, AC-6]: requires an authenticated identity", func() {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/console/audit/lifecycle?correlation_id=rr-123", http.NoBody)
		recorder := httptest.NewRecorder()
		read.ServeHTTP(recorder, req)
		Expect(recorder.Code).To(Equal(http.StatusUnauthorized))
		Expect(recorder.Header().Get("Content-Type")).To(ContainSubstring("application/problem+json"))
	})

	It("IT-AF-2749-002 [AC-6]: an authenticated user without the narrow grant gets a 403 state envelope", func() {
		authorizer.allow = false
		source.page = auditLifecycleSuccessPage()
		recorder := httptest.NewRecorder()
		read.ServeHTTP(recorder, auditLifecycleGet("/api/v1/console/audit/lifecycle?correlation_id=rr-123"))
		Expect(recorder.Code).To(Equal(http.StatusForbidden))
		var envelope map[string]any
		Expect(json.Unmarshal(recorder.Body.Bytes(), &envelope)).To(Succeed())
		Expect(envelope).To(HaveKeyWithValue("state", "forbidden"))
		Expect(envelope).NotTo(HaveKey("events"), "a denied read never carries events")
	})

	It("IT-AF-2749-003 [SI-10]: invalid, duplicated and unsupported parameters get a 400 problem envelope", func() {
		for _, query := range []string{
			"",                        // missing correlation_id
			"correlation_id=",         // empty correlation_id
			"correlation_id=rr%20123", // unsupported characters
			"correlation_id=rr-123&limit=0",
			"correlation_id=rr-123&limit=999",
			"correlation_id=rr-123&cursor=abc",
			"correlation_id=rr-123&correlation_id=rr-456",
			"correlation_id=rr-123&event_type=x", // not part of the contract
		} {
			recorder := httptest.NewRecorder()
			read.ServeHTTP(recorder, auditLifecycleGet("/api/v1/console/audit/lifecycle?"+query))
			ExpectWithOffset(1, recorder.Code).To(Equal(http.StatusBadRequest), "query %q", query)
			ExpectWithOffset(1, recorder.Header().Get("Content-Type")).To(ContainSubstring("application/problem+json"), "query %q", query)
		}
	})

	It("IT-AF-2749-010 [CC7.2]: an authenticated validation-rejected query is audited once without reaching DataStorage", func() {
		recorder := httptest.NewRecorder()
		read.ServeHTTP(recorder, auditLifecycleGet("/api/v1/console/audit/lifecycle?correlation_id=rr-123&limit=0"))
		Expect(recorder.Code).To(Equal(http.StatusBadRequest))
		Expect(auditor.events).To(HaveLen(1), "the rejected attempt is audited exactly once (handler-side only)")
		Expect(auditor.events[0].Type).To(Equal(audit.EventConsoleAuditLifecycleRead))
		Expect(auditor.events[0].CorrelationID).NotTo(Equal("rr-123"), "the read event must never join the business correlation's audit stream (the request middleware's generated id is used)")
		Expect(auditor.events[0].Detail["result_state"]).To(Equal("unavailable"))
		Expect(auditor.events[0].Detail["correlation_fingerprint"]).To(HavePrefix("sha256:"))

		By("auditing an oversized correlation id without emitting it raw")
		oversized := "rr-" + strings.Repeat("a", 300)
		auditor.events = nil
		recorder = httptest.NewRecorder()
		read.ServeHTTP(recorder, auditLifecycleGet("/api/v1/console/audit/lifecycle?correlation_id="+oversized))
		Expect(recorder.Code).To(Equal(http.StatusBadRequest))
		Expect(auditor.events).To(HaveLen(1), "an oversized correlation id still leaves a bounded audit event")
		Expect(auditor.events[0].Detail["correlation_fingerprint"]).To(HavePrefix("sha256:"))
		Expect(auditor.events[0].Detail["correlation_fingerprint"]).To(HaveLen(71), "the fingerprint is fixed-length regardless of the raw input")
	})

	It("UT-AF-2825-AUDIT-D1-001 [BR-AUDIT-005, SI-10, AU-3, CC7.2]: rejects a malformed cursor encoding and still audits the supplied correlation id", func() {
		// #2825 ratified contract (D1): a malformed raw query encoding is a
		// 400, never silently decoded into an accepted request. The partially
		// parsed pairs must survive so the invalid-read audit event still
		// carries the SUPPLIED correlation identity (correlation fingerprint
		// in Detail; the event's own CorrelationID stays the request id so
		// read events never join the business correlation's audit stream).
		req := auditLifecycleGet("/api/v1/console/audit/lifecycle?correlation_id=rr-1&cursor=%ZZ")
		req.Header.Set("X-Request-ID", "req-2825-audit-d1")
		recorder := httptest.NewRecorder()

		read.ServeHTTP(recorder, req)

		Expect(recorder.Code).To(Equal(http.StatusBadRequest))
		Expect(recorder.Header().Get("Content-Type")).To(ContainSubstring("application/problem+json"))
		Expect(auditor.events).To(HaveLen(1), "the rejected attempt is audited exactly once")
		event := auditor.events[0]
		Expect(event.Type).To(Equal(audit.EventConsoleAuditLifecycleRead))
		Expect(event.Detail["correlation_fingerprint"]).To(Equal(auditlifecycle.CorrelationFingerprint("rr-1")), "the supplied correlation id must survive the malformed-encoding rejection")
		Expect(event.Detail["result_state"]).To(Equal("unavailable"))
		Expect(event.CorrelationID).To(Equal("req-2825-audit-d1"), "the read event carries the request id, never the business correlation")
	})

	It("UT-AF-2825-AUDIT-D2-001 [SI-10]: rejects a supplied-but-empty limit while keeping the default for an absent one", func() {
		recorder := httptest.NewRecorder()
		read.ServeHTTP(recorder, auditLifecycleGet("/api/v1/console/audit/lifecycle?correlation_id=rr-1&limit="))
		Expect(recorder.Code).To(Equal(http.StatusBadRequest), "presence decides: ?limit= is a malformed request, not an omitted filter")
		Expect(auditor.events).To(HaveLen(1))
		Expect(auditor.events[0].Detail["correlation_fingerprint"]).To(Equal(auditlifecycle.CorrelationFingerprint("rr-1")))
	})

	It("UT-AF-2825-AUDIT-D2-002 [SI-10]: rejects a supplied-but-empty cursor while keeping the default for an absent one", func() {
		recorder := httptest.NewRecorder()
		read.ServeHTTP(recorder, auditLifecycleGet("/api/v1/console/audit/lifecycle?correlation_id=rr-1&cursor="))
		Expect(recorder.Code).To(Equal(http.StatusBadRequest), "presence decides: ?cursor= is a malformed request, not an omitted cursor")
		Expect(auditor.events).To(HaveLen(1))
		Expect(auditor.events[0].Detail["correlation_fingerprint"]).To(Equal(auditlifecycle.CorrelationFingerprint("rr-1")))
	})

	It("IT-AF-2749-004 [BR-API-001, SI-10]: the served page satisfies the versioned OpenAPI schema and rejects undocumented fields", func() {
		doc := loadConsoleOpenAPI()
		source.page = auditLifecycleSuccessPage()
		recorder := httptest.NewRecorder()
		read.ServeHTTP(recorder, auditLifecycleGet("/api/v1/console/audit/lifecycle?correlation_id=rr-123"))
		Expect(recorder.Code).To(Equal(http.StatusOK))

		schema := consoleResponseSchema(doc, "/api/v1/console/audit/lifecycle", "application/json", http.StatusOK)
		body := decodeConsoleBody(recorder)
		Expect(body).To(HaveKeyWithValue("state", "success"))
		Expect(body).To(HaveKeyWithValue("apiVersion", "console.kubernaut.ai/v1"))
		Expect(body).To(HaveKeyWithValue("kind", "AuditLifecycleList"))
		Expect(body).To(HaveKeyWithValue("correlation_id", "rr-123"))
		Expect(schema.VisitJSON(body)).To(Succeed(), "the served page must match the documented schema")

		body["undocumented_field"] = "not-in-contract"
		Expect(schema.VisitJSON(body)).NotTo(Succeed(), "the projection is allowlisted, not extensible")
	})

	It("IT-AF-2749-005 [AU-9]: an unresolvable correlation id gets a 404 not_found state envelope, never events", func() {
		source.page = ds.CorrelationAuditPage{}
		recorder := httptest.NewRecorder()
		read.ServeHTTP(recorder, auditLifecycleGet("/api/v1/console/audit/lifecycle?correlation_id=rr-unknown"))
		Expect(recorder.Code).To(Equal(http.StatusNotFound))
		var envelope map[string]any
		Expect(json.Unmarshal(recorder.Body.Bytes(), &envelope)).To(Succeed())
		Expect(envelope).To(HaveKeyWithValue("state", "not_found"))
	})

	It("IT-AF-2749-006 [fail-open safety]: a source error gets a 503 unavailable state envelope", func() {
		source.err = errors.New("ds unavailable")
		recorder := httptest.NewRecorder()
		read.ServeHTTP(recorder, auditLifecycleGet("/api/v1/console/audit/lifecycle?correlation_id=rr-123"))
		Expect(recorder.Code).To(Equal(http.StatusServiceUnavailable))
		var envelope map[string]any
		Expect(json.Unmarshal(recorder.Body.Bytes(), &envelope)).To(Succeed())
		Expect(envelope).To(HaveKeyWithValue("state", "unavailable"))
	})

	It("IT-AF-2749-007 [AU-9]: the route serves GET only; other methods are rejected", func() {
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch} {
			req := httptest.NewRequest(method, "/api/v1/console/audit/lifecycle?correlation_id=rr-123", http.NoBody)
			req = req.WithContext(auth.WithUserIdentity(req.Context(), &auth.UserIdentity{Username: "auditor@corp"}))
			recorder := httptest.NewRecorder()
			read.ServeHTTP(recorder, req)
			ExpectWithOffset(1, recorder.Code).To(Equal(http.StatusMethodNotAllowed), "method %s", method)
		}
	})

	It("IT-AF-2749-008 [CC7.2]: a successful read emits the console audit lifecycle read event", func() {
		source.page = auditLifecycleSuccessPage()
		recorder := httptest.NewRecorder()
		req := auditLifecycleGet("/api/v1/console/audit/lifecycle?correlation_id=rr-123")
		req.Header.Set("X-Request-ID", "req-2749-read")
		read.ServeHTTP(recorder, req)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(auditor.events).To(HaveLen(1))
		Expect(auditor.events[0].Type).To(Equal(audit.EventConsoleAuditLifecycleRead))
		Expect(auditor.events[0].CorrelationID).To(Equal("req-2749-read"), "the read event correlates by request id, never the business correlation")
		Expect(auditor.events[0].RequestID).To(Equal("req-2749-read"), "the persisted read event carries the middleware request id for HTTP-response correlation")
		Expect(auditor.events[0].Detail["correlation_fingerprint"]).To(HavePrefix("sha256:"))
	})
})
