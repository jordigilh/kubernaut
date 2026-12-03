# Test Plan: Fleet demo CR carries `spec.fleet.scopeCheck.backend`

**Test Plan Identifier**: TP-2758-v1.0
**Feature**: Render the scope-check backend in every fleet-enabled Kubernaut CR this repository authors (demo renderer + checked-in fleet fixture).
**Version**: 1.0
**Created**: 2026-12-03
**Author**: Kubernaut development team
**Status**: Active
**Branch**: `issue-2758-triage`

---

## 1. Introduction

### 1.1 Purpose

Issue #2758: `make setup-fleet-demo-infra` renders a Kubernaut CR the pinned
operator rejects — `spec.fleet.scopeCheck.backend: must not be empty when
fleet.enabled is true — must be one of: fleetmetadatacache, acm` — so the CR
never reconciles past `BYOValidated`. This plan proves the renderer and the
checked-in fixture now carry a `scopeCheck.backend` the pinned operator
(`ad80481c3fb7cd1ea3c9d29c26b3d9a36a360906`) accepts, and that the
non-fleet and fail-closed paths are safe.

### 1.2 Scope

- In scope: `BuildKubernautCRManifest` fleet rendering, the demo wiring path
  (`buildDemoOperatorCROptions` → `operatorFleetOptionsFromDeploy`), and
  `test/fixtures/operator/kubernaut-fleet.yaml`.
- Out of scope: operator-side changes (kubernaut-operator owns the CRD and its
  validation), runtime scope-check behavior (`pkg/fleet`), Helm chart values.

### 1.3 Ground truth

- Pinned operator `ad80481` `internal/resources/validation.go`
  (`validateFleetScopeCheck`): empty backend rejected for fleet-enabled CRs;
  `backend=acm` additionally requires `scopeCheck.acm.endpoint` and
  `scopeCheck.acm.tokenSecretRef`; `backend=fleetmetadatacache` activates FMC
  and requires `scopeCheck.acm` to be omitted.
- Current operator main (post-#647/ADR-068) removed `scopeCheck` from the CRD;
  unknown fields are pruned server-side, so the rendered field is inert there.
- Workaround wire shape from the issue repro: `spec.fleet.scopeCheck.backend:
  fleetmetadatacache`.

## 2. Business requirement

- `BR-PLATFORM-014` (demo/QE environment stability): the fleet demo entry
  point must produce a CR the pinned operator reconciles.

## 3. Test items / scenario matrix

| ID | Scenario | Tier | Expected outcome | Result |
|----|----------|------|------------------|--------|
| UT-2758-001 | Fleet-enabled CR with empty `ScopeBackend` | UT | Defaults to `fleetmetadatacache`; rendered CR carries it | PASS |
| UT-2758-003 | Fleet-enabled CR with `ScopeBackend: acm` | UT | Rejected fail-closed before render (renderer cannot provision `scopeCheck.acm`) | PASS |
| UT-2758-004 | Non-fleet CR | UT | No `spec.fleet` block, no `scopeCheck` substring | PASS |
| UT-2758-DEMO-001 | Demo wiring path (`buildDemoOperatorCROptions`) | UT (wiring chain, in-process) | CR carries `scopeCheck.backend: fleetmetadatacache` | PASS |
| UT-2758-CR-STATIC-001 | Checked-in fleet fixture | UT | Fixture round-trips with `scopeCheck.backend: fleetmetadatacache` | PASS |

## 4. Wiring manifest

| Component | Production entry point | Wiring code location | Test |
|-----------|----------------------|---------------------|------|
| Fleet scopeCheck render | `make setup-fleet-demo-infra` → `BuildKubernautCRManifest` | `test/infrastructure/operator_deployment.go` `applyOperatorCRFeatureOverrides` | UT-2758-DEMO-001 |
| Static fleet fixture | fullpipeline fleet E2E + quickstart user-managed path → `RenderStaticOperatorCRManifest` | `test/fixtures/operator/kubernaut-fleet.yaml` | UT-2758-CR-STATIC-001 |

## 5. Coverage assessment

Requirements-based UT scenario coverage: 5/5 defined in-scope scenarios
passing (100%). Critical scenarios (operator-acceptable CR for every
reachable fleet state; fail-closed acm): 100%. No pending/skipped specs.
UT-2758-002 from round 1 was removed as a behavioral duplicate of
UT-2758-001 — the public API cannot express a non-default explicit backend.

## 6. Notes

- E2E: the live fleet demo journey (`make setup-fleet-demo-infra`) is the
  proving journey for the renderer change; it is environment-gated (Kind,
  LLM credentials) and not run in CI. UT-2758-DEMO-001 covers the in-repo
  wiring chain.
