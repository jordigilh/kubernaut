# DD-AF-021: Authenticated Console Policy-Context Read (Two Rego Engines)

- **Status**: Accepted
- **Date**: 2026-12-04
- **Issue**: [#2772](https://github.com/jordigilh/kubernaut/issues/2772)
- **Console consumer**: kubernaut-console#173 / #232 ("Policy context")
- **Related**: DD-AF-018 (policy/scope projection precedent), DD-AF-020 (console read
  contract beyond A2A/MCP), DD-AF-019 (audit lifecycle read), BR-AI-014 (degraded
  fail-closed fallback), BR-AI-030 (per-evaluation policy hash), BR-AI-085/088,
  BR-AUDIT-005, ADR-034, ADR-050, DD-AIANALYSIS-002

## Context

The #2584 policy read is resource-centric: per managed resource it returns
`PolicyMetadata` (type, ConfigMap name/key, revision, threshold) plus bounded
`HistoricalEvaluation`s. The Console's remaining governance screen needs a
**policy-centric** view of the two Rego engines (AIAnalysis `approval.rego`,
SignalProcessing `policy.rego`) that has no upstream read surface.

## Decision

Add `GET /api/v1/console/policies/context`, following DD-AF-020 without
exception (authenticated same-origin tier, named capability SAR, service-account
rejection, fail-closed states, typed audit events, OpenAPI as source of truth).

1. **Two engines, policy-centric.** The response carries exactly the two engines,
   each with `configMapName`, `configMapKey`, `revision`, `updatedAt`,
   `health`, capped `source`, and `recentEvaluations`. SignalProcessing omits
   `threshold` (it has none) and always serves an explicit empty
   `recentEvaluations` (its CRD persists no evaluation fields; #2592/#2651).
   `recentEvaluations` is AIAnalysis-only and, in the current CRD writer,
   populated only when approval was required: `ApprovalContext.PolicyEvaluation`
   is written only in that branch. Auto-approved evaluations persist no
   `PolicyEvaluation`, so a healthy auto-approving cluster legitimately serves
   an empty evaluation list while health is still derived from
   `status.approval`. `PolicyEvaluation.MatchedRules` has no in-repo writer
   today and is passed through only when present.
2. **Revision semantics.** `revision` is the sha256 of the policy ConfigMap key
   content AF reads at request time (`revisionSource=configMap-content`). It is
   the same digest the evaluator persists as BR-AI-030 `PolicyHash`, but the
   renderings differ: AF serves `sha256:`-prefixed hex, the evaluator persists
   bare 64-character hex. AF normalizes `recentEvaluations[].policyHash` to the
   prefixed form in both the policy-context and #2584 policy-scope reads, so the
   Console can compare it directly with `revision` and one field has one wire
   format. Non-hash values pass through unchanged. The only content skew is kubelet mount
   propagation plus hot-reload pickup. It is a content fingerprint for change
   detection, not an assigned version.
3. **Updated semantics.** `updatedAt`/`updatedAtSource` report the newest
   ConfigMap `managedFields[*].time` (operator-apply proxy) or the labelled
   `creationTimestamp` fallback. This is not a GitOps synchronization claim.
4. **Health semantics.** AIAnalysis health is derived from the newest AIAnalysis
   record for which an evaluation actually ran — `status.approval` is non-nil,
   which covers both auto-approved and approval-required outcomes. From that
   record, `status.investigationMetadata.degradedMode` (BR-AI-014) yields
   healthy/degraded with `observedAt`; a nil `InvestigationMetadata` yields
   `unknown` with `source=not-recorded`. Records without `status.approval`
   (in-flight, or a Rego evaluation failure) are skipped. No qualifying record
   means `unknown`. SignalProcessing health is explicitly `unknown` with
   `source=not-recorded`. Unknown is never coerced to healthy, and health is
   not gated on `approvalContext.policyEvaluation` (which exists only when
   approval was required).
5. **Source-inclusive read.** The AF-read Rego text is returned read-only, capped
   at 64 KiB per engine with `sourceTruncated`. This is the design-owner
   decision recorded in kubernaut-console#232; the Rego is operator-authored
   decision logic, not credential material, and is not persisted to audit.

   **Accepted risk: confused deputy on the disclosure source.** The ConfigMap
   name/key come from the operator-generated `aianalysis-config` /
   `signalprocessing-config` objects. AIAnalysis reads neither field (its
   config has only `policyPath`); SignalProcessing reads the key only to select
   a file inside its pre-mounted policy volume, never the ConfigMap name. The
   evaluator therefore does not follow the name AF dereferences. Write access
   to the runtime config can redirect the disclosure to another key in the AF
   namespace — a broader capability than policy write access, not an
   equivalent one. Runtime configs are
   operator-owned, and this release accepts the risk because custom policy
   names must remain supported and the referenced ConfigMap is necessarily in
   AF's own namespace. The follow-up (tracked as a #2772 follow-up) is an
   operator-managed marker or ownerReference on policy ConfigMaps, with AF
   denying and auditing any unmarked redirect. This is a documented accepted
   risk, not a claim that the surface is closed.
6. **Case links.** Each recorded evaluation carries `caseId` (AIAnalysis
   `RemediationRequestRef.Name`, the audit correlation id) and a server-issued
   `caseLink` to `GET /api/v1/console/audit/lifecycle?correlation_id=...`,
   following the #2584 `inventoryLink` precedent. The link target enforces
   `kubernaut_get_audit_trail` independently; policy read and audit read remain
   separate capabilities.
7. **Least privilege.** New capability `kubernaut_read_policy_context`. Reusing
   `kubernaut_read_policy_scope` was rejected because it would silently widen an
   existing grant to disclose Rego source text.
8. **Audit.** One typed `apifrontend.console.policy_context_read` event per
   authenticated read outcome (success/forbidden/unavailable), carrying result
   state, request attribution only — never policy text or
   case ids, and no `cluster_id`: the read has no cluster dimension, so
   recording one would fabricate an identity (#2793)
   (AU-2/AU-3; CC7.2 failure classification).
9. **Read budget.** The evaluation projection traverses the AIAnalysis
   collection in bounded pages under the 15 s operation timeout. Unlike the
   inventory/policy-scope reads it cannot short-circuit on an empty page, so it
   uses a separate `PolicyContextReadGuard`: a large scan cannot occupy the
   shared inventory slots and starve every other Console read. A corpus that
   exceeds the timeout fails closed `unavailable`.

### Accepted risk: persona-scoped, not per-target visibility

Per DD-AF-020 rule 7, per-user visibility scoping is out of scope until the
#2600 user-delegation study lands; persona-scoped capability grants are the
model. Consequently one `kubernaut_read_policy_context` grant exposes
remediation identities (`caseId`), recorded decisions and any persisted matched
rule names for every AIAnalysis in the hub cluster, across namespaces, without
a per-target SAR. That is accepted for this release and is why the capability is separate
from `kubernaut_read_policy_scope`. The case link does not widen access: the
audit-lifecycle target enforces its own `kubernaut_get_audit_trail` capability.
Adding per-target filtering is deferred with the #2600 work, not silently
claimed as implemented.

## Alternatives considered

- **Extend the resource-centric `policies/scope` response** — rejected: it is
  per-resource and cannot express engine-level health, source disclosure or
  policy-centric evaluations without multiplying records.
- **Reuse `kubernaut_read_policy_scope`** — rejected for AC-6 least privilege
  (source text is new exposure).
- **Derive SignalProcessing health from its CRD conditions** — rejected for this
  issue: the #2772 contract names the AIAnalysis `DegradedMode` signal, and the
  SP history source deliberately does not traverse SP CRDs (#2592/#2651).
- **Compute revision from the evaluator's in-memory hash** — not available to
  AF; the ConfigMap-content hash is the honest, documented proxy.
- **Per-link audit SAR for every evaluation** — rejected as unnecessary: the
  link target authorizes independently, matching the inventoryLink precedent.

## Consequences

- New capability must be added to the operator-rendered `kubernaut-console-reader`
  role before production reads succeed; until then the route fails closed `403`.
- The read also requires the operator-generated `aianalysis-config` /
  `signalprocessing-config` to carry `rego.policyConfigMapName`/`policyConfigMapKey`/
  `rego.confidenceThreshold` and `classifier.regoConfigMapName`/`regoConfigMapKey`
  (the operator-side addition tracked in DD-AF-018; not part of this repository's
  static config).
  Missing keys fail closed `503`, which is a prerequisite/configuration failure,
  not a capability denial.
- The speculative `Policies` dependency (`PolicySource`) remains unused by the
  service; the new `PolicyContextSource` is separate and source-inclusive.
- The additive `caseId`/`caseLink` fields extend the shared
  `HistoricalEvaluation` schema; the #2584 policy-scope read leaves them empty.
