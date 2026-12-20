/*
Copyright 2025 Jordi Gil.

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

package evaluator

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	rego "github.com/open-policy-agent/opa/v1/rego"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	signalprocessingv1alpha1 "github.com/jordigilh/kubernaut/api/signalprocessing/v1alpha1"
	kubelog "github.com/jordigilh/kubernaut/pkg/log"
	"github.com/jordigilh/kubernaut/pkg/shared/hotreload"
	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"
)

const (
	evaluationTimeout = 5 * time.Second
	regoEvalTimeout   = 100 * time.Millisecond

	maxKeys         = 10
	maxValuesPerKey = 5
	maxKeyLength    = 63
	maxValueLength  = 100

	queryEnvironment  = "data.signalprocessing.environment"
	querySeverity     = "data.signalprocessing.severity"
	queryPriority     = "data.signalprocessing.priority"
	queryCustomLabels = "data.signalprocessing.labels"
	// queryCluster (BR-FLEET-003, #1511): unlike the queries above, policies
	// are not required to define a `cluster` rule at all -- an undefined
	// query path is a valid "no classification" outcome, not a compile or
	// evaluation error.
	queryCluster = "data.signalprocessing.cluster"
)

var (
	reservedPrefixes = []string{"kubernaut.ai/", "system/"}
	validPriorities  = map[string]bool{"P0": true, "P1": true, "P2": true, "P3": true}

	// normalizeEnv maps Rego-output environment strings to PascalCase CRD enum values.
	// BR-COMMON-001: All CRD enum values use PascalCase.
	normalizeEnv = map[string]signalprocessingv1alpha1.Environment{
		"production":  signalprocessingv1alpha1.EnvironmentProduction,
		"staging":     signalprocessingv1alpha1.EnvironmentStaging,
		"development": signalprocessingv1alpha1.EnvironmentDevelopment,
		"test":        signalprocessingv1alpha1.EnvironmentTest,
		"unknown":     signalprocessingv1alpha1.EnvironmentUnknown,
	}
)

// Evaluator provides unified OPA Rego evaluation for all SignalProcessing
// classification rules from a single policy.rego file.
//
// ADR-060: Replaces 5 separate classifiers (EnvironmentClassifier, PriorityEngine,
// SeverityClassifier, BusinessClassifier, RegoEngine) with a single evaluator that
// holds 4 prepared OPA queries over the same policy module.
type Evaluator struct {
	logger     logr.Logger
	policyPath string

	mu            sync.RWMutex
	policyModule  string
	envQuery      *rego.PreparedEvalQuery
	severityQuery *rego.PreparedEvalQuery
	priorityQuery *rego.PreparedEvalQuery
	labelsQuery   *rego.PreparedEvalQuery
	clusterQuery  *rego.PreparedEvalQuery // BR-FLEET-003 (#1511)

	fileWatcher *hotreload.FileWatcher
}

// New creates a unified evaluator for a single policy.rego file.
func New(policyPath string, logger logr.Logger) *Evaluator {
	return &Evaluator{
		policyPath: policyPath,
		logger:     logger,
	}
}

// LoadPolicy loads and compiles a policy, preparing all 4 OPA queries.
// Returns error if the policy has syntax errors or any query fails to compile.
// On hot-reload, a failed load keeps the previous queries active.
func (e *Evaluator) LoadPolicy(policyContent string) error {
	envQ, err := rego.New(
		rego.Query(queryEnvironment),
		rego.Module("policy.rego", policyContent),
	).PrepareForEval(context.Background())
	if err != nil {
		return fmt.Errorf("environment query compilation failed: %w", err)
	}

	sevQ, err := rego.New(
		rego.Query(querySeverity),
		rego.Module("policy.rego", policyContent),
	).PrepareForEval(context.Background())
	if err != nil {
		return fmt.Errorf("severity query compilation failed: %w", err)
	}

	priQ, err := rego.New(
		rego.Query(queryPriority),
		rego.Module("policy.rego", policyContent),
	).PrepareForEval(context.Background())
	if err != nil {
		return fmt.Errorf("priority query compilation failed: %w", err)
	}

	lblQ, err := rego.New(
		rego.Query(queryCustomLabels),
		rego.Module("policy.rego", policyContent),
		rego.StrictBuiltinErrors(true),
		rego.EnablePrintStatements(false),
	).PrepareForEval(context.Background())
	if err != nil {
		return fmt.Errorf("labels query compilation failed: %w", err)
	}

	// BR-FLEET-003 (#1511): compiles successfully even when the policy
	// defines no `cluster` rule at all -- it is an external query path over
	// the module, not a reference within it, so an absent rule simply
	// evaluates to undefined (zero results) rather than failing to compile.
	clusterQ, err := rego.New(
		rego.Query(queryCluster),
		rego.Module("policy.rego", policyContent),
	).PrepareForEval(context.Background())
	if err != nil {
		return fmt.Errorf("cluster query compilation failed: %w", err)
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	e.policyModule = policyContent
	e.envQuery = &envQ
	e.severityQuery = &sevQ
	e.priorityQuery = &priQ
	e.labelsQuery = &lblQ
	e.clusterQuery = &clusterQ

	e.logger.WithName("evaluator").Info("Policy loaded", "policySize", len(policyContent))
	return nil
}

// StartHotReload starts watching the policy file for changes.
// Per DD-INFRA-001: fsnotify-based hot-reload via shared FileWatcher.
func (e *Evaluator) StartHotReload(ctx context.Context) error {
	var err error
	e.fileWatcher, err = hotreload.NewFileWatcher(
		e.policyPath,
		func(content string) error { //nolint:contextcheck // policy hot-reload callback fires asynchronously on file-change events, independent of any request
			if err := e.LoadPolicy(content); err != nil {
				return fmt.Errorf("policy validation failed: %w", err)
			}
			e.logger.WithName("evaluator").Info("Policy hot-reloaded", "hash", e.GetPolicyHash())
			return nil
		},
		e.logger.WithName("evaluator"),
	)
	if err != nil {
		return fmt.Errorf("failed to create file watcher: %w", err)
	}
	return e.fileWatcher.Start(ctx)
}

// Stop gracefully stops the hot-reload watcher.
func (e *Evaluator) Stop() {
	if e.fileWatcher != nil {
		e.fileWatcher.Stop()
	}
}

// GetPolicyHash returns the SHA256 hash of the currently loaded policy.
func (e *Evaluator) GetPolicyHash() string {
	if e.fileWatcher != nil {
		return e.fileWatcher.GetLastHash()
	}
	return ""
}

// BuildInput constructs a PolicyInput from Kubernetes context and signal data.
// Handles nil fields gracefully with zero-value defaults.
func BuildInput(k8sCtx *sharedtypes.KubernetesContext, signal *signalprocessingv1alpha1.SignalData) PolicyInput {
	input := PolicyInput{}

	if k8sCtx != nil && k8sCtx.Namespace != nil {
		input.Namespace = *k8sCtx.Namespace
	}
	if k8sCtx != nil && k8sCtx.Workload != nil {
		input.Workload = *k8sCtx.Workload
	}
	if k8sCtx != nil && k8sCtx.Cluster != nil {
		// BR-FLEET-003 (#1511): zero-value ClusterContext (empty Labels) when
		// unset, so Rego's input.cluster.labels is always a defined (if
		// empty) object rather than undefined.
		input.Cluster = *k8sCtx.Cluster
	}
	if signal != nil {
		input.Signal = SignalInput{
			Severity: signal.Severity,
			Type:     signal.Type,
			Source:   signal.Source,
			Labels:   signal.Labels,
		}
	}

	return input
}

// EvaluateEnvironment determines the environment classification.
// BR-SP-051: Primary detection from namespace labels via Rego.
// Returns error on evaluation failure (caller should treat as fatal).
func (e *Evaluator) EvaluateEnvironment(ctx context.Context, input PolicyInput) (*signalprocessingv1alpha1.EnvironmentClassification, error) {
	e.mu.RLock()
	query := e.envQuery
	e.mu.RUnlock()

	if query == nil {
		return nil, fmt.Errorf("environment query not loaded - policy not initialized")
	}

	// E7: Apply regoEvalTimeout for parity with EvaluatePriority
	timeoutCtx, cancel := context.WithTimeout(ctx, regoEvalTimeout)
	defer cancel()

	if err := timeoutCtx.Err(); err != nil {
		return nil, fmt.Errorf("context already done before environment evaluation: %w", err)
	}

	results, err := query.Eval(timeoutCtx, rego.EvalInput(input))
	if err != nil {
		return nil, fmt.Errorf("rego evaluation failed: %w", err)
	}

	if len(results) == 0 || len(results[0].Expressions) == 0 {
		return nil, fmt.Errorf("environment policy returned no results - add a `default` rule")
	}

	resultMap, ok := results[0].Expressions[0].Value.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("environment policy returned invalid output structure (expected map)")
	}

	environment, _ := resultMap["environment"].(string)
	source, _ := resultMap["source"].(string)
	if strings.TrimSpace(environment) == "" || strings.EqualFold(strings.TrimSpace(environment), string(signalprocessingv1alpha1.EnvironmentUnknown)) {
		return nil, fmt.Errorf("environment policy returned unusable classification %q", environment)
	}
	if source == "" {
		source = "default"
	}

	normalized, ok := normalizeEnv[strings.ToLower(strings.TrimSpace(environment))]
	if !ok {
		normalized = signalprocessingv1alpha1.Environment(environment)
	}

	return &signalprocessingv1alpha1.EnvironmentClassification{
		Environment:  normalized,
		Source:       source,
		ClassifiedAt: metav1.Now(),
	}, nil
}

// EvaluateSeverity determines the normalized severity.
// BR-SP-105: Severity determination via Rego policy.
// Returns error on evaluation failure (caller should treat as permanent failure).
func (e *Evaluator) EvaluateSeverity(ctx context.Context, input PolicyInput) (*SeverityResult, error) {
	e.mu.RLock()
	query := e.severityQuery
	e.mu.RUnlock()

	if query == nil {
		return nil, fmt.Errorf("severity query not loaded - policy not initialized")
	}

	// E7: Apply regoEvalTimeout for parity with EvaluatePriority
	timeoutCtx, cancel := context.WithTimeout(ctx, regoEvalTimeout)
	defer cancel()

	if err := timeoutCtx.Err(); err != nil {
		return nil, fmt.Errorf("context already done before severity evaluation: %w", err)
	}

	results, err := query.Eval(timeoutCtx, rego.EvalInput(input))
	if err != nil {
		return nil, fmt.Errorf("rego evaluation failed: %w", err)
	}

	if len(results) == 0 || len(results[0].Expressions) == 0 {
		return nil, fmt.Errorf("no severity determined by policy for input %q - add else clause for unmapped values", input.Signal.Severity)
	}

	severityValue, ok := results[0].Expressions[0].Value.(string)
	if !ok {
		return nil, fmt.Errorf("policy returned non-string severity: %T", results[0].Expressions[0].Value)
	}

	if !isValidSeverity(severityValue) {
		return nil, fmt.Errorf("policy returned invalid severity %q - must be critical/high/warning/info/unknown", severityValue)
	}
	if strings.TrimSpace(severityValue) == "" || strings.EqualFold(strings.TrimSpace(severityValue), signalprocessingv1alpha1.SeverityUnknown) {
		return nil, fmt.Errorf("severity policy returned unusable classification %q", severityValue)
	}

	return &SeverityResult{
		Severity:   severityValue,
		Source:     "rego-policy",
		PolicyHash: e.GetPolicyHash(),
	}, nil
}

// EvaluateCluster determines the optional cluster business classification.
// BR-FLEET-003, Issue #1511: unlike EvaluateSeverity, cluster classification
// is an optional targeting dimension, not a correctness gate. An undefined
// result -- no `cluster` rule defined in the policy at all, or a defined
// rule that simply does not match this input (e.g. empty/unregistered
// cluster labels) -- is a valid, expected "no classification" outcome and
// is NOT returned as an error. Errors are reserved for genuine evaluation
// failures (Rego runtime errors, malformed non-string rule output); callers
// (evaluateClusterOrSkip) MUST treat those as non-fatal too, per R2.
func (e *Evaluator) EvaluateCluster(ctx context.Context, input PolicyInput) (*ClusterResult, error) {
	e.mu.RLock()
	query := e.clusterQuery
	e.mu.RUnlock()

	if query == nil {
		return nil, fmt.Errorf("cluster query not loaded - policy not initialized")
	}

	timeoutCtx, cancel := context.WithTimeout(ctx, regoEvalTimeout)
	defer cancel()

	if err := timeoutCtx.Err(); err != nil {
		return nil, fmt.Errorf("context already done before cluster evaluation: %w", err)
	}

	results, err := query.Eval(timeoutCtx, rego.EvalInput(input))
	if err != nil {
		return nil, fmt.Errorf("rego evaluation failed: %w", err)
	}

	if len(results) == 0 || len(results[0].Expressions) == 0 {
		// No matching rule (or no `cluster` rule at all) -- valid "no
		// classification" outcome, not an error (BR-FLEET-003 R2).
		return &ClusterResult{}, nil
	}

	classification, ok := results[0].Expressions[0].Value.(string)
	if !ok {
		return nil, fmt.Errorf("cluster policy returned non-string classification: %T", results[0].Expressions[0].Value)
	}

	return &ClusterResult{
		Classification: classification,
		Source:         "rego-policy",
	}, nil
}

// EvaluatePriority determines the priority assignment.
// BR-SP-070: Rego-based priority assignment.
// Priority references the environment rule directly within Rego (no envClass parameter).
func (e *Evaluator) EvaluatePriority(ctx context.Context, input PolicyInput) (*signalprocessingv1alpha1.PriorityAssignment, error) {
	e.mu.RLock()
	query := e.priorityQuery
	e.mu.RUnlock()

	if query == nil {
		return nil, fmt.Errorf("priority query not loaded - policy not initialized")
	}

	timeoutCtx, cancel := context.WithTimeout(ctx, regoEvalTimeout)
	defer cancel()

	if err := timeoutCtx.Err(); err != nil {
		return nil, fmt.Errorf("context already done before priority evaluation: %w", err)
	}

	results, err := query.Eval(timeoutCtx, rego.EvalInput(input))
	if err != nil {
		return nil, fmt.Errorf("priority policy evaluation failed: %w", err)
	}

	if len(results) == 0 || len(results[0].Expressions) == 0 {
		return nil, fmt.Errorf("priority policy returned no results - add a `default` rule")
	}

	resultMap, ok := results[0].Expressions[0].Value.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("priority policy returned invalid output structure (expected map)")
	}

	priority, _ := resultMap["priority"].(string)
	policyName, _ := resultMap["policy_name"].(string)

	if !validPriorities[priority] {
		return nil, fmt.Errorf("invalid priority value: %s (must be P0, P1, P2, or P3)", priority)
	}

	return &signalprocessingv1alpha1.PriorityAssignment{
		Priority:   signalprocessingv1alpha1.Priority(priority),
		Source:     "rego-policy",
		PolicyName: policyName,
		AssignedAt: metav1.Now(),
	}, nil
}

// EvaluateCustomLabels extracts custom labels from namespace/signal data.
// BR-SP-102: CustomLabels extraction via sandboxed OPA.
// BR-SP-104: Reserved prefix stripping applied after evaluation.
// Returns empty map (not error) on evaluation failure (non-fatal, fallback to namespace labels).
func (e *Evaluator) EvaluateCustomLabels(ctx context.Context, input PolicyInput) (map[string][]string, error) {
	e.mu.RLock()
	query := e.labelsQuery
	e.mu.RUnlock()

	logger := kubelog.FromContextOr(ctx, e.logger).WithName("evaluator")
	if query == nil {
		logger.V(1).Info("Labels query not loaded, returning empty labels")
		return make(map[string][]string), nil
	}

	evalCtx, cancel := context.WithTimeout(ctx, evaluationTimeout)
	defer cancel()

	results, err := query.Eval(evalCtx, rego.EvalInput(input))
	if err != nil {
		return nil, fmt.Errorf("rego evaluation failed: %w", err)
	}

	if len(results) == 0 || len(results[0].Expressions) == 0 {
		return make(map[string][]string), nil
	}

	result, err := convertLabelResult(results[0].Expressions[0].Value)
	if err != nil {
		return nil, fmt.Errorf("invalid rego output type: %w", err)
	}

	result = validateAndSanitizeLabels(result, logger)

	logger.Info("CustomLabels evaluated", "labelCount", len(result))
	return result, nil
}

func isValidSeverity(severity string) bool {
	switch severity {
	case signalprocessingv1alpha1.SeverityCritical, signalprocessingv1alpha1.SeverityHigh,
		signalprocessingv1alpha1.SeverityWarning, signalprocessingv1alpha1.SeverityInfo,
		signalprocessingv1alpha1.SeverityUnknown:
		return true
	default:
		return false
	}
}

func convertLabelResult(value interface{}) (map[string][]string, error) {
	result := make(map[string][]string)

	valueMap, ok := value.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("expected map[string]interface{}, got %T", value)
	}

	for key, val := range valueMap {
		switch v := val.(type) {
		case []interface{}:
			var strValues []string
			for _, item := range v {
				if strVal, ok := item.(string); ok {
					strValues = append(strValues, strVal)
				}
			}
			if len(strValues) > 0 {
				result[key] = strValues
			}
		case string:
			result[key] = []string{v}
		}
	}

	return result, nil
}

func validateAndSanitizeLabels(labels map[string][]string, logger logr.Logger) map[string][]string {
	result := make(map[string][]string)

	keyCount := 0
	for key, values := range labels {
		if keyCount >= maxKeys {
			logger.Info("CustomLabels key limit reached, truncating",
				"maxKeys", maxKeys, "totalKeys", len(labels))
			break
		}

		if hasReservedPrefix(key, reservedPrefixes) {
			logger.Info("CustomLabels reserved prefix stripped", "key", key)
			continue
		}

		truncatedKey := key
		if len(key) > maxKeyLength {
			logger.Info("CustomLabels key truncated", "key", key, "maxLength", maxKeyLength)
			truncatedKey = key[:maxKeyLength]
		}

		var validValues []string
		for i, value := range values {
			if i >= maxValuesPerKey {
				logger.Info("CustomLabels values limit reached",
					"key", truncatedKey, "maxValues", maxValuesPerKey)
				break
			}
			truncatedValue := value
			if len(value) > maxValueLength {
				logger.Info("CustomLabels value truncated",
					"key", truncatedKey, "maxLength", maxValueLength)
				truncatedValue = value[:maxValueLength]
			}
			validValues = append(validValues, truncatedValue)
		}

		if len(validValues) > 0 {
			result[truncatedKey] = validValues
			keyCount++
		}
	}

	return result
}

func hasReservedPrefix(key string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if len(key) >= len(prefix) && key[:len(prefix)] == prefix {
			return true
		}
	}
	return false
}
