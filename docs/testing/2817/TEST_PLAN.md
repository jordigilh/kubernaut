# Test Plan: Console-Shaped AF API E2E Scenario Expansion (#2817)

IEEE 829-2008 hybrid. Authority: kubernaut#2817; console contract:
kubernaut-console `e2e/live/contract-compliance.spec.ts` + `docs/integration-guide.md`;
RCA 2026-12-08 (fleet lane 48086973580).

## 1. Introduction

### 1.1 Purpose

Close three verified coverage gaps in the AF API as consumed by the
kubernaut-console client:

1. **Session-join replay**: a new conversation joining an already-active
   interactive session on a deterministic non-terminal RR receives the
   session's existing investigation_summary + decision re-presented, not the
   "No investigation content is available" fallback. This is a production
   behavior change (approved design: AF-side REST replay via the existing
   `pkg/apifrontend/ka/rest_client.go`, no KA changes).
2. **One orchestrated console-shaped SSE journey** (local AF lane): single
   stream driving investigate -> investigation_summary artifact ->
   present_decision -> complete_no_action OR approve -> terminal, asserting
   the status-update metadata the console consumes.
3. **RR context metadata on status events** (fleet lane, where the fields are
   emitted): banner keys, ThinkingPanel type metadata, summary DataPart
   schema (incl. options[]), and the UT-only keys (stabilization_window,
   validity_deadline, approval_request_name, ea_phase, workflow_id) proven on
   the wire.

### 1.2 Background / coverage audit

Already covered upstream (NOT duplicated): persona-JWT harness, 21 AF tools
via SRE persona + RBAC denial matrices, complete_no_action dismiss+escalate
(E2E-KA-1418-001/002), present_decision incl. IsLongRunning/input-required
(a2a T04, TC-E2E-KA-06/07), kubernaut_approve lifecycle (mcp_fullpath),
investigation_summary DataPart + wire schema grounding
(requireFleetAFGroundedInvestigation). UT only, never E2E-proven:
stabilization_window / approval_request_name / ea_phase (UT-AF-1460-006,
UT-AF-1959-001/002, UT-AF-1426/1403).

### 1.3 Design decision (superseded 2026-12-10: same-user reconnect handback)

`rejectKnownActiveSession` (`pkg/apifrontend/tools/ka_investigate_mcp.go` `rejectKnownActiveSession` (join preflight) and `startKAInvestigation` (race barrier))
adds an AF-side replay attempt before returning session_active guidance:
resolve the RR's InvestigationSession CRD -> `Status.KACorrelationID` ->
`ka.Client.Result` (production client exists, `backend_deps.go:511`). When a
real stored result exists, return a new `session_replay` result carrying the
stored summary so the #2047 grounding gate (`investigateHasGroundedContent`)
legitimately passes (session_replay is not in the excluded status set and the
content is KA's own stored finding, not fabricated). Any failure/absence
falls back to today's session_active guidance, preserving #1922 and
E2E-AF-FLEET-2462-004.

Spike evidence: the investigation-analysis session (IS pollable via REST,
#2029) reaches Completed with `AgentSession.Status.Result` at the
`workflow_discovery` decision-pending stage —
`pkg/aianalysis/response_processor_decision_expired_test.go` proves the
decision-expired result flows through the Completed transition.

## 2. Business requirements

- BR-API-021 (console contract surface), BR-INTERACTIVE-004 (single-driver
  semantics — unchanged for actively-driven sessions), #2047 grounding
  integrity (replayed content is KA's stored finding; fabrication guard
  still applies when nothing is stored), BR-AUDIT-005 (AU-3: join replay
  emits an honest artifact).

## 3. Test scenario inventory

| ID | Tier | Business behavior | Control objectives | File |
|---|---|---|---|---|
| UT-AF-2817-001 | UT | Join on active session with stored KA result returns session_replay carrying the stored summary/rr_id (never the empty fallback) | AU-3, SI-10 | pkg/apifrontend/tools/ka_investigate_session_replay_2817_test.go |
| UT-AF-2817-002 | UT | Join on active session with NO stored result (Result error, no IS CRD, empty summary) keeps session_active guidance (#1922 regression guard) | AC-6, SI-10 | same |
| UT-AF-2817-003 | UT | A nil KAResult reader leaves the legacy session_active behavior unchanged (fail-open to guidance, never to fabrication) | AU-3, AC-6 | same |
| UT-AF-2817-005 | UT | session_replay with KA's stored summary is grounded: #2047 guard does NOT override present_decision's summary, and blanks model-authored options (the joining conversation has no live discovery of its own; #2817 review M1) | AU-3 | pkg/apifrontend/agent/phase_guard_2817_test.go |
| UT-AF-2817-006 | UT | session_active stays ungrounded (#1922/#2047 pin): the guard treats the two status codes differently | AU-3 | same |
| UT-AF-2817-007 | UT | a replayed conversation WITH live workflow discovery keeps its own options | AU-3, AC-6 | same |
| UT-AF-2817-008 | UT | a non-replay grounded conversation keeps model options when no discovery is recorded — pre-existing #2047 posture unchanged | AU-3 | same |
| UT-AF-2817-009 | UT | a replayed join is NOT recorded as a driver entry (no KA lease, no driverActive) | AC-6 | same |
| IT-AF-2817-004 | IT | Wiring: MCPBridgeConfig.KAResultReader populated from backendDeps.KAClient through the mcp_bridge investigate handler construction, proven through the real registered-tool MCP dispatch | AC-6 | pkg/apifrontend/handler/mcp_bridge_replay_wiring_2817_test.go |
| IT-AF-2817-009 | IT | A2A-path wiring (round-2 blocker close): buildRootAgentConfig threads Backends.KAClient into AgentConfig.KAResultReader, so the ADK kubernaut_investigate tool the kubernaut-console drives on /a2a gets the same replay seam as the MCP bridge | AC-6 | cmd/apifrontend/main_wiring_test.go (TC-WIRING-02 upgraded) |
| IT-AF-2817-007 | IT | status/subscribe channel (the channel whose payload keys rr_id/phase/final/metadata match the console banner contract exactly) carries approval_request_name on AwaitingApproval plus the banner identity keys (namespace/target/alert_name) and payload rr_id on the wire. (workflow_id/ea_phase/final were already proven here by IT-AF-1460-011/012/015; approval_request_name and banner keys were not.) | AU-3, SI-10 | test/integration/apifrontend/status_subscribe_test.go |
| E2E-AF-2817-010 | E2E (fleet) | Full join-replay journey: interactive investigation to decision-pending, new conversation joins, receives replayed summary + decision on the joining stream | AC-4, AU-3, SI-10 | test/e2e/apifrontend (fleet lane; added alongside E2E-AF-FLEET-2462-004 helpers) |
| E2E-AF-2817-020 | E2E (local) | One orchestrated console-shaped SSE journey on ONE conversation: investigate (rr_id-bound events) -> complete_no_action dismiss -> RR terminal phase — the journey's dismiss-to-terminal close that no other spec pins. ThinkingPanel/banner/summary-schema pins are owned by E2E-AF-2817-030..032 (fleet lane, real emitters); dismiss/escalate tool behavior by E2E-KA-1418-001/002 | AU-2/AU-3, SI-10, AC-4 | test/e2e/apifrontend/console_contract_journey_e2e_test.go |
| E2E-AF-2817-030 | E2E (fleet) | RR context metadata on status events (console two-message journey per 2462-002 pattern, per-spec dedicated target): rr_id, namespace/target, alert_name — same conversation | SI-10, AU-3, AC-4 | test/e2e/apifrontend/fleet_mode_console_metadata_test.go |
| E2E-AF-2817-031 | E2E (fleet) | ThinkingPanel type metadata: >=1 status event with type in {preflight, reasoning, tool_call, output, status} mid-investigation | SI-10 | same |
| E2E-AF-2817-032 | E2E (fleet) | after the structured decision turn: investigation_summary DataPart carries the wire schema — session_id, rr_id (#2364 passthrough), signal_name (BR-API-023), summary, rca (RCAData shape: severity/confidence decimal 0-1/causal_chain/tool_calls_count/llm_turns), options[] (WorkflowOption keys) — and the type=decision event reaches the wire. NOTE: console-claimed keys top-level namespace and rca.summary/root_cause/namespace are NOT in AF's wire shape; flagged to the console team (their parser must rely on its documented fallbacks). | AU-3, SI-10 | same |

Coverage: UT tier covers 3/3 defined business scenarios for the new logic
(replay, guidance fallback, grounding interaction) = 100% of critical; the
remainder is wiring (IT) and journey (E2E) proof. No coverage-padding tests.

## 4. TDD phases

- RED: UT-AF-2817-001/002/003 (session_replay does not exist -> 001 fails,
  002 pins existing behavior, 003 pins gate interaction). IT-AF-2817-004
  fails (no KAResultReader seam). E2E specs added (compile; run in lanes).
- GREEN: add `KAResultReader` interface + `sessionReplayResult` in
  ka_investigate_mcp.go; wire backendDeps.KAClient through mcp_bridge.
- REFACTOR: extract replay helper, error handling with context, anti-pattern
  checklist pass.

## 5. Wiring manifest

| Component | Entry point | Wiring location | Proving test |
|---|---|---|---|
| KAResultReader replay path | kubernaut_investigate tool (production dispatcher) | pkg/apifrontend/handler/mcp_bridge.go investigate cfg construction | IT-AF-2817-004 |
| session_replay result shape | ADK agent loop -> present_decision | pkg/apifrontend/tools/ka_investigate_mcp.go rejectKnownActiveSession | UT-AF-2817-001/003 + E2E-AF-2817-010 |
| A2A-path replay wiring (round-2 blocker) | buildRootAgentConfig -> ADK investigate tool | cmd/apifrontend/mcp_a2a_handlers.go KAResultReader + pkg/apifrontend/agent/root.go | IT-AF-2817-009 |
| E2E metadata assertions | console client contract | test/e2e/apifrontend (local+fleet lanes) | E2E-AF-2817-020/030..032 |

## 6. Controls

FedRAMP: AC-4 (same-conversation binding), AC-6 (scoped capability, guidance
preserved for driven sessions), AU-2/AU-3 (artifact honesty + audit
attribution), SI-10 (input validation unchanged). SOC2: CC7.2 (journey
reconstruction). OWASP ASVS: V4.3 (session join semantics).
