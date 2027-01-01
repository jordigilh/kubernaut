package audit

import (
	"context"
	"errors"

	"github.com/go-logr/logr"
	"github.com/go-logr/zapr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	sharedaudit "github.com/jordigilh/kubernaut/pkg/audit"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
)

// UT-AF-2946-001..007 [BR-AUDIT-005, AU-3, SI-10]: a containment fallback
// taken at ANY of the four sites in store_adapter.go (detailEnum, the
// degraded marker switch, ambiguityReasonValue, consoleResultState) is
// observable — one observer increment and one log line per fallback, with
// the field and the raw producer value — while the event still persists
// (the persist-not-drop contract is unchanged: never drop).
type fallbackObservation struct {
	site  string
	field string
}

type capturingFallbackObserver struct {
	observations []fallbackObservation
}

func (o *capturingFallbackObserver) ObserveAuditEnumFallback(site, field string) {
	o.observations = append(o.observations, fallbackObservation{site: site, field: field})
}

var _ = Describe("UT-AF-2946 enum containment fallback observability", func() {

	// emitObserved emits through the real persist path (validatingStore
	// lineage, the UT-AF-2930 pattern) with the observer wired the way
	// cmd/apifrontend wires it.
	emitObserved := func(obs *capturingFallbackObserver, eventType EventType, detail map[string]string) *validatingStore {
		store := &validatingStore{validate: sharedaudit.ValidateAuditEventRequest}
		adapter := NewStoreAdapter(store, logr.Discard(), WithEnumFallbackObserver(obs))
		adapter.Emit(context.Background(), &Event{
			Type:          eventType,
			CorrelationID: "sess-2946",
			RequestID:     "sess-2946",
			UserID:        "operator@corp",
			Detail:        detail,
		})
		return store
	}

	It("UT-AF-2946-001: a detailEnum fallback records site and field, and the event still persists", func() {
		obs := &capturingFallbackObserver{}
		store := emitObserved(obs, EventSessionCreated, map[string]string{
			"session_id": "sess-1", "a2a_task_id": "task-1", "user_identity": "alice",
			"join_mode": "bogus-value",
		})
		Expect(store.stored).To(HaveLen(1), "the #2930 persist-not-drop contract is unchanged")
		Expect(obs.observations).To(Equal([]fallbackObservation{
			{site: "detail_enum", field: "join_mode"},
		}), "the fallback must be observable with its site and field")
	})

	It("UT-AF-2946-002: an absent required enum records one deduplicated observation (envelope and payload normalize the same bug)", func() {
		obs := &capturingFallbackObserver{}
		store := emitObserved(obs, EventToolExecuted, map[string]string{
			"session_id": "sess-1", "tool_name": "kubectl_get", "execution_duration_ms": "100",
		})
		Expect(store.stored).To(HaveLen(1))
		Expect(obs.observations).To(Equal([]fallbackObservation{
			{site: "detail_enum", field: "tool_outcome"},
		}), "classification and payload must not double-count one producer bug")
	})

	It("UT-AF-2946-003: a bogus degraded marker records the skip; an absent key records nothing (legitimate optional field)", func() {
		obs := &capturingFallbackObserver{}
		store := emitObserved(obs, EventSessionPhaseChanged, map[string]string{
			"session_id": "sess-1", "from_phase": "Pending", "to_phase": "Running",
			"degraded": "bogus-value",
		})
		Expect(store.stored).To(HaveLen(1))
		Expect(obs.observations).To(Equal([]fallbackObservation{
			{site: "degraded_marker", field: "degraded"},
		}))

		absentObs := &capturingFallbackObserver{}
		absentStore := emitObserved(absentObs, EventSessionPhaseChanged, map[string]string{
			"session_id": "sess-1", "from_phase": "Pending", "to_phase": "Running",
		})
		Expect(absentStore.stored).To(HaveLen(1))
		Expect(absentObs.observations).To(BeEmpty(), "an absent degraded key is the documented unset-field case, not a fallback")
	})

	It("UT-AF-2946-004: a bogus or absent ambiguity_reason records the fallback", func() {
		obs := &capturingFallbackObserver{}
		store := emitObserved(obs, EventSeverityTriageAmbiguous, map[string]string{
			"ambiguity_reason": "bogus-value", "api_group": "apps",
		})
		Expect(store.stored).To(HaveLen(1))
		Expect(obs.observations).To(Equal([]fallbackObservation{
			{site: "ambiguity_reason", field: "ambiguity_reason"},
		}))

		absentObs := &capturingFallbackObserver{}
		absentStore := emitObserved(absentObs, EventSeverityTriageAmbiguous, map[string]string{
			"api_group": "apps",
		})
		Expect(absentStore.stored).To(HaveLen(1))
		Expect(absentObs.observations).To(Equal([]fallbackObservation{
			{site: "ambiguity_reason", field: "ambiguity_reason"},
		}), "an absent required reason is a producer bug, not a legitimate default")
	})

	It("UT-AF-2946-005: a bogus or absent console result_state records the fallback", func() {
		obs := &capturingFallbackObserver{}
		store := emitObserved(obs, EventConsoleClusterListRead, map[string]string{
			"result_state": "exploded",
		})
		Expect(store.stored).To(HaveLen(1))
		Expect(obs.observations).To(Equal([]fallbackObservation{
			{site: "console_result_state", field: "result_state"},
		}))

		absentObs := &capturingFallbackObserver{}
		absentStore := emitObserved(absentObs, EventConsoleClusterListRead, map[string]string{})
		Expect(absentStore.stored).To(HaveLen(1))
		Expect(absentObs.observations).To(Equal([]fallbackObservation{
			{site: "console_result_state", field: "result_state"},
		}), "every console read emitter records an explicit result_state; absence is a producer bug")
	})

	It("UT-AF-2946-006: valid values across all four sites record nothing", func() {
		obs := &capturingFallbackObserver{}
		for _, emit := range []struct {
			eventType EventType
			detail    map[string]string
		}{
			{EventAuthSuccess, map[string]string{"auth_method": "jwt", "issuer": "dex"}},
			{EventSessionPhaseChanged, map[string]string{
				"session_id": "sess-1", "from_phase": "Pending", "to_phase": "Running", "degraded": "true",
			}},
			{EventSeverityTriageAmbiguous, map[string]string{"ambiguity_reason": "group_unscopable", "api_group": "apps"}},
			{EventConsoleClusterListRead, map[string]string{"result_state": "success"}},
		} {
			store := emitObserved(obs, emit.eventType, emit.detail)
			Expect(store.stored).To(HaveLen(1), "valid-value %s event must persist", emit.eventType)
		}
		Expect(obs.observations).To(BeEmpty(), "no valid value may raise a fallback observation")
	})

	It("UT-AF-2946-007: the fallback log line carries the field and the raw producer value", func() {
		const bogusTerminalPhase = "bogus-value"
		core, logs := observer.New(zap.InfoLevel)
		store := &validatingStore{validate: sharedaudit.ValidateAuditEventRequest}
		adapter := NewStoreAdapter(store, zapr.NewLogger(zap.New(core)))
		adapter.Emit(context.Background(), &Event{
			Type:          EventSessionCompleted,
			CorrelationID: "sess-2946",
			RequestID:     "sess-2946",
			UserID:        "operator@corp",
			Detail: map[string]string{
				"session_id": "sess-1", "total_duration_ms": "12345", "terminal_phase": bogusTerminalPhase,
			},
		})
		Expect(store.stored).To(HaveLen(1))

		var matched bool
		for _, entry := range logs.All() {
			fields := entry.ContextMap()
			if fields["field"] == "terminal_phase" && fields["raw_value"] == bogusTerminalPhase &&
				fields["site"] == "detail_enum" && fields["correlation_id"] == "sess-2946" {
				matched = true
			}
		}
		Expect(matched).To(BeTrue(),
			"the fallback log must carry site, field, raw value and correlation id for CC7.2 reconstruction")
	})

	It("UT-AF-2946-008: the fallback log's correlation id equals the persisted event's, even when the event carries none (no per-fallback uuid divergence)", func() {
		core, logs := observer.New(zap.InfoLevel)
		store := &validatingStore{validate: sharedaudit.ValidateAuditEventRequest}
		adapter := NewStoreAdapter(store, zapr.NewLogger(zap.New(core)))
		adapter.Emit(context.Background(), &Event{
			Type:   EventSessionCompleted,
			UserID: "operator@corp",
			// no CorrelationID, no RequestID: the stored event and the
			// fallback log must both carry the ONE generated correlation id.
			Detail: map[string]string{
				"session_id": "sess-1", "total_duration_ms": "12345", "terminal_phase": "bogus-value",
			},
		})
		Expect(store.stored).To(HaveLen(1))
		storedCorrelation := store.stored[0].CorrelationID

		var logged []interface{}
		for _, entry := range logs.All() {
			fields := entry.ContextMap()
			if fields["field"] == "terminal_phase" {
				logged = append(logged, fields["correlation_id"])
			}
		}
		Expect(logged).To(HaveLen(1), "exactly one fallback log line for one producer bug")
		Expect(logged[0]).To(Equal(storedCorrelation),
			"the log's correlation id must join to the persisted event, never a freshly generated one")
	})

	It("UT-AF-2946-009: a store rejection still drains the fallback, and a corrected re-emit does not re-report it", func() {
		obs := &capturingFallbackObserver{}
		rejectingStore := &validatingStore{validate: func(*ogenclient.AuditEventRequest) error {
			return errors.New("persist-path validation rejected the event")
		}}
		core, logs := observer.New(zap.InfoLevel)
		adapter := NewStoreAdapter(rejectingStore, zapr.NewLogger(zap.New(core)), WithEnumFallbackObserver(obs))

		e := &Event{
			Type:          EventSessionCreated,
			CorrelationID: "sess-2946",
			RequestID:     "sess-2946",
			UserID:        "operator@corp",
			Detail: map[string]string{
				"session_id": "sess-1", "a2a_task_id": "task-1", "user_identity": "alice",
				"join_mode": "bogus-value",
			},
		}
		adapter.Emit(context.Background(), e)

		Expect(rejectingStore.stored).To(BeEmpty(), "the rejecting store must persist nothing")
		Expect(obs.observations).To(Equal([]fallbackObservation{
			{site: "detail_enum", field: "join_mode"},
		}), "the drain must fire on the store-failure path, not only the success path")
		Expect(e.containmentFallbacks).To(BeEmpty(), "draining resets the per-event record")
		Expect(logs.FilterField(zap.String("field", "join_mode")).Len()).To(Equal(1),
			"the fallback log line must be emitted despite the store rejection")

		// the same event re-emitted with the producer bug corrected must not
		// re-report the drained fallback (drain-and-reset, not accumulate).
		e.Detail["join_mode"] = "takeover"
		adapter.Emit(context.Background(), e)
		Expect(obs.observations).To(HaveLen(1), "a corrected re-emit records no new fallback")
	})
})
