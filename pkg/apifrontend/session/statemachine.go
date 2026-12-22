package session

import (
	"context"
	"fmt"
	"time"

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
// server).
func (s *CRDSessionService) recordDegradedTransition(ctx context.Context, d degradedTransition) {
	bestEffortCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), degradedTransitionTimeout)
	defer cancel()

	// Best-effort label repair: updatePhaseLabel is idempotent (it
	// re-applies the target phase label), and a caller retry cannot
	// recover it (ValidateTransition(to, to) rejects the re-run). A
	// failure only logs — the status write (the authoritative record)
	// already committed.
	if err := s.updatePhaseLabel(bestEffortCtx, d.reader, d.nn, d.to); err != nil {
		s.logger.Error(err, "degraded phase-label repair failed (status write remains authoritative)",
			"session_id", d.sessionID,
			"to", d.to,
		)
	}

	s.mu.Lock()
	if phase, counted := s.sessionPhases[d.crdName]; counted && phase == d.committedFrom {
		s.sessionPhases[d.crdName] = d.to
		s.decSessionGauge(string(d.committedFrom))
		s.incSessionGauge(string(d.to))
	}
	s.mu.Unlock()
	s.logger.Error(d.causeErr, "session phase update committed but did not complete cleanly; gauge and audit recorded from the committed transition",
		"session_id", d.sessionID,
		"from", d.committedFrom,
		"to", d.to,
	)
	s.emitAudit(bestEffortCtx, audit.EventSessionPhaseChanged, d.userID, map[string]string{
		"session_id": d.sessionID,
		"from_phase": string(d.committedFrom),
		"to_phase":   string(d.to),
		"degraded":   "true",
	})
	if IsTerminal(d.to) {
		s.emitSessionCompletedAudit(bestEffortCtx, d.nn, d.sessionID, d.userID, d.to)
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

	var from v1alpha1.SessionPhase
	// committedFrom captures the pre-commit phase AT COMMIT TIME: a retry
	// attempt re-reads and overwrites `from` with the already-committed
	// phase, so the error-path gauge move below must not trust the final
	// `from` value (OCR round-4).
	var committedFrom v1alpha1.SessionPhase
	committed := false
	err := k8sretry.RetryOnConflict(k8sretry.DefaultRetry, func() error {
		var crd v1alpha1.InvestigationSession
		if err := reader.Get(ctx, nn, &crd); err != nil {
			return fmt.Errorf("get session for phase update: %w", err)
		}

		from = crd.Status.Phase
		if err := ValidateTransition(from, to); err != nil {
			return fmt.Errorf("phase transition: %w", err)
		}

		applyPhaseStatus(&crd, from, to, message)
		if err := s.client.Status().Update(ctx, &crd); err != nil {
			return err
		}
		committed = true
		committedFrom = from

		return s.updatePhaseLabel(ctx, reader, nn, to)
	})
	if err != nil {
		if committed {
			// The status write committed but the label update or a retry
			// failed: the phase change is live in the API server, so the
			// gauge move AND the audit trail must still run or the count
			// leaks and the committed transition leaves no AU-12 record
			// (OCR round-4) — a caller retry cannot recover the audit
			// (ValidateTransition(to, to) rejects the re-run).
			s.recordDegradedTransition(ctx, degradedTransition{
				reader:        reader,
				nn:            nn,
				crdName:       crdName,
				sessionID:     sessionID,
				committedFrom: committedFrom,
				to:            to,
				userID:        userID,
				causeErr:      err,
			})
		}
		return err
	}

	s.logger.Info("session phase updated",
		"session_id", sessionID,
		"from", from,
		"to", to,
	)
	s.emitAudit(ctx, audit.EventSessionPhaseChanged, userID, map[string]string{
		"session_id": sessionID,
		"from_phase": string(from),
		"to_phase":   string(to),
	})

	if IsTerminal(to) {
		s.emitSessionCompletedAudit(ctx, nn, sessionID, userID, to)
	}

	// Gauge move + phase tracking via the take-once helper: only a
	// session this process counted (the sessionPhases entry exists)
	// participates — see moveSessionGauge.
	s.moveSessionGauge(crdName, from, to)

	// Terminal transitions deliberately KEEP the crdIndex entry (and the
	// crdMaterialized marker): the entry is the deletion watcher that
	// makes PruneTerminalEntries' not-found branch — the
	// retention-deletion event — reachable for sessions that went
	// terminal through this path (#2908 r5018750457 enforcement;
	// DD-AF-024 ruling 2). Growth is bounded by the retention window:
	// the sweep drops the entry when the TTL reconciler deletes the CRD.
	return nil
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
func (s *CRDSessionService) updatePhaseLabel(ctx context.Context, reader client.Reader, nn types.NamespacedName, to v1alpha1.SessionPhase) error {
	var crd v1alpha1.InvestigationSession
	if err := reader.Get(ctx, nn, &crd); err != nil {
		return fmt.Errorf("re-read session for label update: %w", err)
	}
	if crd.Labels == nil {
		crd.Labels = make(map[string]string)
	}
	crd.Labels[LabelPhase] = string(to)
	return s.client.Update(ctx, &crd)
}

// emitSessionCompletedAudit emits the EventSessionCompleted audit event for
// a terminal phase transition, including total investigation duration when
// the CRD's creation timestamp is available.
func (s *CRDSessionService) emitSessionCompletedAudit(ctx context.Context, nn types.NamespacedName, sessionID, userID string, to v1alpha1.SessionPhase) {
	detail := map[string]string{
		"session_id":     sessionID,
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
