package audit

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"github.com/jordigilh/kubernaut/pkg/shared/backoff"

	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
)

// AuditStore provides bounded audit event storage with asynchronous buffered writes.
//
// Authority: DD-AUDIT-002 (Audit Shared Library Design)
// Related: ADR-038 (Asynchronous Buffered Audit Ingestion)
//
// All services MUST use this interface for audit event storage to ensure:
//   - Consistent behavior across all services
//   - Bounded-impact business logic (audit failures degrade observably, never silently)
//   - Efficient batching and retry logic
//   - Admission durability (issue #2844): an open store never silently drops an
//     event — a full buffer blocks up to the configured admission bound before
//     degrading to an observable rejection
//
// Implementation: BufferedAuditStore (see NewBufferedStore)
type AuditStore interface {
	// StoreAudit adds an event to the buffer.
	//
	// The event is added to an in-memory buffer and written asynchronously by a
	// background worker. When the buffer is full, the call blocks up to the
	// configured admission bound (Config.AdmissionWaitLimit, default 5s),
	// honoring the caller's context; on exhaustion the event is rejected with
	// an observable error and the dropped-events metric (issue #2844 AC1).
	//
	// Returns an error if:
	// - The event fails validation (missing required fields)
	// - The buffer stays full beyond the admission bound (or the caller context
	//   is cancelled while blocked) — the event is NOT accepted, and the caller
	//   MUST handle the error (ADR-032: no silent loss)
	// - The store is closed (event not accepted)
	//
	// IMPORTANT: This method never blocks indefinitely. Callers on request
	// goroutines (e.g. authwebhook admission handlers) are bounded by
	// AdmissionWaitLimit and their own context deadline.
	//
	// DD-AUDIT-002 V2.0: Updated to use OpenAPI types directly
	StoreAudit(ctx context.Context, event *ogenclient.AuditEventRequest) error

	// Flush forces an immediate write of all buffered events to DataStorage.
	//
	// This method blocks until:
	// - All currently buffered events are written to DataStorage, OR
	// - The provided context is cancelled, OR
	// - The store is closed mid-flush (issue #2844 §4): the wait then
	//   ignores ctx cancellation and terminates once the writer either
	//   delivers the pending result or provably exits (writerDone), so a
	//   served durable write is never reported as a failure; total wait is
	//   bounded by Close()'s 30s shutdown timeout
	//
	// Write-verification contract (issue #2844 AC3): a nil return certifies
	// every flushed event is durably written. Events quarantined during the
	// flush (non-retryable 4xx rejection — accepted loss) are disclosed via
	// the returned error, never reported as verified (FedRAMP AU-9).
	//
	// Use cases:
	// - Integration tests: Ensure events are persisted before querying
	// - Graceful shutdown: Flush before Close() (though Close() also flushes)
	// - Critical events: Force immediate persistence for compliance
	//
	// NOTE: This method is primarily for testing. Production code should rely
	// on automatic flushing (FlushInterval) for better performance.
	//
	// Example (integration test):
	//   auditStore.Flush(ctx)  // Force immediate write
	//   events := queryDataStorage(correlationID)  // Now reliable
	Flush(ctx context.Context) error

	// Close flushes remaining events and stops the background worker.
	//
	// This method blocks until all buffered events are written or the max timeout is reached.
	// Call this during graceful shutdown to ensure no events are lost.
	//
	// Returns an error if the flush fails or times out.
	Close() error
}

// DataStorageClient is the interface for writing audit events to the Data Storage Service.
//
// This interface abstracts the HTTP client for the Data Storage Service,
// allowing for easy mocking in tests.
//
// DD-AUDIT-002 V2.0: Updated to use OpenAPI types directly
//
// Implementation: pkg/datastorage/client.DataStorageClient
type DataStorageClient interface {
	// StoreBatch writes a batch of audit events to the Data Storage Service.
	//
	// Returns an error if the write fails. The caller is responsible for retry logic.
	//
	// DD-AUDIT-002 V2.0: Uses OpenAPI-generated types
	StoreBatch(ctx context.Context, events []*ogenclient.AuditEventRequest) error
}

// BufferedAuditStore implements AuditStore with asynchronous buffered writes.
//
// This implementation:
//   - Buffers events in memory (bounded blocking admission, issue #2844 AC1)
//   - Batches events for efficient writes
//   - Retries failed writes with exponential backoff
//   - Flushes partial batches periodically
//   - Isolates non-retryable (4xx-rejected) events into a bounded forensic
//     quarantine by bisection so one poison event cannot wedge the lane
//     (issue #2844 AC2) nor destroy valid batch-mates
//   - Retains retryable-failed batches in memory and reports persistence errors to Flush/Close
//
// Authority: DD-AUDIT-002 (Audit Shared Library Design)
// Related: ADR-032 ("No Audit Loss" - server-side DLQ in DataStorage handles persistence failures)
//
// DD-AUDIT-002 V2.0: Updated to use OpenAPI types directly
// DD-AUDIT-002 V3.0: Removed client-side DLQ (over-engineered, server-side DLQ sufficient)
type BufferedAuditStore struct {
	buffer    chan *ogenclient.AuditEventRequest
	flushChan chan chan error // Channel to signal flush request and receive completion
	client    DataStorageClient
	logger    logr.Logger
	config    Config
	metrics   MetricsLabels
	done      chan struct{}
	wg        sync.WaitGroup
	closed    int32        // Atomic flag to prevent double-close
	bufferMu  sync.RWMutex // Serializes sends with Close's channel close
	// closedCh is closed by Close() right after s.buffer so pending Flush
	// callers wake instead of parking forever on a reply the exiting
	// background writer will never send (issue #2844 §4).
	closedCh chan struct{}
	// writerDone is closed when the background writer goroutine exits. It
	// gives Flush's closed-store wait a provable terminal state (issue #2844
	// adversarial review finding 2): the writer either delivers the pending
	// flush result before exiting, or this close proves it never will.
	writerDone chan struct{}
	// shutdownCh is closed by Close() BEFORE it takes bufferMu's write lock,
	// waking admissions already blocked on a full buffer so Close's seal is
	// never delayed by the admission wait (CodeRabbit #2851, comment
	// 4923531892). Constructor-time init; closed exactly once.
	shutdownCh chan struct{}
	//nolint:containedctx // store-scoped lifecycle context for the background retry/flush
	// loop, not a request-scoped context — reviewed and accepted in
	// GO-ANTIPATTERN-AUDIT-2026-07-01 §6 (context.Context Stored in Struct Fields).
	ctx       context.Context
	ctxCancel context.CancelFunc // Cancel function for store-scoped context

	// Quarantine for non-retryable (4xx-rejected) events (issue #2844 AC2).
	// A non-retryable chunk is evicted from the write lane so one malformed
	// event cannot wedge the lane head-of-line forever; the events are kept
	// here for forensic inspection (bounded; oldest evicted on overflow).
	// Durability classification (#2844 amendment 2): EXPLICIT ACCEPTED LOSS
	// on crash — the quarantine is in-memory only. Durable spillover
	// (disk-backed) is a separate feature; retaining unwritable events in
	// the write lane indefinitely would trade this bounded loss for total
	// lane loss, which is strictly worse under ADR-032.
	quarantineMu sync.Mutex
	quarantine   []*ogenclient.AuditEventRequest

	// Per-event write-verification registry (CodeRabbit #2851): outcomes for
	// events admitted via StoreAuditVerified, tracked independently of the
	// bounded forensic quarantine and consumed by the caller. See verified.go.
	verificationActive int64 // atomic; >0 when any tracked event is in flight
	verificationMu     sync.Mutex
	verification       map[*ogenclient.AuditEventRequest]verificationOutcome

	// Metrics (atomic counters for thread-safe access)
	bufferedCount    int64
	droppedCount     int64
	writtenCount     int64
	failedBatchCount int64
	quarantinedCount int64
	// admissionsWaiting counts StoreAudit calls currently parked in the
	// bounded blocking-admission wait (CodeRabbit #2851,
	// 4932130384/4932130487): producer-entry signal for tests.
	admissionsWaiting int64
}

// quarantineCapacity bounds the in-memory forensic quarantine. On overflow
// the oldest quarantined events are evicted (accepted loss, logged).
const quarantineCapacity = 100

// NewBufferedStore creates a new buffered audit store.
//
// Parameters:
// - client: Data Storage Service client for writing events
// - config: Configuration for buffer size, batch size, flush interval, etc.
// - serviceName: Name of the service using this store (for metrics labels)
// - logger: Structured logger for audit store operations (logr.Logger per DD-005 v2.0)
//
// The store starts a background worker goroutine that:
// - Batches events for efficient writes
// - Flushes partial batches periodically
// - Retries failed writes with exponential backoff
//
// Call Close() during graceful shutdown to flush remaining events.
//
// DD-005 v2.0: Accepts logr.Logger for unified logging interface across all services.
func NewBufferedStore(client DataStorageClient, config Config, serviceName string, logger logr.Logger) (AuditStore, error) {
	if client == nil {
		return nil, fmt.Errorf("client cannot be nil")
	}

	if err := config.Validate(); err != nil {
		logger.Error(err, "Invalid audit config, using defaults")
		config = DefaultConfig()
	}
	// Issue #2844 AC1: apply the default admission-wait bound unless the
	// caller configured one. Zero is the "unset" sentinel (see Config).
	// Oversized values never reach here: Validate() rejects values above
	// MaxAdmissionWaitLimit, so NewBufferedStore falls back to
	// DefaultConfig() — the established convention for invalid config —
	// and the authwebhook constructor fails fast on the webhook-deadline
	// pin (round-2 review finding 3).
	if config.AdmissionWaitLimit <= 0 {
		config.AdmissionWaitLimit = DefaultAdmissionWaitLimit
	}

	storeCtx, storeCancel := context.WithCancel(context.Background())

	store := &BufferedAuditStore{
		buffer:     make(chan *ogenclient.AuditEventRequest, config.BufferSize),
		flushChan:  make(chan chan error, 1), // Buffered to prevent deadlock
		client:     client,
		logger:     logger.WithName("audit-store"),
		config:     config,
		metrics:    MetricsLabels{Service: serviceName},
		done:       make(chan struct{}),
		closedCh:   make(chan struct{}),
		writerDone: make(chan struct{}),
		// CodeRabbit #2851 (4923531892): constructor-time init — a lazy init
		// in Close would race a concurrent admitEvent reading the field.
		shutdownCh: make(chan struct{}),
		ctx:        storeCtx,
		ctxCancel:  storeCancel,
	}

	// Start background worker
	store.wg.Add(1)
	go store.backgroundWriter()

	logger.Info("Audit store initialized",
		"service", serviceName,
		"buffer_size", config.BufferSize,
		"batch_size", config.BatchSize,
		"flush_interval", config.FlushInterval,
		"max_retries", config.MaxRetries,
	)

	return store, nil
}

// StoreAudit adds an event to the buffer.
//
// This method validates the event and adds it to the buffer. The fast path
// is a non-blocking channel send. If the buffer is full, the call blocks up
// to Config.AdmissionWaitLimit (default 5s), honoring the caller's context;
// after the bound the event is rejected with an observable error (issue
// #2844 AC1) — never silently dropped while the store is open.
//
// Returns an error if:
//   - The event fails validation (missing required fields)
//   - The buffer stays full beyond the admission bound (event not accepted,
//     dropped-events metric incremented; the service continues operating)
//   - The store is closed (event not accepted)
func (s *BufferedAuditStore) StoreAudit(ctx context.Context, event *ogenclient.AuditEventRequest) error {
	if event == nil {
		return fmt.Errorf("audit event is nil")
	}

	s.logger.V(2).Info("StoreAudit called",
		"event_type", event.EventType,
		"event_action", event.EventAction,
		"correlation_id", event.CorrelationID,
		"buffer_capacity", cap(s.buffer),
		"buffer_current_size", len(s.buffer))

	// Validate event using OpenAPI spec validation (DD-AUDIT-002 V2.0)
	if err := ValidateAuditEventRequest(event); err != nil {
		s.logger.Error(err, "Invalid audit event (OpenAPI validation)")
		return fmt.Errorf("invalid audit event: %w", err)
	}

	// F-3 SOC2 Fix: Validate event_type matches EventData discriminator (prevents spec drift).
	// Allow empty EventData.Type for event types that don't yet have a matching OpenAPI
	// discriminator variant (e.g., interactive.started/completed, session.suspended/resumed).
	// These events carry their semantics in the outer fields (event_type, session_id, etc.).
	if event.EventData.Type != "" && event.EventType != string(event.EventData.Type) {
		return fmt.Errorf("event_type mismatch: outer=%q, EventData.Type=%q — "+
			"add event type to OpenAPI spec discriminator and use matching constructor",
			event.EventType, event.EventData.Type)
	}

	// Serialize the closed check/send with Close's channel close. The atomic
	// flag alone cannot prevent a send-on-closed-channel race between the check
	// and the subsequent send.
	//
	// CodeRabbit #2851 (comment 4923531892, verdict 4933844705): this RLock
	// section MUST stay non-blocking — Close()'s seal (bufferMu.Lock) waits on
	// it, so anything blocking here (notably logger calls) would break the
	// absolute 30s shutdown deadline. admitEvent therefore performs ONLY
	// atomic ops, channel sends, and metric records (atomic-cheap) under the
	// RLock; ALL logging happens after the RUnlock below, keyed on the
	// returned outcome. The drop-accounting increments stay under the RLock
	// (released before Close's Lock is granted) so Close's disclosure
	// observes them.
	s.bufferMu.RLock()
	outcome, err := s.admitEvent(ctx, event)
	s.bufferMu.RUnlock()

	switch outcome {
	case admitEventError:
		// Validation/closed-path failures already logged by their outcome
		// branches or carry detail in err; no additional outcome-specific
		// logging here (the caller returned err below).
	case admitEventBuffered:
		s.logger.V(2).Info("Event buffered successfully",
			"event_type", event.EventType,
			"correlation_id", event.CorrelationID,
			"total_buffered", atomic.LoadInt64(&s.bufferedCount))
	case admitEventBufferedAfterWait:
		s.logger.V(2).Info("Event buffered after bounded admission wait",
			"event_type", event.EventType,
			"correlation_id", event.CorrelationID,
			"total_buffered", atomic.LoadInt64(&s.bufferedCount))
	case admitEventDroppedClosed:
		s.logger.Error(nil, "Audit store closed; event was not accepted",
			"event_type", event.EventType,
			"correlation_id", event.CorrelationID)
	case admitEventDroppedShutdown:
		// CodeRabbit #2851 (4923531892): logging happens OUTSIDE the RLock —
		// a blocked logger must never delay Close's seal.
		s.logger.Info("Audit buffer full; admission aborted by store shutdown",
			"event_type", event.EventType,
			"correlation_id", event.CorrelationID,
			"dropped_count", atomic.LoadInt64(&s.droppedCount))
	case admitEventDroppedCtxDone:
		s.logger.Info("Audit buffer full; admission abandoned, caller context done",
			"event_type", event.EventType,
			"correlation_id", event.CorrelationID,
			"admission_wait_limit", s.config.AdmissionWaitLimit,
			"dropped_count", atomic.LoadInt64(&s.droppedCount))
	case admitEventDroppedWaitLimit:
		s.logger.Info("Audit buffer full; admission wait limit exceeded, event rejected",
			"event_type", event.EventType,
			"correlation_id", event.CorrelationID,
			"admission_wait_limit", s.config.AdmissionWaitLimit,
			"dropped_count", atomic.LoadInt64(&s.droppedCount))
	}
	return err
}

// admitOutcome labels admitEvent's result so StoreAudit can log AFTER
// releasing the buffer read-lock (CodeRabbit #2851, comment 4933844705:
// nothing blocking may run under the RLock — Close's seal waits on it).
type admitOutcome int

const (
	admitEventError admitOutcome = iota // validation/closed-path failure; err carries detail
	admitEventBuffered
	admitEventBufferedAfterWait
	admitEventDroppedClosed
	admitEventDroppedCtxDone
	admitEventDroppedShutdown
	admitEventDroppedWaitLimit
)

// admitEvent performs the buffer admission for a validated event
// (issue #2844 AC1, BR-AUDIT-005 / ADR-032 admission durability).
//
// The fast path is a non-blocking channel send. When the buffer is full,
// admission blocks up to Config.AdmissionWaitLimit for space, honoring the
// caller's context — mirroring the BoundedDSAuditStore precedent (#2769).
// On exhaustion the event is rejected with an observable error and the
// dropped-events metric — bounded, so in-request callers (authwebhook
// admission handlers) can never be parked indefinitely.
//
// A nil ctx (defensive) degrades to Background so the select has a valid
// Done channel.
//
// CodeRabbit #2851 (comment 4933844705): this method runs under the
// buffer read-lock and therefore performs ONLY atomic ops, channel sends,
// and metric records — NO logger calls. The caller logs after RUnlock,
// keyed on the returned outcome; a blocked logger can never delay
// Close()'s seal or break the absolute 30s shutdown deadline.
//
//nolint:contextcheck // nil-ctx hardening only: no new context is created
func (s *BufferedAuditStore) admitEvent(ctx context.Context, event *ogenclient.AuditEventRequest) (admitOutcome, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	// Check if store is closed before sending (prevents panic during test
	// cleanup). The drop accounting happens under the caller's RLock
	// (released before Close's Lock is granted) so Close's disclosure
	// observes it.
	if atomic.LoadInt32(&s.closed) == 1 {
		atomic.AddInt64(&s.droppedCount, 1)
		s.metrics.RecordDropped()
		return admitEventDroppedClosed, fmt.Errorf("audit store is closed: event was not accepted")
	}

	select {
	case s.buffer <- event:
		// ✅ Event buffered successfully
		atomic.AddInt64(&s.bufferedCount, 1)
		return admitEventBuffered, nil

	default:
		// ⚠️ Buffer full — fall through to bounded blocking admission.
	}

	timer := time.NewTimer(s.config.AdmissionWaitLimit)
	defer timer.Stop()

	// CodeRabbit #2851 (comments 4932130384/4932130487): PRODUCER-ENTRY
	// SIGNAL — increment the wait counter for the whole bounded-wait
	// select so tests can PROVE an admission goroutine reached the
	// full-buffer wait before cancelling a context or starting Close
	// (a Consistently window alone cannot distinguish "blocked" from
	// "not yet scheduled"). Atomic-cheap: safe under the RLock.
	atomic.AddInt64(&s.admissionsWaiting, 1)
	defer atomic.AddInt64(&s.admissionsWaiting, -1)

	select {
	case s.buffer <- event:
		atomic.AddInt64(&s.bufferedCount, 1)
		return admitEventBufferedAfterWait, nil

	case <-ctx.Done():
		atomic.AddInt64(&s.droppedCount, 1)
		s.metrics.RecordDropped()
		return admitEventDroppedCtxDone, fmt.Errorf("audit buffer full: admission abandoned, caller context done: %w", ctx.Err())

	case <-s.shutdownCh:
		// CodeRabbit #2851 (comment 4923531892): Close() started while this
		// admission was blocked on the full buffer. Abort promptly so the
		// seal is never delayed; the increment happens under this
		// goroutine's RLock (released before Close's Lock is granted), so
		// Close's loss disclosure observes it.
		atomic.AddInt64(&s.droppedCount, 1)
		s.metrics.RecordDropped()
		return admitEventDroppedShutdown, fmt.Errorf("audit admission aborted by store shutdown (correlation_id=%s)", event.CorrelationID)

	case <-timer.C:
		atomic.AddInt64(&s.droppedCount, 1)
		s.metrics.RecordDropped()
		return admitEventDroppedWaitLimit, fmt.Errorf("audit buffer full: admission wait limit %s exceeded (correlation_id=%s)",
			s.config.AdmissionWaitLimit, event.CorrelationID)
	}
}

// Flush forces an immediate write of all buffered events to DataStorage.
//
// This method is useful for:
// - Integration tests: Ensure events are persisted before querying
// - Graceful shutdown preparation: Flush before Close()
// - Critical events: Force immediate persistence
//
// Implementation:
// - Sends flush signal to background writer
// - Waits for flush completion or context cancellation
// - Does not stop the background writer (unlike Close())
//
// Note: Store continues accepting new events after Flush() completes.
// The wait prefers an already-delivered flush result over context
// cancellation or store closure (issue #2844 §4), and terminates in every
// reachable state via the delivered result, ctx cancellation, or the
// writer's provable exit (writerDone).
func (s *BufferedAuditStore) Flush(ctx context.Context) error {
	// Check if store is closed
	if atomic.LoadInt32(&s.closed) == 1 {
		return fmt.Errorf("audit store is closed")
	}

	s.logger.V(2).Info("🔄 Explicit flush requested")

	// Create response channel
	done := make(chan error, 1)

	// Send flush request to background writer
	select {
	case s.flushChan <- done:
		// Flush request sent successfully
	case <-ctx.Done():
		return fmt.Errorf("flush cancelled: %w", ctx.Err())

	case <-s.writerDone:
		// CodeRabbit #2851: a caller parked on a FULL flushChan (cap 1)
		// after the writer exited would never be served. Prefer a delivered
		// result if the request raced through and was served before exit;
		// otherwise fail observably — Close's shutdown drain owns the
		// remaining events.
		if err, ok := readyFlushResult(done); ok {
			return s.reportFlushResult(err, flushResultAfterStoreClose)
		}
		return fmt.Errorf("audit store closed during flush; shutdown drain takes over remaining events")
	}

	return s.waitFlushResult(done, ctx)
}

// waitFlushResult waits for the background writer's flush result, preferring
// an already-delivered result over ctx cancellation or store closure
// (issue #2844 §4 spurious Flush error; adversarial review findings 2 & 7).
//
// A ctx cancelled after the write durably completed must not fabricate a
// failure, and a store closed while the writer is still serving the flush
// must not give up on an arbitrary timer: it waits for the writer to either
// deliver the result or provably exit (writerDone).
func (s *BufferedAuditStore) waitFlushResult(done chan error, ctx context.Context) error {
	select {
	case err := <-done:
		return s.reportFlushResult(err, flushResultDelivered)

	case <-ctx.Done():
		// Prefer an already-delivered result: a cancelled context must not
		// win over a durable write that already completed.
		if err, ok := readyFlushResult(done); ok {
			return s.reportFlushResult(err, flushResultAfterContextCancel)
		}
		return fmt.Errorf("flush timeout: %w", ctx.Err())

	case <-s.closedCh:
		// Store closed mid-flush: the writer may still be serving this very
		// flush. Wait for a provable terminal state — the delivered result,
		// the writer's exit, or the caller's context giving up — never an
		// arbitrary grace window (CodeRabbit #2851: ctx stays live here).
		select {
		case err := <-done:
			return s.reportFlushResult(err, flushResultAfterStoreClose)
		case <-ctx.Done():
			// Prefer an already-delivered result over cancellation, as above.
			if err, ok := readyFlushResult(done); ok {
				return s.reportFlushResult(err, flushResultAfterContextCancel)
			}
			return fmt.Errorf("flush timeout while store closing: %w", ctx.Err())
		case <-s.writerDone:
			// The writer has exited. A result already delivered wins; a
			// request still queued on flushChan is provably unserved — its
			// events were drained by handleShutdown, so Close's shutdown
			// drain owns them now.
			if err, ok := readyFlushResult(done); ok {
				return s.reportFlushResult(err, flushResultAfterStoreClose)
			}
			return fmt.Errorf("audit store closed during flush; shutdown drain takes over remaining events")
		}
	}
}

// readyFlushResult returns the flush result if one has already been
// delivered, without blocking (issue #2844 §4 prefer-done semantics).
func readyFlushResult(done chan error) (error, bool) {
	select {
	case err := <-done:
		return err, true
	default:
		return nil, false
	}
}

// flushResultContext annotates the flush-result log when the result arrived
// despite cancellation or closure (CodeRabbit #2851, comment 4922874575:
// CWE-117 — message strings are compile-time literals selected by a switch,
// never built by concatenating with runtime values).
type flushResultContext int

const (
	// flushResultDelivered is the plain path: the result arrived normally.
	flushResultDelivered flushResultContext = iota
	// flushResultAfterStoreClose: the result arrived after the store closed.
	flushResultAfterStoreClose
	// flushResultAfterContextCancel: the result arrived after ctx cancelled.
	flushResultAfterContextCancel
)

// quarantineDisclosureMessage returns the literal Info-level log message for
// an accepted-loss disclosure that arrived in the given context.
func quarantineDisclosureMessage(c flushResultContext) string {
	switch c {
	case flushResultAfterStoreClose:
		return "⚠️ Flush completed with quarantined events (store closed after completion)"
	case flushResultAfterContextCancel:
		return "⚠️ Flush completed with quarantined events (context cancelled after completion)"
	default:
		return "⚠️ Flush completed with quarantined events"
	}
}

// flushCompletedMessage returns the literal V(2) success log message for a
// flush that completed in the given context.
func flushCompletedMessage(c flushResultContext) string {
	switch c {
	case flushResultAfterStoreClose:
		return "✅ Explicit flush completed (store closed after completion)"
	case flushResultAfterContextCancel:
		return "✅ Explicit flush completed (context cancelled after completion)"
	default:
		return "✅ Explicit flush completed"
	}
}

// reportFlushResult logs and wraps a delivered flush result. ctxKind annotates
// the success log when the result arrived despite cancellation/closure.
func (s *BufferedAuditStore) reportFlushResult(err error, ctxKind flushResultContext) error {
	if err != nil {
		var retained *retainedWriteFailureError
		if errors.As(err, &retained) {
			// Mixed outcome (round-6 finding 3): a retryable write failure
			// AND a quarantine disclosure. The unwritten remainder is
			// retained — this is a failure, logged and wrapped as one.
			s.logger.Error(err, "❌ Flush failed with quarantined events; unwritten events retained for retry",
				"quarantined_during_flush", retained.quarantined)
			return fmt.Errorf("flush failed: %w", err)
		}
		if errors.Is(err, ErrQuarantinedDuringFlush) {
			// Accepted-loss disclosure, NOT a write failure: the surviving
			// events of this flush are durably written (round-5 finding 2).
			// Log accurately and return the disclosure as-is so callers can
			// distinguish it from a retryable failure via errors.Is.
			s.logger.Info(quarantineDisclosureMessage(ctxKind),
				"error", err)
			return err
		}
		s.logger.Error(err, "❌ Flush failed")
		return fmt.Errorf("flush failed: %w", err)
	}
	s.logger.V(2).Info(flushCompletedMessage(ctxKind))
	return nil
}

// closeDrainBudget is the ABSOLUTE shutdown budget: Close()'s seal
// (shutdown signal + buffer close) and writer drain together may not
// exceed this, measured from Close() entry (CodeRabbit #2851, comment
// 4923531892). Keep aligned with MaxAdmissionWaitLimit's deployment
// guidance in config.go (terminationGracePeriodSeconds ≥ 30s).
const closeDrainBudget = 30 * time.Second

// drainBudgetRemaining returns the portion of Close()'s drain budget left
// measured from Close() ENTRY (CodeRabbit #2851, comment 4923531892: the
// absolute shutdown deadline). Pre-seal work (shutdown signal + buffer
// close waiting out any admission's RLock) consumes the same window, so
// the drain timer gets only what remains — flooring at zero so a
// budget-exhausted seal times the drain out immediately instead of
// restarting a fresh 30s window.
func drainBudgetRemaining(entry time.Time) time.Duration {
	remaining := closeDrainBudget - time.Since(entry)
	if remaining < 0 {
		return 0
	}
	return remaining
}

// Close flushes remaining events and stops the background worker.
//
// This method blocks until all buffered events are written or the 30s
// budget from Close() entry is exhausted — the seal (shutdown signal +
// buffer close) and the writer drain share one absolute window
// (CodeRabbit #2851, 4923531892). Call this during graceful shutdown to
// ensure no events are lost. Safe to call multiple times (idempotent).
//
// Close returns an error disclosing any admission rejections (dropped),
// unacknowledged retained batches (failed), or quarantined events
// (non-retryable DataStorage rejections — explicit accepted loss, issue
// #2844), so callers can observe every loss class at shutdown
// (ADR-032 GAP-12, FedRAMP AU-9).
func (s *BufferedAuditStore) Close() error {
	// Pre-budget logging (CodeRabbit #2851, verdict 4934599496): the
	// opening log runs BEFORE the deadline clock starts so a stalled
	// logger cannot consume the 30s budget. The already-closed no-op log
	// likewise sits outside the window. BOUND SCOPE: the budget covers
	// the seal + drain wait — the only by-design unbounded operation.
	// Pathological logger stalls AFTER the budget decision (the summary
	// or timeout logs) delay Close's return but not the decision: the
	// writer was stopped or ctxCancel'd within budget. A logger that
	// blocks indefinitely wedges the entire process, not just shutdown —
	// out of scope for this deadline (see MaxAdmissionWaitLimit doc).
	s.logger.Info("Closing audit store, flushing remaining events")

	// ABSOLUTE shutdown deadline (CodeRabbit #2851, comment 4923531892):
	// the 30s budget starts here and spans BOTH the seal below (shutdown
	// signal + buffer close) and the drain wait — pre-seal work consumes
	// the same window, so the total shutdown wait is bounded absolutely
	// from this point, never seal-entry + 30s.
	entry := time.Now()

	// Check if already closed (atomic operation)
	if !atomic.CompareAndSwapInt32(&s.closed, 0, 1) {
		s.logger.V(1).Info("Audit store already closed, skipping")
		return nil
	}

	// CodeRabbit #2851 (comment 4923531892): signal shutdown to admissions
	// ALREADY blocked on a full buffer BEFORE taking the write lock, so the
	// seal below is never delayed by the admission wait (previously up to
	// AdmissionWaitLimit). The blocked admissions observe shutdownCh in
	// admitEvent, count as dropped (Close's disclosure sees the increment:
	// it happens under their RLock, released before this Lock is granted),
	// and return promptly. New admissions fail fast at the closed check.
	close(s.shutdownCh)

	// Close buffer FIRST (signals background writer to drain remaining events and stop).
	// IMPORTANT: Do NOT cancel the store context yet -- the background writer's shutdown
	// flush needs a valid context to write the final batch to DataStorage.
	// Previously, ctxCancel() was called before close(s.buffer), which caused the
	// shutdown flush to fail with "context canceled" and increment failedBatchCount.
	s.bufferMu.Lock()
	close(s.buffer)
	s.bufferMu.Unlock()
	// Issue #2844 §4: wake any Flush parked on a reply this store will
	// never send (the background writer exits once it observes the closed
	// buffer channel).
	close(s.closedCh)

	// Wait for background worker to finish (with timeout)
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		// Background worker finished -- NOW cancel the store context for cleanup
		s.ctxCancel()

		dropped := atomic.LoadInt64(&s.droppedCount)
		failedBatches := atomic.LoadInt64(&s.failedBatchCount)
		quarantined := atomic.LoadInt64(&s.quarantinedCount)

		s.logger.Info("Audit store closed",
			"buffered_count", atomic.LoadInt64(&s.bufferedCount),
			"written_count", atomic.LoadInt64(&s.writtenCount),
			"dropped_count", dropped,
			"failed_batch_count", failedBatches,
			"quarantined_count", quarantined,
		)

		// GAP-12: ADR-032 requires callers to know if events were lost.
		// Every observed shutdown loss class is disclosed together
		// (CodeRabbit #2851): no single class may mask another.
		var lossErrs []error
		if dropped > 0 {
			lossErrs = append(lossErrs, fmt.Errorf("%d dropped events", dropped))
		}
		if failedBatches > 0 {
			lossErrs = append(lossErrs, fmt.Errorf("%d failed batches", failedBatches))
		}
		// Issue #2844 AC2 (issuecomment-7714722748 item 1): quarantine is an
		// explicit accepted-loss, so Close() must disclose it to the caller —
		// observable, never silent (FedRAMP AU-9).
		if quarantined > 0 {
			lossErrs = append(lossErrs, fmt.Errorf("%d quarantined events (non-retryable DataStorage rejections; explicit accepted loss, issue #2844)", quarantined))
		}
		if len(lossErrs) > 0 {
			return fmt.Errorf("audit store closed with %w", errors.Join(lossErrs...))
		}
		return nil

	case <-time.After(drainBudgetRemaining(entry)):
		// Timeout waiting for background worker -- cancel context to abort any stuck retries
		s.ctxCancel()
		s.logger.Error(nil, "Timeout waiting for audit store to close",
			"dropped_count", atomic.LoadInt64(&s.droppedCount),
			"failed_batch_count", atomic.LoadInt64(&s.failedBatchCount),
			"quarantined_count", atomic.LoadInt64(&s.quarantinedCount),
		)
		// CodeRabbit #2851 NIT: disclose every observed loss class on the
		// timeout path too — a timeout-with-quarantine shutdown must not
		// present as a bare timeout. Retained events may or may not have
		// been written before cancellation; the timeout error says so.
		return fmt.Errorf("timeout waiting for audit store to close (dropped=%d failed_batches=%d quarantined=%d)",
			atomic.LoadInt64(&s.droppedCount),
			atomic.LoadInt64(&s.failedBatchCount),
			atomic.LoadInt64(&s.quarantinedCount))
	}
}

// backgroundWriter runs in a separate goroutine and handles batching and writing.
//
// This worker:
//   - Batches events for efficient writes (up to BatchSize)
//   - Flushes partial batches periodically (every FlushInterval)
//   - Retries failed writes with exponential backoff (up to MaxRetries)
//   - Retains batches after max retries so persistence failure is observable and
//     retryable rather than silently discarded
//
// auditWriterLoopState tracks the mutable state threaded through
// backgroundWriter's select loop iterations (batch contents and flush timing).
type auditWriterLoopState struct {
	batch         []*ogenclient.AuditEventRequest
	lastFlushTime time.Time
	tickCount     int
	startTime     time.Time
}

// maxDataStorageAuditBatchSize is the DataStorage API default limit for
// POST /api/v1/audit/events/batch (BR-STORAGE-043, Issue #667).
const maxDataStorageAuditBatchSize = 500

func (s *BufferedAuditStore) backgroundWriter() {
	defer s.wg.Done()
	// Issue #2844 (adversarial review finding 2): closing writerDone lets a
	// Flush woken by store closure wait for a provable terminal state — the
	// writer either delivers the pending flush result (send to done happens
	// before this close) or has exited for good — instead of an arbitrary
	// grace timer that can fabricate a failure for a durable write.
	defer close(s.writerDone)

	ticker := time.NewTicker(s.config.FlushInterval)
	defer ticker.Stop()

	state := &auditWriterLoopState{startTime: time.Now()}
	state.lastFlushTime = state.startTime

	// DEBUG: Log when background writer starts (RO Team request - Dec 27, 2025)
	s.logger.Info("🚀 Audit background writer started",
		"flush_interval", s.config.FlushInterval,
		"batch_size", s.config.BatchSize,
		"buffer_size", s.config.BufferSize,
		"start_time", state.startTime.Format(time.RFC3339Nano))

	state.batch = make([]*ogenclient.AuditEventRequest, 0, s.config.BatchSize)

	for {
		select {
		case event, ok := <-s.buffer:
			if !ok {
				s.handleShutdown(state)
				return
			}
			s.handleBufferedEvent(state, event)
		case tickTime := <-ticker.C:
			s.handleFlushTick(state, tickTime)
		case done := <-s.flushChan:
			s.handleExplicitFlush(state, done)
		}
	}
}

// handleShutdown flushes any remaining batched events when the buffer
// channel is closed, then logs final background-writer statistics.
func (s *BufferedAuditStore) handleShutdown(state *auditWriterLoopState) {
	if len(state.batch) > 0 {
		batchSizeBeforeFlush := len(state.batch)
		s.logger.V(1).Info("🛑 Flushing remaining events on shutdown",
			"batch_size", batchSizeBeforeFlush)
		// CodeRabbit #2851 (4922874586): separate durably-written from
		// quarantined in the consumed count (both branches).
		quarantinedBefore := atomic.LoadInt64(&s.quarantinedCount)
		written, err := s.writeBatchWithRetry(state.batch)
		if written > 0 {
			state.batch = state.batch[written:]
		}
		quarantineDelta := atomic.LoadInt64(&s.quarantinedCount) - quarantinedBefore
		if err != nil {
			s.logger.Error(err, "Shutdown audit flush failed; events remain unacknowledged",
				"durably_flushed_count", written-int(quarantineDelta),
				"quarantined_during_flush", quarantineDelta)
		} else {
			s.logger.Info("✅ Shutdown flush completed",
				"durably_flushed_count", written-int(quarantineDelta),
				"quarantined_during_flush", quarantineDelta)
		}
	}
	s.logger.Info("🛑 Audit background writer stopped",
		"total_runtime", time.Since(state.startTime),
		"total_ticks", state.tickCount)
}

// handleBufferedEvent appends a newly received event to the batch and
// flushes immediately once the batch reaches its configured size.
func (s *BufferedAuditStore) handleBufferedEvent(state *auditWriterLoopState, event *ogenclient.AuditEventRequest) {
	// FIX: Moved inside case block - was incorrectly un-indented, causing events to be dropped
	state.batch = append(state.batch, event)

	if len(state.batch) < s.config.BatchSize {
		return
	}

	// Capture size BEFORE flushing (AA Team: prevent misleading logs)
	batchSizeBeforeFlush := len(state.batch)
	bufferUtilizationBeforeFlush := len(s.buffer)
	timeSinceLastFlush := time.Since(state.lastFlushTime)

	s.logger.V(2).Info("📦 Batch-full flush triggered",
		"batch_size", batchSizeBeforeFlush,
		"buffer_utilization", bufferUtilizationBeforeFlush,
		"time_since_last_flush", timeSinceLastFlush)
	// CodeRabbit #2851 (4922874586): separate durably-written from
	// quarantined in the consumed count — a quarantine delta is possible in
	// both the success and error branches.
	quarantinedBefore := atomic.LoadInt64(&s.quarantinedCount)
	written, err := s.writeBatchWithRetry(state.batch)
	if written > 0 {
		state.batch = state.batch[written:]
	}
	quarantineDelta := atomic.LoadInt64(&s.quarantinedCount) - quarantinedBefore
	if err != nil {
		// Keep the batch for a later tick/explicit Flush. Clearing it here
		// would turn a transient DataStorage failure into silent audit loss.
		s.logger.Error(err, "Audit batch flush failed; retaining unsent events for retry",
			"durably_flushed_count", written-int(quarantineDelta),
			"quarantined_during_flush", quarantineDelta)
		return
	}
	state.lastFlushTime = time.Now()
	s.logger.V(2).Info("✅ Batch-full flush completed",
		"durably_flushed_count", written-int(quarantineDelta),
		"quarantined_during_flush", quarantineDelta,
		"batch_size_after_flush", len(state.batch),
		"buffer_utilization_after_flush", len(s.buffer))
}

// handleFlushTick logs periodic timer diagnostics and flushes any partial
// batch when the flush-interval ticker fires.
func (s *BufferedAuditStore) handleFlushTick(state *auditWriterLoopState, tickTime time.Time) {
	state.tickCount++
	timeSinceLastFlush := time.Since(state.lastFlushTime)
	expectedInterval := s.config.FlushInterval
	drift := timeSinceLastFlush - expectedInterval

	// Capture batch size BEFORE any flushing (AA Team: prevent misleading logs)
	// This prevents the "batch_size: 0" confusion that occurred when logging AFTER flush
	batchSizeBeforeFlush := len(state.batch)
	bufferUtilizationBeforeFlush := len(s.buffer)

	// V(2): Demoted from V(1) — per-second ticks drown real signals in
	// E2E/debug logs. Enable with -v=2 when diagnosing flush timing delays.
	s.logger.V(2).Info("⏰ Timer tick received",
		"tick_number", state.tickCount,
		"batch_size_before_flush", batchSizeBeforeFlush,
		"buffer_utilization", bufferUtilizationBeforeFlush,
		"expected_interval", expectedInterval,
		"actual_interval", timeSinceLastFlush,
		"drift", drift,
		"tick_time", tickTime.Format(time.RFC3339Nano))

	// Warn if tick drift exceeds 5x expected interval (genuine scheduling issue)
	if timeSinceLastFlush > expectedInterval*5 {
		s.logger.Error(nil, "🚨 TIMER BUG DETECTED: Tick interval significantly exceeded expected",
			"expected_interval", expectedInterval,
			"actual_interval", timeSinceLastFlush,
			"drift", drift,
			"drift_multiplier", float64(timeSinceLastFlush)/float64(expectedInterval))
	}

	if batchSizeBeforeFlush == 0 {
		// Timer fired but no events to flush
		s.logger.V(2).Info("⏱️  Timer tick (no events to flush)",
			"buffer_utilization", bufferUtilizationBeforeFlush,
			"time_since_last_flush", timeSinceLastFlush)
		state.lastFlushTime = time.Now()
		return
	}

	s.logger.V(2).Info("⏱️  Timer-based flush triggered",
		"batch_size", batchSizeBeforeFlush,
		"buffer_utilization", bufferUtilizationBeforeFlush,
		"time_since_last_flush", timeSinceLastFlush)
	// CodeRabbit #2851 (4922874586): separate durably-written from
	// quarantined in the consumed count (both branches).
	quarantinedBefore := atomic.LoadInt64(&s.quarantinedCount)
	written, err := s.writeBatchWithRetry(state.batch)
	if written > 0 {
		state.batch = state.batch[written:]
	}
	quarantineDelta := atomic.LoadInt64(&s.quarantinedCount) - quarantinedBefore
	if err != nil {
		// Keep the batch in memory so a subsequent tick or Flush can retry it.
		s.logger.Error(err, "Audit timer flush failed; retaining unsent events for retry",
			"durably_flushed_count", written-int(quarantineDelta),
			"quarantined_during_flush", quarantineDelta)
		return
	}
	state.lastFlushTime = time.Now()
	s.logger.V(2).Info("✅ Timer-based flush completed",
		"durably_flushed_count", written-int(quarantineDelta),
		"quarantined_during_flush", quarantineDelta,
		"batch_size_after_flush", len(state.batch),
		"buffer_utilization_after_flush", len(s.buffer))
}

// handleExplicitFlush drains any events waiting in the buffer channel into
// the batch and writes it immediately, signaling completion via done.
// Explicit flushes are typically requested by tests or graceful shutdown prep.
func (s *BufferedAuditStore) handleExplicitFlush(state *auditWriterLoopState, done chan<- error) {
	initialBatchSize := len(state.batch)
	initialBufferSize := len(s.buffer)

	s.logger.V(2).Info("🔄 Processing explicit flush request",
		"batch_size_before_drain", initialBatchSize,
		"buffer_size_before_drain", initialBufferSize)

	// BUG FIX (SP-AUDIT-001): Drain s.buffer channel into batch BEFORE flushing
	// The explicit flush was only writing the batch array, missing events in s.buffer channel
	// This caused test failures where events were "buffered successfully" but never written
	//
	// Issue #2844 §4: the drain observes a closed buffer channel (ok=false)
	// and terminates — without the ok-check it would receive nil events
	// forever, hot-spinning with unbounded memory growth and wedging the
	// writer goroutine.
	drainedCount := s.drainBuffer(state)

	if drainedCount > 0 {
		s.logger.V(2).Info("🔄 Drained buffer channel into batch",
			"drained_count", drainedCount,
			"batch_size_after_drain", len(state.batch),
			"buffer_size_after_drain", len(s.buffer))
	}

	if len(state.batch) == 0 {
		s.logger.V(2).Info("✅ Explicit flush completed (no events to flush)",
			"buffer_was_empty", initialBufferSize == 0)
		done <- nil // Signal success (nothing to flush)
		return
	}

	// Issue #2844 (adversarial review round 4, finding 1): an explicit Flush
	// is a write-VERIFICATION contract (AC3: EM's RecordAssessmentCompleted,
	// WFE's storeMandatoryAudit). If events from this flush were quarantined
	// (non-retryable 4xx rejection — accepted loss), returning nil would
	// certify an unpersisted event as verified. Disclose the quarantine delta
	// via ErrQuarantinedDuringFlush; the write of the surviving events still
	// succeeded, so this is a disclosure, not a retry signal (BR-AUDIT-005,
	// FedRAMP AU-9).
	quarantinedBefore := atomic.LoadInt64(&s.quarantinedCount)

	written, err := s.writeBatchWithRetry(state.batch)
	if written > 0 {
		state.batch = state.batch[written:]
	}
	// `written` counts consumed events (durably written + quarantined); the
	// durably-written count is written - quarantineDelta (round-5 finding 4).
	quarantineDelta := atomic.LoadInt64(&s.quarantinedCount) - quarantinedBefore

	if err == nil {
		state.lastFlushTime = time.Now()
		if quarantineDelta > 0 {
			err = fmt.Errorf("flush completed with %d %w (non-retryable DataStorage rejection; accepted loss, issue #2844)",
				quarantineDelta, ErrQuarantinedDuringFlush)
			// V(1) disclosure, not an Error: reportFlushResult re-logs the
			// delivered result with the final classification (accepted-loss
			// disclosures are Info there per the round-5 adjudication).
			s.logger.V(1).Info("⚠️ Explicit flush completed with quarantined events; surviving writes are durable",
				"quarantined_during_flush", quarantineDelta,
				"durably_flushed_count", written-int(quarantineDelta),
				"consumed_count", written)
		} else {
			s.logger.V(2).Info("✅ Explicit flush completed",
				"flushed_count", written,
				"drained_from_buffer", drainedCount,
				"buffer_size_after", len(s.buffer))
		}
	} else if quarantineDelta > 0 {
		// Mixed outcome (round-5 finding 1): a retryable failure AND a
		// quarantine in the same flush. Both facts must reach the caller —
		// the write failure for retry, the quarantine for loss accounting.
		// The typed wrapper (round-6 finding 3) keeps both reachable via
		// errors.Is/As so reportFlushResult and StoreAuditVerified classify
		// it as a write failure, not a pure disclosure.
		err = &retainedWriteFailureError{cause: err, quarantined: quarantineDelta}
	}
	done <- err
}

// ErrQuarantinedDuringFlush is wrapped into every Flush error that discloses
// events quarantined during that flush (non-retryable DataStorage rejection —
// explicit accepted loss, issue #2844).
//
// The sentinel establishes ONLY that a quarantine occurred during the
// flush — never, by itself, that the other writes succeeded (CodeRabbit
// #2851, 4930338129: errors.Is also matches the MIXED shape below).
// Interpretation by shape:
//
//   - PURE disclosure (errors.Is matches, IsRetainedWriteFailure is
//     false): the NON-quarantined events of that flush are durably
//     written. Quarantined events are accepted loss, already observable
//     via the quarantine log, audit_events_quarantined_total, and
//     Close()'s disclosure. Retrying cannot help and re-emitting the
//     quarantined events would repeat the same 4xx rejection
//     (BR-AUDIT-005, FedRAMP AU-9).
//
//   - MIXED shape (retainedWriteFailureError): a quarantine AND a
//     retryable write failure in one flush — the unwritten remainder is
//     retained and still needs a retry. Callers outside this package
//     distinguish the shapes with the PUBLIC predicate
//     IsRetainedWriteFailure (the internal error type is not exported),
//     or use StoreAuditVerified, which classifies by the event's own
//     fate, before acting on the sentinel.
var ErrQuarantinedDuringFlush = errors.New("events quarantined during flush")

// IsRetainedWriteFailure reports whether a Flush error is a MIXED outcome:
// a retryable write failure (the unwritten suffix stays retained in the
// batch and still needs a retry) AND an ErrQuarantinedDuringFlush
// disclosure, in one error (CodeRabbit #2851, 4929851032).
//
// errors.Is(err, ErrQuarantinedDuringFlush) matches BOTH the pure
// accepted-loss disclosure and this mixed shape; this predicate is the
// public way for callers outside pkg/audit to tell them apart (the
// internal error type is not nameable outside the package):
//
//   - IsRetainedWriteFailure(err) == true  → retry the unwritten suffix;
//     the quarantined events are accepted loss either way.
//   - IsRetainedWriteFailure(err) == false (and errors.Is sentinel matched)
//     → pure disclosure: every non-quarantined event of that flush is
//     durably written; nothing needs a retry.
func IsRetainedWriteFailure(err error) bool {
	var retained *retainedWriteFailureError
	return errors.As(err, &retained)
}

// retainedWriteFailureError marks a flush error carrying BOTH a retryable
// write failure (the unwritten remainder stays retained in the batch) AND a
// quarantine disclosure (round-6 review finding 3). It lets
// reportFlushResult and StoreAuditVerified classify the mixed outcome as a
// write failure — not a pure accepted-loss disclosure — while the Unwrap
// chain keeps both the underlying cause and the ErrQuarantinedDuringFlush
// sentinel reachable via errors.Is/As.
type retainedWriteFailureError struct {
	cause       error
	quarantined int64
}

func (e *retainedWriteFailureError) Error() string {
	return fmt.Sprintf("%s; %d events quarantined during flush (accepted loss, issue #2844)",
		e.cause.Error(), e.quarantined)
}

func (e *retainedWriteFailureError) Unwrap() []error {
	return []error{e.cause, ErrQuarantinedDuringFlush}
}

// writeBatchWithRetryBackoff configures the exponential backoff (with jitter)
// applied between retry attempts in writeBatchWithRetry.
//
// DD-AUDIT-003: This is application-level retry, intentionally NOT wrapped by
// pkg/shared/transport.RetryTransport (see pkg/shared/tls/tls.go) to avoid
// multiplying attempts across two retry layers.
var writeBatchWithRetryBackoff = backoff.Config{
	BasePeriod:    1 * time.Second,
	MaxPeriod:     30 * time.Second,
	Multiplier:    2.0,
	JitterPercent: 10, // Anti-thundering-herd: avoids every replica retrying DataStorage in lockstep
}

// drainBuffer drains any events waiting in the buffer channel into the
// batch without blocking, returning the number of events drained. It
// terminates as soon as the channel is empty OR closed (issue #2844 §4:
// a closed channel must not be treated as an infinite stream of nil
// events).
func (s *BufferedAuditStore) drainBuffer(state *auditWriterLoopState) int {
	drainedCount := 0
drainLoop:
	for {
		select {
		case event, ok := <-s.buffer:
			if !ok {
				// Buffer channel closed by Close(): stop draining.
				break drainLoop
			}
			state.batch = append(state.batch, event)
			drainedCount++
		default:
			// Buffer drained (no more events available without blocking)
			break drainLoop
		}
	}
	return drainedCount
}

// QuarantinedEvents returns a copy of the bounded in-memory quarantine
// holding events rejected by DataStorage with non-retryable (4xx) errors
// (issue #2844 AC2). Forensic access for observability (SOC2 CC7.2,
// FedRAMP AU-3): quarantined events are never silently discarded without
// a trace — they are logged with their identifiers at quarantine time.
func (s *BufferedAuditStore) QuarantinedEvents() []*ogenclient.AuditEventRequest {
	s.quarantineMu.Lock()
	defer s.quarantineMu.Unlock()
	out := make([]*ogenclient.AuditEventRequest, len(s.quarantine))
	copy(out, s.quarantine)
	return out
}

// QuarantinedCount reports how many events have been quarantined (issue
// #2844 AC2 observability).
func (s *BufferedAuditStore) QuarantinedCount() int64 {
	return atomic.LoadInt64(&s.quarantinedCount)
}

// AdmissionsWaiting reports how many StoreAudit callers are currently
// parked in the bounded blocking-admission wait on a full buffer
// (CodeRabbit #2851, comments 4932130384/4932130487). Test/observability
// access: lets a spec PROVE an admission goroutine entered the wait before
// cancelling its context or starting Close — a Consistently window alone
// cannot distinguish "blocked" from "not yet scheduled".
func (s *BufferedAuditStore) AdmissionsWaiting() int64 {
	return atomic.LoadInt64(&s.admissionsWaiting)
}

// quarantineChunk moves a non-retryable (4xx-rejected) chunk out of the
// write lane into the bounded forensic quarantine and emits observability
// (issue #2844 AC2). Without eviction, one malformed event would be
// retained forever at the head of the lane and every subsequent event
// would pile up behind it (permanent lane wedge).
func (s *BufferedAuditStore) quarantineChunk(chunk []*ogenclient.AuditEventRequest, cause error) {
	// CodeRabbit #2851: record the accepted-loss outcome for any events under
	// per-event verification BEFORE the forensic append so registry eviction
	// semantics (none — the registry is unbounded-by-design and
	// caller-consumed) are independent of forensic capacity.
	s.markVerificationQuarantined(chunk)

	ids := make([]string, 0, len(chunk))
	correlationIDs := make([]string, 0, len(chunk))
	for _, e := range chunk {
		if e == nil {
			continue
		}
		if id, ok := e.EventID.Get(); ok {
			ids = append(ids, id.String())
		}
		correlationIDs = append(correlationIDs, e.CorrelationID)
	}

	s.quarantineMu.Lock()
	s.quarantine = append(s.quarantine, chunk...)
	if overflow := len(s.quarantine) - quarantineCapacity; overflow > 0 {
		s.quarantine = s.quarantine[overflow:]
		s.logger.Info("Audit quarantine overflow; oldest quarantined events evicted (accepted loss)",
			"evicted_count", overflow,
			"quarantine_capacity", quarantineCapacity,
		)
	}
	s.quarantineMu.Unlock()

	atomic.AddInt64(&s.quarantinedCount, int64(len(chunk)))
	s.metrics.RecordQuarantined(len(chunk))

	s.logger.Error(cause, "Audit batch quarantined after non-retryable DataStorage rejection; lane continues",
		"batch_size", len(chunk),
		"event_ids", ids,
		"correlation_ids", correlationIDs,
		"mitigation", "inspect quarantine via store metrics/logs; fix the event payload or OpenAPI discriminator",
	)
}

// nonRetryableRejectionError signals that DataStorage rejected a chunk with
// a non-retryable (4xx) error (issue #2844 AC2). The caller isolates the
// poison events by bisection instead of retaining the whole chunk.
type nonRetryableRejectionError struct {
	cause error
}

func (e *nonRetryableRejectionError) Error() string {
	return fmt.Sprintf("audit batch rejected by DataStorage: %v", e.cause)
}

func (e *nonRetryableRejectionError) Unwrap() error { return e.cause }

// writeBatchWithRetry writes a batch in DataStorage-sized chunks. It returns
// the number of events consumed from the head of the batch — either durably
// written or, for non-retryable 4xx rejections, isolated and quarantined
// (issue #2844 AC2) — and leaves the caller responsible for removing that
// prefix from its in-memory batch. A retryable failure returns the consumed
// prefix and an error; the remainder is retained by the caller for retry.
func (s *BufferedAuditStore) writeBatchWithRetry(batch []*ogenclient.AuditEventRequest) (int, error) {
	written := 0
	for written < len(batch) {
		end := written + maxDataStorageAuditBatchSize
		if end > len(batch) {
			end = len(batch)
		}
		consumed, err := s.writeChunkQuarantineAware(batch[written:end])
		written += consumed
		if err != nil {
			return written, err
		}
	}
	return written, nil
}

// writeChunkQuarantineAware writes one chunk, isolating non-retryable
// (poison) events by bisection (issue #2844 AC2 + adversarial review
// finding: chunk-wide quarantine would destroy valid events sharing the
// batch with a single malformed one). On the first non-retryable rejection
// the chunk is split in half and each half re-attempted recursively, until
// only the minimal rejecting single events are quarantined. Valid events
// sharing the batch are written, not lost.
//
// Returns the number of events consumed from the head of the chunk (written
// or quarantined) and the first retryable error encountered, if any.
// Recursion depth is bounded by log2(maxDataStorageAuditBatchSize) ≈ 9, and
// the worst-case probe count by 2N-1 ≈ 999 single-attempt probes per
// 500-event chunk (each rejected subset is probed exactly once — never
// retried).
func (s *BufferedAuditStore) writeChunkQuarantineAware(chunk []*ogenclient.AuditEventRequest) (int, error) {
	err := s.writeBatchChunkWithRetry(chunk)
	if err == nil {
		return len(chunk), nil
	}

	var rej *nonRetryableRejectionError
	if !errors.As(err, &rej) {
		// Retryable failure: nothing from this chunk was consumed.
		return 0, err
	}

	if len(chunk) == 1 {
		// Minimal poison event isolated: quarantine it (bounded, observable)
		// and let the lane continue (BR-AUDIT-005, ADR-032, FedRAMP AU-9).
		s.quarantineChunk(chunk, rej.cause)
		return 1, nil
	}

	mid := len(chunk) / 2
	leftConsumed, err := s.writeChunkQuarantineAware(chunk[:mid])
	if err != nil {
		return leftConsumed, err
	}
	rightConsumed, err := s.writeChunkQuarantineAware(chunk[mid:])
	return leftConsumed + rightConsumed, err
}

// writeBatchChunkWithRetry writes one API-sized batch with exponential
// backoff (+ jitter) retry logic.
//
// Retry strategy (GAP-10/GAP-11: Error differentiation):
// - 4xx errors (client errors): Do NOT retry - indicates invalid data
// - 5xx errors (server errors): Retry with exponential backoff
// - Network errors: Retry with exponential backoff
//
// Retry timing (pkg/shared/backoff.Config, BasePeriod=1s, Multiplier=2.0, ±10% jitter):
// - Attempt 1: Immediate
// - Attempt 2: ~1 second delay
// - Attempt 3: ~2 second delay
// - After MaxRetries: Return an error and retain the batch for a later retry
func (s *BufferedAuditStore) writeBatchChunkWithRetry(batch []*ogenclient.AuditEventRequest) error {
	start := time.Now()
	for attempt := 1; attempt <= s.config.MaxRetries; attempt++ {
		// Use store-scoped context with per-attempt timeout
		// During shutdown, s.ctx is cancelled so retry loops abort promptly
		attemptCtx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
		err := s.client.StoreBatch(attemptCtx, batch)
		cancel()

		if err != nil {
			// Round-3 review finding 1: a 409 from the batch endpoint is a
			// GENUINE id-key conflict with different logical content
			// (DD-AUDIT-010) and the whole chunk transaction was rolled
			// back — it is NOT success-equivalent. It flows into the
			// normal non-retryable classification so bisection isolates
			// the conflicting event into quarantine (observable, disclosed
			// at Close) while valid batch-mates are written.
			if handledErr, retry := s.handleWriteAttemptError(err, attempt, len(batch)); !retry {
				return handledErr
			}
			continue
		}

		// Success
		atomic.AddInt64(&s.writtenCount, int64(len(batch)))
		// CodeRabbit #2851: record the durable-write outcome for any events
		// under per-event verification (no-op when none are in flight).
		s.markVerificationWritten(batch)

		writeDuration := time.Since(start)
		s.logger.V(2).Info("✅ Wrote audit batch",
			"batch_size", len(batch),
			"attempt", attempt,
			"write_duration", writeDuration)

		// Warn if write took unusually long (>2s)
		if writeDuration > 2*time.Second {
			s.logger.Error(nil, "⚠️  Slow audit batch write detected",
				"batch_size", len(batch),
				"write_duration", writeDuration,
				"warning", "slow writes can delay timer-based flushes")
		}

		return nil
	}
	return fmt.Errorf("audit batch write exhausted retries")
}

// handleWriteAttemptError classifies a failed write attempt and, for
// retryable errors, sleeps the context-aware backoff. It returns the
// terminal error (if any) and whether the caller should retry the attempt.
func (s *BufferedAuditStore) handleWriteAttemptError(err error, attempt, batchSize int) (error, bool) {
	// #1056: Distinguish auth errors from data errors for observability
	if IsAuthError(err) {
		s.logger.Error(err, "Auth error writing audit batch (token expired or insufficient permissions, will retry)",
			"attempt", attempt,
			"max_retries", s.config.MaxRetries,
			"batch_size", batchSize,
		)
	} else {
		s.logger.Error(err, "Failed to write audit batch",
			"attempt", attempt,
			"batch_size", batchSize,
		)
	}

	// GAP-10/GAP-11/#1056: Check if error is retryable
	// 401/403 auth errors ARE retryable (token refresh will fix)
	// 429 backpressure IS retryable (transient; retained on exhaustion)
	// 404 Not Found IS retryable (CodeRabbit #2851, 4932130471: ROUTE-LEVEL,
	// not event-level — the batch endpoint is temporarily unavailable; a
	// later retry can succeed once the route exists)
	// 5xx and network errors ARE retryable
	// Other 4xx errors (400, 409, 422) are NOT retryable (invalid request
	// data; 409 = genuine event-id conflict per DD-AUDIT-010, see errors.go)
	if !IsRetryable(err) {
		// Issue #2844 AC2: surface the non-retryable rejection so the
		// caller can isolate the poison events via bisection
		// (writeChunkQuarantineAware) instead of retaining the batch
		// forever at the head of the lane. Quarantine is NOT counted in
		// failedBatchCount: it is a processed, observable outcome (logged
		// + metric + forensic retention), not an unacknowledged retained
		// batch — Close must only error on genuine loss.
		//
		// V(1): bisection probes the same poisoned batch up to 2N-1
		// times; per-probe errors are diagnostics, not incidents — the
		// per-event quarantine log in quarantineChunk carries the
		// actionable signal (round-2 review finding 4).
		s.logger.V(1).Info("Audit batch probe rejected by DataStorage due to non-retryable client error",
			"batch_size", batchSize,
			"is_4xx_error", Is4xxError(err),
		)
		return &nonRetryableRejectionError{cause: err}, false
	}

	if attempt < s.config.MaxRetries {
		if cancelledErr := s.retryBackoffSleep(attempt, batchSize); cancelledErr != nil {
			return cancelledErr, false
		}
		return nil, true
	}

	// Final failure after max retries
	atomic.AddInt64(&s.failedBatchCount, 1)

	// DD-AUDIT-002 V3.0: Transport failures indicate infrastructure problem
	// Server-side DLQ (in DataStorage) handles persistence failures
	// Client-side audit loss is acceptable for transport failures (fix infrastructure)
	s.logger.Error(err, "Audit batch retained in memory after max retries (infrastructure unavailable)",
		"batch_size", batchSize,
		"max_retries", s.config.MaxRetries,
		"error_type", "transport_failure",
		"mitigation", "Fix DataStorage connectivity - ensure service is running and reachable",
	)
	return fmt.Errorf("audit batch write failed after %d attempts: %w", s.config.MaxRetries, err), false
}

// retryBackoffSleep waits the exponential backoff delay before the next
// write attempt, aborting promptly when the store is shutting down.
func (s *BufferedAuditStore) retryBackoffSleep(attempt, batchSize int) error {
	delay := writeBatchWithRetryBackoff.Calculate(int32(attempt))
	select {
	case <-time.After(delay):
		return nil
	case <-s.ctx.Done():
		// Shutdown requested, drop remaining retries
		s.logger.Info("Shutdown during retry backoff; audit batch remains unacknowledged",
			"batch_size", batchSize,
			"attempt", attempt,
		)
		atomic.AddInt64(&s.failedBatchCount, 1)
		return fmt.Errorf("audit batch retry cancelled: %w", s.ctx.Err())
	}
}
