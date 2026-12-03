# Implementation Plan: Issue #2750 — Scoped fleet-registry read contract for Console Clusters screen

Status: APPROVED FOR IMPLEMENTATION (user pre-approved proceeding in issue dispatch)
Date: 2026-12-01
BR: BR-API-021 (new, docs/requirements/12_API_SERVER_SERVICES.md)
Design authority: kubernaut-console docs/design/console/screen-contracts.md (`clusters.list`, `clusters.detail`), implementation-readiness.md; issue #2750 text
Related: kubernaut-console#112 (screen), #2584/#2604 (persona-scoped read pattern), #2751/#2749 (shared DD-AF-020), #2600 (NOT a prerequisite — see D1)

## 1. Preflight summary (confidence inputs)

- AF already serves authenticated, same-origin Console reads through `ConsolePolicyReadHandler` + `policyread.Service` on `/api/v1/console/*` (router.go:183-189, main.go:783-825): SAR named-capability authorization, service-account rejection, fail-closed state envelopes, typed audit events with deferred HTTP-outcome emission, response budget guard. This contract reuses that machinery.
- AF already owns a live fleet cluster registry: `backendDeps.FleetClusterRegistry` (`registry.ClusterRegistry`, built in `buildFleetReaderDeps` when `cfg.Fleet.Enabled && MCPGatewayEndpoint != ""`). `ClusterQuerier` provides `List()/Get()/Ready()`; `ClusterInfo` carries ID, Labels, Namespace (types.go:33-49). MCPEndpoint/ToolPrefix are internal and will NOT be exposed.
- Wire conventions exist: `inventory.State/Freshness/CompletenessState` bounded enums, `ConsoleStateEnvelope` for 403/503, RFC 7807 `ProblemDetail` for 400/401, OpenAPI `api/apifrontend/openapi/apifrontend-v1.yaml`, typed DS audit payloads in `api/openapi/data-storage-v1.yaml` + regenerated ogen client + `audit/store_adapter.go` mapping.
- Console fixture model (feat/112-clusters-page `scope-fixtures.ts`): `ScopeCluster { id, classification? }` — classification optional, missing fields surfaced, never coerced.

## 2. Decisions

**D0 — Console-side coordination (settled with kubernaut-console #112 session, ses_dcc6375d0ffeLBxjJvrsBlcUe7, 2026-12-01).**
Contract shape transmitted and frozen: routes above; snake_case wire naming (existing AF console convention — console adapter maps client-side); envelope adds `source: "fleet-cluster-registry"` provenance string; no paging in first cut (registry snapshot is all-or-nothing: complete or fail-closed unavailable, so no fake totals and no partial state); typed error body is the state envelope `{"state","message","request_id"}` where `state` is the machine code (forbidden / not_found / unavailable); detail `missing_fields` always includes the explicitly-unassessed operational set (provider, kubernetes_version, node_count, last_seen, health). Console maps state→readStatus 1:1 (forbidden→forbidden, not_found→missing, unavailable→unavailable-with-retry).

**D1 — Persona/capability scoping, not per-user visibility (no #2600 dependency).**
Registry identity/classification is fleet-topology data, not per-user data. Authorization follows the #2584/#2604 pattern: named SAR capabilities `kubernaut_list_fleet_clusters` (list) and `kubernaut_get_fleet_cluster` (detail) on the `kubernaut.ai/tools` SAR resource, service accounts rejected, authorizer errors fail closed `unavailable`. User-scoped visibility (delegation study #2600) is explicitly out of scope for this cut.

**D2 — Source is AF's own FleetClusterRegistry, not a new FMC lane.**
FMC's `/api/v1/clusters` is intentionally ID-only (#1651); the registry CRD watch both services consume carries the same identity/labels. A projection over `deps.FleetClusterRegistry` avoids a new FMC route, a new HTTP lane, and keeps the Console read inside AF's existing authorization boundary. When the registry is nil (fleet disabled / gateway endpoint unconfigured) or not `Ready()`, reads fail closed state-only `unavailable` — never local fallback, never an empty list (topology gating).

**D3 — Identity/classification fields only; missing fields explicit.**
List item / detail record: `cluster_id`, `classification` (nullable string from the registry's `environment` label — the codebase's cluster classification convention, BR-PLATFORM-002/BR-FLEET-003 family), `missing_fields` (bounded string array, always includes the out-of-scope operational set on detail: provider, kubernetes_version, node_count, last_seen, health — recorded as explicitly unassessed, never inferred). No MCPEndpoint, ToolPrefix, registration namespace, arbitrary labels, or raw object data. `classification: null` + `missing_fields: ["classification"]` when the label is absent — never a default value.
Envelope: `state`, `observed_at` (projection read time), `freshness { state: fresh|stale, as_of }` (fresh only when registry `Ready()`; a not-ready registry is `unavailable`, not stale — `stale` is reserved for a future qualified age watermark and is never emitted in this cut), `completeness` (complete only on success paths — a not-ready registry fails closed rather than serving partial; the wire never carries `partial` in this cut), `topology: "fleet"`.

**D4 — Routes.**
- `GET /api/v1/console/clusters` — list, no query parameters accepted (any parameter is a 400 invalid filter; there is no filtering dimension in the first cut).
- `GET /api/v1/console/clusters/{clusterID}` — detail; unknown or out-of-scope (registry miss / not ready) reference fails closed typed 404 `not_found` state envelope, never a fallback record.

**D5 — Shared DD-AF-020** ("Console read contract beyond A2A/MCP"), created here, referenced by #2751/#2749 per kubernaut-console#40. Records: Console screens beyond the investigation-only A2A/MCP contract get qualified read-only REST projections in AF behind named SAR capabilities, fail-closed bounded state envelopes, typed audit events, and OpenAPI as single source of truth; no per-user visibility until the #2600 study lands.

**D6 — Audit.**
New AF event types `console.cluster_list_read` / `console.cluster_get_read` with typed payloads in the DS spec (`cluster_id` nullable, bounded to 253 chars and omitted for invalid references so the AU-2/AU-3 record of an adversarial input is never dropped by DS-side validation; `result_state` bounded; `request_id`). No fingerprint field: cluster IDs are public URL references, not opaque secrets. Handler-emitted once per HTTP outcome via the existing `EmitReadAudit` boundary pattern. Catalog: docs/services/apifrontend/security/AUDIT_EVENT_CATALOG.md. Controls: AU-2/AU-3 (attribution), AC-6 (scoped capability), AC-4 (fleet-only information flow), SI-10 (input validation of clusterID), SC-7 boundary; SOC2 CC7.2; OWASP ASVS V4/V5 (access control), V5.3.4 (fail-closed).

**D7 — Business requirement.** New BR-API-021 in 12_API_SERVER_SERVICES.md: the Console Clusters screen requires a permission-scoped, fleet-only registry identity/classification read (list + detail) with explicit freshness/completeness/missing fields and fail-closed semantics; operational health is out of scope.

## 3. Wiring Manifest (CHECKPOINT W)

| Component | Production Entry Point | Wiring Code Location | IT Test ID |
|---|---|---|---|
| `clusterread.Service.ListClusters/GetCluster` | `handler.ConsoleClusterReadHandler` route dispatch | `pkg/apifrontend/handler/console_clusterread.go` (new) | IT-AF-2750-002 (handler router IT) |
| `ConsoleClusterReadHandler` | `cmd/apifrontend` router | `cmd/apifrontend/main.go` buildRouterConfig + `handler/router.go` route registration | IT-AF-2750-003 (router test), IT-AF-2750-005 (main wiring test) |
| `FleetClusterRegistry` → clusterread dependency | `backendDeps.FleetClusterRegistry` accessor into projection deps | `cmd/apifrontend/backend_deps.go` (Backends interface addition) + `main.go` | IT-AF-2750-005 |
| Audit event types/payloads | DataStorage typed union | `api/openapi/data-storage-v1.yaml` + regenerated ogen + `pkg/apifrontend/audit/{audit.go,store_adapter.go}` | UT-AF-2750-006 |
| OpenAPI contract | apifrontend-v1.yaml paths/schemas | `api/apifrontend/openapi/apifrontend-v1.yaml` | UT-AF-2750-007 |

## 4. TDD phases

RED:
- UT clusterread service (Ginkgo, `pkg/apifrontend/clusterread/service_test.go`): SA rejection, capability denial→forbidden, authorizer error→unavailable, nil registry→unavailable (fleet disabled), registry not ready→unavailable, success list (identity+classification), classification label absent→null+missing_fields, unknown clusterID→not_found, no fallback record, no MCPEndpoint/ToolPrefix in payload, missing_fields content on detail, readiness-gated freshness.
- UT handler (router + dispatch + audit boundary + 400 on query params).
- UT audit payloads/store_adapter mapping + DS spec enum.
- IT: router registration (auth middleware tier parity with existing console reads), main wiring (registry plumbed into service; nil-registry fail-closed path at wiring level).
- OpenAPI validation test additions (paths/schemas/responses closed).

GREEN: minimal `clusterread` package (service + types over narrow `RegistrySource` interface), handler, routes, wiring, audit types, spec updates, ogen regeneration.

REFACTOR: reuse the policyread state-response table (`projectionStatus`/`projectionMessage`) rather than duplicating it; the JSON marshal/budget/error-fallback block stays handler-local because the policyread counterpart is a method on a different handler type — extracting a shared free function across both handlers is recorded as follow-up cleanup (it touches the #2584 handler's behavior-preserving surface and deserves its own verified change); validate against the Go anti-pattern checklist.

## 5. Out of scope (guarded by tests where cheap)
Health inference, provider/K8s version/node count/active remediations/last-seen, cross-cluster rollups, writes, per-user visibility (#2600), FMC route changes, operator RBAC bundle rendering (tracked separately for the operator repo — the capability names are the contract).

## 6. Confidence

95%. Risks: (a) registry Ready() semantics vs "partial" completeness — mitigated by mapping not-ready to unavailable (fail-closed) and documenting partial as reserved; (b) ogen regeneration churn in DS client — bounded by regenerating only via `make generate-datastorage-client`; (c) operator-repo role bundles for the new capability names are not in this repo — documented as follow-up, backend denies by default (fail-closed is the safe default state).
