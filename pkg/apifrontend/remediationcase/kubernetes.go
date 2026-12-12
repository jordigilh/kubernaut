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

package remediationcase

import (
	"context"
	"errors"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	rrv1alpha1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/projection"
)

// backendListPageLimit is the initial Kubernetes API-server item-count hint
// for one collection read page. It is an internal traversal chunk, not a
// Console page limit.
//
// Response-budget guarantee: the bounded policy-read client caps each
// decrypted response (policyread.DefaultInventoryBackendResponseBytes); when the
// client rejects an oversized response with
// projection.ErrResponseBodyLimitExceeded, collectPaged restarts the whole
// traversal with a halved, constant page size (the Kubernetes ListOptions
// contract forbids changing limit while reusing a continuation token),
// down to a single record. A single record larger than the response budget
// fails the read closed (workflowread/kubernetes.go pattern, #2751).
const backendListPageLimit int64 = 500

// KubernetesRequestSource reads RemediationRequests through AF's bounded
// typed Kubernetes client (the same client workflowread is wired to). It
// is namespace-scoped to the controller namespace (ADR-057 injection).
type KubernetesRequestSource struct {
	reader client.Reader
}

// NewKubernetesSource constructs the bounded RemediationRequest source.
func NewKubernetesSource(reader client.Reader) (*KubernetesRequestSource, error) {
	if reader == nil {
		return nil, fmt.Errorf("remediation request kubernetes reader is nil")
	}
	return &KubernetesRequestSource{reader: reader}, nil
}

// ListRequests lists every RemediationRequest in the namespace, traversing
// the collection in bounded pages via the API-server continue token.
func (s *KubernetesRequestSource) ListRequests(ctx context.Context, namespace string) ([]rrv1alpha1.RemediationRequest, error) {
	var collected []rrv1alpha1.RemediationRequest
	err := collectPaged(ctx, s.reader, namespace,
		func() *rrv1alpha1.RemediationRequestList { return &rrv1alpha1.RemediationRequestList{} },
		func(page *rrv1alpha1.RemediationRequestList) { collected = append(collected, page.Items...) },
		func() { collected = collected[:0] },
	)
	if err != nil {
		return nil, fmt.Errorf("failed to list RemediationRequests: %w", err)
	}
	return collected, nil
}

// GetRequest returns the exact RemediationRequest by name, or nil when no
// record with that name exists in the namespace.
func (s *KubernetesRequestSource) GetRequest(ctx context.Context, namespace, name string) (*rrv1alpha1.RemediationRequest, error) {
	var rr rrv1alpha1.RemediationRequest
	if err := s.reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &rr); err != nil {
		if apierrors.IsNotFound(err) {
			// A not-found reference is a valid resolution, not an error.
			return nil, nil //nolint:nilnil // not-found is a valid outcome, never an error
		}
		return nil, fmt.Errorf("failed to get RemediationRequest %s/%s: %w", namespace, name, err)
	}
	return &rr, nil
}

// collectPaged traverses one typed collection using the API-server
// continuation token, restarting with a halved constant page size when the
// bounded client rejects an oversized response (workflowread pattern).
func collectPaged[T client.ObjectList](ctx context.Context, reader client.Reader, namespace string, newList func() T, collect func(T), reset func()) error {
	limit := backendListPageLimit
	for {
		err := traverseOnce(ctx, reader, namespace, newList, collect, limit)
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
func traverseOnce[T client.ObjectList](ctx context.Context, reader client.Reader, namespace string, newList func() T, collect func(T), limit int64) error {
	continueToken := ""
	for {
		page := newList()
		if err := reader.List(ctx, page, &client.ListOptions{Namespace: namespace, Limit: limit, Continue: continueToken}); err != nil {
			return err
		}
		collect(page)
		continueToken = page.GetContinue()
		if continueToken == "" {
			return nil
		}
	}
}
