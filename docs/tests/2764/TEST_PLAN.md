# Test Plan — #2764: Collapse the operator-managed E2E harness's manual AuthWebhook caBundle patch

**Status**: Implemented
**Milestone**: v1.6
**Business Requirements**: BR-E2E-001 (CR readiness and dependencies), follow-up to the operator-side BR-TLS-2759 (kubernaut-operator#701, fixes kubernaut#2759)

## 1. Scope

The operator has converged the AuthWebhook `MutatingWebhookConfiguration`/`ValidatingWebhookConfiguration` `clientConfig.caBundle` entries itself since kubernaut-operator#701: it bootstraps empty entries from the `authwebhook-tls` Secret's verified `ca.crt` (manual and cert-manager TLS modes) and rotates operator-managed entries with a dual-CA overlap. This change removes the harness's stand-in manual patch on the operator-managed lanes and replaces it with a wait-for-convergence that ASSERTS the converged bundle equals the Secret's `ca.crt`.

### In scope (operator-managed lanes)

- `test/infrastructure/operator_deployment.go` — `prepareOperatorCRAndWait` (production harness entry for the FullPipeline qualification and operator-backed demo lanes).
- `operatorRevision` pin bump: `ad80481...` → `26a3ea9...` (kubernaut-operator#701 merge commit) so the pinned source-checkout target converges.
- Demo fleet CR scope-backend selection (#2758): the bumped pin contains kubernaut-operator#647, so the pinned-checkout target must omit `spec.fleet.scopeCheck.backend` (kubectl strict decoding rejects the field on the post-#647 CRD). The RC27 release profile remains the sole pre-#647 target and keeps the backend.

### Out of scope (harness remains the writer)

- `test/infrastructure/authwebhook_e2e.go` and `test/infrastructure/authwebhook_shared.go` keep their kubectl patch: those standalone manifest lanes (notification, effectivenessmonitor, remediationorchestrator-hybrid, workflowexecution-hybrid, authwebhook E2E) deploy AuthWebhook from raw harness manifests with NO kubernaut-operator running; there is nothing to wait for. Verified by absence of any operator deployment/reference in `test/e2e/` and the hybrid lane files.

## 2. Contract

| ID | Requirement |
|----|-------------|
| C1 | After the `authwebhook-tls` Secret exists and the CR is applied, the harness POLLS the operator-owned `<ns>-authwebhook-mutating/validating` configurations until every `clientConfig.caBundle` is non-empty, EQUALS the Secret's `ca.crt` (wrong trust domain fails), AND both configurations carry the operator's `kubernaut.ai/authwebhook-cabundle-revision` annotation — proof of operator authorship, so bundles written by the old harness on a retained cluster never satisfy the gate. |
| C2 | The harness performs NO writes (update/patch) against the webhook configurations on convergence-capable targets; the operator is the only writer. |
| C3 | On convergence timeout, the failure surfaces operator-side diagnostics (controller-manager logs, application events), each collection independently asserted, and names the missing capability (operator image predating kubernaut-operator#701). Every read (Secret + polling) is bounded by the convergence budget; transient non-NotFound read errors poll within the budget like NotFound, and only budget expiry aborts — through the timeout-error and diagnostics path, with the cause naming what actually stalled. Diagnostics run under a separate bounded context so an expired budget never suppresses them. |
| C4 | Published release-profile operator images — none of which contain #701 (verified: rc27/rc32 are behind the #701 merge commit) — keep the legacy harness patch as an explicit fallback (`AuthWebhookCABundleLegacyPatch`, selected for any image in the `quay.io/kubernaut-ai/kubernaut-operator-image` repository). Delete this path once a post-#701 operator release is published and the demo pins are bumped. |

## 3. Precondition evidence

- kubernaut-operator#701 merged to `main` as `26a3ea981dcd88bd787f95c2acada7488a5aac7a` (2026-12-03); `main` is 44 commits ahead of it (contains it).
- CI "Resolve operator source" builds FP/Fleet operator from `main` (or matching release branch): post-#701 for every PR/push run. The `operatorRevision` const only pins local source-checkout runs, so the bump governs dev qualification, not CI.
- `v1.6.0-rc27`/`rc32` release tags do NOT contain #701 (rc32 is 149 commits behind it), so the demo's default RC27 image cannot converge — hence C4.

## 4. Test scenarios (UT — Ginkgo, `test/infrastructure/operator_authwebhook_cabundle_2764_test.go`)

| ID | Scenario | Contract |
|----|----------|----------|
| UT-2764-001 | Configurations not yet created (nil) → not converged | C1 |
| UT-2764-002 | Any webhook bundle still empty (pre-#701 deadlock state) → not converged | C1 |
| UT-2764-003 | A bundle from another trust domain (inter-service CA) → not converged | C1 |
| UT-2764-004 | Every bundle equals the Secret's `ca.crt` with the operator revision annotation → converged | C1 |
| UT-2764-009 | Equal bundles WITHOUT the operator revision annotation (retained-cluster stale harness state) → not converged | C1 |
| UT-2764-005 | Operator (simulated foreign writer) populates bundles + annotation mid-poll → wait succeeds and the harness performs no update/patch actions | C1, C2 |
| UT-2764-006 | Operator never converges → timeout error + both diagnostic collections asserted via a recording collector (invocations recorded, in order: operator logs, then application events) | C3 |
| UT-2764-011 | Parent-context cancellation propagates as `context.Canceled` with ZERO diagnostic collections (only `DeadlineExceeded` is a convergence timeout) | C3 |
| UT-2764-012 | Secret-read budget expiry routes through the timeout diagnostics with a distinct cause naming the Secret read (not misattributing the operator revision); deterministic via a zero convergence budget | C3 |
| UT-2764-013 | Transient webhook-configuration read errors (non-NotFound) poll within the budget like NotFound; only budget expiry aborts, with a cause naming persistent read failures | C3 |
| UT-2764-014 | A caller's own earlier deadline propagates as-is — never misattributed as a convergence timeout, no diagnostics, no pre-#701 misreport | C3 |
| UT-2764-015 | A polling timeout through the PUBLIC wrapper returns convergence diagnostics (budget identity survives the wrapper; Secret-reader seam + unreachable server drive persistent read failures to expiry) | C3 |
| UT-2764-016 | `operatorDeploymentFailure` runs all THREE diagnostic collections (CR status, events, dependencies) under a non-cancelled, deadline-bounded context — recorded at invocation time via the `operatorDeploymentFailureCollector` seam, under a cancelled caller | C3 |
| UT-2764-017 | A first read stalling until the budget expiry retains the CURRENT read error in the timeout cause — not the generic missing-convergence message (deterministic zero-budget construction); an earlier informative error wins when the final read only reports context expiry | C3 |
| UT-2764-007 | Legacy fallback selection: every release-repository image (bare repo, RC27 digest, other release tags, digest overrides) → legacy patch; repository-boundary neighbors (`-image-dev`), localhost/main-built/explicit third-party images → convergence | C4 |
| UT-2764-008 | Legacy fallback behavior: empty bundles are patched from the Secret's `ca.crt` | C4 |
| UT-2764-010 | Legacy fallback propagates an expired read immediately and never patches past its deadline (wrapper bounds caller ctx by the fallback deadline; CodeRabbit #2933 sibling sweep) | C3, C4 |
| UT-2764-018 | Legacy fallback returns its descriptive timeout error whichever clock expires first — a Secret read longer than one poll period (ctx expires before the loop timer) can never surface a bare DeadlineExceeded (CodeRabbit timing correction) | C4 |
| UT-2758-DEMO-003 (updated) | Pinned source-checkout demo CR omits `spec.fleet.scopeCheck.backend` (pin now contains #647) | scope |

## 5. Wiring manifest

| Component | Production entry point | Wiring code location | IT test ID |
|-----------|----------------------|---------------------|-----------|
| `WaitForOperatorAuthWebhookCAConvergence` | `prepareOperatorCRAndWait` → `DeployOperatorManagedApplication` (FP/Fleet qualification + demo) | `test/infrastructure/operator_deployment.go` | `IT-2492-CR-001` |
| `operatorDeploymentFailure` (bounded diagnostics) | every convergence/deploy failure path via `prepareOperatorCRAndWait` + `InstallOperatorBootstrap` | same | `UT-2764-016` + lane diagnostics |
| `ensureOperatorAuthWebhookCABundleLegacy` | same, release-profile demo targets | same | `UT-2764-008` + demo lane |

## 6. Residuals / accepted risks

- **Retained-cluster authorship deadlock (CodeRabbit Major, 2026-12-24)**: the operator stamps `kubernaut.ai/authwebhook-cabundle-revision` only when it writes a bundle entry, so a configuration whose bundles already equal the Secret's `ca.crt` but were written by another writer never satisfies the authorship proof — a permanent gate timeout on that cluster. **Accepted (owner ruling, 2026-12-24)**: kubernaut does not support pre-v1.6 state — no supported lane reaches it (Fleet `FLEET_E2E_REUSE_CLUSTER` skips the gate entirely; FullPipeline recreates its cluster every run) — so the strict gate stands. Backwards compatibility MAY be supported from v1.6 onward in the future; if it is, reassess this gate and the hardening below. Hardening is tracked in kubernaut-operator#722 (stamp ownership annotations on verified matching bundles without rewriting them).
- The legacy fallback's Secret read (`ensureOperatorAuthWebhookCABundleLegacy`) returns a bare error on expiry without operator diagnostics — accepted residual: the pre-#701 lane has no convergence contract and its loop's own expiry is bounded and proven by UT-2764-010.
- Unvalidated dev checkouts (`KUBERNAUT_OPERATOR_ALLOW_NON_PINNED_DEV=true`) and explicit operator image overrides of unknown revision default to the convergence wait; a pre-#701 revision there fails with C3 diagnostics instead of silently patching. Accepted: the contract is operator-owned convergence, and the error names the cause.
- The pre-existing fleet VIP diagnostic spec `IT-FLEET-2502-001/002` is timing-flaky on loaded machines (observed intermittently on this branch's local runs; unrelated to the caBundle change — the suite passes on retry and in CI).
- The legacy release-profile fallback (C4) is temporary debt, removed by the follow-up pin bump once a post-#701 operator release exists. Until then the fallback also covers future release tags that may already contain #701; that is safe (the patch writes the same ca.crt the operator would converge) but freezes rotation authority with the harness — the follow-up bump resolves it.
