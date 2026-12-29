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
2. A 300 s probe must fit inside EffectivenessMonitor's 5-minute
   stabilization window and must not re-fire the alerts the remediation just
   cleared (false-negative verification).

## Test Scenarios

### P3A-001: Deploy baseline

Deploy vLLM from an inference-playbooks recipe (a Forge-receipt-bearing one —
e.g. glm-5.3-flash/h200 — not the contributed GB200 exemplar) into the demo
cluster. Record the recipe's `result.json` sweep as the envelope.

### P3A-002: Run bounded probe

Run `benchmarks/manifests/guidellm-8k1k-job.yaml` (parameterized:
`REPLACE_ME` endpoint/model/tokenizer + results PVC) at a concurrency matching
a sweep point. Cap at `max_duration 300 s`.

### P3A-003: Compare against envelope

Compare probe TTFT/ITL percentiles against the sweep at matched concurrency.
Produce the structured verdict JSON (pass/fail/degraded) the EA agent would
return.

### P3A-004: Blast radius + timing

During the probe: does `VLLMQueueBacklogHigh` or TTFT SLO-burn re-fire? Does
the probe fit inside a 5-minute stabilization window on the target hardware?
Record GPU-hour cost per probe.

## GO/NO-GO

- **GO**: probe verdict is reproducible, meaningful at matched concurrency,
  fits the stabilization window, and does not re-fire alerts at probe
  concurrency (or a safe concurrency bound is identified).
- **NO-GO**: envelope comparison is only self-referential — Phase 3 falls
  back to alert-resolution + query-spec metrics only.

## References

- `docs/requirements/enhancements/AI_WORKLOAD_REMEDIATION_PROPOSAL.md` (Phase 3)
- `docs/spikes/ai-workload-remediation/README.md` (triage: benchmark manifests)
- inference-playbooks `benchmarks/manifests/guidellm-8k1k-job.yaml`
