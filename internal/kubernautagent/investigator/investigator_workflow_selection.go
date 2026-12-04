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

package investigator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	internalerrors "github.com/jordigilh/kubernaut/internal/errors"
	"github.com/jordigilh/kubernaut/internal/kubernautagent/parser"
	"github.com/jordigilh/kubernaut/internal/kubernautagent/prompt"
	"github.com/jordigilh/kubernaut/internal/kubernautagent/session"
	"github.com/jordigilh/kubernaut/pkg/kubernautagent/llm"
	katypes "github.com/jordigilh/kubernaut/pkg/kubernautagent/types"
	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"
)

// runWorkflowSelection freezes the trusted Phase 3 handoff, validates the
// serialized provider context, and drives workflow discovery through its typed
// terminal-outcome classification.
func (inv *Investigator) runWorkflowSelection(ctx context.Context, signal katypes.SignalContext, rcaSummary string, enrichData *prompt.EnrichmentData, p1Ctx *prompt.Phase1Data, llmCtx LLMInvocationContext) (result *katypes.InvestigationResult, retErr error) {
	correlationID := llmCtx.CorrelationID
	// Apply signal label overrides (target_resource_kind / target_resource_name)
	// before attaching to context. This ensures workflow discovery tools
	// (list_available_actions, list_workflows) filter by the correct component.
	// Defense-in-depth for #1064/#1065: even if enrichment resolved a container
	// kind (e.g. Namespace), the label override corrects it for tool context.
	discoveredWorkflows := katypes.NewDiscoveredWorkflowState()
	ctx = katypes.WithDiscoveredWorkflowState(ctx, discoveredWorkflows)
	overriddenSignal := ApplySignalLabelOverrides(signal)
	ctx = katypes.WithSignalContext(ctx, overriddenSignal)
	// DD-KA-2496: both production entry points freeze once here, before any
	// Phase 3 provider call. Every retry/correction shares these same messages
	// and the acceptance scope derived from this exact sanitized snapshot.
	frozen, freezeErr := inv.freezeEvidenceHandoff(ctx, handoffInput{
		Signal: overriddenSignal, RCASummary: rcaSummary, EnrichData: enrichData, Phase1: p1Ctx,
	}, correlationID)
	if freezeErr != nil {
		inv.logger.Error(freezeErr, "evidence handoff could not be frozen; requiring human review", "correlation_id", correlationID)
		freezeResult := &katypes.InvestigationResult{
			HumanReviewNeeded: true, HumanReviewReason: katypes.HumanReviewReasonRCAIncomplete,
			Reason: "evidence handoff could not be safely frozen within its configured budget",
		}
		if enrichData != nil && enrichData.HistoryUnavailable {
			// The handoff guard is intentionally fail-closed. Preserve the
			// existing operator-review signal for callers that supplied a
			// prompt-only enrichment snapshot; the typed evidence scope takes
			// precedence in downstream response routing.
			freezeResult.Reason = "evidence source unavailable for workflow selection"
			markDiscoverySkippedDueToFailure(freezeResult, sharedtypes.HistoryStatusTransportUnavailable, true)
		} else {
			markDiscoverySkippedDueToFailure(freezeResult, sharedtypes.HistoryStatusNotRequested, false)
			freezeResult.TerminalOutcome = sharedtypes.TerminalOutcomeRCAIncomplete
		}
		return freezeResult, nil
	}
	defer func() {
		if result != nil {
			result.HandoffDigest = frozen.digest // Never accept the model's digest.
		}
	}()
	llmCtx.RepeatSelection = frozen.repeat
	signal, rcaSummary, enrichData, p1Ctx = frozen.source.Signal, frozen.source.RCASummary, frozen.source.EnrichData, frozen.source.Phase1
	ctx = katypes.WithSignalContext(ctx, signal)
	llmCtx.workflowSignal = signal
	inv.logger.Info("runWorkflowSelection: post-override signal",
		"component_gvk", overriddenSignal.ComponentGVK(),
		"resource_kind", overriddenSignal.ResourceKind,
		"resource_api_version", overriddenSignal.ResourceAPIVersion,
		"correlation_id", correlationID)

	wfPromptSignal := SignalToPrompt(signal)
	LogLabelOverrideOrRejection(inv.logger, signal, wfPromptSignal, correlationID, "workflow selection")
	systemPrompt, err := inv.builder.RenderWorkflowSelection(prompt.WorkflowSelectionInput{
		Signal:                          wfPromptSignal,
		RCASummary:                      rcaSummary,
		EnrichData:                      enrichData,
		Phase1:                          p1Ctx,
		EvidenceHandoff:                 frozen.serialized,
		ResolvedConfidenceThreshold:     inv.resolvedConfidenceThreshold,
		InconclusiveConfidenceThreshold: inv.inconclusiveConfidenceThreshold,
	})
	if err != nil {
		return nil, fmt.Errorf("rendering workflow selection prompt: %w", err)
	}
	messages := []llm.Message{
		{Role: "system", Content: systemPrompt},
		{Role: "user", Content: fmt.Sprintf("RCA findings: %s\n\nSelect the appropriate remediation workflow.", rcaSummary)},
	}
	if budgetResult := inv.workflowSelectionPromptBudgetResult(messages, correlationID); budgetResult != nil {
		return budgetResult, nil
	}
	llmCtx.WorkflowDiscovery = newWorkflowDiscoveryAuditContext(enrichData, overriddenSignal, systemPrompt)
	if llmCtx.decisionLoopID == "" {
		llmCtx.decisionLoopID = "workflow_selection"
	}

	loopRes, err := inv.runLLMLoop(ctx, messages, katypes.PhaseWorkflowDiscovery, llmCtx)
	if err != nil {
		return nil, err
	}
	// #1935/#1936 root cause #2 (workflow-discovery extension, #1945):
	// runLLMLoop's accumulated tool-call history must flow back into
	// messages before it feeds handleWorkflowSelectionLoopResult (and, via
	// it, retryWorkflowSubmit's two call sites and selfCorrectWorkflowSelection
	// below) — otherwise every retry/self-correction attempt operates on a
	// stale [system, user]-only slice regardless of how many
	// list_available_actions/list_workflows calls actually ran.
	if extended := loopResultMessages(loopRes); len(extended) > 0 {
		messages = extended
	}

	content, early := inv.handleWorkflowSelectionLoopResult(ctx, loopRes, rcaSummary, messages, llmCtx)
	if early != nil {
		return early, nil
	}
	return inv.completeWorkflowSelection(ctx, content, messages, rcaSummary, llmCtx)
}

func validateWorkflowSelectionPromptBudget(rendered string, budget int) error {
	if len(rendered) > budget {
		return &internalerrors.PromptBudgetError{PromptBytes: len(rendered), BudgetBytes: budget}
	}
	return nil
}

// validateWorkflowSelectionContextBudget bounds the serialized provider
// message context, including the user envelope and system prompt.
func validateWorkflowSelectionContextBudget(messages []llm.Message, budget int) error {
	encoded, err := json.Marshal(messages)
	if err != nil {
		return fmt.Errorf("serialize workflow selection context: %w", err)
	}
	return validateWorkflowSelectionPromptBudget(string(encoded), budget)
}

// workflowSelectionPromptBudgetResult converts a structured-context overflow
// into the existing fail-closed review result.
func (inv *Investigator) workflowSelectionPromptBudgetResult(messages []llm.Message, correlationID string) *katypes.InvestigationResult {
	err := validateWorkflowSelectionContextBudget(messages, inv.structuredContext.budget)
	if err == nil {
		return nil
	}
	var budgetErr *internalerrors.PromptBudgetError
	if !errors.As(err, &budgetErr) {
		return nil
	}
	inv.logger.Error(err, "workflow selection prompt rejected by byte budget",
		"correlation_id", correlationID, "prompt_bytes", budgetErr.PromptBytes, "budget_bytes", budgetErr.BudgetBytes)
	result := &katypes.InvestigationResult{
		HumanReviewNeeded:       true,
		HumanReviewReason:       katypes.HumanReviewReasonRCAIncomplete,
		Reason:                  err.Error(),
		TerminalOutcome:         sharedtypes.TerminalOutcomeRCAIncomplete,
		WorkflowDiscoveryStatus: sharedtypes.WorkflowDiscoveryStatusSkippedDueToFailure,
	}
	if workflowDiscoveryHasStarted(messages) {
		markWorkflowDiscoveryFailed(result)
	}
	return result
}

// completeWorkflowSelection keeps recovered and first-turn proposals on the
// same acceptance path, separate from frozen prompt/provider orchestration.
func (inv *Investigator) completeWorkflowSelection(ctx context.Context, content string, messages []llm.Message, rcaSummary string, llmCtx LLMInvocationContext) (*katypes.InvestigationResult, error) {
	correlationID := llmCtx.CorrelationID
	result, parseErr := inv.resultParser.Parse(content)
	if parseErr != nil {
		var terminal *katypes.InvestigationResult
		content, terminal = inv.workflowSelectionRetryOrHumanReview(ctx, content, messages, rcaSummary, llmCtx, parseErr,
			fmt.Sprintf("workflow selection: LLM did not produce parseable result: %s", parseErr))
		if terminal != nil {
			return terminal, nil
		}
		// Genuine workflow selection recovered via retryWorkflowSubmit: fall
		// through into the same CatalogFetcher / selfCorrectWorkflowSelection
		// validation path below, exactly like a first-attempt success.
		// Returning it directly here would bypass catalog validation for
		// this specific retry path (#1677 follow-up hardening).
		result, parseErr = inv.resultParser.Parse(content)
		if parseErr != nil {
			return nil, fmt.Errorf("workflow selection: re-parsing retry-recovered content: %w", parseErr)
		}
	}

	// #1677 hardening (DD-WORKFLOW-019): CatalogFetcher is always configured
	// in production (cmd/kubernautagent always wires a workflowCatalogFetcher
	// backed by a LazyCatalog, ready or not) -- a nil CatalogFetcher here is
	// a test/wiring gap, not a supported "dev mode" that should silently
	// bypass validation. result.HumanReviewNeeded already true means the
	// parser/LLM itself determined no workflow selection needs validating
	// (e.g. no_matching_workflows) -- that classification is preserved
	// as-is, matching selfCorrectWorkflowSelection's own contract of only
	// running validation when there is an actual selection to validate.
	// Otherwise (a workflow WAS selected) failing closed instead of
	// returning it unvalidated mirrors selfCorrectWorkflowSelection's own
	// fetchErr handling below, so both "no fetcher configured" and "fetcher
	// configured but catalog not ready/unreachable" produce the same
	// observable outcome: human review, never silent pass-through.
	if inv.pipeline.CatalogFetcher == nil {
		if result.HumanReviewNeeded {
			if result.WorkflowDiscoveryStatus != sharedtypes.WorkflowDiscoveryStatusCompletedNoMatch {
				markWorkflowDiscoveryFailed(result)
			}
			return result, nil
		}
		inv.logger.Error(nil, "workflow catalog fetcher not configured, requiring human review instead of skipping validation",
			"correlation_id", correlationID)
		result.HumanReviewNeeded = true
		result.HumanReviewReason = "catalog_unavailable"
		result.Reason = "workflow catalog fetcher not configured"
		markWorkflowDiscoveryFailed(result)
		return result, nil
	}
	return inv.selfCorrectWorkflowSelection(ctx, result, content, messages, rcaSummary, correlationID, llmCtx)
}

func newWorkflowDiscoveryAuditContext(enrichData *prompt.EnrichmentData, signal katypes.SignalContext, renderedPrompt string) *workflowDiscoveryAuditContext {
	trace := &workflowDiscoveryAuditContext{
		SignalLabelsPresent: signal.DetectedLabelsJSON != "",
	}
	if enrichData == nil || len(enrichData.DetectedLabels) == 0 {
		return trace
	}
	trace.EnrichmentLabelsPresent = true
	trace.DetectedLabels = make(map[string]string, len(enrichData.DetectedLabels))
	for key, value := range enrichData.DetectedLabels {
		trace.DetectedLabels[key] = value
	}
	trace.PromptLabelsPresent = promptContainsDetectedLabels(renderedPrompt, trace.DetectedLabels)
	return trace
}

func promptContainsDetectedLabels(renderedPrompt string, labels map[string]string) bool {
	if len(labels) == 0 {
		return false
	}
	for key, value := range labels {
		if !strings.Contains(renderedPrompt, key+"="+value) {
			return false
		}
	}
	return true
}

// handleWorkflowSelectionLoopResult classifies the runLLMLoop outcome for
// PhaseWorkflowDiscovery. When early is non-nil, the caller must return it
// immediately without further parsing. Otherwise content holds the
// tool-call (or text) payload to parse into an InvestigationResult. It is a
// pure classification helper and never fails itself (Issue #1546 Tier 4:
// dropped the vestigial error return, which was always nil).
func (inv *Investigator) handleWorkflowSelectionLoopResult(ctx context.Context, loopRes LoopResult, rcaSummary string, messages []llm.Message, llmCtx LLMInvocationContext) (content string, early *katypes.InvestigationResult) {
	correlationID := llmCtx.CorrelationID
	switch r := loopRes.(type) {
	case *CancelledResult:
		cancelledResult := &katypes.InvestigationResult{
			RCASummary:              rcaSummary,
			Cancelled:               true,
			CancelledPhase:          string(katypes.PhaseWorkflowDiscovery),
			TerminalOutcome:         sharedtypes.TerminalOutcomeCancelled,
			WorkflowDiscoveryStatus: sharedtypes.WorkflowDiscoveryStatusStarted,
			CancelledAtTurn:         r.Turn,
			AccumulatedMessages:     messagesToAuditFormat(r.Messages),
		}
		if r.Tokens != nil {
			s := r.Tokens.Summary()
			cancelledResult.TokenUsage = &katypes.TokenUsageSummary{
				PromptTokens:     s.PromptTokens,
				CompletionTokens: s.CompletionTokens,
				TotalTokens:      s.TotalTokens,
			}
		}
		return "", cancelledResult
	case *ExhaustedResult:
		result := &katypes.InvestigationResult{
			RCASummary:        rcaSummary,
			HumanReviewNeeded: true,
			Reason:            fmt.Sprintf("%s during workflow selection (maxTurns=%d)", r.Reason, inv.maxTurns),
		}
		if r.Reason == structuredPhase3BudgetExhaustedReason {
			result.HumanReviewReason = katypes.HumanReviewReasonRCAIncomplete
			result.TerminalOutcome = sharedtypes.TerminalOutcomeRCAIncomplete
			result.WorkflowDiscoveryStatus = sharedtypes.WorkflowDiscoveryStatusSkippedDueToFailure
			return "", result
		}
		if r.Reason == structuredPhase3BudgetExhaustedAfterDiscoveryReason {
			markWorkflowDiscoveryFailed(result)
			return "", result
		}
		markWorkflowDiscoveryFailed(result)
		return "", result
	case *SubmitNoWorkflowResult:
		inv.logger.Info("submit_result_no_workflow sentinel: classifying as no_matching_workflows",
			"correlation_id", correlationID)
		result := &katypes.InvestigationResult{
			RCASummary:        rcaSummary,
			HumanReviewNeeded: true,
			HumanReviewReason: "no_matching_workflows",
			Reason:            "LLM explicitly declined workflow selection via submit_result_no_workflow",
		}
		markWorkflowDiscoveryNoMatch(result)
		return "", result
	case *SubmitWithWorkflowResult:
		return r.Content, nil
	case *SubmitResult:
		return r.Content, nil
	case *TextResult:
		// #760 v2: LLM returned text instead of a tool call. Try parsing
		// first — the text may contain a valid investigation result (e.g.
		// problem_resolved or predictive_no_action where no workflow is
		// expected). Only fall through to parse-level retry when the
		// content cannot be parsed at all.
		if _, textErr := inv.resultParser.Parse(r.Content); textErr == nil {
			inv.logger.Info("workflow selection: parsed text response directly (no tool call)",
				"correlation_id", correlationID)
			return r.Content, nil
		}
		return inv.workflowSelectionRetryOrHumanReview(ctx, r.Content, messages, rcaSummary, llmCtx, nil,
			"workflow selection: LLM did not use submit tool after retries")
	}
	return "", nil
}

// workflowSelectionRetryOrHumanReview performs one retryWorkflowSubmit
// attempt and classifies its outcome. Shared by the "LLM returned
// unparseable text" and "LLM's tool payload failed structural parsing"
// branches of runWorkflowSelection. When parseErr is non-nil the exhaustion
// is logged at Error level (a real parse failure); otherwise at Info level
// (the LLM simply never called a submit tool).
//
// Return contract mirrors handleWorkflowSelectionLoopResult's (content,
// early) idiom: content is non-empty (and terminal nil) only when
// retryWorkflowSubmit recovered a genuine workflow selection via
// submit_result_with_workflow -- the caller MUST feed content back through
// resultParser.Parse and selfCorrectWorkflowSelection exactly like a
// first-attempt success, never return it as a final answer directly.
// terminal is set (content empty) for every other outcome: an explicit
// no_matching_workflows decline or a conservative workflow_discovery_failed
// retry exhaustion, plus cancellation.
//
// #1677 follow-up hardening: this used to return retryWorkflowSubmit's
// result directly, bypassing selfCorrectWorkflowSelection's catalog
// validation entirely for this retry path -- regardless of whether
// CatalogFetcher was configured -- letting a hallucinated workflow_id reach
// WorkflowExecution unvalidated whenever the LLM's first response was
// unparseable but a retry then succeeded.
func (inv *Investigator) workflowSelectionRetryOrHumanReview(ctx context.Context, lastContent string, messages []llm.Message, rcaSummary string, llmCtx LLMInvocationContext, parseErr error, failureReason string) (content string, terminal *katypes.InvestigationResult) {
	retryResult, retryContent := inv.retryWorkflowSubmit(ctx, lastContent, messages, rcaSummary, llmCtx)
	if retryResult != nil {
		if retryContent != "" && !retryResult.HumanReviewNeeded {
			// Genuine selection recovered via retry: not terminal, needs
			// catalog validation just like any other successful content.
			return retryContent, nil
		}
		return "", retryResult
	}
	if ctx.Err() != nil {
		result := &katypes.InvestigationResult{
			RCASummary:     rcaSummary,
			Cancelled:      true,
			CancelledPhase: string(katypes.PhaseWorkflowDiscovery),
		}
		result.TerminalOutcome = sharedtypes.TerminalOutcomeCancelled
		result.WorkflowDiscoveryStatus = sharedtypes.WorkflowDiscoveryStatusStarted
		return "", result
	}
	if parseErr != nil {
		inv.logger.Error(parseErr, "workflow selection parse failed after retries, classifying as workflow_discovery_failed",
			"correlation_id", llmCtx.CorrelationID)
	} else {
		inv.logger.Info("workflow selection: all retries exhausted, classifying as workflow_discovery_failed",
			"correlation_id", llmCtx.CorrelationID)
	}
	result := &katypes.InvestigationResult{
		RCASummary:        rcaSummary,
		HumanReviewNeeded: true,
		// Compatibility projection retained for existing consumers. The
		// typed state below is workflow_discovery_failed, not no-match.
		HumanReviewReason: humanReviewReasonInvestigationInconclusive,
		Reason:            failureReason,
	}
	markWorkflowDiscoveryFailed(result)
	return "", result
}

// selfCorrectWorkflowSelection runs the catalog-validated self-correction
// loop (up to maxSelfCorrectionAttempts) for the parsed workflow-selection
// result, then applies catalog enrichment and target-alignment checks to the
// final accepted (or exhausted) result.
func (inv *Investigator) selfCorrectWorkflowSelection(ctx context.Context, result *katypes.InvestigationResult, content string, messages []llm.Message, rcaSummary, correlationID string, llmCtx LLMInvocationContext) (*katypes.InvestigationResult, error) {
	prepareWorkflowSelectionResult(result, llmCtx)
	validator, fetchErr := inv.pipeline.CatalogFetcher.FetchValidator(ctx)
	if fetchErr != nil {
		inv.logger.Error(fetchErr, "workflow catalog unavailable, requiring human review")
		result.HumanReviewNeeded = true
		result.HumanReviewReason = "catalog_unavailable"
		result.Reason = fmt.Sprintf("workflow catalog unavailable: %s", fetchErr)
		markWorkflowDiscoveryFailed(result)
		return result, nil
	}
	if discoveredWorkflows, ok := katypes.DiscoveredWorkflowStateFromContext(ctx); ok {
		validator.SetDiscoveredWorkflowState(discoveredWorkflows)
	}
	validator.SetRepeatSelectionContext(llmCtx.RepeatSelection)

	state := &selfCorrectionState{content: content, messages: messages}
	correctionFn := func(r *katypes.InvestigationResult, validationErr error) (*katypes.InvestigationResult, error) {
		return inv.runSelfCorrectionAttempt(ctx, r, validationErr, state, rcaSummary, correlationID, llmCtx)
	}

	corrected, corrErr := validator.SelfCorrect(result, maxSelfCorrectionAttempts, correctionFn)
	if corrErr != nil {
		return handleSelfCorrectError(corrErr, rcaSummary)
	}
	return inv.finalizeSelfCorrection(ctx, corrected, state.attempt, correlationID, validator, state.parseFailures), nil
}

// prepareWorkflowSelectionResult applies server-owned target resolution before
// Validator.Validate runs. The finalization path repeats these operations, but
// dependency validation must see the same immutable TARGET_RESOURCE_* values.
func prepareWorkflowSelectionResult(result *katypes.InvestigationResult, llmCtx LLMInvocationContext) {
	if result == nil {
		return
	}
	InjectRemediationTarget(result, llmCtx.workflowSignal, llmCtx.workflowEnrichment)
	InjectTargetResourceParameters(result)
}

// selfCorrectionState carries the mutable state threaded through the
// correctionFn closure across validator.SelfCorrect attempts: the
// accumulated message history, the latest raw content to parse, the
// attempt counter (used for both validation-event numbering and the final
// emitValidationEvent call after SelfCorrect returns), and the parse
// failures recorded on #2742 so the exhausted result can name their cause.
type selfCorrectionState struct {
	messages      []llm.Message
	content       string
	attempt       int
	parseFailures []string
}

// runSelfCorrectionAttempt is the correctionFn body invoked by
// validator.SelfCorrect on each validation failure: it emits the
// invalid-attempt audit event, renders and appends a correction message, and
// re-runs the LLM loop, classifying the outcome via
// classifySelfCorrectionLoopResult.
func (inv *Investigator) runSelfCorrectionAttempt(ctx context.Context, r *katypes.InvestigationResult, validationErr error, state *selfCorrectionState, rcaSummary, correlationID string, llmCtx LLMInvocationContext) (*katypes.InvestigationResult, error) {
	state.attempt++
	var errStrs []string
	if validationErr != nil {
		errStrs = []string{validationErr.Error()}
	}
	// #2742: a parse failure on the previous correction turn consumed that
	// attempt without producing a new result, so this attempt re-validates
	// the same selection. The audit event for this attempt must name the
	// real cause (the parse failure), not only the repeated validation
	// error (FedRAMP AU-3).
	if len(state.parseFailures) > 0 {
		errStrs = append(errStrs, state.parseFailures...)
	}
	inv.emitValidationEvent(ctx, state.attempt, maxSelfCorrectionAttempts, false, errStrs, r.WorkflowID, correlationID)

	correctionMsg, renderErr := inv.renderCorrectionMessage(validationErr, state.attempt, maxSelfCorrectionAttempts)
	if renderErr != nil {
		inv.logger.Error(renderErr, "failed to render validation error template, using fallback")
		correctionMsg = fmt.Sprintf("Validation failed: %s. Please select a valid workflow.", validationErr)
	}
	state.messages = append(state.messages, llm.Message{Role: "assistant", Content: state.content})
	state.messages = append(state.messages, llm.Message{Role: "user", Content: correctionMsg})

	correctionContext := llmCtx
	correctionContext.decisionLoopID = fmt.Sprintf("workflow_self_correction:%d", state.attempt)
	corrLoopRes, corrErr := inv.runLLMLoop(ctx, state.messages, katypes.PhaseWorkflowDiscovery, correctionContext)
	if corrErr != nil {
		return nil, corrErr
	}
	// #1945 (main port #1936): the nested loop's accumulated tool-call
	// history must flow back into state.messages before the next
	// self-correction attempt's request is built from it — otherwise
	// attempt N+1 is missing every tool call made during attempt N's own
	// nested loop (list_workflows, etc.), independent of the top-level
	// reassignment in runWorkflowSelection above.
	if extended := loopResultMessages(corrLoopRes); len(extended) > 0 {
		state.messages = extended
	}
	corrected, err := inv.classifySelfCorrectionLoopResult(corrLoopRes, r, state, rcaSummary, correlationID)
	if corrected != nil {
		prepareWorkflowSelectionResult(corrected, llmCtx)
	}
	return corrected, err
}

// classifySelfCorrectionLoopResult classifies one self-correction retry's
// LoopResult, updating state.content for the SubmitResult/TextResult cases
// before parsing it into the corrected InvestigationResult.
//
// #2742 (BR-KA-191/BR-KA-197): a correction turn whose content cannot be
// parsed (empty reply, non-JSON text, malformed submit tool arguments) is a
// failed self-correction attempt, not a fatal error. The previous result is
// returned unchanged so validator.SelfCorrect re-validates it and consumes
// the attempt within its max-attempt budget; only exhaustion terminates, in
// the typed llm_parsing_error human-review state. The parse failure is
// logged at Error level with the correlation id and attempt number, and
// recorded on state so the exhausted result's Reason surfaces the cause.
func (inv *Investigator) classifySelfCorrectionLoopResult(corrLoopRes LoopResult, r *katypes.InvestigationResult, state *selfCorrectionState, rcaSummary, correlationID string) (*katypes.InvestigationResult, error) {
	switch cr := corrLoopRes.(type) {
	case *CancelledResult:
		return nil, context.Canceled
	case *ExhaustedResult:
		r.HumanReviewNeeded = true
		r.Reason = fmt.Sprintf("self-correction: %s", cr.Reason)
		markWorkflowDiscoveryFailed(r)
		return r, nil
	case *SubmitNoWorkflowResult:
		result := &katypes.InvestigationResult{
			RCASummary:        rcaSummary,
			HumanReviewNeeded: true,
			HumanReviewReason: "no_matching_workflows",
			Reason:            "LLM declined workflow during self-correction via submit_result_no_workflow",
		}
		markWorkflowDiscoveryNoMatch(result)
		return result, nil
	case *SubmitWithWorkflowResult:
		state.content = cr.Content
	case *SubmitResult:
		state.content = cr.Content
	case *TextResult:
		state.content = cr.Content
	}
	parsed, parseErr := inv.resultParser.Parse(state.content)
	if parseErr != nil {
		inv.logger.Error(parseErr, "workflow selection self-correction turn produced unparseable content, counting the attempt as failed",
			"correlation_id", correlationID, "attempt", state.attempt)
		state.parseFailures = append(state.parseFailures, parseErr.Error())
		return r, nil
	}
	return parsed, nil
}

// handleSelfCorrectError classifies a validator.SelfCorrect error: context
// cancellation becomes a Cancelled InvestigationResult, anything else is
// wrapped and returned as a hard error.
func handleSelfCorrectError(corrErr error, rcaSummary string) (*katypes.InvestigationResult, error) {
	if errors.Is(corrErr, context.Canceled) || errors.Is(corrErr, context.DeadlineExceeded) {
		result := &katypes.InvestigationResult{
			RCASummary:              rcaSummary,
			Cancelled:               true,
			CancelledPhase:          string(katypes.PhaseWorkflowDiscovery),
			TerminalOutcome:         sharedtypes.TerminalOutcomeCancelled,
			WorkflowDiscoveryStatus: sharedtypes.WorkflowDiscoveryStatusStarted,
		}
		return result, nil
	}
	return nil, fmt.Errorf("validation self-correction failed: %w", corrErr)
}

// finalizeSelfCorrection emits the terminal validation-event (valid or
// exhausted) and applies catalog enrichment plus target-alignment checks to
// the SelfCorrect result. parseFailures carries the #2742 parse errors
// recorded on correction turns that consumed attempts; they are folded into
// the terminal event's errors regardless of the final outcome (FedRAMP
// AU-3 / SOC2 CC7.2: a converged run must still record that turns were
// wasted on unparseable replies), and into the exhausted result's Reason
// (what the console shows).
func (inv *Investigator) finalizeSelfCorrection(ctx context.Context, corrected *katypes.InvestigationResult, attempt int, correlationID string, validator *parser.Validator, parseFailures []string) *katypes.InvestigationResult {
	isValid := !corrected.HumanReviewNeeded
	finalErrors := make([]string, 0, len(parseFailures)+1)
	if !isValid {
		finalErrors = append(finalErrors, "validation exhausted all attempts")
	}
	finalErrors = append(finalErrors, parseFailures...)
	inv.emitValidationEvent(ctx, attempt+1, maxSelfCorrectionAttempts, isValid, finalErrors, corrected.WorkflowID, correlationID)
	enrichFromCatalog(corrected, validator)
	CheckWorkflowTargetAlignment(ctx, corrected, validator, correlationID, inv.auditStore, inv.logger)
	if corrected.WorkflowDiscoveryStatus != sharedtypes.WorkflowDiscoveryStatusCompletedNoMatch && corrected.WorkflowDiscoveryStatus != sharedtypes.WorkflowDiscoveryStatusFailed {
		if corrected.WorkflowID != "" && !corrected.HumanReviewNeeded {
			markWorkflowDiscoverySelected(corrected)
		} else if status, outcome, ok := classifyWorkflowDiscoveryNoWorkflow(corrected); ok {
			corrected.WorkflowDiscoveryStatus = status
			corrected.TerminalOutcome = outcome
		} else {
			markWorkflowDiscoveryFailed(corrected)
		}
	}
	if corrected.HumanReviewNeeded && len(parseFailures) > 0 {
		corrected.Reason = fmt.Sprintf("%s; %d self-correction turn(s) produced unparseable content: %s",
			corrected.Reason, len(parseFailures), strings.Join(parseFailures, "; "))
	}
	return corrected
}

const maxParseRetries = 2

// retryWorkflowSubmit performs up to maxParseRetries correction attempts when
// the LLM returns text or unparseable JSON instead of calling a submit tool.
// Each retry sends a correction message with examples of both submit tools,
// with only the two submit tools available (prevents re-investigation).
// Returns (result, content): result is nil when retries exhaust. content is
// only non-empty for a genuine submit_result_with_workflow selection -- the
// caller MUST route it through catalog validation (see
// workflowSelectionRetryOrHumanReview), never return result directly as a
// final answer.
func (inv *Investigator) retryWorkflowSubmit(ctx context.Context, lastContent string, history []llm.Message, rcaSummary string, llmCtx LLMInvocationContext) (*katypes.InvestigationResult, string) {
	tokens, correlationID, client, modelName, runtimeParams :=
		llmCtx.Tokens, llmCtx.CorrelationID, llmCtx.Client, llmCtx.ModelName, llmCtx.RuntimeParams
	submitOnlyTools := []llm.ToolDefinition{
		{
			Name:        SubmitResultWithWorkflowToolName,
			Description: "Submit investigation result WITH a selected workflow.",
			Parameters:  parser.WithWorkflowResultSchema(),
		},
		{
			Name:        SubmitResultNoWorkflowToolName,
			Description: "Submit investigation result when NO matching workflow exists.",
			Parameters:  parser.NoWorkflowResultSchema(),
		},
	}

	correctionTemplate := `Your response could not be parsed. You MUST call one of these tools:

1. If a workflow matches: call submit_result_with_workflow with JSON like:
   {"root_cause_analysis":{"summary":"..."},"selected_workflow":{"workflow_id":"...","confidence":0.9},"confidence":0.9}

2. If NO workflow matches: call submit_result_no_workflow with JSON like:
   {"root_cause_analysis":{"summary":"..."},"reasoning":"explanation why no workflow applies"}

Do NOT respond with plain text. You MUST call one of the above tools.`

	retryMessages := make([]llm.Message, len(history))
	copy(retryMessages, history)
	retryMessages = append(retryMessages,
		llm.Message{Role: "assistant", Content: lastContent},
	)

	for attempt := 0; attempt < maxParseRetries; attempt++ {
		if ctx.Err() != nil {
			inv.emitParseRetryDecision(ctx, parseRetryDecisionParams{Phase: katypes.PhaseWorkflowDiscovery, CorrelationID: correlationID, ModelName: modelName, Attempt: attempt + 1, Cancelled: true})
			return nil, ""
		}
		inv.logger.Info("parse-level retry for workflow submit",
			"attempt", attempt+1,
			"max", maxParseRetries,
			"correlation_id", correlationID)

		retryMessages = append(retryMessages, llm.Message{Role: "user", Content: correctionTemplate})
		if budgetResult := inv.workflowSelectionPromptBudgetResult(retryMessages, correlationID); budgetResult != nil {
			return budgetResult, ""
		}

		result, content, updated, ok := inv.attemptWorkflowSubmitRetry(ctx, workflowSubmitRetryParams{
			attempt: attempt, retryMessages: retryMessages, tools: submitOnlyTools, rcaSummary: rcaSummary,
			correlationID: correlationID, modelName: modelName, client: client,
			runtimeParams: runtimeParams, tokens: tokens,
		})
		inv.emitParseRetryDecision(ctx, parseRetryDecisionParams{Phase: katypes.PhaseWorkflowDiscovery, CorrelationID: correlationID, ModelName: modelName, Attempt: attempt + 1, Result: result, Succeeded: ok, Cancelled: ctx.Err() != nil})
		if ctx.Err() != nil {
			return nil, ""
		}
		if ok {
			return result, content
		}
		retryMessages = updated
	}
	return nil, ""
}

// workflowSubmitRetryParams groups the fields needed by
// attemptWorkflowSubmitRetry. Extracted per AGENTS.md's 8+-param
// Options-pattern rule.
type workflowSubmitRetryParams struct {
	attempt       int
	retryMessages []llm.Message
	tools         []llm.ToolDefinition
	rcaSummary    string
	correlationID string
	modelName     string
	client        llm.Client
	runtimeParams llm.RuntimeParams
	tokens        *TokenAccumulator
}

// attemptWorkflowSubmitRetry runs one parse-retry attempt: emits the retry
// audit event, calls the LLM with p.retryMessages (which already include the
// correction message), and classifies any tool calls in the response.
// Returns ok=false with updatedMessages appended for the next attempt when
// the LLM call failed or no submit tool call was recognized. On ok=true,
// content is non-empty only for a genuine submit_result_with_workflow
// selection (see classifyWorkflowSubmitToolCall) -- callers must route it
// through catalog validation, never treat result as final on its own.
func (inv *Investigator) attemptWorkflowSubmitRetry(ctx context.Context, p workflowSubmitRetryParams) (result *katypes.InvestigationResult, content string, updatedMessages []llm.Message, ok bool) {
	inv.emitRetryAudit(ctx, retryAuditParams{
		correlationID: p.correlationID,
		modelName:     p.modelName,
		messages:      p.retryMessages,
		attempt:       p.attempt + 1,
		maxAttempts:   maxParseRetries,
		phase:         katypes.PhaseWorkflowDiscovery,
		retryReason:   "parse_level_correction",
	})

	resp, err := inv.chatOrStream(ctx, p.client, llm.ChatRequest{
		Messages: p.retryMessages,
		Tools:    p.tools,
		Options:  llm.ChatOptions{JSONMode: true, OutputSchema: parser.InvestigationResultSchema()},
	}, p.attempt+1, string(katypes.PhaseWorkflowDiscovery), p.runtimeParams)
	if err != nil {
		inv.logger.Error(err, "retry LLM call failed",
			"correlation_id", p.correlationID)
		return nil, "", p.retryMessages, false
	}
	if p.tokens != nil {
		p.tokens.Add(resp.Usage)
	}
	// #2387: the retry is its own LLM turn on top of the loop-counted turns.
	inv.metricsFor(p.correlationID).IncLLMTurns()
	inv.recordTokenUsage(p.correlationID, resp.Usage)

	// #1634: field name must be "text" (see investigator_loop.go for rationale).
	emitToSink(ctx, session.EventTypeReasoningDelta, p.attempt+1, string(katypes.PhaseWorkflowDiscovery), map[string]interface{}{
		"text":          resp.Message.Content,
		"retry_attempt": p.attempt + 1,
	})
	// #1635 / BR-AI-086 AC10 (see investigator_loop.go for rationale).
	emitReasoningContentEvent(ctx, resp.Message.Reasoning, resp.Message.Content, p.attempt+1, string(katypes.PhaseWorkflowDiscovery))

	retryMessages := p.retryMessages
	if len(resp.ToolCalls) > 0 {
		for _, tc := range resp.ToolCalls {
			toolResult, toolContent, matched := inv.classifyWorkflowSubmitToolCall(tc, p.rcaSummary, p.correlationID)
			if !matched {
				continue
			}
			if toolResult == nil {
				retryMessages = append(retryMessages, resp.Message)
				continue
			}
			return toolResult, toolContent, retryMessages, true
		}
	}

	return nil, "", append(retryMessages, resp.Message), false
}

// classifyWorkflowSubmitToolCall inspects a single tool call from a
// retryWorkflowSubmit LLM response for one of the two submit-tool names.
// Returns matched=true when tc.Name recognized a submit tool; result is nil
// in that case only when SubmitResultWithWorkflowToolName's arguments failed
// to parse, signaling the caller to append resp.Message and keep retrying.
// Returns matched=false when tc.Name did not match either submit tool.
//
// content is only populated (the raw tc.Arguments) for a successfully-parsed
// submit_result_with_workflow call. #1677 follow-up hardening: callers MUST
// route a non-empty content back through resultParser.Parse and
// selfCorrectWorkflowSelection for catalog validation -- result on its own
// must never be treated as an immediately-final answer, or a hallucinated
// workflow_id recovered via this retry path would reach WorkflowExecution
// unvalidated.
func (inv *Investigator) classifyWorkflowSubmitToolCall(tc llm.ToolCall, rcaSummary, correlationID string) (result *katypes.InvestigationResult, content string, matched bool) {
	switch tc.Name {
	case SubmitResultNoWorkflowToolName:
		inv.logger.Info("retry succeeded: submit_result_no_workflow",
			"correlation_id", correlationID)
		result := &katypes.InvestigationResult{
			RCASummary:        rcaSummary,
			HumanReviewNeeded: true,
			HumanReviewReason: "no_matching_workflows",
			Reason:            "LLM used submit_result_no_workflow after retry",
		}
		markWorkflowDiscoveryNoMatch(result)
		return result, "", true
	case SubmitResultWithWorkflowToolName:
		inv.logger.Info("retry succeeded: submit_result_with_workflow",
			"correlation_id", correlationID)
		parsed, parseErr := inv.resultParser.Parse(tc.Arguments)
		if parseErr != nil {
			inv.logger.Error(parseErr, "retry submit_result_with_workflow parse failed",
				"correlation_id", correlationID)
			return nil, "", true
		}
		return parsed, tc.Arguments, true
	}
	return nil, "", false
}
