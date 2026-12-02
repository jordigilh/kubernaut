package workflowread

import (
	"context"
	"fmt"

	atv1alpha1 "github.com/jordigilh/kubernaut/api/actiontype/v1alpha1"
	rwv1alpha1 "github.com/jordigilh/kubernaut/api/remediationworkflow/v1alpha1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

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

// ListWorkflows lists every RemediationWorkflow across all namespaces.
func (s *KubernetesSource) ListWorkflows(ctx context.Context) ([]rwv1alpha1.RemediationWorkflow, error) {
	var list rwv1alpha1.RemediationWorkflowList
	if err := s.reader.List(ctx, &list); err != nil {
		return nil, fmt.Errorf("failed to list RemediationWorkflows: %w", err)
	}
	return list.Items, nil
}

// ListActionTypes lists every ActionType across all namespaces.
func (s *KubernetesSource) ListActionTypes(ctx context.Context) ([]atv1alpha1.ActionType, error) {
	var list atv1alpha1.ActionTypeList
	if err := s.reader.List(ctx, &list); err != nil {
		return nil, fmt.Errorf("failed to list ActionTypes: %w", err)
	}
	return list.Items, nil
}
