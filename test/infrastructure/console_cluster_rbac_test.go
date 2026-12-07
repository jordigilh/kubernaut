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

package infrastructure

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
)

// Issue #2782 (BR-API-021, DD-AF-021/#2775 contract): the harness-owned
// Console cluster-reader ClusterRole must grant the fleet-cluster read
// capabilities plus kubernaut_read_policy_context so a policy-context
// console E2E lane can exercise the authorized read path against a real
// AF. Backend denial stays the fail-closed default without these grants.
//
// Control objectives: FedRAMP AC-6 (least privilege -- the capability SARs
// are deny-by-default, so the console policy-context read exists only
// where this harness-owned role grants it, and the role grants nothing
// beyond the pinned capability set), OWASP ASVS V4.1/V4.2 (per-entrance
// access control: the grant covers exactly the documented read surface).

// UT-INFRA-2782-001 [BR-API-021, AC-6]: the harness-owned Console
// cluster-reader manifest grants exactly the three console cluster read
// capabilities -- nothing else, per the deny-by-default capability model.
var _ = Describe("Console cluster-reader RBAC manifest (UT-INFRA-2782-001)", func() {
	const demoGrp = "sre"

	manifest := func() string {
		return BuildConsoleClusterReaderRBACManifest(demoGrp)
	}

	decodeClusterRole := func(data string) rbacv1.ClusterRole {
		var cr rbacv1.ClusterRole
		found := false
		for _, doc := range strings.Split(data, "---") {
			doc = strings.TrimSpace(doc)
			// roleRef blocks also say "kind: ClusterRole", so classify by
			// the document's own kind line.
			if strings.Contains(doc, "kind: ClusterRoleBinding") || !strings.Contains(doc, "kind: ClusterRole") {
				continue
			}
			Expect(found).To(BeFalse(), "manifest must render exactly one ClusterRole")
			found = true
			Expect(yaml.NewYAMLOrJSONDecoder(strings.NewReader(doc), 4096).Decode(&cr)).To(Succeed())
		}
		Expect(found).To(BeTrue(), "manifest must render a ClusterRole")
		return cr
	}

	It("grants exactly the fleet read and policy-context capabilities on kubernaut.ai/tools", func() {
		cr := decodeClusterRole(manifest())
		Expect(cr.Rules).To(HaveLen(1), "the console cluster-reader role must have exactly one rule")
		Expect(cr.Rules[0].APIGroups).To(ConsistOf("kubernaut.ai"))
		Expect(cr.Rules[0].Resources).To(ConsistOf("tools"))
		Expect(cr.Rules[0].Verbs).To(ConsistOf("use"))
		// AC-6: the capability set is pinned exactly -- any addition or
		// removal must be a deliberate contract change, not drift.
		Expect(cr.Rules[0].ResourceNames).To(ConsistOf(
			"kubernaut_list_fleet_clusters",
			"kubernaut_get_fleet_cluster",
			"kubernaut_read_policy_context",
		))
	})

	It("binds the role to the group and grants no other verbs or resources (deny-by-default)", func() {
		var crb rbacv1.ClusterRoleBinding
		found := false
		for _, doc := range strings.Split(manifest(), "---") {
			doc = strings.TrimSpace(doc)
			if !strings.Contains(doc, "kind: ClusterRoleBinding") {
				continue
			}
			Expect(found).To(BeFalse(), "manifest must render exactly one ClusterRoleBinding")
			found = true
			Expect(yaml.NewYAMLOrJSONDecoder(strings.NewReader(doc), 4096).Decode(&crb)).To(Succeed())
		}
		Expect(found).To(BeTrue(), "manifest must render a ClusterRoleBinding")
		Expect(crb.RoleRef.Kind).To(Equal("ClusterRole"))
		Expect(crb.RoleRef.Name).To(Equal("kubernaut-console-cluster-reader"))
		Expect(crb.Subjects).To(HaveLen(1))
		Expect(crb.Subjects[0].Kind).To(Equal("Group"))
		Expect(crb.Subjects[0].Name).To(Equal(demoGrp))
	})
})

// UT-INFRA-2782-002 (CHECKPOINT W wiring proof): both production entry
// points that qualify the console cluster-reader path must apply the
// harness-owned bindings -- the fleet E2E lane bootstrap and the manual
// make target. Runtime dispatch proof is the SAR wait inside
// BindConsoleClusterReaderRBAC itself.
var consoleClusterReaderWiringCallPattern = regexp.MustCompile(`(?m)^\s*((if err := )|(defer\s+))?(infrastructure\.)?BindConsoleClusterReaderRBAC\(`)

var _ = Describe("Console cluster-reader RBAC wiring (UT-INFRA-2782-002)", func() {
	It("the fleet E2E lane bootstrap applies the bindings", func() {
		data, err := os.ReadFile(filepath.Join(getProjectRoot(), "test", "infrastructure", "fleet_e2e.go")) //nolint:gosec // G304: known project path
		Expect(err).NotTo(HaveOccurred())
		Expect(consoleClusterReaderWiringCallPattern.FindString(string(data))).NotTo(BeEmpty(),
			"fleet_e2e.go must call BindConsoleClusterReaderRBAC (an actual call, not a comment)")
	})

	It("hack/bind-fleet-af-rbac applies the bindings", func() {
		data, err := os.ReadFile(filepath.Join(getProjectRoot(), "hack", "bind-fleet-af-rbac", "main.go")) //nolint:gosec // G304: known project path
		Expect(err).NotTo(HaveOccurred())
		Expect(consoleClusterReaderWiringCallPattern.FindString(string(data))).NotTo(BeEmpty(),
			"the manual make target must also bind the console cluster-reader capabilities")
	})
})
