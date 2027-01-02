package resilience

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/sony/gobreaker/v2"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
)

// BR-AUDIT-005 (#2994 Slice 1): the resilience-path circuitbreaker.trip Detail
// must use the keys audit.buildCircuitBreakerTripPayload reads (circuit_name,
// failure_count), matching the conforming sibling
// launcher/reinvoking_runner.go emit — or both REQUIRED fields persist empty
// (SOC2 CC7.2, FedRAMP AU-2/AU-3, ASVS v5.0.0 V16.2.1/V16.2.4/V16.5.3).
var _ = Describe("circuitbreaker.trip detail keys (#2994)", func() {
	It("UT-AF-2994-008: writes circuit_name and the captured failure count on trip", func() {
		spy := &auditSpyEmitter{}
		cbt := NewCircuitBreakerTransport(roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return nil, errors.New("fail")
		}), &CircuitBreakerConfig{
			Name:             "test-cb-2994",
			MaxRequests:      1,
			Interval:         10 * time.Second,
			Timeout:          50 * time.Millisecond,
			FailureThreshold: 2,
			DependencyName:   "ka",
			AuditFunc:        CircuitBreakerAuditFunc(spy),
		})

		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://example.com/test", http.NoBody)
		Expect(err).NotTo(HaveOccurred())
		closeIfPresent(cbt.RoundTrip(req))
		closeIfPresent(cbt.RoundTrip(req))

		events := spy.eventsByType(audit.EventCircuitBreakerTrip)
		Expect(events).To(HaveLen(1), "expected exactly one circuitbreaker.trip event")
		detail := events[0].Detail
		Expect(detail["circuit_name"]).To(Equal("ka"),
			"BR-AUDIT-005/AU-3: buildCircuitBreakerTripPayload reads circuit_name; the old dependency key was dropped")
		Expect(detail).To(HaveKey("failure_count"),
			"BR-AUDIT-005/AU-3: buildCircuitBreakerTripPayload reads failure_count; without it the REQUIRED field persists empty")
		count, convErr := strconv.Atoi(detail["failure_count"])
		Expect(convErr).NotTo(HaveOccurred())
		Expect(count).To(Equal(2), "gobreaker v2 clears counts in setState before OnStateChange fires; the count must be captured in ReadyToTrip")
		Expect(detail["from_state"]).To(Equal(gobreaker.StateClosed.String()), "DD keeps from_state/to_state as extras")
		Expect(detail["to_state"]).To(Equal(gobreaker.StateOpen.String()))
	})

	It("UT-AF-2994-023: recovery transitions emit no circuitbreaker.trip event", func() {
		spy := &auditSpyEmitter{}
		var calls int32
		cbt := NewCircuitBreakerTransport(roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			if atomic.AddInt32(&calls, 1) > 2 {
				// Probe after the recovery window: succeeds, closing the breaker.
				return newResponse(http.StatusOK), nil
			}
			return nil, errors.New("fail")
		}), &CircuitBreakerConfig{
			Name:             "test-cb-2994-recovery",
			MaxRequests:      1,
			Interval:         10 * time.Second,
			Timeout:          50 * time.Millisecond,
			FailureThreshold: 2,
			DependencyName:   "ka",
			AuditFunc:        CircuitBreakerAuditFunc(spy),
		})

		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://example.com/test", http.NoBody)
		Expect(err).NotTo(HaveOccurred())
		closeIfPresent(cbt.RoundTrip(req))
		closeIfPresent(cbt.RoundTrip(req))
		Expect(cbt.State()).To(Equal(gobreaker.StateOpen), "precondition: two failures trip the breaker")

		// Recovery window: the next request transitions open->half-open
		// (before the probe) and, on probe success, half-open->closed.
		time.Sleep(60 * time.Millisecond)
		closeIfPresent(cbt.RoundTrip(req))
		Expect(cbt.State()).To(Equal(gobreaker.StateClosed), "precondition: the probe succeeded and closed the breaker")

		events := spy.eventsByType(audit.EventCircuitBreakerTrip)
		Expect(events).To(HaveLen(1),
			"BR-AUDIT-005/AU-2: only the genuine closed->open trip may emit; open->half-open and half-open->closed recoveries must not fabricate trip records out of a recovery")
	})
})
