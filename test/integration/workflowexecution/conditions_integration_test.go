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
	"time"

	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	tektonv1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"knative.dev/pkg/apis"
	duckv1 "knative.dev/pkg/apis/duck/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	workflowexecutionv1alpha1 "github.com/jordigilh/kubernaut/api/workflowexecution/v1alpha1"
	weconditions "github.com/jordigilh/kubernaut/pkg/workflowexecution"
	weexecutor "github.com/jordigilh/kubernaut/pkg/workflowexecution/executor"
)

// ========================================
// BR-WE-006: Kubernetes Conditions Integration Tests
// Per TESTING_GUIDELINES.md: These are INTEGRATION tests (real controller + K8s API)
// Per WE_BR_WE_006_TESTING_TRIAGE.md: Use Eventually() patterns, NO time.Sleep()
// ========================================

var _ = Describe("Conditions Integration", Label("integration", "conditions"), func() {
	var workflowID string
	BeforeEach(func() { workflowID = trustedWorkflowFixture("Conditions fixture", "tekton") })
	Context("ExecutionCreated condition", func() {
		It("should be set after PipelineRun creation during reconciliation", func() {
			wfe := &workflowexecutionv1alpha1.WorkflowExecution{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "wfe-condition-pipeline-created",
					Namespace:  DefaultNamespace,
					Generation: 1, // K8s increments on create/update
				},
				Spec: workflowexecutionv1alpha1.WorkflowExecutionSpec{
					RemediationRequestRef: corev1.ObjectReference{
						APIVersion: "remediation.kubernaut.ai/v1alpha1",
						Kind:       "RemediationRequest",
						Name:       "test-rr-condition-pipeline-created",
						Namespace:  DefaultNamespace,
					},
					WorkflowRef: workflowexecutionv1alpha1.WorkflowRef{
						WorkflowSnapshot: sharedtypes.WorkflowSnapshot{
							WorkflowID:      workflowID,
							WorkflowName:    "test-workflow",
							ActionType:      "RestartPod",
							Version:         "v1.0.0",
							ExecutionBundle: "quay.io/kubernaut/workflows/test-hello-world:v1.0.0",
							ExecutionEngine: "tekton",
						},
					},
					TargetResource: "default/apps/v1/Deployment/condition-test-app",
					Parameters: typedParametersFromStrings(map[string]string{
						"MESSAGE": "Testing ExecutionCreated condition",
					}),
				},
			}
			Expect(createWorkflowExecutionWithActiveParent(ctx, wfe)).To(Succeed())

			// ✅ REQUIRED: Use Eventually() to wait for condition (NO time.Sleep())
			// Per TESTING_GUIDELINES.md lines 443-487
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
			), "ExecutionCreated condition should be set after PipelineRun creation")

			// Verify PipelineRun was actually created
			var pr tektonv1.PipelineRun
			Eventually(func() error {
				prName := weexecutor.ExecutionResourceName(wfe.Spec.TargetResource)
				return k8sClient.Get(ctx, client.ObjectKey{
					Name:      prName,
					Namespace: WorkflowExecutionNS,
				}, &pr)
			}, 10*time.Second, 1*time.Second).Should(Succeed(),
				"PipelineRun should be created in execution namespace")

			// Verify condition message includes PipelineRun name
			updated := &workflowexecutionv1alpha1.WorkflowExecution{}
			Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
			condition := weconditions.GetCondition(updated, weconditions.ConditionExecutionCreated)
			Expect(condition.Message).To(ContainSubstring(pr.Name))
		})
	})

	// V1.0 NOTE: ResourceLocked condition test removed - routing moved to RO (DD-RO-002)
	// RO prevents creation of second WFE for same target, so WE never sees this scenario

	Context("ExecutionRunning condition", func() {
		It("should be set when PipelineRun starts executing", func() {
			wfe := &workflowexecutionv1alpha1.WorkflowExecution{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "wfe-condition-running",
					Namespace:  DefaultNamespace,
					Generation: 1, // K8s increments on create/update
				},
				Spec: workflowexecutionv1alpha1.WorkflowExecutionSpec{
					RemediationRequestRef: corev1.ObjectReference{
						APIVersion: "remediation.kubernaut.ai/v1alpha1",
						Kind:       "RemediationRequest",
						Name:       "test-rr-condition-running",
						Namespace:  DefaultNamespace,
					},
					WorkflowRef: workflowexecutionv1alpha1.WorkflowRef{
						WorkflowSnapshot: sharedtypes.WorkflowSnapshot{
							WorkflowID:      workflowID,
							WorkflowName:    "test-workflow",
							ActionType:      "RestartPod",
							Version:         "v1.0.0",
							ExecutionBundle: "quay.io/kubernaut/workflows/test-hello-world:v1.0.0",
							ExecutionEngine: "tekton",
						},
					},
					TargetResource: "default/apps/v1/Deployment/running-test-app",
					Parameters:     sharedtypes.TypedParameterMap{},
				},
			}
			Expect(createWorkflowExecutionWithActiveParent(ctx, wfe)).To(Succeed())

			// Wait for WFE to reach Running phase
			key := client.ObjectKeyFromObject(wfe)
			Eventually(func() string {
				updated := &workflowexecutionv1alpha1.WorkflowExecution{}
				_ = k8sClient.Get(ctx, key, updated)
				return updated.Status.Phase
			}, 30*time.Second, 1*time.Second).Should(Equal(workflowexecutionv1alpha1.PhaseRunning))

			// Get the created PipelineRun
			var pr tektonv1.PipelineRun
			prName := weexecutor.ExecutionResourceName(wfe.Spec.TargetResource)
			Eventually(func() error {
				return k8sClient.Get(ctx, client.ObjectKey{
					Name:      prName,
					Namespace: WorkflowExecutionNS,
				}, &pr)
			}, 10*time.Second, 1*time.Second).Should(Succeed())

			// Simulate PipelineRun starting (set Succeeded condition to Unknown/Running)
			pr.Status.Conditions = duckv1.Conditions{
				{
					Type:   apis.ConditionSucceeded,
					Status: corev1.ConditionUnknown,
					Reason: "Running",
				},
			}
			Expect(k8sClient.Status().Update(ctx, &pr)).To(Succeed())

			// ✅ REQUIRED: Eventually() for condition check
			Eventually(func() bool {
				updated := &workflowexecutionv1alpha1.WorkflowExecution{}
				_ = k8sClient.Get(ctx, key, updated)
				return weconditions.IsConditionTrue(updated, weconditions.ConditionExecutionRunning)
			}, 30*time.Second, 1*time.Second).Should(BeTrue(),
				"ExecutionRunning condition should be set when execution resource is running")
		})
	})

	Context("ExecutionComplete condition", func() {
		It("should be set to True when PipelineRun succeeds", func() {
			wfe := &workflowexecutionv1alpha1.WorkflowExecution{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "wfe-condition-complete-success",
					Namespace:  DefaultNamespace,
					Generation: 1, // K8s increments on create/update
				},
				Spec: workflowexecutionv1alpha1.WorkflowExecutionSpec{
					RemediationRequestRef: corev1.ObjectReference{
						APIVersion: "remediation.kubernaut.ai/v1alpha1",
						Kind:       "RemediationRequest",
						Name:       "test-rr-condition-complete-success",
						Namespace:  DefaultNamespace,
					},
					WorkflowRef: workflowexecutionv1alpha1.WorkflowRef{
						WorkflowSnapshot: sharedtypes.WorkflowSnapshot{
							WorkflowID:      workflowID,
							WorkflowName:    "test-workflow",
							ActionType:      "RestartPod",
							Version:         "v1.0.0",
							ExecutionBundle: "quay.io/kubernaut/workflows/test-hello-world:v1.0.0",
							ExecutionEngine: "tekton",
						},
					},
					TargetResource: "default/apps/v1/Deployment/complete-success-app",
					Parameters:     sharedtypes.TypedParameterMap{},
				},
			}
			Expect(createWorkflowExecutionWithActiveParent(ctx, wfe)).To(Succeed())

			// Wait for Running phase
			key := client.ObjectKeyFromObject(wfe)
			Eventually(func() string {
				updated := &workflowexecutionv1alpha1.WorkflowExecution{}
				_ = k8sClient.Get(ctx, key, updated)
				return updated.Status.Phase
			}, 30*time.Second, 1*time.Second).Should(Equal(workflowexecutionv1alpha1.PhaseRunning))

			// Get PipelineRun and mark as succeeded
			var pr tektonv1.PipelineRun
			prName := weexecutor.ExecutionResourceName(wfe.Spec.TargetResource)
			Eventually(func() error {
				return k8sClient.Get(ctx, client.ObjectKey{
					Name:      prName,
					Namespace: WorkflowExecutionNS,
				}, &pr)
			}, 10*time.Second, 1*time.Second).Should(Succeed())

			// Simulate successful completion
			now := metav1.Now()
			pr.Status.Conditions = duckv1.Conditions{
				{
					Type:   apis.ConditionSucceeded,
					Status: corev1.ConditionTrue,
					Reason: "Succeeded",
				},
			}
			pr.Status.CompletionTime = &now
			Expect(k8sClient.Status().Update(ctx, &pr)).To(Succeed())

			// ✅ REQUIRED: Eventually() for condition check
			Eventually(func() bool {
				updated := &workflowexecutionv1alpha1.WorkflowExecution{}
				_ = k8sClient.Get(ctx, key, updated)
				return weconditions.IsConditionTrue(updated, weconditions.ConditionExecutionComplete)
			}, 30*time.Second, 1*time.Second).Should(BeTrue(),
				"ExecutionComplete condition should be True when execution succeeds")

			// Verify WFE reached Completed phase
			Eventually(func() string {
				updated := &workflowexecutionv1alpha1.WorkflowExecution{}
				_ = k8sClient.Get(ctx, key, updated)
				return updated.Status.Phase
			}, 10*time.Second, 1*time.Second).Should(Equal(workflowexecutionv1alpha1.PhaseCompleted))

			// Verify condition reason is ExecutionSucceeded
			updated := &workflowexecutionv1alpha1.WorkflowExecution{}
			Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
			condition := weconditions.GetCondition(updated, weconditions.ConditionExecutionComplete)
			Expect(condition.Reason).To(Equal(weconditions.ReasonExecutionSucceeded))
		})

		// REMOVED: Moved to E2E suite
		// See: test/e2e/workflowexecution/01_lifecycle_test.go (BR-WE-004)
		// Test: "should populate failure details when workflow fails"
		// Reason: EnvTest doesn't trigger reconciliation on cross-namespace PipelineRun status updates
	})

	Context("AuditRecorded condition", func() {
		It("should be set after audit event emission", func() {
			wfe := &workflowexecutionv1alpha1.WorkflowExecution{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "wfe-condition-audit",
					Namespace:  DefaultNamespace,
					Generation: 1, // K8s increments on create/update
				},
				Spec: workflowexecutionv1alpha1.WorkflowExecutionSpec{
					RemediationRequestRef: corev1.ObjectReference{
						APIVersion: "remediation.kubernaut.ai/v1alpha1",
						Kind:       "RemediationRequest",
						Name:       "test-rr-condition-audit",
						Namespace:  DefaultNamespace,
					},
					WorkflowRef: workflowexecutionv1alpha1.WorkflowRef{
						WorkflowSnapshot: sharedtypes.WorkflowSnapshot{
							WorkflowID:      workflowID,
							WorkflowName:    "test-workflow",
							ActionType:      "RestartPod",
							Version:         "v1.0.0",
							ExecutionBundle: "quay.io/kubernaut/workflows/test-hello-world:v1.0.0",
							ExecutionEngine: "tekton",
						},
					},
					TargetResource: "default/apps/v1/Deployment/audit-test-app",
					Parameters:     sharedtypes.TypedParameterMap{},
				},
			}
			Expect(createWorkflowExecutionWithActiveParent(ctx, wfe)).To(Succeed())

			// Wait for WFE to reach Running phase (audit event emitted)
			key := client.ObjectKeyFromObject(wfe)
			Eventually(func() string {
				updated := &workflowexecutionv1alpha1.WorkflowExecution{}
				_ = k8sClient.Get(ctx, key, updated)
				return updated.Status.Phase
			}, 30*time.Second, 1*time.Second).Should(Equal(workflowexecutionv1alpha1.PhaseRunning))

			// ✅ REQUIRED: Eventually() for condition check
			// Note: AuditRecorded may be True or False depending on mock audit store
			// We just verify the condition is SET (not nil)
			Eventually(func() *metav1.Condition {
				updated := &workflowexecutionv1alpha1.WorkflowExecution{}
				_ = k8sClient.Get(ctx, key, updated)
				return weconditions.GetCondition(updated, weconditions.ConditionAuditRecorded)
			}, 10*time.Second, 1*time.Second).ShouldNot(BeNil(),
				"AuditRecorded condition should be set after audit event emission")

			// Verify condition has appropriate reason (either Succeeded or Failed)
			updated := &workflowexecutionv1alpha1.WorkflowExecution{}
			Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
			condition := weconditions.GetCondition(updated, weconditions.ConditionAuditRecorded)
			Expect(condition.Reason).To(Or(
				Equal(weconditions.ReasonAuditSucceeded),
				Equal(weconditions.ReasonAuditFailed),
			), "AuditRecorded condition should have Succeeded or Failed reason")
		})
	})

	Context("Complete lifecycle with all conditions", func() {
		It("should set all applicable conditions during successful execution", func() {
			wfe := &workflowexecutionv1alpha1.WorkflowExecution{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "wfe-condition-full-lifecycle",
					Namespace:  DefaultNamespace,
					Generation: 1, // K8s increments on create/update
				},
				Spec: workflowexecutionv1alpha1.WorkflowExecutionSpec{
					RemediationRequestRef: corev1.ObjectReference{
						APIVersion: "remediation.kubernaut.ai/v1alpha1",
						Kind:       "RemediationRequest",
						Name:       "test-rr-condition-full-lifecycle",
						Namespace:  DefaultNamespace,
					},
					WorkflowRef: workflowexecutionv1alpha1.WorkflowRef{
						WorkflowSnapshot: sharedtypes.WorkflowSnapshot{
							WorkflowID:      workflowID,
							WorkflowName:    "test-workflow",
							ActionType:      "RestartPod",
							Version:         "v1.0.0",
							ExecutionBundle: "quay.io/kubernaut/workflows/test-hello-world:v1.0.0",
							ExecutionEngine: "tekton",
						},
					},
					TargetResource: "default/apps/v1/Deployment/full-lifecycle-app",
					Parameters:     sharedtypes.TypedParameterMap{},
				},
			}
			Expect(createWorkflowExecutionWithActiveParent(ctx, wfe)).To(Succeed())

			key := client.ObjectKeyFromObject(wfe)

			// 1. ExecutionCreated should be set
			// Timeout increased to 60s to allow multiple reconciliation cycles in EnvTest (10s requeue interval)
			Eventually(func() bool {
				updated := &workflowexecutionv1alpha1.WorkflowExecution{}
				_ = k8sClient.Get(ctx, key, updated)
				return weconditions.IsConditionTrue(updated, weconditions.ConditionExecutionCreated)
			}, 60*time.Second, 1*time.Second).Should(BeTrue())

			// 2. ExecutionRunning should be set
			// Timeout increased to 60s to allow multiple reconciliation cycles in EnvTest (10s requeue interval)
			Eventually(func() bool {
				updated := &workflowexecutionv1alpha1.WorkflowExecution{}
				_ = k8sClient.Get(ctx, key, updated)
				return weconditions.IsConditionTrue(updated, weconditions.ConditionExecutionRunning)
			}, 60*time.Second, 1*time.Second).Should(BeTrue())

			// 3. Complete the PipelineRun
			var pr tektonv1.PipelineRun
			prName := weexecutor.ExecutionResourceName(wfe.Spec.TargetResource)
			Eventually(func() error {
				return k8sClient.Get(ctx, client.ObjectKey{
					Name:      prName,
					Namespace: WorkflowExecutionNS,
				}, &pr)
			}, 10*time.Second, 1*time.Second).Should(Succeed())

			now := metav1.Now()
			pr.Status.Conditions = duckv1.Conditions{
				{
					Type:   apis.ConditionSucceeded,
					Status: corev1.ConditionTrue,
					Reason: "Succeeded",
				},
			}
			pr.Status.CompletionTime = &now
			Expect(k8sClient.Status().Update(ctx, &pr)).To(Succeed())

			// 4. ExecutionComplete should be set to True
			// Timeout increased to 60s to allow multiple reconciliation cycles in EnvTest (10s requeue interval)
			Eventually(func() bool {
				updated := &workflowexecutionv1alpha1.WorkflowExecution{}
				_ = k8sClient.Get(ctx, key, updated)
				return weconditions.IsConditionTrue(updated, weconditions.ConditionExecutionComplete)
			}, 60*time.Second, 1*time.Second).Should(BeTrue())

			// 5. Verify WFE reached Completed phase
			Eventually(func() string {
				updated := &workflowexecutionv1alpha1.WorkflowExecution{}
				_ = k8sClient.Get(ctx, key, updated)
				return updated.Status.Phase
			}, 10*time.Second, 1*time.Second).Should(Equal(workflowexecutionv1alpha1.PhaseCompleted))

			// 6. Verify all expected conditions are present
			updated := &workflowexecutionv1alpha1.WorkflowExecution{}
			Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
			// #2792: ExecutionCreationAttempted is persisted durably before
			// executor Create (deletion-safeguard evidence), adding a sixth
			// condition to the successful lifecycle.
			Expect(updated.Status.Conditions).To(HaveLen(6),
				"Complete lifecycle should have 6 conditions: CreationAttempted, Created, Running, Complete, AuditRecorded, Ready")

			// Verify all conditions are True (success scenario)
			Expect(weconditions.IsConditionTrue(updated, weconditions.ConditionExecutionCreated)).To(BeTrue())
			Expect(weconditions.IsConditionTrue(updated, weconditions.ConditionExecutionRunning)).To(BeTrue())
			Expect(weconditions.IsConditionTrue(updated, weconditions.ConditionExecutionComplete)).To(BeTrue())
			// AuditRecorded may be True or False depending on mock - verify it was set
			auditCond := weconditions.GetCondition(updated, weconditions.ConditionAuditRecorded)
			Expect(auditCond).To(HaveValue(HaveField("Type", Equal(weconditions.ConditionAuditRecorded))))
		})
	})
})
