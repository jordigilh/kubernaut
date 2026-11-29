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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// UT-INFRA-RBAC-003: the user-facing roles-and-capabilities reference
// (docs/user/ROLES_AND_CAPABILITIES.md) is generated from the persona tool
// contract (LoadPersonaTools, pinned by UT-INFRA-RBAC-002), so a user can
// look up "which capability do I need for this action?" without reading
// role YAML. The doc itself is role-agnostic: role composition is the
// deployer's bespoke configuration, so no example roles or personas
// appear in it -- the contract is only the anti-drift source for which
// tools exist. The committed doc must equal the rendered matrix exactly; drift
// fails CI with regeneration instructions. BR-RBAC-012 (custom role
// composition), BR-RBAC-014 (role assignment); FedRAMP AC-6.
var _ = Describe("user roles capability matrix (UT-INFRA-RBAC-003)", func() {
	docPath := filepath.Join("docs", "user", "ROLES_AND_CAPABILITIES.md")

	It("UT-INFRA-RBAC-003: the committed user doc matches the rendered action catalog", func() {
		personas, err := LoadPersonaTools()
		Expect(err).NotTo(HaveOccurred())

		rendered, err := RenderRolesCapabilityMatrix(personas)
		Expect(err).NotTo(HaveOccurred())

		docFile := filepath.Join(getProjectRoot(), docPath)
		if os.Getenv("UPDATE_ROLES_MATRIX") == "1" {
			Expect(os.MkdirAll(filepath.Dir(docFile), 0o750)).To(Succeed())
			Expect(os.WriteFile(docFile, []byte(rendered), 0o644)).To(Succeed())
			return
		}

		committed, err := os.ReadFile(docFile)
		Expect(err).NotTo(HaveOccurred(),
			"docs/user/ROLES_AND_CAPABILITIES.md must exist; run 'make docs-roles-matrix' to generate it")

		Expect(string(committed)).To(Equal(rendered),
			"docs/user/ROLES_AND_CAPABILITIES.md is out of date with the persona tool contract; "+
				"run 'make docs-roles-matrix' and commit the result")
	})

	It("UT-INFRA-RBAC-003: every persona tool has a catalog entry and vice versa", func() {
		personas, err := LoadPersonaTools()
		Expect(err).NotTo(HaveOccurred())

		catalog := ToolActionCatalog
		known := make(map[string]bool, len(catalog))
		for _, entry := range catalog {
			Expect(entry.Tool).NotTo(BeEmpty(), "catalog entries must name a tool")
			Expect(entry.Action).NotTo(BeEmpty(), "catalog entry %s must describe a user action", entry.Tool)
			known[entry.Tool] = true
		}

		granted := make(map[string]bool)
		for persona, tools := range personas {
			Expect(tools).NotTo(BeEmpty(), "persona %s grants no tools", persona)
			for _, tool := range tools {
				Expect(known[tool]).To(BeTrue(),
					"persona %s grants tool %s which has no catalog action; add it to ToolActionCatalog", persona, tool)
				granted[tool] = true
			}
		}
		for _, entry := range catalog {
			Expect(granted[entry.Tool]).To(BeTrue(),
				"catalog entry %s is granted by no persona; remove it or extend the contract", entry.Tool)
		}
	})
})
