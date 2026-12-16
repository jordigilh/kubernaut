package audit

import (
	"fmt"
	"time"
)

// Config contains configuration for the buffered audit store.
//
// Authority: DD-AUDIT-002 (Audit Shared Library Design)
//
// This configuration controls the behavior of the asynchronous buffered audit ingestion,
// including buffer sizes, batch sizes, flush intervals, and retry policies.
//
// All services MUST use the same configuration defaults to ensure consistent behavior.
type Config struct {
	// BufferSize is the maximum number of events to buffer in memory before
	// admission blocks.
	//
	// Default: 10000
	// Recommendation: 10 seconds of peak traffic
	//
	// When the buffer is full, new events block up to AdmissionWaitLimit and
	// are then rejected with an observable error (issue #2844 AC1).
	// Monitor audit_events_dropped_total metric to detect buffer overruns.
	BufferSize int

	// BatchSize is the number of events to batch before writing to the Data Storage Service.
	//
	// Default: 1000
	// Recommendation: Optimal for PostgreSQL INSERT performance
	//
	// Larger batches improve throughput but increase latency for individual events.
	// Smaller batches reduce latency but decrease throughput.
	BatchSize int

	// FlushInterval is the maximum time to wait before flushing a partial batch.
	//
	// Default: 1 second
	// Recommendation: Balance between latency and efficiency
	//
	// If a batch doesn't reach BatchSize within FlushInterval, it will be flushed anyway
	// to prevent events from sitting in the buffer indefinitely.
	FlushInterval time.Duration

	// MaxRetries is the number of retry attempts for failed writes.
	//
	// Default: 3
	// Recommendation: Handles transient failures (network blips, DB restarts)
	//
	// Retries use exponential backoff: ~1s, ~2s, ~4s (base 1s, multiplier
	// 2.0, ±10% jitter — pkg/shared/backoff).
	// After MaxRetries, the batch is retained in memory and the failure is
	// reported via failed_batch_count and the Close() error (issue #2844:
	// retained, never silently dropped).
	MaxRetries int

	// AdmissionWaitLimit bounds how long a buffer-full StoreAudit call
	// blocks waiting for buffer space before degrading to an observable
	// rejection (issue #2844 AC1, BR-AUDIT-005 / ADR-032 admission
	// durability).
	//
	// Default: DefaultAdmissionWaitLimit (5s, applied when zero).
	//
	// Rationale (#2844 pre-review amendment 1): admission must never
	// silently drop an event while the store is open, but unbounded
	// blocking is a deadlock hazard for in-request callers (authwebhook
	// admission handlers). Bounded blocking + ctx cancellation mirrors the
	// BoundedDSAuditStore precedent (issue #2769,
	// internal/kubernautagent/audit/bounded_store.go): a wedged lane
	// degrades to a returned error the caller logs, never a parked
	// request goroutine. FedRAMP AU-9 (observable protection of audit
	// information).
	//
	// Zero means "use the default". Negative values fail Validate().
	AdmissionWaitLimit time.Duration

	// DeferredAttemptTimeout bounds each deferred-413 retry attempt on the
	// deferred worker (round-8 plan P8, CodeRabbit #2851, 4938047255).
	// Zero means the default (deferredAttemptTimeout — 30s, matching the
	// main write path's per-attempt budget, so a deferred write that fits
	// normal DataStorage latency can complete after a cap raise). The
	// override exists so bounded specs can shrink the attempt window; the
	// attempt stays a CHILD of the sweep deadline and of the store context
	// (cancellable during shutdown).
	DeferredAttemptTimeout time.Duration
}

// DefaultAdmissionWaitLimit is the default bound on buffer-full StoreAudit
// blocking (issue #2844). It must stay well below caller-side request
// deadlines so an overloaded audit lane degrades to a logged rejection
// instead of stalling request handlers.
//
// Pinned safety claim (issuecomment-7714722748 watch-item): the caller-side
// deadline wrapping every authwebhook StoreAudit call is the apiserver
// admission-webhook timeout, timeoutSeconds: 10
// (config/webhook/manifests.yaml — all 4 webhook configurations).
// 5s < 10s holds with 2x headroom; UT-AU-2844-016 pins the inequality so a
// future bump of this constant (or the manifest timeout) fails review
// against the webhook-deadline floor.
const DefaultAdmissionWaitLimit = 5 * time.Second

// AdmissionWebhookDeadline is the apiserver-side deadline applied to every
// admission webhook call whose handler directly calls StoreAudit
// (config/webhook/manifests.yaml, timeoutSeconds: 10). Pin, not a knob.
// It is exported so admission-path callers (cmd/authwebhook) can fail fast
// at construction if a future configurable AdmissionWaitLimit would let a
// buffer-full StoreAudit outlive the webhook deadline (adversarial review
// finding 4).
const AdmissionWebhookDeadline = 10 * time.Second

// MaxAdmissionWaitLimit caps Config.AdmissionWaitLimit. While the store is
// OPEN, a blocked StoreAudit sender can wait the full AdmissionWaitLimit
// under the buffer read-lock; the cap bounds that wait to a known horizon
// so an overloaded audit lane degrades to a logged rejection instead of
// parking callers indefinitely (issue #2844 adversarial review finding 4).
// Close() is NOT delayed by the admission wait — see the shutdown
// adjudication below.
//
// CodeRabbit #2851 adjudication (comment 4923531892, verdict 4933844705):
// Close() closes shutdownCh BEFORE taking bufferMu's write lock, so
// admissions already blocked on a full buffer abort immediately (counted
// as dropped, surfaced by Close's disclosure) and the seal is never
// delayed by the admission wait. The shutdown budget is ABSOLUTE from
// Close() ENTRY — the seal and the writer drain share one 30s window
// (store.go: drainBudgetRemaining; pinned by UT-AU-2844-038).
//
// Scope of the 30s guarantee (4933844705): it covers the seal-plus-drain
// path THIS package controls. It relies on one load-bearing invariant —
// every bufferMu.RLock holder performs only non-blocking work under the
// lock (admitEvent runs atomics, channel sends, and shutdownCh/ctx/timer
// selects ONLY; all logging happens after RUnlock), so no RLock holder can
// stall Close's Lock beyond shutdown-propagation latency. It is NOT a
// hard wall-clock guarantee against an RLock holder that ignores
// shutdownCh or an external lock holder on the same mutex.
//
// Logger scope (verdict 4934599496): the budget clock starts AFTER
// Close's opening log line (store.go — a stalled logger cannot consume
// the budget before the shutdown work begins), and the decision +
// writer stop / ctxCancel complete within budget. Post-decision logging
// (the summary or timeout messages) sits outside the window: a logger
// that blocks indefinitely wedges the entire process, not just audit
// shutdown — that failure mode is process-global infrastructure, out of
// scope for this deadline.
//
// Deferred-413 sweep budget (CodeRabbit #2851, comment 4935323317; round-8
// plan DD/A7): the sweep runs on the DEDICATED deferred worker. After the
// writer's ordinary shutdown batch, the worker performs ONE final sweep
// with a deadline ≤ min(deferredSweepDeadline, remaining drain budget) —
// the sweep, the flush retries, and the drain share the same 30s absolute
// window; any worker sweep STARTED after Close() is entry-capped the same
// way, and a sweep already in flight when Close starts is bounded by its
// own deadline and aborted promptly by the timeout path's ctxCancel.
//
// A blocked admission's drop accounting happens under its RLock, released
// before Close's Lock is granted, so the disclosure sees it. New
// admissions after Close's CAS fail fast at the closed check. The normal
// open-store admission wait is unchanged.
//
// DEPLOYMENT CONSTRAINT (plan review finding 8): the ≤30s drain bound holds
// ONLY if the process actually runs to completion. Deployments MUST set
// terminationGracePeriodSeconds ≥ 30s (per-service manifests; the Kubernetes
// default of 30s is exactly at the bound — some margin is advised).
// Exceeding the grace period converts the latency bound into audit LOSS via
// SIGKILL: retained unwritten events die with the process.
const MaxAdmissionWaitLimit = 30 * time.Second

// DefaultConfig returns the recommended default configuration for all services.
//
// These defaults are based on:
// - Expected peak traffic: 1000 events/second
// - PostgreSQL batch insert performance: ~1000 rows optimal
// - Acceptable latency: 1 second for partial batches
// - Transient failure handling: 3 retries with exponential backoff
//
// Services with higher traffic volumes (e.g., Gateway) may want to increase BufferSize.
func DefaultConfig() Config {
	return Config{
		BufferSize:    10000,
		BatchSize:     1000,
		FlushInterval: 1 * time.Second,
		MaxRetries:    3,
	}
}

// RecommendedConfig returns service-specific recommended configurations.
//
// Authority: DD-AUDIT-004 (Buffer Sizing Strategy for Burst Traffic)
//
// Buffer sizes are based on 3-tier strategy for handling burst traffic (10x normal rate):
// - HIGH-VOLUME SERVICES (>2000 events/day): 50,000 buffer
// - MEDIUM-VOLUME SERVICES (1000-2000 events/day): 30,000 buffer
// - LOW-VOLUME SERVICES (<1000 events/day): 20,000 buffer
//
// Rationale: Stress testing showed 90% event loss with 20,000 buffer under 25,000 burst.
// New sizes provide 1.2x-2x headroom for burst scenarios while minimizing memory footprint.
//
// See: docs/architecture/decisions/DD-AUDIT-004-buffer-sizing-strategy.md
func RecommendedConfig(serviceName string) Config {
	switch serviceName {
	// ========================================
	// HIGH-VOLUME SERVICES (>2000 events/day)
	// DD-AUDIT-004: 50,000 buffer for burst handling
	// ========================================
	case "datastorage":
		// DataStorage: 5000 events/day (highest volume service)
		// Buffer sized for 10x burst + 1.5x safety margin
		return Config{
			BufferSize:    50000, // DD-AUDIT-004: HIGH tier
			BatchSize:     1000,
			FlushInterval: 1 * time.Second,
			MaxRetries:    3,
		}
	case "workflowexecution":
		// WorkflowExecution: 2000 events/day (high volume)
		// Buffer sized for 10x burst + 1.5x safety margin
		return Config{
			BufferSize:    50000, // DD-AUDIT-004: HIGH tier
			BatchSize:     1000,
			FlushInterval: 1 * time.Second,
			MaxRetries:    3,
		}

	// ========================================
	// MEDIUM-VOLUME SERVICES (1000-2000 events/day)
	// DD-AUDIT-004: 30,000 buffer for burst handling
	// ========================================
	case "gateway":
		// Gateway: 1000 events/day (external signal ingestion)
		// Buffer sized for 10x burst + 1.5x safety margin
		return Config{
			BufferSize:    30000, // DD-AUDIT-004: MEDIUM tier (was 20000)
			BatchSize:     1000,
			FlushInterval: 1 * time.Second,
			MaxRetries:    3,
		}
	case "signalprocessing":
		// SignalProcessing: 1000 events/day (enrichment operations)
		// Buffer sized for 10x burst + 1.5x safety margin
		return Config{
			BufferSize:    30000, // DD-AUDIT-004: MEDIUM tier
			BatchSize:     1000,
			FlushInterval: 1 * time.Second,
			MaxRetries:    3,
		}
	case "remediation-orchestrator":
		// RemediationOrchestrator: 1200 events/day (lifecycle coordination)
		// Buffer sized for 10x burst + 1.5x safety margin
		return Config{
			BufferSize:    30000, // DD-AUDIT-004: MEDIUM tier
			BatchSize:     1000,
			FlushInterval: 1 * time.Second,
			MaxRetries:    3,
		}

	// ========================================
	// LOW-VOLUME SERVICES (<1000 events/day)
	// DD-AUDIT-004: 20,000 buffer for burst handling
	// ========================================
	case "aianalysis", "ai-analysis":
		// AIAnalysis: 500 events/day (LLM analysis operations)
		// Buffer sized for 10x burst + 1.5x safety margin
		return Config{
			BufferSize:    20000, // DD-AUDIT-004: LOW tier (was 15000)
			BatchSize:     1000,
			FlushInterval: 1 * time.Second,
			MaxRetries:    3,
		}
	case "kubernaut-agent":
		// KubernautAgent: ~500 events/day (investigation audit trail: 8 event types per investigation)
		// Aligned with platform pattern per DD-AUDIT-002 (was previously using direct DSAuditStore)
		return Config{
			BufferSize:    20000, // DD-AUDIT-004: LOW tier
			BatchSize:     50,    // Smaller batches — KA emits fewer, larger events (response payloads)
			FlushInterval: 500 * time.Millisecond,
			MaxRetries:    3,
		}
	case "notification", "notification-controller":
		// Notification: 500 events/day (delivery operations)
		// Buffer sized for 10x burst + 1.5x safety margin
		return Config{
			BufferSize:    20000, // DD-AUDIT-004: LOW tier
			BatchSize:     1000,
			FlushInterval: 1 * time.Second,
			MaxRetries:    3,
		}
	case "effectivenessmonitor":
		// EffectivenessMonitor: 500 events/day (learning loop operations)
		// Buffer sized for 10x burst + 1.5x safety margin
		return Config{
			BufferSize:    20000, // DD-AUDIT-004: LOW tier
			BatchSize:     1000,
			FlushInterval: 1 * time.Second,
			MaxRetries:    3,
		}

	// ========================================
	// DEFAULT: MEDIUM tier for unknown services
	// DD-AUDIT-004: Conservative default
	// ========================================
	default:
		// Unknown services get medium-tier buffer (conservative)
		return Config{
			BufferSize:    30000, // DD-AUDIT-004: MEDIUM tier default
			BatchSize:     1000,
			FlushInterval: 1 * time.Second,
			MaxRetries:    3,
		}
	}
}

// Validate validates the configuration for correctness.
//
// Returns an error if any configuration value is invalid.
func (c Config) Validate() error {
	if c.BufferSize <= 0 {
		return fmt.Errorf("buffer_size must be positive, got %d", c.BufferSize)
	}
	if c.BatchSize <= 0 {
		return fmt.Errorf("batch_size must be positive, got %d", c.BatchSize)
	}
	if c.BatchSize > c.BufferSize {
		return fmt.Errorf("batch_size (%d) must be <= buffer_size (%d)", c.BatchSize, c.BufferSize)
	}
	if c.FlushInterval <= 0 {
		return fmt.Errorf("flush_interval must be positive, got %v", c.FlushInterval)
	}
	if c.MaxRetries < 0 {
		return fmt.Errorf("max_retries must be non-negative, got %d", c.MaxRetries)
	}
	// Issue #2844: backpressure knob validation. Zero means "use the
	// default" (applied in NewBufferedStore); negative or values above
	// MaxAdmissionWaitLimit are configuration errors — a blocked sender
	// holding the buffer read-lock must never delay Close()'s
	// channel-close (and hence shutdown) by an arbitrary amount. One
	// production profile uses a 500ms FlushInterval (kubernaut-agent), so
	// this knob is deliberately independent of FlushInterval.
	if c.AdmissionWaitLimit < 0 {
		return fmt.Errorf("admission_wait_limit must be non-negative, got %v", c.AdmissionWaitLimit)
	}
	if c.AdmissionWaitLimit > MaxAdmissionWaitLimit {
		return fmt.Errorf("admission_wait_limit (%v) must be <= MaxAdmissionWaitLimit (%v)", c.AdmissionWaitLimit, MaxAdmissionWaitLimit)
	}
	return nil
}
