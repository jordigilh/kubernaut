# DD-AF-018: RAR Reviewed-Content Binding for Approval Decisions

**Status**: Accepted — implementation in this PR (#2760)
**Decision Date**: 2026-12-04
**Version**: 1.0
**Confidence**: 94%
**Deciders**: Project owner; API Frontend and RemediationApprovalRequest maintainers
**Applies To**: API Frontend (`kubernaut_get_approval_request`, `kubernaut_approve`),
RemediationApprovalRequest review flow, `kubernaut-console` approval read/decide

**Related Business Requirements**:

- BR-ORCH-025/026: workflow data pass-through and approval orchestration
- BR-AUDIT-005/006: correlated approval audit and reconstruction
- BR-AUTH-001: authenticated operator attribution

**Related Design Decisions**:

- ADR-040: RemediationApprovalRequest CRD Architecture (immutable spec, mutable status)
- ADR-076: RAR Approval Snapshot and Terminal Decision Contract
- DD-AF-017: Standalone RAR Parameter Override Contract
- DD-WORKFLOW-018: content-derived workflow identity

---

## Changelog

| Version | Date | Author | Changes |
|---------|------|--------|---------|
| 1.0 | 2026-12-04 | Kubernaut Architecture | Initial decision for #2760 |

---

## Context & Problem

`kubernaut_approve` accepts `{rar_name, decision, reason, workflow_override}`.
The RAR is looked up by namespace/name at decision time. `resourceVersion`
guards the status write, so two concurrent writers cannot both commit, and the
retry loop refuses to re-apply a decision when the instance UID changes.

What neither guard covers is the **read-to-write window**: a reviewer reads
`rar-rr-abc`, the object is deleted and recreated under the same name with
different spec content, and the reviewer's decision is then applied to the
replacement because `Get` resolves the name to the new object. The reviewer
approved a proposal they never saw. This is the exact deferral recorded in
#2564 / PR #2589 and named as an accepted residual risk in
`kubernaut-console` #163 / PR #220.

## Decision Drivers

1. The decision must name what the reviewer actually read.
2. Fail closed: no silent legacy-compatible path.
3. No new persisted schema (no CRD, RBAC, webhook or audit-payload change).
4. No reviewer-facing raw Kubernetes UID as a UI concept (earlier owner
   direction for #2564/#2570 console triage).
5. Deterministic and cheap: both the trusted read and the trusted write compute
   it independently; no server-side session state.
6. Auditable denial with a distinct, queryable outcome.

## Alternatives Considered

### Alternative A: required opaque `review_token` = instance UID + spec digest ✅ CHOSEN

The review read returns `review_token = "v1:" + sha256(canonical{version, uid,
spec})`. `kubernaut_approve` requires the field and recomputes the token from
the object the request resolved to. Equality is acceptance; any difference is a
stale-review denial.

**Pros**: closes both delete/recreate and content substitution; no storage;
no UID exposed as a named field; one string for the LLM/console to echo;
validation can be strict (format allowlist).

**Cons**: breaking wire change for callers that approve without reading first
(the console must forward the token).

**Confidence**: 94% (chosen)

### Alternative B: reviewer-facing `rar_uid` field only ❌ REJECTED

Exposes `metadata.uid` and binds instance identity without content binding.
Rejected: it contradicts the owner's direction that no reviewer-facing UID
concept exists, and it makes the wire contract depend on a raw Kubernetes
identity the UI is not supposed to model.

### Alternative C: content digest only ❌ REJECTED

A same-name recreate with byte-identical spec would be accepted. The issue
asks for stale-review protection for the *specific instance*; correctness must
not rely on the attacker choosing different content.

### Alternative D: optional token, absent means legacy path ❌ REJECTED

Any optional enforcement is bypassable by omitting the field, which is exactly
the reported window.

### Alternative E: persist the token/digest in RAR status on read ❌ REJECTED

The read path would mutate business state, requiring extra RBAC, a webhook
allowance for a non-decision status mutation, and a race between read and
storage that reintroduces the window.

## Decision

Adopt Alternative A.

- Derivation lives in `pkg/remediationapprovalrequest` (`ReviewToken`,
  `VerifyReviewToken`), shared by the read and the decision so both compute the
  same value.
- The token excludes status; a status update between review and decision does
  not invalidate a legitimate review.
- `kubernaut_get_approval_request` returns `review_token`.
- `kubernaut_approve` requires `review_token`; missing/malformed is an input
  validation denial (ASVS 5.0 2.2.1/2.2.2, SI-10) and a mismatch is a
  stale-review denial (SI-7, ASVS 5.0 2.3.1).
- Both denials emit the existing `apifrontend.tool.executed` denial audit with
  the approval correlation id; stale-review uses `error_code: stale_review`
  (AU-2/AU-3, CC7.2).
- The token is verified before the idempotent-replay branch, so a replacement
  instance cannot produce a false "already approved" success.

## Consequences

### Positive

1. A human decision provably applies to the reviewed instance and content.
2. Delete/recreate and content substitution are denied and observable.
3. No persisted schema, RBAC, webhook or audit-payload migration.

### Negative / risks

1. **Breaking wire change**: agents, E2E fixtures and `kubernaut-console` must
   send the token from their read. Until the console follows up, its decisions
   are denied (fail-closed), not silently applied.
2. The token is a binding value, not an authenticator; it is derived from data
   the caller can already read. Authorization remains AF OAuth/SAR plus the
   AuthWebhook admission boundary.

### Neutrals

- The digest is defense in depth because the CRD spec is immutable; instance
  identity is what closes the window.

## Validation

See `docs/tests/2760/TEST_PLAN.md` (19 scenarios, W-01..W-04).

## References

- Issue #2760, #2564, PR #2589, issue #2582 / PR #2583
- ADR-040, ADR-076, DD-AF-017, DD-WORKFLOW-018
