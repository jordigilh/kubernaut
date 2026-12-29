# DD-TEST-021: Persistent Demo Keycloak Realm clientScope Body Convergence

- **Issue**: #2956 (BR-PLATFORM-014)
- **Status**: Ratified on the issue
- **Follow-up to**: #2948 (grant/link/role convergence), DD-TEST-020 (demo-lane namespace)
- **Related**: BR-PLATFORM-014, DD-PLATFORM-012 (demo cert/state lifecycle)

## Context & Problem

The #2948 reconciler converges clientScope entries by NAME only: a scope that
already exists live is never updated even when its fixture representation
changed (description, attributes, protocol mappers). A fixture edit to an
existing scope body never reaches a retained realm — the same drift class
#2948 fixed for grants, one subclass over.

A raw fixture-vs-live body diff cannot be used directly: Keycloak's Admin REST
GET returns server-populated/normalized fields the authored fixture does not
carry. Probed live on Keycloak 26.6.4 (`quay.io/keycloak/keycloak:26.6.4`,
realm created from `keycloak-realm-demo.json` via Admin REST), the full noise
surface is:

1. scope-level `id` and per-mapper `id` (server UUIDs);
2. server-added mapper config defaults (e.g. `userinfo.token.claim` on
   audience and usermodel-property mappers) absent from the fixture;
3. `protocolMappers` list reordering.

Nothing else differs across all nine fixture scopes (description, protocol,
attributes, consentRequired, and every fixture-declared mapper field/config
key compare equal).

The issue's assumed write path is **false**: scope-level
`PUT /admin/realms/{realm}/client-scopes/{id}` returns 204 but **silently
ignores `protocolMappers`** (probe: PUT a changed mapper config → GET returns
the old config). Converging mapper bodies requires the protocol-mappers
sub-resource. Verified live:

- `PUT /client-scopes/{id}/protocol-mappers/models/{mapperId}` — updates a
  matched mapper's config, keeps the mapper id stable, preserves
  server-added config keys when the body merges over the live mapper;
- `POST /client-scopes/{id}/protocol-mappers/models` — creates a missing
  mapper (server assigns its id);
- scope-level PUT — updates non-mapper fields (description verified).

## Decision

The reconciler converges existing scopes' BODIES under the same
declared-only, fail-closed discipline as #2948:

**Comparison key set** (determines "drift", immune to the three noise
classes): for each fixture scope present live,

- every fixture-declared top-level field except `protocolMappers` compares
  exactly against live;
- `protocolMappers` compares name-keyed (order-insensitive); per fixture
  mapper, every mapper field except `id` and `config` compares exactly, and
  `config` compares per fixture-declared key (live must contain each key with
  the equal value);
- a fixture mapper absent from live is drift; a live mapper (or config key)
  absent from the fixture is NOT drift — Keycloak's server-side defaults
  govern undeclared state, mirroring #2948's declared-only rule for
  client links and user roles.

**Mutations on divergence** (merged-body semantics: base = live body,
fixture-declared fields overlaid — server-populated state survives):

| Drift | Mutation | Wire |
|---|---|---|
| non-mapper scope field | `UpdateClientScopeBody` | `PUT /client-scopes/{id}` (live body + fixture-declared overlay, live `id` preserved) |
| matched mapper declared field/config | `UpdateScopeMapper` | `PUT /client-scopes/{id}/protocol-mappers/models/{mapperId}` (live mapper + fixture overlay) |
| fixture mapper missing live | `CreateScopeMapper` | `POST /client-scopes/{id}/protocol-mappers/models` (fixture mapper body) |

Anything the plan cannot express, or any rejected mutation, is an error —
the existing fetch → plan → apply → verify pipeline (re-plan must be empty)
already enforces this; body convergence slots into plan/apply unchanged.

## Alternatives considered

1. **Raw body diff + whole-body PUT (the issue's text)** — false-positives on
   the three noise classes; and scope-level PUT ignores mappers, so it
   reports success without converging. Rejected on live evidence.
2. **Fail loudly on any body drift, no convergence** — smaller diff, but
   every setup rerun against a drifted realm blocks the demo until manual
   PVC wipe, contradicting BR-PLATFORM-014's no-manual-intervention
   objective. Rejected (owner, 2026-12-28).
3. **Wipe-and-reimport on any drift** — destroys retained signing keys and
   client secrets the reconciler exists to preserve. Rejected.

## Residuals

- Keycloak-version coupling: the noise inventory and the
  mapper-sub-resource write semantics are 26.6.4 behavior. A Keycloak upgrade
  could change either; the verify re-plan pass fails loudly on any drift it
  cannot re-converge, so an upgrade surfaces as a setup error, never silent
  divergence.
- Live-only mapper config keys (e.g. `userinfo.token.claim`) are never
  removed, even if a fixture edit intended to drop them; declaring the key in
  the fixture is the way to own it.
- Demo/E2E lane only (owner boundary, 2026-12-28): this reconciler and its
  realm are never deployed in a production environment; production
  deployments bring their own OIDC IdP.

## Acceptance

- UT-INFRA-2956-001: stale-forward — live body drift on a non-mapper field,
  a matched mapper's config, and a missing fixture mapper → plan carries the
  three mutation types with merged bodies.
- UT-INFRA-2956-002: representation-noise immunity — live = fixture + ids +
  server-added config keys + reordered mappers → empty plan (the
  false-positive guard).
- UT-INFRA-2956-003: stale-reverse — a live fixture-declared config value
  differing from the fixture → drift detected (subset rule does not mask
  value changes).
- UT-INFRA-2956-004: declared-only — extra live mappers and extra live
  config keys → no mutation.
- IT-INFRA-2956-005: executor applies the three mutation types against the
  fake admin server; request shapes match Keycloak Admin REST (ground truth:
  the live spike capture).
- IT-INFRA-2956-006: a rejected PUT/POST fails loudly naming the scope and
  mapper (fail-closed extension of IT-INFRA-2948-006).
- Wiring unchanged: `reconcilePersistentDemoRealm` → `DeployKeycloakInfra`
  (persistent path) remains the production entry point, covered by
  UT-INFRA-2948-007.
