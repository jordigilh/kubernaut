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

type gitleaksChecksumConfig struct {
	Extend struct {
		UseDefault    bool     `toml:"useDefault"`
		DisabledRules []string `toml:"disabledRules"`
	} `toml:"extend"`
	Allowlists []gitleaksChecksumAllowance `toml:"allowlists"`
}

type gitleaksChecksumAllowance struct {
	Description string   `toml:"description"`
	Condition   string   `toml:"condition"`
	TargetRules []string `toml:"targetRules"`
	RegexTarget string   `toml:"regexTarget"`
	Paths       []string `toml:"paths"`
	Regexes     []string `toml:"regexes"`
	Commits     []string `toml:"commits"`
	Stopwords   []string `toml:"stopwords"`
}

var _ = Describe("Verified archive checksum exception [BR-SECURITY-2493]", func() {
	const archiveDigest = "03ad405812c6f0574da6f89c7e13c063250192db43c517f877b84f3565913a65"
	var allowance gitleaksChecksumAllowance

	BeforeEach(func() {
		body, err := os.ReadFile(filepath.Join(getProjectRoot(), ".gitleaks.toml")) //nolint:gosec // G304: known project path
		Expect(err).NotTo(HaveOccurred())
		var config gitleaksChecksumConfig
		Expect(toml.Unmarshal(body, &config)).To(Succeed())
		Expect(config.Extend.UseDefault).To(BeTrue(), "keep all built-in secret detection rules")
		Expect(config.Extend.DisabledRules).NotTo(ContainElement("generic-api-key"))
		var matches []gitleaksChecksumAllowance
		for _, candidate := range config.Allowlists {
			if strings.Contains(candidate.Description, "Verified must-gather archive SHA-256") {
				matches = append(matches, candidate)
			}
		}
		Expect(matches).To(HaveLen(1), "one exact false-positive exception, not a blanket documentation allowance")
		allowance = matches[0]
	})

	It("UT-SEC-2493-010: narrows the exception to the rule, file and extracted checksum", func() {
		Expect(allowance.Condition).To(Equal("AND"))
		Expect(allowance.TargetRules).To(ConsistOf("generic-api-key"))
		Expect(allowance.RegexTarget).To(Equal("secret"))
		Expect(allowance.Paths).To(ConsistOf(`^docs/tests/2502/TEST_PLAN\.md$`))
		Expect(allowance.Regexes).To(ConsistOf("^" + archiveDigest + "$"))
		Expect(allowance.Commits).To(BeEmpty(), "do not exempt an entire commit's contents")
		Expect(allowance.Stopwords).To(BeEmpty())
	})

	DescribeTable("UT-SEC-2493-011: preserves detection outside the exact false positive",
		func(path string, digest string, expected bool) {
			Expect(allowance.Condition).To(Equal("AND"))
			Expect(allowance.Paths).To(HaveLen(1))
			Expect(allowance.Regexes).To(HaveLen(1))
			pathPattern, err := regexp.Compile(allowance.Paths[0])
			Expect(err).NotTo(HaveOccurred())
			digestPattern, err := regexp.Compile(allowance.Regexes[0])
			Expect(err).NotTo(HaveOccurred())
			Expect(pathPattern.MatchString(path) && digestPattern.MatchString(digest)).To(Equal(expected))
		},
		Entry("verified archive digest at its documented path", "docs/tests/2502/TEST_PLAN.md", archiveDigest, true),
		Entry("different value in the same document", "docs/tests/2502/TEST_PLAN.md", "1"+archiveDigest[1:], false),
		Entry("same value in another document", "docs/tests/2502/OTHER.md", archiveDigest, false),
	)
})
