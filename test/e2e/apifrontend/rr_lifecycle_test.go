package e2e_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	remediationv1alpha1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
)

var _ = Describe("RR CRD Lifecycle (G4)", Label("e2e", "phase2", "g4"), func() {

	// mcpToolCallWith creates a short-lived MCP session and invokes a tool.
	// Each test gets its own session for parallel safety.
	mcpToolCallWith := func(token, sessionID, toolName string, args map[string]interface{}) (string, error) {
		rpcID := fmt.Sprintf("g4-%s-%d", toolName, time.Now().UnixNano())
		callBody := buildJSONRPC(rpcID,
			"tools/call", map[string]interface{}{
				"name":      toolName,
				"arguments": args,
			})
		raw, code, err := mcpPOST(token, sessionID, callBody)
		if err != nil {
			return "", err
		}
		if code >= http.StatusBadRequest {
			return "", fmt.Errorf("HTTP %d: %s", code, string(raw))
		}
		payload := unwrapSSEDataLine(raw)
		text, toolErr, parseErr := parseMCPToolPayload(payload, rpcID)
		if parseErr != nil {
			return text, parseErr
		}
		if toolErr {
			return text, fmt.Errorf("%s", text)
		}
		return text, nil
	}

	// TC-E2E-RR-01..05 collapsed: create → cancel → list → get detail
	It("TC-E2E-RR-01..05: RR create → cancel → list → get lifecycle", func() {
		authToken, err := fetchDEXTokenForPersona("sre")
		Expect(err).NotTo(HaveOccurred())
		mcpSessionID, err := initMCPSession(authToken)
		Expect(err).NotTo(HaveOccurred())

		const rrName = "e2e-rr-lifecycle-01"
		rrNamespace := e2eNamespace

		By("TC-E2E-RR-01: Create RR via k8s client CRD fixture")
		Expect(createRR(rrNamespace, rrName, "test-deploy-rr01")).To(Succeed())
		DeferCleanup(func() { deleteRR(rrNamespace, rrName) })

		By("TC-E2E-RR-03: kubernaut_cancel_remediation records nonterminal Cancelling")
		text, err := mcpToolCallWith(authToken, mcpSessionID, "kubernaut_cancel_remediation", map[string]interface{}{
			"name": rrName,
		})
		Expect(err).NotTo(HaveOccurred(), text)
		Expect(strings.ToLower(text)).To(Or(
			ContainSubstring("cancel"),
			ContainSubstring("cancelled"),
		))
		Expect(strings.ToLower(text)).To(ContainSubstring("cancelling"),
			"the cancel API must acknowledge a nonterminal cancellation request")

		By("TC-E2E-RR-04: kubernaut_list_remediations returns the RR")
		var out map[string]interface{}
		text, err = mcpToolCallWith(authToken, mcpSessionID, "kubernaut_list_remediations", map[string]interface{}{})
		Expect(err).NotTo(HaveOccurred(), text)
		Expect(json.Unmarshal([]byte(text), &out)).To(Succeed())
		rem, ok := out["remediations"].([]interface{})
		Expect(ok).To(BeTrue(), "list result should include remediations array")
		Expect(rem).ToNot(BeEmpty())
		Expect(strings.ToLower(text)).To(ContainSubstring(strings.ToLower(rrName)))

		By("TC-E2E-RR-05: kubernaut_get_remediation returns detail for RR")
		text, err = mcpToolCallWith(authToken, mcpSessionID, "kubernaut_get_remediation", map[string]interface{}{
			"rr_id": rrName,
		})
		Expect(err).NotTo(HaveOccurred(), text)
		Expect(json.Unmarshal([]byte(text), &out)).To(Succeed())
		Expect(out).To(HaveKey("namespace"))
		Expect(out).To(HaveKey("name"))
		kind, ok := out["kind"].(string)
		Expect(ok).To(BeTrue(), "kind should be a string")
		Expect(kind).NotTo(BeEmpty())
		target, ok := out["target"].(string)
		Expect(ok).To(BeTrue(), "target should be a string")
		Expect(target).NotTo(BeEmpty())
	})

	// TC-E2E-RR-06 deleted: idempotency tests kubernaut_remediate (internal tool) — covered by UT.
	// TC-E2E-RR-07: kubernaut_watch with k8s-seeded RR
	It("TC-E2E-RR-07: kubernaut_watch returns structured watch result", NodeTimeout(60*time.Second), func(_ SpecContext) {
		authToken, err := fetchDEXTokenForPersona("sre")
		Expect(err).NotTo(HaveOccurred())
		mcpSessionID, err := initMCPSession(authToken)
		Expect(err).NotTo(HaveOccurred())

		const rrName = "e2e-rr-watch-07"
		Expect(createRR(e2eNamespace, rrName, "test-deploy-rr07")).To(Succeed())
		DeferCleanup(func() { deleteRR(e2eNamespace, rrName) })

		// AF-only E2E has no SP/RO controllers, so the RR never transitions
		// phases on its own. Simulate a terminal phase change after a delay
		// so kubernaut_watch observes the event and returns.
		go func() {
			defer GinkgoRecover()
			time.Sleep(3 * time.Second)
			rr := &remediationv1alpha1.RemediationRequest{}
			Expect(k8sClient.Get(context.Background(), client.ObjectKey{
				Namespace: e2eNamespace, Name: rrName,
			}, rr)).To(Succeed())
			rr.Status.OverallPhase = "Completed"
			rr.Status.Message = "E2E: simulated terminal phase for kubernaut_watch"
			Expect(k8sClient.Status().Update(context.Background(), rr)).To(Succeed())
		}()

		text, err := mcpToolCallWith(authToken, mcpSessionID, "kubernaut_watch", map[string]interface{}{
			"name": rrName,
		})
		Expect(err).NotTo(HaveOccurred(), text)
		var out map[string]interface{}
		Expect(json.Unmarshal([]byte(text), &out)).To(Succeed())
		Expect(out).To(HaveKey("events"))
		Expect(out).To(HaveKey("status"))
	})

	// TC-E2E-RR-08 deleted: kubernaut_remediate validation (internal tool) — covered by UT.
	// TC-E2E-RR-09 deleted: kubernaut_remediate RBAC denial — covered by A2A RBAC-06.
})

var _ = Describe("RAR Flow (G5)", Label("e2e", "phase2", "g5"), func() {

	rrNamespace := e2eNamespace

	It("TC-E2E-RAR-01: kubernaut_approve succeeds for RAR referencing existing RR", func() {
		const rrName = "e2e-rr-rar01"
		Expect(createRR(rrNamespace, rrName, "test-deploy-rar01")).To(Succeed())
		DeferCleanup(func() { deleteRR(rrNamespace, rrName) })

		rarName := "e2e-rar-g5-01"
		Expect(k8sClient.Create(context.Background(), buildRAR(rrNamespace, rarName, rrName))).To(Succeed())
		DeferCleanup(func() {
			rar := &remediationv1alpha1.RemediationApprovalRequest{
				ObjectMeta: metav1.ObjectMeta{Name: rarName, Namespace: rrNamespace},
			}
			Expect(client.IgnoreNotFound(k8sClient.Delete(context.Background(), rar))).To(Succeed())
		})

		approverTok, err := fetchDEXTokenForPersona("remediation-approver")
		Expect(err).NotTo(HaveOccurred())
		approverSession, err := initMCPSession(approverTok)
		Expect(err).NotTo(HaveOccurred())
		reviewToken, err := fetchReviewToken(approverTok, approverSession, rarName, "g5-01-read")
		Expect(err).NotTo(HaveOccurred())

		apBody := buildJSONRPC("g5-01-approve", "tools/call", map[string]interface{}{
			"name": "kubernaut_approve",
			"arguments": map[string]interface{}{
				"rar_name":     rarName,
				"decision":     "Approved",
				"reason":       "E2E G5 approval",
				"review_token": reviewToken,
			},
		})
		araw, acode, err := mcpPOST(approverTok, approverSession, apBody)
		Expect(err).NotTo(HaveOccurred())
		Expect(acode).To(BeNumerically("<", 400))
		atext, toolErr, aperr := parseMCPToolPayload(unwrapSSEDataLine(araw), "g5-01-approve")
		Expect(aperr).NotTo(HaveOccurred())
		Expect(toolErr).To(BeFalse(), "approve should succeed: %s", atext)
		Expect(strings.ToLower(atext)).To(Or(
			ContainSubstring("approved"),
			ContainSubstring("approval"),
		))
	})

	It("TC-E2E-RAR-02: kubernaut_approve on non-existent RAR returns error", func() {
		tok, err := fetchDEXTokenForPersona("remediation-approver")
		Expect(err).NotTo(HaveOccurred())
		sid, err := initMCPSession(tok)
		Expect(err).NotTo(HaveOccurred())

		body := buildJSONRPC("g5-02", "tools/call", map[string]interface{}{
			"name": "kubernaut_approve",
			"arguments": map[string]interface{}{
				"rar_name":     "e2e-rar-does-not-exist-xyz",
				"decision":     "Approved",
				"review_token": "v1:" + strings.Repeat("0", 64),
			},
		})
		raw, code, err := mcpPOST(tok, sid, body)
		Expect(err).NotTo(HaveOccurred())
		Expect(code).To(BeNumerically("<", 400))

		text, toolErr, perr := parseMCPToolPayload(unwrapSSEDataLine(raw), "g5-02")
		Expect(perr).NotTo(HaveOccurred())
		Expect(toolErr).To(BeTrue())
		Expect(strings.ToLower(text)).To(Or(
			ContainSubstring("not found"),
			ContainSubstring("error"),
			ContainSubstring("fail"),
		))
	})

	It("TC-E2E-RAR-03: sre persona may kubernaut_approve (RBAC includes tool)", func() {
		const rrName = "e2e-rr-rar03"
		Expect(createRR(rrNamespace, rrName, "test-deploy-rar03")).To(Succeed())
		DeferCleanup(func() { deleteRR(rrNamespace, rrName) })

		sreTok, err := fetchDEXTokenForPersona("sre")
		Expect(err).NotTo(HaveOccurred())
		sreSession, err := initMCPSession(sreTok)
		Expect(err).NotTo(HaveOccurred())

		rarName := "e2e-rar-g5-03"
		Expect(k8sClient.Create(context.Background(), buildRAR(rrNamespace, rarName, rrName))).To(Succeed())
		DeferCleanup(func() {
			rar := &remediationv1alpha1.RemediationApprovalRequest{
				ObjectMeta: metav1.ObjectMeta{Name: rarName, Namespace: rrNamespace},
			}
			Expect(client.IgnoreNotFound(k8sClient.Delete(context.Background(), rar))).To(Succeed())
		})

		sreReviewToken, err := fetchReviewToken(sreTok, sreSession, rarName, "g5-03-read")
		Expect(err).NotTo(HaveOccurred())
		apBody := buildJSONRPC("g5-03-approve", "tools/call", map[string]interface{}{
			"name": "kubernaut_approve",
			"arguments": map[string]interface{}{
				"rar_name":     rarName,
				"decision":     "Approved",
				"review_token": sreReviewToken,
			},
		})
		araw, acode, err := mcpPOST(sreTok, sreSession, apBody)
		Expect(err).NotTo(HaveOccurred())
		Expect(acode).To(BeNumerically("<", 400))
		atext, toolErr, aperr := parseMCPToolPayload(unwrapSSEDataLine(araw), "g5-03-approve")
		Expect(aperr).NotTo(HaveOccurred())
		Expect(toolErr).To(BeFalse(), "SRE should be allowed to approve: %s", atext)
		Expect(strings.ToLower(atext)).To(ContainSubstring("approved"))
	})

	// TC-E2E-RAR-04 (#1827): kubernaut_approve's "Approved" path is covered
	// by RAR-01/03 above, but the "Rejected" decision was never exercised
	// end-to-end through AF's own /mcp endpoint (only unit-tested directly
	// against tools.HandleApprove, see kubernaut_approve_test.go) -- so a
	// wire-level regression in the Decision="Rejected" branch (MCP argument
	// marshaling, RBAC, or RAR status patch) had no E2E signal.
	It("TC-E2E-RAR-04: kubernaut_approve Rejected path succeeds via AF /mcp", func() {
		const rrName = "e2e-rr-rar04"
		Expect(createRR(rrNamespace, rrName, "test-deploy-rar04")).To(Succeed())
		DeferCleanup(func() { deleteRR(rrNamespace, rrName) })

		approverTok, err := fetchDEXTokenForPersona("remediation-approver")
		Expect(err).NotTo(HaveOccurred())
		approverSession, err := initMCPSession(approverTok)
		Expect(err).NotTo(HaveOccurred())

		rarName := "e2e-rar-g5-04"
		Expect(k8sClient.Create(context.Background(), buildRAR(rrNamespace, rarName, rrName))).To(Succeed())
		DeferCleanup(func() {
			rar := &remediationv1alpha1.RemediationApprovalRequest{
				ObjectMeta: metav1.ObjectMeta{Name: rarName, Namespace: rrNamespace},
			}
			Expect(client.IgnoreNotFound(k8sClient.Delete(context.Background(), rar))).To(Succeed())
		})

		rejectReviewToken, err := fetchReviewToken(approverTok, approverSession, rarName, "g5-04-read")
		Expect(err).NotTo(HaveOccurred())
		rejBody := buildJSONRPC("g5-04-reject", "tools/call", map[string]interface{}{
			"name": "kubernaut_approve",
			"arguments": map[string]interface{}{
				"rar_name":     rarName,
				"decision":     "Rejected",
				"reason":       "E2E G5 rejection (#1827)",
				"review_token": rejectReviewToken,
			},
		})
		rraw, rcode, err := mcpPOST(approverTok, approverSession, rejBody)
		Expect(err).NotTo(HaveOccurred())
		Expect(rcode).To(BeNumerically("<", 400))
		rtext, toolErr, rperr := parseMCPToolPayload(unwrapSSEDataLine(rraw), "g5-04-reject")
		Expect(rperr).NotTo(HaveOccurred())
		Expect(toolErr).To(BeFalse(), "reject should succeed (not a tool-level error): %s", rtext)
		Expect(strings.ToLower(rtext)).To(ContainSubstring("rejected"))

		By("the RAR's status.decision is persisted as Rejected")
		rar := &remediationv1alpha1.RemediationApprovalRequest{}
		Expect(k8sClient.Get(context.Background(), client.ObjectKey{
			Namespace: rrNamespace, Name: rarName,
		}, rar)).To(Succeed())
		Expect(string(rar.Status.Decision)).To(Equal("Rejected"))
	})

	// E2E-AF-2760-001 (#2760, DD-AF-018): the decision must name the reviewed
	// instance and content. A RAR deleted and recreated under the same name
	// between the reviewer's read and the decision must be refused, and only a
	// re-read of the replacement may be approved.
	It("E2E-AF-2760-001: a delete/recreate between review and decision is refused and requires a re-read", func() {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		const rrName = "e2e-rr-2760-binding"
		Expect(createRR(rrNamespace, rrName, "test-deploy-2760")).To(Succeed())
		DeferCleanup(func() { deleteRR(rrNamespace, rrName) })

		approverTok, err := fetchDEXTokenForPersona("remediation-approver")
		Expect(err).NotTo(HaveOccurred())
		approverSession, err := initMCPSession(approverTok)
		Expect(err).NotTo(HaveOccurred())

		rarName := "e2e-rar-2760-binding"
		reviewed := buildRAR(rrNamespace, rarName, rrName)
		Expect(k8sClient.Create(ctx, reviewed)).To(Succeed())
		DeferCleanup(func() {
			replacement := &remediationv1alpha1.RemediationApprovalRequest{
				ObjectMeta: metav1.ObjectMeta{Name: rarName, Namespace: rrNamespace},
			}
			Expect(client.IgnoreNotFound(k8sClient.Delete(context.Background(), replacement))).To(Succeed())
		})

		reviewedToken, err := fetchReviewToken(approverTok, approverSession, rarName, "e2e-2760-read")
		Expect(err).NotTo(HaveOccurred())

		By("replacing the reviewed instance with different content under the same name")
		Expect(k8sClient.Delete(ctx, reviewed)).To(Succeed())
		Eventually(func(g Gomega) {
			gone := &remediationv1alpha1.RemediationApprovalRequest{}
			g.Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Namespace: rrNamespace, Name: rarName}, gone))).To(BeTrue())
		}, 20*time.Second, 250*time.Millisecond).Should(Succeed())
		replacement := buildRAR(rrNamespace, rarName, rrName)
		replacement.Spec.Reason = "unreviewed replacement content"
		Expect(k8sClient.Create(ctx, replacement)).To(Succeed())

		By("refusing the stale reviewed token")
		staleBody := buildJSONRPC("e2e-2760-stale", "tools/call", map[string]interface{}{
			"name": "kubernaut_approve",
			"arguments": map[string]interface{}{
				"rar_name":     rarName,
				"decision":     "Approved",
				"reason":       "reviewed the original content",
				"review_token": reviewedToken,
			},
		})
		staleRaw, staleCode, err := mcpPOST(approverTok, approverSession, staleBody)
		Expect(err).NotTo(HaveOccurred())
		Expect(staleCode).To(BeNumerically("<", 400))
		staleText, staleToolErr, staleParseErr := parseMCPToolPayload(unwrapSSEDataLine(staleRaw), "e2e-2760-stale")
		Expect(staleParseErr).NotTo(HaveOccurred())
		Expect(staleToolErr).To(BeTrue(), "stale review must be a tool error: %s", staleText)
		Expect(strings.ToLower(staleText)).To(ContainSubstring("reviewed content is stale"))

		pending := &remediationv1alpha1.RemediationApprovalRequest{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: rrNamespace, Name: rarName}, pending)).To(Succeed())
		Expect(string(pending.Status.Decision)).To(BeEmpty())
		Expect(pending.Status.DecidedBy).To(BeEmpty())

		By("approving only after re-reading the replacement")
		replacementToken, err := fetchReviewToken(approverTok, approverSession, rarName, "e2e-2760-reread")
		Expect(err).NotTo(HaveOccurred())
		Expect(replacementToken).NotTo(Equal(reviewedToken))
		approvedBody := buildJSONRPC("e2e-2760-approve", "tools/call", map[string]interface{}{
			"name": "kubernaut_approve",
			"arguments": map[string]interface{}{
				"rar_name":     rarName,
				"decision":     "Approved",
				"reason":       "reviewed the replacement content",
				"review_token": replacementToken,
			},
		})
		approvedRaw, approvedCode, err := mcpPOST(approverTok, approverSession, approvedBody)
		Expect(err).NotTo(HaveOccurred())
		Expect(approvedCode).To(BeNumerically("<", 400))
		approvedText, approvedToolErr, approvedParseErr := parseMCPToolPayload(unwrapSSEDataLine(approvedRaw), "e2e-2760-approve")
		Expect(approvedParseErr).NotTo(HaveOccurred())
		Expect(approvedToolErr).To(BeFalse(), "re-read approval must succeed: %s", approvedText)
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: rrNamespace, Name: rarName}, pending)).To(Succeed())
		Expect(string(pending.Status.Decision)).To(Equal("Approved"))
	})
})
