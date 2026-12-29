# Test Plan: kubernaut#2956 — clientScope Body Convergence

**Business Requirement**: BR-PLATFORM-014 (demo environment certificate and
state lifecycle — realm convergence without manual intervention)
**Design of record**: DD-TEST-021
**Spike**: live Keycloak 26.6.4 (quay.io/keycloak/keycloak:26.6.4), realm
created from `test/infrastructure/keycloak-realm-demo.json` via Admin REST;
GET/PUT/POST probes captured the server-normalization noise surface and the
mapper-sub-resource write semantics (see DD-TEST-021 Context).

## In Scope

- `planRealmReconciliation` + `liveRealmState`: body comparison key set and
  the three new mutation types (DD-TEST-021 Decision).
- `fetchLiveRealmState`: capture full live scope bodies (the
  `GET /client-scopes` list already returns complete representations).
- `apply`: scope-body PUT, mapper PUT/POST on the protocol-mappers
  sub-resource, in the existing creation → body → links → roles order.
- `describePlan`: renders the new mutations for setup logs and errors.

## Out of Scope

- Wire/user-facing product behavior (demo-lane infrastructure only).
- Removing live-only mapper config keys or extra live mappers (declared-only
  residual, DD-TEST-021).
- New wiring: the production entry point is unchanged.

## Scenario Matrix

| ID | Scenario | Defect caught |
|---|---|---|
| UT-INFRA-2956-001 | Stale-forward: live `roles` scope has a drifted description, a drifted `claim.name` on its matched mapper, and lacks a fixture mapper → plan carries UpdateClientScopeBody + UpdateScopeMapper + CreateScopeMapper with merged bodies | Body drift silently never reaches a retained realm (issue #2956's defect) |
| UT-INFRA-2956-002 | Noise immunity: live = fixture + scope/mapper ids + server-added `userinfo.token.claim` + reordered mapper list → empty plan | Naive body diff false-positives on every setup rerun (the #2948 decline rationale) |
| UT-INFRA-2956-003 | Stale-reverse: live mapper config value differs on a fixture-declared key → drift detected | Subset semantics masking value changes |
| UT-INFRA-2956-004 | Declared-only: live holds extra mappers + extra config keys absent from the fixture → zero mutations | Convergence strips Keycloak defaults (mutates fresh installs) |
| IT-INFRA-2956-005 | Executor authenticates, fetches, plans UT-001's drift, applies: PUT scope body, PUT mapper, POST mapper; fake realm ends converged; wire shapes match the live spike capture | Executor emits wrong wire shapes (scope-level PUT cannot converge mappers — live-verified) |
| IT-INFRA-2956-006 | Fake rejects the mapper PUT → executor fails loudly naming scope + mapper | Fail-open convergence reports success on a stale realm |

## Fixture Ground Truth

The fake admin server's live-scope responses in the IT cells are derived from
the spike's captured `GET /client-scopes` bodies (server ids,
`userinfo.token.claim` additions, mapper reordering included), not
hand-written idealizations — request/response symmetry against the live wire.

## Gates

- `go build ./...`
- `golangci-lint run --timeout=5m` (zero new)
- `go test ./test/infrastructure/... -count=1 -run TestInfrastructure -args -ginkgo.focus='Realm|realm'` — all 2948 cells
  remain green (regression). The suite must be selected with `-run TestInfrastructure` before
  `-ginkgo.focus` filters its specs; a bare `-run 'Realm|realm'` excludes the suite entry point
  itself and returns success having run nothing.
