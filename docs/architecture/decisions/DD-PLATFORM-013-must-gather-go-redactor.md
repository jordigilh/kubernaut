# DD-PLATFORM-013: Go Redactor Binary for Must-Gather Sanitization

**Status**: ✅ Approved (owner decision, Issue #2878 CHECKPOINT DD)
**Date**: 2026-12-19
**Deciders**: Owner (approach + build-artifact constraints), Agent (preflight, alternatives)
**Authority**: BR-PLATFORM-001.9, Issue #2878, Issue #2839 review history (#2839/#2876/#2880)
**FedRAMP/SOC2**: AU-9 (protection of audit information — the bundle carries DataStorage
audit-event data), SI-10 (information input validation), CC7.2 (forensic completeness:
sanitization must not destroy troubleshooting context)
**OWASP ASVS**: V5 (Input Validation and Encoding — value boundary exactness),
V8.3 (Protection of Sensitive Data in logs/diagnostics)

## Context

`cmd/must-gather/sanitizers/sanitize-all.sh` (16 hand-rolled POSIX ERE rules via
grep+sed) and `redact_struct.py` (python3 + PyYAML structural walker) implement
BR-PLATFORM-001.9 credential/PII redaction for the must-gather support bundle.
The #2839/#2876/#2880 review loops (20+ CodeRabbit rounds) repeatedly found
regex-engine pitfalls invisible until adversarial probes: bracket-expression
escape semantics (`\047`), SIGPIPE/pipelinefail false negatives, last-wins parser
collapses, comment-dropping byte preservation, quadratic email rescans, and
connection-string over-masking of query parameters (`postgresql://demo:pw@db/app?owner=a@b`,
CodeRabbit r4989011464). The gitleaks fail-closed verification gate (PR #2880)
remains defense-in-depth and is unchanged by this DD.

## Decision

Replace the shell regex rules and the Python structural walker with a small
static Go binary built **inside the must-gather image** via a multi-stage
Dockerfile (Go builder stage → `CGO_ENABLED=0` static binary → UBI10 runtime
stage):

1. **Pattern ownership**: the redaction rule set lives in
   `pkg/shared/sanitization/mustgather`, a subpackage of the shared
   sanitization library (used by Gateway/Notification/KubernautAgent per
   DD-005). It is a DEDICATED rule set and masking pipeline — NOT built
   on the parent package's `Rule`/`Sanitizer` regex engine, whose
   substitution semantics do not provide the structural walkers and
   fail-closed parsing must-gather needs; service-side changes to the
   `Sanitizer` engine do not affect bundle redaction and vice versa. The
   must-gather rule set ports the current, harder-won semantics
   (protected literals such as `automountServiceAccountToken`,
   fail-closed duplicate-member rejection, pinned masks `********` /
   `[REDACTED]` / `[REDACTED-BASE64]`) rather than reusing `DefaultRules`,
   which are weaker in places (simpler quoted-value boundaries, no
   protected literals, IPv4 masking that would destroy cluster
   diagnostics).
2. **Structural pass**: `gopkg.in/yaml.v3` Node API (already a direct module
   dependency) — comment-preserving, order-preserving, duplicate-key-rejecting —
   plus `encoding/json` streaming decode with duplicate-member rejection,
   preserving the `redact_struct.py` exit-code contract (0 ok / 2 parse
   failure → free-text fallback / 3 unexpected error after parse / 4 duplicate
   members → fail closed) so `sanitize-all.sh` branches unchanged.
3. **Connection strings**: parsed with `net/url` when a candidate
   `scheme://...@...` run parses; userinfo masked, host/path/query preserved.
   This structurally fixes the r4989011464 query-`@` over-masking residual.
   Greedy-regex fallback when `url.Parse` rejects the candidate (never mask
   less than the old rule).
4. **Free-text pass**: the 16 sed/ERE rules ported to Go (RE2) with identical
   boundary policy (mask the complete token; quoted values mask through their
   closing quote, escape-aware; unterminated quotes to end of token). RE2 has
   no lookahead/backrefs; the Python atomic-group/negative-lookahead
   `AUTH_NONBEARER` construction is restructured as a scan-and-decide pass.
5. **Build artifact** (owner constraint): the binary is built in-image, not
   CI-prebuilt or committed: the current Go toolchain keeps the trivy scan
   clean (unlike the frozen go1.24.11 gitleaks binary that needed 42 CVE
   exceptions in `cmd/must-gather/.trivyignore`); the build context moves to
   the repo root so `COPY` can reach `pkg/shared/sanitization` and `go.mod`.
   Cross-compile via `GOARCH=$TARGETARCH` (build ARG, mirroring the existing
   gitleaks pattern); builder image pinned by digest. Python 3 + PyYAML leave
   the image.
6. **Wiring**: `sanitize-all.sh` invokes the binary (`/usr/local/bin/mg-redact`)
   for both structural and free-text passes; the bats suite builds the same
   Dockerfile via `podman build` and proves the wiring (Wiring Manifest row in
   the issue plan).

## Alternatives Considered

| Alternative | Assessment |
|---|---|
| **B — Adopt OpenShift's regulator scrubber** | Could not be verified to exist: `github.com/openshift/regulator` returns 404 via GitHub API and web search as of 2026-12-19 (private/renamed or stale reference in Issue #2878). Collapses to a generic "new external dependency" placeholder: pattern set not tied to BR-PLATFORM-001.9, mask shapes differ from the bats-pinned forms, no protected-literal semantics, upstream drift to track. Rejected. |
| **C — Status quo (maintained shell rules)** | 20+ review rounds proved the ERE defect class recurs; the query-`@` over-masking residual is structural to regex. Rejects the issue thesis. Rejected. |
| **A-variant: CI-prebuilt binary copied into the image** | Decouples binary provenance from the Dockerfile, adds artifact handoff steps to three workflows, and freezes the toolchain per release (recreating the gitleaks CVE-exception problem). Rejected in favor of the in-image multi-stage build. |

## Consequences

- **Positive**: one pattern owner for must-gather bundle redaction
  (`pkg/shared/sanitization/mustgather`, a sibling of the service
  sanitizer under the shared package root); Ginkgo/Gomega coverage of
  every rule scenario (the bats suite can only assert outcomes, not
  boundary semantics); comments preserved in redacted YAML (PyYAML
  dropped them); the query-`@` residual fixed structurally; python3/
  PyYAML and their dnf install step leave the image; RE2's linear-time
  guarantee removes the quadratic-rescan defect class.
- **Negative/manageable**: build context moves from `cmd/must-gather` to the
  repo root — `Makefile` (two `podman build` invocations), `ci-pipeline.yml`
  (infra-images matrix), `release.yml` (`make image-build-must-gather` path),
  `must-gather-tests.yml` (Container Build job), `cmd/must-gather/Makefile`
  and `build.sh` all change their context/-f arguments; the root
  `.dockerignore` (which excludes `test/`, `docs/`, `*.md`, `.github/`) keeps
  the context lean and must keep excluding them. Go's RE2 requires the
  AUTH_NONBEARER restructuring (no lookahead). The must-gather image acquires
  a Go compile step (digest-pinned `golang` builder image; module fetch needs
  network or the root go.mod/go.sum COPY with the default module proxy —
  same network posture as the existing kubectl/jq/gitleaks curl downloads).
- **Residual, accepted**: free-text content patterns inside string values are
  still regex-bounded (unchanged boundary policy); a `net/url` failure falls
  back to greedy-@ masking (over-mask direction, never under-mask). Free-text
  rule 9b masks `value:` members only when completely quoted or
  single-quoted — unterminated/unquoted `value:` members in UNPARSEABLE
  Tekton fragments survive free text (identical to the old sed rules; the
  structural path masks them whenever the file parses).
- **!!binary and unknown-tag policy**: Secret `data:`/`stringData:`
  members tagged `!!binary` are masked with `[REDACTED-BASE64]` (the
  identity baseline keeps them -- it is only compared, never shipped --
  so the pipeline reaches the masking). Any OTHER `!!binary` content --
  scalar values OR mapping keys -- aborts the run fail-closed (exit 3):
  an opaque base64 blob cannot be guaranteed masked by any content
  pattern, and the free-text fallback cannot decode it. Failure
  diagnostics never include the offending content (CWE-532). Scalars,
  mapping keys, or Secret-data keys carrying any other tag the pattern
  engine cannot reason about (custom `!mytag` tags, non-scalar keys,
  standard-tag values that do not validate against their tag, e.g.
  `!!int not-a-number`) fail as PARSE failures (exit 2) so the caller
  falls back to the free-text rules, which mask the content -- parity
  with redact_struct.py, whose safe_load raised ConstructorError on
  unknown tags. Cyclic merge graphs are rejected as duplicate members
  (exit 4) instead of overflowing the stack.

## Compliance Mapping

- **FedRAMP AU-9**: sanitization of the support bundle before it leaves the
  cluster; fail-closed on any parse/redact anomaly (unchanged contract).
- **FedRAMP SI-10**: parser-supplied value boundaries for structured input;
  `net/url` for connection strings.
- **SOC2 CC7.2**: redaction no longer destroys YAML comments/byte-stability —
  forensic reconstruction value of the bundle is preserved for investigation.
- **OWASP ASVS V8.3**: no credentials in diagnostics artifacts, verified
  defense-in-depth by the gitleaks gate (PR #2880, unchanged).
