# DD-AF-020: RAR-Scoped Review-Evidence Tool Read

- **Status**: ✅ Accepted
- **Date**: 2026-12-07
- **Issue**: [kubernaut#2761](https://github.com/jordigilh/kubernaut/issues/2761) (console counterpart: kubernaut-console#274; deferral carved out of #2565 / PR #2589)
- **Lineage**: DD-AF-019 (Console correlation-ID lifecycle audit read), DD-AF-018 (authenticated read projections / review-token binding), DD-AUDIT-CORRELATION-002, ADR-034
- **Compliance load**: FedRAMP AU-3/AU-9/AU-11, AC-6, SI-10; SOC2 CC7.2; OWASP ASVS 7.x
- **Contract**: docs/tests/2761/CONTRACT.md (FROZEN v1.0)

## Context

PR #2589 (closing #2564/#2565) shipped the bounded parent-evidence projection on
`kubernaut_get_approval_request` and explicitly deferred the typed, paged, redacted
RAR-scoped review-evidence read. The console review shell renders the parent
projection and marks the broader evidence surface not-supplied (kubernaut-console
#163 / PR #220); DD-AF-019 delivered the general correlation-ID lifecycle read for
the Audit/Compliance screen, but the RAR-scoped reviewer surface — addressed by RAR
name, granted to the approver persona, sized for the tool-result channel — remained
open (#2761).

## Decision

Add a read-only MCP tool `kubernaut_list_approval_request_evidence` implementing the
frozen contract (docs/tests/2761/CONTRACT.md): RAR-name-addressed, server-derived
correlation (`Spec.RemediationRequestRef.Name`), typed redacted projection reusing
the DD-AF-019 core, bounded paging (limit 1–50 default 25), 16 KB byte-trim with a
compensated cursor and ≥1-event floor, a 13-row per-branch state table, and a narrow
`remediation-approver`-only per-tool SAR grant. The DD-AF-019 core is extracted into
`auditlifecycle.ReadPage` shared by the Console route and the tool, with no capability
check inside the shared core (each surface authorizes at its own boundary).

## Alternatives considered

1. **Extend `kubernaut_get_approval_request` with `include_evidence`** (mirroring
   `include_parent_evidence`) — rejected: a detail-read flag cannot express cursor
   paging, and the manifest/RBAC contract wants one authorization identity per
   capability (TC-A-RBAC-01). Rejected in the console parity convergence, 2026-12-07.
2. **Reuse the DD-AF-019 Console HTTP route** (`/api/v1/console/audit/lifecycle`) —
   rejected: the consumer is the review shell's MCP tool flow (mapReview lineage),
   and the route's grant is the l3-audit `kubernaut_get_audit_trail` capability, which
   contradicts the narrow reviewer grant. The route and the tool share the extracted
   core instead.
3. **Resurrect the v1.5 loose spec-field passthrough** (#1235 / PR #1238) — rejected:
   #2761 exists precisely because the qualified, typed, redacted read was the missing
   piece; the console's legacy evidenceCollected rendering is not a contract.

## Consequences

- The 16 KB tool-result cap requires a byte-trim loop with a compensated cursor
  (`next_cursor = offset + len(served)`), distinct from `has_more`, so paging never
  skips events (contract §4).
- `review_token` (#2760 / DD-AF-018) remains the only reviewed-content binding; this
  read neither emits nor consumes it and never gates a decision.
- Registration touches 17 count-pin sites and the rbacdocs parity generator
  (FocusAreaCatalog + `make docs-roles-matrix`).
- Console mapping (kubernaut-console #274, inventory row A27) consumes the committed
  contract text; wire changes require relay before code freeze.
