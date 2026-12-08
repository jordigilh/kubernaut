# DD-AF-022: Reserved Hub-Local Cluster Identity and Fail-Closed Fleet Identity Resolution

- **Status**: Accepted
- **Date**: 2026-12-06
- **Issue**: [#2792](https://github.com/jordigilh/kubernaut/issues/2792)
- **Supersedes / amends**: DD-AF-018 (explicit cluster identity), DD-AF-020 (fleet-registry cluster projection)
- **Related**: #2584, #2604, #2661, #2750, #2793, kubernaut-console#226

## Context

Real `cluster_id` values in Kubernaut are derived from gateway MCP server CRD
names (`MCPServerRegistration` for Kuadrant, `Backend` for Envoy AI Gateway).
AF's Console read projection instead uses the internally defined sentinel
`LocalClusterID = "local"` for the hub cluster. Two consequences were reported
in #2792:

1. **Namespace collision.** A gateway MCP server CRD legitimately named
   `local` is indistinguishable from the hub-local sentinel: its fleet reads
   route to the hub-local reader, its authorization takes the hub-local SAR
   branch, and its audit events are attributed as hub-local traffic.
2. **Silent fail-open defaulting.** Empty or unrecognized cluster identities
   quietly resolve to the hub cluster in several paths instead of failing
   closed (console design rule N04: unknown never silently becomes local).

Kubernaut does not control admission of the gateway CRDs (they are managed by
the external MCP Gateway), so any reservation must live in kubernaut's own
registry/read path.

## Decision

1. **Identity model.** Local-mode reads carry **no `cluster_id`**: the
   parameter is optional and its absence (or the empty value) identifies the
   hub cluster — the hub has no name and no wire token. Fleet-mode reads
   carry gateway-MCP-CRD-derived IDs only. The former `local` sentinel is
   **removed from the wire contract** (the console is being built to this
   convention now, so no compatibility token is retained): a stale emitter
   sending `cluster_id=local` gets ordinary fleet routing and fails closed
   if no such cluster exists — never a silent hub fallback. Because the hub
   is the empty identity, no CRD name can collide with it, so no wire-level
   reservation is needed; a fleet cluster legitimately named `local` is an
   ordinary fleet cluster. `registry.ReservedHubClusterID` survives only as
   the internal canonical-ID hash salt (Decision 5); no GW/KA ingestion
   normalization of the sentinel exists — KA preserves `local` as an
   ordinary fleet name and the Gateway routes it as a fleet identity (see
   the testing-evidence section).
2. **Fail-closed reservation.** The wire-level reservation (registry
   extractor rejection of `local`-named registrations, clusterread 400s) is
   **removed** per Decision 1 — with the hub as the empty identity there is
   nothing to collide with. What remains fail-closed is the identity
   routing itself: hub reads are the empty identity only, and every
   non-empty identity is routed as a fleet identity that fails closed when
   fleet access is unavailable.
3. **No silent defaulting.**
   - Console read requests treat an absent or empty `cluster_id` as the hub
      identity (`inventory.Filters.Normalize` accepts the empty identity per
      Decision 1; a stale sentinel value like `local` gets ordinary fleet
      routing).
   - `fleet.NewLocalReaderFactory.ReaderFor` and WFE's
     `executor.NewLocalClientFactory.ClientFor` (standalone deployments, no
     MCP Gateway) return the hub client only for the empty identity; every other cluster
      identity fails closed. The
     previous behavior — hub client for *any* ClusterID — was the fail-open
     class #2792 prohibits (previously asserted by UT-FLEET-RF-002 and
     UT-WE-2378-001, now inverted). Note: `fleet.NewLocalReaderFactory` has
     no `cmd/` wiring today (it is the integration-test seam); the production
     protection for local-only deployments comes from the nil-factory
     fail-close branches below. WFE's local factory is production-wired
     (`cmd/workflowexecution` standalone mode).
   - The same fail-closed routing applies on every production nil-factory
      lane: the effectiveness monitor's `Reconciler.ReaderFor`, the
      remediation orchestrator's `readerForHash`, and the SP `K8sEnricher`
      all fail closed for a non-hub cluster identity when fleet federation
      is not configured, instead of silently reading the hub cluster for a
      fleet-routed target (the wrong-cluster hazard the EM cmd wiring
      itself documents); the EM routes that permanent mismatch to a
      terminal `PhaseFailed` assessment rather than an endless requeue.
      The Gateway's Prometheus adapter resolves ONLY the empty identity
      with the local resolver in local mode — an alert carrying any other
      attribution (including a fleet cluster legitimately named `local`)
      fails closed instead of fingerprinting hub objects for a
      fleet-cluster alert. `mcpclient.ReaderFor` and WFE's
      `mcpClientFactory.ClientFor` require the gateway lane for every
      non-empty identity — the legacy sentinel value included — so the
      kubectl tool lane and the workflow-execution lane never answer a
      non-hub identity from the hub cluster. KA's investigation prescope
      (`prescopeFleetOverlay`) and workflow-selection enrichment treat the
      legacy sentinel value as an ordinary fleet identity (a gateway
      registration named `local` resolves its overlay like any fleet
      cluster; without a resolver the investigation fails closed,
      audibly), so a hub-targeted investigation — the empty identity —
      never runs against a gateway registration.
   - The remediation routing engine and the AF scope-check helper log the
     request's actual cluster identity, labeling an empty (hub) identity
     explicitly instead of fabricating the sentinel.
4. **Persisted-record attribution (kept, made explicit).** An empty
   `AIAnalysis.Spec.ClusterID` is the CRD contract for "this record targets
   the hub cluster". `policyread.identityFromAI` and `historyKey` therefore
    attribute such records to the internal canonical-ID hash salt
    (`registry.ReservedHubClusterID`, historically `"local"`). This is
    explicit persisted-record attribution, not request-path defaulting, and
    is pinned by UT-AF-2792-003/004/005. The salt is internal to the opaque
    canonical-ID hash and never appears on the wire. KA's local-mode REST
    client sends an EMPTY `ClusterName` for hub investigations (the former
    `"local"` literal removed), so the "empty = hub" contract holds at every
    ingestion boundary.

**Known follow-ups (deliberately out of scope).** RO's terminal treatment of
*all* pre-remediation hash errors (including transient factory errors) is the
pinned #214/#545 contract (UT-ANZ-H-015) and is unchanged here; only the
fleet-disabled class is now typed (`fleet.ErrFleetDisabled`) for
classification — and the post-approval hash capture propagates that class so
an approved fleet-routed target fails the RR instead of executing without a
pre-remediation hash (CodeRabbit). A fleet-disabled EA completing a Verifying
RR as "Remediated" follows the pinned #280 contract (UT-VERIFY-004);
revisiting either is an RO owner decision.

**WFE lifecycle refinements (CodeRabbit review).** The pending-lane terminal
`ConfigurationError` fires only when no execution backend can exist —
neither an `ExecutionRef` nor the `ExecutionCreationAttempted` condition
(set durably *before* executor Create) nor the startup-pass
`ExecutionProvenanceUnknown` stamp is present; any such evidence keeps the
WFE nonterminal at an explicit one-minute requeue cadence (no error, so
controller-runtime honors it) and the backend is adopted or cleaned up once
fleet returns. **Every post-evidence fleet-disabled site requeues the same
way** — the collision lane (`HandleAlreadyExists` entry and both
replacement sites) and the pending create-path sites: an AlreadyExists
collision or a create attempt is itself dispatch evidence, so terminal-
marking there would orphan a recoverable backend. The warning event on the
collision-entry requeue is rate-limited by the recorder's EventCorrelator.
`finalizePendingToRunning` persists the `ExecutionRef` and
`ExecutionCreated` evidence while still Pending and *before* the mandatory
started-audit write (DD-WE-009's status-then-audit ordering), so an
audit-write failure no longer leaves an adoptable backend undetectable.
Finalization skips backend stop verification and executor cleanup only on
durable evidence that the WFE failed before any backend was created; both
safeguards remain in force whenever backend creation may have occurred. The
EM `failAssessment` decay condition resolution is a direct consequence of
this change: the fleet-disabled terminal transition is a *new* terminal path
through `failAssessment`, and BR-EM-012 requires every terminal transition
to resolve an active `AlertDecayDetected` condition.

**Upgrade provenance pass (CodeRabbit round 4).** A startup pass
(`RunStartupProvenancePass`, `cmd/workflowexecution`, before the manager
starts, once per replica, idempotent) closes the upgrade residual window
for the tekton and job engines: every Pending WFE in the controller
namespace without `ExecutionRef` or `ExecutionCreationAttempted` evidence
is probed by resource name through the production `ClientFactory` —
NotFound proves backend-less (no stamp; normal behavior preserved, so
routine restarts of a fleet-enabled deployment are unaffected); found,
fleet-disabled, or a transient gateway error stamps
`ExecutionProvenanceUnknown` (backend-may-exist). The pass uses its own
direct (non-cached) client — the cached client deadlocks pre-informer-sync
— with a namespace-scoped paginated List, re-get + evidence re-check before
each status-subresource write, and conflict retry. **A stamp failure fails
the pass and startup** (CodeRabbit: skipping would silently re-open the
window): NotFound on either side of the write is success (concurrent
deletion), a blind-with-bound transient retry (3 whole-sequence attempts)
absorbs apiserver and authwebhook-webhook cold-start blips — the residual
crash-loop for an unreachable webhook (failurePolicy: Fail intercepts
status UPDATEs only) or a List-time apiserver blip is fail-closed
visibility — clearly-permanent classes (Invalid/Forbidden) fail fast, and
conflict exhaustion retries with backoff, bounded at 3×6 attempts. All
sleeps are ctx-aware (SIGTERM returns promptly; main distinguishes the
shutdown-interrupted case from a genuine refusal). Per-WFE resolution
defects (legacy Job WFEs without a `RemediationRequestRef` UID) are
skipped and logged; stamp failures and pass-level infrastructure errors
fail startup. Ansible is skipped (no
K8s resource to probe — `ExecutionRef` is its only idempotency signal);
that residual window is accepted risk. Post-stamp reconciliation is
triggered by the execution-resource watches' initial-sync Create events and
the RemediationRequest watch — status-only stamps are filtered by the
generation predicate by design. The stamp is cleared (reason
`ProvenanceResolved`) when positive evidence replaces it: the
`ExecutionRef` writers and the shared terminal-mark funnel. In a
fleet-disabled standalone deployment the stamp converts would-be-terminal
misconfigurations into bounded one-minute requeues — conservative by
design, and observable via the requeue events.

**Elected provenance re-pass + pending-lane gate (CodeRabbit 7Am4Da).** The
pre-start pass probes can interleave with an OLD controller still running
during a rolling upgrade: the pass probes a WFE's backend NotFound, the old
controller (which writes `ExecutionRef` only after its started audit)
dispatches it right after the probe, and this replica's conclusions are
stale. Once THIS manager is elected the old controller has stopped
dispatching, so a re-pass makes the conclusions final.
`RunElectedProvenanceRepass` (goroutine on `mgr.Elected()`, under a
cancellable child of the signal context) re-runs the pass after election; a
non-ctx failure records the error and cancels the manager context —
`mgr.Start` returns nil on graceful cancel, so `main` checks the captured
error after Start returns and exits 1 (a failed re-pass re-opens the window;
the replica must not continue as leader). The pending-lane gate
(`pendingLaneGateArmed` on the reconciler, ARMED by the wiring immediately
before mgr.Start and closed by the re-pass's success callback — armed by
wiring, not by default, so a reconciler constructed outside this path runs
in the steady state and nothing can defer forever) defers every no-evidence
WFE's pre-creation lane while armed — validation events and terminal marks
alike — with a one-second bounded requeue (the window is bounded by the
re-pass duration), including the fleet-disabled terminal decision and the
deletion backend-safeguard skip (which then takes the conservative path —
its retry budget finalizes regardless, so it cannot hang). Evidence-carrying
WFEs (including startup-pass `ProvenanceUnknown` stamps) are never deferred;
brand-new no-evidence WFEs created during the window are also deferred
(~1s requeues, dispatch included) — strictly conservative and bounded by
the re-pass duration. With the shipped default `leaderElection: false` (`weconfig`), `Elected()`
closes at manager start, so the gate window is just the re-pass duration.

**`leaderElection: false` residual risk (documented, accepted).** The shipped
WFE default disables leader election: with the supported single-replica /
Recreate upgrade shape, the pre-start pass is authoritative and the elected
re-pass degenerates to an immediate post-start re-verification. Multi-replica
rolling upgrades under `leaderElection: false` can run two dispatching
controllers simultaneously — the re-pass narrows but cannot fully close that
window (it fires on `Elected()`, which closes immediately for every replica
when leader election is off). Operators running multi-replica WFE must enable
leader election; single-replica deployments need no change.

**Residual windows (documented, accepted).** Two narrow interleavings can
still leave a backend running without its WFE tracking it: (1) the
creation-attempt status write itself fails after a backend was created —
the evidence is exactly what failed to persist; the controller requeues and
recovers as soon as any status write succeeds, and the pre-existing class
(a Pending WFE with an unrecorded backend) behaves identically on `main`.
(2) A controller upgrade to this version while fleet is disabled, with
pre-upgrade Pending WFEs whose backends were created by the older controller
(no `ExecutionCreationAttempted` evidence): the startup pass STAMPS every
such WFE whose backend cannot be proven absent (`ExecutionProvenanceUnknown`
→ bounded requeue, adopted or cleaned up once fleet is restored) — only the
pass's skipped classes terminal-fail observably (`ConfigurationError`:
unresolvable legacy Job names, Ansible). Operators upgrading a
fleet-disabled deployment with in-flight executions should restore fleet
first. Both are documented here rather than engineered around; the
alternative (never terminal-marking an evidence-less Pending WFE)
reintroduces the endless-requeue failure mode this change removes.

**No backwards compatibility for pre-#2792 versions (owner decision,
#2796).** The upgrade path supports the *Pending* population only. Two
legacy states are explicitly out of scope and require the operator to drain
in-flight executions before upgrading from a pre-#2792 release (release
notes repeat this): (a) a WFE an old-version controller dispatched and then
terminal-marked pre-execution (`Failed`, `WasExecutionFailure=false`, no
evidence) — same-version controllers cannot produce this state because
`createPendingExecutionResource` persists `ExecutionCreationAttempted`
before executor Create and returns without dispatching when that write
fails, and the replacement-create lane is only reachable after a prior
create attempt (the Ansible AWX-ambiguity window is the one documented
same-version residual and is evidence-protected for the same reason); and
(b) hub-routed legacy executions — the pre-change standalone factory
ignored a non-empty execution cluster ID and ran the Job on the hub; after
upgrade the pass stamps these and the reconciler can neither read nor clean
the hub Job (restoring fleet does not help: the probe then targets the
catalog cluster). New dispatches fail closed in both cases.

**Externally-deleted backend confirmation (#2796, CodeRabbit 7A1GDJ/
7A1GDQ).** A single NotFound existence-check result for a WFE with an
`ExecutionRef` is never authoritative: hub reads go through the informer
cache and remote reads through the MCP gateway, both of which can serve
stale absence. The pending lane therefore confirms before any terminal
mark: hub identities re-read through the uncached `APIReader` in the same
reconcile; remote identities use a PERSISTED three-observation protocol — first
NotFound writes the `BackendNotFoundObserved` condition
(FirstNotFoundObservation), a later NotFound at least
`backendNotFoundConfirmDelay` (30s) after promotes it to a persisted
SecondNotFoundObservation (short requeue), and only a still-later NotFound
observing that persisted second state confirms — every state transition is
written before it is relied upon, so a stale condition left behind by a
failed clear can never let a single fresh NotFound confirm (the clear
itself propagates failures and retries). Before the terminal mark
the lane retries the mandatory `execution.workflow.started` audit with the
recorded reference (at-least-once: a WFE whose audit already succeeded may
emit a duplicate); an audit failure keeps the WFE Pending with a requeue. A
cache-lag NotFound that the authoritative read disproves resumes the normal
pending flow — no terminal mark, no second dispatch. The same contract
governs the create-collision lanes: a Job or PipelineRun that produced an
AlreadyExists and then reads NotFound (cache lag or deletion race) requeues
— for hub PipelineRuns one authoritative APIReader re-read resolves the
lag in-reconcile and classifies the collision from the authoritative
object — never a terminal RaceConditionError/Unknown. An own-labeled Job
collision (the Job carries the CURRENT WFE's owner label) requeues too:
the owner label alone authorizes nothing, and the next reconcile's
existence check performs the real identity verification
(`IsExpectedJob`/`verifyExistingJob`: immutable bundle image and provenance)
before any adoption. The collision's VERIFICATION state partitions the
outcome (#2796, CodeRabbit round 5): an UNVERIFIED collision (the
executor's verification read could not be performed — NotFound from cache
lag or a deletion race, or any read error such as ServiceUnavailable,
while the create proved the Job exists server-side) requeues without
bound, because it is never terminal evidence and repeated failure is possible
(a broken/disconnected watch on hub lanes; the MCP gateway's read
consistency is not established from the controller) — the requeue emits a
rate-limited Warning event, and the repeated selection audit is idempotent
server-side (DD-AUDIT-010's deterministic `event_id` registry). Unknown is
reserved for a VERIFIED mismatch, which runs the bounded
OwnBackendCollisionObserved protocol: only a second spaced observation of
the same verified mismatch falls back to the fail-closed Unknown mark,
bounding the loop for a permanently mismatched occupant. An unlabeled occupant of
the deterministic per-WFE Job name terminal-marks immediately — no
adoption path exists for it (our creates always label). Tekton's
label-based adoption (`pipelineRunOwnedByWFE`) is scoped out of #2796 as
the pre-existing Issue #190 contract: PipelineRun names are per-target, so
cross-WFE collision is the designed-for case and labels are the
discriminator. The Tekton collision lane's own transient-read-error branch
(terminal `RaceConditionError` on a failed verification read) is tracked
as issue #2806.

**Pass request deadlines (#2796, CodeRabbit 7A1GB0).** Every API request the
pass issues (List pages, client acquisition — fleet-mode `ClientFor`
performs gateway discovery — backend probes, stamp reads and writes) runs
under a 30s per-request timeout. A child deadline that fires while the pass
context is alive becomes `PassRequestDeadlineError`, whose chain
deliberately does NOT wrap `context.DeadlineExceeded`: main classifies it as
a startup refusal (exit 1) and the elected re-pass as a failure (manager
stop), never as shutdown — a misclassified one would leave the pending-lane
gate closed with the manager running as leader and no error recorded.
Parent-context shutdown keeps the raw ctx error (shutdown-interrupted
classification). Probe and client-acquisition deadlines propagate as pass
failures (CodeRabbit 7A1GB0 round 2): a stamp after an unanswered request
would let the pass succeed without proving the backend absent, and an
unbounded `ClientFor` discovery call (ListTools against a nonresponsive
gateway) would block the pass. Non-deadline probe and acquisition errors
keep the conservative `ProbeFailedAtStartup` stamp, matching the pass's
existing transient-error treatment.

**A fleet cluster named `local` (owner decision: no name reservations).**
The wire contract has no reserved names (Decision 1). Internally, however,
the hub's canonical resource IDs use `registry.ReservedHubClusterID`
(`"local"`) as the opaque hash salt (Decision 5, no rehash), and the console
policyread `historyKey` join reduces the hub identity through the same
constant — so a fleet cluster actually named `local` produces canonical IDs
and history keys identical to the hub's for the same resource coordinates,
on both join surfaces. The system does not special-case the name (owner
decision); operators should simply avoid naming a fleet cluster `local`.

5. **CanonicalResourceID migration: none.** Hub-local canonical resource IDs
   embed the sentinel inside an opaque sha256 (`inventory.CanonicalResourceID`).
   They remain stable: no migration, no rehash. Changing the hash input would
   orphan every hub-local resource ID, every persisted `inventoryLink`, and
   every history join, with no security gain — the sentinel is never exposed
   as a decodable component of the ID.

## Alternatives considered

- **Reject the sentinel on the Console read wire entirely (local mode carries
  no `cluster_id`).** Originally deferred (the console then sent
  `cluster_id=local` in local mode); this is exactly what the shipped v2
  identity model (Decision 1) implements — the wire carries no token at all,
  the hub is the empty identity, and the console follow-up
  (kubernaut-console#263) aligns the console to it.
- **Reserve the name in CRD validation.** Rejected: the gateway CRDs are
  managed by the external MCP Gateway; kubernaut does not own their admission.
- **Fail the whole registry sync when one colliding registration appears.**
  Superseded by the v2 identity model (Decisions 1–2): with the hub as the
  empty identity there is nothing to collide with, so no reservation ships
  and a cluster named `local` is served as an ordinary fleet cluster
  (IT-AF-2792-001; UT-FLEET-2792-005, UT-FLEET-RF-005). The historical v1
  design — the extractor rejecting the single colliding entry (error log,
  never registered) while the rest of the fleet stayed readable, and the
  clusterread list failing closed on a colliding snapshot as defense in
  depth — was removed together with the reservation; neither rejection
  path exists in the shipped contract.
- **Migrate canonical resource IDs off the sentinel.** Rejected: see Decision
  5.

## Compliance mapping

| Control | Application |
|---------|-------------|
| FedRAMP AC-4 | No identity aliasing between the fleet and hub-local identity spaces |
| FedRAMP AC-6 | Authorization-branch integrity: a fleet cluster cannot take the hub-local SAR branch |
| FedRAMP SI-10 | Input validation: the hub is the empty identity only; every non-empty identity is fleet-routed and fails closed when fleet access is unavailable (no silent fallback to a default identity) |
| FedRAMP AU-2/AU-3 | A fleet cluster's reads can no longer be misattributed as hub-local audit traffic (empty identity = hub, unambiguously) |
| SOC2 CC7.2 | Fail-closed outcomes are observable (requeue events, terminal marks with the true cause, audit events) |
| OWASP ASVS 5.1/4.1 | Input validation: no default-identity aliasing; a stale sentinel emitter gets ordinary fleet routing — succeeding only if an accessible fleet cluster named `local` exists, and failing explicitly when the identity is unroutable or fleet access is unavailable — never a silent hub fallback |

## Testing evidence

- No-reservation identity model (v2): a cluster named `local` is served as
  an ordinary fleet cluster — `IT-AF-2792-001` (clusterread serves it
  through the ordinary fleet lane), `UT-FLEET-2792-005` / `UT-FLEET-RF-005`
  (reader factories fail closed for every non-empty identity rather than
  rejecting the name). The registry extractor carries no sentinel
  special-case by construction.
- `UT-AF-2792-001/002` — clusterread exact-read and list behavior under the
  empty-identity hub contract.
- `UT-AF-2792-003..005` — persisted history attribution contract (empty =
  hub, non-empty never coerced, canonical-ID join preserved).
- `UT-FLEET-RF-002` / `UT-FLEET-RF-005` (inverted) — local reader factory
  fail-close for every non-empty identity, sentinel included.
- `UT-EM-2792-001..004` — effectiveness monitor `ReaderFor`: the hub reader
  only for the empty identity; fail-close for the legacy local sentinel (an
  ordinary fleet identity) and for any fleet identity when no reader factory
  is configured; delegation to the configured factory for fleet identities.
- `UT-RO-2792-001..003` — remediation orchestrator hash-capture nil-factory
  fail-close.
- `UT-SP-2792-001/002` — SP enricher fleet-signal fail-close; only the
  empty identity enriches from the hub.
- `UT-GW-2792-001/002` — Gateway local-mode fail-close for every non-hub
  cluster attribution, the legacy sentinel included; their integration
  twins IT-GW-2555-001/002 pin the same fail-closed contract through the
  real adapter (flipped from the pre-v2 ignore-and-discard contract).
- `UT-FLEET-2792-005`, `UT-WE-2792-001/002`, `IT-WE-2378-001/IT-WE-2792-003` —
  MCP/local reader and WFE client factories: the gateway lane is required
  for every non-empty identity (sentinel included; UT-WE-2378-001/002 and
  the IT counterpart assert the inverted fail-close contract). `UT-WE-2792-004`
  rejects the legacy local sentinel as a fleet identity — DD-FLEET-007's
  remote-execution rejection applies to it like any fleet identity; only the
  empty identity is hub-executable — and `UT-WE-2792-005/006/007` pin the pending-lane terminal
  ConfigurationError: the pending existence checks (Job and Tekton) and the
  collision-lane execution-client entry points classify
  `fleet.ErrFleetDisabled` via `markFleetDisabled`, and the terminal outcome
  propagates as an early return so it is never overwritten by the
  Deduplicated classification.
- `UT-EM-2792-005/006` — EM terminal fleet-disabled mismatch vs retryable
  transient factory errors (typed `ErrFleetReaderUnavailable`).
- `UT-WE-2792-011` — every post-evidence fleet-disabled site (collision
  entry, both replacement sites, the pending create path, the job collision
  branch) requeues at the bounded cadence with `handled=true` escaping the
  Deduplicated classification; `UT-WE-2792-012` — the
  `ExecutionProvenanceUnknown` stamp is backend-may-exist evidence and is
  cleared by positive evidence; `UT-WE-2792-013` — the stamp-failure
  fail-startup contract (persistent write failure, conflict exhaustion,
  NotFound-as-success on either side, transient-retry recovery with the
  sequence re-run, evidence arriving mid-retry, cancelled ctx during
  backoff); `IT-WE-2792-004a/b/c` — the startup provenance pass against a
  pre-Start manager (stamp/no-stamp/skips, fleet-enabled probe, concurrent
  replicas); `UT-WE-2792-014` — the elected re-pass sequence (election gate,
  pass-under-cancellable-ctx, non-ctx failure callback, ctx-class
  shutdown silence, never-elected silence); `UT-WE-2792-015` — the
  pending-lane gate (closed-gate deferral without events or terminal marks,
  open-gate steady state, evidence-carrying WFEs never deferred,
  fleet-disabled terminal deferral, deletion-safeguard skip requires the
  gate, including the reconciler-level conservative path).
- `UT-WE-2792-016a-f` (#2796) — the pass's per-request deadline contract
  (the sentinel is not ctx-classified, child-deadline translation,
  parent-shutdown passthrough, prompt return instead of burning the stamp
  retry budget, the elected re-pass treats the sentinel as a failure) and
  stamp identity (a recreated same-name WFE receives no stamp).
- `UT-WE-2792-018a-d` (#2796) — probe-path deadlines and conservative
  stamps: a client-acquisition or backend-probe request deadline fails the
  classification (never a stamp — the pass must not succeed while a request
  went unanswered), while non-deadline probe and acquisition errors keep the
  conservative `ProbeFailedAtStartup` stamp.
- `UT-WE-2792-017a-d` (#2796) — the externally-deleted confirmation
  contract: hub informer-lag NotFound disproven by the authoritative read,
  confirmed hub absence terminal-marks after the started-audit retry, a
  failed audit retry keeps the WFE Pending, remote NotFound requires a
  second observation after the confirm delay, the reappear-then-disappear
  sequence restarts the confirmation, and the full pending reconcile
  through a stale cache at both the existence check and the collision
  verification never terminal-marks (UT-017g).
- `IT-WE-2792-006` (#2796) — the production `cmd/workflowexecution` binary,
  run as a subprocess against envtest with RBAC-denied stamps, exits 1 with
  the refusal log and no manager-start log: the fail-startup wiring proven
  at the process boundary.
- The EM and SP integration suites route remote reads through the
  production `mcpclient` factory against an in-process mock MCP gateway
  (CodeRabbit no-mocks policy: real routing component, endpoint double).
- `UT-KA-2792-003`, `UT-GW-2792-002` (extended) — ingestion carries no
  sentinel normalization: KA keeps `local` as an ordinary fleet cluster name
  (only the `default` display placeholder maps to the empty hub identity),
  and the Gateway treats the sentinel as a fleet identity (empty resolves
  local; the fleet-mode sentinel routes through the reader factory and
  fails closed).
