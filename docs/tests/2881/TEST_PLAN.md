# Issue #2881 — Test Plan (IEEE 829-2008 hybrid)

Branch `docs/issue-2881-execution-history-rbac`. BRs: BR-API-021.
Scope: documentation only (generated roles doc footer, hand-written AF RBAC doc) plus one doc-pinning IT. No production code change; enforcement shipped in #2837. Framework: Ginkgo/Gomega. No fuzz/benchmark exceptions applicable.

## Control objectives

| Objective | Tests proving it |
|---|---|
| Doc parity — generated roles doc matches renderer output | UT-INFRA-RBAC-003 (existing, byte-for-byte, CI `lint-go`) |
| Doc pinning — history capability names present in console-roles section, absent from generated matrix | IT-AF-2881-ROLESDOC |

## Integration tests (`cmd/apifrontend/`)

- IT-AF-2881-ROLESDOC [BR-API-021] — `executionhistory_roledoc_2881_test.go`: both history capability names appear in the hand-written `## Operator-rendered console roles` section of `docs/user/ROLES_AND_CAPABILITIES.md` and NOT in the generated matrix section (console SAR capabilities are not MCP tools; same shape as IT-AF-2757-ROLESDOC, which also stays green).

## Rationale for narrow scope

Doc-only change; the capabilities' behavior contracts are already covered by the #2837 suites (`executionhistory_wiring_2833_test.go`, e2e RBAC lane). This issue adds user/operator documentation plus a drift guard for that documentation.
