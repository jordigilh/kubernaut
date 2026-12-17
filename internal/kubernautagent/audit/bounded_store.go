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
	"time"
)

// DefaultAuditWriteBound is the per-write deadline every best-effort audit
// emission is bounded by in production wiring (#2769). It must stay well
// below the interactive session inactivity timeout and the GVK gate's
// toolCallTimeout so a wedged DS or token-transport write degrades to a
// logged drop instead of parking the caller.
const DefaultAuditWriteBound = 5 * time.Second

// BoundedDSAuditStore wraps an AuditStore and bounds each write with its own
// deadline, independent of the caller's context (#2769).
//
// Role in #2769: defense-in-depth, not the primary wedge fix. The production
// audit path (StoreBestEffort -> BufferedDSAuditStore -> pkg/audit
// BufferedAuditStore) enqueues into a bounded-blocking admission: since
// issue #2844 a full buffer blocks up to the store's AdmissionWaitLimit
// (default 5s) before degrading to a logged rejection, so an overloaded
// audit lane CAN briefly park a request goroutine. That guarantee lives in
// an implementation detail two layers away from every caller, and any
// future wiring change (a larger AdmissionWaitLimit, a synchronous inner,
// a validation upgrade that does I/O) would silently widen the bound. This
// wrapper makes the bound structural: a write that outlives the deadline
// degrades to a returned error the caller logs — never a blocked
// remediation flow (ADR-038, GA fail-open-safety dimension 12, FedRAMP
// AU-9), including for KA request goroutines that hold the per-RR
// interactive session mutex. The caller's own context cancellation is
// honored first.
//
// VERIFICATION WARNING (issue #2861): this wrapper CANNOT be passed to
// pkg/audit.StoreAuditVerified — it satisfies the KA-side AuditStore
// (*AuditEvent), not pkg/audit.AuditStore
// (*ogenclient.AuditEventRequest) — so verified writes cannot silently
// degrade through it today. If KA ever adopts the wire-type store
// interface, any wrapper around pkg/audit.BufferedAuditStore passed to
// StoreAuditVerified MUST implement pkg/audit.VerificationStoreResolver
// (forwarding the event pointer unchanged); otherwise verification
// degrades to the raw Store+Flush sequence — the false-nil hole
// StoreAuditVerified exists to close.
type BoundedDSAuditStore struct {
	inner AuditStore
	bound time.Duration
}

// NewBoundedDSAuditStore wraps inner so every StoreAudit attempt is bounded
// by the given per-write deadline. bound must be positive; callers configure
// it well below the interactive inactivity timeout.
func NewBoundedDSAuditStore(inner AuditStore, bound time.Duration) *BoundedDSAuditStore {
	if inner == nil {
		panic("bounded audit store requires a non-nil inner store")
	}
	if bound <= 0 {
		panic("bounded audit store requires a positive write bound")
	}
	return &BoundedDSAuditStore{
		inner: inner,
		bound: bound,
	}
}

// WriteBound reports the configured per-write deadline (test/diagnostic
// access for wiring proof IT-KA-2769-002).
func (s *BoundedDSAuditStore) WriteBound() time.Duration { return s.bound }

// StoreAudit delegates to the inner store under a context derived from ctx
// with the configured write bound. A write that outlives the bound returns an
// error naming the deadline; the abandoned inner write keeps draining in the
// background until its own (derived) context releases it.
func (s *BoundedDSAuditStore) StoreAudit(ctx context.Context, event *AuditEvent) error {
	// #2769 (CodeRabbit): reject an already-cancelled context before the
	// inner write starts — the buffered enqueue does not observe ctx. This
	// applies to DIRECT StoreAudit callers only: StoreBestEffort detaches
	// the caller's context (ADR-038) precisely so a cancelled request still
	// emits its event, and therefore never reaches this check.
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("audit store write rejected, caller context done: %w", err)
	}

	boundedCtx, cancel := context.WithTimeout(ctx, s.bound)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- s.inner.StoreAudit(boundedCtx, event)
	}()

	select {
	case err := <-done:
		return err
	case <-boundedCtx.Done():
		// Distinguish the two outcomes for the caller's logs (#2771 review):
		// a fired bound is a slow store; a cancellation propagated from the
		// caller's context is a request going away mid-write.
		if errors.Is(boundedCtx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("audit store write exceeded %s bound: %w", s.bound, boundedCtx.Err())
		}
		return fmt.Errorf("audit store write abandoned, caller context done: %w", boundedCtx.Err())
	}
}
