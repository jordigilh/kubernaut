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
always a producer bug. Persisted-value behavior is unchanged for in-range
values (required sites default to 0; `total_events` stays unset; `event_count`
persists the recorded 0); the range-error exception (0, not strconv's clamp)
is receipted below.

### Producer preflight (who actually writes each key)

- `failure_count` (launcher/reinvoking_runner.go), `workflow_count` and
  `execution_duration_ms` (handler/mcp_bridge.go): always written, numeric by
  construction — observation is a pure regression canary. CodeRabbit review of
  the first PR revision corrected this row's earlier "always written" claim
  for `execution_duration_ms` and `failure_count`: two more emitters existed.
- `execution_duration_ms` is now measured and written by ALL FOUR tool
  emitters (this PR's fix batches): the A2A callback (agent/root.go, a
  before-callback start map — the metrics pair's pattern), the interactive
  tools (tools/ka_interactive.go, timed around InvokeAction), the MCP
  bridge (pre-existing), and the MCP stub fallback handler
  (handler/mcp.go DefaultMCPTools path — the fresh-eyes fourth emitter).
- `failure_count` is written by both circuitbreaker.trip emitters: the
  launcher (its retry threshold) and CircuitBreakerAuditFunc, with the
  trip-relevant consecutive-failure count derived from the transition shape
  (gobreaker resets its counters in setState before OnStateChange fires, so
  the live count is unobservable at emission time): the configured threshold
  on a Closed→Open trip (ReadyToTrip fires at ConsecutiveFailures >=
  threshold, and the first crossing is equality), 1 on a HalfOpen→Open trip
  (gobreaker v2.4.0 trips a half-open breaker on its first failed probe,
  gobreaker.go:295-296), and 0 on a recovery transition. The configured
  threshold also rides the payload's optional `threshold` field on every
  transition, presence-guarded from the emitter's `failure_threshold` detail
  key.
- `triage_duration_ms`: now measured and written by the launcher's
  triage.completed emitter (this PR's producer fix, closing #2993): a start
  time threaded from the A2A BeforeExecuteCallback to the AfterExecuteCallback
  (the before-callback's returned context reaches the after-callback — verified
  in the ADK executor wiring). Absent only on an abnormal flow whose
  before-callback never ran, where the detail_int observation correctly
  signals it. Pinned by UT-AF-2995-P1.
- `total_duration_ms`: session/statemachine.go omits the key when the CRD
  re-read fails or the creation timestamp is zero — both degraded paths now
  LOG at the producer (the previously swallowed error is visible), and the
  detail_int observation joins the firing to that logged cause. The series
  stays on the warning-severity known-series alert until a producer fix
  lands.

### Range-error and negative-value decision (review receipts)

An out-of-range value (`strconv.Atoi` returns ErrRange with a clamped value)
persists the family default 0, not the clamp: a clamped MaxInt64 is as
fabricated as 0, and 0 is the family's lineage default everywhere else. A
negative value is the same corruption class (no detailInt field — count,
duration or threshold — is legitimately negative; a duration computed by
subtraction can go negative on clock skew): observed, 0 persisted. The
fallback observation records the raw producer value either way. Pinned by
UT-AF-2989-006 (overflow) and UT-AF-2989-015 (negative required + negative
optional).

### Metric family decision

A new `detail_int` site label value on the existing
`af_audit_enum_fallback_total` counter rather than a sibling metric: the drain
machinery, observer interface, alert rule (label-agnostic; its first-series arm
explicitly handles a new (site, field) child), and runbook are shared, and a
sibling counter would duplicate all of them for no semantic gain. The metric
name keeps its `enum` prefix (renaming would churn dashboards/SLO references);
its help text and the runbook prose generalize to "containment".

### Alert split decision (round 2)

The receipted pre-existing producer series fire on ordinary traffic, so they
are excluded from the critical `ApifrontendAuditEnumFallback` alert and
covered by the new warning-severity `ApifrontendAuditEnumFallbackKnownSeries`
alert (both arms of the critical expression exclude the known field name; the
warning alert matches exactly that series). After the launcher producer fix
(UT-AF-2995-P1), `triage_duration_ms` graduated off the split: the exclusion
narrowed to `total_duration_ms` alone (the statemachine degraded path, now
logged at the producer), so a future `triage_duration_ms` firing — a genuine
regression of the fixed producer — pages critical. Every other containment
series pages critical.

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
| UT-AF-2989-006 | Out-of-range numeric (`strconv.Atoi` ErrRange) → observed; persists the 0 default, not the clamp |
| UT-AF-2989-007 | Interactive `kubernaut_message`/`kubernaut_status`: measured numeric `execution_duration_ms` on tool.executed, no fallback (tools/ka_interactive.go, real InvokeAction timing) |
| UT-AF-2989-008 | Interactive `kubernaut_status`: measured numeric `execution_duration_ms` on tool.executed, no fallback (happy path; the interactive emitters have no other numeric sites) |
| UT-AF-2989-009 | A2A tool call: measured numeric `execution_duration_ms` on tool.executed via the real before/after callback pair, no fallback (agent/root.go) |
| UT-AF-2989-009b | A2A denial path: a guard-short-circuited call (no tool run) still records `execution_duration_ms` — ADK runs after-callbacks even then |
| UT-AF-2989-010 | Circuit breaker trip transition (Closed→Open): `failure_count` == configured threshold (ReadyToTrip fires at equality), numeric-contract-complete, no fallback (resilience/circuitbreaker.go) |
| UT-AF-2989-011 | Recovery transition (open → half-open → open): `failure_count` == 0 on the recovery transition (gobreaker's reset counters) and == 1 on the half-open re-trip (first failed probe), + optional `threshold` == configured value, no fallback |
| UT-AF-2989-012 | MCP stub fallback handler (DefaultMCPTools, no Bridge): real MCP JSON-RPC over httptest (initialize + tools/call) → measured numeric `execution_duration_ms` on tool.executed, no fallback |
| UT-AF-2989-013 | Alert split (promql behavioral, both expressions loaded from the rules fixture): the two known detail_int series never fire critical but do fire the warning-severity known-series alert; other sites/fields still fire critical |
| UT-AF-2989-014 | Sweep retention: an active kubernaut_watch start 6 minutes into a 15-minute run survives a sweep pass (retention = max watch duration + 5m margin); abandoned entries past retention still evicted |
| UT-AF-2989-015 | Negative values (required and optional): observed as the same corruption class, 0 persisted |
| UT-AF-2995-P1 | Launcher triage.completed (real before→after callback pair through the ADK context flow): measured numeric triage_duration_ms, no fallback |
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
- Interactive error-path audit gap (examined, fresh-eyes round 2):
  `invokeInteractiveAction`'s error path returns before any audit emit, so a
  FAILED `kubernaut_message`/`kubernaut_status` call leaves no tool.executed
  (or tool.failed) record at all. No numeric containment fallback fires there
  (nothing is emitted), so the alert stays quiet; making failed interactive
  calls auditable is a separate slice, receipted here.
