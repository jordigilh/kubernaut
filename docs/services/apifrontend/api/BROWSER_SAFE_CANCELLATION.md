# Browser-Safe Investigation Cancellation Contract (#2370, BR-API-022)

Status: Active. Companion: [kubernaut-console#84](https://github.com/jordigilh/kubernaut-console/issues/84)
(console PR #120 — explicit cancel — is merged; the automatic
browser-abandon cancel follows this contract).

## Purpose

The console needs to cancel an interactive investigation when the user
abandons the tab (close, navigate away) — fired from `pagehide` /
`beforeunload`. Browser unload delivery cannot reliably complete an MCP
request: the Streamable HTTP transport requires `Mcp-Session-Id` affinity
and an initialize handshake that a `fetch(..., { keepalive: true })` unload
call cannot perform. This endpoint is that browser-lifecycle-safe path.

## Endpoint

```
POST /api/v1/console/investigations/{rr_id}/cancel
```

- **No request body** required (any body is ignored; bounded by the shared
  body-limit middleware). No query parameters allowed (400 otherwise).
- Bounded per operation, not end to end: the RemediationRequest read and
  the KA invocation each carry their own 60s (pooled tool-call) budget,
  and the post-cancel IS finalization runs detached from the client
  connection with the same 60s budget. A pathological request can
  therefore span up to ~120s across the two sequential operations — the
  browser's `keepalive` teardown window should be sized accordingly.
- **No MCP session header.** AF owns the pooled KA MCP session keyed by
  `(rr_id, username)`; the console only needs its normal authenticated
  same-origin session.
- **Authentication**: the normal production auth boundary — the same
  authenticated middleware tier as every other `/api/v1/console` route
  (oauth2-proxy → nginx → API Frontend).
- **Authorization**: the same gates the MCP bridge enforces for the
  `kubernaut_cancel` tool — the coarse-grained console-access SAR plus the
  per-tool SAR — applied before any RR read, with denials audited
  (`auth.access_denied`) and returned as 403.

### Console usage

```js
// pagehide / beforeunload
// NOTE: navigator.sendBeacon is NOT used here — it cannot set the
// Authorization header / credentials semantics of the authenticated
// console origin.
fetch(`/api/v1/console/investigations/${rrId}/cancel`, {
  method: "POST",
  keepalive: true,       // survives tab teardown
  credentials: "include" // or the same auth headers as other console calls
});
```

`keepalive` bodies are capped at 64 KiB by browsers — this contract needs
no body at all, so it is always compatible.

## Responses

| Status | Body | Meaning |
|--------|------|---------|
| `200` | `{"status":"cancelled","idempotent":bool,"session_id":"...","request_id":"..."}` | Cancelled, or already cancelled/terminal (idempotent=true). Repeats always safe. |
| `400` | RFC 7807 problem | Malformed `rr_id` or any query parameter. |
| `401` | problem | Unauthenticated. |
| `403` | problem | Caller is not the active driver (`session_active`), caller's role lacks the cancel capability (AF-side SAR denial), or KA-side RBAC denial (`forbidden`). The session is unchanged; the other driver's identity is never echoed. |
| `404` | problem | Unknown remediation request. |
| `405` | — | Non-POST (method mux). |
| `503` | problem | Downstream failure (fail closed). |

## Semantics preserved

The route delegates to KA's existing `kubernaut_investigate
action=cancel` handler, so all existing semantics are unchanged:

- KA-side session release (reason `explicit`) and lease cleanup.
- `AgentSession` terminal transition (Cancelled → AA
  `PhaseFailed`/`ReasonInteractiveCancelled`).
- `aiagent.interactive.completed` (reason=cancel) audit event, plus the
  AF-side `ka.result_received` (result_type=cancelled) audit event
  emitted by the route itself (delivery: `console_browser_safe`).

## Security controls

- **FedRAMP AC-12** (session termination): immediate, reliable
  cancellation on abandonment instead of waiting for the inactivity
  timeout.
- **FedRAMP AC-6** (least privilege): the route enforces the same
  console-access + per-tool SAR gates as the MCP bridge's
  `kubernaut_cancel` dispatch, and only the active interactive driver may
  cancel — enforced KA-side (SEC-CRIT-01); non-drivers receive 403
  with no state change.
- **FedRAMP AU-2/AU-3**: cancellation is auditable end to end.
- **OWASP ASVS V3**: session lifecycle and termination.
- **SI-10**: closed query set, `rr_id` validation.

## Idempotency

- KA returns a typed `not_found` tool error when no active driver session
  exists (the pre-#2370 plain error was redacted to an opaque
  `internal_error` on the MCP wire); the route classifies it — via the
  typed tool-error code, never raw text — as the idempotent "already
  cancelled" 200. `rr_not_found` is classified separately as 404. Transport
  failures can never classify as idempotent success (fail-closed 503).
- A terminal RemediationRequest is **not** short-circuited: its interactive
  driver may still be active and is cancelled like any other; with no
  driver the request still lands on the idempotent 200 above.
- A successful cancel force-finalizes the RR's InvestigationSession(s) to
  `Cancelled`, winning races against a reconciler-written `Completed`
  (original terminal timestamps preserved; the phase change is audited).
  Denials and idempotent outcomes leave sessions unchanged. This
  finalization is best-effort: a K8s write failure is logged and the 200
  still returned, and a retry does not repeat the write (the no-driver
  idempotent branch skips finalization) — the IS TTL reconciler remains
  the backstop for a session left in a stale phase.
- Audit coverage: every outcome **after the RR resolves** emits
  `ka.result_received` with the RR as the correlation ID (failures record
  a failure outcome), and authorization denials emit
  `auth.access_denied`. The unknown-RR 404, missing-dependency 503, and
  pre-auth 401 paths emit no `ka.result_received` (the 404 leaves no
  cancellation to attribute).
