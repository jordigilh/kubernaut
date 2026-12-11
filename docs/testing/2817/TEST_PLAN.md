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
   same-user reconnect handback (KA's own reconnect action,
   BR-INTERACTIVE-010) instead of the "No investigation content is
   available" fallback. The handback carries no content; the joining
   conversation picks up the live session and re-presents by re-running
   discovery/presentation on it. Production change, no KA changes (the
   superseded data-source designs' record lives in §1.3).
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

- BR-INTERACTIVE-010 (same-user reconnection is the allowed case the
  handback implements), BR-INTERACTIVE-004 (different-user joins keep
  session_active guidance), #2047 grounding integrity (the handback carries
  no content; nothing is fabricated, and grounding arrives only through a
  successful rediscovery on the reconnected live session), BR-AUDIT-005
  (AU-3: honest handback with provenance-tracked grounding).

## 3. Test scenario inventory

| ID | Tier | Business behavior | Control objectives | File |
|---|---|---|---|---|
| UT-AF-2817-001 | UT | A same-user joining conversation receives the reconnect handback (session_replay + reconnected session id + replay marker), never the empty fallback | AU-3, SI-10 | pkg/apifrontend/tools/ka_investigate_session_replay_2817_test.go |
| UT-AF-2817-002 | UT | A different-user join keeps the session_active guidance contract (#1922 regression guard) | AC-6, SI-10 | same |
| UT-AF-2817-003 | UT | A refused/rejected handback (KA policy, transport error, race) fails open to session_active guidance — never a silent fresh start | AU-3, AC-6 | same |
| UT-AF-2817-004 | UT | The session_active race barrier takes the handback only when the error's driver IS the caller: different-user -> zero reconnect attempts, guidance; same-user -> handback | AC-6, AU-3 | pkg/apifrontend/tools/ka_investigate_session_replay_2817_test.go |
| UT-AF-2817-005 | UT | The handback alone does NOT ground (no content carried — round-5 B1); present_decision before rediscovery stays fully blanked | AU-3 | pkg/apifrontend/agent/phase_guard_2817_test.go |
| UT-AF-2817-006 | UT | A successful discover_workflows on the reconnected live session grounds present_decision (the discover-side writer); options pass, summary survives | AU-3, AC-6 | same |
| UT-AF-2817-007 | UT | A non-replay conversation's grounding semantics unchanged — discovery never grounds by itself (#2047 regression pin) | AU-3 | same |
| UT-AF-2817-008 | UT | The handback IS recorded as a driver entry — the same-user reconnection re-acquired the live session (A1, plan r4881549943) | AC-6 | same |
| UT-AF-2817-014 | UT | After a handback + the genuine-turn checkpoint clear (clearCheckpointFlags clears BOTH phase flags), discovery is admitted and grounds the re-presented decision (A1 full-chain) | AU-3, AC-6 | same |
| UT-AF-2817-015 | UT | A timed-out discovery does not ground the handback and leaves no discovery state; a zero-workflow discovery still grounds (A2); the discoveryFromState nil-vs-empty delta pinned | AU-3 | same |
| IT-AF-2817-007 | IT | status/subscribe channel carries approval_request_name on AwaitingApproval plus the banner identity keys (namespace/target/alert_name) and payload rr_id on the wire (workflow_id/ea_phase/final already proven by IT-AF-1460-011/012/015) | AU-3, SI-10 | test/integration/apifrontend/status_subscribe_test.go |
| UT-AF-2817-011 | UT | The lease validator accepts the handback journey's decision content only when the replay marker precedes it AND the artifact belongs to the joining conversation (event.ContextID must match the binding — a foreign-context artifact is rejected even past the marker, r4881550003); content without the marker stays rejected (stream order is load-bearing) | AU-3, AC-4 | test/e2e/apifrontend/fleet_session_stream_unit_test.go |
| E2E-AF-2817-010 | E2E (fleet) | The live join journey: a second conversation joining its own decision-pending RR on the same deterministic target receives the reconnect handback streamed guidance (marker + #1922 sentinel phrases), never the empty-content fallback | AC-4, AU-3, SI-10 | test/e2e/apifrontend/fleet_session_replay_2817_test.go |
| E2E-AF-2817-020 | E2E (local) | One orchestrated console-shaped SSE journey on ONE conversation: investigate (rr_id-bound events on the wire) -> follow-up message asserts same-conversation continuity. Local-lane scope truth: the local mock has no complete_no_action scenario, so dismiss-to-terminal stays pinned by E2E-KA-1418-001 (MCP) and the fleet 010 journey | AU-2/AU-3, SI-10, AC-4 | test/e2e/apifrontend/console_contract_journey_e2e_test.go |
| E2E-AF-2817-030 | E2E (fleet) | RR context metadata on status events (console two-message journey per 2462-002 pattern, per-spec dedicated target): rr_id, namespace/target, alert_name — same conversation | SI-10, AU-3, AC-4 | test/e2e/apifrontend/fleet_mode_console_metadata_test.go |
| E2E-AF-2817-031 | E2E (fleet) | A typed status event in the console ThinkingPanel set reaches the client mid-journey | SI-10 | same |
| E2E-AF-2817-032 | E2E (fleet) | The investigation_summary DataPart carries the wire schema — signal_name on the grounding artifact (BR-API-023); decision artifact: session_id/summary/rca (RCAData shape) /options (WorkflowOption keys) + the type=decision event; the decision artifact's server-owned signal_name drop asserted | AU-3, SI-10 | same |

Coverage note: UT tier covers 9/9 defined business scenarios for the handback + grounding-gate interaction (UT-001..004, 005..008, 011); wiring is per-design inherent — the handback runs over the SAME MCPClient the investigate dispatch already threads (both A2A and bridge paths), and the retired data-source ITs (004/009) were removed with the seam they proved.

## 4. TDD phases

- RED (done, superseded designs): the original data-source iterations (REST reader, then AgentSession-CRD reader) were implemented, review-looped, and retired on live-lane evidence — their record lives in §1.3 and on kubernaut#2817.
- GREEN (current design): sameUserReconnectResult handback on the status-preflight and race-barrier paths; the #2047 discover-side grounding writer (handback arms StateKeyReplayReconnected; successful rediscovery grounds with provenance).
- REFACTOR: extracted sessionActiveOrReplayResult for the barrier path (nestif gate), identity-compared against the error's driver name; retry-loop lock-step gates continuously green.

## 5. Wiring manifest

| Component | Entry point | Wiring location | Proving test |
|---|---|---|---|
| Same-user reconnect handback (status preflight path) | kubernaut_investigate tool dispatch | pkg/apifrontend/tools/ka_investigate_mcp.go rejectKnownActiveSession (both A2A root.go and bridge mcp_bridge.go construct this InvestigateConfig with the same MCPClient) | UT-AF-2817-001..003 + E2E-AF-2817-010 |
| Same-user reconnect handback (race-barrier path) | startKAInvestigation session_active barrier | pkg/apifrontend/tools/ka_investigate_mcp.go sessionActiveOrReplayResult (identity-compared) | UT-AF-2817-004 |
| Discover-side grounding writer | phase-guard after-callback (discover) | pkg/apifrontend/agent/phase_guard.go recordDiscoverWorkflowsCheckpoint | UT-AF-2817-005..007 |
| status/subscribe console banner keys | console client contract | pkg/apifrontend/handler/status_types.go BuildPhaseMetadata | E2E-AF-2817-020/030..032 + IT-AF-2817-007 |
| E2E metadata assertions | console client contract | test/e2e/apifrontend (local+fleet lanes) | E2E-AF-2817-020/030..032 |

Note: unlike the retired data-source designs, the handback content path has no separate production entry point to wire — it reuses the MCPClient + phase-guard chain every investigate/discover call already runs through, so the round-2 "A2A path not wired" blocker class is structurally closed.

## 6. Controls

FedRAMP: AC-4 (same-conversation binding), AC-6 (scoped capability, guidance
preserved for driven sessions), AU-2/AU-3 (artifact honesty + audit
attribution), SI-10 (input validation unchanged). SOC2: CC7.2 (journey
reconstruction). OWASP ASVS: V4.3 (session join semantics).
