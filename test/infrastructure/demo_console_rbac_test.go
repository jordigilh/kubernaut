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
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
)

// Issue #2703 (umbrella #2701, operator kubernaut-operator#682): after the
// operator RBAC decoupling the Kubernaut CR no longer accepts
// spec.apiFrontend.rbac.roleBindings or consoleAccessGroups, the operator
// renders roles only (console-access, console-reader,
// console-inventory-reader -- all deliberately unbound), and the six built-in
// persona ClusterRoles are gone. The demo owns role composition and external
// bindings as its SOP. These tests pin that contract.
//
// Business requirement: BR-PLATFORM-014 (demo CR contract). Control
// objectives: FedRAMP AC-6 (least privilege -- capability SARs are
// deny-by-default, so a capability exists only where a demo-owned role grants
// it), SOC2 CC6.1 (logical access controls are external to the platform CR).

func decodeClusterRoleBindings(data string) []rbacv1.ClusterRoleBinding {
	var crbs []rbacv1.ClusterRoleBinding
	for _, doc := range strings.Split(data, "---") {
		doc = strings.TrimSpace(doc)
		if doc == "" || !strings.Contains(doc, "kind: ClusterRoleBinding") {
			continue
		}
		var crb rbacv1.ClusterRoleBinding
		Expect(yaml.NewYAMLOrJSONDecoder(strings.NewReader(doc), 4096).Decode(&crb)).To(Succeed())
		crbs = append(crbs, crb)
	}
	return crbs
}

// UT-INFRA-2703-001 [BR-PLATFORM-014, AC-6]: the demo console RBAC manifest
// binds exactly the three operator-rendered, deliberately-unbound ClusterRoles
// to the demo IdP group and adds no roles and no extra grants of its own --
// the roles-only model means a binding is the only demo-owned authorization
// artifact, and every capability SAR stays deny-by-default without it.
var _ = Describe("Demo console RBAC manifest (UT-INFRA-2703-001)", func() {
	const (
		demoNS   = "kubernaut-system"
		demoGrp  = "sre"
		crbCount = 3
	)

	manifest := func() []rbacv1.ClusterRoleBinding {
		return decodeClusterRoleBindings(BuildDemoConsoleRBACManifest(demoNS, demoGrp))
	}

	It("binds exactly the operator-rendered console roles to the demo group", func() {
		crbs := manifest()
		Expect(crbs).To(HaveLen(crbCount))
		roleRefs := map[string]string{}
		for _, crb := range crbs {
			Expect(crb.RoleRef.Kind).To(Equal("ClusterRole")) // BR-PLATFORM-014: operator-rendered role
			Expect(crb.Subjects).To(HaveLen(1))
			Expect(crb.Subjects[0].Kind).To(Equal("Group")) // BR-PLATFORM-014: external IdP group binding
			Expect(crb.Subjects[0].Name).To(Equal(demoGrp))
			roleRefs[crb.RoleRef.Name] = crb.Name
		}
		Expect(roleRefs).To(HaveKey("kubernaut-console-access"))
		Expect(roleRefs).To(HaveKey("kubernaut-console-reader"))
		Expect(roleRefs).To(HaveKey("kubernaut-console-inventory-reader"))
	})

	It("grants nothing itself: bindings only, never roles (deny-by-default AC-6)", func() {
		Expect(BuildDemoConsoleRBACManifest(demoNS, demoGrp)).NotTo(ContainSubstring("\nkind: ClusterRole\n"),
			"the demo must not render ClusterRoles for console access; the operator owns the roles")
	})
})

// UT-INFRA-2703-002 [BR-PLATFORM-014]: the rendered demo Kubernaut CR must
// stay compatible with the post-#682 CRD: no roleBindings, no
// consoleAccessGroups -- role composition is the demo operator's SOP, applied
// as external ClusterRoleBindings after reconciliation.
var _ = Describe("Demo CR roles-only compatibility (UT-INFRA-2703-002)", func() {
	It("renders no removed RBAC CRD fields and enables the console-access gate", func() {
		opts := buildDemoOperatorCROptions(DemoHelmOptions{
			LLMProvider: "openai", LLMModel: "mock-model", LLMEndpoint: "http://mock-llm.kubernaut-system.svc.cluster.local:8080",
		}, nil)
		Expect(opts.ConsoleAccessAuthorizationCheckEnabled).NotTo(BeNil())
		Expect(*opts.ConsoleAccessAuthorizationCheckEnabled).To(BeTrue(),
			"the demo binds console-access externally, so the gate's authorization check must be enforced")

		manifest, err := BuildKubernautCRManifest(opts)
		Expect(err).NotTo(HaveOccurred())
		Expect(manifest).NotTo(ContainSubstring("roleBindings"),
			"the post-#682 CRD rejects spec.apiFrontend.rbac.roleBindings")
		Expect(manifest).NotTo(ContainSubstring("consoleAccessGroups"),
			"the post-#682 CRD rejects spec.apiFrontend.rbac.consoleAccessGroups")
		Expect(manifest).To(ContainSubstring("consoleAccessAuthorizationCheckEnabled: true"))
	})
})

// UT-INFRA-2703-003 [BR-PLATFORM-014]: the static Fleet qualification CR
// fixture must not carry fields the post-#682 CRD rejects.
var _ = Describe("Fleet CR fixture roles-only compatibility (UT-INFRA-2703-003)", func() {
	It("contains no removed RBAC CRD fields", func() {
		data, err := os.ReadFile(filepath.Join(getProjectRoot(), "test", "fixtures", "operator", "kubernaut-fleet.yaml")) //nolint:gosec // G304: known project path
		Expect(err).NotTo(HaveOccurred())

		var fixture struct {
			Spec struct {
				APIFrontend struct {
					RBAC map[string]any `yaml:"rbac"`
				} `yaml:"apiFrontend"`
			} `yaml:"spec"`
		}
		Expect(yaml.NewYAMLOrJSONDecoder(strings.NewReader(string(data)), 4096).Decode(&fixture)).To(Succeed())
		Expect(fixture.Spec.APIFrontend.RBAC).NotTo(HaveKey("roleBindings"),
			"kubernaut-fleet.yaml must not set spec.apiFrontend.rbac.roleBindings (removed by operator #682)")
		Expect(fixture.Spec.APIFrontend.RBAC).NotTo(HaveKey("consoleAccessGroups"),
			"kubernaut-fleet.yaml must not set spec.apiFrontend.rbac.consoleAccessGroups (removed by operator #682)")
	})
})

// UT-INFRA-2703-004 [AC-6]: the demo-owned example tool-role manifest (the
// human SOP artifact) and the automated harness path must grant the same
// tool set: the manifest is parity-tested against the shared fixture role
// contract (LoadPersonaTools, which the harness applies via
// PersonaToolClusterRolesYAML/BindAFPersonaRBAC) AND against the rendered
// harness output itself, so automated/manual drift fails CI. Since #2713
// unified the alert tool name, alert-capable example roles hold the single
// canonical names (kubernaut_list_alerts/kubernaut_get_alert_details):
// one grant authorizes the capability on both the A2A and raw MCP
// surfaces.
var _ = Describe("Demo example tool role manifest parity (UT-INFRA-2703-004)", func() {
	const manifestPath = "test/fixtures/demo/rbac/example-tool-roles.yaml"

	alertCapableRoles := map[string]bool{"sre": true, "ai-orchestrator": true}

	It("covers every example role with a ClusterRole and an external group binding", func() {
		data, err := os.ReadFile(filepath.Join(getProjectRoot(), manifestPath)) //nolint:gosec // G304: known project path
		Expect(err).NotTo(HaveOccurred())

		personaTools, err := LoadPersonaTools()
		Expect(err).NotTo(HaveOccurred())

		renderedYAML, err := PersonaToolClusterRolesYAML()
		Expect(err).NotTo(HaveOccurred(), "the automated path must render from the same contract")

		var crbs []rbacv1.ClusterRoleBinding
		rolesByPersona := map[string]bool{}
		for _, doc := range strings.Split(string(data), "---") {
			doc = strings.TrimSpace(doc)
			if doc == "" {
				continue
			}
			if strings.Contains(doc, "kind: ClusterRoleBinding") {
				var crb rbacv1.ClusterRoleBinding
				Expect(yaml.NewYAMLOrJSONDecoder(strings.NewReader(doc), 4096).Decode(&crb)).To(Succeed())
				crbs = append(crbs, crb)
				continue
			}
			if !strings.Contains(doc, "kind: ClusterRole") {
				continue // leading comment block / separator
			}
			var cr rbacv1.ClusterRole
			Expect(yaml.NewYAMLOrJSONDecoder(strings.NewReader(doc), 4096).Decode(&cr)).To(Succeed())
			Expect(cr.Rules).To(HaveLen(1), "persona role %s must have exactly one rule", cr.Name)
			Expect(cr.Rules[0].APIGroups).To(ConsistOf("kubernaut.ai"))
			Expect(cr.Rules[0].Resources).To(ConsistOf("tools"))
			Expect(cr.Rules[0].Verbs).To(ConsistOf("use"))

			persona := strings.TrimPrefix(cr.Name, "demo-tool-")
			Expect(persona).NotTo(Equal(cr.Name), "persona role names must use the demo-tool-<persona> convention")
			rolesByPersona[persona] = true
			expected, ok := personaTools[persona]
			Expect(ok).To(BeTrue(), "demo manifest bundle %q must exist in the shared fixture role contract", persona)
			if alertCapableRoles[persona] {
				Expect(cr.Rules[0].ResourceNames).To(ContainElement("kubernaut_list_alerts"),
					"demo-tool-%s must carry the canonical alert tool name (single-name contract since #2713)", persona)
				Expect(cr.Rules[0].ResourceNames).To(ContainElement("kubernaut_get_alert_details"),
					"demo-tool-%s must carry the canonical alert-detail tool name (single-name contract since #2713)", persona)
			}
			Expect(cr.Rules[0].ResourceNames).To(ConsistOf(toAnySlice(expected)...),
				"demo-tool-%s drifted from the shared fixture role contract", persona)

			// Automated-path parity: the harness-rendered kubernaut-tool-<persona>
			// ClusterRole must grant exactly the same tool set as the manifest's
			// demo-tool-<persona>, or the two provisioning paths diverge (the
			// manual SOP artifact would grant capabilities the automated demo
			// denies, or vice versa).
			renderedRules, renderErr := parseClusterRoleRulesFromYAML([]byte(renderedYAML), "kubernaut-tool-"+persona)
			Expect(renderErr).NotTo(HaveOccurred())
			Expect(renderedRules).NotTo(BeEmpty(), "rendered kubernaut-tool-%s must have rules", persona)
			var renderedTools []string
			for _, r := range renderedRules {
				renderedTools = append(renderedTools, r.ResourceNames...)
			}
			Expect(renderedTools).To(ConsistOf(toAnySlice(cr.Rules[0].ResourceNames)...),
				"automated (kubernaut-tool-%s) and manual (demo-tool-%s) provisioning paths drifted", persona, persona)
		}

		Expect(rolesByPersona).To(HaveLen(len(personaTools)),
			"every persona in the shared contract must have a demo-tool-<persona> ClusterRole document")
		Expect(crbs).To(HaveLen(len(personaTools)))
		for _, crb := range crbs {
			persona := strings.TrimSuffix(strings.TrimPrefix(crb.Name, "demo-tool-"), "-binding")
			Expect(rolesByPersona).To(HaveKey(persona),
				"binding demo-tool-%s-binding must reference an existing demo-tool-%s ClusterRole in the same manifest", persona, persona)
			Expect(crb.RoleRef.Name).To(Equal("demo-tool-" + persona))
			Expect(crb.RoleRef.Kind).To(Equal("ClusterRole")) // BR-PLATFORM-014: demo-owned persona role
			Expect(crb.Subjects).To(HaveLen(1))
			Expect(crb.Subjects[0].Kind).To(Equal("Group")) // BR-PLATFORM-014: external IdP group binding
			Expect(crb.Subjects[0].Name).To(Equal(persona),
				"the demo IdP issues one group per persona (keycloak-realm-demo.json)")
		}
	})

	// Fixture ground-truth fidelity: every group the persona bindings target
	// must actually exist in the demo Keycloak realm, or a human following
	// the README applies bindings that can never match a token's groups
	// claim (five of six would be inert).
	It("issues every persona group the demo bindings target", func() {
		data, err := os.ReadFile(filepath.Join(getProjectRoot(), "test", "infrastructure", "keycloak-realm-demo.json")) //nolint:gosec // G304: known project path
		Expect(err).NotTo(HaveOccurred())

		var realm struct {
			Groups []struct {
				Name string `json:"name"`
			} `json:"groups"`
		}
		Expect(json.Unmarshal(data, &realm)).To(Succeed())

		realmGroups := map[string]bool{}
		for _, g := range realm.Groups {
			realmGroups[g.Name] = true
		}
		for persona := range alertCapableRoles {
			Expect(realmGroups).To(HaveKey(persona))
		}
		for _, persona := range []string{"cicd", "observability", "l3-audit", "remediation-approver"} {
			Expect(realmGroups).To(HaveKey(persona))
		}
	})
})

// UT-INFRA-2703-005 [BR-PLATFORM-014, AC-6]: the demo-owned console binding
// manifest (human SOP artifact) must reference the operator-rendered,
// deliberately-unbound role names for the demo namespace and bind them to the
// demo IdP group, mirroring BuildDemoConsoleRBACManifest exactly.
var _ = Describe("Demo console binding manifest (UT-INFRA-2703-005)", func() {
	It("mirrors the harness-generated console bindings", func() {
		data, err := os.ReadFile(filepath.Join(getProjectRoot(), "test/fixtures/demo/rbac/console-bindings.yaml")) //nolint:gosec // G304: known project path
		Expect(err).NotTo(HaveOccurred())

		harnessCRBs := decodeClusterRoleBindings(BuildDemoConsoleRBACManifest(kubernautSystem, "sre"))
		fixtureCRBs := decodeClusterRoleBindings(string(data))
		Expect(fixtureCRBs).To(HaveLen(len(harnessCRBs)))

		harnessByRoleRef := map[string]rbacv1.ClusterRoleBinding{}
		for _, crb := range harnessCRBs {
			harnessByRoleRef[crb.RoleRef.Name] = crb
		}
		for _, crb := range fixtureCRBs {
			harness, ok := harnessByRoleRef[crb.RoleRef.Name]
			Expect(ok).To(BeTrue(), "fixture binds role %q the harness does not", crb.RoleRef.Name)
			// BR-PLATFORM-014: same CRB name and demo-rbac label, so the
			// documented teardown (label-selector delete) covers both paths.
			Expect(crb.Name).To(Equal(harness.Name),
				"fixture CRB name must mirror the harness-generated name")
			Expect(crb.Labels["kubernaut.ai/demo-rbac"]).To(Equal(harness.Labels["kubernaut.ai/demo-rbac"]),
				"fixture must carry the same demo-rbac teardown label")
			Expect(crb.Subjects).To(Equal(harness.Subjects),
				"fixture must bind the same (role, group) pair the demo harness applies")
		}
	})
})

// Issue #2934: the console-remediation-reader deny persona
// (keycloak-realm-demo.json's reader-user, group
// /console-remediation-reader) must be able to pass the coarse-grained
// console-access login gate and hold the remediation-case read
// capabilities in BOTH demo topologies -- the local demo lane
// (demo_operator.go) and the fleet E2E lane. Before #2934 the fleet lane
// bound the reader capabilities but not the login gate, and the local
// lane bound neither, so the persona could not log into the console UI
// anywhere. Binding ONLY console-access (not the full three-role demo
// set) keeps the persona least-privileged: it passes the login gate and
// reads remediation cases, and stays denied every other capability
// (AC-6 deny-by-default).
//
// Business requirement: BR-PLATFORM-014 (demo role composition SOP),
// BR-API-021 (console remediation-case read). Control objectives:
// FedRAMP AC-6 (least privilege).

// UT-INFRA-2934-001 [BR-PLATFORM-014, BR-API-021, AC-6]: the reader
// persona's console-access manifest binds exactly the operator-rendered
// kubernaut-console-access ClusterRole to the reader group and grants
// nothing itself -- no ClusterRoles, no other console role, so the
// persona stays denied every capability beyond the login gate.
var _ = Describe("Demo console reader-persona access manifest (UT-INFRA-2934-001)", func() {
	const (
		demoNS    = "kubernaut-system"
		readerGrp = "console-remediation-reader"
	)

	It("binds only the console-access login gate to the reader group", func() {
		crbs := decodeClusterRoleBindings(BuildDemoConsoleAccessRBACManifest(demoNS, readerGrp))
		Expect(crbs).To(HaveLen(1))
		Expect(crbs[0].RoleRef.Kind).To(Equal("ClusterRole")) // BR-PLATFORM-014: operator-rendered role
		Expect(crbs[0].RoleRef.Name).To(Equal("kubernaut-console-access"))
		Expect(crbs[0].Name).To(Equal("demo-console-access-persona-" + demoNS + "-" + readerGrp + "-binding"),
			"the persona binding name must be un-collidable with BuildDemoConsoleRBACManifest's demo-console-access-<ns>-<group>-binding shape (OCR ensemble finding)")
		Expect(crbs[0].Subjects).To(HaveLen(1))
		Expect(crbs[0].Subjects[0].Kind).To(Equal("Group")) // BR-PLATFORM-014: external IdP group binding
		Expect(crbs[0].Subjects[0].Name).To(Equal(readerGrp))
	})

	It("grants nothing itself: bindings only, never roles (deny-by-default AC-6)", func() {
		Expect(BuildDemoConsoleAccessRBACManifest(demoNS, readerGrp)).NotTo(ContainSubstring("\nkind: ClusterRole\n"),
			"the demo must not render ClusterRoles for the reader persona; the operator owns the roles")
	})
})

// UT-INFRA-2934-002 (CHECKPOINT W wiring proof): every entry point that
// provisions the reader persona must bind BOTH halves of its grant
// surface -- the console-access login gate (BindDemoConsoleAccessRBAC)
// and the remediation-case read capabilities
// (BindConsoleRemediationCaseReaderRBAC). Runtime dispatch proof is the
// SAR waits inside the two binders themselves (the access-gate wait runs
// as reader-user, proving the real persona passes the gate).
var (
	consoleAccessWiringCallPattern          = regexp.MustCompile(`(?m)^\s*(if err := )?(infrastructure\.)?BindDemoConsoleAccessRBAC\(`)
	consoleRemediationReaderWiringPattern = regexp.MustCompile(`(?m)^\s*(if err := )?(infrastructure\.)?BindConsoleRemediationCaseReaderRBAC\(`)
)

var _ = Describe("Demo console reader-persona RBAC wiring (UT-INFRA-2934-002)", func() {
	readFile := func(rel string) string {
		data, err := os.ReadFile(filepath.Join(getProjectRoot(), rel)) //nolint:gosec // G304: known project path
		Expect(err).NotTo(HaveOccurred())
		return string(data)
	}

	It("the local demo lane binds the console-access login gate for the reader persona", func() {
		Expect(consoleAccessWiringCallPattern.FindString(readFile(filepath.Join("test", "infrastructure", "demo_operator.go")))).NotTo(BeEmpty(),
			"demo_operator.go must call BindDemoConsoleAccessRBAC (an actual call, not a comment) after operator reconciliation")
	})

	It("the local demo lane binds the remediation-case reader capabilities for the reader persona", func() {
		Expect(consoleRemediationReaderWiringPattern.FindString(readFile(filepath.Join("test", "infrastructure", "demo_operator.go")))).NotTo(BeEmpty(),
			"demo_operator.go must call BindConsoleRemediationCaseReaderRBAC (an actual call, not a comment); before #2934 the local lane provisioned no reader grants at all")
	})

	It("the fleet E2E lane binds the console-access login gate for the reader persona", func() {
		Expect(consoleAccessWiringCallPattern.FindString(readFile(filepath.Join("test", "infrastructure", "fleet_e2e.go")))).NotTo(BeEmpty(),
			"fleet_e2e.go must call BindDemoConsoleAccessRBAC; the reader capabilities alone cannot pass the login gate (#2934)")
	})

	It("binds the console-access login gate AFTER operator reconciliation, never in the pre-operator infra phase (PR #2940 review finding)", func() {
		data := readFile(filepath.Join("test", "infrastructure", "fleet_e2e.go"))
		By("The binding call must come after the operator application setup, whose reconciliation renders kubernaut-console-access")
		setupIdx := strings.Index(data, "SetupFullPipelineInfrastructure(ctx")
		Expect(setupIdx).To(BeNumerically(">=", 0), "fleet_e2e.go must reference the operator application setup")
		callIdx := strings.LastIndex(data, "BindDemoConsoleAccessRBAC(ctx")
		Expect(callIdx).To(BeNumerically(">", setupIdx),
			"the fleet-lane console-access binding must run after SetupFullPipelineInfrastructure; on a fresh hub the pre-operator infra phase cannot pass its SAR wait (kubernaut-console-access is rendered by the operator from the CR)")

		By("The pre-operator infra-phase binder must NOT carry the console-access binding")
		bindFn := regexp.MustCompile(`(?s)func bindConsoleReadQualificationRBAC\(.*?\n}`).FindString(data)
		Expect(bindFn).NotTo(BeEmpty(), "bindConsoleReadQualificationRBAC must exist")
		Expect(bindFn).NotTo(ContainSubstring("BindDemoConsoleAccessRBAC"),
			"bindConsoleReadQualificationRBAC runs before the operator exists; an operator-rendered-role binding there fails on every fresh cluster")
	})

	It("the manual make target binds both halves of the reader grant surface", func() {
		data := readFile(filepath.Join("hack", "bind-fleet-af-rbac", "main.go"))
		Expect(consoleAccessWiringCallPattern.FindString(data)).NotTo(BeEmpty(),
			"the manual make target must also bind the console-access login gate for the reader persona")
		Expect(consoleRemediationReaderWiringPattern.FindString(data)).NotTo(BeEmpty(),
			"the manual make target must also bind the remediation-case reader capabilities for the reader persona")
	})
})

// UT-INFRA-2703-006 (CHECKPOINT W wiring proof): the demo deployment path and
// the manual make target must both apply the demo-owned console bindings --
// the operator no longer renders any user-facing ClusterRoleBinding
// (kubernaut-operator#682), so without this call the console-access gate and
// console read capabilities are deny-by-default for every demo user. The
// regexp anchors on an actual (non-commented) call statement; runtime
// dispatch proof is the SAR wait inside BindDemoConsoleRBAC itself.
var wiringCallPattern = regexp.MustCompile(`(?m)^\s*(if err := )?(infrastructure\.)?BindDemoConsoleRBAC\(`)

var _ = Describe("Demo console RBAC wiring (UT-INFRA-2703-006)", func() {
	It("finalizeDemoOperatorApplication applies the demo console bindings", func() {
		data, err := os.ReadFile(filepath.Join(getProjectRoot(), "test", "infrastructure", "demo_operator.go")) //nolint:gosec // G304: known project path
		Expect(err).NotTo(HaveOccurred())
		Expect(wiringCallPattern.FindString(string(data))).NotTo(BeEmpty(),
			"demo_operator.go must call BindDemoConsoleRBAC (an actual call, not a comment) after operator reconciliation")
	})

	It("hack/bind-fleet-af-rbac applies the demo console bindings", func() {
		data, err := os.ReadFile(filepath.Join(getProjectRoot(), "hack", "bind-fleet-af-rbac", "main.go")) //nolint:gosec // G304: known project path
		Expect(err).NotTo(HaveOccurred())
		Expect(wiringCallPattern.FindString(string(data))).NotTo(BeEmpty(),
			"the manual make target must also bind the operator-rendered console roles")
	})
})
