# DD-TEST-023: Read-Adapter Registry Coverage

**Status**: ✅ Accepted — ratified on kubernaut issue 2970 (2026-12-29)
**Date**: 2026-12-29
**Issue**: kubernaut 2970 (origin: OCR finding `d291fe6ab6717295` on the 2969 slice, declined in-loop as beyond DD-TEST-022's ratified scope)
**Related**: [DD-TEST-022](DD-TEST-022-persona-rbac-binding-lifecycle.md) (the workflowread scanner this generalizes), [DD-AF-018](DD-AF-018-console-policy-scope-read-projection.md), [DD-AF-020](DD-AF-020-console-read-contract-beyond-a2a-mcp.md), issues 2751, 2757, 2766, 2837, 2772

---

## Context

`ProductionAuthorizableTools` (`test/infrastructure/rbacdocs/roles_registry.go`) is the
ground truth for `docs/user/ROLES_AND_CAPABILITIES.md`. Since DD-TEST-022/#2751 its
console-read scan covered only `pkg/apifrontend/workflowread`. Seven production console
read adapters declare grantable capability constants through the same
`kubernaut.ai/tools` SAR shape (DD-AF-018/DD-AF-020):

| Adapter dir | Capability consts | Issue |
|---|---|---|
| `pkg/apifrontend/workflowread` | `kubernaut_list_workflows`, `kubernaut_get_workflow` | 2751 |
| `pkg/apifrontend/executionread` | live pair `kubernaut_list/get_workflow_executions` + history pair `kubernaut_list/get_workflow_execution_history` | 2766, 2837 |
| `pkg/apifrontend/policyread` | `kubernaut_read_policy_context`, `kubernaut_read_policy_scope`, `kubernaut_list_managed_resources`, `kubernaut_get_managed_resource` | DD-AF-018, 2772 |
| `pkg/apifrontend/remediationcase` | `kubernaut_list_remediation_cases`, `kubernaut_get_remediation_case` | 2757 |
| `pkg/apifrontend/clusterread` | `kubernaut_list_fleet_clusters`, `kubernaut_get_fleet_cluster` | 2750 (DD-AF-020 first implementation) |
| `pkg/apifrontend/sessiontranscript` | `kubernaut_get_session_transcript` | 2903-era session transcript read |
| `pkg/apifrontend/auditlifecycle` | `kubernaut_get_audit_trail` | 2749 (correlation-scoped console audit read) |

Thirteen of those sixteen capabilities were silently absent from the generated roles
matrix.

> **Amendment (2026-12-29, post-implementation adversarial review):** the ratified
> D1 enumerated four adapter dirs; the review found the same defect class in three
> more (`clusterread` — DD-AF-020's own first implementation — `sessiontranscript`,
> and `auditlifecycle`, whose Console route SARs the shared `kubernaut_get_audit_trail`
> capability). All join the scan list under the DD's requirement 1 ("every console
> read adapter"); this fulfills the ratified intent more completely rather than
> changing promised behavior. A follow-up OCR round additionally established the
> capability-const extraction contract: only const identifiers ending in
> `Capability` register (a transcript renderer's agent-tool name references are not
> capability declarations).

## Decision

1. **Adapter scope (D1, ratified; amended post-review): all seven adapter
   dirs** join a single explicit `readAdapterDirs` scan list —
   `remediationcase`, `clusterread`, `sessiontranscript`, and `auditlifecycle`
   included: identical const-declared, console-SAR shape; a partial class fix
   re-mints the same gap one directory over. The extraction contract is the
   capability-declaration convention: only package-level const string literals
   whose const identifier ends in `Capability` register (`toolNameShape`
   -filtered); anything else — vars, function-local consts, and non-capability
   consts such as a transcript renderer's agent-tool name references — is
   ignored (UT-INFRA-RBAC-004, parametrized over every adapter dir).
2. **Surface constants (D2, ratified): all adapters share `surfaceConsoleRead`**
   ("console read adapter"). DD-AF-020 names the whole family one "console read
   contract" and `surfaceLabel` renders it generically; no user-visible
   distinction warrants per-adapter surface constants or labels.
3. **Focus-area placement (D3, ratified)** — the partition invariant
   (UT-INFRA-RBAC-003: every registry tool in exactly one area) is satisfied by:
   - remediationcase pair → existing **Remediation tracking** area
   - history pair → existing **Review and audit** area (audit-reconstructed)
   - live execution pair → **new "Execution visibility" area** (live
     operational reads are not postmortem; deliberately separate from the
     history pair so a live-only grant never widens a reconstruction read)
   - policyread quartet + clusterread pair → **new "Policy and inventory
     read" area** (fleet cluster identity/classification is inventory-class;
     the operator repo's rendered `kubernaut-console-reader` resourceNames are
     the cross-repo source of truth for what that role actually grants, so the
     doc claims no role mapping)
   - sessiontranscript capability → existing **Agent-driven investigation**
     area (session-scoped read alongside status/reconnect; the SAR is
     narrowed further by session ownership at the route)
4. **`readAdapterCapabilities` alignment (D4, ratified): derived, not
   hand-maintained** — `manifest_validation_test.go` derives the set from
   `ProductionAuthorizableTools` by filtering the console-read surface, so the
   fixture-alignment contract (TC-A-RBAC-01a) cannot drift from the scanned
   adapters.
5. **Doc-pinning ITs amended (IT-AF-2757/2881/2886-ROLESDOC)**: their
   generated-matrix absence assertions — written when the matrix covered only
   agent/MCP tools — flip to presence-with-surface-label assertions scoped to
   the generated section, preserving the discriminating intent (a handwritten
   footer entry can never satisfy them).

## Acceptance cells

| ID | Tier | Cell | Named defect caught |
|---|---|---|---|
| UT-INFRA-2970-001 | UT | registry registers every read-adapter capability const on the console-read surface (RED on main) | silent registry gap |
| UT-INFRA-RBAC-004 | UT | Capability-suffix scan contract (package-level const identifiers ending in Capability), parametrized per `readAdapterDirs` entry | var/local-literal/non-capability false capability |
| UT-INFRA-RBAC-003 | UT | partition + byte-equality after catalog additions + doc regen | catalog/doc drift |
| IT-AF-2757/2881/2886-ROLESDOC | IT | generated-section presence + console-read surface qualifier; footer-only entries can't satisfy | handwritten-entry false pass |

RED receipts (pre-fix, on `origin/main`): UT-INFRA-2970-001 failed with
`#2970: executionread capability "kubernaut_get_workflow_execution" must be
registered as grantable production surface`; all three ROLESDOC ITs failed with
`DD-TEST-023 (#2970): read-adapter capabilities are grantable console-read
surface and MUST appear in the generated matrix`.

## Gates

`go build ./...`, `golangci-lint run --timeout=5m`, rbacdocs suite,
cmd/apifrontend roledoc ITs, test/infrastructure persona RBAC cells
(UT-INFRA-RBAC-002, UT-2492-RBAC-001, demo/console RBAC fixtures),
`pkg/apifrontend/handler` manifest validation, saga detector, OCR loop to 0
undispositioned findings.

## Residuals

- The docFooter's operator-role prose ("no operator-rendered role carries them
  today" for the execution/history pairs; "grants below are pending" for the
  remediation-case pair) is unchanged: adding the capabilities to focus areas
  documents the grantable surface, not operator role-rendering state.
- The operator repo's `kubernaut-console-reader` role-rendering contents remain
  cross-repo concerns (kubernaut-operator#691/#694) and are out of scope here.

## Alternatives rejected

- **Issue-literal scope (executionread + policyread only)**: rejected on
  ratification — `remediationcase` has the identical shape; a partial class fix
  re-mints the hazard one directory over.
- **Per-adapter surface constants/labels**: rejected on ratification — DD-AF-020
  treats the family as one console read contract; no user-visible distinction
  exists to warrant the added label surface.
- **Hand-extending `readAdapterCapabilities`**: rejected on ratification — a
  derived set cannot drift; a hand list re-creates the alignment obligation this
  issue exists to close.
