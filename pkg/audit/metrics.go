package audit

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Prometheus metrics for audit event buffering and writing.
//
// Authority: DD-AUDIT-002 (Audit Shared Library Design)
//
// These metrics are exposed by all services using the shared audit library,
// providing consistent observability across the platform.
//
// Key metrics (external-facing):
//   - audit_events_dropped_total: Total events rejected at admission (buffer
//     full beyond the admission wait limit, caller context cancelled while
//     blocked, or store closed) — issue #2844 AC1
//   - audit_events_quarantined_total: Total events evicted after a
//     non-retryable DataStorage rejection (explicit accepted loss) — issue #2844 AC2
var (
	// auditEventsDropped tracks the total number of events rejected at
	// admission (buffer stayed full beyond the admission wait limit, the
	// caller context was cancelled while blocked, or the store was closed).
	//
	// Issue #2844 AC1: admission is bounded blocking; this counter fires
	// only after the bound is exhausted — it indicates sustained overload
	// and should trigger alerts.
	//
	// Alert threshold: >1% drop rate (audit_events_dropped_total / total events)
	auditEventsDropped = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "audit_events_dropped_total",
			Help: "Total number of audit events rejected at admission (buffer full beyond the admission wait limit, caller context cancelled while blocked, or store closed)",
		},
		[]string{"service"},
	)

	// auditEventsQuarantined tracks events evicted into the forensic
	// quarantine after a non-retryable (4xx) DataStorage rejection
	// (issue #2844 AC2). A poisoned lane must be observable, not silent.
	auditEventsQuarantined = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "audit_events_quarantined_total",
			Help: "Total number of audit events quarantined after non-retryable DataStorage rejection",
		},
		[]string{"service"},
	)

	// auditEventsDeferred413 tracks events moved to the bounded
	// deferred-413 retry lane: singleton events exceeding DataStorage's
	// OPERATOR-CONFIGURABLE request-body cap (CodeRabbit #2851, comment
	// 4935323317). NOT a loss counter — deferred events stay
	// recoverable-pending (a later cap raise admits them); the lane is
	// observable via Deferred413Len() and Close()'s disclosure of the
	// unwritten remainder.
	auditEventsDeferred413 = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "audit_events_deferred_413_total",
			Help: "Total number of audit events deferred after HTTP 413 (payload too large for the current DataStorage cap); recoverable-pending, retried on the deferred worker cycle",
		},
		[]string{"service"},
	)
)

// MetricsLabels contains the labels for audit metrics.
//
// This struct is used to pass service-specific labels to the metrics functions.
type MetricsLabels struct {
	// Service is the name of the service generating audit events
	// (e.g., "gateway", "context-api", "ai-analysis")
	Service string
}

// RecordDropped increments the dropped events counter.
func (m MetricsLabels) RecordDropped() {
	auditEventsDropped.WithLabelValues(m.Service).Inc()
}

// RecordQuarantined increments the quarantined events counter by n
// (Issue #2844 AC2). The unit is EVENTS, matching quarantinedCount and the
// Close() disclosure; quarantineChunk passes len(chunk) so a future
// multi-event quarantine call cannot silently undercount the metric
// (adversarial review round 2, finding 3).
func (m MetricsLabels) RecordQuarantined(n int) {
	if n <= 0 {
		return
	}
	auditEventsQuarantined.WithLabelValues(m.Service).Add(float64(n))
}

// RecordDeferred413 increments the deferred-413 events counter by n
// (CodeRabbit #2851, comment 4935323317). Recoverable-pending — NOT a
// loss counter (see auditEventsDeferred413).
func (m MetricsLabels) RecordDeferred413(n int) {
	if n <= 0 {
		return
	}
	auditEventsDeferred413.WithLabelValues(m.Service).Add(float64(n))
}
