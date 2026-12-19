# Implementation Plan (ephemeral): #2884 — AF Follow-Up Session Type

Plan of record for the kubernaut half of the #2884 contract. Rev 2 (adversarial plan-review
corrections applied). Spike: `docs/tests/2884/SPIKE.md`. Test plan:
`docs/tests/2884/TEST_PLAN.md`.

## Wiring Manifest

| # | Component | Production Entry Point | Wiring Code Location | IT Test ID |
|---|---|---|---|---|
| R1 | FollowUp dispatch wrapper (initialize `_meta` peek, body buffering, typed reject, stub-path fail-closed) | `/mcp` route in AF's HTTP stack | `pkg/apifrontend/handler/mcp_followup.go` (new) wrapping inside `NewMCPHandler` (`mcp.go`) | IT-AF-2884-020 |
| R2 | Follow-up `mcp.Server` instance (restricted tool set) + single `StreamableHTTPHandler` class-dispatching `getServer` | Dispatch wrapper's `getServer` | `pkg/apifrontend/handler/mcp_followup.go` | IT-AF-2884-020/021/022 |
| R3 | `kubernaut_followup_query` tool handler | Follow-up server registration | `pkg/apifrontend/tools/af_followup_query.go` (new) | IT-AF-2884-020 |
| R4 | Context assembler (RR + summary + correlation audit read via `auditlifecycle`, `as_of_terminal`, scope from recorded targets) | Called by the tool handler | `pkg/apifrontend/tools/af_followup_context.go` (new) | IT-AF-2884-023 |
| R5 | Initialize-time RR-state resolver (production RR reader + `tools.IsTerminalPhase`) + (principal, rr_id) reuse registry | Dispatch wrapper, before delegation | `pkg/apifrontend/handler/mcp_followup.go`; RR reader from existing `MCPBridgeConfig` deps | IT-AF-2884-020/021 |
| R6 | Follow-up audit events (5 actions) + sanitization before write | Tool handler + event store close path | `pkg/apifrontend/audit` catalog + handler | UT-AF-2884-009, IT-AF-2884-023 |
| R7 | SAR verb `kubernaut_followup_query` | Existing per-tool SAR gate config | `pkg/apifrontend/auth` (verb registration) + RBAC manifests | UT-AF-2884-011 |
| R8 | Config plumbing: followup enablement, hard lifetime cap (default 4h), reuse policy | config load → `cmd/apifrontend` → handler | `pkg/apifrontend/config` + `cmd/apifrontend` server setup | UT-AF-2884-013 |

## TDD phases

- **RED** (per scenario matrix, TP-2884 §3): write failing Ginkgo cells UT-AF-2884-001..015,
  then IT cells 020..023 against production entry points.
- **GREEN**: minimal implementation of the eight manifest rows; wire into `cmd/apifrontend`;
  CHECKPOINT W. The stub path's interactive behavior must remain byte-identical (UT-003).
- **REFACTOR**: extract dispatch/registry duplication, error-message quality, pre-allocation
  and anti-pattern sweep; keep RED cells green.

## Success criteria

- All TP-2884 cells pass; 100% of the 15 UT scenarios and 4 IT rows (critical contracts all
  covered).
- Build + lint clean; no regressions in existing AF suites.
- Audit events mapped: AU-2, AU-3, AC-4, AC-6, SI-10, SOC2 CC7.2; ASVS V3/V4/V5/V7
  objectives covered per the test-plan mapping.

## Risks / mitigations

- go-sdk initialize parsing drops unknown fields → discriminator rides `_meta` (spike receipt).
- Typed initialize rejection is wrapper-side (SDK `getServer` nil only yields generic 400,
  `streamable.go:690-692`) → wrapper writes the JSON-RPC error before delegation; audited.
- Two-server class binding → the SDK binds the session's owning server at initialize
  (`streamable.go:671-694`); no sessionID routing registry needed; only the (principal,
  rr_id)→session reuse map exists.
- Reuse semantics resolved to typed-error-with-session-id (no initialize-response synthesis);
  owner ratification posted on the issue thread.
- LLM runner reuse with empty tool set → adapter follows `reinvokingRunner.Run` contract;
  out-of-scope refusal is server-side (UT-AF-2884-007), not prompt-only.

## Owner decisions (posted on #2884; defaults used to keep RED unblocked)

- Persona grant for the SAR verb: default = same holders as `kubernaut_get_audit_trail`.
- Reuse semantics: default = typed rejection carrying the existing session id.

## Confidence

**0.90** — Spike receipts (Rev 2, adversarially verified) cover the three seam questions;
the contract is converged with the console session and hardened by the plan review (routing
correction, typed-reject wiring, session-to-rr binding, lifetime cap, stub-path fail-closed).
Remaining risk concentrated in GREEN-phase verification of the wrapper's body-peek under the
SDK's validation path — covered by IT-AF-2884-020/021.
