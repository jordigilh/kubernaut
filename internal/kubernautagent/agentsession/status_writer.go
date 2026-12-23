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

package agentsession

import (
	"context"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"

	agentsessionv1 "github.com/jordigilh/kubernaut/api/agentsession/v1alpha1"
	"github.com/jordigilh/kubernaut/internal/kubernautagent/session"
)

// leaseFenceContextKey marks the write-time dispatch-Lease ownership check
// (#2922) so the Lease Get it issues is distinguishable, at the client
// interceptor layer, from the caller's qualification-time check — both hit
// the same Lease object with the same semantics, but only the fence's Get
// carries the marker. Production code only SETS the marker
// (dispatchLeaseFence.check) and never reads it: the fenced-write log line
// carries the tri-state owner/known outcome directly, with no marker
// dependency. The sole reader is the test interceptor (isLeaseFenceGet),
// which injects a takeover or fault exactly inside the check→write window
// the fence exists to close.
type leaseFenceContextKey struct{}

func withLeaseFenceMarker(ctx context.Context) context.Context {
	return context.WithValue(ctx, leaseFenceContextKey{}, true)
}

// isLeaseFenceGet reports whether ctx carries the write-time fence marker.
func isLeaseFenceGet(ctx context.Context) bool {
	v, _ := ctx.Value(leaseFenceContextKey{}).(bool)
	return v
}

// maxStatusUpdateRetries bounds retry-on-conflict for Status subresource
// updates. KA is the sole writer of AgentSession.Status (BR-AA-KA-065.9), so
// a conflict here is never a Status-field collision -- but resourceVersion
// is shared across the whole object, so a same-version conflict can also
// originate from AF's AgentSessionTerminalCloseReconciler adding or
// removing its metadata-only terminalCloseFinalizer (#2214) on the same
// object, alongside this Dispatcher's own renewal-race case. Either source
// resolves the same way: re-Get and retry.
const maxStatusUpdateRetries = 3

// updateStatus fetches the current AgentSession, applies mutate, and
// updates the Status subresource, retrying on Conflict. mutate observes and
// may adjust the current Status in place; it is responsible for its own
// idempotency (e.g. refusing to regress a terminal phase) and returns
// whether it applied an intended write (guard-passed semantics -- true even
// when the written values happen to equal the existing ones, false on every
// guard that skipped the write).
//
// The return value is the truth #2815 requires of summary logs: applied is
// true only when mutate reported an applied write AND the subsequent Update
// succeeded (so a mutate whose Update lost to conflict-exhaustion or a
// transport error reports false -- only this retry loop knows whether a
// write actually landed). phase is the phase observed on the object whose
// Update succeeded: the phase just written when applied, the already-terminal
// phase when the write no-opped, and empty when nothing landed (NotFound,
// Get/Update failure, retries exhausted -- those paths already log their own
// errors, and callers must not emit a summary that claims an outcome).
//
// The no-op path still issues the unchanged Update today (preserving the
// pre-#2815 behavior); skipping it is deliberately out of scope here.
func (d *Dispatcher) updateStatus(ctx context.Context, key crclient.ObjectKey, mutate func(*agentsessionv1.AgentSession) bool) (applied bool, phase agentsessionv1.AgentSessionPhase) {
	return d.updateStatusFenced(ctx, key, nil, mutate)
}

// updateStatusFenced is updateStatus with an optional write-time fence
// (#2922, BR-AA-KA-065.3): when fence is non-nil, dispatch-Lease ownership
// is re-established before EVERY mutate attempt inside the retry loop -- a
// takeover between the caller's qualification check and this write no-ops
// the write instead of letting a former owner's outcome land on the
// successor's attempt (the same consume-time re-verification discipline the
// #2896 pending machinery applies to attempt identity). Re-evaluation per
// attempt means a conflict-retry re-fences too. Fence outcomes: known
// not-owner, or unresolvable ownership, both return (false, "") -- the
// exact contract of "nothing landed" -- so OnTerminal/deliverPendingPublication
// park the snapshot and converge through the pending-retry machinery, whose
// own qualification check clears on a confirmed not-owner. nil fence keeps
// updateStatus's pre-#2922 behavior for every other writer (see the
// sibling-writer table in docs/testing/2922/TEST_PLAN.md).
func (d *Dispatcher) updateStatusFenced(ctx context.Context, key crclient.ObjectKey, fence *dispatchLeaseFence, mutate func(*agentsessionv1.AgentSession) bool) (applied bool, phase agentsessionv1.AgentSessionPhase) {
	for attempt := 0; attempt < maxStatusUpdateRetries; attempt++ {
		// Bounded per-call deadline (same rationale as dispatcher.go's
		// listTimeout uses): callers such as OnTerminal/OnInteractiveUpgrade
		// pass context.Background() with no deadline of its own, and this
		// Dispatcher's client deliberately carries no rest.Config.Timeout.
		callCtx, cancel := context.WithTimeout(ctx, listTimeout)

		if fence != nil {
			owner, known := fence.check(callCtx)
			if !known || !owner {
				cancel()
				// SOC2 CC7.2 observability: a fenced-off write must be
				// distinguishable in a postmortem from an apiserver error
				// (adversarial-review finding 6). owner/known carry the
				// tri-state outcome.
				d.logger.Info("status write fenced: dispatch lease ownership not confirmed at write time",
					"agentSession", key.Name, "namespace", key.Namespace,
					"owner", owner, "known", known)
				return false, ""
			}
		}

		as := &agentsessionv1.AgentSession{}
		if err := d.client.Get(callCtx, key, as); err != nil {
			cancel()
			if apierrors.IsNotFound(err) {
				d.logger.Info("agentsession no longer exists, skipping status write", "agentSession", key.Name, "namespace", key.Namespace)
				return false, ""
			}
			d.logger.Error(err, "failed to get agentsession for status update", "agentSession", key.Name)
			return false, ""
		}
		applied = mutate(as)
		err := d.client.Status().Update(callCtx, as)
		cancel()
		if err != nil {
			if apierrors.IsConflict(err) {
				continue
			}
			d.logger.Error(err, "failed to update agentsession status", "agentSession", key.Name)
			return false, ""
		}
		return applied, as.Status.Phase
	}
	d.logger.Error(nil, "agentsession status update: retries exhausted", "agentSession", key.Name, "namespace", key.Namespace)
	return false, ""
}

// writeDispatchedStatus records that this replica won the dispatch Lease
// and started (or, for BR-INTERACTIVE-010 deferred-interactive, registered
// but did not yet launch) the investigation. interactive reflects the
// dispatcher's own dispatch-time InvestigationSession-existence check
// (DD-AA-KA-001 Amendment Gap 1) -- never a Spec field, since Spec is
// immutable and cannot hold a trustworthy snapshot of a fact that can
// become true after Create. Never regresses a Status that has already
// advanced past Pending (e.g. a duplicate dispatch attempt racing a
// terminal write). recovered is true only after a confirmed orphan-Lease
// takeover, allowing the new attempt identity to replace the old non-terminal
// SessionID without weakening the normal duplicate-dispatch guard.
func (d *Dispatcher) writeDispatchedStatus(ctx context.Context, key crclient.ObjectKey, sessionID string, interactive, recovered bool) {
	d.updateStatus(ctx, key, func(as *agentsessionv1.AgentSession) bool {
		if isTerminalPhase(as.Status.Phase) {
			return false
		}
		if !recovered && as.Status.Phase != "" && as.Status.Phase != agentsessionv1.AgentSessionPhasePending {
			return false
		}
		as.Status.SessionID = sessionID
		if interactive {
			// BR-INTERACTIVE-010: session registered in pending state,
			// awaiting MCP action=start -- Phase intentionally stays
			// Pending; DispatchedAt is set once investigation actually
			// launches (LaunchDeferredInvestigation), not here.
			as.Status.Phase = agentsessionv1.AgentSessionPhasePending
			as.Status.Interactive = true
			return true
		}
		as.Status.Phase = agentsessionv1.AgentSessionPhaseInvestigating
		now := metav1.Now()
		as.Status.DispatchedAt = &now
		return true
	})
}

// writeFailedStatus records a curated (SI-11), user-facing failure message
// when dispatch itself could not start (e.g. session.Manager capacity
// exhausted) -- distinct from an investigation that started and later
// failed, which writeTerminalStatus handles. reason is a curated,
// machine-readable classification (AgentSessionStatus.Reason, e.g.
// AgentSessionReasonCapacityExceeded) for a dispatch-start failure whose
// cause AA needs to act on differently than a generic one; pass "" when no
// such classification applies.
func (d *Dispatcher) writeFailedStatus(ctx context.Context, key crclient.ObjectKey, curatedMessage, reason string) {
	d.updateStatus(ctx, key, func(as *agentsessionv1.AgentSession) bool {
		if isTerminalPhase(as.Status.Phase) {
			return false
		}
		as.Status.Phase = agentsessionv1.AgentSessionPhaseFailed
		as.Status.Error = curatedMessage
		as.Status.Reason = reason
		now := metav1.Now()
		as.Status.CompletedAt = &now
		return true
	})
}

// cancelReasonClassification maps a TerminalSnapshot's curated cancel cause
// to the machine-readable Status.Reason marker (#2885): the TimesOutAt
// deadline force-cancel gets AgentSessionReasonTimesOutExceeded so AA can
// branch on the marker without string-coupling to the curated SI-11 text.
// Same-package comparison against the shared #2814 constant -- not a
// cross-service contract. Operator-initiated cancels (empty or unclassified
// CancelReason) keep Reason empty.
func cancelReasonClassification(cancelReason string) string {
	if cancelReason == timeoutCancelReason {
		return agentsessionv1.AgentSessionReasonTimesOutExceeded
	}
	return ""
}

// writeTerminalStatus records a session.TerminalSnapshot's outcome
// (DD-AA-KA-001 Amendment Gap 2): status is the already-resolved
// session.Status the hook observed as actually committed --
// StatusCompleted/StatusFailed/StatusCancelled for a genuine terminal
// outcome, or StatusUserDriving for an autonomous InteractiveHold (an
// investigation reached RCA-complete and is holding for a human decision
// via MCP, no acting user yet). This is now the SOLE status-writing path
// for post-dispatch outcomes -- called only from Dispatcher.OnTerminal,
// itself only ever invoked by session.Manager's TerminalHook, which fires
// exactly once for whichever call site actually won the transition
// (investigateFn's own goroutine, or an out-of-band
// CompleteUserDriving/ForceCompleteByRemediationID/CancelInvestigation).
//
// StatusUserDriving intentionally does NOT write a terminal phase here --
// doing so would let AA observe a premature Completed/Result before the
// eventual human decision (select_workflow/complete_no_action) actually
// concludes the session. That final write arrives as a second OnTerminal
// call once CompleteUserDriving/ForceCompleteByRemediationID commits.
//
// #2896 finding 2 (BR-AA-KA-065.11): the (applied, phase) result of the
// underlying updateStatus call is returned so OnTerminal can keep the
// publication pending until it is acknowledged (applied or
// isTerminalPhase(phase)) or superseded, instead of unregistering the
// dispatched entry on a write that never landed.
func (d *Dispatcher) writeTerminalStatus(ctx context.Context, key crclient.ObjectKey, snap session.TerminalSnapshot) (applied bool, phase agentsessionv1.AgentSessionPhase) {
	return d.writeTerminalStatusFenced(ctx, key, snap, nil)
}

// writeTerminalStatusFenced is writeTerminalStatus with the #2922 write-time
// dispatch-Lease fence: the two production callers -- OnTerminal and
// deliverPendingPublication -- each already ran the qualification-time
// checkDispatchLeaseOwnership immediately before; the fence re-establishes
// ownership inside updateStatusFenced's retry loop so a takeover in the
// check→write window no-ops the write (parked, retried, superseded).
// writeTerminalStatus keeps its unfenced 3-arg form for direct unit-cell use
// (#2885 cells seed no dispatch Lease -- an unconditional fence would
// spuriously block them). fence == nil preserves pre-#2922 behavior.
// The StatusUserDriving branch deliberately ignores the fence: an
// interactive hold owns no pending machinery, so a fenced-off write would
// be an unretried drop — see the branch's comment (CodeRabbit PR #2926).
func (d *Dispatcher) writeTerminalStatusFenced(ctx context.Context, key crclient.ObjectKey, snap session.TerminalSnapshot, fence *dispatchLeaseFence) (applied bool, phase agentsessionv1.AgentSessionPhase) {
	status, sessionID := snap.Status, snap.SessionID
	if status == session.StatusUserDriving {
		// Note: a later Cancelled write for the same session (a parked
		// cancellation delivered after this interactive-hold write, per
		// OnTerminal's UserDriving-must-not-clear rule) can leave the CR
		// terminal with Interactive=true still set. Harmless downstream:
		// Phase is the authoritative terminal signal everywhere; Interactive
		// only marks that a human drove at some point.
		//
		// Deliberately UNFENCED (CodeRabbit PR #2926 review): UserDriving is
		// an interactive hold, not terminal publication -- it owns no
		// pending machinery (#2896), so a fenced-off write here would have
		// NO retry path and would drop the interactive marker forever (the
		// hook fires once per winning transition). The qualification check
		// in OnTerminal already skips a confirmed not-owner/unresolvable
		// outcome exactly as pre-#2922; this write is best-effort by design,
		// same as every pre-#2922 UserDriving write.
		return d.updateStatusFenced(ctx, key, nil, func(as *agentsessionv1.AgentSession) bool {
			if isTerminalPhase(as.Status.Phase) {
				return false
			}
			if as.Status.SessionID != "" && as.Status.SessionID != sessionID {
				return false
			}
			as.Status.Interactive = true
			return true
		})
	}

	return d.updateStatusFenced(ctx, key, fence, func(as *agentsessionv1.AgentSession) bool {
		if isTerminalPhase(as.Status.Phase) {
			return false
		}
		if as.Status.SessionID != "" && as.Status.SessionID != sessionID {
			return false
		}
		now := metav1.Now()
		as.Status.CompletedAt = &now
		switch status {
		case session.StatusCancelled:
			as.Status.Phase = agentsessionv1.AgentSessionPhaseCancelled
			// #2814: record WHY the session was force-cancelled whenever a
			// curated cause exists (e.g. the TimesOutAt deadline). Without
			// this, the terminal status lands as a sparse Cancelled with no
			// reason, and postmortems must reconstruct the cause from the
			// owning RR and agent logs (SOC2 CC7.2). Empty CancelReason
			// (operator-initiated cancel) preserves the pre-#2814 sparse
			// status, and #2885 adds the machine-readable Reason marker.
			as.Status.Reason = cancelReasonClassification(snap.CancelReason)
			if snap.CancelReason != "" {
				as.Status.Error = snap.CancelReason
			}
		case session.StatusFailed:
			as.Status.Phase = agentsessionv1.AgentSessionPhaseFailed
			as.Status.Error = curatedFailureMessage(snap.Err)
			as.Status.EvidenceStatus = mapEvidenceStatus(snap.EvidenceStatus)
		default: // session.StatusCompleted
			as.Status.Phase = agentsessionv1.AgentSessionPhaseCompleted
			as.Status.Result = MapInvestigationResultToAgentSessionResult(d.logger, snap.Result, as.Spec.IncidentID)
		}
		if status == session.StatusCancelled {
			as.Status.EvidenceStatus = mapEvidenceStatus(snap.EvidenceStatus)
		}
		return true
	})
}

// curatedFailureMessage returns a user-facing message for Status.Error
// (SI-11: never a raw internal error string -- same curation boundary as
// the rest of AgentSessionResult).
func curatedFailureMessage(err error) string {
	if err == nil {
		return "investigation failed"
	}
	return "investigation failed: " + err.Error()
}
