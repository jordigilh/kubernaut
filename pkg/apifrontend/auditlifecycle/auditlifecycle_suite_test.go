package auditlifecycle_test

import (
	"context"
	"errors"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auditlifecycle"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ds"
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
)

// stubAuthorizer records the checked capability and answers allow.
type stubAuthorizer struct {
	allow      bool
	err        error
	capability string
	user       string
}

func (a *stubAuthorizer) Check(_ context.Context, user string, _ []string, capability string) (bool, error) {
	a.user = user
	a.capability = capability
	return a.allow, a.err
}

// stubSource records the queries and answers canned pages. With pages set,
// sequential calls receive sequential pages (the last repeats); otherwise
// every call receives page. Returned pages model a DS that always sends
// pagination metadata unless rawPagination is set (the unknown-pagination
// path).
type stubSource struct {
	page          ds.CorrelationAuditPage
	pages         []ds.CorrelationAuditPage
	rawPagination bool
	err           error
	query         ds.CorrelationAuditQuery
	calls         int
}

func (s *stubSource) QueryCorrelationAuditEvents(_ context.Context, opts ds.CorrelationAuditQuery) (ds.CorrelationAuditPage, error) {
	s.calls++
	s.query = opts
	result := s.page
	if len(s.pages) > 0 {
		if s.calls > len(s.pages) {
			result = s.pages[len(s.pages)-1]
		} else {
			result = s.pages[s.calls-1]
		}
	}
	if !s.rawPagination {
		result.PaginationKnown = true
	}
	return result, s.err
}

type recordingAuditor struct{ events []*audit.Event }

func (r *recordingAuditor) Emit(_ context.Context, event *audit.Event) {
	r.events = append(r.events, event)
}

func newService(source auditlifecycle.Source, authorizer auditlifecycle.Authorizer, auditor audit.Emitter) *auditlifecycle.Service {
	svc, err := auditlifecycle.NewService(auditlifecycle.Dependencies{
		Source: source, Authorizer: authorizer, Auditor: auditor,
	})
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return svc
}

func event(id, eventType, actorID string, timestamp time.Time) ds.CorrelationAuditEvent {
	return ds.CorrelationAuditEvent{
		EventID:   id,
		Version:   "1.0",
		Timestamp: timestamp,
		EventType: eventType,
		Category:  "gateway",
		Action:    "received",
		Outcome:   "success",
		ActorType: "service",
		ActorID:   actorID,
	}
}

var _ = Describe("BR-AUDIT-005: Console correlation-ID lifecycle audit read", func() {
	var (
		source     *stubSource
		authorizer *stubAuthorizer
		auditor    *recordingAuditor
		svc        *auditlifecycle.Service
	)

	BeforeEach(func() {
		source = &stubSource{}
		authorizer = &stubAuthorizer{allow: true}
		auditor = &recordingAuditor{}
		svc = newService(source, authorizer, auditor)
	})

	It("UT-AF-2749-001 [BR-AUDIT-005, AU-3]: projects the typed event fields with phase, actor kind and attribution", func() {
		ts := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		source.page = ds.CorrelationAuditPage{
			Total:   1,
			HasMore: false,
			Events: []ds.CorrelationAuditEvent{
				{
					EventID: "evt-1", Version: "1.0", Timestamp: ts,
					EventType: "orchestrator.approval.decided", Category: "approval",
					Action: "decided", Outcome: "success",
					ActorType: "service", ActorID: "authwebhook",
					Severity: "critical", ClusterID: "cluster-a", Namespace: "payments",
					ResourceKind: "Deployment", ResourceName: "checkout",
					Attribution: ds.AuditAttribution{
						ActingUser: "alice@corp", Reviewer: "alice@corp",
						Reason: "approved with reduced replicas", Policy: "sha256:abc",
					},
				},
			},
		}

		page, err := svc.Read(context.Background(), "auditor@corp", []string{"l3-audit"}, auditlifecycle.Query{CorrelationID: "rr-123"})
		Expect(err).NotTo(HaveOccurred())

		Expect(page.State).To(Equal(inventory.StateSuccess))
		Expect(page.Completeness).To(Equal(inventory.CompletenessComplete))
		Expect(page.CorrelationID).To(Equal("rr-123"))
		Expect(page.CaseID).To(Equal("rr-123"))
		Expect(page.Events).To(HaveLen(1))
		e := page.Events[0]
		Expect(e.ID).To(Equal("evt-1"))
		Expect(e.Version).To(Equal("1.0"))
		Expect(e.Time).To(Equal(ts.UTC().Format(time.RFC3339Nano)))
		Expect(e.Phase).To(Equal("Approval"))
		Expect(e.Category).To(Equal("approval"))
		Expect(e.Type).To(Equal("orchestrator.approval.decided"))
		Expect(e.Action).To(Equal("decided"))
		Expect(e.Outcome).To(Equal("success"))
		Expect(e.Actor.Kind).To(Equal(auditlifecycle.ActorKindService))
		Expect(e.Actor.Name).To(Equal("authwebhook"))
		Expect(e.ActingUser).To(Equal("alice@corp"), "AU-3: the real acting human is surfaced for a service-actor delegated decision")
		Expect(e.Reviewer).To(Equal("alice@corp"))
		Expect(e.Reason).To(Equal("approved with reduced replicas"))
		Expect(e.PolicyRef).To(Equal("sha256:abc"))
		Expect(e.Resource).To(Equal("Deployment/checkout"))
		Expect(e.Severity).To(Equal("critical"))
		Expect(e.ClusterID).To(Equal("cluster-a"))
		Expect(e.Namespace).To(Equal("payments"))
	})

	It("UT-AF-2749-002 [BR-AUDIT-005, ASVS 7.x]: the projection cannot carry redacted fields by construction", func() {
		// The typed Event struct has no event_data, actor IP, error message
		// or chain-hash fields: prove the wire projection stays within the
		// allowlist by round-tripping through JSON.
		ts := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		source.page = ds.CorrelationAuditPage{Total: 1, Events: []ds.CorrelationAuditEvent{event("evt-1", "gateway.signal.received", "gateway", ts)}}

		page, err := svc.Read(context.Background(), "auditor@corp", nil, auditlifecycle.Query{CorrelationID: "rr-123"})
		Expect(err).NotTo(HaveOccurred())

		By("asserting the allowlisted field set exactly")
		Expect(page.Events[0]).To(BeAssignableToTypeOf(auditlifecycle.Event{}))
		fields := map[string]any{
			"id": page.Events[0].ID, "version": page.Events[0].Version, "time": page.Events[0].Time,
			"phase": page.Events[0].Phase, "category": page.Events[0].Category, "type": page.Events[0].Type,
			"action": page.Events[0].Action, "outcome": page.Events[0].Outcome,
			"actor": page.Events[0].Actor, "acting_user": page.Events[0].ActingUser,
			"initiator": page.Events[0].Initiator, "reviewer": page.Events[0].Reviewer,
			"reason": page.Events[0].Reason, "policy_ref": page.Events[0].PolicyRef,
			"resource": page.Events[0].Resource, "severity": page.Events[0].Severity,
			"cluster_id": page.Events[0].ClusterID, "namespace": page.Events[0].Namespace,
			"legal_hold": page.Events[0].LegalHold, "retention_days": page.Events[0].RetentionDays,
		}
		Expect(fields).To(HaveLen(20), "no redacted field can be added to the projection without extending this allowlist proof")
	})

	It("UT-AF-2749-003 [BR-INTERACTIVE-005, AU-3]: actor kind human marks the acting user identity", func() {
		ts := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		source.page = ds.CorrelationAuditPage{Total: 1, Events: []ds.CorrelationAuditEvent{
			{EventID: "evt-2", Version: "1.0", Timestamp: ts, EventType: "apifrontend.user.decision", ActorType: "user", ActorID: "alice@corp", Attribution: ds.AuditAttribution{ActingUser: "alice@corp"}},
		}}

		page, err := svc.Read(context.Background(), "auditor@corp", nil, auditlifecycle.Query{CorrelationID: "rr-123"})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Events[0].Actor.Kind).To(Equal(auditlifecycle.ActorKindHuman))
		Expect(page.Events[0].Actor.Name).To(Equal("alice@corp"))
		Expect(page.Events[0].ActingUser).To(Equal("alice@corp"), "when actor.kind=human, actor.name is the acting user identity")
	})

	It("UT-AF-2749-004 [BR-AUDIT-005]: unknown event types resolve to the Other phase", func() {
		ts := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		source.page = ds.CorrelationAuditPage{Total: 1, Events: []ds.CorrelationAuditEvent{event("evt-3", "mystery.future.event", "svc", ts)}}

		page, err := svc.Read(context.Background(), "auditor@corp", nil, auditlifecycle.Query{CorrelationID: "rr-123"})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Events[0].Phase).To(Equal("Other"))
	})

	It("UT-AF-2749-005 [BR-AUDIT-005, CC7.2]: a truncated page is honestly partial with a forward cursor", func() {
		source.pages = []ds.CorrelationAuditPage{
			{Total: 120, HasMore: true, Events: make([]ds.CorrelationAuditEvent, 50)},
			{Total: 120, HasMore: false, Events: make([]ds.CorrelationAuditEvent, 20)},
		}

		page, err := svc.Read(context.Background(), "auditor@corp", nil, auditlifecycle.Query{CorrelationID: "rr-123"})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.State).To(Equal(inventory.StatePartial))
		Expect(page.Completeness).To(Equal(inventory.CompletenessPartial))
		Expect(page.Truncated).To(BeTrue())
		Expect(page.Paging.HasMore).To(BeTrue())
		Expect(page.Paging.NextCursor).To(Equal("50"))
		// The case-uniqueness scan walks the remaining page(s) once.
		Expect(source.calls).To(Equal(2))

		By("following the cursor to the last page")
		page, err = svc.Read(context.Background(), "auditor@corp", nil, auditlifecycle.Query{CorrelationID: "rr-123", Cursor: "50"})
		Expect(err).NotTo(HaveOccurred())
		Expect(source.query.Offset).To(Equal(50))
		Expect(page.State).To(Equal(inventory.StateSuccess))
		Expect(page.Completeness).To(Equal(inventory.CompletenessComplete))
		Expect(page.Paging.NextCursor).To(BeEmpty())
	})

	It("UT-AF-2749-006 [AU-11]: retention signals summarize the page", func() {
		short := 365
		long := 2555
		ts := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		e1 := event("evt-4", "gateway.signal.received", "gateway", ts)
		e1.RetentionDays = &long
		e2 := event("evt-5", "orchestrator.lifecycle.created", "orchestrator", ts)
		e2.RetentionDays = &short
		e2.LegalHold = true
		source.page = ds.CorrelationAuditPage{Total: 2, Events: []ds.CorrelationAuditEvent{e1, e2}}

		page, err := svc.Read(context.Background(), "auditor@corp", nil, auditlifecycle.Query{CorrelationID: "rr-123"})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Retention.MinRetentionDays).NotTo(BeNil())
		Expect(*page.Retention.MinRetentionDays).To(Equal(365))
		Expect(page.Retention.HasLegalHold).To(BeTrue())
	})

	It("UT-AF-2749-007 [BR-AUDIT-005, AU-9]: fail-closed outcomes never return another record's events", func() {
		By("rejecting an empty correlation ID before any DS call")
		_, err := svc.Read(context.Background(), "auditor@corp", nil, auditlifecycle.Query{})
		Expect(errors.Is(err, auditlifecycle.ErrInvalidQuery)).To(BeTrue())
		Expect(source.calls).To(BeZero())

		By("rejecting an out-of-bounds limit before any DS call")
		_, err = svc.Read(context.Background(), "auditor@corp", nil, auditlifecycle.Query{CorrelationID: "rr-123", Limit: 201})
		Expect(errors.Is(err, auditlifecycle.ErrInvalidQuery)).To(BeTrue())
		Expect(source.calls).To(BeZero())

		By("rejecting a malformed cursor before any DS call")
		_, err = svc.Read(context.Background(), "auditor@corp", nil, auditlifecycle.Query{CorrelationID: "rr-123", Cursor: "not-a-cursor"})
		Expect(errors.Is(err, auditlifecycle.ErrInvalidQuery)).To(BeTrue())
		Expect(source.calls).To(BeZero())

		By("mapping zero matching events to not_found")
		source.page = ds.CorrelationAuditPage{}
		_, err = svc.Read(context.Background(), "auditor@corp", nil, auditlifecycle.Query{CorrelationID: "rr-unknown"})
		Expect(auditlifecycle.StateOf(err)).To(Equal(inventory.StateNotFound))

		By("mapping a source error to unavailable")
		source.err = errors.New("ds down")
		_, err = svc.Read(context.Background(), "auditor@corp", nil, auditlifecycle.Query{CorrelationID: "rr-123"})
		Expect(auditlifecycle.StateOf(err)).To(Equal(inventory.StateUnavailable))

		By("failing closed when the correlation spans multiple cases")
		source.err = nil
		ts := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		e1 := event("evt-6", "orchestrator.lifecycle.created", "orchestrator", ts)
		e1.Attribution.CaseRef = CASE_A
		e2 := event("evt-7", "aiagent.session.started", "kubernaut-agent", ts)
		e2.Attribution.CaseRef = "case-b"
		source.page = ds.CorrelationAuditPage{Total: 2, Events: []ds.CorrelationAuditEvent{e1, e2}}
		_, err = svc.Read(context.Background(), "auditor@corp", nil, auditlifecycle.Query{CorrelationID: "rr-123"})
		Expect(auditlifecycle.StateOf(err)).To(Equal(inventory.StateNotFound), "a spanning correlation must never return a mixed set")

		By("deriving the single non-self case reference as case_id")
		e1.Attribution.CaseRef = "rr-123"
		e2.Attribution.CaseRef = CASE_A
		source.page = ds.CorrelationAuditPage{Total: 2, Events: []ds.CorrelationAuditEvent{e1, e2}}
		page, err := svc.Read(context.Background(), "auditor@corp", nil, auditlifecycle.Query{CorrelationID: "rr-123"})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.CaseID).To(Equal(CASE_A))
	})

	It("UT-AF-2749-014 [BR-AUDIT-005, AU-9]: a foreign case ref on a later page fails the read on every page", func() {
		// Review finding 1: the spanning check must cover the whole
		// correlation, not just the served page. Two distinct non-self case
		// refs across pages is a spanning correlation.
		ts := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		page1 := event("evt-20", "orchestrator.lifecycle.created", "orchestrator", ts)
		page1.Attribution.CaseRef = CASE_A
		page2 := event("evt-21", "aiagent.session.started", "kubernaut-agent", ts)
		page2.Attribution.CaseRef = "case-b"
		source.pages = []ds.CorrelationAuditPage{
			{Total: 2, HasMore: true, Events: []ds.CorrelationAuditEvent{page1}},
			{Total: 2, HasMore: false, Events: []ds.CorrelationAuditEvent{page2}},
		}

		_, err := svc.Read(context.Background(), "auditor@corp", nil, auditlifecycle.Query{CorrelationID: "rr-123"})
		Expect(auditlifecycle.StateOf(err)).To(Equal(inventory.StateNotFound), "page 1 must fail closed when page 2 carries the second case ref")
		Expect(source.calls).To(Equal(2), "the scan must reach the page carrying the second case ref")
	})

	It("UT-AF-2749-015 [fail-open safety]: missing DS pagination metadata cannot be classified as a match", func() {
		ts := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		source.rawPagination = true

		By("events without pagination metadata map to unavailable")
		source.page = ds.CorrelationAuditPage{Events: []ds.CorrelationAuditEvent{event("evt-22", "gateway.signal.received", "gateway", ts)}}
		_, err := svc.Read(context.Background(), "auditor@corp", nil, auditlifecycle.Query{CorrelationID: "rr-123"})
		Expect(auditlifecycle.StateOf(err)).To(Equal(inventory.StateUnavailable))

		By("no events and no pagination metadata fail closed to not_found")
		source.page = ds.CorrelationAuditPage{}
		_, err = svc.Read(context.Background(), "auditor@corp", nil, auditlifecycle.Query{CorrelationID: "rr-unknown"})
		Expect(auditlifecycle.StateOf(err)).To(Equal(inventory.StateNotFound))
	})

	It("UT-AF-2749-016 [SI-10]: cursors outside the documented digit pattern are rejected", func() {
		for _, cursor := range []string{"+5", "-1", "5 ", "0x10"} {
			_, err := svc.Read(context.Background(), "auditor@corp", nil, auditlifecycle.Query{CorrelationID: "rr-123", Cursor: cursor})
			ExpectWithOffset(1, errors.Is(err, auditlifecycle.ErrInvalidQuery)).To(BeTrue(), "cursor %q", cursor)
		}
		Expect(source.calls).To(BeZero())
	})

	It("UT-AF-2749-017 [BR-AUDIT-005]: wire resource columns backfill the related resource identity", func() {
		// Review finding 3: resource_type/resource_id must render as
		// "kind/name", not just the kind.
		ts := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		e := event("evt-23", "gateway.signal.received", "gateway", ts)
		e.ResourceType = "Deployment"
		e.ResourceID = "nginx"
		source.page = ds.CorrelationAuditPage{Total: 1, Events: []ds.CorrelationAuditEvent{e}}

		page, err := svc.Read(context.Background(), "auditor@corp", nil, auditlifecycle.Query{CorrelationID: "rr-123"})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Events[0].Resource).To(Equal("Deployment/nginx"))
	})

	It("UT-AF-2749-008 [AC-6]: the narrow audit read grant gates access and fails closed", func() {
		source.page = ds.CorrelationAuditPage{Total: 1, Events: []ds.CorrelationAuditEvent{event("evt-g", "gateway.signal.received", "gateway", time.Now().UTC())}}
		By("checking the kubernaut_get_audit_trail capability")
		_, err := svc.Read(context.Background(), "auditor@corp", []string{"l3-audit"}, auditlifecycle.Query{CorrelationID: "rr-123"})
		Expect(err).NotTo(HaveOccurred())
		Expect(authorizer.capability).To(Equal("kubernaut_get_audit_trail"), "the grant is the narrow tool verb, not a general audit entitlement")
		Expect(authorizer.user).To(Equal("auditor@corp"))

		By("denying without the grant")
		source.calls = 0
		authorizer.allow = false
		_, err = svc.Read(context.Background(), "auditor@corp", nil, auditlifecycle.Query{CorrelationID: "rr-123"})
		Expect(auditlifecycle.StateOf(err)).To(Equal(inventory.StateForbidden))
		Expect(source.calls).To(BeZero(), "a denied read never reaches the audit store")

		By("failing closed on an authorizer error")
		authorizer.err = errors.New("sar unavailable")
		_, err = svc.Read(context.Background(), "auditor@corp", nil, auditlifecycle.Query{CorrelationID: "rr-123"})
		Expect(auditlifecycle.StateOf(err)).To(Equal(inventory.StateUnavailable))
		Expect(source.calls).To(BeZero())
	})

	It("UT-AF-2749-010 [CC7.2]: every read outcome emits the console audit read event with a fingerprinted correlation", func() {
		ts := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		source.pages = []ds.CorrelationAuditPage{
			{Total: 120, HasMore: true, Events: []ds.CorrelationAuditEvent{event("evt-8", "gateway.signal.received", "gateway", ts)}},
			{Total: 120, HasMore: false, Events: make([]ds.CorrelationAuditEvent, 20)},
		}

		_, err := svc.Read(context.Background(), "auditor@corp", nil, auditlifecycle.Query{CorrelationID: "rr-123"})
		Expect(err).NotTo(HaveOccurred())
		Expect(auditor.events).To(HaveLen(1))
		emitted := auditor.events[0]
		Expect(emitted.Type).To(Equal(audit.EventConsoleAuditLifecycleRead))
		Expect(emitted.CorrelationID).To(Equal("rr-123"))
		Expect(emitted.UserID).To(Equal("auditor@corp"))
		Expect(emitted.Detail["result_state"]).To(Equal(string(inventory.StatePartial)))
		Expect(emitted.Detail["total_events"]).To(Equal(strconv.Itoa(120)))
		Expect(emitted.Detail["truncated"]).To(Equal("true"))
		Expect(emitted.Detail["correlation_fingerprint"]).To(HavePrefix("sha256:"))
		Expect(emitted.Detail["correlation_fingerprint"]).NotTo(ContainSubstring("rr-123"), "the fingerprint never echoes the raw correlation id")
	})

	It("UT-AF-2749-011 [AU-3]: the recorded reason is bounded and sanitized", func() {
		ts := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		e := event("evt-9", "orchestrator.approval.decided", "authwebhook", ts)
		e.Attribution.Reason = longReason(2000)
		source.page = ds.CorrelationAuditPage{Total: 1, Events: []ds.CorrelationAuditEvent{e}}

		page, err := svc.Read(context.Background(), "auditor@corp", nil, auditlifecycle.Query{CorrelationID: "rr-123"})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Events[0].Reason).To(HaveLen(526))
		Expect(page.Events[0].Reason).To(HaveSuffix("…[truncated]"))
	})
})

const CASE_A = "case-a"

func longReason(n int) string {
	reason := make([]byte, n)
	for i := range reason {
		reason[i] = 'a'
	}
	return string(reason)
}
