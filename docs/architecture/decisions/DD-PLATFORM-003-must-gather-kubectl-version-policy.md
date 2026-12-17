# DD-PLATFORM-003: Must-Gather kubectl Version Bump Policy (CVE Remediation)

**Date**: July 13, 2026
**Status**: ✅ **APPROVED**
**Confidence**: 90%
**Last Reviewed**: December 16, 2026 (kubectl v1.38.0 remediation bump below)
**Related**: Issue #1663 (Trivy security scan blocking `v1.6.0-rc1` release), Issue #1662 (follow-up to re-triage residual CVEs before exception expiration), Issue #1315 (Trivy/SBOM release gate), `cmd/must-gather/Dockerfile`

---

## 🎯 **DECISION**

**Bump the `kubectl` binary bundled in the `must-gather` image from `v1.31.0`
to the latest published release (`v1.36.2`) to resolve the majority of the
23 CVEs (1 CRITICAL, 22 HIGH) flagged by the release pipeline's Trivy scan
(GitHub Actions run 29058480982, job 86711219020), even though this exceeds
kubectl's officially documented +/-1 minor version-skew support window for
the image's stated target server versions (1.30-1.32). Compatibility was
validated empirically via a kind-cluster spike (see below) before approval.
The small number of CVEs with no available fix in any current kubectl
release (because upstream Kubernetes has not yet adopted the necessary
`golang.org/x/net`/Go-toolchain patch versions) are suppressed via a
time-bound `.trivyignore` exception that expires and resurfaces the finding
for re-triage.**

---

## 📊 **Context & Problem**

The `v1.6.0-rc1` release pipeline's Trivy scan of the `must-gather` image
failed with `exit-code: 1` because `/usr/local/bin/kubectl` (a prebuilt
binary downloaded from `dl.k8s.io` in `cmd/must-gather/Dockerfile`) reported
23 fixable CVEs:

- 1 **CRITICAL**: `CVE-2025-68121` (`crypto/tls` certificate validation, Go stdlib)
- 22 **HIGH**: `golang.org/x/net` (4), `golang.org/x/oauth2` (1),
  `github.com/moby/spdystream` (1), Go stdlib (16 more)

### Investigation

Downloaded and inspected (`go version -m`) every currently published kubectl
release from `v1.31.14` (latest 1.31.x patch) through `v1.36.2` (latest
stable overall, and even `kubernetes/kubernetes@master`, unreleased). Finding:
**no published kubectl release fully resolves all 23 CVEs** — upstream
Kubernetes has not yet picked up `golang.org/x/net >= 0.55.0` (needed for
4 CVEs) or a Go toolchain >= 1.25.12/1.26.5 (needed for 1 CVE;
`v1.36.2` ships Go 1.26.4). `v1.36.2` is the best currently achievable target,
resolving 18 of 23 CVEs (including the sole CRITICAL).

## Alternatives Considered

### Alternative A: Build kubectl from source with force-patched transitive deps

**Approach**: Multi-stage Docker build; a small Go module requiring
`k8s.io/kubectl@v0.31.14` (preserving v1.31 client behavior) with
`golang.org/x/net`, `golang.org/x/oauth2`, and `github.com/moby/spdystream`
force-upgraded past their fixed versions via `go get`, compiled with Go
1.26.5. Validated via local spike — builds and runs successfully, resolves
100% of the 23 CVEs while keeping the documented 1.30-1.32 skew window.

**Pros**:
- ✅ Resolves all 23 CVEs immediately, no residual exceptions
- ✅ Preserves official kubectl version-skew compatibility (client stays v1.31.x)

**Cons**:
- ❌ New build pattern (Go builder stage) for an otherwise Bash-only image
- ❌ Ships dependency combinations upstream Kubernetes has never tested/released
- ❌ Ongoing maintenance burden to keep force-pinned versions current

**Confidence**: 85% (rejected — user preferred simpler approach + explicit tracking over a bespoke unreleased dependency combination)

---

### Alternative B: Bump to latest published kubectl release + kind-validate + time-bound exception (CHOSEN)

**Approach**: Change one line in the Dockerfile (`v1.31.0` → `v1.36.2`).
Validate empirically against kind clusters running the documented supported
server versions (1.30, 1.31, 1.32) by diffing every kubectl invocation
pattern used by `cmd/must-gather/collectors/*.sh` between the old and new
client. Suppress the small number of CVEs with no available upstream fix via
a `.trivyignore` file with an explicit expiration date so the exception
resurfaces for re-triage rather than being silently permanent.

**Pros**:
- ✅ Minimal, easily reviewable Dockerfile change
- ✅ Resolves 18/23 CVEs (100% of CRITICAL) using only released, upstream-tested artifacts
- ✅ Empirically validated (not just policy-assumed) against all 3 documented server versions
- ✅ Residual risk is time-boxed and self-resurfacing, not permanently hidden

**Cons**:
- ❌ Exceeds kubectl's official +/-1 minor version-skew policy for servers 1.30-1.32 (mitigated by empirical validation, not just wishful skipping)
- ❌ Leaves 5 CVEs technically "fixed upstream but unavailable in kubectl" until Kubernetes ships a newer patch release

**Confidence**: 90% (approved by user)

---

### Alternative C: Keep `v1.31.0`, blanket-ignore all 23 CVEs pending upstream fix

**Approach**: No Dockerfile change; suppress the whole Trivy finding set for `must-gather`.

**Pros**:
- ✅ Zero engineering effort

**Cons**:
- ❌ Leaves the sole CRITICAL CVE (and 17 other HIGH CVEs that DO have a fix already published upstream) unresolved for no reason — a real regression in security posture with a trivial available fix
- ❌ Sets a bad precedent of reaching for suppression before exhausting available upstream fixes

**Confidence**: 20% (rejected)

---

## Decision

**APPROVED: Alternative B**

**Rationale**:
1. **Best available fix, no invented dependency graph**: Resolves the CRITICAL CVE and 17 of 22 HIGH CVEs using only an artifact Kubernetes itself has built, tested, and released — no bespoke/unreleased dependency combination to maintain.
2. **Empirically validated, not policy-assumed**: A kind-cluster spike executed every kubectl invocation pattern from all 6 must-gather collectors against live 1.30/1.31/1.32 API servers with both the old (v1.31.0) and new (v1.36.2) client and diffed the results. Zero return-code mismatches and zero functional output differences across all 3 versions; only cosmetic differences (client version banner, a `describe pod`/`describe node` label/format tweak) were observed.
3. **Residual risk is bounded and self-resurfacing**: The 5 CVEs with no available kubectl release fix are suppressed via `.trivyignore` entries with an explicit `exp:` expiration date (90 days), so the CI gate re-fails automatically for re-triage instead of the exception being silently permanent.

**Key Insight**: Kubectl's documented n-1/n+1 version-skew policy is a
*support* boundary, not a hard compatibility wall for the specific,
narrow set of read-only `get`/`describe`/`logs`/`top`/`api-resources`
operations must-gather performs. Empirical validation against the exact
command surface in use is a stronger signal than the general policy for
this specific tool.

### Implementation

**Primary Implementation Files**:
- `cmd/must-gather/Dockerfile` — kubectl download version bumped `v1.31.0` → `v1.36.2`
- `cmd/must-gather/.trivyignore` — time-bound exceptions for the 5 CVEs with no available upstream fix
- `.github/workflows/release.yml` — `trivyignores` input wired into both `security-scan-amd64`/`security-scan-arm64` Trivy steps for the `must-gather` matrix entry

**Validation performed** (not shipped as automated CI — see Consequences):
- kind clusters `v1.30.8`, `v1.31.9`, `v1.32.8` (kindest/node images)
- Representative resources per collector: namespaces, a CRD + CR instance, a
  Deployment/pod with logs, RBAC (Role/RoleBinding/ClusterRole/ClusterRoleBinding),
  PVC, Service, NetworkPolicy, Ingress, ConfigMap, webhook configs
- Every `kubectl` invocation pattern from `collectors/*.sh` executed with both
  `kubectl-baseline` (v1.31.0) and `kubectl-candidate` (v1.36.2) clients,
  diffed after normalizing volatile fields (timestamps, UIDs, resourceVersions)

### Consequences

**Positive**:
- ✅ Release pipeline's Trivy gate passes with a real, verified reduction in exposure (23 → 5 CVEs, CRITICAL eliminated)
- ✅ No new build pattern/technology introduced into an otherwise simple Bash image

**Negative**:
- ⚠️ 5 CVEs remain unresolved until Kubernetes ships a release with `golang.org/x/net >= 0.55.0` and Go >= 1.25.12/1.26.5 — **Mitigation**: time-bound `.trivyignore` (90-day expiration) + tracking issue filed to revisit
- ⚠️ kind-cluster compatibility validation was a manual, one-time spike, not an automated regression test — **Mitigation**: documented here for future re-validation; consider promoting to a CI job if kubectl is bumped again before 1.30-1.32 support is dropped

**Neutral**:
- 🔄 Future kubectl bumps for this image should repeat the kind-cluster validation spike documented here, especially if the target server-version range changes

### Validation Results

**Confidence Assessment Progression**:
- Initial assessment (before investigation): 60% — assumed a simple version bump would fully resolve the scan
- After dependency/toolchain investigation: 75% — confirmed no release fully resolves all CVEs, several alternatives viable
- After kind-cluster spike (3 versions, zero functional diffs): 90% — empirical evidence supports the skew-policy exception

**Key Validation Points**:
- ✅ `go version -m` inspection of actual released kubectl binaries (not just `go.mod`, which can diverge from `replace` directives) confirmed exact embedded dependency versions for v1.31.0 through v1.36.2
- ✅ kind-cluster diff spike: 0 RC mismatches, 0 functional output diffs across 1.30/1.31/1.32
- ✅ Local Trivy scan of the rebuilt image (see PR) confirms exactly the expected 5 residual CVEs

### Related Decisions
- **Builds On**: Issue #1315 (Trivy/SBOM release gate introduction)

### Review & Evolution

**When to Revisit**:
- When the `.trivyignore` 90-day exception expires (tracking issue filed)
- If Kubernetes ships a kubectl release with `golang.org/x/net >= 0.55.0` and Go >= 1.25.12/1.26.5 sooner (re-run this spike, drop the exception early)
- If the documented minimum supported server version for must-gather changes (re-run the kind-cluster validation spike against the new range)

**Success Metrics**:
- Trivy scan for `must-gather`: 0 CRITICAL, <=5 time-bound-exception HIGH (target: 0 once upstream catches up)
- No user-reported must-gather functional regressions against clusters in the 1.30-1.32 range post-release

## 2026-10-17 Amendment: CVE-2026-56851 Exception

The release workflow run [39064021455](https://github.com/jordigilh/kubernaut/actions/runs/39064021455)
reported **CVE-2026-56851** in the bundled `kubectl` binary's
`golang.org/x/text v0.33.0` dependency (fixed in `v0.41.0`). Per the user's
direction, retain the existing released `kubectl v1.36.2` and add only this
exact CVE to `cmd/must-gather/.trivyignore` through **2027-04-17** (six calendar
months from the 2026-10-17 approval).

This is a narrowly scoped, time-bound risk acceptance—not vulnerability
remediation. Kubectl is intentionally neither upgraded nor source-built. The
exception remains routed only to must-gather scans; all unlisted findings and
application-image findings remain blocking. Re-triage with Issue #1662 before
expiry and remove the entry when a compatible patched kubectl artifact is
adopted.

## 2026-10-21 Amendment: CVE-2026-111943 Exception

The must-gather image scan reported **CVE-2026-111943** in the retained
`kubectl v1.36.2` binary. The latest stable `kubectl` releases available for
inspection, v1.36.5 and v1.37.1, embed Go 1.26.8; the CVE is fixed in Go
1.26.10 and 1.27.3. No currently available stable kubectl artifact inspected
provides the fixed Go standard library while preserving the selected
must-gather compatibility contract.

**Approved by the user**: add this exact CVE to the must-gather-only Trivy
exception set through **2027-04-21**, six calendar months from the 2026-10-21
approval. This is risk acceptance, not vulnerability remediation. Existing
severity, `ignore-unfixed`, fail-closed exit behavior, and application-image
routing remain unchanged. Issue #1662 remains the re-triage owner; remove the
entry earlier if a compatible fixed kubectl artifact is adopted, and renewal
requires fresh approval.

## 2026-11-08 Amendment: CVE-2026-78661 Exception

CI run [42489136928](https://github.com/jordigilh/kubernaut/actions/runs/42489136928)
reported **CVE-2026-78661** in the retained `kubectl v1.36.2` binary's
`golang.org/x/net v0.49.0` dependency. Trivy v0.72.0 reports the finding as
HIGH and identifies `v0.62.0` as the fixed version. The latest supported stable
kubectl releases inspected, v1.36.6 and v1.37.2, embed x/net v0.56.0 and
v0.57.0 respectively. A v1.38.0-beta.0 artifact embeds v0.62.0, but it is not
a supported stable release and increases the documented server-version skew
risk for this diagnostic image.

**Approved by the user**: add only this exact CVE to the must-gather-only
Trivy exception set through **2027-05-08**, six calendar months from the
2026-11-08 approval. This is risk acceptance, not vulnerability remediation.
The kubectl image is intentionally neither rebuilt nor upgraded. Existing
severity, `ignore-unfixed`, fail-closed exit behavior, application-image
routing, and all other findings remain unchanged. Issue #1662 remains the
re-triage owner; remove the exception earlier if a compatible fixed stable
kubectl artifact is adopted, and renewal requires fresh approval.

## 2026-11-19 Amendment: CVE-2026-97054 Exception

The must-gather image scan reported **CVE-2026-97054** (Go `net/http`
`MaxBytesReader` header race) in the retained `kubectl v1.36.2` binary's Go
stdlib. The CVE is fixed in Go **1.26.11 / 1.27.4**. The latest stable kubectl
releases inspected, **v1.36.6** and **v1.37.2**, embed **go1.26.10** — one patch
below the fix — so no currently available supported stable kubectl artifact
carries the remediated standard library.

**Approved by the user**: add only this exact CVE to the must-gather-only
Trivy exception set through **2027-05-19**, six calendar months from the
2026-11-19 approval. This is risk acceptance, not vulnerability remediation.
The kubectl image is intentionally neither rebuilt nor upgraded. Existing
severity, `ignore-unfixed`, fail-closed exit behavior, application-image
routing, and all other findings remain unchanged. Issue #1662 remains the
re-triage owner; remove the exception earlier if a compatible stable kubectl
built with Go 1.26.11+ is adopted, and renewal requires fresh approval.

## 2026-10-11 Amendment: Explicit Six-Month Risk Acceptance

**Approved by the user**: "let's add kubectl CVEs as exceptions for 6 months validity".
**Scope**: BR-SECURITY-2493 / PR #2493; follow-up remains Issue #1662.

Retain the existing released kubectl **v1.36.2** and collector build path. Renew
the thirteen expired exceptions and add **CVE-2026-78667**, **CVE-2026-78669**,
and **CVE-2026-97031**. All sixteen IDs expire on **2027-04-11**, six calendar
months from the UTC approval date. This replaces the previous 90-day duration
for this enumerated set only; no general exception-policy change is implied.

This is **risk acceptance, not vulnerability remediation**. Current Trivy
v0.72.0 binary analysis reports nineteen HIGH package findings / sixteen unique
CVEs in the retained must-gather verification image's installed kubectl (Go
1.26.4, x/net v0.49.0, x/text v0.33.0). Checksum-verified published v1.36.5 and
v1.37.1 binaries already fix thirteen IDs, but both still report the three new
HIGH IDs. The historical "no available published fix" justification above must
not be read as current justification for renewing all sixteen exceptions.

An isolated downstream source-build spike resolved the observed findings,
but the user selected time-bound exceptions instead of adopting that new build
strategy. Neither a kubectl upgrade nor a source builder is introduced here.
Keeping the current CLI avoids a new client/collector compatibility change;
it does not eliminate vulnerability exposure or prove any CVE unreachable.

Existing CI and both release-architecture scans apply
`cmd/must-gather/.trivyignore` **only to the must-gather image**. Severity,
ignore-unfixed and fail-closed exit settings are unchanged; unlisted findings
remain blocking. Application images and govulncheck receive no new exceptions.

Owner: **Kubernaut Platform Team**. Re-triage in **Issue #1662** before expiry;
remove resolved entries earlier when a replacement is adopted and collector
compatibility is verified. Any renewal requires fresh explicit approval.
Do not close the remediation follow-up merely because an exception-aware scan
passes, and do not describe that result as a CVE-free image.

## 2026-12-16 Amendment: kubectl v1.38.0 Remediation Bump (CVE-2026-97044 / CVE-2026-97047 / stdlib 97048 / 97049 / 97053)

**Approved by the user** ("proceed to bump and use the fixed versions"): bump the
bundled kubectl **v1.36.2 → v1.38.0**, superseding the retention mandate in the
2026-10-11 amendment and BR-SECURITY-2493 requirement 3. This is vulnerability
remediation for all previously accepted exceptions, not risk acceptance.

CI run [49938613306](https://github.com/jordigilh/kubernaut/actions/runs/49938613306)
(job 153920653094, PR #2864) reported seven HIGH findings in the retained
kubectl v1.36.2: five Go stdlib CVEs (CVE-2026-97044, -97047, -97048, -97049,
-97053; fixed in Go 1.26.12/1.27.5) plus the two x/net CVEs (CVE-2026-97044,
-97047; fixed in x/net v0.64.0). Verified by `go version -m` and real Trivy
`rootfs` scans of the published binaries: **kubectl v1.38.0 embeds Go 1.27.5,
x/net v0.63.0, x/text v0.44.0**, remediating all twenty previously accepted
CVEs. The latest stable releases of the 1.36/1.37 lines (v1.36.8, v1.37.4)
embed go1.26.11 and x/net v0.62.0 and would leave the five stdlib CVEs open,
so v1.38.0 is the minimum fully-remediating stable artifact.

**Residual risk acceptance** (user-approved on 2026-12-16): v1.38.0's x/net
v0.63.0 remains one patch below the v0.64.0 fix for CVE-2026-97044 and
CVE-2026-97047; x/net v0.64.0 was published 2026-12-08 and no stable kubectl
release embeds it yet. Only these two exact CVEs remain in
`cmd/must-gather/.trivyignore`, expiring **2027-06-16** (six calendar months).
This is risk acceptance, not remediation. All nineteen prior exception entries
were removed with the bump; severity, `ignore-unfixed`, fail-closed exit
behavior, and must-gather-only routing are unchanged.

**Skew validation**: v1.38 is outside kubectl's documented +/-1 minor
version-skew window for the image's stated server versions (1.30-1.32), two
minors beyond the empirically-validated v1.36 bump. The kind-cluster
re-validation spike this document requires for future bumps was **not**
repeated for this change; it is recorded as a follow-up in Issue #1662 and
should be run before the next release cut. The must-gather collector surface
remains the narrow read-only `get`/`describe`/`logs`/`top`/`api-resources`
operations validated for v1.36. Renewal of the two residual entries requires
fresh explicit approval; remove them earlier once a stable kubectl embedding
x/net >= v0.64.0 is adopted and validated.
