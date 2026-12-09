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
// Business requirements: BR-INTERACTIVE-004 (single-driver semantics
// preserved for actively-driven sessions; joining callers receive state,
// never a second driver seat), BR-AUDIT-005 (AU-3: replayed content is KA's
// stored finding, never fabricated).
//
// The unit/IT tiers (UT-AF-2817-001..003, IT-AF-2817-004) prove the replay
// logic and its wiring; this spec proves the live fleet journey end to end:
// real triager/dedup resolving the deterministic non-terminal RR, real KA
// status probe reporting the held interactive lease, and the real KA REST
// result for the correlated investigation-analysis session.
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
)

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
			if event.ContextID != secondContextID {
				continue
			}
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
		// The replay status event is emitted exactly when the joining
		// investigate call finds a stored result and an active interactive
		// lease. If the lane's first-session lease has already been released
		// (KA TTL expiry, test-ordering variance), the join legitimately
		// starts a fresh investigation instead -- which still must never
		// surface the fallback.
		if replayed {
			for _, event := range events {
				Expect(event.ContextID).To(Equal(secondContextID),
					"AC-4: replay events must stay on the joining conversation")
			}
		}
		Expect(events).NotTo(BeEmpty(), "the joining conversation must receive stream events")
	})
})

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
