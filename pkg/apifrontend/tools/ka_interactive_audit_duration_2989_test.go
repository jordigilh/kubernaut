package tools_test

import (
	"context"
	"encoding/json"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	sharedaudit "github.com/jordigilh/kubernaut/pkg/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ka"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/tools"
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

// UT-AF-2989-007/008 [BR-AUDIT-005, AU-3, SI-10]: the interactive tools'
// tool.executed events carry a measured numeric execution_duration_ms, so
// the detail_int containment site records no fallback on the happy path.
var _ = Describe("Interactive tool audit duration (#2989)", func() {

	emitThroughStore := func(handler func(context.Context, ka.MCPClient, tools.InteractiveActionArgs, audit.Emitter) (tools.InteractiveActionResult, error), args tools.InteractiveActionArgs) (*stubAuditStore, *capturingFallbackObserver) {
		obs := &capturingFallbackObserver{}
		store := &stubAuditStore{}
		adapter := audit.NewStoreAdapter(store, logr.Discard(), audit.WithEnumFallbackObserver(obs))

		mockMCP := &ka.MockMCPClient{
			InvokeActionFn: func(_ context.Context, _ ka.InvokeActionArgs) (*ka.InvokeActionResult, error) {
				return &ka.InvokeActionResult{Status: "active", SessionID: "s-2989"}, nil
			},
		}
		_, err := handler(context.Background(), mockMCP, args, adapter)
		Expect(err).NotTo(HaveOccurred())
		return store, obs
	}

	storedDuration := func(store *stubAuditStore) float64 {
		Expect(store.stored).To(HaveLen(1))
		raw, err := store.stored[0].MarshalJSON()
		Expect(err).NotTo(HaveOccurred())
		var envelope struct {
			EventData map[string]any `json:"event_data"`
		}
		Expect(json.Unmarshal(raw, &envelope)).To(Succeed())
		duration, ok := envelope.EventData["execution_duration_ms"].(float64)
		Expect(ok).To(BeTrue(), "execution_duration_ms must be present and numeric")
		return duration
	}

	It("UT-AF-2989-007: kubernaut_message emits a measured numeric execution_duration_ms and raises no detail_int fallback", func() {
		store, obs := emitThroughStore(tools.HandleMessage, tools.InteractiveActionArgs{RRID: "rr-prod-001", Message: "check logs"})
		Expect(storedDuration(store)).To(BeNumerically(">=", 0),
			"a measured wall-clock duration is non-negative")
		Expect(obs.observations).To(BeEmpty(),
			"a contract-complete emitter must not raise a numeric containment fallback")
	})

	It("UT-AF-2989-008: kubernaut_status emits a measured numeric execution_duration_ms and raises no detail_int fallback", func() {
		store, obs := emitThroughStore(tools.HandleStatus, tools.InteractiveActionArgs{RRID: "rr-prod-001"})
		Expect(storedDuration(store)).To(BeNumerically(">=", 0))
		Expect(obs.observations).To(BeEmpty())
	})
})
