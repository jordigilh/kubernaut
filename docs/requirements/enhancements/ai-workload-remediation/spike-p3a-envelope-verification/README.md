# Spike P3-A — Envelope-Verification Feasibility

**Status**: Not started
**Timebox**: 1 day
**De-risks**: Proposal Phase 3 (measured verification)

## Objective

Empirically test the proposal's riskiest claim: that a bounded GuideLLM probe
(~300 s) can produce a **meaningful** structured verdict by comparing live
probe results against a recipe's matched-harness benchmark envelope.

## Background

The proposal (Phase 3) claims verification can graduate from "alert cleared"
to "measured performance back inside a validated envelope," delivered as a
`verify-inference-slo` EA agent. Two assumptions are unvalidated:

1. A probe injects its own known concurrency; catalog sweeps are measured at
   fixed concurrency. Is the comparison meaningful, or does the probe only
   measure itself?
2. The probe must not re-fire the alerts the remediation just cleared
   (false-negative verification), and the agent trigger must work with EM's
   timing. Note: EM's stabilization window is a **configurable wait before
   assessment, not an assessment deadline** — EM returns during stabilization
   and starts assessment after the window expires
   (`reconcile_orchestrate.go:86-103`, `reconcile_validity_phase.go:115-167`).
   The spike therefore tests the proposed agent trigger and assessment
   deadline; it does **not** require every probe to finish within five
   minutes.

## Test Scenarios

### P3A-001: Deploy baseline

Deploy vLLM from an inference-playbooks recipe (a Forge-receipt-bearing one —
e.g. glm-5.3-flash/h200 — not the contributed GB200 exemplar) into the demo
cluster. Record the recipe's `result.json` sweep as the envelope.

### P3A-002: Run bounded probe

Run `benchmarks/manifests/guidellm-8k1k-job.yaml` (parameterized:
`REPLACE_ME` endpoint/model/tokenizer + results PVC) at a concurrency matching
a sweep point. Cap at `max_duration 300 s`.

### P3A-003: Compare against envelope, with baseline repeats

Compare probe TTFT/ITL percentiles against the sweep at matched concurrency.
Produce the structured verdict JSON (pass/fail/degraded) the EA agent would
return. **Repeat the baseline deployment probe at least twice** to establish
verdict reproducibility — a probe that always returns `pass` without
discriminating is a failed probe, not a working one.

### P3A-004: Blast radius, timing, and agent trigger

During the probe: does `VLLMQueueBacklogHigh` or TTFT SLO-burn re-fire? Can
the probe execute — and its verdict be consumed — between remediation
completion and the (configurable) assessment deadline, at the configured
window value? Record the observed agent-trigger timing against
`Stabilizing → Assessing` transitions and GPU-hour cost per probe. A probe
longer than the configured window is admissible if the agent trigger defers
assessment; record how.

### P3A-005: Controlled degradation

Inject a known degradation (e.g. lower `max_num_seqs` below the recipe's
pinned value, or halve the replica count) and re-run the probe at the same
concurrency. The verdict MUST change from `pass` to `degraded`/`fail` —
this is the negative control proving the envelope comparison detects real
regressions rather than matching any baseline-adjacent result.

## GO/NO-GO

- **GO**: probe verdict is reproducible on repeated baseline runs,
  meaningful at matched concurrency, discriminates the controlled
  degradation (P3A-005), does not re-fire alerts at probe concurrency (or a
  safe concurrency bound is identified), and the agent trigger works against
  the configurable stabilization window without hard-coding a five-minute
  assumption.
- **NO-GO**: envelope comparison is only self-referential, or the verdict
  does not change under controlled degradation — Phase 3 falls back to
  alert-resolution + query-spec metrics only.

## References

- `docs/requirements/enhancements/AI_WORKLOAD_REMEDIATION_PROPOSAL.md` (Phase 3)
- `docs/spikes/ai-workload-remediation/README.md` (triage: benchmark manifests)
- inference-playbooks `benchmarks/manifests/guidellm-8k1k-job.yaml`
