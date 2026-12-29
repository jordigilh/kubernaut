# Spike P5-A — v1.7 Supervision Signal Mapping

**Status**: Not started
**Timebox**: ½ day (paper spike)
**De-risks**: Proposal Phase 5 (Wave 3 — agent-harness management)

## Objective

Map every Wave-3 signal to its source in the v1.7 designs
(#1535/#1681/#1536), and split Wave-3 workflows into **spikable now** (no v1.7
dependency) vs **blocked on v1.7**.

## Background

Wave 3 (agent-harness management) consumes v1.7's supervision primitives
rather than rebuilding them: AuthBridge interception of every outbound
LLM/MCP call (#1535), the shadow-evaluator tee (#1681), OpenShell sandbox,
tool-call budget caps at the interception point (#1536). None exist in code.
The proposal must not assume their shape — but it can validate which of its
signals they will and will not provide.

## Test Scenarios (paper checks against issue texts and ADRs)

### P5A-001: Signal-source matrix

For each Wave-3 signal — iteration-budget exhaustion, runaway/retry loops,
token-spend anomalies, session failures, provider errors, injection verdicts
on tool-server egress — record the source: AuthBridge tee, harness session
events, Prometheus, or MCP gateway telemetry (from spike P4-A).

### P5A-002: Spikable-now split

For each Wave-3 workflow (session interrupt/kill, agent rollback,
model-tier rerouting, spend circuit breaker, tool-call cap enforcement),
mark: implementable pre-v1.7 against a plain Deployment-based harness, or
requires AuthBridge/OpenShell primitives.

### P5A-003: Dogfood target

Confirm kubernaut's own stack (KA/AF sessions, its own MCP gateway) can host
the pre-v1.7 spike scenarios without a design partner.

### P5A-004: Boundary check

Re-verify the BR-SECURITY-554 boundary holds under this mapping:
agent-runtime supervision is consumed, not claimed; no signal in the matrix
requires threat-grade security posture.

## Decision criteria

Mutually exclusive and complete over the two measured properties —
(a) every signal has a named source, (b) the count of pre-v1.7-spikable
workflows:

- **GO**: every Wave-3 signal has a named source — pre-v1.7 or
  v1.7-tagged; v1.7-tagged signals are recorded as blocked-on-v1.7 in the
  matrix (a mapping output, not a failure) — AND at least the
  session-interrupt and spend-circuit-breaker workflows are spikable
  pre-v1.7. (So: all six signals named with four v1.7-tagged and both
  workflows spikable = GO.)
- **NO-GO**: any signal has no identifiable source at all, OR fewer than
  two workflows are spikable pre-v1.7 — Phase 5 is re-sized to the v1.7
  milestone boundary and the proposal says so. (So: all signals pre-v1.7
  but session interrupt blocked = NO-GO.)

## References

- Issues #1536, #1535, #1681, #1516
- `docs/requirements/BR-SECURITY-554-threat-remediation.md` (Product
  Boundaries)
- Proposal Phase 5; spike finding 10 (v1.7 convergence)
