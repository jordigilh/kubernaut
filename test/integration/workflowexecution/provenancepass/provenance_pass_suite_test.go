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
	"fmt"
	"path/filepath"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	corev1 "k8s.io/api/core/v1"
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

// passFactory models the deployment modes under test: hub identities route
// to the real local client (the production routing behavior for hub probes);
// remote identities either fail with the permanent fleet-disabled class or
// answer NotFound, per fleetEnabled.
type passFactory struct {
	local        client.Client
	fleetEnabled bool
}

func (f *passFactory) ClientFor(_ context.Context, clusterID string) (weexecutor.ExecutorClient, error) {
	if clusterID == "" || clusterID == fleet.ReservedHubClusterID {
		return f.local, nil
	}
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
		factory := &passFactory{local: direct, fleetEnabled: false}
		Expect(wecontroller.RunStartupProvenancePass(ctx, mgr.GetConfig(), factory, passExecutionNS, passControllerNS, zap.New(zap.UseDevMode(true)))).To(Succeed())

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

		factory := &passFactory{local: direct, fleetEnabled: true}
		Expect(wecontroller.RunStartupProvenancePass(ctx, mgr.GetConfig(), factory, passExecutionNS, passControllerNS, zap.New(zap.UseDevMode(true)))).To(Succeed())

		Expect(stampedCondition(remoteWFE.Name)).To(BeNil(),
			"fleet enabled and the probe proved NotFound: no stamp, the WFE keeps its normal terminal-mark semantics")
	})

	It("IT-WE-2792-004c [BR-FLEET-054, AC-4]: the pass is idempotent across concurrent replicas", func() {
		ctx := context.Background()
		target := newWFE("wfe-pass-concurrent", "prod-east", "tekton")
		factory := &passFactory{local: direct, fleetEnabled: false}
		logger := zap.New(zap.UseDevMode(true))

		done := make(chan error, 2)
		for i := 0; i < 2; i++ {
			go func() {
				done <- wecontroller.RunStartupProvenancePass(ctx, mgr.GetConfig(), factory, passExecutionNS, passControllerNS, logger)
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
})
