package agent

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"google.golang.org/adk/v2/tool"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	sharedaudit "github.com/jordigilh/kubernaut/pkg/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
)

// capturingFallbackObserver2989 records EnumFallbackObserver increments.
type capturingFallbackObserver2989 struct {
	observations []string
}

func (o *capturingFallbackObserver2989) ObserveAuditEnumFallback(site, field string) {
	o.observations = append(o.observations, site+"/"+field)
}

// stubAuditStore2989 records stored requests without validation (the
// fallback assertions here run below the persist-path validation layer).
type stubAuditStore2989 struct {
	stored []*ogenclient.AuditEventRequest
}

func (s *stubAuditStore2989) StoreAudit(_ context.Context, event *ogenclient.AuditEventRequest) error {
	s.stored = append(s.stored, event)
	return nil
}
func (*stubAuditStore2989) Flush(context.Context) error { return nil }
func (*stubAuditStore2989) Close() error                 { return nil }

var _ sharedaudit.AuditStore = (*stubAuditStore2989)(nil)

// toolContextWithCallID is fakeToolContext with a real FunctionCallID so the
// before/after audit callback pair can correlate the tool call's start time.
type toolContextWithCallID struct {
	fakeToolContext
	callID string
}

func (t toolContextWithCallID) FunctionCallID() string { return t.callID }

// UT-AF-2989-009 [BR-AUDIT-005, AU-3, SI-10]: the A2A audit callback's
// tool.executed event carries a measured numeric execution_duration_ms, so
// the detail_int containment site records no fallback on the happy path —
// every A2A tool call stays alert-silent.
var _ = Describe("newAuditToolCallback numeric containment (#2989)", func() {
	It("UT-AF-2989-009: a real A2A tool call records a numeric execution_duration_ms and raises no detail_int fallback", func() {
		obs := &capturingFallbackObserver2989{}
		store := &stubAuditStore2989{}
		adapter := audit.NewStoreAdapter(store, logr.Discard(), audit.WithEnumFallbackObserver(obs))

		before, after := newAuditToolCallbacks(adapter, nil, "kubernaut-system")

		ctx := context.Background()
		ctx = auth.WithUserIdentity(ctx, &auth.UserIdentity{Username: "operator-2989"})
		tc := toolContextWithCallID{fakeToolContext{Context: ctx}, "call-2989"}

		const toolName = "kubectl_get"
		_, err := before(tc, fakeTool{name: toolName}, nil)
		Expect(err).NotTo(HaveOccurred())
		_, err = after(tc, fakeTool{name: toolName}, nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())

		Expect(store.stored).To(HaveLen(1), "one tool call, one persisted tool.executed event")
		raw, err := store.stored[0].MarshalJSON()
		Expect(err).NotTo(HaveOccurred())
		var envelope struct {
			EventData map[string]any `json:"event_data"`
		}
		Expect(json.Unmarshal(raw, &envelope)).To(Succeed())
		duration, ok := envelope.EventData["execution_duration_ms"].(float64)
		Expect(ok).To(BeTrue(), "execution_duration_ms must be present and numeric")
		Expect(duration).To(BeNumerically(">=", 0), "a measured wall-clock duration is non-negative")
		Expect(obs.observations).To(BeEmpty(),
			"a contract-complete emitter must not raise a numeric containment fallback")
	})
})

// UT-AF-2989-014 [BR-AUDIT-005, AU-3, SI-10]: the audit start-time retention
// exceeds the longest supported tool call (a 15-minute kubernaut_watch), so
// a sweep pass mid-call never evicts an ACTIVE call's start — a call
// spanning a sweep still records its measured duration, not a fabricated 0.
var _ = Describe("audit start-time sweep retention (#2989 CodeRabbit follow-up)", func() {
	It("UT-AF-2989-014: a start older than the metrics horizon but within audit retention survives a sweep pass", func() {
		var starts sync.Map
		// An active kubernaut_watch 6 minutes into a 15-minute run: older
		// than the metrics pair's 5-minute horizon, well inside retention.
		starts.Store("call-watch-active", time.Now().Add(-6*time.Minute))
		starts.Store("call-abandoned", time.Now().Add(-auditStartRetention-time.Minute))

		sweepToolCallStartsOlderThan(&starts, auditStartRetention)

		_, activeOK := starts.Load("call-watch-active")
		Expect(activeOK).To(BeTrue(),
			"an active long tool call's start must survive a sweep mid-call")
		_, abandonedOK := starts.Load("call-abandoned")
		Expect(abandonedOK).To(BeFalse(),
			"genuinely abandoned entries older than retention are still evicted")
	})
})

var _ tool.Tool = fakeTool{}

// UT-AF-2989-009b: the denial shape — after runs without the tool ever
// running (a guard short-circuited the call) — still emits the
// contract-complete numeric key; ADK runs after-callbacks even then.
var _ = Describe("newAuditToolCallback denial-path contract (#2989 fresh-eyes)", func() {
	It("UT-AF-2989-009b: a guard-short-circuited call still records execution_duration_ms", func() {
		obs := &capturingFallbackObserver2989{}
		store := &stubAuditStore2989{}
		adapter := audit.NewStoreAdapter(store, logr.Discard(), audit.WithEnumFallbackObserver(obs))

		before, after := newAuditToolCallbacks(adapter, nil, "kubernaut-system")
		ctx := auth.WithUserIdentity(context.Background(), &auth.UserIdentity{Username: "operator-2989"})
		tc := toolContextWithCallID{fakeToolContext{Context: ctx}, "call-2989-denial"}

		const toolName = "kubectl_exec"
		_, err := before(tc, fakeTool{name: toolName}, nil)
		Expect(err).NotTo(HaveOccurred())
		// no tool run: the RBAC guard short-circuited the call
		_, err = after(tc, fakeTool{name: toolName}, nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())

		Expect(store.stored).To(HaveLen(1))
		raw, err := store.stored[0].MarshalJSON()
		Expect(err).NotTo(HaveOccurred())
		var envelope struct {
			EventData map[string]any `json:"event_data"`
		}
		Expect(json.Unmarshal(raw, &envelope)).To(Succeed())
		_, ok := envelope.EventData["execution_duration_ms"].(float64)
		Expect(ok).To(BeTrue(), "the denial path keeps the key present and numeric")
		Expect(obs.observations).To(BeEmpty())
	})
})
