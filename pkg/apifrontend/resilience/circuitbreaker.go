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
// audit events via the given Emitter (SOC2 AU-2 compliance). On the genuine
// closed→open trip the counts are the ReadyToTrip snapshot captured on the
// tripping failure — gobreaker v2 clears its counts in setState before
// OnStateChange fires, so the live cb.Counts() would always read zero there
// (#2994).
//
// gobreaker v2.4.0 trip paths (gobreaker.go:288-296): only the closed→open
// transition passes through ReadyToTrip (line 292), which is where the
// failure_count capture point lives. A half-open re-trip (a failed probe
// during StateHalfOpen) transitions half-open→open directly in onFailure
// (lines 295-296) WITHOUT calling ReadyToTrip, and setState clears the counts
// before OnStateChange fires — so no fresh probe-failure count exists at
// emission time. The re-trip event therefore omits the failure_count Detail
// key entirely (never-fabricate: emitting the stale previous-trip snapshot
// would put a false count in the audit trail), keeping circuit_name,
// from_state, and to_state.
//
// #2994 recovery gating: gobreaker v2 fires OnStateChange for EVERY
// transition, but a circuitbreaker.trip record is only truthful on a genuine
// trip (transition to StateOpen). Recovery transitions (open→half-open on
// the timeout window, half-open→closed on a successful probe) emit nothing —
// otherwise the audit trail carries a fabricated trip with the stale
// previous-trip failure_count out of a recovery, matching the conforming
// sibling launcher/reinvoking_runner.go emitCircuitBreakerTrip, which fires
// only from handleCircuitBreakerTrip on the genuine trip path.
func CircuitBreakerAuditFunc(auditor audit.Emitter) func(string, gobreaker.State, gobreaker.State, gobreaker.Counts) {
	return func(dep string, from, to gobreaker.State, counts gobreaker.Counts) {
		if auditor != nil && to == gobreaker.StateOpen {
			// Key semantics mirror the conforming sibling
			// launcher/reinvoking_runner.go emitCircuitBreakerTrip:
			// buildCircuitBreakerTripPayload reads circuit_name and
			// failure_count; from_state/to_state ride along as extras.
			detail := map[string]string{
				"circuit_name": dep,
				"from_state":   from.String(),
				"to_state":     to.String(),
			}
			// Only the closed→open path went through ReadyToTrip, so only it
			// has a truthful failure_count snapshot. Half-open re-trips
			// arrive via onFailure with no fresh counts — never fabricate.
			if from != gobreaker.StateHalfOpen {
				detail["failure_count"] = strconv.Itoa(int(counts.ConsecutiveFailures))
			}
			auditor.Emit(context.Background(), &audit.Event{
				Type:   audit.EventCircuitBreakerTrip,
				Detail: detail,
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
	// It receives the dependency name, previous state, new state, and the
	// ReadyToTrip counts snapshot of the tripping failure (#2994).
	AuditFunc func(dependency string, from, to gobreaker.State, counts gobreaker.Counts)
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

	// #2994: gobreaker clears counts in setState before OnStateChange, so
	// the trip's failure count is captured here — the last counts snapshot
	// the breaker saw before tripping. ReadyToTrip and OnStateChange both
	// run under cb.mutex, so the shared variable needs no extra guard.
	var tripCounts gobreaker.Counts
	settings := gobreaker.Settings{
		Name:        cfg.Name,
		MaxRequests: cfg.MaxRequests,
		Interval:    cfg.Interval,
		Timeout:     cfg.Timeout,
		ReadyToTrip: func(counts gobreaker.Counts) bool {
			tripCounts = counts
			return counts.ConsecutiveFailures >= failureThreshold
		},
	}

	settings.OnStateChange = func(name string, from, to gobreaker.State) {
		if cfg.StateGauge != nil {
			cfg.StateGauge.WithLabelValues(cfg.DependencyName).Set(float64(to))
		}
		if cfg.AuditFunc != nil {
			cfg.AuditFunc(cfg.DependencyName, from, to, tripCounts)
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
