# Test Plan: #2760 RAR reviewed-content binding

**Test Plan Identifier**: TP-2760-v1
**Feature**: Wire-level reviewed-content binding for `kubernaut_approve`
**Version**: 1.0
**Created**: 2026-12-04
**Author**: Kubernaut development agent
**Status**: Active
**Branch**: `fix/2760-rar-reviewed-content-binding`
**Base revision**: `1bcb89c74` (`origin/main` after PR #2763)

---

## 1. Purpose and objectives

Issue #2760 records the deliberate deferral from #2564 / PR #2589: the
`kubernaut_approve` wire contract carries `{rar_name, decision, reason}` only,
so a RAR that is deleted and recreated under the same name between the
reviewer's read and the decision write is decided against content the reviewer
never saw. Kubernetes `resourceVersion` protects the *write* against a
concurrent writer of the same object, and the `Get`-then-`Status().Update`
pattern protects against a lost update, but neither binds the decision to the
*instance and content the reviewer observed*.

This plan proves that an approval decision is accepted only when it names the
exact reviewed RAR instance and spec content that the reviewer read.

### Objectives

1. Prove that the approval read returns a review token bound to the RAR
   instance identity (Kubernetes UID) and the immutable spec content.
2. Prove that `kubernaut_approve` fails closed when the token is absent,
   malformed, belongs to another instance (delete/recreate), or belongs to a
   different reviewed content.
3. Prove the rejection is observable: a denial audit event is enqueued with
   the approval correlation identifier and a distinct `stale_review` error
   code, and no status write occurs.
4. Prove the binding does not break legitimate decisions, idempotent replay,
   deadline/terminal immutability, or the concurrent first-writer-wins guard.
5. Prove the binding is enforced at the trusted server layer (AF), not by the
   browser or the LLM caller.

### Success metrics

| Metric | Target | Measurement |
|---|---:|---|
| Requirements-based scenario coverage | 19/19 (18 executed locally, 1 in the CI E2E lane) | Scenario matrix in §6 |
| Critical scenario coverage | 17/17 | Critical rows in §6 |
| Required wiring coverage | 4/4 (W-01..W-04) | §5 |
| UT scenario coverage | 100% of in-scope business scenarios | §6 UT rows |
| Affected build | Pass | `go build ./...` |
| Affected lint | Pass with no new findings | `golangci-lint run` on changed packages |

---

## 2. Authority and scope decisions

### Governing documents

- `BR-ORCH-025` / `BR-ORCH-026`: `docs/requirements/BR-ORCH-025-026-workflow-approval-orchestration.md`
- `BR-AUDIT-005` / `BR-AUDIT-006`: correlated audit reconstruction and RAR decision audit
- `BR-AUTH-001`: authenticated operator attribution
- `ADR-040`: RAR CRD architecture (immutable spec, mutable status)
- `ADR-076`: RAR approval snapshot and terminal decision contract
- `DD-AF-017`: standalone RAR parameter/approval contract
- `DD-AF-018`: RAR reviewed-content binding contract (this change)
- Issue #2582 / PR #2583: fail-closed RAR collision/lifecycle contract
- Issue #2760: this contract

### Approved boundaries

- The review token is **derived, not stored**: no CRD, RBAC, webhook or
  persisted-schema change. `review_token = "v1:" + sha256(uid, spec)`.
- The token binds instance identity (`metadata.uid`) **and** reviewed spec
  content. It excludes status, so a status change (time remaining, audit
  condition) does not invalidate a legitimate review.
- `kubernaut_approve` **requires** the token (enforced by the trusted handler,
  not the JSON schema, so the denial is auditable). Kubernaut targets new
  deployments from scratch and supports no in-place upgrade or backward
  compatibility for this contract, so every caller must read first and there
  is no legacy or optional path. A caller that does not forward the token is
  denied fail-closed, never decided against unseen content. The console client
  implements the contract (`kubernaut-console` PR #245, `d6fa00f3`, tracked by
  kubernaut #2783).
- The RAR spec is immutable (`self == oldSelf` CEL rule), so the content digest
  is defense in depth; instance identity is the authoritative delete/recreate
  guard.
- Workflow catalog substitution is not a residual gap: workflow IDs are
  content-derived (`DD-WORKFLOW-018`), so the reviewed `WorkflowSnapshot`
  cannot resolve to different catalog content under the same ID.

### Out of scope

- Console-side implementation and copy (separate repository).
- Sub-second TOCTOU inside the final `Status().Update` (Kubernetes
  `resourceVersion` already rejects witnesses of a different write; the token
  adds the read-to-write instance binding).
- Persisting the token or digest in the RAR or audit payload (no schema churn).
- Typed/paged RAR-scoped evidence (#2565) and RR cancellation propagation
  (#2588).

---

## 3. Risks and test design

| ID | Risk | Priority | Mitigating scenarios |
|---|---|---:|---|
| R-01 | Decision accepted for a deleted/recreated RAR with the same name | P0 | UT-RAR-2760-002, UT-AF-2760-012, IT-AF-2760-002, E2E-AF-2760-001 |
| R-02 | Decision accepted for unreviewed content within one instance | P0 | UT-RAR-2760-003, UT-AF-2760-013 |
| R-03 | Missing/malformed token silently treated as legacy-compatible | P0 | UT-AF-2760-010, UT-AF-2760-011 |
| R-04 | Stale-review denial is silent (no audit, wrong code) | P0 | IT-AF-2760-004 |
| R-05 | Binding breaks legitimate decision, replay, deadline or concurrency behavior | P0 | UT-AF-2760-014, 015, 016, IT-AF-2760-003 |
| R-06 | Client-side-only enforcement (LLM/browser) | P0 | IT-AF-2760-001, IT-AF-2760-002 |

### TDD phases

1. **RED**: add failing Ginkgo/Gomega scenarios in §6 (UT then IT).
2. **GREEN**: add the derived token, wire it into the read result, the approve
   input and the trusted handler; update the wire schema and tool description;
   CHECKPOINT W for W-01..W-04.
3. **REFACTOR**: extract token derivation from `HandleApprove`/`HandleGet`,
   dedupe the denial error-code mapping, tighten error messages.

### Pass/fail criteria

All §6 rows pass; build and lint clean; no existing affected suite regresses;
the console-compatibility break is documented in the PR description.

---

## 4. Business requirement mapping

| Requirement | Business outcome | Scenarios |
|---|---|---|
| BR-ORCH-026 | A human decision applies to exactly the reviewed proposal | UT-AF-2760-014, IT-AF-2760-001, E2E-AF-2760-001 |
| BR-ORCH-025 | The review read exposes the binding material for the decision | UT-AF-2760-020, IT-AF-2760-002 |
| BR-AUTH-001 | The authenticated actor decision is attributable and not replayed across instances | UT-AF-2760-015, IT-AF-2760-002 |
| BR-AUDIT-005/006 | Denial and success remain reconstructable by correlation id | IT-AF-2760-004 |
| FedRAMP SI-7 | Integrity of the approval decision input (instance + content) | UT-RAR-2760-001..003, IT-AF-2760-002 |
| FedRAMP SI-10 | Strict input validation of the new wire field | UT-AF-2760-010, 011 |
| FedRAMP AU-2/AU-3 | Structured denial with actor, tool, outcome and error code, for missing and stale tokens | IT-AF-2760-003, IT-AF-2760-004 |
| SOC 2 CC7.2 | Tamper/stale-review attempts are detectable from audit traces | IT-AF-2760-004 |
| SOC 2 CC8.1 | This change's own TDD/review evidence (not an event mapping) | §6, PR evidence |
| OWASP ASVS 5.0 2.2.1 | Wire input validated against an expected structure (token shape) | UT-AF-2760-010, 011 |
| OWASP ASVS 5.0 2.2.2 | Validation enforced at the trusted service layer, not the client | IT-AF-2760-001, 002 |
| OWASP ASVS 5.0 2.3.1 | Review-then-decide is processed in order and cannot skip the read | UT-AF-2760-012, IT-AF-2760-002 |
| OWASP ASVS 5.0 2.2.3 | The combined decision inputs (request name + reviewed token) are consistent with the request they name | UT-AF-2760-012, 013, IT-AF-2760-002 |

---

## 5. Wiring manifest

| ID | Component | Production entry point | Wiring location | IT scenario |
|---|---|---|---|---|
| W-01 | `ReviewToken` / `VerifyReviewToken` derivation | `kubernaut_get_approval_request` and `kubernaut_approve` | `pkg/apifrontend/tools/crd_tools.go` (`HandleGetApprovalRequest`, `HandleApprove`) | IT-AF-2760-001, IT-AF-2760-002, IT-AF-2760-003 |
| W-02 | `review_token` wire field (read result) | MCP `kubernaut_get_approval_request` output schema | `pkg/apifrontend/tools/crd_tools.go` `GetApprovalRequestResult`, `mcp_bridge.go` registration | IT-AF-2760-003 |
| W-03 | `review_token` required input | MCP `kubernaut_approve` handler (schema declares the field; the trusted handler enforces it so the denial is auditable) | `ApproveInputSchema`, `ApproveArgs.UnmarshalJSON`, `verifyReviewedBinding` in `crd_tools.go`, `registerApprovalTool` | IT-AF-2760-003 |
| W-04 | Stale-review denial audit code | `wrapTool` → `handleApprovalDecisionDenied` | `pkg/apifrontend/handler/mcp_bridge.go`, `pkg/apifrontend/audit/store_adapter.go` | IT-AF-2760-004 |

---

## 6. Requirements-based scenario matrix

Status records this branch's execution evidence; see §7 for commands.

| ID | Tier | Wiring | Critical | Outcome to prove | Status |
|---|---|---|---:|---|---|
| UT-RAR-2760-001 | UT | W-01 | Yes | Token is a deterministic pure function of UID+spec: equal inputs give equal tokens, and spec map insertion order does not matter | Pass — `go test ./pkg/remediationapprovalrequest/` |
| UT-RAR-2760-002 | UT | W-01 | Yes | Token differs for a different `metadata.uid` with identical spec (delete/recreate), and verification rejects the old token | Pass — `go test ./pkg/remediationapprovalrequest/` |
| UT-RAR-2760-003 | UT | W-01 | Yes | Token differs for different spec content with the same UID, and verification rejects the old token | Pass — `go test ./pkg/remediationapprovalrequest/` |
| UT-RAR-2760-004 | UT | W-01 | No | Status-only changes (decision, conditions, time remaining) do not change the token | Pass — `go test ./pkg/remediationapprovalrequest/` |
| UT-RAR-2760-005 | UT | W-01 | Yes | Malformed token shapes and a nil request are rejected without panicking (SI-10) | Pass — `go test ./pkg/remediationapprovalrequest/` |
| UT-AF-2760-010 | UT | W-03 | Yes | Missing `review_token` is an invalid-input denial and writes no status | Pass — `go test ./pkg/apifrontend/tools/` |
| UT-AF-2760-011 | UT | W-03 | Yes | Malformed `review_token` is an invalid-input denial and writes no status | Pass — `go test ./pkg/apifrontend/tools/` |
| UT-AF-2760-012 | UT | W-01 | Yes | Token from a replaced instance (same name, different UID) is a stale-review denial with correlation context and no write | Pass — `go test ./pkg/apifrontend/tools/` |
| UT-AF-2760-013 | UT | W-01 | Yes | Token from different reviewed content (same UID) is a stale-review denial and no write | Pass — `go test ./pkg/apifrontend/tools/` |
| UT-AF-2760-014 | UT | W-01 | Yes | A valid token permits exactly the reviewed decision and persists actor/reason | Pass — `go test ./pkg/apifrontend/tools/` |
| UT-AF-2760-015 | UT | W-01 | Yes | Replaying the same tuple on the same instance remains a no-op success (idempotency preserved) | Pass — `go test ./pkg/apifrontend/tools/` |
| UT-AF-2760-016 | UT | W-01 | Yes | A replacement instance cannot fake a replay success (verification precedes the idempotent-replay branch) | Pass — `go test ./pkg/apifrontend/tools/` |
| UT-AF-2760-017 | UT | W-01 | No | A status update between review and decision does not invalidate the token | Pass — `go test ./pkg/apifrontend/tools/` |
| UT-AF-2760-020 | UT | W-02 | Yes | The review read returns a token that verifies against the same instance and content, and a changed read returns a different token | Pass — `go test ./pkg/apifrontend/tools/` |
| IT-AF-2760-001 | IT | W-01 | Yes | Through the production handler against a real API server: valid read token commits the decision with server attribution | Pass — `go test ./test/integration/apifrontend/reviewbinding/` (envtest) |
| IT-AF-2760-002 | IT | W-01 | Yes | Through the production handler against a real API server: review instance A, delete and recreate the same name with a byte-identical spec and a new UID, submit A's token — denied stale, replacement stays pending, new token still decides | Pass — `go test ./test/integration/apifrontend/reviewbinding/` (envtest) |
| IT-AF-2760-003 | IT | W-01..03 | Yes | Through the MCP `tools/call` wire: a missing `review_token` is denied by the trusted handler with a correlated `invalid_input` audit event (not a silent schema rejection), a read returns a token, and forwarding that exact token decides end-to-end | Pass — `go test ./pkg/apifrontend/handler/` (MCP wire) |
| IT-AF-2760-004 | IT | W-04 | Yes | Stale-review denial enqueues one denial audit event with the approval correlation id and `error_code: stale_review`, and no status write | Pass — `go test ./pkg/apifrontend/handler/` (MCP wire, denial audit) |
| E2E-AF-2760-001 | E2E | W-01..03 | Yes | A reviewer reads, an attacker replaces the RAR, the old token is refused, and a re-read + new token approves the reviewed proposal | Implemented — run by the apifrontend E2E lane in CI |

---

## 7. Execution evidence

Commands run on `fix/2760-rar-reviewed-content-binding`:

| Command | Result |
|---|---|
| `go build ./...` | Pass |
| `go test ./pkg/remediationapprovalrequest/ ./pkg/apifrontend/tools/ ./pkg/apifrontend/handler/ -count=1` | Pass |
| `KUBEBUILDER_ASSETS=... go test ./test/integration/apifrontend/reviewbinding/ -count=1` | Pass (2/2 envtest specs against a real API server) |
| `golangci-lint run` on the touched packages | 0 issues |
| `scripts/validation/check-test-anti-patterns.sh --verbose` / `check-tdd-compliance.sh --verbose` | No finding on this change's files |

Coverage note: unit coverage is scenario-based. 18 of the 19 rows in §6 have a
passing proving UT/IT assertion; the remaining row is E2E-AF-2760-001, which is
implemented and runs in the CI E2E lane. No test exists solely to raise a line
percentage. The
full `test/integration/apifrontend` and E2E lanes need Podman/Kind images and
are exercised by CI; the podman-free envtest suite is the local integration
proof for the binding itself.

---

## 8. References

- Issue #2760
- Issue #2564, PR #2589 (deferral that this plan closes)
- Issue #2582 / PR #2583 (fail-closed collision/lifecycle contract)
- ADR-040, ADR-076, DD-AF-017, DD-AF-018, DD-WORKFLOW-018
- OWASP ASVS 5.0.0, V2 Validation and Business Logic
  (`https://github.com/OWASP/ASVS/blob/180622b1329ee7ed349c9f5ce5e14fa91f42c359/5.0/en/0x11-V2-Validation-and-Business-Logic.md`)
