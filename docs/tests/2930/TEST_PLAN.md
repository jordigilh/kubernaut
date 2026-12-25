# Test Plan: #2930 — enum containment for the bare enum-cast payload builders in the apifrontend store adapter

Branch: `fix/2930-enum-containment` (from `origin/main`)
Business requirements: BR-AUDIT-005 v2.0 (audit completeness — an out-of-contract producer value must not drop the AU-12 event)
Control objectives: AU-3 (content of audit records), AU-12 (audit generation), SI-10 (enum validation at the schema boundary)
Design decisions: DD-AF-012 (containment precedent — `ambiguityValueReason`), DD-AF-025 (no wire change in this PR)
Origin: #2928 sibling sweep (receipted in `docs/tests/2918/TEST_PLAN.md` §4)

## 1. Problem

Ten payload builders in `pkg/apifrontend/audit/store_adapter.go` cast Detail-map strings directly into ogen enum types. All ten fields are **required** in the DS schema, so an out-of-contract producer value fails the embedded-spec persist-path validation (`ValidateAuditEventRequest`) and drops the whole AU-12 event.

Sites (at branch point): `:445` `:455` (auth_method), `:492` (join_mode), `:558` (terminal_phase), `:1141` (triage_outcome), `:1183` (delegation_type), `:1193` (result_type), `:1202` (decision), `:1213` (endpoint), `:1232` (tool_outcome).

The complete adapter-side set: every other enum-typed payload field flows through an existing contained helper (`consoleResultState` ×16, `ambiguityValueReason`, the `degraded` switch from #2928).

## 2. Design (owner-approved 2026-12-25)

- **Strategy A, uniform with one ratified exemption**: validate-and-default per the `ambiguityValueReason` precedent for nine fields. `endpoint` stays fail-closed per the #2500 contract — its plan explicitly rejected adapter defaulting ("can misattribute A2A and hide future emitter defects"; acceptance: "no protocol default hides malformed inputs"), and the completeness loss it guarded against was already fixed at the emission points. No wire change.
- **Adapter backstop**: one generic helper validates the Detail value against the generated enum's `AllValues()` and returns a per-field lineage default on mismatch.
- **Producer typing**: named constants in `pkg/apifrontend/audit` aliasing the ogen enum constants replace the ~15 raw-string literal emitter sites for the seven untyped keys, so a producer typo becomes a compile error. The three keys already sourced from typed domain constants (`auth_method` — auth package, `join_mode`/`terminal_phase` — `v1alpha1`) stay as-is; the adapter backstop covers cross-vocabulary drift.
- **Defaults** (reachable only on a producer bug; conservative/alarm-preserving where falsification matters):

| Field | Default | Basis |
|---|---|---|
| AuthMethod (×2) | `jwt` | primary auth path |
| JoinMode | `start` | normal-path lineage |
| TerminalPhase | `Failed` | never falsely record `Completed` |
| TriageOutcome | `error` | degradation analog (`consoleResultState` → `unavailable`) |
| DelegationType | `interactive` | producer lineage |
| ResultType | `rca_failed` | conservative |
| Decision | `investigate_more` | least-committal; never `accept` |
| Endpoint | *(exempt — fail-closed)* | #2500 contract: unknown/empty stays invalid, never defaulted |
| ToolOutcome | `failure` | conservative |

## 3. Scenarios

| Scenario ID | Scenario | Expected result | Verdict |
|---|---|---|---|
| UT-AF-2930-001..008, 010 | per site: valid value passes persistence unchanged (wire shape asserted) | `event_data.<key>` equals the valid value | PASS |
| UT-AF-2930-001..008, 010 | per site: bogus value → event persists through the embedded-spec validation carrying the default | event stored; `event_data.<key>` equals the default | PASS |
| UT-AF-2930-009 | unknown `endpoint` on an access-denied event stays fail-closed (the #2500 exemption): the event fails persist-path validation carrying the raw value, never a fabricated protocol | event dropped (stored empty) | PASS |
| UT-AF-2930-011 | envelope `event_outcome` classifies from the same normalized `tool_outcome` as the payload (CodeRabbit PR #2944 r5055643870): bogus and absent → failure; valid `success` → success; `denied`/`timeout` → failure | envelope `event_outcome` equals the normalized classification | PASS |
| UT-AF-1156-032 (amended) | `tool.executed` removed from the empty-detail success table — an absent `tool_outcome` is a producer bug that now normalizes to failure in payload AND envelope (consistency with UT-AF-2930-011) | `tool.executed` with empty detail → envelope failure | PASS |
| UT-AF-1156-001..030 (regression) | existing event-type mapping and payload table | unchanged (one fixture corrected: `UT-AF-1156-023` `"delegated"` → `"escalated"` — `"delegated"` is outside the schema enum and the fixture only passed because `capturingStore` does not validate) | PASS |

Wiring: the backstop runs inside `buildXxxPayload`, the production persist path (`StoreAdapter.Emit` → builder → ogen client → DS); the specs exercise the same `ValidateAuditEventRequest` the `BufferedAuditStore` applies before buffering (validatingStore lineage, #2749 pattern).

## 4. Out of scope (receipted)

- **Fallback observability (deferred to #2946)**: `detailEnum`'s default path is silent — a producer bug persists as a semantically different value with no trace (OCR confirming-pass finding on `2bf19f127`, medium). The fix needs a metric/log seam through the builder table (new machinery, owner design decision) and must cover the whole containment family (`detailEnum`, the `degraded` switch, `ambiguityValueReason`, `consoleResultState`), not one helper. Deferred per the in-loop scope rule.
- The three typed-domain keys keep their producer types; swapping them for ogen constants would duplicate a single source of truth the CRD/auth packages already own.
- Schema enum narrowing (e.g. dead `Decision` values `reject`/`investigate_more`/`cancel` have no producer) — removing enum values is a breaking wire change; DD-AF-025 is additive-only. A future feature recording real user decisions at `ka_tools.go:374` owns revisiting the wildcard question for that field.
- Emitter sites for the three typed keys (`auth/middleware.go`, `session/service.go`, `statemachine.go`) — already compile-safe.
- Retyping the `Detail map[string]string` seam repo-wide — the ~60-builder refactor; the per-key constants here cover the enum-valued subset.

## 5. Gates

- `go build ./...`, `golangci-lint run --timeout=5m`, affected package suites
- REFACTOR pass as its own commit (mandatory pre-push gate)
- OCR exit pass in ensemble mode (4-run, per ocr-gate-loop skill)
