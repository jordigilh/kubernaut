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

package executionread

import (
	"context"
	"errors"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/fields"
	"sigs.k8s.io/controller-runtime/pkg/client"

	eav1alpha1 "github.com/jordigilh/kubernaut/api/effectivenessassessment/v1alpha1"
	rrv1alpha1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	wev1alpha1 "github.com/jordigilh/kubernaut/api/workflowexecution/v1alpha1"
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

// KubernetesSource reads WorkflowExecution, RemediationRequest and
// EffectivenessAssessment records through AF's bounded typed Kubernetes
// client (the same client workflowread and remediationcase are wired to).
// It is namespace-scoped to the controller namespace (ADR-057 injection)
// and implements the three K8s seams of the projection (Executions, Cases,
// Assessments) so the exact-reference verification chain resolves through
// one reader.
type KubernetesSource struct {
	reader client.Reader
}

// NewKubernetesSource constructs the bounded CRD source.
func NewKubernetesSource(reader client.Reader) (*KubernetesSource, error) {
	if reader == nil {
		return nil, fmt.Errorf("execution history kubernetes reader is nil")
	}
	return &KubernetesSource{reader: reader}, nil
}

// ListExecutions lists WorkflowExecutions in the namespace, traversing
// the collection in bounded pages via the API-server continue token. A
// non-empty workflowID is applied SERVER-SIDE as a field selector over
// the CRD's selectable spec.workflowRef.workflowId field (DD-CRD-003), so
// the API server — not the projection — bounds the traversal for filtered
// reads (CodeRabbit #2776). On a cluster whose deployed CRD predates the
// selectable field, the API server rejects the selector and the read
// fails closed unavailable — fixed by deploying the updated CRD.
func (s *KubernetesSource) ListExecutions(ctx context.Context, namespace, workflowID string) ([]wev1alpha1.WorkflowExecution, error) {
	var collected []wev1alpha1.WorkflowExecution
	listOptions := func(limit int64, continueToken string) *client.ListOptions {
		options := &client.ListOptions{Namespace: namespace, Limit: limit, Continue: continueToken}
		if workflowID != "" {
			options.FieldSelector = fields.SelectorFromSet(fields.Set{"spec.workflowRef.workflowId": workflowID})
		}
		return options
	}
	err := collectPaged(ctx, s.reader,
		func() *wev1alpha1.WorkflowExecutionList { return &wev1alpha1.WorkflowExecutionList{} },
		func(page *wev1alpha1.WorkflowExecutionList) { collected = append(collected, page.Items...) },
		func() { collected = collected[:0] },
		listOptions,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to list WorkflowExecutions: %w", err)
	}
	return collected, nil
}

// GetExecution returns the exact WorkflowExecution by name, or nil when no
// record with that name exists in the namespace.
func (s *KubernetesSource) GetExecution(ctx context.Context, namespace, name string) (*wev1alpha1.WorkflowExecution, error) {
	var execution wev1alpha1.WorkflowExecution
	if err := s.reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &execution); err != nil {
		if apierrors.IsNotFound(err) {
			// A not-found reference is a valid resolution, not an error.
			return nil, nil //nolint:nilnil // not-found is a valid outcome, never an error
		}
		return nil, fmt.Errorf("failed to get WorkflowExecution %s/%s: %w", namespace, name, err)
	}
	return &execution, nil
}

// GetRequest returns the exact RemediationRequest by name, or nil when no
// record with that name exists.
func (s *KubernetesSource) GetRequest(ctx context.Context, namespace, name string) (*rrv1alpha1.RemediationRequest, error) {
	var rr rrv1alpha1.RemediationRequest
	if err := s.reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &rr); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil //nolint:nilnil // not-found is a valid outcome, never an error
		}
		return nil, fmt.Errorf("failed to get RemediationRequest %s/%s: %w", namespace, name, err)
	}
	return &rr, nil
}

// GetAssessment returns the exact EffectivenessAssessment by name, or nil
// when no record with that name exists.
func (s *KubernetesSource) GetAssessment(ctx context.Context, namespace, name string) (*eav1alpha1.EffectivenessAssessment, error) {
	var ea eav1alpha1.EffectivenessAssessment
	if err := s.reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &ea); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil //nolint:nilnil // not-found is a valid outcome, never an error
		}
		return nil, fmt.Errorf("failed to get EffectivenessAssessment %s/%s: %w", namespace, name, err)
	}
	return &ea, nil
}

// collectPaged traverses one typed collection using the API-server
// continuation token, restarting with a halved constant page size when the
// bounded client rejects an oversized response (workflowread pattern).
func collectPaged[T client.ObjectList](ctx context.Context, reader client.Reader, newList func() T, collect func(T), reset func(), listOptions func(limit int64, continueToken string) *client.ListOptions) error {
	limit := backendListPageLimit
	for {
		err := traverseOnce(ctx, reader, newList, collect, listOptions, limit)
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
func traverseOnce[T client.ObjectList](ctx context.Context, reader client.Reader, newList func() T, collect func(T), listOptions func(limit int64, continueToken string) *client.ListOptions, limit int64) error {
	continueToken := ""
	for {
		page := newList()
		if err := reader.List(ctx, page, listOptions(limit, continueToken)); err != nil {
			return err
		}
		collect(page)
		continueToken = page.GetContinue()
		if continueToken == "" {
			return nil
		}
	}
}
