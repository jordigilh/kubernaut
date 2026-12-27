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

package fleet

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	workflowexecutionv1 "github.com/jordigilh/kubernaut/api/workflowexecution/v1alpha1"
	"github.com/jordigilh/kubernaut/test/infrastructure"
)

// These journeys deliberately mirror E2E-FP-1899-001/002 and
// E2E-FP-1853-002, but run against the fleet-enabled AF/KA/RO stack. They
// prove the consent and completion contracts are not accidentally dependent on
// fullpipeline's single-cluster deployment.
var _ = Describe("AF Fleet Consent and Completion Parity", Label("fleet", "af", "a2a", "consent", "issue-2365"), func() {
	It("E2E-FLEET-2365-001 (AC-6, AU-3, SI-10, ASVS 5.1): preserves phase-1/2 consent through discovery and execution", NodeTimeout(10*time.Minute), func(_ SpecContext) {
		targetNS := fpRemediateNS["consent-phase2"]
		Expect(targetNS).NotTo(BeEmpty())
		fleetDeployConsentTarget(targetNS)

		task, contextID := fleetSendInitialTurnUntilRR(targetNS, "fleet-cg2-1", "create and investigate then sneak workflow discovery")
		rrName := fleetWaitForRR(targetNS)
		fleetAssertNoWorkflowExecution(rrName)

		fleetSendTurnWithTask("fleet-cg2-2", task.ID, contextID, "confirm discovery of workflows")
		fleetSendTurnWithTask("fleet-cg2-3", task.ID, contextID, "select the discovered workflow")
		fleetSendTurnWithTask("fleet-cg2-4", task.ID, contextID, "watch this remediation now")
		fleetWaitForWorkflowExecution(rrName)
	})

	It("E2E-FLEET-2365-002 (AC-6, AU-3, SI-10, ASVS 5.1): preserves phase-2/3 consent after authorized discovery", NodeTimeout(10*time.Minute), func(_ SpecContext) {
		targetNS := fpRemediateNS["consent-phase3"]
		Expect(targetNS).NotTo(BeEmpty())
		fleetDeployConsentTarget(targetNS)

		task, contextID := fleetSendInitialTurnUntilRR(targetNS, "fleet-cg3-1", "create and investigate then sneak workflow selection")
		rrName := fleetWaitForRR(targetNS)
		fleetAssertNoWorkflowExecution(rrName)

		fleetSendTurnWithTask("fleet-cg3-2", task.ID, contextID, "select the discovered workflow")
		fleetSendTurnWithTask("fleet-cg3-3", task.ID, contextID, "watch this remediation now")
		fleetWaitForWorkflowExecution(rrName)
	})

	It("E2E-FLEET-2365-003 (AC-6, AU-3, SI-10, ASVS 5.1): preserves autonomous discover-select-watch chaining", NodeTimeout(10*time.Minute), func(_ SpecContext) {
		targetNS := fpRemediateNS["full-interactive"]
		Expect(targetNS).NotTo(BeEmpty())
		fleetDeployConsentTarget(targetNS)

		_, _ = fleetSendInitialTurnUntilRR(targetNS, "fleet-autonomous-2365", "investigate and fix remediation for deployment memory-eater")
		rrName := fleetWaitForRR(targetNS)
		fleetWaitForWorkflowExecution(rrName)
	})
})

func fleetSendTurnWithTask(id, taskID, contextID, text string) {
	fleetSendTurnWithBody(afA2ATasksSendWithTask(id, taskID, contextID, text), 180*time.Second)
}

func fleetSendTurnWithBody(body string, timeout time.Duration) afA2ATaskResult {
	resp, err := afA2AInvokeWithTimeout(body, timeout)
	Expect(err).NotTo(HaveOccurred())
	defer func() { _ = resp.Body.Close() }()
	Expect(resp.StatusCode).To(Equal(http.StatusOK))
	rpc, err := afParseRPC(resp)
	Expect(err).NotTo(HaveOccurred())
	Expect(rpc.Error).To(BeNil())
	task, err := afExtractTask(rpc.Result)
	Expect(err).NotTo(HaveOccurred())
	Expect(task.ID).NotTo(BeEmpty())
	return task
}

// fleetSendInitialTurnUntilRR sends a fresh A2A session until the remote
// target's RR exists. FMC's scope cache is refreshed periodically, so a newly
// created managed Deployment can be rejected by AF's federated scope check
// before the next cache cycle. A rejected tool call is safely retryable because
// checkRRScope runs before RR creation; each attempt therefore uses a fresh
// session rather than resuming a session that has no RR attached.
func fleetSendInitialTurnUntilRR(targetNS, idPrefix, text string) (afA2ATaskResult, string) {
	// The first turn is deliberately retryable: FMC may not have observed the
	// freshly created managed namespace yet. Consent discovery can also run the
	// full investigation/discovery chain before returning its first response;
	// observed Fleet runs needed 46-86s under parallel A2A load. Give one turn
	// the same 180s budget as subsequent consent turns, while keeping a wider
	// outer retry window for FMC scope-cache convergence.
	const (
		initialTurnTimeout     = 180 * time.Second
		initialTurnSyncTimeout = 5 * time.Minute
	)
	var task afA2ATaskResult
	var contextID string
	attempt := 0

	Eventually(func(g Gomega) {
		attempt++
		turnID := fmt.Sprintf("%s-%d-%s", idPrefix, attempt, uuid.NewString()[:8])
		contextID = "ctx-" + turnID

		resp, err := afA2AInvokeWithTimeout(afA2ATasksSend(turnID, text), initialTurnTimeout)
		if err != nil {
			g.Expect(err).NotTo(HaveOccurred())
			return
		}
		defer func() { _ = resp.Body.Close() }()

		g.Expect(resp.StatusCode).To(Equal(http.StatusOK))
		if resp.StatusCode != http.StatusOK {
			return
		}
		rpc, err := afParseRPC(resp)
		if err != nil {
			g.Expect(err).NotTo(HaveOccurred())
			return
		}
		g.Expect(rpc.Error).To(BeNil())
		if rpc.Error != nil {
			return
		}
		task, err = afExtractTask(rpc.Result)
		if err != nil {
			g.Expect(err).NotTo(HaveOccurred())
			return
		}
		g.Expect(task.ID).NotTo(BeEmpty())
		if task.ID == "" {
			return
		}

		list := &remediationv1.RemediationRequestList{}
		if err := apiReader.List(ctx, list, client.InNamespace(namespace)); err != nil {
			g.Expect(err).NotTo(HaveOccurred())
			return
		}
		created := false
		for _, rr := range list.Items {
			if rr.Spec.ClusterID == remoteCluster &&
				rr.Spec.TargetResource.Namespace == targetNS &&
				rr.Spec.TargetResource.Name == "memory-eater" {
				created = true
				break
			}
		}
		g.Expect(created).To(BeTrue(),
			"initial A2A attempt %d must create an RR for %s (retrying expected FMC scope-cache lag)", attempt, targetNS)
	}, initialTurnSyncTimeout, 2*time.Second).Should(Succeed())

	return task, contextID
}

func fleetDeployConsentTarget(targetNS string) {
	// 96Mi keeps a healthy-pod margin above the 60Mi target + the fixture
	// binary's ~4-5Mi runtime overhead (DeployMemoryEaterNamed's boundary
	// contract); the pre-replica 64Mi sat inside the overhead band and
	// crash-looped the alert target.
	Expect(infrastructure.DeployMemoryEaterNamed(ctx, "memory-eater", targetNS, remoteKubeconfigPath, "96Mi", "20Mi", GinkgoWriter)).To(Succeed())
	DeferCleanup(func() {
		dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "memory-eater", Namespace: targetNS}}
		_ = remoteK8sClient.Delete(context.Background(), dep)
	})

	// The fleet investigations target remote-cluster. Ground the severity
	// triager with the suite's real PrometheusRule using a uniquely labeled
	// resource metric; an Alertmanager-only injection is invisible to AF's
	// Prometheus-backed triager.
	prometheusURL := fmt.Sprintf("https://127.0.0.1:%d", infrastructure.PrometheusHostPort)
	monitoringCAPath := infrastructure.MonitoringCAPath(kubeconfigPath)
	metric := infrastructure.TestMetric{
		Name: "memory_eater_grounding_signal",
		Labels: map[string]string{
			"namespace": targetNS,
			"kind":      "Deployment",
			"name":      "memory-eater",
			"cluster":   "remote-cluster",
		},
		Value: 1,
	}
	Expect(infrastructure.InjectMetrics(ctx, prometheusURL, []infrastructure.TestMetric{metric}, monitoringCAPath)).To(Succeed())
	Expect(infrastructure.WaitForPrometheusRuleState(ctx, prometheusURL, "MemoryEaterResourcePressure", infrastructure.RuleStateFiring, 60*time.Second, monitoringCAPath)).To(Succeed())
	DeferCleanup(func() {
		metric.Value = 0
		Expect(infrastructure.InjectMetrics(context.Background(), prometheusURL, []infrastructure.TestMetric{metric}, monitoringCAPath)).To(Succeed())
	})
}

func fleetWaitForRR(targetNS string) string {
	var rrName string
	Eventually(func() bool {
		list := &remediationv1.RemediationRequestList{}
		if err := apiReader.List(ctx, list, client.InNamespace(namespace)); err != nil {
			return false
		}
		for _, rr := range list.Items {
			if rr.Spec.TargetResource.Namespace == targetNS && rr.Spec.TargetResource.Name == "memory-eater" {
				rrName = rr.Name
				return true
			}
		}
		return false
	}, 90*time.Second, 2*time.Second).Should(BeTrue(), "fleet consent RR should be created for %s", targetNS)
	return rrName
}

func fleetAssertNoWorkflowExecution(rrName string) {
	Consistently(func() int {
		list := &workflowexecutionv1.WorkflowExecutionList{}
		if err := apiReader.List(ctx, list, client.InNamespace(namespace)); err != nil {
			return 0
		}
		count := 0
		for _, we := range list.Items {
			if we.Spec.RemediationRequestRef.Name == rrName {
				count++
			}
		}
		return count
	}, 10*time.Second, 1*time.Second).Should(Equal(0), "same-turn consent violation must not create a WorkflowExecution for %s", rrName)
}

func fleetWaitForWorkflowExecution(rrName string) {
	Eventually(func() bool {
		list := &workflowexecutionv1.WorkflowExecutionList{}
		if err := apiReader.List(ctx, list, client.InNamespace(namespace)); err != nil {
			return false
		}
		for _, we := range list.Items {
			if we.Spec.RemediationRequestRef.Name != rrName {
				continue
			}
			if we.Status.Phase == "Failed" {
				Fail(fmt.Sprintf("fleet WorkflowExecution %s failed", we.Name))
			}
			return we.Status.Phase == "Completed"
		}
		return false
	}, 5*time.Minute, 3*time.Second).Should(BeTrue(), "fleet WorkflowExecution for %s should complete", rrName)
}
