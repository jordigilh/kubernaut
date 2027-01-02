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
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/internal/kubernautagent/config"
	pkgconfig "github.com/jordigilh/kubernaut/pkg/kubernautagent/config"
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
		if auth == pkgconfig.BedrockAuthAPIKey {
			cfg.APIKey = "selected"
		}
		if valid {
			Expect(resolveBedrock1582(cfg)).To(Succeed())
		} else {
			Expect(resolveBedrock1582(cfg)).To(MatchError(ContainSubstring("model")))
		}
		// The API Frontend shares the type but has no Bedrock builder.
		Expect(cfg.Validate("agent.llm")).To(HaveOccurred())
	},
		Entry("Claude IRSA", claude1582, pkgconfig.BedrockAuthIRSA, true),
		Entry("Claude Pod Identity", claude1582, pkgconfig.BedrockAuthPodIdentity, true),
		Entry("Runtime", runtime1582, pkgconfig.BedrockAuthAPIKey, true),
		Entry("Mantle", mantle1582, pkgconfig.BedrockAuthAPIKey, true),
		Entry("unsupported geographic prefix", "eu."+claude1582[3:], pkgconfig.BedrockAuthIRSA, false),
		Entry("legacy model", "anthropic.claude-v2", pkgconfig.BedrockAuthIRSA, false),
		Entry("similar prefix", runtime1582+"-other", pkgconfig.BedrockAuthAPIKey, false),
		Entry("unknown model", "model.invalid", pkgconfig.BedrockAuthAPIKey, false),
	)
	DescribeTable("UT-KA-1582-002 rejects missing or malformed regions", func(region string) {
		cfg := bedrockProfile1582(claude1582, pkgconfig.BedrockAuthIRSA)
		cfg.BedrockRegion = region
		Expect(resolveBedrock1582(cfg)).To(MatchError(ContainSubstring("bedrockRegion")))
	}, Entry("missing", ""), Entry("path", "us-east-1/path"), Entry("host", "us-east-1.invalid"), Entry("spaces", "us east 1"))
	It("UT-KA-1582-002 refuses a custom destination and Azure routing", func() {
		cfg := bedrockProfile1582(claude1582, pkgconfig.BedrockAuthIRSA)
		cfg.Endpoint = "https://other.invalid"
		Expect(resolveBedrock1582(cfg)).To(MatchError(ContainSubstring("endpoint")))
		cfg.Endpoint = ""
		cfg.AzureAPIVersion = "v1"
		Expect(resolveBedrock1582(cfg)).To(MatchError(ContainSubstring("azureApiVersion")))
	})
	It("UT-KA-1582-003 never infers IAM or substitutes another credential", func() {
		Expect(resolveBedrock1582(bedrockProfile1582(claude1582, "iam"))).To(MatchError(ContainSubstring("podIdentity or irsa")))
		Expect(resolveBedrock1582(bedrockProfile1582(claude1582, pkgconfig.BedrockAuthAPIKey))).To(MatchError(ContainSubstring("podIdentity or irsa")))
		Expect(resolveBedrock1582(bedrockProfile1582(claude1582, ""))).To(MatchError(ContainSubstring("bedrockAuth")))
		Expect(resolveBedrock1582(bedrockProfile1582(runtime1582, pkgconfig.BedrockAuthIRSA))).To(MatchError(ContainSubstring("bedrockAuth")))
		cfg := bedrockProfile1582(claude1582, pkgconfig.BedrockAuthIRSA)
		cfg.APIKeyFile = writeResolutionSecret("conflicting")
		Expect(resolveBedrock1582(cfg)).To(MatchError(ContainSubstring("apiKeyFile")))
		keyCfg := bedrockProfile1582(mantle1582, pkgconfig.BedrockAuthAPIKey)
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
	DescribeTable("UT-KA-1582-010 identifies both key sources when IAM forbids credentials", func(file bool) {
		cfg := bedrockProfile1582(claude1582, pkgconfig.BedrockAuthIRSA)
		rt := config.LLMRuntimeConfig{}
		if file {
			rt.APIKeyFile = writeResolutionSecret("fixture-private-value")
		} else {
			// APIKey is an in-memory field, never a YAML credential.
			rt.APIKey = "fixture-private-value"
		}
		_, err := config.ResolveEffectiveLLM(cfg, rt, nil, "ai.llm")
		Expect(err).To(MatchError("ai.llm: bedrock Claude requires bedrockAuth: podIdentity or irsa with no apiKey or apiKeyFile"))
	}, Entry("in-memory key", false), Entry("file reference", true))

	DescribeTable("UT-KA-1582-007 rejects invalid manual Claude budgets before any request", func(budget int) {
		cfg := bedrockProfile1582(claude1582, pkgconfig.BedrockAuthIRSA)
		cfg.Reasoning = &types.LLMReasoningConfig{Enabled: true, BudgetTokens: budget}
		Expect(resolveBedrock1582(cfg)).To(MatchError(ContainSubstring("budgetTokens")))
	}, Entry("negative", -1), Entry("below minimum", 1023), Entry("no reply space", 64000))
	DescribeTable("UT-KA-1582-008 limits dispatch to commercial AWS regions", func(region string, allowed bool) {
		cfg := bedrockProfile1582(mantle1582, pkgconfig.BedrockAuthAPIKey)
		cfg.APIKey = "selected"
		cfg.BedrockRegion = region
		err := resolveBedrock1582(cfg)
		if allowed {
			Expect(err).NotTo(HaveOccurred())
			return
		}
		Expect(err).To(MatchError(ContainSubstring("bedrockRegion")))
		Expect(strings.Count(err.Error(), "ai.llm")).To(Equal(1))
	}, Entry("US", "us-east-1", true), Entry("Mexico", "mx-central-1", true),
		Entry("EU", "eu-central-1", true), Entry("Asia Pacific", "ap-southeast-2", true),
		Entry("China", "cn-north-1", false), Entry("GovCloud", "us-gov-west-1", false),
		Entry("Sovereign Cloud", "eusc-de-east-1", false), Entry("ISO", "us-iso-east-1", false),
		Entry("ISO-B", "us-isob-east-1", false), Entry("ISO-E", "eu-isoe-west-1", false),
		Entry("ISO-F", "us-isof-south-1", false), Entry("unknown prefix", "zz-east-1", false),
	)
	It("UT-KA-1582-008 identifies each invalid profile once", func() {
		cfg := bedrockProfile1582(claude1582, pkgconfig.BedrockAuthIRSA)
		cfg.BedrockRegion = ""
		rt := config.LLMRuntimeConfig{Model: claude1582, PhaseModels: map[string]*types.LLMConfig{"rca": &cfg}}
		for _, prefix := range []string{"ai.llm", "ai.alignmentCheck.llm", `phaseModels["rca"]`} {
			_, err := config.ResolveEffectiveLLM(types.LLMConfig{}, rt, &cfg, prefix)
			Expect(err).To(MatchError(ContainSubstring("bedrockRegion")))
			Expect(strings.Count(err.Error(), prefix)).To(Equal(1))
		}
		Expect(rt.Validate("bedrock")).To(MatchError(ContainSubstring(`phaseModels["rca"]`)))
	})
	DescribeTable("UT-KA-1582-007 reserves room for an ordinary answer on every profile", func(budget int, valid bool) {
		cfg := bedrockProfile1582(claude1582, pkgconfig.BedrockAuthIRSA)
		cfg.Reasoning = &types.LLMReasoningConfig{Enabled: true, BudgetTokens: budget}
		rt := config.LLMRuntimeConfig{Model: claude1582, PhaseModels: map[string]*types.LLMConfig{"rca": &cfg}}
		_, alignmentErr := config.ResolveEffectiveLLM(types.LLMConfig{}, rt, &cfg, "ai.alignmentCheck.llm")
		for _, err := range []error{resolveBedrock1582(cfg), rt.Validate("bedrock"), alignmentErr} {
			if valid {
				Expect(err).NotTo(HaveOccurred())
			} else {
				Expect(err).To(MatchError(ContainSubstring("budgetTokens")))
			}
		}
	}, Entry("one reply token", 21332, true), Entry("no reply token", 21333, false), Entry("streaming-only", 63000, false))
	It("UT-KA-1582-004 validates sibling profiles independently including transport and reasoning", func() {
		base := bedrockProfile1582(mantle1582, pkgconfig.BedrockAuthAPIKey)
		base.APIKeyFile = writeResolutionSecret("base")
		sibling := bedrockProfile1582(claude1582, pkgconfig.BedrockAuthIRSA)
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
