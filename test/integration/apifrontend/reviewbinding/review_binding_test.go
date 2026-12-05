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

package reviewbinding_test

import (
	"context"
	"errors"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"

	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/tools"
	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"
)

const reviewBindingNamespace = "default"

// reviewBindingRequiredBy is resolved once per process so fixtures built at
// different instants still produce byte-identical spec content, without a
// hard-coded date that would silently turn the fixture into an expired request.
var reviewBindingRequiredBy = time.Now().Add(15 * time.Minute).Truncate(time.Second)

// reviewBoundApprovalRAR builds a CRD-valid approval request for the
// reviewed-content binding scenarios (#2760, DD-AF-018).
func reviewBoundApprovalRAR(name, reason string) *remediationv1.RemediationApprovalRequest {
	GinkgoHelper()
	parameters, evidence, err := sharedtypes.DecodeTypedParameterMap([]byte(`{"P":2.0}`))
	Expect(err).NotTo(HaveOccurred())
	return &remediationv1.RemediationApprovalRequest{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: reviewBindingNamespace},
		Spec: remediationv1.RemediationApprovalRequestSpec{
			RemediationRequestRef: corev1.ObjectReference{Name: "rr-2760", Namespace: reviewBindingNamespace},
			AIAnalysisRef:         remediationv1.ObjectRef{Name: "aia-2760"},
			Confidence:            0.7, ConfidenceLevel: "medium",
			Reason:               reason,
			InvestigationSummary: "reviewed investigation",
			WhyApprovalRequired:  "production change",
			RecommendedWorkflow:  remediationv1.RecommendedWorkflowSummary{WorkflowID: "wf-2760", Version: "1.0.0", ExecutionBundle: "example.test/workflow:v1", Rationale: "review"},
			RecommendedActions:   []remediationv1.ApprovalRecommendedAction{{Action: "restart", Rationale: "unhealthy"}},
			// Pinned so a recreated fixture has a byte-identical spec and
			// IT-AF-2760-002 isolates the instance-identity (UID) guard.
			RequiredBy:        metav1.NewTime(reviewBindingRequiredBy),
			Parameters:        parameters,
			ParameterEvidence: evidence,
			TargetContext:     &remediationv1.ApprovalTargetContext{SignalTarget: remediationv1.ResourceIdentifier{Kind: "Pod", Name: "pod"}},
		},
	}
}

var _ = Describe("RAR reviewed-content binding (#2760)", func() {
	It("IT-AF-2760-001: BR-ORCH-025/026 a reviewed token commits the decision on a real API server", func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		c := startReviewBindingEnvironment()

		rar := reviewBoundApprovalRAR("rar-2760-binding", "reviewed change")
		Expect(c.Create(ctx, rar)).To(Succeed())
		DeferCleanup(func() { Expect(crclient.IgnoreNotFound(c.Delete(context.Background(), rar))).To(Succeed()) })

		read, err := tools.HandleGetApprovalRequest(ctx, c, tools.GetApprovalRequestArgs{Namespace: reviewBindingNamespace, Name: rar.Name})
		Expect(err).NotTo(HaveOccurred())
		Expect(read.ReviewToken).NotTo(BeEmpty())

		result, err := tools.HandleApprove(ctx, c, tools.ApproveArgs{
			Namespace: reviewBindingNamespace, RARName: rar.Name, Decision: "Approved",
			Reason: "reviewed the memory increase", ReviewToken: read.ReviewToken,
		}, "operator@example.com")
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Status).To(Equal("Approved")) // BR-ORCH-026

		persisted := &remediationv1.RemediationApprovalRequest{}
		Expect(c.Get(ctx, crclient.ObjectKeyFromObject(rar), persisted)).To(Succeed())
		Expect(persisted.Status.Decision).To(Equal(remediationv1.ApprovalDecisionApproved))
		Expect(persisted.Status.DecidedBy).To(Equal("operator@example.com")) // BR-AUTH-001
	})

	It("IT-AF-2760-002: SI-7, ASVS 5.0 2.3.1 a delete/recreate between review and decision is refused", func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		c := startReviewBindingEnvironment()
		const rarName = "rar-2760-recreated"

		reviewed := reviewBoundApprovalRAR(rarName, "reviewed change")
		Expect(c.Create(ctx, reviewed)).To(Succeed())
		read, err := tools.HandleGetApprovalRequest(ctx, c, tools.GetApprovalRequestArgs{Namespace: reviewBindingNamespace, Name: rarName})
		Expect(err).NotTo(HaveOccurred())
		reviewedUID := reviewed.UID
		Expect(reviewedUID).NotTo(BeEmpty())

		Expect(c.Delete(ctx, reviewed)).To(Succeed())
		Eventually(func(g Gomega) {
			gone := &remediationv1.RemediationApprovalRequest{}
			g.Expect(apierrors.IsNotFound(c.Get(ctx, crclient.ObjectKeyFromObject(reviewed), gone))).To(BeTrue())
		}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

		// Same name and byte-identical spec: only the instance identity (UID)
		// differs, so this spec proves the delete/recreate guard alone.
		replacement := reviewBoundApprovalRAR(rarName, "reviewed change")
		Expect(c.Create(ctx, replacement)).To(Succeed())
		DeferCleanup(func() { Expect(crclient.IgnoreNotFound(c.Delete(context.Background(), replacement))).To(Succeed()) })
		Expect(replacement.UID).NotTo(Equal(reviewedUID), "recreate must produce a new instance identity")
		Expect(replacement.Spec).To(Equal(reviewed.Spec), "the replacement must carry byte-identical reviewed content")

		_, err = tools.HandleApprove(ctx, c, tools.ApproveArgs{
			Namespace: reviewBindingNamespace, RARName: rarName, Decision: "Approved",
			Reason: "reviewed the memory increase", ReviewToken: read.ReviewToken,
		}, "operator@example.com")
		Expect(errors.Is(err, tools.ErrStaleReview)).To(BeTrue(), "expected a stale-review denial, got %v", err)

		pending := &remediationv1.RemediationApprovalRequest{}
		Expect(c.Get(ctx, crclient.ObjectKeyFromObject(replacement), pending)).To(Succeed())
		Expect(pending.Status.Decision).To(Equal(remediationv1.ApprovalDecisionPending))
		Expect(pending.Status.DecidedBy).To(BeEmpty())

		freshRead, err := tools.HandleGetApprovalRequest(ctx, c, tools.GetApprovalRequestArgs{Namespace: reviewBindingNamespace, Name: rarName})
		Expect(err).NotTo(HaveOccurred())
		Expect(freshRead.ReviewToken).NotTo(Equal(read.ReviewToken))

		_, err = tools.HandleApprove(ctx, c, tools.ApproveArgs{
			Namespace: reviewBindingNamespace, RARName: rarName, Decision: "Approved",
			Reason: "reviewed the replacement", ReviewToken: freshRead.ReviewToken,
		}, "operator@example.com")
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Get(ctx, crclient.ObjectKeyFromObject(replacement), pending)).To(Succeed())
		Expect(pending.Status.Decision).To(Equal(remediationv1.ApprovalDecisionApproved))
	})
})
