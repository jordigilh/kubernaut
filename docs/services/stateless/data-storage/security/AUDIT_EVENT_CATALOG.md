# Audit Event Catalog — Data Storage Service (DS)

Authoritative reference for all structured audit events emitted by the `datastorage` service.

**Source of truth:** `pkg/datastorage/audit/ratelimit_event.go`. No `AllEventTypes`-style exported slice exists in `pkg/datastorage`.
**Predecessor doc:** [DD-AUDIT-003](../../../../architecture/decisions/DD-AUDIT-003-service-audit-trace-requirements.md) §"Data Storage Service" documents 11 events; **10 of those 11 no longer exist in DS's production code** (see below). This catalog reflects the current, code-verified reality.

---

## ⚠️ Major correction: DS self-emits exactly ONE audit event today

| Event Type | Constant | Category | Action | Outcome | Trigger | Data Fields |
|-----------|----------|----------|--------|---------|---------|--------------|
| `datastorage.ratelimit.denied` | `EventTypeRatelimitDenied` | `security` | `denied` | `failure` | DS's own per-IP HTTP rate limiter (pre-auth) rejects an incoming request | `EventID` (self-correlation UUID — no upstream correlation ID exists pre-auth), optional `SourceIP`, `Path`, `Method`; actor `("external", sourceIP)`; resource `("HTTPRequest", eventID)` |

**Emitted from:** `pkg/datastorage/audit/ratelimit_event.go` (`NewRatelimitDeniedAuditEvent`), called from `pkg/datastorage/server/server_routes.go` (`AuditFunc` callback wired into `dsmiddleware.IPRateLimitMiddleware`). Authority: BR-STORAGE-1505 (GAP-09, Issue #1505), FedRAMP AU-12.

---

## Where the other 10 documented events actually went

DD-AUDIT-003's 11-event Data Storage baseline predates two design decisions that retired the underlying REST surface and database tables entirely:

1. **DD-WORKFLOW-018** (migration `016_drop_workflow_catalog_and_action_type_tables.sql`): the `remediation_workflow_catalog` and `action_type_taxonomy` Postgres tables were dropped. `RemediationWorkflow`/`ActionType` **CRDs** (etcd) are now sole source of truth, admitted directly by Auth Webhook with zero DS round-trips.
2. **DD-WORKFLOW-019** (Issue #1677, Phase 2g): DS's `/api/v1/workflows*` and `/api/v1/action-types/{name}/workflow-count` REST surface and backing handler code were deleted outright (explicit retirement comment: `pkg/datastorage/server/server_routes.go`).

| Retired DS event | Now emitted by | See |
|---|---|---|
| `datastorage.workflow.created` | *(fully removed, no replacement — RemediationWorkflow CRD admission covers this)* | DD-WORKFLOW-018 |
| `datastorage.workflow.updated` | *(fully removed)* | DD-WORKFLOW-018 |
| `datastorage.actiontype.created` | `actiontype.admitted.create` (Auth Webhook) | [Auth Webhook catalog](../../../shared/authentication-webhook/security/AUDIT_EVENT_CATALOG.md) |
| `datastorage.actiontype.updated` | `actiontype.admitted.update` (Auth Webhook) | [Auth Webhook catalog](../../../shared/authentication-webhook/security/AUDIT_EVENT_CATALOG.md) |
| `datastorage.actiontype.disabled` | `actiontype.admitted.delete` (Auth Webhook) — disable/reenable semantics were replaced by direct CRD CREATE/UPDATE/DELETE admission | [Auth Webhook catalog](../../../shared/authentication-webhook/security/AUDIT_EVENT_CATALOG.md) |
| `datastorage.actiontype.disable_denied` | `actiontype.denied.delete` (Auth Webhook) | [Auth Webhook catalog](../../../shared/authentication-webhook/security/AUDIT_EVENT_CATALOG.md) |
| `datastorage.actiontype.reenabled` | *(concept removed — no reenable path exists post-#1661)* | DD-ACTIONTYPE-001 |
| `workflow.catalog.actions_listed` | KubernautAgent, same string value (DD-WORKFLOW-019) | [KA catalog](../../../kubernaut-agent/security/AUDIT_EVENT_CATALOG.md) |
| `workflow.catalog.workflows_listed` | KubernautAgent, same string value | [KA catalog](../../../kubernaut-agent/security/AUDIT_EVENT_CATALOG.md) |
| `workflow.catalog.workflow_retrieved` | KubernautAgent, same string value | [KA catalog](../../../kubernaut-agent/security/AUDIT_EVENT_CATALOG.md) |
| `workflow.catalog.selection_validated` | KubernautAgent, same string value | [KA catalog](../../../kubernaut-agent/security/AUDIT_EVENT_CATALOG.md) |

`internal/kubernautagent/audit/emitter.go` documents this relocation explicitly in its own comments ("Relocated from `pkg/datastorage/audit/workflow_discovery_event.go`: KA, not DS, now generates these 4 events").

---

## Shared Auth Middleware Security Events (Issue #2664)

DS's `/api/v1` routes run [`pkg/shared/auth/middleware.go`](../../../../../pkg/shared/auth/middleware.go) (`Server.registerAPIV1AuthMiddleware`), which emits structured `security_event` **log** records — not audit-table rows. They are the real-time AU-2 record of every authentication/authorization decision before a request reaches a DS handler.

| Log Event | `event_type` / `event_action` / `event_outcome` | Trigger | Detail Fields |
|-----------|------------------------------------------------|---------|---------------|
| `security_event` (reason `missing_auth_header`, `invalid_auth_format`, `empty_bearer_token`, `invalid_token`, `invalid_token_audience`) | `authentication` / `authenticate` / `failure` | TokenReview rejects the request (401) | `event_id` (UUIDv4), `actor_type="external"`, `actor_id=""`, `reason`, `status_code`, `method`, `path`, `remote_addr`, `resource`, `resource_name`, `verb` |
| `security_event` (reason `authorization_denied`) | `authorization` / `deny` / `failure` | SAR denies the authenticated user (403) | Same fields, with `actor_type="user"`, `actor_id=<username>`, `user=<username>` |
| `security_event` (reason `authentication_service_unavailable`) | `authentication` / `authenticate` / `failure` | TokenReview API call fails; fail-closed 500 (Issue #2664: previously unlogged) | `actor_type="external"`, `status_code=500` |
| `security_event` (reason `authorization_service_unavailable`) | `authorization` / `authorize` / `failure` | SAR API call fails; fail-closed 500 (Issue #2664: previously unlogged) | `actor_type="user"`, `actor_id=<username>`, `status_code=500` |
| `security_event` (reason `authorization_granted`) | `authorization` / `grant` / `success` | SAR allows the request (Issue #2664: granted decisions are now observable) | `actor_type="user"`, `actor_id=<username>`, `status_code=200` (the authorization decision, not the downstream response) |

All events carry `correlation_id` (the service request ID: Gateway's `RequestIDMiddleware`, otherwise chi `RequestID`, exposed as `X-Request-ID`; always present in the four production consumers because chi `RequestID` runs before auth; empty only if a future caller registers auth with no request-ID middleware and sends no header). The two outage events additionally carry DD-ERROR-001 `error_details` (`message`, `code=ERR_AUTH_SERVICE_UNAVAILABLE`/`ERR_AUTHZ_SERVICE_UNAVAILABLE`, `component=auth-middleware`, `retry_possible=true`).

**Planned change (Issue #2820 PR 1, [DD-METRICS-002](../../../../architecture/decisions/DD-METRICS-002-jsonl-sql-log-search.md) v1.7 — not live yet):** the request ID above moves from `correlation_id` to `request_id` (Go field `SecurityEventRecord.RequestID`, JSON tag `request_id`, in `pkg/shared/auth/middleware.go`; the owner decided the log key, the field and tag rename is a contributor implementation choice, see the #2820 test plan §4.3), and `security_event` lines stop writing `correlation_id`. After #2820, `correlation_id` on an RR-scoped log line is the RemediationRequest name (per DD-METRICS-002 v1.7, lines echoing one audit event keep that event's audit `correlation_id`, which is not always an RR name); an authentication/authorization decision runs before any RemediationRequest is known, so these records carry no `correlation_id`. Only the log projection changes: these records are log-only and the audit-channel wire format is untouched. The same PR moves the record envelope to the DD-METRICS-002 keys (`timestamp`, `message`, `service`, `schema_version` instead of `ts`/`msg`). Until #2820 PR 1 merges, the field is `correlation_id` as described above.

**Controls:** FedRAMP AU-2 (auditable events), AU-3 (record content and actor attribution), AC-6 (least-privilege grant/deny decisions); SOC2 CC7.2 (monitoring of security decisions); OWASP ASVS V2 (authentication), V3 (identity attribution), V7 (no credential material in logs — the bearer token is never a field).

**Volume:** one `grant` line per authorization decision (SAR check): one per authorized read request, two per write/mutate request because those routes run both the router-wide `get` middleware and the route-level `create`/`update` middleware. Alongside DS's existing access-log line this is roughly 2 lines/request for reads and 3 for writes. Since #2694 these records are emitted through a dedicated security-event logger (`log.NewSecurityEventLogger`, BR-SECURITY-016, FedRAMP AU-2) derived from the host logger in `Server.registerAPIV1AuthMiddleware` and shared by all three SAR middlewares: zap's sampler is disabled and the level is fixed at Info, independent of the service's configured level and hot-reload, so neither a request burst nor a WARN/ERROR service configuration can drop a grant, deny or outage record. Unrelated service logging keeps its normal sampling and level gating.

**Tests:** `pkg/shared/auth/middleware_security_event_test.go` (UT-AUTH-2664-001..013) proves the field contract and classifications; `pkg/log/logger_security_event_test.go` (UT-LOG-2694-001..003) and `pkg/shared/auth/middleware_security_event_delivery_test.go` (UT-AUTH-2694-001..005) prove unsampled, non-level-gated delivery; `pkg/gateway/auth_security_event_wiring_test.go` (IT-AUTH-2664-050..055, IT-AUTH-2694-050) and `pkg/datastorage/server/auth_security_event_wiring_test.go` (IT-DS-2694-001) prove the production wiring.

---

## Known Gaps (tracked, not fixed by this catalog)

1. **Dead/unused builder code in `pkg/datastorage/audit/`**: `event_builder.go` (`BaseEventBuilder`), `gateway_event.go` (`GatewayEventBuilder`), `workflow_event.go` (`WorkflowEventBuilder`), `aianalysis_event.go` (`AIAnalysisEventBuilder`), and `interfaces.go` (`Writer`/`Reader`/`Repository`) have **zero production callers anywhere in the repo** — confirmed via repo-wide import grep. They appear to be either superseded pre-ADR-034 scaffolding or shared builders other services were meant to adopt but never did. Not removed here (out of scope for a doc-only catalog migration); flagged for a future dead-code decision.
2. **DD-AUDIT-003 still cites two files that don't exist**: `pkg/datastorage/audit/actiontype_events.go` and `pkg/datastorage/audit/workflow_catalog_event.go` are referenced in DD-AUDIT-003's Data Storage narrative but do not exist anywhere in the repository (confirmed via glob).

---

## Adding New Events

1. Define the event type constant in `pkg/datastorage/audit/` and construct the event with a dedicated `New*AuditEvent` function (see `ratelimit_event.go` for the pattern)
2. Wire the emit call at the production entry point (`pkg/datastorage/server/`), never only in a test
3. Add/extend the OpenAPI discriminator schema in `api/openapi/data-storage-v1.yaml`
4. Update this catalog with the new event's trigger, fields, and NIST/SOC2 control mapping
5. Ensure a UT proves the emission decision and an IT proves it fires through the production entry point (Pyramid Invariant)

---

*Last updated: 2026-07-31 | QE readiness audit follow-up (DD-AUDIT-003 single-source-of-truth migration) | Covers the 1 event type DS's production code actually emits as of this date*
