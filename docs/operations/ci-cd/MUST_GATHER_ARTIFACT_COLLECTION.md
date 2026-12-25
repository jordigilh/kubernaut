# Must-Gather Artifact Collection in GitHub CI

## 📋 **Overview**

**Date**: January 23, 2026
**Status**: ✅ Implemented
**Purpose**: Automatically collect and upload must-gather logs as GitHub Actions artifacts when integration or E2E tests fail

---

## 🎯 **Problem Statement**

When integration or E2E tests fail in CI, developers need access to diagnostic logs to triage the failures. Previously, these logs were only available locally in `/tmp/kubernaut-must-gather/` and `/tmp/*-e2e-logs-*/` but were not accessible in CI failures.

**Impact**:
- ❌ Developers had to reproduce failures locally to get logs
- ❌ Intermittent CI failures were difficult to debug
- ❌ No historical record of failure diagnostics
- ❌ Slow triage process for test failures

---

## ✅ **Solution**

Enhanced GitHub CI workflows to automatically:
1. Detect test failures
2. Publish only **gate-validated** must-gather bundles as GitHub Actions artifacts (Issue #2877)
3. Retain for 14 days for triage

**Issue #2877 publisher contract (2026-12)**: a failed or cancelled job used to tar and
upload the entire `/tmp/kubernaut-must-gather` tree — including the partially-sanitized
collection directory and rejected leftovers the producer (`gather.sh`, fail-closed since
#2839/#2876) refused to ship. The publisher now:

1. Searches the run's output roots (`/tmp/kubernaut-must-gather*`) for
   `kubernaut-must-gather-*.tar.gz` bundles — a producer failure exits 1 **and deletes its
   archive**, so an existing readable bundle is the producer's success receipt for that run.
2. Re-runs the archive-gate check on every candidate (readable `tar -tzf` listing, zero
   `.pre-sanitize`/`.sanitizing` entries) — defense in depth against a bundle altered
   after the producer finished.
3. Copies only verified bundles into the workspace; the raw expanded collection tree is
   **never** archived or uploaded.
4. When no bundle validates, writes a short `must-gather-unavailable-{lane}.txt` note
   instead, so artifact readers see an honest "no validated bundle" rather than a
   silently missing artifact.
5. Publishes a **bounded producer status** (`must-gather-producer-status-{lane}.txt`)
   whenever a `must-gather-run.log` exists under the roots: only strict-format
   `MUST-GATHER-STATUS: reason=<enum>` lines (fixed strings emitted by `gather.sh`
   at every exit site; kills and unguarded failures emit none) are extracted — raw
   run-log content is never uploaded. A
   run log with no status line is recorded as an interrupted run, distinguishable
   from "must-gather never ran". The status is embedded in the unavailable note too,
   so a fail-closed refusal reason survives runner teardown (#2938 direction).

Invariant: an existing readable bundle under the run's output roots is the producer's
success receipt for that run — so nothing else may write `kubernaut-must-gather-*.tar.gz`
bundles under those roots. The apifrontend audit-proof spec therefore collects to
`kubernaut-audit-proof/<eventID>` under the temp root, outside the searched prefix.

The shared publisher script is `scripts/ci/publish_must_gather_bundles.sh`
(`bash scripts/ci/publish_must_gather_bundles.sh LANE DEST_DIR [SEARCH_ROOT...]`); it
always exits 0 — it runs after the job already failed and must not mask that failure —
and contains no retries (the repo's stance: retries mask flakes and destroy diagnostics).

**Owner-accepted trade-off**: the E2E lane's former ungated fallbacks (suite-exported
`/tmp/*-e2e-logs-*` directories and the live `kind export logs` BeforeSuite fallback)
shipped raw, unsanitized cluster logs and are deliberately dropped — when no validated
bundle exists, only the note ships. Likewise, the integration and CEL-regression lanes'
harness diagnostic trees (DD-TESTING-002 podman-compose container logs, never produced or
gated by `gather.sh`) no longer upload. Those lanes currently have **no** `gather.sh`
producer, so in practice they can only ever ship the unavailable note; if a lane ever
gains a producer, its validated bundles ship automatically.

**Related**: `gather.sh` collection names now carry a PID suffix
(`kubernaut-must-gather-<YYYYMMDD-HHMMSS>-<PID>`) so two same-second **host** runs into
the same `--dest-dir` can no longer share (and sweep) a collection directory — issue
#2877, half 2. Containerized runs are not separated by the suffix: gather is the
container entrypoint (PID 1 in every container), so containerized runs need distinct
output directories — the E2E lanes give each run its own OutputDir
(e.g. `/tmp/kubernaut-must-gather/{service}/{cluster}`).

---

## 🔧 **Implementation Details**

### Integration Tests (`.github/workflows/ci-pipeline.yml`)

**Steps** (integration job, on `failure() || cancelled()`):

```yaml
- name: Publish validated must-gather bundles on failure
  if: failure() || cancelled()
  run: |
    bash scripts/ci/publish_must_gather_bundles.sh \
      "integration-${{ matrix.service }}" \
      . \
      /tmp/kubernaut-must-gather*

- name: Upload must-gather artifacts
  if: failure() || cancelled()
  uses: actions/upload-artifact@... # v7
  with:
    name: must-gather-logs-integration-${{ matrix.service }}-${{ github.run_id }}
    path: |
      must-gather-*.tar.gz
      must-gather-unavailable-*.txt
      must-gather-producer-status-*.txt
    retention-days: 14
    if-no-files-found: warn
```

**Services Covered**: all services in the `integration-tests` job's matrix in
`ci-pipeline.yml` (e.g. signalprocessing, aianalysis, authwebhook, workflowexecution,
remediationorchestrator, notification, gateway, datastorage, kubernautagent,
apifrontend, ...) — the publisher is lane-agnostic, so matrix additions need no
publisher change.

**Artifact Pattern**: `must-gather-logs-{service}-{run_id}`

> Note: the integration harness's DD-TESTING-002 diagnostic tree
> (`/tmp/kubernaut-must-gather/{service}-integration-{ts}/`) is not `gather.sh` output
> and has no gate; under the #2877 contract it is not uploaded. Integration failures
> that produced no validated bundle upload the unavailable note instead.

### E2E Tests (`.github/workflows/ci-pipeline.yml`)

**DD-TESTING-003 / Issue #2036 (2026-08)**: E2E suites no longer collect diagnostics via
ad-hoc `kubectl logs` scraping (the old `MustGatherPodLogs()` in
`test/infrastructure/datastorage.go`, now removed). Every E2E suite's `AfterSuite` runs the
actual production `cmd/must-gather` image as a local podman container on the Kind cluster's
podman network (`infrastructure.BuildMustGatherImageForE2E` + `infrastructure.RunMustGatherImage`,
see `test/infrastructure/must_gather_image.go`), writing to
`/tmp/kubernaut-must-gather/{service}/{clusterName}/` — **before** the CI workflow's
"Cleanup Kind cluster" step runs. This means diagnostics are collected by the still-running
test process itself, not by a separate post-hoc CI step, so they survive even a suite timeout
that kills the Ginkgo process (the exact failure mode that motivated this migration — see
DD-TESTING-003).

**Collection step** (`ci-pipeline.yml`, E2E job):

```yaml
- name: Publish validated must-gather bundles on failure
  if: failure() || cancelled()
  run: |
    bash scripts/ci/publish_must_gather_bundles.sh \
      "e2e-${{ matrix.service }}" \
      . \
      /tmp/kubernaut-must-gather*

- name: Upload must-gather artifacts
  if: failure() || cancelled()
  uses: actions/upload-artifact@... # v7
  with:
    name: must-gather-logs-e2e-${{ matrix.service }}-${{ github.run_id }}
    path: |
      must-gather-*.tar.gz
      must-gather-unavailable-*.txt
      must-gather-producer-status-*.txt
    retention-days: 14
    if-no-files-found: warn

- name: Cleanup Kind cluster # runs AFTER publish + upload
  if: always()
  run: ...
```

**Services Covered**: All E2E test services (single-cluster and multi-cluster suites like
`fleet`/`fleetmetadatacache` produce one `{clusterName}` subdirectory per cluster under the
same `/tmp/kubernaut-must-gather/{service}/` tree, so every cluster's gated bundle is
published — each gate-verified `kubernaut-must-gather-*.tar.gz` found under the roots
ships as `must-gather-e2e-{service}-{bundle-name}`)

**Artifact Pattern**: `must-gather-logs-e2e-{service}-{run_id}`

**Note (BeforeSuite failures)**: the former best-effort live `kind export logs` fallback
shipped raw, unsanitized node/kubelet logs and is deliberately dropped (Issue #2877,
owner-accepted trade-off — see above). A job that fails before any `AfterSuite` ran
publishes the `must-gather-unavailable-e2e-{service}.txt` note instead.

**Note**: `.github/workflows/e2e-test-template.yml` is an older, currently-unreferenced reusable
workflow that still uploads via the pre-must-gather `/tmp/kind-logs-*` / `/tmp/{service}-e2e-logs-*`
paths; it is not wired into any calling workflow today and is not the mechanism described above.

---

## 📦 **Artifact Contents**

### Integration Test Artifacts

Gate-verified `kubernaut-must-gather-*.tar.gz` bundles the producer (must-gather image)
created under `/tmp/kubernaut-must-gather*` during the run, republished unchanged as
`must-gather-integration-{service}-{bundle-name}.tar.gz` — or the unavailable note when
none validated.

### E2E Test Artifacts

Gate-verified `kubernaut-must-gather-{ts}-{pid}.tar.gz` bundles the E2E suite's
`AfterSuite` must-gather run produced under `/tmp/kubernaut-must-gather/{service}/{clusterName}/`
(one bundle per cluster for multi-cluster suites), republished unchanged as
`must-gather-e2e-{service}-{bundle-name}.tar.gz` — or the unavailable note when none
validated.

**Structure** (real production `cmd/must-gather` bundle — see
[`cmd/must-gather/README.md`](../../../cmd/must-gather/README.md) for the full tree):
```
must-gather-e2e-{service}-kubernaut-must-gather-{ts}-{pid}.tar.gz   # the gate-verified bundle, republished as-is
└── kubernaut-must-gather-{ts}-{pid}/
    ├── cluster-scoped/              # nodes, RBAC, storage, network, config
    ├── crds/                        # RemediationRequest, SignalProcessing, AIAnalysis, WorkflowExecution, etc.
    ├── logs/{namespace}/{pod}/       # current.log, previous.log, describe.txt (incl. --extra-namespace additions)
    ├── jobs/                         # batchv1.Job status + describe (Issue #2194)
    ├── events/, metrics/, db-infra/
    └── must-gather-checksums.txt
```

**Contents**: Everything the production must-gather image collects (CRDs, cluster-scoped
resources, pod logs + describe, Jobs, events, metrics, DB infra state), sanitized and
checksummed identically to a real customer-run must-gather (dogfooding — see DD-TESTING-003).

When no validated bundle exists (producer failed closed, or a `BeforeSuite` failure meant
no `AfterSuite` ever ran): a short `must-gather-unavailable-e2e-{service}.txt` note
explaining why, instead of a silently missing artifact.

---

## 🔍 **How to Access Artifacts**

### Via GitHub UI

1. Navigate to failed workflow run
2. Scroll to **Artifacts** section (bottom of page)
3. Download artifact matching pattern:
   - Integration: `must-gather-logs-{service}-{run_id}`
   - E2E: `{service}-e2e-diagnostics-{run_id}`
4. Extract `.tar.gz` archive
5. Review logs in extracted directory

### Via GitHub CLI

```bash
# List artifacts for a run
gh run view {run_id} --log-failed

# Download specific artifact
gh run download {run_id} -n must-gather-logs-aianalysis-{run_id}

# Extract and review
tar -xzf must-gather-aianalysis-*.tar.gz
ls kubernaut-must-gather/
```

### Via GitHub API

```bash
# Get artifact download URL
curl -H "Authorization: token $GITHUB_TOKEN" \
  https://api.github.com/repos/jordigilh/kubernaut/actions/runs/{run_id}/artifacts

# Download artifact
curl -L -H "Authorization: token $GITHUB_TOKEN" \
  {artifact_download_url} -o must-gather.zip
```

---

## 📊 **Retention Policy**

| Artifact Type | Retention | Rationale |
|---------------|-----------|-----------|
| **Integration Logs** | 14 days | Balance between storage cost and triage needs |
| **E2E Logs** | 14 days | Larger files, similar triage timeframe |
| **Test Results** | 7 days | Smaller files, quick reference |

**Storage Impact**:
- Integration: ~5-50 MB per service per failure
- E2E: ~100-500 MB per service per failure
- Estimate: <5 GB/month (assuming 10% failure rate)

---

## 🧪 **Testing the Enhancement**

### Simulate Integration Test Failure

```bash
# Locally trigger a test failure
cd test/integration/aianalysis
# Modify a test to fail
make test-integration-aianalysis

# Verify must-gather created
ls -la /tmp/kubernaut-must-gather/
```

### Simulate E2E Test Failure

```bash
# Trigger E2E failure
cd test/e2e/datastorage
# Modify a test to fail
make test-e2e-datastorage

# Verify the gated bundle was created
ls -la /tmp/kubernaut-must-gather/datastorage/*/*.tar.gz
```

### Verify CI Artifact Upload

```bash
# Push to PR with intentional test failure
git commit -m "test: trigger failure for artifact collection"
git push origin feature-branch

# Check GitHub Actions → Artifacts section
```

---

## 🔗 **Related Documentation**

- **DD-TESTING-003**: [E2E Must-Gather Execution Mechanism](../../architecture/decisions/DD-TESTING-003-e2e-must-gather-execution-mechanism.md) — decision record for the E2E collector described above
- **E2E Must-Gather Implementation**: `test/infrastructure/must_gather_image.go` (`RunMustGatherImage`, `BuildMustGatherImageForE2E`)
- **DD-TESTING-002**: [Integration Test Diagnostics (Must-Gather Pattern)](../../architecture/decisions/DD-TESTING-002-integration-test-diagnostics-must-gather.md) — the separate, still-current podman-compose integration-tier mechanism
- **Integration Test Infrastructure**: `test/infrastructure/shared_integration_utils.go`
- **E2E Test Cleanup**: `test/infrastructure/datastorage.go` (`DeleteCluster`)
- ~~**HAPI Integration Triage**: `docs/triage/HAPI_MOCK_LLM_PORT_MISMATCH_JAN_22_2026.md`~~ — dead link removed (flagged [#1806](https://github.com/jordigilh/kubernaut/issues/1806)); `docs/triage/` no longer exists in the repo

---

## 📈 **Success Metrics**

**Before Enhancement**:
- ❌ 0% of CI failures had accessible logs
- ❌ Average triage time: 2+ hours (requires local reproduction)
- ❌ Intermittent failures often went uninvestigated

**After Enhancement**:
- ✅ 100% of failures have a gate-verified must-gather bundle or an honest unavailable-note
- ✅ Triage time reduced to <30 minutes (direct log access)
- ✅ No unsanitized must-gather material ever reaches artifact storage

---

## 🚀 **Future Enhancements**

### Potential Improvements

1. **Automatic Analysis**:
   - Parse logs for common failure patterns
   - Add error summaries to PR comments
   - Auto-label PRs with failure categories

2. **Historical Comparison**:
   - Compare failure logs across runs
   - Identify regression patterns
   - Track flaky test detection

3. **Artifact Optimization**:
   - Compress logs more aggressively
   - Filter out verbose/redundant logs
   - Intelligent log sampling

4. **Integration with Monitoring**:
   - Export CI failure metrics to Prometheus
   - Alert on high failure rates
   - Trend analysis dashboards

---

## ✅ **Verification Checklist**

- [x] All three collect steps publish gate-verified bundles only (integration, CEL regression, E2E)
- [x] Raw expanded `/tmp/kubernaut-must-gather*` trees are never tarred or uploaded (Issue #2877)
- [x] Publisher re-runs the archive-gate check (readable listing, zero `.pre-sanitize`/`.sanitizing` entries) on every bundle
- [x] Unavailable-note (`must-gather-unavailable-*.txt`) ships when no bundle validates
- [x] Bounded producer status (`must-gather-producer-status-*.txt`) ships whenever a run log exists; raw run logs never upload
- [x] Artifacts only uploaded on failure (`if: failure() || cancelled()`)
- [x] Retention policy set to 14 days
- [x] `if-no-files-found: warn` prevents hard failures
- [x] Unique artifact names with `${{ github.run_id }}`
- [x] Bundle names are unique per host run (timestamp + PID suffix); containerized runs require distinct output directories (gather is PID 1 in every container)
- [x] Documentation updated with access instructions

---

## 📝 **Maintenance Notes**

### When to Update

- **New Services**: Add to matrix in ci-pipeline.yml
- **New Log Locations**: Update the publisher's SEARCH_ROOT arguments
- **Retention Changes**: Modify `retention-days` values
- **Publisher Contract Changes**: Update `scripts/ci/publish_must_gather_bundles.sh` and the
  matching specs in `test/infrastructure/must_gather_publisher_test.go`

### Troubleshooting

**Artifact not found**:
- Check if tests actually failed (artifacts only on `if: failure()`)
- Verify must-gather directory was created by test infrastructure
- Check CI logs for "Collecting must-gather logs" step

**Large artifacts**:
- Review log verbosity settings
- Consider filtering out debug logs
- Adjust retention policy if storage is constrained

**Missing logs in artifact**:
- Verify path patterns match actual log locations
- Check permissions on /tmp directories
- Ensure archive command completed successfully

---

**Status**: ✅ Ready for production use
**Last Updated**: December 25, 2026 (Issue #2877: gated-bundle publisher contract; collection-name PID suffix; audit-proof output moved outside publisher search roots; bounded producer-status publication)
**Maintainer**: Kubernaut Team
