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

package audit

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
)

// StoreAuditVerified admits an event and verifies THAT event's durable
// write (issue #2844 AC3 write-verification primitive, round-6 findings
// 1 & 2; CodeRabbit #2851 per-event outcome registry).
//
// It closes the false-nil hole of a raw Store+Flush sequence: an event
// quarantined by a CONCURRENT flush (tick or foreign caller) between the
// Store and the Flush leaves the lane drained, so the Flush returns nil —
// and a raw sequence would certify an accepted-loss event as durably
// written. Verification is tracked in a PER-EVENT OUTCOME REGISTRY that is
// independent of the bounded forensic quarantine and consumed by the
// caller (see verificationOutcome):
//
//   - admission rejection is returned as-is (the event was never accepted);
//   - a mixed-outcome flush error (retainedWriteFailureError: a retryable
//     write failure AND a quarantine disclosure) is classified by THIS
//     event's registry outcome: quarantined → ErrQuarantinedDuringFlush
//     (accepted loss); otherwise → an error wrapping ONLY the
//     write-failure cause (sentinel stripped), so callers retry a
//     recoverable event instead of escalating it to terminal accepted-loss
//     (round-7 BLOCKER fix);
//   - a pure ErrQuarantinedDuringFlush disclosure fails the verification
//     ONLY when THIS event's outcome is quarantined (accepted loss,
//     re-emission is futile); a disclosure about OTHER events never fails
//     this event's verification — one poison event cannot wedge every
//     caller's condition (round-6 finding 2). A sentinel-wrapped error from
//     a store that is not *BufferedAuditStore fails closed (no outcome
//     check possible, no blind certification);
//   - a flush that reports success must leave THIS event's outcome
//     "written" — a quarantined outcome fails with ErrQuarantinedDuringFlush,
//     and a missing/in-flight outcome fails closed (never blind-certify);
//   - any other flush failure (retryable outage, ctx cancellation) is
//     returned as-is.
//
// For stores other than *BufferedAuditStore the check degrades to the raw
// Store+Flush sequence.
//
// BR-AUDIT-005 / ADR-032 (nil == durably written), SOC2 CC7.2, FedRAMP AU-9.
//
// CodeRabbit #2851 (comment 4932130459): each verification call uses a
// SHALLOW COPY of the caller's event as its registry identity, so two
// concurrent calls passing the same event pointer cannot clobber each
// other's outcome registration. The copy is what gets stored, written, and
// quarantined — pointer matching through the writer stays consistent. The
// nil guard is non-buffered defense (adapter implementations may
// dereference); the buffered path already tolerated nil safely.
func StoreAuditVerified(ctx context.Context, store AuditStore, event *ogenclient.AuditEventRequest) error {
	if store == nil {
		return fmt.Errorf("audit store is nil: cannot verify event write")
	}
	if event == nil {
		return fmt.Errorf("audit event is nil: cannot verify event write")
	}
	// Call-local identity (CodeRabbit #2851, 4932130459): a shallow copy is
	// safe — AuditEventRequest is all value/Opt fields plus one interface
	// field, no mutexes (oas_schemas_gen.go).
	local := *event
	buffered, isBuffered := store.(*BufferedAuditStore)
	if isBuffered {
		buffered.beginVerification(&local)
		defer buffered.endVerification(&local)
	}
	if err := store.StoreAudit(ctx, &local); err != nil {
		return err
	}
	if err := store.Flush(ctx); err != nil {
		return classifyFlushError(store, &local, err)
	}
	if isBuffered {
		return buffered.verifyOutcomeAfterFlush(&local)
	}
	return nil
}

// verifyOutcomeAfterFlush is the composed false-nil guard extracted from
// StoreAuditVerified (CodeRabbit #2851, plan item C8): a flush that reported
// SUCCESS must leave a positive durable-write outcome for THIS event —
// a quarantined outcome (concurrent tick/foreign flush, round-6 finding 1)
// fails with ErrQuarantinedDuringFlush, and a missing/in-flight outcome
// fails closed (never blind-certify).
func (s *BufferedAuditStore) verifyOutcomeAfterFlush(event *ogenclient.AuditEventRequest) error {
	outcome, tracked := s.verificationOutcomeOf(event)
	if tracked && outcome == verificationQuarantined {
		return fmt.Errorf("%w: event quarantined by a concurrent flush before verification", ErrQuarantinedDuringFlush)
	}
	if !tracked || outcome != verificationWritten {
		return fmt.Errorf("verify audit write: event outcome inconclusive after successful flush")
	}
	return nil
}

// classifyFlushError turns a failed verification flush into this event's
// verification verdict (issue #2844 round-6/round-7 classification):
//
//   - mixed outcome (retainedWriteFailureError): THIS event quarantined →
//     accepted-loss sentinel error; otherwise → the write-failure cause
//     with the sentinel STRIPPED, so callers retry a recoverable event
//     instead of escalating it to terminal accepted-loss (round-7 BLOCKER);
//   - pure sentinel disclosure: THIS event quarantined → sentinel error;
//     otherwise → nil (foreign losses never fail this event's
//     verification, round-6 finding 2). A sentinel from a store that is not
//     *BufferedAuditStore fails closed — no membership check, no blind
//     certification (round-7 finding 3);
//   - any other flush failure is returned as-is (retryable/ctx).
func classifyFlushError(store AuditStore, event *ogenclient.AuditEventRequest, err error) error {
	var retained *retainedWriteFailureError
	if errors.As(err, &retained) {
		buffered, isBuffered := store.(*BufferedAuditStore)
		if !isBuffered {
			// Fail closed (round-8 finding 1), mirroring the pure-sentinel
			// branch: this store's quarantine cannot be membership-checked,
			// so keep the sentinel reachable — callers escalate rather than
			// blind-certify or misclassify an own-quarantine as retryable.
			return fmt.Errorf("verify audit write: %w", err)
		}
		if buffered.verificationOutcomeIsQuarantined(event) {
			return fmt.Errorf("%w: event quarantined after non-retryable DataStorage rejection (accepted loss)",
				ErrQuarantinedDuringFlush)
		}
		// CodeRabbit #2851 (4929851044): honor a WRITTEN target outcome in
		// the mixed branch too — bisection may have durably written THIS
		// event before a foreign event's 503 retained the suffix; returning
		// the foreign failure would leave the caller's transition-audit
		// condition pending for an already-persisted event (mirror of the
		// plain-error branch below).
		if outcome, tracked := buffered.verificationOutcomeOf(event); tracked && outcome == verificationWritten {
			return nil
		}
		return fmt.Errorf("verify audit write: %w", retained.cause)
	}
	if errors.Is(err, ErrQuarantinedDuringFlush) {
		buffered, ok := store.(*BufferedAuditStore)
		if !ok {
			return fmt.Errorf("verify audit write: %w", err)
		}
		if buffered.verificationOutcomeIsQuarantined(event) {
			return fmt.Errorf("%w: event quarantined after non-retryable DataStorage rejection (accepted loss)",
				ErrQuarantinedDuringFlush)
		}
		// Only OTHER events were quarantined; everything else in that flush
		// — including this event — is durably written: verified.
		return nil
	}
	// CodeRabbit #2851 (4923531903): a plain retryable/ctx failure must not
	// mask THIS event's already-decided outcome. Mirror-case decision: an
	// outcome of "written" (durably written by a concurrent flush; this
	// failure concerns other events) verifies — a futile re-emission of a
	// deterministic-ID event risks a 409 quarantine of an already-persisted
	// event. Quarantined → sentinel; missing/in-flight → the error as-is
	// (retryable).
	if buffered, ok := store.(*BufferedAuditStore); ok {
		if buffered.verificationOutcomeIsQuarantined(event) {
			return fmt.Errorf("%w: event quarantined after non-retryable DataStorage rejection (accepted loss)",
				ErrQuarantinedDuringFlush)
		}
		if outcome, tracked := buffered.verificationOutcomeOf(event); tracked && outcome == verificationWritten {
			return nil
		}
	}
	return err
}

// verificationOutcome is the per-event write-verification state tracked by
// the registry (CodeRabbit #2851): INFLIGHT from admission, WRITTEN on a
// durable batch write, QUARANTINED on eviction into the forensic
// quarantine.
//
// The registry is deliberately independent of the bounded forensic
// quarantine: only events admitted via StoreAuditVerified are tracked, and
// only until their caller consumes the verdict. Therefore (a) forensic
// eviction (cap overflow) can never make a rejected event appear written,
// and (b) historical quarantines of a deterministic-ID re-emission (WFE
// re-emits) never affect the CURRENT admission's verification. Historical
// quarantines remain observable via the quarantine log,
// audit_events_quarantined_total, and Close()'s disclosure.
type verificationOutcome int32

const (
	verificationInFlight verificationOutcome = iota
	verificationWritten
	verificationQuarantined
)

// beginVerification registers an event as in-flight for StoreAuditVerified.
func (s *BufferedAuditStore) beginVerification(event *ogenclient.AuditEventRequest) {
	s.verificationMu.Lock()
	defer s.verificationMu.Unlock()
	if s.verification == nil {
		s.verification = make(map[*ogenclient.AuditEventRequest]verificationOutcome)
	}
	if _, tracked := s.verification[event]; !tracked {
		atomic.AddInt64(&s.verificationActive, 1)
	}
	s.verification[event] = verificationInFlight
}

// endVerification consumes the event's tracked outcome (the caller got its
// verdict); historical entries therefore never affect future admissions.
func (s *BufferedAuditStore) endVerification(event *ogenclient.AuditEventRequest) {
	s.verificationMu.Lock()
	defer s.verificationMu.Unlock()
	if _, tracked := s.verification[event]; tracked {
		delete(s.verification, event)
		atomic.AddInt64(&s.verificationActive, -1)
	}
}

// verificationOutcomeOf reports the event's current tracked outcome, if any.
func (s *BufferedAuditStore) verificationOutcomeOf(event *ogenclient.AuditEventRequest) (verificationOutcome, bool) {
	s.verificationMu.Lock()
	defer s.verificationMu.Unlock()
	outcome, tracked := s.verification[event]
	return outcome, tracked
}

// verificationOutcomeIsQuarantined reports whether the event's tracked
// outcome is a quarantine rejection (CodeRabbit #2851: registry-based, so
// forensic-quarantine eviction cannot mask it).
func (s *BufferedAuditStore) verificationOutcomeIsQuarantined(event *ogenclient.AuditEventRequest) bool {
	outcome, tracked := s.verificationOutcomeOf(event)
	return tracked && outcome == verificationQuarantined
}

// markVerificationWritten records a durable write for any tracked events in
// the chunk (no-op when no verification is in flight).
func (s *BufferedAuditStore) markVerificationWritten(events []*ogenclient.AuditEventRequest) {
	if atomic.LoadInt64(&s.verificationActive) == 0 {
		return
	}
	s.verificationMu.Lock()
	defer s.verificationMu.Unlock()
	for _, e := range events {
		if _, tracked := s.verification[e]; tracked {
			s.verification[e] = verificationWritten
		}
	}
}

// markVerificationQuarantined records the accepted-loss outcome for any
// tracked events in a quarantined chunk (no-op when no verification is in
// flight).
func (s *BufferedAuditStore) markVerificationQuarantined(events []*ogenclient.AuditEventRequest) {
	if atomic.LoadInt64(&s.verificationActive) == 0 {
		return
	}
	s.verificationMu.Lock()
	defer s.verificationMu.Unlock()
	for _, e := range events {
		if _, tracked := s.verification[e]; tracked {
			s.verification[e] = verificationQuarantined
		}
	}
}
