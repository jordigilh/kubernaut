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
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
)

// BedrockInputSchema keeps a parameterless tool explicit on both protocols.
// Claude requires input_schema and the SDK omits the zero value.
func (t ToolDefinition) BedrockInputSchema() json.RawMessage {
	if len(t.Parameters) == 0 {
		return json.RawMessage(`{"type":"object","properties":{}}`)
	}
	return t.Parameters
}

// BedrockToolSchemas holds the input contracts for a single request.
type BedrockToolSchemas map[string]*jsonschema.Resolved

// ResolveBedrockTools checks every offered schema before inference, even
// when a model would never have called the affected tool. Resolution is
// local only. Parser and resolver error strings may contain schema values.
func ResolveBedrockTools(defs []ToolDefinition) (BedrockToolSchemas, error) {
	schemas := make(BedrockToolSchemas, len(defs))
	for _, tool := range defs {
		resolved, err := resolveToolSchema(tool.BedrockInputSchema())
		if err != nil {
			return nil, MarkNonRetryable(fmt.Errorf("bedrock: invalid schema for tool %q: %w", tool.Name, err))
		}
		schemas[tool.Name] = resolved
	}
	return schemas, nil
}

func resolveToolSchema(raw json.RawMessage) (*jsonschema.Resolved, error) {
	var schema jsonschema.Schema
	if err := json.Unmarshal(raw, &schema); err != nil {
		if syntax, ok := errors.AsType[*json.SyntaxError](err); ok {
			return nil, fmt.Errorf("invalid JSON at byte %d", syntax.Offset)
		}
		return nil, errors.New("invalid JSON Schema keyword value")
	}
	if schema.Type != "object" {
		return nil, errors.New("expected an object input schema")
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		return nil, errors.New("cannot resolve schema constraints or local references")
	}
	return resolved, nil
}

// CheckToolTurn validates the entire assistant turn before KA can start any
// of its concurrent tool calls. Never include model arguments in errors.
func CheckToolTurn(reply ChatResponse, offered BedrockToolSchemas) (ChatResponse, error) {
	if len(reply.ToolCalls) == 0 {
		switch reply.FinishReason {
		case FinishReasonStop, FinishReasonLength:
			return reply, nil
		case "content_filter", "refusal", "guardrail_interrupted":
			// Avoid treating a refusal as empty success. RCA would try a correction.
			return ChatResponse{}, MarkNonRetryable(fmt.Errorf("bedrock: model response blocked (%s)", reply.FinishReason))
		default:
			return ChatResponse{}, MarkNonRetryable(fmt.Errorf("unexpected Bedrock finish without tool calls"))
		}
	}
	if reply.FinishReason != FinishReasonToolCalls {
		return ChatResponse{}, MarkNonRetryable(fmt.Errorf("bedrock: returned tools without a successful tool stop"))
	}
	seen := make(map[string]bool, len(reply.ToolCalls))
	for i, call := range reply.ToolCalls {
		if strings.TrimSpace(call.ID) == "" || seen[call.ID] {
			return ChatResponse{}, MarkNonRetryable(fmt.Errorf("tool call %d has a missing or duplicate id", i))
		}
		seen[call.ID] = true
		schema, ok := offered[call.Name]
		if !ok {
			return ChatResponse{}, MarkNonRetryable(fmt.Errorf("tool call %d was not offered for this turn", i))
		}
		if err := validateToolInput(schema, call.Arguments); err != nil {
			return ChatResponse{}, MarkNonRetryable(fmt.Errorf("tool call %d (%q): %w", i, call.Name, err))
		}
	}
	return reply, nil
}

func validateToolInput(schema *jsonschema.Resolved, arguments string) error {
	var input map[string]any
	decoder := json.NewDecoder(strings.NewReader(arguments))
	decoder.UseNumber() // Keep fractional arguments from rounding into integers.
	if err := decoder.Decode(&input); err != nil || input == nil {
		return fmt.Errorf("expected a JSON object")
	}
	if err := decoder.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return fmt.Errorf("expected a single JSON object")
	}
	if schema == nil || schema.Validate(input) != nil {
		return fmt.Errorf("arguments do not match the tool schema")
	}
	return nil
}
