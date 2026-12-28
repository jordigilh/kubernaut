# DD-AF-026: Console Transcript Cursor Reconciliation

Status: Ratified on issue #2959 (2026-12-27). Supersedes the cursor prose this
amends in `api/apifrontend/openapi/apifrontend-v1.yaml` (PR #2952 residue).

## Context

The console-transcript read's `cursor` query param published
`pattern: '^st-[0-9a-f]{32}$'` inline while the value it names —
`SessionEvent.message_id` — is declared opaque (`minLength: 1`, "clients must
not parse it"). No correct client is ever blocked; the defect is documentary:
two declarations of the same value disagree on what a reader may assume.
Adjacent prose gaps (cross-session disposition, 404/400 boundary, nil-parts
completeness, empty-truncated corner, stale `after` composition, a line-wrap
splice) and the spec's issue-citation convention were scoped into the same
pass by the issue's addenda.

## Decision

1. **Named cursor schema (owner-selected, option 1 of #2959):** the cursor
   param references `components/schemas/TranscriptCursor` — the pinned
   `st-` pattern plus a description tying it to "a previously served
   `message_id`". `SessionEvent.message_id` stays fully opaque; the two
   declarations no longer disagree because only the cursor param claims the
   wire shape. Sibling precedent: `AuditLifecycleCursor`.
2. **Prose corners, each grounded in the implementation**
   (`pkg/apifrontend/session/service.go`, `composeTranscriptWindow` and
   `resolveTranscriptCursor`):
   - Cross-session: a well-formed cursor resolving to a stored part of a
     different session — or to no stored part of this session — is 404
     `not_found`; the read never serves another session's events.
   - 400/404 boundary: shape failure (pattern) is 400; well-formed but
     unresolvable (including cross-session) is 404.
   - Nil-parts older region: all-nil-parts entries are floor-passing events
     that remain — the page reports `truncated` and the walk continues.
   - Nothing projectable below the cut: the window collapses to an honest
     empty `complete` page (the walk has no continuation key and ends).
   - `after` composition prose names all three bounds in order: `after`
     floor, then cursor bound, then `tail`.
   - The line-wrap-spliced paragraph is re-flowed.
3. **Citation convention (owner-selected):** contract descriptions carry
   BR-*/DD-* requirement IDs and normative text only; issue numbers
   (`#NNN`, `Issue #NNN`, hyphenated `issue-NNNN`, cross-repo
   `kubernaut-console#NNN`/`console#NNN` provenance mentions) live in git
   history. Mechanical sweep over `apifrontend-v1.yaml` description prose;
   no normative text changes. Application rulings (residue classes):
   - `Milestone C`, `lanes F3/F4`, `C5`/`C7`, `invariant` — domain
     identifiers kept; their issue-number anchors dropped.
   - `round-4 AB1`, `#287 A1/I3`, `review round 1` — review-round
     provenance, dropped; the refusal/limitation semantics they annotated
     remain.
   - YAML `#` comments (not projected into generated types) are out of
     scope and retain their `console#315` provenance.

4. **Implementation-review nuances (folded into the spec prose):**
   - The cursor composite is not session-bound; the spec claims the
     STRUCTURAL guarantee (resolution is scoped to this session's stored
     parts — another session's events are never served) rather than a
     probabilistic cross-session 404.
   - The 400-vs-404 boundary is the HTTP contract; the exported
     `SessionStore.GetTranscript` seam independently fails closed 404 on
     malformed shape (defense-in-depth at the seam, not the wire).
   - The pin test gains an explicit `Schema.Ref ==
     "#/components/schemas/TranscriptCursor"` assertion so the named
     schema is pinned, not just any schema carrying the pattern.

## Acceptance

- `console_sessiontranscript_cursor_openapi_2950_test.go` (IT-AF-2950-OPENAPI,
  FedRAMP SI-10) pins the named `TranscriptCursor` schema and its pattern.
- No `#NNN`/`Issue #NNN` citations remain in the spec's description prose;
   BR-*/DD-* IDs all preserved.
- Server runtime unchanged (no codegen from `apifrontend-v1.yaml`).
- Console impact: the vendored pin must repin; the generated-artifact
  exemption can retire after the repin (kubernaut-console#466).

## Residuals

- None. Backwards compatibility explicitly waived by the owner (2026-12-27).
Non-blocking review residue: the cursor-bound-vs-floor ordering prose in
session/service.go:537-539 describes the same commuting filters in a
different order than the spec; left as-is (Go-comment churn is out of this
spec slice's scope).
