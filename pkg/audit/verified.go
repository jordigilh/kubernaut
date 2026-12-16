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
//     (round-7 BLOCKER fix). A never-admitted tracked identity
//     (transforming wrapper, issue #2861) fails closed with the WHOLE
//     mixed error;
//   - a pure ErrQuarantinedDuringFlush disclosure fails the verification
//     ONLY when THIS event's outcome is quarantined (accepted loss,
//     re-emission is futile); a disclosure about OTHER events never fails
//     this event's verification — one poison event cannot wedge every
//     caller's condition (round-6 finding 2). A sentinel-wrapped error with
//     no reachable registry (foreign store or seam-less wrapper) fails
//     closed, as does a never-admitted tracked identity (transforming
//     wrapper — issue #2861): no outcome check possible, no blind
//     certification;
//   - a flush that reports success must leave THIS event's outcome
//     "written" — a quarantined outcome fails with ErrQuarantinedDuringFlush,
//     and a missing/admitted-but-unresolved outcome fails closed (never
//     blind-certify);
//   - any other flush failure (retryable outage, ctx cancellation) is
//     returned as-is.
//
// Wrapper handling (issue #2861): stores that WRAP a *BufferedAuditStore
// and implement VerificationStoreResolver are unwrapped (recursively,
// depth-bounded) so verification reaches the inner store's registry instead
// of silently degrading to the raw sequence. A wrapper that transforms the
// event (a different pointer reaching the inner store) never certifies:
// inconclusive on the success path, sentinel-preserving on every error
// path — never a blind certification.
// For all other stores the check degrades to the raw Store+Flush sequence.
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
	buffered, isBuffered := resolveVerificationStore(store)
	if isBuffered {
		buffered.beginVerification(&local)
		defer buffered.endVerification(&local)
	}
	if err := store.StoreAudit(ctx, &local); err != nil {
		return err
	}
	if err := store.Flush(ctx); err != nil {
		return classifyFlushError(buffered, &local, err)
	}
	if isBuffered {
		return buffered.verifyOutcomeAfterFlush(&local)
	}
	return nil
}

// VerificationStoreResolver is the seam that lets an AuditStore WRAPPER
// participate in StoreAuditVerified's per-event write verification
// (issue #2861).
//
// StoreAuditVerified and classifyFlushError type-assert *BufferedAuditStore
// to reach the per-event outcome registry; without this seam a wrapper
// around the buffered store silently degraded verification to the raw
// Store+Flush sequence — exactly the false-nil hole the primitive exists to
// close — and sentinel-shaped flush errors failed closed for it.
//
// Contract for implementors:
//   - VerificationStore returns the wrapped store that carries the
//     verification registry — ultimately a *BufferedAuditStore — or nil
//     when there is none (nil degrades to the raw sequence / fail-closed).
//     Returning another resolver is supported (unwrapping is recursive and
//     depth-bounded, so a self-returning cycle resolves to nothing).
//   - The wrapper must forward the EVENT POINTER unchanged to the resolved
//     store: registry identity is the *ogenclient.AuditEventRequest pointer
//     StoreAuditVerified registered. A wrapper that copies or transforms the
//     event breaks that identity and fails closed on every path — a loud
//     verification failure, never a blind certification.
//
// BR-AUDIT-005 / ADR-032, SOC2 CC7.2, FedRAMP AU-9.
type VerificationStoreResolver interface {
	VerificationStore() AuditStore
}

// verificationUnwrapDepthLimit bounds resolveVerificationStore's recursion
// so a (defensive) self-returning or mutually-referencing seam cannot hang
// the caller. No legitimate wrapper chain in this repository exceeds a
// handful of layers; a chain longer than the limit resolves to nothing
// (fail-closed), so the bound only ever widens — never narrows — the
// fail-closed surface.
const verificationUnwrapDepthLimit = 16

// resolveVerificationStore unwraps wrappers implementing
// VerificationStoreResolver until it reaches the *BufferedAuditStore
// carrying the per-event verification registry (issue #2861). Returns
// (nil, false) for anything else — including a nil or cyclic resolution —
// so callers keep the pre-existing raw-sequence / fail-closed semantics.
func resolveVerificationStore(store AuditStore) (*BufferedAuditStore, bool) {
	for depth := 0; depth < verificationUnwrapDepthLimit; depth++ {
		switch s := store.(type) {
		case *BufferedAuditStore:
			if s == nil {
				return nil, false
			}
			return s, true
		case VerificationStoreResolver:
			next := s.VerificationStore()
			if next == nil {
				return nil, false
			}
			store = next
		default:
			return nil, false
		}
	}
	return nil, false
}

// verificationIdentityBroken reports whether the event's tracked outcome
// is still IN FLIGHT — NEVER ADMITTED into this store's write lane — the
// fingerprint of a pointer-transforming wrapper (issue #2861): the registry
// identity StoreAuditVerified registered was not the pointer this store
// admitted, so no terminal written/quarantined/deferred state can ever
// resolve for it and THIS event's durability is unknowable.
//
// Unreachable for a direct *BufferedAuditStore and for a forwarding
// wrapper: StoreAuditVerified only proceeds past StoreAudit on success,
// and a successful StoreAudit marks the registered pointer ADMITTED — an
// admitted-but-unresolved outcome is the retained-in-memory
// recoverable-pending state (UT-WFE-2844-032), NOT a broken identity.
// Callers use it to fail closed instead of blind-certifying or
// misclassifying an unknowable state.
func (s *BufferedAuditStore) verificationIdentityBroken(event *ogenclient.AuditEventRequest) bool {
	outcome, tracked := s.verificationOutcomeOf(event)
	return tracked && outcome == verificationInFlight
}

// verifyOutcomeAfterFlush is the composed false-nil guard extracted from
// StoreAuditVerified (CodeRabbit #2851, plan item C8): a flush that reported
// SUCCESS must leave a positive durable-write outcome for THIS event —
// a quarantined outcome (concurrent tick/foreign flush, round-6 finding 1)
// fails with ErrQuarantinedDuringFlush, a deferred outcome (CodeRabbit
// #2851, comment 4935323317: a concurrent tick deferring THIS event between
// Store and Flush leaves the lane drained and the flush nil) fails with
// ErrDeferredDuringFlush (recoverable-pending, never blind-certified), and
// a missing or admitted-but-unresolved outcome fails closed (never
// blind-certify).
func (s *BufferedAuditStore) verifyOutcomeAfterFlush(event *ogenclient.AuditEventRequest) error {
	outcome, tracked := s.verificationOutcomeOf(event)
	if tracked && outcome == verificationQuarantined {
		return fmt.Errorf("%w: event quarantined by a concurrent flush before verification", ErrQuarantinedDuringFlush)
	}
	if tracked && outcome == verificationDeferred {
		return fmt.Errorf("%w: event deferred (payload too large) by a concurrent flush; recoverable-pending", ErrDeferredDuringFlush)
	}
	if !tracked || outcome != verificationWritten {
		return fmt.Errorf("verify audit write: event outcome inconclusive after successful flush")
	}
	return nil
}

// classifyByRegistryOutcome classifies THIS event's registry outcome when a
// flush error shape needs event-level resolution (CodeRabbit #2851 round-7
// plan m-R4-7: ONE shared helper, three call sites with per-point fallbacks
// — no hand-rolled outcome switches to drift apart).
//
// quarantined → the accepted-loss sentinel error; deferred → the
// recoverable-pending deferred sentinel error; written → nil (certify);
// missing/in-flight/admitted → the per-point fallback.
func (s *BufferedAuditStore) classifyByRegistryOutcome(event *ogenclient.AuditEventRequest, fallback error) error {
	outcome, tracked := s.verificationOutcomeOf(event)
	if tracked {
		switch outcome {
		case verificationQuarantined:
			return fmt.Errorf("%w: event quarantined after non-retryable DataStorage rejection (accepted loss)",
				ErrQuarantinedDuringFlush)
		case verificationDeferred:
			return fmt.Errorf("%w: event deferred (payload too large); recoverable-pending", ErrDeferredDuringFlush)
		case verificationWritten:
			return nil
		case verificationAdmitted:
			// Admitted but unresolved (retained in memory after a retryable
			// write failure — recoverable-pending, UT-WFE-2844-032): fall
			// through to the per-point fallback.
		case verificationInFlight:
			// Still in flight: fall through to the per-point fallback.
		}
	}
	return fallback
}

// classifyPureSentinel resolves point 3, the pure quarantine-disclosure
// shape, against THIS event's registry outcome: written certifies (the
// disclosure concerns foreign events, round-6 finding 2); quarantined and
// deferred route to their sentinels via the shared helper; an
// admitted-but-unresolved (retained) outcome returns a PLAIN pending
// error — never certified, never escalated to accepted loss (CodeRabbit
// #2862 architecture finding); a never-admitted identity (transforming
// wrapper) fails closed with the sentinel preserved (issue #2861).
func classifyPureSentinel(buffered *BufferedAuditStore, event *ogenclient.AuditEventRequest, err error) error {
	// Issue #2861 (round-2 review): a NEVER-ADMITTED tracked identity
	// under a pure sentinel disclosure means the pointer
	// StoreAuditVerified registered never reached this store — the
	// fingerprint of a transforming wrapper (event pointer not
	// forwarded). Never certify: fail closed, keeping the sentinel
	// reachable. Unreachable for a direct store and forwarding
	// wrappers (a successful StoreAudit marks the identity admitted).
	if buffered.verificationIdentityBroken(event) {
		return fmt.Errorf("verify audit write: %w", err)
	}
	// CodeRabbit #2862 (architecture finding): an ADMITTED-but-
	// unresolved outcome (retained in memory after a retryable write
	// failure, or a multi-store wrapper's foreign sentinel) must not be
	// certified under a foreign quarantine disclosure — nil here would
	// let a caller persist a durable-write verdict for an event whose
	// write is still pending. Nor may the quarantine sentinel be
	// attached to it (a retained event is recoverable-pending, never
	// accepted loss): return a PLAIN pending error so callers keep
	// their retry semantics. Missing (untracked) keeps the round-6
	// finding-2 nil — the disclosure is then provably about other
	// events only.
	if outcome, tracked := buffered.verificationOutcomeOf(event); tracked && outcome == verificationAdmitted {
		return fmt.Errorf("verify audit write: event outcome unresolved (retained) under a foreign quarantine disclosure")
	}
	return buffered.classifyByRegistryOutcome(event, nil)
}

// classifyFlushError turns a failed verification flush into this event's
// verification verdict (issue #2844 round-6/round-7 classification;
// CodeRabbit #2851 round-7 plan B-R2-1/B-R3-1/M-R4-1).
//
// buffered is the per-event outcome registry store RESOLVED ONCE by the
// caller (StoreAuditVerified, via resolveVerificationStore — issue #2861):
// nil means no registry is reachable (seam-less wrapper or foreign store),
// and every registry consultation below then fails closed.
//
//   - DEFERRED-SENTINEL shape (point 1, checked first): classified by this
//     event's registry via the shared helper — a deferred event fails with
//     ErrDeferredDuringFlush (recoverable-pending); quarantined reaches the
//     quarantine classification (M-R4-1); written certifies;
//     missing/in-flight returns the error as-is (pending). A sentinel with
//     no reachable registry fails closed (m-R3-5);
//
//   - mixed outcome (retainedWriteFailureError, point 2): THIS event's
//     outcome via the helper — quarantined → accepted-loss sentinel;
//     deferred → deferred sentinel; written → nil; otherwise → the
//     write-failure cause with the sentinel STRIPPED, so callers retry a
//     recoverable event instead of escalating it to terminal accepted-loss
//     (round-7 BLOCKER). A never-admitted tracked identity fails closed
//     with the WHOLE mixed error — the transforming-wrapper case (issue
//     #2861 round-4 review; unreachable for a direct store and forwarding
//     wrappers, whose successful StoreAudit marks the identity admitted —
//     an admitted-but-unresolved outcome is the retained-in-memory
//     recoverable-pending state and resolves through the fallback);
//
//   - pure sentinel disclosure (point 3): THIS event's outcome via the
//     helper — quarantined → sentinel error; deferred → deferred sentinel
//     (B-R3-1: a tick-deferred event under a FOREIGN quarantine disclosure
//     must not be blind-certified); written → nil. An admitted-but-
//     unresolved (retained) outcome returns a PLAIN pending error — never
//     certified, never escalated to accepted loss (CodeRabbit #2862
//     architecture finding); missing → nil (foreign losses never fail
//     this event's verification, round-6 finding 2). A sentinel with
//     no reachable registry fails closed (round-7 finding 3), as does a
//     never-admitted tracked identity — the transforming-wrapper case
//     (issue #2861 round-2 review; unreachable for a direct store);
//
//   - any other flush failure (point 4, PINNED): returned as-is
//     (retryable/ctx) — a deferred outcome stays pending here, never
//     reclassified into either sentinel.
func classifyFlushError(buffered *BufferedAuditStore, event *ogenclient.AuditEventRequest, err error) error {
	// Point 1 (B-R2-1/B-R3-1/M-R4-1): the deferred-sentinel shape is
	// classified FIRST — including the joined shape (errors.Join of both
	// sentinels), where this event's own outcome decides which class wins.
	if errors.Is(err, ErrDeferredDuringFlush) {
		if buffered == nil {
			// Fail closed (m-R3-5): no registry to check — never certify.
			return fmt.Errorf("verify audit write: %w", err)
		}
		return buffered.classifyByRegistryOutcome(event, err)
	}
	var retained *retainedWriteFailureError
	if errors.As(err, &retained) {
		if buffered == nil {
			// Fail closed (round-8 finding 1), mirroring the pure-sentinel
			// branch: this store's quarantine cannot be membership-checked,
			// so keep the sentinel reachable — callers escalate rather than
			// blind-certify or misclassify an own-quarantine as retryable.
			return fmt.Errorf("verify audit write: %w", err)
		}
		// Issue #2861 (round-4 review + CI follow-up): a NEVER-ADMITTED
		// tracked identity means the pointer StoreAuditVerified registered
		// never reached this store (transforming wrapper). Fail closed with
		// the WHOLE mixed error — stripping the sentinel down to the
		// retryable cause would invite a futile re-emission of an event
		// whose durability is unknowable. Unreachable for a direct store
		// and forwarding wrappers: a successful StoreAudit marks the
		// identity admitted, and admitted-but-unresolved is the legitimate
		// retained-in-memory recoverable-pending state (UT-WFE-2844-032)
		// that resolves through the fallback below.
		if buffered.verificationIdentityBroken(event) {
			return fmt.Errorf("verify audit write: %w", err)
		}
		// Point 2: the helper resolves quarantined/deferred/written; the
		// fallback strips the sentinel and returns the write-failure cause.
		return buffered.classifyByRegistryOutcome(event, fmt.Errorf("verify audit write: %w", retained.cause))
	}
	if errors.Is(err, ErrQuarantinedDuringFlush) {
		if buffered == nil {
			return fmt.Errorf("verify audit write: %w", err)
		}
		// Point 3 (B-R3-1 and the #2862 architecture guard) lives in its
		// own helper: written certifies, quarantined/deferred route to
		// their sentinels, retained stays pending, broken identity fails
		// closed.
		return classifyPureSentinel(buffered, event, err)
	}
	// CodeRabbit #2851 (4923531903): a plain retryable/ctx failure must not
	// mask THIS event's already-decided outcome. Mirror-case decision: an
	// outcome of "written" (durably written by a concurrent flush; this
	// failure concerns other events) verifies — a futile re-emission of a
	// deterministic-ID event risks a 409 quarantine of an already-persisted
	// event. Quarantined → sentinel; deferred or missing/in-flight → the
	// error as-is (pending, point 4 PINNED — never reclassified into
	// either sentinel).
	if buffered != nil {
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
// the registry (CodeRabbit #2851): INFLIGHT from registration, ADMITTED
// once the registered pointer is accepted into the write lane (issue #2861:
// proves the identity is intact; an admitted-but-unresolved outcome is the
// retained-in-memory recoverable-pending state), WRITTEN on a durable
// batch write, QUARANTINED on eviction into the forensic quarantine,
// DEFERRED on a 413 move into the deferred retry lane
// (comment 4935323317: recoverable-pending — NOT accepted loss).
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
	// verificationAdmitted marks a tracked event whose registered pointer
	// was accepted into the write lane (issue #2861): the identity is
	// INTACT and an unresolved outcome means retained-in-memory
	// (recoverable-pending), never a broken identity.
	verificationAdmitted
	verificationWritten
	verificationQuarantined
	verificationDeferred
)

// markVerificationAdmitted records that a tracked event's IDENTITY was
// actually admitted into this store's write lane (issue #2861, CI
// follow-up to the round-4 guard): StoreAudit saw the registered
// pointer, so a later unresolved (non-terminal) outcome means the event
// is RETAINED in memory — recoverable-pending, the state
// UT-WFE-2844-032 pins — NOT a broken identity. Only an event that is
// still verificationInFlight after StoreAudit succeeded was never
// admitted here (pointer-transforming wrapper): its durability is
// unknowable and verificationIdentityBroken reports it.
//
// Guarded: a concurrent writer may already have marked a terminal
// outcome (written/quarantined/deferred) between the buffer send and
// this call — never downgrade a terminal outcome back to admitted.
// Hot-path cheap: no-op (one atomic load) when no verification is in
// flight, so every ordinary StoreAudit pays only that check.
func (s *BufferedAuditStore) markVerificationAdmitted(event *ogenclient.AuditEventRequest) {
	if atomic.LoadInt64(&s.verificationActive) == 0 {
		return
	}
	s.verificationMu.Lock()
	defer s.verificationMu.Unlock()
	// The tracked check is MANDATORY: a missing map key reads as the zero
	// value (verificationInFlight), so the outcome check alone would INSERT
	// an admitted entry for every untracked pointer admitted while any
	// verification is active — an unbounded leak on the hot path (round-7
	// review BLOCKER).
	if outcome, tracked := s.verification[event]; tracked && outcome == verificationInFlight {
		s.verification[event] = verificationAdmitted
	}
}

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

// verificationOutcomeIsDeferred reports whether the event's tracked
// outcome is a 413 deferral (CodeRabbit #2851, comment 4935323317:
// recoverable-pending — the event sits in the bounded deferred retry lane).
// Exported-facing tests exercise it via StoreAuditVerified; retained for
// symmetry with verificationOutcomeIsQuarantined and future callers.
func (s *BufferedAuditStore) verificationOutcomeIsDeferred(event *ogenclient.AuditEventRequest) bool { //nolint:unused // symmetric predicate; exercised via StoreAuditVerified
	outcome, tracked := s.verificationOutcomeOf(event)
	return tracked && outcome == verificationDeferred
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

// markVerificationDeferred records the recoverable-pending outcome for any
// tracked events in a 413-deferred chunk (CodeRabbit #2851, comment
// 4935323317; no-op when no verification is in flight). A deferred event
// is NOT quarantined and NOT written — StoreAuditVerified reports it via
// ErrDeferredDuringFlush so callers treat it as pending, never terminal
// accepted-loss.
func (s *BufferedAuditStore) markVerificationDeferred(events []*ogenclient.AuditEventRequest) {
	if atomic.LoadInt64(&s.verificationActive) == 0 {
		return
	}
	s.verificationMu.Lock()
	defer s.verificationMu.Unlock()
	for _, e := range events {
		if _, tracked := s.verification[e]; tracked {
			s.verification[e] = verificationDeferred
		}
	}
}
