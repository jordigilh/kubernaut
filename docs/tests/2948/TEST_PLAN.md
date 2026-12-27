# Test Plan: kubernaut#2948 — Persistent Demo Keycloak Realm Grant Reconciliation

## 1. Introduction

### 1.1 Purpose

Defines the test contract for reconciling the live `kubernaut-demo` realm's
client-scope grants and user realm roles against the authored fixture
(`test/infrastructure/keycloak-realm-demo.json`) on persistent-demo rerun
(BR-PLATFORM-014, Issue #2948): `--import-realm` runs `IGNORE_EXISTING`, so a
retained realm never sees fixture changes, and a pre-#2945 realm keeps failing
console login with `invalid_scope` once the operator's oauth2-proxy requests
`offline_access` (kubernaut-operator#725).

### 1.2 Objectives

1. **Stale-forward converges**: a live realm missing a fixture clientScope
   entry, a client scope link, or a user realm role gains it on rerun — without
   PVC wipe, preserving signing keys and client secrets.
2. **Stale-reverse converges**: a live realm holding a grant a DECLARED
   fixture list no longer contains loses it on rerun (exact set equality for
   declared fields, both directions). Fields a fixture entry does not declare
   (e.g. `k8s-api` declares no scope lists) keep Keycloak's import-time
   defaults and are never mutated — otherwise fresh installs would drift.
3. **Fail loudly, never silently**: a fixture client or user missing from the
   live realm, or a fixture realm role missing from the live realm's role list,
   is an error — never a silent skip (lane strictness is not weakened).
4. **Idempotence**: a converged realm yields an empty plan; a second run is a
   no-op.
5. **Wiring**: the reconciliation runs only on the persistent demo path, after
   Keycloak is ready.

### 1.3 Success Metrics

- All in-scope scenarios pass; the reconciler touches only the three bounded
  state classes (clientScope entries, client scope links, user realm roles).

## 2. References

### 2.1 Authority

- `docs/requirements/BR-PLATFORM-014-demo-environment-cert-lifecycle.md` —
  FR-1 (persistence), #2945 upgrade-path section (this issue closes the
  "automated in-place reconciliation" gap named there)
- `test/infrastructure/keycloak-realm-demo.json` — fixture of record
- `test/infrastructure/keycloak_realm_scopes_test.go` — UT-INFRA-2941-001..004
  fixture-contract cells this plan's live-side cells pair with
- Issue #2948 (problem statement, evidence requirement)

### 2.2 Mechanism decision (owner-approved option, amended)

Owner approved "kcadm targeted reconcile both directions". Implementation uses
the Keycloak Admin REST API over the NodePort host port with the TLS-aware
client instead of in-pod `kcadm.sh`: `waitForKeycloakReady` and
`GetKeycloakPasswordToken` already prove this exact lane live (HTTPS +
`localhost` SAN + inter-service CA trust), while kcadm's in-pod TLS trust path
is unprobed. Admin auth is the password grant on the `master` realm with the
deployment's bootstrap admin credentials. Reconciliation semantics (targeted,
both directions, preserve PVC state) are unchanged from the approved option.

### 2.3 Cross-References

- kubernaut-operator#723/#725 — proxy-side `offline_access` scope request
- Nightly 51549313456 — original mid-run expiry
- PR #2945 — the fixture grant this reconciler carries to retained realms

## 3. Risks & Mitigations

| Risk | Mitigation |
|------|------------|
| Reconciler over-reaches and mutates state BR-PLATFORM-014 protects (secrets, keys, groups) | Plan is computed as an exact diff over three bounded state classes; the executor applies only plan mutations — no PUT of whole client/user representations |
| Drift the diff cannot express (missing live client/user/role) is skipped | These are hard errors (fail-closed), not silent skips |
| Executor half-applies (partial failure) | Post-apply re-fetch verifies convergence; any residual drift fails loudly |
| Live realm slow to reflect admin writes | Post-apply verification is a single re-fetch: the executor re-reads the live realm once and any residual drift fails the run loudly; there is no retry loop, so a transient propagation delay surfaces as a setup error (rerunning setup re-plans from fresh live state) |

## 4. Scope

**In scope (reconciled):**
1. `clientScopes` entries — converge by NAME: created from the full fixture
   JSON when missing from the live realm. Bodies of existing entries are not
   diffed (tracked in #2956).
2. Per-client `defaultClientScopes` / `optionalClientScopes` links — exact set
   equality, but only for fields the fixture entry DECLARES (nil = leave
   Keycloak's import defaults alone; declared-empty = converge to empty).
3. Per-user `realmRoles` mappings — exact set equality for declared lists.

**Out of scope (deliberately untouched):** realm signing keys, client secrets,
user credentials, groups, client attributes/redirect URIs, and everything the
ephemeral lanes do (`persistent=false` never reconciles).

## 5. Test Scenarios

### 5.1 Unit (pure plan logic) — `test/infrastructure/keycloak_realm_reconcile_test.go`

| ID | Scenario | Discriminating defect |
|----|----------|----------------------|
| UT-INFRA-2948-001 | Stale-forward: live realm lacks the `offline_access` clientScope entry, the console client's `offline_access` optional link, and users' `offline_access` role → plan creates the scope, links it, adds the roles | Pre-#2945 retained realm keeps `invalid_scope` at console login (issue #2948's primary failure mode) |
| UT-INFRA-2948-002 | Stale-reverse: live realm has a grant the fixture does not declare (`offline_access` linked as a default scope on a fixture client lacking it) → plan unlinks it | Retained realm keeps extra grants after a fixture revert |
| UT-INFRA-2948-003 | Converged realm → empty plan (idempotent rerun) | Rerun churn: repeated mutations on an already-correct realm |
| UT-INFRA-2948-004 | Fixture client or user missing from live realm → error naming it | Silent skip hides a broken retained realm |
| UT-INFRA-2948-008 | Client whose fixture entry declares no scope lists → zero mutations, even when live holds Keycloak-assigned defaults | Exact-set equality strips realm-default scopes from list-less clients (k8s-api), mutating fresh installs |

### 5.2 Integration (executor against an httptest fake Keycloak Admin API)

| ID | Scenario | Discriminating defect |
|----|----------|----------------------|
| IT-INFRA-2948-005 | Executor authenticates (master password grant), fetches live state, applies UT-001's plan, and the fake realm ends converged; request shapes match Keycloak Admin REST (request/response symmetry) | Executor emits wrong wire shapes (link/PUT vs POST, wrong path segments) |
| IT-INFRA-2948-006 | Post-apply drift persists (fake rejects an unlink) → executor fails loudly | Fail-open reconciliation reports success while the realm stays stale |

### 5.3 Wiring (CHECKPOINT W, source-assertion precedent UT-INFRA-2934-002)

| ID | Scenario | Discriminating defect |
|----|----------|----------------------|
| UT-INFRA-2948-007 | `DeployKeycloakInfra` calls the reconciler gated on `persistent`, after `waitForKeycloakReady` | Reconciler exists but no production entry point invokes it (stale realm persists) |

### 5.4 Coverage Assessment

In-scope scenarios: 8 defined, 8 covered by cells below (100%). Critical
scenarios (001, 004, 006, 008 — the invalid_scope failure mode, fail-closed
drift, fail-closed apply, fresh-install preservation) are all covered. The live-cluster evidence run (merge-base
realm re-provisioned, console login surviving past the 60-min token) is the
issue's acceptance demonstration and runs on the demo lane; it is not
reproducible in CI, consistent with BR-PLATFORM-014's demo-only scope.

## 6. Gates

- `go build ./...`
- `golangci-lint run --timeout=5m`
- `go test ./test/infrastructure/...` (Ginkgo suite)
- `make lint-test-patterns`, `make lint-tdd-compliance`
