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

package config

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/jordigilh/kubernaut/pkg/shared/types"
)

// BedrockRoute identifies the existing KA client and, for Chat Completions,
// the regional base URL. Claude's SDK builds its own InvokeModel endpoint.
type BedrockRoute struct {
	Claude       bool
	Mantle       bool
	ChatEndpoint string
}

const (
	BedrockAuthPodIdentity = "podIdentity"
	BedrockAuthIRSA        = "irsa"
	BedrockAuthAPIKey      = "apiKey"
)

// BedrockClaudeOutputLimit includes both the thinking and answer tokens.
// KA profiles also serve ordinary calls, even when an observer streams the loop.
func BedrockClaudeOutputLimit(streaming bool) int {
	if streaming {
		return 64000
	}
	return 21333
}

// ValidateBedrockThinkingBudget leaves zero for the configured effort tier.
// An explicit budget must leave at least one token for the answer.
func ValidateBedrockThinkingBudget(tokens int, streaming bool) error {
	limit := BedrockClaudeOutputLimit(streaming)
	if tokens != 0 && (tokens < 1024 || tokens >= limit) {
		return fmt.Errorf("bedrock Claude reasoning.budgetTokens must be between 1024 and %d", limit-1)
	}
	return nil
}

// Match the commercial aws partition from the pinned SDK's partitions.json
// with a lowercase region component and a positive numeric suffix.
var bedrockRegion = regexp.MustCompile(`^(us|eu|ap|sa|ca|me|af|il|mx)-[a-z]+-[1-9][0-9]*$`)

// ValidateBedrockRegion keeps the region a single DNS label before either
// client uses it to construct a credential-bearing request.
func ValidateBedrockRegion(region string) error {
	if !bedrockRegion.MatchString(region) || len(region) > 63 {
		return fmt.Errorf("bedrockRegion must be in the commercial AWS partition")
	}
	return nil
}

func validateBedrockTransport(cfg types.LLMConfig) error {
	switch {
	case cfg.Endpoint != "":
		return fmt.Errorf("bedrock endpoint is derived from bedrockRegion")
	case cfg.AzureAPIVersion != "":
		return fmt.Errorf("bedrock cannot use azureApiVersion")
	case cfg.OAuth2.Enabled:
		return fmt.Errorf("bedrock cannot use oauth2")
	}
	for _, h := range cfg.CustomHeaders {
		name := strings.ToLower(h.Name)
		if name == "authorization" || name == "host" || name == "x-api-key" || name == "api-key" || strings.HasPrefix(name, "x-amz-") {
			return fmt.Errorf("bedrock customHeaders cannot override authentication or routing")
		}
	}
	return nil
}

// ResolveBedrockRoute is the construction boundary. Validation can accept
// a mounted key reference, but a Chat client needs the resolved key.
func ResolveBedrockRoute(cfg types.LLMConfig) (BedrockRoute, error) {
	route, err := ValidateBedrockProfile(cfg)
	if err != nil {
		return BedrockRoute{}, err
	}
	if !route.Claude && strings.TrimSpace(cfg.APIKey) == "" {
		return BedrockRoute{}, fmt.Errorf("bedrock Chat Completions requires a resolved API key")
	}
	return route, nil
}

func validateBedrockClaude(cfg types.LLMConfig) error {
	workload := cfg.BedrockAuth == BedrockAuthPodIdentity || cfg.BedrockAuth == BedrockAuthIRSA
	if !workload || cfg.APIKey != "" || cfg.APIKeyFile != "" {
		return fmt.Errorf("bedrock Claude requires bedrockAuth: podIdentity or irsa with no apiKey or apiKeyFile")
	}
	if cfg.Reasoning != nil && cfg.Reasoning.Enabled {
		return ValidateBedrockThinkingBudget(cfg.Reasoning.BudgetTokens, false)
	}
	return nil
}

// ValidateBedrockProfile applies DD-LLM-006 before reading credential files.
// IDs are intentionally exact. A family name cannot establish API availability.
func ValidateBedrockProfile(cfg types.LLMConfig) (BedrockRoute, error) {
	if err := ValidateBedrockRegion(cfg.BedrockRegion); err != nil {
		return BedrockRoute{}, err
	}
	if err := validateBedrockTransport(cfg); err != nil {
		return BedrockRoute{}, err
	}
	var route BedrockRoute
	switch cfg.Model {
	case "us.anthropic.claude-haiku-4-5-20251001-v1:0":
		if err := validateBedrockClaude(cfg); err != nil {
			return BedrockRoute{}, err
		}
		return BedrockRoute{Claude: true}, nil
	case "openai.gpt-oss-20b-1:0":
		route.ChatEndpoint = "https://bedrock-runtime." + cfg.BedrockRegion + ".amazonaws.com/openai/v1"
	case "openai.gpt-oss-20b":
		route.Mantle = true
		route.ChatEndpoint = "https://bedrock-mantle." + cfg.BedrockRegion + ".api.aws/v1"
	default:
		return BedrockRoute{}, fmt.Errorf("unsupported bedrock model %q", cfg.Model)
	}
	if cfg.BedrockAuth != BedrockAuthAPIKey || (cfg.APIKeyFile == "" && strings.TrimSpace(cfg.APIKey) == "") {
		return BedrockRoute{}, fmt.Errorf("bedrock Chat Completions requires bedrockAuth: apiKey and an apiKeyFile")
	}
	return route, nil
}
