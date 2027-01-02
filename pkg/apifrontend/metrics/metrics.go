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

package metrics

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	dto "github.com/prometheus/client_model/go"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
)

// Registry holds Prometheus metrics for the API Frontend.
// All collectors are created here and injected into components that need them,
// avoiding package-level Prometheus vars that silently use the default registry.
//
// GA metric set (14 metrics): only things that require real-time aggregation
// or threshold-based alerting. Everything extractable from logs or audit trail
// is deliberately excluded.
type Registry struct {
	registry *prometheus.Registry

	HTTPRequestsTotal    *prometheus.CounterVec
	HTTPRequestDuration  *prometheus.HistogramVec
	HTTPPanicsTotal      prometheus.Counter
	ToolCallsTotal       *prometheus.CounterVec
	ToolCallDuration     *prometheus.HistogramVec
	CircuitBreakerState  *prometheus.GaugeVec
	DownstreamDuration   *prometheus.HistogramVec
	AuthDuration         *prometheus.HistogramVec
	RateLimitDenied      *prometheus.CounterVec
	SSEActiveConnections prometheus.Gauge
	LLMTokensTotal       *prometheus.CounterVec
	SessionsActive       *prometheus.GaugeVec

	A2ABridgeEventsTotal         prometheus.Counter
	A2ABridgeWriteFailures       prometheus.Counter
	A2ABridgeStatusEventsTotal   prometheus.Counter
	A2ABridgeStatusWriteFailures prometheus.Counter
	SessionTTLActions            *prometheus.CounterVec

	// AlertInvestigationValidationFailures tracks input validation failures
	// for kubernaut_investigate_alert, partitioned by failure reason (#1372).
	AlertInvestigationValidationFailures *prometheus.CounterVec

	// AuditEnumFallbacks counts containment fallbacks taken while building
	// audit payloads, by containment family via the "site" label (enum: a
	// producer value for a schema-required enum field was missing or not
	// an allowed member; numeric: a schema-required numeric detail key was
	// missing or unparseable): the lineage default was substituted, so the
	// AU-12 event stays persistable but semantically corrected — an
	// emitter regression signal that must stay observable (corruption
	// detectability, AU-3, SI-10).
	AuditEnumFallbacks *prometheus.CounterVec
}

// NewRegistry creates and registers all AF Prometheus metrics.
func NewRegistry() *Registry {
	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector())
	reg.MustRegister(collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))

	r := newMetricsCollectors(reg)
	registerAllCollectors(reg, r)
	return r
}

// newMetricsCollectors constructs all AF metric collectors (GA metric set:
// 19 metrics requiring real-time aggregation or threshold-based alerting).
func newMetricsCollectors(reg *prometheus.Registry) *Registry {
	r := &Registry{
		registry: reg,
		HTTPRequestsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "af",
			Name:      "http_requests_total",
			Help:      "Total HTTP requests by method, path, and status.",
		}, []string{"method", "path", "status"}),
		HTTPRequestDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: "af",
			Name:      "http_request_duration_seconds",
			Help:      "HTTP request latency distribution by method, path, and status.",
			Buckets:   prometheus.DefBuckets,
		}, []string{"method", "path", "status"}),
		HTTPPanicsTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "af",
			Name:      "http_panics_total",
			Help:      "Total HTTP handler panics recovered.",
		}),
		ToolCallsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "af",
			Name:      "tool_calls_total",
			Help:      "Total tool invocations by tool name and result.",
		}, []string{"tool", "result"}),
		ToolCallDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: "af",
			Name:      "tool_call_duration_seconds",
			Help:      "Tool execution latency distribution by tool name and type.",
			Buckets:   prometheus.DefBuckets,
		}, []string{"tool", "type"}),
		CircuitBreakerState: auth.NewCircuitBreakerStateGauge(),
		DownstreamDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: "af",
			Name:      "downstream_request_duration_seconds",
			Help:      "Downstream HTTP request duration by dependency and status class.",
			Buckets:   prometheus.DefBuckets,
		}, []string{"dependency", "status"}),
		AuthDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: "af",
			Name:      "auth_duration_seconds",
			Help:      "Authentication latency distribution by result.",
			Buckets:   prometheus.DefBuckets,
		}, []string{"result"}),
		RateLimitDenied: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "af",
			Name:      "rate_limit_rejections_total",
			Help:      "Total rate limit rejections by tier and reason.",
		}, []string{"tier", "reason"}),
		SSEActiveConnections: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: "af",
			Name:      "sse_active_connections",
			Help:      "Number of currently active SSE connections.",
		}),
		LLMTokensTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "af",
			Name:      "llm_tokens_total",
			Help:      "Total LLM tokens consumed by direction (input/output).",
		}, []string{"direction", "model"}),
		SessionsActive: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: "af",
			Name:      "sessions_active",
			Help:      "Number of currently active InvestigationSessions by phase.",
		}, []string{"phase"}),
		AuditEnumFallbacks: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "af",
			Name:      "audit_enum_fallback_total",
			Help:      "Audit payload containment fallbacks (producer value missing or out of contract, enum or numeric) by site and field (#2946, #2989).",
		}, []string{"site", "field"}),
	}
	newA2ABridgeCollectors(r)
	return r
}

// newA2ABridgeCollectors populates r's A2A EventBridge and session-lifecycle
// collectors (split out from newMetricsCollectors purely to stay under the
// function-length gate; all collectors still share the single Registry).
func newA2ABridgeCollectors(r *Registry) {
	r.A2ABridgeEventsTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: "af",
		Subsystem: "a2a",
		Name:      "bridge_events_total",
		Help:      "Total progressive reasoning artifacts emitted via the A2A EventBridge.",
	})
	r.A2ABridgeWriteFailures = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: "af",
		Subsystem: "a2a",
		Name:      "bridge_write_failures_total",
		Help:      "Total failures writing to the A2A event queue via the EventBridge.",
	})
	r.A2ABridgeStatusEventsTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: "af",
		Subsystem: "a2a",
		Name:      "bridge_status_events_total",
		Help:      "Total status update events emitted via the A2A EventBridge.",
	})
	r.A2ABridgeStatusWriteFailures = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: "af",
		Subsystem: "a2a",
		Name:      "bridge_status_write_failures_total",
		Help:      "Total failures writing status events to the A2A event queue.",
	})
	r.SessionTTLActions = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "af",
		Name:      "session_ttl_actions_total",
		Help:      "TTL-driven session lifecycle actions.",
	}, []string{"action"})
	r.AlertInvestigationValidationFailures = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "af",
		Name:      "alert_investigation_validation_failures_total",
		Help:      "Input validation failures for kubernaut_investigate_alert (#1372).",
	}, []string{"reason"})
}

// registerAllCollectors registers every AF-specific collector in r against
// reg (the Go/process collectors are registered separately by the caller,
// before r is constructed).
func registerAllCollectors(reg *prometheus.Registry, r *Registry) {
	reg.MustRegister(r.HTTPRequestsTotal)
	reg.MustRegister(r.HTTPRequestDuration)
	reg.MustRegister(r.HTTPPanicsTotal)
	reg.MustRegister(r.ToolCallsTotal)
	reg.MustRegister(r.ToolCallDuration)
	reg.MustRegister(r.CircuitBreakerState)
	reg.MustRegister(r.DownstreamDuration)
	reg.MustRegister(r.AuthDuration)
	reg.MustRegister(r.RateLimitDenied)
	reg.MustRegister(r.SSEActiveConnections)
	reg.MustRegister(r.LLMTokensTotal)
	reg.MustRegister(r.SessionsActive)
	reg.MustRegister(r.A2ABridgeEventsTotal)
	reg.MustRegister(r.A2ABridgeWriteFailures)
	reg.MustRegister(r.A2ABridgeStatusEventsTotal)
	reg.MustRegister(r.A2ABridgeStatusWriteFailures)
	reg.MustRegister(r.SessionTTLActions)
	reg.MustRegister(r.AlertInvestigationValidationFailures)
	reg.MustRegister(r.AuditEnumFallbacks)
}

// Handler returns an HTTP handler for the /metrics endpoint.
func (r *Registry) Handler() http.Handler {
	return promhttp.HandlerFor(r.registry, promhttp.HandlerOpts{
		EnableOpenMetrics: true,
	})
}

// IncBridgeEvents increments the total bridge events counter.
func (r *Registry) IncBridgeEvents() {
	r.A2ABridgeEventsTotal.Inc()
}

// IncBridgeWriteFailures increments the bridge write failure counter.
func (r *Registry) IncBridgeWriteFailures() {
	r.A2ABridgeWriteFailures.Inc()
}

// IncBridgeStatusEvents increments the status events counter.
func (r *Registry) IncBridgeStatusEvents() {
	r.A2ABridgeStatusEventsTotal.Inc()
}

// IncBridgeStatusWriteFailures increments the status-channel write failure counter.
func (r *Registry) IncBridgeStatusWriteFailures() {
	r.A2ABridgeStatusWriteFailures.Inc()
}

// Gather collects all metric families from the underlying Prometheus registry.
func (r *Registry) Gather() ([]*dto.MetricFamily, error) {
	return r.registry.Gather()
}

// ObserveAuditEnumFallback increments the containment-fallback counter for
// one fallback drained by the audit StoreAdapter. It deliberately satisfies
// audit.EnumFallbackObserver structurally; the raw producer value rides the
// adapter's log line, not this bounded-label metric.
func (r *Registry) ObserveAuditEnumFallback(site, field string) {
	r.AuditEnumFallbacks.WithLabelValues(site, field).Inc()
}
