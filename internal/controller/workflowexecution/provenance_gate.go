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

package workflowexecution

import (
	"context"
	"errors"
	"time"

	"github.com/go-logr/logr"

	workflowexecutionv1alpha1 "github.com/jordigilh/kubernaut/api/workflowexecution/v1alpha1"
)

// electedPassRequeue is the bounded cadence at which no-evidence Pending
// WFEs requeue while the elected provenance re-pass has not yet completed.
// The window is bounded by the re-pass duration (itself bounded: 3×6 stamp
// attempts per WFE), so this is a short deferral, never a stall.
const electedPassRequeue = time.Second

// RunElectedProvenanceRepass closes the #2792 rolling-upgrade dispatch race
// (DD-AF-022): the pre-start provenance pass can probe a WFE's backend as
// NotFound while an OLD controller (still running during a rolling upgrade,
// and writing ExecutionRef only after its started audit) dispatches it right
// after the probe. Once THIS manager is elected the old controller has
// stopped dispatching, so re-running the pass makes the probe conclusions
// final: a WFE the old controller dispatched post-probe is now found and
// stamped.
//
// Sequence: wait for leadership (or shutdown — a never-elected replica
// returns silently; its pre-start pass already ran); re-run the pass via
// passFn; on success invoke onComplete (which opens the pending-lane gate);
// on a non-ctx failure invoke onFailure (which stops the manager — a failed
// re-pass re-opens the race, so the replica must not continue as leader).
// A ctx-class pass error (shutdown mid-re-pass) returns silently: the
// replacement replica re-runs the pass.
//
// elected is typically mgr.Elected(); it is a parameter so UT-WE-2792-014
// can drive the sequence without a real manager.
func RunElectedProvenanceRepass(
	ctx context.Context,
	elected <-chan struct{},
	passFn func(ctx context.Context) error,
	onComplete func(),
	onFailure func(err error),
	logger logr.Logger,
) {
	select {
	case <-elected:
	case <-ctx.Done():
		// Shutdown before leadership, or leader election disabled and the
		// signal arrived during startup: the pre-start pass already
		// protected this replica's boot.
		return
	}
	if err := passFn(ctx); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			// Shutdown mid-re-pass: the replacement replica re-runs it.
			// NOTE: a pass request deadline (*PassRequestDeadlineError)
			// deliberately does not match this classification — it must
			// reach onFailure below, or the pending-lane gate would stay
			// closed with the manager running as leader (#2796 plan review).
			return
		}
		logger.Error(err, "Elected provenance re-pass failed; the #2792 upgrade window is re-opened — stopping the manager")
		onFailure(err)
		return
	}
	onComplete()
}

// ArmPendingLaneGate arms the pending-lane gate window for the elected
// provenance re-pass (see deferPreCreationDecision). Called by
// startManagerWithElectedRepass immediately before mgr.Start — the only
// production wiring that runs the re-pass — so a reconciler constructed
// outside that wiring (tests, embedders) runs in the steady state: the
// conservative window cannot outlive the process that opened it, and no
// default-constructed reconciler can defer forever.
func (r *WorkflowExecutionReconciler) ArmPendingLaneGate() {
	r.pendingLaneGateArmed.Store(true)
}

// MarkElectedProvenanceRepassComplete closes the armed pending-lane gate
// window after the elected re-pass succeeds.
func (r *WorkflowExecutionReconciler) MarkElectedProvenanceRepassComplete() {
	r.pendingLaneGateArmed.Store(false)
}

// deferPreCreationDecision reports whether reconcilePending must defer this
// no-evidence WFE until the elected provenance re-pass completes. The window
// is armed only by the production wiring (startManagerWithElectedRepass),
// between manager start and re-pass completion; during it, a no-evidence
// WFE may be one the old controller dispatched after the pre-start probe —
// treating it as backend-may-exist (requeue, never terminal-mark, never
// dispatch) is the conservative posture. Evidence-carrying WFEs are never
// deferred.
func (r *WorkflowExecutionReconciler) deferPreCreationDecision(wfe *workflowexecutionv1alpha1.WorkflowExecution) bool {
	return r.pendingLaneGateArmed.Load() && !executionBackendMayExist(wfe)
}

// maySkipBackendSafeguards reports whether finalization may skip backend
// stop-verification and executor cleanup for this WFE. It requires BOTH the
// pure backend-less evidence AND a closed gate window: while the window is
// armed, deletion takes the conservative path (safeguards retained). The
// conservative path cannot hang: reconcileDeleteExecutionStop exhausts its
// cancellation retry budget and finalizes regardless.
func (r *WorkflowExecutionReconciler) maySkipBackendSafeguards(wfe *workflowexecutionv1alpha1.WorkflowExecution) bool {
	return !r.pendingLaneGateArmed.Load() && executionNeverCreatedBackend(wfe)
}
