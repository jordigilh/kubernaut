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

// Package creator provides child CRD creation logic for the Remediation Orchestrator.
package creator

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	aianalysisv1 "github.com/jordigilh/kubernaut/api/aianalysis/v1alpha1"
	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	signalprocessingv1 "github.com/jordigilh/kubernaut/api/signalprocessing/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/remediationorchestrator/metrics"
	rrconditions "github.com/jordigilh/kubernaut/pkg/remediationrequest"
	"github.com/jordigilh/kubernaut/pkg/shared/cancellation"
	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"
)

// AIAnalysisCreator creates AIAnalysis CRDs from RemediationRequests.
type AIAnalysisCreator struct {
	client  client.Client
	scheme  *runtime.Scheme
	metrics *metrics.Metrics // DD-METRICS-001: Dependency-injected metrics
}

// NewAIAnalysisCreator creates a new AIAnalysisCreator.
func NewAIAnalysisCreator(c client.Client, s *runtime.Scheme, m *metrics.Metrics) *AIAnalysisCreator {
	return &AIAnalysisCreator{
		client:  c,
		scheme:  s,
		metrics: m,
	}
}

// buildAIAnalysis constructs the AIAnalysis CRD object (unpersisted) with data pass-through
// from rr and sp (BR-ORCH-025).
func (c *AIAnalysisCreator) buildAIAnalysis(rr *remediationv1.RemediationRequest, sp *signalprocessingv1.SignalProcessing, name string) *aianalysisv1.AIAnalysis {
	return &aianalysisv1.AIAnalysis{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: rr.Namespace,
			// Issue #91: labels removed; parent tracked via spec.remediationRequestRef + ownerRef
		},
		Spec: aianalysisv1.AIAnalysisSpec{
			// Parent reference for audit trail
			RemediationRequestRef: corev1.ObjectReference{
				APIVersion: remediationv1.GroupVersion.String(),
				Kind:       "RemediationRequest",
				Name:       rr.Name,
				Namespace:  rr.Namespace,
				UID:        rr.UID,
			},
			// DD-AUDIT-CORRELATION-001: Use RR name for consistency
			// TODO(v2): Deprecate RemediationID field (use RemediationRequestRef.Name instead)
			RemediationID: rr.Name,
			// Analysis request with signal context
			AnalysisRequest: aianalysisv1.AnalysisRequest{
				SignalContext: c.buildSignalContext(rr, sp),
				AnalysisTypes: []aianalysisv1.AnalysisType{
					aianalysisv1.AnalysisTypeInvestigation,
					aianalysisv1.AnalysisTypeRootCause,
					aianalysisv1.AnalysisTypeWorkflowSelection,
				},
			},
			ClusterID: rr.Spec.ClusterID,
			// DD-TIMEOUT-002 / Issue #2176: propagate RO's authoritative Analyzing
			// timeout as a self-enforceable absolute deadline. Nil-safe: leaves
			// TimesOutAt nil when RO has no authoritative Analyzing timeout, so
			// AIAnalysis falls back to its own configured default.
			TimesOutAt: aiAnalysisTimesOutAt(rr),
		},
	}
}

func aiAnalysisTimesOutAt(rr *remediationv1.RemediationRequest) *metav1.Time {
	if rr.Status.TimeoutConfig == nil {
		return nil
	}
	return computeTimesOutAt(rr.Status.TimeoutConfig.Analyzing)
}

// Create creates an AIAnalysis CRD for the given RemediationRequest.
// It uses enrichment data from the completed SignalProcessing CRD.
// It is idempotent - if the CRD already exists, it returns the existing name.
// Reference: BR-ORCH-025 (data pass-through), BR-ORCH-031 (cascade deletion)
func (c *AIAnalysisCreator) Create(
	ctx context.Context,
	rr *remediationv1.RemediationRequest,
	sp *signalprocessingv1.SignalProcessing,
) (string, error) {
	logger := log.FromContext(ctx).WithValues(
		"remediationRequest", rr.Name,
		"rrNamespace", rr.Namespace,
		"signalProcessing", sp.Name,
	)

	// Generate deterministic name
	name := fmt.Sprintf("ai-%s", rr.Name)

	// Check if already exists (idempotency)
	existing := &aianalysisv1.AIAnalysis{}
	err := c.client.Get(ctx, client.ObjectKey{Name: name, Namespace: rr.Namespace}, existing)
	if err == nil {
		if err := validateExistingChildIdentity(
			rr,
			cancellation.ReferenceIdentity{
				Name:      existing.Spec.RemediationRequestRef.Name,
				Namespace: existing.Spec.RemediationRequestRef.Namespace,
				UID:       existing.Spec.RemediationRequestRef.UID,
			},
			existing.OwnerReferences,
			"AIAnalysis",
		); err != nil {
			logger.Error(err, "Refusing to reuse AIAnalysis from another RemediationRequest incarnation")
			return "", err
		}
		// Already exists, return existing name
		logger.Info("AIAnalysis already exists, reusing", "childName", name)
		return name, nil
	}
	if !apierrors.IsNotFound(err) {
		// Real error (not "not found"), return it
		logger.Error(err, "Failed to check existing AIAnalysis")
		return "", fmt.Errorf("failed to check existing AIAnalysis: %w", err)
	}
	if err := validateSignalProcessingClassifications(sp); err != nil {
		logger.Error(err, "SignalProcessing completed without usable required classifications")
		return "", err
	}

	// Validate RemediationRequest has required metadata for owner reference (defensive programming)
	// Gap 2.1: Prevents orphaned child CRDs if RR not properly persisted
	if rr.UID == "" {
		logger.Error(nil, "RemediationRequest has empty UID, cannot set owner reference")
		return "", fmt.Errorf("failed to set owner reference: RemediationRequest UID is required but empty")
	}

	ai := c.buildAIAnalysis(rr, sp, name)

	// Set owner reference for cascade deletion (BR-ORCH-031)
	if err := controllerutil.SetControllerReference(rr, ai, c.scheme); err != nil {
		logger.Error(err, "Failed to set owner reference")
		return "", fmt.Errorf("failed to set owner reference: %w", err)
	}

	// Create the CRD
	if err := c.client.Create(ctx, ai); err != nil {
		logger.Error(err, "Failed to create AIAnalysis CRD")
		// DD-CRD-002-RR: Set AIAnalysisReady=False on creation failure
		rrconditions.SetAIAnalysisReady(rr, false, fmt.Sprintf("Failed to create AIAnalysis: %v", err), c.metrics)
		return "", fmt.Errorf("failed to create AIAnalysis: %w", err)
	}

	// DD-CRD-002-RR: Set AIAnalysisReady=True on successful creation
	// Note: Reconciler will handle Status().Update() after this call
	rrconditions.SetAIAnalysisReady(rr, true, fmt.Sprintf("AIAnalysis CRD %s created successfully", name), c.metrics)

	logger.Info("Created AIAnalysis CRD", "childName", name)
	return name, nil
}

// buildSignalContext constructs the SignalContextInput from RemediationRequest and SignalProcessing.
// NOTE: Environment, Priority, and SignalType are now owned by SignalProcessing (per NOTICE_RO_REMEDIATIONREQUEST_SCHEMA_UPDATE.md)
// BR-SP-106: SignalType is read from sp.Status.SignalType (normalized) instead of rr.Spec.SignalType
// BR-AI-084: SignalMode is copied from sp.Status.SignalMode to allow KA prompt switching
func (c *AIAnalysisCreator) buildSignalContext(
	rr *remediationv1.RemediationRequest,
	sp *signalprocessingv1.SignalProcessing,
) aianalysisv1.SignalContextInput {
	classification := sp.Status.GetSignalClassification()

	return aianalysisv1.SignalContextInput{
		Fingerprint:      rr.Spec.SignalFingerprint,
		Severity:         classification.Severity,   // BR-SP-105: exact SP/Rego output; RR severity remains distinct external context
		SignalName:       classification.SignalName, // BR-SP-106: normalized by SP; never replaced with RR signal type
		SignalMode:       classification.SignalMode, // BR-AI-084: SP-owned prompt strategy
		Environment:      string(sp.Status.EnvironmentClassification.Environment),
		BusinessPriority: string(sp.Status.PriorityAssignment.Priority),
		TargetResource: aianalysisv1.TargetResource{
			Kind:       rr.Spec.TargetResource.Kind,
			Name:       rr.Spec.TargetResource.Name,
			Namespace:  rr.Spec.TargetResource.Namespace,
			APIVersion: rr.Spec.TargetResource.APIVersion, // #1040
		},
		// EnrichmentResults from SignalProcessing status (BR-ORCH-025)
		EnrichmentResults: c.buildEnrichmentResults(sp),
		// #462: Forward alert-author annotations for LLM investigation context
		SignalAnnotations: rr.Spec.SignalAnnotations,
		// BR-FLEET-003 (#1511): optional cluster business classification from
		// SP's Rego policy. Empty for non-fleet deployments/unregistered
		// clusters -- a normal outcome, not an error.
		Cluster: sp.Status.GetSignalClassification().ClusterClassification,
	}
}

func validateSignalProcessingClassifications(sp *signalprocessingv1.SignalProcessing) error {
	if sp == nil {
		return fmt.Errorf("signalprocessing classification source is required")
	}
	classification := sp.Status.GetSignalClassification()
	required := []struct {
		name  string
		value string
	}{
		{name: "severity", value: classification.Severity},
		{name: "normalized signal name", value: classification.SignalName},
		{name: "signal mode", value: classification.SignalMode},
		{name: "environment", value: string(valueOrEmptyEnvironment(sp.Status.EnvironmentClassification))},
		{name: "priority", value: string(valueOrEmptyPriority(sp.Status.PriorityAssignment))},
	}
	for _, item := range required {
		if strings.TrimSpace(item.value) == "" || strings.EqualFold(strings.TrimSpace(item.value), "unknown") {
			return fmt.Errorf("signalprocessing %s/%s has unusable %s classification %q", sp.Namespace, sp.Name, item.name, item.value)
		}
	}
	if classification.SignalMode != signalprocessingv1.SignalModeReactive && classification.SignalMode != signalprocessingv1.SignalModeProactive {
		return fmt.Errorf("signalprocessing %s/%s has invalid signal mode classification %q", sp.Namespace, sp.Name, classification.SignalMode)
	}
	return nil
}

func valueOrEmptyEnvironment(classification *signalprocessingv1.EnvironmentClassification) signalprocessingv1.Environment {
	if classification == nil {
		return ""
	}
	return classification.Environment
}

func valueOrEmptyPriority(assignment *signalprocessingv1.PriorityAssignment) signalprocessingv1.Priority {
	if assignment == nil {
		return ""
	}
	return assignment.Priority
}

// buildEnrichmentResults converts SignalProcessing status to shared EnrichmentResults.
// Reference: BR-ORCH-025 (data pass-through from SP enrichment)
//
// Issue #113: SP's KubernetesContext and BusinessClassification are now the shared types.
// Direct assignment - no conversion needed.
func (c *AIAnalysisCreator) buildEnrichmentResults(sp *signalprocessingv1.SignalProcessing) sharedtypes.EnrichmentResults {
	results := sharedtypes.EnrichmentResults{}

	// Pass through KubernetesContext from SP status (includes CustomLabels via KubernetesContext.CustomLabels)
	results.KubernetesContext = sp.Status.KubernetesContext

	// Pass through BusinessClassification from SP categorization (BR-SP-002, BR-SP-080, BR-SP-081)
	if sp.Status.BusinessClassification != nil {
		results.BusinessClassification = sp.Status.BusinessClassification
	}

	return results
}
