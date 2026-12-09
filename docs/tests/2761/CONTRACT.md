# FROZEN CONTRACT v1.0 — `kubernaut_list_approval_request_evidence` (#2761)

Approved by the kubernaut-console parity session 2026-12-07 (adversarial review
conditions F1–F10 folded in; page size confirmed 1–50 default 25). This file is the
review baseline for IMPLEMENTATION_PLAN.md and TEST_PLAN.md. Any wire change during
implementation must be relayed to the console parity session before code freeze.

## 1. Shape

New read-only MCP tool. Sibling of `kubernaut_list_approval_requests` /
`kubernaut_get_approval_request`. No wire change to any existing tool (#2783 watch-out:
purely additive).

## 2. Args

```json
{ "rar_id": "...", "name": "...", "limit": 25, "cursor": "0" }
```

- `rar_id` (preferred) or `name`; both plain resource names. **`rar_id` wins and a
  disagreeing `name` is silently ignored — dead, not inferred** (`ParseRARID`,
  tools/helpers.go). Namespace injected from controller NS (ADR-057/#1959), never
  client-supplied. SI-10: `validate.Namespace` + `validate.ResourceName`.
- `limit`: 1–50, default 25 (16 KB tool-output cap governs; §5).
- `cursor`: opaque forward cursor, `^[0-9]+$` validated digit-by-digit (#2749 SI-10
  finding 6). The validator is shared with the Console route (single SI-10 validator,
  no divergent copies).

## 3. Server-side resolution (fail-closed)

RAR fetched by name in controller NS → correlation ID = `Spec.RemediationRequestRef.Name`
— **never client-supplied**. Then the shared #2749 core (validation, bounded
`MaxCaseScanPages` case-uniqueness scan, `PaginationKnown` honesty, projection).

**Live-stream cursor semantics (for clients):** pagination is best-effort
point-in-time, not a snapshot. Ordering is newest-first and the cursor pages
**toward older events**: continuation retrieves the events that existed when
pagination began, minus any already served — it does **not** discover events
arriving after pagination started; to see newer events, restart from offset 0
and **dedupe by `event.id`** against what is already loaded. Keep `limit`
constant across pages (changing it skips/duplicates). `paging.total` is
point-in-time per page. An RAR deleted/recreated
with a different `RemediationRequestRef` mid-pagination changes the correlation: later
pages return `not_found` or a different event set — never a blend. A page that serves
zero events while `has_more=true` yields `next_cursor` equal to the current offset
(no progress): treat it as a terminal read failure and retry from offset 0, not as an
empty page.

## 4. Response

```json
{
  "rar_name": "...", "correlation_id": "...", "case_id": "...",
  "state": "success | partial | empty | unavailable | not_found",
  "completeness": "complete | partial",
  "truncated": false,
  "paging": { "total": 0, "limit": 25, "offset": 0, "has_more": false, "next_cursor": "25" },
  "events": [ { "id", "version", "time", "phase", "category", "type", "action", "outcome",
                "actor": { "kind": "human | service", "name" },
                "acting_user", "initiator", "reviewer", "reason", "policy_ref",
                "resource", "severity", "cluster_id", "namespace",
                "legal_hold", "retention_days" } ]
}
```

**Deltas from `auditlifecycle.Page`** (intentional): drops `apiVersion`/`kind` (not a
K8s-typed envelope) and page-level `Retention` (per-event `retention_days`/`legal_hold`
remain); adds `rar_name` (the reviewer's addressing key). Everything else is the #2749
projection verbatim.

**`truncated` vs `has_more` — distinct signals:** `paging.has_more` = more events exist
server-side past this page. `truncated` = the served page was **byte-trimmed** to fit
the 16 KB tool-output cap. Either → `state: "partial"`, `completeness: "partial"`.
Events are newest-first, so byte-trim drops from the tail (oldest).

**Cursor rule (uniform, F1+F7b):** `next_cursor = offset + len(events_served)`, present
whenever `has_more || truncated`. Applied by the tool to **every** page — including
untrimmed short pages (DS may serve fewer than `limit` with `HasMore=true`), so a short
page never skips events. `next_cursor` is the only forward mechanism; clients must never
compute offsets themselves.

**Byte-trim floor:** the trim loop keeps at least one event (`len(events) > 1` guard,
`trimResultToFit` precedent) so a single oversized event yields a `truncated` page with
that event, never an empty page.

**`actor.kind` is intentionally lossy:** `human` iff source `actor_type == "user"`;
every other value collapses to `service`, raw value dropped. Intermediary attribution
lives in `acting_user`/`initiator`/`reviewer` (delegation), as recorded — never asserted
client-side.

**Error channels (for the console mapper):** two channels, by design.
1. Guard-level denial (RBAC SAR fail, rate limit) → MCP tool **error** result
   (`IsError: true`, `denyRBAC` path) — never a response state; `forbidden` is
   therefore absent from the state enum.
2. Handler outcomes → the typed envelope above (including `not_found`/`unavailable`).
   Invalid args (missing name, bad cursor, out-of-range limit) → Go error
   (`ErrInvalidInput`), consistent with sibling tools' client-error channel.
The console distinguishes channel 1 from channel 2 by the MCP error flag, not by
inspecting the envelope.

## 5. Per-branch state table

| # | Branch | state |
|---|---|---|
| 1 | RAR not found in controller NS | `not_found` |
| 2 | RAR found, `RemediationRequestRef.Name` empty | `not_found` |
| 3 | Zero matching events / correlation unresolvable | `not_found` |
| 4 | `PaginationKnown=false`, no events | `not_found` |
| 5 | Correlation spans multiple remediation cases | `not_found` |
| 6 | Initial served-page DS query error | `unavailable` |
| 7 | Case-scan DS error or `MaxCaseScanPages` exhaustion | `unavailable` |
| 8 | `PaginationKnown=false`, events present | `unavailable` |
| 9 | DS client not configured (nil) | `unavailable` |
| 10 | `has_more` (more pages) | `partial` |
| 11 | Page byte-trimmed (16 KB cap) | `partial` + `truncated: true` |
| 12 | Offset past end of a resolvable correlation | `empty` |
| 13 | Otherwise | `success` |

13 rows. `empty` is produced **only** by offset-past-end of a resolvable correlation
(mirrors `pageState`), never "nothing there" (that is `not_found`).

## 6. Redaction envelope

- **Excluded entirely:** `event_data`, actor IP, error messages, chain hashes
  (AU-9/ASVS 7.x).
- **Sanitized, 512 runes, `…[truncated]` marker, rune-boundary cut:** `reason`,
  `policy_ref`.
- **Typed passthrough, untruncated per-event:** `id, version, time, phase, category,
  type, action, outcome, actor.kind, actor.name, acting_user, initiator, reviewer,
  resource, severity, cluster_id, namespace, legal_hold, retention_days`. These
  unbounded passthrough fields are why the §5 byte-trim loop is mandatory regardless
  of `limit`.

## 7. Grant & authorization

Per-tool SAR on `kubernaut_list_approval_request_evidence`, granted to the
`remediation-approver` persona only (narrow reviewer grant, AC-6). **The extracted
shared #2749 core carries no capability check** — `AuditReadCapability` /
`kubernaut_get_audit_trail` stays on the Console route; the tool is authorized by the
MCP RBAC guard before the handler runs. No investigative rights, no chat/session, no
LLM call in the handler.

## 8. Audit trail

- MCP path: `tool_executed` via `emitAudit` (mcp_bridge.go); A2A path:
  `newAuditToolCallback` (agent/root.go).
- The tool's args **implement `tools.AuditableInput`** (`AuditFields`). Clarification
  (v1.0.1, implementation review): the bridge lifts `AuditFields` from the raw args
  pre-resolution, so the fingerprint covers the **requested RAR identity**
  (`sha256("rar-evidence:" + rar_name)`) alongside `resource_name`; the resolved
  correlation is never present in the args and therefore never echoed. The read trail
  records whose evidence was requested; the business correlation stream is untouched
  either way.
- Clarification (v1.0.2, #2808): the `tool_executed` read trail additionally carries
  `resolved_correlation_fingerprint` — a sha256 fingerprint (the #2749 non-echo
  `audit-lifecycle:` domain) of the **server-resolved correlation** the read targeted,
  lifted post-resolution from the tool result on both the MCP and A2A seams (AU-12/CC7.2:
  a retargeted RAR's reads stay attributable to the correlation whose evidence stream
  was read). This is audit-internal enrichment: the raw correlation is never stored, the
  args and response wire shapes above are unchanged, and read events still never join
  the business correlation stream.
- No read event ever joins the business correlation's stream (#2749 CodeRabbit finding).

## 9. Registration surface checklist

1. `agent/root.go` `coreToolConstructors` (needs `cfg.TypedClient` + `cfg.DSClient`)
2. `handler/mcp_bridge.go` `registerTool`
3. `handler/mcptools.go` catalog
4. `agent/prompt.txt` tool list + `prompt_test.go` pin
5. Count pins (see IMPLEMENTATION_PLAN.md for the full 17-site enumeration with
   expected values; note the MCP bridge total is 22, not 23)
6. `manifest_validation_test.go` `registeredTools`
7. `LoadPersonaTools` (`test/infrastructure/apifrontend_e2e.go`) — `remediation-approver`
   (drives E2E tool grants via `PersonaToolClusterRolesYAML`)
8. `test/fixtures/demo/rbac/example-tool-roles.yaml`
9. `test/infrastructure/rbacdocs/roles_matrix.go` `FocusAreaCatalog` +
   `make docs-roles-matrix` regeneration of `docs/user/ROLES_AND_CAPABILITIES.md`
   (UT-INFRA-RBAC-003 parity gate)

## 10. Invariants

Read-only; no mutation surface. `review_token` (#2760/DD-AF-018) remains the **only**
reviewed-content binding — this tool neither emits nor consumes it; evidence absence
never gates Approve/Reject.
