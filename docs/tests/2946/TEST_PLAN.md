# Test Plan: #2946 — observable enum-containment fallbacks in the apifrontend store adapter

Branch: `fix/2946-audit-enum-fallback` (from `origin/main`)
Business requirements: BR-AUDIT-005 v2.0 (audit completeness — now including corruption detectability)
Control objectives: AU-3 (content of audit records), SI-10 (input validation at the schema boundary); AU-12 unchanged (persist-not-drop, #2930)
Design decisions: DD-AF-012 (containment precedent), DD-AUDIT-008 (builder-table registry pattern — unchanged)
Origin: OCR confirming pass on PR #2944 head `2bf19f127`, deferred in `docs/tests/2930/TEST_PLAN.md` §4

## 1. Problem

All four containment sites in `pkg/apifrontend/audit/store_adapter.go` substitute (or skip) a producer value silently when it is missing or not an allowed enum member: `detailEnum` (nine fields, #2930/#2944), the `degraded` marker switch (#2918/#2928), `ambiguityReasonValue` (DD-AF-012/#2658), and `consoleResultState` (console read families). A genuine emitter bug is recorded as a semantically different value with no log, metric, or error trace — audit corruption that is undetectable in production.

## 2. Design (seam decision)

**Per-event containment-fallback record drained by `StoreAdapter.Emit`.**

- The record rides the `*Event` every containment helper already receives (`detailEnum`'s first param changes `map[string]string` → `*Event`, 10 in-file call sites; the other three sites already hold the event). `Event.containmentFallbacks` is unexported, written only by the builders, and drained (reset) by `Emit` on every return path.
- `Emit`'s drain logs one line per fallback — `site`, `field`, `raw_value`, `event_type`, `correlation_id` (CC7.2 reconstruction joins on the correlation id) — and increments a narrow `EnumFallbackObserver` interface, satisfied structurally by `metrics.Registry` (`af_audit_enum_fallback_total{site,field}`), wired in `cmd/apifrontend/buildAuditWiring`. Nil observer = log-only.
- Deduplicated per (site, field, raw) within one event so envelope classification and payload build of the same producer bug (UT-AF-2930-011 lineage) count once.

Alternatives rejected:
- Threading a handle into the ~60 pure builders — churn on every signature, the registry map, and every direct call site.
- Package-level counter/sink — contradicts the repo's stated DI philosophy (`metrics.go`: "avoiding package-level Prometheus vars that silently use the default registry"); adds mutable package state with test-pollution and concurrency surface.
- Builders as adapter methods — **fails for the site that matters most**: `detailEnum` is generic (`[E interface{ AllValues() []E; ~string }]`) and Go methods cannot have type parameters, so the largest refactor still cannot give `detailEnum` an adapter receiver.

Side fix required by the observability: `isConsoleReadFailure` previously computed `consoleResultState` for **every** event type (discarded for non-console types); it now computes state per console-only case arm so non-console events cannot raise `result_state` fallback noise.

## 3. Scenarios

| Scenario ID | Scenario | Expected result | Verdict |
|---|---|---|---|
| UT-AF-2946-001 | bogus `join_mode` → observer records `{detail_enum, join_mode}`; event persists | stored event + 1 observation | PASS |
| UT-AF-2946-002 | absent `tool_outcome` → single deduplicated observation (envelope + payload normalize the same bug) | exactly 1 `{detail_enum, tool_outcome}` | PASS |
| UT-AF-2946-003 | bogus `degraded` → `{degraded_marker, degraded}`; absent key → no observation (legitimate optional field) | 1 / 0 observations | PASS |
| UT-AF-2946-004 | bogus and absent `ambiguity_reason` → `{ambiguity_reason, ambiguity_reason}` (required field) | 1 observation each | PASS |
| UT-AF-2946-005 | bogus and absent console `result_state` → `{console_result_state, result_state}` | 1 observation each | PASS |
| UT-AF-2946-006 | valid values across all four sites → zero observations (negative control) | 0 observations, events persist | PASS |
| UT-AF-2946-007 | log line carries site, field, raw_value, correlation_id (zap-observer capture) | matched log entry | PASS |
| IT-AF-2946-001 | fallback reaches the REAL AF registry through the cmd wiring shape (`WithEnumFallbackObserver(reg)`) while the event persists | `af_audit_enum_fallback_total{site="detail_enum",field="join_mode"} == 1` | PASS |
| UT-AF-MET-015 | `ObserveAuditEnumFallback` increments the counter by site/field; family registered | counter delta 2 / 1 | PASS |
| UT-AF-MET-014 (amended) | family count 16 → 17 with `af_audit_enum_fallback_total` | gatherable, exactly 17 | PASS |
| UT-AF-2930-001..011 (regression) | containment behavior unchanged — persist-not-drop, defaults, fail-closed endpoint | unchanged | PASS |

## 4. Wiring Manifest

| Component | Production Entry Point | Wiring Code Location | Test ID |
|---|---|---|---|
| `AuditEnumFallbacks` CounterVec + `ObserveAuditEnumFallback` | `metrics.NewRegistry()` in `cmd/apifrontend/main.go` | `pkg/apifrontend/metrics/metrics.go` | UT-AF-MET-015 |
| `StoreAdapter.fallbackObserver` option | `buildAuditWiring` → `NewStoreAdapter` | `cmd/apifrontend/main.go` | IT-AF-2946-001 |
| `recordContainmentFallback` at the 4 sites | `StoreAdapter.Emit` (real persist path, validatingStore lineage) | `pkg/apifrontend/audit/store_adapter.go` | UT-AF-2946-001..007 |

## 5. Delivered in this slice (amended 2027-01-01 per owner correction)

- **Prometheus alert rule**: `ApifrontendAuditEnumFallback` (critical, fires on any
  increment of `af_audit_enum_fallback_total`) added to the AF rules fixture, with
  its runbook in this repo at `docs/operations/runbooks/apifrontend-audit-enum-fallback-runbook.md`.
  The original out-of-scope receipt ("requires a runbook_url in the external
  kubernaut-apifrontend repo") was wrong: that repository is archived; AF runbooks
  live in this repo. Known residual, flagged for the owner: the 17 pre-existing
  alerts in the fixture still carry runbook_url links into the archived repository —
  a sweep is a separate decision (each RB-AF-XXX document would need a home here
  first).

## 6. Out of scope (receipted)

- **`detailInt` silent default** (`strconv.Atoi` → 0): a sibling silent-fallback class in the same file, but outside the issue's four named containment sites; routing to a follow-up if the owner wants numeric containment in the same family. *(Resolved by #2989: the numeric family is now observable via site `detail_int` — see docs/tests/2989/TEST_PLAN.md.)*
- `EventKAResultReceived`'s raw (unnormalized) `tool_outcome` classification (#2370 behavior) — intentionally unchanged.
- The `#2500` endpoint exemption (fail-closed) — unchanged per UT-AF-2930-009.

## 6. Gates

- `go build ./...`, `golangci-lint run --timeout=5m`, `make test`, affected package suites
- REFACTOR pass as its own commit (mandatory pre-push gate)
- OCR exit pass (ocr-gate-run.sh, ensemble mode per ocr-gate-loop skill)
