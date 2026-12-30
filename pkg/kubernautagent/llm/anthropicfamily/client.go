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

// Package anthropicfamily implements llm.Client for Claude models across
// the Anthropic model family's auth modes, using the official Anthropic Go
// SDK with Google Vertex AI (New), the native API (NewWithAPIKey) or
// Amazon Bedrock InvokeModel (NewBedrock, DD-LLM-006).
//
// The SDK's vertex package handles all Vertex-specific protocol differences
// automatically: anthropic_version in the request body, model removal from
// the body, URL rewriting to rawPredict, and global/multi-region endpoints.
//
// Structured output (output_config) is NOT supported on Vertex AI per
// official Anthropic docs — this adapter does not attempt to set it.
//
// Model-aware reasoning/thinking token support (BR-AI-086) is shared across
// all auth modes: buildParams/mapResponse/convertAssistantMessage are auth
// mode-agnostic. Thinking-tier detection (adaptive vs. manual-budget-only)
// reuses adk-anthropic-go/converters.ThinkingConfigToAnthropic — the same
// logic the API Frontend uses — rather than an independently-maintained
// second copy (DD-LLM-005).
//
// This package is deliberately NOT shared with the API Frontend's Anthropic
// path (which uses adk-anthropic-go's full model.LLM wrapper for Google
// ADK compatibility): KA is framework-isolated by design (DD-KA-019-001)
// while AF's entire agent loop is ADK-based. Only framework-independent
// protocol logic (like the converters import above) is reused; the model
// wrapper layers stay separate on purpose. See DD-LLM-007.
//
// Reference: https://docs.anthropic.com/en/api/claude-on-vertex-ai
// Reference: https://github.com/anthropics/anthropic-sdk-go
package anthropicfamily

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Alcova-AI/adk-anthropic-go/converters"
	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/bedrock"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/anthropics/anthropic-sdk-go/packages/param"
	"github.com/anthropics/anthropic-sdk-go/vertex"
	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/go-logr/logr"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"

	pkgconfig "github.com/jordigilh/kubernaut/pkg/kubernautagent/config"
	"github.com/jordigilh/kubernaut/pkg/kubernautagent/llm"
)

// Option configures the Client.
type Option func(*clientOpts)

type clientOpts struct {
	extraSDKOpts     []option.RequestOption
	logger           logr.Logger
	httpTimeout      time.Duration
	baseTransport    http.RoundTripper
	defaultReasoning *llm.ReasoningRequest
	baseURL          string
}

// WithSDKOptions injects additional Anthropic SDK request options.
// Production code should not need this for base-URL overrides — see
// WithBaseURL for the first-class, cfg-driven equivalent (#2255,
// BR-AI-089). Retained for options with no dedicated wrapper (e.g. test
// middleware, header injection for edge-case test setups).
func WithSDKOptions(opts ...option.RequestOption) Option {
	return func(o *clientOpts) { o.extraSDKOpts = append(o.extraSDKOpts, opts...) }
}

// WithBaseURL overrides the native Anthropic API's default base URL
// (https://api.anthropic.com), letting operators route native-auth-mode
// (NewWithAPIKey) traffic through an enterprise AI gateway (e.g. Envoy AI
// Gateway) or private network proxy instead of Anthropic's public SaaS
// endpoint (#2255, BR-AI-089, FedRAMP AC-4 — information flow enforcement).
// An empty url is a no-op, preserving the SDK default.
//
// Only meaningful for NewWithAPIKey (native auth). New (Vertex-hosted auth)
// derives its endpoint from vertexProject/vertexLocation via the SDK's own
// Vertex middleware and rejects this option outright rather than silently
// ignoring it — see New's doc comment.
func WithBaseURL(url string) Option {
	return func(o *clientOpts) { o.baseURL = url }
}

// WithLogger injects a logr.Logger for diagnostic messages (e.g., malformed tool schemas).
// If not provided, logging is silently discarded.
func WithLogger(l logr.Logger) Option {
	return func(o *clientOpts) { o.logger = l }
}

// WithHTTPTimeout sets an explicit timeout on the underlying HTTP client used
// by the Anthropic SDK, preventing unbounded network calls (#956).
func WithHTTPTimeout(d time.Duration) Option {
	return func(o *clientOpts) { o.httpTimeout = d }
}

// WithBaseTransport sets a custom base RoundTripper (e.g. mTLS, circuit breaker,
// custom headers) that will be wrapped with GCP OAuth2 authentication.
// The SDK's vertex middleware (URL rewriting, anthropic_version) is preserved;
// only the HTTP client is replaced with one that layers OAuth2 on top of this
// transport. Issue #1342: enterprise mTLS for LLM gateways.
func WithBaseTransport(rt http.RoundTripper) Option {
	return func(o *clientOpts) { o.baseTransport = rt }
}

// WithReasoning resolves the operator's reasoning/thinking configuration
// ONCE at client-construction time, per the documented contract on
// llm.ReasoningRequest ("resolved once at LLM-client-construction time from
// operator config, never threaded per-call from business logic",
// DD-KA-019). Chat/StreamChat apply this default whenever the caller's
// per-call req.Options.Reasoning is nil; an explicit per-call value (set or
// unset) still wins, preserving test/override flexibility (#1578 fix: prior
// to this, no production call site ever set Options.Reasoning, making
// ai.llm.reasoning.enabled a structural no-op for every real Anthropic
// call — see cmd/kubernautagent/llm_builder.go for the config wiring).
func WithReasoning(r llm.ReasoningRequest) Option {
	return func(o *clientOpts) { o.defaultReasoning = &r }
}

// Client implements llm.Client for Claude through the official Anthropic Go SDK.
type Client struct {
	bedrock          bool
	sdk              anthropic.Client
	model            string
	logger           logr.Logger
	defaultReasoning *llm.ReasoningRequest
}

// New creates a Client for Claude on Vertex AI.
//
// credentialsJSON holds the GCP service account or authorized_user JSON,
// resolved at runtime from the Helm-mounted credentials directory.
// If empty, ambient Application Default Credentials (ADC) are used.
//
// The SDK's vertex package automatically handles:
//   - anthropic_version: "vertex-2023-10-16" in the request body
//   - model removed from body (placed in the rawPredict URL)
//   - global/us/eu multi-region endpoint routing
//   - GCP OAuth2 Bearer token transport
func New(ctx context.Context, model string, credentialsJSON []byte, project, location string, opts ...Option) (*Client, error) {
	if project == "" {
		return nil, fmt.Errorf("anthropicfamily: project is required (vertex_project config)")
	}
	if location == "" {
		location = "us-central1"
	}

	o := newClientOpts(opts...)
	// #2255 / BR-AI-089: WithBaseURL is native-auth-only. Vertex's endpoint
	// is derived from project/location via the SDK's own Vertex middleware
	// (rawPredict URL rewriting, multi-region routing) — silently accepting
	// but ignoring an explicit WithBaseURL here would reintroduce the exact
	// silently-ignored-config anti-pattern this issue fixes, just scoped to
	// Vertex instead of native auth. Fail fast instead.
	if o.baseURL != "" {
		return nil, fmt.Errorf("anthropicfamily: WithBaseURL is not supported for Vertex-hosted auth (New) — " +
			"Vertex's endpoint is derived from vertexProject/vertexLocation; use NewWithAPIKey for a custom endpoint")
	}

	vertexOpt, tokenSource, err := resolveVertexAuth(ctx, credentialsJSON, project, location)
	if err != nil {
		return nil, err
	}

	sdk := anthropic.NewClient(buildSDKOptions(o, vertexOpt, tokenSource)...)
	return &Client{sdk: sdk, model: model, logger: o.logger, defaultReasoning: o.defaultReasoning}, nil
}

// NewWithAPIKey creates a Client for Claude via the native Anthropic API
// (api.anthropic.com), authenticating with a static API key rather than
// GCP Vertex AI credentials. Distinct from New (Vertex-only) so that
// Vertex's required project/location parameters are never mistakenly
// requested for this auth mode.
func NewWithAPIKey(apiKey, model string, opts ...Option) (*Client, error) {
	if apiKey == "" {
		return nil, fmt.Errorf("anthropicfamily: apiKey is required")
	}

	o := newClientOpts(opts...)
	sdkOpts := applyHTTPOptions([]option.RequestOption{option.WithAPIKey(apiKey)}, o, nil)
	if o.baseURL != "" {
		sdkOpts = append(sdkOpts, option.WithBaseURL(o.baseURL))
	}
	sdkOpts = append(sdkOpts, o.extraSDKOpts...)

	sdk := anthropic.NewClient(sdkOpts...)
	return &Client{sdk: sdk, model: model, logger: o.logger, defaultReasoning: o.defaultReasoning}, nil
}

// NewBedrock uses InvokeModel with the selected workload identity. The Anthropic
// SDK translates both Messages requests and streamed Bedrock responses.
func NewBedrock(ctx context.Context, model, region, mode string, opts ...Option) (*Client, error) {
	if err := pkgconfig.ValidateBedrockRegion(region); err != nil {
		return nil, err
	}
	o := newClientOpts(opts...)
	if o.baseURL != "" || len(o.extraSDKOpts) != 0 {
		return nil, fmt.Errorf("bedrock uses its regional endpoint and SDK authentication")
	}
	provider, err := bedrockCredentials(mode, region)
	if err != nil {
		return nil, err
	}
	// An explicit provider bypasses credential resolution. Empty (non-nil)
	// file lists also stop the config loader from opening mounted profiles.
	cfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region),
		awsconfig.WithCredentialsProvider(provider),
		awsconfig.WithSharedConfigFiles([]string{}),
		awsconfig.WithSharedCredentialsFiles([]string{}))
	if err != nil {
		return nil, fmt.Errorf("loading bedrock AWS configuration: %w", err)
	}
	auth := bedrock.WithConfig(aws.Config{Region: region, Credentials: cfg.Credentials})
	client := &http.Client{
		Transport:     o.baseTransport,
		Timeout:       o.httpTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	sdk := anthropic.NewClient(auth, option.WithHTTPClient(client))
	return &Client{bedrock: true, sdk: sdk, model: model, logger: o.logger, defaultReasoning: o.defaultReasoning}, nil
}

// newClientOpts applies functional options over the shared defaults.
func newClientOpts(opts ...Option) *clientOpts {
	o := &clientOpts{logger: logr.Discard()}
	for _, fn := range opts {
		fn(o)
	}
	return o
}

// resolveVertexAuth resolves the Vertex AI SDK request option and OAuth2
// token source: explicit credentialsJSON when non-empty, otherwise ambient
// Application Default Credentials (ADC).
func resolveVertexAuth(ctx context.Context, credentialsJSON []byte, project, location string) (option.RequestOption, oauth2.TokenSource, error) {
	trimmed := bytes.TrimSpace(credentialsJSON)
	if len(trimmed) == 0 {
		return resolveADCAuth(ctx, project, location)
	}

	credType, err := validateCredentialType(trimmed)
	if err != nil {
		return nil, nil, err
	}
	creds, err := google.CredentialsFromJSONWithType(ctx, trimmed, credType,
		"https://www.googleapis.com/auth/cloud-platform",
	)
	if err != nil {
		return nil, nil, fmt.Errorf("anthropicfamily: invalid credentials JSON: %w", err)
	}
	return vertex.WithCredentials(ctx, location, project, creds), creds.TokenSource, nil
}

// resolveADCAuth resolves ambient Application Default Credentials for
// Vertex AI. The token source is best-effort: a FindDefaultCredentials
// failure does not abort New, it simply leaves tokenSource nil.
func resolveADCAuth(ctx context.Context, project, location string) (option.RequestOption, oauth2.TokenSource, error) {
	vertexOpt, err := safeWithGoogleAuth(ctx, location, project)
	if err != nil {
		return nil, nil, err
	}
	var tokenSource oauth2.TokenSource
	if adcCreds, credErr := google.FindDefaultCredentials(ctx,
		"https://www.googleapis.com/auth/cloud-platform"); credErr == nil {
		tokenSource = adcCreds.TokenSource
	}
	return vertexOpt, tokenSource, nil
}

// buildSDKOptions assembles the Anthropic SDK request options: the Vertex
// auth option, an optional request timeout, an optional OAuth2-wrapped
// custom transport (#1342 enterprise mTLS), and any extra caller-supplied
// SDK options.
func buildSDKOptions(o *clientOpts, vertexOpt option.RequestOption, tokenSource oauth2.TokenSource) []option.RequestOption {
	sdkOpts := applyHTTPOptions([]option.RequestOption{vertexOpt}, o, tokenSource)
	return append(sdkOpts, o.extraSDKOpts...)
}

// applyHTTPOptions appends the request-timeout and custom-transport SDK
// options shared across every anthropicfamily auth-mode constructor.
//
// When tokenSource is non-nil (Vertex auth), a caller-supplied baseTransport
// is wrapped with OAuth2 Bearer token injection (#1342 enterprise mTLS).
// Native API key requests use the supplied transport as-is.
func applyHTTPOptions(sdkOpts []option.RequestOption, o *clientOpts, tokenSource oauth2.TokenSource) []option.RequestOption {
	if o.httpTimeout > 0 {
		sdkOpts = append(sdkOpts, option.WithRequestTimeout(o.httpTimeout))
	}
	if o.baseTransport == nil {
		return sdkOpts
	}
	transport := o.baseTransport
	if tokenSource != nil {
		transport = &oauth2.Transport{Base: o.baseTransport, Source: tokenSource}
	}
	return append(sdkOpts, option.WithHTTPClient(&http.Client{
		Transport: transport,
		Timeout:   o.httpTimeout,
	}))
}

// Chat translates a Kubernaut ChatRequest to the Anthropic Messages API,
// calls the SDK, and maps the response back.
func (c *Client) Chat(ctx context.Context, req llm.ChatRequest) (llm.ChatResponse, error) {
	params, schemas, err := c.buildParams(req, false)
	if err != nil {
		return llm.ChatResponse{}, err
	}

	msg, err := c.sdk.Messages.New(ctx, params)
	if err != nil {
		return llm.ChatResponse{}, c.classifyErr(fmt.Errorf("anthropicfamily: %w", err))
	}

	return c.checkedResponse(msg, schemas, &params, false)
}

const (
	assistantRole = "assistant"
	toolUse       = "tool_use"
)

func (c *Client) checkedResponse(msg *anthropic.Message, schemas llm.BedrockToolSchemas, params *anthropic.MessageNewParams, streaming bool) (llm.ChatResponse, error) {
	reply := c.mapResponse(msg)
	if c.bedrock {
		if msg.Role != assistantRole {
			return llm.ChatResponse{}, llm.MarkNonRetryable(errors.New("bedrock expected a Claude assistant response"))
		}
		if msg.StopReason == "" {
			return llm.ChatResponse{}, llm.MarkNonRetryable(errors.New("bedrock response missing stop reason"))
		}
		if thinking := params.Thinking.OfEnabled; thinking != nil && reply.FinishReason == llm.FinishReasonLength {
			// Double only the answer allowance. The generic retry cap can
			// otherwise be smaller than the thinking budget by itself.
			answer := params.MaxTokens - thinking.BudgetTokens
			limit := pkgconfig.BedrockClaudeOutputLimit(streaming)
			reply.TruncationRetryMaxTokens = min(limit, int(params.MaxTokens+answer))
		}
		return llm.CheckToolTurn(reply, schemas)
	}
	return reply, nil
}

// classifyErr marks err non-retryable (kubernaut#1585) when it unwraps to
// the Anthropic SDK's typed *anthropic.Error with a permanent
// (400/401/403/404-class) status or a permanent Bedrock stream error.
// Keeping classification in this adapter avoids importing a provider SDK
// into the shared retry machinery (DD-KA-019 Framework Isolation).
func (c *Client) classifyErr(err error) error {
	var apiErr *anthropic.Error
	if !errors.As(err, &apiErr) {
		return err
	}
	if c.bedrock {
		// The SDK error includes the response body, which can echo inputs.
		if apiErr.StatusCode == http.StatusOK {
			// The SDK maps both AWS exceptions and Claude error chunks to
			// typed errors after HTTP 200. Only expose known permanent codes.
			switch code := apiErr.Type(); code {
			case "validationException", anthropic.ErrorTypeInvalidRequestError,
				anthropic.ErrorTypeAuthenticationError, anthropic.ErrorTypePermissionError,
				anthropic.ErrorTypeNotFoundError, anthropic.ErrorTypeBillingError:
				return llm.MarkNonRetryable(fmt.Errorf("anthropicfamily: Bedrock provider stream error (%s)", code))
			default:
				// Rate limits, timeouts, overloads, API errors and unknown
				// AWS exceptions follow the existing retry policy.
				return errors.New("anthropicfamily: Bedrock provider stream error")
			}
		}
		err = fmt.Errorf("anthropicfamily: Bedrock request failed (HTTP %d)", apiErr.StatusCode)
	}
	if llm.IsNonRetryableHTTPStatus(apiErr.StatusCode) {
		return llm.MarkNonRetryable(err)
	}
	return err
}

func (c *Client) buildParams(req llm.ChatRequest, streaming bool) (anthropic.MessageNewParams, llm.BedrockToolSchemas, error) {
	params := anthropic.MessageNewParams{
		Model:     c.model,
		MaxTokens: int64(4096),
	}

	if req.Options.MaxTokens > 0 {
		params.MaxTokens = int64(req.Options.MaxTokens)
	}

	system, messages := convertMessagesToAnthropic(req.Messages)
	params.System = system
	params.Messages = messages

	var schemas llm.BedrockToolSchemas
	if len(req.Tools) > 0 {
		var err error
		params.Tools, schemas, err = c.buildAnthropicTools(req.Tools)
		if err != nil {
			return params, nil, err
		}
	}

	reasoning := req.Options.Reasoning
	if reasoning == nil {
		reasoning = c.defaultReasoning
	}
	if reasoning != nil && reasoning.Enabled {
		if c.bedrock {
			if err := pkgconfig.ValidateBedrockThinkingBudget(reasoning.BudgetTokens, streaming && req.Options.Reasoning != nil); err != nil {
				return params, nil, llm.MarkNonRetryable(err)
			}
		}
		thinking, effort := resolveThinkingParam(reasoning, c.model)
		params.Thinking = thinking
		if effort != "" {
			params.OutputConfig.Effort = effort
		}
	}

	if c.bedrock && params.Thinking.OfEnabled != nil {
		// Manual thinking requires the default sampling settings. Base the
		// decision on the wire mode, as minimal effort can disable thinking.
		if err := setBedrockThinkingLimit(&params, req.Options.MaxTokens, streaming); err != nil {
			return params, nil, llm.MarkNonRetryable(err)
		}
	} else if req.Options.Temperature != nil {
		params.Temperature = anthropic.Float(*req.Options.Temperature)
	}
	return params, schemas, nil
}

// Bedrock counts Claude thinking and answer tokens together. Keep KA's
// normal reply allowance when no total was set and never raise a caller's
// explicit cap. Bedrock requires streaming above 21,333 output tokens.
func setBedrockThinkingLimit(params *anthropic.MessageNewParams, requested int, streaming bool) error {
	limit := int64(pkgconfig.BedrockClaudeOutputLimit(streaming))
	budget := params.Thinking.OfEnabled.BudgetTokens
	if requested <= 0 {
		params.MaxTokens = min(limit, params.MaxTokens+budget)
	}
	if params.MaxTokens <= budget || params.MaxTokens > limit {
		return fmt.Errorf("bedrock Claude max_tokens must exceed the thinking budget of %d and be at most %d", budget, limit)
	}
	return nil
}

// resolveThinkingParam maps a KA ReasoningRequest to the Anthropic thinking
// parameter and output_config effort hint, delegating model-tier detection
// (adaptive-capable vs manual-budget-only) to adk-anthropic-go/converters —
// the same logic AF uses, avoiding a second, independently-maintained
// tier-detection table (DD-LLM-005). An explicit BudgetTokens always wins
// with a manual budget regardless of tier or Effort (an exact-value
// power-user override); otherwise Effort (#1604), mapped onto
// genai.ThinkingLevel, selects the tier; with neither set, the per-tier
// default applies (adaptive-high on adaptive-capable models, a
// high-effort manual budget otherwise) — the pre-#1604, zero-regression
// behavior.
//
// The returned effort hint (adk-anthropic-go's ThinkingMapping.Effort) is
// only meaningful — non-empty — for adaptive-capable models; manual-budget
// models have no separate effort dial on the wire, so callers should only
// set params.OutputConfig.Effort when it is non-empty.
func resolveThinkingParam(r *llm.ReasoningRequest, model anthropic.Model) (anthropic.ThinkingConfigParamUnion, anthropic.OutputConfigEffort) {
	cfg := llm.EffortToThinkingConfig(r)
	mapping := converters.ThinkingConfigToAnthropic(cfg, model)
	return mapping.Thinking, mapping.Effort
}

// convertMessagesToAnthropic translates Kubernaut's role-tagged message
// history into the Anthropic Messages API's system block + message list.
// Consecutive "tool" messages are buffered and flushed as a single user
// message (Anthropic requires all tool_result blocks for one assistant turn
// to be grouped into one user message), flushing whenever a non-tool message
// is encountered or at the end of the history.
func convertMessagesToAnthropic(messages []llm.Message) ([]anthropic.TextBlockParam, []anthropic.MessageParam) {
	var system []anthropic.TextBlockParam
	var msgs []anthropic.MessageParam

	var pendingToolResults []anthropic.ContentBlockParamUnion
	flushToolResults := func() {
		if len(pendingToolResults) > 0 {
			msgs = append(msgs, anthropic.NewUserMessage(pendingToolResults...))
			pendingToolResults = nil
		}
	}

	for _, m := range messages {
		if m.Role != "tool" {
			flushToolResults()
		}
		switch m.Role {
		case "system":
			system = []anthropic.TextBlockParam{
				{Text: m.Content},
			}
		case "user":
			msgs = append(msgs, anthropic.NewUserMessage(anthropic.NewTextBlock(m.Content)))
		case assistantRole:
			if am, ok := convertAssistantMessage(m); ok {
				msgs = append(msgs, am)
			}
		case "tool":
			pendingToolResults = append(pendingToolResults,
				anthropic.NewToolResultBlock(m.ToolCallID, m.Content, false))
		}
	}
	flushToolResults()

	return system, msgs
}

// convertAssistantMessage builds the Anthropic assistant message for a
// single Kubernaut assistant-role message (thinking, text, and/or tool_use
// blocks). Returns ok=false when there is nothing to emit (no content, no
// tool calls, no reasoning).
//
// A reasoning block, when present, is always placed FIRST in the content
// array — the Anthropic API requires the thinking/redacted_thinking block
// that preceded a tool_use to be replayed before it on the next turn (same
// failure class as issue #1299: orphaned content blocks on replay).
func convertAssistantMessage(m llm.Message) (anthropic.MessageParam, bool) {
	var parts []anthropic.ContentBlockParamUnion
	if m.Reasoning != nil {
		parts = append(parts, reasoningToContentBlock(m.Reasoning))
	}
	if len(m.ToolCalls) > 0 {
		if m.Content != "" {
			parts = append(parts, anthropic.NewTextBlock(m.Content))
		}
		for _, tc := range m.ToolCalls {
			var input any
			if tc.Arguments != "" {
				input = json.RawMessage(tc.Arguments)
			} else {
				input = json.RawMessage("{}")
			}
			parts = append(parts, anthropic.NewToolUseBlock(tc.ID, input, tc.Name))
		}
		return anthropic.NewAssistantMessage(parts...), true
	}
	if m.Content != "" {
		parts = append(parts, anthropic.NewTextBlock(m.Content))
		return anthropic.NewAssistantMessage(parts...), true
	}
	if len(parts) > 0 {
		return anthropic.NewAssistantMessage(parts...), true
	}
	return anthropic.MessageParam{}, false
}

// reasoningToContentBlock converts a captured ReasoningBlock back into the
// Anthropic content block union used for replay: a visible ThinkingBlockParam
// when not redacted, or an opaque RedactedThinkingBlockParam otherwise. Both
// must be replayed byte-for-byte — never inspected or modified.
func reasoningToContentBlock(r *llm.ReasoningBlock) anthropic.ContentBlockParamUnion {
	if r.Redacted {
		return anthropic.ContentBlockParamUnion{
			OfRedactedThinking: &anthropic.RedactedThinkingBlockParam{Data: r.Signature},
		}
	}
	return anthropic.ContentBlockParamUnion{
		OfThinking: &anthropic.ThinkingBlockParam{
			Signature: r.Signature,
			Thinking:  r.Text,
		},
	}
}

// Resolve the full schema before forwarding its JSON through the Bedrock SDK.
// Native and Vertex keep their existing tolerant parser.
func (c *Client) buildAnthropicTools(toolDefs []llm.ToolDefinition) ([]anthropic.ToolUnionParam, llm.BedrockToolSchemas, error) {
	var schemas llm.BedrockToolSchemas
	if c.bedrock {
		var err error
		schemas, err = llm.ResolveBedrockTools(toolDefs)
		if err != nil {
			return nil, nil, err
		}
	}
	tools := make([]anthropic.ToolUnionParam, 0, len(toolDefs))
	for _, td := range toolDefs {
		var schema anthropic.ToolInputSchemaParam
		if c.bedrock {
			schema = param.Override[anthropic.ToolInputSchemaParam](td.BedrockInputSchema())
		} else {
			schema = parseInputSchema(td.Parameters, c.logger)
		}
		tools = append(tools, anthropic.ToolUnionParam{
			OfTool: &anthropic.ToolParam{
				Name:        td.Name,
				Description: anthropic.String(td.Description),
				InputSchema: schema,
			},
		})
	}
	return tools, schemas, nil
}

func parseInputSchema(raw json.RawMessage, logger logr.Logger) anthropic.ToolInputSchemaParam {
	var s struct {
		Properties any      `json:"properties"`
		Required   []string `json:"required"`
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		logger.Info("anthropicfamily: malformed tool parameter schema, using empty schema",
			"error", err.Error())
	}
	return anthropic.ToolInputSchemaParam{
		Properties: s.Properties,
		Required:   s.Required,
	}
}

func (c *Client) mapResponse(msg *anthropic.Message) llm.ChatResponse {
	resp := llm.ChatResponse{
		Message: llm.Message{
			Role: assistantRole,
		},
		Usage: llm.TokenUsage{
			PromptTokens:     int(msg.Usage.InputTokens),
			CompletionTokens: int(msg.Usage.OutputTokens),
			TotalTokens:      int(msg.Usage.InputTokens + msg.Usage.OutputTokens),
		},
		FinishReason: normalizeAnthropicStopReason(string(msg.StopReason)),
	}

	var textParts []string
	for _, block := range msg.Content {
		switch block.Type {
		case "text":
			textParts = append(textParts, block.Text)
		case toolUse:
			tu := block.AsToolUse()
			resp.ToolCalls = append(resp.ToolCalls, llm.ToolCall{
				ID:        tu.ID,
				Name:      tu.Name,
				Arguments: string(tu.Input),
			})
		case "thinking":
			tb := block.AsThinking()
			resp.Message.Reasoning = &llm.ReasoningBlock{
				Text:      tb.Thinking,
				Signature: tb.Signature,
			}
		case "redacted_thinking":
			rtb := block.AsRedactedThinking()
			resp.Message.Reasoning = &llm.ReasoningBlock{
				Signature: rtb.Data,
				Redacted:  true,
			}
		}
	}
	resp.Message.Content = strings.Join(textParts, "")
	resp.Message.ToolCalls = resp.ToolCalls

	return resp
}

// normalizeAnthropicStopReason maps Anthropic's stop_reason values to our
// canonical FinishReason constants.
func normalizeAnthropicStopReason(raw string) string {
	switch raw {
	case "end_turn", "stop_sequence":
		return llm.FinishReasonStop
	case "max_tokens":
		return llm.FinishReasonLength
	case toolUse:
		return llm.FinishReasonToolCalls
	default:
		if raw != "" {
			return raw
		}
		return llm.FinishReasonStop
	}
}

// allowedCredentialTypes lists the GCP credential types that Kubernaut accepts.
// external_account and similar types are rejected to prevent loading credentials
// with attacker-controlled token endpoints (SA1019 mitigation).
var allowedCredentialTypes = map[google.CredentialsType]bool{
	google.ServiceAccount: true,
	google.AuthorizedUser: true,
}

// validateCredentialType parses the "type" field from the credential JSON and
// rejects any type not in the allow-list. This replaces the deprecated
// google.CredentialsFromJSON which loaded any credential type without
// validation (staticcheck SA1019).
func validateCredentialType(jsonData []byte) (google.CredentialsType, error) {
	var f struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(jsonData, &f); err != nil {
		return "", fmt.Errorf("anthropicfamily: invalid credentials JSON: %w", err)
	}
	ct := google.CredentialsType(f.Type)
	if !allowedCredentialTypes[ct] {
		return "", fmt.Errorf("anthropicfamily: unsupported credential type %q; only service_account and authorized_user are accepted", f.Type)
	}
	return ct, nil
}

// safeWithGoogleAuth wraps vertex.WithGoogleAuth with panic recovery because
// the SDK panics (rather than returning an error) when GCP Application Default
// Credentials are unavailable.
func safeWithGoogleAuth(ctx context.Context, location, project string) (opt option.RequestOption, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("anthropicfamily: GCP ADC unavailable — set GOOGLE_APPLICATION_CREDENTIALS or provide explicit credentials JSON: %v", r)
		}
	}()
	opt = vertex.WithGoogleAuth(ctx, location, project,
		"https://www.googleapis.com/auth/cloud-platform")
	return opt, nil
}

// The SDK accumulates a stop reason before the final Bedrock frame and
// refreshes unfinished blocks on message_stop. Check both boundaries.
type bedrockStream struct {
	open    map[int64]int // total raw argument bytes received per open block
	stopped bool
}

func validBedrockBlock(block *anthropic.ContentBlockUnion, received int) bool {
	if block.Type != toolUse {
		return true
	}
	// At block stop the SDK replaces malformed input with {}. Check it
	// first. A later fragment can also overwrite an earlier {}. Account
	// for all delta bytes, without buffering the argument a second time.
	return json.Valid(block.Input) && (received == 0 || received == len(block.Input))
}

func (s *bedrockStream) acceptBlock(acc *anthropic.Message, event anthropic.MessageStreamEventUnion) bool {
	index := event.Index
	if !event.JSON.Index.Valid() || index < 0 {
		return false
	}
	if event.Type == "content_block_start" {
		s.open[index] = 0 // The SDK rejects duplicate starts and gaps.
		return true
	}
	received, open := s.open[index]
	if !open || index >= int64(len(acc.Content)) {
		return false
	}
	block := &acc.Content[index]
	if event.Type == "content_block_stop" {
		delete(s.open, index)
		return validBedrockBlock(block, received)
	}
	if block.Type != toolUse {
		return event.Delta.Type != "input_json_delta"
	}
	if event.Delta.Type != "input_json_delta" || !event.Delta.JSON.PartialJSON.Valid() {
		return false
	}
	s.open[index] += len(event.Delta.PartialJSON)
	return true
}

func (s *bedrockStream) accept(acc *anthropic.Message, event anthropic.MessageStreamEventUnion) bool {
	if event.Type == "message_start" && s.open == nil && event.Message.Role == assistantRole {
		s.open = make(map[int64]int)
		return true
	}
	if s.open == nil || s.stopped {
		return false
	}
	// The SDK has already applied the preceding message_delta. A model
	// finish permits only the separate transport stop, never another block.
	if acc.StopReason != "" && event.Type != "message_stop" {
		return false
	}
	switch event.Type {
	case "content_block_start", "content_block_delta", "content_block_stop":
		return s.acceptBlock(acc, event)
	case "message_delta":
		return len(s.open) == 0
	case "message_stop":
		s.stopped = len(s.open) == 0
		return s.stopped
	default:
		// Unknown events fail permanently by design. The SDK handles ping and error before this guard.
		return false
	}
}

func (c *Client) accumulateEvent(acc *anthropic.Message, guard *bedrockStream, event anthropic.MessageStreamEventUnion) error {
	if c.bedrock && !guard.accept(acc, event) {
		return llm.MarkNonRetryable(errors.New("bedrock: invalid Claude stream event order"))
	}
	if err := acc.Accumulate(event); err != nil {
		if c.bedrock {
			return llm.MarkNonRetryable(errors.New("bedrock: invalid Claude stream content"))
		}
		return fmt.Errorf("anthropicfamily: accumulate error: %w", err)
	}
	return nil
}

// StreamChat uses the Anthropic SDK's Messages.NewStreaming to deliver text
// deltas incrementally. The final ChatResponse is built from the accumulated
// message, reusing the existing mapResponse path.
func (c *Client) StreamChat(ctx context.Context, req llm.ChatRequest, callback func(llm.ChatStreamEvent) error) (llm.ChatResponse, error) {
	params, schemas, err := c.buildParams(req, true)
	if err != nil {
		return llm.ChatResponse{}, err
	}
	stream := c.sdk.Messages.NewStreaming(ctx, params)
	defer func() {
		if closeErr := stream.Close(); closeErr != nil {
			c.logger.Error(closeErr, "anthropicfamily: closing response stream")
		}
	}()
	var guard bedrockStream
	acc := anthropic.Message{}
	for stream.Next() {
		event := stream.Current()
		if err := c.accumulateEvent(&acc, &guard, event); err != nil {
			return llm.ChatResponse{}, err
		}
		if delta, ok := extractTextDelta(event); ok && delta != "" {
			if err := callback(llm.ChatStreamEvent{Delta: delta}); err != nil {
				return llm.ChatResponse{}, err
			}
		}
	}
	if err := stream.Err(); err != nil {
		return llm.ChatResponse{}, c.classifyErr(fmt.Errorf("anthropicfamily: stream error: %w", err))
	}
	if c.bedrock && !guard.stopped {
		return llm.ChatResponse{}, llm.MarkNonRetryable(errors.New("bedrock: Claude stream missing message_stop"))
	}
	final, err := c.checkedResponse(&acc, schemas, &params, true)
	if err != nil {
		return llm.ChatResponse{}, err
	}
	_ = callback(llm.ChatStreamEvent{Done: true})
	return final, nil
}

// extractTextDelta extracts the text delta from a content_block_delta event.
// Returns ("", false) for non-delta events or non-text deltas (e.g., tool input).
func extractTextDelta(event anthropic.MessageStreamEventUnion) (string, bool) {
	if event.Type != "content_block_delta" {
		return "", false
	}
	if event.Delta.Text != "" {
		return event.Delta.Text, true
	}
	// #1775: extended/interleaved thinking (Claude's thinking: {type: "enabled"}
	// param) streams its content as thinking_delta events, populating
	// event.Delta.Thinking rather than event.Delta.Text. Without this branch,
	// that content is silently dropped from the token_delta sink the moment
	// extended thinking is enabled on a request.
	if event.Delta.Thinking != "" {
		return event.Delta.Thinking, true
	}
	return "", false
}

// Close is a no-op for the Anthropic SDK client which has no closeable
// resources. Satisfies llm.Client.
func (c *Client) Close() error { return nil }

var _ llm.Client = (*Client)(nil)
