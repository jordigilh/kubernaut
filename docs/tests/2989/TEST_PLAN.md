# Test Plan — UT-AF-2989: detailInt numeric containment observability

Issue 2989 · BR: BR-AUDIT-005 (corruption detectability), AU-3, SI-10.
Precedent: issue 2946 / PR 2985 (enum containment observability, same seam).

## 1. Scope

`detailInt` in `pkg/apifrontend/audit/store_adapter.go` silently defaults a
malformed or missing numeric Detail value to 0. This slice makes every numeric
containment fallback observable through the existing per-event
`containmentFallbacks` record drained by `StoreAdapter.Emit` (log line +
`af_audit_enum_fallback_total{site,field}` via `EnumFallbackObserver`), with
site label value `detail_int`.

### Per-field preflight (against `api/openapi/data-storage-v1.yaml`)

| Field | Payload | Schema | Absent observed? |
|---|---|---|---|
| `failure_count` | CircuitbreakerTrip | required | yes |
| `total_duration_ms` | SessionCompleted | required | yes |
| `triage_duration_ms` | TriageCompleted | required | yes |
| `execution_duration_ms` | ToolExecuted | required | yes |
| `workflow_count` | WorkflowDiscovery | required | yes |
| `total_events` | ConsoleAuditLifecycleRead | optional | no (presence-guarded at call site) |
| `event_count` | ConsoleSessionTranscriptRead | optional | no (existing presence guard) |

Malformed values (`strconv.Atoi` failure) are observed at all seven sites —
always a producer bug. Persisted-value behavior is unchanged (required sites
default to 0; `total_events` stays unset; `event_count` persists the recorded 0).

### Producer preflight (who actually writes each key)

- `failure_count` (launcher/reinvoking_runner.go), `workflow_count` and
  `execution_duration_ms` (handler/mcp_bridge.go): always written, numeric by
  construction — observation is a pure regression canary. CodeRabbit review of
  the first PR revision corrected this row's earlier "always written" claim
  for `execution_duration_ms` and `failure_count`: two more emitters existed.
- `execution_duration_ms` is now measured and written by ALL THREE tool
  emitters (this PR's fix batch): the A2A callback (agent/root.go, a
  before-callback start map — the metrics pair's pattern), the interactive
  tools (tools/ka_interactive.go, timed around InvokeAction), and the MCP
  bridge (pre-existing).
- `failure_count` is written by both circuitbreaker.trip emitters: the
  launcher (its retry threshold) and CircuitBreakerAuditFunc (the configured
  failure threshold the trip decision used — gobreaker resets its counters
  before OnStateChange fires, so the live count is unobservable there; the
  launcher's threshold-as-count semantics are the ratified precedent).
- `triage_duration_ms`: **no production emitter ever writes it** — the only
  triage.completed emitter (launcher/launcher.go) omits the schema-required
  key, so every event persists a fabricated 0 today. The detail_int observation
  will fire on deploy and correctly reveals this pre-existing producer bug;
  fixing the emitter is producer-side work routed to #2993 (the
  observability slice does not fabricate a duration the launcher never measured).
- `total_duration_ms`: session/statemachine.go legitimately omits the key
  when the CRD re-read fails or the creation timestamp is zero — the error is
  currently swallowed; the observation surfaces that the persisted 0 is
  fabricated on that path (fail-open safety).

### Range-error decision (CodeRabbit nitpick, receipted)

An out-of-range value (`strconv.Atoi` returns ErrRange with a clamped value)
persists the family default 0, not the clamp: a clamped MaxInt64 is as
fabricated as 0, and 0 is the family's lineage default everywhere else. The
fallback observation records the raw producer value either way. Pinned by
UT-AF-2989-006.

### Metric family decision

A new `detail_int` site label value on the existing
`af_audit_enum_fallback_total` counter rather than a sibling metric: the drain
machinery, observer interface, alert rule (label-agnostic; its first-series arm
explicitly handles a new (site, field) child), and runbook are shared, and a
sibling counter would duplicate all of them for no semantic gain. The metric
name keeps its `enum` prefix (renaming would churn dashboards/SLO references);
its help text and the runbook prose generalize to "containment".

## 2. Cells

All specs emit through the real persist path (validatingStore lineage,
`ValidateAuditEventRequest`), observer wired the way `cmd/apifrontend` wires it.

| ID | Scenario |
|---|---|
| UT-AF-2989-001 | Malformed required numeric (`failure_count="many"`) → one `{detail_int, failure_count}` observation; event persists with 0 |
| UT-AF-2989-002 | Absent required numeric (`workflow_count` omitted) → one observation; event persists |
| UT-AF-2989-003 | Malformed optional (`total_events="lots"`, `event_count="many"`) → observed; `total_events` stays unset, `event_count` persists 0; absent optional records nothing |
| UT-AF-2989-004 | Valid values across all seven sites → zero observations |
| UT-AF-2989-005 | Log line carries site, field, raw value, event type, correlation id |
| IT-AF-2989-001 | Wiring: fallback increments `af_audit_enum_fallback_total{site="detail_int",field="failure_count"}` on the real `metrics.Registry` while the event persists |

## 3. Regressions guarded

- UT-AF-1156 mapping table (`store_adapter_test.go`) stays green.
- UT-AF-2946-001..009 enum observability stays green (shared drain semantics).
- UT-AF-2749 / UT-AF-2903 payload shapes unaffected (persisted values unchanged).

## 4. Gates

`go build ./...`, `golangci-lint run --timeout=5m`, `make test`, saga-detector,
OCR gate per AGENTS.md.

## 5. Out of scope (receipted)

- Renaming `af_audit_enum_fallback_total` — label value addition only.
- `detailStr` non-numeric fields — not the numeric family (no parse failure
  mode; absent-string-key observability would be a separate slice if wanted).
- `detailStr`-served numeric-shaped strings (`limit_value`) — schema types them
  as strings; no `strconv` parse to observe.
- Post-fix hazard re-enumeration (examined, string family): the same emitters
  this batch fixed still omit required STRING fields — `circuit_name`
  (CircuitBreakerAuditFunc writes `dependency`, the builder reads
  `circuit_name`) and `session_id` on the A2A tool.executed path. Both are the
  string family's silent-default class, receipted here; a follow-up needs the
  same owner decision the numeric family got.
