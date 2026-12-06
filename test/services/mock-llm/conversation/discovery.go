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
package conversation

import (
	"encoding/json"
	"strings"
)

// DiscoveryEventKind identifies a provider-neutral conversation event.
type DiscoveryEventKind string

const (
	DiscoverySystemContentEvent    DiscoveryEventKind = "system_content"
	DiscoveryUserContentEvent      DiscoveryEventKind = "user_content"
	DiscoveryAssistantContentEvent DiscoveryEventKind = "assistant_content"
	DiscoveryToolCallEvent         DiscoveryEventKind = "tool_call"
	DiscoveryToolResultEvent       DiscoveryEventKind = "tool_result"
)

// DiscoveryEvent is the provider-neutral representation of conversation content,
// tool calls, and tool results. Payload contains text or serialized tool data.
type DiscoveryEvent struct {
	Kind       DiscoveryEventKind
	ToolName   string
	ToolCallID string
	Payload    string
}

// DiscoveryTranscript contains only the request data needed by the discovery planner.
// It is reconstructed from each request and never stored by the server.
type DiscoveryTranscript struct {
	AdvertisedTools []string
	Events          []DiscoveryEvent
}

// DiscoveryPlannerInput configures one stateless discovery decision.
type DiscoveryPlannerInput struct {
	Transcript         DiscoveryTranscript
	ExpectedWorkflowID string
	ActionType         string
	HasResourceContext bool
}

// DiscoveryPlanKind identifies the semantic response requested from a provider adapter.
type DiscoveryPlanKind string

const (
	DiscoveryCallTool   DiscoveryPlanKind = "call_tool"
	DiscoveryComplete   DiscoveryPlanKind = "complete"
	DiscoveryUnresolved DiscoveryPlanKind = "unresolved"
)

// DiscoveryPlan is the provider-neutral result of one discovery decision.
type DiscoveryPlan struct {
	Kind      DiscoveryPlanKind
	ToolName  string
	Arguments map[string]interface{}
	Reason    string
}

// listWorkflowsToolName is the KA catalog tool the planner drives; shared by
// the plan, retry, and action-type-derivation paths.
const listWorkflowsToolName = "list_workflows"

// PlanDiscovery advances DD-KA-017 from the complete request transcript.
// Membership is derived only from list_workflows results. The get_workflow result
// is intentionally read-only and cannot expand the membership set.
func PlanDiscovery(input DiscoveryPlannerInput) DiscoveryPlan {
	if !advertisedTool(input.Transcript, "list_available_actions") {
		return unresolvedDiscovery("list_available_actions is not advertised")
	}
	if hasToolResult(input.Transcript, "get_workflow") &&
		!workflowWasListed(input.Transcript, input.ExpectedWorkflowID) {
		return unresolvedDiscovery("get_workflow cannot establish discovery membership")
	}
	if !hasToolResult(input.Transcript, "list_available_actions") {
		if input.HasResourceContext && !hasToolResult(input.Transcript, "get_resource_context") {
			return planDiscoveryTool(input.Transcript, "get_resource_context", nil)
		}
		return planDiscoveryTool(input.Transcript, "list_available_actions", nil)
	}

	listResult, hasListResult := latestToolResult(input.Transcript, listWorkflowsToolName)
	if !hasListResult {
		return planDiscoveryTool(input.Transcript, listWorkflowsToolName, map[string]interface{}{
			"action_type": normalizedActionType(input.ActionType),
		})
	}

	if input.ExpectedWorkflowID == "" {
		return unresolvedDiscovery("workflow target is not configured")
	}

	membershipFound := workflowWasListed(input.Transcript, input.ExpectedWorkflowID)
	if membershipFound {
		if hasToolResult(input.Transcript, "get_workflow") {
			return DiscoveryPlan{Kind: DiscoveryComplete}
		}
		return planDiscoveryTool(input.Transcript, "get_workflow", map[string]interface{}{
			"workflow_id": input.ExpectedWorkflowID,
		})
	}

	result, valid := decodePlannerWorkflowDiscoveryResult(listResult.Payload)
	if !valid {
		return unresolvedDiscovery("invalid list_workflows result")
	}
	if result.Pagination.HasNext && result.Pagination.NextCursor != "" {
		// #2746 review r1 finding 3 + CodeRabbit: the cursor belongs to the
		// listing that produced it — after an action-type retry, that
		// listing's action type can differ from the scenario's classified
		// type, and KA's cursor is offset-based, so paging the classified
		// listing with the retried cursor fetches the wrong page. Pair the
		// page request with the call that produced the cursor:
		// OpenAI transcripts pair exactly by ToolCallID; Gemini transcripts
		// (no event IDs) use the order-guarded latest call — see
		// actionTypeOwningCursor for both contracts.
		return planDiscoveryTool(input.Transcript, listWorkflowsToolName, map[string]interface{}{
			"action_type": actionTypeOwningCursor(input.Transcript, listResult, input.ActionType),
			"page":        "next",
			"cursor":      result.Pagination.NextCursor,
		})
	}
	// #2746: the scenario's classified action type may not intersect the
	// catalog's workflow action types (crashloop signals classify as
	// RestartDeployment while the catalog's crashloop rollback workflow
	// carries RollbackDeployment). Converge on the catalog instead of leaving
	// discovery structurally empty: retry list_workflows with the next
	// untried action type the catalog advertised via list_available_actions.
	if retryActionType := nextUntriedActionType(input.Transcript, normalizedActionType(input.ActionType)); retryActionType != "" {
		return planDiscoveryTool(input.Transcript, listWorkflowsToolName, map[string]interface{}{
			"action_type": retryActionType,
		})
	}
	return unresolvedDiscovery("workflow target was not returned by list_workflows")
}

// actionTypeOwningCursor returns the action type of the list_workflows call
// that produced the cursor-bearing result, following the CodeRabbit pairing
// contract:
//   - OpenAI transcripts: the result's ToolCallID identifies the producing
//     call exactly, even when parallel listings interleave. A matched call
//     with undecodable arguments falls back to the classified type (the
//     cursor's owner is known, its action type is not); a result whose
//     call_id is absent from the echoed history (pruned message, partial
//     echo) also falls back to the classified type — never another listing's
//     type.
//   - Gemini transcripts (no IDs on either event): the explicit choice is an
//     order guard — the latest list_workflows call is the producing call
//     only when it precedes the latest list_workflows result in event order.
//     A call after the latest result belongs to a different, in-flight
//     listing; the cursor's producer is then unidentified, and the
//     classified type is used rather than a cross-pair.
//
// When no identifiable producing call exists (planner-unit fixtures, no call
// events at all), the classified type is used.
func actionTypeOwningCursor(transcript DiscoveryTranscript, listResult DiscoveryEvent, classified string) string {
	if listResult.ToolCallID != "" {
		return actionTypeForIDBearingResult(transcript, listResult.ToolCallID, classified)
	}
	return actionTypeForNoIDResult(transcript, classified)
}

// actionTypeForIDBearingResult implements the OpenAI pairing: the result's
// ToolCallID identifies the producing call exactly, even when parallel
// listings interleave. A matched call with undecodable arguments, or a
// call_id absent from the echoed history (pruned message, partial echo),
// falls back to the classified type — never another listing's type.
func actionTypeForIDBearingResult(transcript DiscoveryTranscript, callID, classified string) string {
	for _, event := range transcript.Events {
		if event.Kind != DiscoveryToolCallEvent || event.ToolName != listWorkflowsToolName {
			continue
		}
		if event.ToolCallID != callID {
			continue
		}
		if actionType := decodePlannerActionTypeArgument(event.Payload); actionType != "" {
			return actionType
		}
		// The producing call is identified but its arguments are not
		// decodable — an older call's action type belongs to a different
		// listing and must not be used.
		return normalizedActionType(classified)
	}
	// The result references a call_id absent from the echoed history. The
	// producing listing cannot be identified, and the latest OTHER call
	// belongs to a different listing — fall back to the classified type,
	// never a cross-pair (plan-review finding 3).
	return normalizedActionType(classified)
}

// actionTypeForNoIDResult implements the explicit Gemini choice (no event
// IDs on that wire) as an order guard: the latest list_workflows call is the
// producing call only when it PRECEDES the latest list_workflows result in
// event order. A call after the latest result belongs to a different,
// in-flight listing whose result has not arrived; the cursor's producer is
// then unidentified among the earlier calls, so the classified type is used
// rather than a cross-pair (plan-review finding 4).
func actionTypeForNoIDResult(transcript DiscoveryTranscript, classified string) string {
	resultIdx := latestListedEventIndex(transcript, DiscoveryToolResultEvent)
	callIdx := latestListedEventIndex(transcript, DiscoveryToolCallEvent)
	if callIdx >= 0 && resultIdx >= 0 && callIdx < resultIdx {
		if actionType := decodePlannerActionTypeArgument(transcript.Events[callIdx].Payload); actionType != "" {
			return actionType
		}
	}
	return normalizedActionType(classified)
}

// latestListedEventIndex returns the index of the most recent list_workflows
// event of the given kind, or -1 when none exists.
func latestListedEventIndex(transcript DiscoveryTranscript, kind DiscoveryEventKind) int {
	for i := len(transcript.Events) - 1; i >= 0; i-- {
		event := transcript.Events[i]
		if event.Kind == kind && event.ToolName == listWorkflowsToolName {
			return i
		}
	}
	return -1
}

// maxActionTypeRetries caps how many catalog-advertised action types the
// planner retries after the classified listing is exhausted (#2746 review r1
// finding 5): every retry is a non-cursor list_workflows call, and KA's
// per-tool anomaly budget (MaxToolCallsPerTool) counts each one, so an
// unbounded sweep of a large catalog would be rejected mid-sequence by the
// anomaly detector in real lanes.
const maxActionTypeRetries = 3

// nextUntriedActionType returns the first catalog-advertised action type that
// has not been queried yet, or "" when every advertised action type is
// exhausted or the retry cap is reached. The classified action type counts as
// tried even when its list_workflows call event carries no decodable
// arguments (older transcripts and planner-unit fixtures), so the retry
// sequence can never loop on it.
//
// Page-1 bound (#2746 review r1 finding 4): only the action types advertised
// on the first list_available_actions page are considered. KA paginates that
// tool for catalogs with more entries than the default page limit; following
// that pagination is deliberately out of scope because each additional call
// also consumes the per-tool anomaly budget — the classified type and the
// common crashloop mismatch (RestartDeployment vs RollbackDeployment) are
// always on page 1.
func nextUntriedActionType(transcript DiscoveryTranscript, classified string) string {
	tried := make(map[string]bool, 4)
	if classified != "" {
		tried[classified] = true
	}
	retries := 0
	for _, event := range transcript.Events {
		if event.Kind != DiscoveryToolCallEvent || event.ToolName != listWorkflowsToolName {
			continue
		}
		if actionType := decodePlannerActionTypeArgument(event.Payload); actionType != "" {
			if !tried[actionType] {
				retries++
			}
			tried[actionType] = true
		}
	}
	actions, ok := latestToolResult(transcript, "list_available_actions")
	if !ok {
		return ""
	}
	for _, actionType := range decodePlannerActionTypeEntries(actions.Payload) {
		if tried[actionType] {
			continue
		}
		if retries >= maxActionTypeRetries {
			return ""
		}
		return actionType
	}
	return ""
}

func callDiscoveryTool(name string, args map[string]interface{}) DiscoveryPlan {
	return DiscoveryPlan{Kind: DiscoveryCallTool, ToolName: name, Arguments: args}
}

func planDiscoveryTool(transcript DiscoveryTranscript, name string, args map[string]interface{}) DiscoveryPlan {
	if !advertisedTool(transcript, name) {
		return unresolvedDiscovery(name + " is not advertised")
	}
	return callDiscoveryTool(name, args)
}

func advertisedTool(transcript DiscoveryTranscript, name string) bool {
	for _, advertised := range transcript.AdvertisedTools {
		if advertised == name {
			return true
		}
	}
	return false
}

func unresolvedDiscovery(reason string) DiscoveryPlan {
	return DiscoveryPlan{Kind: DiscoveryUnresolved, Reason: reason}
}

func normalizedActionType(actionType string) string {
	if actionType == "" {
		return "remediation"
	}
	return actionType
}

func hasToolResult(transcript DiscoveryTranscript, name string) bool {
	_, found := latestToolResult(transcript, name)
	return found
}

func latestToolResult(transcript DiscoveryTranscript, name string) (DiscoveryEvent, bool) {
	for i := len(transcript.Events) - 1; i >= 0; i-- {
		event := transcript.Events[i]
		if event.Kind == DiscoveryToolResultEvent && event.ToolName == name {
			return event, true
		}
	}
	return DiscoveryEvent{}, false
}

func workflowWasListed(transcript DiscoveryTranscript, expectedID string) bool {
	for _, event := range transcript.Events {
		if event.Kind != DiscoveryToolResultEvent || event.ToolName != listWorkflowsToolName {
			continue
		}
		result, valid := decodePlannerWorkflowDiscoveryResult(event.Payload)
		if !valid {
			continue
		}
		for _, workflow := range result.Workflows {
			if workflow.WorkflowID == expectedID || workflow.WorkflowIDSnake == expectedID {
				return true
			}
		}
	}
	return false
}

type plannerWorkflowDiscoveryResult struct {
	Workflows  []plannerWorkflowDiscoveryEntry `json:"workflows"`
	Pagination plannerWorkflowDiscoveryPage    `json:"pagination"`
}

type plannerWorkflowDiscoveryEntry struct {
	WorkflowID      string `json:"workflowId"`
	WorkflowIDSnake string `json:"workflow_id"`
}

type plannerWorkflowDiscoveryPage struct {
	HasNext         bool   `json:"hasNext"`
	HasNextSnake    bool   `json:"has_next"`
	NextCursor      string `json:"nextCursor"`
	NextCursorSnake string `json:"next_cursor"`
}

func (p plannerWorkflowDiscoveryPage) hasNext() bool {
	return p.HasNext || p.HasNextSnake
}

func (p plannerWorkflowDiscoveryPage) cursor() string {
	if p.NextCursor != "" {
		return p.NextCursor
	}
	return p.NextCursorSnake
}

func decodePlannerWorkflowDiscoveryResult(payload string) (plannerWorkflowDiscoveryResult, bool) {
	payload = strings.TrimSpace(payload)
	if payload == "" {
		return plannerWorkflowDiscoveryResult{}, false
	}
	if start := strings.Index(payload, "{"); start >= 0 {
		payload = payload[start:]
	}
	var result plannerWorkflowDiscoveryResult
	if err := json.Unmarshal([]byte(payload), &result); err != nil {
		return plannerWorkflowDiscoveryResult{}, false
	}
	if result.Pagination.hasNext() && result.Pagination.cursor() != "" {
		result.Pagination.HasNext = true
		result.Pagination.NextCursor = result.Pagination.cursor()
	}
	return result, true
}

// plannerActionTypeList mirrors the list_available_actions result shape
// ({"actionTypes":[{"actionType":"..."},...]}) the KA catalog tool returns.
type plannerActionTypeList struct {
	ActionTypes []plannerActionTypeEntry `json:"actionTypes"`
}

type plannerActionTypeEntry struct {
	ActionType      string `json:"actionType"`
	ActionTypeSnake string `json:"action_type"`
}

// decodePlannerActionTypeEntries extracts the catalog's advertised action
// types from a list_available_actions payload. Malformed or empty payloads
// yield no candidates, preserving the unresolved contract.
func decodePlannerActionTypeEntries(payload string) []string {
	payload = strings.TrimSpace(payload)
	if payload == "" {
		return nil
	}
	if start := strings.Index(payload, "{"); start >= 0 {
		payload = payload[start:]
	}
	var list plannerActionTypeList
	if err := json.Unmarshal([]byte(payload), &list); err != nil {
		return nil
	}
	entries := make([]string, 0, len(list.ActionTypes))
	for _, entry := range list.ActionTypes {
		name := entry.ActionType
		if name == "" {
			name = entry.ActionTypeSnake
		}
		if name != "" {
			entries = append(entries, name)
		}
	}
	return entries
}

// decodePlannerActionTypeArgument extracts the action_type argument from a
// list_workflows tool-call event payload (serialized call arguments).
func decodePlannerActionTypeArgument(payload string) string {
	payload = strings.TrimSpace(payload)
	if payload == "" {
		return ""
	}
	if start := strings.Index(payload, "{"); start >= 0 {
		payload = payload[start:]
	}
	var args struct {
		ActionType      string `json:"action_type"`
		ActionTypeCamel string `json:"actionType"`
	}
	if err := json.Unmarshal([]byte(payload), &args); err != nil {
		return ""
	}
	if args.ActionType != "" {
		return args.ActionType
	}
	return args.ActionTypeCamel
}
