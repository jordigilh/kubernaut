package audit

import (
	"context"
	"encoding/json"

	"github.com/go-logr/logr"
	"github.com/go-logr/zapr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	sharedaudit "github.com/jordigilh/kubernaut/pkg/audit"
)

// UT-AF-2989-001..005 [BR-AUDIT-005, AU-3, SI-10]: a numeric containment
// fallback at any detailInt site is observable — one observer increment and
// one log line per fallback, with the field and the raw producer value —
// while the event still persists with its lineage default (0 or unset),
// the persist-not-drop contract extended to the numeric family. Absent
// keys are observed only at schema-required sites; the two optional sites
// (total_events, event_count) stay legitimate when the key is absent.
var _ = Describe("UT-AF-2989 detailInt numeric containment fallback observability", func() {

	emitObserved := func(obs *capturingFallbackObserver, eventType EventType, detail map[string]string) *validatingStore {
		store := &validatingStore{validate: sharedaudit.ValidateAuditEventRequest}
		adapter := NewStoreAdapter(store, logr.Discard(), WithEnumFallbackObserver(obs))
		adapter.Emit(context.Background(), &Event{
			Type:          eventType,
			CorrelationID: "sess-2989",
			RequestID:     "sess-2989",
			UserID:        "operator@corp",
			Detail:        detail,
		})
		return store
	}

	It("UT-AF-2989-001: a malformed required numeric records site and field, and the event still persists the 0 default", func() {
		obs := &capturingFallbackObserver{}
		store := emitObserved(obs, EventCircuitBreakerTrip, map[string]string{
			"circuit_name": "ds", "failure_count": "many",
		})
		Expect(store.stored).To(HaveLen(1), "the persist-not-drop contract is unchanged")
		Expect(obs.observations).To(Equal([]fallbackObservation{
			{site: "detail_int", field: "failure_count"},
		}), "a malformed producer number must be observable with its site and field")
	})

	It("UT-AF-2989-002: an absent required numeric records the fallback; the event still persists", func() {
		obs := &capturingFallbackObserver{}
		store := emitObserved(obs, EventWorkflowDiscovery, map[string]string{
			"rr_id": "rr-1",
		})
		Expect(store.stored).To(HaveLen(1))
		Expect(obs.observations).To(Equal([]fallbackObservation{
			{site: "detail_int", field: "workflow_count"},
		}), "an absent schema-required numeric is a producer bug, not a legitimate default")
	})

	It("UT-AF-2989-003: malformed optionals are observed; absent optionals record nothing", func() {
		obs := &capturingFallbackObserver{}
		store := emitObserved(obs, EventConsoleAuditLifecycleRead, map[string]string{
			"result_state": "success", "total_events": "lots",
		})
		Expect(store.stored).To(HaveLen(1))
		Expect(obs.observations).To(Equal([]fallbackObservation{
			{site: "detail_int", field: "total_events"},
		}), "a malformed optional count must be observable even though the field stays unset")

		countObs := &capturingFallbackObserver{}
		countStore := emitObserved(countObs, EventConsoleSessionTranscriptRead, map[string]string{
			"result_state": "success", "event_count": "many",
		})
		Expect(countStore.stored).To(HaveLen(1))
		Expect(countObs.observations).To(Equal([]fallbackObservation{
			{site: "detail_int", field: "event_count"},
		}), "a malformed recorded count persists as the corrupted 0 but must stay observable")

		absentObs := &capturingFallbackObserver{}
		absentStore := emitObserved(absentObs, EventConsoleAuditLifecycleRead, map[string]string{
			"result_state": "success",
		})
		absentCountStore := emitObserved(absentObs, EventConsoleSessionTranscriptRead, map[string]string{
			"result_state": "success",
		})
		Expect(absentStore.stored).To(HaveLen(1))
		Expect(absentCountStore.stored).To(HaveLen(1))
		Expect(absentObs.observations).To(BeEmpty(),
			"absent optional counts are the documented unset-field case, not a fallback")
	})

	It("UT-AF-2989-004: valid values across all seven detailInt sites record nothing", func() {
		obs := &capturingFallbackObserver{}
		for _, emit := range []struct {
			eventType EventType
			detail    map[string]string
		}{
			{EventCircuitBreakerTrip, map[string]string{"circuit_name": "ds", "failure_count": "5"}},
			{EventSessionCompleted, map[string]string{"session_id": "sess-1", "terminal_phase": "Completed", "total_duration_ms": "12345"}},
			{EventTriageCompleted, map[string]string{"session_id": "sess-1", "triage_outcome": "escalated", "triage_duration_ms": "500"}},
			{EventToolExecuted, map[string]string{"session_id": "sess-1", "tool_name": "kubectl_get", "execution_duration_ms": "100", "tool_outcome": "success"}},
			{EventWorkflowDiscovery, map[string]string{"rr_id": "rr-1", "workflow_count": "2"}},
			{EventConsoleAuditLifecycleRead, map[string]string{"result_state": "success", "total_events": "120"}},
			{EventConsoleSessionTranscriptRead, map[string]string{"result_state": "success", "event_count": "3"}},
		} {
			store := emitObserved(obs, emit.eventType, emit.detail)
			Expect(store.stored).To(HaveLen(1), "valid-value %s event must persist", emit.eventType)
		}
		Expect(obs.observations).To(BeEmpty(), "no valid numeric may raise a fallback observation")
	})

	It("UT-AF-2989-006: an out-of-range numeric records the fallback and persists the 0 default, not strconv's clamped value", func() {
		obs := &capturingFallbackObserver{}
		store := emitObserved(obs, EventWorkflowDiscovery, map[string]string{
			"rr_id": "rr-1", "workflow_count": "9223372036854775808",
		})
		Expect(store.stored).To(HaveLen(1))
		Expect(obs.observations).To(Equal([]fallbackObservation{
			{site: "detail_int", field: "workflow_count"},
		}), "a range-overflow producer value must be observable")
		raw, err := store.stored[0].MarshalJSON()
		Expect(err).NotTo(HaveOccurred())
		var envelope struct {
			EventData map[string]any `json:"event_data"`
		}
		Expect(json.Unmarshal(raw, &envelope)).To(Succeed())
		Expect(envelope.EventData).To(HaveKeyWithValue("workflow_count", float64(0)),
			"the family default 0 is the documented range-error result, never strconv's clamped MaxInt64")
	})

	It("UT-AF-2989-015: a negative value records the fallback and persists the 0 default (no detailInt field is legitimately negative)", func() {
		obs := &capturingFallbackObserver{}
		store := emitObserved(obs, EventToolExecuted, map[string]string{
			"session_id": "sess-1", "tool_name": "kubectl_get", "tool_outcome": "success",
			"execution_duration_ms": "-1",
		})
		Expect(store.stored).To(HaveLen(1))
		raw, err := store.stored[0].MarshalJSON()
		Expect(err).NotTo(HaveOccurred())
		var envelope struct {
			EventData map[string]any `json:"event_data"`
		}
		Expect(json.Unmarshal(raw, &envelope)).To(Succeed())
		Expect(envelope.EventData).To(HaveKeyWithValue("execution_duration_ms", float64(0)),
			"a negative producer value persists the family default, never the negative")
		Expect(obs.observations).To(Equal([]fallbackObservation{
			{site: "detail_int", field: "execution_duration_ms"},
		}), "a negative value is the same silent-corruption class as a malformed one")

		optionalObs := &capturingFallbackObserver{}
		optionalStore := emitObserved(optionalObs, EventConsoleSessionTranscriptRead, map[string]string{
			"result_state": "success", "event_count": "-5",
		})
		Expect(optionalStore.stored).To(HaveLen(1))
		countRaw, err := optionalStore.stored[0].MarshalJSON()
		Expect(err).NotTo(HaveOccurred())
		var countEnvelope struct {
			EventData map[string]any `json:"event_data"`
		}
		Expect(json.Unmarshal(countRaw, &countEnvelope)).To(Succeed())
		Expect(countEnvelope.EventData).To(HaveKeyWithValue("event_count", float64(0)),
			"a negative recorded count persists the 0 default, not the negative")
		Expect(optionalObs.observations).To(Equal([]fallbackObservation{
			{site: "detail_int", field: "event_count"},
		}))
	})

	It("UT-AF-2989-005: the fallback log line carries the field and the raw producer value", func() {
		core, logs := observer.New(zap.InfoLevel)
		store := &validatingStore{validate: sharedaudit.ValidateAuditEventRequest}
		adapter := NewStoreAdapter(store, zapr.NewLogger(zap.New(core)))
		adapter.Emit(context.Background(), &Event{
			Type:          EventTriageCompleted,
			CorrelationID: "sess-2989",
			RequestID:     "sess-2989",
			UserID:        "operator@corp",
			Detail: map[string]string{
				"session_id": "sess-1", "triage_outcome": "escalated", "triage_duration_ms": "500ms",
			},
		})
		Expect(store.stored).To(HaveLen(1))

		var matched bool
		for _, entry := range logs.All() {
			fields := entry.ContextMap()
			if fields["field"] == "triage_duration_ms" && fields["raw_value"] == "500ms" &&
				fields["site"] == "detail_int" && fields["correlation_id"] == "sess-2989" {
				matched = true
			}
		}
		Expect(matched).To(BeTrue(),
			"the numeric fallback log must carry site, field, raw value and correlation id for CC7.2 reconstruction")
	})
})
