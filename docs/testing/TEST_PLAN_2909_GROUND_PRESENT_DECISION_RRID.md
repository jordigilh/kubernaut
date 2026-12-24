# Test Plan — #2909 Ground `kubernaut_present_decision` `rr_id` Server-Side

**Issue**: [kubernaut#2909](https://github.com/jordigilh/kubernaut/issues/2909)
**Follow-up to**: PR #2908 (#2903 session-transcript read)
**Console counterpart**: kubernaut-console#406 (approval_ref candidate-key + authoritative-read verification — unchanged, permanent defense-in-depth)
**Business requirements**: BR-INTERACTIVE-013 (trustworthy approval reference at the source), BR-AUDIT-005/AU-3 adjacent (decision artifact payload integrity)
**Control objectives**: FedRAMP SI-10 (information input validation — model-supplied `rr_id` never passes through unverified), AU-3 (content of the stored decision record), AC-6-adjacent (server-owned identity, never model-authored)

## Scope

`enforceGroundingGuard` (`pkg/apifrontend/agent/phase_guard.go`) additionally
grounds `args["rr_id"]` on `kubernaut_present_decision` at the session-state
seam (`session.StateKeyActiveRRID` — the same server-owned identity
`EventBridge.SetRRContext` carries, persisted by `storeActiveRRID` from the
tool *response* of driver-entry tools). The stored FunctionCall args — and
therefore the transcript read's `payload.approval_ref` projection
(`pkg/apifrontend/sessiontranscript/service.go` `projectDecision`, unchanged)
— carry the verified RR identity.

Behavior:

1. Stored active RR identity present → `args["rr_id"]` overwritten with it
   (hallucinated hint replaced, not merged; missing hint injected).
2. No stored identity (never set, cleared, or non-string) → an unverified
   model hint is **removed** (no approval work exists in this session; a
   fabricated `approval_ref` must not reach the transcript). This mirrors the
   guard's existing honest-payload posture on the ungrounded path.

**No wire-contract change**: pinned spec `c84b591c7`,
`SessionEventPayload.approval_ref` shape, and the console adapter are
untouched.

Out of scope: console-side verification (kubernaut-console#406 stays),
re-grounding pre-change stored sessions (forward-only: sessions stored before
this change keep the model hint forever — console verification remains
REQUIRED for them).

## Grounding path recap (why both call sites are covered)

`enforceGroundingGuard` runs from two production call sites, both already
wired (`root.go`):

- `sanitizePresentDecisionResponse` (AfterModelCallback) — mutates the raw
  FunctionCall.Args **before ADK yields/stores them**; this is the args copy
  the transcript read projects.
- `phaseGuardBefore` (BeforeToolCallback) — execution-time args,
  defense-in-depth.

Grounding `rr_id` inside `enforceGroundingGuard` therefore covers the stored
artifact at both layers, same as the RCA substitution (#2071/#2105).

## Unit tests (pkg/apifrontend/agent — UT-AF-2909)

| ID | Scenario | BR / Control | Priority |
|----|----------|--------------|----------|
| UT-AF-2909-001 | Grounded path: hallucinated `rr_id` hint replaced with the stored server identity (hint ≠ stored) | BR-INTERACTIVE-013, SI-10 | P0 |
| UT-AF-2909-002 | Grounded path: missing `rr_id` injected from stored identity when approval work exists | BR-INTERACTIVE-013 | P0 |
| UT-AF-2909-003 | Ungrounded path: hint still grounded/replaced (identity grounding is independent of content grounding) | BR-INTERACTIVE-013, SI-10 | P0 |
| UT-AF-2909-004 | No stored identity: unverified hint removed, `approval_ref` stays absent | BR-INTERACTIVE-013, SI-10 | P0 |
| UT-AF-2909-005 | State never set / non-string stored value → treated as no identity (hint removed) | SI-10 | P1 |
| UT-AF-2909-006 | AfterModelCallback seam: `sanitizePresentDecisionResponse` grounds `rr_id` on the raw FunctionCall.Args (the shape the transcript projects) | BR-INTERACTIVE-013, AU-3 | P0 |
| UT-AF-2909-007 | Matching hint left as-is (idempotent, no spurious log) — regression guard | BR-INTERACTIVE-013 | P1 |
| UT-AF-2909-008 | Transcript projection agreement: `projectDecision` maps the grounded `rr_id` string to `payload.ApprovalRef` unchanged (existing #2908 tests stay green) | BR-INTERACTIVE-013 | P0 |

## Integration tests (pkg/apifrontend/agent — IT-AF-2909)

| ID | Scenario | Wiring |
|----|----------|--------|
| IT-AF-2909-001 | Through `phaseGuardBefore` (production `before` callback from `NewPhaseGuardForTest`) on `kubernaut_present_decision` after a successful `kubernaut_investigate` whose *response* carried `rr_id`: stored args carry the verified identity even when the model supplied a wrong hint | phaseGuardBefore → enforceGroundingGuard → session state (storeActiveRRID) |
| IT-AF-2909-002 | Same, model omitted the hint: identity injected from state | same |
| IT-AF-2909-003 | A driver-entry call with a Go error / `error`-field response never populates or overwrites the trusted identity | phaseGuardAfterTool `!isSuccess` gate precedes storeActiveRRID |
| IT-AF-2909-004 | A graceful `session_expired` reconnect (nil error, no `error` field — RR missing/terminal per #1472) never populates the trusted identity; the decision carries no `approval_ref` | toolCallSucceeded session_expired gate → phaseGuardAfterTool |
| IT-AF-2909-005 | A `session_expired` retarget reconnect does not overwrite an established identity | same |
| IT-AF-2909-006 | A successful reconnect that omits `rr_id` in its response still records the input identity (fallback preserved, per the finding's explicit ask) | storeActiveRRID input-arg fallback |

## Wiring Manifest

No new component. The change is inside `enforceGroundingGuard`, already
called from two production entry points:

| Component | Production Entry Point | Wiring Code Location | IT Test ID |
|-----------|------------------------|----------------------|-----------|
| `groundPresentDecisionRRID` (via `enforceGroundingGuard`) | `sanitizePresentDecisionResponse` AfterModelCallback, registered in `pkg/apifrontend/agent/root.go` AfterModelCallbacks | `pkg/apifrontend/agent/root.go` (registration), `phase_guard.go` (call) | UT-AF-2909-006 |
| `groundPresentDecisionRRID` (via `enforceGroundingGuard`) | `phaseGuardBefore` BeforeToolCallback via `newPhaseGuard`, registered in `root.go` | `pkg/apifrontend/agent/root.go` | IT-AF-2909-001/002 |

## Acceptance mapping (issue #2909)

- "A grounded `present_decision` call stores the verified RR in `rr_id`
  (hint replaced, not merged)" → UT-AF-2909-001/003, IT-AF-2909-001.
- "Missing hint gets injected when approval work exists" → UT-AF-2909-002,
  IT-AF-2909-002.
- "New coverage pins the rr_id substitution and the no-hint case" →
  UT-AF-2909-001/002.
- "Transcript read's `approval_ref` projection needs no change and its
  existing tests stay green" → UT-AF-2909-008 + full existing
  `sessiontranscript` suite.

## Known residuals (adversarial review, #2909 loop round 1)

1. **Same-response co-emission race (accepted class, pre-existing)**: if the
   model emits `kubernaut_present_decision` in the same response as a
   driver-entry tool (ADK runs one response's tool calls concurrently),
   `sanitizePresentDecisionResponse` may read `StateKeyActiveRRID` before
   the concurrent investigate's after-callback stores it, deleting a correct
   hint from the yielded/stored args. Identical exposure already accepted
   for `StateKeyGroundedContentAvailable` (#2817 round-5 concurrency
   caveat); requires a pathological co-emission, and console#406's
   authoritative-read verification is defense-in-depth.
2. `StateKeyActiveRRID` may, after a successful (backend-verified)
   `kubernaut_reconnect` whose response omits `rr_id`, hold the call's
   input arg rather than a response-reported value (`storeActiveRRID`
   fallback) — verified by the reconnect itself having succeeded. Graceful
   `session_expired` reconnects (RR missing/terminal, #1472) are excluded
   from this fallback by `toolCallSucceeded`'s session_expired gate
   (CodeRabbit inline r5040755757): no session is established, so the
   rejected target never becomes the trusted identity.
3. **Decision-to-RR binding (owner-ruled ACCEPTED RESIDUAL per corpus)**:
   the marker carries the session's active RR identity, which after a
   failed retargeting investigate or a same-user reconnect to a different
   RR may differ from the RR the decision content relates to. Dispositioned
   against the architecture of record and control objectives (PR #2931
   ruling comment): #2903 GAP 2 chose marker semantics deliberately (no
   cross-source join); authorization (AC-6), audit-of-record (AU-2/AU-3,
   DD-AUDIT-003 catalogs on the unified audit table), and reconstruction
   (CC7.2 via correlation_id) all run through authoritative surfaces
   independent of the transcript; SI-10 is closed by this PR; ASVS 7.x
   render-time control is carried by console#406's mandatory candidate-key
   + authoritative-read verification. Worst case is presentational
   adjacency — a genuine approval-link candidate beside a no-data or
   retargeted decision. No binding follow-up required by controls.
