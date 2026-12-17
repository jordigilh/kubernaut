# Test Plan: Deadline-aware script-manager admission (issue #2870)

> **Template Version**: 2.0 — Hybrid IEEE 829-2008 + Kubernaut
>
> Based on IEEE 829-2008 (Standard for Software and System Test Documentation) with
> Kubernaut-specific extensions for TDD phase tracking, business requirement traceability,
> and per-tier coverage policy.

**Test Plan Identifier**: TP-2870-v1.0
**Feature**: Deadline-aware admission for the scopecache `ScriptManager` load critical section (issue #2870); registry-lock contention measurement and design assessment for the guarded namespace read (issue #2869)
**Version**: 1.0
**Created**: 2026-12-17
**Author**: Kubernaut agent session (reviewed through 3 adversarial plan-review rounds)
**Status**: Active
**Branch**: `fix/2869-2870-fenced-read-lock-waits`

---

## 1. Introduction

### 1.1 Purpose

After a definitive NOSCRIPT reply, an admitted fenced-read retry takes the
`ScriptManager` mutex before it can issue its read. Today that wait is not
deadline-aware: if the concurrent holder is blocked on a stalled `SCRIPT LOAD`
reply, a caller whose own deadline has expired still queues behind it and the
server's eventual fail-closed result may not reach the HTTP caller inside its
budget. This plan proves the fix: admission to the load critical section
rejects fast with the typed unavailable result when the caller's context has
expired or expires while queued, while preserving the #2660
execution-uncertainty rule (reload reissues only after a definitive NOSCRIPT
reply, never after a lost reply). Issue #2869 is a measurement + assessment
deliverable (no design change): a native Go benchmark quantifies the
registry-lock contention of the guarded namespace read and a written
assessment analyzes the unguarded-read alternative.

### 1.2 Objectives

1. **Fast typed rejection**: a caller whose context is expired at admission,
   canceled, or whose deadline elapses while queued behind a stalled load,
   receives `ErrScriptUnavailable` wrapping its `ctx.Err()` without issuing a
   `SCRIPT LOAD` of its own.
2. **Recovery preservation**: the definitive-NOSCRIPT recovery still forces an
   unconditional `SCRIPT LOAD` (a stale-true in-memory `loaded` flag after a
   server-side `SCRIPT FLUSH` must reload), and lost replies are never
   replayed (UT-FMC-REPLAY-001..004 stay green).
3. **Fail-closed surface unchanged**: the admission rejection maps to the
   existing typed outcomes (`RepairFailureScriptUnavailable` retryable at the
   store level; `cache_error` + `ctx.Err()` at `Client.Check` level) — scope
   decisions stay fail-closed (FedRAMP AC-4), defect identities are not
   rewritten (SI-10).
4. **Measurement (#2869)**: cross-cluster scope-check tail-latency deltas
   (held vs baseline) are recorded in `docs/spikes/` with the assessment.

### 1.3 Success Metrics

| Metric | Target | Measurement |
|--------|--------|-------------|
| New UT pass rate | 100% | `go test ./pkg/fleet/scopecache/...` |
| Regression (REPLAY-001..004, 2858-015..028) | 100% pass, unmodified | `go test ./pkg/fleet/scopecache/...` |
| Scenario coverage (in-scope UT scenarios) | 100% critical; >=90% overall | matrix in §6 |
| Benchmark | numbers recorded + blocked-assertion holds | manual `go test -bench` |

---

## 2. References

### 2.1 Authority (governing documents)

- BR-SCOPE-001: fenced scope-read contract (fail-closed, presence-aware)
- DD-FLEET-017: fleet inventory projection — same-registration-proof mandate
  for namespace inheritance
- Issue #2870: scopecache: make Valkey script-manager admission deadline-aware
- Issue #2869: fmc/scopecache: measure registry-lock contention of the guarded
  namespace read; assess post-read proof revalidation
- PR #2860 / #2858: fenced-read bounded re-read (receipts for both limitations)
- #2660 execution-uncertainty rule; #2592 never-retry-a-defect mandate

### 2.2 Cross-References

- [Testing Strategy](../../../.cursor/rules/03-testing-strategy.mdc)
- [Integration/E2E No-Mocks Policy](../../testing/INTEGRATION_E2E_NO_MOCKS_POLICY.md)
- [Testing Guidelines](../../development/business-requirements/TESTING_GUIDELINES.md)

---

## 3. Risks & Mitigations

| ID | Risk | Impact | Probability | Affected Tests | Mitigation |
|----|------|--------|-------------|----------------|------------|
| R1 | Queued-deadline tests let the probe caller itself acquire the gate and stall inside `loadLocked`, making the failure shape depend on go-redis error wrapping (nondeterministic) | Flaky / wrongly-expecting UT | Medium | UT-2870-002a/002b/003, IT-2870-001 | Every queued scenario names an explicit **first holder goroutine** (unbounded ctx) that acquires the gate and stalls on the held `script:load` reply; the probe caller queues behind it |
| R2 | The bootstrap variant's loaded-recheck breaks NOSCRIPT recovery (stale-true skip) | Recovery regression (BLOCKER from plan review round 1) | High if unaddressed | UT-2870-004, UT-FMC-REPLAY-003/004 | Two gate-wrapped variants: recheck-skip only on the bootstrap path; the NOSCRIPT recovery path forces the reload unconditionally |
| R3 | Lock-order inversion between the gate and the `loaded` mutex deadlocks eval | Deadlock | Low | all UTs | Ordering rule: never hold the `loaded` mutex while acquiring the gate; only gate → mutex |
| R4 | 002b choreography misses the re-read window (budget elapses before attempt 2) | Test never reaches the admission path | Medium | UT-2870-002b | Flush + holder-stall choreography completes inside the ~100ms backoff / 1s budget envelope; deterministic hooks, not sleeps, drive transitions |
| R5 | Leaked gate-holder goroutine pollutes the next spec | Cross-spec contamination | Low | all queued UTs | Post-test drain: release the hold (or `proxy.Close`, which unblocks held replies) and wait for the holder goroutine before the spec ends |

### 3.1 Risk-to-Test Traceability

R1 → UT-2870-002a/002b/003, IT-2870-001 · R2 → UT-2870-004/005, REPLAY-003/004 ·
R3 → all · R4 → UT-2870-002b · R5 → all queued UTs.

---

## 4. Scope

### 4.1 In scope

- `pkg/fleet/scopecache/atomic_script.go` — gate-based load critical section
- `test/testutil/redisfault/proxy.go` — `script:load` verb classification
- `pkg/fleet/scopecache/atomic_script_red_test.go` — new UT lane
- `pkg/fleet/scopecache/benchmark_test.go` — BENCH-FMC-2869-001 (manual only)
- `docs/spikes/` — #2869 measurement record + assessment

### 4.2 Out of scope

- The guarded namespace-read design itself (issue #2869 is measure + assess;
  any redesign requires CHECKPOINT DD approval)
- `atomicCommand.NoRetry` and the lost-reply never-replay machinery
- The registry lock discipline (`WithCurrent`) beyond measurement

---

## 5. Test Design

All UT/IT lanes: Ginkgo/Gomega BDD, miniredis (real Lua interpreter) + the
`redisfault` proxy on the real wire, zero mocks beyond the established
registration-guard fakes (`rotatingRegistrationGuard`,
`cleanReadiness`). `loaded==false` at scenario start unless stated otherwise.

### 5.1 Unit tests (`pkg/fleet/scopecache/atomic_script_red_test.go`)

| TC ID | Scenario | Preconditions | Expected Result |
|-------|----------|----------------|-----------------|
| UT-FMC-2870-001 | Expired-at-entry ctx on the admission path | fresh store (never `LoadScript`); proxy, no hold | fast `ErrScriptUnavailable` wrapping `ctx.Err()`; zero `script:load` wire calls from the probe |
| UT-FMC-2870-002a | Caller-owned deadline elapses while queued | first holder goroutine (unbounded ctx) stalled on held `script:load`; probe caller has short deadline; then via `Client.Check` with fixture helpers | store level: typed `ErrScriptUnavailable` rejection; Check level: `Reason "cache_error"`, `Retryable true`, `errors.Is(err, ctx.Err())` |
| UT-FMC-2870-002b | Internal `fencedReadRetryBudget` expiry with live caller | script loaded during attempt 1 (fails with proof change via `failFirst:1` guard); between attempts: admin `ScriptFlush` (direct miniredis client), a sacrificial deadline-aborted recovery resets `loaded=false`, `HoldReply("script:load")` armed, and a first holder parked on a stalled bootstrap load — the re-read queues behind it; internal budget elapses | `internalBudgetExpired` consumes the rejection; loop breaks; caller receives attempt 1's retryable `registration_changed`-shaped outcome. Wire note: a queue behind a *forced* reload is not constructible (the proxy holds replies only after backend execution, so the stalled reload has already restored the script); the forced path shares `acquireGate` with the bootstrap path proven by 002a/003/IT |
| UT-FMC-2870-003 | Cancellation while queued | first holder stalled; probe caller's ctx canceled while queued | fast typed `ErrScriptUnavailable` wrapping `context.Canceled` |
| UT-FMC-2870-004 | NOSCRIPT-recovery: stale-true forces the reload; non-blocking ScriptReady; mid-recovery reads complete | **starts loaded==true** (`LoadScript` then `ScriptFlush`); holder goroutine's forced reload stalled on held `script:load`; then a live probe read mid-recovery | the forced reload issues `SCRIPT LOAD` despite `loaded==true`; `ScriptReady()` returns `true` immediately while the reload is stalled; the mid-recovery probe's EVALSHA completes against the already-restored script (no NOSCRIPT-after-recovery, no queue) |
| UT-FMC-2870-005 | Queued behind a successful load → skips redundant SCRIPT LOAD | eval admission path: first holder = a fenced read whose bootstrap load stalls on the held reply; probe = a second fenced read queueing with live ctx then admitted | probe's read succeeds; total `script:load` count stays 1. Note: the store's `LoadScript` is the FORCED recovery entry (see UT-2870-008), so the skip is proven on the eval path |
| UT-FMC-2870-008 | Explicit recovery entry re-verifies despite a stale-true flag | `LoadScript` succeeds, then admin `ScriptFlush`, then `LoadScript` again | the second `LoadScript` re-issues SCRIPT LOAD and re-verifies the digest (Calls goes 1→2); a follow-up read succeeds over the restored script |
| UT-FMC-2870-006 | `ScriptReady` no longer blocks behind an in-flight load (asserted within UT-2870-004) | `loaded==true` (loaded, then flushed); forced reload stalled on held reply | `ScriptReady()` returns `true` immediately while the reload is stalled |
| wire fidelity | `script:load` classification + intact digest delivery | proxy hold on `script:load`; release | the held bulk-string digest reply is delivered byte-intact after release; non-`script`/`evalsha` commands unclassified |

Regression net (unmodified, must stay green): UT-FMC-REPLAY-001..004,
UT-FMC-2858-015..028.

### 5.2 Integration / wiring test

| TC ID | Scenario | Expected Result |
|-------|----------|-----------------|
| IT-FMC-2870-001 | Production entry `ValkeyStatusStore.ReadVerified` on an unloaded store; proxy holds the first `script:load`; a first holder goroutine occupies the gate; probe caller with expired deadline | `Failure.Code == RepairFailureScriptUnavailable`, `Failure.Retryable == true`, `errors.Is(err, context.DeadlineExceeded)`, `FencedReadResult.State == ReadUncertain` — fails closed typed instead of queueing |

### 5.3 Benchmark (manual-only, never a CI gate)

| TC ID | Scenario | Reported |
|-------|----------|----------|
| BENCH-FMC-2869-001 | Real EAIGW registry (httptest LIST/WATCH fixture) + miniredis/proxy + real `Client`; cluster A's namespace reply held inside the guard; cluster B's `Check` measured | west's wait as DELTAS vs no-hold baseline (captured in the west goroutine immediately after its `Check`); `PoolSize` pinned; two contention gates: west must not complete before the hold is released, and west's wait must be >= hold − slack. Rotation-window multiplication is bounded by the #2858 constants (≤3 guarded windows within the 1s `fencedReadRetryBudget`, which starts at the first proof change; the constants bound retry admission and in-flight socket reads, not the registry lock wait) and is argued, not separately measured — the benchmark measures the per-window cost |

---

## 6. Coverage Matrix (requirements-based)

In-scope business scenarios for the admission change: 7 defined (§5.1 rows
001–006 + wire fidelity), all critical (fail-closed admission surface) →
target 100%. Two regression families protect the preserved semantics.

---

## 7. TDD Phase Mapping

| Phase | Content |
|-------|---------|
| RED | proxy `script:load` classification + all §5.1/§5.2 tests written first; verified failing against the current mutex implementation |
| GREEN | cap-1 channel gate (`acquireGate`/`releaseGate`), separate `loaded` mutex (gate → mutex ordering only), bootstrap recheck-skip variant + forced NOSCRIPT-reload variant |
| REFACTOR | comments (incl. `ScriptReady` semantics change), naming, anti-pattern checklist, post-refactor build/test/grep validation |

---

## 8. Wiring Manifest

| Component | Production Entry Point | Wiring Code Location | IT Test ID |
|-----------|----------------------|---------------------|-----------|
| `ScriptManager` load gate (via `Load`/`reload`/`eval`) | `ValkeyStatusStore.LoadScript` (forced recovery) / all store ops via `evalMutation` | `cmd/fleetmetadatacache/main.go` (startup `LoadScript` call); `pkg/fleet/scopecache/status_store.go` (`LoadScript`, `evalMutation`) | IT-FMC-2870-001 |
