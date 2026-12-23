# DD-AF-024: Console Session-Transcript Read — Review-Loop Rulings

- **Status**: Accepted (owner rulings on implemented behavior; no code change beyond PR #2908)
- **Date**: 2026-12-22
- **Issue**: [#2903](https://github.com/jordigilh/kubernaut/issues/2903) (implementation: PR [#2908](https://github.com/jordigilh/kubernaut/pull/2908))
- **Related**: DD-AF-018/DD-AF-020/DD-AF-021 (console read contract pattern — this read follows the family rather than re-deciding it), DD-AF-025 (same-version deployment policy, ruled in the same review loop), BR-INTERACTIVE-013 (`docs/requirements/BR-INTERACTIVE.md`), kubernaut-console#402 (adapter), #2909 (approval_ref server-side grounding follow-up), DD-AA-KA-001 (session ownership)

## Context

The Console session-transcript as-of read (`GET /api/v1/console/sessions/{sessionID}/events`, BR-INTERACTIVE-013) went through a two-round adversarial loop and a CodeRabbit review on PR #2908. Four threads required owner rulings. The rulings were recorded on the PR threads; this DD is their authoritative in-repo capture, per the methodology's requirement that architectural decisions live in decision documents, not review comments.

## Decision

### Ruling 1 — Ownership-mismatch existence signal is accepted as spec'd

The read returns `403 forbidden` for an existing session owned by another user and `404 not_found` for a missing session. A caller holding the narrow, operator-composed `kubernaut_get_session_transcript` grant can therefore distinguish existence — but never content or owner identity.

Accepted because:

1. The split is what the pinned spec defines (`c84b591c7`) and what the console adapter consumes; the 403 is the AC-6 denial signal itself.
2. FedRAMP AC-4 (information flow) and AC-6 (least privilege) are satisfied: authentication + SAR both precede any store query, and the disclosure is existence metadata within an already-privileged population.
3. SOC2 CC6.1 is satisfied: the authorization boundary is enforced at the read; the state distinction is denial feedback, not content leak. Every console read family already reveals existence to capability holders (404 vs 200); this route is strictly narrower because it additionally requires ownership.
4. OWASP ASVS anti-enumeration guidance is mitigated: the grant is rare and operator-composed, session IDs are high-entropy ADK-generated values (mass enumeration impractical), and no content or owner identity crosses. Family precedent: the #2370 investigation-cancel route applies the same shape.

Changing this would require amending the pinned contract and a console repin; the owner accepted it as-is.

### Ruling 2 — Terminal-phase sessions stay readable; 404 is the retention-deletion event

The read serves the transcript of a terminal-phase session for as long as the process-bound store retains it. The pinned spec's `not_found` trigger is "deleted by terminal retention" — the deletion event, not the terminal phase.

Corpus backing:

- `SessionCleanupReconciler` keeps terminal sessions for `RetentionTTL` with a `MinRetentionTTL` of 30 days, explicitly enforcing NIST AU-11 (`internal/controller/apifrontend/ttl.go:22-30`). A terminal⇒404 rule would make that retention mandate pointless.
- Terminal transitions (`FinalizeSessionByRR`, the AgentSession-terminal-close reconciler) only update the CRD phase; the in-memory transcript, `pendingConfigs` and `appNames` survive — readable-while-retained is the designed steady state, not an oversight.
- The retention path, as **enforced since round 4**, drops the full process-local read-eligibility state on the deletion event (`PruneTerminalEntries`' not-found branch wipes `crdIndex`, `crdOwners`, `crdMaterialized`, `pendingConfigs`, `appNames`, `sessionPhases`), so owner resolution and the transcript read fail closed `not_found`; terminal-phase sessions keep their entries while the CRD exists (readable-while-retained, IT-AF-2903-OWNER-008). A transient sweep failure leaves the entries in place — the read-time uncached backstop (`verifyRetentionState`) is the enforcement in that state (round-5 paragraph below), so no sweep retry is required for correctness; the next successful sweep or process exit is cleanup. **Round-7 linkage (CodeRabbit r5027219788):** in the production early-CRD flow, `CreateInvestigationSession` creates the session's retention CRD (`is-<rr>`) under the A2A Task ID *before* the ADK session exists — `Create()` therefore links the ADK session to that live task CRD (all name-keyed state uses the linked name), so the backstop sees the real retention boundary for early-CRD sessions too; the mid-read sweep/delete window is closed by a post-delegate-read eligibility recheck (r5027208763), and each session's commit+gauge effects are serialized per-CRD (r5027208770) — pinned by IT-AF-2903-OWNER-013/014/015.

Honest observation recorded with the ruling — **enforced as of round 4** (#2908 CodeRabbit r5018750457, owner-ruled): the TTL reconciler's delete-then-sweep call order makes `PruneTerminalEntries`' not-found branch the retention-deletion event; it now drops the process-local read-eligibility state (`crdIndex`, `pendingConfigs`, `appNames`) so owner resolution and the transcript read fail closed `not_found` at the deletion event itself (pinned by IT-AF-2903-OWNER-008). Terminal-phase sessions keep their entries while the CRD exists — readable-while-retained is untouched. **Round-5 backstop (CodeRabbit r5024911314):** a transient sweep failure (the uncached read erroring non-NotFound) can leave the process-local entries intact after the CRD is deleted — `GetTranscript` therefore verifies via `verifyRetentionState` that a materialized session's CRD still exists (using the UNCACHED reader, so a stale informer cache cannot mask the deletion) before serving; a NotFound fails closed `not_found`, a transient error fails closed `unavailable`. The deletion event ends replay through both the sweep and the read-time backstop.

The issue-text wording ("terminal retention deletion ⇒ missing") was over-read by tooling as "check `Status.Phase` and 404 on terminal"; the ruling confirms the deletion-event reading.

### Ruling 3 — approval_ref is a candidate key; server-side grounding is the follow-up

`payload.approval_ref` is projected from the stored `kubernaut_present_decision` `rr_id` argument, which the decision tool documents as an ambient cross-phase hint it ignores. Accepted for this read:

- The marker is a *candidate* key. Console #406 verifies it against the authoritative approvals service read before rendering a link; a hallucinated hint fails to pair (no link rendered — harmless direction, never grants authority), and a missing hint means no marker.
- The long-term fix is filed as #2909: ground `rr_id` server-side in the existing phase guard (`enforceGroundingGuard` / `canonicalGroundedRCA` pattern — overwrite the model hint with the session's verified RR identity at `present_decision` time). No wire-contract change; no console repin when it lands.
- Console-side verification is **permanent**, not transitional: pre-change sessions' stored `rr_id` remains a hint forever (forward-only, same as `message_id`), and verification stays as defense-in-depth for post-change sessions.

### Ruling 4 — see DD-AF-025

The DS version-skew audit-acceptance finding (a new AF emitting an audit event type an older DS rejects) is ruled out of scope by the same-version deployment policy's ordered upgrade procedure — captured as DD-AF-025.

### Ruling 5 — round-3: filter composition amended to floor-then-tail (owner, 2026-12-22)

CodeRabbit round-3 counterexample (verified against the pinned ADK store,
`session/inmemory.go`): the store applies its tail window BEFORE the after
floor and assumes sorted appends, so with out-of-order appends
`E0(T), X(T-1), E1(T)` a delegated `after=T, tail=1` fetch silently drops
the floor-qualifying E0 and returns E1 with `truncated=false`. Owner
ruling: AF composes the window client-side — inclusive floor first, then
tail — so a cut of floor-passing events is always visible, and the pinned
spec's filter-composition prose (apifrontend-v1.yaml) is amended to match
(schema unchanged; console repin coordinated on kubernaut-console#402).
Observable results are identical to the old composition for sorted
(monotonic) appends; out-of-order floor cases flip `truncated` false→true
— intended, and reflected in the read audit trail.

### Ruling 6 — round-3: message_id stability is implemented, not residual

Replay numbering now counts cut tie-group parts from the group's full base
(dropped-head offsets matching the live bridge's `groupBase`), so a stored
event carries one `message_id` at every tail size and matches the live
bridge. The round-2 residual "tail-window tie-group split" (BR-INTERACTIVE
residual #3) and the nil-part index divergence (residual #4) are both
fixed — the numbering now matches the live bridge for cut tie groups and
nil part slots alike. **Qualification (round 4, r5018750473):** this
parity does not extend to the accepted duplicate long-running call
residual (residual #5, upstream google/adk-go#3095) — a surviving thought
after a duplicate decision part can carry live sequence 0 against replay
sequence 1, so the cut-offset fix must not be read as parity for every
stored event. The spec's "stable across reads" sentence is now
backed by IT-AF-2903-OWNER-004/006/007 and UT-AF-2903-009 (including the
nil-slot and cross-tail parity probes). The console's
conservative truncated-page unkeyed-append rule (#402) stays in force for
this PR; relaxing it (truncated pages stitch by exact key) is a console
follow-up once the amended spec pins.

### Ruling 7 — round-4: audit admission loss on a successful read is a bounded, observable residual

If the shared `BufferedAuditStore` stays full beyond the bounded admission
wait (#2844 design), the transcript read's audit record is rejected at
admission while the handler still serves HTTP 200 — a lost AU-2/AU-3
attribution record for a successful read, even on a same-release deployment
(#2908 CodeRabbit architecture finding, Major). This is NOT covered by
DD-AF-025 (which covers version-skew schema rejection only).

Owner ruling: **accepted as a bounded, observable residual for this PR.**
- The loss is observable and alertable: the shared store increments
  `audit_events_dropped_total` (pkg/audit/metrics.go) on every admission
  rejection, and the AF store adapter logs the rejection with event type
  and correlation id (store_adapter.go).
- The durable fix — audit-acknowledgment-before-disclosure (refuse the
  transcript when the record cannot be admitted) — changes the read's
  availability semantics and gets its own TDD cycle, not a rider on #2908.
- Durable audit persistence (Redis/Valkey-backed buffering) is already
  planned: #1237.

## Consequences

- Review threads on PR #2908 carry the discussion record; this DD and BR-INTERACTIVE-013's rulings section carry the authoritative decisions.
- Any future change to the 403/404 split, terminal-phase readability, or approval_ref semantics must amend this DD and the pinned spec together, and coordinate a console repin.
- #2909 tracks the approval_ref grounding work with its own TDD cycle.
