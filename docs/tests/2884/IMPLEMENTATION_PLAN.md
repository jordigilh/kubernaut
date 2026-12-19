# Implementation Plan (ephemeral): #2884 — AF Follow-Up Session Type

Plan of record for the kubernaut half of the #2884 contract. Rev 5 (adversarial plan-review
rounds 1-4 corrections applied). Spike: `docs/tests/2884/SPIKE.md`. Test plan:
`docs/tests/2884/TEST_PLAN.md`.

## Wiring Manifest

| # | Component | Production Entry Point | Wiring Code Location | IT Test ID |
|---|---|---|---|---|
| R1 | FollowUp dispatch wrapper (initialize `_meta` peek, body buffering, typed reject, stub-path fail-closed) | `/mcp` route in AF's HTTP stack | `pkg/apifrontend/handler/mcp_followup.go` (new) wrapping inside `NewMCPHandler` (`mcp.go`) | IT-AF-2884-020 |
| R2 | Follow-up `mcp.Server` instance (restricted tool set) + single `StreamableHTTPHandler` class-dispatching `getServer` | Dispatch wrapper's `getServer` | `pkg/apifrontend/handler/mcp_followup.go` | IT-AF-2884-020/021/022 |
| R3 | `kubernaut_followup_query` tool handler | Follow-up server registration | `pkg/apifrontend/tools/af_followup_query.go` (new) | IT-AF-2884-020 |
| R4 | Context assembler (RR + summary + correlation audit read via `auditlifecycle`, `as_of_terminal`, scope from recorded targets) | Called by the tool handler | `pkg/apifrontend/tools/af_followup_context.go` (new) | IT-AF-2884-023 |
| R5 | Initialize-time RR-state resolver (production RR reader + `tools.IsTerminalPhase`) + (principal, rr_id) reuse registry: atomic claim (mutex-protected forward map; the plan's `sync.Map.LoadOrStore` sketch is implemented as a mutex registry — equivalent atomicity, simpler multi-map invariants) after terminal-RR validation + SAR gate; request-scoped rollback if no `Mcp-Session-Id` response; reverse index populated via `ResponseWriter` interception of the initialize-response header; eviction via an `EventStore` wrapper observing `SessionClosed` (installed whenever the follow-up class exists, independent of the auditor; single emission point for `followup_session_disposed`, first-writer-wins reason hints: client_delete / lifetime_cap / unknown default, principal from the index) | Dispatch wrapper, before delegation | `pkg/apifrontend/handler/mcp_followup.go`; RR reader from existing `MCPBridgeConfig` deps | IT-AF-2884-020/021 |
| R6 | Follow-up audit events (5 actions) + sanitization before write | Tool handler + event store close path | `pkg/apifrontend/audit` catalog (event types at `pkg/apifrontend/audit/audit.go:58`) + handler | UT-AF-2884-009, IT-AF-2884-023 |
| R7 | SAR verb `kubernaut_followup_query` | Existing per-tool SAR gate (`SARChecker.Check`, `pkg/apifrontend/auth/sar.go:112-120` — SARs `kubernaut.ai/tools` with resourceName = tool name) | Persona tool contract (`test/infrastructure/apifrontend_e2e.go` `LoadPersonaTools`: sre, l3-audit — the owner-ratified reader personas; rendered to ClusterRoles via `PersonaToolClusterRolesYAML`), persona matrix (`test/infrastructure/rbacdocs/roles_matrix.go:103`), parity-sync obligation (`pkg/apifrontend/handler/manifest_validation_test.go` TC-A-RBAC-01a, PR #2727 lineage) | IT-AF-2884-020 (real SARChecker), UT-AF-2884-011 |
| R8 | Config plumbing: followup enablement, hard lifetime cap (default 4h, enforced by wrapper-synthesized internal `DELETE /mcp` teardown), max question size, reuse policy | config load → `cmd/apifrontend` → handler | `pkg/apifrontend/config` (followup block) + `cmd/apifrontend` server setup | IT-AF-2884-020 (production stack), UT-AF-2884-013/018 |

**GREEN-phase design note (wrapper body-peek):** the wrapper parses the JSON-RPC body once
(bounded read), stores the resolved session class in the request **context** via
`req.WithContext`, and replaces `req.Body` with a fresh re-readable reader before delegating;
the `getServer` closure reads the class from the request context and never touches the body
(the SDK consults `getServer` before its transport parses the body — `streamable.go:686`).

## TDD phases

- **RED** (per scenario matrix, TP-2884 §3): write failing Ginkgo cells UT-AF-2884-001..019,
  then IT cells 020..023 against production entry points.
- **GREEN**: minimal implementation of the eight manifest rows; wire into `cmd/apifrontend`;
  CHECKPOINT W. The stub path's interactive behavior must remain byte-identical (UT-003).
  The reaper's synthesized DELETE preconditions (no SDK TokenInfo wiring, no
  protocol-version header in the synthesized context) must be asserted or documented
  in-code (SPIKE.md Q3 pin).
- **REFACTOR**: extract dispatch/registry duplication, error-message quality, pre-allocation
  and anti-pattern sweep; keep RED cells green.

## Success criteria

- All TP-2884 cells pass; 100% of the 19 UT scenarios and 4 IT rows (critical contracts all
  covered).
- Build + lint clean; no regressions in existing AF suites.
- Audit events mapped: AU-2, AU-3, AU-12, AC-4, AC-6, SI-10, SOC2 CC7.2; ASVS V3/V4/V5/V7
  objectives covered per the test-plan mapping. `followup_session_started` is emitted by the
  reverse-index population callback (SPIKE.md Q3 pin).

## Risks / mitigations

- go-sdk initialize parsing drops unknown fields → discriminator rides `_meta` (spike receipt).
- Typed initialize rejection is wrapper-side (SDK `getServer` nil only yields generic 400,
  `streamable.go:690-692`) → wrapper writes the JSON-RPC error before delegation; audited.
- Two-server class binding → the SDK binds the session's owning server at initialize
  (`streamable.go:671-694`); no sessionID routing registry needed; only the (principal,
  rr_id)→session reuse map exists.
- Reuse semantics resolved to typed-error-with-session-id (no initialize-response synthesis);
  owner ratification posted on the issue thread. Registry claims atomically after
  terminal-RR validation + SAR gate, with request-scoped rollback on failed initialize
  (UT-019); losers in the claim→response window get the "session initializing" variant.
- Dispose-event ownership: the shared `SessionClosed` hook stays generic;
  `followup_session_disposed` is emitted by the registry-eviction wrapper exactly once, with
  reason hints and index-sourced principal (UT-012/013).
- Hard lifetime cap: go-sdk has no public close-by-session-id API; the wrapper synthesizes an
  internal `DELETE /mcp` through the wrapped handler (audited via the existing
  `SessionClosed` path); the **lazy refusal backstop is implemented** (a bound-at age check
  marks expired sessions on the query path, post-impl review finding 8); the reaper loop is
  panic-isolated. The synthesized-request preconditions are pinned in SPIKE.md Q3.
- Out-of-scope adjudication: constrained-LLM structured refusal marker; the assertion is
  "no answer delivered to the client" (no pre-LLM classifier in v1).
- LLM runner reuse with empty tool set → adapter follows `reinvokingRunner.Run` contract.

## Owner decisions (posted on #2884; defaults used to keep RED unblocked)

- Persona grant for the SAR verb: default = same holders as `kubernaut_get_audit_trail`.
- Reuse semantics: default = typed rejection carrying the existing session id.

## Confidence

**0.93** — Spike receipts (Rev 5, four adversarial review rounds applied) cover the three seam questions with pinned mechanisms for every previously-open design point (body-peek
context hand-off, cap teardown via synthesized DELETE and its preconditions, registry
claim/rollback/eviction lifecycle, dispose-event ownership and reason discrimination, refusal
semantics, SAR wiring locations). The contract is converged with the console session.
Remaining risk concentrated in GREEN-phase verification of the wrapper's body-peek under the
SDK's validation path — covered by IT-AF-2884-020/021.
