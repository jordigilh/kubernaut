# BR-PLATFORM-014: Demo Environment Certificate and State Lifecycle

**Business Requirement ID**: BR-PLATFORM-014
**Category**: Platform
**Priority**: P2
**Target Version**: V1.5
**Status**: Approved
**Date**: 2026-08-31; amended 2026-11-04

---

## Business Need

### Problem Statement

The operator-backed fleet demo/QE environment (`test/e2e/fleet/suite_test.go` -> `provisionFleetCoreInfra`)
is meant to run for days at a time so QE can exercise the full fleet stack against a stable
cluster. Two compounding gaps made it fragile instead:

1. **No certificate renewal.** `ensureKeycloakTLSFromChartCA` (`test/infrastructure/fullpipeline_e2e_helm.go`)
   signs Keycloak's TLS leaf certificate with a hardcoded 24-hour validity, once, at cluster
   bring-up. Nothing re-signs it afterward. Fine for a CI E2E run that lives 15-40 minutes; fatal
   for a demo cluster kept alive for days.
2. **No state persistence.** `deployKeycloakInNamespace` (`test/infrastructure/keycloak_e2e.go`)
   runs Keycloak in `start-dev` mode with the default `dev-file` H2 database and no
   `PersistentVolumeClaim`. Every pod restart -- whether from the cert expiring, a crash, a node
   drain, or an upgrade -- wipes Keycloak's in-container database, regenerating fresh realm
   signing keys, client secrets, and users. This cascades into every service that trusts a
   Keycloak-issued token (e.g. the Envoy AI Gateway's cached JWKS) reporting `401 Unauthorized`
   until manually fixed.

Confirmed in production incident: the 24-hour cert expired, the pod restarted to pick up a
manually-issued replacement, Keycloak's signing keys churned, and the Envoy AI Gateway started
rejecting every token until its own deployment was manually restarted too.

### Business Impact

Manual intervention (re-issuing certs, restarting gateways) every time a demo/QE cluster's
Keycloak pod restarts blocks QE testing, wastes engineering time on a problem that should be
solved once, and makes the demo environment untrustworthy as a stand-in for how the fleet stack
behaves in a long-lived deployment.

---

## Business Objective

The fleet demo/QE environment's TLS material and stateful services MUST survive routine pod
restarts (certificate rotation, crash, node drain, upgrade) without manual intervention or
environment rebuild -- scoped strictly to the demo entry point, with zero behavior change for the
short-lived FMC and Ginkgo "fleet"/"fullpipeline" E2E test suites, which intentionally remain
ephemeral.

### Success Criteria

1. Keycloak's TLS certificate in the demo environment auto-renews via `cert-manager` well before
   expiry, with no manual re-signing step.
2. Keycloak's realm state (signing keys, imported realm, client secrets) survives a pod restart
   in the demo environment via persistent storage.
3. When cert-manager renews Keycloak's certificate, the Keycloak deployment automatically picks
   up the new certificate (via `stakater/Reloader`) without an engineer manually triggering a
   restart.
4. Because Keycloak's signing keys no longer churn on restart (success criterion 2), dependent
   services' cached JWKS (e.g. the Envoy AI Gateway) remain valid across a Keycloak restart
   without needing their own restart.
5. The long-lived demo's monitoring CA remains stable for at least one year, while hub and spoke
   monitoring TLS leaves are issued independently by cert-manager with 90-day validity and renew
   before expiry; no one-time copied leaf Secret is relied on for continued operation.
6. Monitoring trust projections and mounted TLS consumers remain ready after a certificate renewal,
   without manual workload restarts; static `web-config.yml` data is kept in a dedicated Secret
   separate from cert-manager's renewable `monitoring-tls` Secret.
7. The demo DataStorage signing certificate is renewed by cert-manager as an RSA-2048 certificate
   with a one-year validity and 30-day renewal window. Key rotation is explicit and automatic, and
   DataStorage restarts to load the renewed startup-time signer without manual intervention.
8. The short-lived FMC and Ginkgo "fleet"/"fullpipeline" E2E suites are unaffected: same
   ephemeral Keycloak, same ad hoc 24-hour chart-CA-signed certificate, zero added dependencies or
   startup time. The ad hoc monitoring TLS CA and leaf these suites generate now default to a
   30-day validity (`DefaultMonitoringTLSValidity`) with a `-monitoring-tls-validity` override on
   `setup-demo-infra`, so long-lived documentation-as-record demo lanes keep AlertManager TLS
   triage working (kubernaut-console #310).

---

## Upgrade path for retained demo realms (#2945)

Retained demos keep realm state on the `keycloak-data` PVC (FR-1), and Keycloak
starts with `--import-realm` strategy `IGNORE_EXISTING`: an existing realm is
never re-imported. Realm-fixture changes therefore do NOT reach a demo
initialized from an older fixture — e.g. #2941's `offline_access` client scope,
console grant, and user realm roles are absent from a pre-#2945 realm, and with
the operator's oauth2-proxy requesting that scope (kubernaut-operator#725),
console login on the stale realm fails with `invalid_scope`.

**Supported remediation today (state loss)**: delete the `keycloak-data` PVC
and the Keycloak deployment, then re-run setup so the current fixture is
imported fresh. Fixture-defined state — clients and their secrets (including
the console client secret) — is restored verbatim by the import; what is lost
is custom realm state and Keycloak's **regenerated signing keys** — dependent
services' cached JWKS go stale until they re-fetch (restart them or allow
their JWKS refresh window), and any external references to the old realm
state must be re-provisioned.

**Automated in-place reconciliation (implemented, #2948)**: the persistent
demo path (`DeployKeycloakInfra` with `persistent=true`) now reconciles the
live realm to the authored fixture on every setup rerun, after Keycloak is
ready, over the Keycloak Admin REST API (same TLS-aware NodePort lane as the
readiness check). Reconciled state classes: `clientScopes` entries converge
by NAME (created from the fixture JSON when missing; body drift tracked in
#2956); per-client `defaultClientScopes`/`optionalClientScopes` links and
per-user `realmRoles` converge to exact set equality for fields the fixture
DECLARES — so both stale-forward (pre-#2945 realm missing `offline_access`)
and stale-reverse (fixture revert) converge, while fixture entries that
declare no scope lists (e.g. `k8s-api`) keep Keycloak's import-time
defaults untouched. All other retained state (signing keys, client secrets,
user credentials, groups) is untouched; drift the reconciler cannot express
(missing live client, user, or realm role) or a rejected mutation fails the
setup run loudly rather than silently skipping. The ephemeral FMC and
Ginkgo lanes never reconcile (fresh import every run). Fresh installations
are unaffected.

---

## Functional Requirements

- **FR-1 (Persistence)**: `DeployKeycloakInfra`/`deployKeycloakInNamespace` gain a `persistent
  bool` parameter. When `true`, a `PersistentVolumeClaim` is mounted at Keycloak's `dev-file` H2
  database path so realm state survives pod restarts. When `false` (the FMC and Ginkgo suites'
  existing behavior), the manifest is unchanged.
- **FR-2 (Auto-renewing certificate)**: In the demo path only, Keycloak's TLS certificate is
  issued by a namespaced `cert-manager` `Issuer` (type `ca`, chained to the same inter-service CA
  every other service already trusts) instead of the one-shot ad hoc leaf cert, so cert-manager
  renews it automatically ahead of expiry.
- **FR-3 (Automatic reload)**: The demo path installs `stakater/Reloader` and annotates the
  Keycloak Deployment so a certificate renewal triggers an automatic rolling restart, with no
  engineer intervention.
- **FR-4 (Scoping)**: All new behavior (FR-1 through FR-3) is gated on the existing
   `keycloakNamespace != namespace` signal in `provisionFleetCoreInfra`
   (`test/infrastructure/fleet_e2e.go`), which already distinguishes the demo entry point from the
   FMC and Ginkgo suites' shared-namespace, short-lived Keycloak deployments.
- **FR-5 (Monitoring certificate lifecycle)**: In the long-lived operator-backed demo only, a
   stable demo monitoring CA is made available in both hub and spoke clusters. cert-manager issues
   independent `monitoring-tls` leaves in each cluster with 90-day validity and a renewal window;
   ongoing operation MUST NOT depend on copying the hub leaf Secret to the spoke. `monitoring-ca`,
   `monitoring-client-ca`, and host-side monitoring trust files remain projections of the shared CA.
- **FR-6 (Monitoring reload)**: Monitoring workloads that consume the managed TLS or CA material
   MUST reload or roll out automatically when cert-manager renews it. Managed Prometheus SHOULD use
   its native configuration reload behavior; direct AlertManager, Thanos, and effectiveness-monitor
   consumers MUST use an explicit supported reload mechanism.
- **FR-7 (DataStorage signing certificate lifecycle)**: Before the operator reconciles the demo
   DataStorage workload, the demo MUST create a cert-manager-owned `datastorage-signing-cert`
   containing an RSA-2048 certificate with one-year validity, 30-day `renewBefore`, and explicit
   `rotationPolicy: Always`, and configure the operator's
   `spec.dataStorage.audit.signingCertificate.secretName` to reference it. Because DataStorage
   loads the signer during startup, the operator's non-sensitive signing-material revision MUST
   trigger a controlled DataStorage workload restart on Secret rotation.
- **FR-8 (Amended scope)**: FR-5 through FR-7 apply only to the long-lived operator-backed demo
   entry point. They MUST NOT add cert-manager, Reloader, or certificate lifecycle behavior to the
   short-lived FMC or Ginkgo "fleet"/"fullpipeline" suites.

---

## Non-Goals

- Does not change certificate lifecycle for the short-lived FMC or Ginkgo "fleet"/"fullpipeline"
  E2E suites -- their Keycloak deployments remain ephemeral by design.
- Does not add production-grade external-DB backing for Keycloak (e.g. `KC_DB=postgres`) -- a
  `PersistentVolumeClaim` under the existing `dev-file` H2 mode is sufficient for a single-replica
  demo environment.
- Does not introduce a general-purpose secret-rotation framework -- this is scoped to Keycloak,
  monitoring, and DataStorage certificates in the demo environment specifically.
- Does not rotate the stable monitoring CA as part of this issue; CA root rotation and its
  cross-cluster distribution are a separate lifecycle event.
- Does not change the production operator's ownership contract for DataStorage certificates.
- Does not provide historical certificate archiving or guarantee external verification of old
  DataStorage export signatures after `rotationPolicy: Always` rotates the signing key.

---

## FedRAMP / NIST 800-53 Control Mapping

This BR governs test/demo infrastructure lifecycle, not a production audit or access-control
capability, so no SOC2/FedRAMP control mapping applies (see AGENTS.md's Business Requirements
Mandate: control mapping is required for audit-emitting production services, not local E2E/demo
tooling).

---

## Related Decisions

- **Root cause incident**: manual Keycloak cert expiry + signing-key churn resolved by hand on the
  running `~/tmp/hub.yaml` demo cluster; this BR codifies the permanent fix.
- **Reuses**: `test/infrastructure/datastorage.go`'s existing `InstallCertManager`/
   `WaitForCertManagerReady` helpers (already validated by
   `test/e2e/datastorage/05_soc2_compliance_test.go`), and `ApplyCertManagerIssuer`'s retry/backoff
   pattern for webhook-propagation races.
- **Approved design**: [DD-PLATFORM-012](../architecture/decisions/DD-PLATFORM-012-long-lived-demo-certificate-lifecycle.md)
  records the demo-only cert-manager, trust, and reload architecture for Issue #2602.

---

**Document Status**: ✅ Approved (amended 2026-11-04 for Issue #2602)
**Priority**: P2 -- unblocks reliable, long-lived QE testing against the fleet demo environment
without recurring manual intervention.
