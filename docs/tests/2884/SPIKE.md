# Spike Record: #2884 — AF-Managed Terminal-Remediation Follow-Up Session Type

Companion spike to kubernaut-console#389 (issue #2884). Evidence-first, no implementation.
All receipts are against `origin/main` @ `dda2f3f88` (branch `feat/2884-af-followup-session`).
Rev 3 — adversarial plan-review rounds 1-2 corrections applied (routing, typed initialize
error, reuse semantics, receipt line numbers, body-peek design, cap teardown mechanism,
registry atomicity/eviction, refusal semantics).

Rev 3 verified accurate by adversarial review round 3; Rev 4 adds the eviction
lifecycle corrections (placeholder rollback, dispose-event ownership/reason, reverse-index
write path); Rev 5 adds the round-4 pins (started-event emitter, reaper-DELETE
disambiguation, reason-hint lifecycle) and receipt fixes.

## Q1: Session type — constrained session on the existing MCP stack, no new ADK machinery

**Answer: YES — two-class dispatch over the existing go-sdk handler; the discriminator rides
`initialize` `params._meta`; a separate follow-up `mcp.Server` instance carries the restricted
tool grant.**

Receipts:

- AF's console-facing MCP surface is `modelcontextprotocol/go-sdk v1.9.1`
  (`go.mod:40`), wired in `pkg/apifrontend/handler/mcp.go:96` —
  `mcp.NewStreamableHTTPHandler(getServer, opts)`. The `getServer` callback receives the raw
  `*http.Request` and returns the `*mcp.Server` that will own the session.
- `InitializeParams` is a closed typed struct (`mcp/protocol.go:1132`): a top-level
  `session_type` JSON field would be **dropped** on unmarshal — the contract's §1 literal
  shape does not survive the SDK. It does carry `Meta map[string]any` (`_meta`,
  `mcp/shared.go:572`), so the discriminator **must** ride
  `params._meta["kubernaut_session_type"]` (or `capabilities.extensions`,
  `mcp/protocol.go:558/594`).
- The SDK's `initialize` handler (`mcp/server.go:2393`) builds `InitializeResult` with **no
  customization hook** — echoing resolved context in the initialize response is not natively
  possible. **Contract deviation (agreed with the console session):** the resolved-context echo
  (rr_id, `as_of_terminal`) is delivered by the first `kubernaut_followup_query` response
  instead of the initialize response. Fail-closed validation (terminal RR required) happens in
  the dispatch wrapper **before delegation** (see Q3 receipt: a nil `getServer` only yields a
  generic 400 at `streamable.go:690-692`, so the wrapper itself must write the typed JSON-RPC
  error for a non-terminal/unknown rr_id).
- `listTools` (`mcp/server.go:1040`) returns the **server-wide** tool list with no per-session
  filter hook; there is no `ServerSessionFromContext`. Therefore per-session tool hiding via
  one shared server is not supported. **Design consequence:** a **second `mcp.Server`** whose
  `getServer` is selected for session-creating requests. The follow-up server registers only
  `kubernaut_followup_query`; excluded tools are *absent*, so `tools/list` omits them and
  `tools/call` on them fails as `unknown tool` — hard exclusion at the surface, not a soft
  filter.
- **Routing (corrected in Rev 2):** the SDK binds the owning server to the session at
  initialize and routes every subsequent POST/GET/DELETE via `sessInfo.session.server`
  (`streamable.go:671-682`, GET `:620`, DELETE `:640`; `getServer` is consulted only for
  session-creating requests, `:686`). A sessionID→class routing registry is therefore **not
  needed**; the only registry required is the **(principal, rr_id) → active session-id map**
  for the reuse contract below. There is exactly one `StreamableHTTPHandler` instance.
- ADK: the triager LLM path is `adk-anthropic-go` (`go.mod:9-10`) via
  `pkg/apifrontend/launcher/reinvoking_runner.go:92` (`reinvokingRunner.Run`), reached through
  `NewA2AHandler` (`launcher/launcher.go`). A follow-up query reuses this runner with an
  **empty tool set** and an injected assembled-context prompt — no new ADK session machinery,
  no `InvestigationSession` CRD (CRD materialization is deferred to kubernaut_remediate per
  the `CRDSessionService.Create` comment at `session/service.go:178-184`; an ephemeral
  follow-up never materializes one).
- Session-type precedent in-repo: `CRDSessionService.Create` already threads a typed
  `StateKeyCreateConfig` through `adksession.CreateRequest.State` (`session/service.go:164`)
  — the follow-up class follows the same config-in-state pattern rather than overloading
  `interactive.enabled` (a global mode; `agent/config.go:92-95`, #1366).
- **Terminal-phase resolution:** the initialize-time fail-closed check resolves the RR and
  its phase via the existing production RR reader + terminal-phase predicate
  (`tools.IsTerminalPhase`, `pkg/apifrontend/tools/helpers.go:164` — phase set
  Completed/Failed/Cancelled/TimedOut/Skipped) — no new machinery.
- **Wrapper body-peek design (pinned):** the dispatch wrapper runs *before* the SDK; for
  session-creating POSTs the SDK consults `getServer` at `streamable.go:686` before the
  transport parses the body. The wrapper therefore parses the JSON-RPC body once (bounded
  read), stores the resolved session class in the request **context** via
  `req.WithContext`, and replaces `req.Body` with a fresh re-readable reader before
  delegating; the `getServer` closure reads the class from the request context and never
  touches the body. `_meta` survives the SDK's typed parse (`shared.go:572`,
  `extractRequestMeta` at `shared.go:603`).

## Q2: Tool surface — no generic K8s-object status read at AF

**Answer: CONFIRMED.** `mcpToolRegistry` (`pkg/apifrontend/handler/mcptools.go:5-31`) exposes
CRD RR ops, approvals, audit trail, workflows, alerts — no generic object-status read. The
only `kubectl_get` lives inside the internal ADK triage path (`agent/root.go:179,344`), not on
the MCP surface. **Snapshot-at-terminal (lazily assembled recorded context) is the correct v1
choice**; live object reads are a later enumerated-target tool.

## Q3: Lifecycle — identical `Mcp-Session-Id`/`DELETE /mcp` semantics per class

**Answer: CONFIRMED.** In go-sdk v1.9.1: the session id is assigned on initialize and returned
via the `Mcp-Session-Id` header; GET and DELETE both require a valid `Mcp-Session-Id`
(`streamable.go:616,636`) and route to the session's owning server (see Q1 routing receipt);
`StreamableHTTPOptions.SessionTimeout` provides idle TTL (AF already sets it, `mcp.go:83`);
AF's `auditingEventStore` already audits init and close (`mcp.go:172-237`, with the
close/audit path `SessionClosed` at `mcp.go:222-237`, BR-OPS-013).
Dispose semantics inherited unchanged from the same handler code. **Concrete idempotency
contract (Rev 2):** a repeated `DELETE /mcp` after disposal returns a stable 404 (unknown
session, `streamable.go:640` → "session not found" at `:593`) with no additional
dispose-audit spam — the console's eager dispose already tolerates 4xx on double-DELETE;
ADR-008 fencing needs no change.
**Hard lifetime cap mechanism (Rev 3):** the go-sdk exposes no public close-by-session-id
API (`closeAll` unexported, `streamable.go:316`; `SessionTimeout` is idle-only,
`streamable.go:183-189`). The cap is therefore enforced by the wrapper **synthesizing an
internal `DELETE /mcp` request through the same handler** on cap expiry — which closes via
`lookupSession` → `sessInfo.session.Close()` (`streamable.go:640-650`) and audits through the
existing `SessionClosed` path. Lazy refusal-after-cap is the defense-in-depth backstop.
**Reaper preconditions (Rev 4, pinned):** the synthesized DELETE carries the original
session's `Mcp-Session-Id` header and a throwaway `ResponseWriter`; it passes the SDK's
session-hijack check only because AF does not populate the SDK's `auth.TokenInfo` (zero
references in `pkg/apifrontend`), and `validateProtocolVersion` only because a synthesized
context carries no protocol-version header (`streamable.go:402-411`) — both preconditions
must hold; re-pin if SDK token wiring ever lands.
**Dispose-event ownership and reason (Rev 4, pinned):** the shared
`auditingEventStore.SessionClosed` hook (`mcp.go:222-237`) fires for both session classes
with `context.TODO()` and no reason, so it stays the *generic* mcp-session event. The
follow-up-specific `followup_session_disposed` event is emitted **by the wrapper's registry
eviction wrapper**: an `EventStore` wrapper that observes every `SessionClosed`, finds the
sessionID in the reverse index, and emits exactly once (eviction is the single emission
point; double-emission is impossible because the index entry is deleted on first hit). The
teardown **reason** comes from a wrapper-maintained reason-hint map: "client_delete" recorded
when the wrapper sees a client DELETE for a known follow-up session, "lifetime_cap" recorded
before synthesizing the reaper DELETE, and "idle_timeout" as the default for any
`SessionClosed` with no hint. The **principal** comes from the reverse-index entry, never
from the `context.TODO()` ctx.
**Reverse-index write path (Rev 4, pinned):** the wrapper wraps the `ResponseWriter` for
follow-up initializes; when the SDK sets the `Mcp-Session-Id` response header, the wrapper
records sessionID → (principal, rr_id) in the reverse index and replaces the forward-map
placeholder. (Alternative considered: `EventStore.Open` receives the request context with
the class values via `streamable.go:738-740`, but it fires per *stream*, not per session, and
would need idempotence handling — the ResponseWriter interception is the single-shot,
session-scoped mechanism.) **`followup_session_started` (Rev 5, pinned):** the same
reverse-index population callback is the single emission point for
`followup_session_started` (principal, rr_id, and session id all in hand; single-shot,
session-scoped) — asserted by UT-AF-2884-001.
**Reaper-DELETE disambiguation (Rev 5, pinned):** the reaper's synthesized DELETE is marked
with a wrapper-internal context key (never a wire-visible header); the wrapper's
DELETE-observer skips hint recording for reaper-originated DELETEs, so the pre-recorded
`lifetime_cap` hint cannot be clobbered to `client_delete`.
**Reason-hint lifecycle (Rev 5, pinned):** hints are keyed by sessionID and deleted in the
same critical section as the reverse-index entry's deletion (regardless of whether the hint
was consumed) — no orphaned hint entries.
**Registry placeholder lifecycle (Rev 4, pinned):** claim ordering is
(1) terminal-RR validation, (2) SAR gate, (3) `sync.Map.LoadOrStore` placeholder claim,
(4) delegate to the SDK. The placeholder carries a request-scoped rollback: if the wrapped
initialize request completes without a `Mcp-Session-Id` response header (SDK-level
failure at `streamable.go:739-742` or `:764-769`), the placeholder is evicted (`defer`).
A loser arriving in the claim→response window receives a typed
**"followup session initializing"** error (no session id to return yet); a loser after the
response receives the typed error carrying the existing session id.

## Proposed session-type contract (converged with the console session, Rev 2)

1. **Identity:** `initialize` with `params._meta["kubernaut_session_type"]="followup"` and
   `_meta["kubernaut_followup_context"]={"rr_id":...}`. Absent/unknown → existing interactive
   class (zero impact on current clients). The dispatch wrapper intercepts the follow-up
   initialize before delegation and **rejects it with a typed JSON-RPC error** unless rr_id
   resolves to a **terminal** RR (fail-closed; the rejection is audited). When `Bridge == nil`
   (stub/dev path), a follow-up initialize is **fail-closed rejected** — follow-up answering
   requires the real backend; the stub path's interactive behavior is unchanged.
2. **Lifecycle:** in-memory only (no IS CRD); idle TTL = existing `SessionTimeout`; **hard
   lifetime cap** (config, default 4h) enforced by a wrapper-side reaper that synthesizes an
   internal `DELETE /mcp` through the wrapped handler on expiry (see Q3) and audits
   `followup_session_disposed`; dispose via `DELETE /mcp` identical to interactive
   (stable-404 idempotency, above); at most one follow-up session per (principal, rr_id) —
   the reuse registry **claims atomically** (`sync.Map.LoadOrStore` placeholder at request
   time, after terminal-RR validation and the SAR gate, with a request-scoped rollback if
   the initialize fails before a session id is assigned), **evicts on every teardown path**
   (idle TTL, lifetime cap, explicit dispose) via an `EventStore` wrapper observing
   `SessionClosed` plus the sessionID→(principal, rr_id) reverse index (populated by a
   `ResponseWriter` interception of the `Mcp-Session-Id` initialize-response header), and a
   second initialize while one is active is **rejected with a typed error** — carrying the
   existing session id once known, or a "followup session initializing" variant inside the
   claim→response window (no wrapper-side initialize-response synthesis; the console either
   reuses the returned id or disposes first). *Owner decision pending ratification; posted
   on the issue thread.*
3. **Context assembly:** lazy, server-side, at first query: RR record + investigation summary
   + correlation-scoped audit timeline via the in-process `pkg/apifrontend/auditlifecycle`
   read (the #2749 service), all stamped with the RR's terminal timestamp (`as_of_terminal`);
   scope derives only from the RR's recorded targets. The console never receives the envelope
   raw — Q&A text only.
4. **Tool grant:** the follow-up server registers **only** `kubernaut_followup_query`
   (`{rr_id, question}` → answer, response carries `{rr_id, as_of_terminal, answer}`). All
   KA-routed lifecycle tools and write tools are absent (unknown-tool rejection). The
   session's rr_id is bound at initialize; a query whose `rr_id` differs from the session's
   binding is refused and audited (cross-RR escalation path closed). session_id must never
   forward to KA (TP-1452-style anti-forwarding cell). **Out-of-scope adjudication
   semantics (Rev 3):** the constrained follow-up LLM call returns a structured
   `out_of_scope` marker when the question falls outside the remediation's recorded scope;
   the server **withholds the answer from the client**, emits
   `followup_out_of_scope_refused`, and returns a typed refusal — the UT assertion is "no
   answer delivered to the client" (the LLM may have been invoked under the constrained
   prompt; no separate pre-LLM classifier in v1).
5. **Audit events:** `followup_session_started`, `followup_query_received`,
   `followup_answer_delivered`, `followup_out_of_scope_refused`, `followup_session_disposed`;
   each carries rr_id (correlation), session class, principal, **sanitized** Q&A text
   (`pkg/shared/sanitization` before the audit write — the #2839 lesson), and `context_as_of`
   (the terminal timestamp) on the post-assembly events. All five persist to the unified
   audit store via the typed-payload registry (query/answer/refused records carry
   `mcp_session_id`; ownership refusals carry `bound_principal`) — the same store the
   console's #2749 correlation read consumes (hard console-coupling requirement) — proven in
   IT against the real `auditlifecycle.Service` and the persisted DS rows. The teardown
   reason is hint-discriminated (`client_delete` / `lifetime_cap`, first-writer-wins) with
   `unknown` as the honest default for un-hinted teardowns (idle TTL, initialize-failure
   cleanup) — Rev 6 correction: the earlier `idle_timeout` default overstated what the
   wrapper can verify. The investigation summary is subsumed by the correlation-scoped audit
   timeline (rca/completion artifacts are timeline events); no separate summary source
   exists in v1. Timeline assembly (Rev 7): the whole correlation is paged (20,000-event
   bound mirroring #2749, fail-closed on exhaustion and on `!PaginationKnown`), the
   terminal transition's own events (emitted up to 5 minutes after `CompletedAt`) are
   associated with the terminal snapshot via a grace window, EventID dedup absorbs
   concurrent-insert offset shifts, and a whole-correlation CaseRef uniqueness scan
   (resolveCase pattern) refuses case-conflicting correlations.
6. **SAR/persona:** new narrow verb `kubernaut_followup_query` on the existing fail-closed
   per-tool SAR gate; recommended grant: the remediation-reader personas among the existing
   six (same holders as `kubernaut_get_audit_trail`) — **owner decision to confirm**.

## Sizing

**M** — one new tool + dispatch wrapper + reuse registry + context assembler +
audit-catalog extension + SAR verb + config plumbing; ~8 wiring points; no CRD schema change,
no console change in this repo.

## Open items for the owner

- Persona grant for the new SAR verb: ratified on the #2884 thread; see PR
  #2887 Owner decisions §2.
- Reuse semantics: Rev 2 resolves to typed-error-with-session-id (no initialize-response
  synthesis); ratification posted on the issue thread.
- Default-on configuration and refusal-still-submits (the question is sent to the provider
  even when the model will refuse): recorded as owner decisions in the PR #2887 body
  (posted decisions on #2884 cover reuse semantics and the persona grant only).
