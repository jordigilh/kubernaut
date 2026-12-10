# DD-METRICS-002: JSONL Log SQL Searchability (DuckDB In-Place Query)

**Status**: ✅ Approved (2026-12-10, project owner)
**Decision Date**: 2026-12-10
**Version**: 1.6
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

---

## Context & Problem

### Current State

- All Kubernaut services emit structured JSON logs via zap. Note the mechanism: 13 services get JSON from hardcoded `zap.NewProductionConfig()`-style construction; only the Kubernaut Agent consumes `LoggingConfig.Format` (`internal/config/logging.go:19`, `IsConsoleFormat`) to switch between JSON and console output (`cmd/kubernautagent/main.go:465`).
- Services stamp `correlation_id` on log lines per the LOG_CORRELATION_ID_STANDARD using per-service short-form prefixes (e.g. `rem-...` for RemediationOrchestrator, `hg-...` for the Kubernaut Agent). The standard exists, but emission is call-site-dependent — not every line carries it today (see Current Output Divergence).
- Compliance-critical events (P0 services per DD-AUDIT-003's current Summary Table) are persisted as audit events to the unified audit table in PostgreSQL (ADR-034) via async buffered ingestion (ADR-038), already SQL-queryable by `correlation_id` for remediation request reconstruction (BR-AUDIT-005 v2.0).
- Application logs, by contrast, go to stdout/log sinks and are only searchable via grep or a log UI.

### Current Output Divergence

Today's zap output does not yet match the schema this DD mandates:

- Current field names: `ts` (via `TimeKey = "ts"` in `pkg/log/logger.go:294`; `logger` via zap `NameKey`; `caller`), `msg` (zap default `MessageKey`), `level`.
- **FleetMetadataCache is a special case**: it uses `zap.NewProduction()` (`cmd/fleetmetadatacache/main.go:733`), whose `ts` is an epoch float, not RFC 3339 — a documented divergence (`pkg/log/logger.go:271-278`).
- `correlation_id` is present only where a call site explicitly adds it. Two additional live defects (found post-approval, amended here): the **key spelling differs per service** (`correlation_id` in KA vs `correlationID` in RO, `remediation_approval_request.go:174`), and the **value regime is split** — Gateway logs its minted `req-…` ID per LOG_CORRELATION_ID_STANDARD while downstream audit correlation uses `RemediationRequest.Name` per DD-AUDIT-CORRELATION-002; neither ID alone queries the whole journey.
- There is no `schema_version` field today. `service`/`logger` is present only where a service name is set via `Options.ServiceName` (`WithName`, `pkg/log/logger.go:146-147`).

Consequently, schema conformance **is a code change** — see Implementation Details for the four distinct logger-construction mechanisms.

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
2. **Synergy with the audit table** — `correlation_id` on every line enables JOINs between JSONL logs and the unified audit table.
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
- **Carve-out**: log-borne `security_event` records (emitted at `pkg/shared/auth/middleware.go:536`) ARE the real-time AU-2 evidence for authentication/authorization decisions, including deny and outage paths where the audit table write may not occur (per the service `AUDIT_EVENT_CATALOG.md` files for data-storage, gateway, kubernaut-agent). These lines inherit the renamed keys via the shared encoder config (`buildSecurityEventLogger` derives from `baseZapConfig`, `pkg/log/logger.go:359`). **Any collection/retention policy from this DD must exempt `security_event` lines from day-level deletion**, applying instead the audit retention floor (AU-11, category-based, 7-year default for compliance category) — retained either in the collected set itself or proven retained in an alternate destination (Validation §4).

### Architecture

```
 Services (14)                        Collection (deploy-time)         Analyst (on-demand)
┌──────────────┐   stdout JSON   ┌──────────────────────┐   .jsonl  ┌─────────────────────┐
│ RO, SP, WFE, │ ──────────────► │ node log collection  │ ────────► │ duckdb              │
│ NT, EM, KA,  │                 │ (Fluent Bit or       │  per-svc  │  read_json with      │
│ Gateway, ... │                 │  kubectl logs export)│  dir      │  pinned columns      │
└──────────────┘                 └──────────────────────┘           └─────────┬───────────┘
      │                                           │                          │ JOIN on
      │ correlation_id on every line              │ security_event lines     │ correlation_id
      │ (target — see divergence note)            │ retain per AU-11 floor   │
      ▼                                           ▼                          ▼
 unified audit table (PostgreSQL, ADR-034) ── optional export ────────► cross-channel forensics
      (compliance channel — audit table only; security_event log lines are AU-2 carve-out)
```

### Implementation Details

**Mandatory flat JSONL line schema (all services, BR-LOG-004):**

| Field | Type | Notes |
|---|---|---|
| `timestamp` | string, RFC 3339 UTC | **conformance**: LOG_CORRELATION_ID_STANDARD §Standard Log Format (line 465) already mandates `timestamp`; today's `ts` key violates it. FMC's epoch-float `ts` is normalized here too |
| `level` | string | `debug`/`info`/`warn`/`error` lowercase |
| `service` | string | explicit constant stamped at logger construction per binary (a shared option wired into all four mechanisms below) — **NOT derived from zap `NameKey`**: controller-runtime loggers chain `WithName` (e.g. `controllers.AIAnalysis`, `cmd/aianalysis/main.go:296`), which would leak dotted logger names into the field; `NameKey` stays `logger`. *Correction of the v1.4 "service via NameKey" mechanism, found infeasible against code evidence.* |
| `correlation_id` | string | **canonical value: `RemediationRequest.Name`** (owner decision, 2026-12-10) — aligns the log channel with the audit channel's reconstruction key per DD-AUDIT-CORRELATION-002; Gateway stamps it once it creates the RemediationRequest; target: on every line, today call-site-dependent — closing that gap is in scope; nullable only for startup/shutdown lines |
| `message` | string | renames zap's `msg`; **amends** LOG_CORRELATION_ID_STANDARD §Standard Log Format (line 461-474) |
| `schema_version` | string | `"1"`; backed by BR-LOG-004 as the mechanism declaring/detecting a consistent schema |
| `request_id` | string, optional | the Gateway-minted ID from LOG_CORRELATION_ID_STANDARD (`req-YYYY-MM-DD-xxxxxx`), preserved as a second standard field so signal-level correlation is not lost; present where a gateway-minted ID exists (Gateway pre-creation lines carry it without `correlation_id`) |

Extra top-level fields are **permitted** (LOGGING_STANDARD.md mandates operational top-level fields such as `namespace`, `component`, `operation`, `path`, `method`, `status_code`, `duration`); SQL recipes pin only the mandatory columns above. Because pinned `read_json` columns silently map missing keys to NULL (per the CodeRabbit DuckDB 1.1.3 probe, PR #2819 review thread), every recipe MUST first run a conformance query counting rows where any always-mandatory field (`timestamp`, `level`, `service`, `message`, `schema_version`) IS NULL — a nonzero count fails the recipe. `correlation_id` NULL counts are reported but do not fail (startup/shutdown lines legitimately lack it); `request_id` is exempt. Promotion of a new field to mandatory = schema change = `schema_version` bump + DD update. `attrs` nesting was considered and rejected (see Decision).

**Where the encoder change lands — four distinct mechanisms, not one:**
1. **Shared config**: `pkg/log/logger.go` (`TimeKey = "ts"` at 294; `baseZapConfig`) — stateless services **and** the security-event envelope.
2. **apifrontend duplicates**: `pkg/apifrontend/logging/logging.go:25-26` and `cmd/apifrontend/main.go:1232-1233` (`newZapLogger`), plus two ad-hoc `zap.NewProduction()` bootstrap loggers (`cmd/apifrontend/main.go:398,405`).
3. **Seven controller-runtime services** via `ctrl.SetLogger(zap.New(...))`, bypassing the shared config: aianalysis (`main.go:459`), remediationorchestrator (`:287`), notification (`:167`), workflowexecution (`:231`), effectivenessmonitor (`:97`), authwebhook (`:464`), signalprocessing (`:629`). Also FleetMetadataCache, which is a **separate mechanism**: `zap.NewProduction()` (`cmd/fleetmetadatacache/main.go:733`) with epoch-float `ts`.
4. **Console format exemption** (Kubernaut Agent only, via `LoggingConfig.Format`, `cmd/kubernautagent/main.go:465`): console output is human-facing dev output and is **exempt** from the schema; collection recipes must require `format: json`.

All four mechanisms are key-name configuration changes (`zapcore.EncoderConfig` exposes the key names), plus one construction-time constant `service` field per binary via zap's built-in per-logger `Fields` option — still no custom encoder, since `attrs` was dropped.

**Standards updated in the same change (version bumps):**
- **LOG_CORRELATION_ID_STANDARD.md** — `ts`→`timestamp` is *conformance* (it already mandates `timestamp` at line 465 and `service` at 467); `msg`→`message` is a genuine amendment to §Standard Log Format (lines 461-474). **This DD additionally amends its value semantics**: the canonical `correlation_id` value is `RemediationRequest.Name` (aligning with DD-AUDIT-CORRELATION-002 and enabling per-RR cross-service queries); the standard's gateway-minted `req-` ID moves to the optional `request_id` field. Also fix its label-spelling divergence: code uses `kubernaut.ai/correlation-id` (`pkg/datastorage/reconstruction/builder.go:42`), the standard writes `kubernaut.io/correlation-id` (line 250).
- **LOGGING_STANDARD.md** — update its example `LoggingConfig` (stale: shows no `Format` field; the real struct has it at `internal/config/logging.go:19`), the `msg`/`ts` spellings, and align its operational top-level field list with this schema. Its approved status and top-level-field approach are compatible — no conflict once `attrs` is dropped.

**Blast radius (concomitant test/doc updates so the implementing issue doesn't discover them mid-TDD):**
- Tests asserting `msg` keys: `pkg/log/logger_security_event_test.go:46,56`; `cmd/fleetmetadatacache/auth_security_logger_wiring_test.go:107`; `cmd/kubernautagent/auth_security_logger_wiring_test.go:82`; `pkg/shared/auth/middleware_security_event_delivery_test.go:93`; `pkg/datastorage/server/auth_security_event_wiring_test.go:103`; `cmd/kubernautagent/routes_mcphandler_characterization_test.go:89`; `test/e2e/apifrontend/session_controller_wiring_test.go:87`.
- Already compatible: `test/e2e/gateway/16_structured_logging_test.go:182-197` accepts both spellings.
- Docs with stale `ts`/`msg` examples: sweep covers data-storage README + observability-logging, dynamic-toolset overview/README, GRACEFUL_SHUTDOWN_DESIGN.md, LOG_CORRELATION_ID_STANDARD.md, LOGGING_STANDARD.md. Historical incident records (STORM_BUFFERING_TEST_ISSUE_ANALYSIS.md etc.) must be left as-is. No log-parsing scripts under `scripts/` break (only jq over metric baselines).
- Backwards compatibility of old field names is explicitly not a goal (owner decision).

**Collection**: deployment-level concern backed by BR-LOG-006/BR-LOG-009. Minimal V1: document the file/per-node JSONL collection recipe (Fluent Bit JSON output, or a `kubectl logs` export script in `scripts/`). Recipes must (a) require `format: json` and (b) retain `security_event` lines at the AU-11 floor in the collected set or a proven alternate destination (Validation §4).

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
4. `security_event` retention handling adds a caveat to every collection recipe.
    - **Mitigation**: the carve-out is mandatory in recipe validation (see Validation Strategy).

### Risks

| Risk | Likelihood | Impact | Mitigation |
|------|-----------|--------|------------|
| Log lines leak secrets into queryable long-lived files | Medium | High | Existing log-content sanitization/redaction (DD-005 FR-4, `pkg/shared/sanitization.SanitizeForLog`) governs log content today; collection recipes must respect the same redaction |
| Scope creep toward making app logs a second compliance store | Medium | High (compliance surface) | Scope boundary: audit reconstruction remains ADR-034 only; only the explicit `security_event` AU-2 carve-out remains, with AU-11 retention floor |
| Retention recipe deletes `security_event` lines at day-level | Medium | High (AU-2 evidence loss) | Carve-out is a required, tested property of every collection recipe (validation §4); recipes without retention separation are rejected |
| Schema drift across the 14 services breaks pinned `read_json` columns | Medium | Medium | `schema_version` field; per-service UTs on the mandatory six fields; review gate on logging helpers |
| Four-mechanism encoder migration misses a site | Low | Medium | Mechanism list above is exhaustive (review-3-verified); Wiring Manifest below + CHECKPOINT W |

---

## Compliance

| Requirement | Status | Notes |
|-------------|--------|-------|
| BR-LOG-001 | 📋 Planned by this DD (#2820) | JSON output will be normalized across all four construction mechanisms (incl. FMC epoch-float fix) |
| BR-LOG-004 | 📋 Planned by this DD (#2820) | Consistent, versioned mandatory field schema across all services; extras permitted and unpinned |
| BR-LOG-006 / BR-LOG-009 | 📋 Planned by this DD (#2820) | File destination + centralized collection targeted for the JSONL path |
| BR-LOG-007 | 📋 Planned by this DD (#2820) | Retention policy for collected `.jsonl` (short, day-level for general logs) with security_event lines retained at the AU-11 floor in the collected set or a proven alternate retained destination |
| BR-OPS-008 (01_MAIN_APPLICATIONS.md:294) | 📋 Planned by this DD (#2820) | Correlation-ID logging made SQL-leverageable and uniformly stamped |
| AU-2 | 📋 Planned by this DD (#2820) | security_event log lines preserved as AU-2 evidence with audit-floor retention (enforced by Validation §4) |
| AU-9 / AU-11 | ✅ (non-applicability scoped) | General app logs carry no audit integrity/retention obligations; only the declared carve-out does |

---

## Validation Strategy

1. **Schema conformance UTs**: per-service Ginkgo UTs asserting emitted JSON lines carry the six mandatory fields with correct types (console-format output exempt, KA only). Test Scenario IDs per the project convention `UT-LOG-{issue}-NNN`, assigned in the test plan.
2. **Ops validation script**: a documented recipe collecting logs from a kind cluster into per-service `.jsonl` files and executing a reference DuckDB query filtering by one `correlation_id` (RR name); success = lines from every participating service in the journey (Gateway, SP, RO, AIAnalysis, WFE, NT, EM, KA, DS) return in a coherent timeline, matching a manual grep-based reconstruction. The recipe must first pass the mandatory-field conformance pre-query (Implementation Details): a nonzero count of rows with a NULL always-mandatory field fails it.
3. **Audit-boundary check**: the SOC2 CC7.2 reconstruction test (BR-AUDIT-005) must keep passing using audit traces only.
4. **security_event retention test**: each collection recipe must prove `security_event` lines are retained at the AU-11 floor — either in the collected set or in a **demonstrated alternate retained destination** (these records exist log-only: gateway wires them past the sampler and level gate via `pkg/log/logger.go:309-364`, `pkg/gateway/server_constructors.go:131`, and the audit table may lack deny/outage events). A recipe that excludes `security_event` lines without proving an alternate retained destination fails validation.

**Wiring Manifest** (per AGENTS.md — CHECKPOINT W applies at GREEN):

| Component | Production Entry Point | Wiring Code Location | IT Test ID |
|-----------|----------------------|---------------------|-----------|
| Shared zap encoder config (renamed keys + explicit `service` field) | stateless service mains | `pkg/log/logger.go` (`baseZapConfig`) | per test plan |
| apifrontend encoder conformance | `cmd/apifrontend/main.go` | `pkg/apifrontend/logging/logging.go` + bootstrap loggers at main.go:398,405 | per test plan |
| Controller-runtime encoder conformance | 7 `cmd/` mains (`ctrl.SetLogger` sites listed above) | shared zap option referenced at each site | per test plan |
| FleetMetadataCache normalization | `cmd/fleetmetadatacache/main.go` | replace `zap.NewProduction()` (main.go:733) | per test plan |
| Security-event envelope (inherits renamed keys) | auth security-event logger wiring | `pkg/log/logger.go` (`buildSecurityEventLogger`) | existing wiring tests updated (see blast radius) |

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

**Document Version**: 1.6
**Last Updated**: 2026-12-10
