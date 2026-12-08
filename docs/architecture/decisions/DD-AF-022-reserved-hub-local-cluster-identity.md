# DD-AF-022: Reserved Hub-Local Cluster Identity and Fail-Closed Fleet Identity Resolution

- **Status**: Accepted
- **Date**: 2026-12-06
- **Issue**: [#2792](https://github.com/jordigilh/kubernaut/issues/2792)
- **Supersedes / amends**: DD-AF-018 (explicit cluster identity), DD-AF-020 (fleet-registry cluster projection)
- **Related**: #2584, #2604, #2661, #2750, #2793, kubernaut-console#226

## Context

Real `cluster_id` values in Kubernaut are derived from gateway MCP server CRD
names (`MCPServerRegistration` for Kuadrant, `Backend` for Envoy AI Gateway).
AF's Console read projection instead used the internally defined sentinel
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
   ordinary fleet cluster. No internal reservation exists either: the hub
   hashes as the empty identity in every canonical ID (Decision 5), so a
   fleet cluster named `local` cannot collide with the hub on any join
   surface. No GW/KA ingestion normalization of the sentinel exists — KA
   preserves `local` as an ordinary fleet name and the Gateway routes it as
   a fleet identity (see the testing-evidence section).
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
    keep such records' empty identity verbatim — the hub is the empty
    identity on every surface, the canonical-ID history join included. This
    is explicit persisted-record attribution, not request-path defaulting,
    and is pinned by UT-AF-2792-003/004/005. KA's local-mode REST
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
(set durably *before* executor Create) is present; any such evidence keeps the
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

**Residual window (documented, accepted).** One narrow interleaving can
still leave a backend running without its WFE tracking it: the
creation-attempt status write itself fails after a backend was created —
the evidence is exactly what failed to persist; the controller requeues and
recovers as soon as any status write succeeds, and the pre-existing class
(a Pending WFE with an unrecorded backend) behaves identically on `main`.
This is documented here rather than engineered around; the alternative
(never terminal-marking an evidence-less Pending WFE) reintroduces the
endless-requeue failure mode this change removes.

**No previous installation is supported (owner decision, pre-GA
convention, kubernaut-operator#682).** Kubernaut supports fresh installs
only: no backwards compatibility of any kind is provided for states created
by pre-#2792 (or any earlier) versions, and no persisted-ID stability is
promised across versions. Machinery whose sole justification was the
stability or safety of pre-#2792 states (the startup provenance pass, the
elected provenance re-pass, the pending-lane gate, and the canonical-ID
hash salt) has been removed outright rather than deprecated.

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
failed clear cannot let a single fresh NotFound confirm off a stale FIRST
observation (the clear itself propagates failures and retries). Accepted
residual (CodeRabbit 7BAR6w, owner decision): a FAILED clear of a
persisted SecondNotFoundObservation leaves a state in which one subsequent
stale NotFound confirms — the window is self-limiting (the clear failure
requeues and retries while the backend is observed, and the confirming
terminal write shares the apiserver status-write path that just failed). Before the terminal mark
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
collision (the Job carries the CURRENT WFE's owner metadata — the owner is
read from the `kubernaut.ai/workflow-execution` ANNOTATION first, label
fallback, so a >63-byte WFE name whose label is sanitized to a
prefix+fingerprint still classifies as its own) requeues too:
the owner metadata alone authorizes nothing, and the next reconcile's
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
the same verified mismatch — of the SAME Job, bound by its recorded UID;
a replaced occupant (same deterministic name, different UID) restarts the
observation from scratch — falls back to the fail-closed Unknown mark,
bounding the loop for a permanently mismatched occupant. An unlabeled occupant of
the deterministic per-WFE Job name terminal-marks immediately — no
adoption path exists for it (our creates always label). Tekton's
label-based adoption (`pipelineRunOwnedByWFE`) is scoped out of #2796 as
the pre-existing Issue #190 contract: PipelineRun names are per-target, so
cross-WFE collision is the designed-for case and labels are the
discriminator. The Tekton collision lane's own transient-read-error branch
(terminal `RaceConditionError` on a failed verification read) is tracked
as issue #2806.

**A fleet cluster named `local` — FIXED.** The wire contract has no
reserved names (Decision 1), and with the hash salt removed (Decision 5)
the hub hashes as the empty identity on every join surface, so a fleet
cluster actually named `local` produces canonical IDs and history keys
distinct from the hub's for the same resource coordinates. The #2792
collision no longer exists on any surface; the name needs no special
avoidance.

5. **CanonicalResourceID: no salt.** The hub hashes as the empty identity
   inside the opaque sha256 (`inventory.CanonicalResourceID`). No
   persisted-ID stability is promised (no previous installation is
   supported), so no salt and no migration machinery exist: the empty
   identity is the identity on every surface, wire and canonical ID alike.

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
- **Keep the canonical-ID hash salt for persisted-ID stability.** Rejected:
  no previous installation is supported (owner decision), so there is no
  persisted-ID population to keep stable — and the salt was the sole
  remaining collision surface for a fleet cluster named `local` (removed,
  Decision 5).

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
- `UT-AF-2792-003..006` — persisted history attribution contract (empty =
  hub, non-empty never coerced, canonical-ID join preserved) and the
  hub-vs-`local` separation regression: a fleet cluster named `local`
  produces distinct canonical IDs and distinct history buckets from the
  hub's for identical resource coordinates.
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
- `UT-FLEET-2792-005`, `UT-WE-2792-001/002`, `IT-WE-2378-001` —
  MCP/local reader and WFE client factories: the gateway lane is required
  for every non-empty identity (sentinel included; UT-WE-2378-001/002 and
  the IT counterpart assert the inverted fail-close contract). `UT-WE-2792-004`
  rejects the legacy local sentinel as a fleet identity — DD-FLEET-007's
  remote-execution rejection applies to it like any fleet identity; only the
  empty identity is hub-executable — and `UT-WE-2792-005/006` pin the pending-lane terminal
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
  Deduplicated classification.
- `UT-WE-2792-017a-d` (#2796) — the externally-deleted confirmation
  contract: hub informer-lag NotFound disproven by the authoritative read,
  confirmed hub absence terminal-marks after the started-audit retry, a
  failed audit retry keeps the WFE Pending, remote NotFound requires a
  second observation after the confirm delay, the reappear-then-disappear
  sequence restarts the confirmation, and the full pending reconcile
  through a stale cache at both the existence check and the collision
  verification never terminal-marks (UT-017g).
- The EM and SP integration suites route remote reads through the
  production `mcpclient` factory against an in-process mock MCP gateway
  (CodeRabbit no-mocks policy: real routing component, endpoint double).
- `UT-KA-2792-003`, `UT-GW-2792-002` (extended) — ingestion carries no
  sentinel normalization: KA keeps `local` as an ordinary fleet cluster name
  (only the `default` display placeholder maps to the empty hub identity),
  and the Gateway treats the sentinel as a fleet identity (empty resolves
  local; the fleet-mode sentinel routes through the reader factory and
  fails closed).
