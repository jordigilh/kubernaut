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

// UT-INFRA-2833-001 [BR-API-021, BR-AUDIT-005, AC-6]: the #2833
// harness-owned execution-history-reader RBAC manifest pins the E2E
// qualification contract — the reader grants EXACTLY the two
// audit-reconstruction read capabilities, distinct from the live #2766
// execution-read capabilities (a live grant must never widen a
// reconstruction read and vice versa), and binds its group externally.
var _ = Describe("Console execution-history-reader RBAC manifests (UT-INFRA-2833-001)", func() {
	decodeHistory := func(manifest string) []rbacv1.ClusterRole {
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

	grantedHistoryNames := func(role rbacv1.ClusterRole) []string {
		var names []string
		for _, rule := range role.Rules {
			names = append(names, rule.ResourceNames...)
		}
		return names
	}

	It("grants exactly the two distinct reconstruction history capabilities", func() {
		roles := decodeHistory(BuildConsoleExecutionHistoryReaderRBACManifest("sre"))
		Expect(roles).To(HaveLen(1))
		Expect(grantedHistoryNames(roles[0])).To(ConsistOf(
			"kubernaut_list_workflow_execution_history",
			"kubernaut_get_workflow_execution_history",
		))
		Expect(roles[0].Name).To(Equal("kubernaut-console-execution-history-reader"))
	})

	It("grants no live execution-read, tool, target-resource or other console-read capability", func() {
		roles := decodeHistory(BuildConsoleExecutionHistoryReaderRBACManifest("sre"))
		Expect(roles).To(HaveLen(1))
		granted := grantedHistoryNames(roles[0])
		Expect(granted).NotTo(ContainElement("kubernaut_list_workflow_executions"), "the live list capability must not ride along with the history reader")
		Expect(granted).NotTo(ContainElement("kubernaut_get_workflow_execution"))
		for _, rule := range roles[0].Rules {
			Expect(rule.Verbs).To(ConsistOf("use"))
			Expect(rule.Resources).To(ConsistOf("tools"))
			Expect(rule.APIGroups).To(ConsistOf("kubernaut.ai"))
		}
	})

	It("keeps the history-reader and live-reader role sets disjoint (deny-by-default split)", func() {
		liveRoles := decodeHistory(BuildConsoleExecutionReaderRBACManifest("sre"))
		historyRoles := decodeHistory(BuildConsoleExecutionHistoryReaderRBACManifest("sre"))
		Expect(liveRoles).To(HaveLen(1))
		Expect(historyRoles).To(HaveLen(1))
		intersection := intersectionOf(grantedHistoryNames(liveRoles[0]), grantedHistoryNames(historyRoles[0]))
		Expect(intersection).To(BeEmpty(), "the live and reconstruction capability grants must be disjoint (AC-6, ASVS V4.1)")
	})
})

func intersectionOf(a, b []string) []string {
	lookup := map[string]bool{}
	for _, value := range a {
		lookup[value] = true
	}
	var intersection []string
	for _, value := range b {
		if lookup[value] {
			intersection = append(intersection, value)
		}
	}
	return intersection
}
