# Audit Event Catalog

Authoritative reference for all structured audit events emitted by the kubernaut-apifrontend service.

**Source of truth:** `pkg/apifrontend/audit/audit.go` (EventType constants)
**Schema:** All events conform to the `audit.Event` struct:

```go
type Event struct {
    Timestamp     time.Time         `json:"timestamp"`
    Type          EventType         `json:"type"`
    CorrelationID string            `json:"correlation_id,omitempty"`
    RequestID     string            `json:"request_id,omitempty"`
    UserID        string            `json:"user_id,omitempty"`
    SourceIP      string            `json:"source_ip,omitempty"`
    Detail        map[string]string  `json:"detail,omitempty"`
    ErrorDetails  *audit.ErrorDetails `json:"error_details,omitempty"`
}
```

---

## Authentication & Authorization

| Event Type | Constant | NIST Control | Trigger | Detail Fields |
|-----------|----------|-------------|---------|---------------|
| `auth.success` | `EventAuthSuccess` | AU-2, AC-7 | JWT validated or TokenReview accepted | `issuer`, `groups` |
| `auth.failure` | `EventAuthFailure` | AU-2, AC-7 | JWT rejected or TokenReview denied | `reason` |
| `auth.access_denied` | `EventAuthAccessDenied` | AC-3, AC-6 | Tool call blocked by RBAC guard (consolidated from `rbac.denied` + `mcp.tool_denied`, Issue #1156) | `tool_name`, `user_role`, `endpoint`, `reason` |
| `jwt.delegation` | `EventJWTDelegation` | AC-3, AU-12 | Original JWT forwarded to downstream service (KA) | `target_service` |

**Emitted from:** `pkg/apifrontend/auth/middleware.go`, `pkg/apifrontend/agent/root.go` (RBAC guard), `pkg/apifrontend/handler/mcp_bridge.go`

---

## Tool Invocation

| Event Type | Constant | NIST Control | Trigger | Detail Fields |
|-----------|----------|-------------|---------|---------------|
| `tool.executed` | `EventToolExecuted` | AU-12, AU-2 | Any tool call completes (consolidated from `tool.invoked` + `mcp.tool_invoked`, Issue #1156) | `tool_name`, `tool_outcome` (`success`/`error`/`denied`), `session_id`, `execution_duration_ms`, `namespace` (if applicable), `error` (on failure), `error_code` (`invalid_input`, `stale_review` for approval denials, #2760) |
| `mcp.tool_failed` | `EventMCPToolFailed` | AU-12 | MCP tool/call request fails (panic, rate limit, throttle, error, marshal failure) | `tool_name`, `error` |
| `mcp.session_init` | `EventMCPSessionInit` | AU-12 | MCP `initialize` JSON-RPC request handled (first per session) | `mcp_session_id`, `protocol_version` |
| `workflow.discovery` | `EventWorkflowDiscovery` | AU-12 | `kubernaut_discover_workflows` tool returns workflow list | `rr_id`, `workflow_count` (Issue #1923: now persisted to DataStorage with `correlation_id` set to `rr_id`, not a synthetic UUID) |

**Emitted from:** `pkg/apifrontend/agent/root.go` (afterAudit callback), `pkg/apifrontend/handler/mcp.go`, `pkg/apifrontend/handler/mcp_bridge.go`, `pkg/apifrontend/tools/ka_interactive.go`

---

## Session Lifecycle

| Event Type | Constant | NIST Control | Trigger | Detail Fields |
|-----------|----------|-------------|---------|---------------|
| `session.created` | `EventSessionCreated` | AU-2, SC-4 | InvestigationSession CRD created | `session_id`, `user`, `rr_ref` |
| `session.deleted` | `EventSessionDeleted` | AU-2 | Session CRD deleted (user or TTL) | `session_id`, `reason` |
| `session.phase_changed` | `EventSessionPhaseChanged` | AU-2 | Session transitions state (e.g. active -> completed) | `session_id`, `from`, `to` |
| `session.completed` | `EventSessionCompleted` | AU-2 | Session reaches terminal phase (Completed/Failed/Cancelled) | `session_id`, `terminal_phase`, `total_duration_ms` |
| `session.auto_cancelled` | `EventSessionAutoCancelled` | AU-2 | Session cancelled due to inactivity timeout | `session_id`, `idle_duration` |
| `session.retention_deleted` | `EventSessionRetentionDeleted` | AU-2, SC-28 | Session deleted by retention policy (TTL controller) | `session_id`, `age` |

**Emitted from:** `pkg/apifrontend/session/statemachine.go`, `pkg/apifrontend/session/service.go`, `pkg/apifrontend/controller/ttl.go`

---

## Follow-Up Sessions (#2884, BR-INTERACTIVE-012)

The AF-managed terminal-remediation follow-up session class: every lifecycle
step and Q&A exchange of a constrained, read-only, ephemeral follow-up
session is audit-captured with actor attribution and rr_id correlation,
sanitized BEFORE the audit write (the #2839 lesson at the capture path) and
persisted to the unified audit store via the typed-payload registry
(SOC2 CC7.2: the transcript reconstructs from traces alone). All five types
carry `rr_id` (the parent event's correlation id); refusals are classified
as failure outcomes (AU-12).

| Event Type | Constant | NIST Control | Trigger | Detail Fields |
|-----------|----------|-------------|---------|---------------|
| `followup.session_started` | `EventFollowupSessionStarted` | AU-2, AU-3 | A follow-up session successfully initialized for a terminal rr_id (emitted only after a confirmed successful initialize — a typed failure that still assigned a session id emits nothing) | `rr_id`, `mcp_session_id`, `terminal_phase` |
| `followup.query_received` | `EventFollowupQueryReceived` | AU-2, AU-3 | A follow-up question received on a bound session | `rr_id`, `question` (sanitized), `mcp_session_id`, `followup_exchange_id` (#2899 amendment: per-exchange correlation id generated at question-acceptance time, pairs one query with at most one outcome) |
| `followup.answer_delivered` | `EventFollowupAnswerDelivered` | AU-2, AU-3 | An answer delivered from the as-of-terminal recorded context | `rr_id`, `question`, `answer` (sanitized), `context_as_of`, `mcp_session_id`, `followup_exchange_id` (#2899 amendment: copied verbatim from the paired `query_received`) |
| `followup.out_of_scope_refused` | `EventFollowupOutOfScopeRefused` | AU-12, AC-6, AU-3 | Any follow-up refusal: out-of-scope question (`out_of_scope`), initialize-gate rejection (`not_terminal`, `sar_denied`, `followup_unavailable`, `unauthenticated`, `missing_rr_id`), per-call SAR denial (`sar_denied`), expired lifetime cap (`lifetime_cap_expired`), session-ownership mismatch (`principal_mismatch`, for BOTH session classes — interactive rows carry an empty `rr_id`), rr_id binding mismatch (`rr_id_mismatch`), oversized question (`question_too_large`), claim conflict (`session_initializing`, `session_exists`) | `rr_id`, `reason`, `question` (when supplied), `mcp_session_id` + `bound_principal` (ownership refusals), `context_as_of` (model refusals after context assembly, round-4 AB2), `requested_rr_id` + `refusal_correlation` (round-4 AB1: gate refusals correlate under the namespaced request-scoped id `followup_init:<id>` — the unverified caller-supplied rr_id never receives denial rows; `rr_id_mismatch` rows correlate under the session's verified rr_id), `followup_exchange_id` (#2899 amendment: only when the refusal is the outcome of an accepted exchange; pre-acceptance refusals carry none — absence is legacy shape, never corruption) |
| `followup.session_disposed` | `EventFollowupSessionDisposed` | AU-2, BR-OPS-013 | Follow-up session torn down (client DELETE → `client_delete`, lifetime-cap reaper → `lifetime_cap`, un-hinted teardown → `unknown` — the honest default; single emission, first-writer-wins hints) | `rr_id`, `mcp_session_id`, `reason` |

**Emitted from:** `pkg/apifrontend/handler/mcp_followup.go` (dispatcher, EventStore wrapper), `pkg/apifrontend/tools/af_followup.go` (Q&A capture)
**Persistence:** typed payloads `ApifrontendFollowup*Payload` in `api/openapi/data-storage-v1.yaml`; builders in `pkg/apifrontend/audit/store_adapter.go`

### Console projection parity (#2899, AU-2/AU-3, CC7.2)

The `apifrontend.followup.*` typed payload columns survive the #2749 Console
correlation-scoped lifecycle read (`GET /api/v1/console/audit/lifecycle`) as
flat optional wire columns on each event — `question`, `answer`,
`context_as_of`, `mcp_session_id`, `terminal_phase`, `bound_principal`,
`requested_rr_id`, `refusal_correlation`, `followup_exchange_id` (the
refusal/disposal `reason` rides the existing `reason` column). The wire
contract still carries no raw `event_data` (AU-9/ASVS 7.x); extraction is
gated on the `apifrontend.followup.*` discriminator so payload keys never
leak across families, and every value is bounded (question/answer at 64 KiB
with an explicit truncation marker; metadata at 2 KiB).

`followup_exchange_id` semantics (#2899 amendment, kubernaut-console#407
round-13): generated by AF at question-acceptance time (`fuex-<uuid>`),
copied verbatim onto the exchange's outcome event; uniqueness per
(mcp_session_id, exchange); one `query_received` maps to at most one
outcome (`answer_delivered` XOR `out_of_scope_refused`). A `query_received`
with no outcome carrying its id is **unconfirmed**: no outcome row was
persisted for the exchange — the question may be genuinely unanswered, or
the outcome emission may have failed after the MCP caller already received
an answer or refusal (audit writes are best-effort at the emit seam).
Console consumers must treat a missing outcome as unconfirmed, never as a
guaranteed "pending" — and retrying the question creates a NEW exchange,
it does not repair the original one. The id is deliberately NOT
`correlation_id` (ambiguous with the lifecycle correlation id) and NOT
`refusal_correlation` (different purpose). Rows written before this column
shipped (pre-upgrade history) carry no id — the console falls back to its
legacy (question text, session, chronology) pairing; absence on any row is
legacy shape, never corruption. The id is non-redactable opaque
server-generated metadata and passes the wire projection verbatim like
`mcp_session_id`.

**Version skew:** DataStorage and API Frontend upgrade together (owner
decision 4 on PR #2887; pre-GA, kubernaut-operator#682
no-backwards-compatibility convention). Compatibility detail verified on
the merge-base decoder: an older Go correlation reader RECOGNIZES the five
`apifrontend.followup.*` event types and its ogen payload decoder SKIPS
unknown properties — it silently drops the `followup_exchange_id` column
rather than rejecting the row, so a mixed-version window degrades to
id-less rows (the legacy shape above), not rejected reads. The
paired-upgrade policy still applies: the column is only guaranteed once
both sides run this version, and unknown-event-type rejection still
applies to readers that predate the followup family itself.

**Approval-evidence boundary (CodeRabbit PR #2913, architecture finding
1):** the follow-up transcript columns are Console audit-grant content
(l3-audit). The #2761 RAR evidence tool reuses the shared #2749 projection
but strips all nine columns before serving
(`rarEvidenceRedactFollowup`) — the frozen CONTRACT v1.0 field allowlist
and the remediation-approver grant are unchanged, and a Console-sized
follow-up event cannot blow the 16 KB tool-output budget.

---

## A2A Protocol

| Event Type | Constant | NIST Control | Trigger | Detail Fields |
|-----------|----------|-------------|---------|---------------|
| `a2a.task_started` | `EventA2ATaskStarted` | AU-2 | A2A `message/send` begins execution | `task_id`, `user`, `session_id`; `correlation_id` is the A2A context/session ID and `request_id` is the task ID |
| `a2a.task_completed` | `EventA2ATaskCompleted` | AU-2 | A2A task finishes successfully | `task_id`, `duration_ms`; same `correlation_id`/`request_id` identity as the started event |
| `a2a.task_failed` | `EventA2ATaskFailed` | AU-2 | A2A task fails with error | `task_id`, `error`, `error_details`; same `correlation_id`/`request_id` identity as the started event |
| `a2a.stream_opened` | `EventA2AStreamOpened` | AU-2 | SSE stream opened for `message/stream` | *(defined; not yet emitted — logged only, see `streaming_executor.go`)* |
| `a2a.stream_closed` | `EventA2AStreamClosed` | AU-2 | SSE stream closed | *(defined; not yet emitted — logged only, see `streaming_executor.go`)* |

**Emitted from:** `pkg/apifrontend/launcher/launcher.go` (BeforeExecute/AfterExecute callbacks)

---

## Triage & Remediation

| Event Type | Constant | NIST Control | Trigger | Detail Fields |
|-----------|----------|-------------|---------|---------------|
| `triage.started` | `EventTriageStarted` | AU-2, AU-12 | Triage pipeline begins for a session | `session_id` (actor attribution lives in the parent record's `actor_id`; the removed legacy role-label field is documented in DD-AUDIT-011) |
| `triage.completed` | `EventTriageCompleted` | AU-2, AU-12 | Triage pipeline completes | `session_id`, `triage_outcome`, `triage_duration_ms` |
| `severity_triage.completed` | `EventSeverityTriageCompleted` | AU-2, AU-12 | Severity triage pipeline determines severity | `severity`, `source_tier`, `api_group` (canonical target group, `""` = core; #2658), `namespace`, `kind`, `name` |
| `severity_triage.ambiguous` | `EventSeverityTriageAmbiguous` | AU-2, AU-3, AU-12, CC7.2 | Correlating evidence exists but cannot be attributed to the target resource; no RR is created until the user confirms (DD-AF-012, #2027/#2028, #2658) | `ambiguity_reason` (`cluster_scoped_only` / `group_unscopable` / `alert_belongs_to_sibling`), `api_group`, `namespace`, `kind`, `name`, `candidate_alert`, `candidate_severity`, `candidate_api_groups` (JSON array; `""` element = core) |
| `severity_triage.failed` | `EventSeverityTriageFailed` | AU-2, AU-3, CC7.2 | All severity triage tiers fail or LLM error | `error` (redacted), `error_details` (`code`, `component`, `retry_possible`), `namespace`, `kind`, `name`, `tiers_eligible` (#2787: `"tier1,tier15,tier2"` when the rules fetch succeeded, `"tier1"` when it failed, `"unknown"` when the pipeline never reached the fetch), `rules_fetched` (#2787 tri-state: `true`/`false`/`not_attempted`), `transport_failures` (#2787: allowlisted rules-leg failure class — `rules:canceled` / `rules:deadline` / `rules:failed`; never raw error text, so credential-bearing endpoint errors cannot reach the audit trail; omitted from the persisted payload when none — distinguishes a transport fault from evidence-absent federation lag). Note: the historical `tier` (last attempted) field has no writer and is not emitted; the payload's optional `failed_tier` is likewise unset by the current emitter (#2787 doc correction). |
| `rr.created` | `EventRRCreated` | AU-2, CC8.1 | RemediationRequest CRD created -- sole reconstruction genesis event for AF-created RRs (Issue #2043: AF bypasses Gateway, never emits `gateway.signal.received`) | `session_id`, `rr_name`, `rr_namespace`, `target_kind`, `target_name`, `fingerprint`, `signal_name` |
| `rr.deduplicated` | `EventRRDeduplicated` | AU-2 | Duplicate RemediationRequest detected, creation skipped | `session_id`, `rr_namespace`, `target_kind`, `target_name`, `fingerprint`, `existing_rr_name` |

**Emitted from:** `pkg/apifrontend/launcher/launcher.go`, `pkg/apifrontend/tools/af_create_rr.go`

---

## KubernautAgent Delegation

| Event Type | Constant | NIST Control | Trigger | Detail Fields |
|-----------|----------|-------------|---------|---------------|
| `ka.delegated` | `EventKADelegated` | AU-2, AU-12 | Work delegated to KubernautAgent (takeover, reconnect, REST) | `session_id`, `ka_correlation_id`, `delegation_type` |
| `ka.result_received` | `EventKAResultReceived` | AU-2, AU-12 | Result received from KubernautAgent (complete, cancel, REST). #2370: also emitted by the browser-safe Console cancel route (`console_investigationcancel.go`, delivery=`console_browser_safe`) | `session_id`, `ka_correlation_id`, `result_type` |

**Emitted from:** `pkg/apifrontend/tools/ka_investigate.go`, `pkg/apifrontend/tools/ka_interactive.go`, `pkg/apifrontend/handler/console_investigationcancel.go` (#2370 browser-safe Console cancel)

---

## User Interaction

| Event Type | Constant | NIST Control | Trigger | Detail Fields |
|-----------|----------|-------------|---------|---------------|
| `user.decision` | `EventUserDecision` | AU-2 | User accepts/rejects a remediation workflow | `session_id`, `decision`, `workflow_id` |

**Emitted from:** `pkg/apifrontend/tools/ka_tools.go`

---

## Discovery

| Event Type | Constant | NIST Control | Trigger | Detail Fields |
|-----------|----------|-------------|---------|---------------|
| `discovery.agent_card_accessed` | `EventAgentCardAccessed` | AU-2, AU-3 | Agent card endpoint queried (Issue #1259) | `source_ip`, `user_agent` |

**Emitted from:** `pkg/apifrontend/handler/agentcard.go`

---

## Infrastructure & Resilience

| Event Type | Constant | NIST Control | Trigger | Detail Fields |
|-----------|----------|-------------|---------|---------------|
| `ratelimit.denied` | `EventRateLimitDenied` | SC-5 | Request rejected by rate limiter | `client_ip`, `limit`, `window` |
| `ratelimit.denied` (tier `user_session`) | `EventRateLimitDenied` | SC-5, **AC-2** | Per-user concurrent investigation session cap refused a `kubernaut_investigate` start (#2853, AF-CRIT-2 from #1351; BR-RBAC-005) | `rr_id`, `tier` (`user_session`), `reason` (`max_concurrent_sessions`); actor via `UserID`, correlation via `CorrelationID` |
| `circuitbreaker.trip` | `EventCircuitBreakerTrip` | SI-17 | Circuit breaker opens (dependency unhealthy) | `dependency`, `failures` |

**Emitted from:** `pkg/apifrontend/ratelimit/ratelimit.go`, `pkg/apifrontend/tools/ka_investigate_mcp.go` (session-cap tier), (circuit breaker state change)

---

## Configuration

| Event Type | Constant | NIST Control | Trigger | Detail Fields |
|-----------|----------|-------------|---------|---------------|
| `config.reloaded` | `EventConfigReloaded` | CM-3 | Hot-reload applied new configuration successfully | `source`, `keys_changed`, `config_version` |
| `config.rejected` | `EventConfigRejected` | CM-3 | Hot-reload rejected invalid configuration | `source`, `reason` |

**Emitted from:** `pkg/apifrontend/config/hotreload.go`

---

## Backend & Delivery

Events are delivered through the `audit.Emitter` interface. Two implementations exist:

| Implementation | Package | Behavior |
|---------------|---------|----------|
| `LogEmitter` | `pkg/apifrontend/audit` | Writes structured log entries via `logr` (stdout/stderr) |
| `StoreAdapter` | `pkg/apifrontend/audit` | Normalizes events to `apifrontend.<event_type>` format, classifies severity, converts typed `error_details`, and forwards to Data Store API with correlation-ID enrichment |

**Buffering contract (ADR-019):** The shared `pkg/audit.BufferedAuditStore` (default capacity 10,000) buffers events in memory. If the buffer is full, newest events are dropped and the platform-standard `audit_events_dropped_total{service="apifrontend"}` metric increments. On graceful shutdown, `Close()` flushes remaining events with a context deadline.

---

## Console Read Projections

Authenticated, read-only Console REST projections. One event per completed HTTP read, emitted by the handler after response serialization (the service-level deferred emission is suppressed via the audit boundary). SOC2 CC7.2; typed DataStorage payloads per event (DD-AF-018 for #2584, DD-AF-020 for #2750, DD-AF-021 for #2772).

| Event Type | Constant | NIST Control | Trigger | Detail Fields |
|-----------|----------|-------------|---------|---------------|
| `console.policy_scope_read` | `EventConsolePolicyScopeRead` | AU-2, AU-3 | Console policy/scope projection read completes (#2584) | `result_state`, `cluster_id`, `filter_fingerprint`, `operation` |
| `console.managed_resource_list_read` | `EventConsoleManagedResourceListRead` | AU-2, AU-3 | Console inventory list read completes (#2584) | `result_state`, `cluster_id`, `filter_fingerprint`, `operation` |
| `console.managed_resource_get_read` | `EventConsoleManagedResourceGetRead` | AU-2, AU-3 | Console inventory exact read completes (#2584) | `result_state`, `cluster_id`, `resource_fingerprint`, `operation` |
| `console.cluster_list_read` | `EventConsoleClusterListRead` | AU-2, AU-3, AC-6 | Console fleet-registry cluster list read completes (#2750, BR-API-021) | `result_state`, `cluster_id`, `operation` |
| `console.cluster_get_read` | `EventConsoleClusterGetRead` | AU-2, AU-3, AC-6 | Console fleet-registry cluster exact read completes (#2750, BR-API-021) | `result_state`, `cluster_id`, `operation` |
| `console.policy_context_read` | `EventConsolePolicyContextRead` | AU-2, AU-3, AC-6 | Console two-engine policy-context read completes (#2772, BR-AI-014/030, DD-AF-021) | `result_state`, `operation` (policy text and case ids are never copied; the read has no cluster dimension, so no `cluster_id` is recorded — #2793) |
| `console.workflow_list_read` | `EventConsoleWorkflowListRead` | AU-2, AU-3 | Console workflow-catalog list read completes (#2751) | `result_state`, `filter_fingerprint`, `operation` (hub-global catalog: no cluster dimension, so no `cluster_id` is recorded — #2793) |
| `console.workflow_get_read` | `EventConsoleWorkflowGetRead` | AU-2, AU-3 | Console workflow-catalog exact read completes (#2751) | `result_state`, `resource_fingerprint`, `operation` (no cluster dimension, no `cluster_id` — #2793) |
| `console.execution_list_read` | `EventConsoleExecutionListRead` | AU-2, AU-3 | Console execution-history list read completes (#2766) | `result_state`, `filter_fingerprint`, `operation` (no cluster dimension, no `cluster_id` — #2793) |
| `console.execution_get_read` | `EventConsoleExecutionGetRead` | AU-2, AU-3 | Console execution exact read completes (#2766) | `result_state`, `resource_fingerprint`, `operation` (no cluster dimension, no `cluster_id` — #2793) |
| `console.execution_verification_read` | `EventConsoleExecutionVerificationRead` | AU-2, AU-3 | Console execution verification/outcome read completes (#2766) | `result_state`, `resource_fingerprint`, `operation` (no cluster dimension, no `cluster_id` — #2793) |
| `console.execution_history_list_read` | `EventConsoleExecutionHistoryListRead` | AU-2, AU-3, CC7.2 | Console audit-reconstructed execution-HISTORY list read completes (#2833 Milestone C, BR-AUDIT-005 v2.0) | `result_state`, `filter_fingerprint`, `operation`, `cluster_id` (set for a valid clusterId filter in EITHER mode — a cluster-filtered windowed read or a correlation-scoped read carrying a clusterId — null when no valid cluster filter was supplied; Issue #1802). Distinct from the live list event: a reconstruction must never conflate with a live read in the CC7.2 trail |
| `console.execution_history_get_read` | `EventConsoleExecutionHistoryGetRead` | AU-2, AU-3, CC7.2 | Console audit-reconstructed execution-HISTORY exact read completes (#2833 Milestone C, BR-AUDIT-005 v2.0) | `result_state`, `resource_fingerprint`, `operation`, `cluster_id` (null for an unqualified exact read; a CLUSTER-QUALIFIED exact read — clusterId scope supplied and validated — records that cluster identity verbatim, C7 #2833). `not_found` also covers references outside the effective DS reconstruction window |
| `console.session_transcript_read` | `EventConsoleSessionTranscriptRead` | AU-2, AU-3, AC-6, CC7.2 | Console session-transcript as-of read completes (#2903, BR-INTERACTIVE-013 chat resync; narrow `kubernaut_get_session_transcript` SAR + session ownership) | `result_state`, `session_fingerprint` (never the raw session id), `as_of` (requested inclusive floor), `event_count`, `truncated`. `not_found` covers unknown sessions and sessions lost to a restart of the process-bound store or terminal retention deletion; `forbidden` covers SAR denial, service accounts and non-owner callers |

`result_state` is the bounded Console read state (`success`/`empty`/`partial`/`stale`/`unavailable`/`forbidden`/`not_found`). The non-failure treatment of `partial` applies ONLY to the event families whose reads degrade honestly while still serving data (audit-lifecycle paged reads, remediation-case reads, live execution reads, and the execution-history reconstruction reads — store_adapter.go isConsoleReadFailure); the policy-scope, managed-resource, workflow-catalog, cluster-registry and session-transcript events classify any state other than success/empty as a failure. Failures (any failure state) map to `EventOutcome=failure`. Raw filters, returned records and label values are never copied into payloads. A malformed cluster reference (SI-10 permanent caller defect, HTTP 400) is recorded as `result_state: unavailable` with no `cluster_id` — the bounded state union deliberately carries no `invalid` value, so forensic reconstruction reads it as "request rejected before a projection could answer"; an overlong reference is recorded without the cluster identity so the DS payload bound never drops the event.

---

## Adding New Events

1. Define the `EventType` constant in `pkg/apifrontend/audit/audit.go`
2. Add the emit call at the appropriate location with `Detail` fields
3. Update this catalog with the new event's trigger, fields, and NIST mapping
4. Ensure tests verify emission (check `Emit` call count or captured events)

---

*Last updated: 2026-09-20 | Covers v1.5 milestone and Issue #2444 audit-gap closure*
