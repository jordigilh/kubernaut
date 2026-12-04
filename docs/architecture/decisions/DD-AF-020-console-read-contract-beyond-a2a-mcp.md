# DD-AF-020: Console Read Contract Beyond A2A/MCP

- **Status**: Accepted
- **Date**: 2026-12-01
- **Deciders**: Kubernaut AF owners
- **Scope**: API Frontend Console read surface
- **Issues**: #2750 (fleet-registry cluster read, this DD's first implementation), #2751 (workflow catalog read), #2749 (correlation-scoped audit read), #2772 (two-engine policy-context read, DD-AF-021) — the latter reference this DD rather than re-deciding it (per kubernaut-console#40)
- **Related**: DD-AF-018 (policy/scope and managed-resource projections — the precedent this DD generalizes), DD-662/DD-682 (operator-side console role model)

## Context

The kubernaut Console's A2A/MCP contract is investigation-only. Console screens beyond the investigation flow (Clusters, Workflows catalog, Audit/Compliance) are shipped as fixture-backed synthetic presentation (kubernaut-console ADR-012) with no qualified live read. Each screen needs a read-only, permission-scoped, fail-closed backend contract before its live path can land.

DD-AF-018 already established the shape for policy/scope and managed-resource reads: authenticated same-origin `/api/v1/console/*` REST routes, named capability SARs, service-account rejection, bounded state envelopes, typed audit events, and the OpenAPI spec as the single source of truth.

## Decision

Console screens beyond the A2A/MCP investigation contract get **qualified read-only REST projections in API Frontend**, one per screen family, following the DD-AF-018 mechanics without exception:

1. **Routes** live under `/api/v1/console/*` on the existing authenticated console read middleware tier. No new transport, no new ingress.
2. **Authorization** is backend-enforced persona/capability scoping: named capabilities on the `kubernaut.ai/tools` SAR resource (e.g. `kubernaut_list_fleet_clusters`), service accounts rejected, authorizer failures fail closed `unavailable`. The browser's presentation gating is never a security boundary.
3. **Fail-closed typed errors**: bounded `state` envelopes (`forbidden`, `not_found`, `unavailable`) with distinct machine codes per cause; unknown or out-of-scope references never fall back to another record or the list.
4. **Provenance discipline**: every response carries `source`, `observed_at`, `freshness` and `completeness`; missing fields are surfaced explicitly and never coerced to defaults; projections expose only the sanitized fields each screen contract names (screen-contracts.md is the design authority per screen).
5. **Typed audit events** flow through the DataStorage OpenAPI union with bounded result states and request attribution (AU-2/AU-3).
6. **The AF OpenAPI spec is the single source of truth**; the console conforms its adapter to it.
7. **Per-user visibility scoping is out of scope** until the #2600 user delegation study lands; persona-scoped capability grants are the model meanwhile.

## Alternatives Considered

- **Extend the A2A/MCP tool contract for reads**: rejected — investigation-only by design; screens need same-origin REST reads, not agent-tool grants.
- **Read directly from FMC for every screen**: rejected as a blanket rule — AF reads its own sources when it already owns them (e.g. the fleet cluster registry for #2750); FMC/FMC-lanes are added only when the data genuinely lives there (as DD-FLEET-017 did for remote inventory).
- **Console-side aggregation over existing reads**: rejected — screen-contracts.md forbids browser-side inference and fake missing values.

## Consequences

- Each new screen read adds: AF OpenAPI paths/schemas, a narrow projection package, named capabilities (operator-repo role bundle rendering tracked separately), audit payload schemas in the DataStorage spec with regenerated client, and handler/wiring tests per the Wiring Manifest discipline.
- The capability names are the RBAC contract with the operator repo; backend denial is the fail-closed default until bundles render.

## First Implementation (#2750, BR-API-021)

`GET /api/v1/console/clusters` and `GET /api/v1/console/clusters/{clusterID}` project fleet-registry cluster identity (ID) and classification (`environment` label, nullable with explicit `missing_fields`) from AF's own `FleetClusterRegistry`. Identity/classification only; health/provider/version/nodes/last-seen are out of scope and listed as unassessed. Fleet-only topology: an unwired registry fails closed `unavailable`. Capabilities: `kubernaut_list_fleet_clusters` / `kubernaut_get_fleet_cluster`. Console side: kubernaut-console#112 (adapter conforms to the frozen spec).
