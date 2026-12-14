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

package controller

import (
	"context"

	logr "github.com/go-logr/logr"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// finalizeReconcile handles Steps 8-10: completion check, atomic status update,
// post-update events, and requeue for remaining components.
func (r *Reconciler) finalizeReconcile(ctx context.Context, rctx *reconcileContext) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	ea := rctx.ea

	// Step 8: Check if all components are done and prepare completion fields in-memory.
	completing := false
	if r.allComponentsDone(ea) {
		completing = true
		reason := r.determineAssessmentReason(ea)
		r.setCompletionFields(ea, reason)
		logger.Info("All components done, preparing completion",
			"reason", reason, "componentsChanged", rctx.componentsChanged,
			"pendingTransition", rctx.pendingTransition,
		)
	}

	// Step 9: Single atomic status update (phase transition + timing + components + completion).
	if rctx.componentsChanged || rctx.pendingTransition || completing {
		if err := r.Status().Update(ctx, ea); err != nil {
			logger.Error(err, "Failed to update EA status",
				"phase", ea.Status.Phase, "completing", completing,
				"resourceVersion", ea.ResourceVersion,
			)
			return ctrl.Result{RequeueAfter: r.Config.RequeueGenericError}, err
		}
		if r.postCommitActions(ctx, rctx, completing, logger) {
			return ctrl.Result{}, nil
		}
	}

	// Step 10: Requeue for remaining components (BR-EM-007, Issue #591).
	return ctrl.Result{RequeueAfter: r.capRequeueAtDeadline(ea, r.Config.RequeueAssessmentInProgress)}, nil
}

// postCommitActions runs the audit/emission sequence for the transitions and
// completion committed by the Step 9 atomic status update — called ONLY after
// that update durably landed (#1597 discipline). Returns done=true when the
// reconcile is complete (terminal), false to fall through to the requeue.
func (r *Reconciler) postCommitActions(
	ctx context.Context,
	rctx *reconcileContext,
	completing bool,
	logger logr.Logger,
) bool {
	// Issue #2833 review round 2, finding 1 (BLOCKER regression): the
	// deferred commit (pendingTransition) MUST emit its transition audit in
	// EVERY committed combination — pending-only (components span reconciles,
	// the production norm), completing-only (steady-state terminal), and both
	// — not only when completion co-occurs. emitCommittedTransitionAudits
	// emits exactly once per commit in all three cases (#1597 discipline).
	if rctx.pendingTransition || completing {
		r.emitCommittedTransitionAudits(ctx, rctx)
		if rctx.pendingTransition {
			r.emitAssessingTransitionEvents(rctx.ea)
		}
	}
	if !completing {
		return false
	}
	r.emitCompletionMetricsAndEvents(ctx, rctx.ea, rctx.ea.Status.AssessmentReason)
	logger.Info("Assessment completed",
		"reason", rctx.ea.Status.AssessmentReason,
		"correlationID", rctx.ea.Spec.CorrelationID,
	)
	return true
}
