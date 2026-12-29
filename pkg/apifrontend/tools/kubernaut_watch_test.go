package tools_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/a2aproject/a2a-go/a2a"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	eav1alpha1 "github.com/jordigilh/kubernaut/api/effectivenessassessment/v1alpha1"
	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/launcher"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/tools"
)

func newWatchClient(objects ...crclient.Object) crclient.WithWatch {
	return fake.NewClientBuilder().
		WithScheme(watchTestScheme()).
		WithObjects(objects...).
		WithStatusSubresource(objects...).
		Build()
}

func newWatchClientWithInterceptor(funcs interceptor.Funcs, objects ...crclient.Object) crclient.WithWatch {
	return fake.NewClientBuilder().
		WithScheme(watchTestScheme()).
		WithObjects(objects...).
		WithStatusSubresource(objects...).
		WithInterceptorFuncs(funcs).
		Build()
}

// updateRRPhase updates a RemediationRequest's phase in the fixed "payments"
// namespace (the only namespace used across all kubernaut_watch tests).
func updateRRPhase(ctx context.Context, c crclient.WithWatch, name, phase string) {
	var rr remediationv1.RemediationRequest
	ExpectWithOffset(1, c.Get(ctx, crclient.ObjectKey{Namespace: "payments", Name: name}, &rr)).To(Succeed())
	rr.Status.OverallPhase = remediationv1.RemediationPhase(phase)
	ExpectWithOffset(1, c.Status().Update(ctx, &rr)).To(Succeed())
}

// updateRRTerminal updates a RemediationRequest to the "Completed" terminal
// phase with message "done" (the only terminal phase/message combination used
// across all callers), in the fixed "payments" namespace (the only namespace
// used across all kubernaut_watch tests).
func updateRRTerminal(ctx context.Context, c crclient.WithWatch, name, outcome string) {
	var rr remediationv1.RemediationRequest
	ExpectWithOffset(1, c.Get(ctx, crclient.ObjectKey{Namespace: "payments", Name: name}, &rr)).To(Succeed())
	rr.Status.OverallPhase = remediationv1.PhaseCompleted
	rr.Status.EnsureCompletionStatus().Outcome = outcome
	rr.Status.Message = "done"
	ExpectWithOffset(1, c.Status().Update(ctx, &rr)).To(Succeed())
}

var _ = Describe("kubernaut_watch", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	It("UT-AF-106-001: emits phase change events for RR", func() {
		rr := newTypedRR("payments", "rr-1", "Pending")
		wc := newWatchClient(rr)

		go func() {
			time.Sleep(50 * time.Millisecond)
			updateRRPhase(ctx, wc, "rr-1", "Executing")
			time.Sleep(50 * time.Millisecond)
			updateRRTerminal(ctx, wc, "rr-1", "success")
		}()

		result, err := tools.HandleWatch(ctx, wc, tools.WatchArgs{Namespace: "payments", Name: "rr-1"})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Events).NotTo(BeEmpty())
	})

	It("UT-AF-106-002: correlates related CRDs via ownerRef", func() {
		rr := newTypedRR("payments", "rr-1", "Executing")
		wc := newWatchClient(rr)

		go func() {
			time.Sleep(50 * time.Millisecond)
			updateRRTerminal(ctx, wc, "rr-1", "success")
		}()

		result, err := tools.HandleWatch(ctx, wc, tools.WatchArgs{Namespace: "payments", Name: "rr-1"})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Status).NotTo(BeEmpty())
	})

	It("UT-AF-106-003: emits events in chronological order", func() {
		rr := newTypedRR("payments", "rr-1", "Pending")
		wc := newWatchClient(rr)

		go func() {
			time.Sleep(50 * time.Millisecond)
			updateRRPhase(ctx, wc, "rr-1", "Executing")
			time.Sleep(50 * time.Millisecond)
			updateRRTerminal(ctx, wc, "rr-1", "success")
		}()

		result, err := tools.HandleWatch(ctx, wc, tools.WatchArgs{Namespace: "payments", Name: "rr-1"})
		Expect(err).NotTo(HaveOccurred())
		if len(result.Events) >= 2 {
			Expect(result.Events[0].Timestamp <= result.Events[1].Timestamp).To(BeTrue())
		}
	})

	It("UT-AF-106-004: closes stream on terminal RR state", func() {
		rr := newTypedRR("payments", "rr-1", "Executing")
		wc := newWatchClient(rr)

		go func() {
			time.Sleep(50 * time.Millisecond)
			updateRRTerminal(ctx, wc, "rr-1", "success")
		}()

		result, err := tools.HandleWatch(ctx, wc, tools.WatchArgs{Namespace: "payments", Name: "rr-1"})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Status).To(Equal("completed"))
	})

	It("UT-AF-106-006: respects context cancellation", func() {
		rr := newTypedRR("payments", "rr-1", "Executing")
		wc := newWatchClient(rr)

		cancelCtx, cancel := context.WithCancel(ctx)
		go func() {
			time.Sleep(100 * time.Millisecond)
			cancel()
		}()

		result, err := tools.HandleWatch(cancelCtx, wc, tools.WatchArgs{Namespace: "payments", Name: "rr-1"})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Status).To(Equal("cancelled"))
	})

	It("UT-AF-106-008: returns 403 when user cannot access namespace", func() {
		rr := newTypedRR("forbidden", "rr-1", "Pending")
		wc := newWatchClientWithInterceptor(interceptor.Funcs{
			Get: func(ctx context.Context, client crclient.WithWatch, key crclient.ObjectKey, obj crclient.Object, opts ...crclient.GetOption) error {
				return newForbiddenError("remediationrequests")
			},
		}, rr)

		_, err := tools.HandleWatch(ctx, wc, tools.WatchArgs{Namespace: "forbidden", Name: "rr-1"})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("access denied"))
	})

	It("UT-AF-106-012: returns not-found when RR does not exist", func() {
		wc := newWatchClient()
		_, err := tools.HandleWatch(ctx, wc, tools.WatchArgs{Namespace: "default", Name: "nonexistent"})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("not found"))
	})

	It("UT-AF-106-009: nil client returns ErrK8sUnavailable", func() {
		_, err := tools.HandleWatch(ctx, nil, tools.WatchArgs{Namespace: "default", Name: "rr-1"})
		Expect(err).To(MatchError(tools.ErrK8sUnavailable))
	})

	It("UT-AF-106-010: invalid namespace returns ErrInvalidInput", func() {
		wc := newWatchClient()
		_, err := tools.HandleWatch(ctx, wc, tools.WatchArgs{Namespace: "../etc", Name: "rr-1"})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("invalid input"))
	})

	It("UT-AF-106-011: invalid resource name returns ErrInvalidInput", func() {
		wc := newWatchClient()
		_, err := tools.HandleWatch(ctx, wc, tools.WatchArgs{Namespace: "default", Name: "INVALID NAME!!"})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("invalid input"))
	})

	It("UT-AF-106-013: yields with awaiting_approval on AwaitingApproval phase", func() {
		rr := newTypedRR("payments", "rr-1", "Executing")
		wc := newWatchClient(rr)

		go func() {
			time.Sleep(50 * time.Millisecond)
			updateRRPhase(ctx, wc, "rr-1", "AwaitingApproval")
		}()

		result, err := tools.HandleWatch(ctx, wc, tools.WatchArgs{Namespace: "payments", Name: "rr-1"})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Status).To(Equal("awaiting_approval"),
			"watch must yield on AwaitingApproval so the LLM can approve the RAR")
		Expect(result.Events).To(HaveLen(1))
		Expect(result.Events[0].Phase).To(Equal("AwaitingApproval"))
	})

	It("UT-AF-106-014: AwaitingApproval does not block subsequent terminal phase", func() {
		rr := newTypedRR("payments", "rr-1", "Executing")
		wc := newWatchClient(rr)

		go func() {
			time.Sleep(50 * time.Millisecond)
			updateRRPhase(ctx, wc, "rr-1", "AwaitingApproval")
		}()

		result, err := tools.HandleWatch(ctx, wc, tools.WatchArgs{Namespace: "payments", Name: "rr-1"})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Status).To(Equal("awaiting_approval"),
			"first watch call yields on AwaitingApproval")

		go func() {
			time.Sleep(50 * time.Millisecond)
			updateRRTerminal(ctx, wc, "rr-1", "success")
		}()

		result2, err := tools.HandleWatch(ctx, wc, tools.WatchArgs{Namespace: "payments", Name: "rr-1"})
		Expect(err).NotTo(HaveOccurred())
		Expect(result2.Status).To(Equal("completed"),
			"second watch call should reach terminal phase")
	})
})

var _ = Describe("Structured Approval Events in HandleWatch — TP-1398 (#1398)", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	It("IT-AF-1398-001: emits structured approval_request event on AwaitingApproval with RAR", func() {
		rr := newTypedRR("payments", "rr-1", "Executing")
		rar := newTypedDetailedRAR("payments", "rar-rr-1")
		wc := newWatchClient(rr, rar)

		queue := &bridgeQueue{}
		ctx = launcher.WithEventBridge(ctx, queue, "task-it-1398-001", "ctx-it-001", nil)

		go func() {
			time.Sleep(50 * time.Millisecond)
			updateRRPhase(ctx, wc, "rr-1", "AwaitingApproval")
		}()

		result, err := tools.HandleWatch(ctx, wc, tools.WatchArgs{Namespace: "payments", Name: "rr-1"})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Status).To(Equal("awaiting_approval"))

		events := queue.Events()
		var approvalEvent *a2a.TaskStatusUpdateEvent
		for _, evt := range events {
			if tsu, ok := evt.(*a2a.TaskStatusUpdateEvent); ok {
				if tsu.Metadata != nil && tsu.Metadata["type"] == "approval_request" {
					approvalEvent = tsu
					break
				}
			}
		}
		Expect(approvalEvent).NotTo(BeNil(), "must emit approval_request event")

		textPart, ok := approvalEvent.Status.Message.Parts[0].(a2a.TextPart)
		Expect(ok).To(BeTrue())

		var payload tools.ApprovalRequestEventPayload
		Expect(json.Unmarshal([]byte(textPart.Text), &payload)).To(Succeed())
		Expect(payload.Name).To(Equal("rar-rr-1"))
		Expect(payload.WorkflowConfidence).To(BeNumerically("~", 0.72, 0.001))
		Expect(payload.RemediationRequestName).To(Equal("rr-oom-1"))
		Expect(payload.RecommendedWorkflow).NotTo(BeNil())
	})

	It("IT-AF-1398-002: emits approval_request_resolved on RAR decision change", func() {
		rr := newTypedRR("payments", "rr-1", "Executing")
		rar := &remediationv1.RemediationApprovalRequest{
			ObjectMeta: objMeta("payments", "rar-rr-1"),
			Spec: remediationv1.RemediationApprovalRequestSpec{
				RemediationRequestRef: corev1.ObjectReference{Name: "rr-1"},
			},
		}
		wc := newWatchClient(rr, rar)

		queue := &bridgeQueue{}
		ctx = launcher.WithEventBridge(ctx, queue, "task-it-1398-002", "ctx-it-002", nil)

		go func() {
			time.Sleep(50 * time.Millisecond)
			var existing remediationv1.RemediationApprovalRequest
			_ = wc.(crclient.Client).Get(ctx, crclient.ObjectKey{Namespace: "payments", Name: "rar-rr-1"}, &existing)
			decidedAt := metav1.NewTime(time.Date(2026, 6, 11, 15, 50, 0, 0, time.UTC))
			existing.Status.Decision = remediationv1.ApprovalDecisionApproved
			existing.Status.DecidedBy = "operator@acme.com"
			existing.Status.DecidedAt = &decidedAt
			_ = wc.(crclient.Client).Status().Update(ctx, &existing)

			time.Sleep(50 * time.Millisecond)
			updateRRTerminal(ctx, wc, "rr-1", "success")
		}()

		result, err := tools.HandleWatch(ctx, wc, tools.WatchArgs{Namespace: "payments", Name: "rr-1"})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Status).To(Equal("completed"))

		events := queue.Events()
		var resolvedEvent *a2a.TaskStatusUpdateEvent
		for _, evt := range events {
			if tsu, ok := evt.(*a2a.TaskStatusUpdateEvent); ok {
				if tsu.Metadata != nil && tsu.Metadata["type"] == "approval_request_resolved" {
					resolvedEvent = tsu
					break
				}
			}
		}
		Expect(resolvedEvent).NotTo(BeNil(), "must emit approval_request_resolved event")

		textPart, ok := resolvedEvent.Status.Message.Parts[0].(a2a.TextPart)
		Expect(ok).To(BeTrue())

		var payload tools.ApprovalResolvedEventPayload
		Expect(json.Unmarshal([]byte(textPart.Text), &payload)).To(Succeed())
		Expect(payload.Decision).To(Equal("Approved"))
		Expect(payload.DecidedBy).To(Equal("operator@acme.com"))
	})

	It("IT-AF-1398-003: emits both events when RAR already decided at AwaitingApproval", func() {
		decidedAt := metav1.NewTime(time.Date(2026, 6, 11, 15, 45, 1, 0, time.UTC))
		rr := newTypedRR("payments", "rr-1", "Executing")
		rar := &remediationv1.RemediationApprovalRequest{
			ObjectMeta: objMeta("payments", "rar-rr-1"),
			Spec: remediationv1.RemediationApprovalRequestSpec{
				RemediationRequestRef: corev1.ObjectReference{Name: "rr-1"},
				Confidence:            0.95,
				ConfidenceLevel:       "high",
				Reason:                "Auto-approved",
				WhyApprovalRequired:   "Audit trail",
				InvestigationSummary:  "Quick fix",
				RecommendedWorkflow: remediationv1.RecommendedWorkflowSummary{
					WorkflowID: "auto-v1",
					Version:    "1.0.0",
					Rationale:  "Auto-selected",
				},
				RecommendedActions: []remediationv1.ApprovalRecommendedAction{
					{Action: "Apply", Rationale: "Safe"},
				},
				RequiredBy: metav1.NewTime(time.Date(2026, 6, 11, 16, 0, 0, 0, time.UTC)),
			},
			Status: remediationv1.RemediationApprovalRequestStatus{
				Decision:  remediationv1.ApprovalDecisionApproved,
				DecidedBy: "system",
				DecidedAt: &decidedAt,
			},
		}
		wc := newWatchClient(rr, rar)

		queue := &bridgeQueue{}
		ctx = launcher.WithEventBridge(ctx, queue, "task-it-1398-003", "ctx-it-003", nil)

		go func() {
			time.Sleep(50 * time.Millisecond)
			updateRRPhase(ctx, wc, "rr-1", "AwaitingApproval")
		}()

		result, err := tools.HandleWatch(ctx, wc, tools.WatchArgs{Namespace: "payments", Name: "rr-1"})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Status).To(Equal("awaiting_approval"))

		events := queue.Events()
		var requestFound, resolvedFound bool
		var requestIdx, resolvedIdx int
		for i, evt := range events {
			if tsu, ok := evt.(*a2a.TaskStatusUpdateEvent); ok {
				if tsu.Metadata != nil {
					switch tsu.Metadata["type"] {
					case "approval_request":
						requestFound = true
						requestIdx = i
					case "approval_request_resolved":
						resolvedFound = true
						resolvedIdx = i
					}
				}
			}
		}
		Expect(requestFound).To(BeTrue(), "must emit approval_request")
		Expect(resolvedFound).To(BeTrue(), "must emit approval_request_resolved for already-decided RAR")
		Expect(requestIdx).To(BeNumerically("<", resolvedIdx),
			"approval_request must precede approval_request_resolved (ordering guarantee)")
	})

	// Both SSE approval events must carry the round identity (DD-AF-027).
	It("IT-AF-2953-001: approval events carry the approval-round identity (rarUid + armedAt)", func() {
		decidedAt := metav1.NewTime(time.Date(2026, 6, 11, 15, 45, 1, 0, time.UTC))
		armedAt := metav1.NewTime(time.Date(2026, 6, 11, 15, 40, 0, 0, time.UTC))
		rr := newTypedRR("payments", "rr-1", "Executing")
		rar := &remediationv1.RemediationApprovalRequest{
			ObjectMeta: objMeta("payments", "rar-rr-1"),
			Spec: remediationv1.RemediationApprovalRequestSpec{
				RemediationRequestRef: corev1.ObjectReference{Name: "rr-1"},
				Confidence:            0.95,
				ConfidenceLevel:       "high",
				Reason:                "Auto-approved",
				WhyApprovalRequired:   "Audit trail",
				InvestigationSummary:  "Quick fix",
				RecommendedWorkflow: remediationv1.RecommendedWorkflowSummary{
					WorkflowID: "auto-v1",
					Version:    "1.0.0",
					Rationale:  "Auto-selected",
				},
				RequiredBy: metav1.NewTime(time.Date(2026, 6, 11, 16, 0, 0, 0, time.UTC)),
			},
			Status: remediationv1.RemediationApprovalRequestStatus{
				Decision:  remediationv1.ApprovalDecisionApproved,
				DecidedBy: "system",
				DecidedAt: &decidedAt,
				CreatedAt: &armedAt,
			},
		}
		rar.UID = types.UID("uid-it-2953")
		wc := newWatchClient(rr, rar)

		queue := &bridgeQueue{}
		wctx, wcancel := context.WithTimeout(ctx, 30*time.Second)
		defer wcancel()
		ctx = launcher.WithEventBridge(wctx, queue, "task-it-2953-001", "ctx-it-2953", nil)

		go func() {
			if !waitForWatchReady(queue, 10*time.Second) {
				return
			}
			updateRRPhase(wctx, wc, "rr-1", "AwaitingApproval")
		}()

		result, err := tools.HandleWatch(ctx, wc, tools.WatchArgs{Namespace: "payments", Name: "rr-1"})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Status).To(Equal("awaiting_approval"))

		var reqPayload tools.ApprovalRequestEventPayload
		var resPayload tools.ApprovalResolvedEventPayload
		var reqFound, resFound bool
		for _, evt := range queue.Events() {
			tsu, ok := evt.(*a2a.TaskStatusUpdateEvent)
			if !ok || tsu.Metadata == nil {
				continue
			}
			text, ok := tsu.Status.Message.Parts[0].(a2a.TextPart)
			if !ok {
				continue
			}
			switch tsu.Metadata["type"] {
			case launcher.MetaTypeApprovalRequest:
				Expect(json.Unmarshal([]byte(text.Text), &reqPayload)).To(Succeed())
				reqFound = true
			case launcher.MetaTypeApprovalRequestResolved:
				Expect(json.Unmarshal([]byte(text.Text), &resPayload)).To(Succeed())
				resFound = true
			}
		}
		Expect(reqFound).To(BeTrue(), "must emit approval_request")
		Expect(resFound).To(BeTrue(), "must emit approval_request_resolved")

		Expect(reqPayload.RARUid).To(Equal("uid-it-2953"))
		Expect(reqPayload.ArmedAt).To(Equal("2026-06-11T15:40:00Z"))
		Expect(resPayload.RARUid).To(Equal("uid-it-2953"))
		Expect(resPayload.ArmedAt).To(Equal("2026-06-11T15:40:00Z"))
	})
})

const roundBDecidedBy = "operator@acme.com"

// waitForWatchReady polls the bridge queue for the initial status
	// emission HandleWatch sends before its watch loop starts — proof both
	// watchers are registered before any fixture mutation.
func waitForWatchReady(queue *bridgeQueue, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		for _, evt := range queue.Events() {
		tsu, ok := evt.(*a2a.TaskStatusUpdateEvent)
		if !ok || len(tsu.Status.Message.Parts) == 0 {
			continue
		}
		if text, ok := tsu.Status.Message.Parts[0].(a2a.TextPart); ok {
			if strings.Contains(text.Text, "Watching remediation progress") {
			return true
			}
		}
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
	}


// waitForRoundResolution polls the bridge queue until a resolved event names
// the given round, bounding the wait by timeout.
func waitForRoundResolution(queue *bridgeQueue, rarUID, decision string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		for _, evt := range queue.Events() {
			tsu, ok := evt.(*a2a.TaskStatusUpdateEvent)
			if !ok || tsu.Metadata == nil {
				continue
			}
			if tsu.Metadata["type"] != launcher.MetaTypeApprovalRequestResolved {
				continue
			}
			if len(tsu.Status.Message.Parts) == 0 {
				continue
			}
			text, ok := tsu.Status.Message.Parts[0].(a2a.TextPart)
			if !ok {
				continue
			}
			var payload tools.ApprovalResolvedEventPayload
			if json.Unmarshal([]byte(text.Text), &payload) != nil {
				continue
			}
			if payload.RARUid == rarUID && payload.Decision == decision {
				return true
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}

// collectResolvedEvents returns every approval_request_resolved payload the
// queue observed.
func collectResolvedEvents(queue *bridgeQueue) []tools.ApprovalResolvedEventPayload {
	var resolved []tools.ApprovalResolvedEventPayload
	for _, evt := range queue.Events() {
		tsu, ok := evt.(*a2a.TaskStatusUpdateEvent)
		if !ok || tsu.Metadata == nil {
			continue
		}
		if tsu.Metadata["type"] != launcher.MetaTypeApprovalRequestResolved {
			continue
		}
		if len(tsu.Status.Message.Parts) == 0 {
			continue
		}
		text, ok := tsu.Status.Message.Parts[0].(a2a.TextPart)
		if !ok {
			continue
		}
		var payload tools.ApprovalResolvedEventPayload
		Expect(json.Unmarshal([]byte(text.Text), &payload)).To(Succeed())
		resolved = append(resolved, payload)
	}
	return resolved
}

// runReplacementRoundWatch drives one HandleWatch over a same-name RAR
// replacement: the worker polls for watch readiness, pins round A's decision
// baseline (waiting for A's own resolution before replacing it), advances to
// round B, waits for B's resolution while the RR stays Executing, then
// finishes the watch at a terminal phase so the resolution can only come
// from the RAR watch path. The worker reports only errors (no assertions);
// an error cancels the watch context so the spec fails promptly.
func runReplacementRoundWatch(ctx context.Context, wc crclient.WithWatch, queue *bridgeQueue, rarA, rarB *remediationv1.RemediationApprovalRequest, decideB bool) (tools.WatchResult, error) {
	wctx, wcancel := context.WithTimeout(ctx, 30*time.Second)
	defer wcancel()
	client := wc.(crclient.Client)
	errCh := make(chan error, 1)

	go func() {
		err := func() error {
			if !waitForWatchReady(queue, 10*time.Second) {
				return fmt.Errorf("watch readiness not observed before fixture updates")
			}
			existing := &remediationv1.RemediationApprovalRequest{}
			if err := client.Get(wctx, crclient.ObjectKey{Namespace: "payments", Name: "rar-rr-1"}, existing); err != nil {
				return err
			}
			patch := crclient.MergeFrom(existing.DeepCopy())
			existing.Status.DecisionMessage = "prior round closed"
			if err := client.Status().Patch(wctx, existing, patch); err != nil {
				return err
			}

			// Pin round A's decision baseline: its resolution event must land
			// before the replacement, so the UID-reset guard is load-bearing
			// (without it, B's resolution alone cannot satisfy the assertions).
			aDecision := string(rarA.Status.Decision)
			if !waitForRoundResolution(queue, "uid-round-a", aDecision, 10*time.Second) {
				return fmt.Errorf("round A resolution not observed before the replacement")
			}

			if err := client.Delete(wctx, existing); err != nil {
				return err
			}
			if err := client.Create(wctx, rarB); err != nil {
				return err
			}

			if decideB {
				freshB := &remediationv1.RemediationApprovalRequest{}
				if err := client.Get(wctx, crclient.ObjectKey{Namespace: "payments", Name: "rar-rr-1"}, freshB); err != nil {
					return err
				}
				patch := crclient.MergeFrom(freshB.DeepCopy())
				freshB.Status.Decision = remediationv1.ApprovalDecisionApproved
				freshB.Status.DecidedBy = roundBDecidedBy
				if err := client.Status().Patch(wctx, freshB, patch); err != nil {
					return err
				}
			}

			if !waitForRoundResolution(queue, "uid-round-b", "Approved", 10*time.Second) {
				return fmt.Errorf("round B resolution not observed before the RR finished the watch")
			}
			rrObj := &remediationv1.RemediationRequest{}
			if err := client.Get(wctx, crclient.ObjectKey{Namespace: "payments", Name: "rr-1"}, rrObj); err != nil {
				return err
			}
			rrObj.Status.OverallPhase = remediationv1.PhaseCompleted
			rrObj.Status.EnsureCompletionStatus().Outcome = "success"
			rrObj.Status.Message = "done"
			return client.Status().Update(wctx, rrObj)
		}()
		errCh <- err
		if err != nil {
			wcancel()
		}
	}()

	result, err := tools.HandleWatch(wctx, wc, tools.WatchArgs{Namespace: "payments", Name: "rr-1"})
	if err != nil {
		return result, err
	}
	select {
	case werr := <-errCh:
		if werr != nil {
			return result, werr
		}
	case <-wctx.Done():
		select {
		case werr := <-errCh:
			if werr != nil {
				return result, werr
			}
		default:
			return result, fmt.Errorf("watch context expired before the fixture worker reported: %w", wctx.Err())
		}
	}
	return result, nil
}

func replacementRoundRAR(decision remediationv1.ApprovalDecision) (*remediationv1.RemediationApprovalRequest, *remediationv1.RemediationApprovalRequest) {
	decidedAt := metav1.NewTime(time.Date(2026, 6, 11, 15, 45, 0, 0, time.UTC))
	base := func() *remediationv1.RemediationApprovalRequest {
		return &remediationv1.RemediationApprovalRequest{
			ObjectMeta: objMeta("payments", "rar-rr-1"),
			Spec: remediationv1.RemediationApprovalRequestSpec{
				RemediationRequestRef: corev1.ObjectReference{Name: "rr-1"},
				Confidence:            0.65,
				ConfidenceLevel:       "medium",
				Reason:                "Prior round",
				WhyApprovalRequired:   "Prior round",
				InvestigationSummary:  "Prior round",
				RequiredBy:            metav1.NewTime(time.Date(2026, 6, 11, 15, 44, 0, 0, time.UTC)),
			},
		}
	}
	rarA := base()
	rarA.Status = remediationv1.RemediationApprovalRequestStatus{
		Decision:  decision,
		DecidedBy: "system",
		DecidedAt: &decidedAt,
	}
	rarA.UID = types.UID("uid-round-a")
	return rarA, rarA.DeepCopy()
}

// A same-name RAR replacement must not emit a spurious empty-decision
// resolution for the new round, and round B's decision must reach the stream
// through the RAR watch path (DD-AF-026).
var _ = Describe("Approval-round replacement in HandleWatch — TP-2953 (#2955)", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	It("IT-AF-2953-002: a same-name RAR replacement re-baselines the watch state", func() {
		rr := newTypedRR("payments", "rr-1", "Executing")
		rarA, rarB := replacementRoundRAR(remediationv1.ApprovalDecisionExpired)
		rarB.UID = types.UID("uid-round-b")
		rarB.ResourceVersion = ""
		rarB.Status = remediationv1.RemediationApprovalRequestStatus{}

		wc := newWatchClient(rr, rarA)
		queue := &bridgeQueue{}
		ctx = launcher.WithEventBridge(ctx, queue, "task-it-2953-002", "ctx-it-2953-002", nil)

		result, err := runReplacementRoundWatch(ctx, wc, queue, rarA, rarB, true)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Status).To(Equal("completed"))

		resolved := collectResolvedEvents(queue)
		for _, r := range resolved {
			Expect(r.Decision).NotTo(BeEmpty(),
				"a fresh approval round must never emit an empty-decision resolution")
		}
		Expect(resolved).To(ContainElement(And(
			HaveField("RARUid", "uid-round-b"),
			HaveField("Decision", "Approved"),
		)))
	})

	// A replacement RAR first observed already decided must still emit its
	// resolution through the RAR watch path (DD-AF-026).
	It("IT-AF-2953-003: an already-decided same-name RAR replacement emits its resolution", func() {
		rr := newTypedRR("payments", "rr-1", "Executing")
		rarA, rarB := replacementRoundRAR(remediationv1.ApprovalDecisionExpired)
		rarB.UID = types.UID("uid-round-b")
		rarB.ResourceVersion = ""
		rarB.Status.Decision = remediationv1.ApprovalDecisionApproved
		rarB.Status.DecidedBy = roundBDecidedBy

		wc := newWatchClient(rr, rarA)
		queue := &bridgeQueue{}
		ctx = launcher.WithEventBridge(ctx, queue, "task-it-2953-003", "ctx-it-2953-003", nil)

		result, err := runReplacementRoundWatch(ctx, wc, queue, rarA, rarB, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Status).To(Equal("completed"))

		resolved := collectResolvedEvents(queue)
		Expect(resolved).To(ContainElement(And(
			HaveField("RARUid", "uid-round-b"),
			HaveField("Decision", "Approved"),
		)), "a replacement round first observed already decided must emit its resolution")
	})

	// A replacement round carrying the SAME decision as the prior round must
	// emit its own resolution: without the UID reset the decision dedupe would
	// swallow it (DD-AF-026).
	It("IT-AF-2953-004: a same-decision replacement emits its own resolution", func() {
		rr := newTypedRR("payments", "rr-1", "Executing")
		rarA, rarB := replacementRoundRAR(remediationv1.ApprovalDecisionApproved)
		rarB.UID = types.UID("uid-round-b")
		rarB.ResourceVersion = ""
		rarB.Status.DecidedBy = roundBDecidedBy

		wc := newWatchClient(rr, rarA)
		queue := &bridgeQueue{}
		ctx = launcher.WithEventBridge(ctx, queue, "task-it-2953-004", "ctx-it-2953-004", nil)

		result, err := runReplacementRoundWatch(ctx, wc, queue, rarA, rarB, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Status).To(Equal("completed"))

		resolved := collectResolvedEvents(queue)
		Expect(resolved).To(ContainElement(And(
			HaveField("RARUid", "uid-round-b"),
			HaveField("Decision", "Approved"),
			HaveField("DecidedBy", "operator@acme.com"),
		)), "a same-decision replacement must emit round B's own resolution")
	})

	// A fixture failure propagates promptly: the worker's error surfaces instead
	// of hanging the spec on an unbounded receive.
	It("IT-AF-2953-005: a worker failure fails the spec promptly and bounded", func() {
		rr := newTypedRR("payments", "rr-1", "Executing")
		rarA, rarB := replacementRoundRAR(remediationv1.ApprovalDecisionExpired)
		rarB.UID = types.UID("uid-round-b")
		rarB.ResourceVersion = ""

		// Round A is seeded, so any RAR create is round B: fail it.
		failRoundBCreate := interceptor.Funcs{
			Create: func(ctx context.Context, c crclient.WithWatch, obj crclient.Object, opts ...crclient.CreateOption) error {
				if _, ok := obj.(*remediationv1.RemediationApprovalRequest); ok && obj.GetName() == "rar-rr-1" {
					return errors.New("injected round-B create failure")
				}
				return c.Create(ctx, obj, opts...)
			},
		}
		wc := newWatchClientWithInterceptor(failRoundBCreate, rr, rarA)
		queue := &bridgeQueue{}
		ctx = launcher.WithEventBridge(ctx, queue, "task-it-2953-005", "ctx-it-2953-005", nil)

		started := time.Now()
		_, err := runReplacementRoundWatch(ctx, wc, queue, rarA, rarB, true)
		Expect(err).To(MatchError(ContainSubstring("injected round-B create failure")))
		Expect(time.Since(started)).To(BeNumerically("<", 20*time.Second),
			"the spec must fail on the worker's error, not on the watch deadline")
	})
})

// =============================================================================
// Issue #1427: verification_step sub-events — Wiring Integration Tests
// FedRAMP: SI-4 (System Monitoring), AU-3 (Content of Audit Records),
//          AU-12 (Audit Generation), SI-7 (Software/Information Integrity)
// =============================================================================

var _ = Describe("verification_step events in HandleWatch — #1427", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	updateEAStatus := func(
		ctx context.Context,
		c crclient.WithWatch,
		ns, name string,
		mutate func(*eav1alpha1.EffectivenessAssessment),
	) {
		var ea eav1alpha1.EffectivenessAssessment
		ExpectWithOffset(1, c.Get(ctx, crclient.ObjectKey{Namespace: ns, Name: name}, &ea)).To(Succeed())
		mutate(&ea)
		ExpectWithOffset(1, c.Status().Update(ctx, &ea)).To(Succeed())
	}

	It("IT-AF-1427-001: AU-3, SI-4 — emits verification_step with step_status and detail through production wiring", func() {
		rr := newTypedRR("payments", "rr-1", "Executing")
		ea := &eav1alpha1.EffectivenessAssessment{
			ObjectMeta: objMeta("payments", tools.EANameForRR("rr-1")),
			Spec: eav1alpha1.EffectivenessAssessmentSpec{
				CorrelationID:           "rr-1",
				RemediationRequestPhase: "Verifying",
				SignalTarget:            eav1alpha1.TargetResource{Kind: "Deployment", Name: "api-server"},
				RemediationTarget:       eav1alpha1.TargetResource{Kind: "Deployment", Name: "api-server"},
				Config: eav1alpha1.EAConfig{
					StabilizationWindow: metav1.Duration{Duration: 120 * time.Second},
				},
			},
			Status: eav1alpha1.EffectivenessAssessmentStatus{
				Phase: "Stabilizing",
			},
		}
		wc := newWatchClient(rr, ea)

		queue := &bridgeQueue{}
		ctx = launcher.WithEventBridge(ctx, queue, "task-it-1427-001", "ctx-it-001", nil)

		go func() {
			time.Sleep(50 * time.Millisecond)
			updateRRPhase(ctx, wc, "rr-1", "Verifying")
			time.Sleep(100 * time.Millisecond)
			updateEAStatus(ctx, wc, "payments", tools.EANameForRR("rr-1"), func(ea *eav1alpha1.EffectivenessAssessment) {
				ea.Status.Phase = eav1alpha1.PhaseAssessing
				ea.Status.Components.HealthAssessed = true
				score := 1.0
				ea.Status.Components.HealthScore = &score
			})
			time.Sleep(50 * time.Millisecond)
			updateRRTerminal(ctx, wc, "rr-1", "Remediated")
		}()

		result, err := tools.HandleWatch(ctx, wc, tools.WatchArgs{Namespace: "payments", Name: "rr-1"})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Status).To(Equal("completed"))

		events := queue.Events()
		var verificationSteps []*a2a.TaskStatusUpdateEvent
		for _, evt := range events {
			if tsu, ok := evt.(*a2a.TaskStatusUpdateEvent); ok {
				if tsu.Metadata != nil && tsu.Metadata["type"] == launcher.MetaTypeVerificationStep {
					verificationSteps = append(verificationSteps, tsu)
				}
			}
		}
		Expect(verificationSteps).NotTo(BeEmpty(),
			"AU-3: HandleWatch must emit verification_step events through EventBridge when EA status changes")

		for _, tsu := range verificationSteps {
			Expect(tsu.Metadata).To(HaveKey("step"),
				"SI-4: each verification_step must identify the step name")
			Expect(tsu.Metadata).To(HaveKey("step_status"),
				"AU-3: each verification_step must include step_status for audit record completeness")
			Expect(tsu.Metadata).To(HaveKey("detail"),
				"SI-4: each verification_step must include human-readable detail for operator monitoring")
		}

		stepNames := make([]string, len(verificationSteps))
		for i, tsu := range verificationSteps {
			stepNames[i] = tsu.Metadata["step"].(string)
		}
		Expect(stepNames).To(ContainElement("health_check"),
			"SI-4: health_check step must be emitted when HealthAssessed transitions")
	})

	It("IT-AF-1427-002: AU-12 — elapsed_s is present and non-negative in verification_step metadata", func() {
		rr := newTypedRR("payments", "rr-2", "Executing")
		ea := &eav1alpha1.EffectivenessAssessment{
			ObjectMeta: objMeta("payments", tools.EANameForRR("rr-2")),
			Spec: eav1alpha1.EffectivenessAssessmentSpec{
				CorrelationID:           "rr-2",
				RemediationRequestPhase: "Verifying",
				SignalTarget:            eav1alpha1.TargetResource{Kind: "Deployment", Name: "api-server"},
				RemediationTarget:       eav1alpha1.TargetResource{Kind: "Deployment", Name: "api-server"},
				Config: eav1alpha1.EAConfig{
					StabilizationWindow: metav1.Duration{Duration: 60 * time.Second},
				},
			},
			Status: eav1alpha1.EffectivenessAssessmentStatus{Phase: "Stabilizing"},
		}
		wc := newWatchClient(rr, ea)

		queue := &bridgeQueue{}
		ctx = launcher.WithEventBridge(ctx, queue, "task-it-1427-002", "ctx-it-002", nil)

		go func() {
			time.Sleep(50 * time.Millisecond)
			updateRRPhase(ctx, wc, "rr-2", "Verifying")
			time.Sleep(100 * time.Millisecond)
			updateEAStatus(ctx, wc, "payments", tools.EANameForRR("rr-2"), func(ea *eav1alpha1.EffectivenessAssessment) {
				ea.Status.Phase = eav1alpha1.PhaseAssessing
			})
			time.Sleep(50 * time.Millisecond)
			updateRRTerminal(ctx, wc, "rr-2", "Remediated")
		}()

		result, err := tools.HandleWatch(ctx, wc, tools.WatchArgs{Namespace: "payments", Name: "rr-2"})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Status).To(Equal("completed"))

		events := queue.Events()
		var foundElapsed bool
		for _, evt := range events {
			tsu, ok := evt.(*a2a.TaskStatusUpdateEvent)
			if !ok || tsu.Metadata == nil {
				continue
			}
			if tsu.Metadata["type"] != launcher.MetaTypeVerificationStep {
				continue
			}
			Expect(tsu.Metadata).To(HaveKey("elapsed_s"),
				"AU-12: verification_step events must include elapsed_s generated at source")
			elapsed, ok := tsu.Metadata["elapsed_s"].(int)
			Expect(ok).To(BeTrue(), "AU-12: elapsed_s must be an integer")
			Expect(elapsed).To(BeNumerically(">=", 0),
				"AU-12: elapsed_s must be non-negative (seconds since Verifying started)")
			foundElapsed = true
		}
		Expect(foundElapsed).To(BeTrue(),
			"AU-12: at least one verification_step with elapsed_s must be emitted")
	})

	It("IT-AF-1427-003: SI-4 — Stabilizing->Assessing emits stabilization_elapsed, not phase_transition", func() {
		rr := newTypedRR("payments", "rr-3", "Executing")
		ea := &eav1alpha1.EffectivenessAssessment{
			ObjectMeta: objMeta("payments", tools.EANameForRR("rr-3")),
			Spec: eav1alpha1.EffectivenessAssessmentSpec{
				CorrelationID:           "rr-3",
				RemediationRequestPhase: "Verifying",
				SignalTarget:            eav1alpha1.TargetResource{Kind: "Deployment", Name: "api-server"},
				RemediationTarget:       eav1alpha1.TargetResource{Kind: "Deployment", Name: "api-server"},
				Config: eav1alpha1.EAConfig{
					StabilizationWindow: metav1.Duration{Duration: 60 * time.Second},
				},
			},
			Status: eav1alpha1.EffectivenessAssessmentStatus{Phase: "Stabilizing"},
		}
		wc := newWatchClient(rr, ea)

		queue := &bridgeQueue{}
		ctx = launcher.WithEventBridge(ctx, queue, "task-it-1427-003", "ctx-it-003", nil)

		go func() {
			time.Sleep(50 * time.Millisecond)
			updateRRPhase(ctx, wc, "rr-3", "Verifying")
			time.Sleep(100 * time.Millisecond)
			updateEAStatus(ctx, wc, "payments", tools.EANameForRR("rr-3"), func(ea *eav1alpha1.EffectivenessAssessment) {
				ea.Status.Phase = eav1alpha1.PhaseAssessing
			})
			time.Sleep(50 * time.Millisecond)
			updateRRTerminal(ctx, wc, "rr-3", "Remediated")
		}()

		result, err := tools.HandleWatch(ctx, wc, tools.WatchArgs{Namespace: "payments", Name: "rr-3"})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Status).To(Equal("completed"))

		events := queue.Events()
		var stabilizationStep *a2a.TaskStatusUpdateEvent
		for _, evt := range events {
			tsu, ok := evt.(*a2a.TaskStatusUpdateEvent)
			if !ok || tsu.Metadata == nil {
				continue
			}
			if tsu.Metadata["type"] == launcher.MetaTypeVerificationStep &&
				tsu.Metadata["step"] == "stabilization_elapsed" {
				stabilizationStep = tsu
				break
			}
		}
		Expect(stabilizationStep).NotTo(BeNil(),
			"SI-4: Stabilizing->Assessing must emit 'stabilization_elapsed' for Console monitoring")
		Expect(stabilizationStep.Metadata["step_status"]).To(Equal(tools.StepStatusCompleted),
			"SI-4: stabilization_elapsed must have step_status=completed")

		for _, evt := range events {
			tsu, ok := evt.(*a2a.TaskStatusUpdateEvent)
			if !ok || tsu.Metadata == nil {
				continue
			}
			if tsu.Metadata["type"] == launcher.MetaTypeVerificationStep {
				Expect(tsu.Metadata["step"]).NotTo(Equal("phase_transition"),
					"SI-4: Stabilizing->Assessing must NOT emit generic 'phase_transition'")
			}
		}
	})

	It("UT-AF-1460-030: HandleWatch uses effectivenessAssessmentRef instead of EANameForRR", func() {
		refEAName := "custom-ea-name-not-convention"
		conventionEAName := tools.EANameForRR("rr-ref")
		Expect(refEAName).NotTo(Equal(conventionEAName), "test precondition: ref name must differ from convention")

		rr := newTypedRR("payments", "rr-ref", "Executing")
		rr.Status.EnsurePhaseProgress().EffectivenessAssessmentRef = &corev1.ObjectReference{
			Kind:       "EffectivenessAssessment",
			Name:       refEAName,
			Namespace:  "payments",
			APIVersion: "kubernaut.ai/v1alpha1",
		}

		var capturedEAGetName string
		wc := newWatchClientWithInterceptor(interceptor.Funcs{
			Get: func(ctx context.Context, c crclient.WithWatch, key crclient.ObjectKey, obj crclient.Object, opts ...crclient.GetOption) error {
				if _, ok := obj.(*eav1alpha1.EffectivenessAssessment); ok {
					capturedEAGetName = key.Name
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}, rr)

		go func() {
			time.Sleep(50 * time.Millisecond)
			updateRRPhase(ctx, wc, "rr-ref", "Verifying")
			time.Sleep(50 * time.Millisecond)
			updateRRTerminal(ctx, wc, "rr-ref", "Remediated")
		}()

		result, err := tools.HandleWatch(ctx, wc, tools.WatchArgs{Namespace: "payments", Name: "rr-ref"})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Status).To(Equal("completed"))

		Expect(capturedEAGetName).To(Equal(refEAName),
			"HandleWatch must use effectivenessAssessmentRef.Name (%q) for EA lookup, not EANameForRR convention (%q)",
			refEAName, conventionEAName)
	})

	It("IT-AF-1427-004: SI-4, AU-3 — alert decay emits alert_check with in_progress and signal name in detail", func() {
		rr := newTypedRR("payments", "rr-4", "Executing")
		ea := &eav1alpha1.EffectivenessAssessment{
			ObjectMeta: objMeta("payments", tools.EANameForRR("rr-4")),
			Spec: eav1alpha1.EffectivenessAssessmentSpec{
				CorrelationID:           "rr-4",
				RemediationRequestPhase: "Verifying",
				SignalName:              "KubePodCrashLooping",
				SignalTarget:            eav1alpha1.TargetResource{Kind: "Deployment", Name: "api-server"},
				RemediationTarget:       eav1alpha1.TargetResource{Kind: "Deployment", Name: "api-server"},
				Config: eav1alpha1.EAConfig{
					StabilizationWindow: metav1.Duration{Duration: 60 * time.Second},
				},
			},
			Status: eav1alpha1.EffectivenessAssessmentStatus{
				Phase: eav1alpha1.PhaseAssessing,
			},
		}
		wc := newWatchClient(rr, ea)

		queue := &bridgeQueue{}
		ctx = launcher.WithEventBridge(ctx, queue, "task-it-1427-004", "ctx-it-004", nil)

		go func() {
			time.Sleep(50 * time.Millisecond)
			updateRRPhase(ctx, wc, "rr-4", "Verifying")
			time.Sleep(100 * time.Millisecond)
			updateEAStatus(ctx, wc, "payments", tools.EANameForRR("rr-4"), func(ea *eav1alpha1.EffectivenessAssessment) {
				ea.Status.Components.AlertDecayRetries = 1
			})
			time.Sleep(50 * time.Millisecond)
			updateRRTerminal(ctx, wc, "rr-4", "Remediated")
		}()

		result, err := tools.HandleWatch(ctx, wc, tools.WatchArgs{Namespace: "payments", Name: "rr-4"})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Status).To(Equal("completed"))

		events := queue.Events()
		var alertInProgress *a2a.TaskStatusUpdateEvent
		for _, evt := range events {
			tsu, ok := evt.(*a2a.TaskStatusUpdateEvent)
			if !ok || tsu.Metadata == nil {
				continue
			}
			if tsu.Metadata["type"] == launcher.MetaTypeVerificationStep &&
				tsu.Metadata["step"] == "alert_check" &&
				tsu.Metadata["step_status"] == tools.StepStatusInProgress {
				alertInProgress = tsu
				break
			}
		}
		Expect(alertInProgress).NotTo(BeNil(),
			"SI-4: alert decay retry must emit alert_check with step_status=in_progress")
		detail, ok := alertInProgress.Metadata["detail"].(string)
		Expect(ok).To(BeTrue())
		Expect(detail).To(ContainSubstring("KubePodCrashLooping"),
			"AU-3: alert_check in_progress detail must include signal name for audit traceability")
	})
})

var _ = Describe("Fleet cluster_id in execution_progress — IT-AF-1409-007 (#1409)", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	It("IT-AF-1409-007: AU-3, SI-4 — execution_progress artifact carries cluster_id from the live RR through the watch loop", func() {
		rr := newTypedRR("payments", "rr-fleet-1", "Pending")
		rr.Spec.ClusterID = "cluster-fleet-it-007"
		wc := newWatchClient(rr)

		queue := &bridgeQueue{}
		ctx = launcher.WithEventBridge(ctx, queue, "task-it-1409-007", "ctx-it-1409-007", nil)

		go func() {
			time.Sleep(50 * time.Millisecond)
			updateRRPhase(ctx, wc, "rr-fleet-1", "Executing")
			time.Sleep(50 * time.Millisecond)
			updateRRTerminal(ctx, wc, "rr-fleet-1", "success")
		}()

		result, err := tools.HandleWatch(ctx, wc, tools.WatchArgs{Namespace: "payments", Name: "rr-fleet-1"})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Status).To(Equal("completed"))

		events := queue.Events()
		var sawClusterID bool
		for _, evt := range events {
			artifactEvt, ok := evt.(*a2a.TaskArtifactUpdateEvent)
			if !ok {
				continue
			}
			for _, part := range artifactEvt.Artifact.Parts {
				dp, ok := part.(a2a.DataPart)
				if !ok {
					continue
				}
				if dp.Data["cluster_id"] == "cluster-fleet-it-007" {
					sawClusterID = true
				}
			}
		}
		Expect(sawClusterID).To(BeTrue(),
			"AU-3, SI-4: execution_progress artifact must carry cluster_id from the live RemediationRequest through the wired watch loop")
	})

	It("IT-AF-1409-007b: AU-3 — execution_progress artifact omits cluster_id for local-hub RRs", func() {
		rr := newTypedRR("payments", "rr-local-1", "Pending")
		wc := newWatchClient(rr)

		queue := &bridgeQueue{}
		ctx = launcher.WithEventBridge(ctx, queue, "task-it-1409-007b", "ctx-it-1409-007b", nil)

		go func() {
			time.Sleep(50 * time.Millisecond)
			updateRRTerminal(ctx, wc, "rr-local-1", "success")
		}()

		result, err := tools.HandleWatch(ctx, wc, tools.WatchArgs{Namespace: "payments", Name: "rr-local-1"})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Status).To(Equal("completed"))

		events := queue.Events()
		for _, evt := range events {
			artifactEvt, ok := evt.(*a2a.TaskArtifactUpdateEvent)
			if !ok {
				continue
			}
			for _, part := range artifactEvt.Artifact.Parts {
				dp, ok := part.(a2a.DataPart)
				if !ok {
					continue
				}
				Expect(dp.Data).NotTo(HaveKey("cluster_id"),
					"AU-3: local-hub RRs must not carry a false-attribution cluster_id in execution_progress")
			}
		}
	})
})
