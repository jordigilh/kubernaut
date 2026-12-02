# Test Plan — #2749 Console Correlation-ID Lifecycle Audit Read

**Issue**: [kubernaut#2749](https://github.com/jordigilh/kubernaut/issues/2749)
**Console counterpart**: [kubernaut-console#114](https://github.com/jordigilh/kubernaut-console/issues/114)
**Business requirements**: BR-AUDIT-005 (correlation-ID lifecycle reconstruction), BR-INTERACTIVE-005 (per-event acting-user attribution), BR-API-001 (REST console read contract)
**Control objectives**: FedRAMP AU-3 (content of audit records / human attribution), AU-9 (read-only, no mutation path), AU-11 (retention signal), AC-6 (narrow l3-audit grant), SOC2 CC7.2 (reconstruction), OWASP ASVS 7.x (audit logging / access control on the read surface)

## Scope

`GET /api/v1/console/audit/lifecycle?correlation_id=<id>&limit=&cursor=` on API Frontend:
typed, sanitized, redacted projection of correlation-scoped audit events with bounded
paging, completeness/truncation/retention signals, per-event human attribution, and a
narrow `l3-audit` persona grant (`kubernaut_get_audit_trail` SAR verb). Read-only.

Out of scope: export (deferred per console#114), raw `event_data`/payload viewer,
mutation of any kind (AU-9).

## Unit tests (pkg/apifrontend/auditlifecycle — UT-AF-2749)

| ID | Scenario | BR / Control | Priority |
|----|----------|--------------|----------|
| UT-AF-2749-001 | Correlation query returns typed projection: event id/version/timestamp/phase/category/type/action/outcome, actor kind, resource, severity, cluster, namespace | BR-AUDIT-005, AU-3 | P0 |
| UT-AF-2749-002 | Sanitization: `event_data`, `actor_ip`, `error_message`, hashes never appear in the projection (redaction allowlist) | BR-AUDIT-005, ASVS 7.x | P0 |
| UT-AF-2749-003 | Per-event human attribution: `acting_user` surfaced from `acting_user`/`created_by`/`delegated_user` payload fields; `actor_kind=user` from `actor_type` | BR-INTERACTIVE-005, AU-3 | P0 |
| UT-AF-2749-004 | Lifecycle phase mapping uses the `audit_phase_mapping.go` vocabulary incl. "Other" fallback | BR-AUDIT-005 | P1 |
| UT-AF-2749-005 | Paging: default limit, max clamp, cursor round-trip, `has_more`/`total`/`truncated` honesty (completeness signal) | BR-AUDIT-005, CC7.2 | P0 |
| UT-AF-2749-006 | Retention signals: per-event `retention_days`/`legal_hold`, page-level minimum retention and legal-hold presence | AU-11 | P1 |
| UT-AF-2749-007 | Fail-closed: empty/invalid correlation ID rejected before any DS call; DS error maps to `unavailable`; zero matching events maps to `not_found` (never another record's events) | BR-AUDIT-005, AU-9 | P0 |
| UT-AF-2749-008 | Authorization: SAR grant (`kubernaut_get_audit_trail`) allows; denial returns `forbidden`; SAR error fails closed to `unavailable` | AC-6 | P0 |
| UT-AF-2749-009 | ds client: `QueryCorrelationAuditEvents` always sends the correlation filter and forwards limit/offset; maps pagination + full fields | BR-AUDIT-005 | P0 |
| UT-AF-2749-009b-e | ds client: fail-closed without correlation; limit clamped; upstream error mapped; absent and partial pagination blocks are unknown | BR-AUDIT-005 | P0 |
| UT-AF-2749-010 | Read-audit event emitted on every outcome with fingerprinted correlation and paging signals (incl. request id) | CC7.2 | P0 |
| UT-AF-2749-011 | Recorded reason bounded and rune-safely truncated | AU-3 | P1 |
| UT-AF-2749-012/013/014 | Read-audit payload: typed payload persists; not_found persists as failure; partial (paged) persists as success | CC7.2 | P0 |
| UT-AF-2749-015 | Missing DS pagination metadata: events -> `unavailable`; none -> fail-closed `not_found` | BR-AUDIT-005 | P0 |
| UT-AF-2749-016 | Cursor charset enforced (`^[0-9]+$`) | SI-10 | P1 |
| UT-AF-2749-017 | Wire resource columns backfill related-resource identity | BR-AUDIT-005 | P1 |
| UT-AF-2749-018 | Foreign case ref on an earlier page fails a cursor-page read (whole-correlation scan) | AU-9 | P0 |
| UT-AF-2749-019 | `case_id` identical on every page, incl. past-end empty pages | BR-AUDIT-005 | P0 |
| UT-AF-2749-020 | Scan bound decoupled from client limit (limit=1 on a 150-event correlation stays readable) | BR-AUDIT-005 | P0 |
| UT-AF-2749-021 | Scan failure persists its actual `unavailable` state with the served page's total | CC7.2 | P0 |
| UT-AF-2749-023 | Foreign case ref on a later scan page fails the read on every page (whole-correlation scan) | AU-9 | P0 |
| IT-AF-2749-022 | The read-audit event passes the embedded-spec validation the BufferedAuditStore applies (persist path) | BR-AUDIT-005, CC7.2 | P0 |
| UT-AF-2749-024 | Console read paths map to bounded fixed metric labels; arbitrary prefix paths collapse to unknown (cardinality DoS guard) | CC7.2 | P0 |

## Integration tests (pkg/apifrontend/handler — IT-AF-2749)

| ID | Scenario | Control |
|----|----------|---------|
| IT-AF-2749-001 | Route registered on the authenticated console chain: 401 without identity, 200 with grant | AU-2/AC-6 |
| IT-AF-2749-002 | 403 state envelope for authenticated user without the l3-audit grant | AC-6 |
| IT-AF-2749-003 | 400 problem envelope for missing/invalid/duplicated params (SI-10) | SI-10 |
| IT-AF-2749-004 | 200 page satisfies the OpenAPI `AuditLifecyclePage` schema, `additionalProperties:false` rejects undocumented fields | BR-API-001, SI-10 |
| IT-AF-2749-005 | 404 `not_found` state envelope when the correlation ID has no events | AU-9 fail-closed |
| IT-AF-2749-006 | 503 state envelope when DS is unavailable | Fail-open safety |
| IT-AF-2749-007 | Read-only: only `GET` is routable; no mutation surface on the path | AU-9 |
| IT-AF-2749-008 | Read-audit event `apifrontend.console.audit_lifecycle_read` emitted with result state | CC7.2 |
| IT-AF-2749-009 | Router/`cmd` wiring: handler constructed from production deps (DSClient + Authorizer + Auditor) | Wiring manifest |
| IT-AF-2749-010 | Authenticated validation-rejected queries audited once (handler-side) without reaching DataStorage | CC7.2 |

## E2E

`test/e2e/apifrontend` persona flows already cover l3-audit tool grants; the console
route reuses the same SAR grant. E2E extension is deferred to the console wiring PR
(kubernaut-console#114) where the browser-facing journey lands — this contract's
control objectives are proven by UT/IT above (per methodology's stopping rule for a
localized change).

## Coverage target

All P0 scenarios (100% of critical contracts: fail-closed, authorization, sanitization,
paging honesty) plus >= 90% of defined in-scope scenarios proven by passing UTs.
