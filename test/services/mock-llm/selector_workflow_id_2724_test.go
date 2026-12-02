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
package mockllm_test

import (
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/test/services/mock-llm/config"
)

// Issue #2724: validateScenarioSelector accepted selectors with an empty
// workflow_id. A consumer whose catalog lookup failed (kubernaut-console's
// live-E2E lane) generates `workflow_id: ""`, which mock-llm accepted at
// startup; the empty ID then either leaked into get_workflow arguments
// verbatim or made analysisJSON omit selected_workflow from the submit
// payload — failing trusted-catalog verification
// (pkg/shared/workflowidentity/verify.go) or KA's selection gate at request
// time with a far less actionable symptom. These specs prove the
// misconfiguration is now a ConfigMap-load error instead.
//
// BR-MOCK-033 / BR-MOCK-071 (YAML scenario loader with validation and clear
// error messages), BR-TESTING-001 (mock-llm fidelity for consumer e2e lanes).
// Control objectives: FedRAMP SI-10 (input validation at the configuration
// load boundary); the selectors that legitimately omit workflow_id
// (investigation-phase, kubectl, RCA-only shapes) MUST keep loading so the
// rule cannot regress the existing fixture surface.
var _ = Describe("Scenario selector workflow_id validation (issue #2724)", func() {

	writeOverrides := func(content string) string {
		path := filepath.Join(GinkgoT().TempDir(), "overrides.yaml")
		Expect(os.WriteFile(path, []byte(content), 0644)).To(Succeed())
		return path
	}

	Describe("UT-MOCK-2724-001: explicit empty workflow_id is rejected at load time", func() {
		DescribeTable("selectors with an explicitly empty workflow_id fail ConfigMap load",
			func(workflowIDLiteral string) {
				yamlContent := `
scenario_selectors:
  - name: "console_generated_selector"
    caller: "ka"
    phase: "workflow_selection"
    signal_patterns: ["KubeStatefulSetReplicasMismatch"]
    workflow_id: ` + workflowIDLiteral + `
    root_cause: "StatefulSet replicas field exceeds available ready pods"
    tool_call:
      name: "list_available_actions"
`
				_, err := config.LoadYAMLOverrides(writeOverrides(yamlContent))
				Expect(err).To(MatchError(ContainSubstring("console_generated_selector")))
				Expect(err).To(MatchError(ContainSubstring("workflow_id")))
			},
			Entry("UT-MOCK-2724-001-001: quoted empty string (failed catalog lookup shape)", `""`),
			Entry("UT-MOCK-2724-001-002: bare null value", ``),
			Entry("UT-MOCK-2724-001-003: whitespace-only value", `"  "`),
		)
	})

	Describe("UT-MOCK-2724-002: workflow_selection phase requires a non-empty workflow_id", func() {
		It("UT-MOCK-2724-002-001: rejects a workflow_selection selector that omits workflow_id entirely", func() {
			yamlContent := `
scenario_selectors:
  - name: "selection_without_id"
    caller: "ka"
    phase: "workflow_selection"
    signal_patterns: ["KubeStatefulSetReplicasMismatch"]
    root_cause: "StatefulSet replicas field exceeds available ready pods"
    tool_call:
      name: "list_available_actions"
`
			_, err := config.LoadYAMLOverrides(writeOverrides(yamlContent))
			Expect(err).To(MatchError(ContainSubstring("selection_without_id")))
			Expect(err).To(MatchError(ContainSubstring("workflow_id")))
		})

		It("UT-MOCK-2724-002-002: accepts a workflow_selection selector with a resolved workflow_id", func() {
			yamlContent := `
scenario_selectors:
  - name: "statefulset_replicas_mismatch"
    caller: "ka"
    phase: "workflow_selection"
    signal_patterns: ["KubeStatefulSetReplicasMismatch"]
    workflow_id: "scale-statefulset-uuid"
    root_cause: "StatefulSet replicas field exceeds available ready pods"
    tool_call:
      name: "list_available_actions"
`
			overrides, err := config.LoadYAMLOverrides(writeOverrides(yamlContent))
			Expect(err).NotTo(HaveOccurred())
			Expect(overrides.ScenarioSelectors).To(HaveLen(1))
			Expect(overrides.ScenarioSelectors[0].WorkflowID).To(Equal("scale-statefulset-uuid"))
		})
	})

	Describe("UT-MOCK-2724-003: selectors that do not select a workflow keep loading without workflow_id", func() {
		DescribeTable("ID-less selectors outside the workflow-selection phase remain valid",
			func(yamlContent string) {
				overrides, err := config.LoadYAMLOverrides(writeOverrides(yamlContent))
				Expect(err).NotTo(HaveOccurred())
				Expect(overrides.ScenarioSelectors).To(HaveLen(1))
				Expect(overrides.ScenarioSelectors[0].WorkflowID).To(BeEmpty())
			},
			Entry("UT-MOCK-2724-003-001: minimal keyword selector (issue #2732 minimal shape)", `
scenario_selectors:
  - name: "minimal_selector"
    keywords: ["minimal trigger"]
    tool_call:
      name: "some_tool"
`),
			Entry("UT-MOCK-2724-003-002: investigation-phase kubernaut_investigate shape (AF E2E fixture)", `
scenario_selectors:
  - name: "af_investigate"
    caller: "af"
    phase: "investigation"
    keywords: ["start investigation"]
    match_last_only: true
    tool_call:
      name: "kubernaut_investigate"
      arguments:
        namespace: "af-investigate-e2e"
        name: "af-investigate-target"
        kind: "Pod"
`),
			Entry("UT-MOCK-2724-003-003: RCA-only submit_result shape (issue #1407 no-RCA contract)", `
scenario_selectors:
  - name: "af_progressive_no_rca"
    signal_patterns: ["AFProgressiveGrounding"]
    caller: "ka"
    phase: "rca"
    tool_call:
      name: "submit_result"
`),
		)
	})

	Describe("UT-MOCK-2724-004: deprecated keyword_scenarios alias receives the same validation", func() {
		It("UT-MOCK-2724-004-001: rejects an explicit empty workflow_id in keyword_scenarios", func() {
			yamlContent := `
keyword_scenarios:
  - name: "legacy_empty_id"
    keywords: ["legacy trigger"]
    workflow_id: ""
    tool_call:
      name: "some_tool"
`
			_, err := config.LoadYAMLOverrides(writeOverrides(yamlContent))
			Expect(err).To(MatchError(ContainSubstring("legacy_empty_id")))
			Expect(err).To(MatchError(ContainSubstring("workflow_id")))
		})
	})

	Describe("UT-MOCK-2724-005: YAML anchors and merge keys cannot hide an empty workflow_id", func() {
		It("UT-MOCK-2724-005-001: rejects an empty workflow_id merged in through a single anchor", func() {
			yamlContent := `
scenario_selectors:
  - name: "merged_empty_id"
    keywords: ["merged trigger"]
    tool_call:
      name: "some_tool"
    <<: &base
      workflow_id: ""
`
			_, err := config.LoadYAMLOverrides(writeOverrides(yamlContent))
			Expect(err).To(MatchError(ContainSubstring("merged_empty_id")))
			Expect(err).To(MatchError(ContainSubstring("workflow_id")))
		})

		It("UT-MOCK-2724-005-002: rejects an empty workflow_id merged in through a merge sequence", func() {
			// The anchor must be defined at the top level so the merge
			// reference resolves against the same document node graph.
			yamlContent := `
empty_id_anchor: &empty_id_anchor
  workflow_id: ""
scenario_selectors:
  - name: "sequence_merged_empty_id"
    keywords: ["merged trigger"]
    tool_call:
      name: "some_tool"
    <<: [*empty_id_anchor]
`
			_, err := config.LoadYAMLOverrides(writeOverrides(yamlContent))
			Expect(err).To(MatchError(ContainSubstring("sequence_merged_empty_id")))
			Expect(err).To(MatchError(ContainSubstring("workflow_id")))
		})

		It("UT-MOCK-2724-005-003: accepts a selector whose merged anchor carries a resolved workflow_id", func() {
			yamlContent := `
scenario_selectors:
  - name: "merged_valid_id"
    keywords: ["merged trigger"]
    tool_call:
      name: "some_tool"
    <<: &base
      workflow_id: "resolved-uuid"
`
			overrides, err := config.LoadYAMLOverrides(writeOverrides(yamlContent))
			Expect(err).NotTo(HaveOccurred())
			Expect(overrides.ScenarioSelectors).To(HaveLen(1))
			Expect(overrides.ScenarioSelectors[0].WorkflowID).To(Equal("resolved-uuid"))
		})
	})

	Describe("UT-MOCK-2724-006: an aliased workflow_id key cannot hide an empty value", func() {
		It("UT-MOCK-2724-006-001: rejects an explicitly empty workflow_id written through an aliased key", func() {
			yamlContent := `
id_key: &id_key workflow_id
scenario_selectors:
  - name: "aliased_empty_id"
    keywords: ["aliased trigger"]
    tool_call:
      name: "some_tool"
    ? *id_key
    : ""
`
			_, err := config.LoadYAMLOverrides(writeOverrides(yamlContent))
			Expect(err).To(MatchError(ContainSubstring("aliased_empty_id")))
			Expect(err).To(MatchError(ContainSubstring("workflow_id")))
		})

		It("UT-MOCK-2724-006-002: accepts a non-empty workflow_id written through an aliased key", func() {
			yamlContent := `
id_key: &id_key workflow_id
scenario_selectors:
  - name: "aliased_valid_id"
    keywords: ["aliased trigger"]
    tool_call:
      name: "some_tool"
    ? *id_key
    : "resolved-uuid"
`
			overrides, err := config.LoadYAMLOverrides(writeOverrides(yamlContent))
			Expect(err).NotTo(HaveOccurred())
			Expect(overrides.ScenarioSelectors).To(HaveLen(1))
			Expect(overrides.ScenarioSelectors[0].WorkflowID).To(Equal("resolved-uuid"))
		})
	})

	Describe("UT-MOCK-2724-007: aliased merge keys cannot loop the key scan", func() {
		It("UT-MOCK-2724-007-001: a self-referencing aliased merge key terminates and loads", func() {
			// yaml.v3 ignores aliased merge keys when decoding struct fields,
			// so the key scan must decide merge status on the original key
			// node; dereferencing first would recurse into this mapping
			// forever (CodeRabbit finding on #2747).
			yamlContent := `
merge_key: &merge_key <<
scenario_selectors:
  - &selector
    name: "recursive_selector"
    keywords: ["trigger"]
    tool_call:
      name: "some_tool"
    ? *merge_key
    : *selector
`
			overrides, err := config.LoadYAMLOverrides(writeOverrides(yamlContent))
			Expect(err).NotTo(HaveOccurred())
			Expect(overrides.ScenarioSelectors).To(HaveLen(1))
			Expect(overrides.ScenarioSelectors[0].WorkflowID).To(BeEmpty())
		})

		It("UT-MOCK-2724-007-002: a non-merge key merely tagged !!merge is not traversed as one", func() {
			// yaml.v3's isMerge requires a scalar `<<` value; a key tagged
			// !!merge but named otherwise is an ordinary (unknown) field for
			// the decoder, so following its self-referencing value as a merge
			// would recurse forever (CodeRabbit finding on #2747).
			yamlContent := `
scenario_selectors:
  - &selector
    name: "fake_merge_selector"
    keywords: ["trigger"]
    tool_call:
      name: "some_tool"
    ? !!merge ignored
    : *selector
`
			overrides, err := config.LoadYAMLOverrides(writeOverrides(yamlContent))
			Expect(err).NotTo(HaveOccurred())
			Expect(overrides.ScenarioSelectors).To(HaveLen(1))
			Expect(overrides.ScenarioSelectors[0].WorkflowID).To(BeEmpty())
		})
	})

	Describe("UT-MOCK-2724-009: a workflow_id key tagged !!merge is still the workflow_id field", func() {
		// The decoder only treats `<<` as a merge; `? !!merge workflow_id`
		// names the workflow_id field and must not be skipped as a merge
		// value traversal (CodeRabbit finding on #2747).
		It("UT-MOCK-2724-009-001: rejects an explicitly empty workflow_id written through a !!merge-tagged key", func() {
			yamlContent := `
scenario_selectors:
  - name: "merge_tagged_empty_id"
    keywords: ["trigger"]
    tool_call:
      name: "some_tool"
    ? !!merge workflow_id
    : ""
`
			_, err := config.LoadYAMLOverrides(writeOverrides(yamlContent))
			Expect(err).To(MatchError(ContainSubstring("merge_tagged_empty_id")))
			Expect(err).To(MatchError(ContainSubstring("workflow_id")))
		})

		It("UT-MOCK-2724-009-002: accepts a non-empty workflow_id written through a !!merge-tagged key", func() {
			yamlContent := `
scenario_selectors:
  - name: "merge_tagged_valid_id"
    keywords: ["trigger"]
    tool_call:
      name: "some_tool"
    ? !!merge workflow_id
    : "resolved-uuid"
`
			overrides, err := config.LoadYAMLOverrides(writeOverrides(yamlContent))
			Expect(err).NotTo(HaveOccurred())
			Expect(overrides.ScenarioSelectors).To(HaveLen(1))
			Expect(overrides.ScenarioSelectors[0].WorkflowID).To(Equal("resolved-uuid"))
		})
	})

	Describe("UT-MOCK-2724-008: binary-tagged workflow_id keys are decoded before comparison", func() {
		// yaml.v3 base64-decodes !!binary string keys before matching struct
		// fields, so presence detection must compare the decoded text
		// (CodeRabbit finding on #2747). d29ya2Zsb3dfaWQ= is "workflow_id".
		It("UT-MOCK-2724-008-001: rejects an explicitly empty workflow_id written through a binary key", func() {
			yamlContent := `
scenario_selectors:
  - name: "binary_empty_id"
    keywords: ["binary trigger"]
    tool_call:
      name: "some_tool"
    ? !!binary d29ya2Zsb3dfaWQ=
    : ""
`
			_, err := config.LoadYAMLOverrides(writeOverrides(yamlContent))
			Expect(err).To(MatchError(ContainSubstring("binary_empty_id")))
			Expect(err).To(MatchError(ContainSubstring("workflow_id")))
		})

		It("UT-MOCK-2724-008-002: accepts a non-empty workflow_id written through a binary key", func() {
			yamlContent := `
scenario_selectors:
  - name: "binary_valid_id"
    keywords: ["binary trigger"]
    tool_call:
      name: "some_tool"
    ? !!binary d29ya2Zsb3dfaWQ=
    : "resolved-uuid"
`
			overrides, err := config.LoadYAMLOverrides(writeOverrides(yamlContent))
			Expect(err).NotTo(HaveOccurred())
			Expect(overrides.ScenarioSelectors).To(HaveLen(1))
			Expect(overrides.ScenarioSelectors[0].WorkflowID).To(Equal("resolved-uuid"))
		})
	})
})
