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
	"net/http"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"sigs.k8s.io/controller-runtime/pkg/client"

	remediationv1alpha1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/tools"
)

// hubClusterID is the fleet lane's registered hub backend identity.
const hubClusterID = "hub"

// Serial: shares the fleet-session-active target and its RR retirement with
// the 2462 session-active specs and the console-metadata specs; the fleet
// lane runs multi-process ginkgo (#2817 review round-3 major).
var _ = Describe("Session-join replay on Fleet AF (#2817)", Serial, Label("e2e", "fleet-mode-af", "issue-2817"), func() {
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

		By("Retiring prior non-terminal RRs on the session-active fixture so this spec owns a fresh RR")
		retireFleetSessionActiveRRs(ctx)

		By("First conversation: drive a grounded investigation with stored findings")
		firstContextID := fleetAFUniqueTaskID("ctx-fleet-af-replay-first")
		groundFleetAFSession(ctx, authToken, "fleet session active investigate", firstContextID)

		By("Second conversation: the same deterministic target dedups to the same non-terminal RR")
		secondContextID := fleetAFUniqueTaskID("ctx-fleet-af-replay-second")
		resp, err := fleetA2AStream(ctx, authToken,
			a2aMessageStreamWithContext(fleetAFUniqueTaskID("fleet-af-replay-second"), secondContextID,
				"fleet session active investigate"))
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = resp.Body.Close() }()
		Expect(resp.StatusCode).To(Equal(http.StatusOK))
		Expect(resp.Header.Get("Content-Type")).To(ContainSubstring("text/event-stream"))

		events := readFleetAFEvents(resp)

		By("The join re-presents the stored findings instead of the empty-content fallback")
		replayed := false
		fallback := false
		for _, event := range events {
			Expect(event.ContextID).To(Equal(secondContextID),
				"AC-4: every joining-stream event must stay on the joining conversation")
			if event.Kind != statusUpdate {
				continue
			}
			text := statusTextOf(event)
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
				"must take the session_replay path (never a silent fresh start or guidance-only)")
	})
})

// retireFleetSessionActiveRRs deletes this suite's prior non-terminal RRs on
// the fleet-session-active fixture target, mirroring E2E-AF-FLEET-2462-004's
// own retirement loop: production dedup (checkExistingRRByFingerprint)
// otherwise reuses a leftover RR and steals the joining spec's action=start
// proof (#2817 review M3). Mutual with 2462-004's own retirement: whichever
// spec runs first retires leftovers for the other.
func retireFleetSessionActiveRRs(ctx context.Context) {
	var priorRRs remediationv1alpha1.RemediationRequestList
	Expect(fleetAFK8sClient.List(ctx, &priorRRs, client.InNamespace(e2eNamespace))).To(Succeed())
	for i := range priorRRs.Items {
		rr := &priorRRs.Items[i]
		target := rr.Spec.TargetResource
		if target.Namespace == "fleet-session-active-e2e" && target.Name == "fleet-session-active-target" &&
			rr.Spec.ClusterID == hubClusterID && !tools.IsTerminalPhase(string(rr.Status.OverallPhase)) {
			Expect(fleetAFK8sClient.Delete(ctx, rr)).To(Succeed())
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
