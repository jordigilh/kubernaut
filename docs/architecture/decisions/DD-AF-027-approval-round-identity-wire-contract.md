# DD-AF-027: Approval-Round Identity on the Approval Wire

- **Issue**: #2953 (BR-INTERACTIVE)
- **Status**: Ratified on the issue
- **Follow-up to**: #2903 session-transcript approval surfaces; kubernaut-console#406 (console-side consumer)
- **Related**: DD-AF-018 (RAR reviewed-content binding), TP-1398 (structured approval events)

## Context & Problem

A RemediationApprovalRequest can be re-armed: the same deterministic name
(`rar-{rrName}`) re-enters `AwaitingApproval` in a later approval round
(re-request, decided-elsewhere, re-execution). The approval wire payloads — the
SSE `approval_request` / `approval_request_resolved` events and the
`kubernaut_get_approval_request` DTO — carried only `name` + decision fields.
Two approval rounds of the same RAR were therefore wire-identical, and a late
round-1 `approval_request_resolved` arriving after round 2's
`approval_request` could stamp round 2's console marker with round 1's
resolution. Console-side position and resolution-presence filters are
provably inert against this: with no round token on the wire, name-keyed
identity cannot discriminate the events (probe-verified in
kubernaut-console#406).

## Decision

The approval wire carries the **approval-round identity** as two derived
fields on all three payloads:

| Payload | Fields | Source |
|---|---|---|
| SSE `approval_request` | `rarUid`, `armedAt` | `metadata.uid`, `status.createdAt` |
| SSE `approval_request_resolved` | `rarUid`, `armedAt` | `metadata.uid`, `status.createdAt` |
| `kubernaut_get_approval_request` DTO | `rar_uid`, `armed_at` | `metadata.uid`, `status.createdAt` |

`rarUid` is the RAR instance UID; `armedAt` is the `status.createdAt` arming
timestamp rendered as UTC RFC3339. Both are `omitempty`: absent for a
UID-less/createdAt-less in-memory object, never fabricated.

The **watch emitter is round-aware** symmetrically: `handleRAREvent` keys its
decision dedupe on the RAR UID, so a same-name replacement (new UID) re-baselines
the new round silently instead of emitting a spurious empty-decision resolution
for the fresh pending RAR. Stale events from the prior round still flow with
their own UID; the first event of a watch keeps the change-driven emission
contract.

## Why instance identity is round identity

A new approval round is a delete/recreate of the RAR, not an in-place status
reset: `ApprovalCreator.Create` fails with `ApprovalCreationCollision` when the
deterministic name already exists, and the finalizer machinery guards against
"finalizing a same-name replacement object" with an expected-UID check
(`removeApprovalRequestFinalizer`). Every round therefore resolves to a fresh
UID and a fresh `createdAt`, so the pair discriminates rounds of the same name.

**Reachability caveat (adversarial review, lens 1):** no in-process production
path currently produces a second round of the same RAR name — decision-bearing
status is immutable after webhook commit, expiry/cancellation write terminal
decisions on the same object, RR names carry a random suffix so each signal
occurrence gets a fresh `rar-` name, and `ApprovalCreationCollision` fails the
parent. The same-name window this design guards is therefore the **out-of-band
/ delete-recreate** window (operator- or console-initiated RAR deletion with
re-execution, crash-recovery replacement), which is exactly the window the
console-side late-event defect (#2953, kubernaut-console#406 probe) was
observed over. The wire contract is forward-looking: it costs nothing and
removes the name-keyed ambiguity before any re-arm path exists.

## Alternatives considered

1. **Expose `review_token` on the SSE events** — same binding power (it hashes
   UID + spec) but conflates decision-binding with event ordering, and its
   opacity serves no console rendering purpose. Rejected.
2. **A maintained round counter/UID field in RAR status** — survives a
   hypothetical future in-place re-arm, but requires CRD schema regeneration,
   webhook review, and console contract renegotiation for a case that cannot
   occur under the current create-collision contract. Rejected for this slice;
   revisit only if an in-place re-arm path is ever introduced.

## Residuals

- If an in-place RAR re-arm is ever added (decision reset without recreate),
  UID+createdAt become round-identical; the alternative-2 design becomes
  mandatory. The create-collision contract is the guard: any change to it must
  reopen this DD.
- Crash window: `persistApprovalRequest` sets `status.createdAt` only via the
  status subresource write after Create. A process death between the two leaves
  a live pending RAR with `createdAt == nil`, so its events carry `rarUid`
  without `armedAt`. `rarUid` alone is the discriminator; `armedAt` is an
  ordering convenience rendered at second precision (RFC3339), never the
  identity. Consoles must treat absent `armedAt` as "stamp by rarUid only".
- The console (kubernaut-console#406) must consume `rarUid`/`armedAt` to
  order and stamp resolutions per round; the wire is additive and
  backward-compatible (both fields `omitempty`), and during rolling deploys a
  new console against an old server sees both fields absent and must fall back
  to name-keyed behavior. The DTO uses snake_case (`rar_uid`/`armed_at`)
  matching its existing field convention; the SSE payloads use camelCase
  (`rarUid`/`armedAt`) matching theirs — keying is surface-specific by design.

## Acceptance

- UT-AF-2953-001..004: payload marshaling carries round identity; two rounds
  of the same name are wire-distinguishable (discriminating cell).
- UT-AF-2953-005: DTO exposes `rar_uid` + `armed_at`.
- IT-AF-2953-001: both SSE events carry round identity through the production
  `HandleWatch` dispatch path.
- IT-AF-2953-002: a same-name RAR replacement re-baselines the watch state —
  no empty-decision resolution for the fresh round (RED-confirmed pre-fix).
- E2E-AF-1398-002 (extended): live SSE resolution event carries `rarUid` +
  `armedAt`.
