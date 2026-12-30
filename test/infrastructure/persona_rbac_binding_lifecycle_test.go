package infrastructure

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// DD-TEST-022 (#2969): persona RBAC binding lifecycle — the harness bind
// must render the complete sre contract, verify the FULL persona×tool
// contract at provision (fail-fast, named denial), and converge drift via
// `kubectl auth reconcile` instead of a one-shot apply.

var _ = Describe("Persona RBAC binding lifecycle (DD-TEST-022, #2969)", func() {
	Context("contract completeness", func() {
		// Discriminating cell: the console suite consumes
		// kubernaut_list_workflows AND kubernaut_get_workflow as sre
		// (#2751, kubernaut-console#699/DD-662). Pre-fix the harness
		// contract carried only the list half — the manifest was
		// structurally incomplete, and the workflow-read grants could
		// only come from retained live-cluster objects no one re-rendered
		// mid-run (suspect b: partial one-shot bind manifest).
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
		})
	})
})

// allowAllSAR / denyToolSAR satisfy the SAR seam
// VerifyAFPersonaRBACContract probes through.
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
