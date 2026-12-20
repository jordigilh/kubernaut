# Test Plan: JSONL Log SQL Searchability — Schema Normalization, RR Correlation, Collection (#2820)

> **Template Version**: 2.0 — Hybrid IEEE 829-2008 + Kubernaut
> ([TEST_PLAN_TEMPLATE.md](../TEST_PLAN_TEMPLATE.md))

**Test Plan Identifier**: TP-2820-v1.0
**Feature**: Every Kubernaut service writes one flat JSONL schema (`timestamp`, `level`, `service`, `message`, `schema_version`, plus `correlation_id` = RemediationRequest name on RR-scoped lines), must-gather collects it as per-service `.jsonl`, and one DuckDB query over a fullpipeline run returns an RR's lines from every journey service in time order
**Version**: 1.3a
**Created**: 2026-12-14
**Author**: VfourTwenty
**Status**: Approved (owner review on PR 0, 2026-12-14); updated by each PR of the series, PR 1 in v1.1, PR 2a in v1.2a, PR 2b in v1.2b and PR 3a in v1.3a
**Branch**: `docs/2820-pr0-test-plan` (v1.0), `feat/2820-pr1-log-schema` (v1.1), PR 2a (v1.2a), PR 2b (v1.2b), PR 3a (v1.3a)
**Code baseline**: `main` @ `4a591857b` (every `file:line` in this plan was checked against it, unless a PR section names its own base)

---

## 1. Introduction

### 1.1 Purpose

[DD-METRICS-002](../../architecture/decisions/DD-METRICS-002-jsonl-sql-log-search.md) (v1.7, amended in the same PR as this plan) makes application logs queryable with DuckDB. The work is split into a stacked series of PRs (§11). This plan fixes, before any code lands, which log stream flips in which PR, what "on behalf of an RR" means per service, which existing tests change, and which new tests prove each step against real output. It is the test-design input for all PRs of #2820. For PR 2 it defers to the acceptance checklist in [#2835](https://github.com/jordigilh/kubernaut/issues/2835) instead of re-deriving it (§8.3).

### 1.2 Objectives

1. **Schema**: every non-test logger construction site in §6.3 (31 production rows) emits JSON lines whose five always-mandatory fields are non-null with the right types, and no line carries `ts` or `msg` (console-format KA excepted, DD mechanism 4).
2. **Correlation**: every line that runs on behalf of an RR (scenario matrix §4.4) carries `correlation_id` = that RR's `metadata.name`, under that single key, exactly once.
3. **No duplicate keys**: no emitted line has a repeated JSON key (DuckDB 2.0.1 `read_json` rejects the whole file on one, §3).
4. **Collection**: must-gather produces sanitized per-service `.jsonl` files, a sanitizer failure can't ship an unsanitized `.jsonl` or `.nonjson.log`, and `security_event` lines survive collection (contributor decision, §4.3).
5. **Join**: on one fullpipeline run, filtering on `service` + non-null `correlation_id` = RR name returns lines from all 9 journey services (GW, SP, RO, AA, WE, NT, EM, KA, DS) in timestamp order, and every RR-scoped §4.4 line, selected without the RR name, carries `correlation_id` = RR name (DD Validation §2).

### 1.3 Success Metrics

| Metric | Target | Measurement |
|--------|--------|-------------|
| Critical UT scenarios (§8) with a passing UT | 100% | per-PR review against §8 IDs |
| In-scope UT scenarios | >= 90% | AGENTS.md requirements-based coverage |
| Wiring Manifest rows (§14) with a passing IT | 100% | CHECKPOINT W per PR |
| Lines with a NULL always-mandatory field in the PR 4 E2E collection | 0 | E2E-FP-2820-002 + attached DuckDB pre-query |
| Journey services returned by the RR join | 9/9 | E2E-FP-2820-001 + attached DuckDB join |
| Existing suites touched by the change | 0 regressions | §15 list updated in the same commit as the change that affects it |

---

## 2. References

### 2.1 Authority (governing documents)

- [DD-METRICS-002](../../architecture/decisions/DD-METRICS-002-jsonl-sql-log-search.md) v1.8 (v1.7 design, v1.8 adds the status after PR 1) — JSONL Log SQL Searchability
- Issue [#2820](https://github.com/jordigilh/kubernaut/issues/2820), owner scope comment (issuecomment-7597206289) and owner decisions Q1–Q4 + PR 0 amendments (issuecomment-7675549887)
- Issue [#2835](https://github.com/jordigilh/kubernaut/issues/2835) — PR 2 acceptance checklist (binding for PR 2a/2b)
- BR-LOG-001, BR-LOG-002, BR-LOG-003, BR-LOG-004, BR-LOG-005, BR-LOG-006, BR-LOG-007, BR-LOG-009, BR-LOG-011 ([09_SHARED_UTILITIES_COMMON.md](../../requirements/09_SHARED_UTILITIES_COMMON.md))
- BR-OPS-008, BR-AUDIT-005 ([01_MAIN_APPLICATIONS.md](../../requirements/01_MAIN_APPLICATIONS.md), BR-AUDIT-005 v2.0 in [11_SECURITY_ACCESS_CONTROL.md](../../requirements/11_SECURITY_ACCESS_CONTROL.md))
- [BR-SECURITY-016](../../requirements/BR-SECURITY-016-kubernetes-rbac-enforcement.md) (security_event records), [BR-PLATFORM-001](../../requirements/BR-PLATFORM-001-must-gather-diagnostic-collection.md) (.3 pod logs, .9 sanitization)
- [DD-AUDIT-CORRELATION-002](../../architecture/decisions/DD-AUDIT-CORRELATION-002-universal-correlation-id-standard.md) — `RemediationRequest.Name` as the correlation key
- [LOG_CORRELATION_ID_STANDARD](../../architecture/LOG_CORRELATION_ID_STANDARD.md) and [LOGGING_STANDARD](../../architecture/LOGGING_STANDARD.md) — amended in PR 1 (v1.1 and v2.1, key amendments) and PR 3a (value semantics), not in PR 0 (§4.2)

### 2.2 Cross-References

- [AGENTS.md](../../../AGENTS.md) — TDD, Wiring Manifest, CHECKPOINT W, coverage targets
- [Integration/E2E No-Mocks Policy](../INTEGRATION_E2E_NO_MOCKS_POLICY.md)
- Issue [#2834](https://github.com/jordigilh/kubernaut/issues/2834) — CC8.1 sweep; only touchpoint is a rebase note on `test/integration/authwebhook/remediationapprovalrequest_test.go:176/178`

---

## 3. Risks & Mitigations

| ID | Risk | Impact | Prob. | Mitigation (tests) |
|----|------|--------|-------|--------------------|
| R1 | Old-key line (`ts`/`msg`) left in a stream nobody scrapes | pre-query fails or join misses a service | High | per-main wiring ITs with negative `"msg":`/`"ts":` (IT-*-2820-001..003), E2E-FP-2820-002 |
| R2 | Duplicate JSON keys (a key the logger already writes, or `error` on an `Error(err, …)` call with a non-nil `err`) | DuckDB rejects the whole file | High | shared detector UT-LOG-2820-004, IT-RO-2820-002, IT-EM-2820-002, UT-KA-2820-002, UT-AF-2820-001, every five-field spec |
| R3 | "On behalf of an RR" resolved differently in PR 3 than PR 4 assumes | join green over an incomplete reconstruction | Medium | §4.4 fixed now, IT-*-2820-010, E2E-FP-2820-001 |
| R4 | `.jsonl` / `.nonjson.log` shipped unsanitized (`sanitize-all.sh:169` skips `.jsonl`, `gather.sh:230` only warns, `.pre-sanitize` backups are archived) | secrets in a bundle | High | sanitizer commit before collector, UT-MG-2820-010/011/016 |
| R5 | Plain-text stderr lines (klog, net/http, go-redis, otel) in the stream | strict `read_json` fails | Certain | collector splits them out, UT-MG-2820-012 |
| R6 | security_event rename leaves the test-side parser reading an empty field (`pkg/shared/auth/middleware.go:461`, `:542-551`) | silent wrong assertions | Certain if only `logFields()` changes | field + tag rename in PR 1, UT-AUTH-2820-001 |
| R7 | atomicLevel no longer gates the new controller-runtime logger | hot-reload has no effect | Medium | PR 2a per-main ITs (no IT covers this today, §8.4) |
| R8 | Wiring ITs that don't run production code (IT-AF-1273-003 builds its own logger) | green tests, unflipped production | Medium | §5.3 rules |

### 3.1 Risk-to-Test Traceability

Every High or Certain risk has at least one test in the Mitigation column; none is left uncovered.

---

## 4. Scope

### 4.1 Features to be Tested

- **Shared encoder** (`pkg/log/logger.go`, `baseZapConfig` at `:279`, `TimeKey = "ts"` at `:294`): renamed keys, `service` + `schema_version` via zap `Fields`, one fixed-width UTC RFC 3339 nanosecond time encoder, security-event envelope (`buildSecurityEventLogger` at `:358`).
- **Every non-test logger construction site** (§6.3) moved to the shared config.
- **RR correlation**: `correlation_id` = RR name on RR-scoped lines per §4.4, `request_id` per §4.3 decision "request_id".
- **security_event `request_id`** (Q2).
- **DS per-correlation line** at `pkg/datastorage/server/audit_events_batch_handler.go:286`.
- **must-gather collection + sanitizer** (`cmd/must-gather/collectors/logs.sh:81-86`, `sanitizers/sanitize-all.sh:169`, `gather.sh:230`).
- **Cross-service join** in the fullpipeline E2E.

### 4.2 Features Not to be Tested

- **Routing klog / net/http / go-redis / otel output through logr**: separate follow-up issue. PR 4 only splits these lines out.
- **A retention-based collection recipe** (owner Q4: none in this issue). DD Validation §4 applies to retention-based recipes only.
- **LOG_CORRELATION_ID_STANDARD / LOGGING_STANDARD edits**: not in PR 0. PR 1 amends `msg`→`message`, the stale `LoggingConfig` example, the field table (+ `schema_version`, `request_id`), with version bumps. PR 3a amends value semantics (RR name, `request_id` = per-request id, no minted `req-` ids), fixes the [label spelling](../../architecture/LOG_CORRELATION_ID_STANDARD.md#crd-based-propagation) to match `pkg/datastorage/reconstruction/builder.go` and updates [Correlation IDs](../../architecture/LOGGING_STANDARD.md#4-correlation-ids) and [Line Schema](../../architecture/LOGGING_STANDARD.md#line-schema-dd-metrics-002). Both standards have version bumps.
- **#2834 CC8.1 sweep**: unrelated.
- **`pkg/apifrontend/logging` helpers without a production caller** (`FromContext`, `WithStandardFields`, `WithSessionID`): left alone here, flagged separately. Only `NewLogger`/`Sync`/`globalZapLogger` are removed in PR 2b.

### 4.3 Design Decisions

Owner decisions come from issuecomment-7675549887. Contributor decisions are this plan's and are up for review in PR 0, including the ones that go past the owner's answers.

| Source | Decision | Rationale |
|--------|----------|-----------|
| Owner (Q1) | Q1: `correlation_id` required on lines running on behalf of an RR, incl. converting stored-logger reconcile-path helpers; background lines (watchers, cache sync, audit flush, readiness) stay NULL; codified in DD v1.7 incl. the conformance pre-query wording | Owner decision. Background work has no RR. §4.4 is the per-service definition |
| Owner (Q2) | Q2: security_event logs the request id as `request_id`; audit-channel wire format untouched | Owner decision |
| Contributor (implementation of Q2) | Q2 implementation: rename the Go field and tag too (`SecurityEventRecord.RequestID`, `json:"request_id"`), not only `logFields()` (`pkg/shared/auth/middleware.go:477`), lands in PR 1 | `ParseSecurityEventRecord` (`:542-551`) decodes via the struct tag at `:461`, a `logFields()`-only rename returns an empty field. `SecurityEventRecord` has no non-test user outside `middleware.go` (callers: `pkg/gateway/auth_security_event_wiring_test.go`, `pkg/shared/auth/middleware_security_event_test.go`, `pkg/shared/auth/middleware_security_event_delivery_test.go`), so only the log projection changes. Lands with the envelope change in PR 1, assertions in §15 |
| Owner (Q3) | Q3: per-hop propagation ITs + cross-service join in the fullpipeline E2E; an attached DuckDB run on one E2E's collected logs, no CI gate; acceptance query filters on `service` + non-null `correlation_id` | Owner decision. No IT suite runs all 9 services |
| Owner (Q4) | Q4: must-gather is a forensic collection outside DD Validation §4; retention floor documented for retention-based recipes only; no retention recipe here | Owner decision. The DD's Collection paragraph, the BR-LOG-007 and AU-2 Compliance rows and Validation §4 (v1.6 lines `:202`, `:247`, `:249`, `:259`) are aligned in v1.7, together with the Negative Consequences item 4 and the retention row of Risks |
| Contributor | DataStorage write-path echo lines log `event_category` / `event_categories`, and the join counts DataStorage only from write-path lines with a non-`apifrontend` category | apifrontend audit ids are client-settable, so a DataStorage echo line can carry a client-chosen value equal to an RR name (§4.4). The category keeps the join exact without dropping the echo. The owner asked for one line per distinct `correlation_id`, that stays, the categories are an extra field on it |
| Contributor | Audit-echo lines (a line logging one specific audit event) carry that event's audit `correlation_id` verbatim, whatever id it is | Not covered by the owner's Q1 answer. The shared code that writes these lines can't tell an RR name from another id without a lookup per event, and the verbatim value stays joinable with the audit table. Flush-cycle lines stay NULL as the owner decided, only per-event `StoreAudit` lines echo (§4.4) |
| Contributor | must-gather keeps `security_event` lines in `<service>.jsonl` (UT-MG-2820-013) | Q4 puts must-gather outside Validation §4, so nothing else requires it; the lines are the AU-2 record for auth decisions |
| Contributor | FMC host logger converted in PR 2b (`cmd/fleetmetadatacache/main.go:733` → pkg/log) | Matches #2835. FMC joins the queryable set, its lines stop diverging (epoch-float `ts`) |
| Contributor | apifrontend keys flip in PR 2b, not PR 1 | AF's production loggers are `newZapLogger` (`cmd/apifrontend/main.go:1230`) and two bootstrap `zap.NewProduction()` loggers (`:398`, `:405`), none built through pkg/log. `pkg/apifrontend/logging.NewLogger` (`logging.go:22-26`) has no production caller, only `logging_test.go`. #2835 criterion 4 reads AF's flip as PR 1's change of `logging.go:23-26`, that file isn't on AF's production path, so AF flips when PR 2b converts the three real sites and removes the dead constructor |
| Contributor | Canonical `service` = `cmd/` directory name (`aianalysis`, `apifrontend`, `authwebhook`, `datastorage`, `effectivenessmonitor`, `fleetmetadatacache`, `gateway`, `kubernautagent`, `notification`, `remediationorchestrator`, `signalprocessing`, `workflowexecution`) | Today one binary logs several names: KA `kubernaut-agent` (`cmd/kubernautagent/main.go:464`) vs `kubernautagent` (`routes.go:115`), DS `datastorage` vs `"service","data-storage"` (`cmd/datastorage/main.go:112`), audit stores `remediation-orchestrator`/`notification-controller`/`effectiveness-monitor` (`cmd/*/main.go` `NewBufferedStore` calls). The collector reads the `service` field, not pod labels |
| Contributor | One custom fixed-width UTC RFC 3339 nanosecond time encoder (`2026-12-10T09:00:00.120000000Z`) for every mechanism | controller-runtime's default is `RFC3339TimeEncoder` (seconds; `sigs.k8s.io/controller-runtime@v0.24.1` zap options default, `zap.go` line 212), pkg/log uses `ISO8601TimeEncoder` (ms, local offset, `pkg/log/logger.go:295`), FMC/audit stores write epoch floats. zap's `RFC3339NanoTimeEncoder` neither converts to UTC nor keeps a fixed width, so lexical order would not equal time order. DuckDB `TIMESTAMPTZ` keeps µs. zap applies the same encoder to `time.Time` field values (one `EncodeTime` per encoder config), so time fields also become UTC with 9 digits (PR 1, checked in UT-LOG-2820-002) |
| Contributor | `request_id` = the logging service's per-HTTP-request id: UUID in gateway (`pkg/gateway/middleware/request_id.go:73`), client `X-Request-ID` or UUID in AF (`pkg/apifrontend/requestid/requestid.go:30-34`), chi `RequestID` in DS/KA/FMC (`pkg/datastorage/server/server_routes.go:99`, `cmd/kubernautagent/routes.go:157`, `cmd/fleetmetadatacache/main.go:535`) | Nothing mints `req-YYYY-MM-DD-xxxxxx` ids in code. DS (`pkg/datastorage/server/handlers.go:103`) and AF (`pkg/apifrontend/auth/middleware.go:64`) already log `request_id` |
| Owner asked (dedupe), contributor proposed the line | DS logs one info line per distinct `correlation_id` per stored batch at `audit_events_batch_handler.go:286`, deduped | The batch path BufferedStore uses has no RR-named line, the single-event path already has one (`audit_events_handler.go:268`). Owner asked for the dedupe |
| Contributor | Plain-text stderr lines are split out by the collector, routing via logr is a follow-up | §4.2 |
| Contributor | Duplicate-key cleanup: each collision is removed with the PR whose logger change exposes it; the existing ones go with PR 1 (incl. KA's `error`, UT-KA-2820-002), PR 2a (crzap mains, reconcile-logger keys) or PR 2b (AF `level`, UT-AF-2820-001). Per-site list: DD-METRICS-002 Implementation Findings, "Duplicate keys". PR 1 renamed instead of dropping where the value carries information: GW/KA "Log level configured"/"logging configured" `level` → `log_level` (the key DS and NT already use), audit store `service` → `audit_service` (its audit source name, e.g. `remediation-orchestrator`; `NewBufferedStore` is shared, so this one line changes for every caller in PR 1, the RO/NT/EM/AF/crzap callers keep `ts`/`msg` on it until 2a/2b), KA's MCP go-sdk records: every reserved key the SDK passes (v1.9.1: `level` on "client log level set", `request_id` = JSON-RPC id) gets an `mcp_` prefix in `WithMCPLogger` (`level` → `mcp_log_level`, UT-KA-2820-001), ownerchain `level` → `depth` (traversal depth) and `service` → `k8s_service` (a Kubernetes Service name); dropped where it repeated the logger's own value: DS `"service","data-storage"`, NT `"service","notification"`, KA's explicit `"error"` | One strict `read_json` over a file fails on one duplicate |
| Contributor | authwebhook correlation lands in PR 3a, apifrontend correlation in PR 3b | Both mains are in the owner's 11 correlation sites. AW's RAR handler pairs with RO's RAR reconcile (3a). AF's owner-named targets are controller reconcilers with stored loggers, the same conversion as EM/WE (3b) |

### 4.4 Scenario Matrix: "on behalf of an RR" per service

A line is **RR-scoped** when the work it logs is done for one identified RR. RR-scoped lines MUST carry `correlation_id` = that RR's `metadata.name`. Lines marked NULL MUST NOT carry `correlation_id` (no empty string, no substitute id). Framework lines that controller-runtime writes itself (e.g. "Reconciler error", "Starting workers") are NULL in every controller. The PR 4 join filters on `service` + non-null `correlation_id`, so NULL lines are reported, not failed.

**Audit-echo lines (contributor decision, §4.3)**: a line that logs one specific audit event (DataStorage write/batch/DLQ lines, the per-event `StoreAudit` lines in `pkg/audit/store.go`) carries that event's audit `correlation_id` verbatim, which isn't always an RR name. Audit flush-cycle lines handle batches with no single event and stay NULL, as the owner decided. The id kinds, the client-chosen-id limit and their refs are in the `correlation_id` row of the [DD-METRICS-002](../../architecture/decisions/DD-METRICS-002-jsonl-sql-log-search.md) schema table.

**DataStorage join predicate (contributor decision, §4.3)**: DataStorage write-path echo lines also log `event_category` / `event_categories`, and the join counts DataStorage only from write-path lines with a category other than `apifrontend`, because apifrontend audit ids can be client-chosen. DataStorage query lines stay RR-scoped but don't count as journey evidence.

| Service | RR-scoped (stamp RR name) | Source of the RR name | NULL | Boundary call (owner-named) | PR |
|---|---|---|---|---|---|
| Gateway | lines after `createRemediationRequestCRD` (`pkg/gateway/signal_ingestion_process.go:257`) and after a dedup hit (`handleDuplicateSignal`, `:222`) for that signal | created / existing `RemediationRequest.Name` | pre-RR lines of `ProcessSignal` (`:57`) carry `request_id` only; readiness, config reload, informers | — | 3c |
| SignalProcessing | reconcile lines after the SP is fetched, incl. `pkg/signalprocessing` reconcile-path helpers converted to the ctx logger | `spec.remediationRequestRef.name` | not-found fetch, informer/cache, hot-reload | — | 3a |
| RemediationOrchestrator | RR reconcile lines (incl. child-CRD creators), RAR reconcile lines | RR: `req.Name`. RAR: parent RR name (already used as audit correlation, `remediation_approval_request.go:178`; `:174` logs it under the `correlationID` key) | routing caches, lock housekeeping | `pkg/remediationorchestrator/helpers/logging.go:61` (`WithMethodLogging`) derives from `log.FromContext(ctx)`, so it inherits `correlation_id` once RO stores the enriched logger in ctx. It has no production caller today, only `logging_test.go` | 3a |
| AIAnalysis | reconcile lines after fetch, incl. `reconcileParentCancellation` (`internal/controller/aianalysis/cancellation.go:23-26`) | `spec.remediationRequestRef.name` | not-found fetch | stored `Log` field (`internal/controller/aianalysis/aianalysis_controller.go:87`) is replaced by the ctx logger | 3a |
| authwebhook | admission lines for RR, RAR, WE, AgentSession, NR (when it has an RR ref) | RR name or the object's RR reference. AgentSession requires a successful lookup. Its audit write failures echo the admission UID. | RemediationWorkflow / ActionType admission, startup reconciler, catalog reconciler | — | 3a |
| WorkflowExecution | reconcile lines after fetch incl. cancellation and status marking | `spec.remediationRequestRef.name` | not-found fetch, executor informers | — | 3b |
| Notification | reconcile lines of an NR with `spec.remediationRequestRef` set, incl. delivery calls made from that reconcile | `spec.remediationRequestRef.name` | standalone NRs (no RR ref: NT's own lines stay NULL rather than using the NR UID that the audit fallback in `pkg/notification/audit/manager.go:153-159` uses; the audit store's line for that NR's audit event still echoes the UID, audit-echo exception above), controller-runtime framework lines of the shared loop, routing file watcher | **NT shared reconcile loop**: lines NT writes inside `Reconcile` (`internal/controller/notification/notificationrequest_controller.go:255`, logger from `log.FromContext` at `:263`) after the NR is fetched are RR-scoped; lines controller-runtime writes for the same request are NULL | 3b |
| EffectivenessMonitor | reconcile lines after fetch, **including the cancellation watchdog** | `spec.correlationID` (the RR name; replaces the explicit `"correlationID"` value at `reconciler.go:215`) | not-found fetch, external client setup | **EM cancellation watchdog after the RR went terminal** (`reconcileParentCancellation`, `internal/controller/effectivenessmonitor/cancellation.go:24-27`): RR-scoped, also when the parent RR is gone (orphan stop), the EA still names its RR | 3b |
| apifrontend | controller lines acting on one AgentSession / InvestigationSession (`agentsession_close.go:105`, `ttl.go:36`, `lease_sync.go:44` stored loggers converted) and request lines once an RR is resolved | session `spec.remediationRequestRef.name` | auth, session listing, rate limiting, reload | — | 3b |
| Kubernaut Agent | investigation lines (autonomous and interactive) | `SignalContext.RemediationID` (`pkg/kubernautagent/types/types.go:423`), interactive `rr_id` | session GC, workflow catalog informer, LLM runtime reload, `/admin/loglevel` | — | 3c |
| DataStorage | single-event write (already logs it, `audit_events_handler.go:268`); the new per-distinct-correlation batch line; DLQ retry of one event; endpoints keyed by one correlation id (effectiveness, reconstruction, legal hold) | the event's / request's `correlation_id` verbatim (audit-echo exception above: the RR name for RR-scoped audit events per DD-AUDIT-CORRELATION-002, otherwise a non-RR id such as an NR UID or a `config-reload-…` id; query lines echo the requested id) | batch summary line (many RRs), partition maintenance, exports, hash-chain verification, readiness | **DS effectiveness query about an RR** (`handleGetEffectivenessScore`, `pkg/datastorage/server/effectiveness_handler.go:276`, path param `correlation_id`): RR-scoped, already logged with that key at `:299`/`:325` | 3c |
| FleetMetadataCache | — | — | all lines (fleet inventory/cache, no RR) | — | — |
| All services | — | — | startup/shutdown, watchers, cache sync, audit flush (`pkg/audit/store.go` background loop), readiness, hot-reload | per-event audit-store lines in `StoreAudit` already pass the event's `correlation_id` as an explicit argument (`pkg/audit/store.go:199`, `:229`, `:246`, `:258`) on a logger with no correlation context, and keep it (audit-echo exception above). Hot-reload lines are NULL, but the config-reload audit event they emit is echoed with its `config-reload-…` id | — |

**Flows without an RR** (manual/standalone runs, approvals outside an RR journey): keep the current rules. No id is minted, the lines are NULL, and the audit channel is unchanged.

---

## 5. Approach

### 5.1 Coverage Policy

Per AGENTS.md: unit = requirements-based scenario coverage (100% critical, >= 90% in-scope), integration = 100% of Wiring Manifest rows (§14), E2E = the log-channel CC7.2 journey (E2E-FP-2820-001).

### 5.2 Two-Tier Minimum

Every BR in §7 has rows in at least two tiers (UT + IT, UT + E2E or IT + E2E). The must-gather shell code is covered by bats (UT tier, `cmd/must-gather/test/`) plus E2E-FP-2820-001/002.

### 5.3 No stub tests

Every planned test checks real behaviour:

- **Real encoder output**: specs decode bytes the production zap encoder wrote, never a hand-built map or a test-local encoder config.
- **Real construction path**: wiring ITs call the binary's production setup or config-loader function, like IT-KA-2694-001 calls `newAuthMiddleware`. A spec that builds its own logger doesn't count.
- **Real files and shell**: the attached DuckDB run reads the `.jsonl` files must-gather wrote; bats specs run `sanitize-all.sh`, `gather.sh` and `logs.sh` on fixtures.
- **Emitted first**: every negative assertion (no duplicate key, no `correlation_id`, an absent key, line or file) first asserts that the thing it is about was produced, so a spec can't pass because the code path never ran. §8 names that line or file per test.
- No `XIt`, `PIt` or `Skip()` (AGENTS.md Rule 2). The DuckDB run is attached evidence (owner Q3), not a skipped spec.

### 5.4 Pass/Fail Criteria

**PASS** (per PR): its §8 rows pass, its §14 rows pass CHECKPOINT W, its §15 updates land in the same commit as the change that needs them, no regression in the suites it touches. PR 4 also attaches the DuckDB pre-query (0 failing rows) and join output (9/9 services).

**RED-first**: an IT that needs a seam not on `main` (an extracted setup function, an injectable output sink) lands the seam first in a commit that keeps today's behaviour and is shown RED there, then the behaviour change follows. Applies to every IT-*-2820-001..003 (sink seam in PR 1, setup extraction in 2a, audit-store/FMC/AF seams in 2b), to IT-RO-2820-002 and IT-EM-2820-002 (RED once the suite installs the production logger, because the duplicates exist today), and to the PR 3 per-hop ITs (RED before the reconcilers are converted).

**FAIL**: a critical row fails; a `count == 0` style assertion passes because the key it counts no longer exists (vacuous pass, §15); a wiring IT wasn't shown RED before its change.

### 5.5 Suspension & Resumption Criteria

**Suspend**: the PR a row depends on (§11.1) isn't merged, kind/podman unavailable for the fullpipeline E2E, or more than 3 schema specs fail for one root cause. **Resume**: dependency merged and rebased, infrastructure back, root cause fixed.

---

## 6. Test Items

### 6.1 Unit-Testable Code

| File | Functions | Lines (approx) |
|------|-----------|----------------|
| `pkg/log/logger.go` | `baseZapConfig`, new time encoder, `buildSecurityEventLogger`, new crzap options helper, correlation helpers | ~150 changed/added |
| `pkg/shared/auth/middleware.go` | `SecurityEventRecord`, `logFields`, `ParseSecurityEventRecord` | ~10 |
| `cmd/must-gather/collectors/logs.sh`, `sanitizers/sanitize-all.sh`, `gather.sh` | collector, sanitizer, fail-closed gate | ~80 |

### 6.2 Integration-Testable Code

| File | Functions | Lines (approx) |
|------|-----------|----------------|
| `cmd/*/main.go` (12 binaries) | logger setup paths in §6.3 | ~10 each |
| `internal/controller/*`, `pkg/*` reconcile-path loggers | ctx-logger conversion | several hundred call sites (§11.3) |
| `pkg/datastorage/server/audit_events_batch_handler.go` | `persistAuditEventsBatch` | ~15 |

### 6.3 Logger construction sites (every non-test site on `4a591857b`)

Legend: **O11** = in the owner's 11 correlation sites (issue comment) · **K11** = in #2835's 11 key-alignment sites.

| # | Site | Mechanism | Stream | Keys flip in | `correlation_id` in | Mark |
|---|------|-----------|--------|--------------|---------------------|------|
| 1 | `cmd/aianalysis/main.go:459` `ctrl.SetLogger(zap.New(...))` | controller-runtime zap | AA controller + setup lines | 2a | 3a | O11, K11 |
| 2 | `cmd/remediationorchestrator/main.go:287` | controller-runtime zap | RO controller + setup | 2a | 3a | O11, K11 |
| 3 | `cmd/notification/main.go:167` | controller-runtime zap | NT controller (reconcile) lines | 2a | 3b | O11, K11 |
| 4 | `cmd/workflowexecution/main.go:231` | controller-runtime zap | WE controller + setup | 2a | 3b | O11, K11 |
| 5 | `cmd/effectivenessmonitor/main.go:97` | controller-runtime zap | EM controller + setup | 2a | 3b | O11, K11 |
| 6 | `cmd/authwebhook/main.go:464` | controller-runtime zap | AW webhook + setup | 2a | 3a | O11, K11 |
| 7 | `cmd/signalprocessing/main.go:629` | controller-runtime zap | SP controller + setup | 2a | 3a | O11, K11 |
| 8 | `cmd/gateway/main.go:82` `kubelog.NewLoggerWithAtomicLevel` | pkg/log | GW service lines | 1 | 3c | — |
| 9 | `cmd/gateway/main.go:85` `ctrl.SetLogger(logger)` | pkg/log (via #8) | GW controller-runtime lines | 1 | 3c (framework lines NULL) | O11 |
| 10 | `cmd/gateway/main.go:133` bootstrap | pkg/log | GW startup | 1 | NULL | — |
| 11 | `cmd/gateway/main.go:136` `ctrl.SetLogger(bootstrapLogger)` | pkg/log (via #10) | GW startup controller-runtime | 1 | NULL | O11 |
| 12 | `cmd/datastorage/main.go:107` | pkg/log | DS service lines | 1 | 3c | — |
| 13 | `cmd/datastorage/main.go:147` bootstrap | pkg/log | DS startup | 1 | NULL | — |
| 14 | `cmd/kubernautagent/main.go:287` `kubelog.NewLogger` bootstrap | pkg/log | KA startup | 1 | NULL | — |
| 15 | `cmd/kubernautagent/main.go:463` | pkg/log (console when `format: console`, `:465`) | KA service lines | 1 | 3c | — |
| 16 | `cmd/kubernautagent/main.go:482` `ctrl.SetLogger(logger.WithName(...))` | pkg/log (via #15) | KA controller-runtime lines | 1 | 3c (framework lines NULL) | O11 |
| 17 | `cmd/notification/main.go:164` | pkg/log | NT service lines (delivery services, startup) | 1 | 3b | — |
| 18 | `cmd/notification/main.go:215` bootstrap | pkg/log | NT startup | 1 | NULL | — |
| 19 | `cmd/remediationorchestrator/main.go:422` `zaplog.NewProduction()` | bare zap | RO audit store | 2b | per-event, existing | K11 |
| 20 | `cmd/notification/main.go:547` | bare zap | NT audit store | 2b | per-event, existing | K11 |
| 21 | `cmd/effectivenessmonitor/main.go:361` | bare zap | EM audit store | 2b | per-event, existing | K11 |
| 22 | `cmd/fleetmetadatacache/main.go:733` `zap.NewProduction()` | bare zap | FMC host lines | 2b | NULL (§4.4) | K11 |
| 23 | `cmd/apifrontend/main.go:398` bootstrap `zap.NewProduction()` (config load error) | bare zap | AF startup error line | 2b | NULL | — |
| 24 | `cmd/apifrontend/main.go:405` bootstrap (defaults error) | bare zap | AF startup error line | 2b | NULL | — |
| 25 | `cmd/apifrontend/main.go:1230` `newZapLogger` | AF own zap config | AF service lines | 2b | 3b | — |
| 26 | `cmd/apifrontend/main.go:61` `ctrl.SetLogger(logger.WithName(...))` | AF (via #25) | AF controller-runtime lines | 2b | 3b (framework lines NULL) | O11 |
| 27 | `pkg/apifrontend/logging/logging.go:22-26` `NewLogger` | AF own zap config | none (no production caller) | removed in 2b | — | — |
| 28 | `pkg/gateway/server_constructors.go:131` `NewSecurityEventLogger` | pkg/log security envelope | GW security_event | 1 | never (`request_id`, Q2) | — |
| 29 | `pkg/datastorage/server/server_routes.go:158` | pkg/log security envelope | DS security_event | 1 | never | — |
| 30 | `cmd/kubernautagent/routes.go:115` | pkg/log security envelope | KA security_event | 1 | never | — |
| 31 | `cmd/fleetmetadatacache/main.go:517` | pkg/log security envelope (host is zap-backed, so a fresh pkg/log logger is built) | FMC security_event | 1 | never | — |
| 32 | `internal/kubernautagent/mcp/server.go:49` `slog.New(logr.ToSlogHandler(logger))` | slog over KA's logr (inherits #15) | KA MCP SDK lines (wired via `BootstrapMCP` from `cmd/kubernautagent/routes.go:531`; covered by UT-KA-2820-001 and E2E-FP-2820-002, no IT reaches it) | 1 | NULL (SDK-internal) | — |

31 production sites + 1 dead constructor. Two consequences of this table:

- **The flip is per stream, not per service.** Between PR 1 and PR 2a, NT writes new keys on its service lines (#17) and old keys on its controller lines (#3). Between PR 1 and PR 2b, FMC's security_event lines (#31) are new and its host lines (#22) are old. Backwards compatibility is waived (DD Constraints), the conformance pre-query only runs in PR 4 after both halves of PR 2.
- **The owner's 11 (O11) and #2835's 11 (K11) count different things.** O11 is per-site correlation work, K11 is key alignment outside pkg/log. Together with the pkg/log sites flipped by PR 1, the table is the full set PR 1/2/3 cover.

### 6.4 Version Identification

| Item | Version/Commit | Notes |
|------|----------------|-------|
| Code under test | `main` @ `4a591857b` | PR 0 base |
| controller-runtime | v0.24.1 (`go.mod` at `4a591857b`), v0.25.3 since #2847 (PR 1's base) | default JSON encoder, `RFC3339TimeEncoder`, the same in both; `SetLogger`/`Fulfill` once-only semantics unchanged |
| zap / zapr | v1.28.0 / v1.3.0 (`go.mod`) | |
| DuckDB (analyst side) | 2.0.1 (python) | behaviour in §10 |

---

## 7. BR Coverage Matrix

| BR ID | Description | Priority | Tier | Test ID | Status |
|-------|-------------|----------|------|---------|--------|
| BR-LOG-001 | JSON structured logging | P0 | Unit | UT-LOG-2820-001, -006, -020, UT-KA-2820-001 | PR 1 IDs pass; -020 passes (2a) |
| BR-LOG-001 | JSON structured logging | P0 | Integration | IT-GW/DS/NOT/KA-2820-001, IT-AA/RO/WE/EM/AW/SP-2820-001, IT-NOT-2820-002, IT-RO/NOT/EM-2820-003, IT-FMC/AF-2820-001 | IT-GW/DS/NOT/KA-2820-001 pass (PR 1), seven command tests pass (2a), audit, FMC and AF specs pass (2b) |
| BR-LOG-002 | configurable levels (hot-reload) | P0 | Unit | UT-LOG-2820-020 (+ existing UT-CFG-875-007) | Pass (2a) |
| BR-LOG-002 | configurable levels (hot-reload) | P0 | Integration | PR 2a IT-AA/RO/WE/EM/AW/SP-2820-001, IT-NOT-2820-002 (hot-reload through the extracted reload callback) | Pass (2a) |
| BR-LOG-003 | contextual logging with correlation IDs | P0 | Unit | UT-LOG-2820-060/061, UT-RO/SP/AA/AW/WE/NOT/EM/AF/GW/KA/DS-2820-010 | Pending |
| BR-LOG-003 | contextual logging with correlation IDs | P0 | Integration | IT-RO/SP/AA/AW/WE/NOT/EM/AF/GW/KA/DS-2820-010 | Pending |
| BR-LOG-004 | consistent field schema | P0 | Unit | UT-LOG-2820-001..008, -021, UT-KA-2820-002, UT-AF-2820-001 | UT-LOG-2820-001..008, UT-KA-2820-002 pass (PR 1), -021 passes (2a), AF passes (2b) |
| BR-LOG-004 | consistent field schema | P0 | Integration | IT-RO-2820-002, IT-EM-2820-002 | Suites passed in #2873 CI with envtest and DataStorage |
| BR-LOG-004 | consistent field schema | P0 | E2E | E2E-FP-2820-002 | Pending |
| BR-LOG-005 | sampling (security_event stays unsampled) | P0 | Unit | UT-LOG-2820-005 | Pass (PR 1) |
| BR-LOG-005 | sampling (security_event stays unsampled) | P0 | Integration | IT-KA-2694-001, IT-FMC-2694-001, IT-DS-2694-001 (updated in PR 1): production wiring routes security events off the sampled host logger onto the unsampled one. IT-AUTH-2694-050 is not counted, it captures through a logr sink that bypasses zap sampling | Pass (updated in PR 1) |
| BR-LOG-006 / BR-LOG-009 | file destination, centralized collection | P1 | Unit | UT-MG-2820-012, -015 | Pending |
| BR-LOG-006 / BR-LOG-009 | file destination, centralized collection | P1 | E2E | E2E-FP-2820-001 | Pending |
| BR-LOG-011 / BR-PLATFORM-001.9 | sanitization | P0 | Unit | UT-MG-2820-001, -010, -011, -016 | -001 passes (2b), others pending |
| BR-LOG-011 / BR-PLATFORM-001.9 | sanitization | P0 | E2E | E2E-FP-2820-002 (a `Scanned:` report line for every collected `.jsonl`) | Pending |
| BR-OPS-008 | structured logging with correlation IDs | P0 | Integration | per-hop ITs IT-{RO,SP,AA,AW,WE,NOT,EM,AF,GW,KA,DS}-2820-010 | Pending |
| BR-OPS-008 | structured logging with correlation IDs | P0 | E2E | E2E-FP-2820-001, E2E-FP-2820-003 (attached) | Pending |
| BR-AUDIT-005 (CC7.2) | reconstruction | P0 | Integration | audit-channel reconstruction ITs (§8.5), PR 3 per-hop ITs | Pending |
| BR-AUDIT-005 (CC7.2) | reconstruction (log channel) | P0 | E2E | E2E-FP-2820-001 | Pending |
| BR-SECURITY-016 (AU-2) | security_event records | P0 | Unit | UT-AUTH-2820-001, UT-LOG-2820-005, UT-MG-2820-013 | UT-AUTH-2820-001, UT-LOG-2820-005 pass (PR 1); UT-MG-2820-013 Pending (4) |
| BR-SECURITY-016 (AU-2) | security_event records | P0 | Integration | IT-AUTH-2664-055, IT-KA-2694-001, IT-FMC-2694-001, IT-DS-2694-001 | Pass (updated in PR 1) |

BR-LOG-007 has no row: retention applies to retention-based recipes only (Q4), none ships here.

---

## 8. Test Scenarios

### Test ID Naming Convention

`{TIER}-{SERVICE}-2820-{NNN}` (AGENTS.md `UT-XX-NNN-NNN`). Schema-family UTs use `LOG` (DD Validation §1, matching the existing `UT-LOG-2694-*`). Service abbreviations follow existing IDs: GW, SP, RO, AA, WE, NOT, EM, KA, DS, AF, FMC, AW, AUTH (shared auth middleware), MG (must-gather bats), FP (fullpipeline). WorkflowExecution is WE in IDs and prose alike (the repo's existing test IDs use `WE`). Number blocks apply to `UT-LOG-2820-*` only: 001–019 PR 1, 020–039 PR 2a, 040–059 PR 2b (none planned), 060–099 PR 3. Per-service IDs (`UT-/IT-{GW,SP,RO,AA,WE,NOT,EM,KA,DS,AF,FMC,AW}-2820-*`): 001–009 schema work in PR order (PR 1, then 2a, then 2b, e.g. IT-NOT-2820-001 PR 1, -002 PR 2a, -003 PR 2b), 010+ PR 3 correlation. `UT-AUTH`, `UT-MG` and `E2E-FP` number from 001 (UT-MG: 001 PR 2b, 010+ PR 4). All rows are critical (P0) unless marked P1.

### 8.1 PR 1 — schema core in pkg/log (GW, DS, NT service lines, KA, security_event envelope)

| ID | Tier | PR | Proves (real behaviour) | Emitted first | BR | Status |
|----|------|----|-------------------------|---------------|----|--------|
| UT-LOG-2820-001 | UT | 1 | pkg/log JSON lines carry `timestamp`, lowercase `level`, `service`, `message`, `schema_version` = `"1"`, no `ts`/`msg` | the written info line | BR-LOG-001, BR-LOG-004 | Pass |
| UT-LOG-2820-002 | UT | 1 | time encoder: fixed-width UTC RFC 3339, 9 fractional digits, byte order = time order | — | BR-LOG-004 | Pass |
| UT-LOG-2820-003 | UT | 1 | `service` is the constant, unchanged by `WithName` chains | — | BR-LOG-004 | Pass |
| UT-LOG-2820-004 | UT | 1 | shared duplicate-key detector, and no duplicate on the shared-package cleanup lines (`pkg/audit/store.go:173`, ownerchain) | "Audit store initialized", the ownerchain lines | BR-LOG-004 | Pass |
| UT-LOG-2820-005 | UT | 1 | security_event envelope has the new keys, stays unsampled and fixed at Info (extends UT-LOG-2694-002/003) | — | BR-SECURITY-016, BR-LOG-005 | Pass |
| UT-LOG-2820-006 | UT | 1 | pkg/log `Development: true` writes console output (not the JSON schema), `false` the schema. KA's `format` → `Development` mapping is checked through its real loader in IT-KA-2820-001 | — | BR-LOG-001 | Pass |
| UT-LOG-2820-007 | UT | 1 | canonical service constants = the 12 `cmd/` directory names | — | BR-LOG-004 | Pass |
| UT-LOG-2820-008 | UT | 1 | five fields + no duplicate for loggers built with the GW/DS/NT/KA constants | a line from each of the four loggers | BR-LOG-004 | Pass |
| UT-AUTH-2820-001 | UT | 1 | security_event carries `request_id` (header, chi fallback) and no `correlation_id`; `ParseSecurityEventRecord` reads `RequestID` | the security_event line | BR-SECURITY-016 | Pass |
| UT-KA-2820-001 | UT | 1 | the MCP SDK `*slog.Logger` from `WithMCPLogger` writes the schema with `service` = `kubernautagent`; the SDK's own `level` (real `logging/setLevel` over in-memory transports) and any other reserved key it passes are renamed, no duplicate | a record logged through it | BR-LOG-001, BR-LOG-004 | Pass |
| UT-KA-2820-002 | UT | 1 | KA's existing `error` duplicate (`investigate_discovery.go:788-789`) is gone | "signal context resolution failed" | BR-LOG-004 | Pass |
| IT-GW-2820-001 | IT | 1 | `loadGatewayConfig` (`cmd/gateway/main.go:58`) lines and controller-runtime lines have the schema, `service` = `gateway`, no `"msg":`/`"ts":` | the `:86` level line | BR-LOG-001, BR-LOG-004 | Pass |
| IT-DS-2820-001 | IT | 1 | same for `loadRunConfig` (`cmd/datastorage/main.go:84`), `service` = `datastorage` | the `:112` line | BR-LOG-001, BR-LOG-004 | Pass |
| IT-NOT-2820-001 | IT | 1 | same for NT service lines (`cmd/notification/main.go:131`), `service` = `notification` | the `:170` line | BR-LOG-001, BR-LOG-004 | Pass |
| IT-KA-2820-001 | IT | 1 | same for `loadStartupConfig` (`cmd/kubernautagent/main.go:450`), `service` = `kubernautagent` (today `kubernaut-agent`); a second spec runs the loader with `format: console` and gets console output (DD mechanism 4) | the `:469` line; the console "logging configured" line | BR-LOG-001, BR-LOG-004 | Pass |
| IT-AUTH-2664-055 (updated) | IT | 1 | gateway security_event `request_id` = the `X-Request-ID` returned to the client | the security_event line | BR-SECURITY-016 | Pass |

Bootstrap loggers no IT reaches (gateway `:133`, DS `:147`, NT `:215`, KA `:287`) get the shared constants in PR 1 and are guarded by E2E-FP-2820-002's canonical-`service` check.

#### 8.1.1 PR 1 harness and setup (PR 1 is based on `main` after #2838 and #2847; the plan's `file:line` refs stay on its declared baseline `4a591857b` and were re-checked against PR 0's head `292a5561b`)

- **Output seam**: `pkg/log.Options.Output io.Writer` (nil = stderr, production unchanged). The writer is registered as a zap sink under a unique `kubelog-writer://<id>` path, so test loggers go through the same `zap.Config.Build` call as production. The four loaders take the writer as a new last parameter (`loadGatewayConfig`, `loadRunConfig`, `loadNotificationConfig`, `loadStartupConfig`), `main`/`run()` pass nil. Seam commits first, behaviour unchanged (§5.4).
- **Shared checks**: `test/shared/logschema` holds the token-level duplicate-key detector (`DuplicateKeys`) and `CheckLine` (valid JSON object, no duplicate key, the five fields as non-empty strings, `service` = expected constant, `schema_version` = `"1"`, lowercase level, fixed-width UTC timestamp, no `ts`/`msg`). Every PR 1 schema spec runs `CheckLine` on every line it decodes.
- **`ctrl.SetLogger` once per process**: `loadGatewayConfig` and `loadStartupConfig` register their logger with controller-runtime, `loadNotificationConfig` registers NT's crzap logger. `cmd/gateway`, `cmd/notification` and `cmd/kubernautagent` call the loader once in a `TestMain` before `m.Run()`, with a shared buffer as the writer, and keep the loader's own output in a package variable for the spec. `TestMain` writes the temp config files with `os` calls and sets `KUBERNAUT_CONTROLLER_NAMESPACE` with `os.Setenv` (NT exits without it). The bootstrap logger passed in writes to stderr so a loader exit shows its reason. `cmd/gateway`, `cmd/datastorage` and `cmd/notification` get their first Ginkgo bootstrap (`suite_test.go`); `cmd/kubernautagent` already had one.
- **DS**: `loadRunConfig` doesn't call `ctrl.SetLogger`, so IT-DS-2820-001 calls it per spec with `GinkgoT().Setenv("CONFIG_PATH", …)` and temp DB/Redis secret files.
- **controller-runtime lines** (IT-GW/KA-2820-001): after `TestMain`, the spec writes a probe through `ctrl.Log.WithName(...)` and finds it in the shared buffer with the binary's `service` (KA's logger name `kubernautagent.controller-runtime.<name>`).
- **UT-LOG-2820-004** real lines: `audit.NewBufferedStore` with a stub `DataStorageClient` (external dependency) and a pkg/log logger on a buffer; `ownerchain.NewK8sOwnerResolver` over a controller-runtime fake client (Service → Pod → ReplicaSet → Deployment) at DEBUG, so the V(1) `depth`/`k8s_service` lines are written.
- **UT-KA-2820-002**: `NewInvestigateTool` with the existing `mockSessionManager`/`mockContextReconstructor`/`discoveryAutoMgr2439`/`workflowCatalog2439` fixtures, a resolver that returns an error, and the pkg/log logger passed through `WithAuditStore(audit.NopAuditStore{}, logger)`.
- **UT-AUTH-2820-001**: the middleware's `SecurityEventLogger` is a pkg/log logger on a buffer, so the spec decodes the production encoder's bytes and parses them back with `ParseSecurityEventRecord`.
- **§15.1 controls**: `logger_security_event_test.go`'s sampled control logger is built from `baseZapConfig` (sampler on) and also asserts a non-zero count; the KA/FMC/DS wiring tests' hosts are pkg/log loggers on their buffers, counting by `message`.
- **RED evidence**: every PR 1 spec above fails on the seam commits (old `ts`/`msg` keys, duplicate `level`/`service`/`error`, `kubernaut-agent`), with the duplicate-key failures shown separately on the encoder change alone, before the call-site cleanup. UT-AUTH-2820-001 fails to compile before the field rename and fails on the missing `request_id` key when compiled against the old field. UT-LOG-2820-007 checks the constants added on the seam commit, so it has no failing run of its own.

### 8.2 PR 2a — 7 controller-runtime mains

| ID | Tier | PR | Proves (real behaviour) | Emitted first | BR |
|----|------|----|-------------------------|---------------|----|
| UT-LOG-2820-020 | UT | 2a | controller-runtime zap options helper: shared encoder config, `service` + `schema_version`, atomicLevel gates output | the same DEBUG line after the level is lowered to DEBUG | BR-LOG-001, BR-LOG-002 |
| UT-LOG-2820-021 | UT | 2a | detector flags a caller-added reconcile key (`namespace`, `name`, `reconcileID`) on a helper-built logger | — | BR-LOG-004 |
| IT-AA-2820-001, IT-RO-2820-001, IT-NOT-2820-002, IT-WE-2820-001, IT-EM-2820-001, IT-AW-2820-001, IT-SP-2820-001 | IT | 2a | per main (sites #1–#7): logger from the production setup + the real config loader writes the schema with the binary's `cmd/` name, no `"msg":`/`"ts":`, no duplicate key; the reload callback gates DEBUG | each loader's "Log level configured" line | BR-LOG-001, BR-LOG-002 |
| IT-RO-2820-002 | IT | 2a | real RO controllers: no duplicate `name` (`reconcile_loop.go:293`) or `namespace` (`remediation_approval_request.go:175`) | "Initializing new RemediationRequest" and "Emitting approval decision audit event" | BR-LOG-004 |
| IT-EM-2820-002 | IT | 2a | real EM controller: no duplicate `namespace` (`reconciler.go:214`) | "Failed to record EA cancellation request" with the `ea` key | BR-LOG-004 |

authwebhook's `service` pair (`cmd/authwebhook/main.go:183`) sits outside the setup the IT drives; it's dropped in PR 2a and guarded by E2E-FP-2820-002. Harness and setup details (suites, fault injection, env, logger install) are planned in that PR's own test-plan update.

### 8.2.1 PR 2a wiring and status

PR 2a implements sites 1–7 with setupControllerLogger and pkg/log.NewControllerLogger. Controller lines use the shared encoder and retain Kubernetes object metadata. PR 2b covers the independent audit loggers.

UT-LOG-2820-020/021 and all seven command tests passed after failing with legacy keys. The RO and EM integration suites passed in #2873 CI with DataStorage.

TestMain installs each command logger once before any test can fulfill the controller-runtime root. The command specs load temporary INFO configs with KUBERNAUT_CONTROLLER_NAMESPACE set. Notification reuses IT-NOT-2820-001 and its “Configuration loaded successfully (ADR-030)” line. Each spec checks the INFO probe, suppressed V(1), then V(1) after the real watcher callback parses DEBUG. The shared checker decodes each record and rejects legacy and duplicate keys.

RO and EM replace both synchronized suite installs with a once-per-process production logger. The spec capture runs alongside GinkgoWriter. RO creates an RR and approves a RAR. EM injects one failed status update as the assessment enters Cancelling. Both require the manager's reconcileID and object identity before accepting the target lines. Run the two manager specs with the suites' DataStorage and envtest infrastructure.

### 8.3 PR 2b — audit stores, FMC, apifrontend

| ID | Tier | PR | Proves (real behaviour) | Emitted first | BR |
|----|------|----|-------------------------|---------------|----|
| IT-RO-2820-003, IT-NOT-2820-003, IT-EM-2820-003 | IT | 2b | audit-store loggers from `buildAuditStore` write an ISO `timestamp` (not epoch) and the five fields with the binary's name, no `"msg":`/`"ts":` | "Audit store initialized" | BR-LOG-001 |
| IT-FMC-2820-001 | IT | 2b | FMC host logger writes the schema with `service` = `fleetmetadatacache`, no `"msg":`/`"ts":`; IT-FMC-2694-001 still routes security events off it | the “host ready” line from newHostLogger | BR-LOG-001 |
| IT-AF-2820-001 | IT | 2b | `setupConfigAndLogger` lines, controller-runtime lines and the config-error bootstrap line write the schema with `service` = `apifrontend`, no `"msg":`/`"ts":` | config load, defaults and invalid level errors and the DEBUG controller probe | BR-LOG-001 |
| UT-LOG-2820-022 | UT | 2b | A missing sink parent triggers one JSONL diagnostic on stderr and a no-op logger in production and development | "failed to initialize logger" | BR-LOG-001, BR-LOG-004 |
| IT-AF-2820-002 | IT | 2b | A changed level on the watcher’s first read is rejected without disabling monitoring or changing the startup level | config.rejected followed by config.reloaded on a later valid edit | BR-LOG-002 |
| UT-AF-2820-002 | UT | 2b | The AF callback rejects a changed level without mutating the startup config and validates defaulted candidates | restart-required error | BR-LOG-002 |
| UT-AF-2820-001 | UT | 2b | AF's `level` duplicate (`pkg/apifrontend/ka/mcp_sdk_client.go:313`) is gone (built on CHAR-AF-1532-014) | "first event received from KA" | BR-LOG-004 |
| UT-MG-2820-001 | UT (bats) | 2b | `sanitize-all.sh` masks the forms it handles in JSON lines and keeps them valid JSON (#2835 criterion 4); the JSON-key password gap (`"password":"…"`) is to be fixed outside #2820, by [#2839](https://github.com/jordigilh/kubernaut/issues/2839) | — | BR-PLATFORM-001.9 |
| E2E-AF-1274-001, E2E-AF-1273-001 | E2E | 2b | kept green as regression guards only | — | — |

Setup details are in §8.3.1.

Issue [#2835](https://github.com/jordigilh/kubernaut/issues/2835) is PR 2's acceptance checklist, checked against the PR 2a/2b diffs by an independent reviewer. §8.2/§8.3 cover criteria 1, 2, 4 and 7, §14 covers 5, criterion 3 is §8.4, criterion 6 is §11.1. Two departures:

- **Criterion 1** names IT-AF-1273-003 as the wiring pattern. This plan drives the production setup instead, because that test builds its own `zap.New` logger and only checks that `ctrl.SetLogger` accepts it (`test/integration/apifrontend/session_wiring_test.go:171-182`), so it can't fail when production wiring is wrong.
- **Criterion 4** reads apifrontend's key flip as PR 1's change to `pkg/apifrontend/logging/logging.go:23-26`. That constructor has no production caller, so AF flips in PR 2b with its real loggers (§4.3).

### 8.3.1 PR 2b wiring and status

PR 2b implements sites 19–26 with pkg/log and removes unused constructor 27. The audit source stays in audit_service. APIFrontend rejects invalid levels at startup. Changing the effective `logging.level` on reload requires a restart and triggers a config rejection.

The audit specs build and close real buffered stores. FMC exercises the host factory separately from IT-FMC-2694-001. APIFrontend installs its controller logger in TestMain with a temporary config and checks missing config, missing key file and invalid level startup errors. UT-AF-2820-001 drives the dedicated MCP connection. UT-MG-2820-001 passes JSON records through the existing .log sanitizer and parses the result. The password rule stays with #2839.

### 8.4 atomicLevel hot-reload: existing tests to re-verify in PR 2 (#2835 criterion 3)

No integration test on `4a591857b` proves that a log-level hot-reload gates log output for any service. The existing coverage, all of which must stay green in PR 2a/2b:

| Test | File | What it covers |
|------|------|----------------|
| UT-CFG-875-001..005, UT-CFG-875-007 | `internal/config/logging_test.go` | `LoggingConfig` level mapping, `NewAtomicLevel`, `ParseAndSetLevel` (the helper every reload callback calls) |
| UT-KA-875-001..006 | `internal/kubernautagent/config/logging_test.go` | KA level parsing and `ZapLevel` |
| `TestLoadWorkflowExecutionConfig_AppliesLogLevelAndValidates` | `cmd/workflowexecution/main_helpers_test.go:77` | WE startup applies the configured level to atomicLevel |
| `TestLoadEffectivenessMonitorConfig_AppliesLogLevel` | `cmd/effectivenessmonitor/main_helpers_test.go:74` | EM startup applies the configured level |
| UT-AF-2820-002 | `cmd/apifrontend/reload_test.go` | Real callback replaces the test-local level check. Changed levels require restart, case-only edits are accepted and an omitted level defaults to INFO. |
| "emits gateway.config.reloaded for the log_level component" | `pkg/gateway/config_reload_audit_test.go:100` | gateway reload audit event for log level |
| UT-AF-LOG-002 | `pkg/apifrontend/logging/logging_test.go:29` | AF `NewLogger` honours an AtomicLevel. Deleted with `NewLogger` in PR 2b, no successor: AF does not retain the level for reload |
| UT-LOG-2694-003 | `pkg/log/logger_security_event_test.go:146` | security_event logger ignores host hot-reload |

### 8.5 PR 3 — correlation_id = RR name (3a RO/SP/AA/AW → 3b WE/NT/EM/AF ∥ 3c GW/KA/DS)

| ID | Tier | PR | Proves (real behaviour) | Emitted first | BR |
|----|------|----|-------------------------|---------------|----|
| UT-LOG-2820-060 | UT | 3a | nested helper calls keep the first non-empty `correlation_id` and `request_id` exactly once per context branch | the line written with an empty RR name | BR-LOG-003 |
| UT-LOG-2820-061 | UT | 3a | passing `correlation_id` again on an enriched ctx logger is caught by the detector | — | BR-LOG-004 |
| UT-RO-2820-010 | UT | 3a | RR and RAR reconcile lines carry the RR name once; `correlationID` keys gone | the RR/RAR reconcile lines | BR-LOG-003 |
| UT-SP-2820-010 | UT | 3a | SP reconcile lines and converted helpers carry `spec.remediationRequestRef.name` | — | BR-LOG-003 |
| UT-AA-2820-010 | UT | 3a | AA lines incl. `reconcileParentCancellation` carry the RR name; stored `Log` unused on the reconcile path | the AA reconcile lines | BR-LOG-003 |
| UT-AW-2820-010 | UT | 3a | AW admissions for RR/RAR/WE/NR-with-ref and verified AgentSession carry the RR name. Failed AgentSession lookups and catalog lines omit it. Failed AgentSession audit writes use the admission UID. | the catalog-object admission line | BR-LOG-003 |
| UT-WE-2820-010 | UT | 3b | WE reconcile, cancellation and status-marking lines carry the RR name | — | BR-LOG-003 |
| UT-NOT-2820-010 | UT | 3b | NR with an RR ref: reconcile and delivery lines carry it; standalone NR: no `correlation_id` | the standalone NR's reconcile lines | BR-LOG-003 |
| UT-EM-2820-010 | UT | 3b | EA lines incl. the watchdog after a terminal RR and the orphan stop carry `spec.correlationID`; `correlationID` keys gone | the cancellation Error line (`cancellation.go:68`/`:80`/`:91`) | BR-LOG-003 |
| UT-AF-2820-010 | UT | 3b | the three stored-logger reconcilers (§11.3) write the session's RR name | — | BR-LOG-003 |
| UT-GW-2820-010 | UT | 3c | Gateway `RequestIDMiddleware` in `pkg/gateway/middleware/request_id.go` will call `kubelog.WithRequestID` in place of its direct `request_id` field. Pre-RR lines carry `request_id` only, after RR creation or a dedup hit, `correlation_id` + `request_id` | the pre-RR lines | BR-LOG-003 |
| UT-KA-2820-010 | UT | 3c | investigation lines carry `RemediationID`; explicit `correlation_id`/`correlationID` args dropped on converted calls | the converted investigation lines | BR-LOG-003 |
| UT-DS-2820-010 | UT | 3c | a batch over k distinct ids writes exactly k lines, each with the event's audit `correlation_id` verbatim, its `event_categories` and the `event_ids` stored for it; the DLQ fallback/retry lines carry `event_id` and `correlation_id` | — | BR-LOG-003 |
| UT-DS-2820-011 | UT | 3c | effectiveness, reconstruction and legal-hold lines carry the requested `correlation_id` | — | BR-LOG-003 |
| IT-RO-2820-010, IT-SP-2820-010, IT-AA-2820-010, IT-AW-2820-010 | IT | 3a | per-hop: with the production logger, two RRs driven through the service; lines selected by exact RR/child identity fields carry their own RR name once, without `correlationID` or `parentRRName`. RO uses overlapping names to catch substring matches. The rest are §4.4 NULL categories | the selected lines | BR-LOG-003, BR-AUDIT-005 |
| IT-WE-2820-010, IT-NOT-2820-010, IT-EM-2820-010, IT-AF-2820-010 | IT | 3b | same; IT-NOT-2820-010 also shows controller-runtime's "Reconciler error" line has no `correlation_id` | IT-NOT-2820-010: "Reconciler error" with the NR name; others: the selected lines | BR-LOG-003, BR-AUDIT-005 |
| IT-GW-2820-010, IT-KA-2820-010, IT-DS-2820-010 | IT | 3c | same; DS through real BufferedStore batches into the DS IT Postgres, lines selected by the `event_id`s the test reads back from the audit query API, not by `correlation_id` | the selected lines | BR-LOG-003, BR-AUDIT-005 |

**PR 3 CC7.2 gate**: scoped to RO/SP/AA in PR 3a (their per-hop ITs) because the other services still write NULL correlation during the waves. The audit-channel reconstruction tests stay green in every PR 3 wave (DD Validation §3): `test/integration/datastorage/full_reconstruction_integration_test.go` (BR-AUDIT-005 v2.0), `test/integration/datastorage/reconstruction_integration_test.go`, `test/e2e/datastorage/21_reconstruction_api_test.go`. The full log-channel CC7.2 reconstruction is E2E-FP-2820-001 in PR 4.

#### 8.5.1 PR 3a harness and boundaries (base `ebdbabd`)

Use `pkg/log.NewControllerLogger` and the existing per-spec capture.
For each service require a known application message for each of two
independent object names. Select records by the object's or parent's name,
including nested fields. Ignore `correlation_id` during selection. Reject
duplicate keys on the original JSON and check each selected line against
its own RR. Framework errors and child lookups before a parent is known
remain untagged.

| Suite under `test/integration/` | Input and observable result |
|---|---|
| remediationorchestrator/approvalsafety | Persist two RRs in envtest and invoke the same reconciler. Require each initialization message and the Pending status on both objects. UT-RO-2820-010 also checks RAR approval, audit identity and EA creation. |
| signalprocessing | Two RRs with controller-owned signals and target pods. Require owner-chain and policy records after enrichment. |
| aianalysis | Run two investigations in the audit flow suite. Wait for the manager cache to see each RR UID before creating its AIAnalysis. Check AgentSession creation, response processing and completion logs against each parent. Query DataStorage for the submit and completion events and match each RR to its AIAnalysis resource ID. |
| authwebhook | Two AgentSession CREATE admissions with distinct parent lookups. UT-AW-2820-010 covers the production NR DELETE handler, including standalone notifications, and checks both catalog controls. |

The shared helpers short-circuit empty input. They rely on callers to set
each key once. Unit tests inspect real encoded lines including a deliberate
duplicate. Per-event audit echoes retain the event's correlation ID.
PRs 3b and 3c add their own harness details.

### 8.6 PR 4 — collection, conformance, join

| ID | Tier | PR | Proves (real behaviour) | Emitted first | BR |
|----|------|----|-------------------------|---------------|----|
| UT-MG-2820-010 | UT (bats) | 4 | sanitizer covers `*.jsonl`, lines stay valid JSON (commit before the collector); JSON-key secrets are #2839's rule, not re-tested here | — | BR-LOG-011, BR-PLATFORM-001.9 |
| UT-MG-2820-011 | UT (bats) | 4 | sanitizer failure ships no `.jsonl` and no `.nonjson.log`; a successful archive has no `*.jsonl.pre-sanitize` or `*.nonjson.log.pre-sanitize`, and the archived `<service>.nonjson.log` has a fixture password masked | the masked secrets in both files and their `Sanitized:` lines | BR-LOG-011 |
| UT-MG-2820-012 | UT (bats) | 4 | collector writes `<service>.jsonl` (prefix stripped, service container only), non-JSON to `<service>.nonjson.log` with a count | the non-JSON fixture line in `<service>.nonjson.log` | BR-LOG-009, BR-PLATFORM-001.3 |
| UT-MG-2820-013 | UT (bats) | 4 | security_event lines stay in `<service>.jsonl` with their AU-2 fields (contributor decision, §4.3) | — | BR-SECURITY-016 |
| UT-MG-2820-014 | UT (bats) | 4 | KA console output fails the recipe instead of being split out | — | BR-LOG-001 |
| UT-MG-2820-015 | UT (bats) | 4 | files routed by the line's `service` field, not pod labels | a fixture line whose pod label differs from its `service` | BR-LOG-004 |
| UT-MG-2820-016 | UT (bats) | 4 | sanitizer writes a `Scanned:` report line for every file (today only changed files, `sanitize-all.sh:153-161`) | — | BR-LOG-011 |
| E2E-FP-2820-001 | E2E | 4 | log-channel CC7.2: after one remediation the spec collects logs itself (the suite runs must-gather only on failure, `test/e2e/fullpipeline/suite_test.go:399`); `service` + `correlation_id` = RR name returns all 9 journey services in timestamp order (DS only via non-`apifrontend` write-path lines); expected RR-scoped lines are selected independently of the RR name and of `correlation_id`, then each must carry `correlation_id` = RR name: controller lines by the reconcile logger's `controllerKind` + `name` of this RR's child objects read from the cluster (e.g. WE `we-<rr>`, `pkg/remediationorchestrator/creator/workflowexecution.go:213`, so a bare "Reconciling Pending phase" line is caught), minus the lines §4.4 keeps NULL (controller-runtime's own "Reconciler error", not-found fetch); gateway lines by the `request_id` of an ingest POST the spec sends itself (`X-Request-ID` response header, `pkg/gateway/middleware/request_id.go:76`), minus the pre-RR lines §4.4 keeps NULL ("Incoming request" at `:103`, `ProcessSignal` lines before the RR is created); KA lines by a fixed list of journey messages the PR 4 spec names, inside this AIAnalysis's start-to-completion window with the spec marked `Serial`; DS write-path lines by the `event_id`s of this RR's audit events, read from the DS audit query API (`event_id` on single-event lines, `pkg/datastorage/server/audit_events_handler.go:264`, `event_ids` on the per-correlation batch line); every returned `event_id` must be named by at least one selected line (logs collected after the API read, the spec pages the query, default `limit` 100, `audit_events_handler.go:468`); a whole-value grep for the RR name stays as an extra check | the selected lines (non-empty per journey service) | BR-OPS-008, BR-AUDIT-005 |
| E2E-FP-2820-002 | E2E | 4 | over the service containers: 0 NULL mandatory fields, 0 duplicate keys, 0 `ts`/`msg`, every `service` one of the 12 canonical names, a `Scanned:` line per `.jsonl` | a line from each service container the run deploys (11 in fullpipeline; FMC only runs with fleet on, `test/infrastructure/fullpipeline_e2e.go:688`, and is covered by IT-FMC-2820-001) | BR-LOG-004, BR-LOG-011 |
| E2E-FP-2820-003 | E2E (manual, attached) | 4 | DuckDB 2.0.1 pre-query + RR join on E2E-FP-2820-001's `.jsonl`, output attached to PR 4, no CI gate (owner Q3) | — | BR-OPS-008 |

PR 4 also links passing runs of the must-gather bats suite and contract checks, since neither is a required check. Harness and setup details (suites, fault injection, env, logger install) are planned in that PR's own test-plan update.

### 8.7 PR 5 — docs sweep

Docs only (stale `ts`/`msg` examples, DD list + DD-014 and the other docs found in PR 0), no tests.

### Tier Skip Rationale

- **E2E per service**: not added. Per-main wiring ITs + per-hop ITs prove each service, E2E-FP-2820-001/002 prove the journey.

---

## 9. Test Cases

Given/When/Then detail for the P0 rows is written in each PR's own test-plan update, against that PR's base.

### 9.1 PR 1

**IT-GW-2820-001** (BR-LOG-001, BR-LOG-004, P0, Integration, `cmd/gateway/log_schema_2820_test.go`)

1. **Given**: `TestMain` wrote a temp config (`logging.level: INFO`) and called `loadGatewayConfig` once with a shared buffer as the logger's writer.
2. **When**: the spec reads the loader's output, then writes one line through `ctrl.Log.WithName("it-gw-2820")`.
3. **Then**: "Log level configured from config file" is present with `log_level` (emitted first), every loader line passes `CheckLine` with `service` = `gateway`, the output has no `"msg":`/`"ts":`, and the controller-runtime probe line is in the buffer with `logger` = `gateway.it-gw-2820` and the schema.

**IT-DS-2820-001** (BR-LOG-001, BR-LOG-004, P0, Integration, `cmd/datastorage/log_schema_2820_test.go`)

1. **Given**: a temp DS config with DB/Redis secret files, `CONFIG_PATH` set for the spec.
2. **When**: `loadRunConfig` runs with a buffer as the writer.
3. **Then**: "Configuration loaded successfully (ADR-030)" is present (emitted first), every line passes `CheckLine` with `service` = `datastorage` (no second `service` from the old `"service","data-storage"` pair), no `"msg":`/`"ts":`.

**IT-NOT-2820-001** (BR-LOG-001, BR-LOG-004, P0, Integration, `cmd/notification/log_schema_2820_test.go`)

1. **Given**: `TestMain` set `KUBERNAUT_CONTROLLER_NAMESPACE`, wrote a temp config and called `loadNotificationConfig` once with a shared buffer.
2. **When**: the spec reads the service-line logger's output.
3. **Then**: "Configuration loaded successfully (ADR-030)" is present (emitted first), every line passes `CheckLine` with `service` = `notification`, no `"msg":`/`"ts":`. NT's controller-runtime lines (site #3) are PR 2a and not checked.

**IT-KA-2820-001** (BR-LOG-001, BR-LOG-004, P0, Integration, `cmd/kubernautagent/log_schema_2820_test.go`)

1. **Given**: `TestMain` wrote a temp config (`format: json`, a placeholder provider) and llm-runtime file (model, endpoint; never dialled) and called `loadStartupConfig` once with a shared buffer.
2. **When**: the spec reads the loader's output, then writes one line through `ctrl.Log.WithName("it-ka-2820")`.
3. **Then**: "logging configured" is present with `log_level` and `format` (emitted first), every loader line passes `CheckLine` with `service` = `kubernautagent`, the output has no `"msg":`/`"ts":` and no `kubernaut-agent`, and the probe line has `logger` = `kubernautagent.controller-runtime.it-ka-2820` and the schema.
4. **Console spec**: a second spec writes a `format: console` config and calls `loadStartupConfig` with its own buffer (its `ctrl.SetLogger` call is a no-op after `TestMain`). The "logging configured" line is present (emitted first), is not JSON, and carries `kubernautagent` as the logger name and `"service": "kubernautagent"` in its context. Deleting the `Development: cfg.Runtime.Logging.IsConsoleFormat()` mapping in `loadStartupConfig` makes it fail.

**IT-AUTH-2664-055** (updated): the gateway security_event `record().RequestID` equals the `X-Request-ID` returned to the client; its title says `request_id`.

PR 1 unit rows (all P0, real encoder output):

| ID | Given | When | Then |
|----|-------|------|------|
| UT-LOG-2820-001 | `NewLoggerWithAtomicLevel` with `ServiceGateway` on a buffer | one Info and one Error line | both decode with `timestamp`, lowercase `level`, `service`, `message`, `schema_version` = `"1"`; no `ts`/`msg` |
| UT-LOG-2820-002 | the shared encoder config | encode UTC, +05:30, -08:00 times incl. trailing zeros; then 1000 real lines | fixed-width `YYYY-MM-DDThh:mm:ss.NNNNNNNNNZ`, UTC; byte order = time order |
| UT-LOG-2820-003 | a `ServiceNotification` logger | log through `WithName` chains and `WithValues` | `service` stays `notification`, names stay in `logger` |
| UT-LOG-2820-004 | detector inputs; a real `BufferedStore` and owner-chain resolver on pkg/log loggers | detector on clean/duplicate/nested/non-JSON lines; store construction; Service → Deployment resolution at DEBUG | detector finds exactly the repeats; "Audit store initialized" and the resolver lines (emitted first) pass `CheckLine` |
| UT-LOG-2820-005 | `buildSecurityEventLogger` with `ServiceDataStorage` on a file | 250 `security_event` lines | 250 lines by `message`, each passes `CheckLine`, level fixed at Info |
| UT-LOG-2820-006 | pkg/log loggers with `Development: true` and `false` on buffers | one line each | console line is not JSON; JSON line passes `CheckLine` |
| UT-LOG-2820-007 | `os.ReadDir("cmd")` minus `must-gather` | compare | equals `CanonicalServiceNames()` |
| UT-LOG-2820-008 | a logger per GW/DS/NT/KA constant | one line each | each passes `CheckLine` with its constant |
| UT-AUTH-2820-001 | middleware with a pkg/log `SecurityEventLogger` on a buffer | authorized request with `X-Request-ID`; then via chi `RequestID` without the header | the security_event line (emitted first) has `request_id`, no `correlation_id`; `ParseSecurityEventRecord(...).RequestID` matches |
| UT-KA-2820-001 | `WithMCPLogger` over a `ServiceKubernautAgent` logger on a buffer; for the SDK spec, `NewMCPServer` with it, connected to a go-sdk client over `NewInMemoryTransports` | Info and Error (with `error` attribute) through `opts.Logger`; the client sends `SetLoggingLevel(debug)`; a record with every reserved key, one via `With`, one in a named group, three with empty-key groups (inline, `LogValuer`, `With`) | each line (emitted first) passes `CheckLine`, one `error` key; "client log level set" keeps `level` = `info` and carries `mcp_log_level` = `debug`; reserved keys come out `mcp_`-prefixed, also inside empty-key groups and an empty-key `LogValuer` group (zapr inlines those at the top level) and via `With`; named groups stay nested |
| UT-KA-2820-002 | `discover_workflows` with a failing `SignalContextResolver`, logger via `WithAuditStore` | `Handle` | "signal context resolution failed" (emitted first) has one `error` key and passes `CheckLine` |

### 9.2 Example for PR 2a

For the PR 2a per-main ITs:

**IT-RO-2820-001** (BR-LOG-001, BR-LOG-002, P0, Integration)

1. **Given**: RO's extracted logging setup installed once with a buffer sink, at INFO.
2. **When**: `loadRemediationOrchestratorConfig` runs on a temp config, an info and a debug line go through `ctrl.Log.WithName("controllers")`, then the returned reload callback gets `logging.level: DEBUG` and the debug line is written again.
3. **Then**: the loader's "Log level configured" line is present and every line decodes with the five fields, `service` = `remediationorchestrator`, no `"msg":`/`"ts":`, no duplicate key; the first debug line is absent, the second present. RED on the seam commit, GREEN after the switch to the helper.

---

## 10. Environmental Needs

Ginkgo/Gomega for UT/IT/E2E, bats for must-gather (`cmd/must-gather/test/`), envtest or containers for IT (no mocks, [No-Mocks Policy](../INTEGRATION_E2E_NO_MOCKS_POLICY.md)), Kind + podman for `make test-e2e-fullpipeline`, python DuckDB 2.0.1 for the attached run.

DuckDB 2.0.1 behaviour this plan relies on (checked with python duckdb 2.0.1 on pinned-column `read_json`): a duplicate key in one object fails the whole read; `ignore_errors=true` reads it and keeps the first value; a non-JSON line fails a strict read; with `ignore_errors=true` it becomes an all-NULL row, and if it's the first line the read still fails unless `format='newline_delimited'` is set; a 9-digit-fraction `Z` timestamp reads into `TIMESTAMPTZ`.

---

## 11. Dependencies & Schedule

### 11.1 Blocking Dependencies and order

```text
PR 0 ─► PR 1 ─┬─► PR 2a ─┬─► PR 3a ─┬─► PR 3b ─┐
              │          │          └─► PR 3c ─┼─► PR 4
              └─► PR 2b ─┴──────────────────────┘
PR 5 after PR 1 + PR 2a + PR 2b, in parallel with PR 3/4
```

| PR | Needs merged | Why |
|----|--------------|-----|
| 1 | 0 | plan approval gate (AGENTS.md Step 4) |
| 2a | 1 | the new keys only exist after the shared encoder flip (#2835 criterion 6, hard) |
| 2b | 1 | same, parallel with 2a |
| 3a | 1, 2a | helper lives in pkg/log, RO/SP/AA/AW mains are touched by 2a and their per-hop ITs assert the full schema |
| 3b | 3a (+ 2b for AF) | shared correlation helper from 3a |
| 3c | 3a | same, parallel with 3b |
| 4 | 2a, 2b, 3a, 3b, 3c | fullpipeline deploys AF (and FMC with fleet on), so their old keys would fail the pre-query, and the join needs all 9 services stamping |
| 5 | 1, 2a, 2b | the docs describe the shipped keys |

### 11.2 Timeline (replaces the issue's 2–4 day estimate)

| PR | Size | Working days (est.) |
|----|------|---------------------|
| 0 | docs | 1 + review |
| 1 | M | 3–4 |
| 2a | M | 3 |
| 2b | S/M | 2 (parallel with 2a) |
| 3a | M/L | 4–5 |
| 3b | M | 3–4 |
| 3c | M/L | 4–5 (parallel with 3b) |
| 4 | M | 4–5 incl. the attached DuckDB run |
| 5 | S | 1–2 (parallel) |

About 25–31 working days of effort for one contributor across 9 PRs (sum of the rows). Parallel PRs mostly save review wait, not effort. The critical path (0 → 1 → 2a → 3a → 3c → 4) alone is 19–23 working days. With a day or two of review per PR that's roughly 6–7 calendar weeks. PR 3 is the bulk (stored-logger conversion, §11.3).

### 11.3 Stored-logger targets for PR 3 (owner list, checked on `4a591857b`)

| Owner's ref | Line on `4a591857b` | What's there | PR |
|-------------|---------------------|--------------|----|
| `internal/controller/apifrontend/agentsession_close.go:105` | `:105` | `logger logr.Logger` field of `AgentSessionTerminalCloseReconciler` | 3b |
| `internal/controller/apifrontend/ttl.go:35` | `:36` | `logger` field of `SessionCleanupReconciler` | 3b |
| `internal/controller/apifrontend/lease_sync.go:43` | `:44` | `logger` field of `LeaseSyncReconciler` | 3b |
| `internal/controller/aianalysis/aianalysis_controller.go:86` | `:87` | `Log logr.Logger` field, used at Reconcile entry (`:163`) and `:526` | 3a |
| `internal/controller/effectivenessmonitor/cancellation.go:26` | `:27` | `logger logr.Logger` parameter of `reconcileParentCancellation` (passed from `reconciler.go:219`) | 3b |
| `internal/controller/aianalysis/cancellation.go:25` | `:26` | `logger logr.Logger` parameter of `reconcileParentCancellation` (passed from `aianalysis_controller.go:173`) | 3a |
| `pkg/remediationorchestrator/helpers/logging.go:61` | `:61` | `WithMethodLogging` derives from `log.FromContext(ctx)`, not a stored logger. It picks up `correlation_id` once RO stores the enriched logger in ctx, and has no production caller today | 3a (no conversion, covered by UT-RO-2820-010 if a caller is added) |

All seven paths exist. Five of the owner's line numbers point at the line just above the logger field or parameter (`retentionTTL`, `client`, `Recorder`, `ea`, `analysis`), the second column has the exact line. The last entry is a ctx-derived helper rather than a stored logger.

---

## 12. Test Deliverables

This plan, the Ginkgo UT/IT/E2E specs and bats specs listed in §8, the DuckDB queries under `scripts/`, and the attached DuckDB run on PR 4.

## 13. Execution

Per-PR commands go in each PR's test-plan update (`make test`, `make test-integration-<service>`, `bats cmd/must-gather/test/…`, `make test-e2e-fullpipeline`).

PR 3a

```bash
go test -race ./pkg/log ./test/shared/logschema ./test/shared/controllerlogs \
  ./internal/controller/{remediationorchestrator,signalprocessing,aianalysis} \
  ./pkg/remediationorchestrator/{creator,routing} ./pkg/authwebhook \
  ./pkg/signalprocessing/... ./pkg/aianalysis/...
# Set KUBEBUILDER_ASSETS for standalone RO and AA retry coverage. IT-AA-2820-010 runs in the full AA suite below.
go test -count=1 ./test/integration/remediationorchestrator/approvalsafety ./test/integration/aianalysis/capacityretry
# Full integration infrastructure and audit regression checks
make test-integration-remediationorchestrator test-integration-signalprocessing
make test-integration-aianalysis test-integration-authwebhook
make test-integration-datastorage test-e2e-datastorage
```

PR 2a

```bash
go test ./pkg/log ./cmd/aianalysis ./cmd/remediationorchestrator ./cmd/notification ./cmd/workflowexecution ./cmd/effectivenessmonitor ./cmd/authwebhook ./cmd/signalprocessing -ginkgo.focus=2820
make test-integration-remediationorchestrator
make test-integration-effectivenessmonitor
```

PR 2b

```bash
go test ./cmd/remediationorchestrator ./cmd/notification ./cmd/effectivenessmonitor ./cmd/fleetmetadatacache ./cmd/apifrontend ./pkg/apifrontend/ka ./pkg/apifrontend/logging
bats cmd/must-gather/test/test_sanitize.bats
```

PR 1 (no envtest, Postgres or Redis needed: the four ITs drive the config loaders only):

```bash
go test ./pkg/log/... ./test/shared/logschema/... ./pkg/shared/auth/... ./pkg/audit/... ./pkg/shared/k8s/ownerchain/... \
  ./cmd/gateway/... ./cmd/datastorage/... ./cmd/notification/... ./cmd/kubernautagent/... ./cmd/fleetmetadatacache/... \
  ./internal/kubernautagent/mcp/... ./pkg/gateway/... ./pkg/datastorage/server/...
go test ./pkg/log/... ./test/shared/logschema/... ./pkg/shared/auth/... ./cmd/gateway/... ./cmd/datastorage/... \
  ./cmd/notification/... ./cmd/kubernautagent/... ./internal/kubernautagent/mcp/... -ginkgo.focus="2820"
```

---

## 14. Wiring Verification (Wiring Manifest)

| Component | Production Entry Point | Wiring Code Location | IT Test ID |
|-----------|------------------------|----------------------|------------|
| Shared encoder config (keys, `service`, `schema_version`, time encoder) | GW, DS, NT, KA mains | `pkg/log/logger.go` `baseZapConfig` | IT-GW-2820-001, IT-DS-2820-001, IT-NOT-2820-001, IT-KA-2820-001 |
| Security-event envelope | `NewSecurityEventLogger` at the 4 sites (§6.3 #28–#31) | `pkg/log/logger.go` `buildSecurityEventLogger` | IT-DS-2694-001, IT-KA-2694-001, IT-FMC-2694-001 prove the production routing onto the dedicated logger only (they check the host buffer, the dedicated logger writes to stderr). The envelope keys are proven by UT-LOG-2820-005. IT-AUTH-2664-055 is not wiring proof here: its host is a logr capture sink (`pkg/gateway/auth_security_event_wiring_test.go:177`), which `NewSecurityEventLogger` returns unchanged (`pkg/log/logger.go:341-343`) |
| security_event `request_id` | auth middleware in GW/DS/KA/FMC | `pkg/shared/auth/middleware.go` `SecurityEventRecord`, `logFields` | IT-AUTH-2664-055 |
| Controller logger (2a implemented) | 7 mains (§6.3 #1–#7) | `pkg/log` helper called at each `ctrl.SetLogger` site | IT-AA-2820-001, IT-RO-2820-001, IT-NOT-2820-002, IT-WE-2820-001, IT-EM-2820-001, IT-AW-2820-001, IT-SP-2820-001 |
| Audit-store loggers (2b implemented) | RO/NT/EM `buildAuditStore` | `cmd/{remediationorchestrator,notification,effectivenessmonitor}/main.go` (§6.3 #19–#21) | IT-RO-2820-003, IT-NOT-2820-003, IT-EM-2820-003 |
| FMC host logger | `cmd/fleetmetadatacache/main.go` `run()` | newHostLogger | IT-FMC-2820-001 |
| apifrontend loggers | `cmd/apifrontend/main.go` `setupConfigAndLogger` | Bootstrap errors and ctrl.SetLogger in setupConfigAndLogger, using pkg/log for the startup logger | IT-AF-2820-001 |
| RR and HTTP request helpers (3a) | pkg/log | WithCorrelationID and WithRequestID in context.go | UT-LOG-2820-060/061 |
| RR and RAR (3a) | RO controller entry points | reconcile_loop.go and remediation_approval_request.go | IT-RO-2820-010, UT-RO-2820-010 |
| SignalProcessing (3a) | SP Reconcile | signalprocessing_controller.go after Get | IT-SP-2820-010 |
| AIAnalysis (3a) | AA Reconcile | aianalysis_controller.go after Get | IT-AA-2820-010 |
| Admission (3a) | authwebhook Handle methods | pkg/authwebhook handlers for RR, RAR, WE, AgentSession and NR | IT-AW-2820-010, UT-AW-2820-010 |
| Remaining correlation | each reconciler / handler entry (§4.4) | pkg/log helper per service | IT-WE/NOT/EM/AF-2820-010 (3b), IT-GW/KA/DS-2820-010 (3c) |
| DS per-correlation batch line | `/api/v1/audit/events/batch` handler | `pkg/datastorage/server/audit_events_batch_handler.go` `persistAuditEventsBatch` | IT-DS-2820-010 |
| must-gather `.jsonl` collector + sanitizer | must-gather image entrypoint | `cmd/must-gather/gather.sh`, `collectors/logs.sh`, `sanitizers/sanitize-all.sh` | E2E-FP-2820-001, E2E-FP-2820-002 (shell has no IT tier, bats UT-MG-2820-010..016 cover the logic) |

**CHECKPOINT W, PR 1**: the shared encoder config is built by `baseZapConfig`, which every pkg/log constructor and `buildSecurityEventLogger` call; production callers are the GW/DS/NT/KA mains (§6.3 #8–#18) and the 4 `NewSecurityEventLogger` sites (#28–#31), all passing the `pkg/log` service constants. IT-GW/DS/NOT/KA-2820-001 drive the production loaders and pass. `SecurityEventRecord.RequestID` is written by `emitSecurityEvent` in the shared middleware (GW/DS/KA/FMC); IT-AUTH-2664-055 passes. The new `Options.Output` field is a test seam with no production caller by design (nil = stderr). No deferred wiring.

---

## 15. Existing Tests Requiring Updates

### 15.1 DD blast-radius list (7 files) — what each one does in PR 1

| Test / Location | Current assertion | Effect of PR 1 | Required change |
|-----------------|-------------------|----------------|-----------------|
| `pkg/log/logger_security_event_test.go:46,56` (`countMessages`, `"msg":%q`) | counts security_event lines by `msg` | **breaks**: count drops to 0 | count by `message`. Its control logger (`:131`, `zap.NewProductionConfig()`) still writes `msg`, so `ctrlCount < burst` (`:142`) would pass with 0: the control must also count by `message` (built from the shared config with sampling on) |
| `cmd/fleetmetadatacache/auth_security_logger_wiring_test.go:107` (IT-FMC-2694-001) | host buffer has 0 `msg == security_event` lines | keeps passing and stays meaningful: it counts by `msg` on its own test-local host encoder (`:62-63`), where a misrouted event would still land under `msg`. That host encoder isn't the production one (§5.3) | switch the host to the shared config and count by `message` in the same commit |
| `cmd/kubernautagent/auth_security_logger_wiring_test.go:82` (IT-KA-2694-001) | same | same (`:57-58`) | same |
| `pkg/shared/auth/middleware_security_event_delivery_test.go:93` | captures by `msg` | unaffected by PR 1: host and dedicated loggers are both test-local (`:74-81`, `:164-165`, `:190-191`), pkg/log isn't used | none for PR 1 (UT-AUTH-2694-005's field list changes for Q2, §15.2) |
| `pkg/datastorage/server/auth_security_event_wiring_test.go:103` (IT-DS-2694-001) | same | same (`:55-56`) | same |
| `cmd/kubernautagent/routes_mcphandler_characterization_test.go:89` | parses `msg` | no change: logs through `funcr.NewJSON` (`:202`, `:218`), which always writes `msg` | none |
| `test/e2e/apifrontend/session_controller_wiring_test.go:87` (E2E-AF-1274-001) | `"msg":` OR `"level"` | no change: `"level"` still matches | none (regression guard only) |
| `test/e2e/gateway/16_structured_logging_test.go:182-197` | accepts `ts`/`time`/`timestamp` and `msg`/`message` | already compatible | none |

### 15.2 Q2 rename (PR 1)

| Test / Location | Current assertion | Required change |
|-----------------|-------------------|-----------------|
| IT-AUTH-2664-055, `pkg/gateway/auth_security_event_wiring_test.go:297/:304` | `record().CorrelationID == requestID` | `record().RequestID == requestID`, title says `request_id` |
| UT-AUTH-2664-012, `pkg/shared/auth/middleware_security_event_test.go:415`, `:421` | `CorrelationID == testCorrelationID` | `RequestID`, variable renamed |
| UT-AUTH-2664-013, `pkg/shared/auth/middleware_security_event_test.go:449` | `CorrelationID == contextRequestID` | `RequestID` |
| UT-AUTH-2694-005, `pkg/shared/auth/middleware_security_event_delivery_test.go:246` | field list contains `"correlation_id"` | `"request_id"` |

PR 1 applied every §15.1 and §15.2 row in the commit that needed it: §15.1 with the schema change, §15.2 with the field rename.

### 15.3 Other updates

| Test / Location | Change | PR |
|-----------------|--------|----|
| `pkg/apifrontend/logging/logging_test.go` UT-AF-LOG-001/002 | deleted with `NewLogger` | 2b |
| `pkg/apifrontend/logging/logging_test.go` UT-AF-LOG-003, -008..011 | rebased on a pkg/log logger (UT-AF-LOG-004 doesn't use `NewLogger`) | 2b |
| integration suites' dev-mode `logf.SetLogger` calls (`test/integration/<svc>/suite_test.go`: RO `:157`/`:286`, EM `:133`/`:219`, AA `:183`/`:472`, SP `:124`/`:286`, WE `:138`/`:228`, NT `:192`/`:282`, AF `:249`/`:578`, AW `:166`) | replaced by the production logger | 2a (RO, EM), 3a/3b/3c (others) |
| `test/integration/authwebhook/remediationapprovalrequest_test.go:176/178` | rebase with #2834, whichever lands first | 3a |

---

## 16. Changelog

| Version | Date | Changes |
|---------|------|---------|
| 1.0 | 2026-12-14 | Initial test plan (PR 0 of #2820). Per-test harness and setup detail is planned in each later PR's test-plan update |
| 1.1 | 2026-12-15 | PR 1: owner's PR 0 review nits (§4.3 `logFields()` cited at `:477`, WorkflowExecution is WE throughout, the JSON-key password sanitizer rule left to #2839 so UT-MG-2820-001/-010 no longer claim it); PR 1 duplicate-key renames recorded in §4.3; §8.1 status column and harness/setup (§8.1.1); §9.1 Given/When/Then for PR 1; §13 PR 1 commands; §14 CHECKPOINT W for PR 1; §7 statuses for the PR 1 IDs |
| 1.2a | 2026-12-17 | PR 2a — Controller schema, production loaders and reload callbacks. Manager specs need the full infrastructure. |
| 1.2b | 2026-12-18 | PR 2b — Audit, FMC and AF wiring, MCP event fields and sanitizer regression coverage. |
| 1.3a | 2026-12-20 | PR 3a — RR context, helper and per-hop coverage for RO, SP, AA and authwebhook. |
