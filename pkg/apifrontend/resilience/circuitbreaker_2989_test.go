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
// configured threshold the trip decision used — the launcher emitter's
// semantics), so the detail_int containment site records no fallback.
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
			"failure_count must carry the configured threshold the trip decision used")
		Expect(obs.observations).To(BeEmpty(),
			"a contract-complete emitter must not raise a numeric containment fallback")
	})
})
