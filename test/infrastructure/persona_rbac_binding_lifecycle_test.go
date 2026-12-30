package infrastructure

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	authorizationv1 "k8s.io/api/authorization/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The persona RBAC binding lifecycle: the harness bind
// must render the complete sre contract, verify the FULL persona×tool
// contract at provision (fail-fast, named denial), and converge drift via
// `kubectl auth reconcile` instead of a one-shot apply.

var _ = Describe("Persona RBAC binding lifecycle (DD-TEST-022, #2969)", func() {
	Context("contract completeness", func() {
		// Discriminating cell: the console suite consumes
		// kubernaut_list_workflows AND kubernaut_get_workflow as sre;
		// the harness contract must carry both halves of the workflow-read
		// pair.
		It("UT-INFRA-2969-001 [BR-SECURITY-001]: sre persona contract grants the workflow-read pair", func() {
			tools, err := LoadPersonaTools()
			Expect(err).NotTo(HaveOccurred())
			Expect(tools).To(HaveKey("sre"))
			Expect(tools["sre"]).To(ContainElement("kubernaut_list_workflows"))
			Expect(tools["sre"]).To(ContainElement("kubernaut_get_workflow"),
				"sre must hold kubernaut_get_workflow: the console live lane consumes it as sre (#2751, console DD-662)")
		})
	})

	Context("provision-time verification", func() {
		// Discriminating cell: pre-fix the wait probed exactly one grant
		// (sre/kubernaut_investigate), so a partial or drifted binding on
		// every other capability was invisible at provision (preflight
		// 21:28 green, suite denied 21:41).
		It("UT-INFRA-2969-002 [BR-SECURITY-001]: full-contract verification fails fast naming the denied persona and tool", func() {
			tools, err := LoadPersonaTools()
			Expect(err).NotTo(HaveOccurred())

			By("complete fixture: every probe allowed -> no denial")
			Expect(VerifyAFPersonaRBACContract(context.Background(), tools, allowAllSAR{})).To(Succeed())

			By("drifted fixture: one tool denied -> error names persona and tool")
			err = VerifyAFPersonaRBACContract(context.Background(), tools, denyToolSAR{tool: "kubernaut_get_approval_request"})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("kubernaut_get_approval_request"),
				"the denial must name the denied capability, not a generic timeout")
			Expect(err.Error()).To(ContainSubstring("sre"),
				"the denial must name the persona whose grant is absent")
		})

		It("UT-INFRA-2969-002b [BR-SECURITY-001]: the probe plan covers every persona×tool pair, not one representative grant", func() {
			tools, err := LoadPersonaTools()
			Expect(err).NotTo(HaveOccurred())
			probes := AFPersonaRBACProbePlan(tools)
			Expect(probes).NotTo(BeEmpty())

			seen := map[string]int{}
			for _, p := range probes {
				seen[p.Persona]++
				Expect(p.Tool).NotTo(BeEmpty())
				Expect(p.Groups).To(ContainElement(p.Persona))
			}
			for persona, toolList := range tools {
				Expect(seen).To(HaveKey(persona), "persona %s must be probed", persona)
				Expect(seen[persona]).To(Equal(len(toolList)), "every tool of persona %s must be probed", persona)
			}
			Expect(seen["sre"]).To(Equal(len(tools["sre"])),
				"pre-fix shape probed exactly one grant (sre/kubernaut_investigate); the plan must cover the full contract")
		})

		It("UT-INFRA-2969-002c [BR-SECURITY-001]: persona ClusterRoles must exactly match the contract — stale grants and missing grants both fail naming persona and tool", func() {
			tools, err := LoadPersonaTools()
			Expect(err).NotTo(HaveOccurred())

			By("contract-exact roles pass")
			Expect(VerifyPersonaClusterRoleRules(context.Background(), tools, fakeClusterRoles{roles: contractExactRoles(tools)})).To(Succeed())

			By("a stale grant a previous manifest left behind fails naming persona and tool")
			stale := contractExactRoles(tools)
			staleRole := stale["kubernaut-tool-ai-orchestrator"]
			staleRole.Rules[0].ResourceNames = append(staleRole.Rules[0].ResourceNames, "kubernaut_approve")
			err = VerifyPersonaClusterRoleRules(context.Background(), tools, fakeClusterRoles{roles: stale})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("outside the contract"),
				"the stale grant must surface as an outside-the-contract violation")
			Expect(err.Error()).To(ContainSubstring("kubernaut_approve"))
			Expect(err.Error()).To(ContainSubstring("ai-orchestrator"),
				"the violation must name the persona whose ClusterRole carries the stale grant")

			By("a missing contract grant fails naming persona and tool")
			missing := contractExactRoles(tools)
			missingRole := missing["kubernaut-tool-sre"]
			missingRole.Rules[0].ResourceNames = missingRole.Rules[0].ResourceNames[1:]
			err = VerifyPersonaClusterRoleRules(context.Background(), tools, fakeClusterRoles{roles: missing})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("missing contract grant"))
			Expect(err.Error()).To(ContainSubstring("kubernaut-tool-sre"))

			By("a persona ClusterRole that does not exist fails loudly, not silently")
			absent := contractExactRoles(tools)
			delete(absent, "kubernaut-tool-sre")
			err = VerifyPersonaClusterRoleRules(context.Background(), tools, fakeClusterRoles{roles: absent})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("read persona ClusterRole kubernaut-tool-sre"))

			By("an unrestricted tools rule (empty resourceNames) is the maximal stale grant and fails")
			unrestricted := contractExactRoles(tools)
			unrestrictedRole := unrestricted["kubernaut-tool-cicd"]
			unrestrictedRole.Rules = append(unrestrictedRole.Rules, rbacv1.PolicyRule{
				APIGroups: []string{"kubernaut.ai"},
				Resources: []string{"tools"},
				Verbs:     []string{"use"},
			})
			err = VerifyPersonaClusterRoleRules(context.Background(), tools, fakeClusterRoles{roles: unrestricted})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("unrestricted"))
			Expect(err.Error()).To(ContainSubstring("kubernaut-tool-cicd"))

			By("a wildcard resourceNames entry is unrestricted too")
			wildcard := contractExactRoles(tools)
			wildcardRole := wildcard["kubernaut-tool-observability"]
			wildcardRole.Rules[0].ResourceNames = []string{"*"}
			err = VerifyPersonaClusterRoleRules(context.Background(), tools, fakeClusterRoles{roles: wildcard})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("unrestricted"))
			Expect(err.Error()).To(ContainSubstring("kubernaut-tool-observability"))
		})
	})

	Context("drift convergence", func() {
		// Discriminating cell (static-contract style, UT-2702-RBAC-001
		// precedent): the bind must apply via `kubectl auth reconcile`,
		// which ADDS missing rules/subjects and replaces roleRef-immutable
		// bindings, so a re-run heals a partially-bound or clobbered
		// cluster. Plain `kubectl apply` re-runs do not converge a
		// three-way-merge-pruned or externally-replaced object.
		It("UT-INFRA-2969-003 [BR-SECURITY-001]: BindAFPersonaRBAC converges via kubectl auth reconcile, not one-shot apply", func() {
			source, err := os.ReadFile(filepath.Join(getProjectRoot(), "test", "infrastructure", "fullpipeline_e2e_helm.go"))
			Expect(err).NotTo(HaveOccurred())
			text := string(source)
			bindIdx := strings.Index(text, "func BindAFPersonaRBAC(")
			waitIdx := strings.Index(text, "func waitForAFPersonaRBAC(")
			Expect(bindIdx).To(BeNumerically(">=", 0), "BindAFPersonaRBAC must exist")
			Expect(waitIdx).To(BeNumerically(">", bindIdx), "waitForAFPersonaRBAC must follow BindAFPersonaRBAC")
			// Scope to BindAFPersonaRBAC's own body: the span to waitForAFPersonaRBAC
			// also covers the helpers and type declarations between them, whose
			// internals are not what this cell pins.
			bindSpan := text[bindIdx:waitIdx]
			for _, marker := range []string{"\nfunc ", "\ntype "} {
				if end := strings.Index(bindSpan, marker); end >= 0 {
					bindSpan = bindSpan[:end]
				}
			}
			Expect(bindSpan).To(ContainSubstring("kubectlAuthReconcileManifest"),
				"the persona RBAC manifest must be applied with kubectl auth reconcile (#2969): re-running the bind must heal missing rules/subjects")
			Expect(bindSpan).NotTo(ContainSubstring("kubectlApplyManifest"),
				"a one-shot kubectl apply cannot converge drift")
			// Reconcile without pruning keeps contract-removed tool grants on
			// retained clusters: the persona roles are harness-owned
			// exclusively, so extra rules/subjects are always drift.
			Expect(bindSpan).To(ContainSubstring("--remove-extra-permissions"),
				"a re-run must drop persona grants the contract no longer lists")
			Expect(bindSpan).To(ContainSubstring("--remove-extra-subjects"),
				"a re-run must drop binding subjects the manifest no longer lists")
		})

		It("UT-INFRA-2969-003b [BR-SECURITY-001]: the wave and AF-only lane reconcile calls prune stale subjects and rules too", func() {
			spanOf := func(source, fn string) string {
				idx := strings.Index(source, fn)
				Expect(idx).To(BeNumerically(">=", 0), "%s must exist", fn)
				span := source[idx:]
				if end := strings.Index(span, "\nfunc "); end >= 0 {
					span = span[:end]
				}
				return span
			}
			helmSource, err := os.ReadFile(filepath.Join(getProjectRoot(), "test", "infrastructure", "fullpipeline_e2e_helm.go"))
			Expect(err).NotTo(HaveOccurred())
			// The wave applies a bindings-only manifest: subjects prune,
			// permissions pruning has no role to act on there.
			waveSpan := spanOf(string(helmSource), "func bindAFPersonaToolClusterRoles(")
			Expect(waveSpan).To(ContainSubstring("--remove-extra-subjects"),
				"the wave's re-run must drop binding subjects the manifest no longer lists")
			Expect(waveSpan).NotTo(ContainSubstring("--remove-extra-permissions"),
				"the bindings-only manifest carries no ClusterRole; permissions pruning there would misstate its scope")

			afSource, err := os.ReadFile(filepath.Join(getProjectRoot(), "test", "infrastructure", "apifrontend_e2e.go"))
			Expect(err).NotTo(HaveOccurred())
			afSpan := spanOf(string(afSource), "func afDeployE2ERBAC(")
			Expect(afSpan).To(ContainSubstring("--remove-extra-permissions"),
				"the AF-only lane's re-run must drop persona grants the contract no longer lists")
			Expect(afSpan).To(ContainSubstring("--remove-extra-subjects"))
		})
	})
})

// allowAllSAR / denyToolSAR satisfy the SAR seam
// VerifyAFPersonaRBACContract probes through; fakeClusterRoles satisfies
// the afClusterRole reader seam VerifyPersonaClusterRoleRules probes
// through.
type allowAllSAR struct{}

func (allowAllSAR) Create(_ context.Context, sar *authorizationv1.SubjectAccessReview, _ metav1.CreateOptions) (*authorizationv1.SubjectAccessReview, error) {
	allowed := sar.DeepCopy()
	allowed.Status.Allowed = true
	return allowed, nil
}

type denyToolSAR struct{ tool string }

func (d denyToolSAR) Create(_ context.Context, sar *authorizationv1.SubjectAccessReview, _ metav1.CreateOptions) (*authorizationv1.SubjectAccessReview, error) {
	allowed := sar.DeepCopy()
	allowed.Status.Allowed = sar.Spec.ResourceAttributes.Name != d.tool
	if !allowed.Status.Allowed {
		allowed.Status.Reason = "simulated mid-run drift: rule absent"
	}
	return allowed, nil
}

// fakeClusterRoles serves ClusterRoles by name from a fixed map.
type fakeClusterRoles struct{ roles map[string]*rbacv1.ClusterRole }

func (f fakeClusterRoles) Get(_ context.Context, name string, _ metav1.GetOptions) (*rbacv1.ClusterRole, error) {
	role, ok := f.roles[name]
	if !ok {
		return nil, fmt.Errorf("clusterrole %s not found", name)
	}
	return role, nil
}

// contractExactRoles renders one kubernaut-tool-<persona> ClusterRole per
// persona whose kubernaut.ai/tools rule lists exactly the persona's
// contract — the shape PersonaToolClusterRolesYAML produces.
func contractExactRoles(personaTools map[string][]string) map[string]*rbacv1.ClusterRole {
	roles := make(map[string]*rbacv1.ClusterRole, len(personaTools))
	for persona, tools := range personaTools {
		roles["kubernaut-tool-"+persona] = &rbacv1.ClusterRole{
			Rules: []rbacv1.PolicyRule{{
				APIGroups:     []string{"kubernaut.ai"},
				Resources:     []string{"tools"},
				Verbs:         []string{"use"},
				ResourceNames: append([]string(nil), tools...),
			}},
		}
	}
	return roles
}
