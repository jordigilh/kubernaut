# Test Plan: Terminal Publication Pending Until Acknowledged (#2896)

IEEE 829-2008 hybrid. Authority: kubernaut#2896 finding 2 (finding 1 fixed
in PR #2883 commit `9c7456f26`); BRs: BR-AA-KA-065.11 (no silent drop on
out-of-band terminal completion), BR-AA-KA-065.4 (no update silently
dropped). Design authority: DD-AA-KA-001 Gap 2/Gap 4 and the #2814/#2885
addenda; this plan's resolution is recorded as a DD-AA-KA-001 amendment
note in the PR.

## 1. Introduction

### 1.1 Defect

`Dispatcher.OnTerminal` (`internal/kubernautagent/agentsession/dispatcher.go`)
discards `updateStatus`'s `(applied, phase)` result from
`writeTerminalStatus`, then unconditionally unregisters the dispatched-map
entry for non-`UserDriving` snapshots. When the terminal CR status write
fails transiently (Get/Update transport error, conflict exhaustion), the
CR stays non-terminal with no in-memory session to re-publish it: the
`TerminalHook` fires exactly once per winning transition
(`session.Manager.fireTerminalHook`), so nothing ever retries. Only
`TimesOutAt`-set sessions self-heal (`cancelOnTimeout` re-runs per
reconcile of a non-terminal, timed-out CR); `TimesOutAt`-unset sessions
(operator cancel) have no repair path. This is a silent drop of a terminal
outcome — the exact class BR-AA-KA-065.11 forbids.

### 1.2 Resolution (approved design, Option A)

Keep terminal publication pending until acknowledged or superseded:

- `writeTerminalStatus` returns `updateStatus`'s `(applied, phase)`.
- `OnTerminal` unregisters only on an acknowledged outcome: `applied`
  (write landed) or `isTerminalPhase(phase)` (someone else terminalized
  the CR). Classification is on `isTerminalPhase`, NOT `phase != ""` — a
  SessionID-identity guard skip returns a non-empty *non-terminal* phase
  and must NOT count as acknowledged (pre-implementation adversarial
  review finding 1). Everything else — transient write failure, identity
  skip, unresolvable lease check — parks the `TerminalSnapshot` in a new
  in-Dispatcher pending-terminal map (keyed by remediationID, attempt
  identity = sessionID) and leaves the dispatched entry registered.
- Retry is reconcile-driven: `Reconcile` already requeues every
  non-terminal AgentSession every `resyncInterval` (30s), so a
  goroutine-launched pending-retry pass per Reconcile self-heals without
  a new ticker lifecycle (review verdict: driver (b)). The retry
  re-establishes every qualification at consumption time: attempt-identity
  (`dispatched[rem].sessionID` match, with the empty-`sessionID`
  re-registration window counted as superseded — findings 5, 8), CR
  existence (NotFound → abandon), terminal phase (superseded → clear),
  and dispatch-Lease ownership re-checked TRI-STATE (owner → write;
  confirmed not-owner → superseded, clear; check errored → keep pending)
  — finding 2. The pending map is never touched while holding
  `dispatchedMu` across I/O (finding 4): snapshot under the lock, I/O
  outside, re-acquire to finalize.
- Retry lifetime is bounded: at most one attempt per resync cycle (a
  per-entry in-flight flag under `dispatchedMu` prevents concurrent
  delivers, and a per-entry `nextAttemptAt` set one `resyncInterval`
  after each failed attempt keeps watch-event bursts from burning the
  budget faster than the cadence); a requeue inside the spacing window
  skips one cycle, so the quiescent cadence is ~2 cycles per attempt and
  the budget spans at most ~20 x `resyncInterval` (~10 minutes at 30s,
  inside the 15-minute dispatch-Lease duration). On exhaustion the entry
  is cleared + unregistered with an Error log carrying remediationID,
  sessionID, and attempt count (findings 6, 7 — the observable fail-open
  endpoint; no new metric, documented in the DD amendment note).
- Deletion closure (finding 3): a pending entry is abandoned
  (cleared + unregistered) when its CR is not found on retry, when
  `Reconcile` sees NotFound, and via an explicit sweep in
  `reconcileDelete` after `cancelOnDelete` (whose force-cancel hook can
  itself synchronously park an entry against a deleting CR).
- `StatusUserDriving` snapshots never enter the pending machinery (not
  terminal publication).
- The restart residual is accepted and documented: pending entries are
  in-memory, matching DD-AA-KA-001 Gap 4's deliberate in-memory-ownership
  model; for `TimesOutAt`-unset sessions the restart-boundary safety net
  is AA's own `checkInvestigationTimeout` backstop (~25m) (finding 7).

### 1.3 Constraints (invariants the fix must not weaken)

- **446fa24 guard (generalized)**: no reason-less terminal writer. The
  retried snapshot carries `CancelReason`/`Error`/`EvidenceStatus`/
  `Reason` classification verbatim (#2814 + #2885: both terminal writers
  yield the same `Reason=TimesOutExceeded` marker regardless of which
  wins).
- **Gap 2 single-commit-point**: the retry is the *same* logical write
  re-delivered, not a new writer; the terminal-phase guard keeps replay
  idempotent.
- `cancelOnTimeout`'s direct `Failed` write (deliberately bypassing hook
  machinery, DD-AA-KA-001 Gap 4) remains untouched; a pending retry that
  observes its terminal write no-ops and clears (same-reason invariant
  makes either winner equivalent downstream).

## 2. Scope

Production: `internal/kubernautagent/agentsession/dispatcher.go`,
`internal/kubernautagent/agentsession/status_writer.go` (return-value
threading), DD-AA-KA-001 amendment note. No CRD schema change; no
`cmd/` wiring change (hooks already registered in
`cmd/kubernautagent/agentsession_wiring.go:180` — CHECKPOINT W verified by
the wiring-path IT below).

## 3. Test Scenarios (requirements-based)

All UT in `internal/kubernautagent/agentsession/`
(Ginkgo/Gomega, fake client + `interceptor.Funcs` fault injection —
established package harness). Wiring cell
`terminal_pending_wiring_2896_test.go`; white-box cells
`terminal_pending_2896_test.go` (`package agentsession`, mirroring
`cancel_reason_2885_test.go`). IT exercises the production
`Reconcile -> OnTerminal -> writeTerminalStatus` path end-to-end with a
fault-then-recover client. The `cancelOnTimeout` summary-log
classification change (`isTerminalPhase(phase)` for `phase != ""`) is
defensive and behavior-equivalent today — its mutate returns false only
on an already-terminal phase, so no new cell is manufacturable without
fabricating an unreachable state; the existing UT-AA-2815 cells pin the
reachable log behavior.

| ID | Scenario (BR) | Tier | Proves |
|----|---------------|------|--------|
| UT-KA-2896-001 | Terminal write fails transiently → dispatched entry stays registered, snapshot parked (065.11) | Unit | No silent drop: the outcome remains publishable |
| UT-KA-2896-002 | Retried write lands → pending cleared, entry unregistered, CR terminal with verbatim Reason/Error/Evidence (065.11, #2885 marker) | Unit | Acknowledged publication completes the handshake |
| UT-KA-2896-002b | Parked Cancelled+reason snapshot republishes with Reason, Error and EvidenceStatus verbatim | Unit | #2814/#2885 guard: no reason-less retried writer |
| UT-KA-2896-003 | Retry observes already-terminal CR (cancelOnTimeout direct write won) → pending cleared, entry unregistered, terminal status untouched | Unit | Supersede-by-terminal no-op; same-reason invariant |
| UT-KA-2896-004 | Newer attempt identity registers (recovered dispatch) → old pending entry superseded and cleared | Unit | Supersede-by-identity |
| UT-KA-2896-005 | CR NotFound during retry → pending cleared, no further retries | Unit | Mute publication for a gone object |
| UT-KA-2896-005b | reconcileDelete sweep releases a pending publication against a deleting CR | Unit | Deletion closure incl. hook-parked entries |
| UT-KA-2896-006 | `StatusUserDriving` snapshot with failing write → NOT parked, entry NOT unregistered (pre-existing behavior) | Unit | Interactive hold stays out of scope |
| UT-KA-2896-007 | Permanently-failing write → bounded retries, observable Error log on exhaustion, entries released | Unit | No silent infinite retry |
| UT-KA-2896-008 | Pending retry preserves SessionID-identity guard: CR re-dispatched with a fresh SessionID rejects the stale snapshot write | Unit | Consume-time re-verification of identity |
| UT-KA-2896-009 | Lease check unresolvable at OnTerminal → snapshot parked, not dropped; confirmed not-owner → superseded, not parked | Unit | Tri-state lease ownership (review finding 2) |
| UT-KA-2896-009b | Deliver path's known not-owner branch clears pending but keeps the dispatched entry | Unit | Pre-#2896 keep-entry behavior on the retry path |
| UT-KA-2896-010 | OnTerminal against an already-deleted CR abandons instead of parking | Unit | No both-map leak for a gone CR (OCR round 1) |
| UT-KA-2896-011 | A stale deliver cannot delete a newer pending snapshot for the same remediationID | Unit | Identity-guarded supersede delete (OCR round 2) |
| UT-KA-2896-012 | An in-flight deliver blocks overlapping retries from double-consuming the budget | Unit | One attempt per resync cycle (OCR round 2) |
| UT-KA-2896-013 | A stale park cannot clobber a newer attempt's pending entry; a matching park refreshes its own | Unit | Identity-guarded park write (OCR round 3) |
| UT-KA-2896-014 | A UserDriving acknowledgement does not clear a concurrently parked cancellation snapshot | Unit | UserDriving owns no pending machinery (CodeRabbit PR #2915) |
| UT-KA-2896-015 | `nextAttemptAt` spaces retries one resync interval apart regardless of event bursts | Unit | Budget consumed per cadence, not per event (CodeRabbit PR #2915) |
| IT-KA-2896-001 | Full production path: dispatch → terminal hook fires with SubResourceUpdate faulted → fault clears → reconcile/retry publishes terminal status with reason | Integration | Wiring: pending machinery reachable through production entry points |

Coverage matrix numerator/denominator: 19 of 19 in-scope scenarios (18
UT + 1 wiring IT); all critical (001, 002, 002b, 003, 008, 009) at 100%.
Cells are white-box
(`package agentsession`, mirroring `cancel_reason_2885_test.go`) so
pending/dispatched map state is asserted directly; the wiring cell runs
black-box through `Reconcile`.

## 4. Discriminating-cell notes

Each cell names the line-level defect it catches that a broader test would
not: 001 catches the unconditional unregister (the bug under fix); 003
catches a retry that overwrites cancelOnTimeout's direct write (reason
regression); 008 catches a retry that trusts lookup-time identity
(TOCTOU); 007 catches an unbounded silent loop (goroutine leak class).
RED is confirmed pre-fix for the bug-fix cells (001/002 must fail on
`origin/main` behavior).

## 5. Gates

`go build ./...`; `golangci-lint run --timeout=5m`; package unit suite;
`make lint-test-patterns`; adversarial post-implementation loop; OCR pass
at 0 open findings before PR (per methodology Tier 1 #5).
