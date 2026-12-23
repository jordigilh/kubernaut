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
  (`pkg/datastorage/reconstruction/query.go` correlation SQL `IN` list and
  `IsReconstructionRelevant`) with a parser/mapper case, so BR-AUDIT-005
  correlation-keyed reconstruction RETURNS the event — without this the
  CC7.2 objective fails.
- Idempotency: a `LateResultObserved` condition on the existing
  `AIAnalysisStatus.Conditions` field (no CRD schema change); the event is
  emitted at most once per analysis.
- Event: `aianalysis.analysis.late_result_observed` (action
  `analysis_late_result_observed`, outcome success, actor
  `aianalysis-controller`), correlation ID = RemediationRequestRef.Name,
  EventData reusing `AIAnalysisAuditPayload` extended with optional
  observation fields (`session_id`, `agent_session_phase`,
  `agent_session_completed_at`, `analysis_completed_at`).
- OpenAPI: discriminator mapping entry + payload `event_type` enum value +
  oneOf member in `api/openapi/data-storage-v1.yaml`; `make generate`
  regenerates the AA/DS clients; DataStorage stores the event generically in
  the unified audit table (ADR-034) — no DataStorage Go changes; BR-AUDIT-005
  correlation queries return it unchanged.

### 1.3 Out of scope (explicit non-goals)

- No result adoption: the analysis stays Failed (truthful — it did give up).
- No AF change: `AgentSessionTerminalCloseReconciler` still closes the IS
  (truthful about the IS); AA/AF stay decoupled (DD-AA-KA-001 Gap 1).
- No recovery/retry of the interactive marker: KA-side write retries are the
  #2896/#2922 surface.

## 2. Scope

Production: `api/openapi/data-storage-v1.yaml` (+ regenerated clients under
`pkg/*/ogen-client`), `pkg/aianalysis/audit/audit.go` (event type/action
constants, `RecordLateResultObserved`),
`internal/controller/aianalysis/aianalysis_controller.go` (terminal-branch
observation + condition), `pkg/aianalysis/handlers/interfaces.go` only if
the audit interface requires widening. No `cmd/` wiring change
(`AIAnalysisReconciler.AuditClient` already wired in `cmd/aianalysis`).

Wiring Manifest:

| Component | Production Entry Point | Wiring Code Location | IT Test ID |
|-----------|------------------------|---------------------|-----------|
| `RecordLateResultObserved` (AuditClient method) | `AIAnalysisReconciler.dispatchPhase` terminal branch | `cmd/aianalysis/main.go` (existing AuditClient wiring) | IT-AA-2923-001 |

## 3. Test Scenarios (requirements-based)

| ID | Scenario (BR/control) | Tier | Proves |
|----|----------------------|------|--------|
| UT-AA-2923-001 | Failed analysis + late-Completed AgentSession (owner-identity matched) → `aianalysis.analysis.late_result_observed` emitted with correlation ID, actor, outcome, observation fields; analysis stays Failed (CC7.2/AU-2/AU-3) | Unit | The deep-tail outcome becomes a reconstructable audit event |
| UT-AA-2923-002 | Normal-flow terminal analysis (Completed, or session not Completed) → no event | Unit | The observation-based discriminator does not misfire on normal completion |
| UT-AA-2923-003 | Second reconcile after emission (condition present) → no duplicate event; condition unchanged | Unit | At-most-once idempotency via the Conditions marker |
| UT-AA-2923-004 | AgentSession NotFound or same-named but owned by a different AIAnalysis UID, or empty RemediationRequestRef → no event, no error, no condition | Unit | Identity validation + missing-child tolerance (no resurrection, no spurious event) |
| UT-AA-2923-005 | AgentSession Completed but analysis is Completed (not Failed) → no event | Unit | Scope: only a Failed analysis observes late results |
| UT-AA-2923-006 | Audit-store failure during emission → logged, does not fail the reconcile; condition NOT set (retry next reconcile) | Unit | Fail-open observability without event loss (AU-9 grace) |
| UT-DS-2923-007 | Reconstruction by correlation_id returns the late_result_observed event (timeline + structured fields) | Unit | BR-AUDIT-005/CC7.2: the event is reconstructable, not just stored |
| IT-AA-2923-001 | Through the production reconciler: Failed analysis + late terminal AgentSession object → event observed via the audit-store spy | Integration | Wiring: the terminal branch reaches the audit client |

Coverage: 8 of 8 in-scope scenarios; critical (001, 003, 007) prove the
reconstruction contract. RED confirmed pre-fix for 001 (no event exists on
origin/main).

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
  path) bypasses the terminal branch; a late write racing the cascade delete
  in that state is unobserved (adversarial-review finding 5).
- `recordPhaseMetrics` re-records the failure metric per terminal reconcile
  (pre-existing behavior, metrics_recorder.go:47-53); the new watch path
  makes terminal reconciles more frequent but does not change per-wake
  semantics.

