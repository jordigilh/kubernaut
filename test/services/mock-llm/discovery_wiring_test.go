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
	"net/http"
	"net/http/httptest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	openai "github.com/jordigilh/kubernaut/pkg/shared/types/openai"
	"github.com/jordigilh/kubernaut/test/services/mock-llm/config"
	"github.com/jordigilh/kubernaut/test/services/mock-llm/conversation"
	"github.com/jordigilh/kubernaut/test/services/mock-llm/handlers"
	"github.com/jordigilh/kubernaut/test/services/mock-llm/response"
	"github.com/jordigilh/kubernaut/test/services/mock-llm/scenarios"
)

var _ = Describe("Mock LLM discovery planner wiring", func() {
	It("IT-MOCK-2442-011: routes OpenAI discovery by workflow membership", func() {
		registry := scenarios.DefaultRegistry()
		scenario, ok := registry.Get("oomkilled")
		Expect(ok).To(BeTrue())
		configured, ok := scenario.(scenarios.ScenarioWithConfig)
		Expect(ok).To(BeTrue())
		expectedWorkflowID := configured.Config().WorkflowID

		testServer := httptest.NewServer(handlers.NewRouter(registry, false, config.ModeFull))
		defer testServer.Close()

		messages := []openai.Message{{Role: "user", Content: stringPtr("Signal Name: OOMKilled\nNamespace: production")}}
		tools := openAIDiscoveryTools()

		first := postOpenAI(testServer.URL, openai.ChatCompletionRequest{Model: "mock", Messages: messages, Tools: tools})
		Expect(first.Choices[0].Message.ToolCalls[0].Function.Name).To(Equal(openai.ToolListAvailableActions))
		appendOpenAIToolResult(&messages, first, `{"actions":[]}`)

		second := postOpenAI(testServer.URL, openai.ChatCompletionRequest{Model: "mock", Messages: messages, Tools: tools})
		Expect(second.Choices[0].Message.ToolCalls[0].Function.Name).To(Equal(openai.ToolListWorkflows))
		appendOpenAIToolResult(&messages, second, `{"workflows":[{"workflow_id":"`+expectedWorkflowID+`"}]}`)

		third := postOpenAI(testServer.URL, openai.ChatCompletionRequest{Model: "mock", Messages: messages, Tools: tools})
		Expect(third.Choices[0].Message.ToolCalls[0].Function.Name).To(Equal(openai.ToolGetWorkflow))
		Expect(third.Choices[0].Message.ToolCalls[0].Function.Arguments).To(ContainSubstring(expectedWorkflowID))
	})

	It("IT-MOCK-2442-012: routes Gemini discovery by workflow membership", func() {
		registry := scenarios.DefaultRegistry()
		scenario, ok := registry.Get("oomkilled")
		Expect(ok).To(BeTrue())
		configured, ok := scenario.(scenarios.ScenarioWithConfig)
		Expect(ok).To(BeTrue())
		expectedWorkflowID := configured.Config().WorkflowID

		testServer := httptest.NewServer(handlers.NewRouter(registry, false, config.ModeFull))
		defer testServer.Close()

		contents := []response.GeminiContent{{Role: "user", Parts: []response.GeminiPart{{Text: "Signal Name: OOMKilled\nNamespace: production"}}}}
		tools := geminiDiscoveryTools()

		first := postGemini(testServer.URL, response.GeminiRequest{Contents: contents, Tools: tools})
		Expect(first.Candidates[0].Content.Parts[0].FunctionCall.Name).To(Equal(openai.ToolListAvailableActions))
		appendGeminiFunctionResult(&contents, first, openai.ToolListAvailableActions, map[string]interface{}{"actions": []interface{}{}})

		second := postGemini(testServer.URL, response.GeminiRequest{Contents: contents, Tools: tools})
		Expect(second.Candidates[0].Content.Parts[0].FunctionCall.Name).To(Equal(openai.ToolListWorkflows))
		appendGeminiFunctionResult(&contents, second, openai.ToolListWorkflows, map[string]interface{}{"workflows": []interface{}{map[string]interface{}{"workflow_id": expectedWorkflowID}}})

		third := postGemini(testServer.URL, response.GeminiRequest{Contents: contents, Tools: tools})
		Expect(third.Candidates[0].Content.Parts[0].FunctionCall.Name).To(Equal(openai.ToolGetWorkflow))
		Expect(third.Candidates[0].Content.Parts[0].FunctionCall.Args).To(HaveKeyWithValue("workflow_id", expectedWorkflowID))
	})

	It("IT-MOCK-2442-015: global force-text does not suppress advertised discovery", func() {
		testServer := httptest.NewServer(handlers.NewRouter(scenarios.DefaultRegistry(), true, config.ModeFull))
		defer testServer.Close()

		result := postOpenAI(testServer.URL, openai.ChatCompletionRequest{
			Model:    "mock",
			Messages: []openai.Message{{Role: "user", Content: stringPtr("an unclassified alert")}},
			Tools:    openAIDiscoveryTools(),
		})

		Expect(result.Choices[0].Message.ToolCalls[0].Function.Name).To(Equal(openai.ToolListAvailableActions))
	})

	It("IT-MOCK-2442-013: OpenAI refuses an undiscovered workflow", func() {
		testServer := httptest.NewServer(handlers.NewRouter(scenarios.DefaultRegistry(), false, config.ModeFull))
		defer testServer.Close()

		messages := []openai.Message{{Role: "user", Content: stringPtr("Signal Name: OOMKilled")}}
		tools := openAIDiscoveryTools()
		first := postOpenAI(testServer.URL, openai.ChatCompletionRequest{Model: "mock", Messages: messages, Tools: tools})
		appendOpenAIToolResult(&messages, first, `{"actions":[]}`)
		second := postOpenAI(testServer.URL, openai.ChatCompletionRequest{Model: "mock", Messages: messages, Tools: tools})
		appendOpenAIToolResult(&messages, second, `{"workflows":[{"workflow_id":"other-workflow"}]}`)

		third := postOpenAI(testServer.URL, openai.ChatCompletionRequest{Model: "mock", Messages: messages, Tools: tools})
		Expect(third.Choices[0].Message.ToolCalls).To(BeEmpty())
		Expect(third.Choices[0].Message.Content).NotTo(BeNil())
		Expect(*third.Choices[0].Message.Content).NotTo(ContainSubstring("selected_workflow"))
	})

	It("IT-MOCK-2442-014: Gemini refuses an undiscovered workflow", func() {
		testServer := httptest.NewServer(handlers.NewRouter(scenarios.DefaultRegistry(), false, config.ModeFull))
		defer testServer.Close()

		contents := []response.GeminiContent{{Role: "user", Parts: []response.GeminiPart{{Text: "Signal Name: OOMKilled"}}}}
		tools := geminiDiscoveryTools()
		first := postGemini(testServer.URL, response.GeminiRequest{Contents: contents, Tools: tools})
		appendGeminiFunctionResult(&contents, first, openai.ToolListAvailableActions, map[string]interface{}{"actions": []interface{}{}})
		second := postGemini(testServer.URL, response.GeminiRequest{Contents: contents, Tools: tools})
		appendGeminiFunctionResult(&contents, second, openai.ToolListWorkflows, map[string]interface{}{"workflows": []interface{}{map[string]interface{}{"workflow_id": "other-workflow"}}})

		third := postGemini(testServer.URL, response.GeminiRequest{Contents: contents, Tools: tools})
		Expect(third.Candidates[0].Content.Parts[0].FunctionCall).To(BeNil())
		Expect(third.Candidates[0].Content.Parts[0].Text).NotTo(BeEmpty())
		Expect(third.Candidates[0].Content.Parts[0].Text).NotTo(ContainSubstring("selected_workflow"))
	})

	It("IT-MOCK-2442-021: OpenAI completes discovery after a parallel non-discovery result", func() {
		registry := scenarios.DefaultRegistry()
		scenario, ok := registry.Get("oomkilled")
		Expect(ok).To(BeTrue())
		configured, ok := scenario.(scenarios.ScenarioWithConfig)
		Expect(ok).To(BeTrue())
		expectedWorkflowID := configured.Config().WorkflowID

		testServer := httptest.NewServer(handlers.NewRouter(registry, false, config.ModeFull))
		defer testServer.Close()

		messages := []openai.Message{{Role: "user", Content: stringPtr("Signal Name: OOMKilled")}}
		tools := append(openAIDiscoveryTools(), openai.Tool{Type: "function", Function: openai.ToolDefinition{Name: "kubectl_logs"}})

		first := postOpenAI(testServer.URL, openai.ChatCompletionRequest{Model: "mock", Messages: messages, Tools: tools})
		appendOpenAIToolResult(&messages, first, `{"actions":[]}`)
		second := postOpenAI(testServer.URL, openai.ChatCompletionRequest{Model: "mock", Messages: messages, Tools: tools})
		appendOpenAIToolResult(&messages, second, `{"workflows":[{"workflow_id":"`+expectedWorkflowID+`"}]}`)
		third := postOpenAI(testServer.URL, openai.ChatCompletionRequest{Model: "mock", Messages: messages, Tools: tools})
		appendOpenAIToolResult(&messages, third, `{"workflow_id":"`+expectedWorkflowID+`"}`)

		messages = append(messages,
			openai.Message{Role: "assistant", ToolCalls: []openai.ToolCall{{ID: "logs-call", Function: openai.FunctionCall{Name: "kubectl_logs"}}}},
			openai.Message{Role: "tool", ToolCallID: "logs-call", Content: stringPtr(`{"logs":"ok"}`)},
		)

		final := postOpenAI(testServer.URL, openai.ChatCompletionRequest{Model: "mock", Messages: messages, Tools: tools})
		Expect(final.Choices[0].Message.ToolCalls).To(BeEmpty())
		Expect(final.Choices[0].Message.Content).NotTo(BeNil())
	})

	It("IT-MOCK-2442-022: discovery overrides cannot bypass membership planning", func() {
		registry := scenarios.DefaultRegistryWithOverrides(&config.Overrides{
			Scenarios: map[string]config.ScenarioOverride{
				"oomkilled": {
					ToolCall: &config.ToolCallOverride{Name: openai.ToolGetWorkflow},
				},
			},
		})
		testServer := httptest.NewServer(handlers.NewRouter(registry, false, config.ModeFull))
		defer testServer.Close()

		result := postOpenAI(testServer.URL, openai.ChatCompletionRequest{
			Model:    "mock",
			Messages: []openai.Message{{Role: "user", Content: stringPtr("Signal Name: OOMKilled")}},
			Tools:    openAIDiscoveryTools(),
		})

		Expect(result.Choices[0].Message.ToolCalls).To(HaveLen(1))
		Expect(result.Choices[0].Message.ToolCalls[0].Function.Name).To(Equal(openai.ToolListAvailableActions))
	})

	It("IT-MOCK-2442-024: Gemini discovery overrides cannot bypass membership planning", func() {
		registry := scenarios.DefaultRegistryWithOverrides(&config.Overrides{
			Scenarios: map[string]config.ScenarioOverride{
				"oomkilled": {
					ToolCall: &config.ToolCallOverride{Name: openai.ToolGetWorkflow},
				},
			},
		})
		testServer := httptest.NewServer(handlers.NewRouter(registry, false, config.ModeFull))
		defer testServer.Close()

		result := postGemini(testServer.URL, response.GeminiRequest{
			Contents: []response.GeminiContent{{Role: "user", Parts: []response.GeminiPart{{Text: "Signal Name: OOMKilled"}}}},
			Tools:    geminiDiscoveryTools(),
		})

		Expect(result.Candidates[0].Content.Parts[0].FunctionCall).NotTo(BeNil())
		Expect(result.Candidates[0].Content.Parts[0].FunctionCall.Name).To(Equal(openai.ToolListAvailableActions))
	})

	It("IT-MOCK-2442-026: workflow submission overrides cannot bypass membership planning", func() {
		registry := scenarios.DefaultRegistryWithOverrides(&config.Overrides{
			Scenarios: map[string]config.ScenarioOverride{
				"oomkilled": {
					ToolCall: &config.ToolCallOverride{Name: openai.ToolSubmitResultWithWorkflow},
				},
			},
		})
		testServer := httptest.NewServer(handlers.NewRouter(registry, false, config.ModeFull))
		defer testServer.Close()

		result := postOpenAI(testServer.URL, openai.ChatCompletionRequest{
			Model:    "mock",
			Messages: []openai.Message{{Role: "user", Content: stringPtr("Signal Name: OOMKilled")}},
			Tools:    openAIDiscoveryToolsWithSubmit(),
		})

		Expect(result.Choices[0].Message.ToolCalls).To(HaveLen(1))
		Expect(result.Choices[0].Message.ToolCalls[0].Function.Name).To(Equal(openai.ToolListAvailableActions))
	})

	It("IT-MOCK-2442-027 [BR-MOCK-012, AC-4, AC-6, ASVS V4.1.3/V4.1.5]: OpenAI fails closed on an undeclared discovery tool", func() {
		registry := scenarios.NewRegistry()
		registry.Register(&configuredTestScenario{config: scenarios.MockScenarioConfig{
			ScenarioName: "partial-openai-discovery",
			WorkflowID:   "workflow-target",
		}})
		testServer := httptest.NewServer(handlers.NewRouter(registry, false, config.ModeFull))
		defer testServer.Close()

		messages := []openai.Message{{Role: "user", Content: stringPtr("partial OpenAI discovery")}}
		tools := []openai.Tool{{Type: "function", Function: openai.ToolDefinition{Name: openai.ToolListAvailableActions}}}
		first := postOpenAI(testServer.URL, openai.ChatCompletionRequest{Model: "mock", Messages: messages, Tools: tools})
		Expect(first.Choices[0].Message.ToolCalls[0].Function.Name).To(Equal(openai.ToolListAvailableActions))
		appendOpenAIToolResult(&messages, first, `{}`)

		second := postOpenAI(testServer.URL, openai.ChatCompletionRequest{Model: "mock", Messages: messages, Tools: tools})
		Expect(second.Choices[0].Message.ToolCalls).To(BeEmpty())
		Expect(second.Choices[0].Message.Content).NotTo(BeNil())
	})

	It("IT-MOCK-2442-028 [BR-MOCK-012, AC-4, AC-6, ASVS V4.1.3/V4.1.5]: Gemini fails closed on an undeclared discovery tool", func() {
		registry := scenarios.NewRegistry()
		registry.Register(&configuredTestScenario{config: scenarios.MockScenarioConfig{
			ScenarioName: "partial-gemini-discovery",
			WorkflowID:   "workflow-target",
		}})
		testServer := httptest.NewServer(handlers.NewRouter(registry, false, config.ModeFull))
		defer testServer.Close()

		contents := []response.GeminiContent{{Role: "user", Parts: []response.GeminiPart{{Text: "partial Gemini discovery"}}}}
		tools := []response.GeminiToolDecl{{FunctionDeclarations: []response.GeminiFunctionDecl{{Name: openai.ToolListAvailableActions}}}}
		first := postGemini(testServer.URL, response.GeminiRequest{Contents: contents, Tools: tools})
		Expect(first.Candidates[0].Content.Parts[0].FunctionCall.Name).To(Equal(openai.ToolListAvailableActions))
		appendGeminiFunctionResult(&contents, first, openai.ToolListAvailableActions, map[string]interface{}{})

		second := postGemini(testServer.URL, response.GeminiRequest{Contents: contents, Tools: tools})
		Expect(second.Candidates[0].Content.Parts[0].FunctionCall).To(BeNil())
		Expect(second.Candidates[0].Content.Parts[0].Text).NotTo(BeEmpty())
	})

	It("IT-MOCK-2442-025: multi-tool and chained discovery overrides cannot bypass membership planning", func() {
		for _, overrideConfig := range []scenarios.MockScenarioConfig{
			{
				ScenarioName:   "multi-tool-discovery-override",
				WorkflowID:     "workflow-target",
				MultiToolCalls: []scenarios.MultiToolCallEntry{{Name: openai.ToolGetWorkflow}},
			},
			{
				ScenarioName: "chained-discovery-override",
				WorkflowID:   "workflow-target",
				NextToolCall: &scenarios.MultiToolCallEntry{Name: openai.ToolGetWorkflow},
			},
		} {
			registry := scenarios.NewRegistry()
			registry.Register(&configuredTestScenario{config: overrideConfig})
			testServer := httptest.NewServer(handlers.NewRouter(registry, false, config.ModeFull))

			messages := []openai.Message{{Role: "user", Content: stringPtr("discovery override test")}}
			first := postOpenAI(testServer.URL, openai.ChatCompletionRequest{Model: "mock", Messages: messages, Tools: openAIDiscoveryTools()})
			Expect(first.Choices[0].Message.ToolCalls[0].Function.Name).To(Equal(openai.ToolListAvailableActions))
			appendOpenAIToolResult(&messages, first, `{"actions":[]}`)

			second := postOpenAI(testServer.URL, openai.ChatCompletionRequest{Model: "mock", Messages: messages, Tools: openAIDiscoveryTools()})
			Expect(second.Choices[0].Message.ToolCalls[0].Function.Name).To(Equal(openai.ToolListWorkflows))
			testServer.Close()
		}
	})

	It("IT-MOCK-2969-001 [kubernaut#2969]: a legacy submit_result script translates to the advertised split submit on the OpenAI path", func() {
		registry := scenarios.NewRegistry()
		registry.Register(&configuredTestScenario{config: scenarios.MockScenarioConfig{
			ScenarioName: "legacy-submit-openai",
			WorkflowID:   "workflow-target",
			ToolCallName: openai.ToolSubmitResult,
		}})
		testServer := httptest.NewServer(handlers.NewRouter(registry, false, config.ModeFull))
		defer testServer.Close()

		// KubernautAgent workflow-selection shape (run 52682390733 wire
		// receipt): the request advertises the split-submit protocol, never
		// the legacy name.
		tools := []openai.Tool{
			{Type: "function", Function: openai.ToolDefinition{Name: openai.ToolListAvailableActions}},
			{Type: "function", Function: openai.ToolDefinition{Name: openai.ToolListWorkflows}},
			{Type: "function", Function: openai.ToolDefinition{Name: openai.ToolGetWorkflow}},
			{Type: "function", Function: openai.ToolDefinition{Name: "todo_write"}},
			{Type: "function", Function: openai.ToolDefinition{Name: openai.ToolSubmitResultWithWorkflow}},
			{Type: "function", Function: openai.ToolDefinition{Name: openai.ToolSubmitResultNoWorkflow}},
		}
		result := postOpenAI(testServer.URL, openai.ChatCompletionRequest{
			Model:    "mock",
			Messages: []openai.Message{{Role: "user", Content: stringPtr("workflow selection turn")}},
			Tools:    tools,
		})
		Expect(result.Choices[0].Message.ToolCalls).To(HaveLen(1))
		Expect(result.Choices[0].Message.ToolCalls[0].Function.Name).To(Equal(openai.ToolSubmitResultWithWorkflow),
			"a legacy submit_result script must never be served verbatim to a split-protocol request: KA's phase guard rejects the legacy name, the workflow selection never completes, and every console approval-gate journey renders as a missing-workflow-card timeout (kubernaut#2969, run 52682390733 wire receipt)")
	})

	It("IT-MOCK-2969-002 [kubernaut#2969]: the legacy submit_result name is preserved for requests that advertise it", func() {
		registry := scenarios.NewRegistry()
		registry.Register(&configuredTestScenario{config: scenarios.MockScenarioConfig{
			ScenarioName: "legacy-submit-investigator",
			WorkflowID:   "workflow-target",
			ToolCallName: openai.ToolSubmitResult,
		}})
		testServer := httptest.NewServer(handlers.NewRouter(registry, false, config.ModeFull))
		defer testServer.Close()

		tools := []openai.Tool{
			{Type: "function", Function: openai.ToolDefinition{Name: "kubernaut_investigate"}},
			{Type: "function", Function: openai.ToolDefinition{Name: openai.ToolSubmitResult}},
		}
		result := postOpenAI(testServer.URL, openai.ChatCompletionRequest{
			Model:    "mock",
			Messages: []openai.Message{{Role: "user", Content: stringPtr("investigator turn")}},
			Tools:    tools,
		})
		Expect(result.Choices[0].Message.ToolCalls).To(HaveLen(1))
		Expect(result.Choices[0].Message.ToolCalls[0].Function.Name).To(Equal(openai.ToolSubmitResult),
			"an investigator-phase request advertising the legacy name must keep it — translation keys strictly on the advertised split protocol")
	})

	It("IT-MOCK-2969-003 [kubernaut#2969]: a legacy submit_result script translates to the advertised split submit on the Gemini path", func() {
		registry := scenarios.NewRegistry()
		registry.Register(&configuredTestScenario{config: scenarios.MockScenarioConfig{
			ScenarioName: "legacy-submit-gemini",
			WorkflowID:   "workflow-target",
			ToolCallName: openai.ToolSubmitResult,
		}})
		testServer := httptest.NewServer(handlers.NewRouter(registry, false, config.ModeFull))
		defer testServer.Close()

		tools := []response.GeminiToolDecl{{FunctionDeclarations: []response.GeminiFunctionDecl{
			{Name: openai.ToolListAvailableActions},
			{Name: openai.ToolListWorkflows},
			{Name: openai.ToolGetWorkflow},
			{Name: openai.ToolSubmitResultWithWorkflow},
			{Name: openai.ToolSubmitResultNoWorkflow},
		}}}
		result := postGemini(testServer.URL, response.GeminiRequest{
			Contents: []response.GeminiContent{{Role: "user", Parts: []response.GeminiPart{{Text: "workflow selection turn"}}}},
			Tools:    tools,
		})
		Expect(result.Candidates[0].Content.Parts[0].FunctionCall).NotTo(BeNil())
		Expect(result.Candidates[0].Content.Parts[0].FunctionCall.Name).To(Equal(openai.ToolSubmitResultWithWorkflow),
			"the Gemini handler carries the same legacy-script translation as the OpenAI path (kubernaut#2969)")
	})

	It("IT-MOCK-2969-004 [kubernaut#2969]: a discovery-override scenario is never bypassed by the legacy-submit translation", func() {
		registry := scenarios.NewRegistry()
		registry.Register(&configuredTestScenario{config: scenarios.MockScenarioConfig{
			ScenarioName: "legacy-submit-with-discovery-override",
			WorkflowID:   "workflow-target",
			// The legacy script name AND a discovery-tool chain: the discovery
			// planner must own this conversation (IT-MOCK-2442-026 family —
			// submission overrides cannot bypass membership planning).
			ToolCallName: openai.ToolSubmitResult,
			NextToolCall: &scenarios.MultiToolCallEntry{Name: openai.ToolListWorkflows},
		}})
		testServer := httptest.NewServer(handlers.NewRouter(registry, false, config.ModeFull))
		defer testServer.Close()

		result := postOpenAI(testServer.URL, openai.ChatCompletionRequest{
			Model:    "mock",
			Messages: []openai.Message{{Role: "user", Content: stringPtr("discovery override turn")}},
			Tools:    openAIDiscoveryToolsWithSubmit(),
		})
		Expect(result.Choices[0].Message.ToolCalls).To(HaveLen(1))
		Expect(result.Choices[0].Message.ToolCalls[0].Function.Name).To(Equal(openai.ToolListAvailableActions),
			"the legacy-submit translation must carry the same !discoveryOverride guard as every sibling branch: an override scenario routes through membership planning, never a direct submit")
	})

	It("IT-MOCK-2969-005 [kubernaut#2969]: the Gemini legacy-submit translation rebuilds the payload from typed fields", func() {
		registry := scenarios.NewRegistry()
		registry.Register(&configuredTestScenario{config: scenarios.MockScenarioConfig{
			ScenarioName: "legacy-submit-gemini-payload",
			WorkflowID:   "workflow-target",
			RootCause:    "Scripted root cause",
			Severity:     "critical",
			ToolCallName: openai.ToolSubmitResult,
			// The legacy script's args carry an RCA-only payload with NO
			// selected_workflow — the translation must discard them and
			// rebuild via analysisJSON.
			ToolCallArgs: map[string]interface{}{
				"root_cause_analysis": map[string]interface{}{"summary": "Scripted root cause"},
			},
		}})
		testServer := httptest.NewServer(handlers.NewRouter(registry, false, config.ModeFull))
		defer testServer.Close()

		tools := []response.GeminiToolDecl{{FunctionDeclarations: []response.GeminiFunctionDecl{
			{Name: openai.ToolListAvailableActions},
			{Name: openai.ToolListWorkflows},
			{Name: openai.ToolGetWorkflow},
			{Name: openai.ToolSubmitResultWithWorkflow},
		}}}
		result := postGemini(testServer.URL, response.GeminiRequest{
			Contents: []response.GeminiContent{{Role: "user", Parts: []response.GeminiPart{{Text: "workflow selection turn"}}}},
			Tools:    tools,
		})
		fc := result.Candidates[0].Content.Parts[0].FunctionCall
		Expect(fc).NotTo(BeNil())
		Expect(fc.Name).To(Equal(openai.ToolSubmitResultWithWorkflow))
		argsJSON, err := json.Marshal(fc.Args)
		Expect(err).NotTo(HaveOccurred())
		Expect(argsJSON).To(ContainSubstring("selected_workflow"),
			"the Gemini translation must rebuild the split-submit payload from typed fields — the legacy scripted args carry no selected_workflow by design (run 46234907586)")
	})

	It("IT-MOCK-2969-006 [kubernaut#2969]: the Gemini legacy-submit translation also yields to a discovery-override scenario", func() {
		registry := scenarios.NewRegistry()
		registry.Register(&configuredTestScenario{config: scenarios.MockScenarioConfig{
			ScenarioName: "legacy-submit-gemini-discovery-override",
			WorkflowID:   "workflow-target",
			// The legacy script name AND a discovery-tool chain: the membership
			// planner must own this conversation, mirroring the OpenAI branch
			// (IT-MOCK-2969-004).
			ToolCallName: openai.ToolSubmitResult,
			NextToolCall: &scenarios.MultiToolCallEntry{Name: openai.ToolListWorkflows},
		}})
		testServer := httptest.NewServer(handlers.NewRouter(registry, false, config.ModeFull))
		defer testServer.Close()

		tools := []response.GeminiToolDecl{{FunctionDeclarations: []response.GeminiFunctionDecl{
			{Name: openai.ToolListAvailableActions},
			{Name: openai.ToolListWorkflows},
			{Name: openai.ToolGetWorkflow},
			{Name: openai.ToolSubmitResultWithWorkflow},
		}}}
		result := postGemini(testServer.URL, response.GeminiRequest{
			Contents: []response.GeminiContent{{Role: "user", Parts: []response.GeminiPart{{Text: "discovery override turn"}}}},
			Tools:    tools,
		})
		fc := result.Candidates[0].Content.Parts[0].FunctionCall
		Expect(fc).NotTo(BeNil())
		Expect(fc.Name).To(Equal(openai.ToolListAvailableActions),
			"removing the discoveryOverride guard from the Gemini helper must fail this cell: an override scenario routes through membership planning, never a direct submit")
	})

	It("IT-MOCK-2969-007 [kubernaut#2969]: the OpenAI legacy-submit translation fires the submit notifier", func() {
		scenario := &notifyingConfiguredTestScenario{configuredTestScenario: configuredTestScenario{config: scenarios.MockScenarioConfig{
			ScenarioName: "legacy-submit-notify",
			WorkflowID:   "workflow-target",
			ToolCallName: openai.ToolSubmitResult,
		}}}
		registry := scenarios.NewRegistry()
		registry.Register(scenario)
		testServer := httptest.NewServer(handlers.NewRouter(registry, false, config.ModeFull))
		defer testServer.Close()

		result := postOpenAI(testServer.URL, openai.ChatCompletionRequest{
			Model:    "mock",
			Messages: []openai.Message{{Role: "user", Content: stringPtr("workflow selection turn")}},
			Tools:    openAIDiscoveryToolsWithSubmit(),
		})
		Expect(result.Choices[0].Message.ToolCalls[0].Function.Name).To(Equal(openai.ToolSubmitResultWithWorkflow))
		Expect(scenario.submitSent).To(BeTrue(),
			"the translated submit must fire the scenario's MarkSubmitSent, exactly as the split path does")
	})

	It("IT-MOCK-2969-008 [kubernaut#2969]: a legacy submit script is NOT re-served on a follow-up turn with a prior tool result", func() {
		registry := scenarios.NewRegistry()
		registry.Register(&configuredTestScenario{config: scenarios.MockScenarioConfig{
			ScenarioName: "legacy-submit-followup",
			WorkflowID:   "workflow-target",
			ToolCallName: openai.ToolSubmitResult,
		}})
		testServer := httptest.NewServer(handlers.NewRouter(registry, false, config.ModeFull))
		defer testServer.Close()

		// A prior tool result in history: the translation's first-turn gate
		// must not fire — the request falls through to discovery/text.
		messages := []openai.Message{
			{Role: "user", Content: stringPtr("workflow selection turn")},
			{Role: "assistant", Content: nil, ToolCalls: []openai.ToolCall{{
				ID: "call_prev", Type: "function",
				Function: openai.FunctionCall{Name: "list_available_actions", Arguments: "{}"},
			}}},
			{Role: "tool", ToolCallID: "call_prev", Content: stringPtr(`{"actionTypes":[]}`)},
		}
		result := postOpenAI(testServer.URL, openai.ChatCompletionRequest{
			Model: "mock", Messages: messages, Tools: openAIDiscoveryToolsWithSubmit(),
		})
		for _, tc := range result.Choices[0].Message.ToolCalls {
			Expect(tc.Function.Name).NotTo(Equal(openai.ToolSubmitResultWithWorkflow),
				"a follow-up turn (prior tool result, RepeatToolCall unset) must not re-serve the translated submit")
		}
	})

	It("IT-MOCK-2969-009 [kubernaut#2969]: a repeat-tool-call scenario re-serves the translated submit on follow-up turns", func() {
		registry := scenarios.NewRegistry()
		registry.Register(&configuredTestScenario{config: scenarios.MockScenarioConfig{
			ScenarioName:   "legacy-submit-repeat",
			WorkflowID:     "workflow-target",
			ToolCallName:   openai.ToolSubmitResult,
			RepeatToolCall: true,
		}})
		testServer := httptest.NewServer(handlers.NewRouter(registry, false, config.ModeFull))
		defer testServer.Close()

		// Tool results earlier in history but a user message last:
		// repeatAllowed is RepeatToolCall && !lastMessageIsToolResult, so
		// the translation re-serves on this shape.
		messages := []openai.Message{
			{Role: "user", Content: stringPtr("workflow selection turn")},
			{Role: "assistant", Content: nil, ToolCalls: []openai.ToolCall{{
				ID: "call_prev", Type: "function",
				Function: openai.FunctionCall{Name: "list_available_actions", Arguments: "{}"},
			}}},
			{Role: "tool", ToolCallID: "call_prev", Content: stringPtr(`{"actionTypes":[]}`)},
			{Role: "user", Content: stringPtr("continue")},
		}
		result := postOpenAI(testServer.URL, openai.ChatCompletionRequest{
			Model: "mock", Messages: messages, Tools: openAIDiscoveryToolsWithSubmit(),
		})
		Expect(result.Choices[0].Message.ToolCalls[0].Function.Name).To(Equal(openai.ToolSubmitResultWithWorkflow),
			"RepeatToolCall scenarios re-serve their configured tool call when the last message is not a tool result")
	})

	It("IT-MOCK-2969-010 [kubernaut#2969]: the Gemini translation keeps the legacy name for requests advertising only submit_result", func() {
		registry := scenarios.NewRegistry()
		registry.Register(&configuredTestScenario{config: scenarios.MockScenarioConfig{
			ScenarioName: "legacy-submit-gemini-investigator",
			WorkflowID:   "workflow-target",
			ToolCallName: openai.ToolSubmitResult,
		}})
		testServer := httptest.NewServer(handlers.NewRouter(registry, false, config.ModeFull))
		defer testServer.Close()

		// Investigator-phase shape: only the legacy name is advertised.
		tools := []response.GeminiToolDecl{{FunctionDeclarations: []response.GeminiFunctionDecl{
			{Name: "kubernaut_investigate"},
			{Name: openai.ToolSubmitResult},
		}}}
		result := postGemini(testServer.URL, response.GeminiRequest{
			Contents: []response.GeminiContent{{Role: "user", Parts: []response.GeminiPart{{Text: "investigator turn"}}}},
			Tools:    tools,
		})
		fc := result.Candidates[0].Content.Parts[0].FunctionCall
		Expect(fc).NotTo(BeNil())
		Expect(fc.Name).To(Equal(openai.ToolSubmitResult),
			"dropping the geminiHasSubmitWithWorkflowTool guard must fail this cell: investigator-phase requests keep the legacy name")
	})

	It("IT-MOCK-2969-013 [kubernaut#2969]: the OpenAI translation rebuilds the payload from typed fields", func() {
		registry := scenarios.NewRegistry()
		registry.Register(&configuredTestScenario{config: scenarios.MockScenarioConfig{
			ScenarioName: "legacy-submit-openai-payload",
			WorkflowID:   "workflow-target",
			RootCause:    "Scripted root cause",
			Severity:     "critical",
			ToolCallName: openai.ToolSubmitResult,
			// The legacy script's args carry an RCA-only payload with NO
			// selected_workflow — the translation must discard them and
			// rebuild via analysisJSON (mirrors IT-MOCK-2969-005 on Gemini).
			ToolCallArgs: map[string]interface{}{
				"root_cause_analysis": map[string]interface{}{"summary": "Scripted root cause"},
			},
		}})
		testServer := httptest.NewServer(handlers.NewRouter(registry, false, config.ModeFull))
		defer testServer.Close()

		result := postOpenAI(testServer.URL, openai.ChatCompletionRequest{
			Model:    "mock",
			Messages: []openai.Message{{Role: "user", Content: stringPtr("workflow selection turn")}},
			Tools:    openAIDiscoveryToolsWithSubmit(),
		})
		tc := result.Choices[0].Message.ToolCalls[0]
		Expect(tc.Function.Name).To(Equal(openai.ToolSubmitResultWithWorkflow))
		Expect(tc.Function.Arguments).To(ContainSubstring("selected_workflow"),
			"the OpenAI translation must rebuild the split-submit payload from typed fields — the legacy scripted args carry no selected_workflow by design (run 46234907586)")
	})

	It("IT-MOCK-2969-011 [kubernaut#2969]: an empty WorkflowID translates to the no-workflow split variant (OpenAI)", func() {
		registry := scenarios.NewRegistry()
		registry.Register(&configuredTestScenario{config: scenarios.MockScenarioConfig{
			ScenarioName: "legacy-submit-no-workflow-openai",
			ToolCallName: openai.ToolSubmitResult,
		}})
		testServer := httptest.NewServer(handlers.NewRouter(registry, false, config.ModeFull))
		defer testServer.Close()

		result := postOpenAI(testServer.URL, openai.ChatCompletionRequest{
			Model:    "mock",
			Messages: []openai.Message{{Role: "user", Content: stringPtr("workflow selection turn")}},
			Tools:    openAIDiscoveryToolsWithSubmit(),
		})
		Expect(result.Choices[0].Message.ToolCalls[0].Function.Name).To(Equal(openai.ToolSubmitResultNoWorkflow),
			"a scenario with no WorkflowID must pick the no-workflow split variant")
	})

	It("IT-MOCK-2969-012 [kubernaut#2969]: an empty WorkflowID translates to the no-workflow split variant (Gemini)", func() {
		registry := scenarios.NewRegistry()
		registry.Register(&configuredTestScenario{config: scenarios.MockScenarioConfig{
			ScenarioName: "legacy-submit-no-workflow-gemini",
			ToolCallName: openai.ToolSubmitResult,
		}})
		testServer := httptest.NewServer(handlers.NewRouter(registry, false, config.ModeFull))
		defer testServer.Close()

		tools := []response.GeminiToolDecl{{FunctionDeclarations: []response.GeminiFunctionDecl{
			{Name: openai.ToolListAvailableActions},
			{Name: openai.ToolListWorkflows},
			{Name: openai.ToolGetWorkflow},
			{Name: openai.ToolSubmitResultWithWorkflow},
			{Name: openai.ToolSubmitResultNoWorkflow},
		}}}
		result := postGemini(testServer.URL, response.GeminiRequest{
			Contents: []response.GeminiContent{{Role: "user", Parts: []response.GeminiPart{{Text: "workflow selection turn"}}}},
			Tools:    tools,
		})
		fc := result.Candidates[0].Content.Parts[0].FunctionCall
		Expect(fc).NotTo(BeNil())
		Expect(fc.Name).To(Equal(openai.ToolSubmitResultNoWorkflow))
	})

	It("IT-MOCK-2969-014 [kubernaut#2969]: the Gemini translation is not re-served on a follow-up turn with a prior function response", func() {
		registry := scenarios.NewRegistry()
		registry.Register(&configuredTestScenario{config: scenarios.MockScenarioConfig{
			ScenarioName: "legacy-submit-gemini-followup",
			WorkflowID:   "workflow-target",
			ToolCallName: openai.ToolSubmitResult,
		}})
		testServer := httptest.NewServer(handlers.NewRouter(registry, false, config.ModeFull))
		defer testServer.Close()

		// A prior function response: the translation's first-turn gate must
		// not fire — the request falls through to discovery or text.
		contents := []response.GeminiContent{
			{Role: "user", Parts: []response.GeminiPart{{Text: "workflow selection turn"}}},
			{Role: "model", Parts: []response.GeminiPart{{FunctionCall: &response.GeminiFunctionCall{Name: "list_available_actions", Args: map[string]any{}}}}},
			{Role: "user", Parts: []response.GeminiPart{{FunctionResponse: &response.GeminiFunctionResp{
				Name: "list_available_actions", Response: map[string]any{"actionTypes": []any{}},
			}}}},
		}
		tools := []response.GeminiToolDecl{{FunctionDeclarations: []response.GeminiFunctionDecl{
			{Name: openai.ToolListAvailableActions},
			{Name: openai.ToolListWorkflows},
			{Name: openai.ToolGetWorkflow},
			{Name: openai.ToolSubmitResultWithWorkflow},
			{Name: openai.ToolSubmitResultNoWorkflow},
		}}}
		result := postGemini(testServer.URL, response.GeminiRequest{Contents: contents, Tools: tools})
		for _, part := range result.Candidates[0].Content.Parts {
			if part.FunctionCall != nil {
				Expect(part.FunctionCall.Name).NotTo(Equal(openai.ToolSubmitResultWithWorkflow),
					"a follow-up turn (prior function response, RepeatToolCall unset) must not re-serve the translated submit")
			}
		}
	})

	It("IT-MOCK-2969-015 [kubernaut#2969]: a repeat-tool-call Gemini scenario re-serves the translated submit when the last turn is user text", func() {
		registry := scenarios.NewRegistry()
		registry.Register(&configuredTestScenario{config: scenarios.MockScenarioConfig{
			ScenarioName:   "legacy-submit-gemini-repeat",
			WorkflowID:     "workflow-target",
			ToolCallName:   openai.ToolSubmitResult,
			RepeatToolCall: true,
		}})
		testServer := httptest.NewServer(handlers.NewRouter(registry, false, config.ModeFull))
		defer testServer.Close()

		// Function response earlier, user text last: repeatAllowed is
		// RepeatToolCall && the last turn is not a function response.
		contents := []response.GeminiContent{
			{Role: "user", Parts: []response.GeminiPart{{Text: "workflow selection turn"}}},
			{Role: "model", Parts: []response.GeminiPart{{FunctionCall: &response.GeminiFunctionCall{Name: "list_available_actions", Args: map[string]any{}}}}},
			{Role: "user", Parts: []response.GeminiPart{{FunctionResponse: &response.GeminiFunctionResp{
				Name: "list_available_actions", Response: map[string]any{"actionTypes": []any{}},
			}}}},
			{Role: "user", Parts: []response.GeminiPart{{Text: "continue"}}},
		}
		tools := []response.GeminiToolDecl{{FunctionDeclarations: []response.GeminiFunctionDecl{
			{Name: openai.ToolListAvailableActions},
			{Name: openai.ToolListWorkflows},
			{Name: openai.ToolGetWorkflow},
			{Name: openai.ToolSubmitResultWithWorkflow},
			{Name: openai.ToolSubmitResultNoWorkflow},
		}}}
		result := postGemini(testServer.URL, response.GeminiRequest{Contents: contents, Tools: tools})
		Expect(result.Candidates[0].Content.Parts[0].FunctionCall).NotTo(BeNil())
		Expect(result.Candidates[0].Content.Parts[0].FunctionCall.Name).To(Equal(openai.ToolSubmitResultWithWorkflow))
	})

	It("IT-MOCK-2442-023: explicit scenario force-text suppresses unresolved workflow submission", func() {
		forceText := true
		registry := scenarios.DefaultRegistryWithOverrides(&config.Overrides{
			Scenarios: map[string]config.ScenarioOverride{
				"oomkilled": {ForceText: &forceText},
			},
		})
		testServer := httptest.NewServer(handlers.NewRouter(registry, false, config.ModeFull))
		defer testServer.Close()

		result := postOpenAI(testServer.URL, openai.ChatCompletionRequest{
			Model:    "mock",
			Messages: []openai.Message{{Role: "user", Content: stringPtr("Signal Name: OOMKilled")}},
			Tools:    openAIDiscoveryToolsWithSubmit(),
		})

		Expect(result.Choices[0].Message.ToolCalls).To(BeEmpty())
		Expect(result.Choices[0].Message.Content).NotTo(BeNil())
	})
})

func openAIDiscoveryTools() []openai.Tool {
	return []openai.Tool{
		{Type: "function", Function: openai.ToolDefinition{Name: openai.ToolListAvailableActions}},
		{Type: "function", Function: openai.ToolDefinition{Name: openai.ToolListWorkflows}},
		{Type: "function", Function: openai.ToolDefinition{Name: openai.ToolGetWorkflow}},
	}
}

func openAIDiscoveryToolsWithSubmit() []openai.Tool {
	// The real KubernautAgent workflow-selection wire shape advertises BOTH
	// split variants (run 52682390733 wire receipt).
	return append(openAIDiscoveryTools(),
		openai.Tool{Type: "function", Function: openai.ToolDefinition{Name: openai.ToolSubmitResultWithWorkflow}},
		openai.Tool{Type: "function", Function: openai.ToolDefinition{Name: openai.ToolSubmitResultNoWorkflow}},
	)
}

func geminiDiscoveryTools() []response.GeminiToolDecl {
	return []response.GeminiToolDecl{{FunctionDeclarations: []response.GeminiFunctionDecl{
		{Name: openai.ToolListAvailableActions},
		{Name: openai.ToolListWorkflows},
		{Name: openai.ToolGetWorkflow},
	}}}
}

func postOpenAI(serverURL string, request openai.ChatCompletionRequest) openai.ChatCompletionResponse {
	body, err := json.Marshal(request)
	Expect(err).NotTo(HaveOccurred())
	responseBody, err := http.Post(serverURL+"/v1/chat/completions", "application/json", bytes.NewReader(body))
	Expect(err).NotTo(HaveOccurred())
	defer responseBody.Body.Close()
	Expect(responseBody.StatusCode).To(Equal(http.StatusOK))

	var result openai.ChatCompletionResponse
	Expect(json.NewDecoder(responseBody.Body).Decode(&result)).To(Succeed())
	return result
}

func postGemini(serverURL string, request response.GeminiRequest) response.GeminiResponse {
	body, err := json.Marshal(request)
	Expect(err).NotTo(HaveOccurred())
	responseBody, err := http.Post(serverURL+"/v1beta/models/gemini-mock:generateContent", "application/json", bytes.NewReader(body))
	Expect(err).NotTo(HaveOccurred())
	defer responseBody.Body.Close()
	Expect(responseBody.StatusCode).To(Equal(http.StatusOK))

	var result response.GeminiResponse
	Expect(json.NewDecoder(responseBody.Body).Decode(&result)).To(Succeed())
	return result
}

func appendOpenAIToolResult(messages *[]openai.Message, result openai.ChatCompletionResponse, payload string) {
	assistant := result.Choices[0].Message
	*messages = append(*messages, assistant, openai.Message{
		Role:       "tool",
		ToolCallID: assistant.ToolCalls[0].ID,
		Content:    stringPtr(payload),
	})
}

func appendGeminiFunctionResult(contents *[]response.GeminiContent, result response.GeminiResponse, name string, payload map[string]interface{}) {
	*contents = append(*contents,
		result.Candidates[0].Content,
		response.GeminiContent{Role: "user", Parts: []response.GeminiPart{{FunctionResponse: &response.GeminiFunctionResp{
			Name: name, Response: payload,
		}}}},
	)
}

type configuredTestScenario struct {
	config scenarios.MockScenarioConfig
}

func (s *configuredTestScenario) Name() string { return s.config.ScenarioName }

func (s *configuredTestScenario) Match(_ *scenarios.DetectionContext) (bool, float64) {
	return true, 1
}

func (s *configuredTestScenario) Metadata() scenarios.ScenarioMetadata {
	return scenarios.ScenarioMetadata{Name: s.config.ScenarioName}
}

func (s *configuredTestScenario) DAG() *conversation.DAG { return nil }

func (s *configuredTestScenario) Config() scenarios.MockScenarioConfig { return s.config }

// notifyingConfiguredTestScenario extends configuredTestScenario with the
// ScenarioWithSubmitNotify contract: the translated submit must fire
// MarkSubmitSent exactly as the split path does.
type notifyingConfiguredTestScenario struct {
	configuredTestScenario
	submitSent bool
}

func (s *notifyingConfiguredTestScenario) MarkSubmitSent() { s.submitSent = true }
