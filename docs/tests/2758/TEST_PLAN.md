# Test Plan: Version-aware fleet `scopeCheck.backend` rendering

**Test Plan Identifier**: TP-2758-v1.1
**Feature**: Render `spec.fleet.scopeCheck.backend` only when the target operator still has the field (demo's pinned pre-#647 operator); omit it for post-#647 operators.
**Version**: 1.1 (supersedes v1.0 — CI E2E (fleet) revealed the version split; see §1.4)
**Created**: 2026-12-03
**Author**: Kubernaut development team
**Status**: Active
**Branch**: `issue-2758-triage`

---

## 1. Introduction

### 1.1 Purpose

Issue #2758: `make setup-fleet-demo-infra` renders a Kubernaut CR the pinned
operator rejects — `spec.fleet.scopeCheck.backend: must not be empty when
fleet.enabled is true`. This plan proves the demo CR carries the field for
the operator that requires it, and that every other fleet CR path omits it
for operators that removed it.

### 1.2 Scope

- In scope: `BuildKubernautCRManifest` fleet rendering, the demo wiring path
  (`buildDemoOperatorCROptions` → `operatorFleetOptionsFromDeploy`), and
  `test/fixtures/operator/kubernaut-fleet.yaml` (CI fleet lanes).
- Out of scope: operator-side changes, runtime scope-check behavior
  (`pkg/fleet`), Helm chart values.

### 1.3 Ground truth

- Pinned demo operator `ad80481` (pre-#647) `internal/resources/
  validation.go` `validateFleetScopeCheck`: empty backend rejected for
  fleet-enabled CRs; `backend=acm` additionally requires
  `scopeCheck.acm.endpoint`/`tokenSecretRef`; `fleetmetadatacache` activates
  FMC and requires `scopeCheck.acm` omitted.
- kubernaut-operator#647 (fb8a3f0) removed `spec.fleet.scopeCheck` from the
  CRD; its clean-break test asserts absence. Current operator main (816d59d)
  has no such field.
- **v1.1 evidence (CI run 47121006324, E2E (fleet))**: against the 816d59d
  operator, a CR carrying `spec.fleet.scopeCheck` is rejected by kubectl's
  strict decoding: `unknown field "spec.fleet.scopeCheck"`. The field is
  therefore required by one operator generation and unknown to the next —
  rendering must be version-aware.

### 1.4 Design decision

`OperatorFleetOptions.ScopeBackend` is opt-in: empty renders no
`scopeCheck` key (post-#647 contract, used by CI lanes via the checked-in
fixture and rendered CRs); the demo path sets it explicitly to
`fleetmetadatacache` because its pinned operator (ad80481) requires it.
The demo assignment is annotated to be dropped when `operatorRevision`
moves past fb8a3f0.

## 2. Business requirement

- `BR-PLATFORM-014` (demo/QE environment stability): the fleet demo entry
  point must produce a CR the pinned operator reconciles.

## 3. Test items / scenario matrix

| ID | Scenario | Tier | Expected outcome | Result |
|----|----------|------|------------------|--------|
| UT-2758-001 | Fleet CR with explicit `ScopeBackend: fleetmetadatacache` | UT | Renders `scopeCheck.backend` (pre-#647 operator contract) | PASS |
| UT-2758-002 | Fleet CR with empty `ScopeBackend` | UT | Omits `scopeCheck` entirely (post-#647 operator contract) | PASS |
| UT-2758-003 | Fleet CR with `ScopeBackend: acm` | UT | Rejected fail-closed before render | PASS |
| UT-2758-004 | Non-fleet CR | UT | No `spec.fleet` block, no `scopeCheck` | PASS |
| UT-2758-DEMO-001 | Demo wiring path (`buildDemoOperatorCROptions`, pinned ad80481) | UT (wiring chain, in-process) | CR carries `scopeCheck.backend: fleetmetadatacache` | PASS |
| UT-2758-CR-STATIC-001 | Checked-in fleet fixture (CI lanes, operator main) | UT | Fixture omits `scopeCheck` (strict-decoding safe) | PASS |

## 4. Wiring manifest

| Component | Production entry point | Wiring code location | Test |
|-----------|----------------------|---------------------|------|
| Fleet scopeCheck render (demo, pre-#647 operator) | `make setup-fleet-demo-infra` → `BuildKubernautCRManifest` | `test/infrastructure/demo_operator.go` `buildDemoOperatorCROptions` sets `ScopeBackend`; `applyOperatorCRFeatureOverrides` renders | UT-2758-DEMO-001 |
| Static fleet fixture (CI, post-#647 operator) | fleet E2E lane → `RenderStaticOperatorCRManifest` | `test/fixtures/operator/kubernaut-fleet.yaml` | UT-2758-CR-STATIC-001 |

## 5. Coverage assessment

Requirements-based UT scenario coverage: 6/6 defined in-scope scenarios
passing (100%); critical scenarios (operator-acceptable CR per reachable
fleet state per operator generation; fail-closed acm): 100%. No
pending/skipped specs.

## 6. Notes

- E2E: the live fleet demo journey proves the pinned-operator path; CI's
  E2E (fleet) lane proves the operator-main (post-#647) path end to end —
  the v1.0 strict-decoding failure of that lane is the recorded evidence
  for the omit contract (§1.3).
