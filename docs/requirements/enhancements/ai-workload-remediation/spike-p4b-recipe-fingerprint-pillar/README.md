# Spike P4-B — Recipe Fingerprint & Pillar Dry-Run

**Status**: Not started
**Timebox**: 1 day (two half-day parts)
**De-risks**: Proposal Phase 2/4 — the least-proven technical claim
(restore-to-recipe drift detection) and the Wave-2 pillar registration

## Objective

Two independent paper/code checks:

1. **Fingerprint mechanism**: decide among the candidate drift-detection
   mechanisms (including the P4B-003 hybrid) and prove one works on real
   pinned manifests.
2. **Pillar dry-run**: draft the `ai-workload-remediation` pillar entry
   against the multi-pillar data contract's extensibility invariant.

## Background

Round-2 adversarial review established that Kubernaut's spec hash
(`CanonicalResourceFingerprint`) self-compares pre/post/current of the live
resource and **cannot** consume the playbooks' repo-side
`configuration_digest`. Two candidates were named:

- (a) Render the pinned manifest and fingerprint it with Kubernaut's
  canonicalizer
- (b) Port `configuration_digest` to Go

Both must handle pinned-manifest realities: Services omitted per repo policy,
`REPLACE_ME`-style placeholders, two-member LeaderWorkerSet on GB200.

## Test Scenarios

### P4B-001: Mechanism (a) probe

Render 3 pinned manifests of varying shape (single Deployment, LWS
multi-node, RHOAI `LLMInferenceService`) through Kubernaut's canonicalizer.
Each candidate fingerprint must (i) **match** the fingerprint of an
equivalent live resource, and (ii) **differ** after a relevant configuration
change (e.g. changing the KV-cache dtype from FP8 to FP16). Stability alone
— the same digest for unchanged inputs — is necessary but not sufficient: a
fingerprint that survives a real config change detects nothing. Identify
where rendering/placeholder/omission breaks either property.

### P4B-002: Mechanism (b) probe

Port the minimum of `recipe_inputs.configuration_digest` to Go against the
same 3 recipes; compare digests across source and rendered artifacts, under
the same match-and-differ requirements as P4B-001.

### P4B-003: Decision record

Pick (a), (b), or a hybrid; record why, with the failure modes each handles.

### P4B-004: Pillar entry dry-run

Draft the `ai-workload-remediation` pillar registry entry (discriminator,
`targetType` values, schema version, decoder boundary) against the
multi-pillar spike's extensibility invariant: additive-only, no unrelated
CRD/service changes. Feed findings back to that proposal.

## Decision criteria

The two parts are decided independently; NO-GO for the fingerprint part is
the complement of its GO, with the hybrid from P4B-003 counting as a
candidate:

- **GO (both parts)**: at least one candidate — mechanism (a), (b), or the
  P4B-003 hybrid — produces fingerprints that are stable across renders AND
  match equivalent live resources AND differ after a relevant configuration
  change, on all 3 manifest shapes; AND the pillar entry is additive-only.
- **PARTIAL (fingerprint GO, pillar dry-run fails)**: the fingerprint
  requirement is met but the pillar entry would require unrelated CRD or
  service changes. Record the mechanism decision (it stands on its own for
  restore-to-recipe), file the pillar findings back to the multi-pillar
  proposal, and defer registration — neither full GO nor NO-GO.
- **NO-GO (fingerprint fails)**: no candidate, including the hybrid, meets
  all three fingerprint requirements — restore-to-recipe degrades to
  GitOps-diff-based detection (still viable, different contract).

## References

- `docs/spikes/multi-pillar-data-contract/README.md`
- inference-playbooks `docs/recipe-maturity.md` (Forge receipt v2,
  `configuration_sha256` semantics)
- Kubernaut `pkg/effectivenessmonitor/hash/hash.go`
