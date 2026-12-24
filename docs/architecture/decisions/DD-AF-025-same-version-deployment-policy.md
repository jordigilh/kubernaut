# DD-AF-025: Same-Version Deployment Policy for Cross-Service Audit Emission

- **Status**: Accepted (owner policy ruling; no code change)
- **Date**: 2026-12-22
- **Issue**: [#2903](https://github.com/jordigilh/kubernaut/issues/2903) (ruled on PR [#2908](https://github.com/jordigilh/kubernaut/pull/2908) review thread A)
- **Related**: DD-AF-024 (companion rulings from the same review loop), ADR-034 (unified audit table), DD-AUDIT-003 (per-service audit trace requirements), BR-AUDIT-005 v2.0

## Context

Every new audit event type lands as a coordinated same-commit change across the
monorepo: the emitter's payload builder (`pkg/apifrontend/audit/store_adapter.go`),
the DS OpenAPI discriminator entry (`api/openapi/data-storage-v1.yaml`), the
regenerated ogen client, and the embedded spec copies. Precedents: #2749
(`console.audit_lifecycle_read`), #2766 (execution reads), #2833 (history reads),
#2884 (follow-up reads), #2903 (`console.session_transcript_read`).

The #2908 review loop raised the gap: nothing *enforces* that a receiving
DataStorage instance supports a new event type's discriminator when a newer
API Frontend serves reads against it. An older DS batch reader rejects the
event at oneOf validation before persistence; the rejected record moves to
bounded process-local quarantine without replay, so reads served during such
a window would leave no durable audit record — an AU-2/AU-3 attribution gap.

## Decision

**Owner ruling: AF and DS deploy together in the same version, and backwards
compatibility is not supported.** Monorepo atomic versioning is an enforced
deployment policy, not an assumption:

1. Backwards compatibility is not supported, and version skew is outside
   the supported deployment model — **as an ordered-procedure obligation,
   not an automatic property of a single Helm release**. A single
   `helm upgrade` that changes both the AF and DS images applies all
   non-hook resources together (DD-PLATFORM-003: Helm has no sync-wave
   readiness gate), so during that concurrent rollout a new AF pod CAN
   serve transcript reads while older-schema DS pods still run — the
   quarantine-loss window exists in that window of time. The supported
   procedure is ordered: (1) roll out DataStorage first, (2) confirm the
   rollout with `kubectl rollout status` on the DataStorage Deployment,
   (3) then roll out AF. A concurrent `helm upgrade` of both images is
   outside the supported procedure; deployments that use it accept the
   transient audit-loss window.
2. The optional DS-side persistence/replay of schema-rejected records
   (durable recovery for unsupported windows) is **not warranted** under this
   policy and will not be pursued.
3. Operator obligation: deploy AF and DS from the same release together,
   as with every prior audit-event addition, using the ordered procedure
   above (DS first, confirm its rollout, then AF). For a DS rollback, stop
   the newer producer and drain its pending audit work while compatible
   receivers are still in place.

The policy generalizes to same-repo service pairs that share a wire contract
via the monorepo (AF↔DS is the prompted case); it is recorded here rather
than per-future-event-type.

## Consequences

- New audit event types continue to land as coordinated same-commit changes
  with no additional compatibility machinery.
- Review tooling findings premised on version-skewed deployments of
  same-repo producer/consumer pairs can cite this DD as out-of-scope by
  policy — provided the deployment followed (or the finding assumes) the
  ordered upgrade procedure; a concurrent both-image `helm upgrade` is not
  covered by the policy exclusion.
- Should the deployment model ever change (e.g. independently versioned
  services), this DD must be revisited and the rejected-record recovery
  question re-opened.
