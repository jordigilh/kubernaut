# CodeRabbit Triage & Fix Plan — PR #2785 (#2370)

Triage of CodeRabbit's 8 unresolved review comments (4 Major, 4 Minor) plus
1 nitpick, each verified against source. One clarification: the IS-finalization
comment understates the actual gap — the route performs **no** IS finalization
at all today (the bridge's `kubernaut_cancel` wrapper does it, but the route
calls `InvokeAction` directly, bypassing the bridge), so the AC "preserve the
InvestigationSession terminal transition" is currently unmet on this path.

## Verified findings and fixes

### F1 (Major) pooled_mcp_client.go:118 — delayed cancel can release a replacement session
Verified: `KASessionPool.Release(rrID, username)` deletes the entry
unconditionally (session_pool.go:304-322). A concurrent stale-retry (ours or
another call's) can replace the entry with a new session between our Acquire
and deferred Release; our Release then closes the replacement.
**Fix**: add `ReleaseIfOwner(rrID, username string, s PoolSession) bool` to
`KASessionPool` — compare-and-delete under `p.mu.Lock()` (write lock, like
Release; interface `==` pointer-identity comparison has precedent at
session_pool.go:194). Refactor `callPooledTool` to return the final session
used (mechanical update of its 4 call sites: pooled_mcp_client.go:98, 160,
201, 373). Edge case pinned by plan review: when the stale-retry's
re-`Acquire` fails, the final session is the original (already-released)
session — `ReleaseIfOwner` with it is a safe no-op, so the defer leaks
nothing and closes nothing. The cancel-on-error defer uses `ReleaseIfOwner`
with the final session; success paths keep the existing unconditional
`Release` semantics.
**Tests**: pool UT — `ReleaseIfOwner` with a non-owner session is a no-op
(entry retained, session not closed); with the owner session it releases.
Existing UT-AF-2370-011/012 unchanged.

### F2 (Major) console_investigationcancel.go:286 — audit event lacks RR/request correlation
Verified: `correlationID(e)` (store_adapter.go:95-103) falls back to a random
UUID when `Event.CorrelationID`/`RequestID` are empty, and
`buildKAResultReceivedPayload` (store_adapter.go:908-916) discards
`Detail["rr_id"]` — terminal/no-driver cancellations become uncorrelated.
**Fix**: `emitAudit` sets `CorrelationID: rrID` and
`RequestID: requestid.FromContext(ctx)` on the `audit.Event`.
**Tests**: UT asserts both fields on the captured event for the idempotent
path (empty session ID).

### F3 (Major) console_investigationcancel.go:282 — failure outcome lost through StoreAdapter
Verified: `eventOutcome` (store_adapter.go:208-222) honors `tool_outcome`
only for `EventToolExecuted`; `EventKAResultReceived` is always success, and
its typed payload carries no status. Cancellation failures (403/503 paths)
are recorded as success.
**Fix**: extend `eventOutcome` to honor `tool_outcome` ∈ {denied, failure,
timeout} for `EventKAResultReceived` as well. The typed payload stays
schema-bound (result_type=cancelled); the top-level `event_outcome` is the
authoritative outcome field.
**Tests**: StoreAdapter UT — an `EventKAResultReceived` with
`tool_outcome=failure` converts to an `AuditEventRequest` with
`EventOutcome == failure` (assert on the converted request, not the Event).

### F4 (Major) console_investigationcancel.go:191 — browser cancel must record IS Cancelled
Verified: the route never finalizes the InvestigationSession; and even a
post-call `FinalizeSessionByRR` skips already-terminal sessions
(service.go:481-489), so a racing Completed write would win.

Plan-review amendments (round 1): `UpdatePhase` hard-rejects every
transition out of a terminal phase (`ValidateTransition`,
statemachine.go:43-54; no terminal keys in `validTransitions`), so the force
path cannot reuse it. Mechanics are therefore:

- **Direct status write**: List IS by `FieldIndexRRName` (service.go:473-489
  pattern), then for each match whose phase != requested: Get → set
  `Status.Phase`/`Status.Message` ("user action: cancelled (forced)") →
  `Status().Update` with RetryOnConflict → `updatePhaseLabel`, bypassing
  `ValidateTransition`. `crdIndex` is irrelevant here (terminal entries are
  already pruned); the CRD is addressed by name.
- **Gauge bookkeeping**: mirror UpdatePhase's pattern explicitly —
  `decSessionGauge(from)` + `incSessionGauge(to)` — so a forced
  Completed→Cancelled moves the count truthfully rather than leaving
  `completed` inflated.
- **CompletedAt**: preserve an existing non-zero `CompletedAt` (the original
  terminal timestamp stays; only the phase/message change).
- `crdIndex` bookkeeping: a forced **non-terminal** match (Active →
  Cancelled) would normally have its `crdIndex` entry removed by
  `UpdatePhase` (statemachine.go:130-134); the force path lists by field
  index and has no reverse name→sessionID mapping, so the entry stays until
  `PruneTerminalEntries` sweeps it — bounded and self-healing; accepted and
  documented rather than adding a reverse index for one caller.
- **Gauge caveat (pre-existing pattern)**: `decSessionGauge(from)` assumes
  this process counted `from`; IS CRDs persist across pod restarts, so a
  forced transition on a fresh process can drive a label negative — the
  same hazard `Delete()` already has (service.go:270). Accepted, not new.
- **Audit**: the force path emits `EventSessionPhaseChanged` itself (detail:
  forced=true, from/to phases) — a bypassing write must not silently drop
  the AU-2 trail. No `EventSessionCompleted`.
- **Cardinality**: transitions **every** IS for the RR whose phase differs
  from the requested one — an intentional, documented divergence from
  `FinalizeSessionByRR`'s first-match semantics, matching KA's #1654
  sibling-session precedent (duplicate IS for one RR must not leave one
  behind in the wrong phase).
- **Wiring**: `buildConsoleInvestigationCancelHandler` nil-guards
  `p.HDeps.SessInfra != nil && SessionService != nil` (mirroring
  mcp_a2a_handlers.go:26-28); without a finalizer the route still cancels
  and skips finalization with a log line (cancellation is the primary
  contract; finalization is best-effort).
- **F8 interaction**: the idempotent path (KA `not_found`) performs no IS
  finalization — no driver acted, so IS ownership stays with the
  reconciler/TTL cleanup. Pre-existing behavior, documented here
  deliberately.

After a **successful** cancel only (denials leave the session unchanged),
the handler calls the force finalizer with `SessionPhaseCancelled`. New
symbols: `ForceFinalizeSessionsByRR` on `*CRDSessionService`
(pkg/apifrontend/session/service.go) and the optional interface
`ISPhaseForceFinalizer` in `pkg/apifrontend/handler` (beside
`ISPhaseFinalizer`, mcp_bridge.go:42), with fallback to plain
`ISPhaseFinalizer` for test doubles. `NewConsoleInvestigationCancelHandler`
gains a finalizer parameter, rippling to
`buildConsoleInvestigationCancelHandler` and the existing handler-test
constructor calls. Errors are logged, never fail the 200.
**Tests**: service UT — force-finalize overrides Completed→Cancelled
(gauge moved, CompletedAt preserved, phase-changed audit emitted), no-ops
when already Cancelled; handler UT — finalizer invoked with Cancelled on
success, NOT invoked on denial/idempotent paths; wiring passes
`sessInfra.SessionService` and nil-guards.

### F5 (Minor) — RR read has no deadline
**Fix**: wrap `h.reader.Get` in `context.WithTimeout(r.Context(),
tools.PooledToolCallTimeout)`; deadline errors follow the existing 503
fail-closed path.

### F6 (Minor) investigate_autonomous.go:46 — failed expiry cleanup classified as not_found
Verified: `expireSession` discards the `Release` error
(session_manager.go:541) and always returns `ErrSessionExpired`;
`handleCancel` maps every `GetDriver` error to `ErrCodeNotFound`, so a failed
lease deletion (driver still registered) yields the idempotent 200.

Plan-review amendment (round 1): changing `expireSession`'s return type or
sentinel would regress every other `GetDriver` consumer —
`authorizeActiveDriver` (message/reconnect/discover, investigate_discovery.go:494-505)
maps only `ErrSessionExpired → ErrCodeSessionExpired`, takeover,
select_workflow and complete_no_action consume the same errors, and
UT-KA-703-K10 pins the current mapping. Fix preserves all of them:

- `expireSession` still fires `onSessionExpired` after Release **regardless
  of the Release error**, then returns a **double-wrapped sentinel** on
  cleanup failure: `fmt.Errorf("%w; %w: %w", ErrSessionExpired,
  ErrExpiryCleanupFailed, relErr)` (new `ErrExpiryCleanupFailed` sentinel;
  three `%w` verbs — a bare `%v` on an error would fail the repo's
  `errorlint` gate — so `errors.Is` matches all three).
  `ErrSessionNotFound` from Release remains a clean expiry (plain
  `ErrSessionExpired`).
- All existing callers keep working: `errors.Is(err, ErrSessionExpired)` is
  unchanged for them.
- `handleCancel` alone adds the distinction: `ErrSessionExpired` without
  `ErrExpiryCleanupFailed` → typed `not_found`; with it → propagate the
  error (ErrorBoundary redacts → AF 503, never a false idempotent 200).
  Note Release's failure path leaves the entry registered
  (session_manager.go:452-461), so a retry re-attempts expiry — the 503
  surfaces the condition instead of masking it.

**Tests**: KA UT — expiry with failing lease delete returns an error
carrying both sentinels (and `authorizeActiveDriver` still sees
`session_expired`); successful expiry still maps to not_found in
handleCancel; UT-KA-703-K10 stays green.

### F7 (Minor) console_investigationcancel.go:236 — classify the tool error code, not text
**Fix**: typed error. New deliverables in `pkg/apifrontend/ka`: a `ToolError`
type (`Code`, `Message`) and a `NewToolError(code, message)` constructor. In
`PooledMCPClient.doCallTool`, when the tool result is an error, the parse
target is `security.RedactError(fmt.Errorf("%s", tc.Text))` — the KA wire
text `"code: message"` **before** the `"kubernaut agent: %s"` wrap
(plan-review round-1 clarification; all 17 real codes are `[a-z_]+` and
redaction cannot touch the prefix). If it matches `^([a-z_]+): (.*)$`,
construct `*ka.ToolError{Code, Message}` whose `Error()` reproduces the
exact current wire text (`"kubernaut agent: " + code + ": " + message`,
including any `(map[...])` details suffix), so text-based consumers
(`HandleReconnect`'s `not_driving` matching) are unchanged. Unparseable
errors (including non-TextContent blocks) keep the generic error.
`serveInvokeError` switches on `errors.As(&ToolError).Code`; transport errors
can never classify as idempotent success.
**Tests**: ka UT — doCallTool parses code/message from an IsError result;
handler UT fixtures use `ka.NewToolError(...)` (wire-equivalent), plus a
transport-error case asserting 503 (not idempotent 200).

### F8 (Minor) console_investigationcancel.go:178 — cancel active drivers even when the RR is terminal
Verified: the terminal-RR short-circuit returns 200 without touching an
active driver (RR can time out while the driver is still live).
**Fix**: remove the short-circuit. The RR read remains (existence → 404);
every request then invokes KA: an active driver is cancelled (real
cancellation), no driver returns typed `not_found` → idempotent 200. Scope
also includes the stale "terminal-phase short-circuit" wording in the
`buildConsoleInvestigationCancelHandler` doc comment
(cmd/apifrontend/main.go:1035-1036).
Plan-review notes to document alongside: (a) terminal RR + active driver
owned by **another user** now yields 403 `session_active` where it
previously returned 200 — the browser's unload retry will eat repeated 403s
in that corner; acceptable and truthful; (b) every terminal-RR request now
costs one pooled KA round trip (a fresh MCP session when none is pooled,
released on all cancel paths) — bounded by browser retry behavior.
**Tests**: UT-AF-2370-004 rewritten: terminal RR + no driver → KA invoked →
idempotent 200; new case: terminal RR + active driver (KA success) → 200
cancelled, KA invoked.

### F9 (Nitpick) console_cancel_wiring_2370_test.go:59 — assert identity propagation
**Fix**: the `InvokeActionFn` callback reads
`auth.UserIdentityFromContext(ctx)` and asserts username + groups; the
middleware fixture injects non-empty groups.

## Not changing (with reason)

- `buildKAResultReceivedPayload`'s dropped `status`/`tool_outcome` detail
  fields: the ogen payload schema has no such fields; the top-level
  `event_outcome` (F3) is the authoritative outcome carrier.
- The bearer-token transport-error example in F7 is addressed structurally
  by the typed error (transport errors are never `*ToolError`).

## Docs

- BROWSER_SAFE_CANCELLATION.md: terminal-RR behavior (always attempts the
  driver cancellation), IS Cancelled finalization, audit correlation.
- TEST_PLAN.md: new scenario IDs (UT-AF-2370-013.., UT-KA-2370-005..,
  pool/adapter/service UTs).

## Ordering

F5, F9, F2 (quick wins) → F8, F6, F7 → F3 → F1 → F4. Then full affected
suites + lint, plan-alignment + adversarial implementation review, commit,
push, inline replies on each CodeRabbit thread.
