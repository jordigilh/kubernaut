package audit_test

import (
	"context"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/metrics"
)

// IT-AF-2989-001 [BR-AUDIT-005, AU-3, SI-10]: a detailInt numeric containment
// fallback reaches the REAL AF metrics registry through the exact wiring shape
// cmd/apifrontend uses (metrics.NewRegistry → NewStoreAdapter(store, logger,
// WithEnumFallbackObserver(reg))) — CHECKPOINT W wiring proof for the
// detail_int site value on af_audit_enum_fallback_total — while the event
// still persists through the real persist-path validation.
var _ = Describe("IT-AF-2989 detailInt fallback observability wiring", func() {
	It("increments af_audit_enum_fallback_total{site=\"detail_int\"} on the AF registry when a numeric producer value falls back", func() {
		reg := metrics.NewRegistry()
		store := &validatingFallbackStore{}
		adapter := audit.NewStoreAdapter(store, logr.Discard(), audit.WithEnumFallbackObserver(reg))

		adapter.Emit(context.Background(), &audit.Event{
			Type:          audit.EventCircuitBreakerTrip,
			CorrelationID: "sess-2989",
			RequestID:     "sess-2989",
			UserID:        "operator@corp",
			Detail: map[string]string{
				"circuit_name": "ds", "failure_count": "many",
			},
		})

		Expect(store.stored).To(HaveLen(1), "the event must persist through the real persist-path validation, not drop")

		families, err := reg.Gather()
		Expect(err).NotTo(HaveOccurred())

		var fallbackValue float64
		var fallbackSeen bool
		for _, family := range families {
			if family.GetName() != "af_audit_enum_fallback_total" {
				continue
			}
			for _, metric := range family.GetMetric() {
				labels := metricLabelMap(metric.GetLabel())
				if labels["site"] == "detail_int" && labels["field"] == "failure_count" {
					fallbackValue = metric.GetCounter().GetValue()
					fallbackSeen = true
				}
			}
		}
		Expect(fallbackSeen).To(BeTrue(), "af_audit_enum_fallback_total must expose the detail_int sample")
		Expect(fallbackValue).To(Equal(float64(1)), "one producer bug, one increment")
	})
})
