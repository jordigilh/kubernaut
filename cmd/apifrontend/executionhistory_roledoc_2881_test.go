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

var _ = Describe("IT-AF-2881-ROLESDOC: execution-history console-roles documentation [BR-API-021]", func() {
	It("documents both history capabilities in the hand-written console-roles section only", func() {
		content, err := os.ReadFile("../../docs/user/ROLES_AND_CAPABILITIES.md")
		Expect(err).NotTo(HaveOccurred())
		text := string(content)

		Expect(text).To(ContainSubstring("kubernaut_list_workflow_execution_history"))
		Expect(text).To(ContainSubstring("kubernaut_get_workflow_execution_history"))

		// The history capabilities are Console SAR capabilities, not MCP
		// tools: they must appear only in the hand-written console-roles
		// section and never in the generated roles matrix (rbacdocs.
		// FocusAreaCatalog parity, UT-INFRA-RBAC-003) — the absence
		// checks are scoped to the generated section so a handwritten
		// entry can never satisfy them (same shape as IT-AF-2757-ROLESDOC).
		consoleRolesMarker := "## Operator-rendered console roles"
		consoleRolesSection := text[textIndex(text, consoleRolesMarker):textIndex(text, "## Composing your own role")]
		Expect(consoleRolesSection).To(ContainSubstring("kubernaut_list_workflow_execution_history"))
		Expect(consoleRolesSection).To(ContainSubstring("kubernaut_get_workflow_execution_history"))

		generatedMatrixSection := text[:textIndex(text, consoleRolesMarker)]
		Expect(generatedMatrixSection).NotTo(ContainSubstring("kubernaut_list_workflow_execution_history"),
			"console SAR capabilities are not MCP tools and must not appear in the generated matrix")
		Expect(generatedMatrixSection).NotTo(ContainSubstring("kubernaut_get_workflow_execution_history"),
			"console SAR capabilities are not MCP tools and must not appear in the generated matrix")
	})
})
