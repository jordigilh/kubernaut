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

// Package creator provides CRD creator components for the Remediation Orchestrator.
package creator

import (
	"context"
	"fmt"

	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	aianalysisv1 "github.com/jordigilh/kubernaut/api/aianalysis/v1alpha1"
	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	workflowexecutionv1 "github.com/jordigilh/kubernaut/api/workflowexecution/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/remediationorchestrator/metrics"
	rrconditions "github.com/jordigilh/kubernaut/pkg/remediationrequest"
	"github.com/jordigilh/kubernaut/pkg/shared/cancellation"
	"github.com/jordigilh/kubernaut/pkg/shared/scope"
)

// WorkflowExecutionCreator creates WorkflowExecution CRDs from RemediationRequests.
type WorkflowExecutionCreator struct {
	client  client.Client
	scheme  *runtime.Scheme
	metrics *metrics.Metrics // DD-METRICS-001: Dependency-injected metrics
}

// NewWorkflowExecutionCreator creates a new WorkflowExecutionCreator.
func NewWorkflowExecutionCreator(c client.Client, s *runtime.Scheme, m *metrics.Metrics) *WorkflowExecutionCreator {
	return &WorkflowExecutionCreator{
		client:  c,
		scheme:  s,
		metrics: m,
	}
}

// validateSelectedWorkflow enforces BR-ORCH-025's precondition: "Missing selectedWorkflow →
// RR marked as Failed". Returns an error describing the first missing required field.
//
// Issue #1711 cascade (DD-KA-001 v1.1): this is RO's Go-level fail-closed gate for the
// full set of Required (no-omitempty) fields on sharedtypes.WorkflowSnapshot --
// WorkflowID/WorkflowName/ActionType/Version/ExecutionBundle, plus ExecutionEngine (Required
// at this layer only, see its own +optional CRD-level rationale in workflow_snapshot.go). CRD
// admission's "Required" only guarantees the JSON key is present, not that a string value is
// non-empty, so an incompletely-enriched snapshot (e.g. a workflow_id that never resolved
// against the DS catalog) would otherwise pass admission and silently create a
// WorkflowExecution with missing identifying/audit fields. Whenever a workflowId is present,
// every other Required field it implies must be present too -- WorkflowExecution.Spec.WorkflowRef
// is the immutable execution snapshot every downstream consumer (Job/Tekton/Ansible executor,
// audit trail, SOC2 CC8.1 reconstruction) trusts without re-validation.
func validateSelectedWorkflow(ai *aianalysisv1.AIAnalysis) error {
	sw := ai.Status.GetRCAResult().SelectedWorkflow
	if sw == nil {
		return fmt.Errorf("AIAnalysis has no selectedWorkflow")
	}
	if sw.WorkflowID == "" {
		return fmt.Errorf("selectedWorkflow.workflowId is required")
	}
	if sw.WorkflowName == "" {
		return fmt.Errorf("selectedWorkflow.workflowName is required")
	}
	if sw.ActionType == "" {
		return fmt.Errorf("selectedWorkflow.actionType is required")
	}
	if sw.Version == "" {
		return fmt.Errorf("selectedWorkflow.version is required")
	}
	if sw.ExecutionBundle == "" {
		return fmt.Errorf("selectedWorkflow.executionBundle is required")
	}
	// Issue #1661 Change 11d (DD-WORKFLOW-018): once WorkflowExecution stops
	// resolving ExecutionEngine from DataStorage at runtime (Change 11e), an
	// empty value here would silently fall back to the wrong engine instead of
	// failing closed. Fail here, at CRD-creation time, while the cause is still
	// attributable to a specific AIAnalysis/KA selection.
	if sw.ExecutionEngine == "" {
		return fmt.Errorf("selectedWorkflow.executionEngine is required")
	}
	return nil
}

// buildWorkflowExecution constructs the WorkflowExecution CRD object (unpersisted) with
// pass-through from ai.Status.SelectedWorkflow (BR-ORCH-025, BR-KA-212).
func (c *WorkflowExecutionCreator) buildWorkflowExecution(rr *remediationv1.RemediationRequest, ai *aianalysisv1.AIAnalysis, name string) *workflowexecutionv1.WorkflowExecution {
	return &workflowexecutionv1.WorkflowExecution{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: rr.Namespace,
			// Issue #91: labels removed; parent tracked via spec.remediationRequestRef + ownerRef
		},
		Spec: workflowexecutionv1.WorkflowExecutionSpec{
			// Parent reference for audit trail (REQUIRED)
			RemediationRequestRef: corev1.ObjectReference{
				APIVersion: remediationv1.GroupVersion.String(),
				Kind:       "RemediationRequest",
				Name:       rr.Name,
				Namespace:  rr.Namespace,
				UID:        rr.UID,
			},
			// WorkflowRef: Direct pass-through from AIAnalysis (BR-ORCH-025)
			WorkflowRef: buildWorkflowRef(ai.Status.RCAResult.SelectedWorkflow),
			// TargetResource: String format "namespace/kind/name" (per API contract)
			// BR-KA-212: Prefer LLM-identified RemediationTarget (e.g., Deployment)
			// over the RR's TargetResource (e.g., Pod) when available.
			// The LLM often identifies the correct higher-level resource to patch.
			TargetResource:    resolveTargetResource(rr, ai),
			ClusterID:         ResolveExecutionClusterID(rr, ai),
			Parameters:        ai.Status.RCAResult.SelectedWorkflow.Parameters,
			ParameterEvidence: ai.Status.RCAResult.SelectedWorkflow.ParameterEvidence,
			// Audit fields from AIAnalysis
			Confidence: ai.Status.RCAResult.SelectedWorkflow.Confidence,
			Rationale:  ai.Status.RCAResult.SelectedWorkflow.Rationale,
			// DD-TIMEOUT-002 / Issue #2176: propagate RO's authoritative Executing
			// timeout as a self-enforceable absolute deadline. Nil-safe: leaves
			// TimesOutAt nil when RO has no authoritative Executing timeout, so
			// the executor falls back to its own configured default.
			TimesOutAt: workflowExecutionTimesOutAt(rr),
		},
	}
}

// buildWorkflowRef maps the AIAnalysis-selected workflow snapshot onto WorkflowRef.
// Issue #1661 Change 11d (DD-WORKFLOW-018): the CRD-embedded execution-snapshot
// fields are a pass-through from the AIAnalysis snapshot that KA/AA already
// validated (Change 11a/11b), so WorkflowExecution stops re-fetching this data
// from DataStorage (Change 11e). Supersedes Issue #518 (ExecutionEngine) and Issue #650
// (ServiceAccountName), which previously kept these off the WFE spec and resolved them
// at runtime from the DS catalog. ActionType was originally left off this list (Change
// 3 instead resolved it into a now-defunct Status mirror -- see
// internal/controller/workflowexecution/workflowexecution_catalog.go git history);
// folding it in closed that gap for good.
//
// Since Change 12 (DD-WORKFLOW-018), both SelectedWorkflow and WorkflowRef
// inline-embed the same sharedtypes.WorkflowSnapshot type, so this is a
// straight field-for-field copy of that whole embedded struct -- a future
// field added to WorkflowSnapshot only needs to be added here once, not
// independently re-derived on both CRDs. WorkflowName is the newest example:
// it was never wired at all until Change 12 (KA never emitted it), closing
// the same class of "field left off one side" bug ActionType hit here once
// already.
func buildWorkflowRef(sw *aianalysisv1.SelectedWorkflow) workflowexecutionv1.WorkflowRef {
	return workflowexecutionv1.WorkflowRef{
		WorkflowSnapshot: sharedtypes.WorkflowSnapshot{
			WorkflowID:            sw.WorkflowID,
			WorkflowName:          sw.WorkflowName,
			Version:               sw.Version,
			ExecutionBundle:       sw.ExecutionBundle,
			ExecutionBundleDigest: sw.ExecutionBundleDigest,
			EngineConfig:          sw.EngineConfig,
			ExecutionEngine:       sw.ExecutionEngine,
			ServiceAccountName:    sw.ServiceAccountName,
			ActionType:            sw.ActionType,
			Dependencies:          sw.Dependencies,
			Resources:             sw.Resources,
		},
	}
}

// Create creates a WorkflowExecution CRD for the given RemediationRequest.
// It uses the selected workflow from the completed AIAnalysis CRD.
// It is idempotent - if the CRD already exists, it returns the existing name.
// Reference: BR-ORCH-025 (workflow data pass-through), BR-ORCH-031 (cascade deletion)
func (c *WorkflowExecutionCreator) Create(
	ctx context.Context,
	rr *remediationv1.RemediationRequest,
	ai *aianalysisv1.AIAnalysis,
) (string, error) {
	name, _, err := c.CreateWithResult(ctx, rr, ai)
	return name, err
}

// CreateWithResult creates a WorkflowExecution CRD and reports whether a new
// object was persisted. Existing objects are reused without re-emitting
// creation-side effects such as workflow_created audit events.
func (c *WorkflowExecutionCreator) CreateWithResult(
	ctx context.Context,
	rr *remediationv1.RemediationRequest,
	ai *aianalysisv1.AIAnalysis,
) (string, bool, error) {
	logger := log.FromContext(ctx).WithValues(
		"remediationRequest", rr.Name,
		"rrNamespace", rr.Namespace,
		"aiAnalysis", ai.Name,
	)

	if err := validateSelectedWorkflow(ai); err != nil {
		return "", false, err
	}

	// Generate deterministic name
	name := fmt.Sprintf("we-%s", rr.Name)

	// Check if already exists (idempotency)
	existing := &workflowexecutionv1.WorkflowExecution{}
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
			"WorkflowExecution",
		); err != nil {
			logger.Error(err, "Refusing to reuse WorkflowExecution from another RemediationRequest incarnation")
			return "", false, err
		}
		logger.Info("WorkflowExecution already exists, reusing", "childName", name)
		return name, false, nil
	}
	if !apierrors.IsNotFound(err) {
		logger.Error(err, "Failed to check existing WorkflowExecution")
		return "", false, fmt.Errorf("failed to check existing WorkflowExecution: %w", err)
	}

	// Validate RemediationRequest has required metadata for owner reference (defensive programming)
	// Gap 2.1: Prevents orphaned child CRDs if RR not properly persisted
	if rr.UID == "" {
		logger.Error(nil, "RemediationRequest has empty UID, cannot set owner reference")
		return "", false, fmt.Errorf("failed to set owner reference: RemediationRequest UID is required but empty")
	}

	we := c.buildWorkflowExecution(rr, ai, name)

	// Set owner reference for cascade deletion (BR-ORCH-031)
	if err := controllerutil.SetControllerReference(rr, we, c.scheme); err != nil {
		logger.Error(err, "Failed to set owner reference")
		return "", false, fmt.Errorf("failed to set owner reference: %w", err)
	}

	// Create the CRD
	if err := c.client.Create(ctx, we); err != nil {
		logger.Error(err, "Failed to create WorkflowExecution CRD")
		// DD-CRD-002-RR: Set WorkflowExecutionReady=False on creation failure
		rrconditions.SetWorkflowExecutionReady(rr, false, fmt.Sprintf("Failed to create WorkflowExecution: %v", err), c.metrics)
		return "", false, fmt.Errorf("failed to create WorkflowExecution: %w", err)
	}

	// DD-CRD-002-RR: Set WorkflowExecutionReady=True on successful creation
	// Note: Reconciler will handle Status().Update() after this call
	rrconditions.SetWorkflowExecutionReady(rr, true, fmt.Sprintf("WorkflowExecution CRD %s created successfully", name), c.metrics)

	logger.Info("Created WorkflowExecution CRD",
		"childName", name,
		"workflowId", ai.Status.RCAResult.SelectedWorkflow.WorkflowID,
		"executionBundle", ai.Status.RCAResult.SelectedWorkflow.ExecutionBundle,
		"targetResource", we.Spec.TargetResource,
	)
	return name, true, nil
}

// TargetIdentity is the resolved remediation target identity (#2658).
//
// APIVersion is the target's own apiVersion (e.g. "apps/v1", "v1"); an empty
// value means the group/version could not be established and the identity
// renders the reserved "unresolved" form rather than pretending to be core.
type TargetIdentity struct {
	Namespace  string
	Kind       string
	Name       string
	APIVersion string
}

// String renders the canonical identity used by
// WorkflowExecution.spec.targetResource and every derived key:
// "namespace/group/version/Kind/name" (cluster-scoped omits the namespace
// part). See scope.BuildTargetIdentity.
func (t TargetIdentity) String() string {
	return scope.BuildTargetIdentity(t.APIVersion, t.Namespace, t.Kind, t.Name)
}

// AuditKey renders the identity written to the RO audit payload
// (`target_resource`) and queried by DataStorage. It is the same canonical
// identity as String(): the API group and version are ordinary path parts, so
// the audit join key needs no separate column.
func (t TargetIdentity) AuditKey() string {
	return t.String()
}

// ResolveTargetIdentity resolves the effective remediation target with the
// documented precedence (BR-KA-212, #2658 D-B): the LLM-identified RCA
// RemediationTarget when it names a kind and name, else the RR's
// TargetResource. The apiVersion follows the same order: the RCA target's own
// APIVersion, else the RR's -- so the RO audit emission, the routing gates and
// the WFE spec string can never diverge on group or version.
func ResolveTargetIdentity(rr *remediationv1.RemediationRequest, ai *aianalysisv1.AIAnalysis) TargetIdentity {
	identity := TargetIdentity{}
	var apiVersions []string
	if ai != nil {
		if rca := ai.Status.GetRCAResult().RootCauseAnalysis; rca != nil && rca.RemediationTarget != nil {
			ar := rca.RemediationTarget
			if ar.Kind != "" && ar.Name != "" {
				identity = TargetIdentity{Namespace: ar.Namespace, Kind: ar.Kind, Name: ar.Name}
				apiVersions = append(apiVersions, ar.APIVersion)
			}
		}
	}
	if identity.Kind == "" && rr != nil {
		tr := rr.Spec.TargetResource
		identity = TargetIdentity{Namespace: tr.Namespace, Kind: tr.Kind, Name: tr.Name}
	}
	if rr != nil {
		apiVersions = append(apiVersions, rr.Spec.TargetResource.APIVersion)
	}
	identity.APIVersion = resolveAPIVersion(apiVersions...)
	return identity
}

// resolveAPIVersion returns the first usable apiVersion from the candidates
// (#2658 D-B producer precedence). An unparseable candidate is skipped so a
// malformed RCA value cannot mask a valid RR apiVersion.
func resolveAPIVersion(apiVersions ...string) string {
	for _, apiVersion := range apiVersions {
		if apiVersion == "" {
			continue
		}
		if _, _, err := scope.ParseAPIVersion(apiVersion); err != nil {
			continue
		}
		return apiVersion
	}
	return ""
}

// BuildTargetResourceString builds the target resource identity for
// WorkflowExecution from the RR's own target resource (see
// ResolveTargetIdentity.String for the exact format). It is used for resource
// locking (DD-WE-001) and by every busy/cooldown/approval gate.
func BuildTargetResourceString(rr *remediationv1.RemediationRequest) string {
	return ResolveTargetIdentity(rr, nil).String()
}

// ResolveExecutionClusterID determines the fleet cluster WorkflowExecution's
// Job/PipelineRun/Ansible run actually executes on (DD-FLEET-008,
// BR-FLEET-004, Issue #2326). The selected workflow may declare its own
// execution cluster (catalog-authoritative, sourced from
// RemediationWorkflow.Spec.Execution.ClusterID via
// sharedtypes.WorkflowSnapshot.ExecutionClusterID) for cases where the
// remediation host differs from the signal's origin cluster -- e.g. a
// GitOps-hub cluster that holds repo push credentials, or an aggregator
// cluster capable of reaching a resource-constrained edge device that
// cannot run workflows itself. Empty (the common case): falls back to
// rr.Spec.ClusterID, the pre-existing default behavior. No new enforcement
// code path either way: both values land in the same
// WorkflowExecution.Spec.ClusterID field that ClientFactory.ClientFor
// already resolves via the fleet MCP Gateway (ASVS V4.1 / FedRAMP AC-4).
func ResolveExecutionClusterID(rr *remediationv1.RemediationRequest, ai *aianalysisv1.AIAnalysis) string {
	if sw := ai.Status.GetRCAResult().SelectedWorkflow; sw != nil && sw.ExecutionClusterID != "" {
		return sw.ExecutionClusterID
	}
	return rr.Spec.ClusterID
}

// resolveTargetResource determines the target resource string for the WorkflowExecution.
// BR-KA-212: Prefers the LLM-identified RemediationTarget from RootCauseAnalysis when
// available, falling back to the RemediationRequest's TargetResource.
// The LLM may identify a higher-level owner resource (e.g., Deployment) rather than the
// Pod that generated the signal, which is the correct target for patching operations.
func resolveTargetResource(rr *remediationv1.RemediationRequest, ai *aianalysisv1.AIAnalysis) string {
	// Prefer RemediationTarget from RCA if available, falling back to the RR's
	// own target resource; the group follows the same precedence (#2658).
	return ResolveTargetIdentity(rr, ai).String()
}

// workflowExecutionTimesOutAt computes the absolute deadline for workflow
// execution from RO's authoritative Status.TimeoutConfig.Executing
// (DD-TIMEOUT-002). Issue #650 / #1661 Change 11d: ServiceAccountName is
// carried on WorkflowRef (see buildWorkflowRef), not here -- this only
// carries the timeout deadline.
func workflowExecutionTimesOutAt(rr *remediationv1.RemediationRequest) *metav1.Time {
	if rr.Status.TimeoutConfig == nil {
		return nil
	}
	return computeTimesOutAt(rr.Status.TimeoutConfig.Executing)
}
