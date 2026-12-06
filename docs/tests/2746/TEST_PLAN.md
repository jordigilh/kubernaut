# Test Plan — Issue #2746: Interactive discover returns stale cached RCA and crashloop classification/catalog action-type mismatch

IEEE 829-2008 hybrid. Ephemeral plan for the fix branch `fix/2746-stale-cached-rca-crashloop-mismatch`.

## 1. Scope

Two independent facets spun off from #2730:

- **Facet 1 (stale cached RCA presentation).** A bridge-driven `discover_workflows`
  that reuses a stored RCA can short-circuit Phase 3 inside
  `Investigator.RunWorkflowDiscoveryFromRCA` without a fresh catalog query, via two
  traced routes: (a) the authoritative human-review decision returns the stored
  result unchanged — a prior cycle's result can still carry its `WorkflowID`
  (#2745 keep-workflow semantics) with a non-`completed_selected` typed status;
  (b) the target API-version validation gate's exhaustion exit
  (`apiVersionGateExhaustion` → `markRCAIncomplete`) clears the workflow fields,
  types the result `not_started`/`rca_incomplete`, and requests human review.
  `extractDiscoveryResult` only excluded `failed`/`skipped_due_to_failure`
  statuses, so route (a) re-presented the previous cycle's recommendation as
  this run's `DiscoveryResult.Recommended`. The select gate
  (`authorizeSelectionDriver`) then accepts only that stale id — every other
  selection fails `invalid_workflow`. Route (b) leaves nothing selectable and
  had no terminal-close rule, so the session zombies until the inactivity
  timeout.
- **Facet 2 (classification/catalog action-type mismatch).** The mock-LLM
  discovery planner (`conversation.PlanDiscovery`) queries `list_workflows`
  with the scenario's classified action type (crashloop → `RestartDeployment`)
  and gives up when the listing is exhausted. The catalog's crashloop rollback
  workflow carries `actionType: RollbackDeployment`; the two never intersect,
  so discovery is structurally empty for real crashloop signals unless a lane
  overrides the fixture's `action_type`.

## 2. Business requirements

| BR | Facet | Contract |
|----|-------|----------|
| BR-INTERACTIVE-010 | 1 | Interactive sessions resolve promptly on typed terminal discovery outcomes (no zombie until blunt inactivity timeout) |
| BR-WORKFLOW-004 | 1 | Workflow discovery presents only workflows validated by a completed discovery run; the select gate is strict (v1.5) |
| BR-MOCK-012 | 2 | Mock-LLM discovery planner models the documented three-step protocol (DD-KA-017) faithfully, including catalog-driven action-type selection |

## 3. Control-objective mapping

- **FedRAMP AU-2/AU-3 / SOC2 CC7.2**: the new `workflow_discovery_rca_incomplete`
  terminal close reason is carried on `session_ended` events with typed
  attribution — terminal states remain diagnosable from audit traces alone.
- **FedRAMP SI-10 (input validation) / safety gating**: a discovery result that
  never completed a catalog query must not satisfy the select gate with a stale
  recommendation (execute-only-validated-workflows).
- **OWASP ASVS V4.1.3/V4.1.5** (carried from BR-MOCK-012): the planner still
  fails closed on non-advertised tools; the action-type retry only uses tools
  already advertised and results already returned.

## 4. Test scenarios

### Facet 1 — internal/kubernautagent/mcp/tools

| ID | Scenario | Expected |
|----|----------|----------|
| UT-KA-DW-018 | `extractDiscoveryResult` receives a stored-RCA short-circuit shape (`WorkflowID` set, status `not_started` / `started` / empty) | `Recommended` is nil in every non-`completed_selected` shape; a `completed_selected` result still presents (takeover contract, #1425/UT-KA-DW-012); the live-selection projection demotes an unconfirmed displayable selection (WorkflowID+WorkflowName) to `selection_assessment.proposed_workflow_id` while a name-less internal WorkflowID keeps projecting nothing (UT-KA-1396-004/UT-KA-1918-002 bounded-subset contract) |
| UT-KA-DW-018 (handler) | `discover_workflows` whose Phase 3 returns the authoritative human-review stored result (WorkflowID retained, `not_started`) | response is `workflows_discovered`, `sess.DiscoveryResult.Recommended` nil, RCA result keeps its WorkflowID |
| IT-KA-2746-001 | discover concludes `rca_incomplete` (gate-exhaustion shape: workflow fields cleared, `HumanReviewNeeded` with reason `rca_incomplete`, nothing selectable) | session terminal-closes with reason `workflow_discovery_rca_incomplete`, `session_ended` before HTTP completion (#1438 ordering), no pending decision persisted |
| IT-KA-2746-002 | every nothing-presentable `rca_incomplete` shape (post-selection revalidate exhaustion keeps `completed_selected` while clearing fields; stored result retains stale WorkflowID without `completed_selected`) | terminal-closes with the typed reason; a presentable `completed_selected` takeover selection does NOT close (negative control) |
| IT-KA-2746-003 | pending-decision preview for a non-completed retained WorkflowID (legacy stored shape, nothing terminal) | preview strips the full workflow execution identity (mirroring ClearWorkflowSelectionFields: id, name, bundles, service account, engine config, parameters, schemas); RCA summary stays; `completed_selected` selections keep their identity (UT-KA-2020-004) |
| UT-AA-KA-2746-001/002 | AgentSession CRD boundary (`MapInvestigationResultToAgentSessionResult`) | a retained keep-workflow selection under a non-completed status demotes to the rejected-proposal assessment, never `SelectedWorkflow`; an empty-status retained selection still normalizes to `SelectedWorkflow` (legacy fallback regression guard) |
| UT-KA-2746-004 | `BuildFinalResult` (select_workflow) over a `not_started` stored RCA | the user's selection is the confirmation act: the final result is typed `completed_selected` + `workflow_selected`, so the CRD-boundary demotion cannot reject a confirmed selection |
| UT-KA-2746-005 | `BuildFinalResult` with a discovery carrying alternatives + a stale `ProposedWorkflowID` | the typed selection clears the stale proposal, merges the alternative's parameters, and projects `SelectedWorkflow` (no contradictory assessment) |

### Facet 2 — test/services/mock-llm

| ID | Scenario | Expected |
|----|----------|----------|
| UT-MOCK-2746-001 | classified action type's `list_workflows` listing exhausted without membership; `list_available_actions` returned other action types | planner calls `list_workflows` with the next untried catalog action type |
| UT-MOCK-2746-002 | all catalog action types exhausted | planner returns unresolved (no `get_workflow`, no submit) |
| UT-MOCK-2746-003 | pagination cursor present | pagination takes precedence over action-type retry, and the page call carries the action type of the listing that produced the cursor (not the classified type); empty `actionTypes` payload keeps the unresolved contract (UT-MOCK-2442-004 shape); the retry sequence stops at the anomaly-budget cap (3 untried action types) |

**Regression guard:** UT-KA-DW-004/010/012, UT-KA-EDR-001..006, UT-KA-2496-001, IT-KA-2769-* must stay green after mock fixtures are updated to carry production-shaped `completed_selected` status (fixture ground-truth fidelity).

### Baseline (not this change)

`internal/config/remediationorchestrator` `TestRemediationOrchestratorConfig` (BR-FLEET-054/ADR-068 fleet full-federation validation) fails on this branch's base commit with no file in that package touched by this diff — pre-existing baseline failure, recorded per the stopping rule, not fixed here.


## 5. Wiring manifest

No new components. Both changes are inside existing production dispatch paths:

| Component | Production entry point | Wiring | IT proof |
|-----------|----------------------|--------|----------|
| `extractDiscoveryResult` / `terminalDiscoveryCloseReason` | `InvestigateTool.handleDiscoverWorkflows` (KA MCP `kubernaut_investigate` action=discover_workflows) | existing | IT-KA-2746-001 (tool.Handle dispatch) |
| `conversation.PlanDiscovery` | mock-llm OpenAI/Gemini handlers (`handleOpenAIDiscoveryPlan` et al.) | existing | planner UTs + provider adapter parity tests |

## 6. Strategy

TDD: RED (new specs fail on current main) → GREEN (minimal implementation) →
REFACTOR (contract documentation, fixture status fidelity). Framework:
Ginkgo/Gomega. Verification: `go build ./...`, `golangci-lint run`,
`go test ./internal/kubernautagent/mcp/tools/... ./test/services/mock-llm/...`,
plus affected suites listed in §7.

## 7. Stopping rule

Scoped to the two facets above. No whole-service GA certification; unrelated
baseline failures are recorded, not fixed.


## 8. CodeRabbit triage plan (post-CI, commit dd0fbc114)

Two unresolved CodeRabbit inline comments on the first commit; triage against
current HEAD with traced evidence:

### CR-1 — mapping.go:73 "Reclassify the terminal outcome when demoting a selection" (Minor, Data Integrity)

- **Claim:** the UT-AA-KA-2746-001 input produces `TerminalOutcome=workflow_selected`
  with `SelectedWorkflow=nil`; `applyTypedOutcomeFallback` assigns the outcome
  before `demoteFailedSelection` runs, and `res` copies it before the demotion.
- **Triage:** VALID — the typed-outcome fallback's `case r.WorkflowID != ""`
  assigned `workflow_selected` for any retained WorkflowID, including the
  not_started stored-RCA shape that `demoteFailedSelection` then demotes.
- **Fix (shipped in dd0fbc114, mapping.go:423-432):** the fallback case now
  requires `WorkflowDiscoveryStatus == CompletedSelected`. Confirmed selections
  keep `workflow_selected` (UT-AA-KA-2746-002); the unconfirmed retained-WorkflowID
  shape falls through to the rca_incomplete classification, which
  UT-AA-KA-2746-001 asserts (`TerminalOutcome == RCAIncomplete`). Authoritative
  outcomes are untouched: the fallback only runs when `TerminalOutcome` is
  invalid, and no traced production writer produces a valid `workflow_selected`
  under a non-completed status (review rounds 5-7).
- **Residual (resolved in plan-review round 1):** the fallback fix covers only
  the invalid-outcome branch. A string-VALID `workflow_selected` can coexist
  with a non-completed status — `markWorkflowDiscoveryStarted` (#2745
  keep-workflow) keeps a prior `workflow_selected` while typing the result
  `started`, and `terminalOutcomeAllowed` explicitly permits that pair
  (investigator/investigation_outcome.go:134-135). Resolution:
  `demoteFailedSelection` now reclassifies a demoted `workflow_selected` to
  `rca_incomplete` and runs BEFORE `res` is constructed, so the CRD never
  reports a selected workflow that is not present. UT-AA-KA-2746-003 pins the
  valid-outcome input (`started` + `workflow_selected` → demoted +
  `rca_incomplete`).

### CR-2 — discovery.go:132 "Page requests can use the action type of a different listing" (Minor, Functional Correctness)

- **Claim:** the page action type came from the latest `list_workflows` call
  while the cursor came from the latest result — parallel listings with
  out-of-order results can cross-pair.
- **Triage:** VALID — the pre-dd0fbc114 pairing was latest-call × latest-result.
- **Fix (shipped in dd0fbc114, discovery.go:154-222, `actionTypeOwningCursor`):**
  pairs the page request with the call that produced the cursor:
  - OpenAI transcripts: exact `ToolCallID` matching between the result event and
    its call event (UT covers interleaved parallel listings with reversed
    result order). A matched-but-undecodable call falls back to the classified
    type — never another listing's type.
  - Gemini transcripts (no event IDs): the explicit choice is an order guard —
    the latest call is the producing call only when it PRECEDES the latest
    `list_workflows` result in event order; otherwise (a call after the latest
    result belongs to an in-flight listing) the classified type is used rather
    than a cross-pair.
- **Residual (resolved in plan-review round 1):** (a) an unmatched `call_id`
  (pruned message, partial echo) previously fell through to latest-call —
  now falls back to the classified type (UT pins it); (b) the Gemini
  latest-call choice previously relied on the unenforced one-call-per-response
  invariant — replaced by the order guard above (UT pins the no-ID
  parallel-listing shape).

### CR-2 push-back round (discussion_r4816706320, 2026-12-06)

CodeRabbit re-reviewed the order-guard fix and did NOT mark it addressed:

- **Claim (VALID):** with `callA, callB, resultB, resultA(cursor)`, the
  no-ID order guard selects callB (latest call preceding the latest result)
  for resultA's cursor — a preceding call does not establish OWNERSHIP when
  multiple calls precede the result. A classified-type fallback equally
  cannot establish the cursor owner.
- **Ask:** reversed-result tests for BOTH paths, and return **unresolved**
  when the cursor owner cannot be identified.

Triage also found a fixture-fidelity prerequisite: `UT-MOCK-2442-003`'s
"requests the next page" spec (discovery_planner_test.go) paginates with an
arg-less `call(listWorkflowsTool)` event — production transcripts always
carry serialized call arguments (the #2746 adapter change), so that fixture
must be updated to the production shape before ownership can be required.
(The "accumulates membership" fixture never reaches the pairing —
membership-found short-circuits first — its update is fidelity hygiene.)
Plan-review round: design verified correct on every traced spec; three
doc-level refinements (fixture rationale precision; orphan-call_id presented
as defense-in-depth since the shipped adapter drops such tool messages;
the window rule's conservative false negatives documented as deliberate).

**Plan:**

1. Replace the no-ID order guard with **window ownership**: the producing
   call of the latest `list_workflows` result is the UNIQUE
   `list_workflows` call strictly between the previous `list_workflows`
   result and the latest result. Zero or multiple calls in that window →
   ownership unidentifiable.
2. `actionTypeOwningCursor` returns `(actionType, identified)`:
   - OpenAI: exact `ToolCallID` match; matched-but-undecodable arguments or
     an unmatched `call_id` → not identified.
   - No-ID (Gemini): window ownership; a unique call with undecodable
     arguments → not identified.
3. `PlanDiscovery` pagination: identified → page with the owner's action
   type; not identified → `unresolvedDiscovery` (the classified type is no
   longer used to page — it cannot establish the owner).
4. Spec updates/additions (discovery_planner_2746_test.go):
   - ADD OpenAI reversed-results: `callA, callB, resultB, resultA(cursor)` →
     pages under callA's type.
   - ADD no-ID parallel listings (same shape) → unresolved.
   - ADD matched-but-undecodable call arguments → unresolved.
   - CHANGE the orphan-`call_id` spec: unresolved (was classified).
   - UPDATE the call-after-latest-result spec to the ownership semantics
     (unique call in window → owner; assertion value unchanged).
   - Existing sequential specs (pagination precedence, r1-finding-3
     cursor-owning type, interleaved OpenAI pairing) must stay green
     unchanged.
   - UPDATE `UT-MOCK-2442-003` fixtures to carry
     `{"action_type":"remediation"}` call arguments (production shape).
5. Review loops: adversarial plan review → implement → adversarial
   implementation review (align + cocoindex-style fact grounding) →
   commit/push → inline reply with actions.

### Actions (first round, completed)

1. ~~Plan-review loop (adversarial, engram-grounded) over this triage~~ —
   round 1 found 5 findings (1 MAJOR: valid `workflow_selected` under
   `started` survives the demotion; unmatched `call_id` fall-through; Gemini
   order guard; UT coverage; doc defects) — all addressed.
2. Implement refinements: demotion reclassification + pre-`res` ordering
   (mapping.go), unmatched-ID and order-guard pairing (discovery.go),
   UT-AA-KA-2746-003 + two planner UTs, TEST_PLAN restructure.
3. Implementation-review loop (adversarial, engram-grounded) verifying the
   final code matches this plan.
4. Commit, push, reply inline to both CodeRabbit comments with the actions
   taken (fix commits + spec IDs).
