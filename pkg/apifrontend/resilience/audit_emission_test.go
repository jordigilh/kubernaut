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

func (s *auditSpyEmitter) eventsByType(t audit.EventType) []*audit.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*audit.Event
	for _, e := range s.events {
		if e.Type == t {
			out = append(out, e)
		}
	}
	return out
}

// BR-AUDIT-005 (#2994): the two circuit-breaker audit-emission cells this
// branch touched were left in native testing.T (BDD mandate violation on
// touched lines). UT-AF-2994-021/-022 supersede the native
// UT-AF-1156-062/UT-AF-038-024 with assertion semantics preserved exactly
// (SOC2 CC7.2, FedRAMP AU-2/AU-3, ASVS v5.0.0 V16.2.1/V16.2.4/V16.5.3).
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

		events := spy.eventsByType(audit.EventCircuitBreakerTrip)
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
})
