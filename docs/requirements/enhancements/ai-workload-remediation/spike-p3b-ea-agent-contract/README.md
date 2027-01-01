# Spike P3-B — EA-Agent I/O Contract

**Status**: Not started
**Timebox**: ½ day (paper spike)
**De-risks**: Proposal Phase 3 (measured verification) — the spike's output is a contract the Effectiveness injection point implementers can build against, independent of that proposal's timeline

## Objective

Draft the `verify-inference-slo` EA-agent contract as a design-decision
document, validated against EffectivenessMonitor's **actual** phase machine —
before #859 is implemented. Output: a reviewed contract an implementer can
build against, independent of #859's timeline.

## Background

#859 (Effectiveness injection point — open proposal) defines EM invoking
customer-defined validation agents with fallback to built-in dimensions. EM
today is watch-driven, read-only, and deterministic
(`Pending → [WaitingForPropagation] → Stabilizing → Assessing`). The contract
must survive that model: no new async states, no write path, fail-safe
fallback.

## Test Scenarios (paper checks against real code/docs)

### P3B-001: Input contract

Map the agent's required inputs (signal context, recipe envelope reference,
target endpoint, concurrency bound) to what EM can supply at assessment time.
Check against `api/effectivenessassessment/v1alpha1/` fields.

### P3B-002: Output contract

Define the verdict schema (pass/fail/degraded + metrics + reason) and how it
feeds EM scoring. Confirm no scoring semantics break: built-in dimensions
must still compute when an agent is configured or fails.

### P3B-003: Fallback semantics

Specify fail-safe-not-fail-silent: agent missing, agent fails, envelope
absent, catalog unavailable → built-in dimensions + explicit audit annotation
naming what was not verified.

### P3B-004: Timing fit

Name **both** boundaries explicitly. Assessment **starts** when the
stabilization window expires (`Stabilizing → Assessing`); the hard limit is
the **validity deadline** (`ValidityDeadline`), which is distinct from — and
later than — the assessment start. The agent contract must specify that
assessment remains open until the verdict arrives or the validity deadline
expires: a probe finishing after assessment starts but before the deadline
is admissible. Record the required trigger semantics without extending EM's
phase machine.

## GO/NO-GO

- **GO**: contract is implementable against the current EM phase machine with
  zero changes to its state model; fallback paths all observable.
- **NO-GO**: contract requires EM async states — feed back into #859 before
  it is implemented.

## References

- `docs/services/crd-controllers/07-effectivenessmonitor/overview.md`
- ADR-EM-001 (EffectivenessMonitor lifecycle)
- Issue #859 (EM externalized effectiveness validation)
