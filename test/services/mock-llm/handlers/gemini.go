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
package handlers

import (
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"time"

	openai "github.com/jordigilh/kubernaut/pkg/shared/types/openai"
	"github.com/jordigilh/kubernaut/test/services/mock-llm/config"
	"github.com/jordigilh/kubernaut/test/services/mock-llm/conversation"
	"github.com/jordigilh/kubernaut/test/services/mock-llm/response"
	"github.com/jordigilh/kubernaut/test/services/mock-llm/scenarios"
)

const geminiPathSuffix = ":generateContent"

// handleGemini handles Gemini generateContent requests.
// Path format: POST /v1beta/models/{model}:generateContent
func (h *handler) handleGemini(w http.ResponseWriter, r *http.Request) {
	start := time.Now()

	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	path := r.URL.Path
	if !strings.HasSuffix(path, geminiPathSuffix) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}

	if h.headerRecorder != nil {
		h.headerRecorder.RecordFrom(r)
	}

	if h.tracker != nil {
		h.tracker.IncrementRequestCount()
	}

	if h.faultInjector != nil && h.faultInjector.IsActive() {
		applyFaultDelay(h.faultInjector)
		writeJSON(w, h.faultInjector.StatusCode(), response.BuildGeminiErrorResponse(h.faultInjector.Message()))
		return
	}

	var req response.GeminiRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}

	lastUserText, allText := response.ExtractTextFromContents(req.Contents, req.SystemInstruction)
	hasFunctionResults := response.HasFunctionResponse(req.Contents)

	content := strings.ToLower(lastUserText)
	allTextLower := strings.ToLower(allText)

	isProactive := strings.Contains(content, "proactive mode") ||
		strings.Contains(content, "proactive signal") ||
		(strings.Contains(content, "predicted") && strings.Contains(content, "not yet occurred"))
	availableTools := geminiToolNames(req.Tools)
	caller, phase := scenarios.InferRequestScope(content, allTextLower, content, availableTools)

	detCtx := &scenarios.DetectionContext{
		Content:         content,
		AllText:         allTextLower,
		IsProactive:     isProactive,
		LastUserContent: content,
		Caller:          caller,
		Phase:           phase,
		AvailableTools:  availableTools,
	}

	if isPermanentError(detCtx) {
		writeJSON(w, http.StatusInternalServerError, response.BuildGeminiErrorResponse("Mock permanent LLM error for testing"))
		return
	}

	result := h.registry.Detect(detCtx)
	h.handleGeminiResult(w, r, start, req, detCtx, hasFunctionResults, result)
}

func (h *handler) handleGeminiResult(w http.ResponseWriter, r *http.Request, start time.Time, req response.GeminiRequest, detCtx *scenarios.DetectionContext, hasFunctionResults bool, result *scenarios.DetectionResult) {
	if result == nil {
		writeJSON(w, http.StatusOK, response.BuildGeminiTextResponse(scenarios.MockScenarioConfig{ScenarioName: "default", RootCause: "Unable to determine root cause", Severity: "warning", InvestigationOutcome: "actionable", IsActionable: scenarios.BoolPtr(true), Confidence: 0.5}))
		h.recordRequestMetric(r.URL.Path, "default", time.Since(start).Seconds())
		return
	}
	if h.tracker != nil {
		h.tracker.RecordScenario(result.Scenario.Name())
	}
	cfg, ok := resolveScenarioConfig(result.Scenario, detCtx)
	if !ok {
		writeJSON(w, http.StatusOK, response.BuildGeminiTextResponse(scenarios.MockScenarioConfig{}))
		return
	}
	resolveGeminiTemplateArgs(req.Contents, &cfg)
	scenarioName := cfg.ScenarioName
	h.recordScenarioMetric(scenarioName, result.Method)
	hasSplit := geminiHasSubmitWithWorkflowTool(req.Tools)
	resolved := isResolvedOutcome(cfg)
	log.Printf("[mock-llm/gemini] scenario=%s mode=%s outcome=%s workflowID=%q tools=%d hasSplitTool=%v hasFuncResults=%v", scenarioName, h.mode, cfg.InvestigationOutcome, cfg.WorkflowID, len(req.Tools), hasSplit, hasFunctionResults)
	if cfg.SecondTurnDelay > 0 && hasFunctionResults {
		log.Printf("[mock-llm/gemini] scenario=%s applying %v second-turn delay", scenarioName, cfg.SecondTurnDelay)
		select {
		case <-r.Context().Done():
			return
		case <-time.After(cfg.SecondTurnDelay):
		}
	}
	useToolProtocol := shouldUseToolProtocol(h.mode, h.forceText, cfg, geminiHasThreeStepTools(req.Tools), len(req.Tools))
	switch {
	case useToolProtocol:
		h.handleGeminiToolResponse(w, cfg, req.Tools, req.Contents, req.SystemInstruction, hasFunctionResults, hasSplit, resolved)
	case h.mode != config.ModeInteractive && hasSplit && !resolved && !scenarioForcesText(cfg):
		h.respondGeminiWithSubmitToolCall(w, cfg)
	default:
		writeJSON(w, http.StatusOK, response.BuildGeminiTextResponse(cfg))
	}
	h.recordRequestMetric(r.URL.Path, scenarioName, time.Since(start).Seconds())
}

// handleGeminiToolResponse handles the tool-calling path for Gemini requests.
func (h *handler) handleGeminiToolResponse(
	w http.ResponseWriter,
	cfg scenarios.MockScenarioConfig,
	tools []response.GeminiToolDecl,
	contents []response.GeminiContent,
	systemInstruction *response.GeminiContent,
	hasFunctionResults, hasSplit, resolved bool,
) {
	if h.handleGeminiConfiguredToolCalls(w, cfg, tools, contents, hasFunctionResults) {
		return
	}

	// DD-TEST-018: discovery membership is planned from the transcript, not result counts.
	if cfg.WorkflowID != "" && geminiHasThreeStepTools(tools) {
		handled, err := h.handleGeminiDiscoveryPlan(w, cfg, tools, contents, systemInstruction, hasSplit, resolved)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, response.BuildGeminiErrorResponse(err.Error()))
			return
		}
		if handled {
			return
		}
	}

	// When no explicit tool call is configured but tools are declared and no
	// function results have come back yet, call the first declared tool.
	// This mirrors the DAG engine's initial step behavior for the OpenAI path.
	if !hasFunctionResults {
		if firstTool := firstDeclaredTool(tools); firstTool != "" {
			h.trackToolCall(firstTool)
			writeJSON(w, http.StatusOK, response.BuildGeminiToolCallResponse(firstTool, cfg))
			return
		}
	}

	if hasSplit && !resolved {
		h.respondGeminiWithSubmitToolCall(w, cfg)
	} else {
		writeJSON(w, http.StatusOK, response.BuildGeminiTextResponse(cfg))
	}
}

func (h *handler) handleGeminiConfiguredToolCalls(w http.ResponseWriter, cfg scenarios.MockScenarioConfig, tools []response.GeminiToolDecl, contents []response.GeminiContent, hasFunctionResults bool) bool {
	repeatAllowed := cfg.RepeatToolCall && !response.LastContentIsFunctionResponse(contents)
	discoveryOverride := geminiHasThreeStepTools(tools) && hasDiscoveryOverride(cfg)
	if !discoveryOverride {
		if h.handleGeminiToolChain(w, cfg, contents) {
			return true
		}
	}
	if !discoveryOverride && len(cfg.MultiToolCalls) > 0 && (!hasFunctionResults || repeatAllowed) {
		for _, toolCall := range cfg.MultiToolCalls {
			h.trackToolCall(toolCall.Name)
		}
		writeJSON(w, http.StatusOK, response.BuildGeminiMultiToolCallResponse(cfg.MultiToolCalls))
		return true
	}
	// kubernaut#2969 (run 52682390733 wire receipt): same legacy
	// submit_result translation as the OpenAI path — a split-protocol
	// request must receive the split variant, rebuilt from typed fields.
	if h.handleGeminiLegacySubmitTranslate(w, cfg, tools, discoveryOverride, hasFunctionResults, repeatAllowed) {
		return true
	}
	if !discoveryOverride && cfg.ToolCallName != "" && (!hasFunctionResults || repeatAllowed) {
		h.trackToolCall(cfg.ToolCallName)
		writeJSON(w, http.StatusOK, response.BuildGeminiToolCallResponse(cfg.ToolCallName, cfg))
		return true
	}
	return false
}

// handleGeminiToolChain serves the next entry of a scenario's configured
// next_tool_call chain, keyed on the conversation's function-response count.
func (h *handler) handleGeminiToolChain(w http.ResponseWriter, cfg scenarios.MockScenarioConfig, contents []response.GeminiContent) bool {
	chain := flattenToolCallChain(cfg.NextToolCall)
	if len(chain) == 0 {
		return false
	}
	next := nextChainCallByCount(chain, response.CountFunctionResponses(contents))
	if next == nil {
		return false
	}
	args := resolveTemplateArgsMap(next.Arguments, next.FallbackArguments, func(toolName, field string) string {
		return response.ExtractFieldFromFunctionResponse(contents, toolName, field)
	})
	h.trackToolCall(next.Name)
	writeJSON(w, http.StatusOK, response.BuildGeminiToolCallResponse(next.Name, scenarios.MockScenarioConfig{ToolCallName: next.Name, ToolCallArgs: args}))
	return true
}

// handleGeminiLegacySubmitTranslate serves a scenario scripted with the legacy
// submit_result name using the split-submit variant the request advertises,
// rebuilt from typed fields. KA's workflow-selection requests advertise the
// #760 split tools and never the legacy name; serving the legacy script
// verbatim is rejected by KA's phase guard and the selection never completes
// (kubernaut#2969, run 52682390733 wire receipt). discoveryOverride keeps the
// membership planner's authority, mirroring every sibling branch.
func (h *handler) handleGeminiLegacySubmitTranslate(w http.ResponseWriter, cfg scenarios.MockScenarioConfig, tools []response.GeminiToolDecl, discoveryOverride, hasFunctionResults, repeatAllowed bool) bool {
	if discoveryOverride {
		return false
	}
	if cfg.ToolCallName != openai.ToolSubmitResult || !geminiHasSubmitWithWorkflowTool(tools) {
		return false
	}
	if hasFunctionResults && !repeatAllowed {
		return false
	}
	h.respondGeminiWithSubmitToolCall(w, cfg)
	return true
}

func (h *handler) handleGeminiDiscoveryPlan(
	w http.ResponseWriter,
	cfg scenarios.MockScenarioConfig,
	tools []response.GeminiToolDecl,
	contents []response.GeminiContent,
	systemInstruction *response.GeminiContent,
	hasSplit, resolved bool,
) (bool, error) {
	var systemInstructions []response.GeminiContent
	if systemInstruction != nil {
		systemInstructions = append(systemInstructions, *systemInstruction)
	}
	transcript, err := NormalizeGeminiTranscript(contents, tools, systemInstructions...)
	if err != nil {
		return false, err
	}
	plan := conversation.PlanDiscovery(conversation.DiscoveryPlannerInput{
		Transcript:         transcript,
		ExpectedWorkflowID: cfg.WorkflowID,
		ActionType:         cfg.ActionType,
		HasResourceContext: geminiHasResourceContextTool(tools),
	})

	switch plan.Kind {
	case conversation.DiscoveryCallTool:
		responseCfg := cfg
		responseCfg.ToolCallName = plan.ToolName
		responseCfg.ToolCallArgs = plan.Arguments
		h.trackToolCall(plan.ToolName)
		writeJSON(w, http.StatusOK, response.BuildGeminiToolCallResponse(plan.ToolName, responseCfg))
		return true, nil
	case conversation.DiscoveryUnresolved:
		log.Printf("[mock-llm/gemini] workflow discovery unresolved: %s", plan.Reason)
		writeJSON(w, http.StatusOK, response.BuildGeminiTextResponse(withoutWorkflowSelection(cfg)))
		return true, nil
	case conversation.DiscoveryComplete:
		if hasSplit && !resolved {
			h.respondGeminiWithSubmitToolCall(w, cfg)
		} else {
			writeJSON(w, http.StatusOK, response.BuildGeminiTextResponse(cfg))
		}
		return true, nil
	default:
		return false, nil
	}
}

// respondGeminiWithSubmitToolCall writes the appropriate submit_result tool call in Gemini format.
// The split variant's payload is rebuilt from typed fields: scripted ToolCallArgs are
// cleared here so every caller is protected — buildToolArguments returns scripted args
// verbatim whenever non-empty, and a scenario with a stale scripted payload must not
// leak it into the submit (mirrors the OpenAI builder's reset; kubernaut#2969 OCR round-3).
func (h *handler) respondGeminiWithSubmitToolCall(w http.ResponseWriter, cfg scenarios.MockScenarioConfig) {
	toolName := openai.ToolSubmitResultWithWorkflow
	if cfg.WorkflowID == "" || cfg.DeclineWorkflow {
		toolName = openai.ToolSubmitResultNoWorkflow
	}
	responseCfg := cfg
	responseCfg.ToolCallArgs = nil
	h.trackToolCall(toolName)
	writeJSON(w, http.StatusOK, response.BuildGeminiToolCallResponse(toolName, responseCfg))
}

// geminiHasSubmitWithWorkflowTool checks if the Gemini tools contain the split submit tools.
func geminiHasSubmitWithWorkflowTool(tools []response.GeminiToolDecl) bool {
	for _, t := range tools {
		for _, fd := range t.FunctionDeclarations {
			if fd.Name == openai.ToolSubmitResultWithWorkflow || fd.Name == openai.ToolSubmitResultNoWorkflow {
				return true
			}
		}
	}
	return false
}

// geminiHasThreeStepTools reports whether KA advertised the workflow catalog
// discovery protocol to the Gemini client. The interactive mode exception is
// needed for the same session-membership contract as the OpenAI handler.
func geminiHasThreeStepTools(tools []response.GeminiToolDecl) bool {
	for _, t := range tools {
		for _, fd := range t.FunctionDeclarations {
			if fd.Name == openai.ToolListAvailableActions {
				return true
			}
		}
	}
	return false
}

func geminiHasResourceContextTool(tools []response.GeminiToolDecl) bool {
	for _, tool := range tools {
		for _, declaration := range tool.FunctionDeclarations {
			if declaration.Name == openai.ToolGetResourceContext {
				return true
			}
		}
	}
	return false
}

// firstDeclaredTool returns the name of the first function declaration across all tool groups.
func firstDeclaredTool(tools []response.GeminiToolDecl) string {
	for _, t := range tools {
		for _, fd := range t.FunctionDeclarations {
			if fd.Name != "" {
				return fd.Name
			}
		}
	}
	return ""
}

func geminiToolNames(tools []response.GeminiToolDecl) []string {
	var names []string
	for _, t := range tools {
		for _, fd := range t.FunctionDeclarations {
			if fd.Name != "" {
				names = append(names, fd.Name)
			}
		}
	}
	return names
}

// resolveGeminiTemplateArgs scans cfg.ToolCallArgs for template placeholders
// of the form "$from_tool:<toolName>:<field>" and replaces them with values
// extracted from prior FunctionResponse parts in the conversation.
// The map is cloned before mutation to avoid data races and state leaks
// across concurrent requests sharing the same scenario singleton.
func resolveGeminiTemplateArgs(contents []response.GeminiContent, cfg *scenarios.MockScenarioConfig) {
	cfg.ToolCallArgs = resolveTemplateArgsMap(cfg.ToolCallArgs, cfg.FallbackArguments, func(toolName, field string) string {
		return response.ExtractFieldFromFunctionResponse(contents, toolName, field)
	})
}

func cloneAnyMap(m map[string]interface{}) map[string]interface{} {
	c := make(map[string]interface{}, len(m))
	for k, v := range m {
		c[k] = v
	}
	return c
}
