# API Frontend — Audit Containment Fallback Runbook

**Version**: v1.0
**Last Updated**: 2027-01-01
**Status**: Production Ready
**Alert**: `ApifrontendAuditEnumFallback` (severity: critical); `ApifrontendAuditEnumFallbackKnownSeries` (severity: warning, covering the known pre-existing series below)
**Controls**: BR-AUDIT-005 (audit completeness / corruption detectability), AU-3, SI-10

---

## What this alert means

A producer value for a **schema-required audit field** — an enum member or a
numeric detail value — was missing or out of contract when the API Frontend
built an event's typed audit payload. The
adapter's containment logic substituted the lineage default (or skipped an optional
marker) so the AU-12 event stayed persistable — but the stored audit record now
carries a **semantically corrected value, not what the emitter actually produced**.

Any firing of the critical alert means an emitter regression is live: either a
constant was renamed or retyped without updating the payload schema, or an
emission path stopped setting a required key. Producers are expected to write
compile-time constants or typed values, so a critical firing is a code defect —
never user input.

Known-firing series at deploy time (a pre-existing producer gap this observability
surfaced, not a regression of the fallback machinery) — it pages the
**warning**-severity `ApifrontendAuditEnumFallbackKnownSeries` alert, never
critical, until a producer fix lands:

- `detail_int`/`total_duration_ms` — session/statemachine.go omits the key when
  the terminal-transition CRD re-read fails or the creation timestamp is zero;
  both degraded paths now LOG at the producer, so the firing joins to a visible
  cause. The stored 0 is fabricated there.

The `triage_duration_ms` series graduated off the known-series alert: the
launcher's triage.completed emitter now measures the task span (a start time
threaded from the A2A before-callback to the after-callback), so any future
firing is a genuine regression and pages critical.

The high-frequency emitters were fixed in this slice so ordinary traffic stays
alert-silent: the A2A tool-call callback, the interactive `kubernaut_message`/
`kubernaut_status` tools, and the MCP stub fallback handler now measure and emit
`execution_duration_ms`; the launcher's triage.completed emitter measures
`triage_duration_ms` across the A2A task span; and `CircuitBreakerAuditFunc`
emits a per-transition `failure_count` — the trip-relevant consecutive-failure
count derived from the transition shape (the configured threshold on a
Closed→Open trip, since ReadyToTrip fires at equality; 1 on a HalfOpen→Open
trip, since gobreaker trips a half-open breaker on its first failed probe; 0 on
a recovery transition, where the reset counters are factually 0) — plus the
optional `threshold` field carrying the configured value.

Metric: `af_audit_enum_fallback_total{site, field}`, incremented once per event per
distinct fallback (deduplicated within an event). Sites:

| Site | Meaning | Default applied |
|------|---------|-----------------|
| `detail_enum` | One of the nine required enum payload fields (`join_mode`, `terminal_phase`, `triage_outcome`, `tool_outcome`, …) | Per-field lineage default (e.g. `terminal_phase` → `Failed`) |
| `detail_int` | A numeric detail value was malformed, negative (no detailInt field is legitimately negative), or a schema-required one was absent (`failure_count`, `total_duration_ms`, `triage_duration_ms`, `execution_duration_ms`, `workflow_count`); malformed/negative optional counts (`total_events`, `event_count`) are observed too. An out-of-range value (overflow) persists the 0 default and is observed | `0` (or the field stays unset) |
| `degraded_marker` | The session phase-change `degraded` marker was present but out of contract | Field skipped (left unset) |
| `ambiguity_reason` | The severity-triage ambiguity reason was missing or unknown | `cluster_scoped_only` |
| `console_result_state` | A console read's `result_state` was missing or outside the vocabulary | `unavailable` |

## Diagnosis

1. **Identify the site and field**:

   ```promql
   sum by (site, field) (increase(af_audit_enum_fallback_total[10m]))
   ```

2. **Find the raw producer value and the affected event type** in the apifrontend
   logs. Each fallback also logs one line carrying everything needed to trace the
   event:

   ```
   audit containment fallback: producer value missing or out of contract, lineage default applied
   site=<site> field=<field> raw_value=<raw> event_type=<apifrontend.*> correlation_id=<id>
   ```

   The `correlation_id` joins the fallback to the stored audit event (CC7.2
   reconstruction queries).

3. **Map the event type + field to the emitting code**. The emitting services all
   live in this repo: session lifecycle in `pkg/apifrontend/session/`, severity
   triage in `pkg/apifrontend/severity/`, the console read families under
   `pkg/apifrontend/{policyread,clusterread,workflowread,executionread,remediationcase,auditlifecycle,sessiontranscript}/`,
   and the adapter-side containment in `pkg/apifrontend/audit/store_adapter.go`.

4. **Assess blast radius**: query the audit trail for the affected event types over
   the firing window. Remember the stored `event_data` for the affected field is the
   lineage default — for `terminal_phase` the default is `Failed`, so genuine
   completions during the regression window may be misrecorded.

## Remediation

1. Fix the emitting constant or the missing emission key at its source (the
   adapter's default is a backstop, not the contract — producers must write
   valid enum members / parseable numbers).
2. If the new producer value is legitimate (vocabulary extension), extend the
   OpenAPI enum in `api/openapi/data-storage-v1.yaml` FIRST — see the contract note
   on `consoleResultState` in `pkg/apifrontend/audit/store_adapter.go` for why
   emitting an unlisted value loses the audit record wholesale (AU-9).
3. Deploy the fix and confirm the counter stops increasing:

   ```promql
   increase(af_audit_enum_fallback_total[5m])
   ```

## Escalation

Audit-trail corruption of compliance-category events: if the affected window
overlaps a compliance-relevant operation, involve the audit owner before
dismissing the alert — the misrecorded values may need a documented correction
rather than just a code fix.
