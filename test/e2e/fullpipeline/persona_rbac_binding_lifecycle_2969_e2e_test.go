package fullpipeline

import (
	"context"
	"os/exec"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/test/infrastructure"
)

// DD-TEST-022 (#2969): mid-run persona RBAC drift must surface as a named
// denial and re-binding must converge it. Pre-fix the bind was one-shot
// `kubectl apply` verified by a single SAR (sre/kubernaut_investigate), so
// drift on any other capability was invisible until teardown (~100 min).
// Serial: the drift injection deletes a cluster-global binding the
// parallel A2A specs' SRE-grouped personas depend on; this spec must run
// alone, after the parallel peers finish.
var _ = Describe("Persona RBAC binding lifecycle (DD-TEST-022, #2969)", Serial, func() {
	It("E2E-INFRA-2969-001 [BR-SECURITY-001]: full-contract probe surfaces mid-run drift as a named denial and re-binding converges it", func(ctx SpecContext) {
		By("baseline: bind converges and full-contract verification passes")
		Expect(infrastructure.BindAFPersonaRBAC(ctx, kubeconfigPath, GinkgoWriter)).To(Succeed())

		By("injecting mid-run drift: delete the sre persona group binding (the live-lane receipt's missing-subject shape)")
		// Registered BEFORE the deletion: a partially-successful delete (binding
		// gone, command still failing) must not leave the suite without its
		// convergence path. Reconcile is idempotent, so re-binding when the
		// deletion never happened is a no-op.
		DeferCleanup(func() error {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
			defer cancel()
			return infrastructure.BindAFPersonaRBAC(cleanupCtx, kubeconfigPath, GinkgoWriter)
		})
		delCmd := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfigPath,
			"delete", "clusterrolebinding", "kubernaut-tool-sre-binding", "--ignore-not-found")
		delOut, delErr := delCmd.CombinedOutput()
		Expect(delErr).NotTo(HaveOccurred(), "drift injection failed: %s", string(delOut))

	By("mid-run can-i probe: the drift must fail fast naming persona and capability, never pass silently")
	// The apiserver authz authorizer serves SAR from an informer-cached view
	// of RBAC objects, so a just-deleted binding can still yield Allowed for
	// seconds — poll until the denial surfaces instead of probing once.
	Eventually(ctx, func() error {
		return infrastructure.ProbeAFPersonaRBAC(ctx, kubeconfigPath)
	}, 30*time.Second, 2*time.Second).Should(MatchError(ContainSubstring("persona RBAC SAR denied sre/")))

		By("re-binding converges the drift (kubectl auth reconcile recreates the missing binding)")
		Expect(infrastructure.BindAFPersonaRBAC(ctx, kubeconfigPath, GinkgoWriter)).To(Succeed())

		By("post-convergence probe: full contract allowed again")
		// The re-created binding must clear the same informer-cache
		// propagation window the deletion side polls through.
		Eventually(ctx, func() error {
			return infrastructure.ProbeAFPersonaRBAC(ctx, kubeconfigPath)
		}, 30*time.Second, 2*time.Second).Should(Succeed())
	})
})
