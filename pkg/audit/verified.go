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

	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
)

// StoreAuditVerified admits an event and verifies THAT event's durable
// write (issue #2844 AC3 write-verification primitive, round-6 findings
// 1 & 2).
//
// It closes the false-nil hole of a raw Store+Flush sequence: an event
// quarantined by a CONCURRENT flush (tick or foreign caller) between the
// Store and the Flush leaves the lane drained, so the Flush returns nil —
// and a raw sequence would certify an accepted-loss event as durably
// written. StoreAuditVerified checks the store's quarantine for THIS event
// after a successful flush, and classifies flush failures precisely:
//
//   - admission rejection is returned as-is (the event was never accepted);
//   - a flush error that ALSO wraps a retryable write failure
//     (retainedWriteFailureError, the mixed outcome) is returned as a
//     verification failure — this event may be retained unwritten, retry is
//     meaningful;
//   - a pure ErrQuarantinedDuringFlush disclosure fails the verification
//     ONLY when THIS event is among the quarantined (accepted loss,
//     re-emission is futile); a disclosure about OTHER events never fails
//     this event's verification — one poison event cannot wedge every
//     caller's condition (round-6 finding 2);
//   - a flush that reports success but THIS event sits in the quarantine
//     (quarantined by an earlier concurrent flush) fails with an
//     ErrQuarantinedDuringFlush error;
//   - any other flush failure (retryable outage, ctx cancellation) is
//     returned as-is.
//
// For stores other than *BufferedAuditStore the check degrades to the raw
// Store+Flush sequence.
//
// BR-AUDIT-005 / ADR-032 (nil == durably written), SOC2 CC7.2, FedRAMP
// AU-9. Note: the quarantine membership check is by pointer identity (with
// an EventID fallback), so it is authoritative only while the event is still
// retained in the bounded (cap 100) quarantine; evicted entries are a
// documented accepted-loss class.
func StoreAuditVerified(ctx context.Context, store AuditStore, event *ogenclient.AuditEventRequest) error {
	if store == nil {
		return fmt.Errorf("audit store is nil: cannot verify event write")
	}
	if err := store.StoreAudit(ctx, event); err != nil {
		return err
	}
	err := store.Flush(ctx)
	if err != nil {
		var retained *retainedWriteFailureError
		if errors.As(err, &retained) {
			// Mixed outcome: this flush also had a retryable write failure,
			// so this event may be retained unwritten — not verified.
			return fmt.Errorf("verify audit write: %w", err)
		}
		if errors.Is(err, ErrQuarantinedDuringFlush) {
			if buffered, ok := store.(*BufferedAuditStore); ok && buffered.isQuarantined(event) {
				return fmt.Errorf("%w: event quarantined after non-retryable DataStorage rejection (accepted loss)",
					ErrQuarantinedDuringFlush)
			}
			// Only OTHER events were quarantined; everything else in that
			// flush — including this event — is durably written: verified.
			return nil
		}
		return err
	}
	if buffered, ok := store.(*BufferedAuditStore); ok {
		if buffered.isQuarantined(event) {
			// Round-6 finding 1: a concurrent tick/foreign flush quarantined
			// the event before this Flush drained an empty lane.
			return fmt.Errorf("%w: event quarantined by a concurrent flush before verification", ErrQuarantinedDuringFlush)
		}
	}
	return nil
}

// isQuarantined reports whether the exact event instance (pointer identity,
// with an EventID fallback for re-constructed copies) currently sits in the
// forensic quarantine.
func (s *BufferedAuditStore) isQuarantined(event *ogenclient.AuditEventRequest) bool {
	wantID, wantOK := event.EventID.Get()
	s.quarantineMu.Lock()
	defer s.quarantineMu.Unlock()
	for _, q := range s.quarantine {
		if q == event {
			return true
		}
		if q == nil || !wantOK {
			continue
		}
		if id, ok := q.EventID.Get(); ok && id == wantID {
			return true
		}
	}
	return false
}
