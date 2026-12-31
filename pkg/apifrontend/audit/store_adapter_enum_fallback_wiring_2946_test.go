package audit_test

import (
	"context"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	dto "github.com/prometheus/client_model/go"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/metrics"
	sharedaudit "github.com/jordigilh/kubernaut/pkg/audit"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
)

// validatingFallbackStore mirrors BufferedAuditStore's persist contract
// (validatingStore lineage, #2749) for the #2946 wiring spec: every stored
// event must pass ValidateAuditEventRequest against the embedded OpenAPI
// spec copy.
type validatingFallbackStore struct {
	stored []*ogenclient.AuditEventRequest
}

func (s *validatingFallbackStore) StoreAudit(_ context.Context, event *ogenclient.AuditEventRequest) error {
	if err := sharedaudit.ValidateAuditEventRequest(event); err != nil {
		return err
	}
	s.stored = append(s.stored, event)
	return nil
}

func (*validatingFallbackStore) Flush(context.Context) error { return nil }
func (*validatingFallbackStore) Close() error                 { return nil }

var _ sharedaudit.AuditStore = (*validatingFallbackStore)(nil)

// IT-AF-2946-001 [BR-AUDIT-005, AU-3, SI-10]: a containment fallback reaches
// the REAL AF metrics registry through the exact wiring shape cmd/apifrontend
// uses (metrics.NewRegistry → NewStoreAdapter(store, logger,
// WithEnumFallbackObserver(reg))) — CHECKPOINT W wiring proof for the
// af_audit_enum_fallback_total counter — while the event still persists
// through the real persist-path validation (the #2930 contract).
var _ = Describe("IT-AF-2946 enum fallback observability wiring", func() {
	It("increments af_audit_enum_fallback_total on the AF registry when a producer value falls back", func() {
		reg := metrics.NewRegistry()
		store := &validatingFallbackStore{}
		adapter := audit.NewStoreAdapter(store, logr.Discard(), audit.WithEnumFallbackObserver(reg))

		adapter.Emit(context.Background(), &audit.Event{
			Type:          audit.EventSessionCreated,
			CorrelationID: "sess-2946",
			RequestID:     "sess-2946",
			UserID:        "operator@corp",
			Detail: map[string]string{
				"session_id": "sess-1", "a2a_task_id": "task-1", "user_identity": "alice",
				"join_mode": "bogus-value",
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
				if labels["site"] == "detail_enum" && labels["field"] == "join_mode" {
					fallbackValue = metric.GetCounter().GetValue()
					fallbackSeen = true
				}
			}
		}
		Expect(fallbackSeen).To(BeTrue(), "af_audit_enum_fallback_total must expose the site/field sample")
		Expect(fallbackValue).To(Equal(float64(1)), "one producer bug, one increment")
	})
})

func metricLabelMap(labels []*dto.LabelPair) map[string]string {
	result := make(map[string]string, len(labels))
	for _, l := range labels {
		result[l.GetName()] = l.GetValue()
	}
	return result
}
