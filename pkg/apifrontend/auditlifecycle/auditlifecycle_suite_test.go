package auditlifecycle_test

import (
	"context"
	"encoding/json"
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

// stubSource records the queries and answers canned pages. Resolution order:
// an offset-keyed page (byOffset) wins, then sequential pages (the last
// repeats), then the single page. Returned pages model a DS that always
// sends pagination metadata unless rawPagination is set (the
// unknown-pagination path). Offset keying exercises the service's scan
// arithmetic the way real DS paging does (#2749 review loop 2, finding 8).
type stubSource struct {
	page          ds.CorrelationAuditPage
	pages         []ds.CorrelationAuditPage
	byOffset      map[int]ds.CorrelationAuditPage
	rawPagination bool
	err           error
	// failFromCall makes every call from this 1-based call number onward
	// return err (0 = never), simulating a mid-read DS failure.
	failFromCall int
	query        ds.CorrelationAuditQuery
	calls        int
}

func (s *stubSource) QueryCorrelationAuditEvents(_ context.Context, opts ds.CorrelationAuditQuery) (ds.CorrelationAuditPage, error) {
	s.calls++
	s.query = opts
	// failFromCall arms the error only from that 1-based call onward; calls
	// below the threshold succeed even when err is armed (#2749 review
	// loop 3, finding 1: the stub must fail the scan, not the served query).
	if s.err != nil && (s.failFromCall == 0 || s.calls >= s.failFromCall) {
		return ds.CorrelationAuditPage{}, s.err
	}
	result := s.page
	if keyed, ok := s.byOffset[opts.Offset]; ok {
		result = keyed
	} else if len(s.pages) > 0 {
		if s.calls > len(s.pages) {
			result = s.pages[len(s.pages)-1]
		} else {
			result = s.pages[s.calls-1]
		}
	}
	if !s.rawPagination {
		result.PaginationKnown = true
	}
	// Below the failFromCall threshold the armed error is suppressed for
	// this call (the early return above is the only error path).
	return result, nil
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

	It("UT-AF-2749-002 [BR-AUDIT-005, ASVS 7.x]: the serialized projection carries exactly the allowlisted fields", func() {
		ts := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		source.page = ds.CorrelationAuditPage{Total: 1, Events: []ds.CorrelationAuditEvent{event("evt-1", "gateway.signal.received", "gateway", ts)}}

		page, err := svc.Read(context.Background(), "auditor@corp", nil, auditlifecycle.Query{CorrelationID: "rr-123"})
		Expect(err).NotTo(HaveOccurred())

		By("inspecting the serialized wire event's actual keys")
		raw, err := json.Marshal(page.Events[0])
		Expect(err).NotTo(HaveOccurred())
		var decoded map[string]json.RawMessage
		Expect(json.Unmarshal(raw, &decoded)).To(Succeed())
		// The hard allowlist: every key the serializer emits must be
		// permitted -- adding a field to auditlifecycle.Event without
		// extending this set fails the P0 redaction proof. (Sparse events
		// omit empty optional fields, so this is a subset check, not
		// equality.)
		permitted := map[string]bool{
			"id": true, "version": true, "time": true, "phase": true, "category": true,
			"type": true, "action": true, "outcome": true, "actor": true,
			"acting_user": true, "initiator": true, "reviewer": true, "reason": true,
			"policy_ref": true, "resource": true, "severity": true, "cluster_id": true,
			"namespace": true, "legal_hold": true, "retention_days": true,
		}
		Expect(decoded).NotTo(BeEmpty())
		for key := range decoded {
			Expect(permitted).To(HaveKey(key), "serialized field %q is outside the redaction allowlist", key)
		}
		Expect(string(raw)).NotTo(ContainSubstring("event_data"), "no raw payload on the wire")
		Expect(string(raw)).NotTo(ContainSubstring("actor_ip"), "no actor IP on the wire")
		Expect(string(raw)).NotTo(ContainSubstring("error_message"), "no error message on the wire")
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
		source.byOffset = map[int]ds.CorrelationAuditPage{
			0:   {Total: 120, HasMore: true, Events: make([]ds.CorrelationAuditEvent, 50)},
			50:  {Total: 120, HasMore: false, Events: make([]ds.CorrelationAuditEvent, 20)},
			200: {Total: 120, HasMore: false}, // terminator for the fixed-size case scan
		}

		page, err := svc.Read(context.Background(), "auditor@corp", nil, auditlifecycle.Query{CorrelationID: "rr-123"})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.State).To(Equal(inventory.StatePartial))
		Expect(page.Completeness).To(Equal(inventory.CompletenessPartial))
		Expect(page.Truncated).To(BeTrue())
		Expect(page.Paging.HasMore).To(BeTrue())
		Expect(page.Paging.NextCursor).To(Equal("50"))
		// The case-uniqueness scan resolves the whole correlation from
		// offset 0 at its own fixed page size: the served query plus two
		// scan queries (offset 0, offset 200).
		Expect(source.calls).To(Equal(3))
		Expect(source.query.Limit).To(Equal(auditlifecycle.MaxPageLimit), "the scan page size is decoupled from the client limit")

		By("following the cursor to the last page")
		page, err = svc.Read(context.Background(), "auditor@corp", nil, auditlifecycle.Query{CorrelationID: "rr-123", Cursor: "50"})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Paging.Offset).To(Equal(50))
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
		e2.Attribution.CaseRef = CASE_B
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

	It("UT-AF-2749-023 [BR-AUDIT-005, AU-9]: a foreign case ref on a later page fails the read on every page", func() {
		// Review finding 1: the spanning check must cover the whole
		// correlation, not just the served page. Two distinct non-self case
		// refs across scan pages is a spanning correlation.
		ts := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		page1 := event("evt-20", "orchestrator.lifecycle.created", "orchestrator", ts)
		page1.Attribution.CaseRef = CASE_A
		page2 := event("evt-21", "aiagent.session.started", "kubernaut-agent", ts)
		page2.Attribution.CaseRef = CASE_B
		source.byOffset = map[int]ds.CorrelationAuditPage{
			0:   {Total: 2, HasMore: true, Events: []ds.CorrelationAuditEvent{page1}},
			200: {Total: 2, HasMore: false, Events: []ds.CorrelationAuditEvent{page2}},
		}

		_, err := svc.Read(context.Background(), "auditor@corp", nil, auditlifecycle.Query{CorrelationID: "rr-123"})
		Expect(auditlifecycle.StateOf(err)).To(Equal(inventory.StateNotFound), "page 1 must fail closed when a later scan page carries the second case ref")
		Expect(source.calls).To(Equal(3), "the served query plus the scan must reach the page carrying the second case ref")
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

	It("UT-AF-2749-018 [BR-AUDIT-005, AU-9]: a foreign case ref on an earlier page fails a cursor-page read", func() {
		// Review loop 2, finding 1: the case scan resolves from offset 0,
		// so a cursor page of a spanning correlation fails closed too.
		ts := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		page1 := event("evt-30", "orchestrator.lifecycle.created", "orchestrator", ts)
		page1.Attribution.CaseRef = "case-a"
		page2 := event("evt-31", "aiagent.session.started", "kubernaut-agent", ts)
		page2.Attribution.CaseRef = CASE_B
		source.byOffset = map[int]ds.CorrelationAuditPage{
			0:   {Total: 2, HasMore: true, Events: []ds.CorrelationAuditEvent{page1}},
			50:  {Total: 2, HasMore: false, Events: []ds.CorrelationAuditEvent{page2}}, // served cursor page
			200: {Total: 2, HasMore: false, Events: []ds.CorrelationAuditEvent{page2}},
		}

		_, err := svc.Read(context.Background(), "auditor@corp", nil, auditlifecycle.Query{CorrelationID: "rr-123", Cursor: "50"})
		Expect(auditlifecycle.StateOf(err)).To(Equal(inventory.StateNotFound), "a cursor page must fail closed when an earlier page carries the other case ref")
	})

	It("UT-AF-2749-019 [BR-AUDIT-005]: case_id is identical on every page of one correlation", func() {
		// Review loop 2, finding 2: the derived case id must not depend on
		// which page the client asked for.
		ts := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		page1 := event("evt-32", "orchestrator.lifecycle.created", "orchestrator", ts)
		page1.Attribution.CaseRef = "case-a"
		page2 := event("evt-33", "aiagent.session.started", "kubernaut-agent", ts) // no case ref
		source.byOffset = map[int]ds.CorrelationAuditPage{
			0:    {Total: 2, HasMore: true, Events: []ds.CorrelationAuditEvent{page1}},
			50:   {Total: 2, HasMore: false, Events: []ds.CorrelationAuditEvent{page2}},
			1000: {Total: 2, HasMore: false}, // cursor past the end
			200:  {Total: 2, HasMore: false},
		}

		first, err := svc.Read(context.Background(), "auditor@corp", nil, auditlifecycle.Query{CorrelationID: "rr-123"})
		Expect(err).NotTo(HaveOccurred())
		Expect(first.CaseID).To(Equal("case-a"))

		second, err := svc.Read(context.Background(), "auditor@corp", nil, auditlifecycle.Query{CorrelationID: "rr-123", Cursor: "50"})
		Expect(err).NotTo(HaveOccurred())
		Expect(second.CaseID).To(Equal("case-a"), "a page without its own case ref inherits the correlation's derived case")

		pastEnd, err := svc.Read(context.Background(), "auditor@corp", nil, auditlifecycle.Query{CorrelationID: "rr-123", Cursor: "1000"})
		Expect(err).NotTo(HaveOccurred())
		Expect(pastEnd.CaseID).To(Equal("case-a"))
		Expect(pastEnd.State).To(Equal(inventory.StateEmpty))
	})

	It("UT-AF-2749-020 [BR-AUDIT-005]: a small client limit does not shrink the case-scan bound", func() {
		// Review loop 2, finding 3: the scan runs at its own fixed page
		// size, so a 150-event correlation stays readable with limit=1.
		ts := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		source.byOffset = map[int]ds.CorrelationAuditPage{
			0:   {Total: 150, HasMore: true, Events: []ds.CorrelationAuditEvent{event("evt-34", "gateway.signal.received", "gateway", ts)}},
			200: {Total: 150, HasMore: false},
		}

		page, err := svc.Read(context.Background(), "auditor@corp", nil, auditlifecycle.Query{CorrelationID: "rr-123", Limit: 1})
		Expect(err).NotTo(HaveOccurred(), "a legitimate correlation must not become unavailable because the client paged narrowly")
		Expect(page.State).To(Equal(inventory.StatePartial))
		Expect(page.Paging.Limit).To(Equal(1))
	})

	It("UT-AF-2749-021 [CC7.2]: a scan failure persists its actual unavailable state, not not_found", func() {
		// Review loop 2, finding 4: the read-audit event must carry the
		// error's real state.
		ts := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		source.byOffset = map[int]ds.CorrelationAuditPage{
			0: {Total: 2, HasMore: true, Events: []ds.CorrelationAuditEvent{event("evt-35", "gateway.signal.received", "gateway", ts)}},
		}
		source.err = errors.New("ds failed mid-scan")
		source.failFromCall = 2 // the served query succeeds, the scan fails

		_, err := svc.Read(context.Background(), "auditor@corp", nil, auditlifecycle.Query{CorrelationID: "rr-123"})
		Expect(auditlifecycle.StateOf(err)).To(Equal(inventory.StateUnavailable))
		Expect(source.calls).To(BeNumerically(">=", 2), "the served query succeeds and the scan fails")
		Expect(auditor.events).To(HaveLen(1))
		Expect(auditor.events[0].Detail["result_state"]).To(Equal(string(inventory.StateUnavailable)), "the persisted read event must not claim not_found for an unavailable outcome")
		Expect(auditor.events[0].Detail["total_events"]).To(Equal("2"), "the scan-failure path emits the served page's total, distinguishing it from a query failure")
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
		source.byOffset = map[int]ds.CorrelationAuditPage{
			0:   {Total: 120, HasMore: true, Events: []ds.CorrelationAuditEvent{event("evt-8", "gateway.signal.received", "gateway", ts)}},
			200: {Total: 120, HasMore: false, Events: make([]ds.CorrelationAuditEvent, 20)},
		}

		_, err := svc.Read(context.Background(), "auditor@corp", nil, auditlifecycle.Query{CorrelationID: "rr-123"})
		Expect(err).NotTo(HaveOccurred())
		Expect(auditor.events).To(HaveLen(1))
		emitted := auditor.events[0]
		Expect(emitted.Type).To(Equal(audit.EventConsoleAuditLifecycleRead))
		Expect(emitted.CorrelationID).To(BeEmpty(), "the read event must never join the business correlation's audit stream (an unknown correlation must not become resolvable from its own read events)")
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

const (
	CASE_A = "case-a"
	CASE_B = "case-b"
)

func longReason(n int) string {
	reason := make([]byte, n)
	for i := range reason {
		reason[i] = 'a'
	}
	return string(reason)
}
