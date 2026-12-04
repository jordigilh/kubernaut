# Issue #2769 — Ephemeral Implementation Plan

Status: DRAFT (root-cause frame confirmed at code level; live SIGQUIT dump pending — will name
the exact blocked frame inside the chain below before implementation starts).

## Root Cause (evidence chain)

Interactive `discover_workflows` #2 wedges inside the GVK gate (`investigator_discovery.go:76`),
between its last log (`investigate_discovery.go:276`) and the next expected log
(`investigator_discovery.go:149`), holding the per-RR session mutex
(`handleDiscoverWorkflows` `mu.Lock()`):

1. `StoreBestEffort` (`audit/emitter.go:461`) calls `store.StoreAudit` **synchronously on the
   caller's goroutine**.
2. `BufferedDSAuditStore.StoreAudit` is a happy-path passthrough → `DSAuditStore.StoreAudit` →
   ogen `CreateAuditEvent` (DS HTTPS, 30s client timeout, wrapped in `auth.NewAuthTransport`
   token transport — token refresh blocking or a synchronous retry loop multiplies the bound).
3. The gate emits its audit event with **no Info-level log** on the validated path, so the wedge
   is silent. The gate also clears + re-verifies `APIVersionValidation` on **every** discover,
   so each discover re-executes the full gate + synchronous audit write.
4. Console retries queue on the per-RR mutex (artifact POSTs #18/#19: authorized, zero handler
   logs), the AA session poll starves, the interactive session zombies in Pending, the RR stays
   Analyzing / console "Decision pending".

Disproven along the way (documented so reviewers don't re-litigate): per-RR mutex deadlock
between discovers #1/#2; missing-required-parameter validation failure (`TARGET_RESOURCE_*` are
`kaManagedParams`, excluded from validation); #2742-family post-selection target clearing
(spike: discover #1 returns `completed_selected` with server-owned target override); stored-RCA
poisoning (spike: shared pointer only gains `validated=true`).

Independent second defect (same symptom family): a human-review / failed interactive discovery
never transitions the session to a terminal state — `autoCloseOnNoMatchingWorkflows` only
handles `no_matching_workflows` (#2013).

## Business Requirements

- BR-KA-267 / #1949 family: interactive session inactivity bounds must cascade — a stuck
  dependency call cannot outlive the stated bound (currently violated by the unbounded audit
  write inside the mutex).
- BR-AUDIT-005 / FedRAMP AU-9, AU-2: audit emission must not block remediation flow
  (fail-open safety, GA dimension 12: no silent failures — and no silent *hangs*).
- BR-INTERACTIVE-010: interactive sessions must reach an observable terminal state.
- SOC2 CC7.2: the wedge must be diagnosable from logs/audit (today it is invisible).

## Implementation Steps (TDD)

### Step 1 — Bound and de-block audit emission (core fix)
RED: UT — `StoreBestEffort`/`BufferedDSAuditStore.StoreAudit` returns within a bound even when
the inner DS call blocks forever (hanging `AuditCreator` fake, assert caller not blocked /
bounded by context). IT — gate path emits its audit event through the bounded path.
GREEN: wrap the inner `CreateAuditEvent` with a context-derived deadline (config default
<< toolCallTimeout), honor `ctx` cancellation in the buffered store retry loop, and log the
drop at Error with correlation id when the bound fires (fail-open, observable).
REFACTOR: dedupe the request-building duplicated between `DSAuditStore` and
`BufferedDSAuditStore` (identical bodies today).

### Step 2 — Gate audit write off the critical path
RED: IT — `RunWorkflowDiscoveryFromRCA` completes when DS audit write hangs (hanging store,
spike-shaped scenario; handler must return, session must not zombie).
GREEN: emit the gate's best-effort audit asynchronously (fire-and-forget with bounded queue,
dropping + Error log on overflow) or under a short derived context; keep the event content
unchanged (AU-3).

### Step 3 — Terminal-state propagation for failed interactive discovery
RED: UT/IT — a discover that ends in human-review/failed typed status transitions the
interactive session (extend the #2013 auto-close family from `no_matching_workflows` to the
typed failure statuses), emits `session_ended` before HTTP completion (#1438 ordering), and
releases the lease.
GREEN: extend `autoCloseOnNoMatchingWorkflows` into a typed-status terminal handler.

### Step 4 — Discover observability
Info-level log lines bracketing the gate (entered/validated/failed with correlation id) so a
future wedge is visible in `current.log` (CC7.2). Also log gate re-verification on repeat
discovers.

### Step 5 — E2E-FP interactive lane split (user-requested)
New fullpipeline E2E driving interactive remediation through AF with the console mocked
(scripted MCP client — extends `interactive_rca_retry_2586_e2e_test.go` pattern:
`SetupMCPSession` + `CallInvestigate` takeover/discover/select/approve), with a
hanging-audit-store chaos scenario proving the journey reaches a terminal phase within the
inactivity bound. Mapped to BR-INTERACTIVE-010, FedRAMP AU-2/AU-3, SOC2 CC7.2 control
objectives; registered in the BR Coverage Matrix.

## Wiring Manifest

| Component | Production Entry Point | Wiring Code Location | IT Test ID |
|---|---|---|---|
| Bounded audit store wrapper | `cmd/kubernautagent` DS client construction | `cmd/kubernautagent/datastorage.go` / `bootstrap.go` | IT-KA-2769-002 |
| Typed terminal auto-close | `handleDiscoverWorkflows` | `mcp/tools/investigate_discovery.go` | IT-KA-2769-003 |
| Gate bracket logs | gate entry | `investigator/investigator_gates.go` | UT-KA-2769-004 |

## Test plan
`docs/testing/2769/TEST_PLAN.md` (to be created alongside implementation; scenario matrix:
blocked-DS-audit UT, gate-completes-under-hanging-store IT, typed-terminal auto-close UT/IT,
repeat-discover gate re-verification UT, E2E-FP interactive journey incl. chaos leg).

## Coverage stance
UT >= 90% of in-scope business scenarios for Steps 1–4 (all critical scenarios 100%);
no coverage-only tests. The spike file `spike_2769_test.go` is deleted; its scenarios convert
into the RED specs above.

## Risks
- Async audit emission changes ordering guarantees some consumers may rely on (#1438-style
  ordering applies to session events, not audit — verify no audit-ordering consumer exists).
- Live dump may name a different frame in the same chain (AuthTransport vs retry loop vs DS) —
  Step 1's bound covers all; plan adjusts only in which timeout knob moves.
