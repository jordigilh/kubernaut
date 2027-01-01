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

package config_test

import (
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/internal/kubernautagent/config"
	"github.com/jordigilh/kubernaut/pkg/shared/types"
)

const (
	claude1582  = "us.anthropic.claude-haiku-4-5-20251001-v1:0"
	runtime1582 = "openai.gpt-oss-20b-1:0"
	mantle1582  = "openai.gpt-oss-20b"
)

func bedrockProfile1582(model, auth string) types.LLMConfig {
	cfg, err := config.Load(fmt.Appendf(nil, "ai:\n  llm: {provider: bedrock, model: %q, bedrockAuth: %q, bedrockRegion: us-east-1}\n", model, auth))
	Expect(err).NotTo(HaveOccurred())
	return cfg.AI.LLM
}

func resolveBedrock1582(cfg types.LLMConfig) error {
	_, err := config.ResolveEffectiveLLM(cfg, config.LLMRuntimeConfig{}, nil, "ai.llm")
	return err
}

var _ = Describe("BR-AI-086, BR-AI-090 Bedrock profile resolution", func() {
	DescribeTable("UT-KA-1582-001 accepts only exact tested model IDs", func(model, auth string, valid bool) {
		cfg := bedrockProfile1582(model, auth)
		if auth == "apiKey" {
			cfg.APIKey = "selected"
		}
		if valid {
			Expect(resolveBedrock1582(cfg)).To(Succeed())
		} else {
			Expect(resolveBedrock1582(cfg)).To(MatchError(ContainSubstring("model")))
		}
		// The API Frontend shares the type but has no Bedrock builder.
		Expect(cfg.Validate("agent.llm")).To(HaveOccurred())
	}, Entry("Claude", claude1582, "iam", true), Entry("Runtime", runtime1582, "apiKey", true), Entry("Mantle", mantle1582, "apiKey", true),
		Entry("unsupported geographic prefix", "eu."+claude1582[3:], "iam", false),
		Entry("legacy model", "anthropic.claude-v2", "iam", false),
		Entry("similar prefix", runtime1582+"-other", "apiKey", false),
		Entry("unknown model", "model.invalid", "apiKey", false),
	)
	DescribeTable("UT-KA-1582-002 rejects missing or malformed regions", func(region string) {
		cfg := bedrockProfile1582(claude1582, "iam")
		cfg.BedrockRegion = region
		Expect(resolveBedrock1582(cfg)).To(MatchError(ContainSubstring("bedrockRegion")))
	}, Entry("missing", ""), Entry("path", "us-east-1/path"), Entry("host", "us-east-1.invalid"), Entry("spaces", "us east 1"))
	It("UT-KA-1582-002 refuses a custom destination and Azure routing", func() {
		cfg := bedrockProfile1582(claude1582, "iam")
		cfg.Endpoint = "https://other.invalid"
		Expect(resolveBedrock1582(cfg)).To(MatchError(ContainSubstring("endpoint")))
		cfg.Endpoint = ""
		cfg.AzureAPIVersion = "v1"
		Expect(resolveBedrock1582(cfg)).To(MatchError(ContainSubstring("azureApiVersion")))
	})
	It("UT-KA-1582-003 never infers IAM or substitutes another credential", func() {
		Expect(resolveBedrock1582(bedrockProfile1582(claude1582, ""))).To(MatchError(ContainSubstring("bedrockAuth")))
		Expect(resolveBedrock1582(bedrockProfile1582(runtime1582, "iam"))).To(MatchError(ContainSubstring("bedrockAuth")))
		cfg := bedrockProfile1582(claude1582, "iam")
		cfg.APIKeyFile = writeResolutionSecret("conflicting")
		Expect(resolveBedrock1582(cfg)).To(MatchError(ContainSubstring("apiKeyFile")))
		keyCfg := bedrockProfile1582(mantle1582, "apiKey")
		Expect(resolveBedrock1582(keyCfg)).To(MatchError(ContainSubstring("apiKeyFile")))
		keyCfg.APIKeyFile = writeResolutionSecret("  ")
		Expect(resolveBedrock1582(keyCfg)).To(MatchError(ContainSubstring("empty")))
		keyCfg.APIKeyFile = writeResolutionSecret("selected")
		keyCfg.OAuth2.Enabled = true
		Expect(resolveBedrock1582(keyCfg)).To(MatchError(ContainSubstring("oauth2")))
		keyCfg.OAuth2.Enabled = false
		keyCfg.CustomHeaders = []types.LLMHeaderDef{{Name: "aUtHoRiZaTiOn", Value: "Bearer other"}}
		Expect(resolveBedrock1582(keyCfg)).To(MatchError(ContainSubstring("customHeaders")))
	})
	DescribeTable("UT-KA-1582-007 rejects invalid manual Claude budgets before any request", func(budget int) {
		cfg := bedrockProfile1582(claude1582, "iam")
		cfg.Reasoning = &types.LLMReasoningConfig{Enabled: true, BudgetTokens: budget}
		Expect(resolveBedrock1582(cfg)).To(MatchError(ContainSubstring("budgetTokens")))
	}, Entry("negative", -1), Entry("below minimum", 1023), Entry("no reply space", 64000))
	It("UT-KA-1582-004 validates sibling profiles independently including transport and reasoning", func() {
		base := bedrockProfile1582(mantle1582, "apiKey")
		base.APIKeyFile = writeResolutionSecret("base")
		sibling := bedrockProfile1582(claude1582, "iam")
		rt := config.LLMRuntimeConfig{Model: mantle1582, PhaseModels: map[string]*types.LLMConfig{"rca": &sibling}}
		Expect(rt.Validate(base.Provider)).To(Succeed())
		profile, err := config.ResolveEffectiveLLM(base, rt, &sibling, "phaseModels.rca")
		Expect(err).NotTo(HaveOccurred())
		Expect(profile.APIKey).To(BeEmpty())
		Expect(profile.APIKeyFile).To(BeEmpty())
		sibling.Reasoning = &types.LLMReasoningConfig{Enabled: true, Effort: "none"}
		Expect(rt.Validate(base.Provider)).To(MatchError(ContainSubstring("reasoning")))
		sibling.Reasoning = nil
		sibling.TLSCaFile = "relative.crt"
		Expect(rt.Validate(base.Provider)).To(MatchError(ContainSubstring("tlsCaFile")))
	})
})
