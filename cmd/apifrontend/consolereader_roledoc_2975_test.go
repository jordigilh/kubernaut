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

package main

import (
	"os"
	"regexp"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// backtickGrants extracts the row's backtick-delimited capability
// names, the exact grant tokens the doc renders.
var backtickGrants = regexp.MustCompile("`kubernaut_[a-z_]+`")

// IT-AF-2975-ROLESDOC: the hand-written console-roles section must state
// the operator bundle's actual grants. The operator's
// ConsoleReaderClusterRole (kubernaut-operator internal/resources/rbac.go)
// is the cross-repo source of truth; this repo's footer must not
// understate it (a deployer reading "pending" for a grant the bundle
// already carries over-grants manually or distrusts the doc).
var _ = Describe("IT-AF-2975-ROLESDOC: console-reader grant list matches the operator bundle", func() {
	It("documents every rendered console-reader grant and drops the stale pending phrasing", func() {
		content, err := os.ReadFile("../../docs/user/ROLES_AND_CAPABILITIES.md")
		Expect(err).NotTo(HaveOccurred())
		text := string(content)
		consoleRolesSection := text[textIndex(text, consoleRolesMarker):textIndex(text, "## Composing your own role")]

		// Isolate the console-reader row: whole-section substring
		// checks false-pass (a misspelled plural contains the
		// singular; grants named in the paragraph below satisfy
		// section-wide checks). The row's backtick-delimited grant
		// set must equal the operator bundle's rendered set exactly.
		consoleReaderRow := ""
		for _, line := range strings.Split(consoleRolesSection, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "| `kubernaut-console-reader` |") {
				consoleReaderRow = line
				break
			}
		}
		Expect(consoleReaderRow).NotTo(BeEmpty(),
			"the console-roles table must carry a kubernaut-console-reader row")

		grants := map[string]bool{}
		for _, name := range backtickGrants.FindAllString(consoleReaderRow, -1) {
			grants[strings.Trim(name, "`")] = true
		}
		expectedGrants := map[string]bool{}
		for _, capability := range []string{
			"kubernaut_read_policy_scope",
			"kubernaut_list_managed_resources",
			"kubernaut_get_managed_resource",
			"kubernaut_list_fleet_clusters",
			"kubernaut_get_fleet_cluster",
			"kubernaut_list_workflows",
			"kubernaut_get_workflow",
			"kubernaut_read_policy_context",
			"kubernaut_list_remediation_cases",
			"kubernaut_get_remediation_case",
		} {
			expectedGrants[capability] = true
		}
		Expect(grants).To(Equal(expectedGrants),
			"the console-reader grants row must state exactly the operator bundle's rendered resourceNames; extras, missing entries, and misspellings are all drift")
		Expect(consoleReaderRow).To(ContainSubstring("ConsoleReaderClusterRole"),
			"the grant list must cite the operator rendering as the cross-repo source of truth")

		// The operator bundle carries the remediation-case pair; the
		// "pending" phrasing would be a false claim.
		Expect(consoleRolesSection).NotTo(ContainSubstring("grants below are pending"),
			"the remediation-case grants are rendered by the operator bundle; the pending phrasing is stale")
	})
})
