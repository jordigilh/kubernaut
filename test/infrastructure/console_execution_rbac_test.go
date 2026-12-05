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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
)

// clusterRoleKind avoids pushing the package's "ClusterRole" literal count
// over the goconst threshold (the pre-existing rbac files carry two).
const clusterRoleKind = "ClusterRole"

// UT-INFRA-2766-001 [BR-API-021, AC-6]: the #2766 harness-owned
// execution-reader RBAC manifest pins the qualification contract the E2E
// lane applies — the reader grants exactly the two console execution-read
// capabilities (distinct from approval, audit and catalog rights) and
// binds its group externally.
var _ = Describe("Console execution-reader RBAC manifests (UT-INFRA-2766-001)", func() {
	decode := func(manifest string) []rbacv1.ClusterRole {
		var roles []rbacv1.ClusterRole
		for _, doc := range splitYAMLDocs(manifest) {
			if doc == "" {
				continue
			}
			var role rbacv1.ClusterRole
			ExpectWithOffset(1, yaml.Unmarshal([]byte(doc), &role)).To(Succeed())
			if role.Kind == clusterRoleKind {
				roles = append(roles, role)
			}
		}
		return roles
	}

	grantedNames := func(role rbacv1.ClusterRole) []string {
		var names []string
		for _, rule := range role.Rules {
			names = append(names, rule.ResourceNames...)
		}
		return names
	}

	It("grants exactly the two Console execution-history read capabilities", func() {
		roles := decode(BuildConsoleExecutionReaderRBACManifest("sre"))
		Expect(roles).To(HaveLen(1))
		Expect(grantedNames(roles[0])).To(ConsistOf(
			"kubernaut_list_workflow_executions",
			"kubernaut_get_workflow_execution",
		))
		Expect(roles[0].Name).To(Equal("kubernaut-console-execution-reader"))
	})

	It("grants no tool, target-resource or other console-read capability", func() {
		roles := decode(BuildConsoleExecutionReaderRBACManifest("sre"))
		Expect(roles).To(HaveLen(1))
		for _, rule := range roles[0].Rules {
			Expect(rule.Verbs).To(ConsistOf("use"))
			Expect(rule.Resources).To(ConsistOf("tools"))
			Expect(rule.APIGroups).To(ConsistOf("kubernaut.ai"))
		}
	})
})
