package resilience

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	sharedaudit "github.com/jordigilh/kubernaut/pkg/audit"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
)

// capturingFallbackObserver records EnumFallbackObserver increments.
type capturingFallbackObserver struct {
	observations []string
}

func (o *capturingFallbackObserver) ObserveAuditEnumFallback(site, field string) {
	o.observations = append(o.observations, site+"/"+field)
}

// stubAuditStore records stored requests without validation (the fallback
// assertions here run below the persist-path validation layer).
type stubAuditStore struct {
	stored []*ogenclient.AuditEventRequest
}

func (s *stubAuditStore) StoreAudit(_ context.Context, event *ogenclient.AuditEventRequest) error {
	s.stored = append(s.stored, event)
	return nil
}
func (*stubAuditStore) Flush(context.Context) error { return nil }
func (*stubAuditStore) Close() error                 { return nil }

var _ sharedaudit.AuditStore = (*stubAuditStore)(nil)

// UT-AF-2989-010 [BR-AUDIT-005, AU-3, SI-10]: a circuitbreaker.trip emitted
// by the real transport carries a truthful numeric failure_count (the
// configured threshold on a Closed→Open trip — ReadyToTrip fires at
// ConsecutiveFailures >= threshold and the first crossing is equality), so
// the detail_int containment site records no fallback.
// Numeric-contract-complete only: the same events still
// persist an empty required circuit_name (string family, deferred out of
// scope in docs/tests/2989/TEST_PLAN.md §5).
var _ = Describe("CircuitBreakerAuditFunc numeric containment (#2989)", func() {
	It("UT-AF-2989-010: a real trip emits a numeric failure_count and raises no detail_int fallback", func() {
		obs := &capturingFallbackObserver{}
		store := &stubAuditStore{}
		adapter := audit.NewStoreAdapter(store, logr.Discard(), audit.WithEnumFallbackObserver(obs))

		base := roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("fail")
		})
		cbt := NewCircuitBreakerTransport(base, &CircuitBreakerConfig{
			Name:             "test-cb-2989",
			MaxRequests:      1,
			Interval:         10 * time.Second,
			Timeout:          50 * time.Millisecond,
			FailureThreshold: 2,
			DependencyName:   "ka",
			AuditFunc:        CircuitBreakerAuditFunc(adapter),
		})

		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://example.com/test", http.NoBody)
		Expect(err).NotTo(HaveOccurred())
		closeIfPresent(cbt.RoundTrip(req))
		closeIfPresent(cbt.RoundTrip(req))

		Expect(store.stored).To(HaveLen(1), "one trip, one persisted circuitbreaker.trip event")
		raw, err := store.stored[0].MarshalJSON()
		Expect(err).NotTo(HaveOccurred())
		var envelope struct {
			EventData map[string]any `json:"event_data"`
		}
		Expect(json.Unmarshal(raw, &envelope)).To(Succeed())
		Expect(envelope.EventData).To(HaveKeyWithValue("failure_count", float64(2)),
			"failure_count must carry the consecutive-failure count at the trip: the threshold, since ReadyToTrip fires at equality")
		Expect(envelope.EventData).To(HaveKeyWithValue("circuit_name", "ka"),
			"the payload's schema-required circuit_name carries the dependency name, never empty")
		Expect(obs.observations).To(BeEmpty(),
			"a contract-complete emitter must not raise a numeric containment fallback")
	})
})

// UT-AF-2989-011 [BR-AUDIT-005, AU-3, SI-10]: the transition-shape counts:
// a RECOVERY transition (open → half-open) carries failure_count 0 —
// factually what gobreaker's reset counters hold at that transition — and
// the half-open re-trip (half-open → open) carries 1, since gobreaker trips
// a half-open breaker on its first failed probe; both carry the configured
// threshold via the payload's optional threshold field. All stay
// contract-complete: no detail_int fallback.
var _ = Describe("CircuitBreakerAuditFunc per-transition failure_count (#2989 fresh-eyes)", func() {
	It("UT-AF-2989-011: a recovery transition emits failure_count 0 and the threshold, raising no fallback", func() {
		obs := &capturingFallbackObserver{}
		store := &stubAuditStore{}
		adapter := audit.NewStoreAdapter(store, logr.Discard(), audit.WithEnumFallbackObserver(obs))

		base := roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("fail")
		})
		cbt := NewCircuitBreakerTransport(base, &CircuitBreakerConfig{
			Name:             "test-cb-2989-recovery",
			MaxRequests:      1,
			Interval:         10 * time.Second,
			Timeout:          20 * time.Millisecond,
			FailureThreshold: 2,
			DependencyName:   "ka",
			AuditFunc:        CircuitBreakerAuditFunc(adapter),
		})

		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://example.com/test", http.NoBody)
		Expect(err).NotTo(HaveOccurred())
		closeIfPresent(cbt.RoundTrip(req))
		closeIfPresent(cbt.RoundTrip(req)) // trips: *→open
		time.Sleep(40 * time.Millisecond)  // timeout elapses → half-open probe
		closeIfPresent(cbt.RoundTrip(req)) // open→half-open, probe fails → back to open

		Expect(store.stored).To(HaveLen(3),
			"trip (*→open), recovery transition (open→half-open), and the failed probe's half-open→open")
		raw, err := store.stored[1].MarshalJSON()
		Expect(err).NotTo(HaveOccurred())
		var envelope struct {
			EventData map[string]any `json:"event_data"`
		}
		Expect(json.Unmarshal(raw, &envelope)).To(Succeed())
		Expect(envelope.EventData).To(HaveKeyWithValue("failure_count", float64(0)),
			"a recovery transition carries the factually-reset 0, not the trip threshold")
		Expect(envelope.EventData).To(HaveKeyWithValue("threshold", float64(2)),
			"the configured threshold rides the optional threshold field on every transition")
		rawTrip, err := store.stored[2].MarshalJSON()
		Expect(err).NotTo(HaveOccurred())
		Expect(json.Unmarshal(rawTrip, &envelope)).To(Succeed())
		Expect(envelope.EventData).To(HaveKeyWithValue("failure_count", float64(1)),
			"a half-open breaker trips on its FIRST failed probe, so the trip count is 1, not the threshold")
		Expect(envelope.EventData).To(HaveKeyWithValue("threshold", float64(2)))
		Expect(obs.observations).To(BeEmpty())
	})
})
