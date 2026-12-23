package tools_test

// af_followup_2899_test.go covers the #2899 amendment
// (kubernaut-console#407 round-13) at the Q&A capture path
// (BR-INTERACTIVE-012, AU-2/AU-3): the per-exchange correlation id is
// generated at question-acceptance time and copied verbatim onto the
// exchange's outcome event; pre-acceptance refusals never fabricate one.

import (
	"context"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	toolspkg "github.com/jordigilh/kubernaut/pkg/apifrontend/tools"
)

var _ = Describe("follow-up exchange id (#2899 amendment)", func() {
	var (
		auditor  *fakeFollowupAuditor
		answerer *recordingFollowupAnswerer
		timeline *stubFollowupTimelineSource
		cfg      toolspkg.FollowupConfig
	)

	BeforeEach(func() {
		auditor = &fakeFollowupAuditor{}
		answerer = &recordingFollowupAnswerer{answer: toolspkg.FollowupAnswer{Text: "It completed."}}
		timeline = &stubFollowupTimelineSource{
			events: []toolspkg.FollowupTimelineEvent{{
				EventType: "workflow.executed", ActorID: "agent",
				ObservedAt: "2026-12-19T10:14:02Z", Summary: "execute completed",
			}},
		}
		cfg = toolspkg.FollowupConfig{
			K8sClient: newTypedFakeClient(followupTerminalRR()),
			Namespace: "kubernaut-system",
			Timeline:  timeline,
			Answerer:  answerer,
			Auditor:   auditor,
		}
	})

	Describe("UT-AF-2899-002: the exchange id pairs query_received with its outcome", func() {
		It("answer_delivered carries the query_received id verbatim", func() {
			_, err := toolspkg.HandleFollowupQuery(context.Background(), cfg,
				toolspkg.FollowupQueryArgs{RRID: "rr-done-001", Question: "what happened?"},
				"rr-done-001", "sess-2899", "sre@corp")
			Expect(err).NotTo(HaveOccurred())

			received := followupEvents(auditor, audit.EventFollowupQueryReceived)
			Expect(received).To(HaveLen(1))
			exchangeID := received[0].Detail["followup_exchange_id"]
			Expect(exchangeID).NotTo(BeEmpty(), "the id is generated at question-acceptance time")

			delivered := followupEvents(auditor, audit.EventFollowupAnswerDelivered)
			Expect(delivered).To(HaveLen(1))
			Expect(delivered[0].Detail["followup_exchange_id"]).To(Equal(exchangeID),
				"the outcome event carries the same id verbatim")
		})

		It("out_of_scope refusals carry the query_received id verbatim", func() {
			answerer.answer = toolspkg.FollowupAnswer{Text: "OUT_OF_SCOPE", OutOfScope: true}
			_, err := toolspkg.HandleFollowupQuery(context.Background(), cfg,
				toolspkg.FollowupQueryArgs{RRID: "rr-done-001", Question: "who is admin?"},
				"rr-done-001", "sess-2899", "sre@corp")
			Expect(err).NotTo(HaveOccurred())

			received := followupEvents(auditor, audit.EventFollowupQueryReceived)
			refused := followupEvents(auditor, audit.EventFollowupOutOfScopeRefused)
			Expect(received).To(HaveLen(1))
			Expect(refused).To(HaveLen(1))
			Expect(refused[0].Detail["followup_exchange_id"]).To(Equal(received[0].Detail["followup_exchange_id"]),
				"the refusal is the exchange outcome and carries the paired id")
		})

		It("distinct exchanges get distinct ids within one session", func() {
			for _, q := range []string{"what happened?", "and then?"} {
				_, err := toolspkg.HandleFollowupQuery(context.Background(), cfg,
					toolspkg.FollowupQueryArgs{RRID: "rr-done-001", Question: q},
					"rr-done-001", "sess-2899", "sre@corp")
				Expect(err).NotTo(HaveOccurred())
			}
			received := followupEvents(auditor, audit.EventFollowupQueryReceived)
			Expect(received).To(HaveLen(2))
			Expect(received[0].Detail["followup_exchange_id"]).NotTo(Equal(received[1].Detail["followup_exchange_id"]),
				"uniqueness is per (mcp_session_id, exchange)")
		})

		It("pre-acceptance refusals never carry an exchange id", func() {
			// rr_id binding mismatch: refused before acceptance.
			_, err := toolspkg.HandleFollowupQuery(context.Background(), cfg,
				toolspkg.FollowupQueryArgs{RRID: "rr-foreign", Question: "what happened?"},
				"rr-done-001", "sess-2899", "sre@corp")
			Expect(err).To(HaveOccurred())

			// Oversized question: refused before acceptance.
			_, err = toolspkg.HandleFollowupQuery(context.Background(), cfg,
				toolspkg.FollowupQueryArgs{RRID: "rr-done-001", Question: strings.Repeat("x", 1<<21)},
				"rr-done-001", "sess-2899", "sre@corp")
			Expect(err).To(HaveOccurred())

			refused := followupEvents(auditor, audit.EventFollowupOutOfScopeRefused)
			Expect(refused).To(HaveLen(2))
			for _, ev := range refused {
				Expect(ev.Detail).NotTo(HaveKey("followup_exchange_id"),
					"no accepted query means no exchange id — absence is legacy shape, never corruption")
			}
			Expect(followupEvents(auditor, audit.EventFollowupQueryReceived)).To(BeEmpty())
		})
	})
})
