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

// Package creator provides child CRD creation logic for the AIAnalysis
// controller, mirroring the pkg/remediationorchestrator/creator convention.
package creator

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	agentsessionv1 "github.com/jordigilh/kubernaut/api/agentsession/v1alpha1"
	aianalysisv1 "github.com/jordigilh/kubernaut/api/aianalysis/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/aianalysis/handlers"
	"github.com/jordigilh/kubernaut/pkg/shared/cancellation"
)

// AgentSessionCreator creates AgentSession CRDs from AIAnalysis, replacing
// the retired agentclient.SubmitInvestigation HTTP call (DD-AA-KA-001,
// BR-AA-KA-065.1). A narrow, single-purpose collaborator -- kept separate
// from InvestigatingHandler so the handler is never handed a raw
// client.Client, matching the existing AgentClientInterface/
// InvestigationSessionChecker/ISPhaseUpdater narrow-interface convention on
// that struct.
type AgentSessionCreator struct {
	client  client.Client
	scheme  *runtime.Scheme
	builder *handlers.RequestBuilder
}

// NewAgentSessionCreator creates a new AgentSessionCreator.
func NewAgentSessionCreator(c client.Client, s *runtime.Scheme) *AgentSessionCreator {
	return &AgentSessionCreator{
		client:  c,
		scheme:  s,
		builder: handlers.NewRequestBuilder(log.Log),
	}
}

// AgentSessionName is the deterministic AgentSession name for a
// RemediationRequest name (the as-<rr> contract). Single source of truth for
// every production site that must resolve the child by name:
// GetOrCreate, DeleteForCascadeCancel, and the reconciler's #2923
// late-result observation (OCR round 1: the contract was previously
// hardcoded in three places).
func AgentSessionName(rrName string) string {
	return fmt.Sprintf("as-%s", rrName)
}

// GetOrCreate returns the AgentSession for the given AIAnalysis, creating it
// if it does not already exist (BR-AA-KA-065.1). Idempotent: a second call
// for the same AIAnalysis returns the same object, no duplicate Create.
//
// The ownerRef is set to the AIAnalysis CR itself, not the RemediationRequest
// directly (DD-AA-KA-001 Decision section): AA already holds analysis live,
// so no new RemediationRequest RBAC grant is needed (AC-6). Cascade deletion
// still reaches the RR transitively, since RO already sets the RR as
// AIAnalysis's own owner.
func (c *AgentSessionCreator) GetOrCreate(ctx context.Context, analysis *aianalysisv1.AIAnalysis) (*agentsessionv1.AgentSession, error) {
	logger := log.FromContext(ctx).WithValues(
		"aianalysis", analysis.Name,
		"analysis_namespace", analysis.Namespace,
	)

	if analysis.Spec.RemediationRequestRef.Name == "" {
		return nil, fmt.Errorf("cannot create AgentSession: AIAnalysis %s/%s has an empty RemediationRequestRef.Name", analysis.Namespace, analysis.Name)
	}

	name := AgentSessionName(analysis.Spec.RemediationRequestRef.Name)

	existing := &agentsessionv1.AgentSession{}
	err := c.client.Get(ctx, client.ObjectKey{Name: name, Namespace: analysis.Namespace}, existing)
	if err == nil {
		if err := validateExistingAgentSessionIdentity(analysis, existing); err != nil {
			logger.Error(err, "Refusing to reuse AgentSession from another AIAnalysis incarnation")
			return nil, err
		}
		logger.V(1).Info("AgentSession already exists, reusing", "agentSession", name)
		return existing, nil
	}
	if !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("failed to check existing AgentSession: %w", err)
	}

	// Defensive: prevents an ownerless AgentSession if AIAnalysis isn't
	// fully persisted yet (mirrors creator.AIAnalysisCreator's RR.UID check).
	if analysis.UID == "" {
		return nil, fmt.Errorf("cannot set owner reference: AIAnalysis %s/%s has an empty UID", analysis.Namespace, analysis.Name)
	}

	as := &agentsessionv1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: analysis.Namespace,
			// TerminalCloseFinalizer set synchronously here, not left to
			// AF's AgentSessionTerminalCloseReconciler to add reactively on
			// its own first reconcile (#2214 CI RCA, PR #2222): closes the
			// narrow bootstrap race where a delete (DeleteForCascadeCancel)
			// could otherwise land before that first reconcile observes
			// this Create, removing the object with no finalizer ever
			// attached. See the constant's doc comment for full detail.
			Finalizers: []string{agentsessionv1.TerminalCloseFinalizer},
		},
		Spec: c.builder.BuildAgentSessionSpec(analysis),
	}

	if err := controllerutil.SetControllerReference(analysis, as, c.scheme); err != nil {
		return nil, fmt.Errorf("failed to set owner reference: %w", err)
	}

	createErr := c.client.Create(ctx, as)
	if createErr == nil {
		logger.Info("Created AgentSession", "agentSession", name)
		return as, nil
	}
	if !apierrors.IsAlreadyExists(createErr) {
		return nil, fmt.Errorf("failed to create AgentSession: %w", createErr)
	}

	// Concurrent create (e.g. two reconciles racing) -- re-fetch rather than
	// erroring, preserving idempotency.
	if getErr := c.client.Get(ctx, client.ObjectKey{Name: name, Namespace: analysis.Namespace}, existing); getErr != nil {
		return nil, fmt.Errorf("failed to create AgentSession: %w", createErr)
	}
	if validateErr := validateExistingAgentSessionIdentity(analysis, existing); validateErr != nil {
		return nil, validateErr
	}
	return existing, nil
}

func validateExistingAgentSessionIdentity(
	analysis *aianalysisv1.AIAnalysis,
	session *agentsessionv1.AgentSession,
) error {
	if analysis.UID == "" {
		return fmt.Errorf("cannot verify existing AgentSession: AIAnalysis UID is required")
	}
	if !cancellation.MatchesCancellationIdentity(
		cancellation.ParentIdentity{Name: analysis.Name, Namespace: analysis.Namespace, UID: analysis.UID},
		cancellation.ReferenceIdentity{},
		session.OwnerReferences,
		"AIAnalysis",
	) {
		return fmt.Errorf("existing AgentSession identity mismatch: %w", cancellation.ErrIdentityMismatch)
	}
	return nil
}

// DeleteForRetry deletes as so that the next reconcile's GetOrCreate call
// naturally falls through to Create, giving the retry attempt a fresh
// AgentSession rather than mutating a terminal Failed object (BR-AI-009,
// DD-AA-KA-001 amendment: AgentSessionReasonCapacityExceeded retry path).
// Idempotent: a NotFound (e.g. a concurrent retry, or a delete already
// observed by another reconcile) is not an error.
//
// Explicitly removes agentsessionv1.TerminalCloseFinalizer before deleting
// (#2214 finalizer redesign): a capacity-exceeded retry is not a terminal
// outcome for the underlying investigation -- it immediately continues
// under the same rrName with a fresh AgentSession -- so it must NOT trigger
// AF's AgentSessionTerminalCloseReconciler's Cancelled-IS-closure the way
// DeleteForCascadeCancel intentionally does. This also keeps the delete
// synchronous (the deterministic as-<rrName> name must be free again
// immediately for GetOrCreate's same-named Create, which would otherwise
// collide with a terminating-but-not-yet-removed object of that name).
func (c *AgentSessionCreator) DeleteForRetry(ctx context.Context, as *agentsessionv1.AgentSession) error {
	removedTerminalClose := controllerutil.RemoveFinalizer(as, agentsessionv1.TerminalCloseFinalizer)
	// #2231 / DD-AA-KA-001 Amendment: KA's Dispatcher now also carries
	// DispatchCleanupFinalizer (replacing its prior raw watch.Deleted
	// handling). Left unstripped, this Delete would defer to KA's own
	// Dispatcher.Reconcile to observe the DeletionTimestamp before the
	// object actually disappears -- reintroducing exactly the "retry Create
	// collides with a still-present, terminating object" race this
	// function's synchronous-delete contract exists to avoid. Safe to strip
	// unconditionally: see DispatchCleanupFinalizer's doc comment for why
	// this specific call site never has an in-memory investigation to lose.
	removedDispatchCleanup := controllerutil.RemoveFinalizer(as, agentsessionv1.DispatchCleanupFinalizer)
	if removedTerminalClose || removedDispatchCleanup {
		if err := c.client.Update(ctx, as); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to remove finalizers from AgentSession %s/%s before retry delete: %w", as.Namespace, as.Name, err)
		}
	}
	if err := c.client.Delete(ctx, as); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete AgentSession %s/%s for retry: %w", as.Namespace, as.Name, err)
	}
	return nil
}

// DeleteForCascadeCancel deletes the deterministically-named AgentSession
// (as-<rrName>) for the given AIAnalysis on external cascade-cancel
// (#1421 ParentCancelled), replacing AA's retired direct IS write
// (K8sISPhaseUpdater.SetTerminalPhase) with an AgentSession delete (#2214 /
// DD-AA-KA-001 Amendment). This lets two independent, already-proven
// consumers react to the same signal without new coupling:
//   - AF's AgentSessionTerminalCloseReconciler (watching AgentSession)
//     closes the correlated InvestigationSession to Cancelled.
//   - KA's Dispatcher.cancelOnDelete stops the in-flight investigation
//     goroutine.
//
// Idempotent: a NotFound (e.g. the AgentSession was never created, or a
// concurrent cascade-cancel already deleted it) is not an error, mirroring
// DeleteForRetry's contract.

func (c *AgentSessionCreator) DeleteForCascadeCancel(ctx context.Context, analysis *aianalysisv1.AIAnalysis) error {
	if analysis == nil || analysis.Spec.RemediationRequestRef.Name == "" {
		return fmt.Errorf("cannot cascade-cancel AgentSession without an AIAnalysis parent reference")
	}
	name := AgentSessionName(analysis.Spec.RemediationRequestRef.Name)
	as := &agentsessionv1.AgentSession{}
	key := client.ObjectKey{Name: name, Namespace: analysis.Namespace}
	if err := c.client.Get(ctx, key, as); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to get AgentSession %s/%s for cascade-cancel: %w", analysis.Namespace, name, err)
	}
	if !cancellation.MatchesCancellationIdentity(
		cancellation.ParentIdentity{Name: analysis.Name, Namespace: analysis.Namespace, UID: analysis.UID},
		cancellation.ReferenceIdentity{},
		as.OwnerReferences,
		"AIAnalysis",
	) {
		return fmt.Errorf("validate AgentSession owner for cascade-cancel: %w", cancellation.ErrIdentityMismatch)
	}

	deleteOptions := &client.DeleteOptions{}
	if as.UID != "" {
		uid := as.UID
		deleteOptions.Preconditions = &metav1.Preconditions{UID: &uid}
	}
	if err := c.client.Delete(ctx, as, deleteOptions); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete AgentSession %s/%s for cascade-cancel: %w", analysis.Namespace, name, err)
	}
	return nil
}
