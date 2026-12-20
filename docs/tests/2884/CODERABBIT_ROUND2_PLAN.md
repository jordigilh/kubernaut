# PR #2887 CodeRabbit Round-2 Resolution Plan

Skill: coderabbit-review-loop. Carriers: review 6426508095 (commit 2c700a19,
inline batch 21:42) — 8 actionable inline comments, 1 nitpick, 8 architecture
findings. The 20:33 inline batch (14 threads) anchored to pre-2c700a19 code;
each was fixed in 2c700a19/1167fe0e2 and the 21:42 review re-derived only the
remaining gaps — those threads are re-verified below where still open.

## Inline findings (both fields triaged)

### I1. followup_wiring.go:144 — Preserve the audit events that describe the terminal transition
**Issue (verbatim essence):** Normal completion emits its terminal audit events after it records CompletedAt; the notAfter cutoff removes the completion/verification events from the terminal history.
**Prompt:** Update the notAfter cutoff so terminal audit events describing completion and verification are included, while unrelated later events remain excluded. Preserve the authoritative terminal timestamp; align terminal audit timestamps with that transition or explicitly associate those events with the terminal boundary.
**Fix:** Introduce a bounded grace window after CompletedAt (RO emits terminal events immediately after committing the status — receipts: effectiveness_tracking.go:160-172, verifying_handler.go:116-126): cutoff = CompletedAt + followupTerminalGraceWindow (5m default, const). Events inside the window are "associated with the terminal boundary"; post-window events excluded as before. The context label stays CompletedAt (authoritative), not the window end.
**Sibling sweep:** the same cutoff is applied in the IT timeline adapter (followup_session_test.go) — apply the window there too (shared helper moved, see I7).
**Probes:** UT — completion event at CompletedAt+30s is included; operator event at CompletedAt+6h is excluded; **boundary: events at exactly CompletedAt and exactly CompletedAt+grace are included (the comparison is `After(cutoff)`, so both boundary instants pass — asserted explicitly, plan-review r1 finding 8)**; empty timeline still labels AsOfTerminal=CompletedAt.

### I2. store_adapter.go:201 — Classify denied follow-up requests as failures
**Issue:** eventOutcome falls through to success for EventFollowupOutOfScopeRefused because failureEvents omits it; failure-filtered audit queries omit denials.
**Prompt:** Update eventOutcome and failureEvents to explicitly classify EventFollowupOutOfScopeRefused as a failure; normal lifecycle and answer events remain successes.
**Fix:** Add EventFollowupOutOfScopeRefused to failureEvents.
**Sibling sweep:** other refusal-ish types already in failureEvents (EventAuthAccessDenied etc.) — consistent.
**Probe:** UT in pkg/apifrontend/audit asserting eventOutcome for a refusal event is failure (via existing adapter test patterns), started/delivered events success.

### I3. store_adapter.go:628 — Preserve ownership-refusal attribution in the typed payload
**Issue:** emitOwnershipRefusal supplies mcp_session_id and bound_principal; the projection discards both.
**Prompt:** Add optional attribution fields (target MCP session, bound principal) to the refusal schema; map them in the builder; keep optional for pre-binding refusals.
**Fix:** Add `mcp_session_id` and `bound_principal` (optional) to ApifrontendFollowupOutOfScopeRefusedPayload in data-storage-v1.yaml; regen; map in buildFollowupOutOfScopeRefusedPayload.
**Sibling sweep:** schema union + discriminator mappings updated by regen.
**Probe:** UT — adapter test: ownership-refusal event projects both fields; pre-binding refusal (empty fields) still validates (required fields unaffected).

### I4. storeup store_adapter.go:631 / af_followup.go — Supply the reason for model-generated refusals
**Issue:** the OutOfScope producer supplies only question and context_as_of; Reason serializes "".
**Prompt:** Set reason="out_of_scope" in the producer; preserve explicit reasons of other refusal paths.
**Fix:** Add "reason": "out_of_scope" to the emitFollowupAudit detail in the OutOfScope branch of HandleFollowupQuery.
**Sibling sweep:** all other emitFollowupAudit calls already set reason (rr_id_mismatch, question_too_large) — verified.
**Probe:** UT-007 (tools) asserts the refusal event's Detail["reason"] == "out_of_scope".

### I5. mcp_followup.go:728 — Retain the remediation correlation on ownership refusals
**Issue:** the event carries neither CorrelationID nor rr_id; stored denial cannot be linked to the remediation.
**Prompt:** Retrieve the binding's rrID and include it as both CorrelationID and rr_id.
**Fix:** lookupSession returns the full binding (principal + rrID); emitOwnershipRefusal sets CorrelationID=rrID and Detail["rr_id"]=rrID.
**Sibling sweep:** the SAR-denied path inside checkSessionOwnership uses the same helper — both covered.
**Probe:** UT-014b extension: principal-mismatch refusal event carries CorrelationID == bound rr_id.

### I6. router.go:177 — Enforce interactive-session ownership before exposing DELETE
**Issue:** an authenticated caller who knows another user's interactive Mcp-Session-Id can terminate that session; AF does not bind SDK sessions to principals; previously 405. Adds termination authority **even when follow-up is disabled**.
**Prompt:** Bind interactive sessions to their authenticated principal and enforce ownership for DELETE; preserve owner disposal and the internal follow-up reaper.
**Fix (plan-review r1 finding 1: covers the follow-up-disabled state):** the session registry + binding EventStore wrapper + DELETE ownership gate are constructed for EVERY MCP handler: when `cfg.Followup == nil`, `NewMCPHandler` still builds the dispatcher with a disabled `FollowupConfig{Enabled:false}` — no follow-up server, no reaper, but registry + EventStore + ownership gate active. Binding at `EventStore.Open` is idempotent first-writer-wins (plan-review r1 finding 4): the FIRST Open for a session id binds the authenticated principal from the request context (interactive requests carry no class — read `auth.UserIdentityFromContext` directly); subsequent Opens for the same id never rebind. `SessionClosed`'s single-critical-section eviction covers interactive entries identically (mcp.go comment updated). checkSessionOwnership enforces principal match for ALL known sessions on session-bound requests; unknown ids pass to the SDK (404). The reaper stays exempt via its marker.
**Sibling sweep:** GET is not exposed; the reaper's synthesized DELETE exempt; the console's eager dispose runs as the owner; sessions from before an AF restart are unknown → SDK 404 (documented); the mcp.go EventStore-installation comment updated to describe both classes.
**Probes:** UT — interactive session: owner DELETE 204; other-principal DELETE 400 principal_mismatch (audited); unknown-sid DELETE unchanged (SDK 404); **interactive session with `Followup == nil` (follow-up disabled): cross-principal DELETE refused**; second request on an interactive session does not alter the bound principal; follow-up reaper still works (UT-013).

### I7. followup_session_test.go:105 — Use real audit persistence in the integration reconstruction test
**Issue:** the adapter creates audit rows from recordingEmitter, bypassing StoreAdapter, typed serialization, and DataStorage; the fixed answerer and copied timeline bypass production components; it can pass when production writes fail. Guidelines: integration tests require ZERO mocks.
**Prompt:** Persist audit events through the production StoreAdapter and DataStorage client against integration services; use a configured LLM test endpoint instead of the fixed answerer; use the production timeline implementation; keep the doubles in unit tests.
**Fix (heavy):**
1. Move the production timeline adapter from cmd/apifrontend (dsFollowupTimeline) into pkg/apifrontend/ds (exported: ds.CorrelationFollowupTimeline) so cmd and the IT share one implementation (includes I1's grace window).
2. IT buildStack: Auditor = production audit chain — construct the AF audit store over the integration DS (ogen client → https://localhost:18096 with SA bearer + TLS CA, mirroring denial_audit_test.go's bearerTransport pattern) exactly as cmd/apifrontend wires it (find the production constructor in cmd wiring: audit.NewStoreAdapter over the ds-backed audit.Store).
3. Answerer: launcher.NewModelFromConfig against the suite's mock-LLM endpoint (the #1853 scenario server, same pattern as denial_audit_test.go) → tools.NewLLMFollowupAnswerer.
4. Timeline: ds.CorrelationFollowupTimeline over the same DS client.
5. IT-023 reconstruction: read through auditlifecycle.Service over the same DS client; Eventually-poll (the audit pipeline flushes asynchronously) for the five event types, then assert the typed payload contents (question/answer/context_as_of persisted).
**Sibling sweep:** the unit-tier doubles (handler/tools UT stubs) stay — they are unit tests.
**Probes:** IT-020..023 against real DS; IT-023 asserts persisted payload fields, not just event names.

### I8. followup_session_test.go:228 — Stop the follow-up reaper during test cleanup
**Issue:** every BeforeEach-built handler starts a reaper that is never stopped; goroutines survive tests.
**Prompt:** After construction succeeds, DeferCleanup handler.StoppableFollowupReaper.StopFollowupReaper for every stack the helper builds.
**Fix:** buildStack registers the cleanup; same for any ad-hoc handler in the IT (UT already does, via the same pattern).
**Probe:** -race run of the IT (no goroutine leak assertions exist; the cleanup itself is the probe — plus `go test -race` clean).

### N1 (nit). Stop() should wait for the reaper goroutine to exit
**Fix:** add a done channel closed by reaper on return; Stop waits on it — **guarded against the never-started configuration** (plan-review r1 finding 9): `LifetimeCap == 0` never starts the goroutine, so a bare `<-w.reaperDone` would deadlock. Concretely: a `reaperStarted bool` set immediately before `go w.reaper()`; `Stop` waits on `reaperDone` only `if w.reaperStarted`.

## Architecture findings (three-way rule)

**A1 (major) — console read cannot recover the transcript; query/answer records lack session id.**
Kind: inferred/architectural. FIX the fixable part: add optional `mcp_session_id` to the query_received/answer_delivered/refused payloads (schema + builders) so an authorized projection can link records to the session. The console-side transcript projection (surfacing Q&A text through the #2749 read) is kubernaut-console#389's lane by the converged boundary ruling; the typed writes preserve question/answer/timestamp (this round's earlier fix). Disposition: **mitigated** — data persisted and linkable; projection is console-lane scope. **Durable receipt (plan-review r2 f3, corrected r3 f1): the ruling lives on kubernaut-console#389 comment 7868108488 ("terminal follow-ups are AF-managed…") with the #2884 owner scheduling note 7868152558 ("the console session will pick up the spike-dependent work… from this thread") as the complementary half; the boundary is restated in the PR body alongside the A4 note.** Coverage: IT-023 asserts persisted payload fields including mcp_session_id.

**A2 (major) — first-200-events selection before the cutoff; pagination ignored.**
FIX: paginate the correlation query from offset 0 in fixed 200-event pages until the terminal cutoff (DS orders `event_timestamp DESC, event_id DESC` — pinned at audit_events_builder.go:200 and auditlifecycle/service.go:252): stop paging when a page's oldest event is older than the cutoff (+ grace window per I1); accumulate events within the window. **Bound: 100 pages × 200 = 20,000 events, mirroring #2749's scan bound exactly (plan-review r1 finding 2). Bound exhaustion fails closed** — typed tool error ("correlation exceeds the follow-up timeline scan bound"), consistent with #2749's StateUnavailable, never silent truncation. **Fail-closed trigger (plan-review r2 finding 1): `!PaginationKnown` → typed tool error** — a partial pagination block mid-scan makes the stop condition undefined; #2749's resolveCase carries the same clause (service.go:219-221). **Dedup (plan-review r2 finding 2): concurrent inserts newer than the cutoff shift offsets between page fetches, so already-scanned events reappear on later pages (prepend-shift: duplicates, never skips) — skip already-seen EventIDs during accumulation.** Repeated queries see a deterministic snapshot (everything ≤ cutoff is accumulated regardless of later inserts).
**Probe:** UT over the shared timeline adapter: (a) multi-page correlation reconstructs fully (page 1 returns events after cutoff, page 2 older ones — accumulated result includes only ≤ cutoff events); (b) bound exhaustion → typed error; (c) determinism — repeated query sees the same snapshot after new post-terminal events are inserted; (d) page 2 re-serves a page-1 event → no duplicate in the accumulated result; (e) `PaginationKnown=false` → typed error.

**A3 (major) — scope decision delegated to the model; nonempty free text accepted as grounded.**
FIX (cheap hardening): treat an answer CONTAINING the OUT_OF_SCOPE marker (not only exact-equality) as a refusal; strengthen the prompt's marker instruction to "first line". The deeper guarantee (operators receive only answers grounded in the recorded remediation) is enforced in v1 by the constrained prompt + empty tool set + as-of-terminal context, per the converged design record (SPIKE.md Rev 3 refusal semantics, owner-ratified on the issue thread). Deterministic grounding enforcement (citation validation) does not exist in v1. Disposition: **mitigated** — residual named (model may produce ungrounded prose within the constrained scope); owner decision recorded. Coverage: UT-007b extended for marker-in-text refusal.

**A4 (major) — older DataStorage/console readers reject the new event discriminator, losing the affected correlation page.**
Observed architectural claim about version skew. Kubernaut is pre-GA with an explicit no-backwards-compatibility convention (kubernaut-operator#682, quoted throughout the changelog's Upgrade Notes) and the unified deployment is operator-rendered (AF+DS+console ship together). Disposition: **accepted** — reason: pre-GA no-compat convention; deployment-order note added to the changelog entry ("upgrade DataStorage together with API Frontend; older correlation readers reject the new followup event types"). **Owner authorization receipt (plan-review r1 finding 7, sequencing fixed in r2 finding 4): the pending-owner-confirmation note is added to the PR body NOW, at plan-approval time; the user's merge approval of PR #2887 on the PR thread closes the pending marker and is the recorded authorization.**

**A5 (major) — answer acknowledged independently of audit persistence (buffer ≠ persistence; old-validator quarantine).**
The same-version DS (the only supported deployment per A4) persists the typed payloads — proven by IT-023 through the production StoreAdapter (I7). Cross-version quarantine is the A4 case. Admission failures are logged (fail-open visibility per methodology dimension 12). Making answer delivery conditional on synchronous persistence would couple the tool's latency to the audit flush cycle — a product-semantics change beyond this round. Disposition: **mitigated** — real persistence proven in IT; residual (async acknowledgment) named and logged observably.

**A6 (minor) — interactive DELETE termination authority.** Same as I6 — fixed by the universal session-ownership binding (including the follow-up-disabled state).

**A7 (minor) — follow-up data flow to the LLM provider; prompt built before audit sanitization; defaults on.**
FIX (cheap): sanitize the question BEFORE prompt construction (SanitizeForLog at input handling), so the model never sees unsanitized text. Default-on stands as the owner-posted decision (issue thread); the data flow is the capability's purpose (question + recorded context to the configured triager provider, raw payloads excluded). **Accepted residual (plan-review r1 finding 6): the question is submitted to the provider even when the model will refuse (out of scope) — a refusal does not prevent the submission; this is inherent to the constrained-prompt adjudication design.** Disposition: **fixed** (sanitization ordering) + **accepted** (default-on and refusal-still-submits). **Receipts (plan-review r3 finding 3): the posted owner decisions (#2884 comment 7868314825) cover reuse semantics and the persona grant only — the default-on and refusal-still-submits decisions are therefore added explicitly to the PR-body owner-decisions note (riding the same PR-body edit A1/A4 commit to), with SPIKE.md:204's "owner decision to confirm" updated to point there.**

**A8 (minor) — case-isolation check missing on the follow-up timeline read.**
The #2749 read refuses correlations spanning multiple cases; follow-up forwards rows that pass the timestamp filter. FIX (plan-review r1 finding 3 — committed, not conditional): `ds.CorrelationAuditEvent` carries no CaseID, but `AuditAttribution.CaseRef` exists precisely "for the spanning-cases fail-closed rule" (ds/client.go:117-119) and #2749's `resolveCase` (auditlifecycle/service.go:195-234) is the reusable pattern. The shared timeline adapter runs a whole-correlation case-uniqueness scan from offset 0 (independent of the cutoff window — uniqueness is a property of the correlation, not the window), fixed page size, fail-closed on: (1) >1 distinct CaseRef, (2) the 20,000-event bound exhaustion, and (3) **`!PaginationKnown` mid-scan (plan-review r2 finding 1, mirroring resolveCase's service.go:219-221 clause)** — all three → typed tool error, consistent with A2. Disposition: **fixed**. **Probes:** UT — (a) a correlation whose events span two CaseRefs → typed error, no context assembled; (b) single-case correlation assembles normally; (c) `PaginationKnown=false` → typed error.

## Stale-prose audit (d) — updated per plan-review r1 finding 5
- `docs/services/apifrontend/security/AUDIT_EVENT_CATALOG.md`: add the five followup event types with payload fields (question/answer/context_as_of/reason/mcp_session_id/bound_principal/terminal_phase) and SOC2/FedRAMP control mappings (DD-AUDIT-003 mandate; the catalog currently has zero followup entries).
- SPIKE.md contract §3/§5: timeline cutoff now includes the grace window, pagination and the case scan — update.
- SPIKE.md §5 refusal reasons: add out_of_scope + case_conflict + scan-bound exhaustion.
- CHANGELOG entry: add deployment-order note (A4); note interactive DELETE ownership; note fail-closed scan bounds.
- mcp_followup.go ownership-check doc comment: now covers interactive sessions too.
- BR-INTERACTIVE-012 SC4: "session identifier" now carried — no text change needed (already says correlation + attribution).

## Coverage map (e = filled after implementation, before push)

| # | Requirement | Code location | Probe / evidence | Observed result |
|---|---|---|---|---|
| I1 | Terminal-transition events in snapshot; unrelated later excluded; boundary instants included | pkg/apifrontend/followup/timeline.go | UT: +30s in, +6h out, exactly-at-CompletedAt and exactly-at-cutoff in, empty-timeline label | 11/11 specs green (`go test ./pkg/apifrontend/followup/... -count=1`) |
| I2 | Refusal classified failure; started/delivered success | store_adapter failureEvents | UT adapter outcome test | UT-AF-2884-902 green; IT-020 asserts persisted refusal carries Outcome=failure |
| I3 | mcp_session_id + bound_principal optional in refusal payload | schema + builder | UT adapter projection; regen clean | UT-AF-2884-903/904 green; `make generate` clean |
| I4 | reason=out_of_scope on model refusals | af_followup OutOfScope branch | UT-007 assertion | green (followup focus: 15 specs) |
| I5 | CorrelationID + rr_id on ownership refusals | emitOwnershipRefusal | UT-014b assertion | green (UT-AF-2884-014b) |
| I6 | Session ownership on DELETE for BOTH classes incl. follow-up-disabled (Followup==nil) state; idempotent first-writer-wins bind; owner dispose preserved; reaper exempt; interactive bind never clobbered | NewMCPHandler always-on dispatcher + registry Open-bind + checkSessionOwnership | UT: owner 204 / other 400 audited / unknown 404 / disabled-state cross-principal refused / second-request no-rebind / reaper still works | UT-AF-2884-014b/c/d green; full handler suite green |
| I7 | IT: production StoreAdapter + DS + mock-LLM answerer + production timeline; transcript asserted | followup_session_test.go | IT-020..023 green incl. payload assertions | 4/4 green (run 14; ogen-client payload read asserts answer/question/context_as_of/mcp_session_id/actor) |
| I8 | Reaper stopped in IT cleanup | buildStack DeferCleanup | -race IT run clean | registered in buildStack; IT 4/4 green |
| N1 | Stop waits for reaper exit; no deadlock when never started | reaper done channel + reaperStarted guard | UT-013b deterministic; UT with LifetimeCap=0 Stop returns | UT-AF-2884-014d Stop-call green (no deadlock) |
| A1 | Session id in Q&A + refusal payloads; console projection receipt | schema + builders + IT-023 | IT-023 payload assertion | green: ogen-client read asserts the typed payload fields |
| A2 | Paginated, cutoff-bounded, deterministic timeline; 20k bound fails closed; !PaginationKnown fails closed; EventID dedup | pkg/apifrontend/followup/timeline.go | UT: multi-page reconstruct / exhaustion typed error / determinism after later inserts / page-2 duplicate skipped / PaginationKnown=false typed error | 11/11 timeline specs green |
| A3 | Marker-in-text refusal; v1 scope residual named | af_followup + prompt | UT-007b extension | green (marker-in-text + bare-marker + structured refusal) |
| A4 | Deployment-order note; owner authorization = user's PR merge approval | CHANGELOG + PR body note | doc diff | committed (D7) + PR body item 4 |
| A5 | Persistence proven; async residual named | IT-023 via StoreAdapter | IT-023 green | 4/4 IT green (run 14) |
| A6 | = I6 (incl. disabled state) | = I6 | = I6 | = I6 |
| A7 | Question sanitized before prompt; default-on and refusal-still-submits decisions recorded in the PR body | af_followup ordering + PR-body owner-decisions note + SPIKE.md pointer | UT: secret not in captured prompt; PR-body doc diff | green (A7 spec); PR body item 5 |
| A8 | Whole-correlation CaseRef uniqueness scan from offset 0; fail-closed on >1 ref, bound exhaustion and !PaginationKnown | pkg/apifrontend/followup/timeline.go (resolveCase pattern) | UT: two-CaseRef correlation typed error / single-case assembles / PaginationKnown=false typed error | green (timeline specs) |
| D5 | AF audit event catalog gains the five followup types | docs/services/apifrontend/security/AUDIT_EVENT_CATALOG.md | doc diff (event types + payload fields + control mappings) | committed |
| D6 | SPIKE.md §3/§5 updated: grace window, pagination, case scan, refusal reasons, owner-decision pointers | docs/tests/2884/SPIKE.md | doc diff | committed |
| D7 | CHANGELOG updated: deployment-order note (A4), interactive DELETE ownership, fail-closed scan bounds | CHANGELOG.md | doc diff | committed |
| D8 | mcp_followup.go ownership-check doc comment covers interactive sessions + both-class EventStore installation comment | pkg/apifrontend/handler/mcp_followup.go + mcp.go comments | doc diff reviewed in implementation review | verified by post-impl review |
| D9 | PR body updated: A1 boundary receipt, A4 pending-owner-confirmation note, A7 default-on + refusal-still-submits owner decisions | PR #2887 body | gh pr view body diff | verified via `gh pr view 2887 --json body` (items 3/4/5) |

## Fresh-eyes review dispositions (post-implementation, PR diff-only context)

Fixed in code:
- Edge 1 (unqueryable denial correlation): interactive session-bound refusals use the
  session id as the correlation key (emitOwnershipRefusal gains an explicit correlationID
  parameter); pre-binding refusals still fall back to the request id/UUID — they have no
  stable session identity by definition.
- Edge 2 (brittle exclusion pattern): exact-prefix match `apifrontend.followup.` replaces
  the substring match; a foreign-types probe pins it (timeline_test.go).
- Edge 9 (hardcoded concurrency): documented as mirroring the bridge value (comment ties
  it to MCPBridgeConfig.MaxConcurrentTools in buildMCPHandler).

Accepted residuals (named, with reasons):
- Edge 3 (in-window console reads): the 5-minute grace window exists precisely to admit
  prompt terminal-transition emissions (RO emits synchronously after commit); a console
  read inside the window is admitted by the same mechanism. The window is the smallest
  that captures the transition; shrinking it risks dropping terminal events (the defect
  I1 fixed).
- Edge 4 (auditor-nil EventStore swap): the always-on session-ownership gate REQUIRES the
  EventStore wrapper (bind/evict); deployments without auditors are test/dev-only
  (production always wires one — buildMCPHandler's error path forces an explicit disabled
  config). The MemoryEventStore matches the SDK's own replay semantics.
- Edge 5 (reaper panic silent when Logger nil): the disabled dispatcher starts no reaper,
  so the guard is unreachable today; the pattern is defensive. Logger fallback added for
  the disabled states regardless (auditor fallback commit).
- Edge 6 (Stop waits on in-flight DELETE): test-only; synthesized DELETEs complete in
  milliseconds. No timeout added to avoid racing the teardown it exists to await.
- Edge 7 (double body-buffering): bounded by the 1MiB peek limit; the ownership-refusal
  path only runs on session-bound requests (a minority path). Harmless.
- Edge 8 (not_terminal error text): flows through ToUserFriendlyError (the same
  production sanitizer the interactive tools use); IT-020 asserts the typed rejection.
- Edge 10 (idle-vs-DELETE race unprobed in IT): UT-012b proves the idle path's honest
  unknown default; evict's single-critical-section guarantees single emission regardless
  of which path fires. The IT's 30-minute idle timeout makes the race unreachable there.

The four unsatisfied-requirement rows (A4, A5, A3-residual, I1-partial) are the plan's
recorded accepted/mitigated dispositions — the fresh-eyes reviewer, holding only the raw
findings, correctly identifies them as residuals; they are closed under the three-way rule
with the PR-body receipts (items 3/4/5) and the named residuals above.

## Round-3 addendum — I1 follow-up (CodeRabbit reply 4990552625 on head 894ac0147)

Carriers: the bot's substantive reply on thread 4990075063 (2026-12-19T23:58Z), plus the
original I1 ai-agent-prompt field (restated as the spec of record in §I1 above).

**Issue (verbatim):** "The grace window includes prompt terminal events, but the finding
is not fully addressed. At `pkg/apifrontend/followup/timeline.go` Line 83 and Line 154,
the filter also admits unrelated correlation events within five minutes after
`CompletedAt`. The test excludes an event at +6 hours, but it does not check an unrelated
event inside the grace window. Please associate post-terminal events with the terminal
transition, and add a test that excludes an unrelated event within that window. I am not
marking the finding as addressed."

**Prompt field (original I1, still standing):** terminal audit events describing
completion and verification included; unrelated later events excluded; authoritative
terminal timestamp preserved; post-terminal events explicitly associated with the
terminal boundary.

### Discrete requirements

| # | Requirement |
|---|---|
| R1 | Post-CompletedAt events are admitted ONLY when associated with the terminal transition (type-level association: the RO's terminal-emission event types) |
| R2 | Terminal-transition events (completion/verification family) remain included inside the window |
| R3 | Unrelated in-window events are excluded — named probe: an unrelated event at CompletedAt+1min |
| R4 | Unrelated beyond-window events remain excluded (existing +6h probe stays) |
| R5 | Authoritative terminal timestamp preserved: events at/before CompletedAt admitted regardless of type; the as-of label unchanged |
| R6 | Boundaries: exactly-at-CompletedAt admitted (any type); exactly-at-window-edge terminal event admitted; unrelated event exactly at window edge excluded; notAfter zero ⇒ no filtering (existing behavior) |
| R7 | The exclusion test the bot asked for exists and pins R3 |

### Fix

Association = a type allowlist of the event types the RO emits synchronously AFTER
committing terminal status (receipts: verifying_handler.go:122-128 and :197 —
`EmitVerificationCompletedAudit`, `EmitCompletionAudit`; audit_events.go:272/:299/:447;
manager.go constants):

- `orchestrator.lifecycle.completed` (all outcomes incl. failure/dry-run/timed-out —
  BuildFailureEvent shares the type)
- `orchestrator.lifecycle.verification_completed`
- `orchestrator.lifecycle.verification_timed_out`

`timelineScan` gains `notAfter` alongside `cutoff`. In `absorb`: an event strictly after
`notAfter` and ≤ cutoff is admitted only if its type is in the allowlist; an event
strictly after cutoff is excluded as today; events ≤ notAfter are untouched.
`orchestrator.lifecycle.transitioned` is deliberately NOT in the allowlist: it is shared
by every phase transition and cancellation stage (blocking.go:300, cancellation.go:161/:423,
terminal_transitions.go:313), so a type-level rule cannot separate a terminal Verifying→
Completed transition from an unrelated one — admitting it would re-open the exact defect
the bot names. Pre-CompletedAt transition events remain admitted (R5), so the transition
record is only lost when its emission timestamp lands strictly after the commit instant,
which the completion/verification pair already covers.

**Accepted residual (plan-review r1 finding 1, option (b) chosen over (a)):** the
Cancelled terminal path emits ONLY `orchestrator.lifecycle.transitioned` (PhaseCancelled)
after setting CompletedAt (cancellation.go:415-423) — no completion/verification pair
exists there — so its emission lands strictly after notAfter and is excluded in-window.
Pre-PR main excluded it too (the cutoff was CompletedAt exactly; the grace window is this
PR's own addition), and the entire pre-CompletedAt cancellation cascade
(emitCancellationLifecycleAudit stages) remains admitted, so the answerer keeps the
cancellation history minus the final transition echo. The exclusion is
boundary-nondeterministic in a harmless way: the emission fires before the status commit
(cancellation.go:423-424) and both timestamps are second-precision, so on a same-second
tie the echo is ≤ notAfter and admitted (R5), while a strictly-later emission is excluded
(pinned by R8). Option (a) — emitting
`orchestrator.lifecycle.completed` post-commit in completeCancellation, mirroring
timeout_handling.go:116-119 — was rejected: it expands the diff into the RO's audit
emission paths (DD-AUDIT-003 catalog + RO test surface) mid-review-loop, beyond the AF
finding's scope. The residual is PINNED by a probe (R8): an in-window
`orchestrator.lifecycle.transitioned` event is excluded — also the pinning test for the
allowlist design itself (plan-review r1 finding 3), so a future allowlist addition cannot
pass silently.

Constants are imported from `pkg/remediationorchestrator/audit` (no cycle: that package
imports only datastorage ogen-client, pkg/audit, shared/*). Tests pin the literal wire
strings (fixture ground-truth: the persisted `event_type` values, not our constants).

### Sibling sweep

The grace-window logic exists in exactly one place (timeline.go absorb — grep
`FollowupTerminalGraceWindow`: definition, its test, and no other consumer). The IT uses
the same production adapter. Stale prose to update: timeline.go file-header discipline
bullet, `FollowupTerminalGraceWindow` doc, `FollowupTimeline` doc, and
`tools.FollowupTimelineSource` interface doc (af_followup.go:125-126 says "events
recorded after the terminal timestamp must not enter" — now false for the
terminal-transition family).

### Coverage map (round-3 rows; results filled before push)

| # | Requirement | Code location | Probe / evidence | Observed result |
|---|---|---|---|---|
| R1 | Post-terminal admission restricted to terminal-transition types | pkg/apifrontend/followup/timeline.go absorb | UT: unrelated in-window event excluded | 14/14 specs green (`go test ./pkg/apifrontend/followup/... -count=1`) |
| R2 | Terminal family included in-window | same | UT: completed + verification_completed + verification_timed_out at +30/+45/+50s included (ConsistOf) | green, same run |
| R3 | Unrelated in-window excluded | same | UT: `workflow.executed` at +1min excluded | green, same run |
| R4 | Beyond-window still excluded | same | existing +6h probe (kept, e-terminal/e-grace-edge retyped to terminal family) | green, same run |
| R5 | ≤ CompletedAt untouched; zero notAfter unfiltered | same | UT: unrelated event exactly at CompletedAt included; zero-notAfter spec admits +72h/−1h | green, same run |
| R6 | Boundary instants | same | UT: terminal type exactly at window edge in; unrelated type exactly at window edge out | green, same run |
| R7 | Bot-requested exclusion test | timeline_test.go | the R3 spec is the named test | green, same run |
| R8 | In-window `orchestrator.lifecycle.transitioned` excluded (Cancelled-path residual pinned; allowlist design pinned — plan-review r1 findings 1+3) | timeline_test.go | UT: transitioned event at +1min excluded | green, same run |
| D10 | Stale prose (timeline.go header/window/FollowupTimeline docs; af_followup interface doc; audit_events.go:488 stale "orchestrator.lifecycle.failed" comment — BuildFailureEvent emits lifecycle.completed, manager.go:614 — plan-review r2 finding 2) | both files + audit_events.go | doc diff | committed; verified by post-implementation review (all five targets read in full) |

Test-fixture retyping (plan-review r1 finding 2): the `ev()` helper gains an event-type
parameter; BOTH `e-terminal` (+30s) and `e-grace-edge` (exactly at window edge) get
terminal-transition types (both are post-notAfter, so both flip under the new rule);
the I1 spec's expected count is re-derived. The A2 +1h events (timeline_test.go:110/:170)
stay excluded under both rules — no change. (Realized as a `tev` helper rather than a
parameter change: only two fixtures needed typing.)

### Fresh-eyes dispositions (post-implementation, finding-only context)

- Edge 1 (approval/manual-review allowlist holes): refuted by trace —
  `BuildApprovalDecisionEvent` fires at RAR decision time
  (remediation_approval_request.go:195), which precedes the parent RR's terminal commit,
  so approval events are ≤ notAfter and admitted under R5; `BuildManualReviewEvent` has
  no production caller.
- Edge 2 (requeue-delayed emission could exceed 5m): refuted — emission is same-pass
  after the tracking commit (verifying_handler.go:122-128); the requeue path (:119)
  emits nothing. Gap is milliseconds.
- Edge 3 (zero-notAfter admits everything): refuted as a production edge —
  AssembleFollowupContext fails closed on a zero terminal timestamp
  (af_followup.go:217-218); the zero-notAfter spec pins defensive behavior only.
- Edge 4 (stale citation verifying_handler.go:116-126): fixed — window doc now cites
  :122-128 and :195-197.
- Edge 5 (console #2749 read lacks the grace window): pre-existing, deliberate,
  console-lane (A1 boundary receipt).
- Edge 6 (fixture page-limit literal coupling to FollowupTimelinePageLimit): fixed —
  fixtures now use the constant.
- Edge 7 (two match disciplines in absorb): informational — both comments explain their
  own rule.
- Edge 8 (dedup ordering after eligibility filters): informational — correct for
  prepend-shift duplicates.
- Cancelled-path residual (fresh-eyes list-1 item 7): the documented accepted residual
  above — pinned by R8, not a regression (pre-PR main excluded the same event).
