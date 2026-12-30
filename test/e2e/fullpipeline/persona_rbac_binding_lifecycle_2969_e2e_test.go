package fullpipeline

import (
	"context"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/test/infrastructure"
)

// Mid-run persona RBAC drift must surface as a named
// denial and re-binding must converge it. The bind is
// kubectl-auth-reconcile + full-contract SAR verification, so drift on any
// capability surfaces at provision instead of teardown (~100 min).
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

		By("injecting a stale grant: kubernaut-tool-cicd gains kubernaut_approve outside its contract")
		// Rule 0 is the manifest's single kubernaut.ai/tools rule
		// (PersonaToolClusterRolesYAML renders one rule per role).
		patch := `[{"op":"add","path":"/rules/0/resourceNames/-","value":"kubernaut_approve"}]`
		patchCmd := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfigPath,
			"patch", "clusterrole", "kubernaut-tool-cicd", "--type=json", "-p", patch)
		patchOut, patchErr := patchCmd.CombinedOutput()
		Expect(patchErr).NotTo(HaveOccurred(), "stale-grant injection failed: %s", string(patchOut))

		By("the probe fails naming the outside-the-contract grant")
		Eventually(ctx, func() error {
			return infrastructure.ProbeAFPersonaRBAC(ctx, kubeconfigPath)
		}, 30*time.Second, 2*time.Second).Should(MatchError(ContainSubstring("grants kubernaut_approve outside the contract")))

		By("re-binding prunes the stale grant")
		Expect(infrastructure.BindAFPersonaRBAC(ctx, kubeconfigPath, GinkgoWriter)).To(Succeed())

		By("the cicd-user SAR denies kubernaut_approve again")
		// Same informer-cache propagation window as the binding sides.
		cicdApproveAllowed := func() (bool, error) {
			sarJSON := `{"apiVersion":"authorization.k8s.io/v1","kind":"SubjectAccessReview","spec":{"user":"cicd-user","groups":["cicd"],"resourceAttributes":{"verb":"use","group":"kubernaut.ai","resource":"tools","name":"kubernaut_approve"}}}`
			sarCmd := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfigPath,
				"create", "--raw", "/apis/authorization.k8s.io/v1/subjectaccessreviews", "-f", "-")
			sarCmd.Stdin = strings.NewReader(sarJSON)
			out, err := sarCmd.CombinedOutput()
			if err != nil {
				return false, err
			}
			return strings.Contains(string(out), `"allowed":true`), nil
		}
		Eventually(ctx, func() (bool, error) {
			allowed, err := cicdApproveAllowed()
			if err != nil {
				return true, err
			}
			return allowed, nil
		}, 30*time.Second, 2*time.Second).Should(BeFalse(),
			"the pruned role must deny cicd-user the stale grant")
	})
})
