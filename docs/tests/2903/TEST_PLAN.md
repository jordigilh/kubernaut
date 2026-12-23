# Test Plan: kubernaut#2903 — Console Session-Transcript As-Of Read (Chat Resync)

> **Template Version**: 2.0 — Hybrid IEEE 829-2008 + Kubernaut

**Test Plan Identifier**: TP-2903-v1.0
**Feature**: SAR-gated, ownership-checked as-of read of the ADK session transcript as a console-typed projection (`GET /api/v1/console/sessions/{sessionID}/events`), plus the `message_id` bridge for exact-key resync stitching.
**Version**: 1.0
**Created**: 2026-12-21
**Author**: AI agent (jordigilh supervised)
**Status**: Active (RED)
**Branch**: `feat/2903-console-contract`

---

## 1. Introduction

### 1.1 Purpose

The Console chat client loses its SSE stream on any reconnect. This feature
serves the server's own record of the session transcript so a resync restores
durable-content parity (Q&A turns, tool results, decisions). This plan proves
the read's authorization, fail-closed ordering, projection fidelity, honest
limits and audit attribution before implementation (TDD RED).

### 1.2 Objectives

1. **Contract conformance**: every servable body validates against the pinned
   OpenAPI spec (commit `c84b591c7`); undocumented fields are rejected.
2. **Fail-closed ordering**: validate → SAR → ownership → read → classify;
   the session source is never queried when the authorizer errors.
3. **Deterministic identity**: `message_id` is a pure composite of
   invocation_id + timestamp + sequence; live-streamed and resynced
   representations of the same stored event carry the same id.
4. **Honest limits**: restart/retention loss => `not_found`; over-budget =>
   `unavailable` (retry with smaller tail); `completeness: truncated` when
   the tail window cut floor-satisfying events.

### 1.3 Success Metrics

| Metric | Target | Measurement |
|--------|--------|-------------|
| Unit pass rate (in-scope scenarios) | 100% at GREEN | `go test ./pkg/apifrontend/sessiontranscript/...` |
| Integration pass rate | 100% at GREEN | handler + session + cmd + launcher suites |
| Spec conformance | 100% | IT-AF-2903-OPENAPI VisitJSON assertions |
| Regressions | 0 | existing family suites stay green |

---

## 2. References

### 2.1 Authority

- BR-INTERACTIVE-013 (`docs/requirements/BR-INTERACTIVE.md`)
- BR-AUDIT-005 v2.0 (read audit trail), DD-AF-020 (console read family)
- Issue #2903 + pinned spec commit `c84b591c7`
  (issuecomment-7918891252), console cross-refs kubernaut-console#402, #406
- Spike evidence: issuecomment-7916813013 (all four seams execution-proven)

### 2.2 Cross-References

- `api/apifrontend/openapi/apifrontend-v1.yaml` — the contract of record
- Family precedents: `console_audit_lifecycle*`, `console_clusterread_openapi_test.go`,
  `console_executionread_openapi_2766_test.go`, `console_oas_tightening_2825_test.go`

---

## 3. Risks & Mitigations

| ID | Risk | Impact | Prob. | Affected Tests | Mitigation |
|----|------|--------|-------|----------------|------------|
| R1 | Live-vs-resync `message_id` divergence (sequence not computable at stream time) | Exact-key stitching breaks for the in-flight turn | Medium | UT-AF-2903-009, IT-AF-2903-BRIDGE-001 | Composite is a pure shared function; RED pins cross-seam equality on single-part fixtures; GREEN spike must extend the numbering rule to multi-part/multi-event turns before merge |
| R2 | Floor-then-tail composition mis-documented or mis-implemented | Silent event loss on resync | Low | UT-AF-2903-008, IT-AF-2903-OWNER-003/005 | Window composed client-side over the full store; projected `truncated` mirrors the cut |
| R3 | Over-budget response (untrimmed model text x 200-event default) | 503 on legitimate resync | Medium | IT-AF-2903-008 | Response-bytes guard mirrors `maxAuditLifecycleResponseBytes`; retry-with-smaller-tail documented in spec |
| R4 | Ownership bypass via decorator's ungated `Get` | Cross-user transcript leak | Low | UT-AF-2903-003/004, IT-AF-2903-WIRING-001 | SAR + ownership both precede any source query; proven by Source-never-queried stubs |

### 3.1 Risk-to-Test Traceability

R1 → UT-AF-2903-009 + IT-AF-2903-BRIDGE-001; R2 → UT-AF-2903-008 +
IT-AF-2903-OWNER-003; R3 → IT-AF-2903-008; R4 → UT-AF-2903-002..004 +
IT-AF-2903-WIRING-001.

---

## 4. Scope

### 4.1 Features to be Tested

- `pkg/apifrontend/sessiontranscript` — service: validation, SAR, ownership,
  projection, completeness, audit (pure logic + narrow seams)
- `pkg/apifrontend/session` — `CRDSessionService.ResolveOwner` +
  `GetTranscript` (ownership + filtered read over the real ADK delegate)
- `pkg/apifrontend/handler` — HTTP contract, state envelopes, problem+json,
  response-budget guard, router/middleware wiring, OpenAPI conformance
- `cmd/apifrontend` — production wiring (builder from `SessInfra` seams)
- `pkg/apifrontend/launcher` — `message_id` insertion into bridge status
  metadata (live/resync key parity)

### 4.2 Features Not to be Tested

- Console adapter rendering (kubernaut-console#402)
- Backward paging / `before` cursor (deliberately out of contract)
- Approval card surface (kubernaut-console#406; only `approval_ref` lands here)
- Durable session store / restart hydration (deferred, PR7 lineage)

### 4.3 Design Decisions

| Decision | Rationale |
|----------|-----------|
| Deterministic composite `message_id` (no append-time writer) | Backend-independent, stateless across cold start/mid-turn/post-restart; matches settled design wording |
| `not_found` (not `unavailable`) for restart loss | Process-bound store: the session is gone, not temporarily unreachable |
| tail 1–500 default 200 | Owner-approved bound justified by bounded remediation (60m timeout, 5-10m RCA); bytes guard contains size risk |
| Open `kind` string (no enum) | Old clients must render unknown kinds as opaque messages, never drop/fail |

---

## 5. Approach

### 5.1 Coverage Policy

Requirements-based (ISO/IEC/IEEE 29119-4): every BR-INTERACTIVE-013 success
criterion + applicable control has ≥1 proving UT and its wiring point has ≥1
IT. Structural coverage reported, not gated, per tier.

### 5.2 Two-Tier Minimum

UT proves service logic; IT proves handler/wiring/bridge seams. E2E deferred
to the console integration lane (console#402) — this read has no
cluster dependency beyond the fake-client session store.

### 5.3 Pass/Fail Criteria

**PASS**: all P0 UT/IT green; conformance suite green; `go build`, lint,
existing family suites green.

**FAIL**: any P0 red at GREEN phase; any served body failing VisitJSON;
source queried on authorizer error.

---

## 6. Test Items

### 6.1 Unit-Testable Code

| File | Functions/Methods |
|------|-------------------|
| `pkg/apifrontend/sessiontranscript/types.go` | `ValidateQuery`, `MessageID` |
| `pkg/apifrontend/sessiontranscript/service.go` | `Service.Read`, projection, audit emit |

### 6.2 Integration-Testable Code

| File | Functions/Methods |
|------|-------------------|
| `pkg/apifrontend/handler/console_sessiontranscript.go` | `ServeHTTP`, query parsing, budget guard |
| `pkg/apifrontend/handler/router.go` | route registration |
| `pkg/apifrontend/handler/middleware.go` | `normalizePath` |
| `pkg/apifrontend/session/service.go` | `ResolveOwner`, `GetTranscript` |
| `cmd/apifrontend/main.go` | `buildConsoleSessionTranscriptHandler` |
| `pkg/apifrontend/launcher/part_converter.go` | bridge `message_id` insertion |

---

## 7. BR Coverage Matrix

| BR / Control | Priority | Tier | Test ID |
|--------------|----------|------|---------|
| BR-INTERACTIVE-013 SC-1 (SAR+ownership, fail-closed) | P0 | Unit | UT-AF-2903-002..004 |
| BR-INTERACTIVE-013 SC-1 (wiring) | P0 | Integration | IT-AF-2903-001..005, IT-AF-2903-ROUTER-001, IT-AF-2903-WIRING-001 |
| BR-INTERACTIVE-013 SC-2 (typed projection, deterministic id) | P0 | Unit | UT-AF-2903-006, UT-AF-2903-009, UT-AF-2903-010 |
| BR-INTERACTIVE-013 SC-2 (spec conformance) | P0 | Integration | IT-AF-2903-OPENAPI-001..003 |
| BR-INTERACTIVE-013 SC-3 (audit + live/resync key parity) | P0 | Unit/Integration | UT-AF-2903-011, IT-AF-2903-BRIDGE-001 |
| BR-INTERACTIVE-013 SC-4 (honest limits) | P0 | Unit/Integration | UT-AF-2903-005, UT-AF-2903-007, UT-AF-2903-008, IT-AF-2903-006..008 |
| BR-INTERACTIVE-013 SC-5 (approval_ref only) | P0 | Unit | UT-AF-2903-010 |
| SI-10 (query validation) | P0 | Unit/Integration | UT-AF-2903-001, IT-AF-2903-003 |
| AC-6/CC7.2 (owner seam over real store) | P0 | Integration | IT-AF-2903-OWNER-001..003 |

---

## 8. Test Scenarios

### Tier 1: Unit (`pkg/apifrontend/sessiontranscript`)

| ID | Business Outcome Under Test |
|----|----------------------------|
| `UT-AF-2903-001` | Invalid queries (sessionID charset/length, tail out of bounds) are rejected before any seam runs |
| `UT-AF-2903-002` | SAR denial → forbidden, zero events, audited |
| `UT-AF-2903-003` | Authorizer error → unavailable, **Source never queried**, audited |
| `UT-AF-2903-004` | Ownership mismatch → forbidden, transcript never read, audited |
| `UT-AF-2903-005` | Missing session → not_found (never empty success) |
| `UT-AF-2903-006` | Success projection: kinds, typed payloads, ADK internals absent from wire JSON |
| `UT-AF-2903-007` | Resolvable session, zero events after floor → state=empty |
| `UT-AF-2903-008` | Tail window cut floor-satisfying events → completeness=truncated |
| `UT-AF-2903-009` | `MessageID` determinism: same inputs → same id; distinct inputs → distinct ids; re-projection stable (post-restart parity) |
| `UT-AF-2903-010` | Decision projection: causal_chain/tool_calls_count/workflow_options typed; `approval_ref` from stored rr_id; no approval card content |
| `UT-AF-2903-011` | Read audit: `console.session_transcript_read` with actor, session fingerprint, as-of marker, state, count |
| `UT-AF-2903-012` | Replay redaction parity (round 3): control-char normalization before redaction (bearer split by control char masked; \n/\t kept), causal_chain and option descriptions redacted, approval_ref never redacted; round 4: native Go containers ([]string, []map[string]any, map[string]string, []byte) walked — no UTF-8 container shape passes through unredacted; invalid UTF-8 binary bytes pass through unchanged (base64-encoded on the wire, matching the wire serializer) |

### Tier 2: Integration

| ID | Business Outcome Under Test |
|----|----------------------------|
| `IT-AF-2903-001` | Unauthenticated → 401 problem+json |
| `IT-AF-2903-002` | SAR denied or non-owner → 403 state envelope, no events |
| `IT-AF-2903-003` | Invalid/duplicated/unsupported/supplied-but-empty query → 400 problem+json |
| `IT-AF-2903-004` | Missing session → 404 state envelope |
| `IT-AF-2903-005` | Authorizer failure → 503 state envelope |
| `IT-AF-2903-006` | Authorized owner read → 200 with transcript page + one audit event |
| `IT-AF-2903-007` | Empty-after-floor → 200 state=empty |
| `IT-AF-2903-008` | Over-budget projection → 503 state envelope (retryable with smaller tail) |
| `IT-AF-2903-OPENAPI-001..003` | Served success/state/problem bodies validate against pinned spec; undocumented fields rejected |
| `IT-AF-2903-ROUTER-001` | Route registered on authenticated tier, GET-only (the unwired-route omission check is `IT-AF-2903-ROUTER-003`) |
| `IT-AF-2903-ROUTER-003` | Route omitted entirely when no handler is wired (fail-closed degradation) |
| `UT-AF-2903-024b` | `normalizePath` maps the parameterized route to its template (bounded labels) — an inline comment tag on the session row of the parent table test `TestNormalizePath_ConsoleRoutes_BoundedCardinality` (`middleware_test.go`), not a separately selectable Ginkgo spec |
| `IT-AF-2903-OWNER-001` | `ResolveOwner` returns the creator identity over the real store |
| `IT-AF-2903-OWNER-002` | Unknown session wraps `adksession.ErrNotFound` |
| `IT-AF-2903-OWNER-003` | `GetTranscript` applies the inclusive floor first, then the tail window, over the real ADK delegate and reports truncation |
| `IT-AF-2903-OWNER-005` | Out-of-order appends: a floor-qualifying tie-group sibling cut by the tail window is never silently dropped (truncated=true) |
| `IT-AF-2903-OWNER-006` | A cut tie group keeps live numbering: dropped-head group-base offsets make message_id stable across tail sizes |
| `IT-AF-2903-OWNER-008` | Retention deletion ends replay (prune drops process-local read state); terminal-phase sessions stay readable while retained |
| `IT-AF-2903-OWNER-013` | Early-CRD production flow: the ADK session is linked to the task CRD (`is-<rr>`), so retention deletion ends replay before, during (failed sweep) and after the sweep — distinct task and session IDs throughout |
| `IT-AF-2903-OWNER-014` | A sweep wiping read eligibility mid-read cannot serve the delegate's events (post-delegate-read eligibility recheck fails closed `not_found`) |
| `IT-AF-2903-OWNER-015` | Serialized commit+gauge per session: an out-of-order gauge callback cannot strand the gauge at an intermediate phase (per-CRD transition lock) |
| `UT-AF-2903-009b` | Nil part slots consume a sequence (live-bridge index parity); a cut nil-bearing tie group keeps one message_id across tail sizes |
| `IT-AF-2903-WIRING-001` | Full production router wiring: authenticated GET reaches the handler and fails closed `not_found` for unknown sessions |
| `IT-AF-2903-BRIDGE-001` | Live part-conversion emits `message_id` equal to the transcript projection's id for the same stored event |

### Tier Skip Rationale

- **E2E**: no cluster dependency beyond the fake-client session store; the
  console-side journey (adapter + rendering) is kubernaut-console#402's lane.

---

## 9. Test Cases (P0 detail)

### UT-AF-2903-003: Authorizer error fails closed, source untouched

**BR**: BR-INTERACTIVE-013 SC-1 **Priority**: P0 **File**: `pkg/apifrontend/sessiontranscript/service_test.go`

1. **Given** an authorizer stub returning an infrastructure error and a
   recording source stub
2. **When** `Read` runs
3. **Then** the result state is `unavailable`, both `ResolveOwner` and
   `ReadEvents` have zero recorded calls, and one audit event with state
   `unavailable` is emitted

### UT-AF-2903-010: approval_ref only, never the card

**BR**: BR-INTERACTIVE-013 SC-5

1. **Given** a stored `kubernaut_present_decision` FunctionCall event with
   args carrying summary, rca.causal_chain, rca.tool_calls_count, options, rr_id
2. **When** projected
3. **Then** the decision event carries typed causal_chain, tool_calls_count,
   workflow_options, `payload.approval_ref` == the stored rr_id, and no other
   approval content (no review_token, no card shape)

### IT-AF-2903-OPENAPI-003: state envelopes conform

**BR**: SC-2 **Control**: SI-10

1. **Given** the committed spec at `c84b591c7`
2. **When** the handler serves 403/404/503 state envelopes and 400 problem+json
3. **Then** each body validates against its documented response schema; an
   injected undocumented field fails validation

---

## 10. Environmental Needs

- Ginkgo/Gomega v2; `httptest` servers; fake controller-runtime client with
  the investigationsession scheme; real `adksession.InMemoryService()`.
- External deps mocked only at the narrow seams (Source, Authorizer, Auditor)
  per the mock strategy; all `pkg/` business logic real.

## 11. Execution Order

1. **RED** (this phase): suites written against skeletons; every behavior
   test fails for the asserted-contract reason.
2. **GREEN**: minimal implementation across the six files.
3. **REFACTOR**: anti-pattern checklist; build/lint/test.
4. **WIRING (CHECKPOINT W)**: IT-AF-2903-WIRING/ROUTER/OWNER green.
5. **Console handoff**: adapter friction reported against the pin.

## 14. Wiring Verification

| Code Path | Entry Point | Exit Point | Wiring IT |
|-----------|-------------|------------|-----------|
| sessiontranscript.Service | handler | 200/403/404/503 + audit | IT-AF-2903-001..008 |
| handler route | `handler.NewRouter` | mux dispatch | IT-AF-2903-ROUTER-001 |
| builder | `buildRouterConfig` | authenticated route | IT-AF-2903-WIRING-001 |
| owner seam | CRDSessionService | owner + filtered events | IT-AF-2903-OWNER-001..003 |
| bridge insertion | part converter | TaskStatusUpdateEvent.Metadata | IT-AF-2903-BRIDGE-001 |

## 16. Changelog

| Version | Date | Changes |
|---------|------|---------|
| 1.0 | 2026-12-21 | Initial RED-phase plan |
