# Implementation Plan — Issue #2891: Betterleaks must-gather scanner gate (PR B of #2890)

**Status:** DRAFT v1.1 — pending owner ratification (adversarial pre-implementation
review round 1 complete: 1 Major + 5 Minor + 4 Info findings, all folded in;
Major/flags findings were already empirically resolved by the probes and are
now recorded in the facts table)
**Date:** 2026-12-20
**Base:** origin/main @ 68dd33902 (#2893 redactor swap merged)
**BR:** BR-PLATFORM-001.9 (fail-closed bundle gate); BR-SECURITY-2493 (image CVE exceptions)
**Controls:** FedRAMP AU-9 (bundle carries audit data; scanner gate fail-closed)

## 1. Preflight evidence (all empirical, v2.0.3, 2026-12-20)

Probed the real pinned release artifacts (downloaded, sha256-verified against
`checksums.txt`, macOS/arm64 binary executed):

| Fact | Evidence |
|---|---|
| Latest release | v2.0.3 (2026-12-16); no newer stable |
| Asset naming | `betterleaks_2.0.3_linux_x64.tar.gz` (amd64 = **x64**, like gitleaks) / `_linux_arm64.tar.gz`; tag URL `v2.0.3`, filename without `v` |
| Tarball contents | `betterleaks`, `LICENSE` (MIT, verified), `README.md` |
| Checksums | linux_x64 `08300905d9c526a19712779ba05084a734ed9fdcc633da72a8ec4a708a6ba2ac`, linux_arm64 `8790663ed57553f56aa8b750773c745fc900a5bf88055a224317fea37f096927` — both verified locally |
| Findings exit | `fs` with a planted AWS key: exit **1**, report `{schema_version:"1", findings[1], scan.state:"complete"}` |
| Scanner error (bad config) | exit **1**, **no report file** |
| Scanner error (unreadable source) | exit **1**, report with `scan.state:"incomplete"`, `findings:[]` |
| Clean scan | exit **0** |
| Config schema | allowlists GONE; global `prefilter` (path-level) + global `filter` (match-level), Expr syntax; filter returning `true` **discards**; `[extend] useDefault = true` survives; top-level keys MUST precede the `[extend]` table (TOML scoping) — verified empirically |
| Filter context | `finding["match"]` (full regex match, the gitleaks `regexTarget="match"` equivalent), `finding["secret"]`, `finding["line"]`, `attributes["path"]` (config.md §expression-inputs) |
| Offline | `--validate`/`--analyze`/`-v` are the only network paths (never passed; spike verified zero sockets in fs mode) |
| Trivy on pinned linux binary | **3 findings**: CVE-2026-97044 + CVE-2026-97047 (HIGH, x/net v0.62.0 — same IDs as the existing kubectl exceptions) and GO-2026-5932 (UNKNOWN, x/crypto/openpgp unmaintained). Re-derived fresh 2026-12-20 with trivy 0.72.0 — matches the spike |
| `betterleaks config check` | exists; validates config + rule tests — usable in the Dockerfile build-verify |
| Flags | `-o/--output`, `-s/--silent`, `--redact`, `--no-banner` all exist on `fs` (verified in `fs --help` AND used in every probe above); `betterleaks version` prints `2.0.3` exit 0 (adversarial-review findings 1/6) |

### Calibration probe against the FINAL #2893 masker output

Built mg-redact from the current tree, masked a realistic corpus
(Secret `data`/`stringData`, Pod env vars, JSON events, free-text log), and
scanned the masked output with the ported config: **exit 0, zero findings**,
`scan.state:"complete"`. Planted a realistic AWS access-key ID (the same
one IT-MG-2839-006 plants at runtime, `AKIA` + 16 more chars, written here
as two parts so no committed file contains the contiguous literal that
trips the repo's own secret-scanning lane) alongside: found
(rule `aws-access-token`). Mask literals exercised: `********`,
`[REDACTED]`, `[REDACTED-BASE64]`, `[REDACTED-PRIVATE-KEY]`, `@[REDACTED]`,
plus the three protected field names.

## 2. Changes

### 2.1 `cmd/must-gather/sanitizers/betterleaks.toml` (new; `git rm gitleaks.toml`)

```toml
prefilter = '''
matchesAny(attributes["path"], [`(?i)sanitization-report\.txt$`])
'''

filter = '''
matchesAny(finding["match"], [
  `\[REDACTED(-BASE64|-PRIVATE-KEY)?\]`,
  `\*{8}`,
  `automountServiceAccountToken`,
  `password_validation_failures`,
  `token_expiration_time`,
])
'''

[extend]
useDefault = true
```

Port notes: path exclusion → `prefilter` (cheaper, pre-regex), secret/match
regexes → one global `filter` against `finding["match"]` — the exact gitleaks
`regexTarget` default ("match") semantics. The `-PRIVATE-KEY` alternative is
CORRECTED from the old gitleaks.toml's `-PRIVATE KEY` (space), which never
matched the redactor's actual literal `MaskPrivateKey = "[REDACTED-PRIVATE-KEY]"`
(pkg/shared/sanitization/mustgather/doc.go:66) — the old regex was dead against
real output (adversarial-review finding 2). The path regex stays case-sensitive
exactly as gitleaks had it (finding 8: no broadening of a skip rule).
All top-level keys precede `[extend]` (TOML scoping). Header comments document
the gate semantics and the discard polarity.

### 2.2 `cmd/must-gather/gather.sh` — gate invocation + parsing

Swap the gitleaks block (lines 319-341) for:

```bash
BETTERLEAKS_DIR=$(mktemp -d)            # private 0700 dir, kept only on failure
BETTERLEAKS_REPORT="${BETTERLEAKS_DIR}/report.json"
BETTERLEAKS_STATUS=0
betterleaks fs "${COLLECTION_DIR}" \
    -c "${SANITIZERS_DIR}/betterleaks.toml" \
    -o "${BETTERLEAKS_REPORT}" \
    --redact --silent > /dev/null 2>&1 || BETTERLEAKS_STATUS=$?
if [ "${BETTERLEAKS_STATUS}" -ne 0 ]; then
    BL_FINDINGS=0; BL_STATE=""
    if [ -s "${BETTERLEAKS_REPORT}" ]; then
        BL_FINDINGS=$(jq '.findings | length' "${BETTERLEAKS_REPORT}" 2>/dev/null || echo 0)
        BL_STATE=$(jq -r '.scan.state // ""' "${BETTERLEAKS_REPORT}" 2>/dev/null)
    fi
    if [ "${BL_FINDINGS}" -gt 0 ] 2>/dev/null && [ "${BL_STATE}" = "complete" ]; then
        echo "ERROR: secret scanner (betterleaks) found credentials in the sanitized collection. Refusing to ship. Report: ${BETTERLEAKS_REPORT} (locations only, secrets redacted -- handle securely)."
    else
        echo "ERROR: secret scanner (betterleaks) failed to run (exit ${BETTERLEAKS_STATUS}; no complete findings report was produced). Refusing to ship without scanner verification."
    fi
    echo "WARNING: the collection directory ${COLLECTION_DIR} may contain UNSANITIZED data; securely delete or quarantine it -- do not share it."
    exit 1
fi
rm -rf "${BETTERLEAKS_DIR}"
```

Exact operator-facing messages are pinned above (adversarial-review finding
10): the found-credentials message keeps the "secret scanner" phrase the
IT-MG-2839-006 assertion requires, plus "(betterleaks)" and the redacted-report
triage note.

Decision (message-only; both branches fail closed): `findings >= 1` counts as
"found credentials" **only when `scan.state == "complete"`**; a report with
`state != "complete"` is a scanner error even if partial findings exist — an
incomplete scan proves nothing about the unscanned remainder. Never
`-v`/`--validate`/`--analyze` (network). Keep `--redact`, the private-mktemp
report dir, removal on success, and the quarantine messaging verbatim.

**Addendum (post-implementation review, commits 5b4aa9e54/2a2af195b):** the
shipped gate supersedes the snippet above in three ways: (a) the jq reads run
unconditionally with `|| echo` fallbacks (a malformed partial report must not
abort the block under `set -e` and swallow the operator diagnosis);
(b) the failure predicate is `[ exit != 0 ] || [ state != "complete" ] ||
[ findings > 0 ]` — the exit code alone is not trusted, and a "complete"
report that still carries findings is rejected too; (c) the scanner-error
message reads "verification did not complete" so it stays accurate when the
exit code is 0. IT-MG-2839-006 asserts the findings-branch message
specifically and preconditions on betterleaks being installed.

### 2.3 `cmd/must-gather/Dockerfile` — pinned, checksum-verified install

Replace the gitleaks RUN block: download
`betterleaks_${BETTERLEAKS_VERSION}_linux_${x64|arm64}.tar.gz`, verify against
the two embedded sha256 digests (`sha256sum -c -`; coreutils ships in UBI10),
extract the binary, keep the build-verify step (`betterleaks version` —
verified: prints `2.0.3`, exit 0). Append
`betterleaks config check /usr/share/must-gather/sanitizers/betterleaks.toml`
to the post-COPY chmod RUN (the only RUN after the sanitizers COPY — binary
installed ~line 104, config copied ~line 121), so a config the pinned binary
rejects fails the build (finding 7). Also update the Dockerfile header
comment (lines 14-17, "frozen go1.24.11 gitleaks binary ... 42 CVE
exceptions" → betterleaks reality) and the gather.sh:227 comment ("the
sanitizer and the gitleaks gate both cover it") to say betterleaks
(finding 4). Update the in-image tool comment in
`.github/workflows/must-gather-tests.yml:134`.

### 2.4 `cmd/must-gather/.trivyignore`

- Delete the 42-entry gitleaks block (lines 39-106) and its header comment.
- Add one block for GO-2026-5932 (UNKNOWN, x/crypto/openpgp in the betterleaks
  binary): accepted 2026-12-20, `exp:2027-06-20` (six calendar months).
- CVE-2026-97044/97047 entries stay as-is (kubectl window, exp 2027-06-16);
  their comment block gains a note stating the facts precisely (finding 3):
  the betterleaks 2.0.3 binary embeds its OWN x/net v0.62.0 (kubectl's is
  v0.63.0) producing the SAME two CVE IDs — both pre-v0.64.0 — verified by an
  isolated `trivy rootfs` scan of the release binary on 2026-12-20, so the
  shared IDs are not duplicated as entries.
- No copied spike numbers: all findings re-derived from a fresh scan today.
- The GO-2026-5932 comment phrases the acceptance WITHOUT the banned
  substring "no fix available" (UT-SEC-2493-008 line 102 prohibits any
  occurrence of that exact lowercase phrase — finding 5).

### 2.5 `test/infrastructure/must_gather_security_exceptions_test.go`

- UT-SEC-2493-007: expected ID set becomes {CVE-2026-97044, CVE-2026-97047,
  GO-2026-5932}; per-ID expiry map (kubectl/betterleaks-shared x/net pair →
  2027-06-16; GO-2026-5932 → 2027-06-20). Keep the exact-set, two-fields-per-line,
  no-duplication assertions.
- UT-SEC-2493-008: extend the evidence list (betterleaks 2.0.3, x/net v0.62.0,
  GO-2026-5932, 2026-12-20, 2027-06-20); keep "no fix available" prohibition.
- UT-SEC-2493-009 (routing) and the `.gitleaks.toml` checksum-allowance specs
  (010/011) are untouched — repo-history lane is PR C (#2892).

### 2.6 `cmd/must-gather/test/test_gather_main.bats`

- IT-MG-2839-006: rename to "betterleaks gate aborts the run when masking
  misses a credential"; keep the runtime-assembled planted AWS key
  (split literal, same discipline as IT-MG-2839-006)
  leak (verified detected by betterleaks aws-access-token), the
  `*"secret scanner"*` assertion, no-archive assertion, counted output
  discipline; update comments (allowlist note → filter note).
- Clean-path ITs (sanitize-enabled gathers) keep passing unchanged — they now
  exercise the betterleaks gate's success path in-container.

## 3. Wiring manifest (CHECKPOINT W)

| Component | Production entry point | Wiring location | Proving IT |
|---|---|---|---|
| betterleaks 2.0.3 binary | gather.sh scanner gate | Dockerfile RUN (checksum-verified) + build-verify | IT-MG-2839-006 (containerized, planted leak) |
| betterleaks.toml | gather.sh `-c` flag | sanitizers/ COPY + gather.sh invocation | IT-MG-2839-006 + clean-path gather ITs |
| report-envelope parsing | gather.sh failure branch | gather.sh jq on `.findings`/`.scan.state` | IT-MG-2839-006 (fail-closed) + clean path |
| .trivyignore exception set | trivy image-scan gates (CI + release) | .trivyignore | UT-SEC-2493-007/008 |

## 4. TDD / verification sequence

1. RED: update UT-SEC-2493-007/008 to the new expected contract — fail against
   the current .trivyignore (RED quoted in receipts).
2. GREEN: apply 2.1-2.5; `go build ./...`, targeted
   `go test ./test/infrastructure -run Must-gather`.
3. Bats ITs: build the image (repo-root context: `cd cmd/must-gather && podman
   build -f Dockerfile ../..`), run the containerized suite with counted
   output; sweep heredoc quotes
   (`grep -rn "<<[A-Za-z]*'" cmd/must-gather/test/*.bats | grep -v "<<'"`).
4. `git add -f` everything under cmd/must-gather (gitignore `/cmd/*/*` rule).
5. Full gates: `go build ./...`, `golangci-lint run --timeout=5m`,
   `make test` (or scoped equivalents).

## 5. Risks

- **Schema churn** (v2.0.x is days old): mitigated by the exact-version pin +
  embedded checksums + contract tests; a future bump re-derives everything.
- **Bats suite runtime**: containerized podman build + run is heavy; budgeted.
- **Filter over-breadth**: the port preserves the gitleaks match-target
  semantics exactly; the calibration probe proves masked output scans clean
  and planted secrets still trip.
- **Bats fixture corpus** (finding 9): the calibration probe corpus is not
  the bats mock-fixture corpus; a default-rule hit on a mock fixture would
  surface when the containerized suite runs (plan step 3). Fixture churn is
  budgeted.

## 6. Out of scope (PR C, #2892)

Repo-history CI lane (`.github/workflows/gitleaks.yml`, root `.gitleaks.toml`,
UT-SEC-2493-010/011) is untouched.
