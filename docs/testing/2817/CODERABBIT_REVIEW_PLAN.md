# CodeRabbit PR #2821 remediation plan (round 1 review, 2026-12-11)

Triage source: CodeRabbit review 6291011867 on kubernaut PR #2821 (3 major, 7 minor,
1 failed linked-issues gate). Every finding was verified against current code with
Engram before acceptance; none rejected outright. Items ordered by dependency.

## A. Production code fixes (majors)

### A1. Handback conversation must be able to run discovery (comment r4881549943, major)
Problem: `phaseGuardAfter` skips `recordDriverEntryState` for replay handbacks
(phase_guard.go:346-347), so `driverActive` stays false and `phaseGuardBefore`
rejects `kubernaut_discover_workflows` with `errNoActiveDriver` (phase_guard.go:197-199).
The grounding-by-rediscovery design (round-5 B1 fix) is unreachable: the joiner can
never re-run discovery, so present_decision stays blanked — the RCA failure one
layer deeper, exactly as CodeRabbit states.

Root cause: the "replays do not become drivers" rule (round-2 minor fix) predates the
approved pivot. Under the pivot (commit d3aa1f0c), a same-user handback RECONNECTS the
live session — KA authorizes the caller as the session holder — so this conversation
genuinely IS the driver. The old rule (stored-findings design, no lease) no longer
applies.

Fix (option b from CodeRabbit's list, consistent with pivot semantics):
- In `phaseGuardAfter`, record the driver entry for `session_replay` handbacks the
  same as any successful investigate entry (`recordDriverEntryState`). The handback
  result already carries `rr_id` + `session_id`, so state injection works unchanged.
- `recordInteractionMode` resets `StateKeyDiscoverWorkflowsSucceeded=false` and sets
  `Phase2Blocked` per declared mode — forcing the re-discovery-before-present ordering
  that grounding-by-rediscovery requires; no ordering change needed beyond that.
- `recordInvestigateGroundingState` still sets grounded=false for the handback alone
  (no content carried) — unchanged; grounding arrives only via discovery success.
- Update UT-AF-2817-008 (phase_guard_2817_test.go): a handback IS recorded as a
  driver entry now (assert driverActive=true, active rr_id/session injected); rewrite
  its rationale comment to the pivot semantics.
- Add UT-AF-2817-014 (plan-review amendment): after a handback AND the turn-start
  checkpoint clear (model reinvoking_runner.go's clearCheckpointFlags exactly:
  it clears BOTH StateKeyPhase2Blocked and StateKeyPhase3Blocked, at
  reinvoking_runner.go:313-336, invoked once per genuine turn by
  reinvokingRunner.Run at :92-100), the discover before-callback is admitted
  (no errNoActiveDriver, no errCheckpointBlocked), and after a successful
  discovery the present callback passes content (grounded via the writer),
  closing the loop end-to-end at UT level. The UT explicitly models both gate
  layers (driverActive from A1 + Phase2Blocked cleared at the genuine user turn,
  exactly as the live lane's reinvokingRunner does for the proven 2462-002 chain).
  RED-first.
- UT-AF-2817-006 gains one line: additionally pin driverActive=true after the
  handback (A1 behavior pinned at both gate layers).
- Update the round-2 rationale comment at phase_guard.go:343-347.
- Update TEST_PLAN §3 UT-008 row wording to the new semantics.

### A2. Discovery timeout must not ground the handback (comment r4881549951, major)
Problem: `HandleDiscoverWorkflows`'s timeout path returns
`DiscoverWorkflowsResult{Workflows: []WorkflowDetail{}, Count: 0}, nil`
(ka_tools.go:126-129) — indistinguishable from a genuine zero-workflow success. The
phase guard treats it as success; `groundHandbackOnRediscovery` grounds the joiner on
a timed-out (empty) discovery. Note: this same timeout is ALSO recorded as a
successful `StateKeyDiscoverWorkflowsSucceeded` at base revision — pre-existing
behavior CodeRabbit asks to correct within this change's scope.

Fix (result-marker variant, no signature change — checked callers: the A2A ADK
after-callback and the mcp bridge both consume the marshaled result map; an extra
omitempty bool is additive and harmless):
- Add `TimedOut bool \`json:"timed_out,omitempty"\`` to `DiscoverWorkflowsResult`
  (ka_tools.go); set true only on the DeadlineExceeded/Canceled branch.
- In `recordDiscoverWorkflowsCheckpoint` (phase_guard.go): a `timed_out` result
  returns EARLY, before ANY checkpoint side effect (plan-review amendment: the
  original skip-list was incomplete — recordDecisionSelectionContext must not run
  either, else the timed-out empty response overwrites the investigate-derived
  trusted selection context; DecisionArtifactStatus and the
  PresentationRequired/RecoveryCount resets must not run on a timeout either).
  Concretely: timed_out -> log + return, skipping steps (1) selection-context
  projection, (2) Phase3Blocked, (3) DiscoverWorkflowsSucceeded, (4)
  DiscoveryResult persistence, (5) groundHandbackOnRediscovery, (6)
  DecisionArtifactStatus, (7) Presentation resets. A timeout is not phase
  progress; nothing advances.
- UT-AF-2817-015: a handback followed by a timed-out discovery stays ungrounded
  (present blanked); a handback followed by a genuine zero-workflow success grounds
  (zero-workflow discovery IS legitimate evidence the joiner performed the call).
  Plan-review amendment: also pin the completion-recovery delta — pre-fix a
  timeout persisted an EMPTY discovery that discoveryFromState would read;
  post-fix it stays nil (the designed "no discovery" shape). State this in the
  UT comment so a future reader does not "fix" it back.

## B. Test fixes (majors + minors)

### B1. E2E-AF-2817-020 local-lane target (comment r4881549960, major; also unblocks
the linked-issues gate item for scenario 2)
Problem (ROOT CAUSE DECODED from the pod-log capture, /tmp/2817-focus-020.log):
the failing tool is kubernaut_remediate — NOT kubernaut_investigate — refusing
scope against kubernaut-system/memory-eater (Deployment, apps/v1) with
scope_state=unavailable, scope_reason=observation_missing from the retry branch
(scope_helpers.go:210). Three-step chain (all file:line verified):
1. The fixture's af_investigate entry (mock-llm.yaml:178-181) is scope-gated
   (caller: af, phase: investigation); the scope gate (detection.go:74-82)
   excludes it BEFORE keyword matching.
2. Phase inference can never reach "investigation" for the prompt "start
   investigation": phaseFromText requires the substring "investigate"
   ("investigation" lacks the trailing e) -> PhaseUnknown; uniqueAFPhase is
   ambiguous (multiple kubernaut_* tools) -> PhaseUnknown; the combined-text
   fallback hits "workflow discovery" in the embedded prompt.txt:62 BEFORE
   "investigate" -> PhaseWorkflowDiscovery. The fixture entry is dead for this
   prompt in every lane — no test has ever driven it.
3. The wildcard BUILT-IN afCreateRRDynScenario (scenario_af_create_rr.go:119-133,
   confidence 0.9, no caller/phase scope, matches "create a remediation request"
   from the system instruction prompt.txt:178) therefore wins and drives
   kubernaut_remediate on kubernaut-system/memory-eater — a target the local
   lane never deploys; the scope refusal was CORRECT production behavior.
   No local-lane wiring gap exists; the defect is entirely mock scenario
   selection.
B1 fix implications (verified):
- Precedence works: fixture scenario_selectors register at confidence 1.0
  (registry_default.go:202-208) vs the built-in's 0.9; Detect takes
  strictly-greater (registry.go:99) — the dedicated entry always wins on match.
- CRITICAL: the new af_console_journey_investigate entry must carry NO
  caller: and NO phase: fields — inheriting af_investigate's scope gating
  would kill it in the same gate. The YAML sketch below already omits them;
  keep it that way and say so in a comment so a future edit does not
  "consistency-fix" it back.
- The collision-free keyword stands (round-3 verified).

Fix: give 020 its own managed fixture + dedicated scenario instead of contending on
shared keywords or existing fixtures (both options CodeRabbit offered; the dedicated
option avoids per-spec contention under --procs, the suite's established pattern):
- e2e_suite_test.go: `EnsureManagedNamespace(k8sClient, "af-console-journey-e2e")`
  + `EnsureTestPods(..., "af-console-journey-e2e", "console-journey-target")`.
- test/fixtures/kubernetes/apifrontend/e2e/mock-llm.yaml: new scenario
  "af_console_journey_investigate", keywords ["console journey opens its investigation"],
  match_last_only, tool_call kubernaut_investigate {api_version: v1, namespace:
  af-console-journey-e2e, name: console-journey-target, kind: Pod, cluster_id:
  "__HUB_CLUSTER_ID__"}.
- CRITICAL (plan-review item 2): the scenario MUST be placed BEFORE the generic
  af_investigate entry in mock-llm.yaml, AND the keyword must not be a superset of
  any existing keyword — Registry.Detect keeps the FIRST-registered entry on 1.0
  confidence ties (scenarios/registry.go:99, document-order registration), and
  superset keywords degrade to 1.0 ties even when they match more text
  (documented trap: shared_e2e.go:966-972, ka_tool_call_e2e_scenario_test.go:30).
  Use the keyword "console journey opens its investigation" — not a substring or
  superset of "start investigation"/"investigate" — so detection is unambiguous
  without relying on yaml ordering. Place the entry above af_investigate anyway
  (belt and braces).
- 020 turn-1 prompt: "console journey opens its investigation".
- Keep the AFPodLog/event-dumping (diagnostics) — they proved the root cause.
- Verify on helios08 focused run before declaring green (local lane, ~25 min).

### B2. Fleet metadata spec hardening (three minors in one file)
- r4881549968 (banner fields unconditional): in E2E-AF-2817-030, drop the
  conditional; assert namespace non-empty, target non-empty, and alert_name ==
  "FleetConsoleMetaGrounding1" unconditionally. (The lane passed with the fields
  populated, so unconditional assertions are proven achievable.)
- r4881549971 (confidence numeric): in 032, assert the confidence type assertion
  succeeds (failure message "console contract: raw 0-1 decimal required") before
  the 0-1 range checks; nil or string ("80%") must fail.
- r4881549976 (options all objects): in 032, iterate ALL options asserting each is
  a map and carries workflow_id/name/description (not just options[0]).

### B3. Replay journey/validator strengthening
- r4881549991 (require findings, not just the marker): E2E-AF-2817-010 gets a third
  turn on the JOINING conversation driving the existing "fleet replay decision"
  selector chain (reconnect handled by the handback; then discovery, then present),
  asserting a type=decision artifact + investigation_summary grounded content for
  the original RR on the joining stream. Keep the marker + no-fallback
  assertions, and add a no-`from_tool`-literal assertion: the
  investigation_summary content and decision artifact on the joining stream
  must not contain the substring `from_tool` (mirrors the mock's
  unresolved-template guard, repeat_tool_call_test.go:1504).
  This also end-to-end proves A1's driver-entry fix on the live lane.
- r4881549984 (selector chain order): verify `fleetAF2817DecisionSelector`'s chain
  advancement matches the proven `fleetAFStructuredDecisionSelector` pattern
  (RepeatToolCall semantics; first tool call = reconnect WITH FallbackArguments,
  $from_tool references resolve against THIS turn's investigate response only).
  Verified NOT drifted (plan review): the selector mirrors the structured-decision
  precedent exactly (RepeatToolCall, reconnect-first with FallbackArguments,
  $from_tool resolution against the CURRENT turn's investigate response); the
  redundant reconnect on the joining conversation is idempotent (KA
  authorizeActiveDriver -> "reconnected") and needs no dedicated variant.
  ONE FIX (plan-review item 6): the present args use
  session_id: "$from_tool:kubernaut_investigate:rr_id" — resolves to the RR id,
  not a session id. Point it at :session_id (the handback resp carries the
  reconnected session id) so the join-decision artifact does not carry a
  deliberately wrong session field.
- r4881550003 (artifact identity in validator): `validateFleetAFLeaseGuidance`'s
  replay gate must check each content artifact's ContextID == binding.ContextID
  (and TaskID != binding.TaskID, the existing second-caller rule) before admitting
  it on replaySeen — reading event.ContextID DIRECTLY (not via fleetAFStatusParts,
  whose either/or shape would miss an artifact on a both-shape event). Add a
  mismatched-artifact case to UT-AF-2817-011 (fleet lane unit table): marker +
  artifact with foreign contextID -> rejected.
  Out-of-scope note: 2462-004's own inline retirement loop has the identical
  unbounded race r4881549996 fixes — fix that one too while in the file (it is
  the same one-liner) but note it separately in the commit message.
- r4881549996 (retirement race): `retireFleetAFNonTerminalRRs` polls each deleted RR
  by name with the same client until NotFound (bounded ~30s) before returning.

## C. Linked-issues gate (CodeRabbit "Failed pre-merge checks")
1. Scenario 1 (variant b): the #2817 acceptance criteria must be amended in writing
   to the handback+rediscovery design. Action: post the amendment comment on
   jordigilh/kubernaut#2817 documenting the user-approved pivot (2026-12-10
   decision), citing the live-lane evidence that closed the original data-source
   designs, and pointing at the TEST_PLAN §1.3 record.
2. Scenario 2: resolved by B1 making E2E-AF-2817-020 pass (turn-1 rr_id bind +
   continuity exercised). No issue-text change needed beyond the scenario-1
   amendment.

## D. CI triage (from the earlier check failure — folded into this plan)
- Lint (Go Services) failed on govulncheck with findings exclusively in files this
  PR does not touch (infrastructure/, mcpclient, streaming; stdlib http2/idna
  paths) while main's last-executed lint run passed at 19:03Z the same day. VulnDB
  drift is the prime suspect; no action in this PR (comment reply on the failing
  check if CodeRabbit re-flags; otherwise infra follow-up).
- Unit Tests (apifrontend) failed with exit 2 but the identical invocation passed
  locally (31 suites, --race, 8 procs, green). Re-check the CI log once the run
  completes (rate-limited during triage); if a real spec failed, triage on evidence;
  if infra flake, note and re-run.

## E. Verification gates (after implementation)
1. Local: go build/vet/lint 0, affected UT suites green (tools/agent full runs),
  make lint-test-patterns lint-tdd-compliance (plan-review item 8).
2. helios08 focused local lane: E2E-AF-2817-020 green (B1 proof).
3. helios08 full fleet lane: 17/17 (15 prior + replay-journey strengthening must
   not regress; 010's three-turn shape re-run).
4. Implementation review subagent (adversarial, Engram-grounded) loop; plan-review
   loop before implementation per the standing directive.
5. Commit/push; PR watch re-arms CI; reply inline to each CodeRabbit comment with
   the resolved action (A1/A2/B1/B2/B3 mapping), including linked-gate evidence.

---

## CodeRabbit review round 2 (review 6291862708 @ aa9c1b7ed) — remediation plan

Triage: 3 majors, 1 minor, 1 outside-diff, 3 linked-issues items. All facts
below verified against code (file:line in this section) or held for
empirical lane evidence where the code cannot decide.

### CR2-N1 (major, r4882241477 — mock-llm.yaml:193-194: severity grounding
for the dedicated local target)
Code fact: checkRRScope validates managed/unmanaged identity only
(pkg/apifrontend/tools/scope_helpers.go:141-229: nil-checker fail-closed at
:153, identity retry loop at :172+, ScopeVerifiedManaged passes at :215) —
the scope gate needs NO Prometheus rule. CodeRabbit's claim that triage
needs an observation/severity source is UNDECIDED from code alone: the
memory-eater refusal died at observation_missing (scope_reason field) for a
target that was never deployed; no local spec has ever driven a fresh
kubernaut_investigate New-RR create to completion.
CORRECTED (plan-review round 1, F1): CodeRabbit is right and the code
DECIDES it — the original "no local spec has ever driven a fresh
investigate" claim was false (structured_decision_e2e_test.go groundSession
and progressive_flow_e2e_test.go E2E-AF-1407-002/1408-001 all drive fresh
New-RR creates to grounding IN the local lane), and each of those runs on a
DEDICATED grounding rule precisely because an ungrounded fixture fails:
createRRForInvestigation -> HandleCreateRRWithHooks ->
resolveCreateRRSeverity FAILS CLOSED with ErrSeverityUndetermined when the
Triager finds no correlating evidence (af_create_rr.go:404-443, both the
nil-Triager and empty-severity paths; nil-Triager fail-closed twin pinned
at ka_remediate_test.go:104-111). No rule in SeverityTriageAlertRulesYAML
targeted af-console-journey-e2e/console-journey-target, so without one the
fixed 020 cannot clear triage and cannot create its RR — the #1839 lane
convention (every sibling investigate fixture got a dedicated rule)
applies exactly.
DECISION (settled): add the rule unconditionally — ConsoleJourneyGrounding
in SeverityTriageAlertRulesYAML, AFInvestigateGrounding's shape
(for: 0s + vector(1), never stale), labels namespace=af-console-journey-e2e,
kind=Pod, name=console-journey-target, severity=warning. The c40d19120
local lane therefore CONFIRMS rather than decides: 020 there is expected to
fail with ErrSeverityUndetermined (scope passes — checkRRScope is
identity/presence-only, scope_helpers.go:144-243; observation_missing is
the presence-first "resource not found" reason,
pkg/shared/scope/manager.go:105/:271-316), and the focused rerun at the new
head proves the rule closes it.

### CR2-N2 (major, r4882241469 — phase_guard.go:674: bind replay grounding
to the reconnected RR)
Code facts: groundHandbackOnRediscovery (phase_guard.go:665-685) grounds on
ANY successful discover_workflows while armed; recordHandbackReconnection
(:416-426) stores only the boolean arm; DiscoverWorkflowsResult carries NO
rr_id (ka_tools.go — LiveSelectionContext has no rr_id member), so the
binding cannot come from resp alone. phaseGuardBefore/After DO have the
call's inputArgs (the after-callback already passes inputArgs to
recordDriverEntryState at :346-352) and discover's args carry rr_id
(fleetAF2817DecisionSelector chain, fleet_mode_support_test.go).
FIX (minimal, keeps every passing UT green):
1. recordHandbackReconnection ALSO stashes the handback's rr_id from the
   handback resp ({rr_id, session_id} — same source A1's driver entry
   uses) into a NEW state key (e.g. StateKeyReplayReconnectedRRID) next to
   the arm flag; write "" when not reconnected (same reset semantics as
   the flag itself — every investigate rewrites it).
2. phaseGuardAfterTool passes the discover call's inputArgs into
   recordDiscoverWorkflowsCheckpoint; the checkpoint extracts args' rr_id.
   (Plan-review nit: this WIDENS phaseGuardAfterTool's signature
   (phase_guard.go:361 -> ctx, toolName, inputArgs, resp, callErr) and its
   single call site at :336 — phaseGuardAfter itself already receives
   inputArgs (:309) and it is the one caller; no other callers exist
   (grep-verified). Test callbacks wrap phaseGuardAfter unchanged.)
3. groundHandbackOnRediscovery reads the stashed handback rr_id and
   compares: match -> ground + consume the arm (current behavior); MISMATCH
   -> do NOT ground, do NOT consume the arm (the genuine retry on the right
   RR can still ground), log at Info with both rr_ids (AU-3 observable — a mismatch is not an error condition; impl-review nit resolved in favor of the implementation).
   Stash empty (replay without rr_id in resp) -> current behavior (ground:
   the arm itself proves the handback; the handback resp carries rr_id in
   every real KA path per ka_investigate_mcp.go:968-979, so the empty case
   is defensive only).
4. UT: extend UT-AF-2817-015's spec (or add UT-AF-2817-016) with the
   mismatch case: armed handback + successful discovery with a DIFFERENT
   rr_id -> NOT grounded, arm STILL SET; then discovery with the matching
   rr_id -> grounded. RED-first.
The timeout early-return (A2) stays FIRST: a timed-out discovery never
reaches the identity comparison.

### CR2-N3 (major, r4882241469 — replayed decisions grounded without the
findings they cite)
Design reply, no code change: the design picks CodeRabbit's option (a) —
the joining conversation IS delivered the original RR's findings. After the
handback, the re-presented decision content is the server-built artifact
from the RR's STORED selection context/decision state (the #2047 trusted
structured facts — DecisionSelectionContext projected by
recordDiscoverWorkflowsCheckpoint's decodeTrustedSelectionContext), and the
join-decision journey asserts the investigation_summary CONTENT for the
original RR on the joining stream (E2E-AF-2817-010 turn 3,
fleet_session_replay_2817_test.go:148-179: decisionJoin + summaryJoin both
asserted non-empty, plus the no-from_tool guard). No narrative is invented
and none is cited without delivery: UT-AF-2817-005 pins handback-alone
never grounds; UT-AF-2817-006 pins the grounded rediscovery provenance;
UT-AF-2817-007 pins discovery never grounds a non-handback. CR2-N2's
identity binding closes the remaining hole (grounding on a DIFFERENT RR's
discovery).

### CR2-N4 (minor, r4882241461 — phase_guard_2817_test.go:196: assert the
before-callback permits the tool call)
CORRECTED (plan-review round 1): the original code facts were wrong.
phaseGuardBefore DOES short-circuit blocked gated calls — a blocked call
returns a NON-NIL result map {"error": errCheckpointBlocked} with a NIL
error (phase_guard.go:212, same shape at :199 for errNoActiveDriver), and
per its own contract (:160-164) a non-nil result stops the actual tool
call. So there IS a rejection result value. Also, "args stay unmodified"
only holds because UT-014's fixture args pre-carry rr_id — injectStoredRRID
runs at :202 BEFORE the checkpoint gate (:209-214) and would otherwise add
one. UT-014 gets:
- NEGATIVE pre-step: with Phase2Blocked still set, beforeCB returns
  {"error": errCheckpointBlocked} with nil error (tool never runs); the
  fixture args pre-carry rr_id so the stored-rr_id injection is a no-op
  (asserted as a precondition).
- POSITIVE: after the modeled clear, the admitted call returns
  (nil, nil) — no short-circuit result, nil error.

### CR2-N5 (outside-diff, mock-llm.yaml:224 — af_investigate_resume sends
session_id only; the handler requires rr_id)
VERIFIED TRUE: resolveInvestigationRR rejects session_id-only calls
(ka_investigate_mcp.go:484-490: "rr_id or api_version/kind/name required").
The resume selector has never produced a real continuation; specs depending
on it (020 turn 2, streaming_test.go:509 progressive t2, session_lifecycle)
pass only because their state assertions accept any valid terminal state of
a rejected call.
FIX: af_investigate_resume gains `rr_id: "$from_tool:kubernaut_investigate:
rr_id"` (resolves from the conversation's prior investigate response — the
same cross-turn resolution af_investigate_resume already uses for
session_id); session_id stays as a hint. 020's turn-2 assertion is
strengthened from "any valid task state" to "the continuation produced an
investigation-bearing event on the same conversation" (artifact-update or
status event referencing the bound rr_id OR the replay marker under the
same-user handback). BLAST RADIUS: streaming/session_lifecycle specs drive
the same selector in the local lane — the focused/local rerun proves none
regressed; the lane's 241-green baseline is the comparator.

### Linked-issues gate (3 items)
1. Scenario 2 (020 terminal-state requirement): resolved by 020 PASSING at
   the fixed fixture (local lane at c40d19120 decides; if CR2-N1's second
   branch fires, add the rule and rerun). No written removal of the
   terminal-state requirement is sought — dismiss-to-terminal stays pinned
   where it is E2E-provable.
2. Scenario 1 (handback-plus-discovery amendment): DONE — posted on #2817
   (issuecomment-7607339706, 2026-12-10 user-approved pivot record).
3. Scenario 3 (stabilization_window, validity_deadline, ea_phase,
   cluster_id): disposition to record IN WRITING on #2817 once the focused
   rerun confirms the cluster_id strengthening below —
   - ea_phase: proven on the wire by IT-AF-1460-011/012/015
     (pre-existing), referenced by this PR's IT-AF-2817-007 row.
   - stabilization_window / validity_deadline: UT/IT-proven keys
     (UT-AF-1460-006, UT-AF-1959-001/002, UT-AF-1426/1403); E2E OUT OF
     SCOPE — the E2E lanes drive no execution-approval-window journey that
     would carry them on the A2A wire; deferring to the IT tier is the
     documented scope cut.
   - cluster_id: E2E-AF-2817-030's banner cluster equality check
     (currently gated on non-empty) is made UNCONDITIONAL (assert present
     AND == hubClusterID — the grounding RR is hub-attributed on the fleet
     lane); the focused fleet rerun proves it. If the field proves empty on
     the real banner, fall back to documented out-of-scope WITH that
     observed evidence, never with a silent conditional.

### Execution order
1. Implement CR2-N2 + CR2-N4 + CR2-N5 + the 030 cluster_id strengthening
   (code complete regardless of N1's branch).
2. Local lane result at c40d19120 CONFIRMS CR2-N1 (the rule is already
   added: settle-outcome decision recorded above).
3. Focused reruns at the new head: fleet 010/02462-004/030 + local 020
   (+ streaming/session_lifecycle regression watch).
4. #2817 scenario-3 written disposition; inline CodeRabbit replies (all
   round-1 + round-2 threads); re-arm PR watch.

---

## CodeRabbit review round 3 (review 6292720109 @ 0f6cf6a06) — remediation plan

Triage: 1 major (r4882943745, phase_guard.go:649), plus the standing
linked-issues gate. Facts verified against code before this section was
written.

### CR3-N1 (major, r4882943745 — after the initial grounding consumes the
arm, a discovery of a DIFFERENT RR can still clobber the checkpoint)
Code facts:
- groundHandbackOnRediscovery (phase_guard.go:~665-690) consumes the
  reconnection arm when it grounds but does NOT clear the rr_id stash
  (StateKeyReplayReconnectedRRID is rewritten only by the next
  kubernaut_investigate via recordHandbackReconnection, or cleared by
  clearDriverSessionState on a session-terminal tool — verify write set).
- recordDiscoverWorkflowsCheckpoint (phase_guard.go:~610-660) writes the
  selection-context projection, Phase3Blocked, DiscoverWorkflowsSucceeded,
  DiscoveryResult, DecisionArtifactStatus and the presentation resets on
  EVERY successful non-timeout discovery, with no rr_id binding — so after
  grounded rediscovery of A, a later discovery of B in the same driver
  session replaces A's trusted selection context and DiscoveryResult with
  B-derived data while the conversation remains grounded for A, and
  blankReplayedOptionsWithoutDiscovery accepts B's non-nil result —
  B-derived options could flow into present_decision for A. CodeRabbit's
  own severity assessment: not unauthorized execution, but a
  data-integrity hole. VALID.
- Round-2 design tension (must be reconciled deliberately, not silently):
  round 2's N2 fix bound only the GRPOUNDING WRITER; its implementation
  review verified that "the wrong-RR discovery did write the ordinary
  checkpoint" and UT-AF-2817-016 pins that behavior (a By-step asserts
  Phase3Blocked is still set after the mismatched-armed discovery). Round
  3 requires the CHECKPOINT ITSELF to be bound. The stricter semantics
  win: while this conversation's replay identity governs (arm armed OR
  GroundedReplay provenance set) and the stash identifies the replay RR,
  a discovery whose rr_id mismatches skips EVERY checkpoint write.
  UT-016's wrong-RR While-Armed paragraph asserts (a) no grounding —
  unchanged, (b) arm kept — unchanged, and the obsolete "the wrong-RR
  discovery did write the ordinary checkpoint" sub-assertion is REPLACED
  by "the mismatched discovery writes nothing" (now provable by absence,
  not by a specific flag value).
FIX (checkpoint identity guard):
1. In recordDiscoverWorkflowsCheckpoint, immediately after the A2
   timed_out early-return and BEFORE recordDecisionSelectionContext:
   read the stash; if stash != "" and the discover call's rr_id
   (discoverCallRRID(inputArgs)) != "" and they DIFFER and
   armedOrGroundedReplay(state) — arm (StateKeyReplayReconnected) true OR
   StateKeyGroundedReplay provenance true — log at Info with both rr_ids
   (AU-3 observable, a mismatch is not an error condition) and RETURN:
   no checkpoint write of any kind. Matching rediscovery proceeds
   unchanged (no lockout); the guard is inert for every non-replay
   session (stash "" — recordHandbackReconnection rewrites it on every
   investigate).
2. New helper armedOrGroundedReplay(state) — reads the two flags; ErrState
   (key-not-exist) is the false case for each, no error surface. The
   stash read is STRING-TYPED (stash, _ := v.(string)) — an untyped any
   read makes nil != "" true on key-absence, arming the outer condition
   with no identity stored (plan-review nit; currently unreachable
   because recordHandbackReconnection always Sets, but the typed read
   removes the trap).
3. UT reconciliation:
   - UT-AF-2817-016 (AMENDED per plan-review round 1 — the original
     by-absence wording was factually wrong): the handback investigate's
     recordInteractionMode PRE-SETS DiscoverWorkflowsSucceeded=false
     (phase_guard.go:856), so that key EXISTS as false at the mismatch
     point. The mismatched-while-armed paragraph asserts, instead of the
     obsolete Phase3Blocked-still-set sub-assertion (currently RED at
     phase_guard_2817_test.go:305 — this reconciliation IS the outstanding
     RED step of this plan):
       (a) DiscoverWorkflowsSucceeded is still FALSE (not absent);
       (b) StateKeyDiscoveryResult is ABSENT (ErrStateKeyNotExist — its
           sole writer is the checkpoint at :665, and the first guard
           write target precedes any other writer);
       (c) StateKeyPhase3Blocked is ABSENT — this doubles as the
           PLACEMENT PROOF: in this test nothing else ever writes
           Phase3Blocked, so its absence proves the guard returns BEFORE
           the FIRST checkpoint write (:657). UT-018's equality checks
           alone cannot catch a guard misplaced after any write whose
           value a partial write would reproduce identically
           (plan-review major: partial-write regression gap).
     The no-grounding + arm-kept assertions stay.
   - NEW UT-AF-2817-018 (the round-3 sequence proper): handback ->
     matching rediscovery grounds (arm consumed, checkpoint written,
     snapshot DiscoveryResult) -> mismatched discovery: DiscoveryResult
     UNCHANGED (equal to snapshot), grounding survives -> repeating
     MATCHING rediscovery still writes normally (count=7 differs, result
     replaced) — no lockout.
4. Write-set verification (CLOSED by plan-review round 2 — verified
   answers, not open questions):
   (a) StateKeyReplayReconnectedRRID writers: recordHandbackReconnection
   (:437) + clearDriverSessionState (:934); NEITHER runs at grounding, so
   the stash genuinely survives the initial grounding.
   (b) A fresh non-handback investigate re-opens the guard completely:
   recordHandbackReconnection rewrites the stash to "" (:437),
   recordInvestigateGroundingState sets GroundedReplay=false (:464), and
   DiscoverWorkflowsSucceeded resets false (:856) — all three on the same
   investigate callback.
   (c) GroundedReplay readers: armedOrGroundedReplay (the new guard) and
   replayGrounded (blankReplayedOptionsWithoutDiscovery :1320->:1340);
   NEITHER is starved — GroundedReplay is only ever set true inside a
   checkpoint that already persisted a DiscoveryResult, so the M1
   blanking rule's "no discovery result" condition cannot fire against
   the guarded flow. StateKeyReplayReconnectedRRID readers: the grounding
   writer's mismatch branch (:698) and the new identity guard only.
   Accepted corner (recorded, not starvation): kubernaut_reconnect
   rewrites the ACTIVE rr_id but NOT the stash (only kubernaut_investigate
   rewrites it — phase_guard.go:921-929 comment); a bare reconnect thus
   leaves the stash + GroundedReplay pair intact and the checkpoint stays
   bound to the last handback RR — correct under replay-identity
   semantics, and recoverable by an explicit investigate of the new RR.
Non-goals: no change to the grounding writer's mismatch-log arm-kept
semantics (round 2, reviewed); no change to present_decision's blanking
readers; no rr_id validation in phaseGuardBefore (the harness gate keeps
its current scope — the checkpoint guard covers this finding's data
integrity).

---

## CodeRabbit review round 4 (review 6299507987 @ 88d675411) — remediation plan

Triage: 1 major (r4888383104, comment on this plan file's round-3 section at
476-478). Facts verified BEFORE this section was written:

### CR4-N1 (major — the mismatched discovery RESPONSE still reaches the model)
Code facts (Engram-verified):
- The round-3 checkpoint guard (1329a14eb) preserves A's state on a
  mismatched discovery, but phaseGuardBefore ADMITS the call (no rr_id
  validation at :202-214; injectStoredRRID only fills OMITTED ids) and the
  after-callback passes B's response through to the model unchanged — the
  model SEES B's workflows.
- blankReplayedOptionsWithoutDiscovery (phase_guard.go:1339-1353, body
  verified) blanks options ONLY when StateKeyDiscoveryResult is nil/absent
  — it never validates option CONTENTS against the stored discovery. In a
  replay-governed conversation grounded for A (A's DiscoveryResult
  present), a model that echoes B's options into present_decision passes
  the blanking guard: B-derived options reach A's decision artifact.
- Conclusion: VALID — the residual leak is the response reaching the model
  at all. The correct cut is the review's own ask: reject the mismatched
  discovery BEFORE it runs.
FIX (before-callback rejection):
1. New const errReplayDiscoveryMismatch (lowercase message mirroring the
   errCheckpointBlocked family's style, e.g. "remediation request mismatch
   — this conversation's replay grounding is bound to another remediation;
   call kubernaut_investigate with the rr_id you want to investigate, then
   rediscover workflows"). The message DIRECTS TO kubernaut_investigate —
   the supported re-target path, which rewrites the stash via
   phase_guard.go:437 — and does NOT embed the stashed rr_id (a const
   cannot carry a per-session id; embedding a formatted id in the map
   value would break the const-map-exact-match contract the existing UTs
   pin, diverging from the only three precedents in the file, :48/:55/:64).
   The stashed RR stays observable as a structured field on the phase-guard
   log line, mirroring :211's logger.Info shape ("reason",
   "replay_rr_mismatch", "stashed_rr_id", <stash>) — AU-3/SOC2 CC7.2
   observability without touching the pinned contract.
2. In phaseGuardBefore, for kubernaut_discover_workflows ONLY, placed
   AFTER the driverIsActive gate (:197-200), AFTER injectStoredRRID
   (:202), and AFTER the checkpoint gate (:209-214) — ordering decision
   (plan-review F2): a call that is BOTH mismatched and checkpoint-blocked
   returns errCheckpointBlocked exactly as UT-014 pins (:198-201), so the
   rejection fires only on calls that would actually EXECUTE (a blocked
   call never runs, so the after-guard never sees it — the two layers
   stay aligned on the same call set) — when armedOrGroundedReplay(state)
   AND the stash (StateKeyReplayReconnectedRRID, string-typed) is
   non-empty AND the call's rr_id AS INJECTED differs from the stash:
   return map[string]any{"error": errReplayDiscoveryMismatch}, nil — the
   short-circuit contract stops the tool call; the model never sees B's
   response.
   Rationale (plan-review F1, replacing the false "never false-reject"
   claim): matching discovers and handback-conversation omitted-id
   discovers (injected with the handback's own RR) are admitted. The ONE
   injected-mismatch case is the cross-RR reconnect: a bare
   kubernaut_reconnect(B) rewrites StateKeyActiveRRID without rewriting
   the stash (:969-973), so the model's next omitted-id discover gets B
   injected and the rejection fires. That rejection is CORRECT, not a
   false-reject: cross-RR reconnect is a misuse of reconnect (its
   supported shape keeps the same driver session, prompt.txt:122; KA
   validates only existence, ka_interactive_test.go:333-378) and letting
   discover(B) run there is exactly the foreign-options leak this round
   closes. The error message must NAME the stashed RR and direct the
   model to kubernaut_investigate as the supported re-target path (the
   investigate callback rewrites the stash via :437, clearing the
   mismatch) — the model then has an actionable instruction, not a bare
   error.
3. The after-callback checkpoint guard STAYS as defense-in-depth. Its
   remaining role (plan-review F1d — the reconnect corner is no longer
   its example, because the before-callback now preempts that corner):
   covering any path that bypasses the before-callback entirely, and
   preserving state integrity if the rejection contract itself regresses
   (the placement proof UT-016(c) keeps that property observable).
4. UT-AF-2817-019 (RED-first): replay-governed, stash set, checkpoint
   flags CLEARED (plan-review F3 — the post-handback default is
   Phase2Blocked=true via recordInteractionMode :870, so the test must
   model the genuine-turn clear exactly as UT-014 does at :205-206 before
   any admission case), then: explicit mismatched rr_id -> beforeCB
   returns {error: errReplayDiscoveryMismatch} with nil error (tool
   short-circuited); matching rr_id -> admitted (nil, nil); OMITTED rr_id
   while replay-governed -> admitted (the stored-rr_id injection makes it
   the handback's own RR) and the after-callback then grounds on it; a
   MISMATCHED call with Phase2Blocked still SET -> errCheckpointBlocked
   (the UT-014 contract has priority — pins the F2 ordering); a FOREIGN
   discovery in a NON-replay conversation (after a fresh non-handback
   investigate cleared the stash) -> admitted (guard inert).
   NEW UT-AF-2817-020 (plan-review F1c — pin the cross-RR reconnect
   corner): handback(A) -> kubernaut_reconnect with rr_id=B via afterCB
   (rewrites StateKeyActiveRRID, not the stash) -> omitted-rr_id discover
   through beforeCB (B injected, flags cleared as genuine-turn) ->
   returns {error: errReplayDiscoveryMismatch}, nil — the reconnect-misuse
   path errors instead of leaking B's response.
5. UT-016/018 adjustment check (RESOLVED — plan-review round 2 verified
   against the harness at NewPhaseGuardForTest, phase_guard.go:1356-1362):
   beforeCB and afterCB are SEPARATE callbacks in the test harness;
   UT-016/018 use afterCB only (:293/:377) and no UT in the old set drives
   a mismatched discover through beforeCB. NO changes to the existing UTs;
   UT-019/020 own the before-callback contract.
Non-goals: no rr_id validation for other tools; no options-content
validation at present time (the harness-family error contract is the
designed prevention surface for the model; present-time validation of
option contents vs stored discovery is a separate, larger design question
out of #2817's scope — recorded as a follow-up note for the team, NOT
implemented here). The follow-up's motivating residual, named precisely
(plan-review F4): a reconnect-path sequence — reconnect(B) after the arm
is consumed post-grounding, then a discover whose rejection contract has
regressed or been bypassed — leaves B's response visible while A's
DiscoveryResult stays present, so NEITHER the blanking rule NOR the
checkpoint guard blanks the echoed options; only present-time
options-vs-stored-discovery validation would close that. Until then the
before-callback rejection is the single prevention surface, which is why
the after-guard stays as defense-in-depth (item 3).

---

## CodeRabbit review round 5 (review 6302083720 @ 8aa66a91e) — remediation plan

Triage: 1 major (r4890374714, phase_guard.go:248-251). Facts verified BEFORE
this section was written:

### CR5-N1 (major — replay-handback RACE: a concurrent discovery response for
another RR reaches the model)
Code facts:
- ADK runs the tool calls of ONE model response CONCURRENTLY. Citation
  amended per plan-review round 1 (the original cited the v1.0.0 INDIRECT
  dependency's line numbers; production imports adk/v2): in
  google.golang.org/adk/v2 (go.mod:67) base_flow.go:1163-1176 builds the
  task slice behind a span labeled "parallel tool calls" (:1164);
  platform.RunTasks fans them out (:1355; the task slice builds at :1178); the barrier is
  platform/exec.go:87-100 (sync.WaitGroup, one goroutine per task,
  unbounded, errors per-call isolated — no sibling cancels another);
  kubernaut installs no custom TaskRunner (no WithTaskRunner in the repo).
  So a kubernaut_discover_workflows(B) emitted beside a
  kubernaut_investigate(A) genuinely overlaps it.
- The round-4 before-callback rejection validates at CALL-START state. In
  the race, the discovery's before-callback runs BEFORE the investigate's
  handback is recorded (the conversation is not yet replay-governed) -> the
  call is admitted; the discovery completes AFTER recordHandbackReconnection
  armed the conversation; its after-callback (phaseGuardAfterTool) runs the
  round-3 checkpoint guard, which skips ONLY the STATE WRITES and passes the
  successful response through — B's workflow list reaches the model in A's
  replay conversation. The race violates the guard's own stated invariant
  (phase_guard.go:229-234 comment). VALID.
- Response-replacement mechanism exists and is designed-for (citations
  corrected per plan-review round 1: the semantics comment lives at
  phase_guard.go:338-347, not :300-308 — that range is
  presentDecisionRequiresDiscoveryFirst's body): v2
  invokeAfterToolCallbacks (base_flow.go:1437-1452) returns a non-nil
  result immediately and stops the chain, and the response swap lands at callTool :1408-1413, making the
  override the model-visible FunctionResponse. Trade-off, stated fully:
  the override skips afterLog for that call — but root.go:96 registers
  afterAudit BEFORE afterPhase, so the foreign discovery's completion is
  STILL AUDITED; the guard's Info log (reason
  "replay_rr_mismatch_after", stashed_rr_id) is the observable bridge
  from the audit event to the guard decision (AU-3, SOC2 CC7.2), a
  STRONGER story than the plan originally told. The before-callback's
  blocked result maps already produce exactly this model-visible shape
  (phase_guard.go:251).
- Serial-ordering nuance (recorded, NOT this finding's scope): when the
  model emits discover(B) FIRST and ADK completes it before investigate(A)'s
  handback, B's response passes legitimately (the conversation was not
  replay-governed at response time) and the model may later echo B's options
  — the present-time option-CONTENT validation gap already recorded as the
  round-4 F4 follow-up. This plan closes the RACE window only.
FIX (after-callback revalidation + response override):
1. In phaseGuardAfter, immediately after computing toolName/isSuccess and
   BEFORE any other handling (the investigate-grounding recording must stay
   first-safe: it is gated on investigateTool, no interaction): for a
   SUCCESSFUL kubernaut_discover_workflows call, re-run
   replayDiscoverMismatch(state, inputArgs) against the CURRENT state —
   which may have changed since call-start (the race) — and on mismatch
   log at Info (reason "replay_rr_mismatch_after", stashed_rr_id) and
   RETURN (map[string]any{"error": errReplayDiscoveryMismatch}, nil): the
   override replaces B's response with the SAME rejection shape the
   before-callback produces, so the model-visible contract is uniform. The
   early return also guarantees no checkpoint writes for that call
   (subsuming the round-3 guard's skip for the after-validated case; the
   round-3 guard remains as defense-in-depth for any state-write path the
   override would not cover, e.g. a future after-callback ordering change).
2. No change to replayDiscoverMismatch, the before-callback, or the round-3
   guard's logic — the fix reuses the helper; the before/after layers now
   assert the same invariant at both edges of the call.
3. toolCallSucceeded gating: the revalidation only runs for successful
   calls; a before-rejected call's after-callback (if invoked at all) sees
   the {"error": ...} map and fails toolCallSucceeded -> no double handling.
   The override is also nil-args-safe (nil rr_id -> no mismatch -> pass).
4. UT-AF-2817-021 (RED-first): the race shape at unit level —
   (a) armed path: handback, then a discover afterCB call with a mismatched
   rr_id (bypassing beforeCB, as UT-016 already does) must now RETURN the
   override map ({"error": errReplayDiscoveryMismatch}, nil err) IN ADDITION
   to writing nothing;
   (b) grounded path: after grounded matching rediscovery, the mismatched
   afterCB (UT-018 leg-2 shape) likewise returns the override;
   (c) matching discovery still returns (nil, nil) through afterCB.
5. STRENGTHEN UT-016/018: their mismatched afterCB calls currently discard
   the result map; they now capture it and assert the override (they become
   the armed/grounded pins for the returned shape, (a)/(b) above).
6. E2E proof obligation: the fleet 010 join-decision journey's discovery is
   matching by construction (rr_id resolved from the handback response) —
   unaffected; a focused fleet-2817 rerun at the new head confirms (the
   prior full-fleet and focused lanes stay the baseline).
Stale-state companion fix (plan-review round 1, minor — a reachable state
the original plan missed): in the SERIAL ordering inside the same
concurrency scenario — discover(B) completing PRE-handback —
recordDiscoverWorkflowsCheckpoint writes B's StateKeyDiscoveryResult
(:705) and only the handback's recordInteractionMode resets
DiscoverWorkflowsSucceeded (:915) and overwrites the selection context
(:512); StateKeyDiscoveryResult's single writer (:705) never clears it,
and completion-coordinator's discoveryFromState (completion_coordinator.
go:50/:138) later pairs it with activeRRID (A) inside
BuildRecoveredDecisionArtifact (:64-71) — a business-outcome recovery
artifact can carry B's options tagged to RR A if the session ends
pre-rediscovery. FIX TAKEN (not deferred to a follow-up): on a reconnected
handback, recordHandbackReconnection CLEARS StateKeyDiscoveryResult
(mirroring the :912-917 reset discipline) so no foreign discovery result
can survive into a replay conversation's state; UT-AF-2817-022 pins it
(handback -> StateKeyDiscoveryResult absent).
Non-goals: serializing discovery with investigate (the reviewer's
alternative — rejected for its BLAST RADIUS, per plan-review round 1: v2
does support a custom runner, platform.WithTaskRunner (exec.go:50; its TaskRunner doc comment
  :25-37,
serial execution is a documented supported mode), but it serializes ALL
tool calls globally — a perf and behavior change for every unrelated
tool — while the override is a local, uniform-contract change);
present-time option-content validation (still the recorded round-4 F4
follow-up).
