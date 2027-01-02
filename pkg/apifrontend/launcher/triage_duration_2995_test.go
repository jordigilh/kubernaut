package launcher

import (
	"context"
	"encoding/json"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/a2aproject/a2a-go/a2a"
	"github.com/a2aproject/a2a-go/a2asrv"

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

// UT-AF-2995-P1 [BR-AUDIT-005, AU-3, SI-10]: the real before→after callback
// pair measures a numeric triage_duration_ms on triage.completed, so the
// detail_int containment site records no fallback — the launcher producer
// gap is closed in this PR rather than deferred.
var _ = Describe("triage duration measurement (#2995 producer fix)", func() {
	It("UT-AF-2995-P1: before→after measures a numeric triage_duration_ms and raises no detail_int fallback", func() {
		obs := &capturingFallbackObserver{}
		store := &stubAuditStore{}
		adapter := audit.NewStoreAdapter(store, logr.Discard(), audit.WithEnumFallbackObserver(obs))

		before := buildBeforeExecuteCallback(nil, adapter)
		after := buildAfterExecuteCallback(logr.Discard(), adapter)

		reqCtx := &a2asrv.RequestContext{TaskID: "task-2995-p1", ContextID: "ctx-2995-p1"}
		newCtx, err := before(context.Background(), reqCtx)
		Expect(err).NotTo(HaveOccurred())

		execCtx := &stubExecutorContext{Context: newCtx}
		finalEvent := &a2a.TaskStatusUpdateEvent{TaskID: "task-2995-p1"}
		Expect(after(execCtx, finalEvent, nil)).To(Succeed())

		var triageEvent *ogenclient.AuditEventRequest
		for _, ev := range store.stored {
			if ev.EventType == "apifrontend.triage.completed" {
				triageEvent = ev
			}
		}
		Expect(triageEvent).NotTo(BeNil(), "the after-callback must persist a triage.completed event")
		raw, err := triageEvent.MarshalJSON()
		Expect(err).NotTo(HaveOccurred())
		var envelope struct {
			EventData map[string]any `json:"event_data"`
		}
		Expect(json.Unmarshal(raw, &envelope)).To(Succeed())
		duration, ok := envelope.EventData["triage_duration_ms"].(float64)
		Expect(ok).To(BeTrue(), "triage_duration_ms must be present and numeric")
		Expect(duration).To(BeNumerically(">=", 0), "a measured wall-clock duration is non-negative")
		Expect(obs.observations).To(BeEmpty(),
			"a contract-complete emitter must not raise a numeric containment fallback")
	})

	It("UT-AF-2995-P2: a user before-callback that rebuilds its context cannot drop the triage start", func() {
		obs := &capturingFallbackObserver{}
		store := &stubAuditStore{}
		adapter := audit.NewStoreAdapter(store, logr.Discard(), audit.WithEnumFallbackObserver(obs))

		// A user callback returning a FRESH context (not deriving from the
		// passed one) — the OCR ensemble's 1/4 finding: the start time must
		// survive it because it is injected after the user callback returns.
		rebuilding := func(_ context.Context) (context.Context, error) {
			return context.Background(), nil
		}
		before := buildBeforeExecuteCallback(rebuilding, adapter)
		after := buildAfterExecuteCallback(logr.Discard(), adapter)

		reqCtx := &a2asrv.RequestContext{TaskID: "task-2995-p2", ContextID: "ctx-2995-p2"}
		newCtx, err := before(context.Background(), reqCtx)
		Expect(err).NotTo(HaveOccurred())

		execCtx := &stubExecutorContext{Context: newCtx}
		finalEvent := &a2a.TaskStatusUpdateEvent{TaskID: "task-2995-p2"}
		Expect(after(execCtx, finalEvent, nil)).To(Succeed())

		var triageEvent *ogenclient.AuditEventRequest
		for _, ev := range store.stored {
			if ev.EventType == "apifrontend.triage.completed" {
				triageEvent = ev
			}
		}
		Expect(triageEvent).NotTo(BeNil())
		raw, err := triageEvent.MarshalJSON()
		Expect(err).NotTo(HaveOccurred())
		var envelope struct {
			EventData map[string]any `json:"event_data"`
		}
		Expect(json.Unmarshal(raw, &envelope)).To(Succeed())
		_, ok := envelope.EventData["triage_duration_ms"].(float64)
		Expect(ok).To(BeTrue(), "the triage start must survive a context-rebuilding user callback")
		Expect(obs.observations).To(BeEmpty())
	})
})
