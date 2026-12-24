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

package aianalysis

import (
	"context"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	agentsessionv1 "github.com/jordigilh/kubernaut/api/agentsession/v1alpha1"
	aianalysisv1 "github.com/jordigilh/kubernaut/api/aianalysis/v1alpha1"
	aianalysispkg "github.com/jordigilh/kubernaut/pkg/aianalysis"
	"github.com/jordigilh/kubernaut/pkg/aianalysis/creator"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// lateResultObservedConditionType / lateResultObservedReason alias the
// shared #2923 condition constants (pkg/aianalysis/conditions.go) for
// readability — OCR review: the marker pair must live on the shared
// conditions surface next to ConditionBackstopExceeded, not split across
// packages.
const (
	lateResultObservedConditionType = aianalysispkg.ConditionLateResultObserved
	lateResultObservedReason        = aianalysispkg.ReasonLateResultObserved
)

// observeLateTerminalResult records the #2923 deep-tail event: KA's terminal
// Completed write landing on the AgentSession AFTER this analysis already
// committed PhaseFailed at its own checkInvestigationTimeout backstop
// (DD-AA-KA-001 Amendment #2923; BR-AUDIT-005 / SOC2 CC7.2 / FedRAMP
// AU-2/AU-3). The analysis stays Failed; only the audit event and the
// Conditions marker are written. Called from the PhaseFailed terminal branch
// -- AA's existing AgentSession watch (mapAgentSessionToAIAnalysis) delivers
// the late Phase transition here.
//
// Returns whether a requeue is needed: true only when the event was NOT
// stored (store error) -- without a requeue nothing else ever re-enters the
// terminal branch in the deep-tail steady state (both objects are terminal,
// no further event passes either predicate), so the retry contract requires
// the caller to return RequeueAfter (adversarial-review finding 1).
//
// Observation-based discriminator (adversarial-review finding 2): any
// Completed AgentSession observed on a terminal-Failed analysis counts --
// clock skew and write-visibility races are inherently covered because the
// discriminator is the observation, not timestamp ordering. A normal
// completion cannot reach this state: handleSessionCompleted processes the
// result and transitions the analysis before it could ever be Failed.
//
// Ordering (adversarial decision): event FIRST, condition after. A store
// failure leaves the condition unset and requeues (at-least-once); a
// condition-write failure after a successful store can duplicate the event,
// which is visible-but-benign in the reconstruction timeline -- there is no
// query-time dedupe for this event type (adversarial-review finding 2 of the
// post-implementation loop).
func (r *AIAnalysisReconciler) observeLateTerminalResult(ctx context.Context, analysis *aianalysisv1.AIAnalysis, log logr.Logger) bool {
	if meta.FindStatusCondition(analysis.Status.Conditions, lateResultObservedConditionType) != nil {
		return false
	}
	// CodeRabbit PR #2929 review: Failed alone does not establish "late" —
	// an ordinary processed-but-RCA-incomplete result is also deliberately
	// committed as Failed. Require the backstop marker set by
	// checkInvestigationTimeout at the moment it commits the timeout
	// failure.
	if meta.FindStatusCondition(analysis.Status.Conditions, aianalysispkg.ConditionBackstopExceeded) == nil {
		return false
	}
	rrName := analysis.Spec.RemediationRequestRef.Name
	if rrName == "" {
		return false
	}
	as := &agentsessionv1.AgentSession{}
	key := client.ObjectKey{Name: creator.AgentSessionName(rrName), Namespace: analysis.Namespace}
	if err := r.Get(ctx, key, as); err != nil {
		if apierrors.IsNotFound(err) {
			// NotFound is expected (session never created before the
			// failure, or cascade-deleted) and safe to ignore: a missing
			// child can never produce an observation.
			return false
		}
		// Transient errors (API server timeout, throttling) requeue: the
		// deep-tail steady-state rationale applies to this Get exactly as
		// it does to the store call below — no further watch event fires,
		// so nothing else would ever retry the observation (OCR round 1).
		log.Error(err, "Failed to get AgentSession for late-result observation; requeuing to retry", "agentSession", key.Name)
		return true
	}
	// Owner-identity validation (adversarial-review finding 3, mirroring
	// cancellation.MatchesCancellationIdentity's defense): a same-named
	// AgentSession left by a prior AIAnalysis incarnation must not fire a
	// spurious event for this one.
	if owner := metav1.GetControllerOf(as); owner == nil ||
		owner.Kind != "AIAnalysis" || owner.Name != analysis.Name || owner.UID != analysis.UID {
		log.V(1).Info("Late-result observation skipped: AgentSession is not owned by this analysis",
			"agentSession", key.Name, "ownerKind", ownerKindOrNull(owner), "ownerName", ownerNameOrNull(owner))
		return false
	}
	if as.Status.Phase != agentsessionv1.AgentSessionPhaseCompleted {
		return false
	}
	if r.AuditClient == nil {
		// A nil audit client loses this once-only compliance-relevant
		// event forever (nothing else re-enters this path in the deep-tail
		// steady state) — at minimum the loss must be observable in the
		// controller log (OCR round 1).
		log.Info("Late-result observation skipped: no audit client wired",
			"analysis", analysis.Name, "agentSession", key.Name)
		return false
	}
	if err := r.AuditClient.RecordLateResultObserved(ctx, analysis, as); err != nil {
		log.Error(err, "Failed to record late-result audit event; requeuing to retry",
			"analysis", analysis.Name, "agentSession", key.Name)
		return true
	}
	// Route the marker write through the StatusManager convention
	// (DD-PERF-001 AtomicStatusUpdate: fresh refetch + conflict retry),
	// closing on the shared analysis object so the refetch does not clobber
	// the in-memory mutation (OCR review finding: the bare Status().Update
	// bypassed both the conflict-retry convention and error classification).
	if err := r.StatusManager.AtomicStatusUpdate(ctx, analysis, func() error {
		meta.SetStatusCondition(&analysis.Status.Conditions, metav1.Condition{
			Type:               lateResultObservedConditionType,
			Status:             metav1.ConditionTrue,
			ObservedGeneration: analysis.Generation,
			Reason:             lateResultObservedReason,
			Message:            "terminal AgentSession result observed after the analysis committed Failed; recorded as a late-result audit event",
		})
		return nil
	}); err != nil {
		if apierrors.IsInvalid(err) {
			// Permanent (CRD schema rejection): no retry spin (this path
			// returns false), but the failure must be observable — the
			// event IS stored, only the once-only marker is missing, so the
			// event may be re-emitted on any future reconcile.
			log.Error(err, "LateResultObserved condition rejected by schema; the stored event may be re-emitted",
				"analysis", analysis.Name)
		} else {
			// Conflict was already retried by the manager; anything else is
			// logged — event already stored, only a duplicate emission is
			// possible (visible-but-benign), never a loss.
			log.Error(err, "Failed to persist LateResultObserved condition; the event may be re-emitted",
				"analysis", analysis.Name)
		}
	}
	return false
}

func ownerKindOrNull(owner *metav1.OwnerReference) string {
	if owner == nil {
		return "(none)"
	}
	return owner.Kind
}

func ownerNameOrNull(owner *metav1.OwnerReference) string {
	if owner == nil {
		return "(none)"
	}
	return owner.Name
}
