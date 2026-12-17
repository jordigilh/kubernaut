# Spike: registry-lock contention of the guarded namespace read (#2869)

**Date**: 2026-12-17
**Branch**: `fix/2869-2870-fenced-read-lock-waits`
**Issues**: #2869 (this spike), #2870 (sibling follow-up, implemented in the same branch)
**References**: PR #2860 / #2858 (fenced-read bounded re-read), DD-FLEET-017 (same-registration-proof mandate), #2660 (execution-uncertainty rule), BR-SCOPE-001, FedRAMP AC-4, SI-10, SOC2 CC7.2

## 1. Question

Issue #2869 asks two things about the availability/recovery tradeoff receipted
in PR #2860's review:

1. **Measure**: is the registry-lock contention of the guarded namespace read
   observable in practice? (The namespace inheritance read runs INSIDE
   `EAIGWRegistry.WithCurrent`'s exclusive lock; a slow reply holds up other
   clusters' checks in the same FMC instance.)
2. **Assess**: would moving the namespace read outside the guard, with
   post-read proof revalidation, be a better design — and what new
   correctness surface does the double-rotation window create?

## 2. Measurement (BENCH-FMC-2869-001)

Benchmark: `pkg/fleet/scopecache/benchmark_test.go`
(`BenchmarkFencedReadRegistryLockContention` / `...Baseline`), manual-only
per the AGENTS.md native-benchmark exception — never a CI gate.

Setup is the full production path, not a unit fake: a real `EAIGWRegistry`
driven by an httptest LIST/WATCH fixture (two registrations, east and west),
miniredis + the `redisfault` proxy on the real wire, a real
`ValkeyStatusStore` with committed partitions (east: verified-absent resource
+ managed namespace → drives the guarded namespace read; west: labeled
resource → single-read check), and a real `scopecache.Client` wired to the
real registry guard. Per iteration, east's namespace reply is held at the
wire for 50 ms inside the guard; the benchmark measures west's end-to-end
`Check` wait and hard-fails on two contention gates: west must NOT have
completed while the hold was still active (a non-contending west is caught,
not measured), and west's wait must be ≥ hold − slack.

**Results** (Apple M2 Pro, `go test -bench=BenchmarkFencedReadRegistryLock
-benchtime=100x -count=3`, 2026-12-17; stable across runs):

| Metric | Value |
|---|---|
| West check latency, baseline (no contention) | 312,258 ns/op ≈ **0.31 ms** |
| West check latency, east's namespace reply held 50 ms | **52.30–52.50 ms** (`west-wait-ms/op`) |
| Contention gates | both passed every iteration |

**Interpretation**: the contention is observable at essentially full
strength. An unrelated cluster's scope-check waits for the *entire* duration
of the in-guard namespace read stall (≈160× baseline here, run-dependent) because
`WithCurrent` holds the registry write lock across the read and Go's RWMutex
writer priority blocks west's first `Snapshot` (RLock). During rotation
windows the #2858 bounded re-read multiplies the guarded read windows — up to
`fencedReadMaxAttempts` (3) attempts, with the `fencedReadRetryBudget` (1 s)
starting only at the first proof change (the first attempt runs under the
caller's own deadline alone). Those constants bound retry admission and
in-flight socket reads; they do NOT bound the registry lock wait, which
continues past any deadline until the holder releases, and the FMC handler's
request budget bounds only what the caller can observe — never server-side
completion.

Bounds that keep this an availability (not correctness) issue, per the #2860
receipt — stated precisely (CodeRabbit review, PR #2872):

- The namespace read itself is bounded on the socket by its derived
  deadline (`ContextTimeoutEnabled`, UT-FMC-2858-015). The registry lock
  wait is a different quantity: `Snapshot`'s RLock and a queued `WithCurrent`
  acquisition do NOT observe cancellation, so a waiter's own deadline cannot
  end its wait — the wait ends when the holder releases, which the holder's
  read deadline bounds. The #2870 change removes only the script-admission
  portion of the wait; the registry portion remains by design.
- The FMC handler budget derives a request deadline that clamps the re-read
  cycle's admission, but a synchronous `Check` already inside a lock wait can
  continue past the caller's HTTP deadline: the caller's connection sees a
  transport error or the typed retryable unavailable when it returns — never
  a stale authorization (AC-4) — while the server-side check finishes on its
  own. The handler deadline does not bound registry mutex waits.
- #2870 (same branch) removes the adjacent wait: script-manager admission is
  now deadline-aware, so a fenced-read retry never queues behind a stalled
  `SCRIPT LOAD` past its own deadline.

## 3. Assessment: unguarded namespace read + post-read revalidation

### 3.1 The design alternative

Move `mapNamespaceInheritance`'s namespace read OUT of the
`WithCurrent` callback:

```
attempt:
  snapshot := registration.Snapshot(cluster)          // RLock, unguarded read
  proof := readiness.PartitionReady(...)
  resourceRecord := ReadVerified(resource)            // unguarded
  namespaceRecord := ReadVerified(namespace)          // unguarded (moved)
  WithCurrent(..., func(_) {                          // guard validates only
    currentProof := readiness.PartitionReady(...)     //    registration +
    return registration unchanged &&                  //    BOTH records'
      readMatchesProof(resourceRecord) &&             //    provenance vs the
      readMatchesProof(namespaceRecord)               //    fresh proof
  })
```

### 3.2 Why it is *nearly* equivalent — and where it is not

Both reads are fenced: `ReadVerified` validates the record's provenance
against the partition proof carried in the request, so records from a
rotated partition come back proof-mismatched (retryable) rather than usable.
The guard then re-derives the current proof and re-checks both records'
provenance against it. A rotation between the two reads invalidates the
namespace record's provenance → retryable proof change, same as today.

The gap is the **double-rotation window** the issue names. Under the current
design the namespace record is read *under* the guard's revision barrier:
the revision the record was proven against is still current at the moment
the decision is derived, because the barrier cannot rotate while the
callback runs. Under the alternative there is an **added interval before
guarded validation** — the unguarded namespace read may return a record
proven against proof P at t2, while the guard re-derives the fresh proof P′
at t4; within that added interval BOTH records' provenance must be
validated against P′, with mismatches mapping to the *existing* retryable
proof-change family (`recheckFencedRead` already maps the resource-record
mismatch, and the namespace mismatch mapping already exists — so no new
mapping surface is added, only a widened validation window). Separately,
the interval *after* the guard releases is shared by both designs
(`attemptFencedRead` already returns its result after `WithCurrent`
releases the lock), so a rotation there can return a decision computed
under a superseded revision in EITHER design — it is not a new
alternative-specific failure mode.

DD-FLEET-017's mandate — namespace inheritance evaluated under the SAME
registration proof as the resource read — is what the guard's revision
barrier provides structurally today. The alternative re-derives that
guarantee by post-hoc validation instead of structural exclusion: correct
if implemented perfectly, but it moves the invariant from "the read cannot
observe a rotated state" to "the validation catches every rotated state",
which is exactly the class of reasoning that #2858's review receipts
identified as a new correctness surface.

### 3.3 What the measurement says about the payoff

The contention the alternative removes is real but bounded:

- **Duration**: bounded by the namespace read's own socket deadline (the #2858
  derived per-check deadline), not by anything the waiter cannot wait out;
  see the precise bounds statement in §2 — the handler deadline does not
  bound the registry mutex wait.
- **Frequency**: not confined to rotation windows. ANY steady-state check
  whose resource record is verified-present *and label-absent* enters
  `mapNamespaceInheritance` under `WithCurrent`, so any slow
  namespace-inheritance read — whatever its cause — can delay other
  clusters; rotation multiplies these guarded windows (up to 3 attempts
  within the 1 s budget) but is not required for contention to occur.
- **Multiplied by**: at most 3 guarded windows per check within the 1 s
  `fencedReadRetryBudget` (which starts at the first proof change). The
  shared 2 s HTTP ceiling bounds what the upstream caller observes, not
  server-side completion — a synchronous `Check` inside a lock wait finishes
  on its own after the caller's connection has gone away.

### 3.4 Recommendation

**Keep the guarded design.** The measured contention is a bounded,
capped-by-the-holder's-socket-deadline availability cost that ANY steady-state namespace-inheritance
read can impose — the benchmark's own scenario is a stable registry with no
rotation; rotation multiplies these windows but is not required for
contention — while the alternative trades a structural correctness guarantee
(DD-FLEET-017 same-proof exclusion) for a validation-based one — reusing the
existing proof-change mapping (`recheckFencedRead` plus the namespace
mismatch mapping) but over a widened validation window whose added
pre-guard interval must be reasoned about on every future change. With #2870's
deadline-aware script admission landed, the remaining lock wait is exactly
the namespace read's own bounded duration. Revisit only if production
telemetry — steady-state or storm-driven (a la #2787) — shows cross-cluster
scope-check tails materially exceeding the namespace read's own budget; any
such move is a CHECKPOINT DD
design decision requiring the double-rotation analysis above as its entry
barrier.

## 4. Reproduction

```bash
go test ./pkg/fleet/scopecache/ -run '^$' \
  -bench 'BenchmarkFencedReadRegistryLock' -benchtime=100x
```

Numbers are machine-dependent; compare `west-wait-ms/op` (contention) with
`ns/op` (baseline) as a delta, not as absolutes.
