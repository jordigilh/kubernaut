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

package remediationapprovalrequest_test

import (
	"errors"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/remediationapprovalrequest"
	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"
)

// reviewBindingRAR builds the reviewed instance. Parameter insertion order is
// driven by the caller so determinism of the derived token is observable.
func reviewBindingRAR(uid types.UID, parameterOrder []string) *remediationv1.RemediationApprovalRequest {
	parameters := sharedtypes.TypedParameterMap{}
	for _, name := range parameterOrder {
		value := name + "-value"
		parameters[name] = sharedtypes.TypedParameterValue{Kind: "string", StringValue: &value}
	}
	return &remediationv1.RemediationApprovalRequest{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "rar-review-binding",
			Namespace: "payments",
			UID:       uid,
		},
		Spec: remediationv1.RemediationApprovalRequestSpec{
			RemediationRequestRef: corev1.ObjectReference{Name: "rr-1", Namespace: "payments"},
			AIAnalysisRef:         remediationv1.ObjectRef{Name: "aia-1"},
			Confidence:            0.72,
			ConfidenceLevel:       "medium",
			Reason:                "production change",
			InvestigationSummary:  "memory pressure on checkout-api",
			WhyApprovalRequired:   "production namespace",
			RecommendedWorkflow:   remediationv1.RecommendedWorkflowSummary{WorkflowID: "wf-1", Version: "1.0.0"},
			RecommendedActions:    []remediationv1.ApprovalRecommendedAction{{Action: "increase memory", Rationale: "OOMKilled"}},
			Parameters:            parameters,
			RequiredBy:            metav1.NewTime(time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)),
		},
	}
}

var _ = Describe("RAR reviewed-content binding", func() {
	Describe("UT-RAR-2760-001: deterministic token for the reviewed instance", func() {
		It("derives the same token regardless of parameter map insertion order", func() {
			first := reviewBindingRAR("uid-instance-a", []string{"A", "B", "C"})
			second := reviewBindingRAR("uid-instance-a", []string{"C", "B", "A"})

			firstToken, err := remediationapprovalrequest.ReviewToken(first)
			Expect(err).NotTo(HaveOccurred())
			secondToken, err := remediationapprovalrequest.ReviewToken(second)
			Expect(err).NotTo(HaveOccurred())

			Expect(firstToken).To(Equal(secondToken))
			Expect(remediationapprovalrequest.IsWellFormedReviewToken(firstToken)).To(BeTrue())
			Expect(remediationapprovalrequest.VerifyReviewToken(second, firstToken)).To(Succeed())
		})
	})

	Describe("UT-RAR-2760-002: instance identity binds the token", func() {
		It("rejects a token issued for the same name and spec but a different UID", func() {
			reviewed := reviewBindingRAR("uid-original", []string{"A", "B"})
			replacement := reviewBindingRAR("uid-replacement", []string{"A", "B"})

			reviewedToken, err := remediationapprovalrequest.ReviewToken(reviewed)
			Expect(err).NotTo(HaveOccurred())
			replacementToken, err := remediationapprovalrequest.ReviewToken(replacement)
			Expect(err).NotTo(HaveOccurred())

			Expect(replacementToken).NotTo(Equal(reviewedToken))
			err = remediationapprovalrequest.VerifyReviewToken(replacement, reviewedToken)
			Expect(err).To(MatchError(remediationapprovalrequest.ErrStaleReview))
		})
	})

	Describe("UT-RAR-2760-003: reviewed content binds the token", func() {
		It("rejects a token issued for different spec content on the same instance", func() {
			reviewed := reviewBindingRAR("uid-instance-a", []string{"A", "B"})
			mutated := reviewed.DeepCopy()
			mutated.Spec.Reason = "different reason"

			reviewedToken, err := remediationapprovalrequest.ReviewToken(reviewed)
			Expect(err).NotTo(HaveOccurred())
			mutatedToken, err := remediationapprovalrequest.ReviewToken(mutated)
			Expect(err).NotTo(HaveOccurred())

			Expect(mutatedToken).NotTo(Equal(reviewedToken))
			Expect(remediationapprovalrequest.VerifyReviewToken(mutated, reviewedToken)).
				To(MatchError(remediationapprovalrequest.ErrStaleReview))
		})
	})

	Describe("UT-RAR-2760-004: status is not reviewed content", func() {
		It("keeps the token stable across status updates", func() {
			reviewed := reviewBindingRAR("uid-instance-a", []string{"A"})
			token, err := remediationapprovalrequest.ReviewToken(reviewed)
			Expect(err).NotTo(HaveOccurred())

			decided := reviewed.DeepCopy()
			decided.Status.Decision = remediationv1.ApprovalDecisionApproved
			decided.Status.DecidedBy = "operator"
			decided.Status.TimeRemaining = "5m"
			decided.Status.Expired = true

			decidedToken, err := remediationapprovalrequest.ReviewToken(decided)
			Expect(err).NotTo(HaveOccurred())
			Expect(decidedToken).To(Equal(token))
			Expect(remediationapprovalrequest.VerifyReviewToken(decided, token)).To(Succeed())
		})
	})

	Describe("UT-RAR-2760-005: malformed tokens fail closed", func() {
		It("treats a nil approval request as stale rather than an internal panic", func() {
			_, err := remediationapprovalrequest.ReviewToken(nil)
			Expect(errors.Is(err, remediationapprovalrequest.ErrStaleReview)).To(BeTrue())
			Expect(remediationapprovalrequest.VerifyReviewToken(nil, "v1:"+strings.Repeat("a", 64))).
				To(MatchError(remediationapprovalrequest.ErrStaleReview))
		})

		DescribeTable("rejects token shapes that are not the derived contract",
			func(token string) {
				Expect(remediationapprovalrequest.IsWellFormedReviewToken(token)).To(BeFalse())
				err := remediationapprovalrequest.VerifyReviewToken(reviewBindingRAR("uid-instance-a", nil), token)
				Expect(err).To(HaveOccurred())
				Expect(errors.Is(err, remediationapprovalrequest.ErrStaleReview)).To(BeTrue())
				if token != "" {
					Expect(err.Error()).NotTo(ContainSubstring(token), "malformed input must not be echoed verbatim")
				}
			},
			Entry("empty", ""),
			Entry("wrong version prefix", "v2:"+strings.Repeat("a", 64)),
			Entry("missing digest", "v1:"),
			Entry("short digest", "v1:abcd"),
			Entry("non-hex digest", "v1:"+strings.Repeat("z", 64)),
			Entry("uppercase hex digest", "v1:"+strings.Repeat("A", 64)),
			Entry("trailing content", "v1:"+strings.Repeat("a", 64)+"\n"),
			Entry("unrelated text", "approve-this"),
		)
	})
})
