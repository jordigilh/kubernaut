# Test Plan: Write-Time Lease-Identity Fencing for Terminal Status Writes (#2922)

IEEE 829-2008 hybrid. Authority: kubernaut#2922 (CodeRabbit PR #2915
architecture finding A, owner-accepted residual); BRs: BR-AA-KA-065.11 (no
silent drop on out-of-band terminal completion), BR-AA-KA-065.4 (no update
silently dropped), BR-AA-KA-065.3 (dispatch-Lease ownership arbitration).
Design authority: DD-AA-KA-001 Amendment #2896 (residuals section); this
plan's resolution is recorded as a DD-AA-KA-001 amendment note in the PR.

## 1. Introduction

### 1.1 Defect

`Dispatcher`'s terminal-write paths — `OnTerminal` and the pending-publication
retry `deliverPendingPublication` (`internal/kubernautagent/agentsession/
dispatcher.go`) — check dispatch-Lease ownership (`checkDispatchLeaseOwnership`)
and then write `AgentSession.Status` (`writeTerminalStatus` /
`status_writer.go` `updateStatus`) non-atomically. If another replica reclaims
the Lease between the check and the write AND the CR's `Status.SessionID` is
empty or stale, the former owner's terminal outcome can land and the
successor's dispatch/terminal writes no-op on the terminal phase. Through the
#2896 retry path this window is narrowed, not structurally closed: reclaim
can also arrive earlier than the Lease duration via the epoch-aware path
(`dispatchLeaseNeedsReclaim` permits takeover while the dispatch Lease is
still fresh, if the former owner's epoch Lease is stale — e.g. a crashed
replica whose in-memory pending queue is lost anyway), and the pending
budget bounds delivery ATTEMPTS, not elapsed lifetime (delayed reconciles or
slow API calls extend it). Under the healthy assumptions stated for the
quiescent case (a live owner renewing both Leases, scheduling at the ~30s
resync cadence), the ~10-attempt budget typically exhausts before a
live-owner takeover is possible; that is a typical-case bound, not a
guaranteed ordering. The residual exposure is the ORIGINAL OnTerminal
check→write window, pre-existing and unchanged by #2895/#2896 — this change
narrows it to the fence's single Lease-read-to-Update round trip; it does
not eliminate the storage-level race (a reclaim in that final window can
still slip through because a Lease update does not bump the AgentSession's
resourceVersion — see the DD amendment's accepted-residual note).

### 1.2 Resolution (issue's approved fix direction)

Write-time fencing inside the status update, mirroring the consume-time
re-verification discipline the pending machinery already applies to attempt
identity:

- `updateStatus` is refactored into an internal form that optionally accepts
  a fence evaluated before EVERY mutate attempt inside the conflict-retry
  loop (re-established at consumption time, including on conflict retry).
  Plain `updateStatus` delegates with a nil fence — existing callers keep
  their exact current behavior.
- The fence re-runs the existing tri-state `checkDispatchLeaseOwnership`
  against `d.holderIdentity`, with a context marker
  (`leaseFenceContextKey`) distinguishing the fence's Lease Get from the
  caller's qualification check (call-site-scoped test interception; the
  fenced-write log line itself carries the tri-state owner/known outcome
  directly and never reads the marker).
  Fence outcomes: known not-owner → mutate never runs, `(false, "")` returns
  (the same contract as "nothing landed"); unknown → same. Both park in the
  caller and converge through the existing pending-retry machinery, whose own
  qualification check re-runs and clears on a confirmed not-owner
  (pre-#2896 keep-entry behavior preserved).
- `writeTerminalStatus` keeps its 3-arg signature (the #2885 cells call it
  directly, unfenced — those cells seed no dispatch Lease, so an
  unconditional fence would spuriously block them); the two production
  callers (`OnTerminal`, `deliverPendingPublication`) use the new
  `writeTerminalStatusFenced` with the fence for their key. The
  `StatusUserDriving` branch is fenced too: a not-owner replica has no more
  business writing an interactive hold than a terminal phase.
- The pre-write qualification check (`checkDispatchLeaseOwnership` in
  `OnTerminal` / `deliverPendingPublication`) is intentionally retained: it
  preserves the existing tri-state park/supersede classification and logs
  (UT-KA-2896-009 / 009b pin that behavior), leaving the fence as a
  strictly-narrower second gate. Cost: one extra successful Lease Get per
  normal terminal write.
- Budget interaction (accepted): each `updateStatusFenced` attempt shares one
  10s deadline between the fence (worst case ~6.3s: 3 Lease Gets with backoff)
  and the write itself, and a fence that resolves unknown parks and consumes
  one bounded-budget attempt — a second unknown source the #2896 budget math
  did not account for. The outcome is park/retry (never loss); the
  exhaustion endpoint is the pre-existing observable fail-open
  (`bumpPendingPublicationAttempt`), unchanged.
- Observability (SOC2 CC7.2): a fenced-off write logs
  "status write fenced: dispatch lease ownership not confirmed at write time"
  with `owner`/`known` values, so a postmortem can distinguish a lost lease
  mid-write from an apiserver error.

### 1.3 Sibling-writer sweep (writer-by-writer disposition)

Every writer of `AgentSession.Status` and its fence disposition. "Fenced"
means the write is gated on write-time lease ownership; each unfenced row
carries an explicit accepted-risk justification.

| Writer | Path | Disposition |
|--------|------|-------------|
| Terminal outcome (Completed/Failed/Cancelled/UserDriving) | `OnTerminal` → `writeTerminalStatusFenced` | **Fenced** (this PR) |
| Pending terminal retry | `deliverPendingPublication` → `writeTerminalStatusFenced` | **Fenced** (this PR) |
| `cancelOnTimeout` direct Failed write | dispatcher.go `updateStatus` mutate | **Accepted risk, unfenced.** Deliberately replica-independent so timeout enforcement survives a KA restart that wipes the dispatched map (dispatcher.go:596-599); the outcome is deadline-deterministic and equivalent to any other terminal writer under the #2885 same-Reason invariant. A fenced pending publication sitting parked while cancelOnTimeout terminalizes converges via `deliverPendingPublication`'s `isTerminalPhase` branch (supersede-by-terminal), not the lease branch. |
| `writeDispatchedStatus` (SessionID/Phase=Investigating) | dispatch → `updateStatus` | **Accepted risk, unfenced.** Runs immediately after this replica WON the Lease; a takeover inside that window requires a stale-lease reclaim concurrent with the winner's own dispatch. Non-terminal and self-healing: the successor's own `writeDispatchedStatus` with `recovered=true` replaces a stale SessionID, and the empty-SessionID window (`Status.SessionID == ""`) does not block the successor's terminal write. Pre-existing, out of #2922's terminal-write scope. |
| `writeFailedStatus` (dispatch-start failure) | dispatch error path | **Accepted risk, unfenced.** Runs only after `acquireDispatchLease` succeeded and `session.Manager` rejected the start — this replica is the Lease holder by construction; `deleteDispatchLease` immediately follows. Non-terminal-to-no-one: the CR had no live attempt. |
| `OnInteractiveUpgrade` (Interactive/ActingUser metadata) | dispatcher.go:1380 | **Accepted risk, unfenced.** Has no ownership check today (pre-existing); writes only human-takeover metadata on a non-terminal CR and never terminalizes. A not-owner replica's marker is benign and corrected by the current owner's subsequent status writes. Fencing it is new behavior beyond #2922's terminal-write scope; revisit with #2923's DD if the owner wants uniform fencing. |
| AF `AgentSessionTerminalCloseReconciler` | finalizer metadata (not Status) | Out of scope: AF never writes `Status`. |

## 2. Scope

Production: `internal/kubernautagent/agentsession/dispatcher.go`,
`internal/kubernautagent/agentsession/status_writer.go`. No CRD schema
change; no `cmd/` wiring change (the two fenced call sites are existing
production paths already wired through `cmd/kubernautagent/
agentsession_wiring.go`; CHECKPOINT W: no new components, IT-KA-2896-001
still exercises the production `Reconcile → OnTerminal → writeTerminalStatus`
path end-to-end). DD-AA-KA-001 amendment note in the PR records the residual
NARROWING and its accepted-residual disposition — it does not claim closure
(see §1.1's storage-level race note).

## 3. Test Scenarios (requirements-based)

All UT extend `internal/kubernautagent/agentsession/terminal_pending_2896_test.go`
(white-box, package agentsession — established harness: `faultKnobs2896`
atomic knobs, `seed2896`, interceptor fault injection). New knobs are
call-site scoped via the fence context marker — the interceptor flips/fails
only Lease Gets carrying `leaseFenceContextKey`, so the qualification check
always observes the pre-takeover state and the fence observes the
post-takeover state; no global Get counters (adversarial-review finding 5).

| ID | Scenario (BR) | Tier | Proves |
|----|---------------|------|--------|
| UT-KA-2922-001 | OnTerminal: Lease holder flips between the qualification check and the write-time fence → write must NOT land; snapshot parks; fenced-off log emitted | Unit | Write-time fencing removes the qualification→write window, narrowing the takeover race to the fence's final read→update round trip (065.3, 065.11) |
| UT-KA-2922-002 | Pending-retry deliver: same takeover inside the retry's check→write window → write no-ops and stays pending; next retry sees the flipped holder, confirms not-owner, clears pending (keeps dispatched entry) | Unit | Fenced no-op converges through the existing tri-state machinery (065.11) |
| UT-KA-2922-003 | Fence unresolvable (Lease Get fails only at the fence) → write does not land, stays pending; converges to acknowledged once the fault clears | Unit | Unknown-ownership fence outcome parks, never silently drops (065.11) |
| UT-KA-2922-004 | Happy path: no faults, OnTerminal write lands Completed through the fenced writer; maps clear | Unit | The fence never spuriously blocks a legitimate owner (065.4) |
| UT-KA-2922-005 | UserDriving interactive-hold write with an unresolvable fence read → marker still lands, never parked, never unregisters | Unit | The interactive hold stays best-effort (no unretried drop path — CodeRabbit PR #2926) |

Coverage matrix: 4 of 4 in-scope scenarios; all critical (001, 002, 003)
prove the fencing contract. RED confirmed pre-fix for the bug-fix cells
(001/002/003 fail on origin/main behavior: no fence exists, the knob never
fires, the stale write lands).

## 4. Discriminating-cell notes

001 catches an unfenced terminal write (the bug under fix) — on current
origin/main there is no second, marked Lease Get, so the flip knob never
fires and the write lands Completed, failing the phase assertion. 002
catches a fence that only covers OnTerminal but not the retry deliver path.
003 catches a fence whose unknown outcome is treated as "write anyway" or
drops the snapshot without parking. 004 catches a fence that breaks the
normal path (e.g. a marker accidentally applied to the qualification check,
which would see the flipped/failed state of cells 001-003's knobs).

## 5. Gates

`go build ./...`; `golangci-lint run --timeout=5m`; package unit suite;
`make lint-test-patterns`; adversarial post-implementation loop; OCR pass
at 0 open findings before PR (per methodology Tier 1 #5).
