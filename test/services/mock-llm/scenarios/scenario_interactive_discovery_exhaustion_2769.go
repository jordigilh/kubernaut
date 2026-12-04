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

package scenarios

import (
	"strings"
	"sync/atomic"

	"github.com/jordigilh/kubernaut/pkg/shared/uuid"
	"github.com/jordigilh/kubernaut/test/services/mock-llm/conversation"
)

// interactiveDiscoveryExhaustionSignal is the synthetic signal the #2769
// E2E-FP interactive lane uses to drive a terminal discovery failure.
const interactiveDiscoveryExhaustionSignal = "InteractiveDiscoveryExhaustion2769"

// interactiveDiscoveryExhaustionScenario simulates an LLM that keeps
// submitting an invalid workflow selection: the workflow ID is real (listed
// by list_workflows, so the discovery planner completes its three-step
// protocol), but the submit omits the required non-KA-managed
// MEMORY_LIMIT_NEW parameter and adds an undeclared one. Every
// self-correction turn repeats the same invalid payload, so
// validator.SelfCorrect exhausts its max-3 budget and the interactive
// discovery concludes in the typed human-review state that #2769's
// autoCloseOnTerminalDiscovery must terminate (#2769, BR-INTERACTIVE-010,
// BR-KA-191/BR-KA-197).
type interactiveDiscoveryExhaustionScenario struct {
	submitsSent  atomic.Int64
	overrideWfID string // set by the registry when YAML overrides carry the DS-assigned UUID
}

const interactiveDiscoveryExhaustionName = "interactive_discovery_exhaustion_2769"

func (s *interactiveDiscoveryExhaustionScenario) Name() string { return interactiveDiscoveryExhaustionName }

func (s *interactiveDiscoveryExhaustionScenario) Match(ctx *DetectionContext) (bool, float64) {
	signal := extractSignal(ctx)
	if strings.Contains(signal, strings.ToLower(interactiveDiscoveryExhaustionSignal)) {
		return true, 1.05
	}
	combined := strings.ToLower(ctx.Content + " " + ctx.AllText)
	if strings.Contains(combined, strings.ToLower(interactiveDiscoveryExhaustionSignal)) {
		return true, 1.05
	}
	return false, 0
}

// MarkSubmitSent is called by the handler after it writes a
// submit_result_with_workflow response for this scenario.
func (s *interactiveDiscoveryExhaustionScenario) MarkSubmitSent() {
	s.submitsSent.Add(1)
}

func (s *interactiveDiscoveryExhaustionScenario) Metadata() ScenarioMetadata {
	return ScenarioMetadata{
		Name:        interactiveDiscoveryExhaustionName,
		Description: "Interactive discovery self-correction exhaustion (#2769)",
	}
}

func (s *interactiveDiscoveryExhaustionScenario) DAG() *conversation.DAG { return nil }

func (s *interactiveDiscoveryExhaustionScenario) Config() MockScenarioConfig {
	// Deliberately identical on every turn, correction turns included: the
	// missing required MEMORY_LIMIT_NEW and the undeclared parameter are
	// never fixed, so validation fails until exhaustion.
	return MockScenarioConfig{
		ScenarioName:    interactiveDiscoveryExhaustionName,
		SignalName:      interactiveDiscoveryExhaustionSignal,
		Severity:        "high",
		Confidence:      0.6,
		RootCause:       "Interactive discovery exhaustion fixture for #2769",
		ResourceKind:    "Deployment",
		ResourceName:    "memory-eater",
		ResourceNS:      "default",
		APIVersion:      "apps/v1",
		WorkflowName:    "oomkill-increase-memory-v1",
		ActionType:      "IncreaseMemoryLimits",
		WorkflowID:      s.effectiveWorkflowID(),
		WorkflowTitle:   "Increase Memory Limits",
		IsActionable:    BoolPtr(true),
		InvestigationOutcome: "actionable",
		// Missing required MEMORY_LIMIT_NEW; UNDECLARED_EXTRA is stripped and
		// reported by the parameter validator (BR-AI-023 hallucination path).
		Parameters: map[string]string{
			"UNDECLARED_EXTRA": "not-a-declared-parameter",
		},
	}
}

func (s *interactiveDiscoveryExhaustionScenario) effectiveWorkflowID() string {
	if s.overrideWfID != "" {
		return s.overrideWfID
	}
	return uuid.DeterministicUUID("oomkill-increase-memory-v1")
}

func interactiveDiscoveryExhaustionScenarioNew() *interactiveDiscoveryExhaustionScenario {
	return &interactiveDiscoveryExhaustionScenario{}
}
