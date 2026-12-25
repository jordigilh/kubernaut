# Test Plan: Version-aware fleet `scopeCheck.backend` rendering

**Test Plan Identifier**: TP-2758-v1.1
**Feature**: Render `spec.fleet.scopeCheck.backend` only when the target operator still has the field (demo's default RC27 release profile, the sole pre-#647 target since the #2764 `operatorRevision` bump past #647); omit it for post-#647 operators.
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
  **#2764 update**: `operatorRevision` is no longer `ad80481` — the pin was
  bumped to the kubernaut-operator#701 merge commit `26a3ea9`, which contains
  #647, so the pinned source checkout now OMITS `scopeCheck` (post-#647
  contract) and only the default RC27 release profile still requires it.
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
`scopeCheck` key (post-#647 contract). The demo path selects the backend
from the operator it will install (`demoFleetScopeBackendForOperator`):
the default RC27 release profile predates #647 and requires the field;
every other target (explicit operator image override, source checkouts —
including the `operatorRevision` pin, which since the #2764 bump contains
#647 — non-pinned dev checkouts, other release versions) omits it,
fail-closed toward the post-#647 CRD.
CI lanes apply the checked-in fixture (no `scopeCheck`) against the
operator built from main.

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
| UT-2758-DEMO-001 | Demo wiring path, default RC27 release profile | UT (wiring chain, in-process) | CR carries `scopeCheck.backend: fleetmetadatacache` | PASS |
| UT-2758-DEMO-002 | Demo wiring path, explicit operator image override | UT (wiring chain, in-process) | CR omits `scopeCheck` (post-#647 contract, fail-closed) | PASS |
| UT-2758-DEMO-003 | Demo wiring path, source checkout pinned to `operatorRevision` (with the mandatory explicit image) | UT (wiring chain, in-process) | CR omits `scopeCheck` — the #2764 pin bump carries kubernaut-operator#647, so the pinned checkout is post-#647 | PASS |
| UT-2758-DEMO-004 | Demo wiring path, source checkout pinned to a post-#647 SHA | UT (wiring chain, in-process) | CR omits `scopeCheck` | PASS |
| UT-2758-DEMO-005 | Demo wiring path, explicit chart override with the default RC27 image | UT (wiring chain, in-process) | CR omits `scopeCheck` — the CRD ships with the chart | PASS |
| UT-2758-DEMO-006 | Demo wiring path, explicit artifacts chart overriding the source checkout | UT (wiring chain, in-process) | CR omits `scopeCheck` — the artifacts chart wins the deployment | PASS |
| UT-2758-DEMO-007 | Demo wiring path, unvalidated non-pinned checkout (`ALLOW_NON_PINNED_DEV=true`) | UT (wiring chain, in-process) | CR omits `scopeCheck` — CRD generation unknown, fail-closed | PASS |
| UT-2758-DEMO-008 | Demo wiring path, both explicit chart paths set over the source checkout | UT (wiring chain, in-process) | CR omits `scopeCheck` — explicit charts win before checkout validation | PASS |
| UT-2758-CR-STATIC-001 | Checked-in fleet fixture (CI lanes, operator main) | UT | Fixture omits `scopeCheck` (strict-decoding safe) | PASS |

## 4. Wiring manifest

| Component | Production entry point | Wiring code location | Test |
|-----------|----------------------|---------------------|------|
| Fleet scopeCheck render (demo, pre-#647 operator) | `make setup-fleet-demo-infra` → `BuildKubernautCRManifest` | `test/infrastructure/demo_operator.go` `buildDemoOperatorCROptions` sets `ScopeBackend`; `applyOperatorCRFeatureOverrides` renders | UT-2758-DEMO-001 |
| Static fleet fixture (CI, post-#647 operator) | fleet E2E lane → `RenderStaticOperatorCRManifest` | `test/fixtures/operator/kubernaut-fleet.yaml` | UT-2758-CR-STATIC-001 |

## 5. Coverage assessment

Rendering/fixture scenarios: 13/13 defined in-scope scenarios passing (100%)
— the five renderer/fixture contracts above plus the eight demo wiring
scenarios (UT-2758-DEMO-001 through 008). These specs prove rendering and
fixture behavior — the field is rendered, omitted, or rejected exactly as
each operator-generation contract specifies — not operator acceptance,
which only the live journeys in §6 can prove. Critical scenarios
(fail-closed acm; strict-decoding-safe omission): 100%. No pending/skipped
specs.

## 6. Notes

- The live Kind fleet demo journey (`make setup-fleet-demo-infra`) has NOT
  been run for this revision — the pinned-operator path is proven by the
  in-process wiring scenarios (UT-2758-DEMO-001/003), not live evidence.
- CI's earlier E2E (fleet) strict-decoding failure (run 47121006324) is
  recorded evidence for the omission contract (§1.3), not passing
  end-to-end evidence for this revision; the re-run of that lane against
  this revision is the proving journey for the operator-main path.
