# Issue #2886 — Test Plan (IEEE 829-2008 hybrid)

Branch `docs/issue-2886-live-executionread-rbac`. BRs: BR-API-021.
Scope: documentation only (generated roles doc footer, AF RBAC doc note extension) plus one doc-pinning IT. No production code change; enforcement shipped in #2766. Framework: Ginkgo/Gomega. No fuzz/benchmark exceptions applicable.

## Control objectives

| Objective | Tests proving it |
|---|---|
| Doc parity — generated roles doc matches renderer output | UT-INFRA-RBAC-003 (existing, byte-for-byte, CI `lint-go`) |
| Doc pinning — live capability names + harness role + subresource wording present in console-roles section, absent from generated matrix | IT-AF-2886-ROLESDOC |

## Integration tests (`cmd/apifrontend/`)

- IT-AF-2886-ROLESDOC [BR-API-021] — `executionread_roledoc_2886_test.go`: the console-roles section of `docs/user/ROLES_AND_CAPABILITIES.md` contains both live capability names, the test-only `kubernaut-console-execution-reader` role name, and the "verification subresource" wording; the generated matrix prefix contains none of them. RED drivers are the harness-role name and the subresource wording — the capability names themselves already appear in the #2881 history paragraph as the split contrast, so they are presence pins, not RED drivers. Sibling specs IT-AF-2757-ROLESDOC and IT-AF-2881-ROLESDOC stay green (marker-sliced assertions are insertion-safe).

## BR tag rationale

BR-API-021 pins the documented API capability contract, matching the IT-AF-2881-ROLESDOC precedent. The #2766 wiring tests (`executionread_wiring_2766_test.go`) tag BR-CRD-001 because they prove CRD wiring; this spec pins documentation, not wiring.

## Accepted duplication

The live capability pair appears in both the #2881 history paragraph (as the split contrast) and the new #2886 paragraph (as the subject). The new paragraph's split reference is name-free ("the audit-reconstructed history pair above") to keep the section readable.

## Rationale for narrow scope

Doc-only change; the capabilities' behavior contracts are already covered by the #2766 suites (`executionread_wiring_2766_test.go`) and e2e RBAC lane. This issue adds user/operator documentation plus a drift guard for that documentation.
