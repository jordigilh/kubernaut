package audit_test

import (
	"context"
	"encoding/json"
	"sync"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	sharedaudit "github.com/jordigilh/kubernaut/pkg/shared/audit"
)

type capturingStore struct {
	mu     sync.Mutex
	events []*ogenclient.AuditEventRequest
	closed bool
}

func (s *capturingStore) StoreAudit(_ context.Context, event *ogenclient.AuditEventRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, event)
	return nil
}

func (s *capturingStore) Flush(_ context.Context) error { return nil }

func (s *capturingStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}

func (s *capturingStore) lastEvent() *ogenclient.AuditEventRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.events) == 0 {
		return nil
	}
	return s.events[len(s.events)-1]
}

var _ = Describe("StoreAdapter", func() {

	var (
		store   *capturingStore
		adapter audit.ClosableEmitter
	)

	BeforeEach(func() {
		store = &capturingStore{}
		adapter = audit.NewStoreAdapter(store, logr.Discard())
	})

	type eventMappingEntry struct {
		testID    string
		eventType audit.EventType
		detail    map[string]string
		wantType  string
	}

	eventMappings := []eventMappingEntry{
		{"UT-AF-1156-001", audit.EventAuthSuccess, map[string]string{"auth_method": "jwt", "issuer": "dex"}, "apifrontend.auth.success"},
		{"UT-AF-1156-002", audit.EventAuthFailure, map[string]string{"auth_method": "jwt", "failure_reason": "expired"}, "apifrontend.auth.failure"},
		{"UT-AF-1156-003", audit.EventRateLimitDenied, map[string]string{"limit_type": "per-user"}, "apifrontend.ratelimit.denied"},
		{"UT-AF-1156-004", audit.EventSessionCreated, map[string]string{"session_id": "sess-1", "a2a_task_id": "task-1", "join_mode": "start", "user_identity": "alice"}, "apifrontend.session.created"},
		{"UT-AF-1156-005", audit.EventSessionPhaseChanged, map[string]string{"session_id": "sess-1", "from_phase": "Pending", "to_phase": "Running"}, "apifrontend.session.phase_changed"},
		{"UT-AF-1156-006", audit.EventSessionDeleted, map[string]string{"session_id": "sess-1"}, "apifrontend.session.deleted"},
		{"UT-AF-1156-007", audit.EventSessionAutoCancelled, map[string]string{"session_id": "sess-1"}, "apifrontend.session.auto_cancelled"},
		{"UT-AF-1156-008", audit.EventSessionRetentionDeleted, map[string]string{"session_id": "sess-1"}, "apifrontend.session.retention_deleted"},
		{"UT-AF-1156-009", audit.EventSessionCompleted, map[string]string{"session_id": "sess-1", "terminal_phase": "Completed", "total_duration_ms": "12345"}, "apifrontend.session.completed"},
		{"UT-AF-1156-010", audit.EventA2ATaskStarted, map[string]string{"session_id": "sess-1", "task_id": "task-1"}, "apifrontend.a2a.task_started"},
		{"UT-AF-1156-011", audit.EventA2ATaskCompleted, map[string]string{"session_id": "sess-1", "task_id": "task-1"}, "apifrontend.a2a.task_completed"},
		{"UT-AF-1156-012", audit.EventA2ATaskFailed, map[string]string{"session_id": "sess-1", "task_id": "task-1", "error": "timeout"}, "apifrontend.a2a.task_failed"},
		{"UT-AF-1156-013", audit.EventMCPToolFailed, map[string]string{"tool_name": "kubectl_get", "error": "forbidden"}, "apifrontend.mcp.tool_failed"},
		{"UT-AF-1156-014", audit.EventMCPSessionInit, map[string]string{"mcp_session_id": "mcp-1", "protocol_version": "2025-03-26"}, "apifrontend.mcp.session_init"},
		{"UT-AF-1156-015", audit.EventConfigReloaded, map[string]string{"config_version": "v2"}, "apifrontend.config.reloaded"},
		{"UT-AF-1156-016", audit.EventConfigRejected, map[string]string{"rejection_reason": "invalid yaml"}, "apifrontend.config.rejected"},
		{"UT-AF-1156-017", audit.EventCircuitBreakerTrip, map[string]string{"circuit_name": "ds", "failure_count": "5"}, "apifrontend.circuitbreaker.trip"},
		// EventImpersonation removed (ADR-022: impersonation deprecated)
		{"UT-AF-1156-019", audit.EventJWTDelegation, map[string]string{"target_service": "kubernaut-agent"}, "apifrontend.jwt.delegation"},
		{"UT-AF-1156-020", audit.EventSeverityTriageCompleted, map[string]string{"severity": "critical", "source_tier": "prometheus_rules"}, "apifrontend.severity_triage.completed"},
		{"UT-AF-1156-021", audit.EventSeverityTriageFailed, map[string]string{"error": "llm timeout"}, "apifrontend.severity_triage.failed"},
		{"UT-AF-1156-022", audit.EventTriageStarted, map[string]string{"session_id": "sess-1"}, "apifrontend.triage.started"},
		{"UT-AF-1156-023", audit.EventTriageCompleted, map[string]string{"session_id": "sess-1", "triage_outcome": "delegated", "triage_duration_ms": "500"}, "apifrontend.triage.completed"},
		{"UT-AF-1156-024", audit.EventRRCreated, map[string]string{"session_id": "sess-1", "rr_name": "rr-1", "rr_namespace": "default", "target_kind": "Deployment", "target_name": "web", "fingerprint": "fp1", "signal_name": "HighCPU"}, "apifrontend.rr.created"},
		{"UT-AF-1156-025", audit.EventRRDeduplicated, map[string]string{"session_id": "sess-1", "fingerprint": "abc123", "existing_rr_name": "rr-1"}, "apifrontend.rr.deduplicated"},
		{"UT-AF-1156-026", audit.EventKADelegated, map[string]string{"session_id": "sess-1", "ka_correlation_id": "ka-1", "delegation_type": "autonomous"}, "apifrontend.ka.delegated"},
		{"UT-AF-1156-027", audit.EventKAResultReceived, map[string]string{"session_id": "sess-1", "ka_correlation_id": "ka-1", "result_type": "rca_complete"}, "apifrontend.ka.result_received"},
		{"UT-AF-1156-028", audit.EventUserDecision, map[string]string{"session_id": "sess-1", "decision": "accept", "workflow_id": "restart-pod"}, "apifrontend.user.decision"},
		{"UT-AF-1156-029", audit.EventAuthAccessDenied, map[string]string{"tool_name": "kubectl_exec", "user_role": "viewer", "endpoint": "a2a"}, "apifrontend.auth.access_denied"},
		{"UT-AF-1156-030", audit.EventToolExecuted, map[string]string{"session_id": "sess-1", "tool_name": "kubectl_get", "execution_duration_ms": "100", "tool_outcome": "success"}, "apifrontend.tool.executed"},
		{"UT-AF-1923-001", audit.EventWorkflowDiscovery, map[string]string{"rr_id": "rr-1", "workflow_count": "2"}, "apifrontend.workflow.discovery"},
		{"UT-AF-2289-030", audit.EventInteractiveSignalFailed, map[string]string{"rr_id": "rr-1", "error": "etcd unavailable"}, "apifrontend.interactive_signal.failed"},
	}

	Describe("Event type mapping", func() {
		for _, tc := range eventMappings {
			tc := tc
			It(tc.testID+": maps "+string(tc.eventType)+" to "+tc.wantType, func() {
				adapter.Emit(context.Background(), &audit.Event{
					Type:   tc.eventType,
					Detail: tc.detail,
				})

				evt := store.lastEvent()
				Expect(evt).NotTo(BeNil(), "expected event to be stored")
				Expect(evt.EventType).To(Equal(tc.wantType))
				Expect(string(evt.EventData.Type)).To(Equal(tc.wantType))
			})
		}
	})

	Describe("UT-AF-1156-031: event_action mapping", func() {
		type actionEntry struct {
			eventType  audit.EventType
			wantAction string
		}
		actions := []actionEntry{
			{audit.EventAuthSuccess, "authenticated"},
			{audit.EventAuthFailure, "authentication_failed"},
			{audit.EventRateLimitDenied, "denied"},
			{audit.EventSessionCreated, "created"},
			{audit.EventSessionDeleted, "deleted"},
			{audit.EventSessionPhaseChanged, "phase_changed"},
			{audit.EventSessionCompleted, "completed"},
			{audit.EventSessionAutoCancelled, "auto_cancelled"},
			{audit.EventSessionRetentionDeleted, "retention_deleted"},
			{audit.EventA2ATaskStarted, "started"},
			{audit.EventA2ATaskCompleted, "completed"},
			{audit.EventA2ATaskFailed, "failed"},
			{audit.EventToolExecuted, "executed"},
			{audit.EventAuthAccessDenied, "denied"},
			{audit.EventMCPToolFailed, "failed"},
			{audit.EventMCPSessionInit, "initialized"},
			{audit.EventConfigReloaded, "reloaded"},
			{audit.EventConfigRejected, "rejected"},
			{audit.EventCircuitBreakerTrip, "tripped"},
			// EventImpersonation removed (ADR-022: impersonation deprecated)
			{audit.EventJWTDelegation, "delegated"},
			{audit.EventSeverityTriageCompleted, "completed"},
			{audit.EventSeverityTriageFailed, "failed"},
			{audit.EventTriageStarted, "started"},
			{audit.EventTriageCompleted, "completed"},
			{audit.EventRRCreated, "created"},
			{audit.EventRRDeduplicated, "deduplicated"},
			{audit.EventKADelegated, "delegated"},
			{audit.EventKAResultReceived, "received"},
			{audit.EventUserDecision, "decided"},
		}
		for _, tc := range actions {
			tc := tc
			It("maps "+string(tc.eventType)+" to action "+tc.wantAction, func() {
				adapter.Emit(context.Background(), &audit.Event{
					Type:   tc.eventType,
					Detail: map[string]string{},
				})
				evt := store.lastEvent()
				Expect(evt).NotTo(BeNil())
				Expect(evt.EventAction).To(Equal(tc.wantAction))
			})
		}
	})

	Describe("UT-AF-1156-032: event_outcome for success-path events", func() {
		successEvents := []audit.EventType{
			audit.EventAuthSuccess, audit.EventSessionCreated, audit.EventSessionCompleted,
			audit.EventA2ATaskStarted, audit.EventA2ATaskCompleted, audit.EventToolExecuted,
			audit.EventConfigReloaded, audit.EventJWTDelegation,
		}
		for _, et := range successEvents {
			et := et
			It(string(et)+" produces outcome success", func() {
				adapter.Emit(context.Background(), &audit.Event{Type: et, Detail: map[string]string{}})
				evt := store.lastEvent()
				Expect(evt).NotTo(BeNil())
				Expect(evt.EventOutcome).To(Equal(ogenclient.AuditEventRequestEventOutcomeSuccess))
			})
		}
	})

	Describe("UT-AF-1156-033: event_outcome for failure-path events", func() {
		failureEvents := []audit.EventType{
			audit.EventAuthFailure, audit.EventA2ATaskFailed, audit.EventMCPToolFailed,
			audit.EventSeverityTriageFailed, audit.EventConfigRejected,
			audit.EventAuthAccessDenied, audit.EventRateLimitDenied, audit.EventCircuitBreakerTrip,
			audit.EventInteractiveSignalFailed,
		}
		for _, et := range failureEvents {
			et := et
			It(string(et)+" produces outcome failure", func() {
				adapter.Emit(context.Background(), &audit.Event{Type: et, Detail: map[string]string{}})
				evt := store.lastEvent()
				Expect(evt).NotTo(BeNil())
				Expect(evt.EventOutcome).To(Equal(ogenclient.AuditEventRequestEventOutcomeFailure))
			})
		}
	})

	It("UT-AF-1156-034: sets actor_type=user when UserID present", func() {
		adapter.Emit(context.Background(), &audit.Event{
			Type:   audit.EventAuthSuccess,
			UserID: "alice",
			Detail: map[string]string{"auth_method": "jwt"},
		})
		evt := store.lastEvent()
		Expect(evt).NotTo(BeNil())
		Expect(evt.ActorType.Value).To(Equal("user"))
		Expect(evt.ActorID.Value).To(Equal("alice"))
	})

	It("UT-AF-1156-035: sets actor_type=service for system events", func() {
		adapter.Emit(context.Background(), &audit.Event{
			Type:   audit.EventCircuitBreakerTrip,
			Detail: map[string]string{"circuit_name": "ds", "failure_count": "5"},
		})
		evt := store.lastEvent()
		Expect(evt).NotTo(BeNil())
		Expect(evt.ActorType.Value).To(Equal("service"))
		Expect(evt.ActorID.Value).To(Equal("apifrontend"))
	})

	It("UT-AF-1156-036: uses CorrelationID when set", func() {
		adapter.Emit(context.Background(), &audit.Event{
			Type:          audit.EventSessionCreated,
			CorrelationID: "rr-abc-123",
			RequestID:     "req-456",
			Detail:        map[string]string{"session_id": "s1"},
		})
		evt := store.lastEvent()
		Expect(evt).NotTo(BeNil())
		Expect(evt.CorrelationID).To(Equal("rr-abc-123"))
	})

	It("UT-AF-1156-037: falls back to RequestID when CorrelationID empty", func() {
		adapter.Emit(context.Background(), &audit.Event{
			Type:      audit.EventAuthSuccess,
			RequestID: "req-789",
			Detail:    map[string]string{"auth_method": "jwt"},
		})
		evt := store.lastEvent()
		Expect(evt).NotTo(BeNil())
		Expect(evt.CorrelationID).To(Equal("req-789"))
	})

	It("UT-AF-1156-038: generates synthetic UUID when both empty", func() {
		adapter.Emit(context.Background(), &audit.Event{
			Type:   audit.EventAuthSuccess,
			Detail: map[string]string{"auth_method": "jwt"},
		})
		evt := store.lastEvent()
		Expect(evt).NotTo(BeNil())
		Expect(evt.CorrelationID).NotTo(BeEmpty())
		Expect(evt.CorrelationID).To(HaveLen(36))
	})

	It("UT-AF-2444-006: persists standardized error details for A2A failures", func() {
		adapter.Emit(context.Background(), &audit.Event{
			Type:          audit.EventA2ATaskFailed,
			CorrelationID: "session-2444",
			RequestID:     "task-2444",
			ErrorDetails: sharedaudit.NewErrorDetails(
				"apifrontend", "ERR_UPSTREAM_FAILURE", "provider stream failed", true,
			),
			Detail: map[string]string{
				"session_id": "session-2444",
				"task_id":    "task-2444",
				"error":      "provider stream failed",
			},
		})

		evt := store.lastEvent()
		Expect(evt).NotTo(BeNil())
		payload, ok := evt.EventData.GetApifrontendA2ATaskFailedPayload()
		Expect(ok).To(BeTrue())
		Expect(payload.ErrorDetails.Code).To(Equal("ERR_UPSTREAM_FAILURE"))
		Expect(payload.ErrorDetails.Component).To(Equal(ogenclient.ErrorDetailsComponentApifrontend))
		Expect(payload.ErrorDetails.RetryPossible).To(BeTrue())
	})

	It("UT-AF-1156-039: event_category is always apifrontend", func() {
		for _, et := range []audit.EventType{audit.EventAuthSuccess, audit.EventSessionCreated, audit.EventToolExecuted} {
			adapter.Emit(context.Background(), &audit.Event{Type: et, Detail: map[string]string{}})
		}
		store.mu.Lock()
		defer store.mu.Unlock()
		for _, evt := range store.events {
			Expect(evt.EventCategory).To(Equal(ogenclient.AuditEventRequestEventCategoryApifrontend))
		}
	})

	It("UT-AF-1156-040: Close delegates to underlying store", func() {
		err := adapter.Close(context.Background())
		Expect(err).NotTo(HaveOccurred())
		Expect(store.closed).To(BeTrue())
	})

	It("UT-AUD-2570-040: BR-AUDIT-005 persists denied tool executions with failure outcome", func() {
		adapter.Emit(context.Background(), &audit.Event{
			Type: audit.EventToolExecuted,
			Detail: map[string]string{
				"tool_name":    "kubernaut_approve",
				"tool_outcome": "denied",
			},
		})

		evt := store.lastEvent()
		Expect(evt).NotTo(BeNil())
		Expect(evt.EventOutcome).To(Equal(ogenclient.AuditEventRequestEventOutcomeFailure))
	})

	It("UT-AF-1189-001: EventRRCreated with CorrelationID set to RR name", func() {
		adapter.Emit(context.Background(), &audit.Event{
			Type:          audit.EventRRCreated,
			CorrelationID: "kubernaut-system/rr-deployment-web-1234",
			UserID:        "sre-user",
			Detail: map[string]string{
				"rr_id": "kubernaut-system/rr-deployment-web-1234",
				"tool":  "kubernaut_remediate",
			},
		})
		evt := store.lastEvent()
		Expect(evt).NotTo(BeNil())
		Expect(evt.CorrelationID).To(Equal("kubernaut-system/rr-deployment-web-1234"))
		Expect(evt.EventType).To(Equal("apifrontend.rr.created"))
	})

	It("UT-AF-1189-002: EventRRDeduplicated with CorrelationID set to existing RR name", func() {
		adapter.Emit(context.Background(), &audit.Event{
			Type:          audit.EventRRDeduplicated,
			CorrelationID: "kubernaut-system/rr-deployment-web-existing",
			UserID:        "sre-user",
			Detail: map[string]string{
				"rr_id": "kubernaut-system/rr-deployment-web-existing",
				"tool":  "kubernaut_remediate",
			},
		})
		evt := store.lastEvent()
		Expect(evt).NotTo(BeNil())
		Expect(evt.CorrelationID).To(Equal("kubernaut-system/rr-deployment-web-existing"))
		Expect(evt.EventType).To(Equal("apifrontend.rr.deduplicated"))
	})

	It("UT-AF-1189-003: StoreAdapter maps CorrelationID to DS AuditEventRequest field", func() {
		rrID := "prod/rr-deploy-nginx-9999"
		adapter.Emit(context.Background(), &audit.Event{
			Type:          audit.EventRRCreated,
			CorrelationID: rrID,
			UserID:        "test-user",
			Detail: map[string]string{
				"rr_id": rrID,
				"tool":  "kubernaut_remediate",
			},
		})
		evt := store.lastEvent()
		Expect(evt).NotTo(BeNil())
		Expect(evt.CorrelationID).To(Equal(rrID),
			"StoreAdapter must propagate Event.CorrelationID to AuditEventRequest.CorrelationID without modification")
		Expect(evt.CorrelationID).NotTo(HaveLen(36),
			"CorrelationID should be the RR name, not a synthetic UUID")
	})

	Describe("Issue #2043: full field wiring in ApifrontendRRCreatedPayload (RR reconstruction genesis event)", func() {
		It("UT-AF-2043-001: EventRRCreated populates TargetKind/TargetName/SignalName from Detail", func() {
			adapter.Emit(context.Background(), &audit.Event{
				Type: audit.EventRRCreated,
				Detail: map[string]string{
					"session_id":   "sess-1",
					"rr_name":      "rr-oom-web",
					"rr_namespace": "kubernaut-system",
					"target_kind":  "Deployment",
					"target_name":  "web",
					"fingerprint":  "fp-abc123",
					"signal_name":  "OOMKilled",
				},
			})
			evt := store.lastEvent()
			Expect(evt).NotTo(BeNil())
			payload, ok := evt.EventData.GetApifrontendRRCreatedPayload()
			Expect(ok).To(BeTrue(), "expected ApifrontendRRCreatedPayload variant")
			Expect(payload.RrName).To(Equal("rr-oom-web"))
			Expect(payload.RrNamespace).To(Equal("kubernaut-system"))
			Expect(payload.TargetKind).To(Equal("Deployment"),
				"Issue #2043: TargetKind was never populated despite the schema requiring it")
			Expect(payload.TargetName).To(Equal("web"),
				"Issue #2043: TargetName was never populated despite the schema requiring it")
			Expect(payload.Fingerprint).To(Equal("fp-abc123"))
			Expect(payload.SignalName).To(Equal("OOMKilled"),
				"Issue #2043: SignalName is required for RR reconstruction parity with gateway.signal.received")
		})
	})

	Describe("Issue #2716: triage.started payload carries no persona field (de-opinionated audit record, BR-AUDIT-005 / AU-3)", func() {
		It("UT-AF-2716-001: EventTriageStarted persists session_id only, with no persona key on the wire", func() {
			adapter.Emit(context.Background(), &audit.Event{
				Type: audit.EventTriageStarted,
				Detail: map[string]string{
					"session_id": "sess-2716",
				},
			})
			evt := store.lastEvent()
			Expect(evt).NotTo(BeNil())
			payload, ok := evt.EventData.GetApifrontendTriageStartedPayload()
			Expect(ok).To(BeTrue(), "expected ApifrontendTriageStartedPayload variant")
			Expect(payload.SessionID).To(Equal("sess-2716"))
			// AU-3: the serialized event_data must not carry the legacy persona
			// framing; actor attribution lives in actor_id (#2716).
			raw, err := json.Marshal(evt.EventData)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(raw)).NotTo(ContainSubstring("persona"),
				"Issue #2716: triage.started wire payload must not carry a persona field")
		})
	})

	Describe("Issue #2787: transport-vs-evidence discriminator in severity_triage.failed payloads", func() {
		It("UT-AF-2799-005: tiers_eligible/rules_fetched/transport_failures persist through the typed adapter", func() {
			// BR-AUDIT-005 / AU-3: CodeRabbit round on #2798 — the typed
			// payload builder must carry the three discriminator fields, or
			// they are discarded before persistence and the audit trail
			// cannot self-diagnose a triage failure class.
			adapter.Emit(context.Background(), &audit.Event{
				Type: audit.EventSeverityTriageFailed,
				Detail: map[string]string{
					"namespace":          "prod",
					"kind":               "Deployment",
					"name":               "web",
					"error":              "no correlated alert or rule",
					"failed_tier":        "tier2",
					"tiers_eligible":     "tier1",
					"rules_fetched":      "false",
					"transport_failures": "rules:failed",
				},
			})
			evt := store.lastEvent()
			Expect(evt).NotTo(BeNil())

			payload, ok := evt.EventData.GetApifrontendSeverityTriageFailedPayload()
			Expect(ok).To(BeTrue(), "event_data should be ApifrontendSeverityTriageFailedPayload")
			Expect(payload.TiersEligible.IsSet()).To(BeTrue(), "TiersEligible should be set")
			Expect(payload.TiersEligible.Value).To(Equal("tier1"))
			Expect(payload.RulesFetched.IsSet()).To(BeTrue(), "RulesFetched should be set")
			Expect(payload.RulesFetched.Value).To(Equal("false"))
			Expect(payload.TransportFailures.IsSet()).To(BeTrue(), "TransportFailures should be set")
			Expect(payload.TransportFailures.Value).To(Equal("rules:failed"))
			Expect(payload.FailedTier.IsSet()).To(BeTrue(), "FailedTier should be set when the detail carries it")
			Expect(payload.FailedTier.Value).To(Equal("tier2"))
		})

		It("UT-AF-2799-006: a failed event without the discriminator keys leaves the OptStrings unset", func() {
			adapter.Emit(context.Background(), &audit.Event{
				Type: audit.EventSeverityTriageFailed,
				Detail: map[string]string{
					"error": "llm timeout",
				},
			})
			evt := store.lastEvent()
			Expect(evt).NotTo(BeNil())

			payload, ok := evt.EventData.GetApifrontendSeverityTriageFailedPayload()
			Expect(ok).To(BeTrue())
			Expect(payload.TiersEligible.IsSet()).To(BeFalse())
			Expect(payload.RulesFetched.IsSet()).To(BeFalse())
			Expect(payload.TransportFailures.IsSet()).To(BeFalse())
			Expect(payload.FailedTier.IsSet()).To(BeFalse(),
				"the guarded mapping must never write failed_tier as an empty string")
		})
	})

	Describe("Issue #1199: rr_name/rr_namespace wiring in A2A task payloads", func() {
		It("UT-AF-1199-001: EventA2ATaskCompleted with rr_name/rr_namespace populates OptString fields", func() {
			adapter.Emit(context.Background(), &audit.Event{
				Type: audit.EventA2ATaskCompleted,
				Detail: map[string]string{
					"session_id":   "sess-corr-1",
					"task_id":      "task-abc",
					"rr_name":      "rr-oom-web",
					"rr_namespace": "production",
				},
			})
			evt := store.lastEvent()
			Expect(evt).NotTo(BeNil())

			payload, ok := evt.EventData.GetApifrontendA2ATaskCompletedPayload()
			Expect(ok).To(BeTrue(), "event_data should be ApifrontendA2ATaskCompletedPayload")
			Expect(payload.TaskID).To(Equal("task-abc"))
			Expect(payload.RrName.IsSet()).To(BeTrue(), "RrName should be set")
			Expect(payload.RrName.Value).To(Equal("rr-oom-web"))
			Expect(payload.RrNamespace.IsSet()).To(BeTrue(), "RrNamespace should be set")
			Expect(payload.RrNamespace.Value).To(Equal("production"))
		})

		It("UT-AF-1199-002: EventA2ATaskFailed with rr_name/rr_namespace populates OptString fields", func() {
			adapter.Emit(context.Background(), &audit.Event{
				Type: audit.EventA2ATaskFailed,
				Detail: map[string]string{
					"session_id":   "sess-corr-2",
					"task_id":      "task-def",
					"error":        "timeout",
					"rr_name":      "rr-crash-api",
					"rr_namespace": "staging",
				},
			})
			evt := store.lastEvent()
			Expect(evt).NotTo(BeNil())

			payload, ok := evt.EventData.GetApifrontendA2ATaskFailedPayload()
			Expect(ok).To(BeTrue(), "event_data should be ApifrontendA2ATaskFailedPayload")
			Expect(payload.TaskID).To(Equal("task-def"))
			Expect(payload.RrName.IsSet()).To(BeTrue(), "RrName should be set")
			Expect(payload.RrName.Value).To(Equal("rr-crash-api"))
			Expect(payload.RrNamespace.IsSet()).To(BeTrue(), "RrNamespace should be set")
			Expect(payload.RrNamespace.Value).To(Equal("staging"))
		})

		It("UT-AF-1199-003: EventA2ATaskCompleted without rr_name leaves OptString unset", func() {
			adapter.Emit(context.Background(), &audit.Event{
				Type: audit.EventA2ATaskCompleted,
				Detail: map[string]string{
					"session_id": "sess-no-rr",
					"task_id":    "task-no-rr",
				},
			})
			evt := store.lastEvent()
			Expect(evt).NotTo(BeNil())

			payload, ok := evt.EventData.GetApifrontendA2ATaskCompletedPayload()
			Expect(ok).To(BeTrue())
			Expect(payload.RrName.IsSet()).To(BeFalse(), "RrName should not be set when detail map has no rr_name")
			Expect(payload.RrNamespace.IsSet()).To(BeFalse(), "RrNamespace should not be set when detail map has no rr_namespace")
		})

		It("UT-AF-1199-004: EventA2ATaskFailed without rr_name leaves OptString unset", func() {
			adapter.Emit(context.Background(), &audit.Event{
				Type: audit.EventA2ATaskFailed,
				Detail: map[string]string{
					"session_id": "sess-no-rr",
					"task_id":    "task-no-rr",
					"error":      "crash",
				},
			})
			evt := store.lastEvent()
			Expect(evt).NotTo(BeNil())

			payload, ok := evt.EventData.GetApifrontendA2ATaskFailedPayload()
			Expect(ok).To(BeTrue())
			Expect(payload.RrName.IsSet()).To(BeFalse(), "RrName should not be set when detail map has no rr_name")
			Expect(payload.RrNamespace.IsSet()).To(BeFalse(), "RrNamespace should not be set when detail map has no rr_namespace")
		})
	})

	Describe("Issue #1923: workflow.discovery persistence and typed payload (AU-12)", func() {
		It("UT-AF-1923-002: EventWorkflowDiscovery populates rr_id/workflow_count on the typed payload", func() {
			adapter.Emit(context.Background(), &audit.Event{
				Type: audit.EventWorkflowDiscovery,
				Detail: map[string]string{
					"rr_id":          "rr-oom-web-123",
					"workflow_count": "3",
				},
			})
			evt := store.lastEvent()
			Expect(evt).NotTo(BeNil(), "EventWorkflowDiscovery must be persisted, not logged-only (Issue #1923 Gap 2)")

			payload, ok := evt.EventData.GetApifrontendWorkflowDiscoveryPayload()
			Expect(ok).To(BeTrue(), "event_data should be ApifrontendWorkflowDiscoveryPayload")
			Expect(payload.RrID).To(Equal("rr-oom-web-123"))
			Expect(payload.WorkflowCount).To(Equal(3))
		})

		It("UT-AF-1923-003: EventWorkflowDiscovery with a non-numeric workflow_count defaults to zero rather than erroring", func() {
			adapter.Emit(context.Background(), &audit.Event{
				Type: audit.EventWorkflowDiscovery,
				Detail: map[string]string{
					"rr_id":          "rr-bad-count",
					"workflow_count": "not-a-number",
				},
			})
			evt := store.lastEvent()
			Expect(evt).NotTo(BeNil())

			payload, ok := evt.EventData.GetApifrontendWorkflowDiscoveryPayload()
			Expect(ok).To(BeTrue())
			Expect(payload.RrID).To(Equal("rr-bad-count"))
			Expect(payload.WorkflowCount).To(Equal(0), "malformed workflow_count must fail safe to 0, not drop the event")
		})

		It("UT-AF-1923-006: EventWorkflowDiscovery with no rr_id in Detail does not panic and falls back to StoreAdapter's random-UUID correlation_id", func() {
			Expect(func() {
				adapter.Emit(context.Background(), &audit.Event{
					Type:   audit.EventWorkflowDiscovery,
					Detail: map[string]string{"workflow_count": "1"},
				})
			}).NotTo(Panic())

			evt := store.lastEvent()
			Expect(evt).NotTo(BeNil())
			Expect(evt.CorrelationID).NotTo(BeEmpty(),
				"correlationID() must still fall back to a random UUID even when rr_id is absent")

			payload, ok := evt.EventData.GetApifrontendWorkflowDiscoveryPayload()
			Expect(ok).To(BeTrue())
			Expect(payload.RrID).To(BeEmpty())
		})
	})

	Describe("DD-AUDIT-003 v2.2: ClusterID propagation (CC8.1)", func() {
		It("UT-AF-FLEET-001: propagates ClusterID to AuditEventRequest [CC8.1, AU-3]", func() {
			adapter.Emit(context.Background(), &audit.Event{
				Type:      audit.EventRRCreated,
				ClusterID: "prod-east",
				UserID:    "sre-user",
				Detail: map[string]string{
					"rr_name":      "rr-highcpu-1",
					"rr_namespace": "kubernaut-system",
				},
			})
			evt := store.lastEvent()
			Expect(evt).NotTo(BeNil())
			Expect(evt.ClusterID.IsSet()).To(BeTrue(),
				"CC8.1: StoreAdapter must propagate Event.ClusterID to AuditEventRequest.ClusterID")
			Expect(evt.ClusterID.Value).To(Equal("prod-east"),
				"CC8.1: ClusterID value must match the source event")
		})

		It("UT-AF-FLEET-002: leaves ClusterID unset for single-cluster events (backward compat)", func() {
			adapter.Emit(context.Background(), &audit.Event{
				Type:   audit.EventRRCreated,
				UserID: "sre-user",
				Detail: map[string]string{
					"rr_name": "rr-highcpu-2",
				},
			})
			evt := store.lastEvent()
			Expect(evt).NotTo(BeNil())
			Expect(evt.ClusterID.IsSet()).To(BeFalse(),
				"Single-cluster events must not set ClusterID on the request")
		})

		It("UT-AF-FLEET-003: propagates ClusterID for deduplicated events [CC8.1]", func() {
			adapter.Emit(context.Background(), &audit.Event{
				Type:      audit.EventRRDeduplicated,
				ClusterID: "prod-west",
				UserID:    "sre-user",
				Detail: map[string]string{
					"existing_rr": "rr-existing-1",
				},
			})
			evt := store.lastEvent()
			Expect(evt).NotTo(BeNil())
			Expect(evt.ClusterID.IsSet()).To(BeTrue())
			Expect(evt.ClusterID.Value).To(Equal("prod-west"),
				"CC8.1: ClusterID must be propagated for deduplicated events too")
		})
	})
})
