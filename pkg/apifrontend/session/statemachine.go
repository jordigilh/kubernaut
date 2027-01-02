package session

import (
	"context"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	k8sretry "k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/jordigilh/kubernaut/api/investigationsession/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
)

// degradedTransition carries what recordDegradedTransition needs to
// recover a phase transition whose status write committed but whose label
// update or retry failed.
type degradedTransition struct {
	reader        client.Reader
	nn            types.NamespacedName
	crdName       string
	sessionID     string
	committedFrom v1alpha1.SessionPhase
	to            v1alpha1.SessionPhase
	userID        string
	causeErr      error
	// verifyCommit marks an ambiguous status-write failure: the recovery
	// must verify the committed phase before acting.
	verifyCommit bool
}

// recordUnresolvedTransition handles a transient verification failure in
// the ambiguous-commit recovery. The gauge move and audit are recorded
// IMMEDIATELY (both terminal and non-terminal targets): the value-checked
// moveSessionGauge makes a caller's retry a no-op when the entry already
// holds the target (the write landed), and the entry-holds-committed-from
// check makes the move safe when it doesn't (a concurrent lifecycle event
// or Delete already moved the entry). Deferring was tried and rejected:
// the value-check prevents the deferred reconciliation from ever firing
// (the entry holds committedFrom while the CRD holds the target —
// mismatch), leaving the gauge permanently wrong (CodeRabbit OCR gate).
// The label is repaired from the CRD's CURRENT status phase (ocr-gate
// round-14: the 3-arg updatePhaseLabel reads the live CRD, not d.to — in
// the unresolved path the commit was never verified, so the CRD may hold
// a phase other than d.to, and the live read is the safer repair source)
// for terminal targets (no next transition exists) and skipped for
// non-terminal targets (the next transition repairs it).
func (s *CRDSessionService) recordUnresolvedTransition(ctx context.Context, d degradedTransition, verifyErr error) {
	s.logger.Error(d.causeErr, "ambiguous phase-update failure could not be verified; gauge and audit recorded with unresolved marker",
		"session_id", d.sessionID,
		"to", d.to,
		"verify_error", verifyErr.Error(),
		"terminal", IsTerminal(d.to),
	)
	// Reconcile before the move (ocr-gate round-16): the tracked entry may
	// have diverged from the committed phase (an earlier unresolved
	// optimistic move left sessionPhases holding a phase the status write
	// never landed). moveSessionGauge silently no-ops when entry != from,
	// stranding the count — the same divergence the success paths' pre-move
	// reconcileGaugePhase prevents (r5027845941). The committed baseline
	// here is d.committedFrom: the commit was verified to have landed.
	s.reconcileGaugePhase(d.crdName, d.committedFrom)
	s.moveSessionGauge(d.crdName, d.committedFrom, d.to)
	// #2994 (DD owner decision #2): session_id carries the CRD name so
	// the degraded phase record joins the created/deleted trail (CC7.2).
	s.emitAudit(ctx, audit.EventSessionPhaseChanged, d.userID, map[string]string{
		"session_id": d.crdName,
		"from_phase": string(d.committedFrom),
		"to_phase":   string(d.to),
		"degraded":   "unresolved",
	})
	if IsTerminal(d.to) {
		s.emitSessionCompletedAudit(ctx, d.nn, d.crdName, d.userID, d.to)
		// Terminal targets have no next transition to repair the label.
		// Conflict-retried on its own read+update pair (CodeRabbit
		// round-5): a metadata conflict from another writer must not
		// leave an already-stale label unrepaired.
		if err := k8sretry.RetryOnConflict(k8sretry.DefaultRetry, func() error {
			return s.updatePhaseLabel(ctx, d.reader, d.nn)
		}); err != nil {
			s.logger.Error(err, "unresolved-terminal phase-label repair failed (status write remains authoritative)",
				"session_id", d.sessionID,
				"to", d.to,
			)
		}
	}
}

// recordDegradedTransition handles a phase transition whose status write
// committed but whose label update or retry failed. The phase change is
// live in the API server, so the gauge move, the audit trail, and a
// best-effort label repair must still run or the count leaks and the
// transition leaves no AU-12 record (OCR round-4) — a caller retry cannot
// recover (ValidateTransition(to, to) rejects the re-run).
//
// The failure may itself be ctx cancellation/deadline expiry, so this
// best-effort recovery runs on a cancellation-stripped, deadline-BOUNDED
// context (WithoutCancel + WithTimeout): the recovery and audit emissions
// survive the expired ctx, while a bounded timeout keeps an unreachable
// API server from blocking the caller's error return indefinitely.
//
// The gauge move is guarded by the registry lock and the entry-holds-
// commit-from check (no verification API read: a verification Get cannot
// gate a subsequent locked move without a TOCTOU window, and the entry
// check alone is race-safe). A concurrent Delete or a superseding
// transition that already moved the entry makes the move a no-op; the
// AUDIT records unconditionally (the transition was live in the API
// server). An ambiguous commit (d.verifyCommit) verifies the phase first
// and skips recovery entirely when the write is confirmed not-landed.
func (s *CRDSessionService) recordDegradedTransition(ctx context.Context, d degradedTransition) {
	bestEffortCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), degradedTransitionTimeout)
	defer cancel()

	if d.verifyCommit {
		var crd v1alpha1.InvestigationSession
		getErr := d.reader.Get(bestEffortCtx, d.nn, &crd)
		if getErr == nil && crd.Status.Phase != d.to {
			s.logger.Error(d.causeErr, "ambiguous phase-update failure verified as NOT committed; no recovery needed",
				"session_id", d.sessionID,
				"to", d.to,
			)
			return
		}
		if getErr != nil {
			if apierrors.IsNotFound(getErr) {
				// NotFound is DEFINITIVE, not transient: the CRD is gone
				// (concurrent Delete or retention wipe), so the status
				// write cannot have landed. Same handling as the
				// confirmed-not-committed path (CodeRabbit OCR gate).
				s.logger.Error(d.causeErr, "ambiguous phase-update failure verified as NOT committed (CRD deleted); no recovery needed",
					"session_id", d.sessionID,
					"to", d.to,
				)
				return
			}
			s.recordUnresolvedTransition(bestEffortCtx, d, getErr)
			return
		}
		// Verification CONFIRMED the commit: proceed with the full
		// recovery (the label target is d.to — the verification Get
		// confirmed crd.Status.Phase == d.to).
	}

	// Best-effort label repair. On the verified path, the verification
	// Get confirmed crd.Status.Phase == d.to, so the label target IS d.to
	// (labelPhase is always equal — the earlier re-read was dead code).
	// Conflict-retried on its own read+update pair (CodeRabbit round-5):
	// the attemptPhaseTransition retry does not cover this call, so a
	// conflict from another metadata writer must be retried here or an
	// already-stale label stays unrepaired.
	// A failure only logs; the status write (the authoritative record)
	// already committed.
	if err := k8sretry.RetryOnConflict(k8sretry.DefaultRetry, func() error {
		return s.updatePhaseLabel(bestEffortCtx, d.reader, d.nn)
	}); err != nil {
		s.logger.Error(err, "degraded phase-label repair failed (status write remains authoritative)",
			"session_id", d.sessionID,
			"to", d.to,
		)
	}

	// The gauge move is the single take-once helper (ocr-gate round-13):
	// moveSessionGauge guards on entry == committedFrom under mu, so any
	// concurrent Delete or superseding transition that already moved the
	// entry makes this a no-op (no TOCTOU — this site holds no registry
	// lock, so the helper's own mu acquisition is the same critical
	// section the inline body had). The AUDIT records unconditionally
	// when recovery runs — the transition was live in the API server.
	// Reconcile before the move (ocr-gate round-16): the tracked entry may
	// have diverged from the committed phase (an earlier unresolved
	// optimistic move left sessionPhases holding a phase the status write
	// never landed) — moveSessionGauge then silently no-ops and strands the
	// count, the same divergence the success paths' pre-move
	// reconcileGaugePhase prevents (r5027845941). The committed baseline is
	// d.committedFrom (the commit was confirmed live).
	s.reconcileGaugePhase(d.crdName, d.committedFrom)
	s.moveSessionGauge(d.crdName, d.committedFrom, d.to)
	s.logger.Error(d.causeErr, "session phase update committed but did not complete cleanly; gauge and audit recorded from the committed transition",
		"session_id", d.sessionID,
		"from", d.committedFrom,
		"to", d.to,
	)
	// #2994 (DD owner decision #2): session_id carries the CRD name so
	// the degraded phase record joins the created/deleted trail (CC7.2).
	s.emitAudit(bestEffortCtx, audit.EventSessionPhaseChanged, d.userID, map[string]string{
		"session_id": d.crdName,
		"from_phase": string(d.committedFrom),
		"to_phase":   string(d.to),
		"degraded":   "true",
	})
	if IsTerminal(d.to) {
		s.emitSessionCompletedAudit(bestEffortCtx, d.nn, d.crdName, d.userID, d.to)
	}
}

// degradedTransitionTimeout bounds the best-effort recovery work in
// recordDegradedTransition: long enough for one label write and the audit
// emissions, short enough that an unreachable API server cannot park the
// caller's error return.
const degradedTransitionTimeout = 10 * time.Second

// validTransitions defines the allowed phase transitions for an InvestigationSession.
// Terminal phases (Completed, Cancelled, Failed) have no outgoing edges.
var validTransitions = map[v1alpha1.SessionPhase][]v1alpha1.SessionPhase{
	v1alpha1.SessionPhaseActive: {
		v1alpha1.SessionPhaseCompleted,
		v1alpha1.SessionPhaseCancelled,
		v1alpha1.SessionPhaseFailed,
		v1alpha1.SessionPhaseDisconnected,
	},
	v1alpha1.SessionPhaseDisconnected: {
		v1alpha1.SessionPhaseActive,
		v1alpha1.SessionPhaseCancelled,
		v1alpha1.SessionPhaseFailed,
	},
}

// terminalPhases are phases with no outgoing transitions.
var terminalPhases = map[v1alpha1.SessionPhase]bool{
	v1alpha1.SessionPhaseCompleted: true,
	v1alpha1.SessionPhaseCancelled: true,
	v1alpha1.SessionPhaseFailed:    true,
}

// ValidateTransition checks whether the transition from -> to is allowed
// by the InvestigationSession state machine. Returns an error for invalid
// transitions including self-transitions and transitions from terminal states.
func ValidateTransition(from, to v1alpha1.SessionPhase) error {
	allowed, ok := validTransitions[from]
	if !ok {
		return fmt.Errorf("no transitions from terminal phase %q", from)
	}
	for _, a := range allowed {
		if a == to {
			return nil
		}
	}
	return fmt.Errorf("invalid transition %q -> %q", from, to)
}

// IsTerminal returns true if the phase is a terminal (no further transitions).
func IsTerminal(phase v1alpha1.SessionPhase) bool {
	return terminalPhases[phase]
}

// maxPhaseMessageLen caps the length of status.message to prevent PII leakage
// into etcd. Callers MUST pass operator-defined static strings only; user input
// must never be passed as the message parameter (see ADR-017).
const maxPhaseMessageLen = 256

// transitionAttempt carries the per-UpdatePhase mutable attempt state the
// retry closure and the degraded recovery share (OCR round-4).
type transitionAttempt struct {
	from           v1alpha1.SessionPhase
	committedFrom  v1alpha1.SessionPhase
	lastLabelErr   error
	lastWriteErr   error
	committed      bool
	committedAmbig bool
}

// UpdatePhase transitions the InvestigationSession CRD to a new phase,
// validating the transition and setting appropriate timestamps.
//
// The message parameter MUST be an operator-defined static string describing
// the reason for the transition (e.g. "investigation complete", "user cancelled").
// It MUST NOT contain user-originated content or PII. The message is truncated
// to maxPhaseMessageLen (256 chars) as a defense-in-depth measure per ADR-017.
//
// The userID parameter is included in the audit event for traceability (AU-12).
// Pass an empty string for system-initiated transitions (e.g. TTL expiry).
func (s *CRDSessionService) UpdatePhase(ctx context.Context, sessionID string, to v1alpha1.SessionPhase, message, userID string) error {
	if len(message) > maxPhaseMessageLen {
		message = message[:maxPhaseMessageLen]
	}
	s.mu.RLock()
	crdName, ok := s.crdIndex[sessionID]
	s.mu.RUnlock()
	if !ok {
		crdName = sessionID
	}

	nn := types.NamespacedName{Name: crdName, Namespace: s.namespace}
	reader := s.getReader()

	// Serialize this session's commit + gauge effects (CodeRabbit
	// r5027208770): the per-CRD lock spans the whole attempt-commit-gauge
	// sequence, so a concurrent transition on the same session cannot
	// commit between this transition's commit and its gauge move (the
	// out-of-order-callback race that stranded the gauge at an
	// intermediate phase while the CRD held the final one).
	unlockTransitions := s.lockSessionTransitions(crdName)
	defer unlockTransitions()

	att := &transitionAttempt{}
	err := k8sretry.RetryOnConflict(k8sretry.DefaultRetry, func() error {
		return s.attemptPhaseTransition(ctx, reader, nn, to, message, att)
	})
	if err != nil {
		if att.committed || att.committedAmbig {
			// The status write committed (or may have committed on an
			// ambiguous transport failure): the phase change is possibly
			// live in the API server, so the gauge move AND the audit
			// trail must still run or the count leaks and the transition
			// leaves no AU-12 record (OCR round-4) — a caller retry cannot
			// recover the audit (ValidateTransition(to, to) rejects the
			// re-run). The ambiguous case verifies the committed phase
			// before acting; the gauge move is always guarded by the
			// registry entry.
			s.recordDegradedTransition(ctx, degradedTransition{
				reader:        reader,
				nn:            nn,
				crdName:       crdName,
				sessionID:     sessionID,
				committedFrom: att.committedFrom,
				to:            to,
				userID:        userID,
				causeErr:      err,
				verifyCommit:  att.committedAmbig && !att.committed,
			})
		}
		return err
	}

	s.logger.Info("session phase updated",
		"session_id", sessionID,
		"from", att.from,
		"to", to,
	)
	// #2994 (DD owner decision #2): session_id carries the CRD name
	// everywhere — the ADK session UUID is a different identity and left
	// reconstruction unable to join the trail to the CRD.
	s.emitAudit(ctx, audit.EventSessionPhaseChanged, userID, map[string]string{
		"session_id": crdName,
		"from_phase": string(att.from),
		"to_phase":   string(to),
	})

	if IsTerminal(to) {
		s.emitSessionCompletedAudit(ctx, nn, crdName, userID, to)
	}

	// Test-only seam (OWNER-015): fired between the successful commit and
	// the gauge move so the interleaving test can pause this transition
	// exactly where the out-of-order-callback bug lived. Nil in production.
	// Read under mu (OCR round-7: the test may clear the hook while
	// transitions are in flight); invoked OUTSIDE the registry lock, still
	// INSIDE the per-CRD phase lock (the serialization the test pins).
	s.mu.RLock()
	commitHook := s.phaseCommitHook
	s.mu.RUnlock()
	if commitHook != nil {
		commitHook()
	}

	// Reconcile a diverged tracked phase before the move (r5027845941):
	// an unresolved optimistic move may have left the entry at a phase the
	// CRD never committed; adopting the committed phase first lets the
	// move apply from the true baseline instead of silently skipping.
	s.reconcileGaugePhase(crdName, att.from)
	s.moveSessionGauge(crdName, att.from, to)

	// Terminal transitions deliberately KEEP the crdIndex entry (and the
	// crdMaterialized marker): the entry is the deletion watcher that
	// makes PruneTerminalEntries' not-found branch — the
	// retention-deletion event — reachable for sessions that went
	// terminal through this path (#2908 r5018750457 enforcement;
	// DD-AF-024 ruling 2). Growth is bounded by the retention window:
	// the sweep drops the entry when the TTL reconciler deletes the CRD.
	return nil
}

// attemptPhaseTransition performs ONE retry attempt of a phase transition:
// re-read, validate, commit the status write, then update the phase
// label. att carries the mutable state the degraded recovery relies on:
// att.committedFrom captures the pre-commit phase AT COMMIT TIME (a retry
// re-read overwrites att.from with the already-committed phase), and
// att.lastLabelErr preserves the label-update conflict as the retry's
// terminal cause (a re-run would otherwise surface a misleading
// ValidateTransition(to, to) error). A non-conflict status-write failure
// marks att.committedAmbig: the write may have committed server-side, and
// the degraded recovery must never skip the AU-12 record on a
// possibly-live transition (OCR round-4).
func (s *CRDSessionService) attemptPhaseTransition(
	ctx context.Context,
	reader client.Reader,
	nn types.NamespacedName,
	to v1alpha1.SessionPhase,
	message string,
	att *transitionAttempt,
) error {
	var crd v1alpha1.InvestigationSession
	if err := reader.Get(ctx, nn, &crd); err != nil {
		return fmt.Errorf("get session for phase update: %w", err)
	}

	att.from = crd.Status.Phase
	if att.from == to && (att.committed || att.committedAmbig) {
		// A retry after a COMMITTED (or possibly-committed) write
		// re-reads the committed phase: the transition is already live —
		// stop retrying with the real cause instead of a misleading
		// ValidateTransition(to, to) error (OCR round-4). The degraded
		// recovery handles the gauge/audit. The terminal error is
		// intentionally NOT wrapped with %w: a conflict-typed error
		// must lose its conflict identity so RetryOnConflict stops
		// instead of cycling through every remaining retry on an
		// already-committed transition.
		terminalErr := att.lastLabelErr
		if terminalErr == nil {
			terminalErr = att.lastWriteErr
		}
		//nolint:errorlint // see above
		return fmt.Errorf("phase update failed after committed transition: %v", terminalErr)
	}
	if err := ValidateTransition(att.from, to); err != nil {
		return fmt.Errorf("phase transition: %w", err)
	}

	applyPhaseStatus(&crd, att.from, to, message)
	if err := s.client.Status().Update(ctx, &crd); err != nil {
		if apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) {
			return err // retryable: re-read + revalidate
		}
		// Definitive server-side rejections (NotFound, BadRequest,
		// Invalid) are NOT ambiguous: the write categorically did not
		// commit (OCR round-4).
		if apierrors.IsNotFound(err) || apierrors.IsBadRequest(err) || apierrors.IsInvalid(err) {
			return err
		}
		// Ambiguous transport failure (e.g. timeout after the request
		// reached the server): the write may have committed (OCR
		// round-4).
		att.committedAmbig = true
		att.committedFrom = att.from
		att.lastWriteErr = err
		return err
	}
	att.committed = true
	att.committedFrom = att.from

	att.lastLabelErr = s.updatePhaseLabel(ctx, reader, nn)
	return att.lastLabelErr
}

// applyPhaseStatus sets crd.Status.Phase/Message and the phase-specific
// timestamp/connection-state fields for the from->to transition.
func applyPhaseStatus(crd *v1alpha1.InvestigationSession, from, to v1alpha1.SessionPhase, message string) {
	now := metav1.Now()
	crd.Status.Phase = to
	crd.Status.Message = message

	switch {
	case IsTerminal(to):
		crd.Status.CompletedAt = &now
	case to == v1alpha1.SessionPhaseDisconnected:
		crd.Status.DisconnectedAt = &now
		crd.Status.ConnectionState = v1alpha1.ConnectionStateDisconnected
	case from == v1alpha1.SessionPhaseDisconnected && to == v1alpha1.SessionPhaseActive:
		crd.Status.ReconnectedAt = &now
		crd.Status.ConnectionState = v1alpha1.ConnectionStateConnected
	}
}

// updatePhaseLabel re-reads the CRD and updates its phase label. A separate
// Update is required because the status subresource split means the earlier
// Status().Update call does not persist label changes.
// updatePhaseLabel repairs the phase label from the CURRENT status phase
// on the object it reads — not from a caller-supplied target. A concurrent
// transition may have moved the status past the original target (e.g.
// Disconnected→Failed while this recovery runs); the label must match the
// authoritative status, and resource-version conflict handling on the
// Update prevents committing a stale repair after a further concurrent
// change (CodeRabbit round-5, r5024911358).
func (s *CRDSessionService) updatePhaseLabel(ctx context.Context, reader client.Reader, nn types.NamespacedName) error {
	var crd v1alpha1.InvestigationSession
	if err := reader.Get(ctx, nn, &crd); err != nil {
		return fmt.Errorf("re-read session for label update: %w", err)
	}
	if crd.Labels == nil {
		crd.Labels = make(map[string]string)
	}
	crd.Labels[LabelPhase] = string(crd.Status.Phase)
	return s.client.Update(ctx, &crd)
}

// emitSessionCompletedAudit emits the EventSessionCompleted audit event for
// a terminal phase transition, including total investigation duration when
// the CRD's creation timestamp is available. crdName is the InvestigationSession
// CRD name: per DD owner decision #2 (#2994) it is the audit session_id, so
// the completed record joins the created/deleted trail (SOC2 CC7.2).
func (s *CRDSessionService) emitSessionCompletedAudit(ctx context.Context, nn types.NamespacedName, crdName, userID string, to v1alpha1.SessionPhase) {
	detail := map[string]string{
		"session_id":     crdName,
		"terminal_phase": string(to),
	}
	var crdForDuration v1alpha1.InvestigationSession
	if err := s.getReader().Get(ctx, nn, &crdForDuration); err == nil {
		created := crdForDuration.CreationTimestamp.Time
		if !created.IsZero() {
			detail["total_duration_ms"] = fmt.Sprintf("%d", time.Since(created).Milliseconds())
		}
	}
	s.emitAudit(ctx, audit.EventSessionCompleted, userID, detail)
}
