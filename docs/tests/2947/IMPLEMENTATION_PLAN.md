# Implementation Plan: #2947 — Send-Past-Reattach-Window Contract

Plan of record for kubernaut#2947. Two adversarial pre-implementation review rounds
applied (mutable-holder mechanism, two-window semantics, redirect-target residency,
final-event authority, empty-case discriminator correction). Anchors verified in this
checkout; a2a-go citations are v0.3.15 (`go.mod:12`), ADK v2.4.1-76959b0 (`go.mod:68`).

## Requirement

Pin, in the API contract, what a send past the reattach window does — for empty and
explicit contextId — and give the console a receipt-driven fresh-start discriminator
(BR-SESS-020 continuity / BR-SESS-025 stale invalidation, defined in
`docs/tests/1472/TEST_PLAN.md §2.3` — no docs/requirements doc exists; see Owner
decisions; AU-2/AU-3; SC-7). Issue acceptance criteria 1-5 map to sections
below. Out of scope (issue-scoped): durable session/event store (#892), backward
paging (#2908), HA/failover (#2606). Contract-first per the #2908 precedent (spec
extension lands first as the console adapter's source of truth).

## Verified server-side semantics (the two windows)

The ActiveContextRegistry window (2h max TTL / 10m idle, contract-stable Go-var
defaults at `active_context_registry.go:10,15`, wired `main.go:308` — not deploy-time
config) bounds ONLY the empty-contextId redirect. Explicit contextId reattach is
bounded by session-store residency (process-bound in-memory store; `Get` has no TTL,
`session/service.go:317-323`).

| Send shape | Registry state | Outcome |
|---|---|---|
| empty contextId | live entry | redirect to registry contextId (`session_interceptor.go:66-71`) |
| empty contextId | no/expired/cleared entry | new contextId minted (`agentexec.go:217-221`) → fresh session |
| explicit contextId | any (ignored) | session store resolvable → resume with full history (`runner.go:508-516`) |
| explicit contextId | any (ignored) | store lost (restart) → silent fresh EMPTY session reusing the SAME contextId (`runner.go:519-531`, `AutoCreateSession: true` at `launcher.go:91`) |
| empty contextId (redirect) | live entry whose ADK session was deleted | `Create` with the registry's contextId → fresh start, same-ID |

Registry `Set` fires only on successful driver-entry tool call (`phase_guard.go:1111-1112`);
`Clear` on terminal tool calls (`phase_guard.go:1113-1114`). A rapid second empty-contextId
send before the first tool call therefore mints a second session — documented edge,
no code change.

## Design

### D1 — Contract prose (`api/apifrontend/openapi/apifrontend-v1.yaml`)

- `/a2a/invoke` description + honest-limits: pin the two-window table above; state
  the registry bounds are contract-stable defaults and consoles must not hardcode
  assumptions; position `kubernaut_reconnect` as the honest recovery path for the
  same-ID fresh start (reconciles #1472's defect framing).
- Discriminator contract: message/send responses carry
  `result.metadata["kubernaut_context_started"] = "fresh_start"` ONLY when this
  send created a new session. The **final task event is authoritative**; events
  serialized before session creation may lack the key (empirical receipt:
  IT-AF-2947-015 — the buffered-serialization path stamps even the leading
  submitted event; final-event authority is the stable contract). For the
  empty-contextId case the minted contextId is how the console learns its new
  conversation handle — the stamp, not a contextId diff, is the discriminator
  across both cases.
- Transcript read endpoint honest-limits: add the pairing sentence — the read
  is bounded by read-eligibility (CRD existence), the send by session-store
  residency, and the two windows are independent. After store loss the read is
  `not_found` AND the send starts fresh; after retention deletion the read is
  `not_found` while the send may still resume the retained in-memory session
  (no fresh start, no stamp) until that store loses it (CodeRabbit #2949:
  retention deletes wrapper state, not the delegate session). Keep the read
  endpoint's `additionalProperties: false` allowlist untouched; the
  discriminator is scoped to the invoke response only.

### D2 — Fresh-start discriminator (reuse/extend; owner-ruling order)

Mutable-holder mechanism (context.Context is immutable — a WithValue at Create can
never reach After). Follows the in-repo precedent
`WithFailureReasonCapture` (`pkg/shared/auth/middleware.go:66-69`): pointer holder
via WithValue, mutated downstream, read upstream; typed ctx key per
`pkg/log/context.go:40-46`:

- `SessionInterceptor.Before` (`session_interceptor.go`) injects
  `*attachmentDecision` (bool, default false) into the ctx it returns. The pointer
  survives the whole chain, including `context.WithoutCancel` detachment
  (`launcher.go:121-123`; traced `intercepted_handler.go:93-98,115-121` →
  adka2a v2 `executor.go:189-194,219,409-421` → `service.Create`).
- `CRDSessionService.Create` (`session/service.go`, at the existing
  `session.created` emission site, lines 303-313) sets the holder to true. This is
  the single ground-truth choke point: stamp ⟺ Create fired ⟺ audit fired. The MCP
  path cannot reach this `Create` under a send ctx (only ADK executor/runner call it).
- `SessionInterceptor.After` (existing hook, currently passthrough) reads the holder;
  when true, stamps the metadata key via `SetMeta` (initializes nil maps,
  `a2a/core.go:802-807`). Filters: only message/send-shaped payloads
  (`a2a.Event`/result), nil-checked; no-op when the holder is absent (non-send
  methods, early events).

`Before`'s existing redirect logic is UNCHANGED — no registry consult is added for
explicit contextIds (round-1 finding 2: the registry view is not authoritative).

### D3 — Audit (no code change)

`session.created` (`service.go:303-313`) is the transition receipt (AU-2/AU-3). The
transition receipt is the COMBINATION of a request-carried contextId plus
`session.created` for that same session_id — one prose sentence in D1. `join_mode` is
empty on the A2A path (`launcher.go:179-185` populates only TaskID+SessionID);
documented as-is.

## Wiring Manifest

| # | Component | Production Entry Point | Wiring Code Location | IT Test ID |
|---|---|---|---|---|
| W1 | attachmentDecision holder injection | `SessionInterceptor.Before` (already wired, `main.go:308` handler stack) | `pkg/apifrontend/launcher/session_interceptor.go` | IT-AF-2947-010..014 |
| W2 | Create-site ground-truth mutation | `CRDSessionService.Create` (ADK executor/runner callers) | `pkg/apifrontend/session/service.go` | IT-AF-2947-011, 013 |
| W3 | After-hook metadata stamp + payload filter | `SessionInterceptor.After` (existing interceptor wiring, `launcher.go:111-116`) | `pkg/apifrontend/launcher/session_interceptor.go` | IT-AF-2947-010, 012, 014, 015 |
| W4 | Contract prose | `/a2a/invoke` + transcript honest-limits | `api/apifrontend/openapi/apifrontend-v1.yaml` | prose — pinned by D1 wording; cells assert the code it describes |

## TDD phases

- **RED**: Ginkgo cells fail against current code:
  - UT-AF-2947-001: holder default false; nil-holder After is a no-op.
  - UT-AF-2947-002: After stamps `kubernaut_context_started: fresh_start` on a
    send-shaped payload when holder is true; does not stamp non-send payloads
    (OnDeleteTask-style `struct{}` payload, `intercepted_handler.go:196-198`).
  - UT-AF-2947-003: Before injects a non-nil holder; existing redirect behavior
    byte-identical (regression pin of `session_interceptor_test.go` cases).
  - UT-AF-2947-004: Create sets holder true (fake delegate; the nil-safety branch
    when no holder in ctx — e.g. MCP-bridge-driven Create — leaves it unstamped).
  - IT-AF-2947-010: empty contextId + registry miss → minted contextId, stamp
    present on final event, `session.created` emitted for that session_id.
  - IT-AF-2947-011: empty contextId + registry hit + live store → redirect, NO
    stamp on final event.
  - IT-AF-2947-012: empty contextId + registry hit whose ADK session was deleted →
    stamp present, same contextId (redirect-target residency case).
  - IT-AF-2947-013: explicit contextId + live store + expired registry → resume
    with history, NO stamp (the two-window pin).
  - IT-AF-2947-014: explicit contextId + lost store (fresh service) → same-ID
    fresh empty session, stamp present, `session.created` emitted.
  - IT-AF-2947-015: streaming — every serialized event of the send carries
    the stamp once Create has run; the final event is authoritative
    (MockClock registry; no wall-clock waits,
    `active_context_registry.go:23-27` discipline).
- **GREEN**: minimal W1/W2/W3; CHECKPOINT W (interceptor already wired at
  `main.go:308`; no new production entry points).
- **REFACTOR**: extract the After payload-filter predicate if it accretes; keep
  cells green.

## Success criteria

- All cells above pass; `go build ./...`, `golangci-lint run --timeout=5m`,
  `make test` clean; no regressions in AF suites.
- Issue AC1-AC5 all satisfied by D1-D3 as checked against the round-2 matrix.
- Audit mapping: AU-2, AU-3 (transition receipt), SC-7 (stale context cannot cross
  conversation boundaries — the stamp makes the crossing visible), SI-10 n/a.

## Risks / mitigations

- ctx flow Before→Create→After verified end-to-end in module source (round-2
  finding 2); if an upgrade of adka2a/a2a-go breaks the chain, IT-AF-2947-010 fails
  closed (stamp missing) — no silent overclaim.
- Stamp can only underclaim (absent), never overclaim: it is set solely at the
  Create site (round-2 finding 3).
- First-turn double-mint edge is documented prose, not code.

## Derived decisions (no free design choice; receipts cited)

- Metadata key name `kubernaut_context_started` — derived: `kubernaut_` prefix from
  the repo's extension-naming convention (`kubernaut_reconnect`,
  `kubernaut_get_session_transcript`), term from issue AC2's own wording ("fresh
  context started"), snake_case per yaml wire vocabulary; a2a Metadata keys are
  extension identifiers (`a2a/core.go:155`).
- Presence/absence semantics (only `fresh_start` value; no `reattached` value) —
  derived: create-vs-resume is knowable only at `Create`, so an enum would
  require Before-time knowledge that provably does not exist (overclaim class).
- Contract-stable-bounds wording for 2h/10m — derived: the bounds are Go vars
  deliberately not exposed as deploy-time config
  (`active_context_registry.go:8-9`); the only consistent wording is
  contract-stable defaults, consoles must not hardcode.
- New BR doc in `docs/requirements/` — derived: the Business Requirements Mandate
  (repo AGENTS.md) places business requirements in `docs/requirements/`; the SESS
  lineage exists only in test plans (`docs/tests/1472/TEST_PLAN.md §2.3`), a corpus
  gap; convention precedent `BR-INTERACTIVE.md`, `BR-KA-263`.

Ratification of the four derivations is requested on #2947; none is presented as an
open design choice.

## Confidence

**0.95** — two adversarial rounds converged; every seam question has a pinned
mechanism (holder, Create choke point, final-event authority, ctx-chain trace);
both high-risk unknowns (ctx flow, foreign Create callers) resolved in favor of
the design by module-source traces.
