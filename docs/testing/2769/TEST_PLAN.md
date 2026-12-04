# Test Plan: Interactive Discovery Terminal-State Safety (#2769)

IEEE 829-2008 hybrid (condensed — ephemeral plan for a scoped fix; see
`docs/plans/2769/IMPLEMENTATION_PLAN.md` for the design narrative).

## 1. References

- Issue: kubernaut#2769 (run 47252842506 evidence chain)
- BRs: BR-KA-267 (inactivity-bound cascade), BR-INTERACTIVE-010 (interactive
  sessions reach observable terminal state), BR-AUDIT-005 (audit never blocks
  business logic)
- Controls: FedRAMP AU-2/AU-3/AU-9; SOC2 CC7.2; OWASP ASVS V8 (logging/monitoring
  integrity — no log-forging via reason strings; failures observable); GA
  fail-open-safety dimension 12

## 2. Scope

KA interactive `discover_workflows` path: bounded audit emission, terminal
auto-close predicate, gate observability, name-enrichment crash guard.
Out of scope: autonomous path (unchanged), AA/AF controllers.

## 3. Scenario matrix (requirements-based)

| ID | Scenario | Tier | Proves |
|---|---|---|---|
| UT-KA-2769-001 | DS hangs forever → StoreAudit returns within bound, reports drop | UT | bound fires (BR-KA-267, AU-9) |
| UT-KA-2769-002 | healthy DS passthrough unchanged | UT | no behavior change |
| UT-KA-2769-003 | cancelled caller via StoreBestEffort still emits (detached, ADR-038/AU-12); direct StoreAudit rejects the cancelled ctx | UT | audit never dropped on cancellation |
| IT-KA-2769-002 | buildAuditStore wires the bounded wrapper at default bound | IT | production wiring (CHECKPOINT W) |
| IT-KA-2769-003 | failed discovery (llm_parsing_error) closes with #1438 ordering | IT | zombie eliminated |
| IT-KA-2769-004 | legitimate recommendation keeps session active | IT | no false close |
| IT-KA-2769-005 | failed selection retaining WorkflowID (catalog_unavailable) closes with typed cause | IT | close-predicate gap (review r1 #2a) |
| IT-KA-2769-006 | alternatives surviving failure keep session alive | IT | no false close (review r1 #2b) |
| IT-KA-2769-007 | completed_no_match nothing-selectable closes | IT | zombie class (review r1 #3) |
| E2E-KA-2769-001 | fullpipeline interactive discovery terminal-FAILURE journey (exhaustion → session terminates, not zombie) | E2E | the uncovered failure leg (#2769); happy-path interactive journeys already covered by A2A/MCP lanes |

Gate bracket logs (Step 4) are covered as a side effect of every
investigator-level spec that traverses the gate; no dedicated UT asserts log
emission (log content is diagnostic, not contract).

## 4. Coverage stance

All in-scope business scenarios above have proving tests (10/10; critical
scenarios — bound fires, no false close, #1438 ordering — 100%). No
coverage-only tests. UT series lives in `internal/kubernautagent/audit`;
IT-KA-2769-002 in `cmd/kubernautagent`; IT-KA-2769-003..007 in
`internal/kubernautagent/mcp/tools` (the mcp/tools series therefore starts
at 003); E2E-KA-2769-001 in `test/e2e/fullpipeline`.
