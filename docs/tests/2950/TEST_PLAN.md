# Test Plan: kubernaut#2950 — Backward Paging for the Console Session-Transcript Read

## 1. Introduction

### 1.1 Purpose

Defines the test contract for the backward-paging cursor on
`GET /api/v1/console/sessions/{sessionID}/events` (BR-INTERACTIVE-013
amendment, Issue #2950): a `cursor` query parameter that walks OLDER pages
below the tail window's cut, so truncated-page surplus events become
reachable for the console's resync recovery walk (kubernaut-console#425 R2).

### 1.2 Objectives

1. The cursor composes with the existing floor-then-tail read: `after`
   (inclusive floor) applies first, then the cursor's positional upper bound,
   then the `tail` window — each page is the exact complement of the one
   above it.
2. `message_id` values are identical across pages and across tail sizes
   (the `3aeb1a76` stability amendment is the substrate; tie-group
   boundaries at page edges keep live numbering).
3. Cursor invalidation is honest: process-bound store restart and retention
   deletion already fail closed `not_found`; a well-formed cursor that does
   not resolve to a stored part of the session is `not_found`, never an
   empty-but-successful page; a malformed cursor is a 400.
4. Every cursor read is audit-emitted exactly once with the served wire
   outcome (AU-2/AU-3, CC7.2). The cursor value itself is not a new audit
   detail: the DS-stored payload schema
   (`ApifrontendConsoleSessionTranscriptReadPayload`) has no cursor field,
   and the cursor behaves like `tail` — a query filter, not an audited
   attribute; it stays reconstructable from the served page (the cursor is
   the oldest `message_id` of the page above).

### 1.3 Success Metrics

- All Tier 1/Tier 2 scenarios pass; served bodies validate against the
  amended pinned OpenAPI spec.

## 2. References

### 2.1 Authority

- `docs/requirements/BR-INTERACTIVE.md` — BR-INTERACTIVE-013 (amended SC-4)
- `api/apifrontend/openapi/apifrontend-v1.yaml` — contract of record
- Issue #2950 plan-of-record comment (design)
- kubernaut-console#425 R2 (consumer residual this closes)

### 2.2 Cross-References

- #2903 / #2908 read family (`IT-AF-2903-*` precedent), message_id
  stability amendment `3aeb1a76` (`IT-AF-2903-OWNER-007`)
- #2532 durable turn-checkpoint storage (restart boundary context)

## 3. Risks & Mitigations

| Risk | Mitigation |
|------|------------|
| Cursor resolution recomputes message_id with numbering that diverges from the live bridge / projection | Duplicate minimal composite in `pkg/apifrontend/session` pinned to `sessiontranscript.MessageID` by a cross-package guard test (TranscriptDefaultTail precedent) |
| Tie group split at a page edge renumbers parts | Group-base numbering derives from the full-history walk plus dropped-head offsets (existing SeqOffsets mechanism, unchanged) |
| Unresolvable cursor served as empty success | Resolution failure fails closed `not_found`; pinned by UT/IT |
| Out-of-order appends make the cursor bound ambiguous | The bound is positional over the stored append order — the same order the existing tail window uses; discriminated by UT-AF-2950-004b (oldest-timestamp event appended last) and documented in the spec |

## 4. Scope

### 4.1 Features to be Tested

- `cursor` query parameter: format validation, parse, pass-through.
- `CRDSessionService.GetTranscript` cursor resolution and windowing
  (positional bound, floor, tail, truncated, SeqOffsets).
- `sessiontranscript.Service.Read` cursor plumbing + audit detail.
- Handler wire behavior: 400 malformed, 404 unresolvable, 200 page/empty.
- OpenAPI spec amendment conformance.

### 4.2 Features Not to be Tested

- Console-side consumption (kubernaut-console lane, gated on this issue).
- Full history scroll UI (out of scope per #2950).
- Live SSE bridge behavior (unchanged seam).

## 5. Approach

Same as #2903: requirements-based coverage (ISO/IEC/IEEE 29119-4), Ginkgo/
Gomega BDD, two-tier minimum (UT proves logic, IT proves wiring). Pass/fail:
100% of defined in-scope scenarios pass; no pending tests.

## 6. Test Items

### 6.1 Unit-Testable Code

- `pkg/apifrontend/sessiontranscript` — `ValidateQuery` cursor format,
  `Service.Read` cursor plumbing, audit emission.
- `pkg/apifrontend/session` — `GetTranscript` cursor resolution/windowing
  over the real ADK in-memory delegate.

### 6.2 Integration-Testable Code

- `pkg/apifrontend/handler` — `cursor` param parse/validation, 400/404/200
  wire shapes, OpenAPI conformance, router/middleware behavior.
- `cmd/apifrontend` — production dispatch of a cursor read.

## 7. BR Coverage Matrix

| BR / Control | Priority | Tier | Test ID |
|--------------|----------|------|---------|
| BR-INTERACTIVE-013 SC-4a (cursor window contract) | P0 | Unit | UT-AF-2950-002..005 |
| BR-INTERACTIVE-013 SC-4a (wire behavior) | P0 | Integration | IT-AF-2950-001..004 |
| BR-INTERACTIVE-013 SC-4a (wiring) | P0 | Integration | IT-AF-2950-WIRING-001 |
| SC-2 (message_id cross-page stability) | P0 | Unit | UT-AF-2950-002, UT-AF-2950-003 |
| SI-10 (cursor format validation) | P0 | Unit/Integration | UT-AF-2950-001, IT-AF-2950-002 |
| AU-2/AU-3/CC7.2 (cursor read trail) | P0 | Unit | UT-AF-2950-006 |
| Spec conformance (SI-10) | P0 | Integration | IT-AF-2950-OPENAPI-001 |
| Cross-package composite guard | P0 | Unit | UT-AF-2950-007 |

## 8. Test Scenarios

### Tier 1: Unit

| ID | Business Outcome Under Test |
|----|----------------------------|
| `UT-AF-2950-001` | Cursor format validation: valid `st-`+32 hex accepted; malformed, empty-supplied, wrong-shape values rejected as invalid query before any seam runs |
| `UT-AF-2950-001b` | Cursor validation composes with `after` and `tail` in one query |
| `UT-AF-2950-002` | Cursor page is the exact complement below the boundary: the union of the stitched pages' `message_id` sets equals the full read's set (no gaps, no duplicates) |
| `UT-AF-2950-002b` | End-to-end stitched walk over the real store and real projection: disjoint union equals the full read, identical id→text maps |
| `UT-AF-2950-003` | A tie group spanning a page edge keeps stable `message_id` values (full-history group numbering + dropped-head offsets; nil-part slot parity) |
| `UT-AF-2950-003b` | Nil parts and page-edge tie-group splits keep one `message_id` per part through the real projection |
| `UT-AF-2950-003c` | Mid-tie-group and multi-part boundary events: the below page serves the group's stored-order prefix with the full read's ids (ensemble HIGH probe) |
| `UT-AF-2950-004` | A well-formed cursor that resolves to no stored part fails closed `not_found` — never an empty-but-successful page |
| `UT-AF-2950-004b` | Out-of-order appends (oldest-timestamp event appended last) discriminate stored-order from timestamp-order windowing; the walk partitions exactly |
| `UT-AF-2950-004c` | A malformed cursor fails closed at the exported GetTranscript seam before the resolution scan, never echoing the raw unvalidated value; the shape mirror accepts/rejects exactly what the validator does |
| `UT-AF-2950-002c` | A floored walk reproduces the floored full read exactly — the after floor cannot split a tie group |
| `UT-AF-2950-005` | Cursor + `after` floor compose: floor applies first, then the positional bound, then tail; walk reaching the floor/bottom serves state=empty, completeness=complete; truncated only when older floor-passing events remain |
| `UT-AF-2950-005b` | A walk across a state-only (nil-Content) event terminates and reaches every projectable event — state-only entries occupy no window slot |
| `UT-AF-2950-005c` | A walk across an all-nil-parts event terminates with the full read's ids — the cut collapses to the last projectable event, no truncated page is ever empty |
| `UT-AF-2950-005c-o` | Nil slots below a cut advance the group base (offsets accounting): the served sequence is the full-history sequence |
| `UT-AF-2950-005d` | A below-cursor set with no projectable events serves an honest empty COMPLETE page, never an empty truncated page |
| `UT-AF-2950-005e` | A state-only entry occupies no window slot (single-read completeness: [S, A] tail=1 serves [A] complete) |
| `UT-AF-2950-005f` | A non-projecting event leading a truncated window adds no wire events; the wire's oldest message_id continues the walk without loss |
| `UT-AF-2950-005g` | A plain (no-cursor) read skips state-only entries in the window — the shared #2903 path |
| `UT-AF-2950-006` | A cursor read emits exactly one audit event with the served outcome (same shape as a non-cursor read; cursor not a new detail — DS payload parity, pinned by the missing-key assertion) |
| `UT-AF-2950-006b` | Read passes the validated cursor to the source seam verbatim |
| `UT-AF-2950-007` | Cross-package guard: the session package's cursor message-id composite equals `sessiontranscript.MessageID` on identical inputs, and its shape mirror accepts/rejects exactly what the validator accepts/rejects |

### Tier 2: Integration

| ID | Business Outcome Under Test |
|----|----------------------------|
| `IT-AF-2950-001` | Authorized owner cursor read → 200 with the older page; completeness=truncated while older events remain |
| `IT-AF-2950-002` | Malformed/empty-supplied/duplicated `cursor` → 400 problem+json; unsupported params still 400 |
| `IT-AF-2950-003` | Unresolvable cursor → 404 state envelope |
| `IT-AF-2950-004` | A cursor read through the handler emits exactly one audit event for the served outcome (handler-owned audit boundary preserved) |
| `IT-AF-2950-OPENAPI-001` | The cursor page satisfies the pinned schema; the spec declares the `cursor` parameter |
| `IT-AF-2950-WIRING-001` | A cursor read dispatches through the production router wiring |

### Tier Skip Rationale

- **E2E**: no cluster dependency beyond the in-memory ADK store; the
  console consumption journey is kubernaut-console's lane, gated on this
  issue landing.

## 9. Test Cases (P0 detail)

### UT-AF-2950-002: cursor page is the exact complement

**BR**: BR-INTERACTIVE-013 SC-4a **Priority**: P0 **File**:
`pkg/apifrontend/session/transcript_cursor_2950_test.go`

1. **Given** a session with 12 content-bearing events, read with `tail=5`
   (page 1, truncated, newest 5).
2. **When** the oldest message_id of page 1 is passed as `cursor` with
   `tail=5` (page 2) and the walk repeats until completeness=complete.
3. **Then** the concatenated pages' `message_id` sets are disjoint and their
   union equals the `tail=500` full read's set, with identical id→text maps.

### UT-AF-2950-004: unresolvable cursor fails closed

**BR**: BR-INTERACTIVE-013 SC-4a **Priority**: P0 **File**:
`pkg/apifrontend/session/transcript_cursor_2950_test.go`

1. **Given** a resolvable session with stored events.
2. **When** `GetTranscript` is called with a well-formed `st-` cursor that
   matches no stored part.
3. **Then** the error wraps `adksession.ErrNotFound` (404 path), never a
   zero-event success.
