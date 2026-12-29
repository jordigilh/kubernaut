# Spike P4-A — MCP Gateway Telemetry Inventory

**Status**: Not started
**Timebox**: 1 day
**De-risks**: Proposal Phase 4 (Wave 2 MCP telemetry adapter)

## Objective

Record what the MCP Gateway (Envoy AI Gateway / Kuadrant) **actually exposes**
today per tool/route, and answer: does gateway telemetry alone suffice for
tool error-rate and timeout signals, or do MCP servers need their own
metrics?

## Background

The proposal's Wave-2 adapter assumes tool error/timeout counters and
schema-drift diffs are derivable from gateway telemetry. Never verified. The
`multi-cluster-mcp-gateway` spike (S1–S13) left standing infrastructure and a
tool-coverage matrix but did not inventory telemetry.

## Test Scenarios

### P4A-001: Enumerate gateway metrics

Stand up the MCP Gateway (reuse S1–S13 infra). Scrape and record every
Prometheus metric it exposes, labeled by route/tool where possible.

### P4A-002: Generate failure traffic

Drive tool calls against the K8s MCP server: successes, timeouts,
malformed-tool-call errors, and a tool-schema mismatch (simulating a rolled-
back server). Record which failures are distinguishable in gateway metrics.

### P4A-003: Signal-shape mapping

Map observable failures to the proposal's signal shapes (tool error rate,
tool timeout, schema drift) and draft the adapter contract per DD-GATEWAY-010
naming conventions.

### P4A-004: Coverage gap statement

List which Wave-2 signals gateway telemetry cannot provide (e.g. schema
drift may need `tools/list` diffing server-side).

## GO/NO-GO

The criteria are mutually exclusive: GO requires every listed signal; NO-GO
applies when any one is missing.

- **GO**: gateway metrics provide **all three** — per-tool attribution (a
  failing tool is identifiable, not just an aggregate error count),
  derivable error rates, AND derivable timeout metrics; adapter contract
  drafted; remaining gaps (e.g. schema drift needing server-side
  `tools/list` diffing) explicitly scoped as server-side work.
- **NO-GO**: any required signal is missing — no per-tool attribution, or
  error rates/timeout metrics not derivable — Wave-2 scope changes to
  MCP-server-side metrics first.

## References

- `docs/spikes/multi-cluster-mcp-gateway/` (S1–S13)
- ADR-068 (gateway-only fleet topology), DD-GATEWAY-010 (adapter naming)
- Proposal Wave-2 signal table
