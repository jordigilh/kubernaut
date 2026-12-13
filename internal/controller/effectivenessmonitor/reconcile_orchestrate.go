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
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	eav1 "github.com/jordigilh/kubernaut/api/effectivenessassessment/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/effectivenessmonitor/alert"
	emtiming "github.com/jordigilh/kubernaut/pkg/effectivenessmonitor/timing"
	"github.com/jordigilh/kubernaut/pkg/effectivenessmonitor/validity"
)

// reconcileContext holds shared mutable state for a single reconciliation pass.
// Prevents local variable drift across the extracted orchestration methods.
type reconcileContext struct {
	ea                  *eav1.EffectivenessAssessment
	currentPhase        string
	// rawPhase is the EA's recorded status.phase BEFORE the ""→Pending
	// normalization (reconciler.go Step 2). Phase-transition audit events
	// must carry the recorded pre-transition value verbatim (AU-3, crd_*
	// discipline): a fresh EA that never durably recorded a phase emits
	// previous_phase UNSET, never a fabricated "Pending" (Issue #2833
	// review finding #4).
	rawPhase            string
	stabilizationAnchor metav1.Time
	isAsync             bool
	windowState         validity.WindowState
	pendingTransition   bool
	componentsChanged   bool
	alertDeferred       alert.AlertDeferralResult
	scope               assessmentScope
	// targetReader is the client.Reader resolved for this reconciliation cycle.
	// For local-cluster EAs, this is r.targetReader (cached client).
	// For fleet EAs (non-empty ClusterID), this is the fleet reader from ReaderFactory.
	targetReader client.Reader
}

// terminalTransitionEmitFrom decides the pre-transition phase a terminal
// (completing) transition audit must carry, and whether the completing branch
// should emit it at all:
//   - pendingTransition=true: the deferred transition (e.g. Assessing) commits
//     AND completes in this reconcile — the pendingTransition branch already
//     emits rctx.currentPhase→{now-in-memory terminal}, so the completing
//     branch must NOT emit a second event for one commit (#1597 discipline).
//   - pendingTransition=false (steady state, the production norm when
//     components span multiple reconciles): the EA was durably in
//     rctx.currentPhase (e.g. Assessing) before Step 8 set the terminal phase
//     in memory — the completing branch emits currentPhase→terminal.
//
// Issue #2833 review finding #1: without this, the most common terminal
// transition (steady-state Assessing → Completed) had no emitter and the
// lifecycle trajectory was broken for production full assessments
// (BR-AUDIT-005, SOC2 CC7.2).
func terminalTransitionEmitFrom(pendingTransition bool, currentPhase string) (from string, emit bool) {
	return currentPhase, !pendingTransition
}

// reconcileActive is the main orchestration method for non-terminal EAs.
// Called after fetch, validation, and terminal checks in Reconcile.
func (r *Reconciler) reconcileActive(ctx context.Context, rctx *reconcileContext) (ctrl.Result, error) {
	ea := rctx.ea

	// Compute stabilization anchor and window state.
	rctx.stabilizationAnchor = ea.CreationTimestamp
	rctx.isAsync = ea.Spec.Config.HashComputeDelay != nil && ea.Spec.Config.HashComputeDelay.Duration > 0
	if rctx.isAsync {
		rctx.stabilizationAnchor = metav1.NewTime(ea.CreationTimestamp.Add(ea.Spec.Config.HashComputeDelay.Duration))
	}

	if ea.Status.ValidityDeadline != nil {
		rctx.windowState = r.validityChecker.Check(
			rctx.stabilizationAnchor,
			ea.Spec.Config.StabilizationWindow.Duration,
			*ea.Status.ValidityDeadline,
		)
	} else {
		stabilizationEnd := rctx.stabilizationAnchor.Add(ea.Spec.Config.StabilizationWindow.Duration)
		if time.Now().Before(stabilizationEnd) {
			rctx.windowState = validity.WindowStabilizing
		} else {
			rctx.windowState = validity.WindowActive
		}
	}

	// Steps 3b-5: Handle WFP, expired, and stabilizing phases.
	if result, done, err := r.handleValidityPhases(ctx, rctx); done {
		return result, err
	}

	// Step 6: Transition to Assessing phase.
	if result, done, err := r.handleAssessingTransition(ctx, rctx); done {
		return result, err
	}

	// Step 6.5: Spec drift guard.
	if result, done, err := r.handleSpecDrift(ctx, rctx); done {
		return result, err
	}

	// Steps 6b-7b: Component pipeline.
	if result, done, err := r.runComponentPipeline(ctx, rctx); done {
		return result, err
	}

	// Steps 8-10: Completion check, atomic status update, requeue.
	return r.finalizeReconcile(ctx, rctx)
}

// requeueDeadlineSafetyMargin is subtracted from the remaining validity
// time when capping a requeue, so the capped requeue fires strictly
// before the deadline instead of landing on (or a hair after) it. Without
// this margin, a requeue could race a pending component re-probe (e.g.
// the alert-decay health re-probe) against handleExpired's short-circuit,
// letting the EA complete with stale/incomplete component state
// (BR-EM-007, Issue #1701).
const requeueDeadlineSafetyMargin = 2 * time.Second

// capRequeueAtDeadline ensures the requeue interval does not overshoot the
// ValidityDeadline, and leaves a small safety margin so the requeue fires
// strictly before the deadline rather than exactly on it. Returns the
// original interval if no deadline is set or the deadline is further away
// than the interval (BR-EM-007, Issue #591, Issue #1701).
func (r *Reconciler) capRequeueAtDeadline(ea *eav1.EffectivenessAssessment, interval time.Duration) time.Duration {
	if ea.Status.ValidityDeadline == nil {
		return interval
	}
	remaining := r.validityChecker.TimeUntilExpired(ea.Status.ValidityDeadline.Time)
	if remaining <= 0 || remaining >= interval {
		return interval
	}
	if remaining > requeueDeadlineSafetyMargin {
		return remaining - requeueDeadlineSafetyMargin
	}
	return remaining
}

// computeAndSetDerivedTiming computes derived timing fields and applies them to
// the EA status. Returns true if the ValidityWindow was extended by the runtime guard.
func (r *Reconciler) computeAndSetDerivedTiming(ctx context.Context, ea *eav1.EffectivenessAssessment) bool {
	logger := log.FromContext(ctx)
	dt := emtiming.ComputeDerivedTiming(ea.CreationTimestamp, ea.Spec.Config.StabilizationWindow.Duration, r.Config.ValidityWindow, ea.Spec.Config.HashComputeDelay, ea.Spec.Config.AlertCheckDelay)
	if dt.Extended {
		logger.Info("Runtime guard: extended ValidityDeadline (StabilizationWindow >= ValidityWindow)",
			"originalValidity", r.Config.ValidityWindow,
			"effectiveValidity", dt.EffectiveValidity,
			"stabilizationWindow", ea.Spec.Config.StabilizationWindow.Duration,
		)
	}
	deadline := dt.ValidityDeadline
	checkAfter := dt.CheckAfter
	alertCheckAfter := dt.AlertCheckAfter

	ea.Status.ValidityDeadline = &deadline
	ea.Status.PrometheusCheckAfter = &checkAfter
	ea.Status.AlertManagerCheckAfter = &alertCheckAfter

	return dt.Extended
}
