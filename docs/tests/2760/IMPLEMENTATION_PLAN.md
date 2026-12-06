# Implementation Plan: #2760 RAR reviewed-content binding

**Status**: Executing
**Branch**: `fix/2760-rar-reviewed-content-binding` (from `origin/main` @ `1bcb89c74`)
**Test plan**: `docs/tests/2760/TEST_PLAN.md`
**Design decision**: `docs/architecture/decisions/DD-AF-018-rar-reviewed-content-binding.md`
**Confidence**: 94%

## Preflight findings (evidence)

| Question | Evidence |
|---|---|
| Where is the decision read/write? | `pkg/apifrontend/tools/crd_tools.go`: `HandleGetApprovalRequest`, `HandleApprove` (+ `persistApprovalDecision`, `proveConditionalDecision`) |
| Where is the wire schema? | `ApproveInputSchema` + `ApproveArgs.UnmarshalJSON` (`approval_args_json.go`) + `registerApprovalTool` in `pkg/apifrontend/handler/mcp_bridge.go` |
| Is there a second approve entry? | `NewApproveTool` (ADK) is test-only; no A2A exposure (#1415). The MCP bridge is the only production caller. |
| Concurrency today | `Get` → `Status().Update` with `resourceVersion`; conflict retry refuses a changed UID; `proveConditionalDecision` re-reads and compares tuple |
| Why the window exists | The `Get` resolves name→object at decision time. Nothing carries the reviewed instance/content from the read. |
| RAR spec immutability | `+kubebuilder:validation:XValidation:rule="self == oldSelf"` on `RemediationApprovalRequestSpec` (ADR-040) |
| Canonical hash precedent | `pkg/shared/contenthash`: `sha256` over canonical JSON, map keys sorted by `encoding/json` |
| Spike: map determinism | Two specs with opposite parameter-map insertion order hash identically (verified locally) |
| Spike: fake client UID | `WithObjects` preserves a preset UID; `Create` assigns no UID. Unit fixtures must preset UIDs for instance-binding tests. |
| Workflow substitution | Workflow IDs are content-derived (`DD-WORKFLOW-018`), so a reviewed workflow ID cannot resolve to different catalog content |
| Console today | `kubernaut-console` `approval-live.ts` computes a browser-only fingerprint and sends only `rar_name/decision/reason`; it must forward `review_token` in a follow-up |

## TDD phases

1. **RED (~45 min)**: `pkg/remediationapprovalrequest/reviewtoken_test.go`
   (UT-RAR-2760-001..005); `pkg/apifrontend/tools/kubernaut_approve_review_binding_test.go`
   (UT-AF-2760-010..016, 020); envtest `IT-AF-2760-001..004`; update
   `test/e2e/apifrontend` with `E2E-AF-2760-001`.
2. **GREEN (~60 min)**: implement `ReviewToken`/`VerifyReviewToken`, add
   `review_token` to the read result and the required approve input, wire
   verification ahead of the replay branch, map the denial audit code, update
   the tool description and schema.
3. **REFACTOR (~30 min)**: remove duplicated token plumbing between read and
   approve, align error text, keep `HandleApprove` branch depth ≤ 3.
4. **Regression updates (~45 min)**: existing approve/get/bridge/integration/E2E
   fixtures must send a token from the fixture instance.
5. **Verification**: `go build ./...`, scoped `go test` (UT), scoped envtest IT,
   `golangci-lint` on touched packages, `make manifests`/`gen-diff` not needed
   (no API type change).

## Wiring manifest

| Component | Production entry point | Wiring code location | IT test |
|---|---|---|---|
| `ReviewToken`/`VerifyReviewToken` | `kubernaut_get_approval_request`, `kubernaut_approve` | `HandleGetApprovalRequest`, `HandleApprove` | IT-AF-2760-001/002/003 |
| `review_token` read output | MCP tool result | `GetApprovalRequestResult` | IT-AF-2760-003 |
| `review_token` required input | MCP tool schema | `ApproveInputSchema`, `ApproveArgs.UnmarshalJSON`, `registerApprovalTool` | IT-AF-2760-003 |
| stale-review denial audit | `wrapTool` → `handleApprovalDecisionDenied` | `mcp_bridge.go` | IT-AF-2760-004 |

## Risk mitigation / rollback

- Single commit revert restores the previous wire contract; no persisted state.
- Console breakage is documented as fail-closed, not silent.
- If a legitimate flow depends on approving without a prior read, it will fail
  observably with a distinct error code, not silently decide.
