package workflowread

import (
	"context"
	"fmt"

	atv1alpha1 "github.com/jordigilh/kubernaut/api/actiontype/v1alpha1"
	rwv1alpha1 "github.com/jordigilh/kubernaut/api/remediationworkflow/v1alpha1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// backendListPageLimit bounds one Kubernetes API-server response for a
// catalog read. The bounded policy-read client caps each decrypted response
// at 16 MiB (policyread.DefaultInventoryBackendResponseBytes); paging the
// list with an item-count hint keeps every single response well below that
// budget no matter how large the catalog grows, so a catalog read can never
// fail merely because the full collection exceeds the response limit
// (CodeRabbit #2752). It is an internal traversal chunk, not a Console page
// limit or a catalog total cap.
const backendListPageLimit int64 = 500

// KubernetesSource reads the workflow catalog from the etcd
// RemediationWorkflow/ActionType CRDs (DD-WORKFLOW-018) through AF's bounded
// typed Kubernetes client. It lists across all namespaces because the
// catalog's identity (status.workflowId + spec.version) is cluster-global.
type KubernetesSource struct {
	reader client.Reader
}

// NewKubernetesSource constructs the CRD catalog source.
func NewKubernetesSource(reader client.Reader) (*KubernetesSource, error) {
	if reader == nil {
		return nil, fmt.Errorf("workflow catalog kubernetes reader is nil")
	}
	return &KubernetesSource{reader: reader}, nil
}

// ListWorkflows lists every RemediationWorkflow across all namespaces,
// traversing the collection in bounded pages via the API-server continue
// token so no single response can exceed the client's response budget.
func (s *KubernetesSource) ListWorkflows(ctx context.Context) ([]rwv1alpha1.RemediationWorkflow, error) {
	var collected []rwv1alpha1.RemediationWorkflow
	continueToken := ""
	for {
		var page rwv1alpha1.RemediationWorkflowList
		if err := s.reader.List(ctx, &page, &client.ListOptions{Limit: backendListPageLimit, Continue: continueToken}); err != nil {
			return nil, fmt.Errorf("failed to list RemediationWorkflows: %w", err)
		}
		collected = append(collected, page.Items...)
		continueToken = page.Continue
		if continueToken == "" {
			return collected, nil
		}
	}
}

// ListActionTypes lists every ActionType across all namespaces using the
// same bounded-page traversal.
func (s *KubernetesSource) ListActionTypes(ctx context.Context) ([]atv1alpha1.ActionType, error) {
	var collected []atv1alpha1.ActionType
	continueToken := ""
	for {
		var page atv1alpha1.ActionTypeList
		if err := s.reader.List(ctx, &page, &client.ListOptions{Limit: backendListPageLimit, Continue: continueToken}); err != nil {
			return nil, fmt.Errorf("failed to list ActionTypes: %w", err)
		}
		collected = append(collected, page.Items...)
		continueToken = page.Continue
		if continueToken == "" {
			return collected, nil
		}
	}
}
