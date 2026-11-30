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
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	openai "github.com/jordigilh/kubernaut/pkg/shared/types/openai"
	"github.com/jordigilh/kubernaut/test/services/mock-llm/config"
	"github.com/jordigilh/kubernaut/test/services/mock-llm/handlers"
	"github.com/jordigilh/kubernaut/test/services/mock-llm/scenarios"
	"gopkg.in/yaml.v3"
)

// Issue #2732 wiring proof: a selector-authored RCA must survive the full
// production dispatch path (registry detection -> scripted tool call turn ->
// respondWithSubmitToolCall) so the final submit_result_with_workflow payload
// carries a complete root_cause_analysis instead of an empty one, and the
// scripted ToolCallArgs must NOT leak into the submit payload.
// BR-TESTING-001.
var _ = Describe("Selector RCA submit wiring (issue #2732)", func() {

	// manifestKindConfigMap avoids a third "ConfigMap" string literal in this
	// package (goconst): two more live in apifrontend_structured_decision_selector_test.go.
	const manifestKindConfigMap = "ConfigMap"

	// configMapScenarioConfig extracts the mock-LLM scenario YAML embedded in
	// the e2e ConfigMap manifest.
	configMapScenarioConfig := func(manifest []byte) string {
		decoder := yaml.NewDecoder(bytes.NewReader(manifest))
		for {
			var document struct {
				Kind string            `yaml:"kind"`
				Data map[string]string `yaml:"data"`
			}
			err := decoder.Decode(&document)
			if errors.Is(err, io.EOF) {
				break
			}
			Expect(err).NotTo(HaveOccurred())
			if document.Kind == manifestKindConfigMap {
				return document.Data["config.yaml"]
			}
		}
		return ""
	}

	writeTempScenarioConfig := func(scenarioConfig string) string {
		path := filepath.Join(GinkgoT().TempDir(), "mock-llm-e2e.yaml")
		Expect(os.WriteFile(path, []byte(scenarioConfig), 0644)).To(Succeed())
		return path
	}

	selectorRCAOverrides := func() *config.Overrides {
		return &config.Overrides{
			ScenarioSelectors: []config.ScenarioSelectorOverride{{
				Name:                "ka_selector_rca_wiring",
				Keywords:            []string{"selector rca wiring probe"},
				WorkflowID:          "scale-statefulset-uuid",
				SignalName:          "KubeStatefulSetReplicasMismatch",
				RootCause:           "StatefulSet replicas field exceeds available ready pods",
				Severity:            "critical",
				ContributingFactors: []string{"insufficient_ready_pods", "pod_startup_backoff"},
				ToolCall: config.ToolCallOverride{
					Name:      "list_available_actions",
					Arguments: map[string]interface{}{"limit": 25},
				},
			}},
		}
	}

	// Only the split submit tool is advertised: the scripted pre-DAG call is
	// returned regardless of advertisement, and keeping list_available_actions
	// out of the tools list avoids routing turn 2 into the three-step
	// discovery planner, so the final submit goes through
	// respondWithSubmitToolCall as in KA's investigator loop.
	rcaProbeTools := []openai.Tool{
		{Type: "function", Function: openai.ToolDefinition{Name: openai.ToolSubmitResultWithWorkflow}},
	}

	It("IT-MOCK-2732-009: serves a complete RCA through the submit tool call, without scripted-args leakage", func() {
		registry := scenarios.DefaultRegistryWithOverrides(selectorRCAOverrides())
		server := httptest.NewServer(handlers.NewRouter(registry, false, config.ModeFull))
		defer server.Close()

		prompt := "please run the selector rca wiring probe"
		messages := []openai.Message{{Role: "user", Content: &prompt}}

		// Turn 1: the selector's scripted pre-DAG tool call is returned.
		first := postOpenAI(server.URL, openai.ChatCompletionRequest{Model: "mock-model", Messages: messages, Tools: rcaProbeTools})
		Expect(first.Choices).To(HaveLen(1))
		Expect(first.Choices[0].Message.ToolCalls).To(HaveLen(1))
		Expect(first.Choices[0].Message.ToolCalls[0].Function.Name).To(Equal("list_available_actions"))

		// Turn 2: after the tool result, the final submit is synthesized from
		// the scenario's RCA typed fields, not the scripted ToolCallArgs.
		messages = append(messages, first.Choices[0].Message)
		toolContent := `{"actions":[]}`
		messages = append(messages, openai.Message{
			Role:       "tool",
			ToolCallID: first.Choices[0].Message.ToolCalls[0].ID,
			Content:    &toolContent,
		})

		second := postOpenAI(server.URL, openai.ChatCompletionRequest{Model: "mock-model", Messages: messages, Tools: rcaProbeTools})
		Expect(second.Choices).To(HaveLen(1))
		Expect(second.Choices[0].Message.ToolCalls).To(HaveLen(1))
		Expect(second.Choices[0].Message.ToolCalls[0].Function.Name).To(Equal(openai.ToolSubmitResultWithWorkflow))

		var payload map[string]interface{}
		Expect(json.Unmarshal([]byte(second.Choices[0].Message.ToolCalls[0].Function.Arguments), &payload)).To(Succeed())

		rca, ok := payload["root_cause_analysis"].(map[string]interface{})
		Expect(ok).To(BeTrue())
		Expect(rca["summary"]).To(Equal("StatefulSet replicas field exceeds available ready pods"))
		Expect(rca["severity"]).To(Equal("critical"))
		Expect(rca["signal_name"]).To(Equal("KubeStatefulSetReplicasMismatch"))
		Expect(rca["contributing_factors"]).To(ConsistOf("insufficient_ready_pods", "pod_startup_backoff"))

		selected, ok := payload["selected_workflow"].(map[string]interface{})
		Expect(ok).To(BeTrue())
		Expect(selected["workflow_id"]).To(Equal("scale-statefulset-uuid"))

		// The scripted ToolCallArgs ({"limit":25}) must not leak into the submit payload.
		Expect(payload).NotTo(HaveKey("limit"))
	})

	It("IT-MOCK-2732-010: the e2e ConfigMap fixture parses and carries the RCA selector", func() {
		manifest, err := os.ReadFile("../../../test/fixtures/kubernetes/apifrontend/e2e/mock-llm.yaml")
		Expect(err).NotTo(HaveOccurred())

		scenarioConfig := configMapScenarioConfig(manifest)
		Expect(scenarioConfig).NotTo(BeEmpty())

		configPath := writeTempScenarioConfig(scenarioConfig)
		overrides, err := config.LoadYAMLOverrides(configPath)
		Expect(err).NotTo(HaveOccurred())

		var selector *config.ScenarioSelectorOverride
		for i := range overrides.ScenarioSelectors {
			if overrides.ScenarioSelectors[i].Name == "ka_selector_rca_2732" {
				selector = &overrides.ScenarioSelectors[i]
				break
			}
		}
		Expect(selector).NotTo(BeNil(), "the e2e fixture must document the #2732 RCA selector fields")
		Expect(selector.RootCause).To(Equal("StatefulSet replicas field exceeds available ready pods"))
		Expect(selector.Severity).To(Equal("critical"))
		Expect(selector.SignalName).To(Equal("KubeStatefulSetReplicasMismatch"))
		Expect(selector.ContributingFactors).To(ConsistOf("insufficient_ready_pods", "pod_startup_backoff"))
	})
})
