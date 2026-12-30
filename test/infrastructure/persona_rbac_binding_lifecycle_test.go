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
				Expect(p.WantAllowed).To(BeTrue(), "grant probes must expect allowed")
			}
			for persona, toolList := range tools {
				Expect(seen).To(HaveKey(persona), "persona %s must be probed", persona)
				Expect(seen[persona]).To(Equal(len(toolList)), "every tool of persona %s must be probed", persona)
			}
			Expect(seen["sre"]).To(Equal(len(tools["sre"])),
				"pre-fix shape probed exactly one grant (sre/kubernaut_investigate); the plan must cover the full contract")
		})

		It("UT-INFRA-2969-002c [BR-SECURITY-001]: verification fails when a tool outside the contract is still allowed", func() {
			tools, err := LoadPersonaTools()
			Expect(err).NotTo(HaveOccurred())

			By("the deny plan probes only tools the persona's contract omits")
			denyProbes := AFPersonaRBACDenyPlan(tools)
			Expect(denyProbes).NotTo(BeEmpty())
			for _, p := range denyProbes {
				Expect(p.WantAllowed).To(BeFalse(), "deny probes must expect denied")
				Expect(tools[p.Persona]).NotTo(ContainElement(p.Tool),
					"deny probes must target tools the persona's contract omits")
			}

			By("a stale grant kept by an earlier manifest fails verification naming persona and tool")
			// kubernaut_approve is held by sre and remediation-approver; any
			// persona whose contract omits it discriminates the stale-grant
			// shape (the live-lane cicd example).
			staleHolder := ""
			for _, persona := range personaOrder {
				if persona != "sre" && !containsString(tools[persona], "kubernaut_approve") {
					staleHolder = persona
					break
				}
			}
			Expect(staleHolder).NotTo(BeEmpty(), "the contract must have a persona that does not hold kubernaut_approve")
			err = VerifyAFPersonaRBACContract(context.Background(), tools, extraGrantSAR{tool: "kubernaut_approve"})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("outside the contract"),
				"the stale grant must surface as an outside-the-contract violation, not a denial")
			Expect(err.Error()).To(ContainSubstring("kubernaut_approve"))
			Expect(err.Error()).To(ContainSubstring(staleHolder),
				"the violation must name the persona whose grant the contract omits")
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
	})
})

// allowAllSAR / denyToolSAR satisfy the SAR seam
// VerifyAFPersonaRBACContract probes through. The seam sees only the SAR
// request, so each fixture is contract-exact: it derives allow/deny from
// LoadPersonaTools itself, exactly as the real ClusterRoles do.

// allowAllSAR allows exactly the contract (the contract-exact baseline).
type allowAllSAR struct{}

func (allowAllSAR) Create(_ context.Context, sar *authorizationv1.SubjectAccessReview, _ metav1.CreateOptions) (*authorizationv1.SubjectAccessReview, error) {
	return sarWithContractStatus(sar, func(inContract bool, _ string) bool { return inContract })
}

type denyToolSAR struct{ tool string }

// denyToolSAR denies one contract grant (mid-run drift: rule absent).
func (d denyToolSAR) Create(_ context.Context, sar *authorizationv1.SubjectAccessReview, _ metav1.CreateOptions) (*authorizationv1.SubjectAccessReview, error) {
	return sarWithContractStatus(sar, func(inContract bool, tool string) bool {
		return inContract && tool != d.tool
	})
}

// extraGrantSAR allows the contract plus one stale tool a previous
// manifest left behind.
type extraGrantSAR struct{ tool string }

func (e extraGrantSAR) Create(_ context.Context, sar *authorizationv1.SubjectAccessReview, _ metav1.CreateOptions) (*authorizationv1.SubjectAccessReview, error) {
	return sarWithContractStatus(sar, func(inContract bool, tool string) bool {
		return inContract || tool == e.tool
	})
}

// sarWithContractStatus answers a probe request with the fixture's decision
// over (tool-in-persona-contract, tool). The probe user carries one group:
// the persona name.
func sarWithContractStatus(sar *authorizationv1.SubjectAccessReview, decision func(inContract bool, tool string) bool) (*authorizationv1.SubjectAccessReview, error) {
	persona := ""
	if len(sar.Spec.Groups) > 0 {
		persona = sar.Spec.Groups[0]
	}
	tools, err := LoadPersonaTools()
	if err != nil {
		return nil, err
	}
	tool := ""
	if sar.Spec.ResourceAttributes != nil {
		tool = sar.Spec.ResourceAttributes.Name
	}
	inContract := false
	for _, t := range tools[persona] {
		if t == tool {
			inContract = true
			break
		}
	}
	allowed := sar.DeepCopy()
	allowed.Status.Allowed = decision(inContract, tool)
	if !allowed.Status.Allowed {
		allowed.Status.Reason = "simulated drift: fixture denies this tool"
	}
	return allowed, nil
}
