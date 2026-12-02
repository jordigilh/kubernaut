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
package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// ToolCallOverride specifies a tool call that the mock-LLM should return
// for a given scenario instead of following the normal DAG path.
type ToolCallOverride struct {
	Name      string                 `yaml:"name"`
	Arguments map[string]interface{} `yaml:"arguments,omitempty"`

	// NextToolCall recursively chains an additional tool call after this
	// one's result arrives, allowing next_tool_call: to nest arbitrarily
	// deep in YAML (issue #1853). E.g.:
	//   tool_call: {name: investigate}
	//   next_tool_call:
	//     name: discover_workflows
	//     next_tool_call:
	//       name: select_workflow
	NextToolCall *ToolCallOverride `yaml:"next_tool_call,omitempty"`

	// FallbackArguments replaces Arguments in its entirety when at least one
	// "$from_tool:<tool>:<field>" placeholder in Arguments cannot be resolved
	// (the referenced tool was never called earlier in this conversation).
	// This mirrors tool schemas with mutually exclusive argument sets -- e.g.
	// kubernaut_investigate accepts EITHER rr_id (continue/take over an
	// existing session) OR namespace/kind/name (create a new RR) -- so a
	// scenario scripted for the "continue" case can gracefully degrade to
	// the "create new" case instead of sending a half-resolved/literal
	// template string. Added for issue #1853 after a live cluster showed
	// af_investigate failing this exact way when invoked with no prior
	// kubernaut_remediate call in the session.
	FallbackArguments map[string]interface{} `yaml:"fallback_arguments,omitempty"`
}

// UsageOverride scripts distinctive per-scenario token counts for E2E
// token assertions (issue #2387). All fields are plain ints (not pointers):
// a nil Usage pointer means "no override, keep the response builders'
// deterministic defaults", so existing scenarios are unaffected.
type UsageOverride struct {
	PromptTokens     int `yaml:"prompt_tokens"`
	CompletionTokens int `yaml:"completion_tokens"`
	TotalTokens      int `yaml:"total_tokens"`
}

// ScenarioOverride defines optional per-scenario overrides from a YAML config file.
type ScenarioOverride struct {
	WorkflowID string             `yaml:"workflow_id,omitempty"`
	Confidence *float64           `yaml:"confidence,omitempty"`
	ForceText  *bool              `yaml:"force_text,omitempty"`
	ToolCall   *ToolCallOverride  `yaml:"tool_call,omitempty"`
	ToolCalls  []ToolCallOverride `yaml:"tool_calls,omitempty"`
	Usage      *UsageOverride     `yaml:"usage,omitempty"`
}

// ScenarioSelectorOverride defines a declarative scenario selector injected via YAML.
// Consumers (e.g., AF E2E tests) use this to map prompt keywords or signal-name
// patterns to specific tool call responses without modifying mock-LLM code.
//
// When MatchLastOnly is true, keyword matching uses only the last user message
// instead of the full conversation history. This prevents prior-turn keywords
// from shadowing later-turn keywords in multi-turn ADK agent conversations.
type ScenarioSelectorOverride struct {
	Name           string            `yaml:"name"`
	Keywords       []string          `yaml:"keywords,omitempty"`
	SignalPatterns []string          `yaml:"signal_patterns,omitempty"`
	Caller         string            `yaml:"caller,omitempty"`
	Phase          string            `yaml:"phase,omitempty"`
	WorkflowID     string            `yaml:"workflow_id,omitempty"`
	ActionType     string            `yaml:"action_type,omitempty"`
	Parameters     map[string]string `yaml:"parameters,omitempty"`
	ToolCall       ToolCallOverride  `yaml:"tool_call"`
	MatchLastOnly  bool              `yaml:"match_last_only,omitempty"`
	RepeatToolCall bool              `yaml:"repeat_tool_call,omitempty"`
	ThoughtText    string            `yaml:"thought_text,omitempty"`
	NextToolCall   *ToolCallOverride `yaml:"next_tool_call,omitempty"`

	// RCA typed fields (issue #2732): selector-driven signals previously
	// submitted empty root_cause_analysis payloads because these fields had
	// no YAML representation, so KA's select_workflow gate refused them with
	// "RCA requires human review". RootCause is the gate-clearing field;
	// Severity is payload fidelity only (KA's parser ignores model-authored
	// severity) but mirrors the golden-transcript shape. ContributingFactors
	// maps to MockScenarioConfig.Contributing (empty falls back to the
	// traffic_spike/resource_limits defaults in the response builders).
	RootCause           string   `yaml:"root_cause,omitempty"`
	Severity            string   `yaml:"severity,omitempty"`
	ContributingFactors []string `yaml:"contributing_factors,omitempty"`
	SignalName          string   `yaml:"signal_name,omitempty"`

	// WorkflowIDPresent records whether the YAML source contained an
	// explicit workflow_id key (issue #2724). It is set by UnmarshalYAML
	// only; Go-constructed selectors leave it false. A present-but-empty
	// key is the signature of a consumer whose catalog lookup failed
	// (kubernaut-console's generated selectors), which validateScenarioSelector
	// rejects at load time instead of letting the empty ID fail trusted
	// catalog verification at request time.
	WorkflowIDPresent bool `yaml:"-"`

	// ForceText overrides the pinned tool-protocol default for this selector
	// (issue #2732): nil keeps ForceText=false (tool calls), true forces text
	// responses so the global MOCK_LLM_FORCE_TEXT behavior can be restored
	// per-scenario for validation self-correction turns.
	ForceText *bool `yaml:"force_text,omitempty"`
}

// UnmarshalYAML decodes the selector and records whether the source mapping
// carried an explicit workflow_id key (issue #2724). yaml.v3 otherwise erases
// the distinction between `workflow_id: ""` and an omitted key, because both
// decode to the empty string.
func (s *ScenarioSelectorOverride) UnmarshalYAML(value *yaml.Node) error {
	type selectorAlias ScenarioSelectorOverride
	var alias selectorAlias
	if err := value.Decode(&alias); err != nil {
		return fmt.Errorf("decoding scenario selector: %w", err)
	}
	*s = ScenarioSelectorOverride(alias)
	s.WorkflowIDPresent = mappingHasKey(value, "workflow_id")
	return nil
}

// mappingHasKey reports whether a YAML mapping node contains the given key,
// following merge keys (`<<`) into the values they reference. Merge status
// and key names are matched exactly as the yaml.v3 decoder interprets them
// (merge keys via the isMerge predicate, aliases resolved, !!binary decoded)
// so a key written through an alias, binary tag or stray !!merge tag cannot
// hide — or impersonate — the field it names. Merge values may be alias
// nodes, anchored or plain mapping nodes, or sequences thereof; all forms
// are traversed recursively.
func mappingHasKey(node *yaml.Node, key string) bool {
	if node == nil {
		return false
	}
	if node.Kind == yaml.AliasNode {
		return mappingHasKey(node.Alias, key)
	}
	if node.Kind != yaml.MappingNode {
		return false
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		keyNode, valueNode := node.Content[i], node.Content[i+1]
		// Merge status is decided on the original key node, and only when the
		// key matches yaml.v3's own isMerge predicate (a scalar `<<`): the
		// decoder ignores aliased merge keys, and a key merely tagged
		// !!merge but named otherwise is an ordinary field — following
		// either as a merge could recurse into a self-referencing value
		// forever (fatal stack overflow).
		if isMergeKey(keyNode) {
			if valueNode.Kind == yaml.SequenceNode {
				for _, item := range valueNode.Content {
					if mappingHasKey(item, key) {
						return true
					}
				}
				continue
			}
			if mappingHasKey(valueNode, key) {
				return true
			}
			continue
		}
		if decodedKeyName(keyNode) == key {
			return true
		}
	}
	return false
}

// isMergeKey mirrors yaml.v3's isMerge predicate (decode.go): a merge key is
// a scalar `<<` whose tag is empty, non-specific, or !!merge. A key merely
// tagged !!merge but named otherwise (e.g. `? !!merge workflow_id`) is an
// ordinary field for the decoder and must be name-compared, not traversed.
func isMergeKey(keyNode *yaml.Node) bool {
	return keyNode.Kind == yaml.ScalarNode && keyNode.Value == "<<" &&
		(keyNode.Tag == "" || keyNode.Tag == "!" || keyNode.Tag == "!!merge" || keyNode.Tag == "tag:yaml.org,2002:merge")
}

// decodedKeyName returns a mapping key's text as the yaml.v3 decoder
// interprets it for struct field matching: alias references resolve to their
// target, and !!binary keys decode from base64.
func decodedKeyName(keyNode *yaml.Node) string {
	if keyNode == nil {
		return ""
	}
	if keyNode.Kind == yaml.AliasNode {
		return decodedKeyName(keyNode.Alias)
	}
	if keyNode.Tag == "!!binary" {
		if decoded, err := base64.StdEncoding.DecodeString(keyNode.Value); err == nil {
			return string(decoded)
		}
	}
	return keyNode.Value
}

// KeywordScenarioOverride is retained for source compatibility with existing
// test fixtures. New scenarios should use ScenarioSelectorOverride.
//
// Deprecated: use ScenarioSelectorOverride.
type KeywordScenarioOverride = ScenarioSelectorOverride

// TranscriptStepOverride defines one exact user-turn/tool-call pair in an
// explicit A2A conversation transcript. Unlike ScenarioSelectorOverride, the
// user message is matched as a complete, case-insensitive string.
type TranscriptStepOverride struct {
	User     string           `yaml:"user"`
	ToolCall ToolCallOverride `yaml:"tool_call"`
}

// TranscriptScenarioOverride defines the ordered turns of one A2A journey.
// Each step is selected from the current last user message, not accumulated
// assistant text or prior tool-call arguments.
type TranscriptScenarioOverride struct {
	Name   string                   `yaml:"name"`
	Caller string                   `yaml:"caller,omitempty"`
	Phase  string                   `yaml:"phase,omitempty"`
	Steps  []TranscriptStepOverride `yaml:"steps"`
}

// Overrides holds the parsed YAML override configuration.
type Overrides struct {
	Mode                string                       `yaml:"mode"`
	Scenarios           map[string]ScenarioOverride  `yaml:"scenarios"`
	ScenarioSelectors   []ScenarioSelectorOverride   `yaml:"scenario_selectors,omitempty"`
	KeywordScenarios    []ScenarioSelectorOverride   `yaml:"keyword_scenarios,omitempty"` // Deprecated: use scenario_selectors.
	TranscriptScenarios []TranscriptScenarioOverride `yaml:"transcript_scenarios,omitempty"`
}

// LoadYAMLOverrides reads a YAML overrides file. If the path is empty or the
// file does not exist, it returns an empty Overrides struct and no error,
// enabling graceful fallback to deterministic defaults.
func LoadYAMLOverrides(path string) (*Overrides, error) {
	if path == "" {
		return &Overrides{Scenarios: map[string]ScenarioOverride{}}, nil
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return &Overrides{Scenarios: map[string]ScenarioOverride{}}, nil
		}
		return nil, err
	}

	var o Overrides
	if err := yaml.Unmarshal(data, &o); err != nil {
		return nil, err
	}

	if o.Scenarios == nil {
		o.Scenarios = map[string]ScenarioOverride{}
	}
	if err := validateScenarioSelectors(o.ScenarioSelectors); err != nil {
		return nil, err
	}
	if err := validateScenarioSelectors(o.KeywordScenarios); err != nil {
		return nil, err
	}
	if err := validateTranscriptScenarios(o.TranscriptScenarios); err != nil {
		return nil, err
	}

	return &o, nil
}

func validateScenarioSelectors(selectors []ScenarioSelectorOverride) error {
	seen := make(map[string]struct{}, len(selectors))
	for _, selector := range selectors {
		name := strings.ToLower(strings.TrimSpace(selector.Name))
		if _, exists := seen[name]; exists {
			return errors.New("scenario selector names must be unique")
		}
		seen[name] = struct{}{}
		if err := validateScenarioSelector(selector); err != nil {
			return err
		}
	}
	return nil
}

func validateScenarioSelector(selector ScenarioSelectorOverride) error {
	if strings.TrimSpace(selector.Name) == "" {
		return errors.New("scenario selector name is required")
	}
	if selector.Caller != "" && selector.Caller != "af" && selector.Caller != "ka" {
		return errors.New("scenario selector caller must be one of: af, ka")
	}
	if selector.Phase != "" && !validScenarioSelectorPhase(selector.Phase) {
		return errors.New("scenario selector phase is invalid")
	}
	if len(selector.Keywords) == 0 && len(selector.SignalPatterns) == 0 {
		return errors.New("scenario selector must define at least one keyword or signal pattern")
	}
	if err := validateNonEmptyScenarioValues(selector.Keywords, "scenario selector keyword must not be empty"); err != nil {
		return err
	}
	if err := validateNonEmptyScenarioValues(selector.SignalPatterns, "scenario selector signal pattern must not be empty"); err != nil {
		return err
	}
	if strings.TrimSpace(selector.ToolCall.Name) == "" {
		return errors.New("scenario selector tool call name is required")
	}
	if err := validateScenarioSelectorSeverity(selector.Severity); err != nil {
		return err
	}
	if err := validateScenarioSelectorWorkflowID(selector); err != nil {
		return err
	}
	return nil
}

// validateScenarioSelectorWorkflowID enforces the workflow_id contract for
// declarative selectors (issue #2724). A selector's WorkflowID flows into
// requests two ways: get_workflow tool arguments embed it verbatim
// (response/openai.go buildToolArguments), and an empty ID makes analysisJSON
// omit selected_workflow entirely from the submit payload — a silently
// degraded response. Non-empty submitted IDs are then verified against the
// trusted catalog (pkg/shared/workflowidentity/verify.go). An empty ID either
// way surfaces at request time with a far less actionable symptom, so two
// shapes are rejected at load time:
//
//   - an explicit workflow_id key whose value is empty or whitespace — the
//     signature of a consumer whose catalog lookup failed when generating the
//     selector (kubernaut-console's live-E2E lane);
//   - a phase: workflow_selection selector without a workflow_id — the phase
//     declares the selector drives workflow selection, whose submitted ID
//     comes from this field.
//
// Selectors that legitimately omit workflow_id (investigation, kubectl,
// RCA-only and discovery shapes) remain valid. FedRAMP SI-10 (input
// validation at the configuration load boundary); BR-MOCK-033 / BR-MOCK-071.
func validateScenarioSelectorWorkflowID(selector ScenarioSelectorOverride) error {
	if strings.TrimSpace(selector.WorkflowID) == "" {
		if selector.WorkflowIDPresent {
			return fmt.Errorf("scenario selector %q has an explicit empty workflow_id; fix the catalog lookup that generated it or remove the field", selector.Name)
		}
		if selector.Phase == "workflow_selection" {
			return fmt.Errorf("scenario selector %q declares phase workflow_selection and must define a non-empty workflow_id", selector.Name)
		}
	}
	return nil
}

// validScenarioSelectorSeverities mirrors the AF alert severity enum
// (pkg/apifrontend/tools/af_alerts.go). KA's parser ignores model-authored
// RCA severity, so this is authoring hygiene only: it catches mock YAML
// typos at load time instead of producing a silently degraded payload.
func validateScenarioSelectorSeverity(severity string) error {
	if severity == "" {
		return nil
	}
	switch strings.ToLower(strings.TrimSpace(severity)) {
	case "critical", "high", "warning", "info":
		return nil
	default:
		return errors.New("scenario selector severity must be one of: critical, high, warning, info")
	}
}

func validateNonEmptyScenarioValues(values []string, message string) error {
	for _, value := range values {
		if strings.TrimSpace(value) == "" {
			return errors.New(message)
		}
	}
	return nil
}

func validScenarioSelectorPhase(phase string) bool {
	switch phase {
	case "rca", "investigation", "workflow_discovery", "workflow_selection", "remediation":
		return true
	default:
		return false
	}
}

func validateTranscriptScenarios(transcripts []TranscriptScenarioOverride) error {
	seen := make(map[string]struct{}, len(transcripts))
	for _, transcript := range transcripts {
		if strings.TrimSpace(transcript.Name) == "" {
			return errors.New("transcript scenario name is required")
		}
		name := strings.ToLower(strings.TrimSpace(transcript.Name))
		if _, exists := seen[name]; exists {
			return errors.New("transcript scenario names must be unique")
		}
		seen[name] = struct{}{}
		if len(transcript.Steps) == 0 {
			return errors.New("transcript scenario must define at least one step")
		}
		for _, step := range transcript.Steps {
			if strings.TrimSpace(step.User) == "" {
				return errors.New("transcript step user message is required")
			}
			if strings.TrimSpace(step.ToolCall.Name) == "" {
				return errors.New("transcript step tool call name is required")
			}
		}
	}
	return nil
}
