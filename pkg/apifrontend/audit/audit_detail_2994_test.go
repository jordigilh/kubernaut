package audit_test

import (
	"context"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
)

// BR-AUDIT-005 (#2994 Slice 1): builder-side mappings for emitter keys the
// payload builders never read (silent-loss class, ASVS v5.0.0 V16.5.3):
// auth.access_denied reason, config.rejected config_version, ka.delegated
// rr_id (into the optional rr_name field). Presence-mapped like the #2918
// degraded convention: absent key leaves the optional field unset, never an
// empty string (SOC2 CC7.2, FedRAMP AU-2/AU-3).
var _ = Describe("StoreAdapter builder mappings (#2994)", func() {
	var (
		store   *capturingStore
		adapter audit.ClosableEmitter
	)

	BeforeEach(func() {
		store = &capturingStore{}
		adapter = audit.NewStoreAdapter(store, logr.Discard())
	})

	It("UT-AF-2994-018: auth.access_denied persists the reason key into the optional Reason field", func() {
		adapter.Emit(context.Background(), &audit.Event{
			Type:   audit.EventAuthAccessDenied,
			Detail: map[string]string{"tool_name": "kubectl_exec", "user_role": "viewer", "endpoint": "a2a", "reason": "rbac_policy"},
		})

		ev := store.lastEvent()
		Expect(ev).NotTo(BeNil())
		payload, ok := ev.EventData.GetApifrontendAuthAccessDeniedPayload()
		Expect(ok).To(BeTrue())
		value, present := payload.Reason.Get()
		Expect(present).To(BeTrue(), "the emitted reason must not be silently dropped")
		Expect(value).To(Equal("rbac_policy"))
	})

	It("UT-AF-2994-018b: absent reason leaves the optional Reason field unset", func() {
		adapter.Emit(context.Background(), &audit.Event{
			Type:   audit.EventAuthAccessDenied,
			Detail: map[string]string{"tool_name": "kubectl_exec", "user_role": "viewer", "endpoint": "a2a"},
		})

		ev := store.lastEvent()
		Expect(ev).NotTo(BeNil())
		payload, ok := ev.EventData.GetApifrontendAuthAccessDeniedPayload()
		Expect(ok).To(BeTrue())
		_, present := payload.Reason.Get()
		Expect(present).To(BeFalse(), "absent key leaves the field unset — never an empty string (#2918 convention)")
	})

	It("UT-AF-2994-019: config.rejected persists the config_version key into the optional field", func() {
		adapter.Emit(context.Background(), &audit.Event{
			Type:   audit.EventConfigRejected,
			Detail: map[string]string{"rejection_reason": "invalid yaml", "config_version": "sha256:abc123"},
		})

		ev := store.lastEvent()
		Expect(ev).NotTo(BeNil())
		payload, ok := ev.EventData.GetApifrontendConfigRejectedPayload()
		Expect(ok).To(BeTrue())
		value, present := payload.ConfigVersion.Get()
		Expect(present).To(BeTrue(), "the emitted config_version must not be silently dropped")
		Expect(value).To(Equal("sha256:abc123"))
	})

	It("UT-AF-2994-020: ka.delegated persists the rr_id key into the optional RrName field", func() {
		adapter.Emit(context.Background(), &audit.Event{
			Type:   audit.EventKADelegated,
			Detail: map[string]string{"session_id": "isess-2994", "ka_correlation_id": "ka-2994", "delegation_type": "autonomous", "rr_id": "rr-2994-001"},
		})

		ev := store.lastEvent()
		Expect(ev).NotTo(BeNil())
		payload, ok := ev.EventData.GetApifrontendKADelegatedPayload()
		Expect(ok).To(BeTrue())
		value, present := payload.RrName.Get()
		Expect(present).To(BeTrue(), "the interactive lane has no CorrelationID fallback; the emitted rr_id must not be silently dropped")
		Expect(value).To(Equal("rr-2994-001"))
	})

	It("UT-AF-2994-020b: absent rr_id leaves the optional RrName field unset", func() {
		adapter.Emit(context.Background(), &audit.Event{
			Type:   audit.EventKADelegated,
			Detail: map[string]string{"session_id": "isess-2994", "ka_correlation_id": "ka-2994", "delegation_type": "autonomous"},
		})

		ev := store.lastEvent()
		Expect(ev).NotTo(BeNil())
		payload, ok := ev.EventData.GetApifrontendKADelegatedPayload()
		Expect(ok).To(BeTrue())
		_, present := payload.RrName.Get()
		Expect(present).To(BeFalse())
	})

	// #2994 wire truth (agent family): the emitter-side contract "omit the
	// key, never write 0" is unenforceable at the wire —
	// ApifrontendToolExecutedPayload.ExecutionDurationMs is a REQUIRED plain
	// int, so an absent Detail key serializes as 0. These cells pin that
	// truth (SOC2 CC7.2, FedRAMP AU-3, ASVS v5.0.0 V16.2.4/V16.5.3).
	It("UT-AF-2994-024: absent execution_duration_ms persists 0 on the REQUIRED tool.executed field (wire truth)", func() {
		adapter.Emit(context.Background(), &audit.Event{
			Type: audit.EventToolExecuted,
			Detail: map[string]string{
				"session_id":   "sess-2994-024",
				"tool_name":    "kubectl_get",
				"tool_outcome": "success",
			},
		})

		ev := store.lastEvent()
		Expect(ev).NotTo(BeNil())
		payload, ok := ev.EventData.GetApifrontendToolExecutedPayload()
		Expect(ok).To(BeTrue())
		Expect(payload.ExecutionDurationMs).To(Equal(0),
			"#2994 wire truth: ExecutionDurationMs is a REQUIRED plain int; the agent emitter's Detail-map omission (agent/root.go recordAuditToolDuration) persists as 0, distinguishing data lives in the Detail-map omission, and a schema amendment (optional duration) is deferred to Slice 2")
	})

	// #2994 wire truth (launcher family): same class —
	// ApifrontendTriageCompletedPayload.TriageDurationMs is a REQUIRED plain
	// int, so the launcher emitter's zero-start key omission persists as 0.
	It("UT-AF-2994-025: absent triage_duration_ms persists 0 on the REQUIRED triage.completed field (wire truth)", func() {
		adapter.Emit(context.Background(), &audit.Event{
			Type: audit.EventTriageCompleted,
			Detail: map[string]string{
				"session_id":     "sess-2994-025",
				"triage_outcome": "no_issue_found",
			},
		})

		ev := store.lastEvent()
		Expect(ev).NotTo(BeNil())
		payload, ok := ev.EventData.GetApifrontendTriageCompletedPayload()
		Expect(ok).To(BeTrue())
		Expect(payload.TriageDurationMs).To(Equal(0),
			"#2994 wire truth: TriageDurationMs is a REQUIRED plain int; the launcher emitter's zero-start Detail-map omission (launcher/launcher.go) persists as 0, distinguishing data lives in the Detail-map omission, and a schema amendment (optional duration) is deferred to Slice 2")
	})
})
