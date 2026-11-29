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

package rbacdocs

import (
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/test/infrastructure"
)

// UT-INFRA-RBAC-003: the user-facing roles-and-capabilities reference
// (docs/user/ROLES_AND_CAPABILITIES.md) is generated from the PRODUCTION
// tool registries (ProductionAuthorizableTools: the ADK tool constructors
// in pkg/apifrontend/tools and the raw MCP bridge registrations in
// pkg/apifrontend/handler/mcp_bridge.go), so a user can look up "which
// capability do I need for this action?" without reading role YAML. The
// doc itself is role-agnostic: role composition is the deployer's bespoke
// configuration, so no example roles or personas appear in it. Test
// fixtures (LoadPersonaTools) are checked for consistency against the
// production registry but never feed the documentation. BR-RBAC-012
// (custom role composition), BR-RBAC-014 (role assignment); FedRAMP AC-6.
var _ = Describe("user roles capability matrix (UT-INFRA-RBAC-003)", func() {
	docPath := filepath.Join("docs", "user", "ROLES_AND_CAPABILITIES.md")

	var registry map[string][]string

	BeforeEach(func() {
		var err error
		registry, err = ProductionAuthorizableTools(projectRoot())
		Expect(err).NotTo(HaveOccurred())
		Expect(registry).NotTo(BeEmpty(), "the production tool registry must not be empty")
	})

	It("UT-INFRA-RBAC-003: the committed user doc matches the rendered production registry", func() {
		rendered, err := RenderRolesCapabilityMatrix(registry)
		Expect(err).NotTo(HaveOccurred())

		docFile := filepath.Join(projectRoot(), docPath)
		if os.Getenv("UPDATE_ROLES_MATRIX") == "1" {
			Expect(os.MkdirAll(filepath.Dir(docFile), 0o750)).To(Succeed())
			Expect(os.WriteFile(docFile, []byte(rendered), 0o644)).To(Succeed())
			return
		}

		committed, err := os.ReadFile(docFile)
		Expect(err).NotTo(HaveOccurred(),
			"docs/user/ROLES_AND_CAPABILITIES.md must exist; run 'make docs-roles-matrix' to generate it")

		Expect(string(committed)).To(Equal(rendered),
			"docs/user/ROLES_AND_CAPABILITIES.md is out of date with the production tool registry; "+
				"run 'make docs-roles-matrix' and commit the result")
	})

	It("UT-INFRA-RBAC-003: the catalog and the production registry cover exactly the same tools", func() {
		// RenderRolesCapabilityMatrix fails loudly on any mismatch in
		// either direction; render it to exercise both checks.
		_, err := RenderRolesCapabilityMatrix(registry)
		Expect(err).NotTo(HaveOccurred(),
			"catalog/registry drift: %s\nregistry tools: %v", err, sortedRegistryNames(registry))

		// Anti-vacuity: every focus-area entry names a real production
		// tool with a non-empty action, and the areas partition the
		// registry exactly (RenderRolesCapabilityMatrix enforces the
		// partition; sizes must also agree).
		catalogSize := 0
		for _, area := range FocusAreaCatalog {
			Expect(area.Name).NotTo(BeEmpty())
			Expect(area.Description).NotTo(BeEmpty(), "focus area %s must describe what it grants", area.Name)
			Expect(area.Tools).NotTo(BeEmpty(), "focus area %s grants no tools", area.Name)
			for _, entry := range area.Tools {
				Expect(entry.Action).NotTo(BeEmpty(), "catalog entry %s must describe a user action", entry.Tool)
				catalogSize++
			}
		}
		internalCount := 0
		for name := range internalTools {
			Expect(registry).To(HaveKey(name),
				"internal tool %s is no longer registered; remove it from internalTools", name)
			internalCount++
		}
		Expect(registry).To(HaveLen(catalogSize+internalCount),
			"production registry must equal the grantable catalog plus the internal tools; registry tools: %v", sortedRegistryNames(registry))
		for _, area := range FocusAreaCatalog {
			for _, entry := range area.Tools {
				Expect(internalTools).NotTo(HaveKey(entry.Tool),
					"internal tool %s must not appear in grantable focus area %s", entry.Tool, area.Name)
			}
		}
	})

	It("UT-INFRA-RBAC-003: test-fixture persona tools all exist in the production registry", func() {
		// The persona contract is a test fixture; it must never grant a
		// tool the production registries do not serve (a fixture
		// drifting ahead of production would produce tests that pass
		// against capabilities users cannot actually be granted).
		personas, err := infrastructure.LoadPersonaTools()
		Expect(err).NotTo(HaveOccurred())
		for persona, tools := range personas {
			for _, tool := range tools {
				Expect(registry).To(HaveKey(tool),
					"persona fixture %s grants tool %s which no production surface registers", persona, tool)
			}
		}
	})
})

// projectRoot locates the repository root by walking up from the working
// directory to the go.mod file.
func projectRoot() string {
	dir, err := os.Getwd()
	if err != nil {
		return ""
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}
