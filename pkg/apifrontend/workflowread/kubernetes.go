package workflowread

import (
	"context"
	"errors"
	"fmt"

	atv1alpha1 "github.com/jordigilh/kubernaut/api/actiontype/v1alpha1"
	rwv1alpha1 "github.com/jordigilh/kubernaut/api/remediationworkflow/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/projection"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// backendListPageLimit is the initial Kubernetes API-server item-count hint
// for one catalog read page. It is an internal traversal chunk, not a Console
// page limit or a catalog total cap.
//
// Response-budget guarantee: the bounded policy-read client caps each
// decrypted response at 16 MiB (policyread.DefaultInventoryBackendResponseBytes),
// and the CRD description fields have no per-record byte bound, so an
// item-count hint alone cannot keep a page under that budget. When the
// client rejects an oversized response with
// projection.ErrResponseBodyLimitExceeded, collectPaged restarts the whole
// traversal with a halved, constant page size (the Kubernetes ListOptions
// contract forbids changing limit while reusing a continuation token), down
// to a single record. A single record larger than the response budget fails
// the read closed — it cannot be projected through this client at any page
// size (CodeRabbit #2752).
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
		func() { collected = collected[:0] },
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
		func() { collected = collected[:0] },
	)
	if err != nil {
		return nil, fmt.Errorf("failed to list ActionTypes: %w", err)
	}
	return collected, nil
}

// collectPaged traverses one typed collection using the API-server
// continuation token. When the bounded client rejects an oversized response,
// the whole traversal restarts from the first page with a smaller constant
// limit, discarding previously collected pages: the Kubernetes ListOptions
// contract requires identical query parameters when reusing a continuation
// token (except continue itself), so halving the limit while holding a token
// is outside the contract and a server may reject it (CodeRabbit #2752). At
// a page size of one, an oversized record fails the traversal closed.
func collectPaged[T client.ObjectList](ctx context.Context, reader client.Reader, newList func() T, collect func(T), reset func()) error {
	limit := backendListPageLimit
	for {
		err := traverseOnce(ctx, reader, newList, collect, limit)
		if err == nil {
			return nil
		}
		if !errors.Is(err, projection.ErrResponseBodyLimitExceeded) || limit <= 1 {
			return err
		}
		limit /= 2
		reset()
	}
}

// traverseOnce is one full pass over the collection at a constant page size.
func traverseOnce[T client.ObjectList](ctx context.Context, reader client.Reader, newList func() T, collect func(T), limit int64) error {
	continueToken := ""
	for {
		page := newList()
		if err := reader.List(ctx, page, &client.ListOptions{Limit: limit, Continue: continueToken}); err != nil {
			return err
		}
		collect(page)
		continueToken = page.GetContinue()
		if continueToken == "" {
			return nil
		}
	}
}
