# Ephemeral Implementation Plan: AF Console Policy-Context Read (#2772)

**Issue**: [#2772](https://github.com/jordigilh/kubernaut/issues/2772)
**Pattern authority**: DD-AF-018 / DD-AF-020 (authenticated Console read projections)
**Console consumer**: kubernaut-console#173 / #232 (`policies.approval` = "Policy context")
**Contract of record**: issue #2772 body + the #232 screen-contract row; the AF OpenAPI
spec (`api/apifrontend/openapi/apifrontend-v1.yaml`) is the single source of truth once implemented.

## 1. Preflight findings

| Question | Evidence | Decision |
|---|---|---|
| Existing precedent | `pkg/apifrontend/policyread` (#2584), `pkg/apifrontend/workflowread` (#2751), `pkg/apifrontend/clusterread` (#2750), `pkg/apifrontend/auditlifecycle` (#2749) | Extend `policyread`; do not create a parallel package |
| Where policy content is read | `policyread.KubernetesSource.ReadCurrentPolicies` already reads `aianalysis-config` / `signalprocessing-config` and both policy ConfigMaps (`kubernetes_sources.go`) | Add a source-inclusive read path; keep the existing metadata-only contract untouched |
| Degraded signal | `AIAnalysis.status.investigationMetadata.degradedMode` (`api/aianalysis/v1alpha1/aianalysis_types.go:602`), populated by `pkg/aianalysis/handlers/analyzing.go`; degraded evaluations also set `PolicyEvaluation.Decision = DegradedMode` | AIAnalysis engine health is derived from the newest AIAnalysis record with `status.approval != nil` (an evaluation ran) in the bounded window; SP has no persisted engine-health field → `unknown`, explicitly sourced |
| Correlation / case identity | `AIAnalysis.Spec.RemediationRequestRef.Name` is the audit correlation id (`pkg/aianalysis/audit/audit.go:getCorrelationID`, DD-AUDIT-CORRELATION-001); `RR.Name` is the correlation id (#2749) | Case link = server-issued `/api/v1/console/audit/lifecycle?correlation_id=<RR name>` (inventoryLink precedent); the audit route enforces `kubernaut_get_audit_trail` independently |
| "Updated" | Kubernetes ConfigMaps have no native last-modified; operator-applied objects carry `metadata.managedFields[*].time` | `updatedAt` = newest `managedFields[*].time`, fallback `metadata.creationTimestamp`; `updatedAtSource` names which was used |
| Revision skew | `revision()` hashes the AF-read ConfigMap content; the evaluator hashes the hot-reloaded mounted file (BR-AI-030) | Wire field `revisionSource: configMap-content`; OpenAPI describes the only skew (kubelet mount propagation + hot-reload pickup) |
| SP evaluations | SP CRD does not persist target apiVersion; #2592/#2651 dropped SP history | SP `recentEvaluations` is an explicit empty array, documented as "no persisted evaluation source" |
| Capability | screen contract: "policy read and audit read are separate capabilities"; source text is newly exposed | New `kubernaut_read_policy_context` (AC-6 least privilege: scope-read holders do not silently gain source text) |
| Operator RBAC | `kubernaut-console-reader` is operator-rendered (DD-662/DD-682) | No role-table or demo fixture claims the ungranted capability; the operator role resourceName addition is tracked as a follow-up (same as #2751) and documented in DD-AF-021/CHANGELOG |

**Spikes**: none required. The two uncertain points (ConfigMap last-modified proxy, case-link
authorization precedent) are resolved from code/spec evidence above; both are documented as
contract-level honesty fields rather than inferred values.

## 2. Confidence

**Confidence: 96%** — the read reuses the established #2584 service, #2751 handler/audit/OpenAPI,
and #2750 provenance patterns. Residual risk: operator-side RBAC must grant the new capability
before the production console works (documented follow-up); ConfigMap `managedFields` timestamps
depend on the operator's apply strategy (fallback is explicit and labelled).

## 3. Contract

```text
GET /api/v1/console/policies/context     (no query parameters; GET only)
```

`PolicyContextPage` (camelCase, matching #2584):
`apiVersion=console.kubernaut.ai/v1`, `kind=PolicyContext`, `state`, `source=policy-configmaps`,
`observedAt`, `freshness`, `completeness`, `engines[]`.

`PolicyEngineContext` per engine (`aiAnalysis`, `signalProcessing`):
`type`, `configMapName`, `configMapKey`, `revision` (sha256 of ConfigMap key content),
`revisionSource=configMap-content`, `updatedAt?`, `updatedAtSource?`,
`threshold?` (AIAnalysis only), `health{status healthy|degraded|unknown, source, observedAt?}`,
`source` (Rego text, capped at 64 KiB), `sourceTruncated`, `recentEvaluations[]` (≤20, newest first)
with `caseId?` + `caseLink?`.

Errors: `401` unauthenticated (middleware), `403` denied/SA, `400` any query parameter
(RFC 9457), `503` source/authorizer/history failure (state-only).

## 4. TDD phases

| Phase | Work | Est. |
|---|---|---|
| RED | `policyread` UT/IT, handler route + OpenAPI + audit tests, DB union test, cmd wiring test | 60 min |
| GREEN | Types/interface, `KubernetesSource.ReadPolicyContext`, `Service.ListPolicyContext`, handler route, audit union+payload+spec regen, wiring | 60 min |
| REFACTOR | Deduplicate runtime-policy resolution, bounded top-N evaluation collector, rune-safe truncation, cap/comments | 30 min |

## 5. Wiring manifest

| Component | Production entry point | Wiring code location | IT test |
|---|---|---|---|
| `policyread.KubernetesSource.ReadPolicyContext` | `buildPolicyReadDeps` | `cmd/apifrontend/backend_deps.go` → `deps.PolicyContextSource` | IT-AF-2772-WIRING-004/005 |
| `policyread.Service.ListPolicyContext` | `GET /api/v1/console/policies/context` | `pkg/apifrontend/handler/console_policyread.go` + `router.go` | IT-AF-2772-ROUTE-001 |
| `ConsolePolicyContext` handler path | `buildRouterConfig` (existing `ConsolePolicyReadHandler`) | `cmd/apifrontend/main.go` | IT-AF-2772-WIRING-001/002/003 |
| Typed audit event | `pkg/apifrontend/audit` union → DataStorage | `store_adapter.go` + `api/openapi/data-storage-v1.yaml` (ogen regen) | IT-AF-2772-AUDIT + IT-AF-2772-PERSIST-001 |

## 6. Control objectives

- **FedRAMP AU-2/AU-3**: exactly one typed audit event per authenticated read outcome (success,
  forbidden, unavailable), actor + request attribution, no policy text/case IDs in the payload.
- **FedRAMP AC-6 / SOC2 CC6.1**: new named capability, deny-by-default, SA rejection, authorizer
  failures fail closed before any source read.
- **FedRAMP SI-10 / OWASP ASVS V5**: closed query set (any parameter = 400), OpenAPI
  `additionalProperties:false` conformance tests.
- **FedRAMP SC-8**: same authenticated TLS middleware tier as every Console read.
- **SOC2 CC7.2 / ASVS V7**: fail-closed state-only errors; no partial success; explicit
  `unknown` health and `sourceTruncated` rather than inferred values.
- **ASVS V8 / data protection**: allow-list projection, capped source disclosure (design-owner
  decision), no secrets/raw ConfigMap metadata beyond the named fields.

## 7. Risks / rollback

- Operator RBAC: until the operator role carries `kubernaut_read_policy_context`, production
  reads return `403` (fail closed). Follow-up tracked with the operator capability work.
- ConfigMap timestamps: `managedFields` absent → labelled creationTimestamp fallback.
- Rollback: remove the route registration (handler field construction is additive; no existing
  response shape is changed except additive optional `HistoricalEvaluation` fields).
