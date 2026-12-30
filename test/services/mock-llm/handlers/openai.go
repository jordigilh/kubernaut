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

func (h *handler) handleOpenAI(w http.ResponseWriter, r *http.Request) {
	start := time.Now()

	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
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
		writeJSON(w, h.faultInjector.StatusCode(),
			response.BuildErrorResponse(h.faultInjector.Message()))
		return
	}

	var req openai.ChatCompletionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}

	if hasNilToolContent(req.Messages) {
		const message = "Invalid value for 'content': expected a string, got null."
		log.Printf("[mock-llm] rejecting tool message with missing content")
		writeJSON(w, http.StatusBadRequest, response.BuildErrorResponse(message))
		return
	}

	model := req.Model
	if model == "" {
		model = openai.DefaultModel
	}

	ctx := conversation.NewContext(req.Messages)
	detCtx := buildDetectionContext(ctx, req.Tools)

	if isPermanentError(detCtx) {
		writeJSON(w, http.StatusInternalServerError,
			response.BuildErrorResponse("Mock permanent LLM error for testing"))
		return
	}

	result := h.registry.Detect(detCtx)
	h.handleOpenAIResult(w, r, start, req, ctx, detCtx, model, result)
}

func (h *handler) handleOpenAIResult(w http.ResponseWriter, r *http.Request, start time.Time, req openai.ChatCompletionRequest, ctx *conversation.Context, detCtx *scenarios.DetectionContext, model string, result *scenarios.DetectionResult) {
	if result == nil {
		actionable := true
		writeChatCompletion(w, req.Stream, streamUsageRequested(req.StreamOptions), response.BuildTextResponse(model, scenarios.MockScenarioConfig{ScenarioName: "default", RootCause: "Unable to determine root cause", Severity: "warning", InvestigationOutcome: "actionable", IsActionable: &actionable, Confidence: 0.5}))
		h.recordRequestMetric(r.URL.Path, "default", time.Since(start).Seconds())
		return
	}
	if h.tracker != nil {
		h.tracker.RecordScenario(result.Scenario.Name())
	}
	cfg, scenarioName, ok := prepareOpenAIScenario(ctx, req, detCtx, result)
	if !ok {
		writeChatCompletion(w, req.Stream, streamUsageRequested(req.StreamOptions), response.BuildTextResponse(model, scenarios.MockScenarioConfig{}))
		return
	}
	h.recordScenarioMetric(scenarioName, result.Method)
	hasSplit := conversation.HasSubmitWithWorkflowTool(req.Tools)
	hasSubmitOnly := conversation.HasSubmitResultOnly(req.Tools)
	resolved := isResolvedOutcome(cfg)
	log.Printf("[mock-llm] scenario=%s mode=%s outcome=%s workflowID=%q tools=%d hasSplitTool=%v hasSubmitOnly=%v isResolved=%v", scenarioName, h.mode, cfg.InvestigationOutcome, cfg.WorkflowID, len(req.Tools), hasSplit, hasSubmitOnly, resolved)
	if !waitForOpenAISecondTurn(r, ctx, cfg, scenarioName) {
		return
	}
	notifySubmit := h.openAISubmitNotifier(result)
	if hasSubmitOnly {
		h.respondWithRCAExtraction(w, req.Stream, streamUsageRequested(req.StreamOptions), model, cfg)
		h.recordRequestMetric(r.URL.Path, scenarioName, time.Since(start).Seconds())
		return
	}
	useToolProtocol := shouldUseToolProtocol(h.mode, h.forceText, cfg, conversation.HasThreeStepTools(req.Tools), len(req.Tools))
	switch {
	case useToolProtocol:
		h.handleFullDAG(w, model, cfg, req, ctx, hasSplit, resolved, notifySubmit)
	case h.mode != config.ModeInteractive && hasSplit && !resolved && !scenarioForcesText(cfg):
		h.respondWithSubmitToolCall(w, req.Stream, streamUsageRequested(req.StreamOptions), model, cfg)
		notifySubmit()
	default:
		h.respondWithText(w, req.Stream, streamUsageRequested(req.StreamOptions), model, cfg)
	}
	h.recordRequestMetric(r.URL.Path, scenarioName, time.Since(start).Seconds())
}

func prepareOpenAIScenario(ctx *conversation.Context, req openai.ChatCompletionRequest, detCtx *scenarios.DetectionContext, result *scenarios.DetectionResult) (scenarios.MockScenarioConfig, string, bool) {
	cfg, ok := resolveScenarioConfig(result.Scenario, detCtx)
	if !ok {
		return scenarios.MockScenarioConfig{}, "", false
	}
	if !cfg.OverrideResource {
		if resource := ctx.ExtractResource(); resource.Kind != "" && resource.Name != "" {
			cfg.ResourceName = resource.Name
			cfg.ResourceNS = resource.Namespace
		}
	}
	ctx.SetWorkflowID(cfg.WorkflowID)
	resolveOpenAITemplateArgs(req.Messages, &cfg)
	return cfg, cfg.ScenarioName, true
}

func waitForOpenAISecondTurn(r *http.Request, ctx *conversation.Context, cfg scenarios.MockScenarioConfig, scenarioName string) bool {
	if cfg.SecondTurnDelay <= 0 || ctx.CountToolResults() == 0 {
		return true
	}
	log.Printf("[mock-llm] scenario=%s applying %v second-turn delay", scenarioName, cfg.SecondTurnDelay)
	select {
	case <-r.Context().Done():
		return false
	case <-time.After(cfg.SecondTurnDelay):
		return true
	}
}

func (h *handler) openAISubmitNotifier(result *scenarios.DetectionResult) func() {
	return func() {
		if notifier, ok := result.Scenario.(scenarios.ScenarioWithSubmitNotify); ok {
			notifier.MarkSubmitSent()
		}
	}
}

func hasNilToolContent(messages []openai.Message) bool {
	for _, message := range messages {
		if message.Role == openAIToolMessageRole && message.Content == nil {
			return true
		}
	}
	return false
}

// respondWithText writes a text-only response (no tool calls).
func (h *handler) respondWithText(w http.ResponseWriter, stream, includeUsage bool, model string, cfg scenarios.MockScenarioConfig) {
	writeChatCompletion(w, stream, includeUsage, response.BuildTextResponse(model, cfg))
}

// respondWithRCAExtraction writes a submit_result tool call with structured RCA.
// Used when discover_workflows triggers RCA extraction from an interactive session.
func (h *handler) respondWithRCAExtraction(w http.ResponseWriter, stream, includeUsage bool, model string, cfg scenarios.MockScenarioConfig) {
	h.trackToolCall(openai.ToolSubmitResult)
	writeChatCompletion(w, stream, includeUsage, response.BuildToolCallResponse(model, openai.ToolSubmitResult, cfg))
}

// respondWithSubmitToolCall writes the appropriate submit_result tool call.
func (h *handler) respondWithSubmitToolCall(w http.ResponseWriter, stream, includeUsage bool, model string, cfg scenarios.MockScenarioConfig) {
	toolName := openai.ToolSubmitResultWithWorkflow
	if cfg.WorkflowID == "" || cfg.DeclineWorkflow {
		toolName = openai.ToolSubmitResultNoWorkflow
	}
	// ToolCallArgs belongs to a configured scripted call (for example the
	// initial list_available_actions request). The submit payload is generated
	// from the scenario's RCA and workflow fields, so stale call arguments must
	// not override it on the final response.
	responseCfg := cfg
	responseCfg.ToolCallArgs = nil
	h.trackToolCall(toolName)
	writeChatCompletion(w, stream, includeUsage, response.BuildToolCallResponse(model, toolName, responseCfg))
}

// handleFullDAG executes the complete DAG path for tool-calling scenarios.
func (h *handler) handleFullDAG(
	w http.ResponseWriter,
	model string, cfg scenarios.MockScenarioConfig,
	req openai.ChatCompletionRequest,
	ctx *conversation.Context,
	hasSplit, resolved bool,
	notifySubmit func(),
) {
	if h.handleOpenAIPreDAG(w, model, cfg, req, ctx, hasSplit, resolved, notifySubmit) {
		return
	}

	dag := conversation.SelectDAG(req.Tools)
	execResult, err := dag.Execute(ctx)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError,
			response.BuildErrorResponse("DAG execution error: "+err.Error()))
		return
	}

	if h.tracker != nil {
		h.tracker.RecordDAGPath(execResult.Path)
	}
	h.recordDAGTransitions(execResult.Path)

	hr := execResult.Result
	switch hr.ResponseType {
	case conversation.StepToolCall:
		h.trackToolCall(hr.ToolName)
		responseCfg := cfg
		if hr.ToolName == openai.ToolListWorkflows {
			responseCfg = workflowPaginationConfig(ctx, cfg)
		}
		writeChatCompletion(w, req.Stream, streamUsageRequested(req.StreamOptions), response.BuildToolCallResponse(model, hr.ToolName, responseCfg))
	default:
		if hasSplit && !resolved {
			h.respondWithSubmitToolCall(w, req.Stream, streamUsageRequested(req.StreamOptions), model, cfg)
			notifySubmit()
		} else {
			writeChatCompletion(w, req.Stream, streamUsageRequested(req.StreamOptions), response.BuildTextResponse(model, cfg))
		}
	}
}

func (h *handler) handleOpenAIPreDAG(w http.ResponseWriter, model string, cfg scenarios.MockScenarioConfig, req openai.ChatCompletionRequest, ctx *conversation.Context, hasSplit, resolved bool, notifySubmit func()) bool {
	repeatAllowed := cfg.RepeatToolCall && !lastMessageIsToolResult(req.Messages)
	discoveryOverride := conversation.HasThreeStepTools(req.Tools) && hasDiscoveryOverride(cfg)
	if h.handleOpenAIConfiguredToolCall(w, model, cfg, req, discoveryOverride, repeatAllowed, notifySubmit) {
		return true
	}
	if !discoveryOverride && h.handleOpenAIToolChain(w, model, cfg, req, ctx) {
		return true
	}
	if h.handleOpenAIDiscoveryIfNeeded(w, model, cfg, req, hasSplit, resolved, notifySubmit) {
		return true
	}
	return false
}

func (h *handler) handleOpenAIConfiguredToolCall(w http.ResponseWriter, model string, cfg scenarios.MockScenarioConfig, req openai.ChatCompletionRequest, discoveryOverride, repeatAllowed bool, notifySubmit func()) bool {
	if !discoveryOverride && len(cfg.MultiToolCalls) > 0 && (!hasToolResults(req.Messages) || repeatAllowed) {
		for _, toolCall := range cfg.MultiToolCalls {
			h.trackToolCall(toolCall.Name)
		}
		writeChatCompletion(w, req.Stream, streamUsageRequested(req.StreamOptions), response.BuildMultiToolCallResponse(model, cfg.MultiToolCalls, cfg))
		return true
	}
	// kubernaut#2969 (run 52682390733 wire receipt): a scenario scripted with
	// the legacy submit_result name must never be served verbatim to a
	// request advertising the split-submit protocol — KA's phase guard
	// rejects the legacy name in the workflow_selection phase and the
	// selection never completes. Route through the split-tool builder, which
	// selects the advertised variant and rebuilds the payload from typed
	// fields (the scripted args carry no selected_workflow by design).
	// discoveryOverride keeps the planner's authority: an override scenario
	// routes through membership planning like every sibling branch.
	if !discoveryOverride && cfg.ToolCallName == openai.ToolSubmitResult &&
		conversation.HasSubmitWithWorkflowTool(req.Tools) &&
		(!hasToolResults(req.Messages) || repeatAllowed) {
		h.respondWithSubmitToolCall(w, req.Stream, streamUsageRequested(req.StreamOptions), model, cfg)
		notifySubmit()
		return true
	}
	if !discoveryOverride && cfg.ToolCallName != "" && (!hasToolResults(req.Messages) || repeatAllowed) {
		h.trackToolCall(cfg.ToolCallName)
		writeChatCompletion(w, req.Stream, streamUsageRequested(req.StreamOptions), response.BuildToolCallResponse(model, cfg.ToolCallName, cfg))
		return true
	}
	return false
}

func (h *handler) handleOpenAIDiscoveryIfNeeded(w http.ResponseWriter, model string, cfg scenarios.MockScenarioConfig, req openai.ChatCompletionRequest, hasSplit, resolved bool, notifySubmit func()) bool {
	if cfg.WorkflowID == "" || !conversation.HasThreeStepTools(req.Tools) {
		return false
	}
	return h.handleOpenAIDiscoveryPlan(w, model, cfg, req, hasSplit, resolved, notifySubmit)
}

func (h *handler) handleOpenAIToolChain(w http.ResponseWriter, model string, cfg scenarios.MockScenarioConfig, req openai.ChatCompletionRequest, ctx *conversation.Context) bool {
	chain := flattenToolCallChain(cfg.NextToolCall)
	if len(chain) == 0 {
		return false
	}
	next := nextChainCallByCount(chain, ctx.CountToolResults())
	if next == nil {
		return false
	}
	args := resolveTemplateArgsMap(next.Arguments, next.FallbackArguments, func(toolName, field string) string {
		return response.ExtractFieldFromToolResult(req.Messages, toolName, field)
	})
	h.trackToolCall(next.Name)
	responseCfg := cfg
	responseCfg.ToolCallName = next.Name
	responseCfg.ToolCallArgs = args
	writeChatCompletion(w, req.Stream, streamUsageRequested(req.StreamOptions), response.BuildToolCallResponse(model, next.Name, responseCfg))
	return true
}

func (h *handler) handleOpenAIDiscoveryPlan(
	w http.ResponseWriter,
	model string,
	cfg scenarios.MockScenarioConfig,
	req openai.ChatCompletionRequest,
	hasSplit, resolved bool,
	notifySubmit func(),
) bool {
	transcript := NormalizeOpenAITranscript(req)
	plan := conversation.PlanDiscovery(conversation.DiscoveryPlannerInput{
		Transcript:         transcript,
		ExpectedWorkflowID: cfg.WorkflowID,
		ActionType:         cfg.ActionType,
		HasResourceContext: conversation.HasResourceContextTool(req.Tools),
	})

	switch plan.Kind {
	case conversation.DiscoveryCallTool:
		responseCfg := cfg
		responseCfg.ToolCallName = plan.ToolName
		responseCfg.ToolCallArgs = plan.Arguments
		h.trackToolCall(plan.ToolName)
		writeChatCompletion(w, req.Stream, streamUsageRequested(req.StreamOptions), response.BuildToolCallResponse(model, plan.ToolName, responseCfg))
		return true
	case conversation.DiscoveryUnresolved:
		log.Printf("[mock-llm] workflow discovery unresolved: %s", plan.Reason)
		h.respondWithText(w, req.Stream, streamUsageRequested(req.StreamOptions), model, withoutWorkflowSelection(cfg))
		return true
	case conversation.DiscoveryComplete:
		if hasSplit && !resolved {
			h.respondWithSubmitToolCall(w, req.Stream, streamUsageRequested(req.StreamOptions), model, cfg)
			notifySubmit()
		} else {
			h.respondWithText(w, req.Stream, streamUsageRequested(req.StreamOptions), model, cfg)
		}
		return true
	default:
		return false
	}
}

func workflowPaginationConfig(ctx *conversation.Context, cfg scenarios.MockScenarioConfig) scenarios.MockScenarioConfig {
	cursor := ctx.WorkflowDiscoveryNextCursor()
	if cursor == "" {
		return cfg
	}
	actionType := cfg.ActionType
	if actionType == "" {
		actionType = "remediation"
	}
	cfg.ToolCallArgs = map[string]interface{}{
		"action_type": actionType,
		"page":        "next",
		"cursor":      cursor,
	}
	return cfg
}

func (h *handler) trackToolCall(name string) {
	if h.tracker != nil {
		h.tracker.RecordToolCall(name, "")
	}
}

func hasToolResults(messages []openai.Message) bool {
	for _, m := range messages {
		if m.Role == "tool" {
			return true
		}
	}
	return false
}

// lastMessageIsToolResult returns true if the final message in the conversation
// has role "tool", indicating we just received a tool result in this iteration.
// Used to break infinite tool-call loops with RepeatToolCall (#1189).
func lastMessageIsToolResult(messages []openai.Message) bool {
	if len(messages) == 0 {
		return false
	}
	return messages[len(messages)-1].Role == "tool"
}

// buildDetectionContext builds the scenario-detection input from the
// conversation. tools carries the caller's advertised function-tool names
// (req.Tools, OpenAI handler only) into DetectionContext.AvailableTools --
// pass nil where no tools schema exists (Ollama handler).
func buildDetectionContext(ctx *conversation.Context, tools []openai.Tool) *scenarios.DetectionContext {
	var contentParts, allParts []string
	var lastUserContent string
	for _, m := range ctx.Messages {
		if m.Content != nil {
			contentParts = append(contentParts, *m.Content)
			if m.Role == userMessageRole {
				lastUserContent = *m.Content
			}
		}
		allParts = append(allParts, msgString(m))
	}
	content := strings.ToLower(strings.Join(contentParts, " "))
	allText := strings.ToLower(strings.Join(allParts, " "))

	isProactive := strings.Contains(content, "proactive mode") ||
		strings.Contains(content, "proactive signal") ||
		(strings.Contains(content, "predicted") && strings.Contains(content, "not yet occurred"))

	var availableTools []string
	if len(tools) > 0 {
		availableTools = make([]string, len(tools))
		for i, t := range tools {
			availableTools[i] = t.Function.Name
		}
	}
	caller, phase := scenarios.InferRequestScope(content, allText, lastUserContent, availableTools)

	return &scenarios.DetectionContext{
		Content:         content,
		AllText:         allText,
		IsProactive:     isProactive,
		LastUserContent: lastUserContent,
		Caller:          caller,
		Phase:           phase,
		AvailableTools:  availableTools,
	}
}

// isResolvedOutcome returns true when the scenario represents a resolved or
// non-actionable investigation that should bypass the split submit tools and
// use a text response so the KA parser handles investigation_outcome routing.
// resolveScenarioConfig extracts the MockScenarioConfig from a scenario,
// preferring ScenarioWithContextConfig (thread-safe, request-scoped extraction)
// over ScenarioWithConfig (shared state). This prevents data races when
// concurrent requests match the same dynamic scenario instance (#1458).
func resolveScenarioConfig(s scenarios.Scenario, detCtx *scenarios.DetectionContext) (scenarios.MockScenarioConfig, bool) {
	if ctxCfg, ok := s.(scenarios.ScenarioWithContextConfig); ok {
		return ctxCfg.ConfigForContext(detCtx), true
	}
	if swc, ok := s.(scenarios.ScenarioWithConfig); ok {
		return swc.Config(), true
	}
	return scenarios.MockScenarioConfig{}, false
}

func isResolvedOutcome(cfg scenarios.MockScenarioConfig) bool {
	switch cfg.InvestigationOutcome {
	case "problem_resolved", "predictive_no_action":
		return true
	default:
		return cfg.IsActionable != nil && !*cfg.IsActionable && cfg.WorkflowID == ""
	}
}

func isPermanentError(ctx *scenarios.DetectionContext) bool {
	return strings.Contains(ctx.Content, "mock_rca_permanent_error") ||
		strings.Contains(ctx.Content, "mock rca permanent error")
}

func msgString(m openai.Message) string {
	parts := []string{m.Role}
	if m.Content != nil {
		parts = append(parts, *m.Content)
	}
	for _, tc := range m.ToolCalls {
		parts = append(parts, tc.Function.Name, tc.Function.Arguments)
	}
	return strings.Join(parts, " ")
}

// resolveOpenAITemplateArgs scans cfg.ToolCallArgs for template placeholders
// of the form "$from_tool:<toolName>:<field>" and replaces them with values
// extracted from prior tool result messages in the OpenAI conversation.
// The map is cloned before mutation to avoid data races and state leaks
// across concurrent requests sharing the same scenario singleton.
func resolveOpenAITemplateArgs(messages []openai.Message, cfg *scenarios.MockScenarioConfig) {
	cfg.ToolCallArgs = resolveTemplateArgsMap(cfg.ToolCallArgs, cfg.FallbackArguments, func(toolName, field string) string {
		return response.ExtractFieldFromToolResult(messages, toolName, field)
	})
}
