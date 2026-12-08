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

package policyread

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	aianalysisv1 "github.com/jordigilh/kubernaut/api/aianalysis/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
	"github.com/jordigilh/kubernaut/pkg/shared/scope"
)

// Issue #2792 / DD-AF-022: the empty ClusterID on a persisted AIAnalysis
// record is the CRD contract for "this record targets the hub cluster" — an
// explicit record attribution, not a request-path default. The hub is the
// EMPTY identity on every surface (canonical IDs included — no salt, no
// sentinel), and non-empty identities are never coerced toward the hub.
var _ = Describe("persisted history cluster attribution (#2792)", func() {
	It("UT-AF-2792-003 [#2792]: keeps an empty persisted ClusterID verbatim as the hub identity", func() {
		identity, err := identityFromAI(aianalysisv1.AIAnalysis{}, aianalysisv1.TargetResource{
			APIVersion: "apps/v1", Kind: "Deployment", Namespace: "payments", Name: "checkout",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(identity.ClusterID).To(Equal(""),
			"empty persisted ClusterID is the CRD contract for the hub cluster; the hub is the empty identity (DD-AF-022)")
	})

	It("UT-AF-2792-004 [#2792]: never coerces a non-empty persisted ClusterID toward the hub identity", func() {
		identity, err := identityFromAI(aianalysisv1.AIAnalysis{Spec: aianalysisv1.AIAnalysisSpec{ClusterID: "prod-east"}}, aianalysisv1.TargetResource{
			APIVersion: "apps/v1", Kind: "Deployment", Namespace: "payments", Name: "checkout",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(identity.ClusterID).To(Equal("prod-east"))
	})

	It("UT-AF-2792-005 [#2792]: history keys for hub records match the canonical IDs the local reader mints", func() {
		hubIdentity := scope.ResourceIdentity{ClusterID: "", Group: "apps", Version: "v1", Kind: "Deployment", Namespace: "payments", Name: "checkout"}
		Expect(historyKey(hubIdentity)).To(Equal(inventory.CanonicalResourceID(hubIdentity)),
			"hub records (empty ClusterID) join local-reader canonical IDs — both hash the empty identity, no salt (DD-AF-022)")
	})

	It("UT-AF-2792-006 [#2792]: a fleet cluster named local never shares canonical IDs or history with the hub", func() {
		// The #2792 collision (CodeRabbit 7A1GDZ): identical resource
		// coordinates on the hub and on a fleet cluster legitimately named
		// "local" must produce distinct canonical IDs and distinct history
		// buckets — the hub hashes as the empty identity, "local" is an
		// ordinary fleet identity.
		coords := scope.ResourceIdentity{Group: "apps", Version: "v1", Kind: "Deployment", Namespace: "payments", Name: "checkout"}
		hub := coords
		localFleet := coords
		localFleet.ClusterID = "local"

		hubID, err := inventory.CanonicalResourceIDChecked(hub)
		Expect(err).NotTo(HaveOccurred())
		localID, err := inventory.CanonicalResourceIDChecked(localFleet)
		Expect(err).NotTo(HaveOccurred())
		Expect(hubID).NotTo(Equal(localID),
			"the hub (empty identity) and a fleet cluster named local must hash to distinct canonical IDs")

		// The history join through the production index: each resource gets
		// only its own evaluations, never the other identity's.
		service := &Service{historyLimit: 20}
		targets := map[string]struct{}{historyKey(hub): {}, historyKey(localFleet): {}}
		index := historyIndex{}
		workingSet := &retainedWorkingSet{limit: DefaultInventoryWorkingSetBytes}
		Expect(service.addHistoricalRecord(index, targets, historicalRecord{
			target:     hub,
			evaluation: HistoricalEvaluation{Source: "AIAnalysis", Decision: "hub-decision"},
		}, workingSet)).To(Succeed())
		Expect(service.addHistoricalRecord(index, targets, historicalRecord{
			target:     localFleet,
			evaluation: HistoricalEvaluation{Source: "AIAnalysis", Decision: "local-decision"},
		}, workingSet)).To(Succeed())

		hubResource := inventory.Resource{ID: hubID, ClusterID: hub.ClusterID, Group: hub.Group, Version: hub.Version, Kind: hub.Kind, Namespace: hub.Namespace, Name: hub.Name}
		localResource := inventory.Resource{ID: localID, ClusterID: localFleet.ClusterID, Group: localFleet.Group, Version: localFleet.Version, Kind: localFleet.Kind, Namespace: localFleet.Namespace, Name: localFleet.Name}

		hubHistory := historyForResource(index, hubResource, 20)
		localHistory := historyForResource(index, localResource, 20)
		Expect(hubHistory).To(HaveLen(1))
		Expect(hubHistory[0].Decision).To(Equal("hub-decision"),
			"the hub resource's history contains only hub-identity records")
		Expect(localHistory).To(HaveLen(1))
		Expect(localHistory[0].Decision).To(Equal("local-decision"),
			"a fleet cluster named local gets only its own records — no cross-identity history mixing")
	})
})
