package resilience

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/sony/gobreaker/v2"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
)

type auditSpyEmitter struct {
	mu     sync.Mutex
	events []*audit.Event
}

func (s *auditSpyEmitter) Emit(_ context.Context, event *audit.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, event)
}

func (s *auditSpyEmitter) circuitBreakerTrips() []*audit.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*audit.Event
	for _, e := range s.events {
		if e.Type == audit.EventCircuitBreakerTrip {
			out = append(out, e)
		}
	}
	return out
}

// BR-AUDIT-005 (#2994): the two circuit-breaker audit-emission cells this
// branch touched were left in native testing.T (BDD mandate violation on
// touched lines). UT-AF-2994-021 supersedes the native
// TestCircuitBreakerAuditFunc_EmitsEvent, and UT-AF-2994-022 supersedes the
// native UT-AF-038-024 (TestCBTransport_EmitsAuditOnStateChange), with
// assertion semantics preserved exactly (SOC2 CC7.2, FedRAMP AU-2/AU-3,
// ASVS v5.0.0 V16.2.1/V16.2.4/V16.5.3).
var _ = Describe("circuit breaker audit emission (#2994)", func() {
	It("UT-AF-2994-021: CircuitBreakerAuditFunc wires AuditFunc to emit circuitbreaker.trip", func() {
		spy := &auditSpyEmitter{}

		auditFn := CircuitBreakerAuditFunc(spy)

		base := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return nil, errors.New("fail")
		})

		cbt := NewCircuitBreakerTransport(base, &CircuitBreakerConfig{
			Name:             "test-cb-audit-emit",
			MaxRequests:      1,
			Interval:         10 * time.Second,
			Timeout:          50 * time.Millisecond,
			FailureThreshold: 2,
			DependencyName:   "ka",
			AuditFunc:        auditFn,
		})

		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://example.com/test", http.NoBody)
		Expect(err).NotTo(HaveOccurred())
		closeIfPresent(cbt.RoundTrip(req))
		closeIfPresent(cbt.RoundTrip(req))

		events := spy.circuitBreakerTrips()
		Expect(events).To(HaveLen(1), "expected 1 circuitbreaker.trip event")
		Expect(events[0].Detail["circuit_name"]).To(Equal("ka"))
		Expect(events[0].Detail["failure_count"]).To(Equal("2"))
	})

	It("UT-AF-2994-022: CB transport invokes AuditFunc on the trip state change", func() {
		var auditCalls int32
		var lastDep string
		var lastTo gobreaker.State

		base := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return nil, errors.New("fail")
		})

		cbt := NewCircuitBreakerTransport(base, &CircuitBreakerConfig{
			Name:             "test-cb-audit",
			MaxRequests:      1,
			Interval:         10 * time.Second,
			Timeout:          50 * time.Millisecond,
			FailureThreshold: 2,
			DependencyName:   "ka",
			AuditFunc: func(dep string, from, to gobreaker.State, counts gobreaker.Counts) {
				atomic.AddInt32(&auditCalls, 1)
				lastDep = dep
				lastTo = to
			},
		})

		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://example.com/test", http.NoBody)
		Expect(err).NotTo(HaveOccurred())
		closeIfPresent(cbt.RoundTrip(req))
		closeIfPresent(cbt.RoundTrip(req))

		Expect(atomic.LoadInt32(&auditCalls)).To(Equal(int32(1)))
		Expect(lastDep).To(Equal("ka"))
		Expect(lastTo).To(Equal(gobreaker.StateOpen))
	})

	It("UT-AF-2994-028: half-open re-trip omits failure_count (never-fabricate)", func() {
		spy := &auditSpyEmitter{}

		auditFn := CircuitBreakerAuditFunc(spy)

		base := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return nil, errors.New("fail")
		})

		cbt := NewCircuitBreakerTransport(base, &CircuitBreakerConfig{
			Name:             "test-cb-halfopen-retrip",
			MaxRequests:      1,
			Interval:         10 * time.Second,
			Timeout:          50 * time.Millisecond,
			FailureThreshold: 2,
			DependencyName:   "ka",
			AuditFunc:        auditFn,
		})

		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://example.com/test", http.NoBody)
		Expect(err).NotTo(HaveOccurred())

		// closed -> open: two consecutive failures trip the breaker.
		closeIfPresent(cbt.RoundTrip(req))
		closeIfPresent(cbt.RoundTrip(req))
		Expect(cbt.State()).To(Equal(gobreaker.StateOpen))

		// open -> half-open: wait out the timeout window.
		Eventually(func() gobreaker.State { return cbt.State() }, 1*time.Second, 10*time.Millisecond).Should(Equal(gobreaker.StateHalfOpen))

		// half-open -> open: a failed probe re-trips via gobreaker onFailure,
		// which does NOT pass through ReadyToTrip (gobreaker v2.4.0
		// gobreaker.go:295-296), so no fresh counts exist at OnStateChange.
		closeIfPresent(cbt.RoundTrip(req))

		events := spy.circuitBreakerTrips()
		Expect(events).To(HaveLen(2), "expected initial trip plus one half-open re-trip event")
		retrip := events[1]
		Expect(retrip.Detail["circuit_name"]).To(Equal("ka"))
		Expect(retrip.Detail["from_state"]).To(Equal(gobreaker.StateHalfOpen.String()))
		Expect(retrip.Detail["to_state"]).To(Equal(gobreaker.StateOpen.String()))
		Expect(retrip.Detail).NotTo(HaveKey("failure_count"),
			"half-open re-trip must omit failure_count: gobreaker clears counts in setState before OnStateChange and onFailure re-trips carry no fresh count — emitting one would fabricate the stale previous-trip snapshot")
	})
})
