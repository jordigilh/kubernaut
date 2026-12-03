# Test Plan: AF Console Workflow Catalog Read Projection

**Issue**: [#2751](https://github.com/jordigilh/kubernaut/issues/2751)
**Console consumer**: [kubernaut-console#113](https://github.com/jordigilh/kubernaut-console/issues/113) (draft PR kubernaut-console#211)
**Pattern authority**: DD-AF-018 / #2584 / #2604 (authenticated AF Console read projections)
**Contract of record**: [issue #2751 comment](https://github.com/jordigilh/kubernaut/issues/2751#issuecomment-7334033954); OpenAPI spec `api/apifrontend/openapi/apifrontend-v1.yaml` is the single source of truth.

## 1. Scope

Read-only Console workflow catalog list/detail over the etcd
`RemediationWorkflow`/`ActionType` CRDs (DD-WORKFLOW-018 sole source of truth;
the retired DataStorage workflow REST API and the agent-session-scoped
`list_workflows` MCP tool are explicitly not used).

Tested:

- `pkg/apifrontend/workflowread` (new): projection service, authorization,
  filters, paging, exact-id detail semantics, audit emission.
- `pkg/apifrontend/handler`: authenticated REST handlers, router registration,
  wire states, OpenAPI schema conformance.
- `pkg/apifrontend/audit`: typed event union entries and payload mapping.
- `cmd/apifrontend`: production dependency wiring and typed-scheme coverage.
- `api/apifrontend/openapi/apifrontend-v1.yaml`, `api/openapi/data-storage-v1.yaml`
  (regenerated artifacts included).

## 2. Read-source spike decision

DS-fronting-CRDs is retired (BR-STORAGE-038..042; DD-WORKFLOW-018/019).
Decision: AF-owned sanitized typed projection reading the CRDs directly
through AF's bounded typed Kubernetes client. Exact-id lookup is native
(`status.workflowId` is a stored field, 1:1 with the stored content
including the version per the 2026-12-02 maintainer contract change).

## 3. Contract decisions

| Decision | Contract |
|---|---|
| Routes | `GET /api/v1/console/workflows`, `GET /api/v1/console/workflows/{workflowId}` |
| Detail semantics | Exact content-hash id alone (maintainer contract change, 2026-12-02, recorded on issue #2751): the id is 1:1 with the stored content including the version, so no version parameter is accepted — the version is served from the resolved record. Unknown id = `404 not_found`; every query parameter (including legacy `?version=` links) is a `400`, no back-compat surface |
| Fields | Stored only; absent = omitted. `id`, `version`, `name`, `description` (what), `applicability` (whenToUse), `actionType` `{name, description?}` (singular; description from ActionType CR), `status` (catalogStatus), `createdAt`, `registeredAt`, detail adds `whenNotToUse`, `preconditions` |
| Status vocabulary | CRD enum: Active, Invalid, Pending, Deprecated, Archived, Disabled, Superseded |
| Filters (v1) | `status`, `actionType` (server-side, validated); `limit`/`cursor` paging; unknown params = 400 |
| Capabilities | `kubernaut_list_workflows`, `kubernaut_get_workflow` (SAR, like #2604); service accounts rejected |
| Errors | 401 unauthenticated · 403 denied/SA · 404 missing/unknown id (indistinguishable) · 400 invalid request, including any query parameter on the detail route (RFC 7807) · 503 unavailable (fail-closed) |
| Completeness | Records without a resolvable identity are skipped and reported `completeness=partial`; ActionType read failure omits descriptions (logged, never silent) but keeps the page complete |

## 3.1 Known, documented trade-offs (review round 1)

- **Cursor semantics**: the v1 cursor is an opaque offset into a freshly
  re-listed, re-filtered, re-sorted catalog; insertions/deletions between
  pages can shift offsets (duplicate/skip). An offset at or past the end of
  the current catalog (including after a filter change between pages)
  returns an empty success page — paging drift is neither an outage nor a
  malformed request. Keyset paging is a follow-up if the console needs
  churn-stable paging.
- **Scaling**: each read traverses the full catalog through paged Kubernetes
  list calls (500-item pages, more than two calls when the catalog spans
  multiple pages, each response bounded to 16 MiB by the client with
  adaptive-restart on overflow) and pages in memory; the serialized Console
  response is bounded (2 MiB). Neither per-response bound caps the full
  catalog accumulated in memory. A short-TTL cache is the follow-up if the
  catalog grows beyond operator-scale sizes.
- **Audit state for malformed requests**: a 400 invalid-filter read audits
  `result_state: unavailable`, conflation inherited from the #2584 pattern
  (shared state vocabulary has no `invalid` wire state). Documented here
  rather than diverging from the established Console read contract. Likewise,
  a malformed exact-read request (unknown/duplicated query parameter)
  fingerprints as `(id, "")` — the refused query content is intentionally not
  fingerprinted because raw query values are excluded from audit payloads by
  policy; only `result_state` distinguishes it.
- **Limit semantics**: the HTTP surface rejects an explicitly requested
  `limit < 1` (published minimum 1) and `limit > 500`; the service treats a
  zero-value `Filters.Limit` as absent/default because Go zero values cannot
  express an explicit 0 — presence is only knowable at the parse layer.
- **Operator RBAC**: the operator's trustedWorkflowCatalogGrants gives AF
  `remediationworkflows get/list` but not `actiontypes` yet — until that
  operator change lands (tracked with operator#662's capability work),
  production AF serves description-less action types with a logged
  degradation; the E2E fixture grants both.

## 4. Control objectives

- **FedRAMP AU-2/AU-3**: one typed audit event for every authenticated read
  (success, empty, forbidden, not_found, unavailable), actor attribution,
  fingerprint-only payloads.
- **FedRAMP AC-6 / SOC2**: distinct named capability SARs; deny-by-default;
  service-account rejection; no catalog read implied by other rights.
- **FedRAMP SI-10 / OWASP ASVS 5.2 (V5 Validation)**: query parameters
  validated against canonical vocabularies; OpenAPI schema conformance tests
  prove served responses match the versioned contract with
  `additionalProperties: false`.
- **Fail-closed (ASVS 7.5 error handling)**: source failures and authorizer
  failures return state-only unavailable responses, except the documented
  ActionType-dimension degradation (§3.1/§3 completeness row: descriptions
  omitted, logged, page stays complete); a cursor offset at or past the end
  of the current catalog returns an empty success page (paging drift, see
  §3.1); no partial success except the permitted `completeness=partial`
  marker for source records without a resolvable identity; no synthesized
  fields, no existence oracle (authorization precedes id classification on
  detail reads).

## 5. Implemented test additions

| Location | Evidence | Control objective |
|---|---|---|
| `pkg/apifrontend/workflowread/service_2751_test.go` | UT-AF-2751-AUTH-001..005, LIST-001..010, GET-001/002/004/005, AUDIT-001..003 | AC-6, AU-2/AU-3, BR-WORKFLOW-006/007 |
| `pkg/apifrontend/handler/console_workflowread_router_2751_test.go` | IT-AF-2751-ROUTE-001, HTTP-001..007, AUDIT-001 | wiring, wire states, audit |
| `pkg/apifrontend/handler/console_workflowread_openapi_2751_test.go` | IT-AF-2751-OPENAPI-001..004 | SI-10, BR-API-001 |
| `pkg/apifrontend/audit/store_adapter_2751_test.go` | IT-AF-2751-AUDIT (table), UT-AF-2751-AUDIT-UNION-001 | AU-2/AU-3, CC7.2 |
| `cmd/apifrontend/workflowread_wiring_2751_test.go` | IT-AF-2751-WIRING-001..003 | CHECKPOINT W wiring proof |

## 6. Wiring manifest (CHECKPOINT W)

| Component | Production entry point | Wiring code location | IT test |
|---|---|---|---|
| `workflowread.KubernetesSource` | `buildWorkflowReadDeps` from `buildBackendDeps` | `cmd/apifrontend/backend_deps.go` | IT-AF-2751-WIRING-001/002 |
| `workflowread.Service` + `ConsoleWorkflowReadHandler` | `buildRouterConfig` | `cmd/apifrontend/main.go` (`ConsoleWorkflowReadHandler`), `pkg/apifrontend/handler/router.go` (`registerConsoleWorkflowReadRoutes`) | IT-AF-2751-ROUTE-001 |
| Typed audit events | `pkg/apifrontend/audit` union → DataStorage | `store_adapter.go` payload builders + regenerated ogen client | IT-AF-2751-AUDIT |

## 7. Out of scope / follow-ups

- Operator-repo: add `actiontypes` read to AF's trusted workflow-catalog grant
  (descriptions degrade to omitted without it) and the
  `kubernaut_list_workflows`/`kubernaut_get_workflow` capability
  resourceNames on `kubernaut-console-reader` (persona mapping, operator#662).
- E2E against a live cluster rides the existing AF E2E lanes (routes are
  registered behind the same authenticated middleware tier).
