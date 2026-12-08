# Implementation Plan — #2761 Typed, paged, redacted RAR-scoped review evidence

- **Issue**: [kubernaut#2761](https://github.com/jordigilh/kubernaut/issues/2761) (deferral carved out of #2565 / PR #2589)
- **Contract**: FROZEN v1.0 — [CONTRACT.md](CONTRACT.md) (approved by kubernaut-console parity session 2026-12-07, incl. conditions F1–F10). CONTRACT.md is the review baseline for plan and code.
- **Branch**: `issue/2761-rar-evidence` from origin/main @ 98c7e301c (worktree `../kubernaut-2761`)
- **Business requirements**: BR-AUDIT-005 (correlation reconstruction), BR-AUDIT-006 (remediation approval audit trail), #2564/#2565 approval-safety lineage (docs/testing/TEST_PLAN_2564_2565_RAR_APPROVAL_SAFETY.md)
- **Compliance load**: FedRAMP AU-3 (attribution), AU-9 (fail-closed/redaction), AU-11 (retention signals), AC-6 (narrow grant), SI-10 (input validation); SOC2 CC7.2 (read trail); OWASP ASVS 7.x (log/response redaction)
- **Design decision**: DD-AF-020 (lineage DD-AF-019, DD-AF-018) — lands with this plan, before code (CHECKPOINT DD); alternatives (extend detail read vs separate tool; Console route reuse vs tool surface) are documented in the contract-convergence record and the DD entry

## Goal

New read-only MCP tool `kubernaut_list_approval_request_evidence` implementing
[CONTRACT.md](CONTRACT.md) v1.0: RAR-scoped, server-derived correlation, typed redacted
projection reusing the #2749 core, bounded paging (limit 1–50 default 25), 16 KB
byte-trim with compensated cursor and ≥1-event floor, the 13-row per-branch state
table, `remediation-approver`-only grant.

## Wiring Manifest (CHECKPOINT W)

| Component | Production entry point | Wiring code location | IT test ID |
|---|---|---|---|
| `tools.NewListApprovalRequestEvidenceTool` (handler + args/result) | `agent/root.go` `coreToolConstructors` | root.go (~line 148, after get_approval_request) | IT-AF-2761-001/003 |
| same tool, MCP surface | `handler/mcp_bridge.go` `registerTool` | mcp_bridge.go (~line 207 area) | IT-AF-2761-001 |
| shared #2749 core `auditlifecycle.ReadPage` (extraction) | called by `auditlifecycle.Service.Read` AND the new tool handler | pkg/apifrontend/auditlifecycle/service.go | existing auditlifecycle suites (behavior pin) + UT-AF-2761-005..008 |
| `remediation-approver` persona grant | `test/infrastructure/apifrontend_e2e.go` `LoadPersonaTools` (drives E2E grants via `PersonaToolClusterRolesYAML`) + demo fixture | LoadPersonaTools (:1016) + test/fixtures/demo/rbac/example-tool-roles.yaml (:248) | manifest_validation_test TC-A-RBAC-01a/b, rbac_parity_test |
| rbacdocs parity | `test/infrastructure/rbacdocs/roles_matrix.go` `FocusAreaCatalog` (:50) + regenerated `docs/user/ROLES_AND_CAPABILITIES.md` | roles_matrix.go + `make docs-roles-matrix` | UT-INFRA-RBAC-003 (roles_matrix_test.go:63–107) |
| tool catalog / prompt surfaces | mcptools.go, prompt.txt | handler/mcptools.go catalog; agent/prompt.txt list | IT-AF-2761-002 |

## TDD phases

### RED — UT (Ginkgo/Gomega, `pkg/apifrontend/tools/rar_evidence_test.go`)

| ID | Scenario (business behavior) |
|---|---|
| UT-AF-2761-001 | SI-10 arg validation: missing name/rar_id rejected; cursor `+5`/non-digit rejected; limit 0→default 25, >50 rejected; invalid ResourceName rejected |
| UT-AF-2761-002 | `rar_id` wins; disagreeing `name` ignored (dead, not inferred) |
| UT-AF-2761-003 | state row 1: RAR not found → `not_found` (never another record's events) |
| UT-AF-2761-004 | state row 2: RAR found, `RemediationRequestRef.Name` empty → `not_found` |
| UT-AF-2761-005 | state rows 3–4: zero events → `not_found`; `PaginationKnown=false` without events → `not_found`, with events → `unavailable` (row 8) |
| UT-AF-2761-006 | state row 5: correlation spans multiple cases → `not_found` (whole-correlation scan, fixed page size, independent of client page) |
| UT-AF-2761-007 | state row 6: **initial served-page DS query error** → `unavailable` |
| UT-AF-2761-008 | state row 7: case-scan DS error / `MaxCaseScanPages` exhaustion → `unavailable` |
| UT-AF-2761-009 | state row 9: DS client nil → `unavailable` |
| UT-AF-2761-010 | state rows 10–11: `has_more` → `partial`; byte-trim: >16 KB page → `truncated=true`, tail (oldest) dropped, **≥1-event floor** (single oversized event still served), cursor `offset + len(served)`; paging through a trimmed set yields every event exactly once (no skip, no loss) |
| UT-AF-2761-011 | short-page cursor: DS serves fewer than `limit` with `HasMore=true` → `next_cursor = offset + len(served)` (uniform rule, no skip) |
| UT-AF-2761-012 | state row 12: offset past end of resolvable correlation → `empty` (and only from this branch) |
| UT-AF-2761-013 | state row 13: success page: full 20-field projection, `rar_name`, no `apiVersion`/`kind`/page-level `Retention` |
| UT-AF-2761-014 | redaction envelope: no `event_data`/actor IP/error message/chain hash in serialized result; `reason`/`policy_ref` 512-rune cut with `…[truncated]` on a rune boundary |
| UT-AF-2761-015 | actor lossy mapping (`user`→human, else service, raw dropped); `acting_user`/`initiator`/`reviewer` passthrough as recorded |
| UT-AF-2761-016 | `AuditableInput.AuditFields`: resolved RAR name + sha256 correlation fingerprint; raw correlation never echoed |
| UT-AF-2761-017 | correlation is server-derived only (type carries no correlation arg) |
| UT-AF-2761-018 | extraction pin: `auditlifecycle.ReadPage` behavior equals pre-extraction `Service.Read` post-auth behavior, **including the error-path read-audit `total_events`** (UT-AF-2749-021 pin: served page's `Total` survives a mid-scan failure) |

State-table coverage: 13/13 rows proven (rows 1–13 above).

### RED — IT

| ID | Scenario |
|---|---|
| IT-AF-2761-001 | MCP bridge registers the tool; RBAC guard allows `remediation-approver`, denies viewer/l3-audit (AC-6 fail-closed) |
| IT-AF-2761-002 | registration surfaces complete — the full 17-site count-pin enumeration below, plus mcptools catalog, prompt.txt + prompt_test pin, manifest registeredTools, LoadPersonaTools, FocusAreaCatalog + regenerated ROLES_AND_CAPABILITIES.md |
| IT-AF-2761-003 | production dispatch path: bridge call with fake DS + fake K8s client returns typed result envelope (state/paging/events) |
| IT-AF-2761-004 | read trail: `tool_executed` audit event carries RAR name + correlation fingerprint via AuditableInput enrichment (AU-3/CC7.2) |

#### Count-pin enumeration (one stateless core tool added; verified against root_test.go / mcp_test.go / mcp_conformance_test.go / mcp_bridge_test.go / agentcard_test.go / test/e2e/apifrontend — 19 `Expect` sites total. Note the per-surface totals differ: DefaultTestConfig registers 23, the MCP bridge 22)

| Site | Current | New |
|---|---|---|
| agent/root_test.go:171, 225, 266, 1234, 1241 (expectations; the `It()` titles at 1229/1237 say "24" but expect 23 — update titles to 24 too) | 23 | 24 |
| agent/root_test.go:1221 (stateless) | 14 | 15 |
| handler/mcp_test.go:98 | 23 | 24 |
| handler/mcp_test.go:103, 172 (stateless stub path) | 12 | 13 |
| handler/mcp_conformance_test.go:146 | 23 | 24 |
| handler/mcp_bridge_test.go:620, 688, 1281 (bridge domain total — 22, not 23) | 22 | 23 |
| handler/mcp_bridge_test.go:655 (stateless) | 11 | 12 |
| handler/agentcard_test.go:140, 339 (skills) | 23 | 24 |
| handler/agentcard_test.go:320 (stateless skills) | 12 | 13 |
| test/e2e/apifrontend/phase1_test.go:84 (agent card skills) | 23 | 24 |
| test/e2e/apifrontend/mcp_fullpath_test.go:153 (tools/list) | 23 | 24 |

Also update every `It()` title that names a tool count (root_test.go:1229/1237; mcp_test.go:96; mcp_conformance_test.go:135 — already says 22 while expecting 23; mcp_bridge_test.go:609/658/1250; mcp_fullpath_test.go:143).

### GREEN

1. **Extraction (behavior-preserving)**: move the post-authorization core
   (`PaginationKnown` handling, `resolveCase`, `projectPage`) from
   `auditlifecycle.Service.Read` into exported
   `ReadPage(ctx, source, correlationID, offset, limit) (Page, error)` with the
   contract that **the returned `Page` carries the served page's `Total` even when the
   error is non-nil** (partial `Page` on error), so `Service.Read` keeps emitting
   `emitRead(..., StateOf(err), page.Total, false)` on error paths exactly as pinned
   by UT-AF-2749-021. `Service.Read` keeps query validation, capability check and
   read-audit emission. Export `validateCursor` (or an equivalent) for reuse by the
   tool — one SI-10 validator, no divergent copies. Existing auditlifecycle suites
   must stay green throughout (they are the extraction's safety net).
2. **Tool**: `pkg/apifrontend/tools/rar_evidence.go` — `ListApprovalRequestEvidenceArgs`
   (rar_id/name/limit/cursor, `AuditFields()`), result envelope per CONTRACT.md §4,
   handler: resolve RAR (TypedClient, controller NS) → derive correlation →
   `auditlifecycle.ReadPage` → tool projection (add `rar_name`, drop envelope-only
   fields) → byte-trim loop (serialize, drop tail events while > `maxToolOutputBytes`
   **and `len(events) > 1`**, set `truncated`) → recompute
   `next_cursor = offset + len(served)` on **every** page with `has_more || truncated`.
3. **Wiring**: the registration surfaces of CONTRACT.md §9 (root.go, mcp_bridge.go,
   mcptools.go, prompt.txt, prompt_test.go, the 17-site count-pin enumeration above
   plus every `It()` title naming a tool count,
   manifest_validation_test registeredTools, LoadPersonaTools, demo
   example-tool-roles.yaml, rbacdocs FocusAreaCatalog + `make docs-roles-matrix`).
   `e2e-user-rbac.yaml` is NOT a tool-grant surface (its `kubernaut.ai/tools` rule was
   removed; E2E grants derive from LoadPersonaTools) — no edit needed there.
4. **CHECKPOINT W** per the Wiring Manifest above.

### REFACTOR

- Dedup projection between `auditlifecycle.Page` and the tool result (share the
  `Event` type; wrapper structs only).
- Anti-pattern checklist pass on changed files; lowercase error strings; no `any`.
- Docs: DD-AF-020 entry + DESIGN_DECISIONS.md index row (landed with the plan,
  before code).

## Success criteria

- All RED tests green; existing auditlifecycle / tools / handler / agent suites green
  (zero regressions).
- `go build ./...`, `golangci-lint run --timeout=5m`, `make test` pass;
  `make docs-roles-matrix` produces no diff after the FocusAreaCatalog entry.
- CHECKPOINT W pass; UT scenario coverage: 13/13 state-table rows + cursor/trim/redaction/audit scenarios (18 UT + 4 IT, all defined scenarios proven — no tests added for coverage's sake beyond the contract).
- Adversarial review loops converge (plan review pre-code; implementation review
  post-code) with findings addressed.
- PR opened, pipeline + CodeRabbit monitored.

## Risks / mitigations

| Risk | Mitigation |
|---|---|
| Extraction changes Console route behavior | existing #2749 suites are the pin (incl. error-path `total_events`); run them first and after |
| 16 KB trim interacts with MCP bridge stubbing (session trimmer) | trim targets the handler result — bridge marshals it verbatim and the session trimmer measures only `fr.Response`; UT-AF-2761-010 proves fit under `maxToolOutputBytes`; IT through bridge |
| count-pin drift across surfaces | the 17-site enumeration above; IT-AF-2761-002; CI fails closed on miss |
| rbacdocs parity gate | FocusAreaCatalog entry + `make docs-roles-matrix` regeneration, committed |
| console mapper pinned to v1.0 | CONTRACT.md is committed; any wire change relayed before code freeze (standing agreement) |

## Estimates

RED ~3h · GREEN ~4h · REFACTOR + docs ~1.5h · review loops ~2h. Total ~1 working day.

## Confidence

**94%** — contract frozen, committed, and independently reviewed; seam
(`ds.Client.QueryCorrelationAuditEvents`), grant mechanics, and every registration
surface (incl. the 17 count-pin sites and the rbacdocs gate) verified in source;
remaining risk concentrated in the extraction refactor (pinned by existing suites,
including the error-path audit emission) and count-pin breadth (pinned by IT-002).
