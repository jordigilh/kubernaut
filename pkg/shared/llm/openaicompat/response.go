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

package openaicompat

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
)

// chatCompletionResponse is the non-streaming Chat Completions wire shape.
type chatCompletionResponse struct {
	ID      string                 `json:"id"`
	Object  string                 `json:"object"`
	Model   string                 `json:"model"`
	Choices []chatCompletionChoice `json:"choices"`
	Usage   *chatCompletionUsage   `json:"usage,omitempty"`
}

type chatCompletionChoice struct {
	Index        int                   `json:"index"`
	Message      chatCompletionMessage `json:"message"`
	FinishReason *string               `json:"finish_reason"`
}

type chatCompletionMessage struct {
	Role             string         `json:"role"`
	Content          *string        `json:"content"`
	ReasoningContent string         `json:"reasoning_content,omitempty"`
	ToolCalls        []chatToolCall `json:"tool_calls,omitempty"`
}

type chatToolCall struct {
	ID       string         `json:"id"`
	Type     string         `json:"type"`
	Function chatToolCallFn `json:"function"`
}

type chatToolCallFn struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type chatCompletionUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// mapResponse translates the wire response into the shared Response shape.
func mapResponse(resp *chatCompletionResponse) *Response {
	out := &Response{Message: Message{Role: "assistant"}}

	if len(resp.Choices) > 0 {
		choice := resp.Choices[0]
		if choice.Message.Content != nil {
			out.Message.Content = *choice.Message.Content
		}
		out.Message.Reasoning = choice.Message.ReasoningContent
		for _, tc := range choice.Message.ToolCalls {
			out.Message.ToolCalls = append(out.Message.ToolCalls, ToolCall{
				ID:        tc.ID,
				Name:      tc.Function.Name,
				Arguments: tc.Function.Arguments,
			})
		}
		if choice.FinishReason != nil {
			out.FinishReason = *choice.FinishReason
		}
	}

	if resp.Usage != nil {
		out.Usage = TokenUsage{
			PromptTokens:     resp.Usage.PromptTokens,
			CompletionTokens: resp.Usage.CompletionTokens,
			TotalTokens:      resp.Usage.TotalTokens,
		}
	}
	return out
}

// Streaming wire types.
type chatCompletionChunk struct {
	Error   *json.RawMessage            `json:"error,omitempty"`
	Choices []chatCompletionChunkChoice `json:"choices"`
	// Usage carries the provider-reported token counts. OpenAI-protocol
	// servers send it once, typically as a trailing chunk with empty
	// choices (when stream_options.include_usage is set) or attached to
	// the finish_reason chunk — #2387.
	Usage *chatCompletionUsage `json:"usage,omitempty"`
}

type chatCompletionChunkChoice struct {
	Index        json.RawMessage          `json:"index"`
	Delta        chatCompletionChunkDelta `json:"delta"`
	FinishReason *string                  `json:"finish_reason"`
}

type chatCompletionChunkDelta struct {
	Role             string              `json:"role,omitempty"`
	Content          string              `json:"content,omitempty"`
	ReasoningContent string              `json:"reasoning_content,omitempty"`
	ToolCalls        []chatChunkToolCall `json:"tool_calls,omitempty"`
}

type chatChunkToolCall struct {
	Index    *int            `json:"index"`
	ID       string          `json:"id,omitempty"`
	Function chatChunkToolFn `json:"function"`
}

type chatChunkToolFn struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
}

// toolCallAccumulator accumulates streaming tool-call fragments, which
// OpenAI-protocol servers deliver incrementally (id/name arrive once,
// arguments arrive character-by-character or in small chunks) across
// multiple SSE chunks, indexed by the tool call's position in the response.
type toolCallAccumulator struct {
	id   string
	name string
	args strings.Builder
}

// streamResponse reads the SSE stream, forwarding text deltas via yield and
// emitting the final accumulated Response (as StreamEvent.Final) at stream
// end. The terminal event is deliberately deferred past the finish_reason
// chunk: providers send the usage object in a trailing chunk after it, and
// emitting at finish_reason time would leave Final.Usage permanently zero.
// streamTerminal accumulates one SSE stream's provider-sent usage and its
// deferred terminal event. The terminal event is buffered rather than
// forwarded because providers send the usage object in a trailing chunk
// AFTER the finish_reason chunk — emitting at finish_reason time would
// leave Final.Usage permanently zero — #2387.
type streamTerminal struct {
	usage        TokenUsage
	pending      *StreamEvent
	yield        func(StreamEvent) bool
	bedrock      bool
	assistant    bool
	text         strings.Builder
	usageTrailer bool
}

// BedrockResponseError keeps wire validation in the shared client. KA
// owns retry policy, so the reader does not import the agent's llm package.
type BedrockResponseError struct {
	detail    string
	Retryable bool
}

func (e *BedrockResponseError) Error() string {
	return "openaicompat: bedrock " + e.detail
}

func invalidBedrockResponse(reason string) error {
	return &BedrockResponseError{detail: reason}
}

// Provider text can echo credentials or prompts. Surface only recognized
// codes and types, retaining the default retry policy for unknown errors.
func bedrockServiceError(raw json.RawMessage) error {
	var data struct {
		Code string `json:"code"`
		Type string `json:"type"`
	}
	if err := json.Unmarshal(raw, &data); err == nil {
		for _, kind := range []string{data.Code, data.Type} {
			switch kind {
			case "invalid_request_error", "invalid_api_key", "authentication_error", "permission_error",
				"ValidationException", "AccessDeniedException", "ResourceNotFoundException":
				return &BedrockResponseError{detail: "provider error (" + kind + ")"}
			case "rate_limit_error", "rate_limit_exceeded", "server_error", "overloaded_error",
				"ThrottlingException", "InternalServerException", "ServiceUnavailableException":
				return &BedrockResponseError{detail: "provider error (" + kind + ")", Retryable: true}
			}
		}
	}
	return &BedrockResponseError{detail: "provider error", Retryable: true}
}

// Bedrock returns one choice. Its final usage can follow the finish
// reason, but no additional deltas or errors can complete a tool turn.
func (t *streamTerminal) checkBedrockChunk(chunk *chatCompletionChunk, calls map[int]*toolCallAccumulator) error {
	if !t.bedrock {
		return nil
	}
	if chunk.Error != nil {
		return bedrockServiceError(*chunk.Error)
	}
	if len(chunk.Choices) == 0 && chunk.Usage != nil {
		t.usageTrailer = t.pending != nil
		return nil
	}
	// Only the Bedrock route requires an explicit choice zero. Keep
	// other providers' index representations opaque.
	if len(chunk.Choices) != 1 || string(chunk.Choices[0].Index) != "0" || t.pending != nil {
		return invalidBedrockResponse("unexpected stream choice")
	}
	delta := chunk.Choices[0].Delta
	if (!t.assistant || delta.Role != "") && delta.Role != "assistant" {
		return invalidBedrockResponse("expected an assistant stream")
	}
	t.assistant = true
	return checkBedrockTools(delta.ToolCalls, calls)
}

func checkBedrockTools(parts []chatChunkToolCall, calls map[int]*toolCallAccumulator) error {
	seen := make(map[int]bool, len(parts))
	for _, part := range parts {
		if part.Index == nil || *part.Index < 0 || seen[*part.Index] {
			return invalidBedrockResponse("invalid tool index")
		}
		seen[*part.Index] = true
		if call := calls[*part.Index]; call != nil {
			if part.ID != "" && call.id != "" && part.ID != call.id {
				return invalidBedrockResponse("tool ID changed")
			}
			if part.Function.Name != "" && call.name != "" && part.Function.Name != call.name {
				return invalidBedrockResponse("tool name changed")
			}
		}
	}
	return nil
}

// feed incorporates one decoded chunk: usage capture (last-write wins —
// providers send cumulative totals once, so summing would double-count
// proxies that repeat them) plus choice dispatch, if the chunk has one.
func (t *streamTerminal) feed(chunk *chatCompletionChunk, accumulators map[int]*toolCallAccumulator, reasoning *strings.Builder) bool {
	if chunk.Usage != nil {
		t.usage = TokenUsage{
			PromptTokens:     chunk.Usage.PromptTokens,
			CompletionTokens: chunk.Usage.CompletionTokens,
			TotalTokens:      chunk.Usage.TotalTokens,
		}
	}
	if len(chunk.Choices) == 0 {
		return true
	}
	return processStreamChoice(chunk.Choices[0], accumulators, reasoning, t.buffer)
}

// buffer forwards interim events and holds back the Done event.
func (t *streamTerminal) buffer(ev StreamEvent) bool {
	if ev.Done {
		t.pending = &ev
		return true
	}
	if t.bedrock {
		t.text.WriteString(ev.Delta)
	}
	return t.yield(ev)
}

// flush emits the buffered terminal event with the complete usage, once
// the (possibly trailing) usage chunk has been seen.
func (t *streamTerminal) flush() bool {
	if t.pending == nil {
		return true
	}
	if t.pending.Final != nil {
		t.pending.Final.Usage = t.usage
		if t.bedrock {
			t.pending.Final.Message.Content = t.text.String()
		}
	}
	return t.yield(*t.pending)
}

func (t *streamTerminal) validateEnd(sawDone, mantle bool) error {
	if t.bedrock && (t.pending == nil || t.pending.Final == nil || t.pending.Final.FinishReason == "") {
		return invalidBedrockResponse("stream ended before a finish reason")
	}
	if sawDone || (mantle && t.usageTrailer) {
		return nil
	}
	if t.bedrock {
		return invalidBedrockResponse("stream ended before [DONE]")
	}
	return fmt.Errorf("openaicompat: stream ended before [DONE]")
}

func (c *Client) streamResponse(body io.Reader, yield func(StreamEvent) bool) error {
	accumulators := make(map[int]*toolCallAccumulator)
	var reasoning strings.Builder
	terminal := &streamTerminal{yield: yield, bedrock: c.bedrock}
	scanner := bufio.NewScanner(body)
	sawDone := false

	for scanner.Scan() {
		data, ok := c.sseDataLine(scanner.Text())
		if !ok {
			continue
		}
		if data == "[DONE]" {
			sawDone = true
			break
		}

		var chunk chatCompletionChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			if c.bedrock {
				return invalidBedrockResponse("cannot decode SSE chunk")
			}
			return fmt.Errorf("openaicompat: decode SSE chunk: %w", err)
		}
		if err := terminal.checkBedrockChunk(&chunk, accumulators); err != nil {
			return err
		}
		if !terminal.feed(&chunk, accumulators, &reasoning) {
			return nil
		}
	}

	if err := scanner.Err(); err != nil {
		return fmt.Errorf("openaicompat: read SSE stream: %w", err)
	}
	if err := terminal.validateEnd(sawDone, c.mantleStream); err != nil {
		return err
	}
	if !terminal.flush() {
		return nil
	}
	return nil
}

// sseDataLine extracts the payload from an SSE "data: ..." line. ok is
// false for lines that are not data lines (comments, blank keep-alives).
func (c *Client) sseDataLine(line string) (data string, ok bool) {
	if c.bedrock {
		// The SSE field separator may be followed by one optional space.
		// A compact error must invalidate any buffered tool turn.
		value, found := strings.CutPrefix(line, "data:")
		return strings.TrimPrefix(value, " "), found
	}
	if !strings.HasPrefix(line, "data: ") {
		return "", false
	}
	return strings.TrimPrefix(line, "data: "), true
}

// processStreamChoice handles a single streamed choice: forwarding any
// content delta, accumulating tool-call/reasoning fragments, and (on
// FinishReason) emitting the final response. Returns false if yield
// requested the stream to stop.
func processStreamChoice(choice chatCompletionChunkChoice, accumulators map[int]*toolCallAccumulator, reasoning *strings.Builder, yield func(StreamEvent) bool) bool {
	if choice.Delta.ReasoningContent != "" {
		reasoning.WriteString(choice.Delta.ReasoningContent)
	}
	if choice.Delta.Content != "" {
		if !yield(StreamEvent{Delta: choice.Delta.Content}) {
			return false
		}
	}

	accumulateToolCallDeltas(choice.Delta.ToolCalls, accumulators)

	if choice.FinishReason != nil {
		final := buildFinishResponse(choice.FinishReason, accumulators, reasoning.String())
		return yield(StreamEvent{Done: true, Final: final})
	}
	return true
}

// accumulateToolCallDeltas merges streamed tool-call fragments into their
// per-index accumulator.
func accumulateToolCallDeltas(toolCalls []chatChunkToolCall, accumulators map[int]*toolCallAccumulator) {
	for _, tc := range toolCalls {
		// Preserve the implicit zero used by other compatible providers.
		index := 0
		if tc.Index != nil {
			index = *tc.Index
		}
		acc, exists := accumulators[index]
		if !exists {
			acc = &toolCallAccumulator{}
			accumulators[index] = acc
		}
		if tc.ID != "" {
			acc.id = tc.ID
		}
		if tc.Function.Name != "" {
			acc.name = tc.Function.Name
		}
		acc.args.WriteString(tc.Function.Arguments)
	}
}

// buildFinishResponse builds the terminal Response once a choice reports a
// finish_reason, resolving all accumulated tool calls in ascending index
// order. Indices come from the provider's own per-tool-call "index" field
// and are not guaranteed to be contiguous from zero (a provider could, in
// principle, skip or reorder indices across chunks), so tool calls are
// collected by sorted key rather than assumed to span [0, len(accumulators)).
func buildFinishResponse(finishReason *string, accumulators map[int]*toolCallAccumulator, reasoning string) *Response {
	resp := &Response{
		Message: Message{Role: "assistant", Reasoning: reasoning},
	}
	if finishReason != nil {
		resp.FinishReason = *finishReason
	}

	indices := make([]int, 0, len(accumulators))
	for i := range accumulators {
		indices = append(indices, i)
	}
	sort.Ints(indices)

	for _, i := range indices {
		acc := accumulators[i]
		resp.Message.ToolCalls = append(resp.Message.ToolCalls, ToolCall{
			ID:        acc.id,
			Name:      acc.name,
			Arguments: acc.args.String(),
		})
	}
	return resp
}
