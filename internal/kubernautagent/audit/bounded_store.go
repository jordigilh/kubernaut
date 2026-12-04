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
// Root cause it closes: StoreBestEffort invokes the underlying DataStorage
// write synchronously on the caller's goroutine. The interactive
// discover_workflows handler holds the per-RR session mutex while emitting
// gate audit events, so a DataStorage (or token-transport) endpoint that
// accepts a request and never answers parked the handler past every
// caller-visible bound: the console's retries queued on the mutex, the
// aianalysis session poll starved, and the interactive session zombied in
// "Decision pending" (run 47252842506, issue #2769).
//
// The bound is the fail-open safety net (GA dimension 12, BR-KA-267/#1949
// inactivity-bound cascade, FedRAMP AU-9): audit is best-effort by contract,
// so a wedged write must degrade to a returned error the caller logs — never
// to a blocked remediation flow. The caller's own context cancellation is
// still honored first.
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
		return fmt.Errorf("audit store write exceeded %s bound: %w", s.bound, boundedCtx.Err())
	}
}
