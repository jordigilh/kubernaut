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
// 48086973580): after a first conversation grounds an investigation and
// drives its structured decision (decision-pending session within KA's
// 10-min inactivity TTL), a NEW conversation joining the same deterministic
// target must receive the same-user reconnect handback — the
// "Re-presenting the existing investigation findings" status stream
// (BR-INTERACTIVE-010) — never the empty-content fallback that made the
// console time out at 300s. The handback re-opens the live session; the
// joining conversation re-presents by re-running discovery on it.
//
// The unit tiers (UT-AF-2817-001..004 in tools; UT-AF-2817-005..008 in
// agent) prove the handback mechanics and the grounding-gate interaction;
// this spec proves the live fleet journey end to end: real triager/dedup
// resolving the deterministic non-terminal RR, real KA status probe
// reporting the held same-user lease, and the real KA reconnect action
// completing the handback.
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
	"fmt"
	"net/http"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"sigs.k8s.io/controller-runtime/pkg/client"

	remediationv1alpha1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/tools"
	kinfra "github.com/jordigilh/kubernaut/test/infrastructure"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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

	It("E2E-AF-2817-010: a second conversation joining a decision-pending investigation receives the reconnect handback", func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
		defer cancel()

		By("Waiting for this spec's dedicated grounding rule to fire")
		Expect(waitForFleetAFPrometheusRule(ctx, "FleetReplayGrounding", kinfra.RuleStateFiring)).To(Succeed())

		By("Retiring prior non-terminal RRs on this spec's dedicated fixture so it owns a fresh RR")
		retireFleetAFNonTerminalRRs(ctx, "fleet-replay-e2e", "fleet-replay-target")

		By("First conversation: ground, then drive the structured decision to decision-pending")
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
		Expect(decisionSeen).To(BeTrue(), "the first conversation must present the decision (decision-pending, lease held)")
		Expect(decisionResp.Body.Close()).To(Succeed())
		// The structured present leaves the session decision-pending
		// (input-required) with the interactive lease held — the exact
		// state of the 2026-12-08 RCA failure.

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

		By("The join receives the reconnect handback instead of the empty-content fallback")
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
			"the join must receive the reconnect handback marker: the first conversation produced a grounded "+
				"investigation and holds the interactive lease, so rejectKnownActiveSession must take the "+
				"session_replay handback for this same user (never a silent fresh start or the bare "+
				"empty-content fallback). "+
				"Join-stream status texts: %v", joinStatusTexts)

		By("Turn 3 (r4881549991): the JOINING conversation re-presents the pending decision on the reconnected session")
		joinDecisionResp, jErr := fleetA2AStream(ctx, authToken,
			a2aMessageStreamWithContext(fleetAFUniqueTaskID("fleet-af-replay-join-decision"), secondContextID,
				"fleet replay decision"))
		Expect(jErr).NotTo(HaveOccurred())
		defer func() { _ = joinDecisionResp.Body.Close() }()
		Expect(joinDecisionResp.StatusCode).To(Equal(http.StatusOK))
		joinDecisionEvents := readFleetAFEvents(joinDecisionResp)

		decisionJoin := ""
		summaryJoin := ""
		for _, event := range joinDecisionEvents {
			Expect(event.ContextID).To(Equal(secondContextID),
				"AC-4: every join-decision event must stay on the joining conversation")
			for _, meta := range []map[string]any{event.Metadata, artifactMetaOf(event)} {
				if meta != nil && meta["type"] == decision {
					decisionJoin = fmt.Sprintf("%v", meta)
				}
			}
			if summaryJoin == "" && fleetAFHasInvestigationSummary(event) {
				for _, part := range event.Artifact.Parts {
					if len(part.Data) > 0 {
						summaryJoin += string(part.Data)
					}
				}
			}
		}
		Expect(decisionJoin).NotTo(BeEmpty(),
			"the joining conversation's re-presentation reached the wire: a type=decision event for the original RR")
		Expect(summaryJoin).NotTo(BeEmpty(),
			"the joining conversation re-presented the investigation_summary content (grounded via rediscovery)")
		Expect(strings.Contains(summaryJoin, "from_tool") || strings.Contains(decisionJoin, "from_tool")).To(BeFalse(),
			"r4881549984 n2: no half-resolved mock template literal may reach the join-decision artifacts")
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
			// r4881549996: production dedup can still match a deleting RR
			// until the API removes it — wait for NotFound with the same
			// client before returning (bounded, poll by name).
			key := client.ObjectKeyFromObject(rr)
			Eventually(func() bool {
				return apierrors.IsNotFound(fleetAFK8sClient.Get(ctx, key, &remediationv1alpha1.RemediationRequest{}))
			}, 30*time.Second, time.Second).Should(BeTrue(),
				"the retired RR must leave the API before the next grounding request")
		}
	}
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
