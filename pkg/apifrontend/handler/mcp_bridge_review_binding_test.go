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

package handler_test

import (
	"context"
	"net/http"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"

	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/handler"
)

// reviewBoundRAR is a reviewable instance whose identity and content the
// reviewed-content binding can actually distinguish (#2760, DD-AF-018).
func reviewBoundRAR(name string, uid string, reason string) *remediationv1.RemediationApprovalRequest {
	return &remediationv1.RemediationApprovalRequest{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID(uid)},
		Spec: remediationv1.RemediationApprovalRequestSpec{
			RemediationRequestRef: corev1.ObjectReference{Name: "rr-2760"},
			AIAnalysisRef:         remediationv1.ObjectRef{Name: "aia-2760"},
			Confidence:            0.7,
			ConfidenceLevel:       "medium",
			Reason:                reason,
			InvestigationSummary:  "reviewed investigation",
			WhyApprovalRequired:   "production change",
			RecommendedWorkflow:   remediationv1.RecommendedWorkflowSummary{WorkflowID: "wf-2760", Version: "1.0.0"},
			RecommendedActions:    []remediationv1.ApprovalRecommendedAction{{Action: "restart", Rationale: "unhealthy"}},
		},
	}
}

func newReviewBindingHandler(rar *remediationv1.RemediationApprovalRequest) (httpHandler http.Handler, auditor *fakeAuditor, typedClient crclient.WithWatch) {
	GinkgoHelper()
	auditor = &fakeAuditor{}
	typedClient = newBridgeTypedClient(rar)
	cfg := handler.MCPConfig{
		ServerName:    "kubernaut-apifrontend",
		ServerVersion: "test",
		Enabled:       true,
		Bridge: &handler.MCPBridgeConfig{
			K8sClient:          newFakeDynamicClient(),
			TypedClient:        typedClient,
			Namespace:          "default",
			Authorizer:         &allowAllAuthorizer{},
			Auditor:            auditor,
			ToolTimeout:        5 * time.Second,
			MaxConcurrentTools: 5,
		},
	}
	h, err := handler.NewMCPHandler(cfg)
	Expect(err).NotTo(HaveOccurred())
	return h, auditor, typedClient
}

var _ = Describe("MCP wire contract: RAR reviewed-content binding (#2760)", func() {
	reviewer := &auth.UserIdentity{Username: "reviewer-2760", Groups: []string{"sre"}, Issuer: "test"}

	It("IT-AF-2760-003: ASVS 5.0 2.2.2 the wire requires review_token and accepts a valid one", func() {
		rar := reviewBoundRAR("rar-wire-2760", "uid-wire-2760", "reviewed change")
		h, _, typedClient := newReviewBindingHandler(rar)
		sessionID := mcpInitialize(h, reviewer)

		_, missing := mcpCallTool(h, sessionID, kubernautApprove, map[string]any{
			"rar_name": rar.Name, "decision": "Approved",
		}, reviewer)
		Expect(isErrorResult(missing)).To(BeTrue())
		Expect(missing).To(ContainSubstring("review_token"))
		persisted := &remediationv1.RemediationApprovalRequest{}
		Expect(typedClient.Get(context.Background(), crclient.ObjectKeyFromObject(rar), persisted)).To(Succeed())
		Expect(persisted.Status.Decision).To(Equal(remediationv1.ApprovalDecisionPending))

		_, accepted := mcpCallTool(h, sessionID, kubernautApprove, map[string]any{
			"rar_name": rar.Name, "decision": "Approved", "reason": "reviewed",
			"review_token": bridgeReviewToken(rar),
		}, reviewer)
		Expect(isErrorResult(accepted)).To(BeFalse(), "valid review token must decide: %s", accepted)
		Expect(typedClient.Get(context.Background(), crclient.ObjectKeyFromObject(rar), persisted)).To(Succeed())
		Expect(persisted.Status.Decision).To(Equal(remediationv1.ApprovalDecisionApproved))
		Expect(persisted.Status.DecidedBy).To(Equal("reviewer-2760"))
	})

	It("IT-AF-2760-004: AU-3, CC7.2 a stale review is a correlated denial and writes nothing", func() {
		reviewed := reviewBoundRAR("rar-wire-2760", "uid-original-2760", "reviewed change")
		reviewedToken := bridgeReviewToken(reviewed)
		replacement := reviewBoundRAR("rar-wire-2760", "uid-replacement-2760", "unreviewed change")
		h, auditor, typedClient := newReviewBindingHandler(replacement)
		sessionID := mcpInitialize(h, reviewer)
		auditor.Reset()

		_, body := mcpCallTool(h, sessionID, kubernautApprove, map[string]any{
			"rar_name": replacement.Name, "decision": "Approved", "review_token": reviewedToken,
		}, reviewer)

		Expect(isErrorResult(body)).To(BeTrue())
		Expect(strings.ToLower(extractTextContent(body))).To(ContainSubstring("reviewed content is stale"))

		var denial *audit.Event
		for _, event := range auditor.Events() {
			if event.Type == audit.EventToolExecuted && event.Detail["tool_name"] == kubernautApprove {
				denial = event
				break
			}
		}
		Expect(denial).NotTo(BeNil(), "stale review must be observable in audit")
		Expect(denial.CorrelationID).To(Equal("rr-2760"))
		Expect(denial.UserID).To(Equal("reviewer-2760"))
		Expect(denial.Detail).To(HaveKeyWithValue("tool_outcome", "denied"))
		Expect(denial.Detail).To(HaveKeyWithValue("error_code", "stale_review"))

		persisted := &remediationv1.RemediationApprovalRequest{}
		Expect(typedClient.Get(context.Background(), crclient.ObjectKeyFromObject(replacement), persisted)).To(Succeed())
		Expect(persisted.Status.Decision).To(Equal(remediationv1.ApprovalDecisionPending))
		Expect(persisted.Status.DecidedBy).To(BeEmpty())
	})
})
