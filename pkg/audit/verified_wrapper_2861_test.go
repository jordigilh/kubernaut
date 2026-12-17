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

package audit_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	audit "github.com/jordigilh/kubernaut/pkg/audit"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
)

// Issue #2861 (receipted from PR #2851 / issue #2844): StoreAuditVerified
// wrapper degradation. StoreAuditVerified and classifyFlushError type-assert
// *BufferedAuditStore directly, so any wrapper around the buffered store
// that satisfies audit.AuditStore silently degrades verification to the raw
// Store+Flush sequence — the false-nil hole the primitive exists to close —
// and classifyFlushError fails closed on sentinel shapes for the wrapper.
//
// These specs pin the VerificationStoreResolver seam: a wrapper that
// implements it reaches the inner store's per-event outcome registry, while
// a seam-less wrapper keeps the (unchanged) fail-closed semantics.
//
// No production caller is affected today (EM and WFE pass the unwrapped
// store); BoundedDSAuditStore (cmd/kubernautagent/datastorage.go) fronts the
// KA-side event type and cannot be passed to StoreAuditVerified — these are
// the regression pins for future wiring.
//
// Business requirement: BR-AUDIT-005 v2.0 (ADR-032 mandatory-audit contract)
// Control mapping: SOC2 CC7.2 (reconstruction completeness), FedRAMP AU-9
// (protection of audit information — no silent loss / no blind
// certification).
var _ = Describe("StoreAuditVerified wrapper seam (Issue #2861, BR-AUDIT-005)", func() {
	var ctx context.Context
	var logger *errorCaptureLogger

	BeforeEach(func() {
		ctx = context.Background()
		logger = newErrorCaptureLogger()
	})

	wrapperConfig := func() audit.Config {
		return audit.Config{
			BufferSize:    100,
			BatchSize:     10,
			FlushInterval: 60 * time.Second, // no tick races — only the explicit Flush processes batches
			MaxRetries:    1,
		}
	}

	// UT-AU-2861-001: baseline wiring of the seam — a successful verified
	// write through a seam-implementing wrapper certifies and the event is
	// durably persisted through the wrapper's delegation.
	It("UT-AU-2861-001: certifies a durable write through a seam-implementing wrapper", func() {
		mock := NewMockDataStorageClient()
		inner, err := audit.NewBufferedStore(mock, wrapperConfig(), "test-service", logger.logr)
		Expect(err).ToNot(HaveOccurred())
		wrapper := &seamWrapper{inner: inner}
		defer func() { Expect(inner.Close()).To(Succeed()) }()

		Expect(audit.StoreAuditVerified(ctx, wrapper, createTestEvent())).To(Succeed(),
			"the wrapper path must reach the registry and certify the durable write")
		Expect(mock.TotalEventsWritten()).To(Equal(1),
			"the event flowed through the wrapper into the inner store's write lane")
	})

	// UT-AU-2861-002: the false-nil hole itself through the wrapper. The
	// tracked event is deferred (413) by an earlier write; the verification
	// flush's re-admitted copy dedup-drops at defer time so the raw Flush
	// returns NIL — exactly the shape where the raw Store+Flush sequence
	// blind-certifies. Through the seam the registry outcome
	// (deferred-pending) must refuse certification (mirrors UT-AU-2844-046b,
	// driven through the wrapper).
	It("UT-AU-2861-002: surfaces a deferred outcome through the wrapper instead of blind-certifying the nil flush", func() {
		mock := NewMockDataStorageClient()
		ours := oversizedEvent("2861-002")
		ours.EventID.SetTo(deterministicTestUUID())
		sizeCap := newSizeCapClient(mock, capBelowEveryEvent(ours, createTestEvent()))
		inner, err := audit.NewBufferedStore(sizeCap, wrapperConfig(), "test-service", logger.logr)
		Expect(err).ToNot(HaveOccurred())
		defer func() { expectCloseDiscloses(inner.Close(), "deferred") }()
		wrapper := &seamWrapper{inner: inner}

		// The earlier plain write defers the original into the retry lane.
		Expect(inner.StoreAudit(ctx, ours)).To(Succeed())
		Expect(errors.Is(inner.Flush(ctx), audit.ErrDeferredDuringFlush)).To(BeTrue())
		// Raw Flush on the drained lane returns nil — the hole's precondition.
		Expect(inner.Flush(ctx)).To(Succeed())

		verifiedErr := audit.StoreAuditVerified(ctx, wrapper, ours)
		Expect(verifiedErr).To(HaveOccurred(),
			"a deferred event is never certified through the wrapper path")
		Expect(errors.Is(verifiedErr, audit.ErrDeferredDuringFlush)).To(BeTrue(),
			"the registry outcome (recoverable-pending) is reported")
		Expect(errors.Is(verifiedErr, audit.ErrQuarantinedDuringFlush)).To(BeFalse(),
			"pending, never accepted loss")
	})

	// UT-AU-2861-003: a FOREIGN event's quarantine disclosure in the same
	// flush must not fail THIS event's verification through the wrapper
	// (round-6 finding 2 semantics, preserved by the seam). Pinned through
	// NESTED seam wrappers to prove recursive unwrapping. Without the seam
	// this path fails closed — a spurious error for an event that IS
	// durably written.
	It("UT-AU-2861-003: a foreign quarantine disclosure does not fail this event's verification through nested wrappers", func() {
		mock := NewMockDataStorageClient()
		poison := createTestEvent()
		poison.CorrelationID = "poison-2861-003"
		inner, err := audit.NewBufferedStore(&wrapperPoisonClient{inner: mock, poisonCorrelationID: "poison-2861-003"},
			wrapperConfig(), "test-service", logger.logr)
		Expect(err).ToNot(HaveOccurred())
		defer func() { expectCloseDiscloses(inner.Close(), "quarantined") }()

		// outer -> seamWrapper -> seamWrapper -> *BufferedAuditStore: the
		// resolver must unwrap the whole chain.
		innerWrapper := &seamWrapper{inner: inner}
		outerWrapper := &seamWrapper{inner: innerWrapper}

		Expect(inner.StoreAudit(ctx, poison)).To(Succeed())
		Expect(audit.StoreAuditVerified(ctx, outerWrapper, createTestEvent())).To(Succeed(),
			"our written event verifies despite the foreign poison's quarantine disclosure")
		Expect(mock.TotalEventsWritten()).To(Equal(1),
			"our event is the durably written one; the poison is quarantined")
		Expect(inner.(*audit.BufferedAuditStore).QuarantinedCount()).To(Equal(int64(1)))
	})

	// UT-AU-2861-004: OUR poison's quarantine is classified by the registry
	// through the wrapper (accepted loss), NOT by the fail-closed fallback —
	// the classification must provably come from the inner registry.
	It("UT-AU-2861-004: classifies this event's own quarantine via the registry through the wrapper", func() {
		mock := NewMockDataStorageClient()
		inner, err := audit.NewBufferedStore(&wrapperPoisonClient{inner: mock, poisonCorrelationID: "poison-2861-004"},
			wrapperConfig(), "test-service", logger.logr)
		Expect(err).ToNot(HaveOccurred())
		defer func() { expectCloseDiscloses(inner.Close(), "quarantined") }()
		wrapper := &seamWrapper{inner: inner}

		ourPoison := createTestEvent()
		ourPoison.CorrelationID = "poison-2861-004"

		verifiedErr := audit.StoreAuditVerified(ctx, wrapper, ourPoison)
		Expect(verifiedErr).To(HaveOccurred())
		Expect(errors.Is(verifiedErr, audit.ErrQuarantinedDuringFlush)).To(BeTrue(),
			"the accepted-loss sentinel is reported for our quarantined event")
		Expect(strings.Contains(verifiedErr.Error(), "verify audit write")).To(BeFalse(),
			"classification came from the registry, not the fail-closed fallback")
		Expect(inner.(*audit.BufferedAuditStore).QuarantinedCount()).To(Equal(int64(1)))
	})

	// UT-AU-2861-007: a TRANSFORMING wrapper (seam implemented, but StoreAudit
	// stores a copy — registry identity broken) must never be blind-certified
	// on the pure-sentinel path: the tracked-but-in-flight outcome is the
	// provable fingerprint of broken identity (issue #2861 round-2 review).
	It("UT-AU-2861-007: fails closed for a transforming wrapper under a foreign sentinel disclosure", func() {
		mock := NewMockDataStorageClient()
		inner, err := audit.NewBufferedStore(&wrapperPoisonClient{inner: mock, poisonCorrelationID: "poison-2861-007"},
			wrapperConfig(), "test-service", logger.logr)
		Expect(err).ToNot(HaveOccurred())
		defer func() { expectCloseDiscloses(inner.Close(), "quarantined") }()
		wrapper := &transformingWrapper{inner: inner}

		poison := createTestEvent()
		poison.CorrelationID = "poison-2861-007"
		Expect(inner.StoreAudit(ctx, poison)).To(Succeed())

		verifiedErr := audit.StoreAuditVerified(ctx, wrapper, createTestEvent())
		Expect(verifiedErr).To(HaveOccurred(),
			"a transforming wrapper's verification is inconclusive — never certified")
		Expect(errors.Is(verifiedErr, audit.ErrQuarantinedDuringFlush)).To(BeTrue(),
			"the fail-closed branch keeps the sentinel reachable for the caller's classification")
	})

	// UT-AU-2861-008: the mixed retained-write-failure shape (point 2) must
	// ALSO fail closed for a transforming wrapper — the sentinel must not be
	// stripped to a plain retryable cause while THIS event's outcome is
	// unknown (issue #2861 round-4 review; mirrors 007 on point 3).
	It("UT-AU-2861-008: fails closed for a transforming wrapper under a mixed retained-write failure", func() {
		client := &wrapperMixedClient{poisonCorrelationID: "poison-2861-008", failCorrelationID: "fail-2861-008"}
		inner, err := audit.NewBufferedStore(client, wrapperConfig(), "test-service", logger.logr)
		Expect(err).ToNot(HaveOccurred())
		wrapper := &transformingWrapper{inner: inner}

		poison := createTestEvent()
		poison.CorrelationID = "poison-2861-008"
		Expect(inner.StoreAudit(ctx, poison)).To(Succeed())

		ours := createTestEvent()
		ours.CorrelationID = "fail-2861-008"
		verifiedErr := audit.StoreAuditVerified(ctx, wrapper, ours)
		Expect(verifiedErr).To(HaveOccurred(),
			"a transforming wrapper's verification is inconclusive — never certified")
		Expect(errors.Is(verifiedErr, audit.ErrQuarantinedDuringFlush)).To(BeTrue(),
			"the mixed shape keeps the quarantine sentinel reachable — never stripped to a plain retryable cause")
		Expect(errors.Is(verifiedErr, audit.ErrDeferredDuringFlush)).To(BeFalse())

		// With MaxRetries: 1 the close-time retry of the retained batch
		// (the COPY, not our registered identity) fails once more before
		// the failure budget lifts; Close discloses the cumulative
		// "failed batches" counter — assert the disclosure, never ignore it.
		expectCloseDiscloses(inner.Close(), "failed batches")
	})

	// UT-AU-2861-009: the SUCCESS path must also refuse to certify for a
	// transforming wrapper — the tracked-but-in-flight outcome fails with
	// the "inconclusive after successful flush" guard, never a blind nil
	// (pins verified.go's documented guarantee; unreachable for direct
	// stores, which always resolve the tracked outcome at flush completion).
	It("UT-AU-2861-009: fails inconclusive for a transforming wrapper on a successful flush", func() {
		mock := NewMockDataStorageClient()
		inner, err := audit.NewBufferedStore(mock, wrapperConfig(), "test-service", logger.logr)
		Expect(err).ToNot(HaveOccurred())
		defer func() { Expect(inner.Close()).To(Succeed()) }()
		wrapper := &transformingWrapper{inner: inner}

		verifiedErr := audit.StoreAuditVerified(ctx, wrapper, createTestEvent())
		Expect(verifiedErr).To(HaveOccurred(),
			"a transforming wrapper's tracked identity never reaches a terminal outcome — never certified")
		Expect(verifiedErr.Error()).To(ContainSubstring("inconclusive after successful flush"))
		Expect(mock.TotalEventsWritten()).To(Equal(1),
			"the copy WAS durably written — but the broken identity cannot prove it")
	})

	// UT-AU-2861-005: a seam-LESS wrapper keeps the pre-existing fail-closed
	// semantics (m-R3-5): a sentinel shape it cannot membership-check is
	// never blind-certified and stays wrapped so callers can still see the
	// sentinel. The seam must not loosen this.
	It("UT-AU-2861-005: fails closed for a seam-less wrapper on a sentinel flush error", func() {
		wrapper := &seamlessWrapper{inner: &deferredFlushingFakeStore{}}
		err := audit.StoreAuditVerified(ctx, wrapper, createTestEvent())
		Expect(err).To(HaveOccurred(),
			"a seam-less wrapper's sentinel disclosure must never be blind-certified")
		Expect(errors.Is(err, audit.ErrDeferredDuringFlush)).To(BeTrue(),
			"the sentinel stays reachable so callers can classify the pending state")
		Expect(strings.Contains(err.Error(), "verify audit write")).To(BeTrue(),
			"the fail-closed wrapping is observable (no registry was consulted)")
	})

	// UT-AU-2861-006: a self-returning seam (defensive cycle) resolves to
	// nothing — bounded, no hang — and the call keeps the fail-closed
	// semantics of a non-buffered store.
	It("UT-AU-2861-006: bounds a self-returning seam and fails closed", func() {
		wrapper := &cyclicSeamWrapper{inner: &deferredFlushingFakeStore{}}
		err := audit.StoreAuditVerified(ctx, wrapper, createTestEvent())
		Expect(err).To(HaveOccurred(),
			"a cyclic seam resolves to no registry — never certified")
		Expect(errors.Is(err, audit.ErrDeferredDuringFlush)).To(BeTrue())
		Expect(strings.Contains(err.Error(), "verify audit write")).To(BeTrue(),
			"the fail-closed wrapping is observable")
	})
})

// seamWrapper wraps an audit.AuditStore, forwards every method verbatim, and
// implements the VerificationStoreResolver seam (Issue #2861). The event
// POINTER passes through unchanged — the identity the per-event registry
// tracks.
type seamWrapper struct {
	inner audit.AuditStore
}

func (w *seamWrapper) StoreAudit(ctx context.Context, event *ogenclient.AuditEventRequest) error {
	return w.inner.StoreAudit(ctx, event)
}

func (w *seamWrapper) Flush(ctx context.Context) error { return w.inner.Flush(ctx) }

func (w *seamWrapper) Close() error { return w.inner.Close() }

func (w *seamWrapper) VerificationStore() audit.AuditStore { return w.inner }

// seamlessWrapper forwards like seamWrapper but does NOT implement the
// VerificationStoreResolver seam — pinning the unchanged fail-closed
// degradation for wrappers without it.
type seamlessWrapper struct {
	inner audit.AuditStore
}

func (w *seamlessWrapper) StoreAudit(ctx context.Context, event *ogenclient.AuditEventRequest) error {
	return w.inner.StoreAudit(ctx, event)
}

func (w *seamlessWrapper) Flush(ctx context.Context) error { return w.inner.Flush(ctx) }

func (w *seamlessWrapper) Close() error { return w.inner.Close() }

// cyclicSeamWrapper implements the seam defensively as a self-reference —
// resolution must stay bounded and yield "no registry".
type cyclicSeamWrapper struct {
	inner audit.AuditStore
}

func (w *cyclicSeamWrapper) StoreAudit(ctx context.Context, event *ogenclient.AuditEventRequest) error {
	return w.inner.StoreAudit(ctx, event)
}

func (w *cyclicSeamWrapper) Flush(ctx context.Context) error { return w.inner.Flush(ctx) }

func (w *cyclicSeamWrapper) Close() error { return w.inner.Close() }

func (w *cyclicSeamWrapper) VerificationStore() audit.AuditStore { return w }

// transformingWrapper implements the seam but its StoreAudit stores a SHALLOW
// COPY of the event — the registry identity registered by
// StoreAuditVerified never reaches the inner store, so the tracked outcome
// stays in-flight. This is the documented contract-breaking implementor
// (verified.go: the seam requires forwarding the event pointer unchanged);
// the specs pin that every path fails closed for it, never blind-certifies.
type transformingWrapper struct {
	inner audit.AuditStore
}

func (w *transformingWrapper) StoreAudit(ctx context.Context, event *ogenclient.AuditEventRequest) error {
	local := *event
	return w.inner.StoreAudit(ctx, &local)
}

func (w *transformingWrapper) Flush(ctx context.Context) error { return w.inner.Flush(ctx) }

func (w *transformingWrapper) Close() error { return w.inner.Close() }

func (w *transformingWrapper) VerificationStore() audit.AuditStore { return w.inner }

// wrapperMixedClient quarantines the poison correlation with a
// non-retryable 400 and fails the fail correlation with a retryable 503 on
// every attempt the store ever makes (the verification flush and the
// close-time drain of the retained batch — MaxRetries: 1 makes one attempt
// per pass) — producing the mixed retainedWriteFailureError shape
// (retryable write failure AND quarantine disclosure) for the
// UT-AU-2861-008 wrapper pin. The copy is never durably written; Close
// discloses the cumulative failed-batches counter.
type wrapperMixedClient struct {
	poisonCorrelationID string
	failCorrelationID   string
	failures            int32
}

func (c *wrapperMixedClient) StoreBatch(_ context.Context, events []*ogenclient.AuditEventRequest) error {
	for _, e := range events {
		if e != nil && e.CorrelationID == c.poisonCorrelationID {
			return audit.NewHTTPError(400, "schema violation: poison event")
		}
	}
	for _, e := range events {
		if e != nil && e.CorrelationID == c.failCorrelationID {
			if atomic.AddInt32(&c.failures, 1) <= 2 {
				return audit.NewHTTPError(503, "outage")
			}
			return nil
		}
	}
	return nil
}

// wrapperPoisonClient rejects any batch containing the poison correlation ID
// with a non-retryable 400 (isolated by the store's bisection) and delegates
// the rest to the mock — the UT-AU-2844-031b scenario, external-package
// variant for the wrapper specs.
type wrapperPoisonClient struct {
	inner               *MockDataStorageClient
	poisonCorrelationID string
}

func (c *wrapperPoisonClient) StoreBatch(ctx context.Context, events []*ogenclient.AuditEventRequest) error {
	for _, e := range events {
		if e != nil && e.CorrelationID == c.poisonCorrelationID {
			return audit.NewHTTPError(400, "schema violation: poison event")
		}
	}
	return c.inner.StoreBatch(ctx, events)
}
