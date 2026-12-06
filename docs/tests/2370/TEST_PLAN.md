# Test Plan — #2370: Browser-Safe Cancellation for Abandoned Interactive Investigations

BR: BR-API-022 (docs/requirements/12_API_SERVER_SERVICES.md §3.1.5),
BR-INTERACTIVE-005. Companion implementation plan:
[IMPLEMENTATION_PLAN.md](IMPLEMENTATION_PLAN.md). Console contract:
[docs/services/apifrontend/api/BROWSER_SAFE_CANCELLATION.md](../../services/apifrontend/api/BROWSER_SAFE_CANCELLATION.md).

## 1. Introduction

The console can cancel an interactive investigation explicitly via MCP
`kubernaut_investigate(action=cancel)`, but browser close/navigation
(`pagehide`/`beforeunload`) cannot reliably complete an MCP request: the
Streamable HTTP transport requires `Mcp-Session-Id` affinity and an
initialize handshake that a `fetch(..., { keepalive: true })` unload call
cannot perform. This plan covers the upstream browser-safe contract.

## 2. Business requirements and controls

- BR-API-022, BR-INTERACTIVE-005 (session lifecycle / termination).
- FedRAMP AC-12 (session termination), AC-6 (least privilege /
  active-driver authorization), AU-2/AU-3 (cancellation auditability),
  SI-10 (input validation).
- OWASP ASVS V3 (session lifecycle and termination).
- SOC2 CC7.2 (cancellation reconstructable from the audit trail).

## 3. Test scenarios

| ID | Tier | File | Scenario | Expected business outcome |
|----|------|------|----------|---------------------------|
| UT-KA-2370-001 | UT | `internal/kubernautagent/mcp/tools/cancel_lifecycle_test.go` | Cancel with no active driver | Typed `not_found` MCPError (wire-visible to AF, not redacted to internal_error) |
| UT-KA-2370-002 | UT | same | ErrorBoundary pass-through | The typed no-driver error survives the boundary unredacted |
| UT-KA-2370-003 | UT | `internal/kubernautagent/mcp/tools/browser_cancel_2370_test.go` | Repeated cancel after success | Exactly one release; second call returns typed `not_found` (AF maps to idempotent 200) |
| UT-KA-2370-004 | UT | same | Wrong user cancels active session | `session_active`, zero releases, no state change (SEC-CRIT-01, AC-6) |
| UT-AF-2370-001 | UT | `pkg/apifrontend/handler/console_investigationcancel_test.go` | Authenticated success | 200 cancelled, KA invoked with rr_id + action=cancel, `ka.result_received` audit emitted |
| UT-AF-2370-002 | UT | same | Wrong user (KA `session_active`) | 403, other driver's identity not echoed, failure audited |
| UT-AF-2370-003 | UT | same | Unknown RR | 404 without invoking KA |
| UT-AF-2370-004 | UT | same | Terminal RR (driver active / no driver) | Active driver cancelled (KA invoked, IS finalized); no driver → idempotent 200 |
| UT-AF-2370-005 | UT | same | Repeated cancellation (KA typed `not_found`) | 200 idempotent; KA `rr_not_found` still 404 |
| UT-AF-2370-006 | UT | same | Unauthenticated | 401 |
| UT-AF-2370-007 | UT | same | Malformed rr_id / any query parameter | 400 (SI-10) |
| UT-AF-2370-008 | UT | same | Unclassified KA error / nil seams | 503 fail-closed, audited |
| UT-AF-2370-009 | UT | same | Tool-SAR / console-access / nil-authorizer denial | 403 before the RR read (no existence oracle), `auth.access_denied` audited |
| UT-AF-2370-010 | UT | same | KA `forbidden` RBAC denial | 403, not the generic 503 |
| UT-AF-2370-011 | UT | `pkg/apifrontend/ka/pooled_mcp_client_test.go` | Terminal action errors (unload retry, typed `not_found`) | Pooled entry still released — no leak/DoS on retry storms |
| UT-AF-2370-012 | UT | same | Failed complete retains its pooled session | Mid-investigation retry keeps the session |
| UT-AF-2370-013 | UT | `pkg/apifrontend/handler/console_investigationcancel_test.go` | Transport error (no tool code) | 503 fail-closed, never idempotent 200 |
| UT-AF-2370-014 | UT | same | IS finalization on success/denial/idempotent | Force-finalized Cancelled on success only; fallback to plain finalizer |
| UT-AF-2370-015 | UT | `pkg/apifrontend/audit/store_adapter_2370_test.go` | ka.result_received failure outcome | Converted AuditEventRequest records failure + RR correlation |
| UT-AF-2370-016 | UT | `pkg/apifrontend/ka/pool_owner_2370_test.go` | ReleaseIfOwner with replacement session | No-op for non-owner; releases owner |
| UT-AF-2370-017 | UT | same | ToolError wire parsing | Codes parse; transport texts do not; wrapped unwrapping |
| UT-AF-2370-018..020 | UT | `pkg/apifrontend/session/force_finalize_2370_test.go` | ForceFinalizeSessionsByRR | Completed→Cancelled override, CompletedAt preserved, audited; siblings; no-op |
| UT-KA-2370-005 | UT | `internal/kubernautagent/mcp/expiry_cleanup_2370_test.go` | Expiry cleanup failure vs clean expiry | Double-wrapped sentinel; clean expiry keeps plain sentinel |
| UT-KA-2370-006 | UT | `internal/kubernautagent/mcp/tools/browser_cancel_2370_test.go` | Cancel on expired session | Clean expiry → not_found; failed cleanup → propagated error |
| IT-AF-2370-R01..R03 | IT | same | Router registration | POST route on the authenticated middleware tier; auth enforced; non-POST 405 |
| IT-AF-2370-W01 | IT | `cmd/apifrontend/console_cancel_wiring_2370_test.go` | Production wiring through `buildRouterConfig` | 200 through the production router with wired seams (CHECKPOINT W) |
| IT-AF-2370-W02 | IT | same | Nil seams | Route constructed, fails closed 503 |

Existing KA cancel semantics (release reason `explicit`, audit
`interactive.completed(reason=cancel)`, AgentSession/IS terminal
transition) remain covered by the pre-existing suites:
UT-KA-703-K07/K12, `test/integration/kubernautagent/mcp` interactive
suites, and `test/e2e/fullpipeline/10_interactive_investigation_test.go`.

## 4. Wiring manifest

See [IMPLEMENTATION_PLAN.md](IMPLEMENTATION_PLAN.md) §Wiring Manifest.

## 5. Out of scope

- Console-side `pagehide` wiring (kubernaut-console, follows this contract).
- Explicit cancel button (already shipped, console PR #120).
