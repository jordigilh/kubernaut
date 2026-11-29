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
	"encoding/json"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	openai "github.com/jordigilh/kubernaut/pkg/shared/types/openai"
	"github.com/jordigilh/kubernaut/test/services/mock-llm/config"
	"github.com/jordigilh/kubernaut/test/services/mock-llm/response"
	"github.com/jordigilh/kubernaut/test/services/mock-llm/scenarios"
)

// Issue #2732: YAML scenario_selectors could not author RCA typed fields, so
// selector-driven signals submitted empty root_cause_analysis payloads through
// respondWithSubmitToolCall and KA's select_workflow gate refused them with
// "RCA requires human review". These specs prove the YAML-authored fields now
// flow into MockScenarioConfig and the synthesized submit payload.
// BR-TESTING-001 (mock-llm fidelity for consumer e2e lanes).
var _ = Describe("Scenario selector RCA fields (issue #2732)", func() {

	Describe("UT-MOCK-2732-001: YAML parsing of RCA selector fields", func() {
		It("should parse root_cause, severity, contributing_factors, signal_name and force_text", func() {
			yamlContent := `
scenario_selectors:
  - name: "statefulset_replicas_mismatch"
    caller: "ka"
    phase: "workflow_selection"
    signal_patterns: ["KubeStatefulSetReplicasMismatch"]
    workflow_id: "scale-statefulset-uuid"
    signal_name: "KubeStatefulSetReplicasMismatch"
    root_cause: "StatefulSet replicas field exceeds available ready pods"
    severity: "critical"
    contributing_factors:
      - "insufficient_ready_pods"
      - "pod_startup_backoff"
    force_text: false
    tool_call:
      name: "list_available_actions"
`
			tmpFile := filepath.Join(GinkgoT().TempDir(), "overrides.yaml")
			Expect(os.WriteFile(tmpFile, []byte(yamlContent), 0644)).To(Succeed())

			overrides, err := config.LoadYAMLOverrides(tmpFile)
			Expect(err).NotTo(HaveOccurred())
			Expect(overrides.ScenarioSelectors).To(HaveLen(1))
			sel := overrides.ScenarioSelectors[0]
			Expect(sel.RootCause).To(Equal("StatefulSet replicas field exceeds available ready pods"))
			Expect(sel.Severity).To(Equal("critical"))
			Expect(sel.ContributingFactors).To(ConsistOf("insufficient_ready_pods", "pod_startup_backoff"))
			Expect(sel.SignalName).To(Equal("KubeStatefulSetReplicasMismatch"))
			Expect(sel.ForceText).NotTo(BeNil())
			Expect(*sel.ForceText).To(BeFalse())
		})

		It("should keep all new fields optional and absent by default", func() {
			yamlContent := `
scenario_selectors:
  - name: "minimal_selector"
    keywords: ["minimal trigger"]
    tool_call:
      name: "some_tool"
`
			tmpFile := filepath.Join(GinkgoT().TempDir(), "overrides.yaml")
			Expect(os.WriteFile(tmpFile, []byte(yamlContent), 0644)).To(Succeed())

			overrides, err := config.LoadYAMLOverrides(tmpFile)
			Expect(err).NotTo(HaveOccurred())
			Expect(overrides.ScenarioSelectors).To(HaveLen(1))
			Expect(overrides.ScenarioSelectors[0].RootCause).To(BeEmpty())
			Expect(overrides.ScenarioSelectors[0].Severity).To(BeEmpty())
			Expect(overrides.ScenarioSelectors[0].ContributingFactors).To(BeEmpty())
			Expect(overrides.ScenarioSelectors[0].SignalName).To(BeEmpty())
			Expect(overrides.ScenarioSelectors[0].ForceText).To(BeNil())
		})

		Describe("UT-MOCK-2732-004: severity validation matches the alert severity enum", func() {
			DescribeTable("severity values are validated at load time",
				func(severity string, valid bool) {
					yamlContent := `
scenario_selectors:
  - name: "severity_probe"
    keywords: ["probe"]
    severity: "` + severity + `"
    tool_call:
      name: "some_tool"
`
					tmpFile := filepath.Join(GinkgoT().TempDir(), "overrides.yaml")
					Expect(os.WriteFile(tmpFile, []byte(yamlContent), 0644)).To(Succeed())

					_, err := config.LoadYAMLOverrides(tmpFile)
					if valid {
						Expect(err).NotTo(HaveOccurred())
					} else {
						Expect(err).To(MatchError("scenario selector severity must be one of: critical, high, warning, info"))
					}
				},
				Entry("critical is valid", "critical", true),
				Entry("high is valid", "high", true),
				Entry("warning is valid", "warning", true),
				Entry("info is valid", "info", true),
				Entry("uppercase is normalized and valid", "Critical", true),
				Entry("empty means unset and is valid", "", true),
				Entry("unknown value is rejected", "catastrophic", false),
				Entry("wildcard is rejected", "*", false),
			)
		})
	})

	Describe("UT-MOCK-2732-002: registry wiring of RCA selector fields", func() {
		It("should carry authored RCA fields into the scenario config", func() {
			registry := scenarios.DefaultRegistryFull(&config.Overrides{
				ScenarioSelectors: []config.ScenarioSelectorOverride{{
					Name:                "statefulset_replicas_mismatch",
					Caller:              "ka",
					Phase:               "workflow_selection",
					SignalPatterns:      []string{"KubeStatefulSetReplicasMismatch"},
					WorkflowID:          "scale-statefulset-uuid",
					SignalName:          "KubeStatefulSetReplicasMismatch",
					RootCause:           "StatefulSet replicas field exceeds available ready pods",
					Severity:            "critical",
					ContributingFactors: []string{"insufficient_ready_pods", "pod_startup_backoff"},
					ToolCall:            config.ToolCallOverride{Name: "list_available_actions"},
				}},
			}, "")

			result := registry.Detect(&scenarios.DetectionContext{
				Content: `{"signal_name":"KubeStatefulSetReplicasMismatch"}`,
				Caller:  scenarios.CallerKA,
				Phase:   scenarios.PhaseWorkflowSelection,
			})
			Expect(result).NotTo(BeNil())
			Expect(result.Scenario.Name()).To(Equal("statefulset_replicas_mismatch"))

			scenarioWithCfg, ok := result.Scenario.(scenarios.ScenarioWithConfig)
			Expect(ok).To(BeTrue())
			cfg := scenarioWithCfg.Config()
			Expect(cfg.RootCause).To(Equal("StatefulSet replicas field exceeds available ready pods"))
			Expect(cfg.Severity).To(Equal("critical"))
			Expect(cfg.Contributing).To(ConsistOf("insufficient_ready_pods", "pod_startup_backoff"))
			Expect(cfg.SignalName).To(Equal("KubeStatefulSetReplicasMismatch"))
		})

		Describe("UT-MOCK-2732-003: force_text override preserves the pinned-tool-call default", func() {
			DescribeTable("force_text values flow into the scenario config",
				func(forceText *bool, expected bool) {
					registry := scenarios.DefaultRegistryWithOverrides(&config.Overrides{
						ScenarioSelectors: []config.ScenarioSelectorOverride{{
							Name:      "force_text_probe",
							Keywords:  []string{"force text probe"},
							ForceText: forceText,
							ToolCall:  config.ToolCallOverride{Name: "some_tool"},
						}},
					})

					result := registry.Detect(&scenarios.DetectionContext{
						Content: "force text probe",
						AllText: "force text probe",
					})
					scenarioWithCfg := result.Scenario.(scenarios.ScenarioWithConfig)
					cfg := scenarioWithCfg.Config()
					Expect(cfg.ForceText).NotTo(BeNil())
					Expect(*cfg.ForceText).To(Equal(expected))
				},
				Entry("nil keeps the pinned default (tool calls)", nil, false),
				Entry("explicit true is honored", scenarios.BoolPtr(true), true),
				Entry("explicit false is preserved", scenarios.BoolPtr(false), false),
			)
		})
	})

	Describe("UT-MOCK-2732-005: submit payload synthesis from selector-authored RCA fields", func() {
		It("should emit a complete root_cause_analysis through the submit tool call", func() {
			// This mirrors what respondWithSubmitToolCall produces for a
			// selector-driven final submit: BuildToolCallResponse over the
			// scenario config, with ToolCallArgs nil-ed by the handler.
			cfg := scenarios.MockScenarioConfig{
				ScenarioName: "statefulset_replicas_mismatch",
				WorkflowID:   "scale-statefulset-uuid",
				SignalName:   "KubeStatefulSetReplicasMismatch",
				RootCause:    "StatefulSet replicas field exceeds available ready pods",
				Severity:     "critical",
				Contributing: []string{"insufficient_ready_pods", "pod_startup_backoff"},
			}

			resp := response.BuildToolCallResponse("test-model", openai.ToolSubmitResultWithWorkflow, cfg)
			Expect(resp.Choices).To(HaveLen(1))
			Expect(resp.Choices[0].Message.ToolCalls).To(HaveLen(1))

			var payload map[string]interface{}
			Expect(json.Unmarshal([]byte(resp.Choices[0].Message.ToolCalls[0].Function.Arguments), &payload)).To(Succeed())

			rca, ok := payload["root_cause_analysis"].(map[string]interface{})
			Expect(ok).To(BeTrue())
			Expect(rca["summary"]).To(Equal("StatefulSet replicas field exceeds available ready pods"))
			Expect(rca["severity"]).To(Equal("critical"))
			Expect(rca["signal_name"]).To(Equal("KubeStatefulSetReplicasMismatch"))
			// Authored factors must appear, not the traffic_spike fallback.
			Expect(rca["contributing_factors"]).To(ConsistOf("insufficient_ready_pods", "pod_startup_backoff"))

			selected, ok := payload["selected_workflow"].(map[string]interface{})
			Expect(ok).To(BeTrue())
			Expect(selected["workflow_id"]).To(Equal("scale-statefulset-uuid"))
		})

		It("should fall back to the default contributing factors when none are authored", func() {
			cfg := scenarios.MockScenarioConfig{
				ScenarioName: "selector_without_factors",
				RootCause:    "some root cause",
				Severity:     "warning",
			}

			resp := response.BuildToolCallResponse("test-model", openai.ToolSubmitResultWithWorkflow, cfg)
			var payload map[string]interface{}
			Expect(json.Unmarshal([]byte(resp.Choices[0].Message.ToolCalls[0].Function.Arguments), &payload)).To(Succeed())
			rca := payload["root_cause_analysis"].(map[string]interface{})
			Expect(rca["contributing_factors"]).To(ConsistOf("traffic_spike", "resource_limits"))
		})
	})
})
