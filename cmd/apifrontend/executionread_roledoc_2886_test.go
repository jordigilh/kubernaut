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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("IT-AF-2886-ROLESDOC: live execution-read console-roles documentation [BR-API-021]", func() {
	It("documents both live capabilities in the hand-written console-roles section only", func() {
		content, err := os.ReadFile("../../docs/user/ROLES_AND_CAPABILITIES.md")
		Expect(err).NotTo(HaveOccurred())
		text := string(content)

		// The live execution-read capabilities are console SAR
		// capabilities, not agent/MCP tools: since DD-TEST-023 they
		// appear in the generated roles matrix with the
		// console-read surface qualifier — the presence checks are
		// scoped to the generated section so a handwritten footer
		// entry can never satisfy them (same shape as
		// IT-AF-2757-ROLESDOC / IT-AF-2881-ROLESDOC).
		consoleRolesSection := text[textIndex(text, consoleRolesMarker):textIndex(text, "## Composing your own role")]
		Expect(consoleRolesSection).To(ContainSubstring("kubernaut_list_workflow_executions"))
		Expect(consoleRolesSection).To(ContainSubstring("kubernaut_get_workflow_execution"))
		// RED drivers: the harness-role name and the subresource wording
		// exist nowhere in the committed doc until the #2886 paragraph
		// lands (the capability names themselves already appear in the
		// #2881 history paragraph as the split contrast).
		Expect(consoleRolesSection).To(ContainSubstring("kubernaut-console-execution-reader"))
		Expect(consoleRolesSection).To(ContainSubstring("verification subresource"))

		generatedMatrixSection := text[:textIndex(text, consoleRolesMarker)]
		for _, capability := range []string{
			"kubernaut_list_workflow_executions", "kubernaut_get_workflow_execution",
		} {
			// Row-anchored: the backtick-delimited tool plus its surface
			// qualifier, so the history pair's longer names cannot satisfy
			// the live pair's assertions (prefix collision) and a bare
			// resourceNames-block mention cannot stand in for the row.
			Expect(generatedMatrixSection).To(ContainSubstring("`" + capability + "` | *(console read adapter only)* |"),
				"DD-TEST-023: read-adapter capabilities are grantable console-read surface and MUST appear in the generated matrix with the surface qualifier")
		}
		Expect(generatedMatrixSection).NotTo(ContainSubstring("kubernaut-console-execution-reader"),
			"the e2e-harness role is test infrastructure, not an operator-rendered role")
	})
})
