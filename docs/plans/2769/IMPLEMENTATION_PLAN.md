# Issue #2769 — Ephemeral Implementation Plan

Status: IMPLEMENTED — live SIGQUIT dump has landed (kubernaut-live-2769, unfixed-main
images): the wedge reproduces deterministically and the dump shows discover #2's handler
goroutine ABSENT (no investigator/audit/transport frames; SDK reader idle) — the request
handling vanished rather than parked. Two client-go reflector h2 watch writers were
flow-control-blocked at the wedge moment; the vanish remains SDK/transport-level (follow-up
watchdog tracked on the issue). The fixes below target the observable outcome classes
regardless of the exact vanish mechanism.

## Root Cause (evidence chain)

Interactive `discover_workflows` #2 wedges between its last log
(`investigate_discovery.go:276`) and the next expected log
(`investigator_discovery.go:149`), holding the per-RR session mutex
(`handleDiscoverWorkflows` `mu.Lock()`). The console's retries queue on the
mutex (artifact POSTs #18/#19: authorized, zero handler logs), the AA session
poll starves, the interactive session zombies in Pending, the RR stays
Analyzing / console "Decision pending".

The exact blocked call inside that stretch is pending the live-cluster
goroutine dump (GitHub-quota-blocked; confirmatory). The audit-write path was
investigated as the prime suspect and DISPROVEN for production wiring
(`BufferedDSAuditStore` wraps `pkg/audit.BufferedAuditStore`, whose StoreAudit
is a non-blocking channel enqueue with drop-on-full — adversarial review
finding, verified against `pkg/audit/store.go:239-266`). Remaining candidates
inside the stretch: the GVK gate's `verifyExactTargetAPIVersion`
target-scoped tool execution, the gate's LLM retry leg, or the
`resolveRCAWorkflowDiscoveryEnrichment` DS/K8s calls. The new gate bracket
logs (Step 4) will localize any recurrence directly in `current.log`.

Regardless of which call blocks, two structural defects are proven and fixed:
(1) nothing bounds the pre-selection stretch's I/O against the interactive
inactivity bound while the per-RR mutex is held; (2) a terminal failed
interactive discovery never terminates the session (auto-close only handled
`no_matching_workflows`, #2013) — the zombie the console lane observed.

Disproven along the way (documented so reviewers don't re-litigate): per-RR
mutex deadlock between discovers #1/#2; missing-required-parameter validation
failure (`TARGET_RESOURCE_*` are `kaManagedParams`, excluded from validation);
#2742-family post-selection target clearing (spike: discover #1 returns
`completed_selected` with server-owned target override); stored-RCA poisoning
(spike: shared pointer only gains `validated=true`); synchronous audit write
in production wiring (see above).

Independent second defect (same symptom family): a human-review / failed interactive discovery
never transitions the session to a terminal state — `autoCloseOnNoMatchingWorkflows` only
handles `no_matching_workflows` (#2013).

## Business Requirements

- BR-KA-267 / #1949 family: interactive session inactivity bounds must cascade — a stuck
  dependency call cannot outlive the stated bound. The unresolved exposure is the
  pre-selection I/O stretch (gate tool execution, gate LLM retry, enrichment) while the
  per-RR mutex is held; the audit write itself is non-blocking in production wiring —
  Step 1's bound is defense-in-depth for it, not the fix for this requirement.
- BR-AUDIT-005 / FedRAMP AU-9, AU-2: audit emission must not block remediation flow
  (fail-open safety, GA dimension 12: no silent failures — and no silent *hangs*).
- BR-INTERACTIVE-010: interactive sessions must reach an observable terminal state.
- SOC2 CC7.2: the wedge must be diagnosable from logs/audit (today it is invisible).

## Implementation Steps (TDD)

### Step 1 — Bound audit emission (defense-in-depth, audit emission ONLY)
The production audit path is already non-blocking (channel enqueue with
drop-on-full), so this step is structural insurance against wiring drift, not
the primary wedge fix (see Root Cause). NOTE: this bound covers audit
emission only — it does NOT bound gate tool execution, the gate's LLM retry
leg, or discovery-enrichment calls; those remain pending the live goroutine
dump naming the wedge frame (the Step-4 gate logs will localize any
recurrence).
RED: UT — `StoreBestEffort`/`BoundedDSAuditStore.StoreAudit` returns within a bound even when
the inner DS call blocks forever (hanging `AuditCreator` fake, assert caller not blocked /
bounded by context). IT — gate path emits its audit event through the bounded path.
GREEN: wrap the inner `CreateAuditEvent` with a context-derived deadline (config default
<< toolCallTimeout); detach the caller's context at the StoreBestEffort choke point so
cancellation can never drop an audit event (ADR-038; the bound still applies via its own
WithTimeout); log the drop at Error with event type + correlation id when the bound fires.
REFACTOR: dedupe the request-building duplicated between `DSAuditStore` and
`BufferedDSAuditStore` (identical bodies today). The pkg/audit background-writer retry loop
is deliberately untouched (out of scope).

Note: IT-KA-2769-001 is reserved for the Step-5 chaos leg (hanging-audit-store
E2E); the IT series in the mcp/tools package starts at 002 by design.

### Step 2 — Gate audit off critical path
CLOSED by Step 1: the shipped mechanism (BoundedDSAuditStore wrapping the
production store at `cmd/kubernautagent/datastorage.go`) satisfies this
step's "under a short derived context" alternative — every gate audit write
is deadline-bounded on the request goroutine. Full async emission was
rejected (ordering-guarantee risk, no remaining wedge justification once the
production audit path was verified non-blocking).

### Step 3 — Terminal-state propagation for failed interactive discovery
RED: UT/IT — a discover that ends in human-review/failed typed status transitions the
interactive session (extend the #2013 auto-close family from `no_matching_workflows` to the
typed failure statuses), emits `session_ended` before HTTP completion (#1438 ordering), and
releases the lease.
GREEN: extend `autoCloseOnNoMatchingWorkflows` into a typed-status terminal handler
(shipped as `autoCloseOnTerminalDiscovery`).

### Step 4 — Discover observability
Info-level log lines bracketing the gate (entered/validated/failed with correlation id) so a
future wedge is visible in `current.log` (CC7.2). Also log gate re-verification on repeat
discovers. No dedicated UT: log content is diagnostic, not contract — every
investigator-level spec traversing the gate exercises it.

### Step 5 — Interactive discovery terminal-failure journey (coverage-matrix correction)
Coverage-matrix review showed the interactive HAPPY-path journey is already well covered
through AF (A2A lanes 08/15/17/18 — interactive transcript, streaming, full auto-chained
remediation, consent gates; AF-lane MCP tests — discover_workflows, session resilience,
RBAC) and directly (E2E-KA-DISC). The uncovered leg — and the reason no lane caught #2769 —
is the typed terminal-FAILURE journey. `E2E-KA-2769-001` adds exactly that leg, driven
through production KA MCP wiring with a mock-llm scenario
(`interactive_discovery_exhaustion_2769`) that exhausts self-correction; it proves the
journey terminates (AgentSession Completed, RR leaves Analyzing, session not selectable)
instead of zombieing. Mapped to BR-INTERACTIVE-010, FedRAMP AU-2/AU-3, SOC2 CC7.2.
Follow-up candidate (out of scope): an A2A-layer variant proving AF's phase mapping for
the `workflow_discovery_failed:*` close reasons end-to-end through the console-mocked
agent flow.

## Wiring Manifest

| Component | Production Entry Point | Wiring Code Location | IT Test ID |
|---|---|---|---|
| Bounded audit store wrapper | `cmd/kubernautagent` DS client construction | `cmd/kubernautagent/datastorage.go` / `bootstrap.go` | IT-KA-2769-002 |
| Typed terminal auto-close | `handleDiscoverWorkflows` | `mcp/tools/investigate_discovery.go` | IT-KA-2769-003 |

## Test plan
`docs/testing/2769/TEST_PLAN.md` — scenario matrix with all tier assignments
and ID locations (UT series in `internal/kubernautagent/audit`;
IT-KA-2769-002 in `cmd/kubernautagent`; IT-KA-2769-003..007 in
`internal/kubernautagent/mcp/tools`; E2E-KA-2769-001 in
`test/e2e/fullpipeline`).

## Coverage stance
UT >= 90% of in-scope business scenarios for Steps 1–4 (all critical scenarios 100%);
no coverage-only tests. The spike file `spike_2769_test.go` is deleted; its scenarios convert
into the RED specs above.

## Risks
- Async audit emission changes ordering guarantees some consumers may rely on (#1438-style
  ordering applies to session events, not audit — verify no audit-ordering consumer exists).
- The bound covers audit emission ONLY. Gate tool execution (60s toolCallTimeout), the gate's
  LLM retry leg, and discovery-enrichment I/O each carry their own (or no) timeout handling —
  the audit-write conclusion comes from production-wiring inspection (non-blocking channel
  enqueue, pkg/audit/store.go), corroborated by the landed dump showing no goroutine parked
  in the audit path; those other paths remain unresolved
  until their own bounds are verified; the follow-up discover-level watchdog (see the issue)
  is the proposed net for them.
