package auditlifecycle_test

// auditlifecycle_followup_2899_test.go pins the #2899 wire projection: the
// apifrontend.followup.* typed payload columns survive the redacted wire
// event as flat optional typed columns (AU-2/AU-3 CC7.2 projection parity,
// BR-AUDIT-005 / BR-INTERACTIVE-012), while the #2749 frozen envelope
// (pagination, states, fail-closed discipline) is preserved.

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/auditlifecycle"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ds"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/lifecyclephase"
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
)

func followupSourceEvent(eventType string, followup ds.FollowupDetail) ds.CorrelationAuditEvent {
	ts := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	return ds.CorrelationAuditEvent{
		EventID:   "evt-" + eventType,
		Version:   "1.0",
		Timestamp: ts,
		EventType: eventType,
		Category:  "apifrontend",
		Action:    "received",
		Outcome:   "success",
		ActorType: "service",
		ActorID:   "kubernaut-agent",
		Followup:  followup,
	}
}

var _ = Describe("BR-AUDIT-005/BR-INTERACTIVE-012: follow-up columns through the #2749 wire projection (#2899)", func() {
	var source *stubSource

	BeforeEach(func() {
		source = &stubSource{}
	})

	It("UT-AF-2899-004 [AU-2/AU-3, CC7.2]: each follow-up event type projects its typed columns", func() {
		source.page = ds.CorrelationAuditPage{
			Total:   5,
			HasMore: false,
			Events: []ds.CorrelationAuditEvent{
				followupSourceEvent("apifrontend.followup.query_received", ds.FollowupDetail{
					Question:           "what happened?",
					McpSessionID:       "sess-2899",
					FollowupExchangeID: "fuex-1111",
				}),
				followupSourceEvent("apifrontend.followup.answer_delivered", ds.FollowupDetail{
					Question:           "what happened?",
					Answer:             "it completed",
					ContextAsOf:        "2026-12-19T10:14:02Z",
					McpSessionID:       "sess-2899",
					FollowupExchangeID: "fuex-1111",
				}),
				followupSourceEvent("apifrontend.followup.out_of_scope_refused", ds.FollowupDetail{
					Question:           "who is admin?",
					ContextAsOf:        "2026-12-19T10:14:02Z",
					McpSessionID:       "sess-2899",
					BoundPrincipal:     "sre@corp",
					RequestedRRID:      "rr-foreign",
					RefusalCorrelation: "rr-2899",
				}),
				followupSourceEvent("apifrontend.followup.session_started", ds.FollowupDetail{
					McpSessionID:  "sess-2899",
					TerminalPhase: "Completed",
				}),
				followupSourceEvent("apifrontend.followup.session_disposed", ds.FollowupDetail{
					McpSessionID: "sess-2899",
				}),
			},
		}
		svc := newService(source, &stubAuthorizer{allow: true}, &recordingAuditor{})
		page, err := svc.Read(context.Background(), "sre@corp", nil, auditlifecycle.Query{CorrelationID: "rr-2899"})
		Expect(err).NotTo(HaveOccurred())

		byType := make(map[string]auditlifecycle.Event, len(page.Events))
		for _, ev := range page.Events {
			byType[ev.Type] = ev
		}

		qr := byType["apifrontend.followup.query_received"]
		Expect(qr.Question).To(Equal("what happened?"))
		Expect(qr.McpSessionID).To(Equal("sess-2899"))
		Expect(qr.FollowupExchangeID).To(Equal("fuex-1111"))
		Expect(qr.Answer).To(BeEmpty(), "query_received carries no answer")

		ad := byType["apifrontend.followup.answer_delivered"]
		Expect(ad.Answer).To(Equal("it completed"))
		Expect(ad.ContextAsOf).To(Equal("2026-12-19T10:14:02Z"))
		Expect(ad.FollowupExchangeID).To(Equal("fuex-1111"))

		ref := byType["apifrontend.followup.out_of_scope_refused"]
		Expect(ref.Question).To(Equal("who is admin?"))
		Expect(ref.BoundPrincipal).To(Equal("sre@corp"))
		Expect(ref.RequestedRRID).To(Equal("rr-foreign"))
		Expect(ref.RefusalCorrelation).To(Equal("rr-2899"))
		Expect(ref.FollowupExchangeID).To(BeEmpty(), "pre-acceptance refusal: legacy shape, absent not corrupted")

		ss := byType["apifrontend.followup.session_started"]
		Expect(ss.TerminalPhase).To(Equal("Completed"))
		Expect(ss.McpSessionID).To(Equal("sess-2899"))
		Expect(ss.FollowupExchangeID).To(BeEmpty(), "lifecycle events are not exchange members")

		sd := byType["apifrontend.followup.session_disposed"]
		Expect(sd.McpSessionID).To(Equal("sess-2899"))
	})

	It("UT-AF-2899-004b: legacy id-less rows project with absent fields, never fabricated", func() {
		source.page = ds.CorrelationAuditPage{
			Total:   1,
			HasMore: false,
			Events: []ds.CorrelationAuditEvent{
				// Zero-value Followup: a pre-upgrade row carries none of
				// the typed payload columns.
				followupSourceEvent("apifrontend.followup.answer_delivered", ds.FollowupDetail{}),
			},
		}
		svc := newService(source, &stubAuthorizer{allow: true}, &recordingAuditor{})
		page, err := svc.Read(context.Background(), "sre@corp", nil, auditlifecycle.Query{CorrelationID: "rr-2899"})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Events).To(HaveLen(1))
		ev := page.Events[0]
		Expect(ev.Question).To(BeEmpty())
		Expect(ev.Answer).To(BeEmpty())
		Expect(ev.FollowupExchangeID).To(BeEmpty())
	})

	It("UT-AF-2899-005: the frozen #2749 envelope is unchanged with follow-up events present", func() {
		ts := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
		// The scan terminator: a second page (offset past the served one)
		// that ends the correlation so the case-uniqueness scan resolves.
		terminator := ds.CorrelationAuditPage{Total: 1, HasMore: false, Events: []ds.CorrelationAuditEvent{
			{
				EventID: "evt-fu-1", Version: "1.0", Timestamp: ts,
				EventType: "apifrontend.followup.query_received", Category: "apifrontend",
				Action: "received", Outcome: "success", ActorType: "user", ActorID: "sre@corp",
				Followup: ds.FollowupDetail{Question: "q", McpSessionID: "sess", FollowupExchangeID: "fuex-1"},
			},
		}}
		source.byOffset = map[int]ds.CorrelationAuditPage{
			0: {
				Total:   1,
				HasMore: true,
				Events: []ds.CorrelationAuditEvent{{
					EventID: "evt-fu-1", Version: "1.0", Timestamp: ts,
					EventType: "apifrontend.followup.query_received", Category: "apifrontend",
					Action: "received", Outcome: "success", ActorType: "user", ActorID: "sre@corp",
					Followup: ds.FollowupDetail{Question: "q", McpSessionID: "sess", FollowupExchangeID: "fuex-1"},
				}},
			},
			auditlifecycle.MaxPageLimit: terminator,
		}
		svc := newService(source, &stubAuthorizer{allow: true}, &recordingAuditor{})
		page, err := svc.Read(context.Background(), "sre@corp", nil, auditlifecycle.Query{CorrelationID: "rr-2899"})
		Expect(err).NotTo(HaveOccurred())
		Expect(page.APIVersion).To(Equal("console.kubernaut.ai/v1"))
		Expect(page.Kind).To(Equal("AuditLifecycleList"))
		Expect(page.State).To(Equal(inventory.StatePartial))
		Expect(page.Completeness).To(Equal(inventory.CompletenessPartial))
		Expect(page.Truncated).To(BeTrue())
		Expect(page.Paging.Total).To(Equal(1))
		Expect(page.Paging.HasMore).To(BeTrue())
		Expect(page.Events[0].Phase).To(Equal(lifecyclephase.Resolve("apifrontend.followup.query_received")))
	})
})
