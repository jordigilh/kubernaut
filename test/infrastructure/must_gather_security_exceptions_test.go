/*
Copyright 2026 Jordi Gil.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package infrastructure

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/pelletier/go-toml/v2"
)

var _ = Describe("Must-gather kubectl security exceptions [BR-SECURITY-2493]", func() {
	// Issue #2891 (PR B of #2890): the gitleaks 8.30.1 binary (42 accepted
	// CVEs, added in PR #2880 for the fail-closed secret-scanner gate) was
	// replaced by Betterleaks 2.0.3 -- pinned, sha256-verified release
	// tarball, MIT, built go1.27.5. An isolated trivy rootfs scan of the
	// release binary (2026-12-20, trivy 0.72.0) shows exactly three
	// findings: CVE-2026-97044/CVE-2026-97047 (x/net v0.62.0 -- the SAME
	// CVE IDs as kubectl's existing exceptions, so they share the kubectl
	// acceptance window) and GO-2026-5932 (UNKNOWN, golang.org/x/crypto
	// openpgp unmaintained package). Same six-calendar-month window and
	// renewal discipline as the kubectl exceptions: expiry must resurface
	// the findings, not silently renew them. See cmd/must-gather/.trivyignore.

	// betterleaksAcceptedAt is the GO-2026-5932 risk-acceptance date
	// (2026-12-20); the x/net pair keeps kubectl's earlier window.
	betterleaksAcceptedAt, err := time.Parse(time.DateOnly, "2026-12-20")
	if err != nil {
		panic(err)
	}
	betterleaksExpiresAt := "exp:" + betterleaksAcceptedAt.AddDate(0, 6, 0).Format(time.DateOnly)

	It("UT-SEC-2493-007: accepts only the observed kubectl and betterleaks findings for their approved six-calendar-month windows", func() {
		body, err := os.ReadFile(filepath.Join(getProjectRoot(), "cmd/must-gather/.trivyignore")) //nolint:gosec // G304: known project path
		Expect(err).NotTo(HaveOccurred())
		// kubectl x/net pair (accepted 2026-12-16); betterleaks embeds its
		// own pre-v0.64.0 x/net v0.62.0 producing the same two IDs, so the
		// shared entries carry one acceptance window.
		kubectlAcceptedAt, err := time.Parse(time.DateOnly, "2026-12-16")
		Expect(err).NotTo(HaveOccurred())
		kubectlExpiresAt := "exp:" + kubectlAcceptedAt.AddDate(0, 6, 0).Format(time.DateOnly)
		expectedExpirations := map[string]string{
			"CVE-2026-97044": kubectlExpiresAt,
			"CVE-2026-97047": kubectlExpiresAt,
			// betterleaks 2.0.3 binary (accepted 2026-12-20)
			"GO-2026-5932": betterleaksExpiresAt,
		}
		expectedIDs := make([]string, 0, len(expectedExpirations))
		for id := range expectedExpirations {
			expectedIDs = append(expectedIDs, id)
		}
		ids := make([]string, 0, len(expectedExpirations))
		for _, line := range strings.Split(string(body), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			fields := strings.Fields(line)
			Expect(fields).To(HaveLen(2), "every exception must have an explicit expiration: %s", line)
			expectedExpiration, known := expectedExpirations[fields[0]]
			Expect(known).To(BeTrue(), "unexpected exception: %s", line)
			Expect(fields[1]).To(Equal(expectedExpiration), "exception: %s", fields[0])
			ids = append(ids, fields[0])
		}
		Expect(ids).To(ConsistOf(expectedIDs), "do not silently broaden the accepted CVE set or duplicate exceptions")
	})

	It("UT-SEC-2493-008: records explicit risk acceptance without claiming the CVEs are fixed", func() {
		body, err := os.ReadFile(filepath.Join(getProjectRoot(), "cmd/must-gather/.trivyignore")) //nolint:gosec // G304: known project path
		Expect(err).NotTo(HaveOccurred())
		for _, evidence := range []string{"risk acceptance", "not vulnerability remediation", "2026-12-16", "2027-06-16", "Issue #1662", "DD-PLATFORM-003", "v1.38.0", "v1.36.2", "1.27.5", "v0.64.0", "CVE-2026-97044", "CVE-2026-97047", "betterleaks", "2.0.3", "GO-2026-5932", "2026-12-20", "2027-06-20"} {
			Expect(string(body)).To(ContainSubstring(evidence))
		}
		Expect(string(body)).NotTo(ContainSubstring("no fix available"))
	})

	DescribeTable("UT-SEC-2493-009: CI and release route exceptions only to must-gather",
		func(workflow string, matrixKey string, expectedScans int) {
			body, err := os.ReadFile(filepath.Join(getProjectRoot(), ".github/workflows", workflow)) //nolint:gosec // G304: known project path
			Expect(err).NotTo(HaveOccurred())
			ignoreInputs := make([]string, 0, expectedScans)
			for _, line := range strings.Split(string(body), "\n") {
				line = strings.TrimSpace(line)
				if strings.HasPrefix(line, "trivyignores:") {
					ignoreInputs = append(ignoreInputs, line)
				}
			}
			Expect(ignoreInputs).To(HaveLen(expectedScans))
			for _, input := range ignoreInputs {
				Expect(input).To(Equal("trivyignores: ${{ matrix." + matrixKey + " == 'must-gather' && 'cmd/must-gather/.trivyignore' || '' }}"))
			}
		},
		Entry("CI infrastructure scan", "ci-pipeline.yml", "image_name", 1),
		Entry("both release architectures", "release.yml", "service", 2),
	)
})

// Issue #2892 (PR C of #2890): the repo-history CI lane swapped from
// gitleaks 8.30.1 to Betterleaks 2.0.3. Betterleaks v2 replaced gitleaks'
// [[allowlists]] tables with top-level Expr expressions: `prefilter`
// (pre-regex, sees only `attributes`) and `filter` (post-match,
// additionally sees `finding` data). A `true` result DISCARDS the match --
// polarity is inverted relative to gitleaks allowlists. Every gitleaks
// allowance (rule+path+value, condition AND) is ported as one `||`-joined
// `(...)` group in the single `filter` expression, marked by a `//`
// comment carrying its original description; those comments are the
// extraction anchors for the specs below.

// betterleaksConfig mirrors the shapes the specs below assert on; it
// deliberately omits fields that must NOT exist (the old [[allowlists]]
// tables are gone in v2).
type betterleaksConfig struct {
	Title     string `toml:"title"`
	Prefilter string `toml:"prefilter"`
	Filter    string `toml:"filter"`
	Extend    struct {
		UseDefault    bool     `toml:"useDefault"`
		DisabledRules []string `toml:"disabledRules"`
	} `toml:"extend"`
}

var backtickLiteral = regexp.MustCompile("`([^`]*)`")

// extractFilterGroup returns the lines of the `filter` Expr program belonging
// to the scoped allowance group whose `//` comment block (one or more
// consecutive comment lines) contains marker: the group runs from the first
// non-comment line after that block until the next comment line (or the end
// of the program).
func extractFilterGroup(filter, marker string) (string, error) {
	lines := strings.Split(filter, "\n")
	var group []string
	state := 0 // 0 = searching, 1 = in marker's comment block, 2 = in group body
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		isComment := strings.HasPrefix(trimmed, "//")
		switch state {
		case 0:
			if isComment && strings.Contains(line, marker) {
				state = 1
			}
		case 1:
			if !isComment {
				state = 2
				group = append(group, line)
			}
		case 2:
			if isComment {
				state = 3
			} else {
				group = append(group, line)
			}
		}
	}
	if state < 2 {
		return "", fmt.Errorf("no filter group marked %q", marker)
	}
	// Groups are `||`-joined; drop the join token so the returned group is
	// only this allowance's conjunction.
	joined := strings.TrimSpace(strings.Join(group, "\n"))
	joined = strings.TrimSpace(strings.TrimSuffix(joined, "||"))
	return joined, nil
}

// extractMatchesAnyLiterals returns the backtick-quoted regex literals of the
// matchesAny(<call>, [...]) invocation inside group; the literals are all on
// the call's line, which keeps values containing brackets parseable.
func extractMatchesAnyLiterals(group, call string) ([]string, error) {
	callPattern, err := regexp.Compile(regexp.QuoteMeta(call) + `\s*,\s*\[`)
	if err != nil {
		return nil, err
	}
	loc := callPattern.FindStringIndex(group)
	if loc == nil {
		return nil, fmt.Errorf("no %s call in group", call)
	}
	rest := group[loc[1]:]
	if end := strings.IndexByte(rest, '\n'); end >= 0 {
		rest = rest[:end]
	}
	literals := backtickLiteral.FindAllStringSubmatch(rest, -1)
	if len(literals) == 0 {
		return nil, fmt.Errorf("no regex literals in %s call", call)
	}
	out := make([]string, 0, len(literals))
	for _, l := range literals {
		out = append(out, l[1])
	}
	return out, nil
}

// splitFilterGroups splits a `filter` Expr program into its scoped
// allowance groups, separated by `//` comment blocks; join tokens between
// groups are dropped.
func splitFilterGroups(filter string) []string {
	lines := strings.Split(filter, "\n")
	var groups []string
	var current []string
	flush := func() {
		if len(current) == 0 {
			return
		}
		joined := strings.TrimSpace(strings.Join(current, "\n"))
		joined = strings.TrimSpace(strings.TrimSuffix(joined, "||"))
		groups = append(groups, joined)
		current = nil
	}
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "//") {
			flush()
			continue
		}
		if trimmed == "" || trimmed == "||" {
			continue
		}
		current = append(current, line)
	}
	flush()
	return groups
}

var _ = Describe("Verified archive checksum exception [BR-SECURITY-2493]", func() {
	const archiveDigest = "03ad405812c6f0574da6f89c7e13c063250192db43c517f877b84f3565913a65"
	var allowanceGroup string

	BeforeEach(func() {
		body, err := os.ReadFile(filepath.Join(getProjectRoot(), ".betterleaks.toml")) //nolint:gosec // G304: known project path
		Expect(err).NotTo(HaveOccurred())
		var config betterleaksConfig
		Expect(toml.Unmarshal(body, &config)).To(Succeed())
		Expect(config.Extend.UseDefault).To(BeTrue(), "keep all built-in secret detection rules")
		Expect(config.Extend.DisabledRules).NotTo(ContainElement("generic-api-key"))
		var errGroup error
		allowanceGroup, errGroup = extractFilterGroup(config.Filter, "Verified must-gather archive SHA-256")
		Expect(errGroup).NotTo(HaveOccurred(), "one exact false-positive exception, not a blanket documentation allowance")
	})

	It("UT-SEC-2493-010: narrows the exception to the rule, file and extracted checksum", func() {
		// Exact normalized-expression comparison (CodeRabbit r5001334860's
		// offered resolution): the group's complete text must equal this
		// conjunction -- any operator-level tampering (negation, `== false`,
		// an appended term) fails the equality.
		expected := fmt.Sprintf(
			`( finding["rule_id"] == "generic-api-key" && matchesAny(attributes["path"], [%s]) && matchesAny(finding["secret"], [%s]) )`,
			"`^docs/tests/2502/TEST_PLAN\\.md$`",
			"`^"+archiveDigest+"$`",
		)
		Expect(normalizeGroup(allowanceGroup)).To(Equal(normalizeGroup(expected)),
			"the checksum allowance must be exactly rule && path && value")
	})

	DescribeTable("UT-SEC-2493-011: preserves detection outside the exact false positive",
		func(path string, digest string, expected bool) {
			paths, err := extractMatchesAnyLiterals(allowanceGroup, `matchesAny(attributes["path"]`)
			Expect(err).NotTo(HaveOccurred())
			Expect(paths).To(HaveLen(1))
			secrets, err := extractMatchesAnyLiterals(allowanceGroup, `matchesAny(finding["secret"]`)
			Expect(err).NotTo(HaveOccurred())
			Expect(secrets).To(HaveLen(1))
			pathPattern, err := regexp.Compile(paths[0])
			Expect(err).NotTo(HaveOccurred())
			digestPattern, err := regexp.Compile(secrets[0])
			Expect(err).NotTo(HaveOccurred())
			Expect(pathPattern.MatchString(path) && digestPattern.MatchString(digest)).To(Equal(expected))
		},
		Entry("verified archive digest at its documented path", "docs/tests/2502/TEST_PLAN.md", archiveDigest, true),
		Entry("different value in the same document", "docs/tests/2502/TEST_PLAN.md", "1"+archiveDigest[1:], false),
		Entry("same value in another document", "docs/tests/2502/OTHER.md", archiveDigest, false),
	)
})

// normalizeGroup collapses all whitespace in an extracted filter group so
// expressions compare deterministically regardless of line wrapping.
func normalizeGroup(group string) string {
	return strings.Join(strings.Fields(group), " ")
}

// requireRuleShape asserts a rule conjunct is EXACTLY one of the two
// positive generated forms -- a rule-id equality or a matchesAny over
// rule-id string literals -- with nothing prepended (no `!`), appended
// (no `== false`) or added alongside.
func requireRuleShape(rule string) {
	normalized := normalizeGroup(rule)
	if strings.HasPrefix(normalized, `finding["rule_id"] == `) {
		Expect(normalized).To(MatchRegexp(`^finding\["rule_id"\] == "[a-z0-9-]+"$`),
			"rule conjunct must be a positive rule-id equality, got: %s", normalized)
		return
	}
	Expect(normalized).To(MatchRegexp(`^matchesAny\(finding\["rule_id"\], \["[a-z0-9-]+"(, "[a-z0-9-]+")*\]\)$`),
		"rule conjunct must be a positive matchesAny over rule ids, got: %s", normalized)
}

// requireMatchesAnyShape asserts a predicate is EXACTLY a positive
// matchesAny(<field>, [literals]) call -- nothing before, between or after
// -- and returns its literals. A negation prefix, an appended comparison
// (`== false`), or any extra expression breaks the exact equality.
func requireMatchesAnyShape(conjunct, field string) []string {
	normalized := normalizeGroup(conjunct)
	matches := backtickLiteral.FindAllStringSubmatch(normalized, -1)
	Expect(matches).NotTo(BeEmpty(), "predicate must carry literals: %s", normalized)
	placeholders := make([]string, len(matches))
	for i := range placeholders {
		placeholders[i] = "``"
	}
	expected := fmt.Sprintf("matchesAny(%s, [%s])", field, strings.Join(placeholders, ", "))
	Expect(backtickLiteral.ReplaceAllString(normalized, "``")).To(Equal(expected),
		"predicate must be exactly a positive matchesAny call, got: %s", normalized)
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		out = append(out, m[1])
	}
	return out
}

// validateConjunction asserts that a filter group is exactly a positive rule
// predicate, a positive path predicate and a positive secret predicate joined
// by AND: three conjuncts whose COMPLETE text matches the generated shapes --
// a leading `!`, an appended `== false`, or any extra term widens the
// allowance and must fail the contract test. NOTE: a triaged value whose text
// contains " && " would mis-split and fail loudly here; that is the accepted
// tripwire behavior (the generator escapes values as anchored regex literals,
// and a failure demands conscious retriage).
func validateConjunction(group string) {
	Expect(group).NotTo(ContainSubstring("||"))
	normalized := normalizeGroup(group)
	conjuncts := strings.Split(normalized, " && ")
	Expect(conjuncts).To(HaveLen(3), "exactly rule && path && value")
	rule := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(conjuncts[0]), "("))
	path := strings.TrimSpace(conjuncts[1])
	secret := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(conjuncts[2]), ")"))
	requireRuleShape(rule)
	Expect(requireMatchesAnyShape(path, `attributes["path"]`)).NotTo(BeEmpty())
	Expect(requireMatchesAnyShape(secret, `finding["secret"]`)).NotTo(BeEmpty())
}

var _ = Describe("Betterleaks repo-history CI lane [BR-SECURITY-2892]", func() {
	// Issue #2892 (PR C of #2890): the repo-history secret scan
	// (.github/workflows/betterleaks.yml) runs pinned Betterleaks 2.0.3 with
	// the root .betterleaks.toml, whose Expr `prefilter`/`filter` replace the
	// retired .gitleaks.toml allowlists at rule+path+value granularity.
	const (
		betterleaksVersion = "2.0.3"
		betterleaksSHA256  = "08300905d9c526a19712779ba05084a734ed9fdcc633da72a8ec4a708a6ba2ac"
	)

	var config betterleaksConfig

	BeforeEach(func() {
		body, err := os.ReadFile(filepath.Join(getProjectRoot(), ".betterleaks.toml")) //nolint:gosec // G304: known project path
		Expect(err).NotTo(HaveOccurred())
		Expect(toml.Unmarshal(body, &config)).To(Succeed())
	})

	It("UT-SEC-2892-001: ports every scoped allowance and the global path triage to the betterleaks config", func() {
		Expect(config.Title).NotTo(BeEmpty())
		Expect(config.Prefilter).NotTo(BeEmpty(), "global path triage must exist")
		Expect(config.Filter).NotTo(BeEmpty(), "scoped allowances must exist")
		Expect(config.Extend.UseDefault).To(BeTrue())
		Expect(config.Extend.DisabledRules).NotTo(ContainElement("generic-api-key"))

		// Every scoped allowance (six ported from .gitleaks.toml plus the
		// #2892 retriage additions) is its own marker-commented filter group,
		// and every group is a genuine rule+path+value conjunction.
		markers := []string{
			"Verified must-gather archive SHA-256",
			"Verified resource-identity test fixture",
			"Redaction regression fixture; known-fake credentials",
			"Credential redaction regression fixtures",
			"Verified gitleaks-gate fixture",
			"Verified must-gather gate fixture quoted in plan doc",
			"Verified must-gather bundle JSON fixture",
			"Verified kubectl tarball checksum",
			"Redaction regression fixture, additional rules and values",
			"Redaction regression fixture, generic-api-key values",
			"Redaction regression fixture, generic-password placeholder",
		}
		for _, marker := range markers {
			group, err := extractFilterGroup(config.Filter, marker)
			Expect(err).NotTo(HaveOccurred(), "missing scoped allowance group: %s", marker)
			// Structural: each group must be a rule AND path AND value
			// conjunction -- a group without a rule conjunct, or with an
			// OR inside it, would silently widen the allowance.
			Expect(group).To(ContainSubstring(`finding["rule_id"]`), "group %s must pin the rule", marker)
			Expect(group).NotTo(ContainSubstring("||"), "group %s must not OR its conditions", marker)
			paths, pathsErr := extractMatchesAnyLiterals(group, `matchesAny(attributes["path"]`)
			Expect(pathsErr).NotTo(HaveOccurred(), "group %s must pin its paths", marker)
			Expect(paths).NotTo(BeEmpty(), "group %s must pin its paths", marker)
			secrets, secretsErr := extractMatchesAnyLiterals(group, `matchesAny(finding["secret"]`)
			Expect(secretsErr).NotTo(HaveOccurred(), "group %s must pin its values", marker)
			Expect(secrets).NotTo(BeEmpty(), "group %s must pin its values", marker)
		}

		// The two-class disposition (owner decision on the #2892 review):
		// pure fixture/doc paths are path-excluded in the prefilter...
		for _, path := range []string{
			`^internal/audit/audit_test\.go$`,
			`^pkg/shared/sanitization/mustgather/structural_test\.go$`,
			`^docs/services/stateless/notification-service/security-configuration\.md$`,
		} {
			Expect(config.Prefilter).To(ContainSubstring("`"+path+"`"), "global path triage must cover %s", path)
		}
		// ...while live configuration, credential, script, workflow and
		// source files triaged in the retriage are value-scoped in the
		// filter instead -- any NEW value in them is still caught.
		for _, path := range []string{
			`^config/integration-testing\.yaml$`,
			`^test/integration/datastorage/config/db-secrets\.yaml$`,
			`^\.env\.development$`,
			`^\.github/workflows/ci-pipeline\.yml$`,
			`^README\.md$`,
		} {
			Expect(config.Prefilter).NotTo(ContainSubstring("`"+path+"`"), "live path %s must not be path-excluded", path)
			Expect(config.Filter).To(ContainSubstring("`"+path+"`"), "live path %s must be value-scoped in the filter", path)
		}
		// Every group in the filter is a genuine rule+path+value conjunction;
		// the exact count is a tripwire: any retriage change must consciously
		// update it. 11 named groups + 145 retriaged live-configuration groups
		// + 1 history-scoped group (the Keycloak bootstrap-credential entry)
		// + 1 history-scoped group (the JSON-walk redaction-cell fixtures).
		allGroups := splitFilterGroups(config.Filter)
		Expect(allGroups).To(HaveLen(158), "scoped allowance group count changed; retriage consciously and update")
		for _, group := range allGroups {
			// Structural: every group must be a positive rule AND path AND
			// value conjunction -- negation, OR, or extra terms fail.
			validateConjunction(group)
			paths, pathsErr := extractMatchesAnyLiterals(group, `matchesAny(attributes["path"]`)
			Expect(pathsErr).NotTo(HaveOccurred())
			Expect(paths).NotTo(BeEmpty())
			secrets, secretsErr := extractMatchesAnyLiterals(group, `matchesAny(finding["secret"]`)
			Expect(secretsErr).NotTo(HaveOccurred())
			Expect(secrets).NotTo(BeEmpty())
		}
		// ...but never the narrowly scoped historical false-positive files:
		// those stay rule+path+value so any other value or rule firing in
		// them is caught.
		Expect(config.Prefilter).NotTo(ContainSubstring("2502/TEST_PLAN"))
		Expect(config.Prefilter).NotTo(ContainSubstring("triage_discriminator_2787"))

		// The gitleaks config that survives is the 3rd-party scanner's,
		// not the repo-history CI lane's (#2917 vs this contract, #2919):
		// one lane, one lane-config. The lane itself must never regress
		// to reading .gitleaks.toml...
		workflowBody, workflowErr := os.ReadFile(filepath.Join(getProjectRoot(), ".github/workflows/betterleaks.yml")) //nolint:gosec // G304: known project path
		Expect(workflowErr).NotTo(HaveOccurred())
		Expect(string(workflowBody)).NotTo(ContainSubstring(".gitleaks.toml"),
			"the repo-history CI lane must invoke betterleaks with its own config, never the 3rd-party gitleaks config")

		// ...and the 3rd-party .gitleaks.toml must stay scoped to its own
		// purpose: coexistence header present, every allowlist a path AND
		// value conjunction, no betterleaks DSL or triage content drifting
		// into it.
		gitleaksBody, gitleaksErr := os.ReadFile(filepath.Join(getProjectRoot(), ".gitleaks.toml")) //nolint:gosec // G304: known project path
		Expect(gitleaksErr).NotTo(HaveOccurred(),
			"the 3rd-party scanner's repo-root .gitleaks.toml must exist (#2917)")
		gitleaks := string(gitleaksBody)
		Expect(gitleaks).To(ContainSubstring("coexists with .betterleaks.toml"),
			"the 3rd-party config must carry the coexistence header naming the lane split")
		Expect(gitleaks).To(ContainSubstring(`condition = "and"`),
			"every 3rd-party allowlist must be a path AND value conjunction")
		// Tripwire mirroring the 157-group filter count: any change to the
		// 3rd-party suppressions must consciously update it.
		Expect(strings.Count(gitleaks, "[[allowlists]]")).To(Equal(2),
			"3rd-party allowance count changed; retriage consciously and update")
		// No betterleaks DSL and none of the value-scoped live-configuration
		// paths from the betterleaks triage may appear here: porting the
		// whole triage would fork the allowance set (the drift #2904 closed).
		Expect(gitleaks).NotTo(ContainSubstring(`finding[`))
		Expect(gitleaks).NotTo(ContainSubstring(`matchesAny(`))
		for _, drift := range []string{
			"integration-testing",
			"db-secrets",
			".env.development",
			"2502/TEST_PLAN",
		} {
			Expect(gitleaks).NotTo(ContainSubstring(drift),
				"betterleaks triage content must not drift into the 3rd-party config")
		}
	})

	It("UT-SEC-2892-002: the workflow pins betterleaks, stays offline and gates on report content", func() {
		body, err := os.ReadFile(filepath.Join(getProjectRoot(), ".github/workflows/betterleaks.yml")) //nolint:gosec // G304: known project path
		Expect(err).NotTo(HaveOccurred())
		workflow := string(body)

		// Pinned, checksum-verified release binary (mirrors the must-gather
		// Dockerfile pin from PR #2898).
		Expect(workflow).To(ContainSubstring("BETTERLEAKS_VERSION: '" + betterleaksVersion + "'"))
		Expect(workflow).To(ContainSubstring("BETTERLEAKS_SHA256: '" + betterleaksSHA256 + "'"))
		Expect(workflow).To(ContainSubstring("sha256sum -c -"))

		// The scan runs offline: provider mode is env-gated, so inherited
		// BETTERLEAKS_VALIDATE/BETTERLEAKS_ANALYZE values are neutralized, and
		// the provider-mode flags must never appear anywhere in the lane.
		Expect(workflow).To(ContainSubstring("env -u BETTERLEAKS_VALIDATE"))
		Expect(workflow).To(ContainSubstring("-u BETTERLEAKS_ANALYZE"))
		Expect(workflow).NotTo(ContainSubstring("--validate"))
		Expect(workflow).NotTo(ContainSubstring("--analyze"))
		// Token-boundary check for the short provider-mode flag: a bare -v
		// must never appear as its own flag token on any line.
		verboseFlag := regexp.MustCompile(`(^|\s)-v(\s|$)`)
		Expect(verboseFlag.MatchString(workflow)).To(BeFalse(), "the short provider-mode flag must never appear")

		// Git-mode scan of the full checked-out ref history with the ported
		// config; single-ref checkout plus deepen keeps the scan PR-local.
		Expect(workflow).To(ContainSubstring("betterleaks git . -c .betterleaks.toml"))
		Expect(workflow).To(ContainSubstring("fetch-depth: 1"))
		Expect(workflow).To(ContainSubstring("--unshallow"))

		// Report provenance: the workspace must be scrubbed of any
		// committed report files right after checkout, so the converter,
		// uploader and gate can only ever see this run's report.
		Expect(workflow).To(ContainSubstring("rm -f results.json results.sarif"))

		// Report-content branching: betterleaks exits 1 for findings AND for
		// scanner errors, so the gate branches on the JSON report -- findings
		// array-type and count plus scan.state -- with every comparison
		// inside jq. The array-type check must guard EVERY consumer of the
		// report: the conversion and both gate branches.
		Expect(workflow).To(ContainSubstring(`.[0].scan.state == "complete"`))
		Expect(strings.Count(workflow, `(.[0].findings | type) == "array"`)).To(BeNumerically(">=", 3), "the conversion guard and both gate branches must each require findings to be an array")
		Expect(workflow).To(ContainSubstring("findings | length"))

		// Findings surface in the Security tab via SARIF, uploaded only when
		// the scanner produced a complete report.
		Expect(workflow).To(ContainSubstring("upload-sarif"))
		Expect(workflow).To(ContainSubstring("results.sarif"))

		// CI wiring: the contract job that asserts this lane's config
		// (UT-SEC-2493-010/011, UT-SEC-2892-001/002) must actually run for
		// config-only and workflow-only PRs: the lane specs have their own
		// ginkgo focus, and the root config file is in the code-change
		// filter.
		ciPipeline, err := os.ReadFile(filepath.Join(getProjectRoot(), ".github/workflows/ci-pipeline.yml")) //nolint:gosec // G304: known project path
		Expect(err).NotTo(HaveOccurred())
		// Live run LINE, not a substring: a commented-out copy of the go
		// test command (or text elsewhere in the file) must not satisfy
		// this; the regex anchors at line start after leading whitespace.
		focusInvocation := regexp.MustCompile(`(?m)^\s*go test \./test/infrastructure -ginkgo\.focus='Betterleaks repo-history CI lane\|Verified archive checksum exception'`)
		Expect(focusInvocation.MatchString(string(ciPipeline))).To(BeTrue(),
			"the contract job must run the lane specs' ginkgo focus as a live command line")
		Expect(string(ciPipeline)).To(ContainSubstring("- '.betterleaks.toml'"),
			"a config-only PR must set code_changed and run the allowance contract tests")

		// One lane: the gitleaks workflow is gone.
		_, statErr := os.Stat(filepath.Join(getProjectRoot(), ".github/workflows/gitleaks.yml"))
		Expect(statErr).To(HaveOccurred(), "gitleaks.yml must be deleted in the betterleaks swap")
	})
})
