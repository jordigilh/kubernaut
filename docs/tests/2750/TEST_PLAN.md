# Test Plan: Issue #2750 — Scoped fleet-registry read contract for Console Clusters screen

IEEE 829-2008 hybrid. BR: BR-API-021. Design authority: DD-AF-020, kubernaut-console screen-contracts.md (clusters.list/clusters.detail). Implementation plan: `docs/tests/2750/IMPLEMENTATION_PLAN.md`.

## 1. Scope

Tested: `pkg/apifrontend/clusterread` (projection service), `pkg/apifrontend/handler` (routes, dispatch, state envelopes, audit boundary), `pkg/apifrontend/audit` (typed DS payloads), `cmd/apifrontend` (production wiring incl. `clusterreadRegistry` narrowing and the `clusterread.Authorizer` assertion), `api/apifrontend/openapi/apifrontend-v1.yaml` (paths/schemas), `api/openapi/data-storage-v1.yaml` + regenerated ogen client (audit payload union), `test/infrastructure` (harness-owned capability RBAC), `test/e2e/fleet` (live journey).

Not tested here: operator-repo rendering of the capability names into the console-reader bundle (tracked for the operator repo; backend denial is the fail-closed default), console adapter (kubernaut-console#112, joint validation after both merge).

## 2. Control objectives

| Control | Objective | Proving tests |
|---|---|---|
| FedRAMP AC-4 | Fleet-only information flow; no local fallback | UT-AF-2750-007/008, IT-AF-2750-006, E2E-AF-2750-001 |
| FedRAMP AC-6 | Scoped named capability, SA rejection, deny-by-default | UT-AF-2750-004/005/013, IT-AF-2750-004/005, E2E harness RBAC |
| FedRAMP AU-2/AU-3 | Typed audit events with actor + result state attribution | UT-AF-2750-012/014, UT-AF-2750-012 (audit pkg), IT-AF-2750-001/008 |
| FedRAMP SI-10 | Input validation: malformed cluster ID, parameterless list | UT-AF-2750-011, IT-AF-2750-002/009, E2E-AF-2750-005 |
| SOC2 CC7.2 | Bounded result states distinguishable on the wire | all state-envelope tests |
| OWASP ASVS V4/V5 | Fail-closed authorization, no existence probing, no fallback record | UT-AF-2750-010, IT-AF-2750-008 |

## 3. Scenario coverage (requirements-based)

### Unit (pkg/apifrontend/clusterread — 16 scenarios, 100%)

| ID | Scenario | Result |
|---|---|---|
| UT-AF-2750-001 | Authorized list projects identity + classification + provenance | Pass |
| UT-AF-2750-002 | Absent classification → explicit missing field, never default | Pass |
| UT-AF-2750-003 | Valid empty registry → `empty`, distinct from unavailable | Pass |
| UT-AF-2750-004 | Capability denied → forbidden | Pass |
| UT-AF-2750-005 | Service account rejected (audit carries forbidden) | Pass |
| UT-AF-2750-006 | Authorizer error → unavailable | Pass |
| UT-AF-2750-007 | Nil registry (fleet unwired) → unavailable, no empty/local answer | Pass |
| UT-AF-2750-008 | Registry not ready → unavailable, never partial | Pass |
| UT-AF-2750-009 | Exact detail record with unassessed operational set | Pass |
| UT-AF-2750-010 | Unknown reference → not_found, no fallback | Pass |
| UT-AF-2750-011 | Malformed cluster ID → permanent input defect | Pass |
| UT-AF-2750-012 | Not-ready registry on detail → unavailable (not not_found) | Pass |
| UT-AF-2750-013 | Detail capability denied → forbidden | Pass |
| UT-AF-2750-014 | One typed audit event with final state + attribution | Pass |
| UT-AF-2750-015 | Sanitization: no MCP endpoint/prefix/namespace/UID/labels in any projection | Pass |
| UT-AF-2750-016 | Invalid (overlong) cluster reference audited without the cluster identity so the DS payload stays valid (AU-2/AU-3) | Pass |

### Integration / handler (pkg/apifrontend/handler, audit, cmd/apifrontend)

| ID | Scenario | Result |
|---|---|---|
| IT-AF-2750-001 | Authenticated list dispatch with provenance + single audit event | Pass |
| IT-AF-2750-002 | Query parameter on parameterless list → 400 problem+json | Pass |
| IT-AF-2750-003 | Unauthenticated → 401 before any projection, no audit event | Pass |
| IT-AF-2750-004 | Capability denied → typed 403 envelope + forbidden audit | Pass |
| IT-AF-2750-005 | Service account → typed 403 even when authorizer allows | Pass |
| IT-AF-2750-006 | Unwired registry → typed 503, no items | Pass |
| IT-AF-2750-007 | Served list/detail satisfy the versioned OpenAPI schemas (closed properties) | Pass |
| IT-AF-2750-008 | Unknown detail reference → typed 404, no record leak | Pass |
| IT-AF-2750-009 | Malformed cluster reference → 400 problem+json | Pass |
| IT-AF-2750-010/011 | Router registration + auth middleware tier parity | Pass |
| UT-AF-2750-012 (audit pkg) | Typed DS payloads: sanitization, union validation, null cluster identity | Pass |
| IT-AF-2750-005/006/007 (cmd) | buildRouterConfig serves/fails-closed/gates via backendDeps.FleetClusterRegistry | Pass |

### E2E (test/e2e/fleet — live AF + Keycloak sre-user + real registry)

| ID | Scenario |
|---|---|
| E2E-AF-2750-001 | Authorized list: provenance, registered identities, explicit missing classification, no internal fields |
| E2E-AF-2750-002 | Exact detail with unassessed operational set |
| E2E-AF-2750-003 | Unknown reference → typed 404, no fallback |
| E2E-AF-2750-004 | Unauthenticated → 401 |
| E2E-AF-2750-005 | Parameterless list rejects query parameters |

Joint console-AF validation runs on kubernaut-console feat/112-clusters-page after both PRs merge (owner sequencing).

## 4. Wiring Manifest verification (CHECKPOINT W)

All rows from IMPLEMENTATION_PLAN.md §3 have passing ITs; `clusterread.Service` has production callers in `cmd/apifrontend/main.go` (clusterreadRegistry + buildRouterConfig); no `pkg/` component without a production caller.

## 5. Known gaps / accepted risks

- Operator-repo console-reader bundle does not yet carry the two capability names; harness-owned qualification RBAC (BindConsoleClusterReaderRBAC, applied by the fleet E2E lane bootstrap in `SetupFleetE2EInfrastructure` and by `make bind-fleet-af-rbac`) covers E2E, and unbound production installs fail closed forbidden — the documented default (DD-AF-020 consequences).
- `freshness.state` is always `fresh` on success in this lane (the registry snapshot has no age watermark); `stale` is reserved for a future qualified source. Not-registry-ready maps to `unavailable`, not `stale`.
