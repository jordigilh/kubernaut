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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/test/services/mock-llm/config"
	"github.com/jordigilh/kubernaut/test/services/mock-llm/scenarios"
)

// Issue #2732: selector scenarios pin ForceText so the global
// MOCK_LLM_FORCE_TEXT flag is dead for them. An explicit per-selector
// force_text: true must force text responses even when discovery tools are
// present. In-package (not handlers_test) because shouldUseToolProtocol is
// unexported. BR-TESTING-001.
var _ = Describe("shouldUseToolProtocol with selector force_text (issue #2732)", func() {

	DescribeTable("UT-MOCK-2732-006: force_text=true yields text in every mode",
		func(mode string, hasDiscoveryTools bool) {
			cfg := scenarios.MockScenarioConfig{ForceText: scenarios.BoolPtr(true)}
			Expect(shouldUseToolProtocol(mode, false, cfg, hasDiscoveryTools, 3)).To(BeFalse())
		},
		Entry("interactive with discovery tools", config.ModeInteractive, true),
		Entry("interactive without discovery tools", config.ModeInteractive, false),
		Entry("autonomous", config.ModeAutonomous, false),
		Entry("full mode", config.ModeFull, false),
	)

	It("UT-MOCK-2732-007: pinned false keeps tool protocol even when global force-text is on", func() {
		cfg := scenarios.MockScenarioConfig{ForceText: scenarios.BoolPtr(false)}
		// Global MOCK_LLM_FORCE_TEXT=true must not override the pinned scenario value.
		Expect(shouldUseToolProtocol(config.ModeFull, true, cfg, true, 3)).To(BeTrue())
	})

	It("UT-MOCK-2732-008: nil ForceText defers to the global flag in full mode", func() {
		cfg := scenarios.MockScenarioConfig{}
		Expect(shouldUseToolProtocol(config.ModeFull, true, cfg, false, 3)).To(BeFalse())
		Expect(shouldUseToolProtocol(config.ModeFull, false, cfg, false, 3)).To(BeTrue())
	})
})
