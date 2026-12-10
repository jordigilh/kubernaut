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

package e2e_test

// E2E-AF-2817-010 (kubernaut#2817, scenario 1): the session-join replay
// journey the kubernaut-console live lane lost (RCA 2026-12-08, lane
// 48086973580): after a first conversation produces a grounded investigation
// with stored findings (decision-pending session within KA's 10-min
// inactivity TTL), a NEW conversation joining the same deterministic target
// must receive the stored findings re-presented — the
// "Re-presenting the existing investigation findings" status stream — never
// the empty-content fallback that made the console time out at 300s.
//
// The unit/IT tiers (UT-AF-2817-001..003, UT-AF-2817-005..008,
// IT-AF-2817-004) prove the replay logic and its wiring; this spec proves
// the live fleet journey end to end: real triager/dedup resolving the
// deterministic non-terminal RR, real KA status probe reporting the held
// interactive lease, and the real KA REST result for the correlated
// investigation-analysis session.
//
// Business requirements: BR-INTERACTIVE-004 (single-driver semantics
// preserved for actively-driven sessions; joining callers receive state,
// never a second driver seat), BR-AUDIT-005 (AU-3: replayed content is KA's
// stored finding, never fabricated).
//
// FedRAMP: AC-4 (same-conversation binding for the joining stream),
// AU-3 (re-presented content is KA's stored finding), SI-10.
// SOC2: CC7.2.

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"sigs.k8s.io/controller-runtime/pkg/client"

	investigationsessionv1alpha1 "github.com/jordigilh/kubernaut/api/investigationsession/v1alpha1"
	remediationv1alpha1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/tools"
	kinfra "github.com/jordigilh/kubernaut/test/infrastructure"
)

// hubClusterID is the fleet lane's registered hub backend identity.
const hubClusterID = "hub"

var _ = Describe("Session-join replay on Fleet AF (#2817)", Label("e2e", "fleet-mode-af", "issue-2817"), func() {
	var authToken string

	BeforeEach(func() {
		Expect(fleetAFEnabled).To(BeTrue(), "Fleet AF infrastructure must be enabled for Fleet-mode contracts")
		token, err := fetchFleetAFA2AToken()
		Expect(err).NotTo(HaveOccurred(), "Fleet AF SRE Keycloak password token")
		authToken = token
	})

	It("E2E-AF-2817-010: a second conversation joining a decision-pending investigation receives the stored findings replayed", func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
		defer cancel()
		replayDiagnostics := "not captured"

		By("Waiting for this spec's dedicated grounding rule to fire")
		Expect(waitForFleetAFPrometheusRule(ctx, "FleetReplayGrounding", kinfra.RuleStateFiring)).To(Succeed())

		By("Retiring prior non-terminal RRs on this spec's dedicated fixture so it owns a fresh RR")
		retireFleetAFNonTerminalRRs(ctx, "fleet-replay-e2e", "fleet-replay-target")

		By("First conversation: ground, then drive the structured decision to decision-pending with stored findings")
		firstContextID := fleetAFUniqueTaskID("ctx-fleet-af-replay-first")
		groundFleetAFSession(ctx, authToken, "fleet replay grounding", firstContextID)
		decisionResp, err := fleetA2AStream(ctx, authToken,
			a2aMessageStreamWithContext(fleetAFUniqueTaskID("fleet-af-replay-decision"), firstContextID,
				"fleet replay decision"))
		Expect(err).NotTo(HaveOccurred())
		decisionEvents := readFleetAFEvents(decisionResp)
		Expect(decisionEvents).NotTo(BeEmpty(), "the decision turn must produce stream events")
		decisionSeen := false
		for _, event := range decisionEvents {
			if event.Artifact != nil && event.Artifact.Metadata != nil && event.Artifact.Metadata["type"] == decision {
				decisionSeen = true
			}
		}
		Expect(decisionSeen).To(BeTrue(), "the first conversation must present the decision (decision-pending, stored findings)")
		Expect(decisionResp.Body.Close()).To(Succeed())
		// The structured present leaves the session decision-pending
		// (input-required): the interactive lease is held and KA stores the
		// workflow-discovery result for the correlated analysis session
		// (#2029) — the exact state of the 2026-12-08 RCA failure.

		By("Second conversation: a NEW conversation joining the same deterministic, non-terminal RR")
		secondContextID := fleetAFUniqueTaskID("ctx-fleet-af-replay-second")
		resp, err := fleetA2AStream(ctx, authToken,
			a2aMessageStreamWithContext(fleetAFUniqueTaskID("fleet-af-replay-second"), secondContextID,
				"fleet replay investigate"))
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = resp.Body.Close() }()
		Expect(resp.StatusCode).To(Equal(http.StatusOK))
		Expect(resp.Header.Get("Content-Type")).To(ContainSubstring("text/event-stream"))

		events := readFleetAFEvents(resp)

		By("Precondition: the replay lookup's inputs are provably present")
		// Prune the fail-open branches deterministically: the IS for the RR
		// must exist, carry the RR-name label, be non-terminal, and have the
		// KA correlation the REST result read needs (all UT-proven in
		// isolation; here they must hold live for the replay to be reachable).
		var isList investigationsessionv1alpha1.InvestigationSessionList
		Expect(fleetAFK8sClient.List(ctx, &isList, client.InNamespace(e2eNamespace))).To(Succeed())
		correlated := 0
		probeCorrelationID := ""
		isDump := make([]string, 0, len(isList.Items))
		for i := range isList.Items {
			is := &isList.Items[i]
			isDump = append(isDump, fmt.Sprintf("%s labels=%v rrref=%s corr=%q phase=%q",
				is.Name, is.Labels, is.Spec.RemediationRequestRef.Name,
				is.Status.KACorrelationID, string(is.Status.Phase)))
			if is.Status.KACorrelationID != "" &&
				is.Status.Phase != investigationsessionv1alpha1.SessionPhaseCompleted &&
				is.Status.Phase != investigationsessionv1alpha1.SessionPhaseCancelled &&
				is.Status.Phase != investigationsessionv1alpha1.SessionPhaseFailed {
				correlated++
				if probeCorrelationID == "" {
					probeCorrelationID = is.Status.KACorrelationID
				}
			}
		}
		Expect(correlated).To(BeNumerically(">", 0),
			"the replay path needs a live IS with a KA correlation after the decision turn. IS dump: %v", isDump)

		By("Diagnostic: probe the replay data layer exactly as production would use it")
		diagnostics := fleetReplayDataLayerProbe(ctx, isDump)
		GinkgoWriter.Println("replay data-layer probe: " + diagnostics)
		replayDiagnostics = diagnostics

		By("The join re-presents the stored findings instead of the empty-content fallback")
		replayed := false
		fallback := false
		joinStatusTexts := make([]string, 0, len(events))
		for _, event := range events {
			Expect(event.ContextID).To(Equal(secondContextID),
				"AC-4: every joining-stream event must stay on the joining conversation")
			if event.Kind != statusUpdate {
				continue
			}
			text := statusTextOf(event)
			joinStatusTexts = append(joinStatusTexts, text)
			if strings.Contains(text, "Re-presenting the existing investigation findings") {
				replayed = true
			}
			if strings.Contains(text, "No investigation content is available") {
				fallback = true
			}
		}
		Expect(fallback).To(BeFalse(),
			"the 2026-12-08 RCA failure: a joining conversation must not receive the empty-content fallback")
		Expect(replayed).To(BeTrue(),
			"the join must receive the stored findings re-presented: the first conversation produced a grounded "+
				"investigation with stored results and its interactive lease is held, so rejectKnownActiveSession "+
				"must take the session_replay path (never a silent fresh start or guidance-only). "+
				"Join-stream status texts: %v. Data-layer diagnostics: %s", joinStatusTexts, replayDiagnostics)
	})
})

// retireFleetAFNonTerminalRRs deletes prior non-terminal RRs on one
// dedicated fixture target, mirroring E2E-AF-FLEET-2462-004's own retirement
// loop: production dedup (checkExistingRRByFingerprint) otherwise reuses a
// leftover RR and steals the spec's action=start proof across lane runs.
// Scoped to the caller's own target — with multi-process lane runs, retiring
// a SHARED target from one spec's setup can delete the RR another process's
// stream is mid-flight on, which is why each #2817 spec owns a dedicated
// deterministic target instead (see FleetReplayGrounding /
// FleetConsoleMetaGrounding).
func retireFleetAFNonTerminalRRs(ctx context.Context, namespace, targetName string) {
	var priorRRs remediationv1alpha1.RemediationRequestList
	Expect(fleetAFK8sClient.List(ctx, &priorRRs, client.InNamespace(e2eNamespace))).To(Succeed())
	for i := range priorRRs.Items {
		rr := &priorRRs.Items[i]
		target := rr.Spec.TargetResource
		if target.Namespace == namespace && target.Name == targetName &&
			rr.Spec.ClusterID == hubClusterID && !tools.IsTerminalPhase(string(rr.Status.OverallPhase)) {
			Expect(fleetAFK8sClient.Delete(ctx, rr)).To(Succeed())
		}
	}
}

// fleetReplayDataLayerProbe reproduces the production replay data path from
// the test process: read the deployed AF's actual agent.kaBaseURL, mint the
// AF service-account JWT with the audience AF uses, port-forward KA's TLS
// port, and GET the correlated session's /status and /result. The returned
// string is diagnostic only (baked into failure messages); network or tool
// failures degrade to an explanatory line, never a spec failure (#2817
// instrumented-run evidence).
func fleetReplayDataLayerProbe(ctx context.Context, isDump []string) string {
	kubectl := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "kubectl", append([]string{"--kubeconfig", fleetAFKubeconfigPath}, args...)...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "IS dump: %v\n", isDump)

	cfgOut, err := kubectl("-n", "kubernaut-system", "get", "configmap", "apifrontend-config",
		"-o", "jsonpath={.data.config\\.yaml}")
	if err != nil {
		fmt.Fprintf(&b, "AF config read failed: %v (%s)\n", err, firstLine(cfgOut))
		return b.String()
	}
	for _, line := range strings.Split(cfgOut, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "kaBaseURL") || strings.HasPrefix(t, "kaMCPEndpoint") ||
			strings.HasPrefix(t, "kaBearerTokenFile") || strings.Contains(t, "namespace:") {
			b.WriteString(t + "\n")
		}
	}

	tokenOut, err := kubectl("-n", "kubernaut-system", "create", "token", "apifrontend",
		"--audience=kubernaut-apifrontend")
	if err != nil {
		fmt.Fprintf(&b, "token mint failed: %v (%s)\n", err, firstLine(tokenOut))
		return b.String()
	}
	token := strings.TrimSpace(tokenOut)

	pfCtx, pfCancel := context.WithCancel(ctx)
	defer pfCancel()
	pf := exec.CommandContext(pfCtx, "kubectl", "--kubeconfig", fleetAFKubeconfigPath,
		"-n", "kubernaut-system", "port-forward", "service/kubernaut-agent", "18443:8443")
	_ = pf.Start()
	time.Sleep(3 * time.Second)

	client := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			//nolint:gosec // diagnostic probe against a test-cluster self-signed cert
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
	}
	probe := func(path string) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet,
			"https://127.0.0.1:18443/api/v1/incident/session/"+pickCorrelation(isDump)+path, nil)
		if err != nil {
			fmt.Fprintf(&b, "probe build failed: %v\n", err)
			return
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := client.Do(req)
		if err != nil {
			fmt.Fprintf(&b, "GET %s failed: %v\n", path, err)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		fmt.Fprintf(&b, "GET %s -> %d: %s\n", path, resp.StatusCode, string(body))
	}
	probe("")
	probe("/result")
	return b.String()
}

// pickCorrelation extracts the first non-empty KA correlation id from the
// 010 precondition's IS dump lines (corr="...").
func pickCorrelation(isDump []string) string {
	for _, d := range isDump {
		if i := strings.Index(d, `corr="`); i >= 0 {
			rest := d[i+len(`corr="`):]
			if j := strings.Index(rest, `"`); j > 0 {
				return rest[:j]
			}
		}
	}
	return ""
}

func firstLine(s string) string {
	if i := strings.Index(s, "\n"); i > 0 {
		return s[:i]
	}
	return s
}

func statusTextOf(event a2aSSEEvent) string {
	if event.Status == nil || event.Status.Message == nil {
		return ""
	}
	var b strings.Builder
	for _, part := range event.Status.Message.Parts {
		b.WriteString(part.Text)
	}
	return b.String()
}
