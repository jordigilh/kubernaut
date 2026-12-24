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

// #2923 (CodeRabbit PR #2929 review): the late-result observation must
// reach the PUBLIC reconstruction response, not just the parsed layer —
// the response is the correlation-keyed forensic surface (BR-AUDIT-005 /
// SOC2 CC7.2 / FedRAMP AU-3).
package server

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	"github.com/jordigilh/kubernaut/pkg/datastorage/reconstruction"
)

var _ = Describe("lateResultObservationsFromParsed (#2923)", func() {
	It("UT-DS-2923-009: collects late-result observations with every field, skipping other event types", func() {
		observedAt := time.Date(2026, 1, 12, 19, 52, 5, 0, time.UTC)
		parsed := []reconstruction.ParsedAuditData{
			{EventType: "gateway.signal.received", SignalName: "HighCPU"},
			{
				EventType:                     reconstruction.EventTypeAnalysisLateResultObserved,
				CorrelationID:                 "rr-late-1",
				LateResultSessionID:           "sess-late-1",
				LateResultAgentPhase:          "Completed",
				LateResultAgentCompletedAt:    time.Date(2026, 1, 12, 19, 52, 0, 0, time.UTC),
				LateResultAnalysisCompletedAt: time.Date(2026, 1, 12, 19, 25, 0, 0, time.UTC),
				LateResultObservedAt:          observedAt,
			},
		}

		obs := lateResultObservationsFromParsed(parsed)

		Expect(obs).To(HaveLen(1), "only the late-result event is collected")
		Expect(obs[0].SessionID.Value).To(Equal("sess-late-1"))
		Expect(obs[0].AgentSessionPhase.Value).To(Equal("Completed"))
		Expect(obs[0].AgentSessionCompletedAt.Value.UTC()).To(Equal(time.Date(2026, 1, 12, 19, 52, 0, 0, time.UTC)))
		Expect(obs[0].AnalysisCompletedAt.Value.UTC()).To(Equal(time.Date(2026, 1, 12, 19, 25, 0, 0, time.UTC)))
		Expect(obs[0].ObservedAt.Value.UTC()).To(Equal(observedAt))
	})

	It("UT-DS-2923-010: an empty observation set yields nil (response field stays unset)", func() {
		Expect(lateResultObservationsFromParsed(nil)).To(BeNil())
		Expect(lateResultObservationsFromParsed([]reconstruction.ParsedAuditData{
			{EventType: "gateway.signal.received"},
		})).To(BeNil())
	})

	It("UT-DS-2923-011: partially populated parsed fields yield only the set response fields", func() {
		obs := lateResultObservationsFromParsed([]reconstruction.ParsedAuditData{{
			EventType:           reconstruction.EventTypeAnalysisLateResultObserved,
			LateResultSessionID: "sess-late-1",
		}})
		Expect(obs).To(HaveLen(1))
		Expect(obs[0].SessionID.Value).To(Equal("sess-late-1"))
		Expect(obs[0].AgentSessionPhase.Set).To(BeFalse())
		Expect(obs[0].ObservedAt.Set).To(BeFalse(),
			"a zero time.Time means unset — omitted, never zero-valued")
	})
})

// Compile-time interface guard: the collector's output is the exact ogen
// response type (fixture ground truth: the response field exists on
// ReconstructionResponse).
var _ []ogenclient.LateResultObservation = lateResultObservationsFromParsed(nil)
