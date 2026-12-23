package tools_test

// rar_evidence_2899_test.go pins the #2899 interaction with the frozen
// #2761 RAR evidence contract: the follow-up transcript columns are
// CONSOLE read content (l3-audit grant, AU-2/AU-3 CC7.2 parity) and must
// NOT widen the approval-evidence disclosure (AC-6) nor blow the 16 KB
// tool-output budget (CodeRabbit PR #2913 review, architecture findings).

import (
	"context"
	"encoding/json"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/ds"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/tools"
)

func rarFollowupEvent(eventType string, answerLen int) ds.CorrelationAuditEvent {
	event := rarEvidenceEvent("e-fu-1", "user")
	event.EventType = eventType
	event.Category = "apifrontend"
	event.Action = "received"
	event.Followup = ds.FollowupDetail{
		Question:            "what happened to the payments-api deployment?",
		ContextAsOf:         "2026-12-19T10:14:02Z",
		McpSessionID:        "sess-2899",
		TerminalPhase:       "Completed",
		BoundPrincipal:      "sre@corp",
		RequestedRRID:       "rr-foreign",
		RefusalCorrelation:  "rr-2899",
		FollowupExchangeID:  "fuex-1111",
	}
	if answerLen > 0 {
		event.Followup.Answer = strings.Repeat("a", answerLen)
	}
	return event
}

var _ = Describe("kubernaut_list_approval_request_evidence — #2899 follow-up columns", func() {
	ctx := context.Background()

	It("UT-AF-2899-007: follow-up transcript columns never cross the RAR evidence wire (frozen #2761 field allowlist, AC-6)", func() {
		rar := newTypedDetailedRAR("payments", "rar-oom-1")
		result, err := tools.HandleListApprovalRequestEvidence(ctx, newTypedFakeClient(rar),
			rarEvidenceMockDS(rarEvidencePage(rarFollowupEvent("apifrontend.followup.answer_delivered", 1024)), nil),
			tools.ListApprovalRequestEvidenceArgs{Namespace: "payments", Name: "rar-oom-1"})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Events).To(HaveLen(1))

		// The typed projection carries none of the follow-up columns.
		ev := result.Events[0]
		Expect(ev.Question).To(BeEmpty())
		Expect(ev.Answer).To(BeEmpty())
		Expect(ev.ContextAsOf).To(BeEmpty())
		Expect(ev.McpSessionID).To(BeEmpty())
		Expect(ev.TerminalPhase).To(BeEmpty())
		Expect(ev.BoundPrincipal).To(BeEmpty())
		Expect(ev.RequestedRRID).To(BeEmpty())
		Expect(ev.RefusalCorrelation).To(BeEmpty())
		Expect(ev.FollowupExchangeID).To(BeEmpty())

		// Shared columns still serve (the event itself is review evidence).
		Expect(ev.ID).To(Equal("e-fu-1"))

		// The serialized wire carries no follow-up keys at all.
		encoded, err := json.Marshal(result)
		Expect(err).NotTo(HaveOccurred())
		for _, forbidden := range []string{"question", "answer", "context_as_of", "mcp_session_id", "terminal_phase", "bound_principal", "requested_rr_id", "refusal_correlation", "followup_exchange_id"} {
			Expect(string(encoded)).NotTo(ContainSubstring(`"`+forbidden+`"`),
				"the frozen #2761 event allowlist must not gain follow-up transcript fields")
		}
	})

	It("UT-AF-2899-008: a Console-sized follow-up event stays inside the 16 KB tool-output budget after redaction", func() {
		rar := newTypedDetailedRAR("payments", "rar-oom-1")
		// 64 KiB answer: the projection-side bound; a single such event
		// would blow the RAR evidence budget if it crossed unredacted.
		result, err := tools.HandleListApprovalRequestEvidence(ctx, newTypedFakeClient(rar),
			rarEvidenceMockDS(rarEvidencePage(rarFollowupEvent("apifrontend.followup.answer_delivered", 64<<10)), nil),
			tools.ListApprovalRequestEvidenceArgs{Namespace: "payments", Name: "rar-oom-1"})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Truncated).To(BeFalse(), "a redacted single-event page must not need a byte-trim")
		Expect(result.State).To(Equal("success"))

		encoded, err := json.Marshal(result)
		Expect(err).NotTo(HaveOccurred())
		Expect(len(encoded)).To(BeNumerically("<=", 16384),
			"the redacted event must fit the 16 KB tool-output cap so the A2A trimmer never stubs the envelope")
	})
})
