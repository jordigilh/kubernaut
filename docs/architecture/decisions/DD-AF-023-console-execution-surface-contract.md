# DD-AF-023: Console Execution-Surface Contract — WFE CR Status Only, Never the Executed Object

- **Status**: Accepted (documents implemented behavior; no code change)
- **Date**: 2026-12-12
- **Issue**: [#2827](https://github.com/jordigilh/kubernaut/issues/2827) (maintainer clarification: AF defaults to least privilege; no cluster-scoped grants to satisfy a read)
- **Related**: DD-WE-002 (dedicated execution namespace), DD-WE-004 (job identity per RR), ADR-057 (CRD namespace consolidation), DD-AF-018/DD-AF-020/DD-AF-021 (console read contract pattern), #2766 (Console execution-history projection), DD-WORKFLOW-018 (etcd CRDs as execution history)

## Context

The APIFrontend exposes ongoing and historical workflow executions to the
Console (`GET /api/v1/console/executions*`, the #2766 execution-history
projection, `pkg/apifrontend/executionread`). An execution has **two
surfaces**:

1. The **WorkflowExecution (WFE) CR** — kubernaut's authoritative record of
   one execution: status, phase transitions, verification/outcome, links to
   its parent RemediationRequest chain. It lives in the **controller
   namespace** (`kubernaut-system`); ADR-057 consolidated every kubernaut CRD
   there.
2. The **executed object** — the Kubernetes `Job`, Tekton `PipelineRun`, or
   AWX job the WorkflowExecution controller creates. It runs in the dedicated
   **`kubernaut-workflows` namespace** (DD-WE-002), deliberately outside AF's
   reach: DD-WE-002:245 records the split precisely because cross-namespace
   owner references are impossible — the WFE CR carries the status, and the
   executed object's lifecycle belongs to the WorkflowExecution controller
   (including cancel/cleanup; DD-WE-004 gives each WFE its own workload
   identity).

AF must default to **least privilege**: a Console read must never motivate a
grant (cluster-scoped or otherwise) into `kubernaut-workflows`, and the
projection must never traverse there to assess an execution's state directly.

## Decision

**The WFE CR status is AF's sole execution surface.** The Console
execution-history projection reads only kubernaut CRs in the controller
namespace, and this contract is now a reviewable rule, not an accident of
implementation:

1. **Read set.** The projection reads exactly three kinds: WorkflowExecution
   CRs (`Spec.WorkflowRef` + `Status`), RemediationRequest CRs (chain
   context), and EffectivenessAssessment CRs (outcome/verification). It never
   issues a read, list, or watch for `batch/Jobs`, Tekton
   `PipelineRuns`/`TaskRuns`, or any other executed object, in
   `kubernaut-workflows` or anywhere else.
2. **Namespace scoping is fail-closed.** All reads are scoped to the
   projection's controller namespace (`Dependencies.Namespace`, ADR-057);
   `chainRefScope` fails closed on any cross-namespace reference — an empty
   namespace falls back to the projection's namespace, a foreign namespace is
   out of scope (`executionread.go`, pinned by `UT-AF-2766-REV1-004/005`).
   The DS effectiveness query is scoped to the resolved RR's namespace so a
   same-name request in another namespace cannot pollute the score.
3. **RBAC corollary.** When the kubernaut-operator grants AF access to
   `workflowexecutions` for this projection, the grant must be **read-only
   (`get`/`list`/`watch`) via the namespace-scoped Role** in the AF
   namespace — never a ClusterRole and never a wider verb set. Enforcement
   scope, stated precisely: `UT-INFRA-RBAC-004` (test/infrastructure/
   rbac_parity_test.go, run in CI by the `rbac-parity-contract-checks` job)
   fails unconditionally on any ClusterRole rule naming the explicit
   `kubernaut.ai` group, and fails wildcard-group (`apiGroups: ["*"]`) rules
   whose resources include `"*"` or any resource AF's namespaced Role
   actually grants. Today the fixture Role does not yet grant
   `workflowexecutions`, so a hypothetical wildcard-group,
   `workflowexecutions`-named ClusterRole rule would not be caught by that
   second clause until the Role grant lands — at which point the wildcard
   clause covers it automatically and the read-only verb set is pinned by the
   parity entry that lands together with the grant (this DD's requirement).
   Until then, this DD itself is the review-time rule; a reviewer receiving
   such a rule should reject it under this decision.
4. **The cluster-scoped triage grants are a different, explicitly gated
   surface.** AF's ClusterRole retains cluster-scoped `get`/`list` on core
   workload kinds (including `jobs`) for the `kubectl_get`/`kubectl_list`
   investigation tools. Those grants cannot and must not be used by the
   execution projection: they are per-user gated by SAR (ADR-021), serve
   interactive investigation of arbitrary workloads, and reading them as
   execution state would bypass the WFE CR's authoritative record (and its
   audit trail, `console.execution_*` events, AU-2/AU-3). This DD is the
   enforcement point for that boundary: RBAC alone cannot distinguish which
   in-process caller uses a grant, so the contract is pinned here and in the
   projection's tests.

## Consequences

- The projection's completeness is bounded by what the WorkflowExecution
  controller records on the WFE CR. A Console question the WFE CR cannot
  answer is answered by extending the **WFE CR status** (the WorkflowExecution
  surface), never by AF reading the executed object.
- Cancellation and cleanup remain entirely the WorkflowExecution controller's
  responsibility; AF never mutates anything in `kubernaut-workflows`.
- Fallback behavior: if the WFE read is unavailable, the Console read fails
  closed (`unavailable`) — it never degrades to inspecting the executed
  object.

## Compliance mapping

| Control | Application |
|---------|-------------|
| FedRAMP AC-6 (least privilege) | Executions surface is namespaced CR reads only; the future `workflowexecutions` grant is pinned read-only Role (UT-INFRA-RBAC-004) |
| FedRAMP AC-4 (information flow) | Cross-namespace references fail closed; execution state cannot flow from `kubernaut-workflows` through AF |
| SOC2 CC7.2 / AU-2, AU-3 | The single execution surface keeps audit reconstruction complete (`console.execution_*` events reflect the same WFE-record reads the Console sees) |

## References

- `pkg/apifrontend/executionread/executionread.go` — chainRefScope, namespace-scoped
  reads; `kubernetes.go` — namespace-scoped list/get traversal
- `pkg/apifrontend/executionread/executionread_test.go` — UT-AF-2766-REV1-004/005
  (cross-namespace fail-closed), UT-AF-2766-REV5-003 (DS query scoping)
- [DD-WE-002](DD-WE-002-dedicated-execution-namespace.md) — the WFE-CR vs
  executed-object namespace split (:245)
- [ADR-057](ADR-057-crd-namespace-consolidation.md) — kubernaut CRDs live in
  the controller namespace
- Issue #2827 maintainer clarification (2026-12-12): AF must never hold
  cluster-scoped access to kubernaut.ai resources
