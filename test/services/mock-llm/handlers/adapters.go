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
	"fmt"

	openai "github.com/jordigilh/kubernaut/pkg/shared/types/openai"
	"github.com/jordigilh/kubernaut/test/services/mock-llm/conversation"
	"github.com/jordigilh/kubernaut/test/services/mock-llm/response"
)

const (
	openAIToolMessageRole = "tool"
	userMessageRole       = "user"
)

// NormalizeOpenAITranscript converts an OpenAI Chat Completions request into the
// provider-neutral transcript consumed by the discovery planner.
func NormalizeOpenAITranscript(req openai.ChatCompletionRequest) conversation.DiscoveryTranscript {
	transcript := conversation.DiscoveryTranscript{AdvertisedTools: openAIToolNames(req.Tools)}
	toolNamesByID := make(map[string]string)
	pendingNames := make([]string, 0)

	for _, message := range req.Messages {
		if message.Role != openAIToolMessageRole && message.Content != nil && *message.Content != "" {
			if kind, ok := discoveryContentEventKind(message.Role); ok {
				transcript.Events = append(transcript.Events, conversation.DiscoveryEvent{
					Kind:    kind,
					Payload: *message.Content,
				})
			}
		}
		if message.Role == "assistant" && len(message.ToolCalls) > 0 {
			pendingNames = pendingNames[:0]
			for _, toolCall := range message.ToolCalls {
				toolNamesByID[toolCall.ID] = toolCall.Function.Name
				pendingNames = append(pendingNames, toolCall.Function.Name)
				// #2746: the planner needs the list_workflows action_type
				// argument to know which action types were already queried.
				transcript.Events = append(transcript.Events, conversation.DiscoveryEvent{
					Kind:       conversation.DiscoveryToolCallEvent,
					ToolName:   toolCall.Function.Name,
					ToolCallID: toolCall.ID,
					Payload:    toolCall.Function.Arguments,
				})
			}
			continue
		}
		if message.Role != openAIToolMessageRole {
			continue
		}

		toolName := toolNamesByID[message.ToolCallID]
		if message.ToolCallID == "" && len(pendingNames) > 0 {
			toolName = pendingNames[0]
			pendingNames = pendingNames[1:]
		}
		if toolName == "" {
			continue
		}
		payload := ""
		if message.Content != nil {
			payload = *message.Content
		}
		transcript.Events = append(transcript.Events, conversation.DiscoveryEvent{
			Kind:       conversation.DiscoveryToolResultEvent,
			ToolName:   toolName,
			ToolCallID: message.ToolCallID,
			Payload:    payload,
		})
	}

	return transcript
}

// NormalizeGeminiTranscript converts Gemini function-call content into the
// provider-neutral transcript consumed by the discovery planner.
func NormalizeGeminiTranscript(contents []response.GeminiContent, tools []response.GeminiToolDecl, systemInstructions ...response.GeminiContent) (conversation.DiscoveryTranscript, error) {
	transcript := conversation.DiscoveryTranscript{AdvertisedTools: geminiToolNames(tools)}
	for _, content := range systemInstructions {
		appendGeminiTextEvents(&transcript, content)
	}
	for _, content := range contents {
		appendGeminiTextEvents(&transcript, content)
		for _, part := range content.Parts {
			if part.FunctionCall != nil {
				// #2746: serialize the call arguments so the planner can see
				// which list_workflows action types were already queried.
				// json.Marshal of an already-decoded JSON map cannot fail in
				// practice (no channels/funcs/cycles in decoded JSON); the
				// nil fallback keeps the event, and the planner's
				// latestListedActionType documents the empty-payload
				// degradation.
				args, err := json.Marshal(part.FunctionCall.Args)
				if err != nil {
					args = nil
				}
				transcript.Events = append(transcript.Events, conversation.DiscoveryEvent{
					Kind:     conversation.DiscoveryToolCallEvent,
					ToolName: part.FunctionCall.Name,
					Payload:  string(args),
				})
			}
			if part.FunctionResponse == nil {
				continue
			}
			payload, err := serializeGeminiFunctionResponse(part.FunctionResponse.Response)
			if err != nil {
				return conversation.DiscoveryTranscript{}, err
			}
			transcript.Events = append(transcript.Events, conversation.DiscoveryEvent{
				Kind:     conversation.DiscoveryToolResultEvent,
				ToolName: part.FunctionResponse.Name,
				Payload:  payload,
			})
		}
	}
	return transcript, nil
}

func appendGeminiTextEvents(transcript *conversation.DiscoveryTranscript, content response.GeminiContent) {
	kind, ok := discoveryContentEventKind(content.Role)
	if !ok {
		return
	}
	for _, part := range content.Parts {
		if part.Text == "" {
			continue
		}
		transcript.Events = append(transcript.Events, conversation.DiscoveryEvent{
			Kind:    kind,
			Payload: part.Text,
		})
	}
}

func discoveryContentEventKind(role string) (conversation.DiscoveryEventKind, bool) {
	switch role {
	case "system", "developer":
		return conversation.DiscoverySystemContentEvent, true
	case userMessageRole:
		return conversation.DiscoveryUserContentEvent, true
	case "assistant", "model":
		return conversation.DiscoveryAssistantContentEvent, true
	default:
		return "", false
	}
}

func openAIToolNames(tools []openai.Tool) []string {
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		if tool.Function.Name != "" {
			names = append(names, tool.Function.Name)
		}
	}
	return names
}

func serializeGeminiFunctionResponse(value interface{}) (string, error) {
	if text, ok := value.(string); ok {
		return text, nil
	}
	data, err := json.Marshal(value)
	if err != nil {
		return "", fmt.Errorf("serialize gemini function response: %w", err)
	}
	return string(data), nil
}
