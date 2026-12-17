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
authorizes acceptance. Effective acceptance therefore requires BOTH the
target-or-namespace (precheck) AND the resolved-owner-or-namespace
(authoritative gate) to be in scope — the two-gate policy.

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

- Operators opt in workloads by labeling the **controller or its namespace**;
  labeling individual pods only clears the precheck rejection and the
  rejection advice says so explicitly (PR #2864, `prefilterUnmanaged` doc
  comment and the two-gate note in the rejection action).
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
