# Test Plan: Late-Terminal-Result Audit Event for AIAnalysis (#2923)

IEEE 829-2008 hybrid. Authority: kubernaut#2923 (CodeRabbit PR #2915
architecture finding B, owner-accepted residual); BRs: BR-AUDIT-005 v2.0
(complete remediation reconstruction from correlation_id-keyed audit traces),
BR-AA-KA-065.11 (no silent drop of terminal outcomes). Controls: SOC2 CC7.2
(forensic/postmortem completeness), FedRAMP AU-2 (approved audit events),
AU-3 (content of audit records), AU-11 (retention). Design authority:
DD-AA-KA-001 Amendment #2923 (owner decision: option C, late-result audit
event).

## 1. Introduction

### 1.1 Defect

With `AgentSession.Spec.TimesOutAt` unset, an investigation can finish within
~1 minute of AIAnalysis's own `checkInvestigationTimeout` backstop (~25m,
`pkg/aianalysis/handlers/investigating.go`). If KA's terminal `Completed`
write then fails transiently, the #2896 pending-publication retry can land it
after AA already committed its own Failed. AA never resumes result processing
after Failed; AF's `AgentSessionTerminalCloseReconciler` still closes the
correlated IS as Completed. The session closes without its result reaching
the analysis workflow, and the outcome is explainable only from KA agent
logs — a SOC2 CC7.2 reconstruction gap.

### 1.2 Resolution (owner-approved option C)

AA observes the late terminal AgentSession and emits a dedicated audit
event; the analysis stays Failed; AF is unchanged:

- Observation: AA's existing AgentSession watch re-reconciles the owning
  analysis when KA's late write changes `AgentSession.Status.Phase`; the
  reconciler's PhaseFailed terminal branch is the observation point.
- Late-arrival discriminator (adversarial-review finding 2 — observation-based,
  not timestamp-based): the AgentSession is observed in `Completed` while the
  analysis is terminal-Failed. A normal completion cannot reach this state
  (`handleSessionCompleted` processes the result and transitions the analysis
  before it could ever be Failed); clock skew and write-visibility races
  (session completed at minute 24, write visible after the backstop) are
  inherently covered because the discriminator is the OBSERVATION, not the
  timestamps. The event's observation fields still carry both CompletedAt
  timestamps for the postmortem.
- Owner-identity validation (adversarial-review finding 3): the forward Get
  validates the AgentSession's controller reference against this analysis
  (Kind + Name + UID), mirroring `cancellation.MatchesCancellationIdentity` —
  a same-named AgentSession from a prior AIAnalysis incarnation cannot fire a
  spurious event. `IsNotFound` (session never created before the failure, or
  cascade-deleted) and an empty `RemediationRequestRef.Name` are silent no-ops.
- Reconstruction (adversarial-review finding 1 — DataStorage Go changes ARE
  required): the new event type is added to the RR-reconstruction allow-lists
  (`pkg/datastorage/reconstruction/query.go` correlation SQL `IN` list,
  `IsReconstructionRelevant`, and the `eventDataDecoders` registry) with a
  parser case, so BR-AUDIT-005 correlation-keyed reconstruction RETURNS the
  event — without this the CC7.2 objective fails.
- Idempotency: a `LateResultObserved` condition on the existing
  `AIAnalysisStatus.Conditions` field (no CRD schema change); the event is
  emitted at most once per analysis. Durable persistence (CodeRabbit
  PR #2929 review): the event is stored via `audit.StoreAuditVerified` — the
  production store is a `BufferedAuditStore` whose plain `StoreAudit` success
  means in-memory admission, so the condition is persisted only after a
  verified durable write (flush + per-event outcome).
- Backstop gate (CodeRabbit PR #2929 review): the observation requires the
  `BackstopExceeded` condition, set by `checkInvestigationTimeout` when it
  commits the timeout failure. A Failed analysis alone does not establish
  "late" — an ordinary processed-but-RCA-incomplete result is also
  deliberately committed as Failed and must not record a spurious event.
- Reconstruction response (CodeRabbit PR #2929 review): the observation
  reaches the PUBLIC reconstruction response as a `late_result_observations`
  array (new `LateResultObservation` schema: session ID, AgentSession phase,
  both completion timestamps, observed-at) — the response is the
  correlation-keyed forensic surface; parsed-but-unconsumed fields were a
  false promise.
- Event: `aianalysis.analysis.late_result_observed` (action
  `analysis_late_result_observed`, outcome success, actor
  `aianalysis-controller`), correlation ID = RemediationRequestRef.Name,
  EventData reusing `AIAnalysisAuditPayload` extended with optional
  observation fields (`session_id`, `agent_session_phase`,
  `agent_session_completed_at`, `analysis_completed_at`).
- OpenAPI: discriminator mapping entry + payload `event_type` enum value +
  oneOf member in `api/openapi/data-storage-v1.yaml`; `make generate`
  regenerates the AA/DS clients; BR-AUDIT-005 correlation queries return the
  event via the reconstruction changes below.

### 1.3 Out of scope (explicit non-goals)

- No result adoption: the analysis stays Failed (truthful — it did give up).
- No AF change: `AgentSessionTerminalCloseReconciler` still closes the IS
  (truthful about the IS); AA/AF stay decoupled (DD-AA-KA-001 Gap 1).
- No recovery/retry of the interactive marker: KA-side write retries are the
  #2896/#2922 surface.

## 2. Scope

Production: `api/openapi/data-storage-v1.yaml` (+ regenerated clients under
`pkg/*/ogen-client` and the two embedded validator spec copies),
`pkg/aianalysis/audit/audit.go` (event type/action constants,
`RecordLateResultObserved`),
`internal/controller/aianalysis/aianalysis_controller.go` +
`late_result_2923.go` (terminal-branch observation, requeue-on-store-error,
condition), and `pkg/datastorage/reconstruction/{query,parser}.go` (the
event joins the correlation allow-lists and parser). No `cmd/` wiring change
(`AIAnalysisReconciler.AuditClient` already wired in `cmd/aianalysis`).

Wiring Manifest (CHECKPOINT W):

| Component | Production Entry Point | Wiring Code Location | Proving Test ID |
|-----------|------------------------|---------------------|-----------------|
| `RecordLateResultObserved` (AuditClient method) | `AIAnalysisReconciler.dispatchPhase` PhaseFailed terminal branch → `observeLateTerminalResult` | `cmd/aianalysis/main.go` (existing AuditClient wiring) | UT-AA-2923-001 (drives the production `Reconcile` → `dispatchPhase` → real `AuditClient` over a store spy end-to-end; no separate IT tier — the reconciler's manager wiring is the same production wiring exercised by the existing AA integration suites) |

## 3. Test Scenarios (requirements-based)

| ID | Scenario (BR/control) | Tier | Proves |
|----|----------------------|------|--------|
| UT-AA-2923-001 | Failed analysis + late-Completed AgentSession (owner-identity matched) → `aianalysis.analysis.late_result_observed` emitted with correlation ID, actor, outcome, observation fields; analysis stays Failed (CC7.2/AU-2/AU-3) | Unit | The deep-tail outcome becomes a reconstructable audit event |
| UT-AA-2923-002 | Normal-flow terminal analysis (Completed, or session not Completed) → no event | Unit | The observation-based discriminator does not misfire on normal completion (covers the Completed-analysis scope scenario) |
| UT-AA-2923-003 | Second reconcile after emission (condition present) → no duplicate event; condition unchanged | Unit | At-most-once idempotency via the Conditions marker |
| UT-AA-2923-004 | AgentSession NotFound or same-named but owned by a different AIAnalysis UID, or empty RemediationRequestRef → no event, no error, no condition | Unit | Identity validation + missing-child tolerance (no resurrection, no spurious event) |
| UT-AA-2923-006 | Audit-store failure during emission → logged, no reconcile error, condition NOT set, Result requeues; the retry emits exactly once and stops requeueing. A transient AgentSession Get error requeues identically | Unit | Fail-open observability without event loss; the deep-tail steady state has no other retry trigger (AU-9 grace) |
| UT-AA-2923-009 | Failed analysis WITHOUT the BackstopExceeded marker + Completed session → no event (an ordinary processed-but-RCA-incomplete result is also committed as Failed) | Unit | The backstop gate excludes ordinary processed failures (CodeRabbit PR #2929) |
| UT-DS-2923-007 | Reconstruction by correlation_id returns the late_result_observed event (typed decode + structured fields + relevance) | Unit | BR-AUDIT-005/CC7.2: the event is reconstructable, not just stored |
| UT-DS-2923-008 | Strict SQL-match query cell: the correlation SQL's IN list contains the event type; the decoded EventData carries the EXACT late-result union variant (not merely an AIAnalysis payload) and every observation field | Unit | The query selects the event; the decode pins the discriminator a wrong variant would miss (CodeRabbit PR #2929) |
| UT-DS-2923-009..011 | lateResultObservationsFromParsed collector: full-field collection skipping other types; empty→nil; partial population → only set response fields | Unit | The observation reaches the PUBLIC reconstruction response (CodeRabbit PR #2929) |

Coverage: 11 of 11 in-scope scenarios (the Completed-analysis scope check
folds into 002 per the adversarial post-implementation review); critical
(001, 003, 006, 007, 008, 009) prove the reconstruction, retry, and gating
contracts. RED confirmed pre-fix for 001 (no event exists on origin/main).

## 4. Discriminating-cell notes

001 catches a missing observation path (the bug under fix — no event today).
002 catches a discriminator that fires on normal completions (false-positive
audit noise). 003 catches an unbounded re-emission loop on every reconcile
(audit-table pollution). 004 catches a terminal branch that errors on a
missing child or fires on a prior incarnation's same-named AgentSession
(regression of the existing no-op terminal behavior). 006 catches a silent
loss when the store is down AND a condition that blocks retry (event lost
forever). 007 catches an event stored but invisible to correlation-keyed
reconstruction (adversarial-review finding 1 — the allow-list gap that would
silently fail CC7.2).

## 5. Gates

`go build ./...`; `make generate` + `make gen-diff` (generated-code CI gate);
`golangci-lint run --timeout=5m`; AA + DS package suites; DD-AUDIT-003 AI
Analysis event-table registration (SOC2 CC7.2 / FedRAMP AU-2/AU-3/AU-11
mapping for the new event type); adversarial post-implementation loop; OCR
pass at 0 open findings before PR (methodology Tier 1 #5).

## 6. Accepted edges (documented)

- Parent-cancellation early return (`reconcileParentCancellation` handled
  path) bypasses the terminal branch; and within the terminal branch,
  `cascadeCancelAgentSession` runs before the observation, so a late
  Completed result on a ParentCancelled analysis is deleted before it can be
  observed (adversarial-review finding 5 + 7). Doubly-rare intersection;
  the IS closure itself remains truthful.
- `recordPhaseMetrics` is skipped on the terminal retry requeue path (the
  only terminal-phase RequeueAfter): a store outage must not skew
  BR-AI-017 failure-rate/reason metrics into anomaly pages that are just
  retry churn. Terminal audit events are transition-scoped in the handlers
  (AA-BUG-005/006), so nothing is lost (OCR review, fixed).
- A condition-write failure after a successful store can duplicate the
  event on the next reconcile; there is no query-time dedupe for this event
  type — the duplicate is visible-but-benign in the timeline (adversarial
  finding 2, post-implementation loop).
- Migration boundary (waived, OCR sig 5bf8529fa799ac26): the
  `BackstopExceeded` marker is only set by checkInvestigationTimeout from
  this deploy onward; analyses that failed at the backstop BEFORE the
  deploy never carry it, so their late terminal results are unobserved.
  Exposure is a one-deploy-window intersection of the already
  triply-faulty deep tail. A post-hoc backfill cannot distinguish backstop
  failures from ordinary processed failures (the marker's entire purpose),
  and a legacy-signature fallback would reintroduce the misfire the marker
  fixed. Recorded in .opencodereview/waivers.json.
- The retry cadence is a fixed 30s RequeueAfter with no escalation: the
  retry population is bounded to deep-tail analyses only and the loop ends
  when the store recovers; per-object attempt state would need a new
  persisted counter (OCR round 1, accepted).
- `docs/services/stateless/data-storage/api/audit-write-api.openapi.yaml`
  (documentation-only spec copy) and
  `test/shared/validators/history_selection_2496.go` switch on AA event
  types completed/failed only; the new type is silently skipped there
  (tolerant).

