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

// BedrockClaudeOutputLimit is the Haiku 4.5 total for thinking and reply.
const BedrockClaudeOutputLimit = 64000

// ValidateBedrockThinkingBudget leaves zero for the configured effort tier.
// An explicit budget must leave at least one token for the answer.
func ValidateBedrockThinkingBudget(tokens int) error {
	if tokens != 0 && (tokens < 1024 || tokens >= BedrockClaudeOutputLimit) {
		return fmt.Errorf("bedrock Claude reasoning.budgetTokens must be between 1024 and %d", BedrockClaudeOutputLimit-1)
	}
	return nil
}

var bedrockRegion = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[1-9][0-9]*$`)

// ValidateBedrockRegion keeps the region a single DNS label before either
// client uses it to construct a credential-bearing request.
func ValidateBedrockRegion(region string) error {
	if !bedrockRegion.MatchString(region) || len(region) > 63 || strings.HasPrefix(region, "cn-") {
		return fmt.Errorf("bedrockRegion must be a region served by the standard AWS endpoints")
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

// ResolveBedrockRoute applies DD-LLM-006 at validation and construction.
// IDs are intentionally exact. A family name cannot establish API availability.
func ResolveBedrockRoute(cfg types.LLMConfig) (BedrockRoute, error) {
	if err := ValidateBedrockRegion(cfg.BedrockRegion); err != nil {
		return BedrockRoute{}, err
	}
	if err := validateBedrockTransport(cfg); err != nil {
		return BedrockRoute{}, err
	}
	var route BedrockRoute
	switch cfg.Model {
	case "us.anthropic.claude-haiku-4-5-20251001-v1:0":
		if cfg.BedrockAuth != "iam" || cfg.APIKey != "" || cfg.APIKeyFile != "" {
			return BedrockRoute{}, fmt.Errorf("bedrock Claude requires bedrockAuth: iam with no apiKeyFile")
		}
		if cfg.Reasoning != nil && cfg.Reasoning.Enabled {
			if err := ValidateBedrockThinkingBudget(cfg.Reasoning.BudgetTokens); err != nil {
				return BedrockRoute{}, err
			}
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
	if cfg.BedrockAuth != "apiKey" || (cfg.APIKeyFile == "" && strings.TrimSpace(cfg.APIKey) == "") {
		return BedrockRoute{}, fmt.Errorf("bedrock Chat Completions requires bedrockAuth: apiKey and an apiKeyFile")
	}
	return route, nil
}
