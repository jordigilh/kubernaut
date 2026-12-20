# Implementation Plan — Issue #2878: Replace must-gather hand-rolled sanitizers with a Go redactor

**Status**: ✅ Ratified (owner approved CHECKPOINT DD approach A with in-image build constraints, 2026-12-19) and executed
**Branch**: `fix/2878-sanitizer-replacement`
**Design of record**: [DD-PLATFORM-013](../../architecture/decisions/DD-PLATFORM-013-must-gather-go-redactor.md)
**BR**: BR-PLATFORM-001.9 — remove sensitive data (passwords, keys, PII) from diagnostic collections
**Controls**: FedRAMP AU-9 (protection of audit information in the bundle), SI-10 (input validation — parser-supplied value boundaries); SOC2 CC7.2 (sanitization preserves forensic/troubleshooting context); OWASP ASVS V5, V8.3

## Confidence score

**95%** after three adversarial review rounds (see execution record). Initial 92%.
Justification: the rule set is a port of the adversarially-hardened redact_struct.py
semantics (every CodeRabbit residual annotated in code comments); remaining risk is
concentrated in the RE2 restructurings (no lookahead/backreferences), all now probe-
verified through the shipped binary.

## Decision summary (CHECKPOINT DD — owner approval on record)

- **Approach A (approved)**: one pattern owner — `pkg/shared/sanitization/mustgather`,
  shipped as a static `mg-redact` binary built by a multi-stage step in the must-gather
  Dockerfile (digest-pinned `golang:1.26.12` builder; `GOARCH=$TARGETARCH` with a
  `go env GOARCH` fallback; repo-root build context).
- **Option B (rejected)**: OpenShift `regulator` — verified not to exist publicly
  (404 as of 2026-12-19); collapses to a generic new-dependency placeholder.
- **Option C (rejected)**: status quo — 20+ review rounds proved the ERE defect class
  recurs; the r4989011464 query-`@` over-masking residual is structural to regex.
- The gitleaks verification gate from PR #2880 is **untouched** (defense in depth,
  out of scope).

## Wiring Manifest

| Component | Production Entry Point | Wiring Code Location | IT Test ID |
|---|---|---|---|
| `mg-redact` binary | Dockerfile builder stage → `/usr/local/bin/mg-redact` | `cmd/must-gather/Dockerfile`; invoked by `cmd/must-gather/sanitizers/sanitize-all.sh` | bats `UT-MG-2878-001` (in-image) + workflow container-contents probe + `test/infrastructure/must_gather_verification_test.go` replay |
| must-gather rule set | `pkg/shared/sanitization/mustgather` | `cmd/must-gather/redactor/main.go` | Ginkgo suite (72+ specs) + `FuzzMaskFreeText` |
| build context = repo root | `make image-build-must-gather`, `podman build -f cmd/must-gather/Dockerfile .` | root `Makefile` (×2), `.github/workflows/ci-pipeline.yml`, `.github/workflows/must-gather-tests.yml`, `cmd/must-gather/Makefile` (`REPO_ROOT := ../..`), `cmd/must-gather/build.sh` | container build in bats/CI jobs; `UT-MG-2493-003` fixture replay |

## Behavioral contract (pinned by tests)

- Exit-code contract preserved from `redact_struct.py`: 0 ok / 2 parse failure →
  free-text fallback / 3 unexpected error after parse → fail closed / 4 duplicate
  mapping members → fail closed.
- Masks pinned: `********` (password family), `[REDACTED]` (token family),
  `[REDACTED-BASE64]` (Secret `data:`), `[REDACTED-PRIVATE-KEY]` (PEM blocks),
  `@[REDACTED]` (email PII). Masked output is idempotent under re-masking.
- Protected literals survive in field-name position: `automountServiceAccountToken`,
  `password_validation_failures`, `token_expiration_time`.
- Structural YAML preserves and masks comments in place (replaces the #2880
  comment-stripping sweep); identity-vs-redacted byte preservation for clean files.
- Connection strings masked via `net/url` (userinfo only) — fixes the r4989011464
  query-`@` over-masking residual; greedy-`@` fallback when parsing fails
  (over-mask direction, never under-mask).
- Tag policy: Secret `data:`/`stringData:` `!!binary` members masked; any other
  `!!binary` fails closed (exit 3); custom tags (`!mytag`) and opaque keys fail as
  parse failures (exit 2 → free-text fallback) — PyYAML `ConstructorError` parity.
- Free-text rule-9b residual (accepted): unterminated/unquoted `value:` members
  in unparseable Tekton fragments survive free text (identical to the old sed
  rules); the structural path masks them whenever the file parses.
- Residual, acknowledged (not pinned by a dedicated cell): pattern-free bare
  scalars under non-sensitive keys carry no credential shape and are masked by
  neither engine — identical to the old rules; the gitleaks gate backstops.

## Review-loop execution record

| Round | Commit under review | Findings | Disposition |
|---|---|---|---|
| 1 | e97d8134 | 8 (1 BLOCKER valueKvRe template misalignment, 1 HIGH multi-separator leak, 2 MEDIUM, 4 NIT) | all fixed in b9c8f36 |
| 2 | b9c8f36 | 6 (1 MEDIUM !!binary pass-through leak, 2 LOW, 3 NIT) | 5 fixed in f4ea465; F6 (cosmetic separator residue, no leak) accepted |
| 3 | f4ea465 | 4 (1 HIGH custom-tag verbatim leak, 2 MEDIUM, 1 NIT optional) | all 4 fixed in 7e7b382 |
| 4 | 7e7b382 | 2 (1 HIGH unterminated escaped bearer leak — mislabeled as parity in round 3, 1 MEDIUM connection-string re-mask idempotency) + verification that rounds 1-3 fixes hold | both fixed in the round-4 commit; guarantee line-trace otherwise clean |
| 5 | 40ad19a | 0 — PR-ready | branch pushed, PR #2893 opened |
| CodeRabbit on PR #2893 (round 1, at f82e3b1) | 12 inline (7 Major) + 3 architecture: JSON trailing-garbage acceptance (CWE-200), apostrophe URL passwords, Secret kind via merge, alias members/names under Secret data + Tekton params, cyclic-merge stack overflow, credential-bearing anchor names + alias comments, standard-tag values that do not validate, binary keys routed to fallback instead of refusal, credential values in failure diagnostics (CWE-532), missed build-context caller (BuildMustGatherImageForE2E), DD engine-claim inaccuracy | masking fixes pinned in coderabbit_test.go; the build-context caller is proven by the E2E image-build path (`make test-e2e-container` / CI build-infra-images) and the DD corrections by review of the doc text; gitleaks allowlist scope answered per repo convention |

Each round: full adversarial CodeRabbit-style subagent review grounded in facts via
Engram MCP, empirical probes through the built binary, then fixes + discriminating
tests before the next round.

## Validation gates

- `go build ./...`, `golangci-lint` 0 issues on touched packages, `shellcheck` clean.
- Ginkgo suites green (mustgather + redactor CLI + infrastructure fixture replay).
- UT coverage: **90.2% of statements** in `pkg/shared/sanitization/mustgather`
  (≥90% gate; every covering scenario pins a CodeRabbit-round or bats-pinned
  behavior; the rule-9b and pattern-free-bare-scalar residuals are documented
  old-sed parity — see the behavioral contract above).
- Counted bats in-container: **95/95 ok, 0 not-ok** (arm64 podman; counted with
  `awk '/^ok /{ok++} /^not ok /{n++}'` — empty grep output is never treated as success).
- `go test -fuzz=FuzzMaskFreeText` — no panics across ~340k+ executions.
- `trivy image` on the built image: `mg-redact` gobinary **0 HIGH/CRITICAL**
  (current-toolchain build; the frozen gitleaks binary remains the only CVE-exception
  entry in `cmd/must-gather/.trivyignore`).
