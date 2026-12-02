package ds

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"testing"
)

// correlationQueryServer captures the query AuditEvents request and answers a
// canned correlation-scoped page.
type correlationQueryServer struct {
	capturedQuery url.Values
	response      string
	status        int
}

func (s *correlationQueryServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.capturedQuery = r.URL.Query()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(s.status)
	_, _ = w.Write([]byte(s.response))
}

const correlationQueryResponse = `{
  "data": [
    {
      "event_id": "0f4f79e4-7a8b-4b6e-9d2f-3c1b2a4d5e6f",
      "version": "1.0",
      "event_type": "aiagent.session.started",
      "event_timestamp": "2026-12-01T10:00:00Z",
      "event_category": "aiagent",
      "event_action": "started",
      "event_outcome": "success",
      "actor_type": "service",
      "actor_id": "kubernaut-agent",
      "correlation_id": "rr-123",
      "namespace": "payments",
      "cluster_id": "cluster-a",
      "severity": "critical",
      "retention_days": 2555,
      "legal_hold": true,
      "event_data": {
        "event_type": "aiagent.session.started",
        "event_id": "0f4f79e4-7a8b-4b6e-9d2f-3c1b2a4d5e6f",
        "session_id": "sess-1",
        "incident_id": "rr-123",
        "created_by": "alice@corp"
      }
    }
  ],
  "pagination": {"limit": 50, "offset": 0, "total": 1, "has_more": false}
}`

// UT-AF-2749-009 [BR-AUDIT-005]: the correlation query always sends the
// correlation filter, forwards bounded paging, and maps the full typed page.
func TestOgenClient_QueryCorrelationAuditEvents_MapsTypedPage(t *testing.T) {
	server := &correlationQueryServer{response: correlationQueryResponse, status: http.StatusOK}
	client := newTestOgenClient(t, server)

	page, err := client.QueryCorrelationAuditEvents(context.Background(), CorrelationAuditQuery{
		CorrelationID: "rr-123", Limit: 50, Offset: 0,
	})
	if err != nil {
		t.Fatalf("QueryCorrelationAuditEvents() error = %v", err)
	}

	if got := server.capturedQuery.Get("correlation_id"); got != "rr-123" {
		t.Errorf("correlation_id filter = %q, want rr-123", got)
	}
	if got := server.capturedQuery.Get("limit"); got != "50" {
		t.Errorf("limit = %q, want 50", got)
	}
	if got := server.capturedQuery.Get("offset"); got != "0" {
		t.Errorf("offset = %q, want 0", got)
	}

	if page.Total != 1 || page.HasMore {
		t.Errorf("pagination = total %d has_more %v, want 1 false", page.Total, page.HasMore)
	}
	if len(page.Events) != 1 {
		t.Fatalf("events = %d, want 1", len(page.Events))
	}
	e := page.Events[0]
	if e.EventID != "0f4f79e4-7a8b-4b6e-9d2f-3c1b2a4d5e6f" {
		t.Errorf("event id = %q", e.EventID)
	}
	if e.EventType != "aiagent.session.started" || e.Category != "aiagent" || e.Action != "started" || e.Outcome != "success" {
		t.Errorf("typed fields = %+v", e)
	}
	if e.ActorType != "service" || e.ActorID != "kubernaut-agent" {
		t.Errorf("actor = %s/%s", e.ActorType, e.ActorID)
	}
	if e.Namespace != "payments" || e.ClusterID != "cluster-a" || e.Severity != "critical" {
		t.Errorf("context fields = %+v", e)
	}
	if e.RetentionDays == nil || *e.RetentionDays != 2555 {
		t.Errorf("retention days = %v, want 2555", e.RetentionDays)
	}
	if !e.LegalHold {
		t.Error("legal hold = false, want true")
	}
	// AU-3 attribution extraction: created_by is the acting user; incident_id
	// is the case reference.
	if e.Attribution.ActingUser != "alice@corp" {
		t.Errorf("acting user = %q, want alice@corp", e.Attribution.ActingUser)
	}
	if e.Attribution.Initiator != "alice@corp" {
		t.Errorf("initiator = %q, want alice@corp", e.Attribution.Initiator)
	}
	if e.Attribution.CaseRef != "rr-123" {
		t.Errorf("case ref = %q, want rr-123", e.Attribution.CaseRef)
	}
	// Redaction by construction: no actor IP, error message or raw payload
	// field exists on the projected type, and the projection still
	// serializes.
	if _, err := json.Marshal(e); err != nil {
		t.Fatalf("marshal projected event: %v", err)
	}
}

// UT-AF-2749-009b [BR-AUDIT-005, AU-9]: an empty correlation ID fails closed
// before any request is issued.
func TestOgenClient_QueryCorrelationAuditEvents_FailClosedWithoutCorrelation(t *testing.T) {
	server := &correlationQueryServer{response: correlationQueryResponse, status: http.StatusOK}
	client := newTestOgenClient(t, server)

	if _, err := client.QueryCorrelationAuditEvents(context.Background(), CorrelationAuditQuery{}); err == nil {
		t.Fatal("expected an error for an empty correlation id")
	}
	if server.capturedQuery != nil {
		t.Error("no request may be issued for an empty correlation id")
	}
}

// UT-AF-2749-009c [BR-AUDIT-005]: limit is bounded and defaults are applied.
func TestOgenClient_QueryCorrelationAuditEvents_BoundsLimit(t *testing.T) {
	server := &correlationQueryServer{response: correlationQueryResponse, status: http.StatusOK}
	client := newTestOgenClient(t, server)

	if _, err := client.QueryCorrelationAuditEvents(context.Background(), CorrelationAuditQuery{CorrelationID: "rr-1", Limit: 5000}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := server.capturedQuery.Get("limit"); got != "1000" {
		t.Errorf("limit = %q, want clamped to 1000", got)
	}
}

const correlationQueryResponseNoPagination = `{
  "data": [
    {
      "event_id": "0f4f79e4-7a8b-4b6e-9d2f-3c1b2a4d5e6f",
      "version": "1.0",
      "event_type": "aiagent.session.started",
      "event_timestamp": "2026-12-01T10:00:00Z",
      "event_category": "aiagent",
      "event_action": "started",
      "event_outcome": "success",
      "correlation_id": "rr-123",
      "event_data": {
        "event_type": "aiagent.session.started",
        "event_id": "0f4f79e4-7a8b-4b6e-9d2f-3c1b2a4d5e6f",
        "session_id": "sess-1"
      }
    }
  ]
}`

// UT-AF-2749-009e [BR-AUDIT-005, fail-open safety]: a response without a
// pagination block maps to an unknown-pagination page the caller must not
// classify from.
func TestOgenClient_QueryCorrelationAuditEvents_UnknownPagination(t *testing.T) {
	server := &correlationQueryServer{response: correlationQueryResponseNoPagination, status: http.StatusOK}
	client := newTestOgenClient(t, server)

	page, err := client.QueryCorrelationAuditEvents(context.Background(), CorrelationAuditQuery{CorrelationID: "rr-123"})
	if err != nil {
		t.Fatalf("QueryCorrelationAuditEvents() error = %v", err)
	}
	if page.PaginationKnown {
		t.Error("pagination known = true, want false when the pagination block is absent")
	}
	if len(page.Events) != 1 {
		t.Fatalf("events = %d, want 1 (events still project; classification is the caller's fail-closed concern)", len(page.Events))
	}
}

// UT-AF-2749-009f [BR-AUDIT-005]: a response with a partially populated
// pagination block (total present, has_more absent) is still unknown.
func TestOgenClient_QueryCorrelationAuditEvents_PartialPagination(t *testing.T) {
	server := &correlationQueryServer{
		response: `{"data": [], "pagination": {"limit": 50, "offset": 0, "total": 0}}`,
		status:   http.StatusOK,
	}
	client := newTestOgenClient(t, server)

	page, err := client.QueryCorrelationAuditEvents(context.Background(), CorrelationAuditQuery{CorrelationID: "rr-123"})
	if err != nil {
		t.Fatalf("QueryCorrelationAuditEvents() error = %v", err)
	}
	if page.PaginationKnown {
		t.Error("pagination known = true, want false when has_more is absent from the pagination block")
	}
}

// UT-AF-2749-009d [BR-AUDIT-005]: a DS error maps to a wrapped error.
func TestOgenClient_QueryCorrelationAuditEvents_MapsUpstreamError(t *testing.T) {
	server := &correlationQueryServer{response: `{"title":"unavailable"}`, status: http.StatusServiceUnavailable}
	client := newTestOgenClient(t, server)

	if _, err := client.QueryCorrelationAuditEvents(context.Background(), CorrelationAuditQuery{CorrelationID: "rr-1"}); err == nil {
		t.Fatal("expected an error for a 503 upstream response")
	}
}
