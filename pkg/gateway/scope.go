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

package gateway

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/jordigilh/kubernaut/pkg/shared/scope"
)

// StatusRejected indicates the signal was rejected because the resource is not managed.
// BR-SCOPE-002: Gateway rejects signals from unmanaged resources.
const StatusRejected = "rejected"

// RejectionReason constants for structured rejection responses.
const (
	RejectionReasonUnmanagedResource          = "unmanaged_resource"
	RejectionReasonScopeCheckerNotInitialized = "scope_checker_not_initialized"
	// RejectionReasonScopePrecheckDisagreement marks a signal whose owner
	// resolution was skipped by the adapter's scope prefilter (unmanaged) but
	// whose authoritative scope check then authorized it (#2863). The signal
	// fails closed — no RR — and AlertManager retries; the counter makes this
	// ultra-rare race observable (GA dimension 12, fail-open safety).
	// NOTE (#2863 review pass 2): counted here as rejected-for-RR-creation,
	// but surfaced to callers as a retryable failure (per-alert "failed" in
	// the 207 batch body, 500 on the single-signal path) — do not reconcile
	// this reason against the API's rejected counts.
	RejectionReasonScopePrecheckDisagreement = "scope_precheck_disagreement"
	// RejectionReasonInvalidTargetIdentity marks a signal whose target resource
	// identity is missing or malformed (e.g. no apiVersion, #1040/#2066). This
	// is a permanent signal-quality defect, not a scope-infrastructure failure:
	// it must be rejected and counted, not retried as a 5xx.
	RejectionReasonInvalidTargetIdentity = "invalid_target_identity"
)

// RejectionResponse contains the details of a scope rejection.
// BR-SCOPE-002: Actionable rejection response with label instructions.
type RejectionResponse struct {
	Status   string `json:"status"`   // "rejected"
	Reason   string `json:"reason"`   // "unmanaged_resource"
	Message  string `json:"message"`  // Human-readable description
	Resource string `json:"resource"` // "namespace:Kind:name"
	Action   string `json:"action"`   // Instructions to add label
}

// NewRejectedResponse creates a ProcessingResponse for rejected (unmanaged) signals.
//
// BR-SCOPE-002: Rejection response contains actionable instructions for operators.
// The response includes the label key and command needed to opt-in the resource.
// When clusterID is non-empty (federated fleet signal, BR-INTEGRATION-065), the
// instructions name the cluster explicitly via --context (#2863, CodeRabbit A3):
// a mixed-cluster batch can carry identically named resources, and running the
// suggested kubectl command from the wrong context would label the wrong
// resource.
// When apiVersion carries an API group, the corrective command uses the
// fully-qualified resource name (e.g. deployment.apps): an unqualified kind can
// resolve to a different API group with an identically named object, and the
// operator could label the wrong resource (CodeRabbit round-3). Core-group
// kinds stay unqualified (kubectl's fully-qualified form has no group suffix
// for core).
func NewRejectedResponse(clusterID, namespace, kind, name, apiVersion string) *ProcessingResponse {
	resourceRef := fmt.Sprintf("%s:%s:%s", namespace, kind, name)
	if namespace == "" {
		resourceRef = fmt.Sprintf("%s:%s", kind, name)
	}
	if clusterID != "" {
		resourceRef = fmt.Sprintf("%s:%s", clusterID, resourceRef)
	}

	// kubectlResource is the corrective command's resource name: lowercased
	// kind, qualified with the verified API group when one exists.
	kubectlResource := kindToKubectlResource(kind)
	if gv, err := schema.ParseGroupVersion(apiVersion); err == nil && gv.Group != "" {
		kubectlResource = fmt.Sprintf("%s.%s", kubectlResource, gv.Group)
	}

	// kubectlContext prefixes the corrective command with the verified source
	// cluster so the operator cannot apply the label from the wrong context.
	kubectlContext := ""
	if clusterID != "" {
		kubectlContext = fmt.Sprintf("--context %s ", clusterID)
	}

	action := fmt.Sprintf(
		"To manage this resource, add the label: kubectl %slabel %s %s %s=%s",
		kubectlContext, kubectlResource, name, scope.ManagedLabelKey, scope.ManagedLabelValueTrue,
	)
	if namespace != "" {
		action = fmt.Sprintf(
			"To manage this resource, add the label: kubectl %slabel -n %s %s %s %s=%s",
			kubectlContext, namespace, kubectlResource, name, scope.ManagedLabelKey, scope.ManagedLabelValueTrue,
		)
	}
	if clusterID != "" {
		// CodeRabbit round-4 architecture triage: Gateway validates the
		// service route to the verified cluster, not the operator's local
		// kubeconfig. A same-named context pointing elsewhere would label an
		// identical object there; make verifying the mapping a prerequisite
		// of the suggested write.
		action += fmt.Sprintf(". Verify that a kubeconfig context named %q exists and maps to cluster %q before applying", clusterID, clusterID)
	}

	return &ProcessingResponse{
		Status:  StatusRejected,
		Message: fmt.Sprintf("Signal rejected: resource %s is not managed by Kubernaut", resourceRef),
		Rejection: &RejectionResponse{
			Status:   StatusRejected,
			Reason:   RejectionReasonUnmanagedResource,
			Message:  fmt.Sprintf("Resource %s is not in Kubernaut's management scope", resourceRef),
			Resource: resourceRef,
			Action:   action,
		},
	}
}

// NewInvalidTargetIdentityResponse creates a ProcessingResponse for signals
// whose target resource identity cannot be established (missing or malformed
// apiVersion). Unlike an unmanaged rejection, the corrective action targets the
// signal source, not the resource labels.
//
// BR-SCOPE-002/AC-4: the signal is rejected before any scope backend is called.
func NewInvalidTargetIdentityResponse(namespace, kind, name string) *ProcessingResponse {
	resourceRef := fmt.Sprintf("%s:%s:%s", namespace, kind, name)
	if namespace == "" {
		resourceRef = fmt.Sprintf("%s:%s", kind, name)
	}

	return &ProcessingResponse{
		Status:  StatusRejected,
		Message: fmt.Sprintf("Signal rejected: target resource %s has no valid apiVersion", resourceRef),
		Rejection: &RejectionResponse{
			Status:   StatusRejected,
			Reason:   RejectionReasonInvalidTargetIdentity,
			Message:  fmt.Sprintf("Target resource %s cannot be uniquely identified: apiVersion is missing or malformed", resourceRef),
			Resource: resourceRef,
			Action:   "Fix the signal source so the target apiVersion is resolved (issues #1040, #2066); Kubernaut does not infer resource identity from Kind",
		},
	}
}

// kindToKubectlResource converts a Kubernetes Kind to the kubectl resource name.
// e.g., "Pod" → "pod", "Deployment" → "deployment", "Node" → "node"
func kindToKubectlResource(kind string) string {
	if kind == "" {
		return "resource"
	}
	return strings.ToLower(kind)
}
