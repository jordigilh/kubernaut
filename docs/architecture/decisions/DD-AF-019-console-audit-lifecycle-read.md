# DD-AF-019: Console Correlation-ID Lifecycle Audit Read

- **Status**: ✅ Accepted
- **Date**: 2026-12-01
- **Issue**: [kubernaut#2749](https://github.com/jordigilh/kubernaut/issues/2749) (console counterpart: [kubernaut-console#114](https://github.com/jordigilh/kubernaut-console/issues/114))
- **Lineage**: DD-AF-018 (authenticated Console read projections), DD-AUDIT-CORRELATION-002, ADR-034
- **Compliance load**: FedRAMP AU-3/AU-9/AU-11, AC-6; SOC2 CC7.2; OWASP ASVS 7.x

## Context

PR #2589 (closing #2564/#2565) explicitly deferred "typed, paged, redacted
RAR-scoped audit evidence and broader audit-review UI". The console
Audit/Compliance screen (kubernaut-console#114, PR #213) ships with a
host-injectable qualified-read seam and needs a backend contract:
BR-AUDIT-005 requires that a correlation-ID query reconstruct the complete
remediation lifecycle from audit traces alone. The primitives existed
(DataStorage `QueryAuditEvents` with a correlation filter; the
`audit_phase_mapping.go` phase vocabulary), but the only AF read path
(`kubernaut_get_audit_trail` / `ds.OgenClient.GetAuditTrail`) fetched at most
200 events with no paging contract, no attribution projection, and no console
HTTP surface.

## Decision

Add an authenticated, strictly read-only Console HTTP route to API Frontend:

```
GET /api/v1/console/audit/lifecycle?correlation_id=<required>&limit=<1-200, default 50>&cursor=<opaque forward cursor>
```

1. **Typed, sanitized, redacted projection** — a hard field allowlist
   (`additionalProperties: false` in the OpenAPI spec, the single source of
   truth): event id/version/time/phase/category/type/action/outcome,
   `actor{kind: service|human, name}`, `acting_user`/`initiator`/`reviewer`
   (AU-3), `reason`/`policy_ref` (sanitized, bounded), related resource,
   severity, cluster, namespace, per-event `legal_hold`/`retention_days`.
   No raw `event_data`, actor IP, error message or chain hash is ever
   returned. Attribution is extracted in the `ds` layer from typed payload
   fields (`acting_user`/`created_by`/`delegated_user`) via a JSON
   round-trip allowlist.

2. **Bounded paging with honesty signals** — server-side ordering is pinned
   (`event_timestamp DESC, event_id DESC`); `next_cursor` is the only forward
   mechanism; `total`/`has_more`/`truncated`/`completeness` make a single
   page never imply completeness. `stale` is documented as never emitted
   (audit events are immutable historical records).

3. **Narrow grant (AC-6)** — the route reuses the `kubernaut_get_audit_trail`
   SAR verb (the l3-audit persona's `kubernaut-tool-audit` ClusterRole), not
   a new or general audit entitlement. Authorization failures fail closed to
   `unavailable`; denials return a state-only `403 forbidden`.

4. **Fail-closed correlation semantics (AU-9)** — the ds client method
   rejects an empty correlation ID before issuing any request (an
   unfiltered query can never run); zero matching events and
   correlation-spans-multiple-cases both map to a state-only `404 not_found`;
   the read never returns another record's events or a partial set.

   Case uniqueness is resolved for the **whole** correlation, not just the
   served page: every read scans the correlation from offset 0 at a fixed
   200-event page size (bounded at 100 scan pages = 20,000 events), so a
   foreign case reference on any page fails the read on every page, and the
   derived `case_id` is identical on every page. A correlation exceeding the
   bound fails closed to `503 unavailable` on every page. Cost trade-off:
   each served page costs `1 + ceil(total/200)` DataStorage queries (a
   10,000-event correlation walked at limit 50 issues ~51 DS queries per
   page); correctness of the fail-closed guarantee was chosen over per-page
   cost. A short-TTL case-resolution cache is a possible follow-up if DS
   load becomes a problem.

5. **Read-only surface (AU-9)** — GET is the only routable method (Go 1.22
   method-pattern mux); no delete/clear/export path exists in the contract.

6. **Read auditing (CC7.2)** — every read outcome emits
   `apifrontend.console.audit_lifecycle_read` with a fingerprinted
   correlation ID, result state and paging signals, persisted through the
   typed DS payload `ApifrontendConsoleAuditLifecycleReadPayload`.

## Alternatives considered

- **Reuse `kubernaut_get_audit_trail` (MCP tool) as the console surface** —
  rejected: an LLM-tool contract is not a qualified browser read contract
  (no bounded paging, no typed redacted projection, wrong auth boundary).
- **Console querying DataStorage directly** — rejected: bypasses AF's
  identity boundary, persona grants and read-audit emission (AC-6/CC7.2).
- **A general "audit viewer" entitlement** — rejected: AC-6 requires the
  narrow l3-audit grant, not a broad audit entitlement.

## Relationship to #2750/#2751 and kubernaut-console#40

This DD covers the audit/compliance page's backend contract specifically.
The broader backend-contract-expansion question raised by
kubernaut-console#40 (shared by the Clusters #112 and Workflows #113 pages,
upstream #2750/#2751) follows the same pattern — authenticated read-only
Console projections with state envelopes and OpenAPI as source of truth —
and can be generalized when those surfaces are qualified.
