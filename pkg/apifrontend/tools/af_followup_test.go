package tools_test

// af_followup_test.go covers the kubernaut_followup_query tool's business
// logic (#2884, BR-INTERACTIVE-012): terminal-RR resolution fail-closed,
// input validation (SI-10), the as-of-terminal context assembly bounded by
// recorded targets, and the refusal contract. Cells: UT-AF-2884-004/006
// (TP-2884 §3); the session-class wiring cells live in
// pkg/apifrontend/handler/mcp_followup_test.go.

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	aianalysisv1 "github.com/jordigilh/kubernaut/api/aianalysis/v1alpha1"
	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	toolspkg "github.com/jordigilh/kubernaut/pkg/apifrontend/tools"
)

// fakeFollowupAuditor captures follow-up audit events.
type fakeFollowupAuditor struct {
	events []*audit.Event
}

func (f *fakeFollowupAuditor) Emit(_ context.Context, event *audit.Event) {
	f.events = append(f.events, event)
}

// recordingFollowupAnswerer captures prompts.
type recordingFollowupAnswerer struct {
	prompts []toolspkg.FollowupAnswerRequest
	answer  toolspkg.FollowupAnswer
	err     error
}

func (a *recordingFollowupAnswerer) AnswerFollowup(_ context.Context, req toolspkg.FollowupAnswerRequest) (toolspkg.FollowupAnswer, error) {
	a.prompts = append(a.prompts, req)
	return a.answer, a.err
}

// resetPrompts clears captured prompts between assertions.
func (a *recordingFollowupAnswerer) resetPrompts() { a.prompts = nil }

// stubFollowupTimelineSource stubs the correlation audit read.
type stubFollowupTimelineSource struct {
	events []toolspkg.FollowupTimelineEvent
	err    error
}

func (s *stubFollowupTimelineSource) FollowupTimeline(_ context.Context, _ string, _ time.Time) ([]toolspkg.FollowupTimelineEvent, error) {
	return s.events, s.err
}

// followupTerminalRR builds a terminal RR fixture with a fixed recorded
// terminal timestamp (Status.CompletedAt) so as-of-terminal assertions are
// deterministic.
func followupTerminalRR() *remediationv1.RemediationRequest {
	rr := newTypedRR("kubernaut-system", "rr-done-001", "Completed")
	completed := metav1.NewTime(time.Date(2026, 12, 19, 10, 14, 2, 0, time.UTC))
	rr.Status.CompletedAt = &completed
	return rr
}

var _ = Describe("kubernaut_followup_query tool logic (#2884)", func() {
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

	Describe("UT-AF-2884-004 [SI-10]: input validation fails closed", func() {
		It("rejects an unknown rr_id", func() {
			_, err := toolspkg.HandleFollowupQuery(context.Background(), cfg,
				toolspkg.FollowupQueryArgs{RRID: "rr-missing", Question: "what happened?"}, "rr-missing", "sess-it-001", "sre@corp")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("not found"))
		})

		It("rejects a non-terminal rr_id even when asked directly", func() {
			cfg.K8sClient = newTypedFakeClient(newTypedRR("kubernaut-system", "rr-live-001", "Investigating"))
			_, err := toolspkg.HandleFollowupQuery(context.Background(), cfg,
				toolspkg.FollowupQueryArgs{RRID: "rr-live-001", Question: "what happened?"}, "rr-live-001", "sess-it-001", "sre@corp")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("not terminal"))
		})

		It("rejects an empty question", func() {
			_, err := toolspkg.HandleFollowupQuery(context.Background(), cfg,
				toolspkg.FollowupQueryArgs{RRID: "rr-done-001", Question: "   "}, "rr-done-001", "sess-it-001", "sre@corp")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("question is required"))
		})

		It("rejects an oversized question (SI-10) and audits the refusal session-linked (round-4 R4-6)", func() {
			cfg.MaxQuestionBytes = 16
			_, err := toolspkg.HandleFollowupQuery(context.Background(), cfg,
				toolspkg.FollowupQueryArgs{RRID: "rr-done-001", Question: strings.Repeat("x", 64)}, "rr-done-001", "sess-it-001", "sre@corp")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("maximum size"))
			refusals := followupEvents(auditor, audit.EventFollowupOutOfScopeRefused)
			Expect(refusals).To(HaveLen(1))
			Expect(refusals[0].Detail["reason"]).To(Equal("question_too_large"))
			Expect(refusals[0].Detail["mcp_session_id"]).To(Equal("sess-it-001"),
				"the refusal belongs to a bound session and must be session-linkable (round-4 R4-6)")
		})

		It("falls back to the default bound when no explicit limit is configured", func() {
			Expect(cfg.MaxQuestionBytes).To(Equal(0))
			_, err := toolspkg.HandleFollowupQuery(context.Background(), cfg,
				toolspkg.FollowupQueryArgs{RRID: "rr-done-001", Question: strings.Repeat("x", 8193)}, "rr-done-001", "sess-it-001", "sre@corp")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("maximum size"))
		})
	})

	Describe("UT-AF-2884-006: as-of-terminal context assembly bounded by recorded targets", func() {
		It("assembles the envelope from the RR record and correlation timeline", func() {
			result, err := toolspkg.HandleFollowupQuery(context.Background(), cfg,
				toolspkg.FollowupQueryArgs{RRID: "rr-done-001", Question: "what was the outcome?"}, "rr-done-001", "sess-it-001", "sre@corp")
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RRID).To(Equal("rr-done-001"))
			Expect(result.AsOfTerminal).To(Equal("2026-12-19T10:14:02Z"))
			Expect(result.Answer).To(Equal("It completed."))

			Expect(answerer.prompts).To(HaveLen(1))
			prompt := answerer.prompts[0].ContextPrompt
			Expect(prompt).To(ContainSubstring("rr-done-001"))
			Expect(prompt).To(ContainSubstring("Deployment"))
			Expect(prompt).To(ContainSubstring("api-server"))
			Expect(prompt).To(ContainSubstring("workflow.executed"))
			Expect(prompt).To(ContainSubstring("As of terminal: 2026-12-19T10:14:02Z"))
			// Scope derives only from the recorded target, never model judgment.
			Expect(prompt).To(ContainSubstring("Recorded targets"))
		})

		It("fails closed when a terminal RR has no recorded terminal timestamp (no fabricated zero date)", func() {
			cfg.K8sClient = newTypedFakeClient(newTypedRR("kubernaut-system", "rr-done-002", "Completed"))
			_, err := toolspkg.HandleFollowupQuery(context.Background(), cfg,
				toolspkg.FollowupQueryArgs{RRID: "rr-done-002", Question: "what?"}, "rr-done-002", "sess-it-001", "sre@corp")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("no recorded terminal timestamp"))
		})
	})

	Describe("UT-AF-2884-014 [AC-4]: session-to-rr binding enforcement", func() {
		It("refuses a query whose rr_id differs from the session binding without assembling context", func() {
			cfg.K8sClient = newTypedFakeClient(
				newTypedRR("kubernaut-system", "rr-done-001", "Completed"),
				newTypedRR("kubernaut-system", "rr-other-002", "Completed"),
			)
			_, err := toolspkg.HandleFollowupQuery(context.Background(), cfg,
				toolspkg.FollowupQueryArgs{RRID: "rr-other-002", Question: "what happened here?"}, "rr-done-001", "sess-it-001", "sre@corp")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("does not match"))
			Expect(answerer.prompts).To(BeEmpty(), "no context may be assembled for the foreign RR")
			refusals := followupEvents(auditor, audit.EventFollowupOutOfScopeRefused)
			Expect(refusals).To(HaveLen(1))
			Expect(refusals[0].Detail["reason"]).To(Equal("rr_id_mismatch"))
			// Round-4 AB1: the mismatch refusal correlates under the session's
			// VERIFIED rr_id — the caller-supplied id was never verified for
			// follow-up and must not receive denial rows into its history.
			Expect(refusals[0].CorrelationID).To(Equal("rr-done-001"))
			Expect(refusals[0].Detail["rr_id"]).To(Equal("rr-done-001"),
				"the typed payload's rr_id must be populated for the persisted row")
			Expect(refusals[0].Detail["requested_rr_id"]).To(Equal("rr-other-002"))
			// Round-4 R4-6: the refusal is session-linkable.
			Expect(refusals[0].Detail["mcp_session_id"]).To(Equal("sess-it-001"))
		})
	})

	Describe("UT-AF-2884-021 [round-4 R4-1]: recorded investigation summary in the context", func() {
		withAnalysis := func(rootCause string, rcaSet bool) *remediationv1.RemediationRequest {
			rr := followupTerminalRR()
			rr.Status.PhaseProgress = &remediationv1.PhaseProgress{
				AIAnalysisRef: &corev1.ObjectReference{Namespace: "kubernaut-system", Name: "aia-rr-done-001"},
			}
			aia := &aianalysisv1.AIAnalysis{
				ObjectMeta: objMeta("kubernaut-system", "aia-rr-done-001"),
			}
			if rcaSet {
				aia.Status.RCAResult = &aianalysisv1.RCAResult{RootCause: rootCause}
			}
			cfg.K8sClient = newTypedFakeClient(rr, aia)
			return rr
		}

		It("carries the recorded root cause, bounded and sanitized, into the prompt", func() {
			withAnalysis("Memory pressure caused the OOM kill; password=hunter2 leaked in logs", true)
			_, err := toolspkg.HandleFollowupQuery(context.Background(), cfg,
				toolspkg.FollowupQueryArgs{RRID: "rr-done-001", Question: "what root cause did the investigation record?"}, "rr-done-001", "sess-it-001", "sre@corp")
			Expect(err).NotTo(HaveOccurred())
			Expect(answerer.prompts).To(HaveLen(1))
			prompt := answerer.prompts[0].ContextPrompt
			Expect(prompt).To(ContainSubstring("Recorded investigation summary"))
			Expect(prompt).To(ContainSubstring("Memory pressure caused the OOM kill"))
			Expect(prompt).NotTo(ContainSubstring("hunter2"), "the summary is sanitized before it reaches the model")
		})

		It("truncates the summary at the audit preview bound (500 chars) without splitting a multi-byte rune", func() {
			withAnalysis(strings.Repeat("r", 800), true)
			_, err := toolspkg.HandleFollowupQuery(context.Background(), cfg,
				toolspkg.FollowupQueryArgs{RRID: "rr-done-001", Question: "what root cause?"}, "rr-done-001", "sess-it-001", "sre@corp")
			Expect(err).NotTo(HaveOccurred())
			Expect(answerer.prompts).To(HaveLen(1))
			Expect(answerer.prompts[0].ContextPrompt).To(ContainSubstring(strings.Repeat("r", 500)))
			Expect(answerer.prompts[0].ContextPrompt).NotTo(ContainSubstring(strings.Repeat("r", 501)),
				"the bound mirrors the AIAnalysis audit preview (audit.go:206)")

			// UTF-8 boundary: a multi-byte rune straddling the 500-byte
			// bound is dropped whole, never split into invalid bytes.
			withAnalysis(strings.Repeat("é", 300), true) // 600 bytes, 2-byte runes
			_, err = toolspkg.HandleFollowupQuery(context.Background(), cfg,
				toolspkg.FollowupQueryArgs{RRID: "rr-done-001", Question: "what root cause?"}, "rr-done-001", "sess-it-001", "sre@corp")
			Expect(err).NotTo(HaveOccurred())
			Expect(answerer.prompts).To(HaveLen(2))
			Expect(answerer.prompts[1].ContextPrompt).To(ContainSubstring(strings.Repeat("é", 250)),
				"500 bytes = 250 two-byte runes exactly")
			Expect(utf8.ValidString(answerer.prompts[1].ContextPrompt)).To(BeTrue())
		})

		It("labels the summary absent when the analysis recorded no root cause", func() {
			withAnalysis("", true) // RCAResult present, RootCause empty
			_, err := toolspkg.HandleFollowupQuery(context.Background(), cfg,
				toolspkg.FollowupQueryArgs{RRID: "rr-done-001", Question: "what root cause?"}, "rr-done-001", "sess-it-001", "sre@corp")
			Expect(err).NotTo(HaveOccurred())
			Expect(answerer.prompts).To(HaveLen(1))
			Expect(answerer.prompts[0].ContextPrompt).To(ContainSubstring("Recorded investigation summary: none recorded"))
		})

		It("labels the summary absent when the analysis recorded no RCAResult at all (nil-safe accessor)", func() {
			withAnalysis("", false) // RCAResult unset
			_, err := toolspkg.HandleFollowupQuery(context.Background(), cfg,
				toolspkg.FollowupQueryArgs{RRID: "rr-done-001", Question: "what root cause?"}, "rr-done-001", "sess-it-001", "sre@corp")
			Expect(err).NotTo(HaveOccurred())
			Expect(answerer.prompts[0].ContextPrompt).To(ContainSubstring("Recorded investigation summary: none recorded"))
		})

		It("labels the summary absent when the RR references no analysis (dry-run style terminal)", func() {
			cfg.K8sClient = newTypedFakeClient(followupTerminalRR())
			_, err := toolspkg.HandleFollowupQuery(context.Background(), cfg,
				toolspkg.FollowupQueryArgs{RRID: "rr-done-001", Question: "what root cause?"}, "rr-done-001", "sess-it-001", "sre@corp")
			Expect(err).NotTo(HaveOccurred())
			Expect(answerer.prompts[0].ContextPrompt).To(ContainSubstring("Recorded investigation summary: none recorded"))
		})

		It("fails the query closed when the referenced AIAnalysis was deleted (re-analysis flow — round-5, thread 4991371915)", func() {
			rr := followupTerminalRR()
			rr.Status.PhaseProgress = &remediationv1.PhaseProgress{
				AIAnalysisRef: &corev1.ObjectReference{Namespace: "kubernaut-system", Name: "aia-gone"},
			}
			cfg.K8sClient = newTypedFakeClient(rr) // the referenced analysis does not exist
			_, err := toolspkg.HandleFollowupQuery(context.Background(), cfg,
				toolspkg.FollowupQueryArgs{RRID: "rr-done-001", Question: "what root cause?"}, "rr-done-001", "sess-it-001", "sre@corp")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("no longer available"),
				"the ref proves the analysis existed; a deletion must not be labeled 'none recorded'")
			Expect(err.Error()).To(ContainSubstring("aia-gone"), "the error names the analysis (bypasses ToUserFriendlyError)")
			Expect(answerer.prompts).To(BeEmpty(), "no context assembled on the unrecoverable evidence")
		})

		It("labels the summary absent when the analysis read fails for a non-absence reason (fresh-eyes round-4 finding 6)", func() {
			rr := followupTerminalRR()
			rr.Status.PhaseProgress = &remediationv1.PhaseProgress{
				AIAnalysisRef: &corev1.ObjectReference{Namespace: "kubernaut-system", Name: "aia-rr-done-001"},
			}
			cfg.K8sClient = fake.NewClientBuilder().
				WithScheme(rrTestScheme()).
				WithObjects(rr).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c crclient.WithWatch, key crclient.ObjectKey, obj crclient.Object, opts ...crclient.GetOption) error {
						if _, ok := obj.(*aianalysisv1.AIAnalysis); ok {
							return errors.New("api server unavailable")
						}
						return c.Get(ctx, key, obj, opts...)
					},
				}).
				Build()
			_, err := toolspkg.HandleFollowupQuery(context.Background(), cfg,
				toolspkg.FollowupQueryArgs{RRID: "rr-done-001", Question: "what root cause?"}, "rr-done-001", "sess-it-001", "sre@corp")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("read the recorded investigation"),
				"a transient read failure must not be labeled 'none recorded' to the model")
			Expect(answerer.prompts).To(BeEmpty(), "no context assembled on the failed read")
		})
	})

	Describe("UT-AF-2884-007 [AC-6]: out-of-scope refusal withholds the answer", func() {
		It("returns a typed refusal and audits it with reason out_of_scope when the answerer reports out-of-scope", func() {
			answerer.answer = toolspkg.FollowupAnswer{OutOfScope: true}
			result, err := toolspkg.HandleFollowupQuery(context.Background(), cfg,
				toolspkg.FollowupQueryArgs{RRID: "rr-done-001", Question: "what is the weather?"}, "rr-done-001", "sess-it-001", "sre@corp")
			Expect(err).NotTo(HaveOccurred())
			Expect(result.Refused).To(BeTrue())
			Expect(result.Answer).To(BeEmpty(), "no answer delivered to the client")
			refusals := followupEvents(auditor, audit.EventFollowupOutOfScopeRefused)
			Expect(refusals).To(HaveLen(1))
			// I4: the model-generated refusal carries its classification.
			Expect(refusals[0].Detail["reason"]).To(Equal("out_of_scope"))
			Expect(refusals[0].Detail["mcp_session_id"]).To(Equal("sess-it-001"),
				"A1: the refusal carries the session id for transcript linking")
		})

		It("treats the OUT_OF_SCOPE marker ANYWHERE in the text as a refusal (A3: a refusal accompanied by other text is never a grounded answer)", func() {
			answerer.answer = toolspkg.FollowupAnswer{Text: "OUT_OF_SCOPE\n(because this question is about the weather)"}
			result, err := toolspkg.HandleFollowupQuery(context.Background(), cfg,
				toolspkg.FollowupQueryArgs{RRID: "rr-done-001", Question: "weather?"}, "rr-done-001", "sess-it-001", "sre@corp")
			Expect(err).NotTo(HaveOccurred())
			Expect(result.Refused).To(BeTrue())
			Expect(result.Answer).To(BeEmpty())
			Expect(followupEvents(auditor, audit.EventFollowupAnswerDelivered)).To(BeEmpty(),
				"the marker-bearing text must not be recorded as a delivered answer")
		})

		It("treats the bare OUT_OF_SCOPE marker text as a refusal (defense in depth)", func() {
			answerer.answer = toolspkg.FollowupAnswer{Text: "OUT_OF_SCOPE"}
			result, err := toolspkg.HandleFollowupQuery(context.Background(), cfg,
				toolspkg.FollowupQueryArgs{RRID: "rr-done-001", Question: "irrelevant?"}, "rr-done-001", "sess-it-001", "sre@corp")
			Expect(err).NotTo(HaveOccurred())
			Expect(result.Refused).To(BeTrue())
			Expect(result.Answer).To(BeEmpty())
		})
	})

	Describe("UT-AF-2884-007b: an empty model answer is rejected, not delivered", func() {
		It("returns an error when the answerer yields no text (content-filter shape)", func() {
			answerer.answer = toolspkg.FollowupAnswer{}
			_, err := toolspkg.HandleFollowupQuery(context.Background(), cfg,
				toolspkg.FollowupQueryArgs{RRID: "rr-done-001", Question: "what?"}, "rr-done-001", "sess-it-001", "sre@corp")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("empty answer"))
			// Nothing delivered and nothing audited as delivered.
			Expect(followupEvents(auditor, audit.EventFollowupAnswerDelivered)).To(BeEmpty())
		})
	})

	Describe("UT-AF-2884-009 [AU-2/AU-3, ASVS V7]: sanitized Q&A audit capture", func() {
		It("sanitizes the question before the audit write (#2839 lesson)", func() {
			answerer.answer = toolspkg.FollowupAnswer{Text: "done password=hunter2"}
			_, err := toolspkg.HandleFollowupQuery(context.Background(), cfg,
				toolspkg.FollowupQueryArgs{RRID: "rr-done-001", Question: "what? api_key=sk-secret987"}, "rr-done-001", "sess-it-001", "sre@corp")
			Expect(err).NotTo(HaveOccurred())

			received := followupEvents(auditor, audit.EventFollowupQueryReceived)
			Expect(received).To(HaveLen(1))
			Expect(received[0].CorrelationID).To(Equal("rr-done-001"))
			Expect(received[0].UserID).To(Equal("sre@corp"))
			Expect(received[0].Detail["question"]).NotTo(ContainSubstring("sk-secret987"))

			delivered := followupEvents(auditor, audit.EventFollowupAnswerDelivered)
			Expect(delivered).To(HaveLen(1))
			Expect(delivered[0].Detail["answer"]).NotTo(ContainSubstring("hunter2"))
			Expect(delivered[0].Detail["context_as_of"]).To(Equal("2026-12-19T10:14:02Z"),
				"BR-INTERACTIVE-012 SC4: the delivered-answer event carries context_as_of")
			Expect(delivered[0].Detail["mcp_session_id"]).To(Equal("sess-it-001"),
				"A1: the delivered answer carries the session id for transcript linking")
			Expect(received[0].Detail["mcp_session_id"]).To(Equal("sess-it-001"))
		})

		It("sanitizes the question BEFORE the prompt is built (A7: the model never sees unsanitized operator input)", func() {
			answerer.resetPrompts()
			_, err := toolspkg.HandleFollowupQuery(context.Background(), cfg,
				toolspkg.FollowupQueryArgs{RRID: "rr-done-001", Question: "what? api_key=sk-secret987"}, "rr-done-001", "sess-it-001", "sre@corp")
			Expect(err).NotTo(HaveOccurred())
			Expect(answerer.prompts).To(HaveLen(1))
			Expect(answerer.prompts[0].ContextPrompt).NotTo(ContainSubstring("sk-secret987"),
				"A7: sanitization happens before prompt construction, not only at audit emission")
		})
	})
})

func followupEvents(a *fakeFollowupAuditor, t audit.EventType) []*audit.Event {
	var out []*audit.Event
	for _, ev := range a.events {
		if ev.Type == t {
			out = append(out, ev)
		}
	}
	return out
}
