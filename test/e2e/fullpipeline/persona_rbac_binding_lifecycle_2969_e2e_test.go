package fullpipeline

import (
	"context"
	"os/exec"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/test/infrastructure"
)

// DD-TEST-022 (#2969): mid-run persona RBAC drift must surface as a named
// denial and re-binding must converge it. Pre-fix the bind was one-shot
// `kubectl apply` verified by a single SAR (sre/kubernaut_investigate), so
// drift on any other capability was invisible until teardown (~100 min).
var _ = Describe("Persona RBAC binding lifecycle (DD-TEST-022, #2969)", func() {
	ctx := context.Background()

	It("E2E-INFRA-2969-001 [BR-SECURITY-001]: full-contract probe surfaces mid-run drift as a named denial and re-binding converges it", func() {
		By("baseline: bind converges and full-contract verification passes")
		Expect(infrastructure.BindAFPersonaRBAC(ctx, kubeconfigPath, GinkgoWriter)).To(Succeed())

		By("injecting mid-run drift: delete the sre persona group binding (the live-lane receipt's missing-subject shape)")
		delCmd := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfigPath,
			"delete", "clusterrolebinding", "kubernaut-tool-sre-binding", "--ignore-not-found")
		delOut, delErr := delCmd.CombinedOutput()
		Expect(delErr).NotTo(HaveOccurred(), "drift injection failed: %s", string(delOut))

		By("mid-run can-i probe: the drift must fail fast naming persona and capability, never pass silently")
		probeErr := infrastructure.ProbeAFPersonaRBAC(ctx, kubeconfigPath)
		Expect(probeErr).To(HaveOccurred(), "a deleted sre binding must surface as a denial")
		Expect(probeErr.Error()).To(ContainSubstring("sre/"),
			"the denial must name the persona whose grant drifted, got: %s", probeErr.Error())

		By("re-binding converges the drift (kubectl auth reconcile recreates the missing binding)")
		Expect(infrastructure.BindAFPersonaRBAC(ctx, kubeconfigPath, GinkgoWriter)).To(Succeed())

		By("post-convergence probe: full contract allowed again")
		Expect(infrastructure.ProbeAFPersonaRBAC(ctx, kubeconfigPath)).To(Succeed())
	})
})
