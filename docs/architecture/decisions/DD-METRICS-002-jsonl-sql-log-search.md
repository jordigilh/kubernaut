# DD-METRICS-002: JSONL Log SQL Searchability (DuckDB In-Place Query)

**Status**: ✅ Approved (2026-12-10, project owner)
**Decision Date**: 2026-12-10
**Version**: 1.10a
**Confidence**: 88%
**Deciders**: Kubernaut Architecture Team / project owner
**Applies To**: All Kubernaut services' logging output; shared logging configuration (`pkg/log/logger.go`, `internal/config/logging.go`); operations/forensics tooling

**Related Business Requirements**:
- BR-LOG-001: MUST provide structured logging with JSON format support (09_SHARED_UTILITIES_COMMON.md)
- BR-LOG-004: MUST provide field-based logging with consistent schema (09_SHARED_UTILITIES_COMMON.md)
- BR-LOG-006: MUST support multiple output destinations (stdout, files, remote)
- BR-LOG-007: MUST implement log rotation and retention policies
- BR-LOG-009: MUST support log forwarding and centralized collection (backs the collection path)
- BR-OPS-008: MUST provide structured logging with correlation IDs (01_MAIN_APPLICATIONS.md:294)

**Related Design Decisions**:
- DD-005: Observability Standards (Metrics and Logging)
- DD-AUDIT-003: Service Audit Trace Requirements
- ADR-034: Unified Audit Table Design (event sourcing, hash chain)
- ADR-038: Asynchronous Buffered Audit Ingestion
- LOG_CORRELATION_ID_STANDARD (architecture doc — Authoritative)
- LOGGING_STANDARD.md (architecture doc — Approved standard)

---

## Changelog

| Version | Date | Author | Changes |
|---------|------|--------|---------|
| 1.0 | 2026-12-10 | Kubernaut agent (drafted for user review) | Initial design |
| 1.1 | 2026-12-10 | Kubernaut agent | Fact-check fixes from review 1: Current Output Divergence section (actual keys `ts`/`msg`/`level`/`caller`), 13→14 services, per-service correlation-ID prefixes, schema conformance scoped as code change, template footer |
| 1.2 | 2026-12-10 | Kubernaut agent | Review 2 fixes: three logger-construction paths, LOG_CORRELATION_ID_STANDARD amendment note, security-event envelope impact, blast-radius test list, Wiring Manifest, `schema_version` BR backing, sanitization citation fix (DD-005 FR-4) |
| 1.3 | 2026-12-10 | Kubernaut agent | Review 3 (adversarial) fixes + owner decisions: dropped `attrs` nesting (flat schema; `attrs` would have required a custom zap encoder and hides drift instead of fixing it, contra Decision Driver 4); corrected construction-path enumeration (7 `ctrl.SetLogger` sites; FMC `zap.NewProduction()` is a separate mechanism with epoch-float `ts`; apifrontend bootstrap loggers); `ts`→`timestamp` reclassified as CONFORMANCE to LOG_CORRELATION_ID_STANDARD (it already mandates `timestamp`); LOGGING_STANDARD.md added to the standards updated; security-event AU-2 retention carve-out (logs are compliance records for deny/outage paths); fixed showcase query (explicit columns, correct `rem` prefix); BR-LOG-009 cited for collection; corrected "JSON comes from `LoggingConfig.Format`" claim; `service` via zap `NameKey`; console-format exemption; test-ID family per `UT-LOG-{issue}-NNN` convention |
| 1.4 | 2026-12-10 | Kubernaut agent | Round 4 delta review: pinned showcase-query column type corrected `TIMESTAMP`→`TIMESTAMPTZ` (RFC 3339 UTC values must not go through a session-timezone cast); reviewer confirmed all round-3 resolutions verified, no other findings |
| 1.4 (approved) | 2026-12-10 | Project owner | Approved via 4-round bounded review loop; owner decisions: schema normalization kept in-DD, backwards compatibility waived, `attrs` nesting rejected |
| 1.5 | 2026-12-10 | Project owner / Kubernaut agent | Post-approval amendment (owner decision, recorded on #2820 before being folded into this DD): canonical `correlation_id` value = `RemediationRequest.Name` (aligns with the audit channel, enables per-RR cross-service queries); gateway-minted `req-` ID preserved as optional `request_id` field; LOG_CORRELATION_ID_STANDARD value-semantics amendment + `kubernaut.ai`/`.io` label-spelling fix added to the same-change standards update; Divergence section documents the key-spelling and value-regime defects; Validation §2 strengthened to require all journey services to return for one RR name |
| 1.6 | 2026-12-10 | Kubernaut agent (CodeRabbit PR #2819 review) | Resolves 5 review threads: (1) Deciders metadata stale "pending final approval" dropped; (2) mandatory-field conformance pre-query added to recipes/Validation §2 — pinned `read_json` columns silently NULL missing keys (CodeRabbit DuckDB 1.1.3 probe), fails on the five always-mandatory fields, `correlation_id` reported-only; (3) **correction of the v1.4 owner-approved "service via zap NameKey" mechanism — infeasible: controller-runtime loggers chain `WithName` (`cmd/aianalysis/main.go:296`), yielding dotted names; `service` is now an explicit construction-time constant across all four mechanisms, `NameKey` stays `logger`** (schema row + Wiring Manifest row 1; owner sign-off via this PR's review); (4) Compliance table statuses ✅→📋 Planned for deferred behavior (AU-9/AU-11 non-applicability stays ✅, true today); (5) Validation §4 tightened: excluding `security_event` lines requires a demonstrated alternate retained destination (log-only records, `pkg/log/logger.go:309-364`) |
| 1.7 | 2026-12-14 | VfourTwenty (#2820 PR 0) | Implementation findings against `main` @ `4a591857b` folded in, plus the owner's answers to the four PR 0 questions on #2820 (issuecomment-7675549887; owner sign-off via the PR 0 review): (1) new Implementation Findings section (3 audit-store zap sites, dead apifrontend constructor, three timestamp precisions → one fixed-width UTC RFC 3339 nanosecond encoder, `request_id` definition, canonical `service` names, duplicate-key rules incl. DuckDB failing the whole file, plain-text stderr lines, must-gather format + sanitizer gap, fullpipeline collection only on failure, blast-radius accuracy); (2) Q1: `correlation_id` required on lines running on behalf of an RR, background lines NULL, conformance pre-query wording aligned; (2b) contributor decision: lines that log one specific audit event keep that event's audit `correlation_id` verbatim (not always an RR name), and DataStorage's write-path echo lines carry the event categories so the join counts DataStorage exactly, and must-gather keeps `security_event` lines in its collected set (checked by the #2820 test plan); (3) Q2: `security_event` logs the request id as `request_id`, log projection only (the Go field + tag rename is a contributor implementation choice); (4) Q3: Validation §2 placed as per-hop ITs + fullpipeline E2E join + attached DuckDB run, §3 gains the log-channel CC7.2 reconstruction; (5) Q4: must-gather is a forensic snapshot outside Validation §4, BR-LOG-007/AU-2 rows, Collection, §4, Negative Consequences item 4 and the retention Risks row scoped to retention-based recipes; (6) logger construction site table (31 production sites + 1 dead constructor) replaces the "exhaustive" four-mechanism claim, Wiring Manifest points at the #2820 test plan IDs; (7) DS per-correlation batch line |
| 1.8 | 2026-12-15 | VfourTwenty (#2820 PR 1) | Status after #2820 PR 1, no design change: mechanism 1 (pkg/log: Gateway, DataStorage, Notification service lines, Kubernaut Agent, the `security_event` envelope) writes the schema, noted in Current Output Divergence and the BR-LOG-001/BR-LOG-004 Compliance rows; both standards carry the key amendments (LOG_CORRELATION_ID_STANDARD v1.1, LOGGING_STANDARD v2.1), value semantics still PR 3a; the JSON-key password sanitizer rule moved to #2839 (owner ruling on the PR 0 review, still open), Collection and the must-gather finding point there; code citations changed by PR 1 give the symbol plus its line on PR 1's head (owner nit on `logFields()`); WorkflowExecution abbreviated WE, as in the test plan |
| 1.9a | 2026-12-17 | VfourTwenty (#2820 PR 2a) | Controller schema, production loaders and reload callbacks. Manager specs need the full infrastructure. |
| 1.9b | 2026-12-18 | VfourTwenty (#2820 PR 2b) | Audit, FMC and AF wiring, MCP event fields and sanitizer regression coverage. |
| 1.10a | 2026-12-20 | VfourTwenty (#2820 PR 3a) | Context helpers for RR and request IDs. RO, SP, AA and authwebhook propagate the RR name. Other services follow in 3b and 3c. The audit schema is unchanged. |

---

## Context & Problem

### Current State

- All Kubernaut services emit structured JSON logs via zap. Note the mechanism: 13 services get JSON from hardcoded `zap.NewProductionConfig()`-style construction; only the Kubernaut Agent consumes `LoggingConfig.Format` (`internal/config/logging.go:19`, `IsConsoleFormat`) to switch between JSON and console output (`cmd/kubernautagent/main.go:465`).
- Before the schema rollout, services attached correlation IDs at individual call sites. Coverage and identifier formats varied (see Current Output Divergence). The [correlation standard](../LOG_CORRELATION_ID_STANDARD.md) now defines the RR name as the common value for remediation work.
- Compliance-critical events (P0 services per DD-AUDIT-003's current Summary Table) are persisted as audit events to the unified audit table in PostgreSQL (ADR-034) via async buffered ingestion (ADR-038), already SQL-queryable by `correlation_id` for remediation request reconstruction (BR-AUDIT-005 v2.0).
- Application logs, by contrast, go to stdout/log sinks and are only searchable via grep or a log UI.

### Current Output Divergence

The following baseline predates the schema migration in #2820:

- **v1.8 status**: since #2820 PR 1, mechanism 1 (`pkg/log`: Gateway, DataStorage, Notification's service lines, Kubernaut Agent, and the `security_event` envelope at all four sites) writes `timestamp`, `level`, `service`, `message`, `schema_version` with the canonical service names. The bullets below describe the output before PR 1, on `main` @ `4a591857b` (their `pkg/log/logger.go` line refs are to that commit). For mechanisms 2 and 3 (controller-runtime mains, audit stores, FleetMetadataCache host, apifrontend) they still hold until #2820 PR 2a/2b, with one exception: the shared audit store's "Audit store initialized" line (`NewBufferedStore`, `pkg/audit/store.go:175`) names its source `audit_service` instead of `service` for every caller from PR 1 on, so on the not-yet-flipped loggers that line has `ts`/`msg` and no `service` until their PR.

- Current field names: `ts` (via `TimeKey = "ts"` in `pkg/log/logger.go:294`; `logger` via zap `NameKey`; `caller`), `msg` (zap default `MessageKey`), `level`.
- **FleetMetadataCache is a special case**: it uses `zap.NewProduction()` (`cmd/fleetmetadatacache/main.go:733`), whose `ts` is an epoch float, not RFC 3339 — a documented divergence (`pkg/log/logger.go:271-278`).
- `correlation_id` is present only where a call site explicitly adds it. Two additional live defects (found post-approval, amended here): the **key spelling differs per service** (`correlation_id` in KA vs `correlationID` in RO, `remediation_approval_request.go:174`), and the **value regime is split** — Gateway logs its own per-request ID (v1.7: a UUID, not the standard's `req-…` format, see Implementation Findings) while downstream audit correlation uses `RemediationRequest.Name` per DD-AUDIT-CORRELATION-002; neither ID alone queries the whole journey.
- There is no `schema_version` field today. `service`/`logger` is present only where a service name is set via `Options.ServiceName` (`WithName`, `pkg/log/logger.go:146-147`).

Consequently, schema conformance **is a code change** — see Implementation Details for the four distinct logger-construction mechanisms.

PR 2a implements sites 1–7 with setupControllerLogger and pkg/log.NewControllerLogger. Controller lines use the shared encoder and retain Kubernetes object metadata. PR 2b covers the independent audit loggers.

### Implementation Findings (v1.7)

Checked against `main` @ `4a591857b` for #2820 PR 0. The test plan for #2820 is [docs/testing/2820/TEST_PLAN.md](../../testing/2820/TEST_PLAN.md).

- **Three more construction sites**: the RemediationOrchestrator, Notification and EffectivenessMonitor audit stores log through their own `zaplog.NewProduction()` loggers (`cmd/remediationorchestrator/main.go:422`, `cmd/notification/main.go:547`, `cmd/effectivenessmonitor/main.go:361`), epoch-float `ts` and `msg`, same as FMC.
- **Dead apifrontend constructor**: `pkg/apifrontend/logging.NewLogger` (+ `Sync`) has no production caller, only its own test. apifrontend's production loggers are `newZapLogger` (`cmd/apifrontend/main.go:1230`) and the two bootstrap `zap.NewProduction()` loggers (`:398`, `:405`). The constructor is removed instead of conformed. The package's `WithLogger`/`WithUserID` stay (used by `pkg/apifrontend/auth/middleware.go`).
- **Three timestamp precisions**: controller-runtime's zap defaults to `RFC3339TimeEncoder` (seconds, controller-runtime v0.24.1), pkg/log uses `ISO8601TimeEncoder` (milliseconds, local offset, `pkg/log/logger.go:295`), FMC and the audit stores write epoch floats. All mechanisms move to one custom time encoder: UTC, RFC 3339, fixed 9 fractional digits. zap's `RFC3339NanoTimeEncoder` neither converts to UTC nor keeps a fixed width, and fixed width keeps byte order equal to time order for grep/sort. DuckDB `TIMESTAMPTZ` keeps microseconds.
- **`request_id`**: Gateway's request ID is a UUID (`pkg/gateway/middleware/request_id.go:73`). No code mints `req-YYYY-MM-DD-xxxxxx` ids (the standard's `GenerateID`/`CorrelationIDMiddleware` don't exist). DataStorage (chi `RequestID`, e.g. `pkg/datastorage/server/handlers.go:103`) and apifrontend (`pkg/apifrontend/auth/middleware.go:64`) already log `request_id`. `request_id` is the logging service's per-HTTP-request id: UUID in Gateway, client `X-Request-ID` or UUID in apifrontend, chi `RequestID` in DataStorage, Kubernaut Agent and FleetMetadataCache.
- **Service names drift inside one binary**: KA logs as `kubernaut-agent` (`cmd/kubernautagent/main.go:464`) and its security logger as `kubernautagent` (`cmd/kubernautagent/routes.go:115`), DataStorage as `datastorage` with an explicit `"service","data-storage"` pair (`cmd/datastorage/main.go:112`), and the audit stores pass `remediation-orchestrator`, `notification-controller`, `effectiveness-monitor`. The canonical `service` value is the `cmd/` directory name of the binary (12 service binaries: aianalysis, apifrontend, authwebhook, datastorage, effectivenessmonitor, fleetmetadatacache, gateway, kubernautagent, notification, remediationorchestrator, signalprocessing, workflowexecution). Collection reads the `service` field, not pod labels.
- **Duplicate keys**: zap does not deduplicate keys, and DuckDB 2.0.1 `read_json` fails the whole read on an object with a duplicate key (with `ignore_errors=true` it keeps the first value). Re-checked with python duckdb 2.0.1. Duplicates exist today (`level` in the "Log level configured" lines, e.g. `cmd/gateway/main.go:86`; `error` passed to `Error(err, …)` at `internal/kubernautagent/mcp/tools/investigate_discovery.go:788-789`) and more appear with the new keys (`service` at `pkg/audit/store.go:173`, `pkg/shared/k8s/ownerchain/owner_resolver.go:655-699`, `cmd/datastorage/main.go:112`, `cmd/notification/main.go:170` and `cmd/authwebhook/main.go:183`; `message` at e.g. `internal/controller/remediationorchestrator/analyzing_handler.go:276`; controller-runtime's reconcile logger already carries `namespace`/`name`, passed again at e.g. `internal/controller/remediationorchestrator/reconcile_loop.go:293`). Rule: each collision is removed in the same change as the logger change that exposes it, and a shared duplicate-key check runs on every schema test. v1.8 (#2820 PR 1; the line refs before this sentence are on `4a591857b`, like the rest of this section): the MCP go-sdk (v1.9.1) logs through KA's logger with its own `level` ("client log level set", any client can trigger it with `logging/setLevel`) and `request_id` (the JSON-RPC id on "resource subscribed"); `WithMCPLogger` (`internal/kubernautagent/mcp/server.go:47`) renames every reserved key an SDK record carries with an `mcp_` prefix (`level` → `mcp_log_level`). PR 1's other renames are listed in the #2820 test plan §4.3. Explicit `correlation_id` arguments through stored loggers (e.g. `pkg/audit/store.go:199-258`) are not collisions; a call moved onto a ctx logger that already carries `correlation_id` drops its explicit argument in the same change. `correlationID` keys are renamed to `correlation_id`.
- **Plain-text lines in the same stream**: client-go klog, net/http's default `ErrorLog`, go-redis and the otel global logger write plain text to stderr (no `klog.SetLogger`, no `Server.ErrorLog` set). One non-JSON line fails a strict `read_json`. With `ignore_errors=true` it becomes an all-NULL row that fails the conformance pre-query, and if it is the first line the read still fails unless `format='newline_delimited'` is set. Collection splits these lines out. Routing them through logr is a separate follow-up.
- **must-gather output is not JSONL**: `cmd/must-gather/collectors/logs.sh:81-86` runs `kubectl logs --timestamps --all-containers … 2>&1` (timestamp prefix, sidecars and kubectl errors mixed in), and the sanitizer only covers `*.yaml|yml|json|log|txt` (`cmd/must-gather/sanitizers/sanitize-all.sh:169`), so a new `*.jsonl` would ship unsanitized. Sanitizer failure is only a warning (`cmd/must-gather/gather.sh:230`). Two more gaps, checked by running the sanitizer on `4a591857b`: a JSON-key password (`"password":"…"`) is not masked, because the password rule needs `password` directly followed by `:` or `=` (`cmd/must-gather/sanitizers/sanitize-all.sh:78-80`; v1.8: to be fixed outside #2820 by #2839, owner ruling); and every changed file keeps its unsanitized original as `<file>.pre-sanitize` (`sanitize-all.sh:64`, copied at `:69`) inside the collection directory, which `gather.sh:263` archives whole.
- **fullpipeline collects logs only on failure**: `test/e2e/fullpipeline/suite_test.go:399` runs must-gather when a spec failed, so the join test collects logs inside its own spec.
- **Blast radius in practice**: of the seven files in the blast-radius list, only `pkg/log/logger_security_event_test.go` breaks on the rename. Its sampled control logger (`:131`) still writes `msg`, so `ctrlCount < burst` (`:142`) would pass with zero unless the control counts by `message` too. The KA/FMC/DS wiring tests count by `msg` on their own test-local host encoder (`zap.NewProductionEncoderConfig()`), so they keep passing and stay meaningful, but that encoder isn't the production one: they move the host to the shared config and count by `message` in the same commit. The delivery test builds both its host and dedicated loggers test-locally and is unaffected by the rename. The KA mcphandler characterization test logs through `funcr` (always `msg`), and the apifrontend E2E also accepts `"level"`: no change.
- **Log-level hot-reload**: no integration test proves that a level hot-reload gates log output for any service. The existing coverage is unit-level (listed in the test plan, #2835 criterion 3), the controller-runtime wiring ITs add it.
- **Count**: `cmd/` holds 12 service binaries plus must-gather. The "14 services" figure in this DD follows DD-AUDIT-003's table.

PR 2b implements sites 19–26 with pkg/log and removes unused constructor 27. The audit source stays in audit_service. APIFrontend rejects invalid levels at startup. Changing the effective `logging.level` on reload requires a restart and triggers a config rejection.

### Problem Statement

There is no SQL query path over application logs. Cross-service incident forensics requires grepping per-service log streams and mentally joining on `correlation_id`. Investigators familiar with the audit table's SQL interface cannot apply the same tooling to the application log corpus.

### Constraints

- Services run as Kubernetes pods; stdout is the current primary destination (BR-LOG-006 permits file and remote destinations).
- Application logs are not audit-table records — but see the compliance carve-out below: `security_event` log lines ARE compliance records (AU-2) and must not inherit day-level retention.
- Backwards compatibility of the current field names is explicitly NOT required (owner decision, 2026-12-10): renames may freely break existing `ts`/`msg` consumers; concomitant test/doc updates are in scope (see Blast Radius).
- No new always-on service or infrastructure for V1.
- Log volume is high and bursty (14 services per DD-AUDIT-003).

---

## Decision Drivers

1. **Faster incident forensics** — cross-service reconstruction by `correlation_id` from logs alone, using familiar SQL.
2. **Synergy with the audit table** — `correlation_id` on every RR-scoped line (v1.7, see the schema table) enables JOINs between JSONL logs and the unified audit table.
3. **Zero incremental infrastructure** — query without a new service, pipeline, or datastore.
4. **Schema stability** — SQL queryability collapses if mandatory field names drift across services (BR-LOG-004). The schema must make drift *visible*, not hide it.

---

## Alternatives Considered

### Alternative A: DuckDB querying JSONL files in place {✅ CHOSEN}

**Approach**: Keep emitting JSON lines; normalize the line schema (below); persist logs as `.jsonl` files via a collection path; query ad hoc with DuckDB using pinned-column recipes:

```sql
FROM read_json('logs/remediationorchestrator/*.jsonl',
     columns={timestamp:'TIMESTAMPTZ', level:'VARCHAR', service:'VARCHAR',
              correlation_id:'VARCHAR', message:'VARCHAR', schema_version:'VARCHAR'})
WHERE correlation_id = 'rem-2025-10-06-vwx234'
  AND timestamp BETWEEN TIMESTAMPTZ '2026-12-10T09:00:00Z' AND TIMESTAMPTZ '2026-12-10T09:15:00Z'
ORDER BY timestamp;
```

**Pros**:
- Zero ingestion pipeline, zero new services, zero added runtime load
- Real SQL (window functions, aggregations, JOINs)
- Explicit `columns` pins the mandatory schema so typing does not drift between runs
- Analyst-friendly: single static binary, runs on a laptop against collected files

**Cons**:
- Not a live tailing/monitoring solution — forensic, batch queries only
- Requires logs as persisted `.jsonl` files (pods currently log to stdout)
    - **Mitigation**: BR-LOG-006/BR-LOG-009 permit file destinations and centralized collection; the collection mechanism is deploy-time configuration, not service code
- Extra (non-mandatory) top-level fields are not typed by pinned recipes
    - **Mitigation**: extra fields may be added to `columns` ad hoc; schema standard + `schema_version` make the mandatory set stable and drift detectable

**Confidence**: 88% (chosen)

### Alternative B: Ingest application logs into the Data Storage Service's PostgreSQL {❌ Rejected}

**Approach**: Pipe JSON log lines into the Data Storage Service as an `app_logs` table.

**Pros**: live, centralized, index-backed SQL search; same datastore as the audit table.

**Cons**: sustained high-volume write load on the service that is also the audit writer (ADR-038 self-auditing pressure); couples ephemeral debug data to production DB retention/backup posture; blurs the audit/app-log boundary.

**Confidence**: 30% (rejected)

### Alternative C: Loki + LogQL (or similar log database) {❌ Rejected for V1}

**Approach**: Deploy Grafana Loki (or OpenSearch) as centralized log storage.

**Pros**: purpose-built live log search and alerting; best long-term answer for a hosted product.

**Cons**: not SQL; new always-on infrastructure violates the V1 no-new-infra constraint.

**Confidence**: 25% (rejected for V1; viable V2 candidate alongside DD-ARCH-002's query-layer V2 themes)

---

## Decision

### Chosen: Alternative A — DuckDB in-place SQL over JSONL files, with line-schema normalization

This DD couples two tightly related changes, both approved by the owner on 2026-12-10 (owner's words: avoid technical debt at implementation time):

1. **Query path**: DuckDB, analyst-side, over collected `.jsonl` files (Alternative A).
2. **Line-schema normalization**: a flat mandatory field schema (below) enforced across all services. No `attrs` nesting — nesting free-form fields behind an accessor (`attrs->>'namespace'`) is grep-hostile, hides schema drift (contra Driver 4), and would require a custom zap encoder (a new component) rather than plain `zapcore.EncoderConfig` key changes. Flat operational fields remain top-level, consistent with LOGGING_STANDARD.md.

**Compliance scope boundary (with carve-out)**:
- General application logs are **not** audit-table records and carry no AU-9/AU-11 (integrity/retention) obligations. Audit reconstruction remains exclusively the unified audit table (DD-AUDIT-003, ADR-034, BR-AUDIT-005 v2.0).
- **Carve-out**: log-borne `security_event` records (emitted by `emitSecurityEvent`, `pkg/shared/auth/middleware.go:541`) ARE the real-time AU-2 evidence for authentication/authorization decisions, including deny and outage paths where the audit table write may not occur (per the service `AUDIT_EVENT_CATALOG.md` files for data-storage, gateway, kubernaut-agent). These lines inherit the renamed keys via the shared encoder config (`buildSecurityEventLogger`, `pkg/log/logger.go:380`, derives from `baseZapConfig`). **Any collection/retention policy from this DD must exempt `security_event` lines from day-level deletion**, applying instead the audit retention floor (AU-11, category-based, 7-year default for compliance category) — retained either in the collected set itself or proven retained in an alternate destination (Validation §4). v1.7: the retention floor applies to retention-based recipes (owner decision Q4); must-gather is a forensic snapshot that never deletes. From #2820 PR 1 these records log their request id as `request_id` instead of `correlation_id` (owner decision Q2): only the log projection changes (the owner's answer names `logFields()`, `pkg/shared/auth/middleware.go:482`; renaming the `SecurityEventRecord` field and tag too, now `RequestID` / `request_id` at `:466`, so the test-side parser keeps reading the value, is a contributor implementation choice, see the #2820 test plan §4.3), the audit-channel wire format is untouched, and `correlation_id` on a log line is the RR name on RR-scoped lines (lines that echo an audit event or a requested id carry that id, see the `correlation_id` schema row).

### Architecture

```
 Services (14)                        Collection (deploy-time)         Analyst (on-demand)
┌──────────────┐   stdout JSON   ┌──────────────────────┐   .jsonl  ┌─────────────────────┐
│ RO, SP, WE,  │ ──────────────► │ node log collection  │ ────────► │ duckdb              │
│ NT, EM, KA,  │                 │ (Fluent Bit or       │  per-svc  │  read_json with      │
│ Gateway, ... │                 │  kubectl logs export)│  dir      │  pinned columns      │
└──────────────┘                 └──────────────────────┘           └─────────┬───────────┘
      │                                           │                          │ JOIN on
      │ correlation_id on RR lines                │ security_event lines     │ correlation_id
      │ (target — see divergence note)            │ retain per AU-11 floor   │
      ▼                                           ▼                          ▼
 unified audit table (PostgreSQL, ADR-034) ── optional export ────────► cross-channel forensics
      (compliance channel — audit table only; security_event log lines are AU-2 carve-out)
```

### Implementation Details

**Mandatory flat JSONL line schema (all services, BR-LOG-004):**

| Field | Type | Notes |
|---|---|---|
| `timestamp` | string, RFC 3339 UTC | **conformance**: the [Standard Log Format](../LOG_CORRELATION_ID_STANDARD.md#standard-log-format) requires `timestamp`. The legacy `ts` key violated that requirement. FMC's and the audit stores' epoch-float `ts` is normalized here too. v1.7: one custom time encoder for every mechanism, UTC with a fixed 9-digit fraction (`2026-12-10T09:00:00.120000000Z`), see Implementation Findings |
| `level` | string | `debug`/`info`/`warn`/`error` lowercase |
| `service` | string | explicit constant stamped at logger construction per binary (a shared option wired into all four mechanisms below) — **NOT derived from zap `NameKey`**: controller-runtime loggers chain `WithName` (e.g. `controllers.AIAnalysis`, `cmd/aianalysis/main.go:296`), which would leak dotted logger names into the field; `NameKey` stays `logger`. *Correction of the v1.4 "service via NameKey" mechanism, found infeasible against code evidence.* |
| `correlation_id` | string | **canonical value: `RemediationRequest.Name`** (owner decision, 2026-12-10) — aligns the log channel with the audit channel's reconstruction key per DD-AUDIT-CORRELATION-002; Gateway stamps it once it creates the RemediationRequest (or finds it on a dedup hit); today call-site-dependent — closing that gap is in scope. **v1.7 (owner decision Q1)**: required on every line that runs on behalf of an RR, including reconcile-path helpers converted from stored loggers to the ctx logger; NULL on startup/shutdown lines, on background lines (watchers, cache sync, audit flush, readiness, hot-reload) and on flows without an RR. The per-service definition of "on behalf of an RR" is the scenario matrix in the #2820 test plan (§4.4). **Exception, audit-echo lines (v1.7, contributor decision)**: a line that logs one specific audit event (DataStorage write/batch/DLQ lines, the shared audit store's per-event `StoreAudit` lines) carries that event's audit `correlation_id` verbatim, whatever id the event carries: the RR name for RR-scoped events, otherwise a non-RR id, e.g. NotificationRequest UID for standalone notifications, `pkg/notification/audit/manager.go:159`; `config-reload-<component>-<nanos>` on config-reload events, e.g. `pkg/gateway/audit_emission.go:123`; Gateway's `alertname:namespace:kind:name` on its signal events, `pkg/gateway/audit_emission.go:397-399`; apifrontend's correlation id, request id or a fresh UUID, `pkg/apifrontend/audit/store_adapter.go:95-103`, where these ids can be client-chosen). DataStorage's correlation-keyed query lines echo the requested id the same way. The shared code can't tell an RR name from another id without a lookup, and the verbatim value stays joinable with the audit table. NR UIDs and `config-reload-…` ids are not RR names and Gateway's id contains `:`. Limit: through an apifrontend audit event with a client-chosen id, or a query naming an RR, a client can make DataStorage write a line whose `correlation_id` equals an RR name, so `service` + `correlation_id` alone can't prove DataStorage participation. DataStorage's write-path echo lines therefore also log the events' `event_category`/`event_categories`, and the join counts DataStorage only from write-path lines with a non-`apifrontend` category. Audit flush-cycle lines (no single event) stay NULL |
| `message` | string | Replaces zap’s `msg` as documented in [Standard Log Format](../LOG_CORRELATION_ID_STANDARD.md#standard-log-format). |
| `schema_version` | string | `"1"`; backed by BR-LOG-004 as the mechanism declaring/detecting a consistent schema |
| `request_id` | string, optional | **v1.7**: the logging service's per-HTTP-request id (Gateway: UUID from `RequestIDMiddleware`; apifrontend: client `X-Request-ID` or UUID; DataStorage, Kubernaut Agent, FleetMetadataCache: chi `RequestID`), preserved as a second standard field so signal-level correlation is not lost. Gateway pre-creation lines carry it without `correlation_id`. `security_event` records carry their request id here too (Q2). The `req-YYYY-MM-DD-xxxxxx` format from the superseded LOG_CORRELATION_ID_STANDARD v1.1 is not minted by any code |

Extra top-level fields are **permitted** (LOGGING_STANDARD.md mandates operational top-level fields such as `namespace`, `component`, `operation`, `path`, `method`, `status_code`, `duration`); SQL recipes pin only the mandatory columns above. Because pinned `read_json` columns silently map missing keys to NULL (per the CodeRabbit DuckDB 1.1.3 probe, PR #2819 review thread), every recipe MUST first run a conformance query counting rows where any always-mandatory field (`timestamp`, `level`, `service`, `message`, `schema_version`) IS NULL — a nonzero count fails the recipe. `correlation_id` NULL counts are reported but do not fail (startup/shutdown and background lines legitimately lack it, see the `correlation_id` row); RR-scoped coverage is proven by the join, which filters on `service` + non-null `correlation_id` (Validation §2); `request_id` is exempt. Recipes run the pre-query over the service containers only. Promotion of a new field to mandatory = schema change = `schema_version` bump + DD update. `attrs` nesting was considered and rejected (see Decision).

**Key rules (v1.7)**: the mandatory keys are reserved, a call site must not pass `timestamp`, `level`, `service`, `message` or `schema_version` as its own key (the encoder writes them on every line), nor `logger` on a named logger or `caller` while caller annotation is on, nor `error` on an `Error(err, …)` call with a non-nil `err` (zapr adds `error` only then, via `zap.NamedError`, which is a no-op for a nil error; `Error(nil, …, "error", x)` and `error` on an `Info` call are fine, e.g. `internal/controller/apifrontend/ttl.go:95`), nor a key controller-runtime's reconcile logger already carries (`controller`, `controllerGroup`, `controllerKind`, the reconciled kind itself, e.g. `RemediationRequest`, `namespace`, `name`, `reconcileID`), nor `correlation_id` on a logger that already has it. A line with a duplicate key makes DuckDB reject the whole file. `correlationID` and other spellings are renamed to `correlation_id`.

**DataStorage per-correlation line (v1.7)**: the batch write path BufferedStore uses (`pkg/datastorage/server/audit_events_batch_handler.go:286`) logs one Info line per distinct `correlation_id` in the stored batch, deduplicated, so DataStorage appears in a per-RR query. The line also carries the distinct `event_categories` of those events (contributor decision, see the `correlation_id` row) and the `event_ids` stored for that correlation (the handler already has each stored event's id and correlation in `createdEvents`, `audit_events_batch_handler.go:281-284`), so a test can find the line by event id without relying on `correlation_id`. The DLQ fallback and DLQ retry lines (`audit_events_handler.go:292`, `:315`, `audit_events_batch_handler.go:316-319`, `dlq_retry_worker.go:370`, `:437`) also log the event's `event_id` for the same reason. The single-event path already logs `correlation_id` (`audit_events_handler.go:268`).

**Where the encoder change lands — four distinct mechanisms, not one:**
1. **Shared config**: `pkg/log/logger.go` (`TimeKey = "ts"` at 294; `baseZapConfig`) — stateless services **and** the security-event envelope.
2. **apifrontend duplicates**: `cmd/apifrontend/main.go:1230` (`newZapLogger`, keys at `:1232-1233`), plus two ad-hoc `zap.NewProduction()` bootstrap loggers (`cmd/apifrontend/main.go:398,405`); `ctrl.SetLogger` at `:61` routes controller-runtime lines into `newZapLogger`. `pkg/apifrontend/logging/logging.go:22-26` (`NewLogger`) has no production caller and is removed (v1.7).
3. **Seven controller-runtime services** via `ctrl.SetLogger(zap.New(...))`, bypassing the shared config: aianalysis (`main.go:459`), remediationorchestrator (`:287`), notification (`:167`), workflowexecution (`:231`), effectivenessmonitor (`:97`), authwebhook (`:464`), signalprocessing (`:629`). Also FleetMetadataCache, which is a **separate mechanism**: `zap.NewProduction()` (`cmd/fleetmetadatacache/main.go:733`) with epoch-float `ts`, and (v1.7) the same bare `zaplog.NewProduction()` in the RemediationOrchestrator, Notification and EffectivenessMonitor audit stores (`cmd/remediationorchestrator/main.go:422`, `cmd/notification/main.go:547`, `cmd/effectivenessmonitor/main.go:361`).
4. **Console format exemption** (Kubernaut Agent only, via `LoggingConfig.Format`, `cmd/kubernautagent/main.go:465`): console output is human-facing dev output and is **exempt** from the schema; collection recipes must require `format: json`.

All four mechanisms are key-name configuration changes (`zapcore.EncoderConfig` exposes the key names), plus one construction-time constant `service` field per binary via zap's built-in per-logger `Fields` option — still no custom encoder, since `attrs` was dropped. The one custom piece is the shared time-encoder function (`zapcore.TimeEncoder`, v1.7).

**Logger construction sites (v1.7)**: the four mechanisms were listed as exhaustive in v1.2–v1.6. Against `main` @ `4a591857b` there are 31 production construction sites plus one dead constructor. The owner's correlation list on #2820 (7 controller-runtime mains, Gateway `main.go:85,136`, apifrontend `:61`, Kubernaut Agent `:482`) and #2835's key-alignment list (7 mains, 3 audit stores, FMC `:733`) are both subsets. The #2820 test plan (§6.3) carries the same sites one per row, with the stream each writes and the owner's/#2835's site marks.

| Sites | Mechanism | Keys flip in #2820 PR | `correlation_id` in PR |
|---|---|---|---|
| 7 original `ctrl.SetLogger(zap.New(...))` mains: aianalysis `:459`, remediationorchestrator `:287`, notification `:167`, workflowexecution `:231`, effectivenessmonitor `:97`, authwebhook `:464`, signalprocessing `:629` | 3 (controller-runtime zap) | 2a implemented | 3a (AA, RO, SP, AW), 3b (NT, WE, EM) |
| Gateway `cmd/gateway/main.go:82`, `:133` + `ctrl.SetLogger` `:85`, `:136` | 1 (pkg/log) | 1 | 3c (`:133`/`:136` bootstrap: NULL) |
| DataStorage `cmd/datastorage/main.go:107`, `:147` | 1 | 1 | 3c (`:147` bootstrap: NULL) |
| Kubernaut Agent `cmd/kubernautagent/main.go:287`, `:463` + `ctrl.SetLogger` `:482`; MCP SDK slog adapter `internal/kubernautagent/mcp/server.go:49` (wired via `cmd/kubernautagent/routes.go:531`) | 1 (+4 for `format: console`) | 1 | 3c (`:287` bootstrap and SDK lines: NULL) |
| Notification service lines `cmd/notification/main.go:164`, `:215` | 1 | 1 | 3b (`:215` bootstrap: NULL) |
| Audit stores (RO, NT, EM buildAuditStore) | 3 → pkg/log | 2b implemented | per-event, unchanged |
| FleetMetadataCache newHostLogger | 3 → pkg/log | 2b implemented | NULL (no RR) |
| apifrontend setupConfigAndLogger | 2 → pkg/log | 2b implemented | 3b (bootstrap NULL) |
| apifrontend logging.NewLogger | 2 | removed in 2b | — |
| `NewSecurityEventLogger`: `pkg/gateway/server_constructors.go:131`, `pkg/datastorage/server/server_routes.go:158`, `cmd/kubernautagent/routes.go:115`, `cmd/fleetmetadatacache/main.go:517` | 1 (security envelope) | 1 | never (`request_id`, Q2) |

The flip is per stream, not per service: between PR 1 and PR 2a, Notification writes new keys on its service lines (`:164`) and old keys on its controller lines (`:167`); between PR 1 and PR 2b, FleetMetadataCache's `security_event` lines are new and its host lines old. Backwards compatibility is waived (Constraints).

**Standards updated in the same change (version bumps):**
- **[Log Correlation ID Standard](../LOG_CORRELATION_ID_STANDARD.md)** already required `timestamp` and `service`. The schema replaces `msg` with `message`. For RR-scoped lines, `correlation_id` is `RemediationRequest.Name`, in line with DD-AUDIT-CORRELATION-002. The per-HTTP-request identifier belongs in `request_id`. The [CRD propagation rules](../LOG_CORRELATION_ID_STANDARD.md#crd-based-propagation) use the same label spelling as the [reconstruction builder](../../../pkg/datastorage/reconstruction/builder.go), `kubernaut.ai/correlation-id`.
- **LOGGING_STANDARD.md** — update its example `LoggingConfig` (stale: shows no `Format` field; the real struct has it at `internal/config/logging.go:19`), the `msg`/`ts` spellings, and align its operational top-level field list with this schema. Its approved status and top-level-field approach are compatible — no conflict once `attrs` is dropped.
- **Which #2820 PR (v1.7)**: the key amendments (`msg`→`message`, LOG_CORRELATION_ID_STANDARD's jq examples, LOGGING_STANDARD's `LoggingConfig` example and field table incl. `schema_version`/`request_id`) land with the encoder change in PR 1. The value-semantics amendment (RR name, `request_id`, no minted `req-` ids, LOGGING_STANDARD's `req-` example and `pkg/correlation` reference) and the `kubernaut.ai` label fix land with the first correlation change in PR 3a. Each with a version bump. v1.8: the PR 1 amendments landed (LOG_CORRELATION_ID_STANDARD v1.1, LOGGING_STANDARD v2.1); until PR 3a both still describe the old `correlation_id` values.

**Blast radius (concomitant test/doc updates so the implementing issue doesn't discover them mid-TDD):**
- Tests asserting `msg` keys: `pkg/log/logger_security_event_test.go:46,56`; `cmd/fleetmetadatacache/auth_security_logger_wiring_test.go:107`; `cmd/kubernautagent/auth_security_logger_wiring_test.go:82`; `pkg/shared/auth/middleware_security_event_delivery_test.go:93`; `pkg/datastorage/server/auth_security_event_wiring_test.go:103`; `cmd/kubernautagent/routes_mcphandler_characterization_test.go:89`; `test/e2e/apifrontend/session_controller_wiring_test.go:87`.
- Already compatible: `test/e2e/gateway/16_structured_logging_test.go:182-197` accepts both spellings.
- v1.7: what each of the seven does on the rename (only one breaks, the others keep passing) is in Implementation Findings and the #2820 test plan §15.1. The Q2 rename additionally changes IT-AUTH-2664-055 (`pkg/gateway/auth_security_event_wiring_test.go:297/:304`), `pkg/shared/auth/middleware_security_event_test.go:415/:421/:449` and UT-AUTH-2694-005 (`pkg/shared/auth/middleware_security_event_delivery_test.go:246`), in the same PR.
- Docs with stale `ts`/`msg` examples: sweep covers data-storage README + observability-logging, dynamic-toolset overview/README, GRACEFUL_SHUTDOWN_DESIGN.md, LOG_CORRELATION_ID_STANDARD.md, LOGGING_STANDARD.md. Historical incident records (STORM_BUFFERING_TEST_ISSUE_ANALYSIS.md etc.) must be left as-is. No log-parsing scripts under `scripts/` break (only jq over metric baselines).
- Backwards compatibility of old field names is explicitly not a goal (owner decision).

**Collection**: deployment-level concern backed by BR-LOG-006/BR-LOG-009. Minimal V1 (v1.7): must-gather writes per-service `<service>.jsonl` files (kubectl timestamp prefix stripped, service container only, lines routed by their `service` field, non-JSON lines split into `<service>.nonjson.log` with a count), and the sanitizer covers `*.jsonl` (JSON-key secrets left to #2839's password rule, to be fixed there, owner ruling, v1.8) and fails closed for both new outputs (`*.jsonl` and `*.nonjson.log`, which `sanitize-all.sh:169` already matches as `*.log`), and the bundle contains no unsanitized copy of either (no `*.jsonl.pre-sanitize`, no `*.nonjson.log.pre-sanitize`). DuckDB conformance and RR-join queries live under `scripts/`. must-gather is a point-in-time forensic snapshot (`--since`/`--tail`, never deletes) and is outside Validation §4 (owner decision Q4); it must still keep `security_event` lines in its collected set (contributor decision, checked by the #2820 test plan). Every recipe must require `format: json`. A retention-based recipe (Fluent Bit or similar, none ships in #2820) must also retain `security_event` lines at the AU-11 floor in the collected set or a proven alternate destination (Validation §4).

No new Go dependencies (DuckDB is analyst-side), no new service, no new CRD, no data storage schema change (DD-SCHEMA-001 untouched). Per ADR-061's DD-vs-ADR rule this stays a DD: it explicitly amends the two existing standards (with version bumps) rather than creating a new cross-service contract document; no API, CRD, or topology change is involved.

---

## Consequences

### Positive Consequences

1. Cross-service incident forensics in SQL, joinable with audit-table exports via `correlation_id`.
2. One flat, versioned, drift-detectable schema across all 14 services — conformance with the existing Authoritative standard's `timestamp`/`service` fields rather than a third logging dialect.
3. Zero added runtime infrastructure, load, or latency.
4. Forward-compatible: any future collector (Loki, OpenSearch) consumes the same schema.

### Negative Consequences

1. Forensic only — no live tail or alerting from SQL.
    - **Mitigation**: existing metrics/alerting (DD-005, Prometheus on 9090) remains the live signal path.
2. Queryability depends on files being collected; stdout-only clusters have nothing on disk.
    - **Mitigation**: ship and document the collection recipe as part of validation; treat missing collection as a deploy gap surfaced by ops docs.
3. Renaming `ts`/`msg` breaks existing consumers (tests, docs, muscle memory).
    - **Mitigation**: owner explicitly waived backwards compatibility; the blast-radius list enumerates every known breakage so the implementing issue fixes them deliberately, in-one-change.
4. `security_event` retention handling adds a caveat to every retention-based collection recipe (v1.7: must-gather is outside Validation §4, owner decision Q4; the #2820 test plan still checks that it keeps `security_event` lines in its collected set, a contributor decision).
    - **Mitigation**: the carve-out is mandatory in retention-based recipe validation (see Validation Strategy).

### Risks

| Risk | Likelihood | Impact | Mitigation |
|------|-----------|--------|------------|
| Log lines leak secrets into queryable long-lived files | Medium | High | Existing log-content sanitization/redaction (DD-005 FR-4, `pkg/shared/sanitization.SanitizeForLog`) governs log content today; collection recipes must respect the same redaction |
| Scope creep toward making app logs a second compliance store | Medium | High (compliance surface) | Scope boundary: audit reconstruction remains ADR-034 only; only the explicit `security_event` AU-2 carve-out remains, with AU-11 retention floor |
| Retention recipe deletes `security_event` lines at day-level | Medium | High (AU-2 evidence loss) | Carve-out is a required, tested property of every retention-based collection recipe (validation §4; must-gather is outside §4, owner decision Q4); retention-based recipes without retention separation are rejected |
| Schema drift across the 14 services breaks pinned `read_json` columns | Medium | Medium | `schema_version` field; per-logger UTs on the five always-mandatory fields + per-service `correlation_id` UTs; duplicate-key check; review gate on logging helpers |
| Four-mechanism encoder migration misses a site | Low | Medium | v1.7: the mechanism list was not exhaustive (3 audit-store sites missing); the site table in Implementation Details lists all 31 production sites on `4a591857b`; Wiring Manifest below + CHECKPOINT W; per-main wiring ITs assert `"msg":`/`"ts":` are absent (#2835) |

---

## Compliance

| Requirement | Status | Notes |
|-------------|--------|-------|
| BR-LOG-001 | 📋 Planned by this DD (#2820) | JSON output will be normalized across all four construction mechanisms (incl. FMC epoch-float fix). v1.8: mechanism 1 (pkg/log) done in #2820 PR 1 |
| BR-LOG-004 | 📋 Planned by this DD (#2820) | Consistent, versioned mandatory field schema across all services; extras permitted and unpinned. v1.8: pkg/log loggers and the `security_event` envelope done in #2820 PR 1 |
| BR-LOG-006 / BR-LOG-009 | 📋 Planned by this DD (#2820) | File destination + centralized collection targeted for the JSONL path |
| BR-LOG-007 | 📋 Retention-based recipes only (v1.7, owner decision Q4) | No retention recipe ships in #2820; must-gather is a forensic snapshot outside Validation §4. A retention-based recipe must keep general logs short (day-level) and retain security_event lines at the AU-11 floor in the collected set or a proven alternate retained destination |
| BR-OPS-008 (01_MAIN_APPLICATIONS.md:294) | 📋 Planned by this DD (#2820) | Correlation-ID logging made SQL-leverageable and uniformly stamped |
| AU-2 | 📋 Planned by this DD (#2820) | security_event log lines preserved as AU-2 evidence: kept in the must-gather collected set (#2820, contributor decision), and retained at the audit floor by any retention-based recipe (Validation §4) |
| AU-9 / AU-11 | ✅ (non-applicability scoped) | General app logs carry no audit integrity/retention obligations; only the declared carve-out does |

---

## Validation Strategy

1. **Schema conformance UTs**: Ginkgo UTs asserting emitted JSON lines carry the five always-mandatory fields with correct types for every logger moved (#2820 PR 1/2), `correlation_id` per service on RR-scoped lines (PR 3), and no duplicate keys (console-format output exempt, KA only). Test Scenario IDs per the project convention `UT-LOG-{issue}-NNN`, assigned in the [#2820 test plan](../../testing/2820/TEST_PLAN.md).
2. **Ops validation script**: a documented recipe collecting logs from a kind cluster into per-service `.jsonl` files and executing a reference DuckDB query filtering by one `correlation_id` (RR name); success = lines from every participating service in the journey (Gateway, SP, RO, AIAnalysis, WE, NT, EM, KA, DS) return in a coherent timeline, matching a manual grep-based reconstruction. The recipe must first pass the mandatory-field conformance pre-query (Implementation Details): a nonzero count of rows with a NULL always-mandatory field fails it. **v1.7 placement (owner decision Q3)**: no IT suite runs all nine services, so propagation is proven by per-hop ITs in each service's IT suite (PR 3), and the cross-service join by a fullpipeline E2E that filters on `service` + non-null `correlation_id` = RR name. How the #2820 test plan implements it: the E2E collects logs inside its own spec, counts DataStorage only from write-path lines with a non-`apifrontend` event category, selects the expected RR-scoped lines without using the RR name or `correlation_id` and asserts `correlation_id` on each, plus a grep for the bare RR name as an extra check (PR 4). The DuckDB pre-query and join are run once on that E2E's collected `.jsonl` and the output is attached to the PR; there is no CI gate on DuckDB.
3. **Audit-boundary check**: the SOC2 CC7.2 reconstruction test (BR-AUDIT-005) must keep passing using audit traces only. v1.7: during #2820 PR 3 the log-channel gate is scoped to RO/SP/AA (the other services still write NULL correlation during the waves); the full log-channel CC7.2 reconstruction is a new test in the PR 4 fullpipeline join, separate from the audit-channel one.
4. **security_event retention test** (v1.7: retention-based recipes; must-gather is a forensic snapshot outside this check, owner decision Q4; the #2820 test plan still checks that it keeps `security_event` lines in its collected set, a contributor decision): each retention-based collection recipe must prove `security_event` lines are retained at the AU-11 floor — either in the collected set or in a **demonstrated alternate retained destination** (these records exist log-only: gateway wires them past the sampler and level gate via `pkg/log/logger.go:309-364`, `pkg/gateway/server_constructors.go:131`, and the audit table may lack deny/outage events). A recipe that excludes `security_event` lines without proving an alternate retained destination fails validation.

**Wiring Manifest** (per AGENTS.md — CHECKPOINT W applies at GREEN):

| Component | Production Entry Point | Wiring Code Location | IT Test ID |
|-----------|----------------------|---------------------|-----------|
| Shared zap encoder config (renamed keys + explicit `service` field) | stateless service mains | `pkg/log/logger.go` (`baseZapConfig`) | IT-GW-2820-001, IT-DS-2820-001, IT-NOT-2820-001, IT-KA-2820-001 |
| apifrontend encoder conformance | `cmd/apifrontend/main.go` | `setupConfigAndLogger` installs the controller logger and handles bootstrap errors. `NewLoggerWithAtomicLevel` uses the startup level and reports build failures directly to stderr before returning a no-op logger. | IT-AF-2820-001, UT-LOG-2820-022 |
| Controller-runtime encoder conformance | 7 `cmd/` mains (`ctrl.SetLogger` sites listed above) | shared zap option referenced at each site | IT-AA-2820-001, IT-RO-2820-001, IT-NOT-2820-002, IT-WE-2820-001, IT-EM-2820-001, IT-AW-2820-001, IT-SP-2820-001 |
| Audit-store loggers (v1.7) | RO/NT/EM `buildAuditStore` | `NewProductionZap` with the binary service name and fixed Info level | IT-RO-2820-003, IT-NOT-2820-003, IT-EM-2820-003 |
| FleetMetadataCache normalization | `cmd/fleetmetadatacache/main.go` | `newHostLogger` via pkg/log.NewLogger | IT-FMC-2820-001 |
| Security-event envelope (inherits renamed keys; `request_id`, v1.7) | auth security-event logger wiring | `pkg/log/logger.go` (`buildSecurityEventLogger`); `pkg/shared/auth/middleware.go` (`SecurityEventRecord`) | routing onto the dedicated logger: IT-DS-2694-001, IT-KA-2694-001, IT-FMC-2694-001 (updated, see blast radius); envelope keys: UT-LOG-2820-005; `request_id`: IT-AUTH-2664-055 (logr capture sink, not envelope proof) |
| RR correlation (v1.7) | reconciler / handler entry per service | correlation helper in `pkg/log`, per service | per-hop ITs IT-{RO,SP,AA,AW,WE,NOT,EM,AF,GW,KA,DS}-2820-010 |
| DataStorage per-correlation batch line (v1.7) | audit batch write endpoint | `pkg/datastorage/server/audit_events_batch_handler.go` (`persistAuditEventsBatch`) | IT-DS-2820-010 |

---

## References

- [DD-005: Observability Standards](DD-005-OBSERVABILITY-STANDARDS.md)
- [DD-AUDIT-003: Service Audit Trace Requirements](DD-AUDIT-003-service-audit-trace-requirements.md)
- [ADR-034: Unified Audit Table Design](ADR-034-unified-audit-table-design.md)
- [ADR-038: Asynchronous Buffered Audit Ingestion](ADR-038-async-buffered-audit-ingestion.md)
- [LOG_CORRELATION_ID_STANDARD](../LOG_CORRELATION_ID_STANDARD.md)
- [LOGGING_STANDARD](../LOGGING_STANDARD.md)
- [09_SHARED_UTILITIES_COMMON.md — Logging Framework BRs](../../requirements/09_SHARED_UTILITIES_COMMON.md)
- DuckDB JSON extension: https://duckdb.org/docs/extensions/json

---

**Document Version**: 1.10a
**Last Updated**: 2026-12-20
