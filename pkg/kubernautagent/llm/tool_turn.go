/*
Copyright 2026 Kubernaut Contributors.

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

package llm

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
)

// CheckToolTurn validates the entire assistant turn before KA can start any
// of its concurrent tool calls. Never include model arguments in errors.
func CheckToolTurn(reply ChatResponse, offered []ToolDefinition) (ChatResponse, error) {
	if len(reply.ToolCalls) == 0 {
		switch reply.FinishReason {
		case FinishReasonStop, FinishReasonLength:
			return reply, nil
		case "content_filter", "refusal", "guardrail_interrupted":
			// Returning an empty success can trigger a second RCA submission.
			return ChatResponse{}, MarkNonRetryable(fmt.Errorf("bedrock: model response blocked (%s)", reply.FinishReason))
		default:
			return ChatResponse{}, MarkNonRetryable(fmt.Errorf("unexpected Bedrock finish without tool calls"))
		}
	}
	if reply.FinishReason != FinishReasonToolCalls {
		return ChatResponse{}, MarkNonRetryable(fmt.Errorf("bedrock: returned tools without a successful tool stop"))
	}
	defs := make(map[string]json.RawMessage, len(offered))
	for _, tool := range offered {
		defs[tool.Name] = tool.Parameters
	}
	seen := make(map[string]bool, len(reply.ToolCalls))
	for i, call := range reply.ToolCalls {
		if strings.TrimSpace(call.ID) == "" || seen[call.ID] {
			return ChatResponse{}, MarkNonRetryable(fmt.Errorf("tool call %d has a missing or duplicate id", i))
		}
		seen[call.ID] = true
		params, ok := defs[call.Name]
		if !ok {
			return ChatResponse{}, MarkNonRetryable(fmt.Errorf("tool call %d was not offered for this turn", i))
		}
		if err := validateToolInput(params, call.Arguments); err != nil {
			return ChatResponse{}, MarkNonRetryable(fmt.Errorf("tool call %d: %w", i, err))
		}
	}
	return reply, nil
}

func validateToolInput(params json.RawMessage, arguments string) error {
	var input map[string]any
	if err := json.Unmarshal([]byte(arguments), &input); err != nil || input == nil {
		return fmt.Errorf("expected a JSON object")
	}
	if len(params) == 0 {
		return nil
	}
	var schema jsonschema.Schema
	if err := json.Unmarshal(params, &schema); err != nil {
		return fmt.Errorf("invalid tool schema")
	}
	// Local schema resolution only. No network loader is configured.
	resolved, err := schema.Resolve(nil)
	if err != nil {
		return fmt.Errorf("cannot resolve tool schema")
	}
	if errValidate := resolved.Validate(input); errValidate != nil {
		return fmt.Errorf("arguments do not match the tool schema")
	}
	return nil
}
