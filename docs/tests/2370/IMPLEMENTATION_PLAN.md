# Issue #2370 — Browser-safe cancellation for abandoned interactive investigations

BR: BR-API-022 (new, docs/requirements/12_API_SERVER_SERVICES.md). Companion:
kubernaut-console#84 / PR #120 (merged, waiting on this upstream contract).

## Contract

`POST /api/v1/console/investigations/{rrID}/cancel` — an authenticated,
browser-lifecycle-safe, idempotent cancellation for an active interactive
investigation, keyed by `rr_id`:

- **Browser-safe delivery**: a plain `fetch(..., { method: "POST", keepalive: true })`
  from `pagehide`/`beforeunload` works — no request body is required (any body is
  ignored), no `Mcp-Session-Id` header is needed (AF owns the pooled KA MCP session
  keyed by `(rr_id, username)`), and authentication is the normal production auth
  boundary (same `AuthMiddleware` tier as every other Console route).
- **Active-driver authorization (AC-6)**: enforced KA-side by the existing
  `handleCancel` SEC-CRIT-01 check (`session_active` error surfaces as HTTP 403;
  the session is not changed).
- **Idempotency (AC-12)**:
  - KA `handleCancel` now returns a typed `not_found` MCPError (code
    `not_found`, "No active investigation found for this remediation") when no
    active driver session exists, instead of the plain `ErrNoActiveSession`
    that `ErrorBoundary` redacted to an opaque `internal_error` — this is the
    wire-visible "already terminal" signal. AF maps it to
    `200 {"status":"cancelled","idempotent":true}`.
  - A RemediationRequest already in a terminal `OverallPhase` short-circuits to
    the same idempotent 200 without calling KA.
- **Preserved semantics**: the KA-side release (`reason=explicit`),
  `AgentSession` terminal transition (`Cancelled` → AA `PhaseFailed`/
  `ReasonInteractiveCancelled`), and `aiagent.interactive.completed`
  (reason=cancel) audit event are unchanged — the route delegates to the same
  `kubernaut_investigate action=cancel` handler. AF additionally emits the
  existing `ka.result_received` (result_type=cancelled) audit event, mirroring
  the `kubernaut_cancel` tool path.
- **Fail-closed**: unknown RR → 404; malformed rr_id / any query parameter →
  400; unauthenticated → 401; non-POST → 405 (mux); downstream failure → 503.

## Wiring Manifest

| Component | Production Entry Point | Wiring Code Location | IT Test ID |
|---|---|---|---|
| `ConsoleInvestigationCancelHandler` | `buildRouterConfig` → `RouterConfig.ConsoleInvestigationCancelHandler` → `POST /api/v1/console/investigations/{rrID}/cancel` | `cmd/apifrontend/main.go` `buildConsoleInvestigationCancelHandler`; `pkg/apifrontend/handler/router.go` `registerConsoleInvestigationCancelRoute` | IT-AF-2370-W01 (cmd wiring), IT-AF-2370-R01..R06 (handler router-level, full auth middleware chain) |
| KA `handleCancel` typed `not_found` | `kubernaut_investigate` `action=cancel` MCP tool | `internal/kubernautagent/mcp/tools/registration.go` (existing dispatch) | UT-KA-2370-001/002 + existing cancel ITs (`test/integration/kubernautagent/mcp`) |

## TDD phases

1. **RED**: KA UT (typed not_found for no-active-driver cancel); AF handler UTs
   (authenticated success, wrong user 403, unknown RR 404, terminal RR
   idempotent, repeated cancellation idempotent, unauthenticated 401, malformed
   rr_id 400, query rejection 400, nil-client fail-closed 503, non-POST 405);
   OpenAPI conformance; cmd wiring test.
2. **GREEN**: KA error typing; AF handler + router + wiring + OpenAPI path.
3. **REFACTOR**: shared error-classification helper; doc updates
   (BR-API-022, AUDIT_EVENT_CATALOG emission site, console contract docs).

## Controls

- FedRAMP AC-12 (session termination), AC-6 (least privilege / active-driver
  authorization), AU-2/AU-3 (cancellation auditability), SI-10 (input
  validation: closed query set, rr_id validation).
- OWASP ASVS V3 (session lifecycle/termination).
