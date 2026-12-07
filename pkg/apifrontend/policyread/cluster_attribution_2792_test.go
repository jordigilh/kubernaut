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
// explicit record attribution, not a request-path default. These tests pin
// that contract and prove non-empty identities are never coerced toward the
// hub-local sentinel.
var _ = Describe("persisted history cluster attribution (#2792)", func() {
	It("UT-AF-2792-003 [#2792]: attributes an empty persisted ClusterID to the hub-local sentinel explicitly", func() {
		identity, err := identityFromAI(aianalysisv1.AIAnalysis{}, aianalysisv1.TargetResource{
			APIVersion: "apps/v1", Kind: "Deployment", Namespace: "payments", Name: "checkout",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(identity.ClusterID).To(Equal(LocalClusterID),
			"empty persisted ClusterID is the CRD contract for the hub cluster (DD-AF-022)")
	})

	It("UT-AF-2792-004 [#2792]: never coerces a non-empty persisted ClusterID toward the hub-local sentinel", func() {
		identity, err := identityFromAI(aianalysisv1.AIAnalysis{Spec: aianalysisv1.AIAnalysisSpec{ClusterID: "prod-east"}}, aianalysisv1.TargetResource{
			APIVersion: "apps/v1", Kind: "Deployment", Namespace: "payments", Name: "checkout",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(identity.ClusterID).To(Equal("prod-east"))
	})

	It("UT-AF-2792-005 [#2792]: history keys for hub records match the canonical IDs the local reader mints", func() {
		hubIdentity := scope.ResourceIdentity{ClusterID: "", Group: "apps", Version: "v1", Kind: "Deployment", Namespace: "payments", Name: "checkout"}
		localReaderIdentity := hubIdentity
		localReaderIdentity.ClusterID = LocalClusterID
		Expect(historyKey(hubIdentity)).To(Equal(inventory.CanonicalResourceID(localReaderIdentity)),
			"legacy hub records (empty ClusterID) must keep joining local-reader canonical IDs — no migration (DD-AF-022)")
	})
})
