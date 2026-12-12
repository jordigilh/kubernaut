/*
Copyright 2025 Jordi Gil.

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
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
)

// afPersonaGroupNamesForParity mirrors afPersonaGroupNames
// (fullpipeline_e2e_helm.go) -- the fixed, rarely-changing list of persona
// group names AF's SAR authorization recognizes. Duplicated here (rather
// than importing afPersonaGroupNames directly) only to keep this parity
// test decoupled from an unrelated file's private variable; both must stay
// in sync with the harness/demo fixture role contract (operators compose their own roles, #2716).
var afPersonaGroupNamesForParity = []string{
	"sre", "ai-orchestrator", "cicd", "observability", "l3-audit", "remediation-approver",
}

// parseClusterRoleRules reads a multi-document YAML file and returns the rules
// for the named ClusterRole. Returns nil if not found.
func parseClusterRoleRules(path, name string) ([]rbacv1.PolicyRule, error) {
	data, err := os.ReadFile(path) //nolint:gosec // G304: known project path
	if err != nil {
		return nil, err
	}
	return parseClusterRoleRulesFromYAML(data, name)
}

// parseRoleRules reads a multi-document YAML file and returns the rules for
// the named namespace-scoped Role. Returns nil if not found. Matching is on
// the decoded TypeMeta.Kind, not a substring: a "kind: Role" substring would
// also match "kind: RoleBinding".
func parseRoleRules(path, name string) ([]rbacv1.PolicyRule, error) {
	data, err := os.ReadFile(path) //nolint:gosec // G304: known project path
	if err != nil {
		return nil, err
	}
	for _, doc := range strings.Split(string(data), "---") {
		doc = strings.TrimSpace(doc)
		if doc == "" {
			continue
		}
		var role rbacv1.Role
		if err := yaml.NewYAMLOrJSONDecoder(strings.NewReader(doc), 4096).Decode(&role); err != nil {
			return nil, err
		}
		if role.Kind == "Role" && role.Name == name {
			return role.Rules, nil
		}
	}
	return nil, nil
}

// parseClusterRoleRulesFromYAML is parseClusterRoleRules' shared core, split
// out so callers already holding in-memory multi-document YAML (e.g.
// PersonaToolClusterRolesYAML's generated output) don't need a scratch file.
func parseClusterRoleRulesFromYAML(data []byte, name string) ([]rbacv1.PolicyRule, error) {
	for _, doc := range strings.Split(string(data), "---") {
		doc = strings.TrimSpace(doc)
		if doc == "" || !strings.Contains(doc, "kind: ClusterRole") {
			continue
		}
		var cr rbacv1.ClusterRole
		if err := yaml.NewYAMLOrJSONDecoder(strings.NewReader(doc), 4096).Decode(&cr); err != nil {
			return nil, err
		}
		if cr.Name == name {
			return cr.Rules, nil
		}
	}
	return nil, nil
}

// UT-INFRA-RBAC-001: Structural parity test for 02-rbac.yaml.
//
// The AF E2E lanes read the test-owned APIFrontend RBAC fixture at runtime
// (via afDeployE2ERBAC; #2551 moved the fixture under test ownership). The
// full-pipeline lane deploys the real Helm chart and does not consume this
// file. This test ensures the base file always contains the minimum RBAC
// rules the API Frontend needs to operate; if a rule is removed, this test
// catches it before the E2E suites fail with cryptic "forbidden" errors.
//
// #2827 maintainer clarification: AF must never hold cluster-scoped access
// to kubernaut.ai resources. Every kubernaut.ai rule lives in the
// namespace-scoped Role 'apifrontend' (deployed into the AF namespace);
// the ClusterRole carries only genuinely cluster-scoped grants (nodes,
// namespaces, cross-namespace triage reads, SAR/TokenReview). UT-INFRA-RBAC-004
// pins that boundary [AC-6].
var _ = Describe("AF RBAC parity (UT-INFRA-RBAC-001)", func() {
	var clusterRules []rbacv1.PolicyRule
	var roleRules []rbacv1.PolicyRule

	BeforeEach(func() {
		rbacPath := filepath.Join(getProjectRoot(), "test", "fixtures", "kubernetes", "apifrontend", "base", "02-rbac.yaml")
		var err error
		clusterRules, err = parseClusterRoleRules(rbacPath, "apifrontend")
		Expect(err).NotTo(HaveOccurred(), "02-rbac.yaml must be parseable")
		Expect(clusterRules).NotTo(BeEmpty(), "ClusterRole 'apifrontend' must have rules")
		roleRules, err = parseRoleRules(rbacPath, "apifrontend")
		Expect(err).NotTo(HaveOccurred(), "02-rbac.yaml must be parseable")
		Expect(roleRules).NotTo(BeEmpty(), "Role 'apifrontend' (namespaced kubernaut.ai grants) must have rules")
	})

	assertRulePresent := func(rules []rbacv1.PolicyRule, scope, apiGroup, resource string, verbs []string) {
		for _, rule := range rules {
			if !slices.Contains(rule.APIGroups, apiGroup) || !slices.Contains(rule.Resources, resource) {
				continue
			}
			for _, v := range verbs {
				Expect(rule.Verbs).To(ContainElement(v),
					"%s rule %s/%s must include verb %q", scope, apiGroup, resource, v)
			}
			return
		}
		Fail("02-rbac.yaml " + scope + " must contain a rule for " + apiGroup + "/" + resource)
	}

	DescribeTable("required cluster-scoped rule present",
		func(apiGroup, resource string, verbs []string) {
			assertRulePresent(clusterRules, "ClusterRole", apiGroup, resource, verbs)
		},
		Entry("events", "", "events", []string{"get", "list", "create", "patch"}),
		Entry("pods", "", "pods", []string{"get", "list"}),
		Entry("services", "", "services", []string{"get", "list"}),
		Entry("endpoints", "", "endpoints", []string{"get", "list"}),
		Entry("configmaps", "", "configmaps", []string{"get", "list"}),
		Entry("secrets", "", "secrets", []string{"get", "list"}),
		Entry("namespaces", "", "namespaces", []string{"get", "list"}),
		Entry("nodes", "", "nodes", []string{"get", "list"}),
		Entry("pvcs", "", "persistentvolumeclaims", []string{"get", "list"}),
		Entry("deployments", "apps", "deployments", []string{"get", "list"}),
		Entry("replicasets", "apps", "replicasets", []string{"get", "list"}),
		Entry("statefulsets", "apps", "statefulsets", []string{"get", "list"}),
		Entry("daemonsets", "apps", "daemonsets", []string{"get", "list"}),
		Entry("jobs", "batch", "jobs", []string{"get", "list"}),
		Entry("cronjobs", "batch", "cronjobs", []string{"get", "list"}),
		Entry("ingresses", "networking.k8s.io", "ingresses", []string{"get", "list"}),
		Entry("networkpolicies", "networking.k8s.io", "networkpolicies", []string{"get", "list"}),
		Entry("hpas", "autoscaling", "horizontalpodautoscalers", []string{"get", "list"}),
		Entry("pdbs", "policy", "poddisruptionbudgets", []string{"get", "list"}),
		Entry("leases", "coordination.k8s.io", "leases", []string{"get", "list", "watch"}),
		Entry("SAR", "authorization.k8s.io", "subjectaccessreviews", []string{"create"}),
		Entry("token reviews", "authentication.k8s.io", "tokenreviews", []string{"create"}),
	)

	DescribeTable("required namespaced kubernaut.ai rule present (Role \"apifrontend\")",
		func(apiGroup, resource string, verbs []string) {
			assertRulePresent(roleRules, "Role", apiGroup, resource, verbs)
		},
		Entry("IS CRD", "kubernaut.ai", "investigationsessions", []string{"get", "list", "watch", "create", "update", "delete"}),
		Entry("IS status", "kubernaut.ai", "investigationsessions/status", []string{"get", "update"}),
		Entry("RR CRD", "kubernaut.ai", "remediationrequests", []string{"get", "list", "watch", "create", "update", "patch"}),
		Entry("RR status", "kubernaut.ai", "remediationrequests/status", []string{"get", "update", "patch"}),
		Entry("RAR CRD", "kubernaut.ai", "remediationapprovalrequests", []string{"get", "list", "watch", "create", "update", "patch"}),
		Entry("RAR status", "kubernaut.ai", "remediationapprovalrequests/status", []string{"get", "update", "patch"}),
		Entry("aianalyses", "kubernaut.ai", "aianalyses", []string{"get", "list", "watch"}),
		Entry("IT-AF-1460-040: EA CRD", "kubernaut.ai", "effectivenessassessments", []string{"get", "list", "watch"}),
		// #2214: AgentSessionTerminalCloseReconciler watches AgentSession and
		// adds/removes its own metadata-only finalizer. This entry was missing
		// when 02-rbac.yaml drifted from operator-managed manifests/apifrontend/
		// apifrontend.yaml (CI run 32529373504, "E2E (apifrontend)"): the
		// AgentSession informer could never complete its initial List, so the
		// cache-sync timeout crashed the session controller manager mid-run.
		Entry("agentsessions (#2214)", "kubernaut.ai", "agentsessions", []string{"get", "list", "watch", "update", "patch"}),
		// #2751/#2827: the Console workflow-catalog projection reads the
		// RemediationWorkflow/ActionType CRDs namespace-scoped to the
		// controller namespace. Read-only verbs only — a future edit adding a
		// write verb here must fail review. These grants live in the
		// namespaced Role; the operator's production grants live in the
		// kubernaut-operator repo (namespaced Roles with the same read-only
		// verbs).
		Entry("workflow catalog read (#2827)", "kubernaut.ai", "remediationworkflows", []string{"get", "list", "watch"}),
		Entry("action-type descriptions (#2827)", "kubernaut.ai", "actiontypes", []string{"get", "list", "watch"}),
	)

	// UT-AUTH-014-001 [DD-AUTH-014]: the KA auth middleware SAR gate performs
	// a virtual "create services/kubernaut-agent" SAR check. The grant is
	// name-pinned (resourceNames) so it cannot be used against any other
	// Service — a plain DescribeTable row cannot express resourceNames, and
	// the generic "services" entry first-matches the triage get/list rule,
	// so this grant gets its own dedicated pin. EVERY rule granting create
	// on core services is checked, not just the first (a later unrestricted
	// rule cannot hide), and the create grant is recognized through both the
	// literal verb and a wildcard verbs "*" (CodeRabbit #2831); each such
	// rule must name exactly kubernaut-agent — no additional names.
	It("UT-AUTH-014-001 [DD-AUTH-014, AC-6]: ClusterRole grants create only on the name-pinned kubernaut-agent service", func() {
		grantsCreate := func(rule rbacv1.PolicyRule) bool {
			return slices.Contains(rule.Verbs, "create") || slices.Contains(rule.Verbs, "*")
		}
		var sarGateRules []rbacv1.PolicyRule
		for _, rule := range clusterRules {
			groupMatches := slices.Contains(rule.APIGroups, "") || slices.Contains(rule.APIGroups, "*")
			resourceMatches := slices.Contains(rule.Resources, "services") || slices.Contains(rule.Resources, "*")
			if groupMatches && resourceMatches && grantsCreate(rule) {
				sarGateRules = append(sarGateRules, rule)
			}
		}
		Expect(sarGateRules).NotTo(BeEmpty(), "02-rbac.yaml must grant the DD-AUTH-014 virtual SAR gate (create on services/kubernaut-agent)")
		for _, rule := range sarGateRules {
			Expect(rule.ResourceNames).To(ConsistOf("kubernaut-agent"),
				"AC-6: every create-on-services grant must stay name-pinned to exactly the kubernaut-agent Service (no additional names, no unrestricted create)")
		}
	})

	// UT-INFRA-RBAC-004 [AC-6]: AF must never hold cluster-scoped access to
	// kubernaut.ai resources (#2827 maintainer clarification). All kubernaut.ai
	// grants are namespaced via the Role; a rule re-added to the ClusterRole —
	// including one that reaches kubernaut.ai through a wildcard apiGroups "*"
	// or resources "*" (CodeRabbit #2831) — fails here instead of silently
	// widening AF beyond the operator's namespace-scoped posture. An explicit
	// kubernaut.ai group fails unconditionally (the invariant is "no
	// kubernaut.ai resources at cluster scope", novel resources included);
	// wildcard-group rules fail only when their resources can actually reach
	// kubernaut.ai (resource "*" or a name AF's Role grants), per the
	// resolved CodeRabbit thread's guidance not to reject every "*" group.
	It("UT-INFRA-RBAC-004 [AC-6]: the ClusterRole grants no kubernaut.ai resources", func() {
		// The kubernaut.ai resource names the Role actually grants: a
		// wildcard-group ClusterRole rule reaching any of them (or every
		// resource via "*") is cluster-scoped kubernaut.ai access.
		kubernautResources := map[string]bool{}
		for _, rule := range roleRules {
			if !slices.Contains(rule.APIGroups, "kubernaut.ai") {
				continue
			}
			for _, resource := range rule.Resources {
				kubernautResources[resource] = true
			}
		}
		for _, rule := range clusterRules {
			if slices.Contains(rule.APIGroups, "kubernaut.ai") {
				Fail(fmt.Sprintf(
					"AC-6: ClusterRole rule with explicit kubernaut.ai group found (resources %v) — kubernaut.ai grants must live only in the namespaced Role", rule.Resources))
			}
			if !slices.Contains(rule.APIGroups, "*") {
				continue
			}
			for _, resource := range rule.Resources {
				Expect(resource == "*" || kubernautResources[resource]).To(BeFalse(),
					"AC-6: wildcard-group ClusterRole rule reaches kubernaut.ai resources (resource %q) — kubernaut.ai grants must live only in the namespaced Role", resource)
			}
		}
	})

	// IT-AF-1409-008 [AC-6]: #1409's takeover-path context-reconstruction fetch
	// (ka_investigate_mcp.go's resolveInvestigationRR) relies on a client.Get()
	// against RemediationRequest. This regression-pins that every Role rule
	// matching remediationrequests carries only verbs from AF's sanctioned
	// set (get, list, watch, create, update, patch), checked across EVERY
	// matching rule including wildcard matches. A positive allowlist is used
	// because a literal "delete" check is bypassable by both the wildcard
	// verb ("*") and deletecollection (DeleteAllOf) — the same exhaustiveness
	// class CodeRabbit flagged twice (CodeRabbit #2831).
	// #2827: remediationrequests is a kubernaut.ai resource, so the grant
	// lives in the namespaced Role, not the ClusterRole.
	It("IT-AF-1409-008: AC-6 — Role grants only sanctioned verbs (incl. get, never delete) on remediationrequests", func() {
		ruleMatches := func(rule rbacv1.PolicyRule) bool {
			groupMatches := slices.Contains(rule.APIGroups, "kubernaut.ai") || slices.Contains(rule.APIGroups, "*")
			resourceMatches := slices.Contains(rule.Resources, "remediationrequests") || slices.Contains(rule.Resources, "*")
			return groupMatches && resourceMatches
		}
		sanctionedVerbs := map[string]bool{
			"get": true, "list": true, "watch": true, "create": true, "update": true, "patch": true,
		}
		found, grantsGet := false, false
		for _, rule := range roleRules {
			if !ruleMatches(rule) {
				continue
			}
			found = true
			for _, verb := range rule.Verbs {
				Expect(sanctionedVerbs[verb]).To(BeTrue(),
					"AC-6: AF holds an unsanctioned verb %q on remediationrequests (rule verbs %v) — delete, deletecollection and wildcard verbs must never appear", verb, rule.Verbs)
			}
			if slices.Contains(rule.Verbs, "get") {
				grantsGet = true
			}
		}
		Expect(found).To(BeTrue(), "02-rbac.yaml Role 'apifrontend' must contain a rule for kubernaut.ai/remediationrequests")
		Expect(grantsGet).To(BeTrue(),
			"AC-6: least privilege — AF's takeover-path client.Get() fetch requires the 'get' verb on remediationrequests")
	})
})

// IT-RBAC-2588-001: The rendered operator manager role must contain the
// permissions required by the system-owned cancellation path. This is the
// static half of the RBAC/SAR check; deployed qualification supplies the live
// ServiceAccount SAR evidence.
var _ = Describe("Issue #2588 manager RBAC", func() {
	var rules []rbacv1.PolicyRule

	BeforeEach(func() {
		var err error
		rules, err = parseClusterRoleRules(filepath.Join(getProjectRoot(), "config", "rbac", "role.yaml"), "manager-role")
		Expect(err).NotTo(HaveOccurred(), "rendered manager role must be parseable")
		Expect(rules).NotTo(BeEmpty(), "rendered manager role must have rules")
	})

	DescribeTable("required cancellation permission is rendered",
		func(apiGroup, resource string, verbs []string) {
			for _, rule := range rules {
				if !slices.Contains(rule.APIGroups, apiGroup) || !slices.Contains(rule.Resources, resource) {
					continue
				}
				for _, verb := range verbs {
					Expect(rule.Verbs).To(ContainElement(verb),
						"manager-role %s/%s must include verb %q", apiGroup, resource, verb)
				}
				return
			}
			Fail("manager-role must contain a rule for " + apiGroup + "/" + resource)
		},
		Entry("RR metadata and cancellation finalizer", "kubernaut.ai", "remediationrequests", []string{"get", "list", "watch", "update", "patch", "delete"}),
		Entry("RR status", "kubernaut.ai", "remediationrequests/status", []string{"get", "update", "patch"}),
		Entry("RR finalizers", "kubernaut.ai", "remediationrequests/finalizers", []string{"update"}),
		Entry("RAR metadata", "kubernaut.ai", "remediationapprovalrequests", []string{"get", "list", "watch", "create", "update", "patch"}),
		Entry("RAR status", "kubernaut.ai", "remediationapprovalrequests/status", []string{"get", "update", "patch"}),
	)
})

// IT-RO-2564-004: The deployed generated ClusterRole and the inline RO E2E
// fixture must grant the same narrow RAR permissions. In particular, neither
// fixture may grant delete on remediationapprovalrequests: lifecycle cleanup
// is protected by the RAR finalizer and parent-state safety checks.
var _ = Describe("RO RAR RBAC parity (IT-RO-2564-004)", func() {
	It("keeps generated and inline RAR permissions fail-closed", func() {
		generatedPath := filepath.Join(getProjectRoot(), "config", "rbac", "role.yaml")
		generatedRules, err := parseClusterRoleRules(generatedPath, "manager-role")
		Expect(err).NotTo(HaveOccurred(), "generated manager role must be parseable")

		inlineRules, err := parseClusterRoleRulesFromYAML(
			[]byte(roRBACManifest()), "remediationorchestrator-controller")
		Expect(err).NotTo(HaveOccurred(), "inline RO RBAC fixture must be parseable")

		assertRARRule := func(rules []rbacv1.PolicyRule, resource string, requiredVerbs []string) {
			var matching []rbacv1.PolicyRule
			for _, rule := range rules {
				if slices.Contains(rule.APIGroups, "kubernaut.ai") && slices.Contains(rule.Resources, resource) {
					matching = append(matching, rule)
				}
			}
			Expect(matching).NotTo(BeEmpty(), "RBAC must contain kubernaut.ai/%s", resource)
			for _, rule := range matching {
				for _, verb := range requiredVerbs {
					Expect(rule.Verbs).To(ContainElement(verb),
						"RBAC rule for kubernaut.ai/%s must include %q", resource, verb)
				}
				Expect(rule.Verbs).NotTo(ContainElement("delete"),
					"RAR safety rule for kubernaut.ai/%s must not grant delete", resource)
			}
		}

		for _, rules := range [][]rbacv1.PolicyRule{generatedRules, inlineRules} {
			assertRARRule(rules, "remediationapprovalrequests", []string{"get", "list", "watch", "create", "update", "patch"})
			assertRARRule(rules, "remediationapprovalrequests/status", []string{"get", "update", "patch"})
			assertRARRule(rules, "remediationapprovalrequests/finalizers", []string{"update"})
		}
	})
})

// IT-AA-2575-004 [BR-AI-009, AC-6]: AIAnalysis verifies the selected workflow
// through the trusted catalog before persisting the result. The direct AIAnalysis
// E2E manifest and generated controller RBAC must both retain read-only catalog
// access so that this verification cannot fail with an authorization error.
var _ = Describe("AIAnalysis RBAC parity (IT-AA-2575-004)", func() {
	It("grants read-only RemediationWorkflow access in generated and direct E2E RBAC", func() {
		generatedPath := filepath.Join(getProjectRoot(), "config", "rbac", "role.yaml")
		generatedRules, err := parseClusterRoleRules(generatedPath, "manager-role")
		Expect(err).NotTo(HaveOccurred(), "generated manager role must be parseable")

		inlineRules, err := parseClusterRoleRulesFromYAML(
			[]byte(aiAnalysisControllerRBACManifest()), "aianalysis-controller")
		Expect(err).NotTo(HaveOccurred(), "direct AIAnalysis RBAC fixture must be parseable")

		for name, rules := range map[string][]rbacv1.PolicyRule{
			"generated controller RBAC":  generatedRules,
			"direct AIAnalysis E2E RBAC": inlineRules,
		} {
			var matching []rbacv1.PolicyRule
			for _, rule := range rules {
				if slices.Contains(rule.APIGroups, "kubernaut.ai") && slices.Contains(rule.Resources, "remediationworkflows") {
					matching = append(matching, rule)
				}
			}
			Expect(matching).NotTo(BeEmpty(), "%s must contain a RemediationWorkflow rule", name)
			for _, rule := range matching {
				Expect(rule.Verbs).To(ContainElements("get", "list", "watch"),
					"%s RemediationWorkflow rule must grant catalog reads", name)
			}
		}

		var directRule *rbacv1.PolicyRule
		for i := range inlineRules {
			if slices.Contains(inlineRules[i].APIGroups, "kubernaut.ai") && slices.Contains(inlineRules[i].Resources, "remediationworkflows") {
				directRule = &inlineRules[i]
				break
			}
		}
		Expect(directRule).NotTo(BeNil())
		Expect(directRule.Verbs).To(ConsistOf("get", "list", "watch"),
			"direct AIAnalysis E2E access must remain read-only")
	})

	// IT-AA-2588-003 [BR-2588]: the AIAnalysis controller watches parent
	// RemediationRequests to cascade cancellation. Without read access the
	// informer cannot synchronize, controller-runtime exhausts its 2-minute
	// cache-sync timeout, and the manager exits (E2E crash loop, run 43913953987).
	// The generated shared manager role may contain additional controller verbs;
	// the direct AIAnalysis E2E role is the exact read-only least-privilege check.
	It("grants generated parent-read permissions and exact direct E2E read-only access", func() {
		generatedPath := filepath.Join(getProjectRoot(), "config", "rbac", "role.yaml")
		generatedRules, err := parseClusterRoleRules(generatedPath, "manager-role")
		Expect(err).NotTo(HaveOccurred(), "generated manager role must be parseable")

		inlineRules, err := parseClusterRoleRulesFromYAML(
			[]byte(aiAnalysisControllerRBACManifest()), "aianalysis-controller")
		Expect(err).NotTo(HaveOccurred(), "direct AIAnalysis RBAC fixture must be parseable")

		var generatedMatching []rbacv1.PolicyRule
		for _, rule := range generatedRules {
			if slices.Contains(rule.APIGroups, "kubernaut.ai") && slices.Contains(rule.Resources, "remediationrequests") {
				generatedMatching = append(generatedMatching, rule)
			}
		}
		Expect(generatedMatching).NotTo(BeEmpty(), "generated controller RBAC must contain a RemediationRequest rule")
		for _, rule := range generatedMatching {
			Expect(rule.Verbs).To(ContainElements("get", "list", "watch"),
				"generated controller RemediationRequest access must include parent reads")
		}

		var directMatching []rbacv1.PolicyRule
		for _, rule := range inlineRules {
			if slices.Contains(rule.APIGroups, "kubernaut.ai") && slices.Contains(rule.Resources, "remediationrequests") {
				directMatching = append(directMatching, rule)
			}
		}
		Expect(directMatching).NotTo(BeEmpty(), "direct AIAnalysis E2E RBAC must contain a RemediationRequest rule")
		for _, rule := range directMatching {
			Expect(rule.Verbs).To(ConsistOf("get", "list", "watch"),
				"direct AIAnalysis RemediationRequest access must remain read-only")
		}
	})
})

// IT-RO-2575-005 [BR-ORCH-025/026, AC-6]: RemediationOrchestrator verifies the
// selected workflow against the trusted catalog before approval or execution.
// Generated controller RBAC and the direct RO E2E manifest must both retain
// read-only catalog access so verification cannot fail with an authorization
// error.
var _ = Describe("RO RBAC parity (IT-RO-2575-005)", func() {
	It("grants read-only RemediationWorkflow access in generated and direct E2E RBAC", func() {
		generatedPath := filepath.Join(getProjectRoot(), "config", "rbac", "role.yaml")
		generatedRules, err := parseClusterRoleRules(generatedPath, "manager-role")
		Expect(err).NotTo(HaveOccurred(), "generated manager role must be parseable")

		inlineRules, err := parseClusterRoleRulesFromYAML(
			[]byte(roRBACManifest()), "remediationorchestrator-controller")
		Expect(err).NotTo(HaveOccurred(), "direct RO RBAC fixture must be parseable")

		for name, rules := range map[string][]rbacv1.PolicyRule{
			"generated controller RBAC": generatedRules,
			"direct RO E2E RBAC":        inlineRules,
		} {
			var matching []rbacv1.PolicyRule
			for _, rule := range rules {
				if slices.Contains(rule.APIGroups, "kubernaut.ai") && slices.Contains(rule.Resources, "remediationworkflows") {
					matching = append(matching, rule)
				}
			}
			Expect(matching).NotTo(BeEmpty(), "%s must contain a RemediationWorkflow rule", name)
			for _, rule := range matching {
				Expect(rule.Verbs).To(ContainElements("get", "list", "watch"),
					"%s RemediationWorkflow rule must grant catalog reads", name)
			}
		}

		var directRule *rbacv1.PolicyRule
		for i := range inlineRules {
			if slices.Contains(inlineRules[i].APIGroups, "kubernaut.ai") && slices.Contains(inlineRules[i].Resources, "remediationworkflows") {
				directRule = &inlineRules[i]
				break
			}
		}
		Expect(directRule).NotTo(BeNil())
		Expect(directRule.Verbs).To(ConsistOf("get", "list", "watch"),
			"direct RO E2E access must remain read-only")
	})

})

// UT-INFRA-RBAC-002: Structural parity test for PersonaToolClusterRolesYAML.
//
// Incident (2026-08-03): #1869/#1884 added kubernaut_get_approval_request and
// kubernaut_complete_no_action to the sre persona (plus other
// tools added over #1367/#1372's history for other personas), but
// PersonaToolClusterRolesYAML's hand-copied tool-list literals silently
// drifted out of sync for 5 of 6 personas -- with zero build/lint signal,
// because both sides compiled and ran fine independently. This left
// test/e2e/apifrontend/interactive_wiring_e2e_test.go's E2E-KA-1418-001/002
// (which call kubernaut_complete_no_action as the sre persona through AF's
// real /mcp endpoint) failing on SAR denial in that suite's Kind cluster.
//
// #2702 (kubernaut-operator#682): the operator no longer renders persona
// ClusterRoles, so LoadPersonaTools's lists are now the sole authority for
// harness-applied persona RBAC and deliberately duplicate the operator's
// former persona lists. This test pins that duplication as a test contract:
// PersonaToolClusterRolesYAML's generated tool set must exactly match
// LoadPersonaTools, so any future persona/tool change that isn't reflected
// in both places fails CI instead of silently breaking the AF-only E2E
// suite.
var _ = Describe("AF persona tool RBAC parity (UT-INFRA-RBAC-002)", func() {
	var (
		personaTools  map[string][]string
		generatedYAML string
	)

	BeforeEach(func() {
		var err error
		personaTools, err = LoadPersonaTools()
		Expect(err).NotTo(HaveOccurred(), "harness persona tool contract must load")
		Expect(personaTools).NotTo(BeEmpty(), "operator qualification must define at least one persona")

		generatedYAML, err = PersonaToolClusterRolesYAML()
		Expect(err).NotTo(HaveOccurred(), "PersonaToolClusterRolesYAML must succeed")
	})

	DescribeTable("generated ClusterRole tool set matches the fixture role contract",
		func(persona string) {
			expectedTools, ok := personaTools[persona]
			Expect(ok).To(BeTrue(), "harness persona tool contract must define persona %q", persona)

			rules, err := parseClusterRoleRulesFromYAML([]byte(generatedYAML), "kubernaut-tool-"+persona)
			Expect(err).NotTo(HaveOccurred())
			Expect(rules).NotTo(BeEmpty(), "generated ClusterRole kubernaut-tool-%s must have rules", persona)

			var actualTools []string
			for _, r := range rules {
				actualTools = append(actualTools, r.ResourceNames...)
			}
			Expect(actualTools).To(ConsistOf(toAnySlice(expectedTools)...),
				"kubernaut-tool-%s ClusterRole tool set drifted from the harness fixture role contract.%s -- "+
					"PersonaToolClusterRolesYAML must derive from LoadPersonaTools", persona, persona)
		},
		Entry("sre", "sre"),
		Entry("ai-orchestrator", "ai-orchestrator"),
		Entry("cicd", "cicd"),
		Entry("observability", "observability"),
		Entry("l3-audit", "l3-audit"),
		Entry("remediation-approver", "remediation-approver"),
	)

	It("covers every persona group name AF's SAR authorization recognizes", func() {
		for _, name := range afPersonaGroupNamesForParity {
			Expect(personaTools).To(HaveKey(name),
				"harness persona tool contract must define persona %q referenced by afPersonaGroupNames", name)
		}
	})
})

// toAnySlice adapts a []string to []interface{} for Gomega's ConsistOf,
// which needs variadic interface{} elements rather than a typed slice.
func toAnySlice(s []string) []interface{} {
	out := make([]interface{}, len(s))
	for i, v := range s {
		out[i] = v
	}
	return out
}

var _ = Describe("IT-AF-1460-021: StatusHandler production wiring", func() {
	It("StatusHandler is constructed in cmd/apifrontend/main.go", func() {
		mainPath := filepath.Join(getProjectRoot(), "cmd", "apifrontend", "main.go")
		data, err := os.ReadFile(mainPath) //nolint:gosec // G304: known project path
		Expect(err).NotTo(HaveOccurred())
		Expect(string(data)).To(ContainSubstring("NewStatusHandler"),
			"cmd/apifrontend/main.go must construct StatusHandler")
		Expect(string(data)).To(ContainSubstring("StatusHandler:"),
			"cmd/apifrontend/main.go must wire StatusHandler into RouterConfig")
	})
})
