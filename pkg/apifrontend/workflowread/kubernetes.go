package workflowread

import (
	"context"
	"errors"
	"fmt"

	atv1alpha1 "github.com/jordigilh/kubernaut/api/actiontype/v1alpha1"
	rwv1alpha1 "github.com/jordigilh/kubernaut/api/remediationworkflow/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/policyread"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// backendListPageLimit is the initial Kubernetes API-server item-count hint
// for one catalog read page. It is an internal traversal chunk, not a Console
// page limit or a catalog total cap.
//
// Response-budget guarantee: the bounded policy-read client caps each
// decrypted response at 16 MiB (policyread.DefaultInventoryBackendResponseBytes),
// and the CRD description fields have no per-record byte bound, so an
// item-count hint alone cannot keep a page under that budget. collectPaged
// therefore halves the page size and retries the same continuation point
// whenever the client rejects a response with
// policyread.ErrResponseBodyLimitExceeded, down to a single record. A single
// record larger than the response budget fails the read closed — it cannot
// be projected through this client at any page size (CodeRabbit #2752).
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
	err := collectPaged(ctx, s.reader,
		func() *rwv1alpha1.RemediationWorkflowList { return &rwv1alpha1.RemediationWorkflowList{} },
		func(page *rwv1alpha1.RemediationWorkflowList) { collected = append(collected, page.Items...) },
	)
	if err != nil {
		return nil, fmt.Errorf("failed to list RemediationWorkflows: %w", err)
	}
	return collected, nil
}

// ListActionTypes lists every ActionType across all namespaces using the
// same bounded-page traversal.
func (s *KubernetesSource) ListActionTypes(ctx context.Context) ([]atv1alpha1.ActionType, error) {
	var collected []atv1alpha1.ActionType
	err := collectPaged(ctx, s.reader,
		func() *atv1alpha1.ActionTypeList { return &atv1alpha1.ActionTypeList{} },
		func(page *atv1alpha1.ActionTypeList) { collected = append(collected, page.Items...) },
	)
	if err != nil {
		return nil, fmt.Errorf("failed to list ActionTypes: %w", err)
	}
	return collected, nil
}

// collectPaged traverses one typed collection using the API-server
// continuation token. When the bounded client rejects an oversized response,
// the page size is halved and the same continuation point is retried; the
// continue token is a server-side bookmark independent of the page size, so
// the smaller retry resumes exactly where the aborted response began. At a
// page size of one, an oversized record fails the traversal closed.
func collectPaged[T client.ObjectList](ctx context.Context, reader client.Reader, newList func() T, collect func(T)) error {
	limit := backendListPageLimit
	continueToken := ""
	for {
		page := newList()
		if err := reader.List(ctx, page, &client.ListOptions{Limit: limit, Continue: continueToken}); err != nil {
			if errors.Is(err, policyread.ErrResponseBodyLimitExceeded) && limit > 1 {
				limit /= 2
				continue
			}
			return err
		}
		collect(page)
		continueToken = page.GetContinue()
		if continueToken == "" {
			return nil
		}
	}
}
