package resilience

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	gobreaker "github.com/sony/gobreaker/v2"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
)

// CircuitBreakerAuditFunc returns an AuditFunc that emits circuitbreaker.trip
// audit events via the given Emitter (SOC2 AU-2 compliance, every state
// transition). failureCount is the trip-relevant consecutive-failure count
// for THIS transition, derived from the transition shape (gobreaker resets
// its counters in setState before OnStateChange fires, so the live
// ConsecutiveFailures is unobservable at emission time — but the count is
// still fixed by construction): the configured threshold on a Closed→Open
// trip (ReadyToTrip fires at ConsecutiveFailures >= threshold, and the first
// crossing is equality), 1 on a HalfOpen→Open trip (gobreaker v2.4.0 trips a
// half-open breaker on its FIRST failed probe, gobreaker.go:295-296), and 0
// on a recovery transition (gobreaker's reset counters are factually 0
// there). failureThreshold is the configured threshold, persisted via the
// payload's optional threshold field so the two numbers read honestly side
// by side.
func CircuitBreakerAuditFunc(auditor audit.Emitter) func(string, gobreaker.State, gobreaker.State, uint32, uint32) {
	return func(dep string, from, to gobreaker.State, failureCount, failureThreshold uint32) {
		if auditor != nil {
			auditor.Emit(context.Background(), &audit.Event{
				Type: audit.EventCircuitBreakerTrip,
				Detail: map[string]string{
					"dependency": dep,
					// circuit_name is the payload schema's required field for
					// this event; the emitter's dependency name fills it.
					"circuit_name":      dep,
					"from_state":        from.String(),
					"to_state":          to.String(),
					"failure_count":     strconv.FormatUint(uint64(failureCount), 10),
					"failure_threshold": strconv.FormatUint(uint64(failureThreshold), 10),
				},
			})
		}
	}
}

// CircuitBreakerConfig controls the circuit breaker behavior.
type CircuitBreakerConfig struct {
	Name             string
	MaxRequests      uint32
	Interval         time.Duration
	Timeout          time.Duration
	FailureThreshold uint32
	FailureStatuses  []int
	StateGauge       *prometheus.GaugeVec
	DurationHist     *prometheus.HistogramVec
	DependencyName   string
	OnStateChange    func(name string, from, to gobreaker.State)
	// AuditFunc is called on every state transition for FedRAMP AU-2 compliance.
	// It receives the dependency name, previous state, new state, the
	// trip-relevant consecutive-failure count for the transition (the
	// configured threshold on a Closed→Open trip, 1 on a HalfOpen→Open trip,
	// 0 on a recovery transition — derived from the transition shape because
	// gobreaker resets its counters before OnStateChange fires), and the
	// configured failure threshold.
	AuditFunc func(dependency string, from, to gobreaker.State, failureCount, failureThreshold uint32)
}

// CircuitBreakerTransport wraps an http.RoundTripper with gobreaker protection.
// When the breaker is open, requests fail immediately with gobreaker.ErrOpenState.
type CircuitBreakerTransport struct {
	next            http.RoundTripper
	cb              *gobreaker.CircuitBreaker[*http.Response]
	cfg             CircuitBreakerConfig
	failureStatuses map[int]struct{}
}

// NewCircuitBreakerTransport creates a CircuitBreakerTransport.
func NewCircuitBreakerTransport(next http.RoundTripper, cfg *CircuitBreakerConfig) *CircuitBreakerTransport {
	failureThreshold := cfg.FailureThreshold
	if failureThreshold == 0 {
		failureThreshold = 5
	}

	settings := gobreaker.Settings{
		Name:        cfg.Name,
		MaxRequests: cfg.MaxRequests,
		Interval:    cfg.Interval,
		Timeout:     cfg.Timeout,
		ReadyToTrip: func(counts gobreaker.Counts) bool {
			return counts.ConsecutiveFailures >= failureThreshold
		},
	}

	settings.OnStateChange = func(name string, from, to gobreaker.State) {
		if cfg.StateGauge != nil {
			cfg.StateGauge.WithLabelValues(cfg.DependencyName).Set(float64(to))
		}
		if cfg.AuditFunc != nil {
			// Transition-shape counts, fixed by construction against the
			// pinned gobreaker v2.4.0 (go.mod): the configured threshold on
			// a Closed→Open trip, 1 on a HalfOpen→Open trip, 0 on a recovery
			// transition. UT-AF-2989-010/011 pin all three shapes against
			// the vendored version, so a gobreaker upgrade that changes the
			// trip or reset semantics fails those tests rather than
			// silently corrupting the audited failure_count.
			failureCount := failureThreshold
			switch {
			case to != gobreaker.StateOpen:
				failureCount = 0
			case from == gobreaker.StateHalfOpen:
				failureCount = 1
			}
			cfg.AuditFunc(cfg.DependencyName, from, to, failureCount, failureThreshold)
		}
		if cfg.OnStateChange != nil {
			cfg.OnStateChange(name, from, to)
		}
	}

	// nolint:bodyclose // false positive: NewCircuitBreaker[T any](st Settings) *CircuitBreaker[T]
	// is a generic constructor with no HTTP semantics; bodyclose misparses the
	// *http.Response type parameter as an HTTP call site. RoundTrip below
	// already drains+closes the body on the failure-status path (Issue #1546 Tier 2).
	cb := gobreaker.NewCircuitBreaker[*http.Response](settings)

	if cfg.StateGauge != nil {
		cfg.StateGauge.WithLabelValues(cfg.DependencyName).Set(float64(gobreaker.StateClosed))
	}
	if cfg.DurationHist != nil && cfg.DependencyName != "" {
		cfg.DurationHist.WithLabelValues(cfg.DependencyName, "2xx")
	}

	statuses := defaultFailureStatuses
	if len(cfg.FailureStatuses) > 0 {
		statuses = cfg.FailureStatuses
	}
	statusMap := make(map[int]struct{}, len(statuses))
	for _, s := range statuses {
		statusMap[s] = struct{}{}
	}

	return &CircuitBreakerTransport{
		next:            next,
		cb:              cb,
		cfg:             *cfg,
		failureStatuses: statusMap,
	}
}

var defaultFailureStatuses = []int{
	http.StatusBadGateway,
	http.StatusServiceUnavailable,
	http.StatusGatewayTimeout,
}

// RoundTrip executes the HTTP request through the circuit breaker.
func (t *CircuitBreakerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	start := time.Now()

	resp, err := t.cb.Execute(func() (*http.Response, error) {
		r, e := t.next.RoundTrip(req)
		if e != nil {
			return nil, e
		}
		if t.isFailureStatus(r.StatusCode) {
			drainAndClose(r.Body)
			return nil, &downstreamError{StatusCode: r.StatusCode}
		}
		return r, nil
	})

	duration := time.Since(start).Seconds()

	if t.cfg.DurationHist != nil {
		status := statusBucket(resp, err)
		t.cfg.DurationHist.WithLabelValues(t.cfg.DependencyName, status).Observe(duration)
	}

	return resp, err
}

// State returns the current circuit breaker state.
func (t *CircuitBreakerTransport) State() gobreaker.State {
	return t.cb.State()
}

// Healthy returns true when the circuit breaker is not in the Open state.
func (t *CircuitBreakerTransport) Healthy() bool {
	return t.cb.State() != gobreaker.StateOpen
}

func (t *CircuitBreakerTransport) isFailureStatus(code int) bool {
	_, ok := t.failureStatuses[code]
	return ok
}

// statusBucket returns a low-cardinality label for the HTTP response status class.
func statusBucket(resp *http.Response, err error) string {
	if err != nil || resp == nil {
		return "error"
	}
	switch resp.StatusCode / 100 {
	case 2:
		return "2xx"
	case 3:
		return "3xx"
	case 4:
		return "4xx"
	case 5:
		return "5xx"
	default:
		return "other"
	}
}

// downstreamError represents a downstream failure detected by the circuit breaker.
type downstreamError struct {
	StatusCode int
}

func (e *downstreamError) Error() string {
	return "downstream returned " + http.StatusText(e.StatusCode)
}
