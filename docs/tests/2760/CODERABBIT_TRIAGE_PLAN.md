# CodeRabbit triage + plan: PR #2777 / #2760

**Status**: Implemented; validated (plan reviewed and approved)
**PR**: https://github.com/jordigilh/kubernaut/pull/2777
**Branch**: `fix/2760-rar-reviewed-content-binding`
**Unresolved threads at triage**: 1 (CodeRabbit, `test/e2e/apifrontend/rr_lifecycle_test.go:329`)

---

## 1. Thread triage

### CR-1 — minor, functional correctness: ignored cleanup delete error

> "If deletion fails, this line discards the error and can leave the
> constant-name RAR behind. A later run can then fail during fixture creation.
> Assert that `client.IgnoreNotFound(k8sClient.Delete(...))` succeeds."

**Verdict: VALID — fix.** Evidence:

- The new `E2E-AF-2760-001` cleanup uses
  `_ = client.IgnoreNotFound(k8sClient.Delete(...))` at
  `test/e2e/apifrontend/rr_lifecycle_test.go:329`. The RAR name is a constant
  (`e2e-rar-2760-binding`), so a leftover object fails the next run at
  `Create`, not at cleanup.
- AGENTS.md Code Quality Standards: "ALWAYS handle errors -- never ignore them."
- The same pattern already exists three times earlier in the same file
  (lines 157, 232, 276). Those are pre-existing, but leaving one asserted and
  three ignored in the same spec file is an inconsistency a reviewer will
  re-raise.
- The new Podman-free envtest suite has the same pattern twice
  (`test/integration/apifrontend/reviewbinding/review_binding_test.go:80,123`)
  and was introduced by this PR, so it is in scope.
- These are the only **newly introduced** ignored deletes: three sites
  (rr_lifecycle:329, reviewbinding:80 and :123). The PR's other touched test
  files contain the same pre-existing context pattern
  (`test/e2e/apifrontend/mcp_fullpath_test.go:101`,
  `test/integration/apifrontend/tools_crd_test.go:72,114,165`,
  `test/integration/authwebhook/rar_override_validation_test.go:458`,
  `test/e2e/fullpipeline/af_helpers_test.go:102`); they are not added by this
  change and stay untouched. A reviewer may re-raise `mcp_fullpath_test.go`
  because it is in the same package; that is an explicit deferral, not an
  oversight. A repo-wide sweep is a separate cleanup.

**No production defect.** This is test-hygiene and rerun-stability only; the
binding, audit path and contract are unchanged.

### Findings considered and rejected

| Potential finding | Verdict | Reason |
|---|---|---|
| Replace `IgnoreNotFound` with a checked `Get`+`Delete` | Reject | `IgnoreNotFound` already idempotently treats NotFound as success; adding a read-then-delete introduces a TOCTOU and more code for the same guarantee |
| Sweep every `_ = ...Delete` in the repo | Reject | Out of scope; the three *newly introduced* sites are the ones this PR owns, and other occurrences are pre-existing context. Recorded as a possible repo-wide cleanup follow-up |
| Change production cleanup paths | Reject | No production cleanup discards an error in this change; the token is derived and stateless |

## 2. Plan

1. `test/e2e/apifrontend/rr_lifecycle_test.go` (imports controller-runtime as
   `client`): change the four RAR cleanups to
   `Expect(client.IgnoreNotFound(k8sClient.Delete(context.Background(), obj))).To(Succeed())`.
   That asserts the deletion and keeps NotFound idempotent. Applies to the new
   `E2E-AF-2760-001` block (line 329) plus the three identical pre-existing
   blocks in the same file (lines 157, 232, 276), so the file is internally
   consistent.
2. `test/integration/apifrontend/reviewbinding/review_binding_test.go` (imports
   controller-runtime as `crclient`): `Expect(crclient.IgnoreNotFound(c.Delete(...))).To(Succeed())`
   for the two `DeferCleanup` blocks at lines 80 and 123. The qualifier differs
   from step 1; using `client` there would not compile.
3. Why `DeferCleanup` and not the spec body: the spec body deletes and
   recreates the RAR on its success path, so a body-level assertion would not
   run on an early-return/failure path. Cleanup runs on every path, which is
   where a leaked constant-name RAR matters. The existing `defer cancel()`
   runs first, so the cleanup must keep `context.Background()` rather than the
   cancelled spec context.
4. Finalizer caveat: `buildRAR` sets no finalizer and no ownerReference, so
   this delete is immediate and the assertion proves removal. Production
   RO-created RARs carry the
   `remediationapprovalrequest.kubernaut.ai/cleanup` finalizer; do not copy this
   assertion to a finalizer-bearing fixture expecting it to prove garbage
   collection.
5. `test/integration/apifrontend/reviewbinding/suite_test.go`: register the
   envtest stop as a `DeferCleanup` inside the helper, immediately after the
   `Environment` is constructed and before `Start`, instead of returning a
   `stop func()` that specs call with `defer`. Registering before `Start` also
   tears down a partially started control plane when startup fails. This was found while
   implementing step 2: a Go `defer` runs before every Ginkgo `DeferCleanup`
   node, so the resource deletes were running against an already-stopped API
   server and failing silently — the exact defect class the thread reports.
   Registering the stop first makes Ginkgo's LIFO order delete fixtures before
   stopping the server. The helper now returns only the client.
6. No production code change, no new test scenario (the cleanup assertion is
   not a business scenario and must not be counted as coverage; TP-2760 has no
   cleanup row, so no count changes).

### Validation

| Check | Command | What it proves |
|---|---|---|
| Compile E2E + envtest packages | `go vet ./test/e2e/apifrontend/ ./test/integration/apifrontend/reviewbinding/` | Builds. `go vet` does **not** detect ignored errors (`unusedresult` covers a fixed allowlist), so this is compile-only. |
| Envtest green with asserted cleanup | `make test-integration-apifrontend-reviewbinding` (resolves `KUBEBUILDER_ASSETS` via `setup-envtest`) | The asserted cleanup runs and passes against a real API server (verified: pass, 11.2s, k8s 1.37.0). |
| Lint | `golangci-lint run ./test/e2e/apifrontend/... ./test/integration/apifrontend/reviewbinding/...` | No new lint findings. `errcheck` has `check-blank` unset, so it neither detects the old defect nor proves the fix; the assertion is what proves it. |
| Diff scope | `git diff --stat` | 3 test files, +20/−14; plus this new plan doc |

The `test/e2e/apifrontend` lane needs a Kind cluster; that file is validated by
compile only in this change. `E2E (apifrontend)` already ran green in CI on the
pre-fix commit, and that lane deletes/recreates the RAR mid-test, which shows
the delete itself is not blocked by a finalizer in this fixture.

### Risk / rollback

- `Expect` inside `DeferCleanup` runs after the spec body; a genuine cleanup
  failure marks the spec failed, which is the intent. A re-run is safe because
  NotFound stays success.
- Revert is the six-line diff; no state or contract impact.

## 3. PR reply plan

Reply inline on the CodeRabbit thread with the applied fix, the file/line, the
validation run, and the note that the three pre-existing identical sites in the
same file were fixed for consistency while no wider sweep was performed.
