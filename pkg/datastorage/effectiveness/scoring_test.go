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

// DD-017 v2.1 scoring kernel tests (#2842): the shared formula both DS
// consumers use — the per-correlation route (server.BuildEffectivenessResponse)
// and the execution-history row projection (reconstruction mapper).
//
// Business Requirements:
//   - BR-EM-001..BR-EM-004 (DD-017 v2.1 weighted scoring; DD-EM-002 v1.1
//     spec-drift semantics)
//
// Test Plan scenario matrix (UT-DS-2842-*):
//
//	UT-DS-2842-005 the weighted formula, weight redistribution and null semantics pin DD-017 v2.1
//	UT-DS-2842-006 SpecDrift is terminal: a recorded 0.0 over component data, never overwritten
package effectiveness_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/datastorage/effectiveness"
	"github.com/jordigilh/kubernaut/pkg/datastorage/server"
)

func observation(score float64) effectiveness.ComponentObservation {
	return effectiveness.ComponentObservation{Assessed: true, Score: &score}
}

var _ = Describe("BR-EM-001..004: DD-017 v2.1 shared scoring kernel (#2842)", func() {
	It("UT-DS-2842-005 [BR-EM-001, DD-017-v2.1]: the weighted formula, weight redistribution and null semantics pin DD-017 v2.1", func() {
		By("All three components assessed: the canonical weighted sum")
		score, status := effectiveness.Score("Full",
			observation(0.9), observation(0.8), observation(0.7))
		Expect(status).To(Equal("Full"))
		Expect(*score).To(BeNumerically("~", 0.815, 1e-9))

		By("Weight redistribution: one assessed component carries the full weight")
		score = effectiveness.WeightedScore(observation(0.9),
			effectiveness.ComponentObservation{}, effectiveness.ComponentObservation{})
		Expect(*score).To(BeNumerically("~", 0.9, 1e-9))

		By("An assessed component without a recorded score contributes no weight")
		assessedNoScore := effectiveness.ComponentObservation{Assessed: true}
		score = effectiveness.WeightedScore(assessedNoScore,
			effectiveness.ComponentObservation{}, effectiveness.ComponentObservation{})
		Expect(score).To(BeNil(), "no recorded score -> explicit null, never a fabricated zero")

		By("Derivation: no reason + assessed components -> in_progress; nothing assessed -> no_data")
		_, status = effectiveness.Score("", observation(0.5),
			effectiveness.ComponentObservation{}, effectiveness.ComponentObservation{})
		Expect(status).To(Equal("in_progress"))
		// An assessed component without a recorded score still counts as
		// assessment activity: in_progress (live-route parity).
		_, status = effectiveness.Score("", effectiveness.ComponentObservation{Assessed: true},
			effectiveness.ComponentObservation{}, effectiveness.ComponentObservation{})
		Expect(status).To(Equal("in_progress"))
		_, status = effectiveness.Score("", effectiveness.ComponentObservation{},
			effectiveness.ComponentObservation{}, effectiveness.ComponentObservation{})
		Expect(status).To(Equal("no_data"))

		By("Parity: the per-correlation route's builder produces the same numbers over the same evidence")
		route := server.BuildEffectivenessResponse("rr-2842", []*server.EffectivenessEvent{
			{EventData: map[string]interface{}{
				"event_type": "effectiveness.health.assessed", "assessed": true, "score": 0.9,
			}},
			{EventData: map[string]interface{}{
				"event_type": "effectiveness.alert.assessed", "assessed": true, "score": 0.8,
			}},
			{EventData: map[string]interface{}{
				"event_type": "effectiveness.metrics.assessed", "assessed": true, "score": 0.7,
			}},
			{EventData: map[string]interface{}{
				"event_type": "effectiveness.assessment.completed", "reason": "Full",
			}},
		})
		Expect(*route.Score).To(BeNumerically("~", 0.815, 1e-9))
		Expect(route.AssessmentStatus).To(Equal("Full"))
	})

	It("UT-DS-2842-006 [BR-EM-002, DD-EM-002-v1.1]: SpecDrift is terminal — a recorded 0.0 over component data, never overwritten", func() {
		By("SpecDrift with recorded component scores short-circuits to 0.0")
		score, status := effectiveness.Score("SpecDrift",
			observation(0.9), observation(0.8), observation(0.7))
		Expect(status).To(Equal("SpecDrift"))
		Expect(*score).To(BeNumerically("~", 0.0, 1e-9),
			"spec drift is attribution-invalid data: a recorded zero, never the component-weighted score and never null")

		By("SpecDrift with NO component scores stays a recorded 0.0, never null")
		score, _ = effectiveness.Score("SpecDrift",
			effectiveness.ComponentObservation{}, effectiveness.ComponentObservation{}, effectiveness.ComponentObservation{})
		Expect(score).NotTo(BeNil())
		Expect(*score).To(BeNumerically("~", 0.0, 1e-9))

		By("Parity: the per-correlation route keeps the same terminal-priority discipline")
		route := server.BuildEffectivenessResponse("rr-2842", []*server.EffectivenessEvent{
			{EventData: map[string]interface{}{
				"event_type": "effectiveness.health.assessed", "assessed": true, "score": 0.9,
			}},
			{EventData: map[string]interface{}{
				"event_type": "effectiveness.assessment.completed", "reason": "SpecDrift",
			}},
			{EventData: map[string]interface{}{
				"event_type": "effectiveness.assessment.completed", "reason": "Full",
			}},
		})
		Expect(route.AssessmentStatus).To(Equal("SpecDrift"))
		Expect(*route.Score).To(BeNumerically("~", 0.0, 1e-9))
	})
})
