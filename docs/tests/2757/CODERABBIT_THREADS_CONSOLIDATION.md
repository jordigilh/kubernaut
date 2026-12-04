# PR #2763 — CodeRabbit Unresolved Threads: Consolidation Plan

Scope: the 4 unresolved CodeRabbit review threads on PR #2763 (branch `issue-2757-triage`, head `2fdcaed9f`, which merges main without touching any fix site). This plan consolidates the triage result, the evidence that each finding is addressed, and the residual gaps the adversarial review found (Thread 3, items G1/G2 below — to be implemented before the inline replies). Triage outcome: all four findings are already implemented and pushed; the threads are unresolved only because CodeRabbit's marking pass was auto-paused.

## Thread 1 — 4793911145: "Readiness does not recover after a late startup cache sync" (round-3, Minor/Stability)

**Finding**: if the one-shot 60s startup cache sync fails, `Healthy` stays false; the only code that sets it true ran inside a workspace read, but a not-ready pod gets no Service traffic — deadlock until restart.

**Implemented fix** (`4397a9445`): background retry loop — `sessionCacheSyncRetry` / `sessionCacheSyncRetryEvery` (cmd/apifrontend/session_infra.go:284-294, 298-330): 30s cadence, 10s bounded per attempt, under the manager lifecycle context; exits once healthy (fast path preserved) or on ctx cancel; flips the same `Healthy` flag `/readyz` reads. UT (cmd/apifrontend/remediationcase_wiring_2757_test.go): flag flips with NO request in flight; failed-then-successful retry; already-healthy short-circuit; ctx-cancel stop.

**Adversarial checks**: (1) does any path still require traffic to recover? (2) is the in-read `markHealthy` fallback (sessions.go) consistent — defense in depth, not the primary mechanism? (3) does `/readyz` consult exactly the flag the retry flips (AllReady wiring in main.go)?

## Thread 2 — 4793911198: "Align the malformed-ID contract with mux redirects" (round-3, Minor/Data Integrity)

**Finding**: literal `.`/`..` path segments get a 301 from `http.ServeMux` before the handler; the OpenAPI contract described 400. Escaped (`%2E`) segments DO reach the handler.

**Implemented fix** (`4397a9445`): handler route-shape doc (pkg/apifrontend/handler/console_remediationcase.go:52-56) + both rrID path-parameter descriptions in api/apifrontend/openapi/apifrontend-v1.yaml document the split: literal dot segments → mux 301 (http.ServeMux normalizes them before dispatch — pre-empting that would require replacing the stdlib mux with custom routing for a case no client legitimately sends); `%2E`-escaped → documented 400 via `ValidateRRID`; `rr.alpha` stays valid.

**Adversarial checks**: (1) are BOTH rrID parameter descriptions (case + workspace) updated? (2) does any test/conformance doc still claim 400 for literal dots? (3) is `ValidateRRID`'s rejection of `.`/`..` (remediationcase.go) consistent with the documented `%2E` path?

## Thread 3 — 4795097700: "Readiness can be set after the session manager exits" (round-4, Minor/Stability)

**Finding**: the retry could set `healthy=true` after `WaitForCacheSync` returns, with no ordering against manager exit.

**Implemented fix** (two commits): `6b8f5974` — retry loop orders `healthy.Store(true)` after `ctx.Err()` check (session_infra.go retry core), deterministic `Consistently` UT (cancel-then-sync interleaving), `-race` green. `7591734ee` — the deeper hole found by the pre-commit adversarial review: `startSessionManager` now `defer mgrCancel()` on ANY exit including self-exit-on-error (session_infra.go:256-267), and the one-shot 60s startup sync gains the same `mgrCtx.Err() != nil` guard (:271-278) — a stopped-but-synced informer can no longer re-flip readiness on a dead manager.

**Adversarial-review outcome (round 1)**: CLAIM-VERIFIED for the two-layer fix, but two gaps were found and are **to be implemented** before the inline replies:

- **G1 (Minor)**: the in-read `markHealthy` closure (cmd/apifrontend/main.go:1008) is the fourth writer of `Healthy` and lacks the exit-ordering guard the other two `Store(true)` writers have; after a manager **self-exit on error** (no draining mask), an in-flight workspace read's `waitForSync` on a stopped-but-synced cache could flip readiness true on a dead manager — the same defect class this thread flags.
- **G2 (Minor)**: the check-to-Store residual window is benign on the shutdown path (draining precedes StopFunc, verified main.go:134-135 + handler/health.go:36-40) but unmasked on the self-exit path.

**Implementation for G1+G2 (single change, round-2 revised design)**: replace the flag pair with a **single combined-state atomic** on the sessionInfra side — `state atomic.Int32` with values `stateStarting` / `stateReady` / `stateStopped`. The guarded setter is `markHealthyIfRunning()`: `state.CompareAndSwap(stateStarting, stateReady)` (plus a `stateReady`-idempotence no-op). The exit goroutine terminal-writes `state.Store(stateStopped)`. `/readyz` readiness reads `state.Load() == stateReady`; the in-read `markHealthy` closure, the one-shot startup sync and the retry loop ALL route through the CAS setter — no direct `Store(true)` anywhere. Interleaving closure (round-2 review proof): CAS lands before the exit's `Store(stateStopped)` → exit overwrites to stopped (correct); CAS lands after → fails on the terminal value (correct). No check-to-act window exists because the transition itself is atomic. No lock, no goroutine; fast path is one CAS. UT: (a) extend the wiring seam test — a self-exited manager (stateStopped) rejects the in-read markHealthy closure; (b) **update the existing production-mirror closure** at cmd/apifrontend/remediationcase_wiring_2757_test.go:244 (currently `func() { infra.Healthy.Store(true) }`, which would silently keep exercising the unguarded shape and drift from production) to the guarded setter; the retry and one-shot guards keep their deterministic tests, retargeted at the state atomic.

**Adversarial checks after implementing G1/G2**: (1) the CAS setter is the ONLY path to the ready state (grep-enumerate: zero direct `Store(stateReady)` outside the setter); (2) no new goroutine or lock (single atomic); (3) fast path unchanged (one CAS while starting); (4) every former `Healthy.Load()` consumer (AllReady wiring, ManagerSessionSource.Ready) reads the same state atomic; (5) the wiring-test mirror at :244 exercises the guarded setter, not a hand-rolled unguarded closure.

## Thread 4 — 4795097705: "Remove the matching kind length cap from the API contract" (round-4, Minor/Data Integrity)

**Finding**: the service accepted a 300-char kind (QUERY-002 requirement) but the yaml query schema still capped `maxLength: 253`.

**Implemented fix** (`6b8f5974`): `maxLength` removed from the kind query parameter (api/apifrontend/openapi/apifrontend-v1.yaml:875-882); `minLength: 1` + charset pattern `^[A-Za-z0-9.-]+$` preserved (SI-10); service-side `boundedToken` keeps the identical charset with no length cap; UT validates a 300-char kind filter; description documents the unbounded stored kind.

**Adversarial checks**: (1) no other schema/test still asserts a kind length cap for THIS endpoint (the `ConsoleKind` 253 cap at yaml:1158 is a different endpoint — live inventory reads — out of scope, noted as follow-up); (2) response schemas that echo kinds also unbounded; (3) OpenAPI conformance test still passes with the loosened schema.

## Process after review approval

1. Implement the G1/G2 guarded-setter change (the only code change this plan authorizes); verify with the adversarial checks listed under Thread 3.
2. Commit and push on `issue-2757-triage` (merge commits preserved; no rebase).
3. Reply inline on each of the 4 CodeRabbit threads with the fix commit, file:line evidence, and test reference — Threads 1, 2 and 4 with their existing evidence; Thread 3 additionally citing the guarded-setter commit closing the in-read writer gap.
