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
FIX: paginate the correlation query from offset 0 in fixed 200-event pages (DS orders `event_timestamp DESC, event_id DESC` — pinned at audit_events_builder.go:200 and auditlifecycle/service.go:252). **Stop condition superseded by R4-2 (plan-review r3 finding 3): stop only on a short page — never on the cutoff or HasMore; the cutoff (+ grace window per I1) filters which events are ACCUMULATED, not when paging stops (whole-correlation scan for A8).** **Bound: 100 pages × 200 = 20,000 events, mirroring #2749's scan bound exactly (plan-review r1 finding 2). Bound exhaustion fails closed** — typed tool error ("correlation exceeds the follow-up timeline scan bound"), consistent with #2749's StateUnavailable, never silent truncation. **Fail-closed trigger (plan-review r2 finding 1): `!PaginationKnown` → typed tool error** — a partial pagination block mid-scan makes the stop condition undefined; #2749's resolveCase carries the same clause (service.go:219-221). **Dedup (plan-review r2 finding 2): concurrent inserts newer than the cutoff shift offsets between page fetches, so already-scanned events reappear on later pages (prepend-shift: duplicates, never skips) — skip already-seen EventIDs during accumulation.** Repeated queries see a deterministic snapshot (everything ≤ cutoff is accumulated regardless of later inserts).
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
The #2749 read refuses correlations spanning multiple cases; follow-up forwards rows that pass the timestamp filter. FIX (plan-review r1 finding 3 — committed, not conditional): `ds.CorrelationAuditEvent` carries no CaseID, but `AuditAttribution.CaseRef` exists precisely "for the spanning-cases fail-closed rule" (ds/client.go:117-119) and #2749's `resolveCase` (auditlifecycle/service.go:195-234) is the reusable pattern. The shared timeline adapter runs a whole-correlation case-uniqueness scan from offset 0 (independent of the cutoff window — uniqueness is a property of the correlation, not the window), fixed page size, fail-closed on: (1) >1 distinct CaseRef, (2) the 20,000-event bound exhaustion, and (3) **`!PaginationKnown` mid-scan (plan-review r2 finding 1, mirroring resolveCase's service.go:219-221 clause)** — all three → typed tool error, consistent with A2. **Ref set superseded by R4-AB4 (round-4 plan review r4 finding 2): `CaseRef == rrID` (the correlation id) is excluded before the uniqueness check, mirroring resolveCase's service.go:199 rule (console parity).** Disposition: **fixed**. **Probes:** UT — (a) a correlation whose events span two CaseRefs → typed error, no context assembled; (b) single-case correlation assembles normally; (c) `PaginationKnown=false` → typed error.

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

## Round-4 addendum — full CodeRabbit review on head 90f8ccc29 (review 6427755170, 2026-12-20T02:24Z)

Carriers: 6 inline comments + 4 architecture findings + 1 failed pre-merge check
(Linked Issues). Both fields triaged per finding; every claim verified against current
code before this plan was written (receipts inline).

### Inline findings

#### R4-1 (major). timeline.go:200 — Preserve the recorded investigation explanation
**Issue:** `Summary` is only `Action + " " + Outcome`; the RR projection carries no
investigation explanation, so "what root cause did the investigation record?" reaches
the model without evidence. The producer records
`ProviderResponseSummary.AnalysisPreview` from `rca.RootCause`
(pkg/aianalysis/audit/audit.go:203-213) but the DS projection drops it. BR-INTERACTIVE-012
requires investigation context; the spike's claim that timeline events subsume it does
not hold for this projection.
**Prompt:** Extend the typed RR projection and context assembly so investigation context
includes a bounded, sanitized summary from ProviderResponseSummary.AnalysisPreview;
preserve existing Summary behavior; keep raw payloads excluded.
**Fix:** the summary lives on the AIAnalysis CRD — `rr.Status.GetPhaseProgress().AIAnalysisRef`
(remediationrequest_types.go:701-703; **plan-review r1 finding 4: the ref is inside the
PhaseProgress sub-struct, NOT Status.AIAnalysisRef — access via GetPhaseProgress(),
written by internal/controller/remediationorchestrator/processing_handler.go:143, so
every RR that created an AIAnalysis has it**) →
`aia.Status.GetRCAResult().RootCause` (aianalysis_types.go:479, nil-safe accessor
:621-626),
the same field the audit preview truncates to 500 (audit.go:206). `ResolveTerminalRemediation`
follows the ref with the existing read-only K8s typed client and records a bounded
(500 chars), sanitized (SanitizeForLog) `InvestigationSummary` on
`FollowupRemediationRecord`. **Copy trap (plan-review r1 finding 4):
`AssembleFollowupContext` rebuilds the record field-by-field (af_followup.go:222-230) —
the new field MUST be added to that explicit copy or it silently drops.**
**RBAC receipt (plan-review r2 finding 6): the fixture role grants `aianalyses` get
(test/fixtures/kubernetes/apifrontend/base/02-rbac.yaml:105-107) but the full-pipeline
lane deploys the real Helm chart (operator repo, which does not consume the fixture) —
execution step: verify the chart's AF role grants `aianalyses` get; if missing, patch
the operator lane before merge.**
`AssembleFollowupContext` renders it into the context envelope; the prompt shows it as
recorded investigation output. Absent ref / absent root cause / unreadable AIAnalysis:
field stays empty and the context labels it absent — no fabrication, no failure of the
query (a terminal RR may legitimately have no analysis, e.g. dry-run). Raw provider
payloads remain excluded (only the recorded RootCause string travels). DS schema
untouched.
**Sibling sweep:** the audit-trail alternative (extend the DS correlation projection)
was rejected: cross-component schema+repo+ogen change vs. an AF-local typed read of the
same recorded value. Console reads are unaffected (additive record field).
**Probes:** UT — resolve with AIAnalysisRef + populated RootCause → summary present,
truncated at 500, sanitized; ref present but RootCause empty → absent; no ref → absent;
context assembly renders the summary; prompt contains it. IT — the IT stack's RR fixture
gains an AIAnalysisRef; the persisted answer context includes the summary
(mock-LLM scenario asserts the prompt carried it).

#### R4-2 (minor, [marginal]). timeline.go:157 — Stop the scan only on pagination metadata from one consistent read
**Issue:** `HasMore` derives from a `Total` counted before the page select
(pkg/datastorage/repository/audit_events_query.go:56-59 vs :62-76, :277). A concurrent
insert between count and select yields a full page with `HasMore=false`; the scan stops
without the oldest event and no error. Verified: the stop condition is
`len(result.Events) == 0 || !result.HasMore` (timeline.go:157).
**Prompt field:** "have DS compute the page and total from one snapshot … Alternatively,
request limit+1 rows from DS and treat a full page as more-to-read."
**Fix (consumer-side, the offered alternative):** stop only when a page returns FEWER
than `FollowupTimelinePageLimit` rows — a full page always means more-to-read. `HasMore`/
`Total` are no longer trusted for the stop decision; the `!PaginationKnown` fail-closed
gate stays (A2 row unchanged). DS contract (page returns min(limit, remaining) at a fixed
offset) makes a short page a terminal page. **Plan-review r1 finding 5 (exact-20k
regression):** the confirming empty page for an exactly-100×200 correlation would land
outside the loop bound, flipping success to fail-closed. Fix: after pages 0..99, if no
short page was seen, ONE confirming fetch of page 100 is allowed — empty → done (exact
20k assembles); any rows → `ErrFollowupTimelineScanBound` (>20k fails closed, bound
preserved at 20k accumulated events + 1 confirm fetch).
**Fixture restructure (plan-review r1 finding 1 + r2 finding 1):** three existing UT
cells rely on the old stop semantics: "accumulates multi-page correlations fully"
(timeline_test.go:160-174, page 0 has 1 event) and "skips already-seen EventIDs"
(:176-187, page 0 has 2) — both restructured so every non-terminal page is full (200
rows), the dedup cell keeping its duplicate across the page boundary; "fails closed when
the scan bound is exhausted" (:189-202) builds exactly 100 full pages — under the
confirm-page rule the confirming fetch returns the fake's empty page and the cell would
succeed — retargeted to 101 full pages (confirm non-empty → the typed error). The IT
runs over real DS — unaffected.
**Confirm-fetch discipline (plan-review r2 finding 2):** the confirming fetch goes
through the SAME query + `!PaginationKnown` gate as data pages, but does NOT absorb —
any row means the correlation exceeds the 20,000-event bound →
`ErrFollowupTimelineScanBound` (so 20,001 events fail closed, preserving the bound);
empty → `scan.finish()`.
**Sibling sweep:** #2749's resolveCase has the same stale-Total trust
(auditlifecycle/service.go:226) — console-lane consumer. **Carrier (plan-review r3
finding 4):** recorded as a PR-body note (alongside the AB3/A4 residuals) recommending
the same short-page stop rule for the console reader; not fixed in this PR (out of
lane).
**Probes:** UT — the bot's exact scenario: page 0 full (200) with `HasMore=false`,
page 1 carries the oldest event → scan continues and accumulates it; exact-multiple
correlation (200 rows, HasMore=false) → one extra empty page then done; exact-20k
(100 full pages + empty confirm) assembles; >20k (101 full pages) fails closed; the
restructured multi-page and dedup cells stay green.

#### R4-3 (minor). mcp_followup.go:381 — Release started-event bookkeeping when the session closes
**Issue:** `startedSeen` grows forever; `SessionClosed` evicts the binding but never the
marker (verified: sync.Map at :356, LoadOrStore at :381, no Delete anywhere).
**Prompt:** keep the marker with the session binding, or remove it during synchronized
teardown; a late Append must not recreate it after eviction.
**Fix (first offered option):** delete `startedSeen`; the started marker moves into the
registry binding — `followupBinding.started` + `registry.markStarted(sessionID) (first
bool)` under the registry mutex. Append emits only when `markStarted` reports first for
a currently-bound session; `evict` deletes the binding (marker included) in its single
critical section; a late Append after eviction finds no binding → no re-emission, no
bookkeeping, no leak.
**Probes:** UT — started emitted once per session; second Append no-op; after
SessionClosed, a late Append emits nothing and leaves no state; reaper/DELETE teardown
unchanged (existing UT-013/014 cells).

#### R4-4 (minor). mcp_followup.go:404 — Exclude SSE priming events from the started-event check
**Issue:** the SDK's SSE priming `Append` carries nil data before initialize decodes;
`jsonrpcMessageIsError(nil)` is false, so the condition admits it — `followup.session_started`
is emitted for an initialize the typed decoder later rejects, and the started-once guard
eats the real response's emission (verified: condition at :379-380, empty-data return at
:403-404; SDK receipt streamable.go:1903-1910/:1931-1933 per the bot).
**Prompt:** require non-empty data before treating the append as a successful initialize
response; keep the successful initialize path unchanged.
**Fix:** the bot's exact one-liner — add `len(data) > 0 &&` to the Append condition. The
R4-3 rewrite keeps the same guard ordering (class check → non-empty → non-error →
markStarted). Stale prose: the followupEventStore doc comment ("fires ONLY for
successful in-stream responses") now says Append also fires for the empty-data priming
event, which is excluded by the non-empty guard.
**Probes:** UT — Append with nil data emits nothing (priming); the subsequent real
response emits started exactly once.

#### R4-5 (minor). mcp_followup.go:718 — Scope the deferred rollback to the request that created the placeholder
**Issue:** the deferred cleanup treats any placeholder as its own; `rollback` deletes
without an owner check. Scenario (verified against :197-206, :235-242, :717-721): A
binds then fails → SessionClosed evicts; B claims (placeholder); A's deferred cleanup
deletes B's placeholder; C claims while B is in flight → two live sessions for one
(principal, rr_id), and disposing one deletes the other's forward entry.
**Prompt:** give each claim a request-specific token; rollback deletes only when the
entry still holds the caller's token; sequential success unchanged.
**Fix:** placeholder value becomes a per-claim token
(`followupPlaceholderPrefix + random hex`); `claim` returns it; the deferred cleanup
rolls back only when the entry still equals ITS token; the `session_initializing`
message's placeholder test becomes a prefix check (`strings.HasPrefix(id, prefix)`).
`bind` still overwrites with the real session id (unchanged); rollback's placeholder
guard becomes the token equality.
**Probes:** UT — the bot's exact interleaving: A fails after bind, B claims, A's
deferred rollback does NOT remove B's placeholder; B binds; B's session and forward
entry survive. Sequential success/failure paths unchanged (existing UT-019).

#### R4-6 (minor). af_followup.go:292 — Include the session ID in both early refusal events
**Issue:** `rr_id_mismatch` (:301-303) and `question_too_large` (:310-312) detail maps
omit `mcp_session_id` though both belong to a bound session (verified).
**Prompt:** add sessionID to both maps; keep correlation and reason.
**Fix:** add `"mcp_session_id": sessionID` to both. Interaction with R4-AB1: the
`rr_id_mismatch` correlation moves to the session's VERIFIED rr_id (see AB1), with
`requested_rr_id` kept in the detail map; `question_too_large` keeps the verified
session rr_id correlation it already has.
**Probes:** UT-007-family assertions on both detail maps.

### Architecture findings (three-way rule)

#### R4-AB1 (major) — unverified request targets write into the shared remediation correlation
**Claim:** the initialize handler writes refusal rows under the caller-supplied RR ID when
the availability/SAR/terminal gates refuse; a mismatched tool request writes under the
rejected ID. Neither refusal can change the remediation, but both add rows to a history
the caller was not authorized to select for follow-up; enough admitted rows can push a
correlation past compatible readers' case-scan bound. Observed kind. Invariant to check:
"Keep denial auditing, but separate unverified request targets from the correlation used
for remediation evidence."
**Verified sites:** `refuseInitialize` (:915-925) emits `CorrelationID: class.RRID` for
ALL gate failures — `followup_unavailable`, `unauthenticated`, `sar_denied`,
`missing_rr_id`, `not_terminal` — every one pre-verification or explicitly refused;
`HandleFollowupQuery`'s `rr_id_mismatch` (:301) correlates under the rejected id.
**Fix (mitigation with named residual):**
- **Split by call site (plan-review r1 finding 2):** the 5 GATE refusals
  (`followup_unavailable`, `unauthenticated`, `sar_denied`, `missing_rr_id`,
  `not_terminal` — all pre-verification, mcp_followup.go:879-908) correlate under the
  request-scoped id; the CLAIM-conflict refusals (`session_initializing`,
  `session_exists` at :689-694) fire AFTER the terminal-RR gate verified the RR, so they
  KEEP `class.RRID` — the round-2 I5 contract (reuse-conflict denials stay in the
  remediation's reconstructable history) is preserved.
- **ReqID normalization + fallback (plan-review r1 finding 3 + r2 findings 3/4):**
  `class.ReqID` is `json.RawMessage` and can be nil. Normalize: a JSON string is
  unquoted; raw `null` (or whitespace-only) is classified ABSENT; any other non-empty
  raw text is used verbatim. **The correlation is namespaced** —
  `followup_init:<normalized-id>` — so a client-chosen id can never collide with a real
  rr_id correlation (a caller sending `"id": "rr-<real-name>"` must not write denial
  rows into that remediation's history — AB1's own invariant). Absent/null/empty falls
  back to a generated request-scoped UUID under the same namespace, recorded in the
  detail map (`refusal_correlation`) so the denial row is always queryable — never an
  empty correlation. The `rr_id` stays in the detail map as the *requested* target
  (AU-2/AU-3 actor, reason, requested target all recorded).
- `rr_id_mismatch` correlates under the session's VERIFIED `sessionRRID`, with
  `requested_rr_id` in the detail map **and `"rr_id": sessionRRID` set so the typed
  payload's RrID is populated — today the mismatch map carries no `rr_id` key at all and
  the persisted payload's RrID stays empty (plan-review r2 finding 5)**.
- Session-bound refusals keep the verified correlation (ownership refusals, per-tool SAR
  denial, lifetime-cap expiry — round-2 I5 contract untouched).
- **Payload mapping (plan-review r2 finding 5):** `requested_rr_id` and
  `refusal_correlation` are added to `ApifrontendFollowupOutOfScopeRefusedPayload` and
  the builder (riding the AB2 regen) — otherwise the forensic-join claim is false for
  DS-persisted rows (`session_rr_id` is likewise unmapped today).
- Residual named: gate-denial rows are queryable by the request-scoped correlation only —
  CC7.2 remediation reconstruction does not include unauthorized-attempt denials for the
  *target* remediation; the attempted id remains in the payload for forensic joins. This
  is the separation the invariant demands.
**Sibling sweep:** `emitOwnershipRefusal` (bound sessions — keeps real correlation);
`emitFollowupToolRefusal` (session-bound, verified — keeps); `refuseInitialize` gate
calls (change) vs claim-conflict calls (keep); `HandleFollowupQuery` mismatch branch
(change). **Test-assertion sweep (plan-review r1 finding 6, corrected r3 finding 1):**
mcp_followup_test.go:344-351 is the per-call SAR cell (session-bound — KEEPS the
verified rr_id correlation; unchanged); the initialize-GATE `sar_denied` cell
(:327-331) asserts only reason today and GAINS a request-scoped-correlation assertion
(named probe, not a flip); IT-020's DS query (followup_session_test.go:332-346) queries
by the new correlation value (the test controls the initialize request id); UT-014
asserts only `reason` — survives.
**Length bound (plan-review r3 finding 2):** `correlation_id` is VARCHAR(255)
(migrations/001_v1_schema.sql:380) and ReqID is arbitrary client bytes — the normalized
id is bounded; an id whose namespaced form would exceed the column is treated as
ABSENT (UUID fallback). The full raw id rides in the payload (`requested_rr_id`,
JSON/TEXT — unbounded).
**Probes:** UT — each GATE refusal's event carries the normalized request-scoped
correlation (string id unquoted; numeric id stringified; no-id initialize falls back to
the UUID, detail carries refusal_correlation) and the requested rr_id in the payload;
`session_exists`/`session_initializing` keep the verified rr_id correlation; mismatch
refusal correlates under sessionRRID with requested_rr_id in detail; IT-020 persistence
assertion updated.

#### R4-AB2 (minor) — model-refusal payload discards context_as_of
**Claim:** the tool supplies context_as_of after assembly (af_followup.go:352); the
refusal payload builder drops it (verified: `buildFollowupOutOfScopeRefusedPayload`,
store_adapter.go:633-643, maps rr_id/reason/question/mcp_session_id/bound_principal only).
Observed → requirement.
**Fix:** add optional `context_as_of`, `requested_rr_id`, and `refusal_correlation` to
`ApifrontendFollowupOutOfScopeRefusedPayload`
(data-storage-v1.yaml :9087-9110 + **`make generate-datastorage-client` regen,
Makefile:177-180 — plan-review r1 finding 6**) and map them in
`buildFollowupOutOfScopeRefusedPayload`. **The `rr_id` property description (:9090-9093)
is updated too (plan-review r3 finding 6): under AB1 it names the requested target for
gate refusals and the session's verified rr_id for mismatches — the "correlation id"
parenthetical no longer holds for those rows.** Refusals
BEFORE assembly have no timestamp — `context_as_of` stays optional (empty unset), which
the finding itself acknowledges ("this path had a real timestamp"). Union-validate cells
UT-AF-2884-903/904 extended with set/unset assertions.
**Probes:** UT adapter projection (set on model refusal, unset on early refusals); IT-023
payload assertion extended.

#### R4-AB3 (minor) — retention changes the correlation between page reads
**Claim:** a purged row shifts retained rows before the next fixed offset; a
still-retained row can be skipped; the omission can hide a case reference. Observed kind.
**Disposition: MITIGATED (corrected by the fresh-eyes round-4 pass — the original
"accepted" trace was directionally inverted).** Correct trace: the scan is newest-first
at fixed offsets; a purge of an ALREADY-SCANNED row shifts retained rows UP into
already-read windows — the row at the frontier boundary is silently SKIPPED (EventID
dedup only discards; it cannot recover), which is exactly the harmful direction the
finding names. A purge below the frontier is the safe case (policy deleting unread
rows). Mitigation: a deletion tripwire in the scan — counts are monotone under inserts
(a stale count lags, it never exceeds a later count), so a strictly DECREASING Total
between two pages of the same scan can only mean rows were deleted mid-scan →
`ErrFollowupTimelineShrankMidScan`, fail closed, never assemble an incomplete
as-of-terminal snapshot. Probe: UT two-page scan with Total 201→200 → typed error.
**Residual named:** an insert-and-delete pair landing between the same two fetches could
keep the Total non-decreasing while still shifting offsets (vanishingly rare against
the seconds-wide scan window); cursor-based (keyset) paging would close it — out of
this round's scope. Recorded in the PR body alongside the A4 note; merge approval is
the authorization for the residual.

#### R4-AB4 (minor) — case-resolution rule divergence from the console reader
**Claim:** the console excludes refs equal to the correlation ID before the uniqueness
check (verified: resolveCase, auditlifecycle/service.go:199 — `ref != correlationID`);
the follow-up timeline counts them (verified: timeline.go absorb, every non-empty ref)
and refuses the combination. Granted operators lose the query feature on linked-case
histories the console accepts.
**Fix:** mirror the rule — the timeline's case scan skips `CaseRef == rrID` (the
correlation id). The derived-case semantics stay identical to #2749 (single explicit
linked case resolves; >1 refuses).
**Probes:** UT — correlation with refs {rrID, "case-x"} assembles (single case);
{rrID, "case-x", "case-y"} still fails closed; existing two-ref conflict probe kept.

### Pre-merge check (Linked Issues, failed)

Path (b): update the #2884 BODY so it authorizes implementation (the acceptance line
"No implementation in the spike" governs the spike phase; the owner directed
implementation after the spike completed), recording the owner decisions with their
thread receipts (reuse-semantics ratification and the scope-decision comment — **verify
the exact comment id at execution time; cite by content if the id differs — plan-review
r1 finding 7**; default-on + refusal-still-submits live in the PR body items). The PR
body gains a line citing the updated issue text. Transcription of already-made owner
decisions — no new decision.

### Coverage map (round-4; results filled before push)

| # | Requirement | Code location | Probe / evidence | Observed result |
|---|---|---|---|---|
| R4-1a | RR projection carries bounded+sanitized investigation summary | tools/af_followup.go resolve + record | UT: populated/truncated/sanitized; absent-ref and empty-root-cause cases | UT-AF-2884-021 green (5 cells: populated+sanitized, 500-truncation, empty root cause, no ref, unreadable ref) |
| R4-1b | Context assembly + prompt include it; absent labeled | AssembleFollowupContext + renderFollowupPrompt | UT assembly/prompt assertions; IT prompt assertion | UT green (prompt cells); IT-023 green — captured LLM prompt carries the section + recorded root cause |
| R4-1c | Operator chart's AF role grants aianalyses get (fixture role already does) | operator-lane chart verification at execution | chart role diff / helm template evidence | VERIFIED: kubernaut-operator internal/resources/rbac.go:1485 grants aianalyses get/list/watch in apifrontendClusterRole — no patch needed |
| R4-2 | Stop only on a short page; stale-Total race covered; confirm fetch (gated, non-absorbing) preserves exact-20k success and >20k fail-closed; three fixtures restructured | followup/timeline.go scanPage | UT: full-page-HasMore-false continues; exact-multiple fetches one extra page; exact-20k assembles; >20k (101 full pages) fails closed; restructured multi-page/dedup/bound cells | 20/20 timeline specs green (`go test ./pkg/apifrontend/followup/... -count=1`) |
| R4-3 | started marker released with the binding; no late re-create | mcp_followup.go registry.markStarted | UT: once-per-session; late post-close Append emits nothing | UT-AF-2884-022 green (internal cell) |
| R4-4 | nil-data priming Append excluded | mcp_followup.go Append guard | UT: priming emits nothing; real response emits once | UT-AF-2884-022 green (internal cell) |
| R4-5 | rollback scoped to the claiming request's token | claim/rollback/deferred cleanup | UT: bot's A/B interleaving; sequential paths unchanged | UT-AF-2884-023a green (internal cell); UT-019/019b sequential cells unchanged-green |
| R4-6 | mcp_session_id on both early refusals | af_followup.go detail maps | UT detail assertions | UT-AF-2884-004/014 cells green |
| AB1 | GATE refusals correlate under namespaced `followup_init:<id>` (normalized ReqID; null/absent/over-length → UUID fallback); claim-conflict + session-bound refusals keep verified rr_id; requested_rr_id + refusal_correlation + rr_id persisted in the payload | refuseInitialize (split by call site) + rr_id_mismatch branch + schema/builder | UT per-gate correlation + payload + null-id/no-id/over-length-id fallback + id-looks-like-rr-id namespacing; session_exists keeps rr_id; gate cell :327-331 gains request-scoped-correlation assertion (per-call cell :344-351 unchanged); IT-020 re-queried | UT-AF-2884-002/005/021 green; UT-AF-2884-906/907 payload cells green; per-call SAR cell unchanged-green; IT-020 green — persisted SAR denial queried under followup_init:0 with failure outcome |
| AB2 | context_as_of (+ AB1's requested_rr_id/refusal_correlation) persisted on refusals | schema + builder + make generate-datastorage-client | UT adapter projection set/unset (906/907); IT-023 assertion | regen clean; UT-AF-2884-906/907 green; IT-023 green — persisted mismatch refusal carries rr_id=requested target, requested_rr_id, mcp_session_id |
| AB3 | Retention-purge mid-scan fails closed (deletion tripwire); residual recorded | timeline.go absorb Total-decrease tripwire + PR body note | UT: Total 201→200 between pages → ErrFollowupTimelineShrankMidScan | UT green (21/21 timeline specs); PR body item 6 (corrected trace) |
| AB4 | CaseRef == correlation ID excluded (console parity) | timeline.go case scan | UT: {rrID, case-x} assembles; three-ref conflict kept | UT green (both AB4 cells + existing A8 conflict cells) |
| PM | #2884 body authorizes implementation; PR cites it | issue body + PR body | gh diff of both | #2884 body "Implementation authorization" section posted; PR body cites it (items 6/7 added for AB3 + console follow-up) |

### Post-implementation review dispositions (round-4)

Implementation review (guarantee line-trace, all rows PASS) + fresh-eyes pass — fixed in code:
- timeline.go file-header bullets rewritten (short-page stop, AB4 self-ref exclusion,
  confirm fetch) — impl-review finding 1.
- mcp_followup.go stale ResponseWriter-interception header claim and the duplicate
  pre-round-4 rollback comment block removed — impl-review finding 2 + fresh-eyes 9.
- Investigation summary read: NotFound → "none recorded"; every other Get error fails
  the query closed (a transient failure must not assert a false "none recorded" to the
  model) — fresh-eyes 6; probe: interceptor cell failing only the AIAnalysis Get.
- UTF-8-safe truncation at the 500-byte bound (ToValidUTF8 drops a split trailing rune)
  — fresh-eyes 7b; probe: 2-byte-rune truncation cell.
- withAnalysis("") fixture bug fixed (RCAResult{RootCause:""} vs RCAResult unset now
  distinct cells) — impl-review finding 4.
- Dead `session_rr_id` detail key removed (superseded by rr_id + requested_rr_id) —
  fresh-eyes 8.

AB3 upgraded from accepted to MITIGATED (deletion tripwire) — see the corrected
disposition above; the fresh-eyes pass caught the original trace's inverted direction.

Accepted residuals (named, no code change):
- followupInitCorrelation id aggregation: distinct client ids that normalize to the same
  string (numeric 42 vs string "42", escapes) share one correlation bucket; rows remain
  queryable and distinguishable by actor/timestamp, but not per-request attributable.
- Started/disposed audit ordering: a concurrent SessionClosed can land the disposed
  event before the started event's Emit; exactly-once holds (markStarted is atomic).
- Investigation summary is read live at query time (the AIAnalysis status is
  KA-written pre-terminal; post-terminal mutation is abnormal but unguarded);
  a snapshot mechanism is out of scope.
- Placeholder token fallback (UnixNano on crypto/rand failure) can collide for
  same-nanosecond claims — practically unreachable single-process.
- Over-length JSON-RPC id fallback DEVIATION from the plan's length-bound sentence:
  the unusable oversized client id is NOT persisted anywhere (client-controlled payload
  bounding, SI-10 — the plan sentence claiming it "rides in the payload" was wrong);
  the denial row keeps the requested rr_id and the queryable refusal_correlation
  (impl-review finding 3, recorded as deviation).
- Plan cell-id note: the AB2 set/unset coverage landed as new cells UT-AF-2884-906/907
  rather than extending 903/904 — equivalent coverage (impl-review observation).

## Round-5 addendum — persisted finding on the investigation summary (bot reply 4991371915 on head 5bda897a5)

**Issue (verbatim):** "One part of the original finding remains: if the referenced
`AIAnalysis` is deleted, `resolveInvestigationSummary` returns 'none recorded,' even
when the audit event retains an `AnalysisPreview`. The repository documents deletion
and recreation of `AIAnalysis` for re-analysis. Please preserve the audit preview for
that case, or fail closed when the recorded explanation cannot be recovered. Add a
test with a missing `AIAnalysis` and a persisted preview. I am not marking the finding
as addressed."

**Verified facts:** AIAnalysis deletion for re-analysis is documented
(aianalysis_types.go:41-43, ADR-001 spec immutability); no controller GCs analyses
(grep: only the agentsession retry-cascade deletes AgentSessions, never AIAnalysis).
The audit payload persists the preview after deletion
(pkg/aianalysis/audit/audit.go:203-213 → ProviderResponseSummary.AnalysisPreview in
the unified audit store). The ds.CorrelationAuditEvent projection carries no
event_data, so "preserve the audit preview" requires the DS projection extension the
round-4 plan already rejected as cross-component heavy (R4-1 sibling sweep receipt).

**Fix (the bot's offered second option):** discriminate the NotFound paths —
- RR has NO AIAnalysisRef → "none recorded" is a true fact (dry-run style terminal).
- RR references an analysis and the AIAnalysis EXISTS → read RootCause (unchanged).
- RR references an analysis and the AIAnalysis is NOT FOUND → the recorded
  explanation existed (the audit preview persists) and cannot be recovered from the
  CRD — FAIL CLOSED with a typed error naming the analysis and the re-analysis remedy;
  "none recorded" would assert a false fact to the model. The error deliberately
  bypasses ToUserFriendlyError (helpers.go:116-117 maps every NotFound to a generic
  message that would strip the analysis name) — it propagates raw through
  resolveTerminalRemediationRecord → HandleFollowupQuery → the typed MCP tool-error
  envelope, like the round-4 read error already does (plan-review r5 finding 2).
  NOT retryable-lag: the RO creates the AIAnalysis before writing the ref
  (processing_handler.go:126 vs :142-148; create failure requeues without a ref), so
  ref-present proves creation succeeded and NotFound means the documented permanent
  deletion (plan-review r5 finding 3).
- Any other Get error → fail closed (round-4 fresh-eyes finding 6, unchanged).

**Blast radius acknowledged (plan-review r5 finding 4):** ResolveTerminalRemediation
also serves the initialize-time gate (followup_wiring.go:109-115), so an RR whose
analysis was deleted fails session initialization too — the same fail-closed contract
on the same function; the handler UTs stub the resolver and the IT fixture creates the
analysis, so the init-path probe is N/A (the resolver change is proven at the query
path, which exercises the identical function).

**Stale doc (plan-review r5 finding 6):** the resolveInvestigationSummary doc
comment ("or the referenced AIAnalysis does not exist" yields empty) is rewritten to
match the discriminator.

**Residual named:** the persisted audit preview could recover the explanation; that
requires extending the DS correlation projection with the typed event_data (the
projection intentionally excludes it — ds/client.go:123-124) — recorded as the v2
path, out of this round's scope (same rejection receipt as round-4 R4-1).

**Probes:** UT-AF-2884-021 — the "referenced AIAnalysis does not exist" cell flips
from expecting "none recorded" to expecting the typed fail-closed error (and empty
prompts); the no-ref cell keeps "none recorded"; the exists and read-error cells
unchanged. IT unaffected (its fixture creates the analysis; the only 404 in the file
is an unrelated HTTP delete).

| # | Requirement | Code location | Probe | Observed result |
|---|---|---|---|---|
| R5-1 | ref + NotFound → fail closed (never a false "none recorded"); error names the analysis, bypasses ToUserFriendlyError | af_followup.go resolveInvestigationSummary | UT-AF-2884-021 cell flip (+ empty-prompts assertion) | green (`go test ./pkg/apifrontend/tools/... -count=1`); lint 0 |
| R5-2 | no ref → "none recorded" stays a true fact | same | existing no-ref cell | green, unchanged |

## Round-6 addendum — stale-thread reconciliation (2026-12-20)

The 20:33 review batch anchored 14 threads to pre-2c700a19 code; the 21:42 review
re-derived only the remaining gaps, and rounds 2-5 fixed + receipted those. Six threads
from the 20:33 batch never received receipts and remained UNRESOLVED with outdated
anchors. Triage against head 76df9bd70 — all six re-derived from current code and
closed as FIXED with evidence (the bot's next pass is the backstop):

| Thread | Finding | Current-code evidence |
|---|---|---|
| 4989813338 | terminal timestamp as cutoff/`context_as_of` | wiring delegates to the shared timeline adapter; `AssembleFollowupContext` passes `rec.TerminalAt` (Status.CompletedAt) as notAfter and as the as-of label — set before the timeline query, so an empty page still labels (af_followup.go:314-317, 331-341; superseded by I1/A2/R4-2 rounds) |
| 4989813345 | keep the typed refusal when wiring is unavailable | mcp_a2a_handlers.go:57-66 — the wiring-error path passes an explicit `&handler.FollowupConfig{Enabled: false}` (comment cites this finding); disabled paths in buildFollowupConfig return explicit disabled configs too (UT-AF-2884-018) |
| 4989813354 | echo the original JSON-RPC id verbatim | both decoders use `json.RawMessage` (mcp_followup.go:884; peek decoder); reqIDFromRequest preserves raw bytes, "0" fallback for absent/invalid (UT-019 cells echo ids) |
| 4989813359 | preserve unread bytes/read errors when peeking | peekFollowupInitialize replays via `followupBodyReplay{MultiReader(buf, r.Body), Closer: r.Body}` — consumed prefix + unread tail + original closer; oversized/failed reads pass through unclassified to the SDK/router (mcp_followup.go:522-536) |
| 4989813369 | per-call SAR must use the CURRENT request identity | checkFollowupSessionAccess re-runs SAR with `auth.UserIdentityFromContext(req.Context())` — the current HTTP request's identity, not the initialize-time connection context (mcp_followup.go:829-841); revoked-group mid-session proven by UT-011's per-call cell |
| 4989813378 | reject an empty model answer | af_followup.go:446-452 — empty/safety-filtered answers return a typed failure before any answer_delivered audit; OUT_OF_SCOPE refusal preserved (comment cites this finding) |

## Round-7 addendum — the bot's replies on the round-6 receipts (2026-12-20T13:00Z)

Four replies, each confirming the core fix and naming one residual. All addressable;
none reopen a disposition.

#### R7-1. 4993063184 (id echo) — two residuals
(a) `followupInitializeError` uses `json.Marshal`, which HTML-escapes `<`, `>`, `&`
inside the echoed raw id token (`"<"` → `"\u003c"`). Decoded value unchanged (any JSON
client matches), but byte-for-byte fidelity is lost. FIX: encode the envelope with
`json.Encoder.SetEscapeHTML(false)` so the raw token round-trips verbatim.
(b) UT-019/019b cover rollback, not id echo. FIX: new UT cells asserting the echoed id
on BOTH refusal paths — typed initialize rejection and session-bound refusal — with a
large integer id (9007199254740993) and a string id containing `<`.
**Probes:** UT — refusal envelope contains the integer id verbatim (no float64
round-trip: not 9007199254740992); string id with `<` survives byte-for-byte.

#### R7-2. 4993063229 (disabled reaper) — two residuals
(a) `NewMCPHandler` starts the reaper for a disabled config with a positive LifetimeCap
(mcp.go:170). FIX: guard the reaper start on `cfg.Enabled` — a disabled dispatcher has
no sessions to reap.
(b) UT-AF-2884-018's stack has no bridge, so its rejection does not isolate the
disabled gate. FIX: extend the UT stack so the disabled-state cell isolates the
dispatcher's own gate (bridge active, follow-up disabled → typed unavailable refusal;
interactive initialize still selects the interactive server).
Also (bot's own correction): the comment at mcp_a2a_handlers.go:60-62 is outdated —
`NewMCPHandler` now builds a disabled dispatcher even for nil Followup; rewrite the
comment to state the current rationale (error-path explicitness + uniformity).
**Probes:** UT — disabled + positive LifetimeCap → StopFollowupReaper returns without
deadlock (never-started guard) / no reaper goroutine; disabled gate cell with bridge
active; interactive initialize unaffected.

#### R7-3. 4993064137 (peek read-error replay) — one residual
`io.CopyN` consumes a non-EOF read error; the replay re-reads the original body, which
may not return the same error twice (one-shot error lost). FIX: `followupBodyReplay`
captures the CopyN error (non-EOF) and returns it after the buffered bytes drain —
the SDK then sees the same error it would have seen without the wrapper.
**Probe:** UT — a one-shot reader (bytes then error, error not repeatable) through
peekFollowupInitialize: the restored body yields the bytes then the SAME error; the
request stays unclassified (interactive pass-through).

#### R7-4. 4993064425 (SAR test) — one residual
UT-011's `flippableAuthorizer` ignores groups; the bot wants the requested
group-revocation test: same username, unchanged groups → allowed; granting group
removed → denied + audited. FIX: group-aware stub authorizer in the per-call cell
(or a new cell) — username constant, groups change between calls.
**Probe:** UT — call 1 with groups {sre} allowed; call 2 with groups {} (granting
group removed) denied with a `sar_denied` refusal event audited under the rr_id
correlation.

| # | Requirement | Code location | Probe | Observed result |
|---|---|---|---|---|
| R7-1a | id token round-trips byte-for-byte | followupInitializeError encoder | UT: `<` in string id verbatim | green — UT-AF-2884-025 (raw-body probe: `"we<ird"` unescaped, `\u003c` absent) |
| R7-1b | id-echo covered on both refusal paths | mcp_followup_test | UT: large-int + special-char ids echoed | green — UT-AF-2884-025 (peek path) + UT-AF-2884-026 (reqIDFromRequest path; 9007199254740993 verbatim, ...992 absent) |
| R7-2a | reaper guarded on Enabled | mcp.go NewMCPHandler | UT: disabled+cap → no reaper | green — UT-AF-2884-018b pins d.reaperStarted == false (internal package) |
| R7-2b | disabled gate isolated with bridge active | mcp_followup_test stack | UT: 018 extension | green — UT-018 rebuilds with stack.bridgeCfg() + LifetimeCap=1h |
| R7-2c | outdated a2a comment rewritten | mcp_a2a_handlers.go:60-62 | doc diff | done — plus buildFollowupConfig docstring (plan-review r1 finding 5) |
| R7-3 | one-shot read error replayed after buffered bytes | followupBodyReplay | UT: one-shot reader | green — UT-AF-2884-024 (bytes replay, then "connection reset", never clean EOF); replayErr also set at reqIDFromRequest for consistency |
| R7-4 | group-revocation SAR cell | mcp_followup_test | UT: same username, group removed → denied+audited | green — UT-AF-2884-026 (flippableAuthorizer now requires the sre group; all existing cells use followupUser with it, flip semantics preserved) |

**Plan-review r1 folds:**
- R7-2c extends to `buildFollowupConfig`'s docstring (followup_wiring.go:29-32) — the
  "nil return is the deliberate degradation" claim is stale the same way (nil-Followup
  now builds a disabled dispatcher; the function returns explicit disabled configs).
- **Sibling sweep (r1 finding 8): `writeJSONRPCError` in
  pkg/apifrontend/handler/status_handler.go:507-521 echoes the client's
  status/subscribe id with BOTH residuals — and the worse one: the id is typed `any`
  (status_types.go:15), so a large integer id loses precision (9007199254740993 →
  ...992). Fix: `json.RawMessage` + `SetEscapeHTML(false)` — the only other
  handler-package site echoing a client id (SDK envelopes are vendored, out of scope).
- R7-1a implementation note: `Encoder.Encode` appends a trailing newline the current
  Marshal+Write does not — probes assert via ContainSubstring/decode, not body equality.
- R7-2a probe: the deadlock check pins nothing (pre-fix, Stop still returns promptly);
  probe via `runtime.NumGoroutine()` not growing across construction of the
  disabled+cap config (reaperStarted is unexported; the test package is external).
- R7-4 stub design: extend `flippableAuthorizer` with a required group (grant iff
  `allowed && groups contains "sre"`) — every existing cell uses followupUser()
  (groups ["sre"]) so flip semantics are preserved; the new cell drops the group.
- R7-1b probe paths: one gate refusal (peek-extracted id) + one session-bound refusal
  (reqIDFromRequest-extracted id — the peek short-circuits when a session header is
  present) so both id-extraction mechanisms are exercised.

| R7-5 | status SSE id echo: RawMessage + no HTML escaping | status_handler.go + status_types.go | UT: large-int id verbatim; `<` unescaped | green — UT-AF-2884-027; parse-validation errors now echo the parsed id too (ServeHTTP passes req.ID; undecodable bodies still null) |
| R7-6 | buildFollowupConfig docstring rewritten | followup_wiring.go:29-32 | doc diff | done |
