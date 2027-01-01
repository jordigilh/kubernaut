# Test Plan — UT-AF-2989: detailInt numeric containment observability

**Issue**: #2989 · **BR**: BR-AUDIT-005 (corruption detectability), AU-3, SI-10
**Precedent**: #2946/#2985 (enum containment observability, same seam)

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
  construction — observation is a pure regression canary.
- `triage_duration_ms`: **no production emitter ever writes it** — the only
  triage.completed emitter (launcher/launcher.go:264) omits the schema-required
  key, so every event persists a fabricated 0 today. The detail_int observation
  will fire on deploy and correctly reveals this pre-existing producer bug;
  fixing the emitter is producer-side work routed to #2993 (the
  observability slice does not fabricate a duration the launcher never measured).
- `total_duration_ms`: session/statemachine.go:491 legitimately omits the key
  when the CRD re-read fails or the creation timestamp is zero — the error is
  currently swallowed; the observation surfaces that the persisted 0 is
  fabricated on that path (fail-open safety).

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
