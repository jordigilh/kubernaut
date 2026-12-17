# DD-SCOPE-2865: Managed-Scope Acceptance Basis Is the Resolved Owner

**Status**: Approved
**Date**: 2026-12-17
**Business requirement**: BR-SCOPE-001, BR-SCOPE-002, BR-SCOPE-010
**Source**: Issue #2865 (decided by maintainer); surfaced by the PR #2864 review loop
**Related**: ADR-053, DD-KA-006, DD-RO-002-ADDENDUM, PR #2864 (scope prefilter)

## Context

Kubernaut remediates the **workload controller** (e.g. Deployment), not the
transient child (e.g. Pod): the Prometheus/K8s-event adapters resolve the
owner chain at ingestion, the fingerprint is owner-level, the
RemediationRequest targets the resolved owner (`spec.targetResource`), and the
Remediation Orchestrator re-checks that same target against
`kubernaut.ai/managed` before executing (BR-SCOPE-010, fail-closed).

PR #2864's scope prefilter made the target-level check visible as a distinct
*rejection* gate, which surfaced a latent question (CodeRabbit review of
#2864, then issue #2865): when an alert's TARGET carries
`kubernaut.ai/managed=true` but its resolved owner and namespace are
unlabeled, should the gateway accept the signal?

## Decision

**No. The acceptance basis is the resolved owner (or its namespace) — the
same object the RemediationRequest targets and the RO re-checks.** A labeled
target does not rescue an unlabeled owner in an unlabeled namespace; such
signals get the actionable `unmanaged_resource` rejection pointing at the
owner/namespace opt-in path.

This is the pre-#2863 behavior, now an explicit, reviewed decision rather
than an accident of ordering. The #2864 prefilter remains a fail-fast
**rejection** gate only: it evaluates the alert's target (pre-resolution) so
that clearly-unmanaged signals never pay the owner-chain traversal; it never
authorizes acceptance. The rule the code applies:

- **Acceptance** is decided solely by the authoritative gate: the resolved
  owner (or its namespace, per the 2-level hierarchy below) must be in
  scope.
- **Rejection** additionally fires early when the precheck *verifies* the
  target (or its namespace) as unmanaged: owner resolution is skipped and
  the marked signal flows to the authoritative `validateScope`, which emits
  the actionable `unmanaged_resource` rejection. If the label flips between
  the two checks (precheck unmanaged, authoritative managed),
  `ProcessSignal` fails closed with a retryable error counted as
  `scope_precheck_disagreement` — never an RR from a fallback fingerprint —
  surfacing as a per-alert "failed" item in a batch (PR #2864, guard in
  `signal_ingestion_process.go`). A managed, unknown, erroring, or
  unavailable precheck result falls through to owner resolution — the
  precheck never adds an acceptance requirement it could not verify.
- The precheck is Prometheus-adapter-only today. The Kubernetes event
  adapter applies no target precheck; its signals reach the owner check
  directly. This is intended: the precheck exists to avoid the AlertManager
  batch-poisoning traversal (#2863), a failure mode specific to the
  Prometheus webhook path. Extending it to the event adapter is an optional
  follow-up, not a contract gap.

Label precedence within each 2-level check: a resource-level
`kubernaut.ai/managed` label (`true` or `false`) decides that object's
scope; the namespace label applies only when the object carries no
resource label. An explicit opt-out (`managed=false`) on the owner stays
unmanaged even in a `managed=true` namespace.

Two reasons, both load-bearing across services:

1. **Deduplication.** Fingerprints are owner-level by design
   (BR-GATEWAY-004, #63): `SHA256(group:namespace:ownerKind:ownerName)`.
   Pods are transient — restarts, rescheduling, and scale events would
   fragment deduplication into per-pod RemediationRequests for the same
   underlying workload problem. Pod-level acceptance would require
   pod-level fingerprints, contradicting the documented dedup contract.

2. **Ownership.** The remediable unit is the controller: restart, scale, and
   config changes happen there. A labeled Pod says "someone touched this
   pod," not "the workload opted into management." The opt-in contract lives
   on the object that owns the lifecycle — label the parent or the namespace.

## Alternatives considered

1. **Accept on the target label alone** — rejected: the RR targets the owner,
   so the RO scope gate (BR-SCOPE-010) would block the request, stranding it;
   making acceptance coherent would require a coordinated GW+RO contract
   change AND breaking owner-level dedup.
2. **Preserve the alert target alongside the owner and authorize on either**
   — rejected: adds a second acceptance identity that diverges from
   `spec.targetResource`, recreating the GW/RO divergence the two-gate
   policy exists to prevent.
3. **Keep the behavior undocumented** — rejected: CodeRabbit's withdrawn
   finding showed the contract was overstated ("target-or-namespace is the
   whitelist") and needed a precise normative statement; hence this DD.

## Consequences

- Operators opt in workloads by labeling the **namespace** (covers both
  gates: the target precheck inherits from the namespace, and the
  authoritative check on the owner inherits from it too) — provided no
  explicit `kubernaut.ai/managed=false` opt-out sits on the target or owner
  (resource labels take precedence over the namespace; remove or flip
  them), or — when the namespace stays unlabeled — by labeling **both the
  alert target** (clears the precheck rejection) **and its controller**
  (passes the authoritative gate). Labeling only the controller does not
  enable an alert whose target the Prometheus precheck *verifies* as
  unmanaged (unlabeled target in an unlabeled namespace): the precheck
  rejects it before the owner is ever resolved. Signals from the Kubernetes
  event adapter, or whose precheck errors or is unavailable, fall through
  to the owner check and a managed controller authorizes them regardless of
  the target's labels. The rejection advice states the requirement
  explicitly (PR #2864, `prefilterUnmanaged` doc comment and the two-gate
  note in the rejection action).
- The precheck rejection path stays cheap: no owner-chain traversal is paid
  to decide rejection (the #2863 fix).
- A future change to this basis remains possible but is a cross-service
  (GW+RO) contract change with dedup implications, and must supersede this DD.

## Validation against the corpus

- `docs/services/stateless/gateway-service/deduplication.md` — owner-based
  fingerprint rationale ("different pod names after pod recreation ... same
  fingerprint").
- `docs/requirements/BR-SCOPE-010-ro-routing-validation.md` — RO re-validates
  `spec.targetResource`; `UnmanagedResource` is a fail-closed blocking
  scenario (DD-RO-002-ADDENDUM,
  `pkg/remediationorchestrator/routing/blocking.go`).
- `docs/requirements/BR-SCOPE-001` — the 2-level hierarchy (given identity +
  its namespace) is the scope manager's mechanics; the gateway feeds it the
  resolved owner for acceptance, keeping GW and RO aligned.
- `docs/requirements/BR-SCOPE-002` — its 2-level validation pseudocode reads
  "the signal source resource" label directly. In the acceptance pipeline
  that identity is the **resolved owner** (`spec.targetResource`), not the
  alert target; the alert target is read only by the fail-fast precheck
  (Prometheus path). This DD is the normative reconciliation: where the
  pseudocode and the pipeline could be read to diverge, the pipeline's
  owner-based reading governs, and this DD is referenced from the BR's
  pseudocode section.
