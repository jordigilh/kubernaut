package ds

// ogen_correlation_audit_2899_test.go pins the #2899 read-side followup
// extraction: the apifrontend.followup.* typed payload columns survive the
// ds projection (AU-2/AU-3, CC7.2 projection parity, BR-AUDIT-005), while
// the allowlist never leaks onto non-followup events.

import (
	"context"
	"net/http"
	"testing"
)

const followupQueryResponse = `{
  "data": [
    {
      "event_id": "a1b2c3d4-0000-0000-0000-000000000001",
      "version": "1.0",
      "event_type": "apifrontend.followup.query_received",
      "event_timestamp": "2026-12-22T10:00:00Z",
      "event_category": "apifrontend",
      "event_action": "query_received",
      "event_outcome": "success",
      "actor_type": "user",
      "actor_id": "sre@corp",
      "correlation_id": "rr-2899",
      "event_data": {
        "event_type": "apifrontend.followup.query_received",
        "rr_id": "rr-2899",
        "question": "what happened?",
        "mcp_session_id": "sess-2899",
        "followup_exchange_id": "fuex-1111"
      }
    },
    {
      "event_id": "a1b2c3d4-0000-0000-0000-000000000002",
      "version": "1.0",
      "event_type": "apifrontend.followup.answer_delivered",
      "event_timestamp": "2026-12-22T10:00:05Z",
      "event_category": "apifrontend",
      "event_action": "answer_delivered",
      "event_outcome": "success",
      "actor_type": "service",
      "actor_id": "kubernaut-agent",
      "correlation_id": "rr-2899",
      "event_data": {
        "event_type": "apifrontend.followup.answer_delivered",
        "rr_id": "rr-2899",
        "question": "what happened?",
        "answer": "it completed",
        "context_as_of": "2026-12-19T10:14:02Z",
        "mcp_session_id": "sess-2899",
        "followup_exchange_id": "fuex-1111"
      }
    },
    {
      "event_id": "a1b2c3d4-0000-0000-0000-000000000003",
      "version": "1.0",
      "event_type": "apifrontend.followup.out_of_scope_refused",
      "event_timestamp": "2026-12-22T10:00:10Z",
      "event_category": "apifrontend",
      "event_action": "out_of_scope_refused",
      "event_outcome": "failure",
      "actor_type": "service",
      "actor_id": "kubernaut-agent",
      "correlation_id": "rr-2899",
      "event_data": {
        "event_type": "apifrontend.followup.out_of_scope_refused",
        "rr_id": "rr-2899",
        "reason": "rr_id_mismatch",
        "question": "who is admin?",
        "mcp_session_id": "sess-2899",
        "bound_principal": "sre@corp",
        "context_as_of": "2026-12-19T10:14:02Z",
        "requested_rr_id": "rr-foreign",
        "refusal_correlation": "rr-2899",
        "followup_exchange_id": ""
      }
    },
    {
      "event_id": "a1b2c3d4-0000-0000-0000-000000000004",
      "version": "1.0",
      "event_type": "apifrontend.followup.session_started",
      "event_timestamp": "2026-12-22T09:59:00Z",
      "event_category": "apifrontend",
      "event_action": "session_started",
      "event_outcome": "success",
      "actor_type": "service",
      "actor_id": "kubernaut-agent",
      "correlation_id": "rr-2899",
      "event_data": {
        "event_type": "apifrontend.followup.session_started",
        "rr_id": "rr-2899",
        "mcp_session_id": "sess-2899",
        "terminal_phase": "Completed"
      }
    },
    {
      "event_id": "a1b2c3d4-0000-0000-0000-000000000005",
      "version": "1.0",
      "event_type": "aiagent.session.started",
      "event_timestamp": "2026-12-22T09:00:00Z",
      "event_category": "aiagent",
      "event_action": "started",
      "event_outcome": "success",
      "actor_type": "service",
      "actor_id": "kubernaut-agent",
      "correlation_id": "rr-2899",
      "event_data": {
        "event_type": "aiagent.session.started",
        "event_id": "a1b2c3d4-0000-0000-0000-000000000005",
        "session_id": "sess-2899",
        "question": "decoy not a followup question"
      }
    }
  ],
  "pagination": {"limit": 50, "offset": 0, "total": 5, "has_more": false}
}`

// UT-AF-2899-003 [BR-AUDIT-005/BR-INTERACTIVE-012, AU-2/AU-3]: the followup
// allowlist extracts the typed payload columns for apifrontend.followup.*
// events and never leaks onto non-followup payloads.
func TestOgenClient_QueryCorrelationAuditEvents_ExtractsFollowupColumns(t *testing.T) {
	server := &correlationQueryServer{response: followupQueryResponse, status: http.StatusOK}
	client := newTestOgenClient(t, server)

	page, err := client.QueryCorrelationAuditEvents(context.Background(), CorrelationAuditQuery{
		CorrelationID: "rr-2899",
	})
	if err != nil {
		t.Fatalf("QueryCorrelationAuditEvents() error = %v", err)
	}
	if len(page.Events) != 5 {
		t.Fatalf("events = %d, want 5", len(page.Events))
	}

	byType := make(map[string]CorrelationAuditEvent, len(page.Events))
	for _, e := range page.Events {
		byType[e.EventType] = e
	}

	qr := byType["apifrontend.followup.query_received"]
	if qr.Followup.Question != "what happened?" {
		t.Errorf("query_received question = %q", qr.Followup.Question)
	}
	if qr.Followup.McpSessionID != "sess-2899" {
		t.Errorf("query_received mcp_session_id = %q", qr.Followup.McpSessionID)
	}
	if qr.Followup.FollowupExchangeID != "fuex-1111" {
		t.Errorf("query_received followup_exchange_id = %q", qr.Followup.FollowupExchangeID)
	}

	ad := byType["apifrontend.followup.answer_delivered"]
	if ad.Followup.Answer != "it completed" {
		t.Errorf("answer_delivered answer = %q", ad.Followup.Answer)
	}
	if ad.Followup.ContextAsOf != "2026-12-19T10:14:02Z" {
		t.Errorf("answer_delivered context_as_of = %q", ad.Followup.ContextAsOf)
	}
	if ad.Followup.FollowupExchangeID != "fuex-1111" {
		t.Errorf("answer_delivered followup_exchange_id = %q", ad.Followup.FollowupExchangeID)
	}

	ref := byType["apifrontend.followup.out_of_scope_refused"]
	if ref.Followup.BoundPrincipal != "sre@corp" {
		t.Errorf("refusal bound_principal = %q", ref.Followup.BoundPrincipal)
	}
	if ref.Followup.RequestedRRID != "rr-foreign" {
		t.Errorf("refusal requested_rr_id = %q", ref.Followup.RequestedRRID)
	}
	if ref.Followup.RefusalCorrelation != "rr-2899" {
		t.Errorf("refusal refusal_correlation = %q", ref.Followup.RefusalCorrelation)
	}
	if ref.Followup.ContextAsOf != "2026-12-19T10:14:02Z" {
		t.Errorf("refusal context_as_of = %q", ref.Followup.ContextAsOf)
	}
	if ref.Followup.FollowupExchangeID != "" {
		t.Errorf("pre-acceptance refusal followup_exchange_id = %q, want empty legacy shape", ref.Followup.FollowupExchangeID)
	}

	ss := byType["apifrontend.followup.session_started"]
	if ss.Followup.TerminalPhase != "Completed" {
		t.Errorf("session_started terminal_phase = %q", ss.Followup.TerminalPhase)
	}
	if ss.Followup.Question != "" || ss.Followup.FollowupExchangeID != "" {
		t.Errorf("session_started must not carry exchange columns: %+v", ss.Followup)
	}

	// Discriminator gate: a non-followup payload carrying colliding keys
	// must not leak into the followup allowlist.
	ai := byType["aiagent.session.started"]
	if ai.Followup.Question != "" || ai.Followup.McpSessionID != "" {
		t.Errorf("non-followup event leaked followup columns: %+v", ai.Followup)
	}
}
