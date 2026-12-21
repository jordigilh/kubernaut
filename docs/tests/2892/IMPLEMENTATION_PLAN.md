# Implementation Plan — Issue #2892: Betterleaks repo-history CI lane (PR C of #2890)

Status: RATIFIED on the issue (2026-12-20): triage disposition as proposed
(437 global paths + 2 scoped groups), drop `--include` (probe P7), jq
JSON→SARIF conversion with upload, 45-minute timeout.
Branch: `fix/2892-betterleaks-ci-lane` (from `origin/main` 84ce31fa1 = merged PR #2898).
BR lineage: BR-SECURITY-2493 (scoped-allowance discipline, UT-SEC-2493-010/011),
BR-SECURITY-2892 (this lane swap). Audit angle: the lane itself is change
management (SOC2 CC8.1); it enforces detection, not an audit emitter.

## 0. Preflight evidence (all probes empirical, betterleaks 2.0.3 darwin_arm64, sha256-verified against the release `checksums.txt` asset digest)

| # | Probe | Result |
|---|---|---|
| P1 | Release assets for v2.0.3 | linux_x64 tarball sha256 `0830…a2ac` — identical to the pin already shipped in `cmd/must-gather/Dockerfile` (PR #2898); checksums.txt + sigstore bundle present; MIT |
| P2 | `betterleaks git --help` | `git [<repo>]`, `-c`, `-o` (**.json/.jsonl only — no SARIF**), `--include`/`--exclude` git resources, `--redact`, `-s`; `--log-opts` gone (in-process go-git) |
| P3 | Finding JSON shape | `rule_id`, `match.value`/`match.full`, `location.path` (repo-root-relative in git mode), `scan.state`; envelope `{"schema_version","findings","scan"}` |
| P4 | Config schema | single top-level string `prefilter` (sees `attributes` only) + single top-level string `filter` (also sees `finding["rule_id"]`, `finding["secret"]`, `finding["match"]`); array form rejected (`FilterExpr of type string`); `//` comments work inside Expr; `[extend] useDefault = true` survives; `true` = DISCARD |
| P5 | Config auto-exclusion | the `-c` config file itself is NOT scanned (probe: committed config containing a secret-shaped regex literal → zero findings for it) |
| P6 | Exit codes | exit 1 for findings AND scanner errors; `scan.state != "complete"` distinguishes the error case |
| P7 | Unreachable blobs | `--include=reflogs,unreachable-objects` yields pathless findings (`attributes.resource = git.blob`, no `location.path`) that path-scoped filters CANNOT suppress; a fresh CI clone has no reflogs/unreachable objects at all |
| P8 | Full-history retriage (default include, mirrors CI exactly) | **2595 findings, 439 distinct paths, 474/466 (rule,path) groups** — see §2 |

## 1. Scope (from issue #2890 + #2892, verified against source)

Swap the repo-history CI lane from gitleaks 8.30.1 to Betterleaks 2.0.3:
`.github/workflows/gitleaks.yml` + root `.gitleaks.toml` → `.github/workflows/betterleaks.yml` + root `.betterleaks.toml`, plus the mandated same-PR update of UT-SEC-2493-010/011 (`test/infrastructure/must_gather_security_exceptions_test.go`, go-toml parsing of the root config). The merged must-gather gate (`cmd/must-gather/**`) is untouched except that the bats fixture needs one new scoped allowance (P8).

Out of scope: the must-gather in-image gate, historical docs under `docs/tests/2493/` and `docs/tests/2891/` (execution records stay as written).

## 2. Retriage (PR C's real workload)

Gitleaks' ~466-rule default caught one class of FPs; Betterleaks' ~506-rule
default (generic-password, generic-credential-uri, jwt, mongodb-connection-string,
private-key on top of the generic-api-key family) flags 2595 historical findings
across 439 paths. Every (rule, path, value) group was individually inspected in
the unredacted report: **all values are placeholders, dev/test fixtures, forged
tokens, public checksums, or documented example keys** (e.g. `test_password`,
`slm_password_dev`, `changeme`, AWS's published EXAMPLE key, synthetic ghp-
tokens, forged JWTs in redaction tests, kubectl tarball sha256s). No genuine
credential found. Triage table (rule + path + value counts, values deliberately
not quoted here to keep this document out of the detector) recorded in
§Appendix A of the PR description and fully encoded in the new config.

Disposition (matches the existing config's philosophy — the global path list is
exactly this class of individually-triaged fixture/doc/config files), as
ratified 2026-12-20 and amended 2026-12-21 after the pre-merge adversarial
review (finding #1, owner decision):

| Class | Count | Handling |
|---|---|---|
| Fixture/doc/dev-config paths (same class as the existing 114 global paths) | 290 paths | extend the global `prefilter` matchesAny path list (exact `^path$`, never directory wildcards) |
| LIVE configuration / credential / script / workflow / source paths (env files, config yamls, db-secrets yamls, compose files, scripts, workflows, README, non-test .go/.py/.json) | 145 paths | VALUE-SCOPED filter groups (rule + path + value AND) generated from the retriage report, so any NEW value in them — including a real credential added later — is still caught |
| `pkg/apifrontend/security/redact_test.go` and `pkg/apifrontend/tools/af_alerts_test.go` (#2801 lineage) | 2 paths | value-scoped in the #2801-lineage groups (removed from the prefilter in the review-fix commit), restoring PR #2801's rule+path+value discipline — deliberate exceptions to the mechanical fixture rule below |
| `cmd/must-gather/test/test_gather_main.bats` — new generic-password finding (bundle JSON fixture value) | 1 | NEW scoped filter group (rule+path+value AND), preserving PR #2880's owner-dispositioned narrow scoping for the gate fixture |
| `docs/tests/2493/KUBECTL_EXCEPTIONS_EXECUTION.md` — generic-api-key on a public kubectl tarball sha256 | 1 | NEW scoped filter group (rule+path+value AND), mirroring the UT-SEC-2493-010/011 checksum-allowance precedent |

Classification rule (mechanical): a retriaged path is path-excluded only if
its basename is a test file (`*_test.go`, `*_test.py`, `.bats`), a `.md` doc
(root `README.md` excepted — it is value-scoped), a backup-junk suffix
(`.ogenbackup`, `.tmpbak`, `.backup`, `.tf`, `.NEEDS_UPDATE`), or it lives
under a docs tree; everything else is value-scoped — with two deliberate
exceptions, the #2801-lineage redaction fixtures above, which are value-scoped
despite being `_test.go` files. Pre-existing owner-dispositioned global
entries from the gitleaks era are kept verbatim. Arithmetic: 290 retriaged
fixture paths + 114 gitleaks-era entries = 404 prefilter entries; 11 named +
145 retriage = 156 filter groups.

Existing six scoped groups (PR #2493, #2658, #2800, #2801, #2880, #2898) are
ported verbatim (rule+path+value AND granularity preserved) and stay in force.

## 3. Changes

### 3.1 `.betterleaks.toml` (new; `.gitleaks.toml` deleted)

- `prefilter`: global path list = existing 114 + 290 retriaged fixture/doc paths (generated mechanically from the TOML port + retriage report; `config check` gates it).
- `filter`: six ported scoped groups + three #2801-lineage groups + two new retriage groups + 145 value-scoped live-configuration groups (owner decision 2026-12-21, review finding #1), one `(...)` group each, `||`-joined, each marked with a `//` comment carrying its description (also the test's extraction anchor).
- `[extend] useDefault = true`.
- Header documents polarity inversion, top-level-key-before-[extend] TOML scoping, auto-exclusion of the config file (P5), and porting provenance.

### 3.2 `.github/workflows/betterleaks.yml` (renamed from `gitleaks.yml`)

Same triggers/permissions/concurrency/checkout+deepen steps. Changes:

- Env pins: `BETTERLEAKS_VERSION: '2.0.3'`, `BETTERLEAKS_SHA256: '0830…a2ac'` (P1), mirroring the gitleaks pin+checksum pattern and the Dockerfile pin from PR #2898.
- Install step: tarball + `sha256sum -c -` + build-verify (`betterleaks version` prints 2.0.3) + `betterleaks config check .betterleaks.toml` (fail early on config errors).
- Scan step: `env -u BETTERLEAKS_VALIDATE -u BETTERLEAKS_ANALYZE -u BETTERLEAKS_CONFIG -u BETTERLEAKS_CONFIG_TOML ./betterleaks git . -c .betterleaks.toml -o results.json --redact -s || true`. Never `-v`/`--validate`/`--analyze` (network); `env -u` neutralizes inherited provider-mode env (gather.sh precedent).
- **No `--include`** (P7): default = `history, without merge patches` — exactly the old lane's `gitleaks detect --source .` semantics; reflogs/unreachable objects do not exist in the CI clone, and locally they produce pathless, unsuppressible findings. (Deviation from the spike's `--include` suggestion — evidence P7.)
- JSON→SARIF conversion step (betterleaks emits no SARIF, P2): guarded jq builds `results.sarif` from `results.json` (ruleId/message/uri/startLine + de-duplicated `tool.driver.rules`), skipped with a warning when the report is absent/incomplete or its findings value is not an array, so a crashed or malformed scanner never uploads a falsely-clean SARIF.
- `upload-sarif` step kept (`if: always() && hashFiles('results.sarif') != ''`) so the Security-tab alert workflow and alert-ID continuity are preserved.
- Gate step (report-content branching, all comparisons inside jq, fixed markers, no shell numeric predicates): findings a non-empty array → fail with count; `scan.state == "complete"` and findings an empty array → pass; anything else (missing/unreadable/incomplete/non-array findings) → fail as scanner error (fail-closed).
- `timeout-minutes: 45` (local full-history scan ≈13 min; runner headroom).

### 3.3 `test/infrastructure/must_gather_security_exceptions_test.go`

- UT-SEC-2493-010/011: parse `.betterleaks.toml` with go-toml into the new shape; extract the checksum allowance group from the `filter` Expr by its `//` description marker; assert the AND-conjunction structure (rule + single path + single value, no `||` inside the group); keep the existing discrimination DescribeTable unchanged (different value same file → outside allowance; same value other file → outside allowance).
- UT-SEC-2892-001 (new): config-level invariants — parses; `prefilter`/`filter` non-empty; `extend.useDefault` true; `generic-api-key` not disabled; all eight scoped-group markers present; sample global paths present; `.gitleaks.toml` gone.
- UT-SEC-2892-002 (new): workflow invariants — version+sha256 pins; `env -u` neutralization of provider env; `-c .betterleaks.toml`; no `--validate`/`--analyze`/` -v ` tokens; gate reads `scan.state` + findings via jq; single-ref checkout (`fetch-depth: 1`) + `--unshallow` deepen preserved; SARIF upload present.

### 3.4 `SECURITY.md`

Tool table row: gitleaks → Betterleaks (link, workflow path, same description); allowance pointer `.gitleaks.toml` → `.betterleaks.toml`.

### 3.5 This plan (ratified copy committed) + PR description triage appendix

## 4. Wiring manifest (CHECKPOINT W)

| Component | Production entry point | Wiring location | Proving IT |
|---|---|---|---|
| betterleaks 2.0.3 binary | CI workflow scan step (push/PR/schedule) | install step in `.github/workflows/betterleaks.yml` (pinned + sha256-verified + build-verified) | the lane's own run on this PR's branch (receipt: run URL) |
| `.betterleaks.toml` | same scan step via `-c` | workflow scan step | full-history retriage replay (exit 0 expected) + UT-SEC-2493-010/011 + UT-SEC-2892-001 |
| report-content gate | workflow fail step | jq on `results.json` (`scan.state` + findings array-type + count) | UT-SEC-2892-002 + the lane's own run |
| SARIF conversion | workflow upload step | jq → `results.sarif` → `upload-sarif` | the lane's own run (Security-tab alert continuity) |

## 5. TDD plan

- RED: rewrite UT-SEC-2493-010/011 + add UT-SEC-2892-001/002 against the not-yet-existing `.betterleaks.toml`/`betterleaks.yml` → suite fails (receipt: quoted failing output).
- GREEN: generate config (mechanical port + retriage additions), swap workflow, update SECURITY.md, delete old files; suite passes; `betterleaks config check` passes; local full-history retriage replay exits 0 with `scan.state == "complete"`.
- REFACTOR: N/A — GREEN leaves the generated config and workflow as-is; no production Go code changes exist to deepen (the only Go diff is test code).

## 6. Risks / mitigations

- Betterleaks 2.0.x is days old → exact version+checksum pinned; `config check` wired into CI so schema churn fails loudly.
- New FPs appearing on future PRs → same retriage discipline; scoped filters keep any other value/rule in those files caught.
- Runner scan duration → 45-minute timeout, `--jobs` default; revisit if flaky.
- This plan doc quoting secret-shaped values → all values referenced descriptively, never literally (PR #2898's plan-doc lesson).

## 7. Confidence

**93%.** Justification: every CLI/config semantic above is probe-verified on the
pinned binary (P1–P8) rather than taken from the spike; the only unproven
element is the workflow's behavior under the actual GitHub runner (jq/SARIF
upload on-path), which the PR's own lane run proves. Residual risk: betterleaks
rule drift on future commits is accepted upstream-version-pinned.

## 8. CodeRabbit round 2 (head 967f73614) — resolution plan

Findings triaged with both fields (issue text + prompt-for-agents) per the
review-loop discipline. Round-1 findings (report provenance, source commit in
SARIF, operator assertions) were fixed in `ae39eeedf`.

### F1 (Major, functional correctness): require `findings` to be an array

Issue: a complete report with `findings: {}` passes the conversion guard and
the gate's clean-report branch (`!= null` accepts objects); the converter maps
the empty object to an empty results array, so the job succeeds and uploads
empty SARIF despite a malformed report — violating the fail-closed contract
and able to clear existing alerts. Prompt: add `(.[0].findings | type) ==
"array"` to the conversion guard and both gate predicates; empty arrays still
pass, non-empty fail for findings, non-array values skip upload / fail as
scanner error.

- Sibling sweep: every consumer of `results.json` in the lane is the
  conversion guard, gate branch 1 (findings), gate branch 2 (clean) — the
  display-only `count=$(jq -r '.findings | length' ...)` runs inside
  branch 1, behind its guard. No other workflow reads the report (the
  must-gather gate has its own report path in gather.sh).
- Probes: jq evaluation of both gate predicates and the conversion guard
  against five report shapes: `findings: []` complete → clean pass;
  `findings: [1]` complete → findings fail; `findings: {}` complete →
  conversion skip + gate scanner-error; `findings: null` complete →
  scanner-error; missing file → scanner-error.
- Stale prose: gate step comment names `scan.state` + findings count; add
  the array-type requirement. The converter step's comment and
  `::warning` text must name the malformed-findings skip case. Plan
  sections 3.2 and 4 must also under-state the gate contract no longer —
  update both to name the array-type requirement. UT-SEC-2892-002 gains
  the `type) == "array"` substring invariant.

### F2 (Minor, data integrity): scrub committed reports before the deepen fetch

Issue: `run:` steps are `bash -e`; if `git fetch --unshallow` fails, the step
exits before `rm -f results.json results.sarif`, so a committed report
survives for the always-run converter. Prompt: move the scrub before the
fetch, keeping fetch failures fatal.

- Sibling sweep: `results.sarif` is scrubbed by the same line; no other
  workspace file is consumed as run output (the config file is deliberately
  committed input).
- Probe: bash -e simulation reproducing fetch-failure-before-scrub (committed
  file survives) and post-fix ordering (scrubbed first). The provenance
  comment must name the deepen fetch (the first failure the scrub protects
  against), not only install/config check.
- UT-SEC-2892-002's `rm -f results.json results.sarif` invariant is
  position-agnostic and stays valid.

### F3 (Minor, functional correctness): include the lane specs in CI test selection

Issue: UT-SEC-2892-001/002 live in
`Describe("Betterleaks repo-history CI lane ...")`, which matches neither the
contract job's `Must-gather|must-gather` focus
(`.github/workflows/ci-pipeline.yml:1805`) nor the `RBAC` focus (:1831); the
`unit-tests` job matrix runs per-service `make test-unit-*` only, so
`test/infrastructure` specs run in CI exclusively via those focus filters.
Prompt: extend the focus or add a dedicated invocation.

- Sibling sweep within the finding's pattern (this PR's test file): the
  pre-existing `Describe("Verified archive checksum exception ...")`
  (UT-SEC-2493-010/011) is ALSO outside both focuses — same gap, same file;
  fixed together by one dedicated invocation. Receipted, not fixed:
  `demo_console_rbac_test.go` containers without "RBAC" in their names
  (UT-INFRA-2703-002/003/004) are likewise outside the focuses — pre-existing,
  outside this PR's files, and UT-INFRA-2703-004 fails at baseline; left for
  the owner.
- Fix: add a second `go test ./test/infrastructure -ginkgo.focus='Betterleaks
  repo-history CI lane|Verified archive checksum exception' -count=1`
  invocation to the existing `must-gather-e2e-test` contract job
  ("Must-Gather contract checks", ci-pipeline.yml:1796; its 10-minute
  timeout is ample — the specs are file-read only). No new check name → no
  branch-protection churn; the host job's must-gather name not reflecting
  Betterleaks/2493 failures is an accepted trade-off, noted in the job
  comment.
- Probe: run the exact focus locally and record the selected spec count.

### Pre-merge check (Linked Issues): `--include` requirement on #2892

Not code. Option (a) is not achievable: probe P7 shows
`--include=reflogs,unreachable-objects` yields 134 pathless findings that
path-scoped filters cannot suppress (a fresh CI clone has neither reflogs nor
unreachable objects; the default include set is exactly the old
`gitleaks detect --source .` semantics). Option (b) requires the #2892 owner
to record the ratified decision on the issue citing probe P7 — owner action,
surfaced in the PR reply.

## 9. Retrospective: the conjunction-validation rounds (CodeRabbit r5001334860 → r5003310120)

CodeRabbit's round-1 finding offered two resolutions: exact normalized
comparison, or evaluation of the actual expression. Rounds 1–3 instead
invented a third, weaker strategy — token-shape checks (`&&` count, no `||`,
prefix matching) — and each round blacklisted the newest bypass (`!` in
round 3, `== false` in round 4) instead of adopting either offered
resolution. Root causes, in order of contribution:

1. **Enumeration instead of verification.** Each fix was reactive to the
   newest bypass rather than derived from the original requirement, which
   had already named the correct strategy.
2. **Reviewer anchoring.** Plan/diff reviewers received my plan (which
   embedded the weak strategy) alongside condensed finding text, and
   validated my framing; the round-3 batch skipped the post-implementation
   fresh-eyes pass — exactly the step whose raw-findings-only charter would
   have caught the gap.
3. **Thread-history context bloat (secondary).** By round 3 the loop
   optimized for the newest comment's literal text instead of re-deriving
   from the round-1 requirement.

Resolution (commit `b11d505c3`): UT-SEC-2493-010 exact-compares the
checksum group's normalized expression (option 1, no new dependency); the
156-group structural pass validates each predicate's COMPLETE text against
its exact generated shape. Probes: `!`, `== false`, and `&& true` tampering
each fail both specs; the restored config passes. Evaluation of the actual
Expr (option 2) remains available if ever wanted, but requires a new
expr-lang dependency — an owner decision.
