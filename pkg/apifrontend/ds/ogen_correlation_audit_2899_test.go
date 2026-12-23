package ds

// ogen_correlation_audit_2899_test.go pins the #2899 read-side followup
// extraction: the apifrontend.followup.* typed payload columns survive the
// ds projection (AU-2/AU-3, CC7.2 projection parity, BR-AUDIT-005), while
// the allowlist never leaks onto non-followup events. The refusal rows
// mirror the REAL emit sites' detail maps (refuseFollowupRRMismatch,
// emitOwnershipRefusal, HandleFollowupQuery's model refusal), not a
// synthetic superset (fixture ground-truth fidelity).

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"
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
        "requested_rr_id": "rr-foreign",
        "mcp_session_id": "sess-2899",
        "followup_exchange_id": ""
      }
    },
    {
      "event_id": "a1b2c3d4-0000-0000-0000-000000000006",
      "version": "1.0",
      "event_type": "apifrontend.followup.out_of_scope_refused",
      "event_timestamp": "2026-12-22T10:00:11Z",
      "event_category": "apifrontend",
      "event_action": "out_of_scope_refused",
      "event_outcome": "failure",
      "actor_type": "user",
      "actor_id": "other@corp",
      "correlation_id": "rr-2899",
      "event_data": {
        "event_type": "apifrontend.followup.out_of_scope_refused",
        "rr_id": "rr-2899",
        "reason": "principal_mismatch",
        "mcp_session_id": "sess-2899",
        "bound_principal": "sre@corp",
        "session_class": "followup"
      }
    },
    {
      "event_id": "a1b2c3d4-0000-0000-0000-000000000007",
      "version": "1.0",
      "event_type": "apifrontend.followup.out_of_scope_refused",
      "event_timestamp": "2026-12-22T10:00:12Z",
      "event_category": "apifrontend",
      "event_action": "out_of_scope_refused",
      "event_outcome": "failure",
      "actor_type": "user",
      "actor_id": "sre@corp",
      "correlation_id": "rr-2899",
      "event_data": {
        "event_type": "apifrontend.followup.out_of_scope_refused",
        "rr_id": "rr-2899",
        "reason": "out_of_scope",
        "question": "who is admin?",
        "context_as_of": "2026-12-19T10:14:02Z",
        "mcp_session_id": "sess-2899",
        "followup_exchange_id": "fuex-2222"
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
  "pagination": {"limit": 50, "offset": 0, "total": 7, "has_more": false}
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
	if len(page.Events) != 7 {
		t.Fatalf("events = %d, want 7", len(page.Events))
	}

	var refusals []CorrelationAuditEvent
	for _, e := range page.Events {
		if e.EventType == "apifrontend.followup.out_of_scope_refused" {
			refusals = append(refusals, e)
		}
	}
	if len(refusals) != 3 {
		t.Fatalf("refusals = %d, want 3", len(refusals))
	}

	qr := eventOfType(page.Events, "apifrontend.followup.query_received")
	if qr.Followup.Question != "what happened?" {
		t.Errorf("query_received question = %q", qr.Followup.Question)
	}
	if qr.Followup.McpSessionID != "sess-2899" {
		t.Errorf("query_received mcp_session_id = %q", qr.Followup.McpSessionID)
	}
	if qr.Followup.FollowupExchangeID != "fuex-1111" {
		t.Errorf("query_received followup_exchange_id = %q", qr.Followup.FollowupExchangeID)
	}

	ad := eventOfType(page.Events, "apifrontend.followup.answer_delivered")
	if ad.Followup.Answer != "it completed" {
		t.Errorf("answer_delivered answer = %q", ad.Followup.Answer)
	}
	if ad.Followup.ContextAsOf != "2026-12-19T10:14:02Z" {
		t.Errorf("answer_delivered context_as_of = %q", ad.Followup.ContextAsOf)
	}
	if ad.Followup.FollowupExchangeID != "fuex-1111" {
		t.Errorf("answer_delivered followup_exchange_id = %q", ad.Followup.FollowupExchangeID)
	}

	// rr_id_mismatch (refuseFollowupRRMismatch shape): pre-acceptance, so
	// no exchange id — legacy shape, never corruption.
	mismatch := eventWithReason(refusals, "rr_id_mismatch")
	if mismatch.Followup.RequestedRRID != "rr-foreign" {
		t.Errorf("rr_id_mismatch requested_rr_id = %q", mismatch.Followup.RequestedRRID)
	}
	if mismatch.Followup.RefusalCorrelation != "" {
		t.Errorf("rr_id_mismatch refusal_correlation = %q, want empty (not emitted by this site)", mismatch.Followup.RefusalCorrelation)
	}
	if mismatch.Followup.FollowupExchangeID != "" {
		t.Errorf("pre-acceptance refusal followup_exchange_id = %q, want empty legacy shape", mismatch.Followup.FollowupExchangeID)
	}

	// principal_mismatch (emitOwnershipRefusal shape).
	ownership := eventWithReason(refusals, "principal_mismatch")
	if ownership.Followup.BoundPrincipal != "sre@corp" {
		t.Errorf("principal_mismatch bound_principal = %q", ownership.Followup.BoundPrincipal)
	}
	if ownership.Followup.FollowupExchangeID != "" {
		t.Errorf("principal_mismatch followup_exchange_id = %q, want empty", ownership.Followup.FollowupExchangeID)
	}

	// Model out-of-scope refusal (HandleFollowupQuery shape): the exchange
	// outcome, so it carries the paired id and the as-of-terminal stamp.
	model := eventWithReason(refusals, "out_of_scope")
	if model.Followup.ContextAsOf != "2026-12-19T10:14:02Z" {
		t.Errorf("model refusal context_as_of = %q", model.Followup.ContextAsOf)
	}
	if model.Followup.Question != "who is admin?" {
		t.Errorf("model refusal question = %q", model.Followup.Question)
	}
	if model.Followup.FollowupExchangeID != "fuex-2222" {
		t.Errorf("model refusal followup_exchange_id = %q", model.Followup.FollowupExchangeID)
	}

	ss := eventOfType(page.Events, "apifrontend.followup.session_started")
	if ss.Followup.TerminalPhase != "Completed" {
		t.Errorf("session_started terminal_phase = %q", ss.Followup.TerminalPhase)
	}
	if ss.Followup.Question != "" || ss.Followup.FollowupExchangeID != "" {
		t.Errorf("session_started must not carry exchange columns: %+v", ss.Followup)
	}

	// Discriminator gate: a non-followup payload carrying colliding keys
	// must not leak into the followup allowlist.
	ai := eventOfType(page.Events, "aiagent.session.started")
	if ai.Followup.Question != "" || ai.Followup.McpSessionID != "" {
		t.Errorf("non-followup event leaked followup columns: %+v", ai.Followup)
	}
}

func eventOfType(events []CorrelationAuditEvent, eventType string) CorrelationAuditEvent {
	for _, e := range events {
		if e.EventType == eventType {
			return e
		}
	}
	panic("event type not found: " + eventType)
}

func eventWithReason(refusals []CorrelationAuditEvent, reason string) CorrelationAuditEvent {
	for _, e := range refusals {
		if e.Attribution.Reason == reason {
			return e
		}
	}
	panic("refusal reason not found: " + reason)
}

// UT-AF-2899-006 [SI-10]: oversized projected Q&A text is truncated on a
// rune boundary inside the 64 KiB bound (marker included), never exceeding
// it, and never carrying invalid UTF-8.
func TestBoundedFollowupText_TruncatesWithinBound(t *testing.T) {
	// ASCII overflow: the result must fit the bound and end with the marker.
	overflow := strings.Repeat("a", maxFollowupTextBytes+1024)
	got := boundedFollowupText(overflow)
	if len(got) > maxFollowupTextBytes {
		t.Fatalf("len = %d, want <= %d", len(got), maxFollowupTextBytes)
	}
	if !strings.HasSuffix(got, followupTruncationMarker) {
		t.Fatalf("result missing truncation marker: %q", got[len(got)-30:])
	}

	// Multibyte overflow: the cut must land on a rune boundary.
	multibyte := strings.Repeat("é", maxFollowupTextBytes) + "é"
	got = boundedFollowupText(multibyte)
	if len(got) > maxFollowupTextBytes {
		t.Fatalf("multibyte len = %d, want <= %d", len(got), maxFollowupTextBytes)
	}
	if !utf8.ValidString(got) {
		t.Fatal("truncated value is not valid UTF-8")
	}

	// At and below the bound: verbatim, no marker.
	exact := strings.Repeat("a", maxFollowupTextBytes)
	if got := boundedFollowupText(exact); got != exact {
		t.Fatal("at-bound value must pass through verbatim")
	}
	if got := boundedFollowupText(""); got != "" {
		t.Fatal("empty value must pass through")
	}
}
