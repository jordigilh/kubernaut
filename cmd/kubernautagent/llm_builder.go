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

package main

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"google.golang.org/genai"

	kaconfig "github.com/jordigilh/kubernaut/internal/kubernautagent/config"
	"github.com/jordigilh/kubernaut/internal/kubernautagent/investigator"
	internaltransport "github.com/jordigilh/kubernaut/internal/kubernautagent/llm/transport"
	pkgconfig "github.com/jordigilh/kubernaut/pkg/kubernautagent/config"
	"github.com/jordigilh/kubernaut/pkg/kubernautagent/llm"
	"github.com/jordigilh/kubernaut/pkg/kubernautagent/llm/anthropicfamily"
	"github.com/jordigilh/kubernaut/pkg/kubernautagent/llm/geminifamily"
	kaopenai "github.com/jordigilh/kubernaut/pkg/kubernautagent/llm/openai"
	llmtransport "github.com/jordigilh/kubernaut/pkg/kubernautagent/llm/transport"
	katypes "github.com/jordigilh/kubernaut/pkg/kubernautagent/types"
	sharedtls "github.com/jordigilh/kubernaut/pkg/shared/tls"
	"github.com/jordigilh/kubernaut/pkg/shared/transport"
	"github.com/jordigilh/kubernaut/pkg/shared/types"
)

// buildLLMClientFromConfig constructs an llm.Client from a merged LLMConfig
// that contains both static and runtime fields. This is a pure function used
// both at startup and by the hot-reload callback.
func buildLLMClientFromConfig(ctx context.Context, cfg types.LLMConfig) (llm.Client, error) {
	switch cfg.Provider {
	case types.LLMProviderVertexAI:
		// provider: vertex_ai can host either Claude or Gemini models
		// (#1778, #1792) — disambiguate on the model name using the
		// shared detectors rather than assuming Anthropic unconditionally,
		// and fail fast on a model that matches neither family instead of
		// silently defaulting to Gemini and failing later with a
		// confusing SDK-level error (found in the #1778 GA readiness
		// audit).
		if types.IsAnthropicModel(cfg.Model) {
			return buildHostedClaudeClient(ctx, cfg)
		}
		if types.IsGeminiModel(cfg.Model) {
			return buildGeminiVertexClient(ctx, cfg)
		}
		return nil, fmt.Errorf("vertex_ai: unrecognized model family for model %q (expected a claude-* or gemini-* model)", cfg.Model)
	case types.LLMProviderAnthropic:
		return buildAnthropicNativeClient(cfg) //nolint:contextcheck // LLM transport chain lazily builds an OAuth2 client-credentials token source shared across future requests
	case types.LLMProviderGemini:
		return buildGeminiNativeClient(cfg) //nolint:contextcheck // LLM transport chain lazily builds an OAuth2 client-credentials token source shared across future requests
	case types.LLMProviderOpenAI, types.LLMProviderOpenAICompatible, types.LLMProviderBedrock:
		var opts []kaopenai.Option
		if cfg.Provider == types.LLMProviderBedrock {
			route, err := pkgconfig.ResolveBedrockRoute(cfg)
			if err != nil {
				return nil, fmt.Errorf("bedrock route: %w", err)
			}
			if route.Claude {
				return buildHostedClaudeClient(ctx, cfg)
			}
			cfg.Endpoint = route.ChatEndpoint
			opts = append(opts, kaopenai.WithBedrock(route.Mantle))
		}
		return buildOpenAICompatClient(cfg, opts...) //nolint:contextcheck // LLM transport chain lazily builds an OAuth2 client-credentials token source shared across future requests
	default:
		return nil, fmt.Errorf("unsupported LLM provider: %q", cfg.Provider)
	}
}

// llmRequestTimeout keeps endpoint-specific client construction on the
// same default even when an operator switches providers.
func llmRequestTimeout(cfg types.LLMConfig) time.Duration {
	if cfg.TimeoutSeconds > 0 {
		return time.Duration(cfg.TimeoutSeconds) * time.Second
	}
	return types.DefaultLLMTimeoutSeconds * time.Second
}

// buildHostedClaudeClient shares timeout, transport and reasoning settings
// between Vertex and Bedrock. Each SDK adapter handles its own credentials.
func buildHostedClaudeClient(ctx context.Context, cfg types.LLMConfig) (llm.Client, error) {
	var opts []anthropicfamily.Option
	timeout := llmRequestTimeout(cfg)
	opts = append(opts, anthropicfamily.WithHTTPTimeout(timeout))
	opts = append(opts, anthropicReasoningOptions(cfg)...)

	chain, err := buildTransportChain(cfg) //nolint:contextcheck // LLM transport chain lazily builds an OAuth2 client-credentials token source shared across future requests
	if err != nil {
		return nil, fmt.Errorf("%s transport chain: %w", cfg.Provider, err)
	}
	if chain != nil {
		opts = append(opts, anthropicfamily.WithBaseTransport(chain))
	}

	if cfg.Provider == types.LLMProviderBedrock {
		return anthropicfamily.NewBedrock(ctx, cfg.Model, cfg.BedrockRegion, cfg.BedrockAuth, opts...)
	}
	return anthropicfamily.New(ctx,
		cfg.Model, []byte(cfg.APIKey),
		cfg.VertexProject, cfg.VertexLocation,
		opts...)
}

// buildGeminiVertexClient constructs a geminifamily.Client for a Gemini
// model hosted on Vertex AI (BR-AI-087, #1778, #1792), mirroring
// buildHostedClaudeClient's transport/timeout/reasoning wiring.
func buildGeminiVertexClient(ctx context.Context, cfg types.LLMConfig) (llm.Client, error) {
	var vertexOpts []geminifamily.Option
	timeout := llmRequestTimeout(cfg)
	vertexOpts = append(vertexOpts, geminifamily.WithHTTPTimeout(timeout))
	vertexOpts = append(vertexOpts, geminiReasoningOptions(cfg)...)

	chain, err := buildTransportChain(cfg) //nolint:contextcheck // LLM transport chain lazily builds an OAuth2 client-credentials token source shared across future requests
	if err != nil {
		return nil, fmt.Errorf("vertex_ai (gemini) transport chain: %w", err)
	}
	if chain != nil {
		vertexOpts = append(vertexOpts, geminifamily.WithBaseTransport(chain))
	}

	return geminifamily.New(ctx,
		cfg.Model, []byte(cfg.APIKey),
		cfg.VertexProject, cfg.VertexLocation,
		vertexOpts...)
}

// buildGeminiNativeClient constructs a geminifamily.Client for the native
// Gemini API (generativelanguage.googleapis.com), issue #1778, BR-AI-087.
// Distinct from buildGeminiVertexClient: no GCP project/location is
// required or consulted, mirroring buildAnthropicNativeClient's split from
// buildHostedClaudeClient.
func buildGeminiNativeClient(cfg types.LLMConfig) (llm.Client, error) {
	var opts []geminifamily.Option
	timeout := llmRequestTimeout(cfg)
	opts = append(opts, geminifamily.WithHTTPTimeout(timeout))
	opts = append(opts, geminiReasoningOptions(cfg)...)

	// #2255 / BR-AI-089: symmetric with buildAnthropicNativeClient below —
	// honor an operator-configured endpoint override (e.g. an AI gateway or
	// NetworkPolicy-allowlisted proxy, see #1819) instead of always hitting
	// generativelanguage.googleapis.com. Empty cfg.Endpoint (the default
	// for existing deployments) is a no-op — zero regression. Mirrors the
	// pattern already production-wired in API Frontend's Gemini triager
	// (cmd/apifrontend/backend_deps.go).
	if cfg.Endpoint != "" {
		// genai >= v1.78 defaults the Gemini Developer API version to v1
		// (was v1beta) — pin v1beta so operator-configured endpoints
		// serving the Gemini-compat surface keep working (PR #2706).
		opts = append(opts, geminifamily.WithHTTPOptions(genai.HTTPOptions{
			BaseURL:    cfg.Endpoint,
			APIVersion: "v1beta",
		}))
	}

	chain, err := buildTransportChain(cfg)
	if err != nil {
		return nil, fmt.Errorf("gemini transport chain: %w", err)
	}
	if chain != nil {
		opts = append(opts, geminifamily.WithBaseTransport(chain))
	}

	return geminifamily.NewWithAPIKey(cfg.APIKey, cfg.Model, opts...)
}

// geminiReasoningOptions maps the operator's ai.llm.reasoning config into a
// geminifamily.WithReasoning construction option, mirroring
// anthropicReasoningOptions (DD-KA-019, llm.ReasoningRequest doc
// contract).
func geminiReasoningOptions(cfg types.LLMConfig) []geminifamily.Option {
	if cfg.Reasoning == nil || !cfg.Reasoning.Enabled {
		return nil
	}
	return []geminifamily.Option{geminifamily.WithReasoning(llm.ReasoningRequest{
		Enabled:      true,
		BudgetTokens: cfg.Reasoning.BudgetTokens,
		Effort:       cfg.Reasoning.Effort,
	})}
}

// buildAnthropicNativeClient constructs an anthropicfamily.Client for the
// native Anthropic API (api.anthropic.com), issue #1580. Distinct from the
// LLMProviderVertexAI case above: no GCP project/location is required or
// consulted.
func buildAnthropicNativeClient(cfg types.LLMConfig) (llm.Client, error) {
	var opts []anthropicfamily.Option
	timeout := llmRequestTimeout(cfg)
	opts = append(opts, anthropicfamily.WithHTTPTimeout(timeout))
	opts = append(opts, anthropicReasoningOptions(cfg)...)

	// #2255 / BR-AI-089: honor an operator-configured endpoint override
	// (e.g. an AI gateway or NetworkPolicy-allowlisted proxy, see #1819)
	// instead of always hitting api.anthropic.com. Empty cfg.Endpoint (the
	// default for existing deployments) is a no-op — zero regression.
	if cfg.Endpoint != "" {
		opts = append(opts, anthropicfamily.WithBaseURL(cfg.Endpoint))
	}

	chain, err := buildTransportChain(cfg)
	if err != nil {
		return nil, fmt.Errorf("anthropic transport chain: %w", err)
	}
	if chain != nil {
		opts = append(opts, anthropicfamily.WithBaseTransport(chain))
	}

	return anthropicfamily.NewWithAPIKey(cfg.APIKey, cfg.Model, opts...)
}

// anthropicReasoningOptions maps the operator's ai.llm.reasoning config into
// an anthropicfamily.WithReasoning construction option, resolved once here
// rather than threaded per-call from investigator business logic
// (DD-KA-019, llm.ReasoningRequest doc contract).
//
// #1578 wiring-gap fix: before this, cfg.Reasoning.Enabled/BudgetTokens were
// parsed and validated but never read anywhere in this file (only
// cfg.Reasoning.CapabilityOverride was, for the unrelated OpenAI-compatible
// replay-mode auto-detection below) — so ai.llm.reasoning.enabled: true had
// no effect on any real Anthropic/Vertex call. anthropicfamily.Client now
// applies this default whenever a per-call req.Options.Reasoning is nil.
func anthropicReasoningOptions(cfg types.LLMConfig) []anthropicfamily.Option {
	if cfg.Reasoning == nil || !cfg.Reasoning.Enabled {
		return nil
	}
	return []anthropicfamily.Option{anthropicfamily.WithReasoning(llm.ReasoningRequest{
		Enabled:      true,
		BudgetTokens: cfg.Reasoning.BudgetTokens,
		Effort:       cfg.Reasoning.Effort,
	})}
}

// buildOpenAICompatClient constructs the shared-core-backed kaopenai.Client
// for any OpenAI-Chat-Completions-compatible endpoint (OpenAI itself, Azure
// OpenAI, Ollama, vLLM, LlamaStack, Mistral, HuggingFace TGI, DeepSeek —
// issue #1581, DD-LLM-005).
func buildOpenAICompatClient(cfg types.LLMConfig, providerOpts ...kaopenai.Option) (llm.Client, error) {
	timeout := llmRequestTimeout(cfg)
	httpClient := &http.Client{Timeout: timeout}
	if cfg.Provider == types.LLMProviderBedrock {
		httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}

	chain, err := buildTransportChain(cfg)
	if err != nil {
		return nil, fmt.Errorf("openai transport chain: %w", err)
	}
	if chain != nil {
		httpClient.Transport = chain
	}

	opts := []kaopenai.Option{kaopenai.WithHTTPClient(httpClient)}
	opts = append(opts, providerOpts...)
	// CapabilityOverride only controls DetectReasoningMode's replay-mode
	// auto-detection — reasoning-content CAPTURE for this family is
	// unconditional and model-driven (DeepSeek-reasoner-class models always
	// emit reasoning_content; see openaicompat's AC3 "always capture"
	// behavior), so Enabled/BudgetTokens are never read for that purpose.
	// BudgetTokens has no OpenAI-Chat-Completions equivalent (no
	// token-budget concept in "reasoning_effort") and stays Anthropic-only.
	// Effort DOES have a real wire equivalent here (#1604's
	// reasoning_effort request-side control) — see openaiReasoningOptions.
	if cfg.Reasoning != nil && cfg.Reasoning.CapabilityOverride != "" {
		opts = append(opts, kaopenai.WithCapabilityOverride(cfg.Reasoning.CapabilityOverride))
	}
	// AzureAPIVersion is the sole detection signal for Azure OpenAI (#1600)
	// — there is no separate "azure" provider enum value, matching the
	// pre-langchaingo-removal behavior this restores: Azure is layered on
	// top of provider: openai/openai_compatible, not a distinct provider.
	if cfg.AzureAPIVersion != "" {
		opts = append(opts, kaopenai.WithAzureAPIVersion(cfg.AzureAPIVersion))
	}
	opts = append(opts, openaiReasoningOptions(cfg)...)

	return kaopenai.New(cfg.Model, cfg.Endpoint, cfg.APIKey, opts...), nil
}

// openaiReasoningOptions maps the operator's ai.llm.reasoning.effort config
// into a kaopenai.WithReasoning construction option (#1604), resolved once
// here rather than threaded per-call from investigator business logic
// (DD-KA-019), mirroring anthropicReasoningOptions above. Unlike that
// function, BudgetTokens is not passed through: it has no
// OpenAI-Chat-Completions wire equivalent.
func openaiReasoningOptions(cfg types.LLMConfig) []kaopenai.Option {
	if cfg.Reasoning == nil || !cfg.Reasoning.Enabled {
		return nil
	}
	return []kaopenai.Option{kaopenai.WithReasoning(llm.ReasoningRequest{
		Enabled: true,
		Effort:  cfg.Reasoning.Effort,
	})}
}

// buildTransportChain composes the HTTP transport stack from the merged config,
// optionally wrapped with a circuit breaker (OPS-2).
//
// Chain order (outermost first): CircuitBreaker -> Auth/Headers -> OAuth2 -> TLS/base
//
// Issue #902: When tlsCaFile is set, uses sharedtls.NewTLSTransport as the
// base instead of http.DefaultTransport.
func buildTransportChain(cfg types.LLMConfig) (http.RoundTripper, error) {
	var base = http.DefaultTransport
	needsCustom := false

	if cfg.TLSCaFile != "" {
		var tlsOpts []sharedtls.TLSTransportOption
		if cfg.TLSCertFile != "" {
			tlsOpts = append(tlsOpts, sharedtls.WithClientCert(cfg.TLSCertFile, cfg.TLSKeyFile))
		}
		tlsTransport, err := sharedtls.NewTLSTransport(cfg.TLSCaFile, tlsOpts...)
		if err != nil {
			return nil, fmt.Errorf("llm TLS transport: %w", err)
		}
		base = tlsTransport
		needsCustom = true
	}

	if cfg.OAuth2.Enabled {
		base = internaltransport.NewOAuth2ClientCredentialsTransport(cfg.OAuth2, base)
		needsCustom = true
	}
	if len(cfg.CustomHeaders) > 0 {
		base = llmtransport.NewAuthHeadersTransport(cfg.CustomHeaders, base)
		needsCustom = true
	}

	if cfg.CircuitBreaker.Enabled {
		cb := cfg.CircuitBreaker
		base = transport.NewCircuitBreakerTransport(base, transport.CircuitBreakerConfig{
			Enabled:          true,
			Name:             "llm",
			MaxRequests:      cb.MaxRequests,
			Interval:         cb.Interval,
			Timeout:          cb.Timeout,
			FailureThreshold: cb.FailureThreshold,
			FailureRatio:     cb.FailureRatio,
		})
		needsCustom = true
	}

	// nolint:nilnil // intentional "no custom transport" sentinel, not an
	// error — all 3 callers already guard with `if chain != nil` before use
	// (Issue #1546 Tier 2).
	if !needsCustom {
		base = http.DefaultTransport
	}

	// GAP-14 / Issue #1519: LLM call latency is the single most valuable hop
	// to time in an AI agent -- always wrap, regardless of whether any other
	// custom transport layer was configured, so the outbound LLM span exists
	// even on the vanilla default-config path. No-op cost when no
	// TracerProvider is registered (see pkg/shared/telemetry).
	return &otelCloseAwareTransport{
		RoundTripper: otelhttp.NewTransport(base),
		base:         base,
	}, nil
}

// otelCloseAwareTransport wraps otelhttp.Transport (which does not implement
// CloseIdleConnections) so that callers relying on that optional interface
// (llmRuntimeReloadCallback's hot-reload Closer) keep working unchanged.
type otelCloseAwareTransport struct {
	http.RoundTripper
	base http.RoundTripper
}

func (t *otelCloseAwareTransport) CloseIdleConnections() {
	if closer, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func runtimeParamsFromLLMConfig(cfg types.LLMConfig) llm.RuntimeParams {
	maxRetries := 0
	if cfg.MaxRetries != nil {
		maxRetries = *cfg.MaxRetries
	}
	return llm.RuntimeParams{
		Temperature:    cfg.Temperature,
		TimeoutSeconds: cfg.TimeoutSeconds,
		MaxRetries:     maxRetries,
	}
}

// llmRuntimeReloadCallback creates a hotreload.ReloadCallback for LLM runtime
// config file changes. It parses the new content, validates complete profiles,
// resolves the investigation client, and swaps it into the SwappableClient.
//
// #1599 / DD-LLM-008: LLM identity (provider+model, at both base and
// per-phase-override level) is immutable after process start — a
// cross-provider hot-swap risks replaying one provider's opaque reasoning
// signature (e.g. Anthropic's thinking-block Signature bytes) against a
// different provider/model, which that provider never issued. Any attempt
// to change identity is rejected in full (the whole candidate reload, base
// and phase tuning alike) and requires a restart; bootRuntime is the frozen
// LLM runtime snapshot captured once at boot and is the source of truth for
// "what identity is this process currently running", independent of
// anything a later reload attempted.
func llmRuntimeReloadCallback(
	staticCfg *kaconfig.Config,
	swappable *llm.SwappableClient,
	logger logr.Logger,
	phaseResolver *investigator.DefaultPhaseResolver,
	bootRuntime *kaconfig.LLMRuntimeConfig,
) func(newContent string) error {
	return func(newContent string) error {
		oldModel := swappable.ModelName()

		rt, err := parseAndAuthorizeReload(staticCfg, phaseResolver, bootRuntime, newContent, logger)
		if err != nil {
			return err
		}

		resolved, err := kaconfig.ResolveEffectiveLLM(staticCfg.AI.LLM, *rt, nil, "ai.llm")
		if err != nil {
			return fmt.Errorf("reload: resolving LLM profile: %w", err)
		}

		newClient, err := buildLLMClientFromConfig(context.Background(), resolved)
		if err != nil {
			return fmt.Errorf("reload: building LLM client: %w", err)
		}

		if err := swappable.Swap(newClient, resolved.Model, runtimeParamsFromLLMConfig(resolved)); err != nil {
			return fmt.Errorf("reload: swapping client: %w", err)
		}

		logger.Info("llm_runtime_reload success",
			"event", "llm_runtime_reload",
			"status", "success",
			"old_model", oldModel,
			"new_model", resolved.Model,
			"new_endpoint", resolved.Endpoint,
		)

		if phaseResolver != nil {
			reloadPhaseClients(staticCfg, rt, phaseResolver, logger)
		}
		return nil
	}
}

// parseAndAuthorizeReload parses, validates, and applies the #1599
// restart-required identity lock to a candidate llm-runtime reload payload.
// Returns the parsed *kaconfig.LLMRuntimeConfig on success (safe to resolve and
// apply), or an error if the content is empty, malformed, fails field
// validation, or would change base or per-phase LLM identity. Extracted from
// llmRuntimeReloadCallback to keep that function's cognitive complexity
// within the AGENTS.md Go Anti-Pattern Checklist budget.
func parseAndAuthorizeReload(
	staticCfg *kaconfig.Config,
	phaseResolver *investigator.DefaultPhaseResolver,
	bootRuntime *kaconfig.LLMRuntimeConfig,
	newContent string,
	logger logr.Logger,
) (*kaconfig.LLMRuntimeConfig, error) {
	if bootRuntime == nil {
		return nil, fmt.Errorf("reload: internal error: boot runtime snapshot not configured")
	}

	if strings.TrimSpace(newContent) == "" {
		logger.Info("llm_runtime_reload rejected: empty content",
			"event", "llm_runtime_reload", "status", "rejected", "reason", "empty_content")
		return nil, fmt.Errorf("llm runtime reload rejected: empty or whitespace-only content")
	}

	rt, err := kaconfig.LoadLLMRuntime([]byte(newContent))
	if err != nil {
		return nil, fmt.Errorf("reload: parsing llm runtime config: %w", err)
	}

	if err := rt.Validate(staticCfg.AI.LLM.Provider); err != nil {
		logger.Info("llm_runtime_reload rejected: validation failed",
			"event", "llm_runtime_reload", "status", "rejected", "error", err)
		return nil, fmt.Errorf("reload: validation failed: %w", err)
	}

	// Phase rebuilds run after the base swap. Reject a missing workload
	// injection before publishing any part of the candidate configuration.
	for phase, profile := range rt.PhaseModels {
		if profile.Provider == types.LLMProviderBedrock && profile.BedrockAuth != pkgconfig.BedrockAuthAPIKey {
			if err := anthropicfamily.ValidateBedrockIdentity(profile.BedrockAuth); err != nil {
				return nil, fmt.Errorf("reload: phaseModels[%q]: %w", phase, err)
			}
		}
	}

	if rt.Model != bootRuntime.Model {
		logger.Info("llm_runtime_reload rejected: model change requires restart",
			"event", "llm_runtime_reload", "status", "rejected", "reason", "identity_change",
			"boot_model", bootRuntime.Model, "requested_model", rt.Model)
		return nil, fmt.Errorf("reload: model change from %q to %q requires a process restart (see #1599)", bootRuntime.Model, rt.Model)
	}

	if phaseResolver != nil {
		if err := validatePhaseIdentity(staticCfg, bootRuntime, rt); err != nil {
			logger.Info("llm_runtime_reload rejected: phase identity change requires restart",
				"event", "llm_runtime_reload", "status", "rejected", "error", err)
			return nil, fmt.Errorf("reload: %w", err)
		}
	}

	return rt, nil
}

// validatePhaseIdentity checks that no phase's effective LLM identity
// (provider+model) differs between the frozen boot-time snapshot and the
// reload candidate. Per #1599, phase identity is subject to the same
// restart-required rule as base identity; hot-reload may only alter
// non-identity tuning fields (endpoint, temperature, timeouts, headers,
// custom auth) within a complete phase profile, whether that profile is new,
// existing, or being removed. Returns a single error naming every phase
// that would require a restart, or nil if the candidate is safe to apply.
func validatePhaseIdentity(staticCfg *kaconfig.Config, bootRuntime, rt *kaconfig.LLMRuntimeConfig) error {
	phases := make(map[string]struct{}, len(bootRuntime.PhaseModels)+len(rt.PhaseModels))
	for name := range bootRuntime.PhaseModels {
		phases[name] = struct{}{}
	}
	for name := range rt.PhaseModels {
		phases[name] = struct{}{}
	}

	violations := make([]string, 0, len(phases))
	for name := range phases {
		bootProvider, bootModel := phaseIdentity(staticCfg.AI.LLM, *bootRuntime, bootRuntime.PhaseModels[name])
		newProvider, newModel := phaseIdentity(staticCfg.AI.LLM, *rt, rt.PhaseModels[name])
		if bootProvider != newProvider || bootModel != newModel {
			violations = append(violations, fmt.Sprintf("%s: %s/%s -> %s/%s",
				name, bootProvider, bootModel, newProvider, newModel))
		}
	}
	if len(violations) == 0 {
		return nil
	}
	sort.Strings(violations)
	return fmt.Errorf("phase identity change requires a process restart (see #1599): %s", strings.Join(violations, "; "))
}

// phaseIdentity returns the provider/model identity for a complete phase
// profile, or the base investigation identity when that phase is absent.
// Identity validation deliberately avoids credential or transport resolution;
// the full resolver runs only after the candidate has passed this lock.
func phaseIdentity(static types.LLMConfig, runtime kaconfig.LLMRuntimeConfig, profile *types.LLMConfig) (string, string) {
	if profile != nil {
		return profile.Provider, profile.Model
	}
	model := runtime.Model
	if model == "" {
		model = static.Model
	}
	return static.Provider, model
}

// swapExistingPhaseClient hot-swaps an already-registered phase SwappableClient
// with the newly-built phaseClient/phaseRT, logging the model transition.
func swapExistingPhaseClient(existing *llm.SwappableClient, phaseName string, phaseClient llm.Client, resolved types.LLMConfig, logger logr.Logger) {
	oldModel := existing.ModelName()
	if swapErr := existing.Swap(phaseClient, resolved.Model, runtimeParamsFromLLMConfig(resolved)); swapErr != nil {
		logger.Error(swapErr, "reload: failed to swap phase client",
			"phase", phaseName)
		return
	}
	logger.Info("llm_runtime_reload phase_model updated",
		"event", "llm_runtime_reload",
		"phase", phaseName,
		"old_model", oldModel,
		"new_model", resolved.Model,
	)
}

// registerNewPhaseClient creates and registers a SwappableClient for a phase
// that does not yet have one on the resolver.
func registerNewPhaseClient(resolver *investigator.DefaultPhaseResolver, phase katypes.Phase, phaseName string, phaseClient llm.Client, resolved types.LLMConfig, logger logr.Logger) {
	newSw, swErr := llm.NewSwappableClient(phaseClient, resolved.Model, runtimeParamsFromLLMConfig(resolved))
	if swErr != nil {
		logger.Error(swErr, "reload: failed to create phase SwappableClient",
			"phase", phaseName)
		return
	}
	resolver.SetPhaseSwappable(phase, newSw)
	logger.Info("llm_runtime_reload phase_model added",
		"event", "llm_runtime_reload",
		"phase", phaseName,
		"model", resolved.Model,
	)
}

// reloadSinglePhaseClient rebuilds the LLM client for one phase override and
// either hot-swaps the existing phase SwappableClient or registers a new one.
func reloadSinglePhaseClient(
	staticCfg *kaconfig.Config,
	rt *kaconfig.LLMRuntimeConfig,
	resolver *investigator.DefaultPhaseResolver,
	phaseName string,
	profile *types.LLMConfig,
	logger logr.Logger,
) {
	phase := katypes.Phase(phaseName)
	if profile == nil {
		logger.Error(nil, "reload: phase LLM profile is nil", "phase", phaseName)
		return
	}
	resolved, resolveErr := kaconfig.ResolveEffectiveLLM(
		staticCfg.AI.LLM, *rt, profile, fmt.Sprintf("phaseModels[%q]", phaseName))
	if resolveErr != nil {
		logger.Error(resolveErr, "reload: failed to resolve phase LLM profile", "phase", phaseName)
		return
	}

	phaseClient, err := buildLLMClientFromConfig(context.Background(), resolved)
	if err != nil {
		logger.Error(err, "reload: failed to build phase LLM client",
			"phase", phaseName, "model", resolved.Model)
		return
	}

	if existing := resolver.PhaseSwappable(phase); existing != nil {
		swapExistingPhaseClient(existing, phaseName, phaseClient, resolved, logger)
	} else {
		registerNewPhaseClient(resolver, phase, phaseName, phaseClient, resolved, logger)
	}
}

// reloadPhaseClients synchronizes the phase resolver with the new config.
// It adds/updates phase-specific SwappableClients for each phase in PhaseModels
// and removes phases that are no longer configured.
func reloadPhaseClients(
	staticCfg *kaconfig.Config,
	rt *kaconfig.LLMRuntimeConfig,
	resolver *investigator.DefaultPhaseResolver,
	logger logr.Logger,
) {
	configuredPhases := make(map[katypes.Phase]bool)

	for phaseName, override := range rt.PhaseModels {
		configuredPhases[katypes.Phase(phaseName)] = true
		reloadSinglePhaseClient(staticCfg, rt, resolver, phaseName, override, logger)
	}

	for _, existingPhase := range resolver.Phases() {
		if !configuredPhases[existingPhase] {
			resolver.RemovePhaseSwappable(existingPhase)
			logger.Info("llm_runtime_reload phase_model removed",
				"event", "llm_runtime_reload",
				"phase", string(existingPhase),
			)
		}
	}
}
