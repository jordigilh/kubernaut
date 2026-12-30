# DD-TEST-022: Persona RBAC Binding Lifecycle — Complete, Verified, Drift-Converging

**Status**: Proposed (ratification requested on kubernaut issue 2969)
**Date**: 2026-12-29
**Issue**: kubernaut 2969 (blocks kubernaut-console 339 qualification evidence, v1.6.0-rc)

## Context

The live e2e lane's persona RBAC grants are incomplete during the run and only
become complete at teardown (~100 min in), burning scheduled suites on denial
cascades (console runs 52269367342, 52613349925; every scheduled run since
2026-12-25). Preflight passes at provision time; the suite is denied from its
first journeys.

The harness-owned bind path (`BindAFPersonaRBAC`,
test/infrastructure/fullpipeline_e2e_helm.go) has three confirmed defects:

1. **Partial manifest**: the sre persona contract (`LoadPersonaTools`) grants
   `kubernaut_list_workflows` but not `kubernaut_get_workflow` — a current,
   suite-consumed capability (kubernaut#2751, console #699/DD-662). The
   rendered manifest is structurally incomplete against the capability
   surface the console suite exercises.
2. **Single-probe verification**: after applying, the harness SAR-verifies
   exactly one grant (`sre/kubernaut_investigate`). A partial or drifted
   binding on any other capability is invisible at provision.
3. **No drift convergence**: the bind applies once via `kubectl apply` and
   never re-converges. Anything mutating the bindings mid-run (operator
   re-render on a retained cluster, external apply) goes undetected until
   teardown-time reconciliation.

The roles-only model (kubernaut-operator#682) and the SAR-on-tool-name
authorization shape are settled and out of scope; this decision fixes the
harness binding lifecycle only.

## Requirements

1. The rendered persona RBAC manifest MUST cover every capability the
   console/e2e suites consume for the sre persona, including
   `kubernaut_get_workflow` (granted to sre only, per owner decision
   2026-12-29 — AC-6 least privilege; the console suite consumes it as sre).
2. Provision-time verification MUST SAR-verify the full persona×tool
   contract (every persona in `personaOrder` × every tool in its contract)
   and fail fast naming the first denied persona/capability, instead of
   probing one grant.
3. The bind MUST converge drift: apply with `kubectl auth reconcile`
   (adds missing rules/subjects, replaces roleRef-immutable bindings) — the
   same shape `BindDemoConsoleRBAC` already uses — so a re-run heals a
   partially-bound or externally-clobbered cluster.
4. Persona bindings MUST remain stable for the whole run: the
   provision-time verify is the fail-fast gate; drift introduced after
   provisioning is surfaced by the mid-run can-i probe cell (E2E) rather
   than silently degrading the suite.

## Design

- `LoadPersonaTools` (test/infrastructure/apifrontend_e2e.go): add
  `kubernaut_get_workflow` to the sre list, with an in-code receipt citing
  #2969/#2751. No other persona changes.
- `BindAFPersonaRBAC`: replace `kubectlApplyManifest` with
  `kubectlAuthReconcileManifest` for the persona RBAC manifest.
- `waitForAFPersonaRBAC`: probe the full contract — for each persona in
  `personaOrder`, for each tool in `LoadPersonaTools`, a SubjectAccessReview
  (User `<persona>-user`, Group `<persona>`, verb `use`, group
  `kubernaut.ai`, resource `tools`, name `<tool>`). Success requires ALL
  allowed; failure names the denied persona/tool pair. The existing 60s
  deadline and sleep-or-done cadence are kept.
- Manifest generation (`PersonaToolClusterRolesYAML`) is unchanged; parity
  tests (UT-INFRA-RBAC-002, UT-2492-RBAC-001) continue to pin it and will
  surface the contract addition.

## Acceptance cells (RED pre-fix)

| ID | Tier | Cell | Named defect caught |
|---|---|---|---|
| UT-INFRA-2969-001 | UT | `LoadPersonaTools` sre contains `kubernaut_get_workflow` | partial manifest (suspect b) |
| UT-INFRA-2969-002 | UT | full-contract SAR verification fails fast naming persona+tool on a drifted fixture; passes on complete fixture | single-probe blindness |
| UT-INFRA-2969-003 | UT | bind path invokes `kubectl auth reconcile` (not `apply`) for the persona manifest | no-drift-convergence |
| E2E-INFRA-2969-001 | E2E (CI kind lane) | `BindAFPersonaRBAC` + mid-run can-i probe across the full sre contract; drift injected between bind and probe must either not occur or be surfaced as a named denial | mid-run drift invisibility |

## Probes

- RED receipts for all three UT cells (run pre-fix, quoted in the PR).
- The E2E cell runs in the CI lane on the PR; no local long-lane repro per
  owner decision 2026-12-29.

## Gates

`go build ./...`, `golangci-lint run --timeout=5m`, `make test`, affected
suites (rbac_parity, demo_console_rbac, fleet_static_contract, apifrontend
persona ACL matrix), OCR loop to 0 undispositioned findings.

## Residuals

- The exact mid-run mutator on the retained live cluster (operator
  re-render vs teardown-wired reconciliation) is not pinned by this slice;
  the fail-fast full-contract verification converts any recurrence from a
  29-spec cascade into a named denial at provision. If drift recurs
  post-provision on the live lane, a follow-up issue owns the live-cluster
  mutator hunt with the named-denial evidence this slice produces.

## Alternatives rejected

- **Reconcile-on-drift daemon in the harness**: the harness process exits
  before the suite runs; a daemon cannot survive into the console lane's
  Playwright phase. Declined.
- **Granting `kubernaut_get_workflow` to every `list_workflows` holder**:
  declined by owner decision (AC-6); sre only.
- **Operator-side fix**: the roles-only model is settled
  (kubernaut-operator#682); the binding lifecycle is harness-owned. Out of
  scope.
