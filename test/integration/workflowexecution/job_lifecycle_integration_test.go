/*
Copyright 2025 Jordi Gil.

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

package workflowexecution

import (
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	remediationworkflowv1 "github.com/jordigilh/kubernaut/api/remediationworkflow/v1alpha1"
	workflowexecutionv1alpha1 "github.com/jordigilh/kubernaut/api/workflowexecution/v1alpha1"
	ogenclient "github.com/jordigilh/kubernaut/pkg/datastorage/ogen-client"
	"github.com/jordigilh/kubernaut/pkg/shared/contenthash"
	weconditions "github.com/jordigilh/kubernaut/pkg/workflowexecution"
	weaudit "github.com/jordigilh/kubernaut/pkg/workflowexecution/audit"
	"github.com/jordigilh/kubernaut/pkg/workflowexecution/executor"
	"github.com/jordigilh/kubernaut/test/testutil"
)

// Job Backend Integration Tests (BR-WE-014)
//
// These tests validate the Kubernetes Job execution backend with the real
// controller running against EnvTest (real K8s API server + etcd).
//
// Coverage:
// - IT-WE-014-001: Job lifecycle: Pending → Running → Completed
// - IT-WE-014-002: Job lifecycle: Pending → Running → Failed
// - IT-WE-014-003: Job spec correctness (labels, env vars, service account)
// - IT-WE-014-004: Job cleanup via finalizer during WFE deletion
// - IT-WE-014-005: Resource locking applies to Jobs (deterministic naming)
// - IT-WE-014-006: Executor dispatch selects Job backend for executionEngine="job"

var _ = Describe("Job Backend Lifecycle (BR-WE-014)", func() {
	var trustedWorkflowID string
	const missingWorkflowID = "missing-workflow"
	BeforeEach(func() {
		trustedWorkflowID = trustedWorkflowFixtureWithParameters("Job lifecycle fixture", "job", []remediationworkflowv1.RemediationWorkflowParameter{
			{Name: "REMEDIATION_TYPE", Type: "string", Description: "remediation type"},
			{Name: "TIMEOUT", Type: "integer", Description: "timeout"},
		})
	})
	trustedJobWFE := func(testID, targetResource string) *workflowexecutionv1alpha1.WorkflowExecution {
		wfe := createUniqueJobWFE(testID, targetResource)
		wfe.Spec.WorkflowRef.WorkflowID = trustedWorkflowID
		return wfe
	}
	It("IT-WE-2570-040: BR-ORCH-025 rejects an unverifiable workflow before dispatch", func() {
		wfe := trustedJobWFE("missing-declarations", fmt.Sprintf("default/apps/v1/Deployment/missing-declarations-%d", time.Now().UnixNano()))
		wfe.Spec.WorkflowRef.WorkflowID = missingWorkflowID
		wfe.Spec.Parameters = typedParametersFromStrings(map[string]string{"UNDECLARED": `"must-not-run"`})
		DeferCleanup(func() { cleanupJobWFE(wfe) })
		Expect(createWorkflowExecutionWithActiveParent(ctx, wfe)).To(Succeed())
		expectWFEIdentityRejectedBeforeMutation(wfe.Name, wfe.Namespace)
		var jobs batchv1.JobList
		Expect(k8sClient.List(ctx, &jobs, client.InNamespace(WorkflowExecutionNS), client.MatchingLabels{"kubernaut.ai/workflow-execution": wfe.Name})).To(Succeed())
		Expect(jobs.Items).To(BeEmpty())
	})
	It("IT-WE-2570-042: BR-ORCH-025 rejects inputs not declared by the live schema", func() {
		wfe := trustedJobWFE("undeclared-input", fmt.Sprintf("default/apps/v1/Deployment/undeclared-input-%d", time.Now().UnixNano()))
		wfe.Spec.Parameters = typedParametersFromStrings(map[string]string{"UNDECLARED": `"must-not-run"`})
		DeferCleanup(func() { cleanupJobWFE(wfe) })
		Expect(createWorkflowExecutionWithActiveParent(ctx, wfe)).To(Succeed())
		failed, err := waitForWFEPhase(wfe.Name, wfe.Namespace, "Failed", 15*time.Second)
		Expect(err).NotTo(HaveOccurred())
		Expect(failed.Status.FailureDetails).NotTo(BeNil())
		Expect(failed.Status.FailureDetails.Message).To(ContainSubstring("not declared"))
		var jobs batchv1.JobList
		Expect(k8sClient.List(ctx, &jobs, client.InNamespace(WorkflowExecutionNS), client.MatchingLabels{"kubernaut.ai/workflow-execution": wfe.Name})).To(Succeed())
		Expect(jobs.Items).To(BeEmpty())
	})
	DescribeTable("IT-WE-2570-030: BR-ORCH-025 verifies trusted content before dispatch", func(foreign, stale, shouldRun bool) {
		namespace := DefaultNamespace
		if foreign {
			namespace = WorkflowExecutionNS
		}
		rw := &remediationworkflowv1.RemediationWorkflow{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("it-identity-%d", time.Now().UnixNano()), Namespace: namespace},
			Spec: remediationworkflowv1.RemediationWorkflowSpec{
				Version: "1.0.0", ActionType: "RestartPod",
				Description: remediationworkflowv1.RemediationWorkflowDescription{What: "Identity test", WhenToUse: "Test workflow execution"},
				Labels:      remediationworkflowv1.RemediationWorkflowLabels{Severity: []string{"critical"}, Environment: []string{"production"}, Component: []string{"v1/Pod"}, Priority: "P1"},
				Execution:   remediationworkflowv1.RemediationWorkflowExecution{Engine: "job", Bundle: testutil.ValidBundleRef},
				Parameters:  []remediationworkflowv1.RemediationWorkflowParameter{{Name: "P", Type: "string", Description: "test value"}},
			},
		}
		Expect(k8sClient.Create(ctx, rw)).To(Succeed())
		DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, rw))).To(Succeed()) })
		content, err := contenthash.MarshalCleanCRDContent(rw)
		Expect(err).NotTo(HaveOccurred())
		workflowID := contenthash.DeterministicUUID(contenthash.ComputeContentHash(string(content)))
		rw.Status.WorkflowID = workflowID
		Expect(k8sClient.Status().Update(ctx, rw)).To(Succeed())
		if stale {
			rw.Spec.Version = "2.0.0"
			Expect(k8sClient.Update(ctx, rw)).To(Succeed())
		}
		wfe := createUniqueJobWFE(fmt.Sprintf("identity-%d", time.Now().UnixNano()), fmt.Sprintf("default/apps/v1/Deployment/identity-%d", time.Now().UnixNano()))
		wfe.Spec.WorkflowRef.WorkflowID = workflowID
		DeferCleanup(func() { cleanupJobWFE(wfe) })
		Expect(createWorkflowExecutionWithActiveParent(ctx, wfe)).To(Succeed())
		if shouldRun {
			Eventually(func() string {
				updated, err := getWFE(wfe.Name, wfe.Namespace)
				if err != nil {
					return ""
				}
				return updated.Status.Phase
			}, 30*time.Second, 200*time.Millisecond).Should(Equal(string(workflowexecutionv1alpha1.PhaseRunning)))
		} else {
			expectWFEIdentityRejectedBeforeMutation(wfe.Name, wfe.Namespace)
		}
		var jobs batchv1.JobList
		Expect(k8sClient.List(ctx, &jobs, client.InNamespace(WorkflowExecutionNS), client.MatchingLabels{"kubernaut.ai/workflow-execution": wfe.Name})).To(Succeed())
		if shouldRun {
			Expect(jobs.Items).To(HaveLen(1))
		} else {
			Expect(jobs.Items).To(BeEmpty())
		}
	},
		Entry("trusted matching workflow", false, false, true),
		Entry("foreign workflow", true, false, false),
		Entry("stale workflow content", false, true, false),
	)

	It("IT-WE-2570-012: BR-ORCH-025 rejects an unregistered workflow before creating a Job", func() {
		targetResource := fmt.Sprintf("default/apps/v1/Deployment/no-catalog-%d", time.Now().UnixNano())
		wfe := createUniqueJobWFE("no-catalog", targetResource)
		wfe.Spec.WorkflowRef.WorkflowID = fmt.Sprintf("missing-%d", time.Now().UnixNano())
		DeferCleanup(func() { cleanupJobWFE(wfe) })
		Expect(createWorkflowExecutionWithActiveParent(ctx, wfe)).To(Succeed())
		expectWFEIdentityRejectedBeforeMutation(wfe.Name, wfe.Namespace)
		var jobs batchv1.JobList
		Expect(k8sClient.List(ctx, &jobs, client.InNamespace(WorkflowExecutionNS), client.MatchingLabels{"kubernaut.ai/workflow-execution": wfe.Name})).To(Succeed())
		Expect(jobs.Items).To(BeEmpty())
	})

	Context("Job Creation and Status Sync", func() {

		It("should create a Job and transition to Running (IT-WE-014-001)", func() {
			targetResource := fmt.Sprintf("default/apps/v1/Deployment/job-lifecycle-success-%d", time.Now().UnixNano())
			wfe := trustedJobWFE("success", targetResource)

			defer func() {
				cleanupJobWFE(wfe)
			}()

			By("Creating a WFE with executionEngine=job")
			Expect(createWorkflowExecutionWithActiveParent(ctx, wfe)).To(Succeed())

			By("Waiting for controller to create a Job and transition to Running")
			Eventually(func() string {
				updated, err := getWFE(wfe.Name, wfe.Namespace)
				if err != nil {
					return ""
				}
				return updated.Status.Phase
			}, 15*time.Second, 200*time.Millisecond).Should(Equal(string(workflowexecutionv1alpha1.PhaseRunning)),
				"Controller should dispatch to JobExecutor and create a Job")

			By("Verifying a Job was created in the execution namespace")
			job, err := waitForJobCreation(wfe.Name, 5*time.Second)
			Expect(err).ToNot(HaveOccurred(), "Job should be created in execution namespace")

			By("Verifying ExecutionRef is set on WFE status")
			updated, err := getWFE(wfe.Name, wfe.Namespace)
			Expect(err).ToNot(HaveOccurred())
			Expect(updated.Status.ExecutionRef).ToNot(BeNil(), "ExecutionRef must be set after Job creation")
			Expect(updated.Status.ExecutionRef.Name).To(Equal(job.Name))

			By("Simulating Job completion")
			Expect(simulateJobCompletion(job, true)).To(Succeed())

			By("Waiting for WFE to transition to Completed")
			Eventually(func() string {
				updated, err := getWFE(wfe.Name, wfe.Namespace)
				if err != nil {
					return ""
				}
				return updated.Status.Phase
			}, 15*time.Second, 200*time.Millisecond).Should(Equal(string(workflowexecutionv1alpha1.PhaseCompleted)),
				"WFE should transition to Completed when Job succeeds")

			GinkgoWriter.Printf("✅ IT-WE-014-001: Job lifecycle Pending→Running→Completed passed\n")
		})

		It("should handle Job failure correctly (IT-WE-014-002)", func() {
			targetResource := fmt.Sprintf("default/apps/v1/Deployment/job-lifecycle-fail-%d", time.Now().UnixNano())
			wfe := trustedJobWFE("failure", targetResource)

			defer func() {
				cleanupJobWFE(wfe)
			}()

			By("Creating a WFE with executionEngine=job")
			Expect(createWorkflowExecutionWithActiveParent(ctx, wfe)).To(Succeed())

			By("Waiting for Running phase")
			Eventually(func() string {
				updated, err := getWFE(wfe.Name, wfe.Namespace)
				if err != nil {
					return ""
				}
				return updated.Status.Phase
			}, 15*time.Second, 200*time.Millisecond).Should(Equal(string(workflowexecutionv1alpha1.PhaseRunning)))

			By("Getting the created Job")
			job, err := waitForJobCreation(wfe.Name, 5*time.Second)
			Expect(err).ToNot(HaveOccurred())

			By("Simulating Job failure")
			Expect(simulateJobCompletion(job, false)).To(Succeed())

			By("Waiting for WFE to transition to Failed")
			Eventually(func() string {
				updated, err := getWFE(wfe.Name, wfe.Namespace)
				if err != nil {
					return ""
				}
				return updated.Status.Phase
			}, 15*time.Second, 200*time.Millisecond).Should(Equal(string(workflowexecutionv1alpha1.PhaseFailed)),
				"WFE should transition to Failed when Job fails")

			GinkgoWriter.Printf("✅ IT-WE-014-002: Job lifecycle Pending→Running→Failed passed\n")
		})
	})

	Context("Job Spec Correctness", func() {

		It("should create Job with correct labels and env vars (IT-WE-014-003)", func() {
			targetResource := fmt.Sprintf("default/apps/v1/Deployment/job-spec-%d", time.Now().UnixNano())
			wfe := trustedJobWFE("spec-check", targetResource)
			wfe.Spec.Parameters = typedParametersFromStrings(map[string]string{
				"REMEDIATION_TYPE": "restart",
				"TIMEOUT":          "300",
			})

			defer func() {
				cleanupJobWFE(wfe)
			}()

			By("Creating a WFE with parameters")
			Expect(createWorkflowExecutionWithActiveParent(ctx, wfe)).To(Succeed())

			By("Waiting for Job creation")
			job, err := waitForJobCreation(wfe.Name, 15*time.Second)
			Expect(err).ToNot(HaveOccurred())

			By("Verifying Job labels")
			Expect(job.Labels).To(HaveKeyWithValue("kubernaut.ai/workflow-execution", wfe.Name))
			Expect(job.Labels).To(HaveKeyWithValue("kubernaut.ai/workflow-id", wfe.Spec.WorkflowRef.WorkflowID))
			Expect(job.Labels).To(HaveKeyWithValue("kubernaut.ai/execution-engine", "job"))

			By("Verifying Job uses the immutable WFE/RR identity (DD-WE-010)")
			expectedName := executor.JobExecutionResourceName(wfe)
			Expect(job.Name).To(Equal(expectedName), "Job name must be deterministic for this WFE/RR execution")

			By("Verifying container spec")
			Expect(job.Spec.Template.Spec.Containers).To(HaveLen(1))
			container := job.Spec.Template.Spec.Containers[0]
			Expect(container.Image).To(Equal("ghcr.io/kubernaut/workflows/test@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"))
			Expect(container.Name).To(Equal("workflow"))

			By("Verifying environment variables include TARGET_RESOURCE and parameters")
			envNames := make(map[string]string)
			for _, env := range container.Env {
				envNames[env.Name] = env.Value
			}
			Expect(envNames).To(HaveKeyWithValue("TARGET_RESOURCE", targetResource))
			Expect(envNames).To(HaveKeyWithValue("REMEDIATION_TYPE", "restart"))
			Expect(envNames).To(HaveKeyWithValue("TIMEOUT", "300"))

			By("Verifying no platform default SA is injected when WFE has no ExecutionConfig SA (DD-WE-005 v2)")
			Expect(job.Spec.Template.Spec.ServiceAccountName).To(BeEmpty())

			By("Verifying backoff limit is 0 (no retries)")
			Expect(*job.Spec.BackoffLimit).To(Equal(int32(0)), "BackoffLimit should be 0 for fail-fast behavior")

			GinkgoWriter.Printf("✅ IT-WE-014-003: Job spec correctness verified\n")
		})
	})

	// DD-TIMEOUT-002 / Issue #2176: proves the real JobExecutor (invoked
	// through the production WFE controller loop, not called directly)
	// derives the Job's ActiveDeadlineSeconds from Spec.TimesOutAt, RO's
	// authoritative absolute deadline, rather than the 30m default.
	Context("DD-TIMEOUT-002: TimesOutAt propagation to Job ActiveDeadlineSeconds", func() {
		It("IT-WE-2176-001: sets Job ActiveDeadlineSeconds from WFE Spec.TimesOutAt", func() {
			targetResource := fmt.Sprintf("default/apps/v1/Deployment/job-timeout-%d", time.Now().UnixNano())
			wfe := trustedJobWFE("timeout-2176", targetResource)
			deadline := metav1.NewTime(time.Now().Add(5 * time.Minute))
			wfe.Spec.TimesOutAt = &deadline

			defer func() {
				cleanupJobWFE(wfe)
			}()

			By("Creating a WFE with an explicit Spec.TimesOutAt")
			Expect(createWorkflowExecutionWithActiveParent(ctx, wfe)).To(Succeed())

			By("Waiting for the real controller to create a Job")
			job, err := waitForJobCreation(wfe.Name, 15*time.Second)
			Expect(err).ToNot(HaveOccurred())

			By("Verifying ActiveDeadlineSeconds is sourced from Spec.TimesOutAt, not the 30m default")
			Expect(job.Spec.ActiveDeadlineSeconds).ToNot(BeNil())
			// Tolerance accounts for time elapsed between test setup and the
			// production controller's Job-creation reconcile.
			Expect(*job.Spec.ActiveDeadlineSeconds).To(BeNumerically("~", 5*60, 10),
				"DD-TIMEOUT-002: ActiveDeadlineSeconds should reflect the ~5m remaining until Spec.TimesOutAt, not the 30m default")

			GinkgoWriter.Printf("✅ IT-WE-2176-001: Job ActiveDeadlineSeconds sourced from Spec.TimesOutAt\n")
		})
	})

	Context("Job Cleanup via Finalizer", func() {

		It("should clean up Job when WFE is deleted (IT-WE-014-004)", func() {
			targetResource := fmt.Sprintf("default/apps/v1/Deployment/job-cleanup-%d", time.Now().UnixNano())
			wfe := trustedJobWFE("cleanup", targetResource)

			By("Creating a WFE with executionEngine=job")
			Expect(createWorkflowExecutionWithActiveParent(ctx, wfe)).To(Succeed())

			By("Waiting for Running phase (Job created + finalizer added)")
			Eventually(func() string {
				updated, err := getWFE(wfe.Name, wfe.Namespace)
				if err != nil {
					return ""
				}
				return updated.Status.Phase
			}, 15*time.Second, 200*time.Millisecond).Should(Equal(string(workflowexecutionv1alpha1.PhaseRunning)))

			By("Verifying Job exists")
			_, err := waitForJobCreation(wfe.Name, 5*time.Second)
			Expect(err).ToNot(HaveOccurred())

			By("Verifying finalizer is present")
			updated, err := getWFE(wfe.Name, wfe.Namespace)
			Expect(err).ToNot(HaveOccurred())
			Expect(updated.Finalizers).ToNot(BeEmpty(), "Finalizer must be present to ensure Job cleanup")

			By("Deleting the WFE")
			Expect(k8sClient.Delete(ctx, wfe)).To(Succeed())

			By("Waiting for WFE to be fully deleted (finalizer cleanup)")
			Eventually(func() bool {
				_, err := getWFE(wfe.Name, wfe.Namespace)
				return err != nil // Should return NotFound
			}, 15*time.Second, 500*time.Millisecond).Should(BeTrue(),
				"WFE should be fully deleted after finalizer cleanup")

			By("Verifying Job was cleaned up")
			jobList := &batchv1.JobList{}
			Expect(k8sClient.List(ctx, jobList, client.InNamespace(WorkflowExecutionNS), client.MatchingLabels{
				"kubernaut.ai/workflow-execution": wfe.Name,
			})).To(Succeed())
			Expect(jobList.Items).To(BeEmpty(), "Job should be deleted during WFE cleanup")

			GinkgoWriter.Printf("✅ IT-WE-014-004: Job cleanup via finalizer passed\n")
		})
	})

	Context("Resource Locking (DD-WE-003)", func() {

		It("should use deterministic Job naming for resource locking (IT-WE-014-005)", func() {
			// Two WFEs targeting the same resource should produce the same Job name
			// This is how resource locking works - the second WFE gets an "AlreadyExists"
			// error when trying to create a Job with the same name
			targetResource := fmt.Sprintf("default/apps/v1/Deployment/job-lock-test-%d", time.Now().UnixNano())

			wfe1 := trustedJobWFE("lock1", targetResource)
			defer func() {
				cleanupJobWFE(wfe1)
			}()

			By("Creating first WFE targeting the resource")
			Expect(createWorkflowExecutionWithActiveParent(ctx, wfe1)).To(Succeed())

			By("Waiting for first WFE to reach Running (Job created)")
			Eventually(func() string {
				updated, err := getWFE(wfe1.Name, wfe1.Namespace)
				if err != nil {
					return ""
				}
				return updated.Status.Phase
			}, 15*time.Second, 200*time.Millisecond).Should(Equal(string(workflowexecutionv1alpha1.PhaseRunning)))

			By("Verifying the Job name uses the immutable WFE/RR identity")
			job, err := waitForJobCreation(wfe1.Name, 5*time.Second)
			Expect(err).ToNot(HaveOccurred())
			expectedName := executor.JobExecutionResourceName(wfe1)
			Expect(job.Name).To(Equal(expectedName),
				"Job name must be deterministic for this WFE/RR execution")

			GinkgoWriter.Printf("✅ IT-WE-014-005: Deterministic Job naming for resource locking verified\n")
		})
	})

	Context("Executor Dispatch", func() {

		It("should select Job executor for executionEngine=job (IT-WE-014-006)", func() {
			targetResource := fmt.Sprintf("default/apps/v1/Deployment/job-dispatch-%d", time.Now().UnixNano())
			wfe := trustedJobWFE("dispatch", targetResource)

			defer func() {
				cleanupJobWFE(wfe)
			}()

			By("Creating WFE with executionEngine=job")
			Expect(createWorkflowExecutionWithActiveParent(ctx, wfe)).To(Succeed())

			By("Verifying a Job (not PipelineRun) was created")
			Eventually(func() bool {
				updated, err := getWFE(wfe.Name, wfe.Namespace)
				if err != nil {
					return false
				}
				return updated.Status.ExecutionRef != nil && updated.Status.ExecutionRef.Name != ""
			}, 15*time.Second, 200*time.Millisecond).Should(BeTrue())

			// Verify it's a Job, not a PipelineRun
			jobList := &batchv1.JobList{}
			Expect(k8sClient.List(ctx, jobList, client.InNamespace(WorkflowExecutionNS), client.MatchingLabels{
				"kubernaut.ai/workflow-execution": wfe.Name,
			})).To(Succeed())
			Expect(jobList.Items).To(HaveLen(1), "Exactly one Job should be created")
			Expect(jobList.Items[0].Labels["kubernaut.ai/execution-engine"]).To(Equal("job"))

			// Verify NO PipelineRun was created
			prList := &corev1.PodList{} // Using generic list since Tekton types share labels
			Expect(k8sClient.List(ctx, prList, client.InNamespace(WorkflowExecutionNS), client.MatchingLabels{
				"kubernaut.ai/workflow-execution": wfe.Name,
				"kubernaut.ai/execution-engine":   "tekton",
			})).To(Succeed())
			Expect(prList.Items).To(BeEmpty(), "No Tekton resources should be created for Job engine")

			GinkgoWriter.Printf("✅ IT-WE-014-006: Executor dispatch correctly selected Job backend\n")
		})

		It("IT-WE-2512-003: repeated production reconciles keep one Job and one execution reference", func() {
			targetResource := fmt.Sprintf("default/apps/v1/Deployment/job-reentry-%d", time.Now().UnixNano())
			wfe := trustedJobWFE("reentry", targetResource)
			defer cleanupJobWFE(wfe)
			Expect(createWorkflowExecutionWithActiveParent(ctx, wfe)).To(Succeed())

			Eventually(func() string {
				updated, err := getWFE(wfe.Name, wfe.Namespace)
				if err != nil {
					return ""
				}
				return updated.Status.Phase
			}, 15*time.Second, 200*time.Millisecond).Should(Equal(string(workflowexecutionv1alpha1.PhaseRunning)))
			job, err := waitForJobCreation(wfe.Name, 5*time.Second)
			Expect(err).NotTo(HaveOccurred())

			Eventually(func() error {
				updated, getErr := getWFE(wfe.Name, wfe.Namespace)
				if getErr != nil {
					return getErr
				}
				if updated.Annotations == nil {
					updated.Annotations = make(map[string]string)
				}
				updated.Annotations["test.kubernaut.ai/reentry-probe"] = "true"
				return k8sClient.Update(ctx, updated)
			}, 10*time.Second, 200*time.Millisecond).Should(Succeed())
			Eventually(func() string {
				current, getErr := getWFE(wfe.Name, wfe.Namespace)
				if getErr != nil {
					return ""
				}
				return current.Status.Phase
			}, 15*time.Second, 200*time.Millisecond).Should(Equal(string(workflowexecutionv1alpha1.PhaseRunning)))

			jobs := &batchv1.JobList{}
			Expect(k8sClient.List(ctx, jobs, client.InNamespace(WorkflowExecutionNS), client.MatchingLabels{
				"kubernaut.ai/workflow-execution": wfe.Name,
			})).To(Succeed())
			Expect(jobs.Items).To(HaveLen(1))
			updated, err := getWFE(wfe.Name, wfe.Namespace)
			Expect(err).NotTo(HaveOccurred())
			Expect(updated.Status.ExecutionRef).NotTo(BeNil())
			Expect(updated.Status.ExecutionRef.Name).To(Equal(job.Name))
		})
	})

	// ========================================
	// External Job Deletion (IT-WE-014-010 to IT-WE-014-012)
	// BR-WE-007 equivalent: Handle externally deleted execution resources
	// ========================================

	Context("External Job Deletion (BR-WE-007)", func() {

		It("should detect external Job deletion and mark WFE as Failed (IT-WE-014-010)", func() {
			targetResource := fmt.Sprintf("default/apps/v1/Deployment/job-ext-del-%d", time.Now().UnixNano())
			wfe := trustedJobWFE("ext-del", targetResource)

			defer func() {
				cleanupJobWFE(wfe)
			}()

			By("Creating a WFE with executionEngine=job")
			Expect(createWorkflowExecutionWithActiveParent(ctx, wfe)).To(Succeed())

			By("Waiting for WFE to transition to Running (Job created)")
			Eventually(func() string {
				updated, err := getWFE(wfe.Name, wfe.Namespace)
				if err != nil {
					return ""
				}
				return updated.Status.Phase
			}, 15*time.Second, 200*time.Millisecond).Should(Equal(string(workflowexecutionv1alpha1.PhaseRunning)))

			By("Verifying Job exists")
			job, err := waitForJobCreation(wfe.Name, 5*time.Second)
			Expect(err).ToNot(HaveOccurred())

			By("Simulating external Job deletion (operator action)")
			propagation := metav1.DeletePropagationBackground
			Expect(k8sClient.Delete(ctx, job, &client.DeleteOptions{
				PropagationPolicy: &propagation,
			})).To(Succeed())
			GinkgoWriter.Printf("🗑️  Job %s deleted externally\n", job.Name)

			By("Waiting for controller to detect deletion and update WFE status")
			// Job backend relies on periodic requeue (~10s) for deletion detection
			Eventually(func(g Gomega) {
				updated, err := getWFE(wfe.Name, wfe.Namespace)
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(updated.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhaseFailed),
					"WFE should transition to Failed when Job is externally deleted")
			}, 30*time.Second, 500*time.Millisecond).Should(Succeed())

			By("Verifying failure details indicate external deletion")
			failedWFE, err := getWFE(wfe.Name, wfe.Namespace)
			Expect(err).ToNot(HaveOccurred())
			Expect(failedWFE.Status.FailureDetails).ToNot(BeNil(), "FailureDetails should be populated")

			By("Verifying WFE remains Failed (no retry loop)")
			Consistently(func(g Gomega) {
				updated, err := getWFE(wfe.Name, wfe.Namespace)
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(updated.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhaseFailed),
					"WFE should remain Failed (no retry loop)")
			}, 5*time.Second, 1*time.Second).Should(Succeed())

			GinkgoWriter.Printf("✅ IT-WE-014-010: External Job deletion detected, WFE Failed\n")
		})

		It("should set AuditRecorded condition on external Job deletion (IT-WE-014-011)", func() {
			targetResource := fmt.Sprintf("default/apps/v1/Deployment/job-ext-del-audit-%d", time.Now().UnixNano())
			wfe := trustedJobWFE("ext-del-audit", targetResource)

			defer func() {
				cleanupJobWFE(wfe)
			}()

			By("Creating a WFE with executionEngine=job")
			Expect(createWorkflowExecutionWithActiveParent(ctx, wfe)).To(Succeed())

			By("Waiting for Running phase")
			Eventually(func() string {
				updated, err := getWFE(wfe.Name, wfe.Namespace)
				if err != nil {
					return ""
				}
				return updated.Status.Phase
			}, 15*time.Second, 200*time.Millisecond).Should(Equal(string(workflowexecutionv1alpha1.PhaseRunning)))

			By("Getting and deleting the Job externally")
			job, err := waitForJobCreation(wfe.Name, 5*time.Second)
			Expect(err).ToNot(HaveOccurred())
			propagation := metav1.DeletePropagationBackground
			Expect(k8sClient.Delete(ctx, job, &client.DeleteOptions{
				PropagationPolicy: &propagation,
			})).To(Succeed())

			By("Waiting for WFE to transition to Failed")
			Eventually(func(g Gomega) {
				updated, err := getWFE(wfe.Name, wfe.Namespace)
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(updated.Status.Phase).To(Equal(workflowexecutionv1alpha1.PhaseFailed))
			}, 30*time.Second, 500*time.Millisecond).Should(Succeed())

			By("Verifying AuditRecorded condition is set (BR-WE-006)")
			failedWFE, err := getWFE(wfe.Name, wfe.Namespace)
			Expect(err).ToNot(HaveOccurred())

			Expect(weconditions.IsConditionTrue(failedWFE, weconditions.ConditionAuditRecorded)).To(BeTrue(),
				"AuditRecorded condition should be set (proves controller attempted audit for external Job deletion)")

			auditCondition := weconditions.GetCondition(failedWFE, weconditions.ConditionAuditRecorded)
			GinkgoWriter.Printf("✅ IT-WE-014-011: AuditRecorded condition set on external Job deletion\n")
			GinkgoWriter.Printf("   AuditRecorded Status: %s, Reason: %s\n", auditCondition.Status, auditCondition.Reason)
		})

		It("should NOT misidentify normal Job completion as external deletion (IT-WE-014-012)", func() {
			targetResource := fmt.Sprintf("default/apps/v1/Deployment/job-normal-complete-%d", time.Now().UnixNano())
			wfe := trustedJobWFE("normal-complete", targetResource)

			defer func() {
				cleanupJobWFE(wfe)
			}()

			By("Creating a WFE with executionEngine=job")
			Expect(createWorkflowExecutionWithActiveParent(ctx, wfe)).To(Succeed())

			By("Waiting for Running phase")
			Eventually(func() string {
				updated, err := getWFE(wfe.Name, wfe.Namespace)
				if err != nil {
					return ""
				}
				return updated.Status.Phase
			}, 15*time.Second, 200*time.Millisecond).Should(Equal(string(workflowexecutionv1alpha1.PhaseRunning)))

			By("Simulating normal Job completion (NOT external deletion)")
			job, err := waitForJobCreation(wfe.Name, 5*time.Second)
			Expect(err).ToNot(HaveOccurred())
			Expect(simulateJobCompletion(job, true)).To(Succeed())

			By("Verifying WFE transitions to Completed (NOT Failed)")
			Eventually(func() string {
				updated, err := getWFE(wfe.Name, wfe.Namespace)
				if err != nil {
					return ""
				}
				return updated.Status.Phase
			}, 15*time.Second, 200*time.Millisecond).Should(Equal(string(workflowexecutionv1alpha1.PhaseCompleted)),
				"WFE should complete normally (not trigger external deletion logic)")

			completedWFE, err := getWFE(wfe.Name, wfe.Namespace)
			Expect(err).ToNot(HaveOccurred())
			Expect(completedWFE.Status.FailureDetails).To(BeNil(),
				"Completed WFE should NOT have FailureDetails")

			GinkgoWriter.Printf("✅ IT-WE-014-012: Normal Job completion NOT misidentified as external deletion\n")
		})
	})

	// ========================================
	// Condition Lifecycle for Job Backend (IT-WE-014-013 to IT-WE-014-015)
	// BR-WE-006 equivalent: Kubernetes conditions for Jobs
	// ========================================

	Context("Job Condition Lifecycle (BR-WE-006)", func() {

		It("should set ExecutionCreated condition after Job creation (IT-WE-014-013)", func() {
			targetResource := fmt.Sprintf("default/apps/v1/Deployment/job-cond-created-%d", time.Now().UnixNano())
			wfe := trustedJobWFE("cond-created", targetResource)

			defer func() {
				cleanupJobWFE(wfe)
			}()

			By("Creating a WFE with executionEngine=job")
			Expect(createWorkflowExecutionWithActiveParent(ctx, wfe)).To(Succeed())

			By("Waiting for ExecutionCreated condition to be set")
			key := client.ObjectKeyFromObject(wfe)
			Eventually(func() []metav1.Condition {
				updated := &workflowexecutionv1alpha1.WorkflowExecution{}
				_ = k8sClient.Get(ctx, key, updated)
				return updated.Status.Conditions
			}, 30*time.Second, 1*time.Second).Should(ContainElement(
				And(
					HaveField("Type", weconditions.ConditionExecutionCreated),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", weconditions.ReasonExecutionCreated),
				),
			), "ExecutionCreated condition should be set after Job creation")

			By("Verifying Job was actually created")
			job, err := waitForJobCreation(wfe.Name, 10*time.Second)
			Expect(err).ToNot(HaveOccurred())

			By("Verifying condition message includes Job name")
			updated := &workflowexecutionv1alpha1.WorkflowExecution{}
			Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
			condition := weconditions.GetCondition(updated, weconditions.ConditionExecutionCreated)
			Expect(condition.Message).To(ContainSubstring(job.Name))

			GinkgoWriter.Printf("✅ IT-WE-014-013: ExecutionCreated condition set for Job backend\n")
		})

		It("should set all conditions during successful Job lifecycle (IT-WE-014-014)", func() {
			targetResource := fmt.Sprintf("default/apps/v1/Deployment/job-cond-lifecycle-%d", time.Now().UnixNano())
			wfe := trustedJobWFE("cond-lifecycle", targetResource)

			defer func() {
				cleanupJobWFE(wfe)
			}()

			By("Creating a WFE with executionEngine=job")
			Expect(createWorkflowExecutionWithActiveParent(ctx, wfe)).To(Succeed())

			key := client.ObjectKeyFromObject(wfe)

			By("Waiting for ExecutionCreated condition")
			Eventually(func() bool {
				updated := &workflowexecutionv1alpha1.WorkflowExecution{}
				_ = k8sClient.Get(ctx, key, updated)
				return weconditions.IsConditionTrue(updated, weconditions.ConditionExecutionCreated)
			}, 60*time.Second, 1*time.Second).Should(BeTrue())

			By("Waiting for ExecutionRunning condition")
			Eventually(func() bool {
				updated := &workflowexecutionv1alpha1.WorkflowExecution{}
				_ = k8sClient.Get(ctx, key, updated)
				return weconditions.IsConditionTrue(updated, weconditions.ConditionExecutionRunning)
			}, 60*time.Second, 1*time.Second).Should(BeTrue())

			By("Simulating Job completion")
			job, err := waitForJobCreation(wfe.Name, 10*time.Second)
			Expect(err).ToNot(HaveOccurred())
			Expect(simulateJobCompletion(job, true)).To(Succeed())

			By("Waiting for ExecutionComplete condition (True = success)")
			Eventually(func() bool {
				updated := &workflowexecutionv1alpha1.WorkflowExecution{}
				_ = k8sClient.Get(ctx, key, updated)
				return weconditions.IsConditionTrue(updated, weconditions.ConditionExecutionComplete)
			}, 60*time.Second, 1*time.Second).Should(BeTrue())

			By("Waiting for WFE to reach Completed phase")
			Eventually(func() string {
				updated := &workflowexecutionv1alpha1.WorkflowExecution{}
				_ = k8sClient.Get(ctx, key, updated)
				return updated.Status.Phase
			}, 15*time.Second, 1*time.Second).Should(Equal(workflowexecutionv1alpha1.PhaseCompleted))

			By("Verifying all 4 conditions are present")
			updated := &workflowexecutionv1alpha1.WorkflowExecution{}
			Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
			// #2792: ExecutionCreationAttempted is persisted durably before
			// executor Create (deletion-safeguard evidence), adding a sixth
			// condition to the successful lifecycle.
			Expect(updated.Status.Conditions).To(HaveLen(6),
				"Complete Job lifecycle should have 6 conditions: CreationAttempted, Created, Running, Complete, AuditRecorded, Ready")

			Expect(weconditions.IsConditionTrue(updated, weconditions.ConditionExecutionCreated)).To(BeTrue())
			Expect(weconditions.IsConditionTrue(updated, weconditions.ConditionExecutionRunning)).To(BeTrue())
			Expect(weconditions.IsConditionTrue(updated, weconditions.ConditionExecutionComplete)).To(BeTrue())
			Expect(weconditions.IsConditionTrue(updated, weconditions.ConditionAuditRecorded)).To(BeTrue(),
				"AuditRecorded condition should be True after successful Job completion")

			GinkgoWriter.Printf("✅ IT-WE-014-014: Complete Job condition lifecycle (success) verified\n")
		})

		It("should set conditions and FailureDetails on Job failure (IT-WE-014-015)", func() {
			targetResource := fmt.Sprintf("default/apps/v1/Deployment/job-cond-fail-%d", time.Now().UnixNano())
			wfe := trustedJobWFE("cond-fail", targetResource)

			defer func() {
				cleanupJobWFE(wfe)
			}()

			By("Creating a WFE with executionEngine=job")
			Expect(createWorkflowExecutionWithActiveParent(ctx, wfe)).To(Succeed())

			By("Waiting for Running phase")
			Eventually(func() string {
				updated, err := getWFE(wfe.Name, wfe.Namespace)
				if err != nil {
					return ""
				}
				return updated.Status.Phase
			}, 15*time.Second, 200*time.Millisecond).Should(Equal(string(workflowexecutionv1alpha1.PhaseRunning)))

			By("Simulating Job failure")
			job, err := waitForJobCreation(wfe.Name, 5*time.Second)
			Expect(err).ToNot(HaveOccurred())
			Expect(simulateJobCompletion(job, false)).To(Succeed())

			By("Waiting for WFE to transition to Failed")
			key := client.ObjectKeyFromObject(wfe)
			Eventually(func() string {
				updated := &workflowexecutionv1alpha1.WorkflowExecution{}
				_ = k8sClient.Get(ctx, key, updated)
				return updated.Status.Phase
			}, 15*time.Second, 200*time.Millisecond).Should(Equal(workflowexecutionv1alpha1.PhaseFailed))

			By("Verifying ExecutionComplete condition is False (failure)")
			failedWFE := &workflowexecutionv1alpha1.WorkflowExecution{}
			Expect(k8sClient.Get(ctx, key, failedWFE)).To(Succeed())

			completeCond := weconditions.GetCondition(failedWFE, weconditions.ConditionExecutionComplete)
			Expect(completeCond).ToNot(BeNil(), "ExecutionComplete condition should exist on failure")
			Expect(completeCond.Status).To(Equal(metav1.ConditionFalse),
				"ExecutionComplete should be False on Job failure")

			By("Verifying FailureDetails is populated")
			Expect(failedWFE.Status.FailureDetails).ToNot(BeNil(),
				"FailureDetails should be populated on Job failure")

			By("Verifying AuditRecorded condition exists")
			Expect(weconditions.IsConditionTrue(failedWFE, weconditions.ConditionAuditRecorded)).To(BeTrue(),
				"AuditRecorded condition should be set (controller attempted audit for Job failure)")

			GinkgoWriter.Printf("✅ IT-WE-014-015: Job failure conditions + FailureDetails verified\n")
		})
	})
})

// ========================================
// Issue #374: Pre-execution Cleanup of Completed Jobs (DD-WE-003)
// Tests: Sequential remediation and concurrent lock preservation
// ========================================

var _ = Describe("Job Pre-execution Cleanup (Issue #374, DD-WE-003)", func() {
	var workflowID, differentID string
	BeforeEach(func() {
		workflowID = trustedWorkflowFixture("Sequential job fixture", "job")
		differentID = trustedWorkflowFixture("Sequential job alternate fixture", "job")
	})
	sequentialWFE := func(testID, target string) *workflowexecutionv1alpha1.WorkflowExecution {
		wfe := createUniqueJobWFE(testID, target)
		wfe.Spec.WorkflowRef.WorkflowID = workflowID
		return wfe
	}

	Context("Sequential Remediation", func() {

		It("should allow a different workflow WFE after first completes for same target (IT-WE-2512-001, IT-WE-374-001)", func() {
			targetResource := fmt.Sprintf("default/apps/v1/Deployment/seq-remediation-%d", time.Now().UnixNano())

			By("Phase 1: Creating first WFE targeting the resource")
			wfe1 := sequentialWFE("seq1", targetResource)
			defer cleanupJobWFE(wfe1)
			Expect(createWorkflowExecutionWithActiveParent(ctx, wfe1)).To(Succeed())

			By("Waiting for first WFE to reach Running (Job created)")
			Eventually(func() string {
				updated, err := getWFE(wfe1.Name, wfe1.Namespace)
				if err != nil {
					return ""
				}
				return updated.Status.Phase
			}, 15*time.Second, 200*time.Millisecond).Should(Equal(workflowexecutionv1alpha1.PhaseRunning),
				"WFE1 should reach Running phase")

			By("Getting the Job and simulating successful completion")
			job1, err := waitForJobCreation(wfe1.Name, 5*time.Second)
			Expect(err).ToNot(HaveOccurred())
			expectedJobName := executor.JobExecutionResourceName(wfe1)
			Expect(job1.Name).To(Equal(expectedJobName), "Job name must be deterministic for WFE1/RR1")
			oldJobName := job1.Name

			Expect(simulateJobCompletion(job1, true)).To(Succeed())

			By("Waiting for first WFE to reach Completed")
			Eventually(func() string {
				updated, err := getWFE(wfe1.Name, wfe1.Namespace)
				if err != nil {
					return ""
				}
				return updated.Status.Phase
			}, 15*time.Second, 200*time.Millisecond).Should(Equal(workflowexecutionv1alpha1.PhaseCompleted),
				"WFE1 should reach Completed phase")

			By("Phase 2: Creating a different workflow for the SAME target resource")
			wfe2 := sequentialWFE("seq2", targetResource)
			wfe2.Spec.WorkflowRef.WorkflowID = differentID
			wfe2.Spec.WorkflowRef.ExecutionBundle = "registry.example.com/workflows/sequence-b:v2"
			defer cleanupJobWFE(wfe2)
			Expect(createWorkflowExecutionWithActiveParent(ctx, wfe2)).To(Succeed())

			By("Waiting for second WFE to reach Running without stale Job replacement")
			Eventually(func() string {
				updated, err := getWFE(wfe2.Name, wfe2.Namespace)
				if err != nil {
					return ""
				}
				return updated.Status.Phase
			}, 30*time.Second, 200*time.Millisecond).Should(Equal(workflowexecutionv1alpha1.PhaseRunning),
				"WFE2 should reach Running phase with its own identity")

			By("Verifying a new Job was created for WFE2")
			job2, err := waitForJobCreation(wfe2.Name, 10*time.Second)
			Expect(err).ToNot(HaveOccurred())
			Expect(job2.Name).To(Equal(executor.JobExecutionResourceName(wfe2)),
				"New Job should use WFE2/RR2 identity")
			Expect(job2.Name).ToNot(Equal(oldJobName), "WFE2 must not reuse WFE1's retained Job")
			Expect(job2.Spec.Template.Spec.Containers[0].Image).To(Equal(wfe2.Spec.WorkflowRef.ExecutionBundle))

			var retainedJob batchv1.Job
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: oldJobName, Namespace: WorkflowExecutionNS}, &retainedJob)).To(Succeed(),
				"completed WFE1 Job must remain diagnosable while WFE2 is created")

			By("Simulating second Job completion")
			Expect(simulateJobCompletion(job2, true)).To(Succeed())

			By("Waiting for second WFE to reach Completed")
			Eventually(func() string {
				updated, err := getWFE(wfe2.Name, wfe2.Namespace)
				if err != nil {
					return ""
				}
				return updated.Status.Phase
			}, 15*time.Second, 200*time.Millisecond).Should(Equal(workflowexecutionv1alpha1.PhaseCompleted),
				"WFE2 should reach Completed phase")

			GinkgoWriter.Printf("✅ IT-WE-2512-001: Sequential remediation kept retained Job identity separate\n")
		})

		It("should apply cooldown only to the same workflow and allow a different workflow (IT-WE-2512-004)", func() {
			targetResource := fmt.Sprintf("default/apps/v1/Deployment/cooldown-scope-%d", time.Now().UnixNano())
			wfe1 := sequentialWFE("cooldown-scope-1", targetResource)
			wfeSame := sequentialWFE("cooldown-scope-same", targetResource)
			wfeDifferent := sequentialWFE("cooldown-scope-different", targetResource)
			wfeDifferent.Spec.WorkflowRef.WorkflowID = differentID
			wfeDifferent.Spec.WorkflowRef.ExecutionBundle = "registry.example.com/workflows/cooldown-different:v2"
			defer cleanupJobWFE(wfe1)
			defer cleanupJobWFE(wfeSame)
			defer cleanupJobWFE(wfeDifferent)

			Expect(createWorkflowExecutionWithActiveParent(ctx, wfe1)).To(Succeed())
			Eventually(func() string {
				updated, err := getWFE(wfe1.Name, wfe1.Namespace)
				if err != nil {
					return ""
				}
				return updated.Status.Phase
			}, 15*time.Second, 200*time.Millisecond).Should(Equal(string(workflowexecutionv1alpha1.PhaseRunning)))
			job1, err := waitForJobCreation(wfe1.Name, 5*time.Second)
			Expect(err).NotTo(HaveOccurred())
			Expect(simulateJobCompletion(job1, true)).To(Succeed())
			Eventually(func() string {
				updated, err := getWFE(wfe1.Name, wfe1.Namespace)
				if err != nil {
					return ""
				}
				return updated.Status.Phase
			}, 15*time.Second, 200*time.Millisecond).Should(Equal(string(workflowexecutionv1alpha1.PhaseCompleted)))

			Expect(createWorkflowExecutionWithActiveParent(ctx, wfeSame)).To(Succeed())
			Eventually(func() string {
				updated, err := getWFE(wfeSame.Name, wfeSame.Namespace)
				if err != nil {
					return ""
				}
				return updated.Status.Phase
			}, 5*time.Second, 200*time.Millisecond).Should(Equal(string(workflowexecutionv1alpha1.PhasePending)),
				"same workflow must remain Pending during cooldown")
			Consistently(func() int {
				jobs := &batchv1.JobList{}
				if err := k8sClient.List(ctx, jobs, client.InNamespace(WorkflowExecutionNS), client.MatchingLabels{
					"kubernaut.ai/workflow-execution": wfeSame.Name,
				}); err != nil {
					return -1
				}
				return len(jobs.Items)
			}, 2*time.Second, 200*time.Millisecond).Should(Equal(0),
				"same-workflow cooldown must prevent Job creation")

			Expect(createWorkflowExecutionWithActiveParent(ctx, wfeDifferent)).To(Succeed())
			Eventually(func() string {
				updated, err := getWFE(wfeDifferent.Name, wfeDifferent.Namespace)
				if err != nil {
					return ""
				}
				return updated.Status.Phase
			}, 15*time.Second, 200*time.Millisecond).Should(Equal(string(workflowexecutionv1alpha1.PhaseRunning)),
				"different workflow must not be blocked by the prior workflow cooldown")
			jobDifferent, err := waitForJobCreation(wfeDifferent.Name, 5*time.Second)
			Expect(err).NotTo(HaveOccurred())
			Expect(jobDifferent.Spec.Template.Spec.Containers[0].Image).To(Equal(wfeDifferent.Spec.WorkflowRef.ExecutionBundle))
		})
	})

	Context("Retained failed execution", func() {
		It("should keep the failed Job while a different workflow creates a new Job (IT-WE-2512-002)", func() {
			previousRetain, previousRetention := reconciler.FailedExecutionRetentionConfig()
			wfe1 := sequentialWFE("retained-failed-job1", fmt.Sprintf("default/apps/v1/Deployment/job-failed-cycle-%d", time.Now().UnixNano()))
			wfe1.Spec.WorkflowRef.ExecutionBundle = "registry.example.com/workflows/failed-a:v1"
			wfe2 := sequentialWFE("retained-failed-job2", wfe1.Spec.TargetResource)
			wfe2.Spec.WorkflowRef.WorkflowID = differentID
			wfe2.Spec.WorkflowRef.ExecutionBundle = "registry.example.com/workflows/failed-b:v2"
			defer cleanupJobWFE(wfe1)
			defer cleanupJobWFE(wfe2)
			defer func() {
				reconciler.SetFailedExecutionRetention(previousRetain, previousRetention)
			}()
			reconciler.SetFailedExecutionRetention(true, time.Minute)

			Expect(createWorkflowExecutionWithActiveParent(ctx, wfe1)).To(Succeed())
			Eventually(func() string {
				updated, err := getWFE(wfe1.Name, wfe1.Namespace)
				if err != nil {
					return ""
				}
				return updated.Status.Phase
			}, 15*time.Second, 200*time.Millisecond).Should(Equal(string(workflowexecutionv1alpha1.PhaseRunning)))
			failedJob, err := waitForJobCreation(wfe1.Name, 5*time.Second)
			Expect(err).ToNot(HaveOccurred())
			Expect(simulateJobCompletion(failedJob, false)).To(Succeed())
			Eventually(func() string {
				updated, err := getWFE(wfe1.Name, wfe1.Namespace)
				if err != nil {
					return ""
				}
				return updated.Status.Phase
			}, 15*time.Second, 200*time.Millisecond).Should(Equal(string(workflowexecutionv1alpha1.PhaseFailed)))

			Expect(createWorkflowExecutionWithActiveParent(ctx, wfe2)).To(Succeed())
			Eventually(func() string {
				updated, err := getWFE(wfe2.Name, wfe2.Namespace)
				if err != nil {
					return ""
				}
				return updated.Status.Phase
			}, 15*time.Second, 200*time.Millisecond).Should(Equal(string(workflowexecutionv1alpha1.PhaseRunning)))
			newJob, err := waitForJobCreation(wfe2.Name, 5*time.Second)
			Expect(err).ToNot(HaveOccurred())
			Expect(newJob.Name).ToNot(Equal(failedJob.Name))
			Expect(newJob.Spec.Template.Spec.Containers[0].Image).To(Equal(wfe2.Spec.WorkflowRef.ExecutionBundle))

			var retainedJob batchv1.Job
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: failedJob.Name, Namespace: WorkflowExecutionNS}, &retainedJob)).To(Succeed(),
				"the failed Job must remain diagnosable while WFE2 is created")
			Expect(retainedJob.Spec.Template.Spec.Containers[0].Image).To(Equal(wfe1.Spec.WorkflowRef.ExecutionBundle))
		})
	})

	// Active-target locking is owned by RemediationOrchestrator and is covered
	// by IT-RO-2512-001. Direct WorkflowExecution collision tests were removed
	// when Job identity stopped being a target lock (DD-RO-002/DD-WE-010).
})

// ========================================
// DD-WE-008 / BR-WE-019: Per-Workflow Job Resource Governance and
// Transient-Failure Tolerance
// ========================================
//
// Wiring Point A: RO-embedded WFE.Spec.WorkflowRef.Resources (Issue #1661
// Change 11d/11f, CRD-embedded snapshot from AIAnalysis.Status.
// SelectedWorkflow.Resources) -> Job "workflow" container resources.
var _ = Describe("Job Resource Governance (DD-WE-008, BR-WE-019)", func() {
	var workflowID, differentID string
	BeforeEach(func() {
		workflowID = trustedWorkflowFixture("Resource governance fixture", "job")
		differentID = trustedWorkflowFixture("Resource governance alternate fixture", "job")
	})
	governanceWFE := func(testID, target string) *workflowexecutionv1alpha1.WorkflowExecution {
		wfe := createUniqueJobWFE(testID, target)
		wfe.Spec.WorkflowRef.WorkflowID = workflowID
		return wfe
	}

	It("should apply catalog-resolved resources to the Job's workflow container (IT-WE-019-001)", func() {
		targetResource := fmt.Sprintf("default/apps/v1/Deployment/job-resources-%d", time.Now().UnixNano())
		wfe := governanceWFE("resources", targetResource)
		wfe.Spec.WorkflowRef.Resources = &corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("100m"),
				corev1.ResourceMemory: resource.MustParse("128Mi"),
			},
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("500m"),
				corev1.ResourceMemory: resource.MustParse("256Mi"),
			},
		}

		defer func() {
			cleanupJobWFE(wfe)
		}()

		By("Creating a WFE with executionEngine=job and catalog-resolved resources")
		Expect(createWorkflowExecutionWithActiveParent(ctx, wfe)).To(Succeed())

		By("Waiting for the controller to create a Job")
		job, err := waitForJobCreation(wfe.Name, 15*time.Second)
		Expect(err).ToNot(HaveOccurred())

		By("Verifying the workflow container's resources match the catalog-resolved values")
		Expect(job.Spec.Template.Spec.Containers).To(HaveLen(1))
		container := job.Spec.Template.Spec.Containers[0]
		Expect(container.Resources.Requests.Cpu().String()).To(Equal("100m"))
		Expect(container.Resources.Requests.Memory().String()).To(Equal("128Mi"))
		Expect(container.Resources.Limits.Cpu().String()).To(Equal("500m"))
		Expect(container.Resources.Limits.Memory().String()).To(Equal("256Mi"))

		// Issue #1661 Change 11f: Resources lives immutably on
		// Spec.WorkflowRef from CRD-creation time -- there is no Status
		// mirror/persist step to poll for anymore (unlike the pre-Change-11f
		// resolveWorkflowCatalog design this test previously exercised).
		GinkgoWriter.Printf("✅ IT-WE-019-001: Catalog-resolved resources applied to Job container\n")
	})

	It("should leave the workflow container BestEffort when the catalog declares no resources (backward compat)", func() {
		targetResource := fmt.Sprintf("default/apps/v1/Deployment/job-no-resources-%d", time.Now().UnixNano())
		wfe := governanceWFE("no-resources", targetResource)

		defer func() {
			cleanupJobWFE(wfe)
		}()

		By("Creating a WFE with executionEngine=job and no catalog resources")
		Expect(createWorkflowExecutionWithActiveParent(ctx, wfe)).To(Succeed())

		By("Waiting for the controller to create a Job")
		job, err := waitForJobCreation(wfe.Name, 15*time.Second)
		Expect(err).ToNot(HaveOccurred())

		By("Verifying the workflow container has no resource requests/limits (BestEffort QoS)")
		container := job.Spec.Template.Spec.Containers[0]
		Expect(container.Resources.Requests).To(BeEmpty())
		Expect(container.Resources.Limits).To(BeEmpty())

		GinkgoWriter.Printf("✅ backward-compat: nil catalog resources leave Job container BestEffort\n")
	})

	// Wiring Point B: PodFailurePolicy tolerates OOM-kill / node-disruption
	// pod failures. envtest runs a real API server but not the real
	// kube-controller-manager Job controller, so this proves the shape is
	// valid and accepted by the API server -- not that Ignore semantics are
	// actually evaluated on a failure (that is Phase 6's real-cluster job).
	It("should create a Job whose spec is accepted by the API server with the PodFailurePolicy shape (IT-WE-019-002)", func() {
		targetResource := fmt.Sprintf("default/apps/v1/Deployment/job-podfailurepolicy-%d", time.Now().UnixNano())
		wfe := governanceWFE("podfailurepolicy", targetResource)

		defer func() {
			cleanupJobWFE(wfe)
		}()

		By("Creating a WFE with executionEngine=job")
		Expect(createWorkflowExecutionWithActiveParent(ctx, wfe)).To(Succeed())

		By("Waiting for the controller to create a Job")
		job, err := waitForJobCreation(wfe.Name, 15*time.Second)
		Expect(err).ToNot(HaveOccurred())

		By("Verifying the Job's PodFailurePolicy shape was accepted by the API server")
		Expect(job.Spec.PodFailurePolicy).ToNot(BeNil())
		Expect(job.Spec.PodFailurePolicy.Rules).To(HaveLen(2))

		By("Verifying an Ignore rule exists for DisruptionTarget conditions")
		Expect(job.Spec.PodFailurePolicy.Rules).To(ContainElement(
			And(
				HaveField("Action", batchv1.PodFailurePolicyActionIgnore),
				HaveField("OnPodConditions", ContainElement(
					HaveField("Type", corev1.DisruptionTarget),
				)),
			),
		))

		By("Verifying an Ignore rule exists for exit code 137 (OOM-kill) on the workflow container")
		Expect(job.Spec.PodFailurePolicy.Rules).To(ContainElement(
			And(
				HaveField("Action", batchv1.PodFailurePolicyActionIgnore),
				HaveField("OnExitCodes", And(
					HaveField("ContainerName", HaveValue(Equal("workflow"))),
					HaveField("Operator", batchv1.PodFailurePolicyOnExitCodesOpIn),
					HaveField("Values", ConsistOf(int32(137))),
				)),
			),
		))

		By("Verifying BackoffLimit remains 0 (fail-fast unchanged for non-tolerated failures)")
		Expect(*job.Spec.BackoffLimit).To(Equal(int32(0)))

		GinkgoWriter.Printf("✅ IT-WE-019-002: Job PodFailurePolicy shape accepted by API server\n")
	})

	// Phase 5.3 bundled BR-AUDIT-005 regression guard: no genuine RED phase --
	// audit emission is already gated on terminal-phase transition, not
	// reconcile count. Written as a permanent regression guard, not new-
	// behavior proof.
	It("should record exactly 1 workflow.completed audit event despite N repeated Active reconciles before success (IT-WE-019-003)", func() {
		targetResource := fmt.Sprintf("default/apps/v1/Deployment/job-audit-repeat-%d", time.Now().UnixNano())
		wfe := governanceWFE("audit-repeat-active", targetResource)

		defer func() {
			cleanupJobWFE(wfe)
		}()

		By("Creating a WFE with executionEngine=job")
		Expect(createWorkflowExecutionWithActiveParent(ctx, wfe)).To(Succeed())

		By("Waiting for the controller to create a Job")
		job, err := waitForJobCreation(wfe.Name, 15*time.Second)
		Expect(err).ToNot(HaveOccurred())

		By("Forcing N repeated reconciles while the Job remains Active (no terminal condition)")
		for i := 0; i < 3; i++ {
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: job.Name, Namespace: job.Namespace}, job)).To(Succeed())
			job.Status.Active = int32(i + 1)
			Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())
			time.Sleep(200 * time.Millisecond)
		}

		By("Completing the Job")
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: job.Name, Namespace: job.Namespace}, job)).To(Succeed())
		Expect(simulateJobCompletion(job, true)).To(Succeed())

		By("Waiting for the WFE to reach Completed")
		_, err = waitForWFEPhase(wfe.Name, wfe.Namespace, workflowexecutionv1alpha1.PhaseCompleted, 15*time.Second)
		Expect(err).ToNot(HaveOccurred())

		By("Verifying exactly 1 workflow.completed audit event was recorded despite the repeated Active reconciles")
		auditClient := dsClients.OpenAPIClient
		correlationID := wfe.Spec.RemediationRequestRef.Name
		flushAuditBuffer()
		Eventually(func() int {
			events, err := queryAuditEvents(auditClient, correlationID, nil)
			if err != nil {
				return 0
			}
			return countEventsByType(events)[weaudit.EventTypeCompleted]
		}, 30*time.Second, 500*time.Millisecond).Should(Equal(1),
			"BR-AUDIT-005: exactly 1 workflow.completed event expected despite N repeated Active reconciles before success")

		GinkgoWriter.Printf("✅ IT-WE-019-003: exactly 1 workflow.completed event despite repeated Active reconciles\n")
	})

	// Wiring Point C: audit retry-count completeness (BR-WE-019 AC10).
	It("should record retry_count == N in the workflow.completed audit event when the Job tolerated N pod failures before succeeding (IT-WE-019-004)", func() {
		targetResource := fmt.Sprintf("default/apps/v1/Deployment/job-retry-count-%d", time.Now().UnixNano())
		wfe := governanceWFE("retry-count", targetResource)

		defer func() {
			cleanupJobWFE(wfe)
		}()

		By("Creating a WFE with executionEngine=job")
		Expect(createWorkflowExecutionWithActiveParent(ctx, wfe)).To(Succeed())

		By("Waiting for the controller to create a Job")
		job, err := waitForJobCreation(wfe.Name, 15*time.Second)
		Expect(err).ToNot(HaveOccurred())

		By("Simulating N tolerated pod failures observed on the Job before it succeeds")
		Expect(simulateJobCompletionWithRetries(job, 3)).To(Succeed())

		By("Waiting for the WFE to reach Completed")
		_, err = waitForWFEPhase(wfe.Name, wfe.Namespace, workflowexecutionv1alpha1.PhaseCompleted, 15*time.Second)
		Expect(err).ToNot(HaveOccurred())

		By("Verifying WFE.Status.ExecutionStatus.RetryCount reflects the tolerated failures")
		updated, err := getWFE(wfe.Name, wfe.Namespace)
		Expect(err).ToNot(HaveOccurred())
		Expect(updated.Status.ExecutionStatus).ToNot(BeNil())
		Expect(updated.Status.ExecutionStatus.RetryCount).To(Equal(int32(3)),
			"BR-WE-019 AC10: RetryCount must be captured unconditionally from SuccessfulCreate Job events, including on the success path")

		By("Verifying the workflow.completed audit event's retry_count field equals 3")
		auditClient := dsClients.OpenAPIClient
		correlationID := wfe.Spec.RemediationRequestRef.Name
		flushAuditBuffer()
		var completedEvent *ogenclient.AuditEvent
		Eventually(func() bool {
			events, err := queryAuditEvents(auditClient, correlationID, nil)
			if err != nil {
				return false
			}
			for i := range events {
				if events[i].EventType == weaudit.EventTypeCompleted {
					completedEvent = &events[i]
					return true
				}
			}
			return false
		}, 30*time.Second, 500*time.Millisecond).Should(BeTrue(),
			"workflowexecution.workflow.completed audit event should be persisted in DataStorage")

		eventData, ok := completedEvent.EventData.GetWorkflowExecutionAuditPayload()
		Expect(ok).To(BeTrue(), "EventData should be WorkflowExecutionAuditPayload")
		Expect(eventData.RetryCount.IsSet()).To(BeTrue(),
			"BR-WE-019 AC10: retry_count must be present in the audit payload when tolerated failures occurred")
		Expect(eventData.RetryCount.Value).To(Equal(3))

		GinkgoWriter.Printf("✅ IT-WE-019-004: workflow.completed event retry_count == 3\n")
	})

	It("should reconstruct sequential Job identities from each RR correlation (IT-WE-2512-005)", func() {
		targetResource := fmt.Sprintf("default/apps/v1/Deployment/job-audit-identity-%d", time.Now().UnixNano())
		wfe1 := governanceWFE("audit-identity-1", targetResource)
		wfe1.Spec.WorkflowRef.ExecutionBundle = "registry.example.com/workflows/audit-a:v1"
		wfe2 := governanceWFE("audit-identity-2", targetResource)
		wfe2.Spec.WorkflowRef.WorkflowID = differentID
		wfe2.Spec.WorkflowRef.ExecutionBundle = "registry.example.com/workflows/audit-b:v2"
		defer cleanupJobWFE(wfe1)
		defer cleanupJobWFE(wfe2)

		Expect(createWorkflowExecutionWithActiveParent(ctx, wfe1)).To(Succeed())
		Eventually(func() string {
			updated, err := getWFE(wfe1.Name, wfe1.Namespace)
			if err != nil {
				return ""
			}
			return updated.Status.Phase
		}, 15*time.Second, 200*time.Millisecond).Should(Equal(string(workflowexecutionv1alpha1.PhaseRunning)))
		job1, err := waitForJobCreation(wfe1.Name, 5*time.Second)
		Expect(err).ToNot(HaveOccurred())

		flushAuditBuffer()
		Eventually(func() bool {
			events, queryErr := queryAuditEvents(dsClients.OpenAPIClient, wfe1.Spec.RemediationRequestRef.Name, nil)
			if queryErr != nil {
				return false
			}
			for _, event := range events {
				if event.EventType != weaudit.EventTypeExecutionStarted {
					continue
				}
				data, ok := event.EventData.GetWorkflowExecutionAuditPayload()
				if ok && data.PipelinerunName.IsSet() && data.PipelinerunName.Value == job1.Name && data.ContainerImage == wfe1.Spec.WorkflowRef.ExecutionBundle {
					return true
				}
			}
			return false
		}, 30*time.Second, 500*time.Millisecond).Should(BeTrue(),
			"RR1 correlation must identify WFE1's exact Job and bundle")

		Expect(simulateJobCompletion(job1, true)).To(Succeed())
		_, err = waitForWFEPhase(wfe1.Name, wfe1.Namespace, workflowexecutionv1alpha1.PhaseCompleted, 15*time.Second)
		Expect(err).ToNot(HaveOccurred())

		Expect(createWorkflowExecutionWithActiveParent(ctx, wfe2)).To(Succeed())
		Eventually(func() string {
			updated, err := getWFE(wfe2.Name, wfe2.Namespace)
			if err != nil {
				return ""
			}
			return updated.Status.Phase
		}, 15*time.Second, 200*time.Millisecond).Should(Equal(string(workflowexecutionv1alpha1.PhaseRunning)))
		job2, err := waitForJobCreation(wfe2.Name, 5*time.Second)
		Expect(err).ToNot(HaveOccurred())
		Expect(job2.Name).ToNot(Equal(job1.Name))

		flushAuditBuffer()
		Eventually(func() bool {
			events, queryErr := queryAuditEvents(dsClients.OpenAPIClient, wfe2.Spec.RemediationRequestRef.Name, nil)
			if queryErr != nil {
				return false
			}
			for _, event := range events {
				if event.EventType != weaudit.EventTypeExecutionStarted {
					continue
				}
				data, ok := event.EventData.GetWorkflowExecutionAuditPayload()
				if ok && data.PipelinerunName.IsSet() && data.PipelinerunName.Value == job2.Name && data.ContainerImage == wfe2.Spec.WorkflowRef.ExecutionBundle {
					return true
				}
			}
			return false
		}, 30*time.Second, 500*time.Millisecond).Should(BeTrue(),
			"RR2 correlation must identify WFE2's exact Job and bundle")
	})
})
