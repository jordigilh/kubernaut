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

// Package provenancepass is a Podman-free envtest suite for the
// WorkflowExecution startup provenance pass (#2792, DD-AF-022). It starts a
// real API server, constructs a controller-runtime manager WITHOUT starting
// it (proving the pass runs against a pre-Start manager's config through its
// own direct client, never the cached one), and drives the production
// RunStartupProvenancePass entry point.
package provenancepass_test

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	workflowexecutionv1alpha1 "github.com/jordigilh/kubernaut/api/workflowexecution/v1alpha1"
	wecontroller "github.com/jordigilh/kubernaut/internal/controller/workflowexecution"
	"github.com/jordigilh/kubernaut/pkg/fleet"
	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"
	weconditions "github.com/jordigilh/kubernaut/pkg/workflowexecution"
	weexecutor "github.com/jordigilh/kubernaut/pkg/workflowexecution/executor"
)

func TestProvenancePass(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "WFE Startup Provenance Pass Envtest Suite")
}

const (
	passControllerNS = "kubernaut-system"
	passExecutionNS  = "kubernaut-execution"
)

// notFoundProbeClient answers NotFound for every Get: a fleet-ENABLED
// deployment probing a cluster with no backend for the WFE.
type notFoundProbeClient struct{}

func (notFoundProbeClient) Get(_ context.Context, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
	return apierrors.NewNotFound(corev1.Resource("pipelineruns"), "probe")
}

func (notFoundProbeClient) List(_ context.Context, _ client.ObjectList, _ ...client.ListOption) error {
	return nil
}

func (notFoundProbeClient) Create(_ context.Context, _ client.Object, _ ...client.CreateOption) error {
	return nil
}

func (notFoundProbeClient) Delete(_ context.Context, _ client.Object, _ ...client.DeleteOption) error {
	return nil
}

// passFactory models the deployment modes under test for REMOTE identities
// (hub identities probe through the pass's explicit uncached hubClient, as
// in production): remote identities either fail with the permanent
// fleet-disabled class or answer NotFound, per fleetEnabled.
type passFactory struct {
	fleetEnabled bool
}

func (f *passFactory) ClientFor(_ context.Context, clusterID string) (weexecutor.ExecutorClient, error) {
	if !f.fleetEnabled {
		return nil, fmt.Errorf("cluster %q is not executable: %w", clusterID, fleet.ErrFleetDisabled)
	}
	return notFoundProbeClient{}, nil
}

var _ = Describe("WFE startup provenance pass (#2792, DD-AF-022)", func() {
	var (
		env     *envtest.Environment
		restCfg *rest.Config
		mgr     ctrl.Manager
		direct  client.Client
	)

	BeforeEach(func() {
		env = &envtest.Environment{
			CRDDirectoryPaths: []string{
				filepath.Join("..", "..", "..", "..", "config", "crd", "bases"),
				filepath.Join("..", "..", "..", "..", "config", "crd", "tekton"), // Tekton CRDs for the PipelineRun probe
			},
			ErrorIfCRDPathMissing: true,
		}
		DeferCleanup(func() { Expect(env.Stop()).To(Succeed()) })
		var err error
		restCfg, err = env.Start()
		Expect(err).NotTo(HaveOccurred())

		// A real manager constructed but NEVER STARTED: the pass must run
		// against its config through a direct client, proving no cached
		// client is touched pre-informer-sync.
		s := runtime.NewScheme()
		Expect(clientgoscheme.AddToScheme(s)).To(Succeed())
		Expect(workflowexecutionv1alpha1.AddToScheme(s)).To(Succeed())
		Expect(tektonv1.AddToScheme(s)).To(Succeed())
		mgr, err = ctrl.NewManager(restCfg, ctrl.Options{Scheme: s})
		Expect(err).NotTo(HaveOccurred())

		direct, err = client.New(restCfg, client.Options{Scheme: s})
		Expect(err).NotTo(HaveOccurred())

		// envtest starts with no namespaces: create the controller and
		// execution namespaces the pass and its fixtures use.
		for _, ns := range []string{passControllerNS, passExecutionNS} {
			Expect(direct.Create(context.Background(), &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{Name: ns},
			})).To(Succeed())
		}
	})

	newWFE := func(name, clusterID, engine string) *workflowexecutionv1alpha1.WorkflowExecution {
		wfe := &workflowexecutionv1alpha1.WorkflowExecution{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: passControllerNS},
			Spec: workflowexecutionv1alpha1.WorkflowExecutionSpec{
				TargetResource: "default/apps/v1/Deployment/web-" + name,
				ClusterID:      clusterID,
				WorkflowRef: workflowexecutionv1alpha1.WorkflowRef{
					WorkflowSnapshot: sharedtypes.WorkflowSnapshot{ExecutionEngine: engine},
				},
			},
			Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{Phase: workflowexecutionv1alpha1.PhasePending},
		}
		Expect(direct.Create(context.Background(), wfe)).To(Succeed())
		return wfe
	}

	stampedCondition := func(name string) *metav1.Condition {
		wfe := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(direct.Get(context.Background(), types.NamespacedName{Namespace: passControllerNS, Name: name}, wfe)).To(Succeed())
		return meta.FindStatusCondition(wfe.Status.Conditions, weconditions.ConditionExecutionProvenanceUnknown)
	}

	It("IT-WE-2792-004a [BR-FLEET-054, AC-4]: stamps fleet-disabled and found backends; proves backend-less and skips", func() {
		ctx := context.Background()

		fleetDisabledWFE := newWFE("wfe-pass-fleet-disabled", "prod-east", "tekton")
		backendLessWFE := newWFE("wfe-pass-backend-less", "", "tekton")
		ansibleWFE := newWFE("wfe-pass-ansible", "prod-east", "ansible")
		legacyJobWFE := newWFE("wfe-pass-legacy-job", "prod-east", "job")
		withRefWFE := newWFE("wfe-pass-has-ref", "prod-east", "tekton")
		withRefWFE.Status.ExecutionRef = &corev1.LocalObjectReference{Name: "wfe-pass-has-ref-pr"}
		Expect(direct.Status().Update(ctx, withRefWFE)).To(Succeed())

		// A hub WFE whose backend EXISTS: the probe must find it via the
		// local client and stamp BackendFoundAtStartup.
		withBackendWFE := newWFE("wfe-pass-backend-found", "", "tekton")
		pr := &tektonv1.PipelineRun{
			ObjectMeta: metav1.ObjectMeta{
				Name:      weexecutor.ExecutionResourceName(withBackendWFE.Spec.TargetResource),
				Namespace: passExecutionNS,
			},
		}
		Expect(direct.Create(ctx, pr)).To(Succeed())

		// Fleet-disabled deployment: the T6 upgrade scenario.
		factory := &passFactory{fleetEnabled: false}
		Expect(wecontroller.RunStartupProvenancePass(ctx, mgr.GetConfig(), direct, factory, passExecutionNS, passControllerNS, zap.New(zap.UseDevMode(true)))).To(Succeed())

		Expect(stampedCondition(fleetDisabledWFE.Name)).NotTo(BeNil(),
			"the fleet-disabled remote WFE (upgrade scenario) is stamped")
		Expect(stampedCondition(fleetDisabledWFE.Name).Reason).To(Equal("FleetDisabledAtStartup"))

		// Hub WFEs are probed via the local client even in the
		// fleet-disabled deployment: found → stamped, NotFound → unstamped.
		Expect(stampedCondition(withBackendWFE.Name)).NotTo(BeNil(),
			"a hub WFE whose backend exists is stamped")
		Expect(stampedCondition(withBackendWFE.Name).Reason).To(Equal("BackendFoundAtStartup"))
		Expect(stampedCondition(backendLessWFE.Name)).To(BeNil(),
			"a probe-proven backend-less hub WFE is NOT stamped: normal behavior is preserved")
		Expect(stampedCondition(ansibleWFE.Name)).To(BeNil(),
			"ansible has no K8s resource to probe: skipped")
		Expect(stampedCondition(legacyJobWFE.Name)).To(BeNil(),
			"a job WFE whose resource name cannot be resolved is skipped without failing the pass")
		Expect(stampedCondition(withRefWFE.Name)).To(BeNil(),
			"evidence already present: skipped")
	})

	It("IT-WE-2792-004b [BR-FLEET-054, AC-4]: a fleet-enabled probe proving NotFound leaves the WFE unstamped", func() {
		ctx := context.Background()
		remoteWFE := newWFE("wfe-pass-remote-probe", "prod-east", "tekton")

		factory := &passFactory{fleetEnabled: true}
		Expect(wecontroller.RunStartupProvenancePass(ctx, mgr.GetConfig(), direct, factory, passExecutionNS, passControllerNS, zap.New(zap.UseDevMode(true)))).To(Succeed())

		Expect(stampedCondition(remoteWFE.Name)).To(BeNil(),
			"fleet enabled and the probe proved NotFound: no stamp, the WFE keeps its normal terminal-mark semantics")
	})

	It("IT-WE-2792-004c [BR-FLEET-054, AC-4]: the pass is idempotent across concurrent replicas", func() {
		ctx := context.Background()
		target := newWFE("wfe-pass-concurrent", "prod-east", "tekton")
		factory := &passFactory{fleetEnabled: false}
		logger := zap.New(zap.UseDevMode(true))

		done := make(chan error, 2)
		for i := 0; i < 2; i++ {
			go func() {
				done <- wecontroller.RunStartupProvenancePass(ctx, mgr.GetConfig(), direct, factory, passExecutionNS, passControllerNS, logger)
			}()
		}
		Expect(<-done).To(Succeed())
		Expect(<-done).To(Succeed())

		wfe := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(direct.Get(ctx, types.NamespacedName{Namespace: passControllerNS, Name: target.Name}, wfe)).To(Succeed())
		Expect(stampedCondition(target.Name)).NotTo(BeNil(),
			"the stamp survives concurrent replica passes")
		Expect(wfe.Status.Phase).To(BeElementOf("", workflowexecutionv1alpha1.PhasePending),
			"the pass never transitions phase (empty = never set, the lane treats it as Pending)")
	})

	It("IT-WE-2792-005 [BR-FLEET-054, AC-4]: a stamp failure through the production pass entry point propagates — startup is refused, not skipped (CodeRabbit wiring ask)", func() {
		ctx := context.Background()

		// A stampable WFE: fleet-disabled remote identity (the upgrade
		// scenario) — the pass must reach the stamp path and stay there.
		newWFE("wfe-pass-stamp-failure", "prod-east", "tekton")

		// RBAC isolation: envtest enforces RBAC by default. Grant an
		// impersonated user get/list/watch on workflowexecutions but NOT
		// update/patch on the status subresource, so the pass can List the
		// WFE and re-get it, but every stamp Status().Update returns
		// Forbidden — a real failure injected through the API server, not a
		// client stub.
		role := &rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{Name: "provenance-pass-stamp-denied"},
			Rules: []rbacv1.PolicyRule{{
				APIGroups: []string{"kubernaut.ai"},
				Resources: []string{"workflowexecutions"},
				Verbs:     []string{"get", "list", "watch"},
			}},
		}
		Expect(direct.Create(ctx, role)).To(Succeed())
		binding := &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "provenance-pass-stamp-denied"},
			Subjects:   []rbacv1.Subject{{Kind: "User", APIGroup: rbacv1.GroupName, Name: "stamp-denied-user"}},
			RoleRef:    rbacv1.RoleRef{Kind: "ClusterRole", Name: role.Name},
		}
		Expect(direct.Create(ctx, binding)).To(Succeed())

		// The impersonated config exercises the SAME identity the
		// production pass uses: client.New honors rest.Config.Impersonate,
		// and RunStartupProvenancePass builds its own client from cfg while
		// probing hub identities through hubClient — both built from this
		// config below.
		impersonatedCfg := rest.CopyConfig(restCfg)
		impersonatedCfg.Impersonate = rest.ImpersonationConfig{UserName: "stamp-denied-user"}
		impersonatedClient, err := client.New(impersonatedCfg, client.Options{Scheme: mgr.GetScheme()})
		Expect(err).NotTo(HaveOccurred())

		// Counting sleep: the IsForbidden fail-fast must short-circuit
		// BEFORE any retry sleep burns.
		sleepCalls := 0
		countingSleep := func(context.Context, time.Duration) error { sleepCalls++; return nil }

		factory := &passFactory{fleetEnabled: false}
		passErr := wecontroller.RunStartupProvenancePass(ctx, impersonatedCfg, impersonatedClient, factory, passExecutionNS, passControllerNS, zap.New(zap.UseDevMode(true)), countingSleep)

		// The wiring contract CodeRabbit asked to be proven end-to-end: the
		// stamp failure propagates out of the production entry point —
		// main.go's runStartupProvenancePass returns it and run() returns 1
		// before mgr.Start (verified by inspection at main.go:269-280; the
		// IT covers the pass entry point itself).
		Expect(passErr).To(HaveOccurred(),
			"a WFE that should be stamped but cannot be is the upgrade window: the pass must fail, not skip")
		Expect(apierrors.IsForbidden(passErr)).To(BeTrue(),
			"the stamp denial surfaces with its true error class (fail-fast, no retry masking)")
		// Pin WHERE the Forbidden originates: the wrap prefix at the stamp
		// call site attributes the failure to the stamp stage — a regression
		// that failed the List instead would not match this substring.
		Expect(passErr.Error()).To(ContainSubstring("stamp kubernaut-system/wfe-pass-stamp-failure"),
			"the failure is attributed to the stamp stage, not the List or probe stages")

		// Fail-fast proof: zero retry sleeps were burned before the error.
		Expect(sleepCalls).To(Equal(0),
			"IsForbidden fail-fasts before any transient-retry sleep")

		// The WFE was NOT stamped and NOT modified — its state is exactly as
		// created, ready for the replacement replica's pass.
		wfe := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(direct.Get(ctx, types.NamespacedName{Namespace: passControllerNS, Name: "wfe-pass-stamp-failure"}, wfe)).To(Succeed())
		Expect(wfe.Status.Phase).To(BeElementOf("", workflowexecutionv1alpha1.PhasePending),
			"the pass never transitions phase, and the denied write mutated nothing")
		Expect(stampedCondition("wfe-pass-stamp-failure")).To(BeNil(),
			"no partial stamp: the denied write left no trace")
	})

	It("IT-WE-2792-006 [BR-FLEET-054, AC-4]: the production binary refuses startup on a stamp failure — the manager never starts (CodeRabbit wiring ask)", func() {
		ctx := context.Background()

		// Same scenario as IT-WE-2792-005, but through the REAL process:
		// the compiled cmd/workflowexecution binary boots against this
		// envtest API server as an impersonated user whose stamp writes are
		// Forbidden, and the wiring contract is proven at the process
		// boundary: exit code 1, the refusal log line, and NO manager-start
		// log line. This closes the gap between "the pass entry point
		// returns an error" (IT-005) and "run() refuses to start the
		// manager" (#2796, CodeRabbit 7AgFJH).
		newWFE("wfe-binary-stamp-failure", "prod-east", "tekton")

		role := &rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{Name: "provenance-binary-stamp-denied"},
			Rules: []rbacv1.PolicyRule{{
				APIGroups: []string{"kubernaut.ai"},
				Resources: []string{"workflowexecutions"},
				Verbs:     []string{"get", "list", "watch"},
			}},
		}
		Expect(direct.Create(ctx, role)).To(Succeed())
		Expect(direct.Create(ctx, &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "provenance-binary-stamp-denied"},
			Subjects:   []rbacv1.Subject{{Kind: "User", APIGroup: rbacv1.GroupName, Name: "binary-stamp-denied-user"}},
			RoleRef:    rbacv1.RoleRef{Kind: "ClusterRole", Name: role.Name},
		})).To(Succeed())

		// A kubeconfig for the envtest API server that impersonates the
		// denied user: the manager, the pass's direct client, and the local
		// probe client are all built from it (ctrl.GetConfigOrDie reads
		// KUBECONFIG).
		b64 := func(b []byte) string { return base64.StdEncoding.EncodeToString(b) }
		kubeconfig := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- cluster:
    server: %s
    certificate-authority-data: %s
  name: envtest
contexts:
- context:
    cluster: envtest
    user: envtest-user
  name: envtest
current-context: envtest
users:
- name: envtest-user
  user:
    client-certificate-data: %s
    client-key-data: %s
    as: binary-stamp-denied-user
`, restCfg.Host, b64(restCfg.CAData), b64(restCfg.CertData), b64(restCfg.KeyData))

		tmpDir, err := os.MkdirTemp("", "wfe-binary-it")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(tmpDir) })
		kubeconfigPath := filepath.Join(tmpDir, "kubeconfig")
		Expect(os.WriteFile(kubeconfigPath, []byte(kubeconfig), 0o600)).To(Succeed())

		// Minimal valid config: defaults for everything (LoadFromFile
		// starts from DefaultConfig), with ports disabled, leader election
		// off, no fleet endpoint (standalone: remote identities fail closed
		// fleet-disabled, making the seeded WFE stampable), and a dummy
		// never-dialed DataStorage URL (the adapter constructs only).
		configYAML := `
execution:
  namespace: ` + passExecutionNS + `
controller:
  metricsAddr: "0"
  healthProbeAddr: "0"
  leaderElection: false
datastorage:
  url: http://datastorage.invalid:8080
  healthUrl: http://datastorage.invalid:8080/readyz
`
		configPath := filepath.Join(tmpDir, "config.yaml")
		Expect(os.WriteFile(configPath, []byte(configYAML), 0o600)).To(Succeed())

		// Build the production binary once for this spec.
		repoRoot, err := filepath.Abs(filepath.Join("..", "..", "..", ".."))
		Expect(err).NotTo(HaveOccurred())
		binPath := filepath.Join(tmpDir, "workflowexecution")
		build := exec.CommandContext(ctx, "go", "build", "-o", binPath, "./cmd/workflowexecution")
		build.Dir = repoRoot
		buildOut, err := build.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), "building the production binary: %s", string(buildOut))

		runCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		binary := exec.CommandContext(runCtx, binPath, "-config", configPath)
		binary.Env = append(os.Environ(),
			"KUBECONFIG="+kubeconfigPath,
			"KUBERNAUT_CONTROLLER_NAMESPACE="+passControllerNS,
		)
		var stdout, stderr strings.Builder
		binary.Stdout = &stdout
		binary.Stderr = &stderr
		runErr := binary.Run()
		Expect(runErr).To(HaveOccurred(), "the process must not exit 0: a failed pass refuses startup")
		var exitErr *exec.ExitError
		Expect(errors.As(runErr, &exitErr)).To(BeTrue(),
			"the process was signaled or failed to run: %v (stderr: %s)", runErr, stderr.String())
		Expect(exitErr.ExitCode()).To(Equal(1),
			"run() returns 1 when the provenance pass fails; stderr: %s", stderr.String())

		output := stdout.String() + stderr.String()
		Expect(output).To(ContainSubstring("refusing to start"),
			"the refusal must be observable in the process output")
		Expect(output).NotTo(ContainSubstring("starting manager"),
			"the wiring contract: a stamp failure stops startup BEFORE mgr.Start")

		// The WFE was not stamped and not mutated by the failed process.
		wfe := &workflowexecutionv1alpha1.WorkflowExecution{}
		Expect(direct.Get(ctx, types.NamespacedName{Namespace: passControllerNS, Name: "wfe-binary-stamp-failure"}, wfe)).To(Succeed())
		Expect(stampedCondition("wfe-binary-stamp-failure")).To(BeNil(),
			"the denied process left no partial stamp")
	})
})
