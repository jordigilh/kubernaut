/*
Copyright 2026 Jordi Gil.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package tools_test

import (
	"context"
	"errors"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"

	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/tools"
	"github.com/jordigilh/kubernaut/pkg/remediationapprovalrequest"
)

// reviewBindableRAR is a complete, reviewable RAR fixture whose instance
// identity is explicit: the delete/recreate binding is meaningless without a
// UID the fake client preserves (WithObjects preserves it; Create does not).
func reviewBindableRAR(uid types.UID, reason string) *remediationv1.RemediationApprovalRequest {
	return &remediationv1.RemediationApprovalRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "rar-binding", Namespace: "payments", UID: uid},
		Spec: remediationv1.RemediationApprovalRequestSpec{
			RemediationRequestRef: corev1.ObjectReference{Name: "rr-1", Namespace: "payments"},
			AIAnalysisRef:         remediationv1.ObjectRef{Name: "aia-1"},
			Confidence:            0.7,
			ConfidenceLevel:       "medium",
			Reason:                reason,
			InvestigationSummary:  "memory pressure",
			WhyApprovalRequired:   "production namespace",
			RecommendedWorkflow:   remediationv1.RecommendedWorkflowSummary{WorkflowID: "wf-1", Version: "1.0.0"},
			RecommendedActions:    []remediationv1.ApprovalRecommendedAction{{Action: "increase memory", Rationale: "OOMKilled"}},
		},
	}
}

func reviewTokenFor(rar *remediationv1.RemediationApprovalRequest) string {
	GinkgoHelper()
	token, err := remediationapprovalrequest.ReviewToken(rar)
	Expect(err).NotTo(HaveOccurred())
	return token
}

func expectPending(tc crclient.Client, key crclient.ObjectKey) {
	GinkgoHelper()
	persisted := &remediationv1.RemediationApprovalRequest{}
	Expect(tc.Get(context.Background(), key, persisted)).To(Succeed())
	Expect(persisted.Status.Decision).To(Equal(remediationv1.ApprovalDecisionPending))
	Expect(persisted.Status.DecidedBy).To(BeEmpty())
}

func expectStaleReviewDenial(err error) {
	GinkgoHelper()
	var denied *tools.ApprovalDecisionDeniedError
	Expect(errors.As(err, &denied)).To(BeTrue(), "expected a denial audit context, got %T: %v", err, err)
	Expect(errors.Is(denied, tools.ErrStaleReview)).To(BeTrue(), "expected stale review, got: %v", denied.Err)
	Expect(denied.Audit).NotTo(BeNil())
	Expect(denied.Audit.CorrelationID).To(Equal("rr-1"))
}

const approvalReviewBindingActor = "alice"

var _ = Describe("kubernaut_approve reviewed-content binding", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	It("UT-AF-2760-010: BR-ORCH-026, SI-10 denies a decision without a review token and writes nothing", func() {
		rar := reviewBindableRAR("uid-a", "apply reviewed change")
		tc := newTypedFakeClientWithStatus(rar)

		_, err := tools.HandleApprove(ctx, tc, tools.ApproveArgs{
			Namespace: "payments", RARName: rar.Name, Decision: "Approved", Reason: "looks good",
		}, approvalReviewBindingActor)

		Expect(errors.Is(err, tools.ErrInvalidInput)).To(BeTrue(), "expected invalid input, got %v", err)
		Expect(err.Error()).To(ContainSubstring("review_token"))
		var denied *tools.ApprovalDecisionDeniedError
		Expect(errors.As(err, &denied)).To(BeTrue(), "missing token must be an auditable denial, got %T", err)
		Expect(denied.Audit).NotTo(BeNil())
		Expect(denied.Audit.CorrelationID).To(Equal("rr-1"))
		expectPending(tc, crclient.ObjectKeyFromObject(rar))
	})

	It("UT-AF-2760-011: SI-10, ASVS 5.0 2.2.1 denies a malformed review token and writes nothing", func() {
		rar := reviewBindableRAR("uid-a", "apply reviewed change")
		tc := newTypedFakeClientWithStatus(rar)

		_, err := tools.HandleApprove(ctx, tc, tools.ApproveArgs{
			Namespace: "payments", RARName: rar.Name, Decision: "Approved", ReviewToken: "v1:" + strings.Repeat("z", 64),
		}, approvalReviewBindingActor)

		Expect(errors.Is(err, tools.ErrInvalidInput)).To(BeTrue(), "expected invalid input, got %v", err)
		var denied *tools.ApprovalDecisionDeniedError
		Expect(errors.As(err, &denied)).To(BeTrue(), "malformed token must be an auditable denial, got %T", err)
		Expect(denied.Audit).NotTo(BeNil())
		Expect(denied.Audit.CorrelationID).To(Equal("rr-1"))
		expectPending(tc, crclient.ObjectKeyFromObject(rar))
	})

	It("UT-AF-2760-012: BR-ORCH-026, SI-7 refuses a token issued for a replaced instance with the same name", func() {
		reviewed := reviewBindableRAR("uid-original", "reviewed change")
		reviewedToken := reviewTokenFor(reviewed)
		replacement := reviewBindableRAR("uid-replacement", "unreviewed change")
		tc := newTypedFakeClientWithStatus(replacement)

		_, err := tools.HandleApprove(ctx, tc, tools.ApproveArgs{
			Namespace: "payments", RARName: replacement.Name, Decision: "Approved",
			Reason: "looks good", ReviewToken: reviewedToken,
		}, approvalReviewBindingActor)

		expectStaleReviewDenial(err)
		expectPending(tc, crclient.ObjectKeyFromObject(replacement))
	})

	It("UT-AF-2760-013: SI-7 refuses a token issued for different reviewed content on the same instance", func() {
		reviewed := reviewBindableRAR("uid-a", "reviewed change")
		reviewedToken := reviewTokenFor(reviewed)
		changed := reviewed.DeepCopy()
		changed.Spec.Reason = "content swapped after review"
		tc := newTypedFakeClientWithStatus(changed)

		_, err := tools.HandleApprove(ctx, tc, tools.ApproveArgs{
			Namespace: "payments", RARName: changed.Name, Decision: "Approved", ReviewToken: reviewedToken,
		}, approvalReviewBindingActor)

		expectStaleReviewDenial(err)
		expectPending(tc, crclient.ObjectKeyFromObject(changed))
	})

	It("UT-AF-2760-014: BR-ORCH-026, BR-AUTH-001 commits the reviewed decision with server attribution", func() {
		rar := reviewBindableRAR("uid-a", "reviewed change")
		tc := newTypedFakeClientWithStatus(rar)

		result, err := tools.HandleApprove(ctx, tc, tools.ApproveArgs{
			Namespace: "payments", RARName: rar.Name, Decision: "Approved",
			Reason: "reviewed the memory increase", ReviewToken: reviewTokenFor(rar),
		}, approvalReviewBindingActor)

		Expect(err).NotTo(HaveOccurred())
		Expect(result.Status).To(Equal("Approved"))
		persisted := &remediationv1.RemediationApprovalRequest{}
		Expect(tc.Get(ctx, crclient.ObjectKeyFromObject(rar), persisted)).To(Succeed())
		Expect(persisted.Status.Decision).To(Equal(remediationv1.ApprovalDecisionApproved))
		Expect(persisted.Status.DecidedBy).To(Equal(approvalReviewBindingActor))
		Expect(persisted.Status.DecisionMessage).To(Equal("reviewed the memory increase"))
		Expect(result.Audit).NotTo(BeNil())
		Expect(result.Audit.CorrelationID).To(Equal("rr-1"))
	})

	It("UT-AF-2760-015: BR-AUTH-001 keeps same-instance replay idempotent", func() {
		rar := reviewBindableRAR("uid-a", "reviewed change")
		tc := newTypedFakeClientWithStatus(rar)
		args := tools.ApproveArgs{
			Namespace: "payments", RARName: rar.Name, Decision: "Approved",
			Reason: "reviewed", ReviewToken: reviewTokenFor(rar),
		}

		_, err := tools.HandleApprove(ctx, tc, args, approvalReviewBindingActor)
		Expect(err).NotTo(HaveOccurred())
		result, err := tools.HandleApprove(ctx, tc, args, approvalReviewBindingActor)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Status).To(Equal("Approved"))
	})

	It("UT-AF-2760-016: ASVS 5.0 2.3.1 does not let a replaced instance fake a replay success", func() {
		reviewed := reviewBindableRAR("uid-original", "reviewed change")
		reviewedToken := reviewTokenFor(reviewed)
		replacement := reviewBindableRAR("uid-replacement", "reviewed change")
		replacement.Status.Decision = remediationv1.ApprovalDecisionApproved
		replacement.Status.DecidedBy = approvalReviewBindingActor
		replacement.Status.DecisionMessage = "reviewed"
		tc := newTypedFakeClientWithStatus(replacement)

		_, err := tools.HandleApprove(ctx, tc, tools.ApproveArgs{
			Namespace: "payments", RARName: replacement.Name, Decision: "Approved",
			Reason: "reviewed", ReviewToken: reviewedToken,
		}, approvalReviewBindingActor)

		expectStaleReviewDenial(err)
	})

	It("UT-AF-2760-017: a status change between review and decision does not invalidate the review", func() {
		rar := reviewBindableRAR("uid-a", "reviewed change")
		token := reviewTokenFor(rar)
		observed := rar.DeepCopy()
		observed.Status.TimeRemaining = "14m"
		observed.Status.Expired = false
		tc := newTypedFakeClientWithStatus(observed)

		_, err := tools.HandleApprove(ctx, tc, tools.ApproveArgs{
			Namespace: "payments", RARName: rar.Name, Decision: "Rejected",
			Reason: "risk too high", ReviewToken: token,
		}, approvalReviewBindingActor)

		Expect(err).NotTo(HaveOccurred())
		persisted := &remediationv1.RemediationApprovalRequest{}
		Expect(tc.Get(ctx, crclient.ObjectKeyFromObject(rar), persisted)).To(Succeed())
		Expect(persisted.Status.Decision).To(Equal(remediationv1.ApprovalDecisionRejected))
	})

	It("UT-AF-2760-020: BR-ORCH-025 the review read exposes the token for exactly that instance", func() {
		rar := reviewBindableRAR("uid-a", "reviewed change")
		tc := newTypedFakeClientWithStatus(rar)

		result, err := tools.HandleGetApprovalRequest(ctx, tc, tools.GetApprovalRequestArgs{Namespace: "payments", Name: rar.Name})
		Expect(err).NotTo(HaveOccurred())
		Expect(remediationapprovalrequest.IsWellFormedReviewToken(result.ReviewToken)).To(BeTrue())
		Expect(result.ReviewToken).To(Equal(reviewTokenFor(rar)))
		Expect(remediationapprovalrequest.VerifyReviewToken(rar, result.ReviewToken)).To(Succeed())

		replacement := reviewBindableRAR("uid-replacement", "reviewed change")
		replacementTC := newTypedFakeClientWithStatus(replacement)
		replacementResult, err := tools.HandleGetApprovalRequest(ctx, replacementTC, tools.GetApprovalRequestArgs{Namespace: "payments", Name: replacement.Name})
		Expect(err).NotTo(HaveOccurred())
		Expect(replacementResult.ReviewToken).NotTo(Equal(result.ReviewToken))
	})
})
