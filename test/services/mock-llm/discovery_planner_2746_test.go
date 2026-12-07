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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/test/services/mock-llm/conversation"
)

// #2746 facet 2: the scenario's classified action type (crashloop ->
// RestartDeployment) may not intersect the catalog's workflow action type
// (crashloop-rollback-v1 -> RollbackDeployment). The planner must converge on
// the catalog instead of leaving discovery structurally empty: when the
// classified action type's listing is exhausted without membership, retry
// list_workflows with the other action types the catalog advertised
// (BR-MOCK-012, DD-KA-017).
var _ = Describe("#2746: discovery planner intersects the catalog's action types (BR-MOCK-012)", func() {
	const workflowID = "workflow-target"

	listActionsPayload := `{"actionTypes":[{"actionType":"RestartDeployment"},{"actionType":"RollbackDeployment"},{"actionType":"PatchConfiguration"}]}`

	Describe("UT-MOCK-2746-001: retries list_workflows with the next untried catalog action type", func() {
		It("moves past the classified action type when its listing is exhausted without membership", func() {
			plan := conversation.PlanDiscovery(conversation.DiscoveryPlannerInput{
				Transcript: transcript(
					call(listActionsTool), result(listActionsTool, listActionsPayload),
					callWithArgs(`{"action_type":"RestartDeployment"}`),
					result(listWorkflowsTool, `{"workflows":[],"pagination":{"hasNext":false}}`),
				),
				ExpectedWorkflowID: workflowID,
				ActionType:         "RestartDeployment",
			})

			Expect(plan.Kind).To(Equal(conversation.DiscoveryCallTool))
			Expect(plan.ToolName).To(Equal(listWorkflowsTool))
			Expect(plan.Arguments).To(HaveKeyWithValue("action_type", "RollbackDeployment"),
				"the planner must intersect the catalog's advertised action types, not stop at the classification")
		})

		It("does not retry an action type already queried", func() {
			plan := conversation.PlanDiscovery(conversation.DiscoveryPlannerInput{
				Transcript: transcript(
					call(listActionsTool), result(listActionsTool, listActionsPayload),
					callWithArgs(`{"action_type":"RestartDeployment"}`),
					result(listWorkflowsTool, `{"workflows":[],"pagination":{"hasNext":false}}`),
					callWithArgs(`{"action_type":"RollbackDeployment"}`),
					result(listWorkflowsTool, `{"workflows":[],"pagination":{"hasNext":false}}`),
				),
				ExpectedWorkflowID: workflowID,
				ActionType:         "RestartDeployment",
			})

			Expect(plan.Kind).To(Equal(conversation.DiscoveryCallTool))
			Expect(plan.Arguments).To(HaveKeyWithValue("action_type", "PatchConfiguration"),
				"the retry sequence must advance through untried catalog action types only")
		})
	})

	Describe("UT-MOCK-2746-002: exhaustion stays unresolved", func() {
		It("returns unresolved once every catalog action type has been tried", func() {
			plan := conversation.PlanDiscovery(conversation.DiscoveryPlannerInput{
				Transcript: transcript(
					call(listActionsTool), result(listActionsTool, listActionsPayload),
					callWithArgs(`{"action_type":"RestartDeployment"}`),
					result(listWorkflowsTool, `{"workflows":[],"pagination":{"hasNext":false}}`),
					callWithArgs(`{"action_type":"RollbackDeployment"}`),
					result(listWorkflowsTool, `{"workflows":[],"pagination":{"hasNext":false}}`),
					callWithArgs(`{"action_type":"PatchConfiguration"}`),
					result(listWorkflowsTool, `{"workflows":[],"pagination":{"hasNext":false}}`),
				),
				ExpectedWorkflowID: workflowID,
				ActionType:         "RestartDeployment",
			})

			Expect(plan.Kind).To(Equal(conversation.DiscoveryUnresolved))
			Expect(plan.ToolName).NotTo(Equal(getWorkflowTool))
			Expect(plan.ToolName).NotTo(Equal("submit_result_with_workflow"))
		})
	})

	Describe("UT-MOCK-2746-003: regression contracts are preserved", func() {
		It("pagination takes precedence over the action-type retry", func() {
			plan := conversation.PlanDiscovery(conversation.DiscoveryPlannerInput{
				Transcript: transcript(
					call(listActionsTool), result(listActionsTool, listActionsPayload),
					callWithArgs(`{"action_type":"RestartDeployment"}`),
					result(listWorkflowsTool, `{"workflows":[],"pagination":{"hasNext":true,"nextCursor":"cursor-1"}}`),
				),
				ExpectedWorkflowID: workflowID,
				ActionType:         "RestartDeployment",
			})

			Expect(plan.Kind).To(Equal(conversation.DiscoveryCallTool))
			Expect(plan.ToolName).To(Equal(listWorkflowsTool))
			Expect(plan.Arguments).To(HaveKeyWithValue("page", "next"))
			Expect(plan.Arguments).To(HaveKeyWithValue("cursor", "cursor-1"))
			Expect(plan.Arguments).To(HaveKeyWithValue("action_type", "RestartDeployment"))
		})

		It("pages under the action type of the listing that produced the cursor, not the classified type (review r1 finding 3)", func() {
			plan := conversation.PlanDiscovery(conversation.DiscoveryPlannerInput{
				Transcript: transcript(
					call(listActionsTool), result(listActionsTool, listActionsPayload),
					callWithArgs(`{"action_type":"RestartDeployment"}`),
					result(listWorkflowsTool, `{"workflows":[],"pagination":{"hasNext":false}}`),
					callWithArgs(`{"action_type":"RollbackDeployment"}`),
					result(listWorkflowsTool, `{"workflows":[],"pagination":{"hasNext":true,"nextCursor":"rollback-cursor"}}`),
				),
				ExpectedWorkflowID: workflowID,
				ActionType:         "RestartDeployment",
			})

			Expect(plan.Kind).To(Equal(conversation.DiscoveryCallTool))
			Expect(plan.ToolName).To(Equal(listWorkflowsTool))
			Expect(plan.Arguments).To(HaveKeyWithValue("page", "next"))
			Expect(plan.Arguments).To(HaveKeyWithValue("cursor", "rollback-cursor"))
			Expect(plan.Arguments).To(HaveKeyWithValue("action_type", "RollbackDeployment"),
				"KA's cursor is offset-based per listing: paging the classified listing with the retried listing's cursor fetches the wrong page")
		})

		It("stops retrying after the anomaly-budget retry cap (review r1 finding 5)", func() {
			wideCatalog := `{"actionTypes":[{"actionType":"RestartDeployment"},{"actionType":"RollbackDeployment"},{"actionType":"PatchConfiguration"},{"actionType":"ScaleReplicas"},{"actionType":"HelmRollback"}]}`
			plan := conversation.PlanDiscovery(conversation.DiscoveryPlannerInput{
				Transcript: transcript(
					call(listActionsTool), result(listActionsTool, wideCatalog),
					callWithArgs(`{"action_type":"RestartDeployment"}`),
					result(listWorkflowsTool, `{"workflows":[],"pagination":{"hasNext":false}}`),
					callWithArgs(`{"action_type":"RollbackDeployment"}`),
					result(listWorkflowsTool, `{"workflows":[],"pagination":{"hasNext":false}}`),
					callWithArgs(`{"action_type":"PatchConfiguration"}`),
					result(listWorkflowsTool, `{"workflows":[],"pagination":{"hasNext":false}}`),
					callWithArgs(`{"action_type":"ScaleReplicas"}`),
					result(listWorkflowsTool, `{"workflows":[],"pagination":{"hasNext":false}}`),
				),
				ExpectedWorkflowID: workflowID,
				ActionType:         "RestartDeployment",
			})

			Expect(plan.Kind).To(Equal(conversation.DiscoveryUnresolved),
				"the retry sequence must stop before KA's per-tool anomaly budget rejects it")
		})

		It("pairs the page request with the call that produced the cursor when parallel listings interleave (CodeRabbit)", func() {
			callA := conversation.DiscoveryEvent{Kind: conversation.DiscoveryToolCallEvent, ToolName: listWorkflowsTool, ToolCallID: "call-a", Payload: `{"action_type":"RestartDeployment"}`}
			callB := conversation.DiscoveryEvent{Kind: conversation.DiscoveryToolCallEvent, ToolName: listWorkflowsTool, ToolCallID: "call-b", Payload: `{"action_type":"RollbackDeployment"}`}
			// Results arrive in the opposite order of the calls; the cursor
			// belongs to call-b (RollbackDeployment).
			resultA := conversation.DiscoveryEvent{Kind: conversation.DiscoveryToolResultEvent, ToolName: listWorkflowsTool, ToolCallID: "call-a", Payload: `{"workflows":[],"pagination":{"hasNext":false}}`}
			resultB := conversation.DiscoveryEvent{Kind: conversation.DiscoveryToolResultEvent, ToolName: listWorkflowsTool, ToolCallID: "call-b", Payload: `{"workflows":[],"pagination":{"hasNext":true,"nextCursor":"rollback-cursor"}}`}

			plan := conversation.PlanDiscovery(conversation.DiscoveryPlannerInput{
				Transcript: transcript(
					call(listActionsTool), result(listActionsTool, listActionsPayload),
					callA, callB, resultA, resultB,
				),
				ExpectedWorkflowID: workflowID,
				ActionType:         "RestartDeployment",
			})

			Expect(plan.Kind).To(Equal(conversation.DiscoveryCallTool))
			Expect(plan.ToolName).To(Equal(listWorkflowsTool))
			Expect(plan.Arguments).To(HaveKeyWithValue("cursor", "rollback-cursor"))
			Expect(plan.Arguments).To(HaveKeyWithValue("action_type", "RollbackDeployment"),
				"the ToolCallID pairing must bind the cursor to its producing listing, not the latest call event")
		})

		It("returns unresolved when the result's call_id is absent from the echoed history (CodeRabbit push-back)", func() {
			// Defense-in-depth: the shipped OpenAI adapter drops tool
			// messages whose ID has no matching call, so this shape cannot
			// reach the planner through it — the planner still fails closed
			// rather than guessing the cursor owner.
			orphanResult := conversation.DiscoveryEvent{Kind: conversation.DiscoveryToolResultEvent, ToolName: listWorkflowsTool, ToolCallID: "call-pruned", Payload: `{"workflows":[],"pagination":{"hasNext":true,"nextCursor":"cursor-orphan"}}`}

			plan := conversation.PlanDiscovery(conversation.DiscoveryPlannerInput{
				Transcript: transcript(
					call(listActionsTool), result(listActionsTool, listActionsPayload),
					callWithArgs(`{"action_type":"RollbackDeployment"}`),
					orphanResult,
				),
				ExpectedWorkflowID: workflowID,
				ActionType:         "RestartDeployment",
			})

			Expect(plan.Kind).To(Equal(conversation.DiscoveryUnresolved),
				"an unmatched call_id leaves the cursor owner unidentified — unresolved, never a classified-type guess")
			Expect(plan.Reason).To(ContainSubstring("cannot be identified"))
		})

		It("pairs reversed results with their producing calls by ToolCallID (CodeRabbit push-back)", func() {
			// Calls A then B; results arrive B then A — the cursor belongs to
			// callA (RestartDeployment). The ToolCallID pairing must bind the
			// cursor to its producing call, not to the latest call.
			callA := conversation.DiscoveryEvent{Kind: conversation.DiscoveryToolCallEvent, ToolName: listWorkflowsTool, ToolCallID: "call-a", Payload: `{"action_type":"RestartDeployment"}`}
			callB := conversation.DiscoveryEvent{Kind: conversation.DiscoveryToolCallEvent, ToolName: listWorkflowsTool, ToolCallID: "call-b", Payload: `{"action_type":"RollbackDeployment"}`}
			resultB := conversation.DiscoveryEvent{Kind: conversation.DiscoveryToolResultEvent, ToolName: listWorkflowsTool, ToolCallID: "call-b", Payload: `{"workflows":[],"pagination":{"hasNext":false}}`}
			resultA := conversation.DiscoveryEvent{Kind: conversation.DiscoveryToolResultEvent, ToolName: listWorkflowsTool, ToolCallID: "call-a", Payload: `{"workflows":[],"pagination":{"hasNext":true,"nextCursor":"restart-cursor"}}`}

			plan := conversation.PlanDiscovery(conversation.DiscoveryPlannerInput{
				Transcript: transcript(
					call(listActionsTool), result(listActionsTool, listActionsPayload),
					callA, callB, resultB, resultA,
				),
				ExpectedWorkflowID: workflowID,
				ActionType:         "RestartDeployment",
			})

			Expect(plan.Kind).To(Equal(conversation.DiscoveryCallTool))
			Expect(plan.Arguments).To(HaveKeyWithValue("cursor", "restart-cursor"))
			Expect(plan.Arguments).To(HaveKeyWithValue("action_type", "RestartDeployment"),
				"the reversed result's cursor must page under its own producing call's action type")
		})

		It("returns unresolved when a matched call's arguments are undecodable (CodeRabbit push-back)", func() {
			callUndecodable := conversation.DiscoveryEvent{Kind: conversation.DiscoveryToolCallEvent, ToolName: listWorkflowsTool, ToolCallID: "call-x", Payload: ""}
			resultCursor := conversation.DiscoveryEvent{Kind: conversation.DiscoveryToolResultEvent, ToolName: listWorkflowsTool, ToolCallID: "call-x", Payload: `{"workflows":[],"pagination":{"hasNext":true,"nextCursor":"cursor-x"}}`}

			plan := conversation.PlanDiscovery(conversation.DiscoveryPlannerInput{
				Transcript: transcript(
					call(listActionsTool), result(listActionsTool, listActionsPayload),
					callUndecodable, resultCursor,
				),
				ExpectedWorkflowID: workflowID,
				ActionType:         "RestartDeployment",
			})

			Expect(plan.Kind).To(Equal(conversation.DiscoveryUnresolved),
				"the owner is identified but its action type is not — paging cannot be formed safely")
		})

		It("identifies the producing call by window ownership when a call follows the latest result (CodeRabbit push-back)", func() {
			// No ToolCallIDs (Gemini shape). The call after the latest result
			// belongs to an in-flight listing and is excluded; the producing
			// call is the unique call in the window before the result.
			plan := conversation.PlanDiscovery(conversation.DiscoveryPlannerInput{
				Transcript: transcript(
					call(listActionsTool), result(listActionsTool, listActionsPayload),
					callWithArgs(`{"action_type":"RestartDeployment"}`),
					result(listWorkflowsTool, `{"workflows":[],"pagination":{"hasNext":true,"nextCursor":"cursor-early"}}`),
					callWithArgs(`{"action_type":"RollbackDeployment"}`),
				),
				ExpectedWorkflowID: workflowID,
				ActionType:         "RestartDeployment",
			})

			Expect(plan.Kind).To(Equal(conversation.DiscoveryCallTool))
			Expect(plan.Arguments).To(HaveKeyWithValue("cursor", "cursor-early"))
			Expect(plan.Arguments).To(HaveKeyWithValue("action_type", "RestartDeployment"),
				"window ownership: the unique call before the result is the producer; the later call is in-flight")
		})

		It("returns unresolved for reversed no-ID parallel listings (CodeRabbit push-back)", func() {
			// No ToolCallIDs (Gemini shape): calls A then B, results B then A.
			// Both calls precede the earlier result, so the window between
			// the two results holds ZERO calls — the cursor's owner cannot
			// be identified, and the planner goes unresolved rather than
			// cross-pairing.
			plan := conversation.PlanDiscovery(conversation.DiscoveryPlannerInput{
				Transcript: transcript(
					call(listActionsTool), result(listActionsTool, listActionsPayload),
					callWithArgs(`{"action_type":"RestartDeployment"}`),
					callWithArgs(`{"action_type":"RollbackDeployment"}`),
					result(listWorkflowsTool, `{"workflows":[],"pagination":{"hasNext":false}}`),
					result(listWorkflowsTool, `{"workflows":[],"pagination":{"hasNext":true,"nextCursor":"cursor-ambiguous"}}`),
				),
				ExpectedWorkflowID: workflowID,
				ActionType:         "RestartDeployment",
			})

			Expect(plan.Kind).To(Equal(conversation.DiscoveryUnresolved),
				"a preceding call does not establish ownership when its result cannot be tied to it")
			Expect(plan.Reason).To(ContainSubstring("cannot be identified"))
		})

		It("returns unresolved when two calls share the window before the cursor's result (CodeRabbit push-back)", func() {
			// No ToolCallIDs (Gemini shape): two calls issued between
			// consecutive results, only the later result arrived — the
			// window holds TWO calls and the cursor's owner is ambiguous.
			plan := conversation.PlanDiscovery(conversation.DiscoveryPlannerInput{
				Transcript: transcript(
					call(listActionsTool), result(listActionsTool, listActionsPayload),
					callWithArgs(`{"action_type":"RestartDeployment"}`),
					result(listWorkflowsTool, `{"workflows":[],"pagination":{"hasNext":false}}`),
					callWithArgs(`{"action_type":"RollbackDeployment"}`),
					callWithArgs(`{"action_type":"PatchConfiguration"}`),
					result(listWorkflowsTool, `{"workflows":[],"pagination":{"hasNext":true,"nextCursor":"cursor-two-calls"}}`),
				),
				ExpectedWorkflowID: workflowID,
				ActionType:         "RestartDeployment",
			})

			Expect(plan.Kind).To(Equal(conversation.DiscoveryUnresolved),
				"two candidate producers in the window — ownership is ambiguous")
			Expect(plan.Reason).To(ContainSubstring("cannot be identified"))
		})

		It("an empty actionTypes payload keeps the unresolved contract (UT-MOCK-2442-004 shape)", func() {
			plan := conversation.PlanDiscovery(conversation.DiscoveryPlannerInput{
				Transcript: transcript(
					call(listActionsTool), result(listActionsTool, `{}`),
					call(listWorkflowsTool), result(listWorkflowsTool, `{"workflows":[],"pagination":{"hasNext":false}}`),
				),
				ExpectedWorkflowID: workflowID,
			})

			Expect(plan.Kind).To(Equal(conversation.DiscoveryUnresolved))
			Expect(plan.Reason).To(ContainSubstring("not returned"))
		})

		It("membership found under a retried action type proceeds to get_workflow", func() {
			plan := conversation.PlanDiscovery(conversation.DiscoveryPlannerInput{
				Transcript: transcript(
					call(listActionsTool), result(listActionsTool, listActionsPayload),
					callWithArgs(`{"action_type":"RestartDeployment"}`),
					result(listWorkflowsTool, `{"workflows":[],"pagination":{"hasNext":false}}`),
					callWithArgs(`{"action_type":"RollbackDeployment"}`),
					result(listWorkflowsTool, `{"workflows":[{"workflowId":"workflow-target"}]}`),
				),
				ExpectedWorkflowID: workflowID,
				ActionType:         "RestartDeployment",
			})

			Expect(plan.Kind).To(Equal(conversation.DiscoveryCallTool))
			Expect(plan.ToolName).To(Equal(getWorkflowTool))
			Expect(plan.Arguments).To(HaveKeyWithValue("workflow_id", workflowID))
		})
	})
})

func callWithArgs(args string) conversation.DiscoveryEvent {
	return conversation.DiscoveryEvent{
		Kind:     conversation.DiscoveryToolCallEvent,
		ToolName: listWorkflowsTool,
		Payload:  args,
	}
}
