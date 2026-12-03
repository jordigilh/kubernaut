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

package fleet

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	"github.com/jordigilh/kubernaut/test/infrastructure"
)

// E2E-AF-2757: Console remediation-case read contract (Issue #2757,
// BR-API-021, BR-CRD-001, BR-AUDIT-005).
//
// Authority: Issue #2757
// FedRAMP: AC-6 (scoped capability, denied/missing withhold data),
// AU-2/AU-3 (read audit attribution), SI-10 (input validation)
// SOC2: CC6.1, CC7.2
// OWASP ASVS: V4.3, V5.2, V8.2
//
// Prerequisite: the harness-owned console remediation-case-reader
// capabilities are bound to the sre group
// (infrastructure.BindConsoleRemediationCaseReaderRBAC via the fleet lane
// bootstrap), mirroring the console cluster-reader qualification model
// (#2750/#2702) while the operator-rendered console-reader bundle does
// not yet carry the #2757 capability names.
//
// These specs run against the live kind-cluster E2E environment
// (make test-e2e-fleet). They are compile-verified in environments
// without the cluster.

type consoleRemediationCaseSummary struct {
	ID    string `json:"id"`
	Phase string `json:"phase"`
	Kind  string `json:"kind"`
	Alert struct {
		SignalName string `json:"signal_name"`
	} `json:"alert"`
}

type consoleRemediationCaseListPage struct {
	State  string                          `json:"state"`
	Source string                          `json:"source"`
	Cases  []consoleRemediationCaseSummary `json:"cases"`
	Paging struct {
		HasMore    bool   `json:"has_more"`
		NextCursor string `json:"next_cursor"`
	} `json:"paging"`
}

type consoleRemediationCaseDetail struct {
	State string `json:"state"`
	Case  struct {
		ID        string `json:"id"`
		Lifecycle struct {
			OverallPhase string `json:"overall_phase"`
		} `json:"lifecycle"`
	} `json:"case"`
}

type consoleRemediationWorkspaceDetail struct {
	State        string `json:"state"`
	RRID         string `json:"rr_id"`
	Verification struct {
		Outcome string `json:"outcome"`
		Method  string `json:"method"`
	} `json:"verification"`
	Workspace *struct {
		SessionName string `json:"session_name"`
	} `json:"workspace"`
}

// consoleRemediationCaseGet performs one authenticated Console
// remediation-case read against the live AF. A nil token performs the
// unauthenticated probe.
func consoleRemediationCaseGet(path string, token string) (int, http.Header, []byte) {
	req, err := http.NewRequest(http.MethodGet, afBaseURL+path, http.NoBody)
	Expect(err).NotTo(HaveOccurred())
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := afHTTPClient.Do(req)
	Expect(err).NotTo(HaveOccurred())
	defer func() { Expect(resp.Body.Close()).To(Succeed()) }()
	body, err := io.ReadAll(resp.Body)
	Expect(err).NotTo(HaveOccurred())
	return resp.StatusCode, resp.Header, body
}

// waitForConsoleRemediationCaseList polls the list read until the request
// source is ready (an unavailable source fails closed 503; that is a
// distinct, tested state, not a retry of this journey's success
// assertion).
func waitForConsoleRemediationCaseList(token string) consoleRemediationCaseListPage {
	deadline := time.Now().Add(2 * time.Minute)
	var lastBody []byte
	for time.Now().Before(deadline) {
		status, _, body := consoleRemediationCaseGet("/api/v1/console/remediation-cases", token)
		lastBody = body
		if status == http.StatusOK {
			var page consoleRemediationCaseListPage
			Expect(json.Unmarshal(body, &page)).To(Succeed())
			return page
		}
		time.Sleep(3 * time.Second)
	}
	Fail("Console remediation case list never became ready; last body: " + string(lastBody))
	return consoleRemediationCaseListPage{}
}

var _ = Describe("E2E-AF-2757 [AC-6, AU-2, AU-3, SI-10, CC6.1, CC7.2]: Console remediation-case read contract (BR-API-021/BR-CRD-001)", Label("fleet"), func() {
	It("E2E-AF-2757-JOURNEY-001: serves the recorded RR journey — list, exact case and workspace verification", func() {
		// The positive journey authenticates as the least-privilege
		// console-reader-only persona (reader-user /
		// console-remediation-reader group, holding ONLY the
		// remediation-case reader grant), not the sre persona whose
		// broader grants would mask a capability regression (#2763
		// review finding 7).
		token := getAFConsoleReaderToken()

		By("Seeding one known recorded RR in the operational namespace")
		target := seedConsoleRemediationCaseRR()

		page := waitForConsoleRemediationCaseList(token)
		Expect(page.State).To(SatisfyAny(Equal("success"), Equal("empty")))
		Expect(page.Source).To(Equal("remediation-request"))

		By("Selecting the seeded RR from the list (following the continuation cursor when the namespace is multi-page)")
		var seeded bool
		cursor := ""
		for pageWalk := 0; pageWalk < 10 && !seeded; pageWalk++ {
			if pageWalk > 0 {
				query := ""
				if cursor != "" {
					query = "?cursor=" + cursor
				}
				status, _, body := consoleRemediationCaseGet("/api/v1/console/remediation-cases"+query, token)
				Expect(status).To(Equal(http.StatusOK), "continuation page %d must succeed", pageWalk)
				Expect(json.Unmarshal(body, &page)).To(Succeed())
			}
			for _, row := range page.Cases {
				if row.ID == target {
					seeded = true
					Expect(row.Alert.SignalName).To(Equal("Console2757Journey"), "the alert scope is spec-sourced, never inferred")
					break
				}
			}
			if !seeded && page.Paging.HasMore && page.Paging.NextCursor != "" {
				cursor = page.Paging.NextCursor
				continue
			}
			break
		}
		Expect(seeded).To(BeTrue(), "the seeded RR %s must appear within the first 10 pages of the list", target)

		By("Exact case read")
		status, _, body := consoleRemediationCaseGet("/api/v1/console/remediation-cases/"+target, token)
		Expect(status).To(Equal(http.StatusOK))
		var detail consoleRemediationCaseDetail
		Expect(json.Unmarshal(body, &detail)).To(Succeed())
		Expect(detail.State).To(SatisfyAny(Equal("success"), Equal("partial")))
		Expect(detail.Case.ID).To(Equal(target), "exact-identity binding")

		By("Workspace relationship read (echoes the rr_id; verification always emitted)")
		status, _, body = consoleRemediationCaseGet("/api/v1/console/remediation-cases/"+target+"/workspace", token)
		Expect(status).To(Equal(http.StatusOK))
		var workspace consoleRemediationWorkspaceDetail
		Expect(json.Unmarshal(body, &workspace)).To(Succeed())
		Expect(workspace.RRID).To(Equal(target))
		// The seeded RR deliberately carries no InvestigationSession (the
		// session controller owns IS lifecycle; a hand-created IS would be
		// reconciled by the lane's cleanup/lease controllers), so the
		// honest outcome is missing — the read is still fully exercised,
		// including the rr_id echo and the always-emitted verification.
		Expect(workspace.Verification.Outcome).To(SatisfyAny(Equal("verified"), Equal("unverified"), Equal("missing")))
		if workspace.Verification.Outcome == "verified" {
			Expect(workspace.Workspace).NotTo(BeNil())
			Expect(string(body)).NotTo(ContainSubstring("userIdentity"))
			Expect(string(body)).NotTo(ContainSubstring("leaseHolder"))
		} else {
			Expect(workspace.Workspace).To(BeNil(), "unverified and missing withhold all session data")
		}

		By("A fail-closed leg stays provable: unknown reference")
		status, _, body = consoleRemediationCaseGet("/api/v1/console/remediation-cases/no-such-rr-2757", token)
		Expect(status).To(Equal(http.StatusNotFound))
		Expect(string(body)).To(ContainSubstring(`"state":"not_found"`))
	})

	It("E2E-AF-2757-RBAC-001: fails closed for an unauthenticated identity and a malformed reference", func() {
		By("Unauthenticated read")
		status, _, _ := consoleRemediationCaseGet("/api/v1/console/remediation-cases", "")
		Expect(status).To(Equal(http.StatusUnauthorized))

		By("Malformed reference (SI-10)")
		status, _, _ = consoleRemediationCaseGet("/api/v1/console/remediation-cases/Bad%20RR%20ID", "")
		Expect(status).To(SatisfyAny(Equal(http.StatusUnauthorized), Equal(http.StatusBadRequest)))
	})

	It("E2E-AF-2757-RBAC-002 [SI-10]: rejects unsupported list query parameters", func() {
		token := getAFA2AToken()
		status, header, _ := consoleRemediationCaseGet("/api/v1/console/remediation-cases?cluster_id=local", token)
		Expect(status).To(Equal(http.StatusBadRequest))
		Expect(header.Get("Content-Type")).To(ContainSubstring("application/problem+json"))
	})

	It("E2E-AF-2757-RBAC-003 [AC-6]: an identity without the remediation-case bindings gets forbidden with zero data on all three routes", func() {
		token := getAFApproverToken()

		for _, path := range []string{
			"/api/v1/console/remediation-cases",
			"/api/v1/console/remediation-cases/rr-any",
			"/api/v1/console/remediation-cases/rr-any/workspace",
		} {
			status, _, body := consoleRemediationCaseGet(path, token)
			Expect(status).To(Equal(http.StatusForbidden), "route %s must be denied", path)
			Expect(string(body)).To(ContainSubstring(`"state":"forbidden"`))
			// AC-6: no data and no counts on a denied read.
			raw := string(body)
			Expect(raw).NotTo(ContainSubstring(`"cases"`), "no list data may leak on %s", path)
			Expect(raw).NotTo(ContainSubstring(`"case"`), "no case data may leak on %s", path)
			Expect(raw).NotTo(ContainSubstring(`"workspace"`), "no workspace data may leak on %s", path)
			Expect(raw).NotTo(ContainSubstring(`"session_name"`), "no session data may leak on %s", path)
			Expect(raw).NotTo(ContainSubstring(`"has_more"`), "no paging metadata may leak on %s", path)
		}
	})

	It("E2E-AF-2757-RBAC-004 [AC-6]: an identity with investigative-only grants cannot list or read remediation cases", func() {
		// The remediation-approver persona holds the harness-owned
		// investigative-only grant (kubernaut_list_alerts,
		// kubernaut_get_alert_details, kubernaut_investigate_alert) and
		// deliberately no console-read capability: agent-side investigative
		// authority must not widen into the Console read surface.
		By("Positively proving the persona's investigative grants on the cluster")
		// The grant surface is verified from observed cluster state (the
		// bound ClusterRole grants exactly the three investigative tools
		// and no console-read capability), not from the infra manifest
		// alone — the review's accepted alternative to a positive
		// agent-surface tool call, which the fleet lane has no helper for
		// as the approver identity.
		Expect(infrastructure.VerifyConsoleInvestigativeOnlyRBAC(context.Background(), kubeconfigPath, "remediation-approver")).To(Succeed(),
			"the investigative-only persona must positively hold its agent-side grants")

		By("And still being denied every Console remediation-case read")
		token := getAFApproverToken()

		status, _, body := consoleRemediationCaseGet("/api/v1/console/remediation-cases", token)
		Expect(status).To(Equal(http.StatusForbidden))
		Expect(string(body)).To(ContainSubstring(`"state":"forbidden"`))
		Expect(string(body)).NotTo(ContainSubstring(`"cases"`))
	})
})

// getAFApproverToken fetches (and caches) a Keycloak password-grant token
// for the demo realm's approver-user (remediation-approver group): an
// authenticated identity without the sre group's console-read bindings.
func getAFApproverToken() string {
	if afApproverToken != "" {
		return afApproverToken
	}
	cfg := infrastructure.DefaultKeycloakAFA2AConfig(30557, kubeconfigPath)
	cfg.Username = "approver-user"
	token, err := infrastructure.GetKeycloakPasswordToken(context.Background(), cfg)
	Expect(err).NotTo(HaveOccurred(), "Keycloak token endpoint (approver-user)")
	afApproverToken = token
	return afApproverToken
}

var afApproverToken string

// getAFConsoleReaderToken fetches (and caches) a Keycloak password-grant
// token for the demo realm's reader-user (console-remediation-reader
// group): the least-privilege persona holding ONLY the remediation-case
// reader grant (#2763 review finding 7).
func getAFConsoleReaderToken() string {
	if afConsoleReaderToken != "" {
		return afConsoleReaderToken
	}
	cfg := infrastructure.DefaultKeycloakAFA2AConfig(30557, kubeconfigPath)
	cfg.Username = "reader-user"
	token, err := infrastructure.GetKeycloakPasswordToken(context.Background(), cfg)
	Expect(err).NotTo(HaveOccurred(), "Keycloak token endpoint (reader-user)")
	afConsoleReaderToken = token
	return afConsoleReaderToken
}

var afConsoleReaderToken string

// seedConsoleRemediationCaseRR creates one known recorded
// RemediationRequest in the operational namespace (the
// fleetHistoryRR2496 pattern) so the positive journey selects a
// deterministic case instead of depending on whatever the lane has
// recorded (#2763 review finding 8).
func seedConsoleRemediationCaseRR() string {
	GinkgoHelper()
	name := "rr-console-2757-" + uuid.NewString()
	now := metav1.Now()
	rr := &remediationv1.RemediationRequest{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: remediationv1.RemediationRequestSpec{
			SignalFingerprint: fmt.Sprintf("%x", sha256.Sum256([]byte(name))),
			SignalName:        "Console2757Journey",
			SignalType:        "alert", Severity: "high", TargetType: "kubernetes",
			FiringTime: now, ReceivedTime: now,
			TargetResource: remediationv1.ResourceIdentifier{APIVersion: "apps/v1", Kind: "Deployment", Name: "web-frontend", Namespace: "default"},
		}}
	Expect(k8sClient.Create(ctx, rr)).To(Succeed())
	return name
}
