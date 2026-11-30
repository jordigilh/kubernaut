# Test Plan: Agent-Internal Triage Tools Not User-Grantable (#2734)

> **Template Version**: 2.0 — Hybrid IEEE 829-2008 + Kubernaut

**Test Plan Identifier**: TP-2734-v1
**Feature**: Exempt the AF agent's four internal triage tools (`kubectl_get`, `kubectl_list`, `kubectl_list_events`, `list_clusters`) from the per-user ADK RBAC guard and remove them from every user-grantable surface.
**Version**: 1.0
**Created**: 2026-11-29
**Author**: Kubernaut Platform
**Status**: Active
**Branch**: `security/2734-internal-triage-tools`

---

## 1. Introduction

### 1.1 Purpose

Issue #2734: the ADK `BeforeToolCallback` RBAC guard (`newRBACGuard`, `pkg/apifrontend/agent/root.go`) checks every tool call via SubjectAccessReview as the logged-in user, including the agent's internal kubectl calls. Kubernaut is not a frontend to Kubernetes; the four triage tools are the AF agent's internal instruments and must not be user-grantable. Authorizing `kubernaut_investigate` authorizes the agent's evidence gathering as a whole. The tools already execute as AF's ServiceAccount with read-only verbs.

### 1.2 Approach

Exempt the four tools from the per-user per-tool SAR check, via an explicit `InternalTriageTools` set kept next to the guard; the guard authorizes them via the acting user's `kubernaut_investigate` grant (fail-closed + audited when missing). Identity resolution and the console-access gate (#1919) are unchanged and still fail-closed; audit attribution of tool executions to the acting user (after-tool callback, BR-INTERACTIVE-003) is unchanged. Remove the four from the persona RBAC contract (`LoadPersonaTools`), the demo fixture (`test/fixtures/demo/rbac/persona-tool-roles.yaml`), and re-point the harness SAR wait probe at a grantable tool.

### 1.3 Control objectives

| Control | Objective proven |
|---|---|
| FedRAMP AC-6 | Internal triage tools carry no user grants; per-user RBAC still gates every user-grantable tool |
| FedRAMP AU-12 / AU-3 | Console-access denials for exempt tools are still audited with acting-user attribution; missing-identity denials are audited with an empty user ID and reason `no_identity_in_context`; allowed internal calls emit no spurious denial events; tool-execution audit attribution to the acting user is unchanged |
| SOC2 CC7.2 | Reconstruction of an investigation journey (including internal evidence gathering) remains possible from audit traces |
| OWASP ASVS 4.1/4.2 (access control) | Deny-by-default holds for user-facing capabilities; the exemption is an explicit, enumerated set, not a blanket bypass |

## 2. Scope

**Business requirements**: BR-INTERACTIVE-002 (user-scoped RBAC — amended), BR-INTERACTIVE-003 (audit attribution — must not regress).

**In scope**: `newRBACGuard` exemption; `InternalTriageTools` set; persona contract, demo fixture, harness SAR probe, A2A denial E2Es, pinning tests (`TC-A-RBAC-01d/01e`, `UT-INFRA-RBAC-002` consumers).

**Out of scope**: KA's own `kubectl_get_by_name` tools (separate surface, fleet overlay-governed); MCP bridge (the four were already excluded); the rbacdocs parity generator on branch `docs/roles-capability-matrix` (PR #2727 — name-parity only, coordinated by that branch's parity check).

## 3. Test items and scenario matrix

| Scenario | ID | Tier | Expected behavior |
|---|---|---|---|
| Each internal triage tool allowed for a kubernaut_investigate holder without per-tool grants, no spurious audit | UT-AF-2734-001 | UT | guard returns nil result; zero denial events |
| Internal triage tool denied without kubernaut_investigate | UT-AF-2734-006 | UT | forbidden error + `EventAuthAccessDenied` (reason `no_investigate_grant`, acting-user attribution) |
| Exemption still requires identity (fail-closed, audited) | UT-AF-2734-002 | UT | unauthorized error + `EventAuthAccessDenied` (reason `no_identity_in_context`) |
| Exemption still enforces console-access gate | UT-AF-2734-003 | UT | console denial + audit with user attribution |
| Non-internal tool still requires per-user grant | UT-AF-2734-004 | UT | forbidden error |
| Internal triage set grounded against production A2A registration | UT-AF-2734-005 | UT | `IsInternalTriageTool` matches the four constructor names |
| Internal tool executes via full `runner.Run` dispatch for investigate holder | IT-AF-2734-001 | IT | loop completes, tool call allowed |
| No persona grants any internal triage tool | TC-A-RBAC-01e | UT | persona contract contains none of the four |
| Remaining A2A internal tools still persona-covered | TC-A-RBAC-01d | UT | unchanged contract for grantable tools |
| Persona ClusterRole parity after grant removal | UT-INFRA-RBAC-002, UT-2492-RBAC-001, UT-INFRA-2703-004 | UT | derived manifests match contract |
| A2A happy path kubectl tools without grants (sre) | TC-E2E-A2A-T14/T15/T16 | E2E | internal tool calls succeed via A2A |
| A2A denial: personas without kubernaut_investigate denied kubectl_list | TC-E2E-A2A-RBAC-02/08/11 | E2E | deny-by-default enforced; investigate-gate discrimination pinned by UT-AF-2734-006 |
| Real fleet A2A kubectl_get without grants | E2E-FLEET-016 | E2E | cross-cluster internal read succeeds |

Scenario coverage: 13/13 defined in-scope scenarios have proving tests (100%); all are critical-contract scenarios.

## 4. Pass/fail criteria

- `go build ./...`, `golangci-lint run --timeout=5m`, `make test` pass with zero new failures.
- All new UT/IT pass; affected E2E suites compile and pass in CI lanes.

## 5. Suspension criteria

If audit attribution for internal tool executions regresses (BR-INTERACTIVE-003), stop: the exemption must not weaken attribution.
