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
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
)

// UT-INFRA-2757-001 [BR-API-021, AC-6]: the #2757 harness-owned
// remediation-case-reader and investigative-only RBAC manifests pin the
// qualification contract the fleet E2E lane applies — the reader grants
// exactly the two console capabilities, the investigative-only persona
// grants exactly the three investigative agent tools and no console-read
// capability, and both bind their group externally.
var _ = Describe("Console remediation-case RBAC manifests (UT-INFRA-2757-001)", func() {
	decode := func(manifest string) []rbacv1.ClusterRole {
		var roles []rbacv1.ClusterRole
		for _, doc := range splitYAMLDocs(manifest) {
			if doc == "" {
				continue
			}
			var role rbacv1.ClusterRole
			ExpectWithOffset(1, yaml.Unmarshal([]byte(doc), &role)).To(Succeed())
			if role.Kind == "ClusterRole" {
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

	It("grants exactly the two Console remediation-case read capabilities", func() {
		roles := decode(BuildConsoleRemediationCaseReaderRBACManifest("sre"))
		Expect(roles).To(HaveLen(1))
		Expect(grantedNames(roles[0])).To(ConsistOf(
			"kubernaut_list_remediation_cases",
			"kubernaut_get_remediation_case",
		))
		Expect(roles[0].Name).To(Equal("kubernaut-console-remediation-case-reader"))
	})

	It("grants the investigative-only persona exactly the investigative tools and no console read", func() {
		manifest := BuildConsoleInvestigativeOnlyRBACManifest("remediation-approver")
		roles := decode(manifest)
		Expect(roles).To(HaveLen(1))
		Expect(roles[0].Name).To(Equal("kubernaut-console-investigative-only"))
		names := grantedNames(roles[0])
		Expect(names).To(ConsistOf(
			"kubernaut_list_alerts",
			"kubernaut_get_alert_details",
			"kubernaut_investigate_alert",
		), "the persona's investigative authority is positively granted")
		Expect(names).NotTo(ContainElement("kubernaut_list_remediation_cases"))
		Expect(names).NotTo(ContainElement("kubernaut_get_remediation_case"))

		Expect(manifest).To(ContainSubstring("name: remediation-approver"))
		Expect(manifest).To(ContainSubstring("name: kubernaut-console-investigative-only-remediation-approver-binding"))

		By("The built manifest's role surface verifies clean")
		Expect(verifyInvestigativeOnlyRoleSurface(&roles[0])).To(Succeed())
	})

	It("rejects an unexpected rule shape, not just a missing grant (#2763 review finding 9)", func() {
		By("A console-read rule with verbs [use, get] must fail verification, not be skipped")
		extraVerbs := &rbacv1.ClusterRole{
			Rules: append(decode(BuildConsoleInvestigativeOnlyRBACManifest("remediation-approver"))[0].Rules, rbacv1.PolicyRule{
				APIGroups:     []string{"kubernaut.ai"},
				Resources:     []string{"tools"},
				Verbs:         []string{"use", "get"},
				ResourceNames: []string{"kubernaut_list_remediation_cases"},
			}),
		}
		err := verifyInvestigativeOnlyRoleSurface(extraVerbs)
		Expect(err).To(MatchError(ContainSubstring("unexpected rule")), "an extra rule with a wider verb set must fail, not pass")

		By("An extra grant on the expected surface still fails the exact-set check")
		extraGrant := &rbacv1.ClusterRole{
			Rules: append(decode(BuildConsoleInvestigativeOnlyRBACManifest("remediation-approver"))[0].Rules, rbacv1.PolicyRule{
				APIGroups:     []string{"kubernaut.ai"},
				Resources:     []string{"tools"},
				Verbs:         []string{"use"},
				ResourceNames: []string{"kubernaut_get_remediation_case"},
			}),
		}
		err = verifyInvestigativeOnlyRoleSurface(extraGrant)
		Expect(err).To(MatchError(ContainSubstring("console-read capability")), "an extra console-read grant must fail")

		By("A rule on a different resource must fail too")
		foreignResource := &rbacv1.ClusterRole{
			Rules: append(decode(BuildConsoleInvestigativeOnlyRBACManifest("remediation-approver"))[0].Rules, rbacv1.PolicyRule{
				APIGroups: []string{""},
				Resources: []string{"pods"},
				Verbs:     []string{"get"},
			}),
		}
		err = verifyInvestigativeOnlyRoleSurface(foreignResource)
		Expect(err).To(MatchError(ContainSubstring("unexpected rule")))

		By("A kubernaut.ai/tools/use rule with no resourceNames must fail — it grants every capability")
		emptyNames := &rbacv1.ClusterRole{
			Rules: append(decode(BuildConsoleInvestigativeOnlyRBACManifest("remediation-approver"))[0].Rules, rbacv1.PolicyRule{
				APIGroups: []string{"kubernaut.ai"},
				Resources: []string{"tools"},
				Verbs:     []string{"use"},
			}),
		}
		err = verifyInvestigativeOnlyRoleSurface(emptyNames)
		Expect(err).To(MatchError(ContainSubstring("no resourceNames")), "a nameless grant widens to every capability including console reads")
	})
})

// splitYAMLDocs splits a multi-document YAML manifest on --- separators.
func splitYAMLDocs(manifest string) []string {
	docs := make([]string, 0, 4)
	for _, doc := range strings.Split(manifest, "---\n") {
		if strings.TrimSpace(doc) == "" {
			continue
		}
		docs = append(docs, doc)
	}
	return docs
}
