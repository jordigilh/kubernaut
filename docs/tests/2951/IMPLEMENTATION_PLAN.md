# Implementation Plan — Issue #2951: Wire apiserver OIDC on the local demo lane + apifrontend `k8s-api` audience

Status: PROPOSED (pending owner ratification on the issue).
Branch: `feat/2951-local-lane-apiserver-oidc` (rebased onto `origin/main` 29a502728).
BR lineage: BR-PLATFORM-014 (demo cert/state lifecycle — no signing-key rotation breakage);
BR-INTERACTIVE (console deny-persona preflight unblock, upstream dependency of kubernaut-console#459/#339/#448).
Audit angle: none — this is test/demo infrastructure; it emits no audit events.

## 1. Problem (probed receipts, verified at 82f2bd47c)

1. **Local hub has no apiserver OIDC.** `setupLocalDemoInfrastructure`
   (`hack/setup-demo-infra/main.go:270-292`) creates the Kind cluster from
   `test/infrastructure/kind-fullpipeline-config.yaml` (no OIDC flags, line 152-153 says
   OIDC is "configured post-deploy by patchAPIServerForOIDC()"), runs
   `SetupOIDCInfrastructure` (`test/infrastructure/oidc_helm.go:42-75`), and never patches
   the apiserver. `patchAPIServerForOIDCConfig` (`test/infrastructure/fleet_e2e.go:3734`)
   is called only from the three fleet/FMC entry points.
2. **Audience mismatch.** Fleet lanes configure `OIDCPatchConfig{ClientID: "k8s-api", ...}`
   (`fleet_e2e.go:1197-1202`, `fleetmetadatacache_e2e.go:96-101/291-296`). The console
   deny-persona preflight's token is minted via the `kubernaut-apifrontend` client's
   password grant, whose `kubernaut-apifrontend-audience` scope yields
   `aud: [kubernaut-console, kubernaut-apifrontend]`
   (`test/infrastructure/keycloak-realm-demo.json:260-291`) — no `k8s-api`, so even with
   OIDC wired, the apiserver rejects the token's audience.
3. **Retained-realm drift (BR-PLATFORM-014 interaction).** The local demo Keycloak is
   persistent (`DeployKeycloakInfra(..., persistent=true)`, `oidc_helm.go:133`); a retained
   realm does **not** re-import an updated realm ConfigMap (`keycloak_e2e.go:386-393`
   comment documents exactly this hazard). Fixing only the JSON fixture leaves every
   existing retained demo realm without the new audience link.

## 2. Design

### 2.1 Local apiserver OIDC patch (reuse, no new machinery)

Add one exported wrapper in `test/infrastructure` (next to `SetupOIDCInfrastructure`):

```go
// PatchLocalDemoAPIServerForOIDC patches the local demo hub's apiserver to trust
// the demo Keycloak's k8s-api-audience JWTs. Reuses patchAPIServerForOIDCConfig.
func PatchLocalDemoAPIServerForOIDC(ctx context.Context, clusterName, kubeconfigPath string, writer io.Writer) error
```

- Builds `OIDCPatchConfig` identical to the fleet contract: issuer
  `https://keycloak:8443/realms/kubernaut-demo`, `ClientID: k8s-api`,
  `UsernameClaim: preferred_username`, `UsernamePrefix: keycloak:` (Keycloak's
  `KC_HOSTNAME` is hardcoded to `https://keycloak:8443`, `keycloak_e2e.go:465-466`, so the
  local issuer URL is byte-identical to the fleet one — no new URL surface).
- Calls `patchAPIServerForOIDCConfig(ctx, clusterName, kubeconfigPath, cfg, idpNamespace, writer)`.
  `idpNamespace` ("idp", `keycloak_e2e.go:59`) is where the real `keycloak` Service lives;
  the kubernaut-system alias is `ExternalName` (no ClusterIP, `buildKeycloakServiceAliasManifest`,
  `fleet_e2e.go:1664-1681`), so it MUST NOT be used as `issuerServiceNamespace`.
- Wired in `setupLocalDemoInfrastructure` immediately after `SetupOIDCInfrastructure`
  (Keycloak is ready then; `DeployKeycloakInfra` waits for readiness), before
  `SetupDemoMonitoringInfrastructure`.
- CA trust: reuses `InterServiceCAPath` — the local demo Keycloak TLS is issued by the
  cert-manager Issuer chained to the same inter-service CA
  (BR-PLATFORM-014 FR-2), and `provisionInterServiceCA` writes that CA to the exact path
  the patch reads (`fullpipeline_e2e_helm.go:376-385`). No new CA material.
- Idempotency/retained-cluster reruns: `apiServerOIDCConfigurationIsCurrent` compares
  flags + issuer ClusterIP + CA PEM, so a re-run on a retained cluster is a no-op unless
  the CA/issuer changed (then it converges, which is the desired BR-PLATFORM-014 behavior).
  Keycloak realm signing keys persist across restarts (BR-PLATFORM-014 success criterion 2),
  so the apiserver's JWKS trust is not broken by this change.

### 2.2 `k8s-api` audience on the apifrontend token path

Owner-directed option A from the issue ("add the k8s-api audience to the apifrontend
client's tokens") — chosen over wiring token-exchange because the preflight already holds
a password-grant token path and exchange would require console-repo changes; REUSE wins.

1. **Fixture:** add `"k8s-api-audience"` to `kubernaut-apifrontend`'s
   `defaultClientScopes` in `test/infrastructure/keycloak-realm-demo.json`. The scope
   already exists (line 315-348) and its mapper uses
   `included.client.audience: k8s-api` — valid because the `k8s-api` client exists
   (bearer-only). Resulting token: `aud: [kubernaut-console, kubernaut-apifrontend, k8s-api]`;
   existing AF/oauth2-proxy validation still sees its own audience (additive, nothing removed).
   The scope's `preferred_username` access-token mapper also guarantees the claim the
   apiserver's `--oidc-username-claim` needs.
2. **Retained-realm reconcile (idempotent, demo lane only):** new helper
   `ensureApifrontendK8sAPIAudience(ctx, kubeconfigPath, writer)` called from
   `SetupOIDCInfrastructure` right after `deployOIDCKeycloak`. It execs `kcadm.sh` in the
   Keycloak pod authenticating with the deployment's `KC_BOOTSTRAP_ADMIN_USERNAME`/
   `KC_BOOTSTRAP_ADMIN_PASSWORD` (`keycloak_e2e.go:456-460`) — with certificate
   verification via a truststore built from the pod's mounted TLS cert (amended
   per CodeRabbit #2954; no `--insecure`) — and: looks up the `k8s-api-audience` client-scope UUID, looks up the
   `kubernaut-apifrontend` client UUID, and issues a bodyless no-merge PUT
   (`kcadm update .../default-client-scopes/{scopeId} -n`, the only verb the
   single-scope endpoint exposes; amended per CodeRabbit #2954) No-op when present; touches no realm keys,
   no clients, no secrets — BR-PLATFORM-014 discipline preserved.
   - Live-probe receipts against the pinned `quay.io/keycloak/keycloak:26.6.4` image
     (fix-batch review, 2026-12-27): the truststore flag is `--trustpass`
     (`--truststorepassword` is rejected); the truststore is NOT persisted into
     `~/.keycloak/kcadm.config`, so every kcadm invocation carries
     `--truststore/--trustpass` per call; `--format csv` output has NO header row
     (with or without `--noquotes`), so the parser must not drop the first row;
     `--format json` output is a pretty-printed array; the `-n` PUT links and
     re-links idempotently.
   - Fallback behavior: fail-closed — a failed lookup, a missing scope, or a failed
     link errors the setup; a present link makes every step a verified no-op.

### 2.3 Alternatives considered

- **Extend `SetupOIDCInfrastructure` itself to patch the apiserver:** rejected — it is
  shared with the fleet path (`prepareFleetIdentity`), which patches with a different
  issuer namespace and would double-patch.
- **Wire RFC 8693 exchange for the preflight (option B in the issue):** rejected — new
  logic in two repos (kubernaut + console) where an additive audience link suffices;
  violates REUSE-first.
- **Token-exchange on the apifrontend client only:** still requires console-side code to
  perform the exchange; same cost as B.

## 3. TDD plan (Ginkgo/Gomega; RED pre-fix receipts required)

| Cell ID | Tier | What it proves | RED pre-fix failure |
|---|---|---|---|
| UT-INFRA-DEMO-OIDC-001 | UT | `keycloakK8sAPIOIDCPatchConfig()` (amended in REFACTOR from `localDemoOIDCPatchConfig`, zero-delta dedup with the fleet/FMC literals) equals the fleet contract (issuer/client-id/claims) | function does not exist (compile RED) |
| UT-INFRA-DEMO-OIDC-002 | UT | realm fixture: `kubernaut-apifrontend.defaultClientScopes` contains `k8s-api-audience`; k8s-api-audience scope mappers unchanged | fixture lacks the scope (assertion RED) |
| UT-INFRA-DEMO-OIDC-003 | UT | kcadm reconcile is check-then-add: builds GET (missing→POST, present→no-op) commands; rejects empty UUIDs | helper does not exist (compile RED) |
| UT-INFRA-DEMO-OIDC-004 | UT | kcadm authenticate-then-lookup command shape uses the bootstrap admin env and the `kubernaut-demo` realm (no injected secrets in code beyond the deployment's own values) | helper does not exist (compile RED) |

Namespace correctness (`idpNamespace`, not the ExternalName alias) is not unit-testable
without new seams; it is proven by the §4 run receipt plus the ground-truth argument
(ExternalName Services have no ClusterIP, `buildKeycloakServiceAliasManifest`,
`fleet_e2e.go:1664-1681`).

Wiring Manifest (CHECKPOINT W):

| Component | Production entry point | Wiring code location | Proof |
|---|---|---|---|
| `PatchLocalDemoAPIServerForOIDC` | `setupLocalDemoInfrastructure` | `hack/setup-demo-infra/main.go` (after `SetupOIDCInfrastructure`) | local lane run receipt (§4) |
| `ensureApifrontendK8sAPIAudience` | `SetupOIDCInfrastructure` | `test/infrastructure/oidc_helm.go` (after `deployOIDCKeycloak`) | UT-INFRA-DEMO-OIDC-003 + run receipt |

Note: the production entry point here IS the demo lane binary; the "IT" tier is the
executed local-lane run in §4 (this repo's convention for demo-infra wiring, cf. #2566).

### 3.1 REFACTOR phase (mandatory, its own commits under green tests)

After GREEN and before the §5 gates: a behavior-identical restructuring pass over what
the batch grew, never mixed into fix commits. Expected targets (named now, re-checked
against what GREEN actually leaves behind):

- `ensureApifrontendK8sAPIAudience` — if the kcadm command assembly accumulates inline
  string building across lookup/link steps, split into named builders
  (authenticate / lookup-scope / lookup-client / link-if-missing), each re-reviewable.
- Any duplication between the new wrapper's config construction and the fleet
  `OIDCPatchConfig` literals (3 sites) — extract a shared builder only if the deltas are
  genuinely zero; otherwise leave the literals (REUSE does not mean forced unification).
- Comment style per line-level economy: decision-first lines, no history prose.

REFACTOR is legitimately N/A (stated with reason) only if GREEN leaves nothing to
improve. Post-refactor validation: `go build ./...`, `go test ./... -run=^$ -timeout=30s`,
grep for stale names.

## 4. Verification (probes, run post-GREEN on the local lane)

1. `go run ./hack/setup-demo-infra -mode=local ...` on a fresh cluster → apiserver
   restarts with OIDC flags; rerun on the retained cluster → "already match; reusing".
2. Retained-cluster audience reconcile: keep a pre-existing realm, re-run setup → token
   minted via `kubernaut-apifrontend` password grant contains `k8s-api` in `aud`
   (decoded JWT receipt).
3. End-to-end deny-persona shape: `kubectl --token=<password-grant token> auth can-i ...`
   against the local hub → authenticated (not `Unauthorized`/audience-rejected);
   authorization outcome is the console preflight's concern, out of scope here.
4. Fleet regression: fleet lanes untouched (no diff in their call sites beyond none);
   `make test` green.

## 5. Gates before PR

`go build ./...`, `golangci-lint run --timeout=5m`, `make test`,
`make lint-test-patterns`, `make lint-tdd-compliance`, `make lint-business-integration`
(all re-run after the REFACTOR commits); then methodology loop: post-implementation line-trace + adversarial review loop, OCR pass
to 0 undispositioned, preemption/fixture passes, push gate, PR (owner merges).

## 6. Residuals / non-goals

- No RBAC bindings for the deny persona — console/operator owned.
- No fleet-lane behavior change of any kind.
- No production service code changes.
