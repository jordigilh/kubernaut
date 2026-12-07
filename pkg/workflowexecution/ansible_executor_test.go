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

package workflowexecution_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	sharedtypes "github.com/jordigilh/kubernaut/pkg/shared/types"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	workflowexecutionv1alpha1 "github.com/jordigilh/kubernaut/api/workflowexecution/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/datastorage/models"
	"github.com/jordigilh/kubernaut/pkg/fleet"
	"github.com/jordigilh/kubernaut/pkg/workflowexecution/executor"
	ctrl "sigs.k8s.io/controller-runtime"
)

// goconst dedup: test-fixture literals deduplicated below.
const (
	openshiftOrKubernetesApiBearerToken = "OpenShift or Kubernetes API Bearer Token"
)

// ========================================
// BR-WE-015: AnsibleExecutor Unit Tests
// ========================================
// Authority: BR-WE-015 (Ansible Execution Engine)
// Test Plan: docs/testing/45/TEST_PLAN.md
// ========================================

// mockAWXClient implements executor.AWXClient for unit testing.
type mockAWXClient struct {
	launchFunc                 func(ctx context.Context, templateID int, extraVars map[string]interface{}) (int, error)
	getStatusFunc              func(ctx context.Context, jobID int) (*executor.AWXJobStatus, error)
	cancelFunc                 func(ctx context.Context, jobID int) error
	findTemplateByNameFn       func(ctx context.Context, name string) (int, error)
	createCredentialTypeFn     func(ctx context.Context, name string, inputs executor.CredentialTypeInputs, injectors executor.CredentialTypeInjectors) (int, error)
	findCredentialTypeByNameFn func(ctx context.Context, name string) (int, error)
	findCredentialTypeByKindFn func(ctx context.Context, kind string, managed bool) (int, error)
	createCredentialFn         func(ctx context.Context, name string, credTypeID, orgID int, inputs map[string]string) (int, error)
	deleteCredentialFn         func(ctx context.Context, credentialID int) error
	launchWithCredsFn          func(ctx context.Context, templateID int, extraVars map[string]interface{}, credentialIDs []int) (int, error)
	launchWithLabelsFn         func(ctx context.Context, templateID int, extraVars map[string]interface{}, credentialIDs []int, labels []string) (int, error)
	findJobsByLabelFn          func(ctx context.Context, label string) ([]executor.AWXJobStatus, error)
	getJobTemplateFn           func(ctx context.Context, templateID int) (*executor.AWXJobTemplate, error)
	getTemplateCredsFn         func(ctx context.Context, templateID int) ([]int, error)
}

func (m *mockAWXClient) LaunchJobTemplate(ctx context.Context, templateID int, extraVars map[string]interface{}) (int, error) {
	if m.launchFunc != nil {
		return m.launchFunc(ctx, templateID, extraVars)
	}
	return 42, nil
}

func (m *mockAWXClient) GetJobStatus(ctx context.Context, jobID int) (*executor.AWXJobStatus, error) {
	if m.getStatusFunc != nil {
		return m.getStatusFunc(ctx, jobID)
	}
	return &executor.AWXJobStatus{ID: jobID, Status: "successful"}, nil
}

func (m *mockAWXClient) CancelJob(ctx context.Context, jobID int) error {
	if m.cancelFunc != nil {
		return m.cancelFunc(ctx, jobID)
	}
	return nil
}

func (m *mockAWXClient) FindJobTemplateByName(ctx context.Context, name string) (int, error) {
	if m.findTemplateByNameFn != nil {
		return m.findTemplateByNameFn(ctx, name)
	}
	return 10, nil
}

func (m *mockAWXClient) CreateCredentialType(ctx context.Context, name string, inputs executor.CredentialTypeInputs, injectors executor.CredentialTypeInjectors) (int, error) {
	if m.createCredentialTypeFn != nil {
		return m.createCredentialTypeFn(ctx, name, inputs, injectors)
	}
	return 1, nil
}

func (m *mockAWXClient) FindCredentialTypeByName(ctx context.Context, name string) (int, error) {
	if m.findCredentialTypeByNameFn != nil {
		return m.findCredentialTypeByNameFn(ctx, name)
	}
	return 1, nil
}

func (m *mockAWXClient) FindCredentialTypeByKind(ctx context.Context, kind string, managed bool) (int, error) {
	if m.findCredentialTypeByKindFn != nil {
		return m.findCredentialTypeByKindFn(ctx, kind, managed)
	}
	return 0, fmt.Errorf("credential type with kind %q not found", kind)
}

func (m *mockAWXClient) CreateCredential(ctx context.Context, name string, credTypeID, orgID int, inputs map[string]string) (int, error) {
	if m.createCredentialFn != nil {
		return m.createCredentialFn(ctx, name, credTypeID, orgID, inputs)
	}
	return 42, nil
}

func (m *mockAWXClient) DeleteCredential(ctx context.Context, credentialID int) error {
	if m.deleteCredentialFn != nil {
		return m.deleteCredentialFn(ctx, credentialID)
	}
	return nil
}

func (m *mockAWXClient) LaunchJobTemplateWithCreds(ctx context.Context, templateID int, extraVars map[string]interface{}, credentialIDs []int) (int, error) {
	if m.launchWithCredsFn != nil {
		return m.launchWithCredsFn(ctx, templateID, extraVars, credentialIDs)
	}
	return 42, nil
}

func (m *mockAWXClient) LaunchJobTemplateWithLabels(ctx context.Context, templateID int, extraVars map[string]interface{}, credentialIDs []int, labels []string) (int, error) {
	if m.launchWithLabelsFn != nil {
		return m.launchWithLabelsFn(ctx, templateID, extraVars, credentialIDs, labels)
	}
	if len(credentialIDs) > 0 {
		return m.LaunchJobTemplateWithCreds(ctx, templateID, extraVars, credentialIDs)
	}
	return m.LaunchJobTemplate(ctx, templateID, extraVars)
}

func (m *mockAWXClient) FindJobsByLabel(ctx context.Context, label string) ([]executor.AWXJobStatus, error) {
	if m.findJobsByLabelFn != nil {
		return m.findJobsByLabelFn(ctx, label)
	}
	return nil, nil
}

func (m *mockAWXClient) GetJobTemplate(ctx context.Context, templateID int) (*executor.AWXJobTemplate, error) {
	if m.getJobTemplateFn != nil {
		return m.getJobTemplateFn(ctx, templateID)
	}
	return &executor.AWXJobTemplate{ID: templateID, AskLabelsOnLaunch: true, JobSliceCount: 1}, nil
}

func (m *mockAWXClient) GetJobTemplateCredentials(ctx context.Context, templateID int) ([]int, error) {
	if m.getTemplateCredsFn != nil {
		return m.getTemplateCredsFn(ctx, templateID)
	}
	return nil, nil
}

func newAnsibleWFE(name, namespace string, engineConfigJSON []byte, params map[string]string) *workflowexecutionv1alpha1.WorkflowExecution {
	return &workflowexecutionv1alpha1.WorkflowExecution{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: workflowexecutionv1alpha1.WorkflowExecutionSpec{
			TargetResource: namespace + "/deployment/test-app",
			RemediationRequestRef: corev1.ObjectReference{
				APIVersion: "remediationorchestrator.kubernaut.ai/v1alpha1",
				Kind:       "RemediationRequest",
				Name:       "rr-" + name,
				Namespace:  namespace,
			},
			WorkflowRef: workflowexecutionv1alpha1.WorkflowRef{
				WorkflowSnapshot: sharedtypes.WorkflowSnapshot{
					WorkflowID:      "ansible-restart",
					Version:         "1.0.0",
					ExecutionBundle: "https://github.com/kubernaut/playbooks.git",
					EngineConfig: &apiextensionsv1.JSON{
						Raw: engineConfigJSON,
					},
				},
			},
			Parameters: typedParametersFromStrings(params),
		},
	}
}

var _ = Describe("AnsibleExecutor (BR-WE-015)", func() {
	var (
		ansibleExec *executor.AnsibleExecutor
		awxClient   *mockAWXClient
		ctx         context.Context
	)

	BeforeEach(func() {
		ctx = context.Background()
		awxClient = &mockAWXClient{}
		ansibleExec = executor.NewAnsibleExecutor(awxClient, nil, nil, 1, ctrl.Log.WithName("test"))
	})

	It("should return engine name 'ansible'", func() {
		Expect(ansibleExec.Engine()).To(Equal("ansible"))
	})

	Context("Create", func() {
		It("UT-WE-015-001: should launch AWX job with correct extra_vars from workflow parameters", func() {
			var capturedExtraVars map[string]interface{}
			var capturedTemplateID int
			awxClient.findTemplateByNameFn = func(_ context.Context, name string) (int, error) {
				Expect(name).To(Equal("restart-pod"))
				return 99, nil
			}
			awxClient.launchFunc = func(_ context.Context, templateID int, extraVars map[string]interface{}) (int, error) {
				capturedTemplateID = templateID
				capturedExtraVars = extraVars
				return 42, nil
			}

			engineConfig, _ := json.Marshal(map[string]interface{}{
				"playbookPath":    "playbooks/restart.yml",
				"jobTemplateName": "restart-pod",
				"inventoryName":   "production",
			})

			wfe := newAnsibleWFE("test-wfe", "default", engineConfig, map[string]string{
				"NAMESPACE": "default",
				"REPLICAS":  "3",
			})

			result, err := ansibleExec.Create(ctx, wfe, "kubernaut-workflows", executor.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(result.ResourceName).To(ContainSubstring("awx-job-"))
			Expect(capturedTemplateID).To(Equal(99))
			Expect(capturedExtraVars).To(HaveKeyWithValue("NAMESPACE", "default"))
			Expect(capturedExtraVars).To(HaveKeyWithValue("REPLICAS", BeNumerically("==", 3)))
		})

		It("UT-WE-2588-015: generates a unique persisted label and sends it with the AWX launch", func() {
			var labels []string
			awxClient.launchWithLabelsFn = func(_ context.Context, _ int, _ map[string]interface{}, _ []int, gotLabels []string) (int, error) {
				labels = append([]string(nil), gotLabels...)
				return 42, nil
			}
			engineConfig, _ := json.Marshal(map[string]interface{}{
				"playbookPath":    "playbooks/restart.yml",
				"jobTemplateName": "restart-pod",
			})
			wfe := newAnsibleWFE("labelled-wfe", "default", engineConfig, nil)

			_, err := ansibleExec.Create(ctx, wfe, "default", executor.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(wfe.Status.AWXLaunchLabel).To(HavePrefix("kubernaut-awx-launch-"))
			Expect(labels).To(Equal([]string{wfe.Status.AWXLaunchLabel}))
		})

		It("UT-WE-2588-016: recovers a persisted launch label without launching a duplicate", func() {
			const launchLabel = "kubernaut-awx-launch-2588-recover-create"
			awxClient.findJobsByLabelFn = func(_ context.Context, label string) ([]executor.AWXJobStatus, error) {
				Expect(label).To(Equal(launchLabel))
				return []executor.AWXJobStatus{{ID: 777, Status: "running"}}, nil
			}
			awxClient.launchWithLabelsFn = func(_ context.Context, _ int, _ map[string]interface{}, _ []int, _ []string) (int, error) {
				return 0, fmt.Errorf("duplicate AWX launch")
			}
			wfe := newAnsibleWFE("recover-create", "default", nil, nil)
			wfe.Status.AWXLaunchLabel = launchLabel

			result, err := ansibleExec.Create(ctx, wfe, "default", executor.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(result.ResourceName).To(Equal("awx-job-777"))
		})

		It("UT-WE-2588-022: rejects an AWX template that cannot accept launch labels", func() {
			engineConfig, _ := json.Marshal(map[string]interface{}{
				"playbookPath":    "playbooks/remediate.yml",
				"jobTemplateName": "kubernaut-remediate",
			})
			wfe := newAnsibleWFE("we-label-capability", "default", engineConfig, nil)
			awxClient.findTemplateByNameFn = func(_ context.Context, _ string) (int, error) { return 10, nil }
			awxClient.getJobTemplateFn = func(_ context.Context, _ int) (*executor.AWXJobTemplate, error) {
				return &executor.AWXJobTemplate{ID: 10, AskLabelsOnLaunch: false, JobSliceCount: 1}, nil
			}
			awxClient.launchWithLabelsFn = func(_ context.Context, _ int, _ map[string]interface{}, _ []int, _ []string) (int, error) {
				return 0, fmt.Errorf("launch must not be attempted")
			}

			_, err := ansibleExec.Create(ctx, wfe, "default", executor.CreateOptions{})
			Expect(err).To(MatchError(ContainSubstring("does not allow launch labels")))
		})

		It("UT-WE-015-006: should inject WFE and RR context into extra_vars (#311, #313)", func() {
			var capturedExtraVars map[string]interface{}
			awxClient.findTemplateByNameFn = func(_ context.Context, name string) (int, error) {
				return 10, nil
			}
			awxClient.launchFunc = func(_ context.Context, _ int, extraVars map[string]interface{}) (int, error) {
				capturedExtraVars = extraVars
				return 77, nil
			}

			engineConfig, _ := json.Marshal(map[string]interface{}{
				"playbookPath":    "playbooks/gitops-update-memory.yml",
				"jobTemplateName": "kubernaut-gitops-update-memory",
			})

			wfe := newAnsibleWFE("we-rr-abc123", "kubernaut-workflows", engineConfig, map[string]string{
				"TARGET_NAMESPACE": "demo-ns",
				"NEW_MEMORY_LIMIT": "512Mi",
			})

			_, err := ansibleExec.Create(ctx, wfe, "kubernaut-workflows", executor.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(capturedExtraVars).To(HaveKeyWithValue("WFE_NAME", "we-rr-abc123"))
			Expect(capturedExtraVars).To(HaveKeyWithValue("WFE_NAMESPACE", "kubernaut-workflows"))
			Expect(capturedExtraVars).To(HaveKeyWithValue("RR_NAME", "rr-we-rr-abc123"))
			Expect(capturedExtraVars).To(HaveKeyWithValue("RR_NAMESPACE", "kubernaut-workflows"))
			Expect(capturedExtraVars).To(HaveKeyWithValue("TARGET_NAMESPACE", "demo-ns"))
			Expect(capturedExtraVars).To(HaveKeyWithValue("NEW_MEMORY_LIMIT", "512Mi"))
		})

		It("UT-WE-015-007: should inject empty RR context when RemediationRequestRef is unset (#313)", func() {
			var capturedExtraVars map[string]interface{}
			awxClient.findTemplateByNameFn = func(_ context.Context, _ string) (int, error) {
				return 10, nil
			}
			awxClient.launchFunc = func(_ context.Context, _ int, extraVars map[string]interface{}) (int, error) {
				capturedExtraVars = extraVars
				return 77, nil
			}

			engineConfig, _ := json.Marshal(map[string]interface{}{
				"playbookPath":    "playbooks/test.yml",
				"jobTemplateName": "test-template",
			})

			wfe := &workflowexecutionv1alpha1.WorkflowExecution{
				ObjectMeta: metav1.ObjectMeta{Name: "wfe-no-rr", Namespace: "default"},
				Spec: workflowexecutionv1alpha1.WorkflowExecutionSpec{
					TargetResource: "default/deployment/app",
					WorkflowRef: workflowexecutionv1alpha1.WorkflowRef{
						WorkflowSnapshot: sharedtypes.WorkflowSnapshot{
							WorkflowID:      "ansible-test",
							ExecutionBundle: "https://github.com/kubernaut/playbooks.git",
							EngineConfig:    &apiextensionsv1.JSON{Raw: engineConfig},
							ExecutionEngine: "ansible",
						},
					},
				},
			}

			_, err := ansibleExec.Create(ctx, wfe, "default", executor.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(capturedExtraVars).To(HaveKeyWithValue("WFE_NAME", "wfe-no-rr"))
			Expect(capturedExtraVars).To(HaveKeyWithValue("WFE_NAMESPACE", "default"))
			Expect(capturedExtraVars).To(HaveKeyWithValue("RR_NAME", ""))
			Expect(capturedExtraVars).To(HaveKeyWithValue("RR_NAMESPACE", ""))
		})

		It("UT-WE-015-004: should reject WFE without engineConfig", func() {
			wfe := &workflowexecutionv1alpha1.WorkflowExecution{
				ObjectMeta: metav1.ObjectMeta{Name: "no-config", Namespace: "default"},
				Spec: workflowexecutionv1alpha1.WorkflowExecutionSpec{
					TargetResource: "default/deployment/app",
					WorkflowRef: workflowexecutionv1alpha1.WorkflowRef{
						WorkflowSnapshot: sharedtypes.WorkflowSnapshot{
							WorkflowID:      "ansible-test",
							ExecutionBundle: "https://github.com/kubernaut/playbooks.git",
							ExecutionEngine: "ansible",
						},
					},
				},
			}

			_, err := ansibleExec.Create(ctx, wfe, "default", executor.CreateOptions{})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("engineConfig"))
		})

		It("UT-WE-015-005: should propagate AWX API errors", func() {
			awxClient.findTemplateByNameFn = func(_ context.Context, _ string) (int, error) {
				return 0, fmt.Errorf("AWX API 401: unauthorized")
			}

			engineConfig, _ := json.Marshal(map[string]interface{}{
				"playbookPath":    "playbooks/restart.yml",
				"jobTemplateName": "restart-pod",
			})
			wfe := newAnsibleWFE("error-wfe", "default", engineConfig, nil)

			_, err := ansibleExec.Create(ctx, wfe, "default", executor.CreateOptions{})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("AWX"))
		})
	})

	Context("ClusterID fail-closed (#1761, DD-FLEET-007)", func() {
		It("UT-WE-1761-001: should fail closed and never contact AWX when ClusterID targets a remote cluster", func() {
			var awxCalled bool
			awxClient.findTemplateByNameFn = func(_ context.Context, _ string) (int, error) {
				awxCalled = true
				return 99, nil
			}
			awxClient.launchFunc = func(_ context.Context, _ int, _ map[string]interface{}) (int, error) {
				awxCalled = true
				return 42, nil
			}

			engineConfig, _ := json.Marshal(map[string]interface{}{
				"playbookPath":    "playbooks/restart.yml",
				"jobTemplateName": "restart-pod",
			})
			wfe := newAnsibleWFE("remote-wfe", "default", engineConfig, nil)
			wfe.Spec.ClusterID = "remote-cluster-1"

			_, err := ansibleExec.Create(ctx, wfe, "default", executor.CreateOptions{})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("remote-cluster-1"), "error should name the rejected cluster")
			Expect(err.Error()).To(ContainSubstring("ansible"), "error should name the engine that rejected the request")
			Expect(awxCalled).To(BeFalse(), "AWX must never be contacted for a remote ClusterID -- DD-FLEET-007 fails closed before any AWX interaction")
		})

		It("UT-WE-1761-002: should execute normally when ClusterID is empty (local/hub, unchanged behavior)", func() {
			awxClient.findTemplateByNameFn = func(_ context.Context, _ string) (int, error) {
				return 99, nil
			}
			awxClient.launchFunc = func(_ context.Context, _ int, _ map[string]interface{}) (int, error) {
				return 42, nil
			}

			engineConfig, _ := json.Marshal(map[string]interface{}{
				"playbookPath":    "playbooks/restart.yml",
				"jobTemplateName": "restart-pod",
			})
			wfe := newAnsibleWFE("local-wfe", "default", engineConfig, nil)
			Expect(wfe.Spec.ClusterID).To(BeEmpty(), "sanity check: local/hub WFEs have no ClusterID set")

			result, err := ansibleExec.Create(ctx, wfe, "default", executor.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(result.ResourceName).To(ContainSubstring("awx-job-"))
		})

		It("UT-WE-2792-004 [#2792, AC-4]: should reject the legacy local sentinel as a fleet identity — only the empty identity is hub-executable", func() {
			awxClient.findTemplateByNameFn = func(_ context.Context, _ string) (int, error) {
				return 99, nil
			}
			awxClient.launchFunc = func(_ context.Context, _ int, _ map[string]interface{}) (int, error) {
				return 42, nil
			}

			engineConfig, _ := json.Marshal(map[string]interface{}{
				"playbookPath":    "playbooks/restart.yml",
				"jobTemplateName": "restart-pod",
			})
			wfe := newAnsibleWFE("sentinel-wfe", "default", engineConfig, nil)
			wfe.Spec.ClusterID = fleet.ReservedHubClusterID

			_, err := ansibleExec.Create(ctx, wfe, "default", executor.CreateOptions{})
			Expect(err).To(HaveOccurred(),
				"the legacy local sentinel is an ordinary fleet identity under the empty-identity hub contract (DD-AF-022 v2); "+
					"DD-FLEET-007's remote-execution rejection applies to it like any fleet identity")
			Expect(err.Error()).To(ContainSubstring("does not support remote execution"))
		})
	})

	Context("GetStatus", func() {
		It("UT-WE-015-002: should map all 7 AWX states to correct WFE phases", func() {
			testCases := []struct {
				awxStatus          string
				expectedPhase      string
				expectedCondStatus corev1.ConditionStatus
			}{
				{"pending", workflowexecutionv1alpha1.PhasePending, corev1.ConditionUnknown},
				{"waiting", workflowexecutionv1alpha1.PhasePending, corev1.ConditionUnknown},
				{"running", workflowexecutionv1alpha1.PhaseRunning, corev1.ConditionUnknown},
				{"successful", workflowexecutionv1alpha1.PhaseCompleted, corev1.ConditionTrue},
				{"failed", workflowexecutionv1alpha1.PhaseFailed, corev1.ConditionFalse},
				{"error", workflowexecutionv1alpha1.PhaseFailed, corev1.ConditionFalse},
				{"canceled", workflowexecutionv1alpha1.PhaseFailed, corev1.ConditionFalse},
			}

			for _, tc := range testCases {
				awxClient.getStatusFunc = func(_ context.Context, jobID int) (*executor.AWXJobStatus, error) {
					return &executor.AWXJobStatus{ID: jobID, Status: tc.awxStatus}, nil
				}

				wfe := &workflowexecutionv1alpha1.WorkflowExecution{
					ObjectMeta: metav1.ObjectMeta{Name: "status-wfe", Namespace: "default"},
					Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{
						ExecutionRef: &corev1.LocalObjectReference{Name: "awx-job-42"},
					},
				}

				result, err := ansibleExec.GetStatus(ctx, wfe, "default")
				Expect(err).ToNot(HaveOccurred(), "AWX status %q should not error", tc.awxStatus)
				Expect(result.Phase).To(Equal(tc.expectedPhase),
					"AWX status %q should map to %q, got %q", tc.awxStatus, tc.expectedPhase, result.Phase)
				Expect(result.Summary.Status).To(Equal(tc.expectedCondStatus), "summary condition status should match phase mapping")
			}
		})

		It("should return error when executionRef is missing", func() {
			wfe := &workflowexecutionv1alpha1.WorkflowExecution{
				ObjectMeta: metav1.ObjectMeta{Name: "no-ref", Namespace: "default"},
			}

			_, err := ansibleExec.GetStatus(ctx, wfe, "default")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("execution ref"))
		})
	})

	Context("Cleanup", func() {
		It("should cancel AWX job", func() {
			var cancelledJobID int
			awxClient.cancelFunc = func(_ context.Context, jobID int) error {
				cancelledJobID = jobID
				return nil
			}

			wfe := &workflowexecutionv1alpha1.WorkflowExecution{
				ObjectMeta: metav1.ObjectMeta{Name: "cleanup-wfe", Namespace: "default"},
				Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{
					ExecutionRef: &corev1.LocalObjectReference{Name: "awx-job-99"},
				},
			}

			err := ansibleExec.Cleanup(ctx, wfe, "default")
			Expect(err).ToNot(HaveOccurred())
			Expect(cancelledJobID).To(Equal(99))
		})

		It("should be no-op when executionRef is nil", func() {
			wfe := &workflowexecutionv1alpha1.WorkflowExecution{
				ObjectMeta: metav1.ObjectMeta{Name: "no-ref", Namespace: "default"},
			}

			err := ansibleExec.Cleanup(ctx, wfe, "default")
			Expect(err).ToNot(HaveOccurred())
		})
	})

	Context("Verified cancellation", func() {
		It("UT-WE-2588-011: recovers a lost AWX launch response by label before cancelling and verifying", func() {
			const launchLabel = "kubernaut-awx-launch-2588-lost-response"
			var cancelledJobID int
			awxClient.findJobsByLabelFn = func(_ context.Context, label string) ([]executor.AWXJobStatus, error) {
				Expect(label).To(Equal(launchLabel))
				return []executor.AWXJobStatus{{ID: 321, Status: "running"}}, nil
			}
			awxClient.cancelFunc = func(_ context.Context, jobID int) error {
				cancelledJobID = jobID
				return nil
			}
			awxClient.getStatusFunc = func(_ context.Context, jobID int) (*executor.AWXJobStatus, error) {
				return &executor.AWXJobStatus{ID: jobID, Status: "canceled"}, nil
			}
			wfe := &workflowexecutionv1alpha1.WorkflowExecution{
				ObjectMeta: metav1.ObjectMeta{Name: "awx-lost-response", Namespace: "default"},
				Status:     workflowexecutionv1alpha1.WorkflowExecutionStatus{AWXLaunchLabel: launchLabel},
			}

			Expect(ansibleExec.RequestStop(ctx, wfe, "default")).To(Succeed())
			Expect(wfe.Status.ExecutionRef).To(Equal(&corev1.LocalObjectReference{Name: "awx-job-321"}))
			verification, err := ansibleExec.VerifyStopped(ctx, wfe, "default")
			Expect(err).NotTo(HaveOccurred())
			Expect(verification.State).To(Equal(executor.StopStateStopped))
			Expect(cancelledJobID).To(Equal(321))
		})

		It("UT-WE-2588-012: fails closed when an AWX launch label matches multiple jobs", func() {
			awxClient.findJobsByLabelFn = func(_ context.Context, _ string) ([]executor.AWXJobStatus, error) {
				return []executor.AWXJobStatus{{ID: 321}, {ID: 322}}, nil
			}
			wfe := &workflowexecutionv1alpha1.WorkflowExecution{
				ObjectMeta: metav1.ObjectMeta{Name: "awx-ambiguous-response", Namespace: "default"},
				Status:     workflowexecutionv1alpha1.WorkflowExecutionStatus{AWXLaunchLabel: "kubernaut-awx-launch-2588-ambiguous"},
			}

			Expect(ansibleExec.RequestStop(ctx, wfe, "default")).To(MatchError(ContainSubstring("multiple AWX jobs")))
			Expect(wfe.Status.ExecutionRef).To(BeNil())
		})

		It("UT-WE-2588-AWX-003: treats a missing AWX job during stop as idempotent success", func() {
			awxClient.cancelFunc = func(context.Context, int) error {
				return &executor.AWXAPIError{StatusCode: http.StatusNotFound, Operation: "cancel"}
			}
			wfe := &workflowexecutionv1alpha1.WorkflowExecution{
				ObjectMeta: metav1.ObjectMeta{Name: "awx-missing", Namespace: "default"},
				Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{
					ExecutionRef: &corev1.LocalObjectReference{Name: "awx-job-404"},
				},
			}

			Expect(ansibleExec.RequestStop(ctx, wfe, "default")).To(Succeed())
		})

		It("UT-WE-2588-AWX-001: requests cancellation and verifies a terminal AWX status", func() {
			var cancelledJobID int
			awxClient.cancelFunc = func(_ context.Context, jobID int) error {
				cancelledJobID = jobID
				return nil
			}
			awxClient.getStatusFunc = func(_ context.Context, jobID int) (*executor.AWXJobStatus, error) {
				return &executor.AWXJobStatus{ID: jobID, Status: "canceled"}, nil
			}
			wfe := &workflowexecutionv1alpha1.WorkflowExecution{
				ObjectMeta: metav1.ObjectMeta{Name: "cancel-wfe", Namespace: "default"},
				Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{
					ExecutionRef: &corev1.LocalObjectReference{Name: "awx-job-99"},
				},
			}

			Expect(ansibleExec.RequestStop(ctx, wfe, "default")).To(Succeed())
			verification, err := ansibleExec.VerifyStopped(ctx, wfe, "default")
			Expect(err).NotTo(HaveOccurred())
			Expect(verification.State).To(Equal(executor.StopStateStopped))
			Expect(cancelledJobID).To(Equal(99))
		})

		It("UT-WE-2588-AWX-002: does not acknowledge a still-running AWX job", func() {
			awxClient.getStatusFunc = func(_ context.Context, jobID int) (*executor.AWXJobStatus, error) {
				return &executor.AWXJobStatus{ID: jobID, Status: "running"}, nil
			}
			wfe := &workflowexecutionv1alpha1.WorkflowExecution{
				ObjectMeta: metav1.ObjectMeta{Name: "running-cancel-wfe", Namespace: "default"},
				Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{
					ExecutionRef: &corev1.LocalObjectReference{Name: "awx-job-100"},
				},
			}

			verification, err := ansibleExec.VerifyStopped(ctx, wfe, "default")
			Expect(err).NotTo(HaveOccurred())
			Expect(verification.State).To(Equal(executor.StopStateRunning))
		})
	})
})

var _ = Describe("BuildExtraVars (BR-WE-015)", func() {
	It("UT-WE-015-003: should preserve typed parameters as native JSON values", func() {
		extraVars, err := executor.BuildExtraVars(sharedtypes.TypedParameterMap{
			"REPLICAS":  {Kind: "integer", IntegerValue: ptr.To(int64(3))},
			"ENABLED":   {Kind: "boolean", BooleanValue: ptr.To(true)},
			"THRESHOLD": {Kind: "float", FloatValue: ptr.To(0.75)},
			"NAME":      {Kind: "string", StringValue: ptr.To("hello")},
			"LIST": {Kind: "array", ArrayValue: []sharedtypes.TypedPrimitiveParameter{
				{Kind: "integer", IntegerValue: ptr.To(int64(1))},
				{Kind: "integer", IntegerValue: ptr.To(int64(2))},
				{Kind: "integer", IntegerValue: ptr.To(int64(3))},
			}},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(extraVars).To(HaveLen(5), "all parameters should be converted to extra_vars")
		Expect(extraVars["REPLICAS"]).To(BeNumerically("==", 3))
		Expect(extraVars["ENABLED"]).To(BeTrue())
		Expect(extraVars["THRESHOLD"]).To(BeNumerically("~", 0.75, 0.001))
		Expect(extraVars["NAME"]).To(Equal("hello"))
		Expect(extraVars["LIST"]).To(Equal([]interface{}{int64(1), int64(2), int64(3)}))
	})

	It("should return nil for empty params", func() {
		extraVars, err := executor.BuildExtraVars(nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(extraVars).To(BeNil())
	})
})

var _ = Describe("MapAWXStatusToResult (BR-WE-015)", func() {
	It("UT-WE-015-002b: should include stdout in failure message", func() {
		status := &executor.AWXJobStatus{
			ID:           42,
			Status:       "failed",
			Failed:       true,
			ResultStdout: "TASK [restart] fatal: connection refused",
		}

		result := executor.MapAWXStatusToResult(status)
		Expect(result.Phase).To(Equal(workflowexecutionv1alpha1.PhaseFailed))
		Expect(result.Message).To(ContainSubstring("connection refused"))
		Expect(result.Summary.Status).To(Equal(corev1.ConditionFalse), "summary should reflect failure condition")
	})

	It("should handle unknown AWX status gracefully", func() {
		status := &executor.AWXJobStatus{ID: 1, Status: "unknown-state"}

		result := executor.MapAWXStatusToResult(status)
		Expect(result.Phase).To(Equal(workflowexecutionv1alpha1.PhasePending))
		Expect(result.Message).To(ContainSubstring("unknown-state"))
	})
})

// ========================================
// BR-WE-015: AnsibleExecutor dependencies.secrets injection
// ========================================
// Tests the canonical dependencies.secrets abstraction for the ansible engine:
// K8s Secret -> dynamic AWX credential type -> ephemeral credential -> launch with creds -> status
// ========================================

var _ = Describe("AnsibleExecutor dependencies.secrets injection (BR-WE-015)", func() {
	var (
		ctx         context.Context
		awxClient   *mockAWXClient
		fakeClient  client.Client
		ansibleExec *executor.AnsibleExecutor
	)

	newFakeClient := func(objs ...client.Object) client.Client {
		scheme := runtime.NewScheme()
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())
		return fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(objs...).
			WithStatusSubresource(&workflowexecutionv1alpha1.WorkflowExecution{}).
			Build()
	}

	BeforeEach(func() {
		ctx = context.Background()
		awxClient = &mockAWXClient{}
	})

	Context("Create with dependencies.secrets", func() {
		It("UT-WE-015-030: should read K8s Secret, create credential type + credential, and launch with creds", func() {
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "gitea-repo-creds",
					Namespace: "kubernaut-workflows",
				},
				Data: map[string][]byte{
					"username": []byte("admin"),
					"password": []byte("secret123"),
				},
			}

			engineConfig, _ := json.Marshal(map[string]interface{}{
				"playbookPath":    "playbooks/gitops-update-memory-limits.yml",
				"jobTemplateName": "kubernaut-gitops-update-memory",
			})

			wfe := newAnsibleWFE("we-rr-test-deps", "kubernaut-system", engineConfig, map[string]string{
				"TARGET_NAMESPACE": "demo-ns",
				"NEW_MEMORY_LIMIT": "512Mi",
			})

			fakeClient = newFakeClient(secret, wfe)
			ansibleExec = executor.NewAnsibleExecutor(awxClient, fakeClient, nil, 1, ctrl.Log.WithName("test"))

			var createdCredTypeName string
			var createdCredName string
			var launchedWithCreds []int

			awxClient.findTemplateByNameFn = func(_ context.Context, name string) (int, error) {
				return 10, nil
			}
			awxClient.findCredentialTypeByNameFn = func(_ context.Context, name string) (int, error) {
				return 0, fmt.Errorf("AWX credential type %q not found", name)
			}
			awxClient.createCredentialTypeFn = func(_ context.Context, name string, _ executor.CredentialTypeInputs, _ executor.CredentialTypeInjectors) (int, error) {
				createdCredTypeName = name
				return 15, nil
			}
			awxClient.createCredentialFn = func(_ context.Context, name string, credTypeID, orgID int, inputs map[string]string) (int, error) {
				createdCredName = name
				Expect(credTypeID).To(Equal(15))
				Expect(orgID).To(Equal(1))
				Expect(inputs).To(HaveKeyWithValue("username", "admin"))
				Expect(inputs).To(HaveKeyWithValue("password", "secret123"))
				return 42, nil
			}
			awxClient.launchWithCredsFn = func(_ context.Context, templateID int, extraVars map[string]interface{}, credIDs []int) (int, error) {
				launchedWithCreds = credIDs
				return 77, nil
			}

			opts := executor.CreateOptions{
				Dependencies: &models.WorkflowDependencies{
					Secrets: []models.ResourceDependency{
						{Name: "gitea-repo-creds"},
					},
				},
			}

			result, err := ansibleExec.Create(ctx, wfe, "kubernaut-workflows", opts)
			Expect(err).ToNot(HaveOccurred())
			Expect(result.ResourceName).To(ContainSubstring("awx-job-"))
			Expect(createdCredTypeName).To(Equal("kubernaut-secret-gitea-repo-creds"))
			Expect(createdCredName).To(ContainSubstring("gitea-repo-creds"))
			Expect(launchedWithCreds).To(ContainElement(42))

			// Verify credential IDs were written to WFE status
			var updatedWFE workflowexecutionv1alpha1.WorkflowExecution
			Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(wfe), &updatedWFE)).To(Succeed())
			Expect(updatedWFE.Status.EphemeralCredentialIDs).To(Equal([]int{42}))
		})

		It("UT-WE-015-031: should reuse existing credential type when already registered", func() {
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "gitea-repo-creds",
					Namespace: "kubernaut-workflows",
				},
				Data: map[string][]byte{
					"username": []byte("admin"),
					"password": []byte("pass"),
				},
			}
			fakeClient = newFakeClient(secret)
			ansibleExec = executor.NewAnsibleExecutor(awxClient, fakeClient, nil, 1, ctrl.Log.WithName("test"))

			awxClient.findTemplateByNameFn = func(_ context.Context, _ string) (int, error) { return 10, nil }
			awxClient.findCredentialTypeByNameFn = func(_ context.Context, name string) (int, error) {
				return 15, nil // Already exists
			}
			createTypeCalled := false
			awxClient.createCredentialTypeFn = func(_ context.Context, _ string, _ executor.CredentialTypeInputs, _ executor.CredentialTypeInjectors) (int, error) {
				createTypeCalled = true
				return 0, fmt.Errorf("should not be called")
			}
			awxClient.createCredentialFn = func(_ context.Context, _ string, credTypeID, _ int, _ map[string]string) (int, error) {
				Expect(credTypeID).To(Equal(15))
				return 42, nil
			}
			awxClient.launchWithCredsFn = func(_ context.Context, _ int, _ map[string]interface{}, _ []int) (int, error) {
				return 77, nil
			}

			engineConfig, _ := json.Marshal(map[string]interface{}{
				"playbookPath":    "playbooks/test.yml",
				"jobTemplateName": "test-template",
			})
			wfe := newAnsibleWFE("we-reuse-type", "kubernaut-system", engineConfig, nil)

			opts := executor.CreateOptions{
				Dependencies: &models.WorkflowDependencies{
					Secrets: []models.ResourceDependency{{Name: "gitea-repo-creds"}},
				},
			}

			_, err := ansibleExec.Create(ctx, wfe, "kubernaut-workflows", opts)
			Expect(err).ToNot(HaveOccurred())
			Expect(createTypeCalled).To(BeFalse(), "should not create credential type when it already exists")
		})

		It("UT-WE-015-032: should skip credential injection when no dependencies", func() {
			fakeClient = newFakeClient()
			ansibleExec = executor.NewAnsibleExecutor(awxClient, fakeClient, nil, 1, ctrl.Log.WithName("test"))

			launchCalled := false
			launchWithCredsCalled := false
			awxClient.findTemplateByNameFn = func(_ context.Context, _ string) (int, error) { return 10, nil }
			awxClient.launchFunc = func(_ context.Context, _ int, _ map[string]interface{}) (int, error) {
				launchCalled = true
				return 42, nil
			}
			awxClient.launchWithCredsFn = func(_ context.Context, _ int, _ map[string]interface{}, _ []int) (int, error) {
				launchWithCredsCalled = true
				return 42, nil
			}

			engineConfig, _ := json.Marshal(map[string]interface{}{
				"playbookPath":    "playbooks/test.yml",
				"jobTemplateName": "test-template",
			})
			wfe := newAnsibleWFE("we-no-deps", "kubernaut-system", engineConfig, nil)

			_, err := ansibleExec.Create(ctx, wfe, "kubernaut-workflows", executor.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(launchCalled).To(BeTrue(), "should use standard LaunchJobTemplate when no deps")
			Expect(launchWithCredsCalled).To(BeFalse(), "should NOT use LaunchJobTemplateWithCreds when no deps")
		})

		It("UT-WE-015-033: should return error when K8s Secret not found", func() {
			fakeClient = newFakeClient() // No secret
			ansibleExec = executor.NewAnsibleExecutor(awxClient, fakeClient, nil, 1, ctrl.Log.WithName("test"))

			awxClient.findTemplateByNameFn = func(_ context.Context, _ string) (int, error) { return 10, nil }

			engineConfig, _ := json.Marshal(map[string]interface{}{
				"playbookPath":    "playbooks/test.yml",
				"jobTemplateName": "test-template",
			})
			wfe := newAnsibleWFE("we-missing-secret", "kubernaut-system", engineConfig, nil)

			opts := executor.CreateOptions{
				Dependencies: &models.WorkflowDependencies{
					Secrets: []models.ResourceDependency{{Name: "nonexistent-secret"}},
				},
			}

			_, err := ansibleExec.Create(ctx, wfe, "kubernaut-workflows", opts)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("nonexistent-secret"))
		})
	})

	Context("Cleanup with ephemeral credentials", func() {
		It("UT-WE-2392-AWX-003 [BR-WE-015, AU-9]: deletes credentials without cancelling a retained failed AWX job", func() {
			fakeClient = newFakeClient()
			ansibleExec = executor.NewAnsibleExecutor(awxClient, fakeClient, nil, 1, ctrl.Log.WithName("test"))

			var deletedCredIDs []int
			awxClient.deleteCredentialFn = func(_ context.Context, credID int) error {
				deletedCredIDs = append(deletedCredIDs, credID)
				return nil
			}
			cancelCalled := false
			awxClient.cancelFunc = func(_ context.Context, _ int) error {
				cancelCalled = true
				return nil
			}

			wfe := &workflowexecutionv1alpha1.WorkflowExecution{
				ObjectMeta: metav1.ObjectMeta{Name: "retained-failed-awx", Namespace: "default"},
				Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{
					EphemeralCredentialIDs: []int{42, 55},
					ExecutionRef:           &corev1.LocalObjectReference{Name: "awx-job-99"},
				},
			}

			Expect(ansibleExec.CleanupEphemeralResources(ctx, wfe, "default")).To(Succeed())
			Expect(deletedCredIDs).To(ConsistOf(42, 55))
			Expect(cancelCalled).To(BeFalse())
		})

		It("UT-WE-015-034: should delete ephemeral credentials from status before cancelling job", func() {
			fakeClient = newFakeClient()
			ansibleExec = executor.NewAnsibleExecutor(awxClient, fakeClient, nil, 1, ctrl.Log.WithName("test"))

			var deletedCredIDs []int
			awxClient.deleteCredentialFn = func(_ context.Context, credID int) error {
				deletedCredIDs = append(deletedCredIDs, credID)
				return nil
			}
			cancelCalled := false
			awxClient.cancelFunc = func(_ context.Context, jobID int) error {
				cancelCalled = true
				Expect(jobID).To(Equal(99))
				return nil
			}

			wfe := &workflowexecutionv1alpha1.WorkflowExecution{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "cleanup-with-creds",
					Namespace: "default",
				},
				Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{
					EphemeralCredentialIDs: []int{42, 55},
					ExecutionRef:           &corev1.LocalObjectReference{Name: "awx-job-99"},
				},
			}

			err := ansibleExec.Cleanup(ctx, wfe, "default")
			Expect(err).ToNot(HaveOccurred())
			Expect(deletedCredIDs).To(ConsistOf(42, 55))
			Expect(cancelCalled).To(BeTrue())
		})

		It("UT-WE-015-035: should continue cleanup when credential deletion fails", func() {
			fakeClient = newFakeClient()
			ansibleExec = executor.NewAnsibleExecutor(awxClient, fakeClient, nil, 1, ctrl.Log.WithName("test"))

			awxClient.deleteCredentialFn = func(_ context.Context, credID int) error {
				if credID == 42 {
					return fmt.Errorf("AWX delete credential returned 500")
				}
				return nil
			}
			awxClient.cancelFunc = func(_ context.Context, _ int) error { return nil }

			wfe := &workflowexecutionv1alpha1.WorkflowExecution{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "cleanup-partial-fail",
					Namespace: "default",
				},
				Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{
					EphemeralCredentialIDs: []int{42, 55},
					ExecutionRef:           &corev1.LocalObjectReference{Name: "awx-job-100"},
				},
			}

			err := ansibleExec.Cleanup(ctx, wfe, "default")
			Expect(err).ToNot(HaveOccurred(), "cleanup should succeed even if some credential deletions fail")
		})

		It("UT-WE-015-036: should skip credential cleanup when no credential IDs in status", func() {
			fakeClient = newFakeClient()
			ansibleExec = executor.NewAnsibleExecutor(awxClient, fakeClient, nil, 1, ctrl.Log.WithName("test"))

			deleteCredCalled := false
			awxClient.deleteCredentialFn = func(_ context.Context, _ int) error {
				deleteCredCalled = true
				return nil
			}
			awxClient.cancelFunc = func(_ context.Context, _ int) error { return nil }

			wfe := &workflowexecutionv1alpha1.WorkflowExecution{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "cleanup-no-annotation",
					Namespace: "default",
				},
				Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{
					ExecutionRef: &corev1.LocalObjectReference{Name: "awx-job-101"},
				},
			}

			err := ansibleExec.Cleanup(ctx, wfe, "default")
			Expect(err).ToNot(HaveOccurred())
			Expect(deleteCredCalled).To(BeFalse())
		})
	})
})

// ========================================
// BR-WE-015: AnsibleExecutor dependencies.configMaps injection
// ========================================
// Tests the ConfigMap injection for the ansible engine via AWX extra_vars.
// ConfigMaps are non-sensitive and follow the standard AWX pattern of
// injecting configuration as extra_vars (not credentials).
// ========================================

var _ = Describe("AnsibleExecutor dependencies.configMaps injection (BR-WE-015)", func() {
	var (
		ctx         context.Context
		awxClient   *mockAWXClient
		fakeClient  client.Client
		ansibleExec *executor.AnsibleExecutor
	)

	newFakeClient := func(objs ...client.Object) client.Client {
		scheme := runtime.NewScheme()
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())
		return fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(objs...).
			WithStatusSubresource(&workflowexecutionv1alpha1.WorkflowExecution{}).
			Build()
	}

	BeforeEach(func() {
		ctx = context.Background()
		awxClient = &mockAWXClient{}
	})

	Context("Create with dependencies.configMaps", func() {
		It("UT-WE-015-040: should merge ConfigMap data into extra_vars with KUBERNAUT_CONFIGMAP_ prefix", func() {
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "app-config",
					Namespace: "kubernaut-workflows",
				},
				Data: map[string]string{
					"log-level":   "debug",
					"max-retries": "5",
				},
			}

			engineConfig, _ := json.Marshal(map[string]interface{}{
				"playbookPath":    "playbooks/test.yml",
				"jobTemplateName": "test-template",
			})
			wfe := newAnsibleWFE("we-configmap-test", "kubernaut-system", engineConfig, map[string]string{
				"TARGET_NAMESPACE": "demo-ns",
			})

			fakeClient = newFakeClient(cm, wfe)
			ansibleExec = executor.NewAnsibleExecutor(awxClient, fakeClient, nil, 1, ctrl.Log.WithName("test"))

			var capturedExtraVars map[string]interface{}
			launchCalled := false
			awxClient.findTemplateByNameFn = func(_ context.Context, _ string) (int, error) { return 10, nil }
			awxClient.launchFunc = func(_ context.Context, _ int, extraVars map[string]interface{}) (int, error) {
				launchCalled = true
				capturedExtraVars = extraVars
				return 42, nil
			}
			launchWithCredsCalled := false
			awxClient.launchWithCredsFn = func(_ context.Context, _ int, _ map[string]interface{}, _ []int) (int, error) {
				launchWithCredsCalled = true
				return 42, nil
			}

			opts := executor.CreateOptions{
				Dependencies: &models.WorkflowDependencies{
					ConfigMaps: []models.ResourceDependency{{Name: "app-config"}},
				},
			}

			_, err := ansibleExec.Create(ctx, wfe, "kubernaut-workflows", opts)
			Expect(err).ToNot(HaveOccurred())
			Expect(launchCalled).To(BeTrue(), "should use LaunchJobTemplate (no credentials needed for configMaps)")
			Expect(launchWithCredsCalled).To(BeFalse(), "should NOT use LaunchJobTemplateWithCreds for configMap-only deps")

			Expect(capturedExtraVars).To(HaveKeyWithValue("KUBERNAUT_CONFIGMAP_APP_CONFIG_LOG_LEVEL", "debug"))
			Expect(capturedExtraVars).To(HaveKeyWithValue("KUBERNAUT_CONFIGMAP_APP_CONFIG_MAX_RETRIES", "5"))
			Expect(capturedExtraVars).To(HaveKeyWithValue("TARGET_NAMESPACE", "demo-ns"))
			Expect(capturedExtraVars).To(HaveKey("WFE_NAME"))
			Expect(capturedExtraVars).To(HaveKey("WFE_NAMESPACE"))
		})

		It("UT-WE-015-041: should inject both secrets as credentials AND configMaps as extra_vars", func() {
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "gitea-repo-creds",
					Namespace: "kubernaut-workflows",
				},
				Data: map[string][]byte{
					"username": []byte("admin"),
					"password": []byte("secret123"),
				},
			}
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "app-settings",
					Namespace: "kubernaut-workflows",
				},
				Data: map[string]string{
					"timeout": "30s",
				},
			}

			engineConfig, _ := json.Marshal(map[string]interface{}{
				"playbookPath":    "playbooks/test.yml",
				"jobTemplateName": "test-template",
			})
			wfe := newAnsibleWFE("we-both-deps", "kubernaut-system", engineConfig, nil)

			fakeClient = newFakeClient(secret, cm, wfe)
			ansibleExec = executor.NewAnsibleExecutor(awxClient, fakeClient, nil, 1, ctrl.Log.WithName("test"))

			awxClient.findTemplateByNameFn = func(_ context.Context, _ string) (int, error) { return 10, nil }
			awxClient.findCredentialTypeByNameFn = func(_ context.Context, _ string) (int, error) {
				return 0, fmt.Errorf("not found")
			}
			awxClient.createCredentialTypeFn = func(_ context.Context, _ string, _ executor.CredentialTypeInputs, _ executor.CredentialTypeInjectors) (int, error) {
				return 15, nil
			}
			awxClient.createCredentialFn = func(_ context.Context, _ string, _ int, _ int, _ map[string]string) (int, error) {
				return 42, nil
			}

			var capturedExtraVars map[string]interface{}
			var capturedCredIDs []int
			awxClient.launchWithCredsFn = func(_ context.Context, _ int, extraVars map[string]interface{}, credIDs []int) (int, error) {
				capturedExtraVars = extraVars
				capturedCredIDs = credIDs
				return 77, nil
			}

			opts := executor.CreateOptions{
				Dependencies: &models.WorkflowDependencies{
					Secrets:    []models.ResourceDependency{{Name: "gitea-repo-creds"}},
					ConfigMaps: []models.ResourceDependency{{Name: "app-settings"}},
				},
			}

			_, err := ansibleExec.Create(ctx, wfe, "kubernaut-workflows", opts)
			Expect(err).ToNot(HaveOccurred())

			Expect(capturedCredIDs).To(ContainElement(42), "should launch with ephemeral secret credential")
			Expect(capturedExtraVars).To(HaveKeyWithValue("KUBERNAUT_CONFIGMAP_APP_SETTINGS_TIMEOUT", "30s"),
				"configMap data should be merged into extra_vars")
			Expect(capturedExtraVars).To(HaveKey("WFE_NAME"))
		})

		It("UT-WE-015-042: should return error when ConfigMap not found", func() {
			fakeClient = newFakeClient()
			ansibleExec = executor.NewAnsibleExecutor(awxClient, fakeClient, nil, 1, ctrl.Log.WithName("test"))

			awxClient.findTemplateByNameFn = func(_ context.Context, _ string) (int, error) { return 10, nil }

			engineConfig, _ := json.Marshal(map[string]interface{}{
				"playbookPath":    "playbooks/test.yml",
				"jobTemplateName": "test-template",
			})
			wfe := newAnsibleWFE("we-missing-cm", "kubernaut-system", engineConfig, nil)

			opts := executor.CreateOptions{
				Dependencies: &models.WorkflowDependencies{
					ConfigMaps: []models.ResourceDependency{{Name: "nonexistent-configmap"}},
				},
			}

			_, err := ansibleExec.Create(ctx, wfe, "kubernaut-workflows", opts)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("nonexistent-configmap"))
		})
	})
})

// =====================================================================
// #365: AWX Credential Merging — Template creds merged with ephemeral
// =====================================================================
// Authority: BR-WE-015 (Ansible Execution Engine)
// Test Plan: docs/testing/365/TEST_PLAN.md
// Bug: Template credentials are dropped when ephemeral credentials are
//      injected because AWX treats the credentials list as a full
//      replacement, not an append.
// =====================================================================

var _ = Describe("AnsibleExecutor credential merging (#365, BR-WE-015)", func() {
	var (
		ctx         context.Context
		awxClient   *mockAWXClient
		fakeClient  client.Client
		ansibleExec *executor.AnsibleExecutor
	)

	newFakeClient := func(objs ...client.Object) client.Client {
		scheme := runtime.NewScheme()
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())
		return fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(objs...).
			WithStatusSubresource(&workflowexecutionv1alpha1.WorkflowExecution{}).
			Build()
	}

	BeforeEach(func() {
		ctx = context.Background()
		awxClient = &mockAWXClient{}
	})

	Context("Create merges template and ephemeral credentials", func() {
		It("UT-WE-365-001: should include template's pre-configured credentials alongside ephemeral credentials in AWX launch", func() {
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "gitea-repo-creds",
					Namespace: "kubernaut-workflows",
				},
				Data: map[string][]byte{
					"username": []byte("admin"),
					"password": []byte("secret123"),
				},
			}

			engineConfig, _ := json.Marshal(map[string]interface{}{
				"playbookPath":    "playbooks/remediate.yml",
				"jobTemplateName": "kubernaut-remediate",
			})
			wfe := newAnsibleWFE("we-merge-creds", "kubernaut-system", engineConfig, nil)

			fakeClient = newFakeClient(secret, wfe)
			ansibleExec = executor.NewAnsibleExecutor(awxClient, fakeClient, nil, 1, ctrl.Log.WithName("test"))

			awxClient.findTemplateByNameFn = func(_ context.Context, _ string) (int, error) { return 10, nil }
			awxClient.findCredentialTypeByNameFn = func(_ context.Context, _ string) (int, error) {
				return 0, fmt.Errorf("not found")
			}
			awxClient.createCredentialTypeFn = func(_ context.Context, _ string, _ executor.CredentialTypeInputs, _ executor.CredentialTypeInjectors) (int, error) {
				return 15, nil
			}
			awxClient.createCredentialFn = func(_ context.Context, _ string, _ int, _ int, _ map[string]string) (int, error) {
				return 42, nil
			}
			awxClient.getTemplateCredsFn = func(_ context.Context, templateID int) ([]int, error) {
				Expect(templateID).To(Equal(10))
				return []int{100, 200}, nil
			}

			var launchedCredIDs []int
			awxClient.launchWithCredsFn = func(_ context.Context, _ int, _ map[string]interface{}, credIDs []int) (int, error) {
				launchedCredIDs = credIDs
				return 77, nil
			}

			opts := executor.CreateOptions{
				Dependencies: &models.WorkflowDependencies{
					Secrets: []models.ResourceDependency{{Name: "gitea-repo-creds"}},
				},
			}

			result, err := ansibleExec.Create(ctx, wfe, "kubernaut-workflows", opts)
			Expect(err).ToNot(HaveOccurred())
			Expect(result.ResourceName).To(Equal("awx-job-77"))

			By("Verifying template credentials 100, 200 are present in the launch")
			Expect(launchedCredIDs).To(ContainElement(100),
				"template credential 100 must be preserved in launch")
			Expect(launchedCredIDs).To(ContainElement(200),
				"template credential 200 must be preserved in launch")

			By("Verifying ephemeral credential 42 is also present")
			Expect(launchedCredIDs).To(ContainElement(42),
				"ephemeral credential 42 must be included in launch")

			By("Verifying total count is exactly 3 (no duplicates)")
			Expect(launchedCredIDs).To(HaveLen(3),
				"merged list should contain exactly template (2) + ephemeral (1) = 3 credentials")
		})

		It("UT-WE-2588-017: launch failure deletes only WFE-created credentials", func() {
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "gitea-repo-creds", Namespace: "kubernaut-workflows"},
				Data:       map[string][]byte{"token": []byte("abc")},
			}
			engineConfig, _ := json.Marshal(map[string]interface{}{
				"playbookPath":    "playbooks/remediate.yml",
				"jobTemplateName": "kubernaut-remediate",
			})
			wfe := newAnsibleWFE("we-launch-failure-cleanup", "kubernaut-system", engineConfig, nil)
			fakeClient = newFakeClient(secret, wfe)
			ansibleExec = executor.NewAnsibleExecutor(awxClient, fakeClient, nil, 1, ctrl.Log.WithName("test"))

			awxClient.findTemplateByNameFn = func(_ context.Context, _ string) (int, error) { return 10, nil }
			awxClient.findCredentialTypeByNameFn = func(_ context.Context, _ string) (int, error) {
				return 15, nil
			}
			awxClient.createCredentialFn = func(_ context.Context, _ string, _ int, _ int, _ map[string]string) (int, error) {
				return 42, nil
			}
			awxClient.getTemplateCredsFn = func(_ context.Context, _ int) ([]int, error) {
				return []int{100, 200}, nil
			}
			awxClient.launchWithCredsFn = func(_ context.Context, _ int, _ map[string]interface{}, _ []int) (int, error) {
				return 0, fmt.Errorf("AWX launch response lost")
			}
			var deleted []int
			awxClient.deleteCredentialFn = func(_ context.Context, credentialID int) error {
				deleted = append(deleted, credentialID)
				return nil
			}

			_, err := ansibleExec.Create(ctx, wfe, "kubernaut-workflows", executor.CreateOptions{
				Dependencies: &models.WorkflowDependencies{
					Secrets: []models.ResourceDependency{{Name: "gitea-repo-creds"}},
				},
			})
			Expect(err).To(HaveOccurred())
			Expect(deleted).To(Equal([]int{42}))
		})

		It("UT-WE-2588-020: retains WFE-created credentials when the AWX launch response is ambiguous", func() {
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "gitea-repo-creds", Namespace: "kubernaut-workflows"},
				Data:       map[string][]byte{"token": []byte("abc")},
			}
			engineConfig, _ := json.Marshal(map[string]interface{}{
				"playbookPath":    "playbooks/remediate.yml",
				"jobTemplateName": "kubernaut-remediate",
			})
			wfe := newAnsibleWFE("we-ambiguous-launch-creds", "kubernaut-system", engineConfig, nil)
			fakeClient = newFakeClient(secret, wfe)
			ansibleExec = executor.NewAnsibleExecutor(awxClient, fakeClient, nil, 1, ctrl.Log.WithName("test"))

			awxClient.findTemplateByNameFn = func(_ context.Context, _ string) (int, error) { return 10, nil }
			awxClient.findCredentialTypeByNameFn = func(_ context.Context, _ string) (int, error) { return 15, nil }
			awxClient.createCredentialFn = func(_ context.Context, _ string, _ int, _ int, _ map[string]string) (int, error) { return 42, nil }
			awxClient.getTemplateCredsFn = func(_ context.Context, _ int) ([]int, error) { return []int{100, 200}, nil }
			awxClient.launchWithCredsFn = func(_ context.Context, _ int, _ map[string]interface{}, _ []int) (int, error) {
				return 0, fmt.Errorf("%w: connection closed after AWX accepted the launch", executor.ErrAWXLaunchRecoveryPending)
			}
			var deleted []int
			awxClient.deleteCredentialFn = func(_ context.Context, credentialID int) error {
				deleted = append(deleted, credentialID)
				return nil
			}

			_, err := ansibleExec.Create(ctx, wfe, "kubernaut-workflows", executor.CreateOptions{
				Dependencies: &models.WorkflowDependencies{Secrets: []models.ResourceDependency{{Name: "gitea-repo-creds"}}},
			})
			Expect(err).To(MatchError(ContainSubstring("awx launch recovery pending")))
			Expect(deleted).To(BeEmpty(), "credentials must remain available while an accepted AWX job is recoverable")
			Expect(wfe.Status.EphemeralCredentialIDs).To(Equal([]int{42}))
		})

		It("UT-WE-365-002: should deduplicate when template and ephemeral credentials overlap", func() {
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "gitea-repo-creds",
					Namespace: "kubernaut-workflows",
				},
				Data: map[string][]byte{"token": []byte("abc")},
			}

			engineConfig, _ := json.Marshal(map[string]interface{}{
				"playbookPath":    "playbooks/remediate.yml",
				"jobTemplateName": "kubernaut-remediate",
			})
			wfe := newAnsibleWFE("we-dedup-creds", "kubernaut-system", engineConfig, nil)

			fakeClient = newFakeClient(secret, wfe)
			ansibleExec = executor.NewAnsibleExecutor(awxClient, fakeClient, nil, 1, ctrl.Log.WithName("test"))

			awxClient.findTemplateByNameFn = func(_ context.Context, _ string) (int, error) { return 10, nil }
			awxClient.findCredentialTypeByNameFn = func(_ context.Context, _ string) (int, error) {
				return 0, fmt.Errorf("not found")
			}
			awxClient.createCredentialTypeFn = func(_ context.Context, _ string, _ executor.CredentialTypeInputs, _ executor.CredentialTypeInjectors) (int, error) {
				return 15, nil
			}
			awxClient.createCredentialFn = func(_ context.Context, _ string, _ int, _ int, _ map[string]string) (int, error) {
				return 200, nil // Ephemeral gets ID 200, which overlaps with template
			}
			awxClient.getTemplateCredsFn = func(_ context.Context, _ int) ([]int, error) {
				return []int{100, 200}, nil
			}

			var launchedCredIDs []int
			awxClient.launchWithCredsFn = func(_ context.Context, _ int, _ map[string]interface{}, credIDs []int) (int, error) {
				launchedCredIDs = credIDs
				return 77, nil
			}

			opts := executor.CreateOptions{
				Dependencies: &models.WorkflowDependencies{
					Secrets: []models.ResourceDependency{{Name: "gitea-repo-creds"}},
				},
			}

			_, err := ansibleExec.Create(ctx, wfe, "kubernaut-workflows", opts)
			Expect(err).ToNot(HaveOccurred())

			By("Verifying 200 appears only once (deduplicated)")
			count200 := 0
			for _, id := range launchedCredIDs {
				if id == 200 {
					count200++
				}
			}
			Expect(count200).To(Equal(1), "credential 200 must appear exactly once (deduplicated)")
			Expect(launchedCredIDs).To(ContainElement(100))
			Expect(launchedCredIDs).To(HaveLen(2), "merged list should be [100, 200] with no duplicates")
		})

		It("UT-WE-365-003: should preserve ephemeral-only behavior when template has no pre-configured credentials", func() {
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "gitea-repo-creds",
					Namespace: "kubernaut-workflows",
				},
				Data: map[string][]byte{"token": []byte("abc")},
			}

			engineConfig, _ := json.Marshal(map[string]interface{}{
				"playbookPath":    "playbooks/remediate.yml",
				"jobTemplateName": "kubernaut-remediate",
			})
			wfe := newAnsibleWFE("we-no-template-creds", "kubernaut-system", engineConfig, nil)

			fakeClient = newFakeClient(secret, wfe)
			ansibleExec = executor.NewAnsibleExecutor(awxClient, fakeClient, nil, 1, ctrl.Log.WithName("test"))

			awxClient.findTemplateByNameFn = func(_ context.Context, _ string) (int, error) { return 10, nil }
			awxClient.findCredentialTypeByNameFn = func(_ context.Context, _ string) (int, error) {
				return 0, fmt.Errorf("not found")
			}
			awxClient.createCredentialTypeFn = func(_ context.Context, _ string, _ executor.CredentialTypeInputs, _ executor.CredentialTypeInjectors) (int, error) {
				return 15, nil
			}
			awxClient.createCredentialFn = func(_ context.Context, _ string, _ int, _ int, _ map[string]string) (int, error) {
				return 42, nil
			}
			awxClient.getTemplateCredsFn = func(_ context.Context, _ int) ([]int, error) {
				return nil, nil // No template creds
			}

			var launchedCredIDs []int
			awxClient.launchWithCredsFn = func(_ context.Context, _ int, _ map[string]interface{}, credIDs []int) (int, error) {
				launchedCredIDs = credIDs
				return 77, nil
			}

			opts := executor.CreateOptions{
				Dependencies: &models.WorkflowDependencies{
					Secrets: []models.ResourceDependency{{Name: "gitea-repo-creds"}},
				},
			}

			_, err := ansibleExec.Create(ctx, wfe, "kubernaut-workflows", opts)
			Expect(err).ToNot(HaveOccurred())

			By("Verifying only ephemeral credential 42 is sent")
			Expect(launchedCredIDs).To(Equal([]int{42}),
				"when template has no creds, only ephemeral cred should be sent")
		})

		It("UT-WE-365-005: should proceed with ephemeral-only when GetJobTemplateCredentials fails (non-fatal)", func() {
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "gitea-repo-creds",
					Namespace: "kubernaut-workflows",
				},
				Data: map[string][]byte{"token": []byte("abc")},
			}

			engineConfig, _ := json.Marshal(map[string]interface{}{
				"playbookPath":    "playbooks/remediate.yml",
				"jobTemplateName": "kubernaut-remediate",
			})
			wfe := newAnsibleWFE("we-cred-fetch-fail", "kubernaut-system", engineConfig, nil)

			fakeClient = newFakeClient(secret, wfe)
			ansibleExec = executor.NewAnsibleExecutor(awxClient, fakeClient, nil, 1, ctrl.Log.WithName("test"))

			awxClient.findTemplateByNameFn = func(_ context.Context, _ string) (int, error) { return 10, nil }
			awxClient.findCredentialTypeByNameFn = func(_ context.Context, _ string) (int, error) {
				return 0, fmt.Errorf("not found")
			}
			awxClient.createCredentialTypeFn = func(_ context.Context, _ string, _ executor.CredentialTypeInputs, _ executor.CredentialTypeInjectors) (int, error) {
				return 15, nil
			}
			awxClient.createCredentialFn = func(_ context.Context, _ string, _ int, _ int, _ map[string]string) (int, error) {
				return 42, nil
			}
			awxClient.getTemplateCredsFn = func(_ context.Context, _ int) ([]int, error) {
				return nil, fmt.Errorf("AWX credentials returned 500: internal server error")
			}

			var launchedCredIDs []int
			awxClient.launchWithCredsFn = func(_ context.Context, _ int, _ map[string]interface{}, credIDs []int) (int, error) {
				launchedCredIDs = credIDs
				return 77, nil
			}

			opts := executor.CreateOptions{
				Dependencies: &models.WorkflowDependencies{
					Secrets: []models.ResourceDependency{{Name: "gitea-repo-creds"}},
				},
			}

			result, err := ansibleExec.Create(ctx, wfe, "kubernaut-workflows", opts)

			By("Verifying launch succeeded despite credential fetch failure")
			Expect(err).ToNot(HaveOccurred(),
				"Create must not fail when GetJobTemplateCredentials errors — degraded launch is acceptable")
			Expect(result.ResourceName).To(Equal("awx-job-77"))

			By("Verifying only ephemeral credential was sent (template creds could not be fetched)")
			Expect(launchedCredIDs).To(Equal([]int{42}),
				"when template cred fetch fails, launch with ephemeral only")
		})
	})
})

// =====================================================================
// #500: K8s credential injection for kubernetes.core playbooks
// =====================================================================
// Authority: BR-WE-015, #497, #500
// The WE Ansible executor injects the controller's in-cluster SA token
// as an AWX credential so kubernetes.core modules can authenticate.
// Ref: ansible/awx#5735, ansible/awx#7629
// =====================================================================

var _ = Describe("AnsibleExecutor K8s credential injection (#500, BR-WE-015)", func() {
	var (
		ctx         context.Context
		awxClient   *mockAWXClient
		fakeClient  client.Client
		ansibleExec *executor.AnsibleExecutor
	)

	newFakeClient := func(objs ...client.Object) client.Client {
		scheme := runtime.NewScheme()
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())
		return fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(objs...).
			WithStatusSubresource(&workflowexecutionv1alpha1.WorkflowExecution{}).
			Build()
	}

	// error is always nil here by design: this is the "credentials available" happy-path
	// mock. Its signature must match executor.AnsibleExecutor.InClusterCredentialsFn
	// (func() (*InClusterCredentials, error)); UT-WE-500-003 below assigns a sibling
	// func literal that returns a non-nil error to test the unavailable-credentials path.
	mockInClusterCreds := func() (*executor.InClusterCredentials, error) { //nolint:unparam // error must be non-nil-capable to match InClusterCredentialsFn signature; see UT-WE-500-003 sibling mock
		return &executor.InClusterCredentials{
			Host:   "https://10.0.0.1:6443",
			Token:  "fake-sa-token-for-testing",
			CACert: "-----BEGIN CERTIFICATE-----\nFAKE\n-----END CERTIFICATE-----",
		}, nil
	}

	BeforeEach(func() {
		ctx = context.Background()
		awxClient = &mockAWXClient{}
	})

	Context("Create injects K8s credential alongside dependency secrets", func() {
		It("UT-WE-500-001: should inject K8s credential when no dependency secrets exist", func() {
			fakeClient = newFakeClient()
			ansibleExec = executor.NewAnsibleExecutor(awxClient, fakeClient, nil, 1, ctrl.Log.WithName("test"))
			ansibleExec.InClusterCredentialsFn = mockInClusterCreds

			awxClient.findTemplateByNameFn = func(_ context.Context, _ string) (int, error) { return 10, nil }
			awxClient.findCredentialTypeByNameFn = func(_ context.Context, name string) (int, error) {
				if name == openshiftOrKubernetesApiBearerToken {
					return 5, nil
				}
				return 0, fmt.Errorf("not found")
			}

			var capturedCredName string
			var capturedInputs map[string]string
			awxClient.createCredentialFn = func(_ context.Context, name string, credTypeID, orgID int, inputs map[string]string) (int, error) {
				capturedCredName = name
				capturedInputs = inputs
				Expect(credTypeID).To(Equal(5))
				return 88, nil
			}

			var launchedCredIDs []int
			awxClient.launchWithCredsFn = func(_ context.Context, _ int, _ map[string]interface{}, credIDs []int) (int, error) {
				launchedCredIDs = credIDs
				return 77, nil
			}

			engineConfig, _ := json.Marshal(map[string]interface{}{
				"playbookPath":    "playbooks/scale-deployment.yml",
				"jobTemplateName": "kubernaut-scale-deployment",
			})
			wfe := newAnsibleWFE("we-k8s-cred-test", "kubernaut-system", engineConfig, nil)

			result, err := ansibleExec.Create(ctx, wfe, "kubernaut-workflows", executor.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(result.ResourceName).To(ContainSubstring("awx-job-"))

			By("Verifying K8s credential was created with controller SA token")
			Expect(capturedCredName).To(Equal("kubernaut-k8s-we-k8s-cred-test"))
			Expect(capturedInputs).To(HaveKeyWithValue("host", "https://10.0.0.1:6443"))
			Expect(capturedInputs).To(HaveKeyWithValue("bearer_token", "fake-sa-token-for-testing"))
			Expect(capturedInputs).To(HaveKey("ssl_ca_cert"))

			By("Verifying K8s credential ID is included in launch")
			Expect(launchedCredIDs).To(ContainElement(88))
		})

		It("UT-WE-500-002: should inject K8s credential alongside dependency secret credentials", func() {
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "gitea-repo-creds",
					Namespace: "kubernaut-workflows",
				},
				Data: map[string][]byte{
					"username": []byte("admin"),
					"password": []byte("secret123"),
				},
			}

			engineConfig, _ := json.Marshal(map[string]interface{}{
				"playbookPath":    "playbooks/gitops-update.yml",
				"jobTemplateName": "kubernaut-gitops-update",
			})
			wfe := newAnsibleWFE("we-k8s-plus-secrets", "kubernaut-system", engineConfig, nil)

			fakeClient = newFakeClient(secret, wfe)
			ansibleExec = executor.NewAnsibleExecutor(awxClient, fakeClient, nil, 1, ctrl.Log.WithName("test"))
			ansibleExec.InClusterCredentialsFn = mockInClusterCreds

			awxClient.findTemplateByNameFn = func(_ context.Context, _ string) (int, error) { return 10, nil }

			callCount := 0
			awxClient.findCredentialTypeByNameFn = func(_ context.Context, name string) (int, error) {
				if name == openshiftOrKubernetesApiBearerToken {
					return 5, nil
				}
				return 0, fmt.Errorf("not found")
			}
			awxClient.createCredentialTypeFn = func(_ context.Context, _ string, _ executor.CredentialTypeInputs, _ executor.CredentialTypeInjectors) (int, error) {
				return 15, nil
			}
			awxClient.createCredentialFn = func(_ context.Context, name string, credTypeID, _ int, _ map[string]string) (int, error) {
				callCount++
				if credTypeID == 5 {
					return 88, nil // K8s credential
				}
				return 42, nil // dependency secret credential
			}

			var launchedCredIDs []int
			awxClient.launchWithCredsFn = func(_ context.Context, _ int, _ map[string]interface{}, credIDs []int) (int, error) {
				launchedCredIDs = credIDs
				return 77, nil
			}

			opts := executor.CreateOptions{
				Dependencies: &models.WorkflowDependencies{
					Secrets: []models.ResourceDependency{{Name: "gitea-repo-creds"}},
				},
			}

			_, err := ansibleExec.Create(ctx, wfe, "kubernaut-workflows", opts)
			Expect(err).ToNot(HaveOccurred())

			By("Verifying both dependency secret cred and K8s cred are in launch")
			Expect(launchedCredIDs).To(ContainElement(42), "dependency secret credential")
			Expect(launchedCredIDs).To(ContainElement(88), "K8s credential")
			Expect(callCount).To(Equal(2), "should create 2 credentials: 1 dependency + 1 K8s")
		})

		It("UT-WE-500-003: should proceed without K8s credential when in-cluster creds unavailable", func() {
			fakeClient = newFakeClient()
			ansibleExec = executor.NewAnsibleExecutor(awxClient, fakeClient, nil, 1, ctrl.Log.WithName("test"))
			ansibleExec.InClusterCredentialsFn = func() (*executor.InClusterCredentials, error) {
				return nil, fmt.Errorf("in-cluster environment not detected: KUBERNETES_SERVICE_HOST or KUBERNETES_SERVICE_PORT not set")
			}

			launchCalled := false
			awxClient.findTemplateByNameFn = func(_ context.Context, _ string) (int, error) { return 10, nil }
			awxClient.launchFunc = func(_ context.Context, _ int, _ map[string]interface{}) (int, error) {
				launchCalled = true
				return 42, nil
			}

			engineConfig, _ := json.Marshal(map[string]interface{}{
				"playbookPath":    "playbooks/test.yml",
				"jobTemplateName": "test-template",
			})
			wfe := newAnsibleWFE("we-no-incluster", "kubernaut-system", engineConfig, nil)

			result, err := ansibleExec.Create(ctx, wfe, "kubernaut-workflows", executor.CreateOptions{})

			By("Verifying job still launches (degraded, without K8s cred)")
			Expect(err).ToNot(HaveOccurred())
			Expect(result.ResourceName).To(ContainSubstring("awx-job-"))
			Expect(launchCalled).To(BeTrue(), "should fall back to standard launch without credentials")
		})

		It("UT-WE-552-012: should create v2 custom type with kubeconfig injectors when all lookups fail", func() {
			fakeClient = newFakeClient()
			ansibleExec = executor.NewAnsibleExecutor(awxClient, fakeClient, nil, 1, ctrl.Log.WithName("test"))
			ansibleExec.InClusterCredentialsFn = mockInClusterCreds

			awxClient.findTemplateByNameFn = func(_ context.Context, _ string) (int, error) { return 10, nil }

			var createdTypeName string
			awxClient.findCredentialTypeByNameFn = func(_ context.Context, name string) (int, error) {
				return 0, fmt.Errorf("not found: %s", name)
			}
			awxClient.findCredentialTypeByKindFn = func(_ context.Context, kind string, managed bool) (int, error) {
				return 0, fmt.Errorf("not found by kind: %s", kind)
			}
			awxClient.createCredentialTypeFn = func(_ context.Context, name string, _ executor.CredentialTypeInputs, injectors executor.CredentialTypeInjectors) (int, error) {
				createdTypeName = name

				By("Verifying custom type has kubeconfig file injector (not env vars)")
				Expect(injectors.File).To(HaveKey("template.kubeconfig"))
				Expect(injectors.Env).To(HaveKeyWithValue("K8S_AUTH_KUBECONFIG", "{{tower.filename.kubeconfig}}"))
				Expect(injectors.Env).ToNot(HaveKey("K8S_AUTH_HOST"), "env-var injection replaced by kubeconfig")

				return 99, nil
			}
			awxClient.createCredentialFn = func(_ context.Context, _ string, credTypeID, _ int, _ map[string]string) (int, error) {
				Expect(credTypeID).To(Equal(99))
				return 88, nil
			}
			awxClient.launchWithCredsFn = func(_ context.Context, _ int, _ map[string]interface{}, _ []int) (int, error) {
				return 77, nil
			}

			engineConfig, _ := json.Marshal(map[string]interface{}{
				"playbookPath":    "playbooks/test.yml",
				"jobTemplateName": "test-template",
			})
			wfe := newAnsibleWFE("we-fallback-type", "kubernaut-system", engineConfig, nil)

			_, err := ansibleExec.Create(ctx, wfe, "kubernaut-workflows", executor.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(createdTypeName).To(Equal("kubernaut-k8s-bearer-token-v2"),
				"should create v2 custom type with kubeconfig injectors")
		})

		It("UT-WE-500-005: should reuse existing custom fallback type", func() {
			fakeClient = newFakeClient()
			ansibleExec = executor.NewAnsibleExecutor(awxClient, fakeClient, nil, 1, ctrl.Log.WithName("test"))
			ansibleExec.InClusterCredentialsFn = mockInClusterCreds

			awxClient.findTemplateByNameFn = func(_ context.Context, _ string) (int, error) { return 10, nil }
			awxClient.findCredentialTypeByNameFn = func(_ context.Context, name string) (int, error) {
				if name == openshiftOrKubernetesApiBearerToken {
					return 0, fmt.Errorf("not found")
				}
				if name == "kubernaut-k8s-bearer-token" {
					return 99, nil // Already exists
				}
				return 0, fmt.Errorf("not found")
			}
			awxClient.findCredentialTypeByKindFn = func(_ context.Context, _ string, _ bool) (int, error) {
				return 0, fmt.Errorf("not found by kind")
			}

			createTypeCalled := false
			awxClient.createCredentialTypeFn = func(_ context.Context, _ string, _ executor.CredentialTypeInputs, _ executor.CredentialTypeInjectors) (int, error) {
				createTypeCalled = true
				return 0, fmt.Errorf("should not be called")
			}
			awxClient.createCredentialFn = func(_ context.Context, _ string, credTypeID, _ int, _ map[string]string) (int, error) {
				Expect(credTypeID).To(Equal(99))
				return 88, nil
			}
			awxClient.launchWithCredsFn = func(_ context.Context, _ int, _ map[string]interface{}, _ []int) (int, error) {
				return 77, nil
			}

			engineConfig, _ := json.Marshal(map[string]interface{}{
				"playbookPath":    "playbooks/test.yml",
				"jobTemplateName": "test-template",
			})
			wfe := newAnsibleWFE("we-reuse-fallback", "kubernaut-system", engineConfig, nil)

			_, err := ansibleExec.Create(ctx, wfe, "kubernaut-workflows", executor.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(createTypeCalled).To(BeFalse(), "should not create type when fallback already exists")
		})

		It("UT-WE-500-006: K8s credential should be cleaned up with other ephemeral credentials", func() {
			fakeClient = newFakeClient()
			ansibleExec = executor.NewAnsibleExecutor(awxClient, fakeClient, nil, 1, ctrl.Log.WithName("test"))

			var deletedCredIDs []int
			awxClient.deleteCredentialFn = func(_ context.Context, credID int) error {
				deletedCredIDs = append(deletedCredIDs, credID)
				return nil
			}
			awxClient.cancelFunc = func(_ context.Context, _ int) error { return nil }

			wfe := &workflowexecutionv1alpha1.WorkflowExecution{
				ObjectMeta: metav1.ObjectMeta{Name: "cleanup-k8s-cred", Namespace: "default"},
				Status: workflowexecutionv1alpha1.WorkflowExecutionStatus{
					EphemeralCredentialIDs: []int{42, 88}, // 42=dependency, 88=K8s
					ExecutionRef:           &corev1.LocalObjectReference{Name: "awx-job-99"},
				},
			}

			err := ansibleExec.Cleanup(ctx, wfe, "default")
			Expect(err).ToNot(HaveOccurred())
			Expect(deletedCredIDs).To(ConsistOf(42, 88),
				"both dependency and K8s ephemeral credentials should be deleted")
		})
	})

	// =====================================================================
	// #552: Kubeconfig injection fix for AWX/AAP credential type resolution
	// =====================================================================
	// Authority: BR-WE-015, BR-WE-017, #552
	// Replaces env-var injection with kubeconfig-file injection and adds
	// kind-based fallback for built-in K8s credential type discovery.
	// =====================================================================

	Context("Issue #552: Credential type resolution strategies", func() {
		It("UT-WE-552-004: should resolve built-in type by name on first attempt", func() {
			fakeClient = newFakeClient()
			ansibleExec = executor.NewAnsibleExecutor(awxClient, fakeClient, nil, 1, ctrl.Log.WithName("test"))
			ansibleExec.InClusterCredentialsFn = mockInClusterCreds

			awxClient.findTemplateByNameFn = func(_ context.Context, _ string) (int, error) { return 10, nil }
			awxClient.findCredentialTypeByNameFn = func(_ context.Context, name string) (int, error) {
				if name == openshiftOrKubernetesApiBearerToken {
					return 5, nil
				}
				return 0, fmt.Errorf("not found")
			}

			kindCalled := false
			awxClient.findCredentialTypeByKindFn = func(_ context.Context, _ string, _ bool) (int, error) {
				kindCalled = true
				return 0, fmt.Errorf("should not be called")
			}
			createTypeCalled := false
			awxClient.createCredentialTypeFn = func(_ context.Context, _ string, _ executor.CredentialTypeInputs, _ executor.CredentialTypeInjectors) (int, error) {
				createTypeCalled = true
				return 0, fmt.Errorf("should not be called")
			}
			awxClient.createCredentialFn = func(_ context.Context, _ string, credTypeID, _ int, _ map[string]string) (int, error) {
				Expect(credTypeID).To(Equal(5))
				return 88, nil
			}
			awxClient.launchWithCredsFn = func(_ context.Context, _ int, _ map[string]interface{}, _ []int) (int, error) {
				return 77, nil
			}

			engineConfig, _ := json.Marshal(map[string]interface{}{
				"playbookPath":    "playbooks/test.yml",
				"jobTemplateName": "test-template",
			})
			wfe := newAnsibleWFE("we-builtin-name", "kubernaut-system", engineConfig, nil)

			_, err := ansibleExec.Create(ctx, wfe, "kubernaut-workflows", executor.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(kindCalled).To(BeFalse(), "FindCredentialTypeByKind should not be called when built-in found by name")
			Expect(createTypeCalled).To(BeFalse(), "CreateCredentialType should not be called when built-in found by name")
		})

		It("UT-WE-552-005: should fall back to kind-based lookup when name lookups fail", func() {
			fakeClient = newFakeClient()
			ansibleExec = executor.NewAnsibleExecutor(awxClient, fakeClient, nil, 1, ctrl.Log.WithName("test"))
			ansibleExec.InClusterCredentialsFn = mockInClusterCreds

			awxClient.findTemplateByNameFn = func(_ context.Context, _ string) (int, error) { return 10, nil }
			awxClient.findCredentialTypeByNameFn = func(_ context.Context, name string) (int, error) {
				if name == openshiftOrKubernetesApiBearerToken {
					return 0, fmt.Errorf("not found")
				}
				return 0, fmt.Errorf("not found")
			}
			awxClient.findCredentialTypeByKindFn = func(_ context.Context, kind string, managed bool) (int, error) {
				Expect(kind).To(Equal("kubernetes"))
				Expect(managed).To(BeTrue())
				return 7, nil
			}
			createTypeCalled := false
			awxClient.createCredentialTypeFn = func(_ context.Context, _ string, _ executor.CredentialTypeInputs, _ executor.CredentialTypeInjectors) (int, error) {
				createTypeCalled = true
				return 0, fmt.Errorf("should not be called")
			}
			awxClient.createCredentialFn = func(_ context.Context, _ string, credTypeID, _ int, _ map[string]string) (int, error) {
				Expect(credTypeID).To(Equal(7))
				return 88, nil
			}
			awxClient.launchWithCredsFn = func(_ context.Context, _ int, _ map[string]interface{}, _ []int) (int, error) {
				return 77, nil
			}

			engineConfig, _ := json.Marshal(map[string]interface{}{
				"playbookPath":    "playbooks/test.yml",
				"jobTemplateName": "test-template",
			})
			wfe := newAnsibleWFE("we-kind-fallback", "kubernaut-system", engineConfig, nil)

			_, err := ansibleExec.Create(ctx, wfe, "kubernaut-workflows", executor.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(createTypeCalled).To(BeFalse(), "CreateCredentialType should not be called when found by kind")
		})

		It("UT-WE-552-006: should create v2 custom type when all lookups fail", func() {
			fakeClient = newFakeClient()
			ansibleExec = executor.NewAnsibleExecutor(awxClient, fakeClient, nil, 1, ctrl.Log.WithName("test"))
			ansibleExec.InClusterCredentialsFn = mockInClusterCreds

			awxClient.findTemplateByNameFn = func(_ context.Context, _ string) (int, error) { return 10, nil }
			awxClient.findCredentialTypeByNameFn = func(_ context.Context, _ string) (int, error) {
				return 0, fmt.Errorf("not found")
			}
			awxClient.findCredentialTypeByKindFn = func(_ context.Context, _ string, _ bool) (int, error) {
				return 0, fmt.Errorf("not found")
			}

			var createdTypeName string
			awxClient.createCredentialTypeFn = func(_ context.Context, name string, _ executor.CredentialTypeInputs, _ executor.CredentialTypeInjectors) (int, error) {
				createdTypeName = name
				return 99, nil
			}
			awxClient.createCredentialFn = func(_ context.Context, _ string, credTypeID, _ int, _ map[string]string) (int, error) {
				Expect(credTypeID).To(Equal(99))
				return 88, nil
			}
			awxClient.launchWithCredsFn = func(_ context.Context, _ int, _ map[string]interface{}, _ []int) (int, error) {
				return 77, nil
			}

			engineConfig, _ := json.Marshal(map[string]interface{}{
				"playbookPath":    "playbooks/test.yml",
				"jobTemplateName": "test-template",
			})
			wfe := newAnsibleWFE("we-create-v2", "kubernaut-system", engineConfig, nil)

			_, err := ansibleExec.Create(ctx, wfe, "kubernaut-workflows", executor.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(createdTypeName).To(Equal("kubernaut-k8s-bearer-token-v2"),
				"should create v2 custom type when all lookups fail")
		})

		It("UT-WE-552-007: should reuse existing v1 custom type before creating v2", func() {
			fakeClient = newFakeClient()
			ansibleExec = executor.NewAnsibleExecutor(awxClient, fakeClient, nil, 1, ctrl.Log.WithName("test"))
			ansibleExec.InClusterCredentialsFn = mockInClusterCreds

			awxClient.findTemplateByNameFn = func(_ context.Context, _ string) (int, error) { return 10, nil }
			awxClient.findCredentialTypeByNameFn = func(_ context.Context, name string) (int, error) {
				if name == openshiftOrKubernetesApiBearerToken {
					return 0, fmt.Errorf("not found")
				}
				if name == "kubernaut-k8s-bearer-token" {
					return 99, nil
				}
				return 0, fmt.Errorf("not found")
			}
			awxClient.findCredentialTypeByKindFn = func(_ context.Context, _ string, _ bool) (int, error) {
				return 0, fmt.Errorf("not found")
			}

			createTypeCalled := false
			awxClient.createCredentialTypeFn = func(_ context.Context, _ string, _ executor.CredentialTypeInputs, _ executor.CredentialTypeInjectors) (int, error) {
				createTypeCalled = true
				return 0, fmt.Errorf("should not be called")
			}
			awxClient.createCredentialFn = func(_ context.Context, _ string, credTypeID, _ int, _ map[string]string) (int, error) {
				Expect(credTypeID).To(Equal(99))
				return 88, nil
			}
			awxClient.launchWithCredsFn = func(_ context.Context, _ int, _ map[string]interface{}, _ []int) (int, error) {
				return 77, nil
			}

			engineConfig, _ := json.Marshal(map[string]interface{}{
				"playbookPath":    "playbooks/test.yml",
				"jobTemplateName": "test-template",
			})
			wfe := newAnsibleWFE("we-reuse-v1", "kubernaut-system", engineConfig, nil)

			_, err := ansibleExec.Create(ctx, wfe, "kubernaut-workflows", executor.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(createTypeCalled).To(BeFalse(), "should reuse v1 type, not create v2")
		})
	})

	Context("Issue #552: Kubeconfig injector structure", func() {
		It("UT-WE-552-001: should use file-based kubeconfig injector, not env vars", func() {
			fakeClient = newFakeClient()
			ansibleExec = executor.NewAnsibleExecutor(awxClient, fakeClient, nil, 1, ctrl.Log.WithName("test"))
			ansibleExec.InClusterCredentialsFn = mockInClusterCreds

			awxClient.findTemplateByNameFn = func(_ context.Context, _ string) (int, error) { return 10, nil }
			awxClient.findCredentialTypeByNameFn = func(_ context.Context, _ string) (int, error) {
				return 0, fmt.Errorf("not found")
			}
			awxClient.findCredentialTypeByKindFn = func(_ context.Context, _ string, _ bool) (int, error) {
				return 0, fmt.Errorf("not found")
			}
			awxClient.createCredentialTypeFn = func(_ context.Context, _ string, _ executor.CredentialTypeInputs, injectors executor.CredentialTypeInjectors) (int, error) {
				By("Verifying file injector contains kubeconfig template")
				Expect(injectors.File).To(HaveKey("template.kubeconfig"))

				By("Verifying env injector points to kubeconfig file, no K8S_AUTH_HOST")
				Expect(injectors.Env).To(HaveKeyWithValue("K8S_AUTH_KUBECONFIG", "{{tower.filename.kubeconfig}}"))
				Expect(injectors.Env).ToNot(HaveKey("K8S_AUTH_HOST"))

				return 99, nil
			}
			awxClient.createCredentialFn = func(_ context.Context, _ string, _, _ int, _ map[string]string) (int, error) {
				return 88, nil
			}
			awxClient.launchWithCredsFn = func(_ context.Context, _ int, _ map[string]interface{}, _ []int) (int, error) {
				return 77, nil
			}

			engineConfig, _ := json.Marshal(map[string]interface{}{
				"playbookPath":    "playbooks/test.yml",
				"jobTemplateName": "test-template",
			})
			wfe := newAnsibleWFE("we-kubeconfig-injector", "kubernaut-system", engineConfig, nil)

			_, err := ansibleExec.Create(ctx, wfe, "kubernaut-workflows", executor.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
		})

		It("UT-WE-552-002: kubeconfig template should contain required fields", func() {
			fakeClient = newFakeClient()
			ansibleExec = executor.NewAnsibleExecutor(awxClient, fakeClient, nil, 1, ctrl.Log.WithName("test"))
			ansibleExec.InClusterCredentialsFn = mockInClusterCreds

			awxClient.findTemplateByNameFn = func(_ context.Context, _ string) (int, error) { return 10, nil }
			awxClient.findCredentialTypeByNameFn = func(_ context.Context, _ string) (int, error) {
				return 0, fmt.Errorf("not found")
			}
			awxClient.findCredentialTypeByKindFn = func(_ context.Context, _ string, _ bool) (int, error) {
				return 0, fmt.Errorf("not found")
			}
			awxClient.createCredentialTypeFn = func(_ context.Context, _ string, _ executor.CredentialTypeInputs, injectors executor.CredentialTypeInjectors) (int, error) {
				kubeconfigTmpl := injectors.File["template.kubeconfig"]

				By("Verifying kubeconfig template contains Jinja2 placeholders")
				Expect(kubeconfigTmpl).To(ContainSubstring("{{host}}"))
				Expect(kubeconfigTmpl).To(ContainSubstring("{{bearer_token}}"))
				Expect(kubeconfigTmpl).To(ContainSubstring("certificate-authority-data"))

				return 99, nil
			}
			awxClient.createCredentialFn = func(_ context.Context, _ string, _, _ int, _ map[string]string) (int, error) {
				return 88, nil
			}
			awxClient.launchWithCredsFn = func(_ context.Context, _ int, _ map[string]interface{}, _ []int) (int, error) {
				return 77, nil
			}

			engineConfig, _ := json.Marshal(map[string]interface{}{
				"playbookPath":    "playbooks/test.yml",
				"jobTemplateName": "test-template",
			})
			wfe := newAnsibleWFE("we-kubeconfig-template", "kubernaut-system", engineConfig, nil)

			_, err := ansibleExec.Create(ctx, wfe, "kubernaut-workflows", executor.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
		})

		It("UT-WE-552-003: K8S_AUTH_KUBECONFIG env var should reference tower filename", func() {
			fakeClient = newFakeClient()
			ansibleExec = executor.NewAnsibleExecutor(awxClient, fakeClient, nil, 1, ctrl.Log.WithName("test"))
			ansibleExec.InClusterCredentialsFn = mockInClusterCreds

			awxClient.findTemplateByNameFn = func(_ context.Context, _ string) (int, error) { return 10, nil }
			awxClient.findCredentialTypeByNameFn = func(_ context.Context, _ string) (int, error) {
				return 0, fmt.Errorf("not found")
			}
			awxClient.findCredentialTypeByKindFn = func(_ context.Context, _ string, _ bool) (int, error) {
				return 0, fmt.Errorf("not found")
			}
			awxClient.createCredentialTypeFn = func(_ context.Context, _ string, _ executor.CredentialTypeInputs, injectors executor.CredentialTypeInjectors) (int, error) {
				Expect(injectors.Env["K8S_AUTH_KUBECONFIG"]).To(Equal("{{tower.filename.kubeconfig}}"))
				return 99, nil
			}
			awxClient.createCredentialFn = func(_ context.Context, _ string, _, _ int, _ map[string]string) (int, error) {
				return 88, nil
			}
			awxClient.launchWithCredsFn = func(_ context.Context, _ int, _ map[string]interface{}, _ []int) (int, error) {
				return 77, nil
			}

			engineConfig, _ := json.Marshal(map[string]interface{}{
				"playbookPath":    "playbooks/test.yml",
				"jobTemplateName": "test-template",
			})
			wfe := newAnsibleWFE("we-kubeconfig-env", "kubernaut-system", engineConfig, nil)

			_, err := ansibleExec.Create(ctx, wfe, "kubernaut-workflows", executor.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
		})
	})

	Context("Issue #552: Empty CA cert handling", func() {
		mockInClusterCredsEmptyCA := func() (*executor.InClusterCredentials, error) {
			return &executor.InClusterCredentials{
				Host:   "https://10.0.0.1:6443",
				Token:  "fake-sa-token-for-testing",
				CACert: "",
			}, nil
		}

		It("UT-WE-552-008: empty CA should produce insecure-skip-tls-verify in kubeconfig", func() {
			fakeClient = newFakeClient()
			ansibleExec = executor.NewAnsibleExecutor(awxClient, fakeClient, nil, 1, ctrl.Log.WithName("test"))
			ansibleExec.InClusterCredentialsFn = mockInClusterCredsEmptyCA

			awxClient.findTemplateByNameFn = func(_ context.Context, _ string) (int, error) { return 10, nil }
			awxClient.findCredentialTypeByNameFn = func(_ context.Context, _ string) (int, error) {
				return 0, fmt.Errorf("not found")
			}
			awxClient.findCredentialTypeByKindFn = func(_ context.Context, _ string, _ bool) (int, error) {
				return 0, fmt.Errorf("not found")
			}
			awxClient.createCredentialTypeFn = func(_ context.Context, _ string, _ executor.CredentialTypeInputs, injectors executor.CredentialTypeInjectors) (int, error) {
				kubeconfigTmpl := injectors.File["template.kubeconfig"]

				By("Kubeconfig template should handle missing CA via Jinja2 conditional")
				Expect(kubeconfigTmpl).To(ContainSubstring("insecure-skip-tls-verify"))

				return 99, nil
			}
			awxClient.createCredentialFn = func(_ context.Context, _ string, _, _ int, _ map[string]string) (int, error) {
				return 88, nil
			}
			awxClient.launchWithCredsFn = func(_ context.Context, _ int, _ map[string]interface{}, _ []int) (int, error) {
				return 77, nil
			}

			engineConfig, _ := json.Marshal(map[string]interface{}{
				"playbookPath":    "playbooks/test.yml",
				"jobTemplateName": "test-template",
			})
			wfe := newAnsibleWFE("we-empty-ca-kubeconfig", "kubernaut-system", engineConfig, nil)

			_, err := ansibleExec.Create(ctx, wfe, "kubernaut-workflows", executor.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
		})

		It("UT-WE-552-009: empty CA should omit ssl_ca_cert from credential inputs", func() {
			fakeClient = newFakeClient()
			ansibleExec = executor.NewAnsibleExecutor(awxClient, fakeClient, nil, 1, ctrl.Log.WithName("test"))
			ansibleExec.InClusterCredentialsFn = mockInClusterCredsEmptyCA

			awxClient.findTemplateByNameFn = func(_ context.Context, _ string) (int, error) { return 10, nil }
			awxClient.findCredentialTypeByNameFn = func(_ context.Context, name string) (int, error) {
				if name == openshiftOrKubernetesApiBearerToken {
					return 5, nil
				}
				return 0, fmt.Errorf("not found")
			}

			var capturedInputs map[string]string
			awxClient.createCredentialFn = func(_ context.Context, _ string, _, _ int, inputs map[string]string) (int, error) {
				capturedInputs = inputs
				return 88, nil
			}
			awxClient.launchWithCredsFn = func(_ context.Context, _ int, _ map[string]interface{}, _ []int) (int, error) {
				return 77, nil
			}

			engineConfig, _ := json.Marshal(map[string]interface{}{
				"playbookPath":    "playbooks/test.yml",
				"jobTemplateName": "test-template",
			})
			wfe := newAnsibleWFE("we-empty-ca-inputs", "kubernaut-system", engineConfig, nil)

			_, err := ansibleExec.Create(ctx, wfe, "kubernaut-workflows", executor.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			Expect(capturedInputs).To(HaveKeyWithValue("host", "https://10.0.0.1:6443"))
			Expect(capturedInputs).To(HaveKeyWithValue("bearer_token", "fake-sa-token-for-testing"))
			Expect(capturedInputs).ToNot(HaveKey("ssl_ca_cert"), "empty CA cert should not be included in inputs")
		})

		It("UT-WE-552-010: non-empty CA should include ssl_ca_cert in credential inputs", func() {
			fakeClient = newFakeClient()
			ansibleExec = executor.NewAnsibleExecutor(awxClient, fakeClient, nil, 1, ctrl.Log.WithName("test"))
			ansibleExec.InClusterCredentialsFn = mockInClusterCreds // has valid CA cert

			awxClient.findTemplateByNameFn = func(_ context.Context, _ string) (int, error) { return 10, nil }
			awxClient.findCredentialTypeByNameFn = func(_ context.Context, name string) (int, error) {
				if name == openshiftOrKubernetesApiBearerToken {
					return 5, nil
				}
				return 0, fmt.Errorf("not found")
			}

			var capturedInputs map[string]string
			awxClient.createCredentialFn = func(_ context.Context, _ string, _, _ int, inputs map[string]string) (int, error) {
				capturedInputs = inputs
				return 88, nil
			}
			awxClient.launchWithCredsFn = func(_ context.Context, _ int, _ map[string]interface{}, _ []int) (int, error) {
				return 77, nil
			}

			engineConfig, _ := json.Marshal(map[string]interface{}{
				"playbookPath":    "playbooks/test.yml",
				"jobTemplateName": "test-template",
			})
			wfe := newAnsibleWFE("we-valid-ca-inputs", "kubernaut-system", engineConfig, nil)

			_, err := ansibleExec.Create(ctx, wfe, "kubernaut-workflows", executor.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			Expect(capturedInputs).To(HaveKeyWithValue("host", "https://10.0.0.1:6443"))
			Expect(capturedInputs).To(HaveKeyWithValue("bearer_token", "fake-sa-token-for-testing"))
			Expect(capturedInputs).To(HaveKey("ssl_ca_cert"), "valid CA cert should be included in inputs")
			Expect(capturedInputs["ssl_ca_cert"]).To(ContainSubstring("BEGIN CERTIFICATE"))
		})

		It("UT-WE-552-011: full happy path with valid creds and built-in type", func() {
			fakeClient = newFakeClient()
			ansibleExec = executor.NewAnsibleExecutor(awxClient, fakeClient, nil, 1, ctrl.Log.WithName("test"))
			ansibleExec.InClusterCredentialsFn = mockInClusterCreds

			awxClient.findTemplateByNameFn = func(_ context.Context, _ string) (int, error) { return 10, nil }
			awxClient.findCredentialTypeByNameFn = func(_ context.Context, name string) (int, error) {
				if name == openshiftOrKubernetesApiBearerToken {
					return 5, nil
				}
				return 0, fmt.Errorf("not found")
			}

			var capturedInputs map[string]string
			var capturedCredTypeID int
			awxClient.createCredentialFn = func(_ context.Context, _ string, credTypeID, _ int, inputs map[string]string) (int, error) {
				capturedInputs = inputs
				capturedCredTypeID = credTypeID
				return 88, nil
			}

			var launchedCredIDs []int
			awxClient.launchWithCredsFn = func(_ context.Context, _ int, _ map[string]interface{}, credIDs []int) (int, error) {
				launchedCredIDs = credIDs
				return 77, nil
			}

			engineConfig, _ := json.Marshal(map[string]interface{}{
				"playbookPath":    "playbooks/test.yml",
				"jobTemplateName": "test-template",
			})
			wfe := newAnsibleWFE("we-happy-path", "kubernaut-system", engineConfig, nil)

			result, err := ansibleExec.Create(ctx, wfe, "kubernaut-workflows", executor.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			Expect(result.ResourceName).To(ContainSubstring("awx-job-"))

			By("Verifying built-in type ID was used")
			Expect(capturedCredTypeID).To(Equal(5))

			By("Verifying credential inputs include host, token, and CA cert")
			Expect(capturedInputs).To(HaveKeyWithValue("host", "https://10.0.0.1:6443"))
			Expect(capturedInputs).To(HaveKeyWithValue("bearer_token", "fake-sa-token-for-testing"))
			Expect(capturedInputs).To(HaveKey("ssl_ca_cert"))

			By("Verifying K8s credential was attached to launch")
			Expect(launchedCredIDs).To(ContainElement(88))
		})
	})
})

// ========================================
// #243: Ansible Executor Parameter Filtering
// ========================================

var _ = Describe("Ansible Executor Parameter Filtering (#243)", func() {
	var (
		ansibleExec *executor.AnsibleExecutor
		awxClient   *mockAWXClient
		fakeClient  client.Client
		ctx         context.Context
	)

	BeforeEach(func() {
		ctx = context.Background()
		awxClient = &mockAWXClient{}
	})

	It("UT-WE-2390-003: should strip undeclared params from AWX extra_vars when DeclaredParameterNames is set", func() {
		var capturedExtraVars map[string]interface{}
		awxClient.launchWithCredsFn = func(_ context.Context, _ int, extraVars map[string]interface{}, _ []int) (int, error) {
			capturedExtraVars = extraVars
			return 42, nil
		}

		engineConfig, _ := json.Marshal(map[string]interface{}{
			"playbookPath":    "playbooks/restart.yml",
			"jobTemplateName": "restart-pod",
		})

		wfe := newAnsibleWFE("we-filter-test", "default", engineConfig, map[string]string{
			"NAMESPACE":    "default",
			"REPLICAS":     "3",
			"HALLUCINATED": "should-be-stripped",
		})

		scheme := runtime.NewScheme()
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())
		fakeClient = fake.NewClientBuilder().WithScheme(scheme).WithObjects(wfe).Build()

		ansibleExec = executor.NewAnsibleExecutor(awxClient, fakeClient, nil, 1, ctrl.Log.WithName("test"))
		ansibleExec.InClusterCredentialsFn = func() (*executor.InClusterCredentials, error) {
			return &executor.InClusterCredentials{Host: "https://localhost:6443", Token: "test-token", CACert: "test-ca"}, nil
		}

		opts := executor.CreateOptions{
			DeclaredParameterNames: map[string]bool{
				"NAMESPACE": true,
				"REPLICAS":  true,
			},
		}

		_, err := ansibleExec.Create(ctx, wfe, "kubernaut-workflows", opts)
		Expect(err).ToNot(HaveOccurred())

		Expect(capturedExtraVars).To(HaveKeyWithValue("NAMESPACE", "default"))
		Expect(capturedExtraVars).To(HaveKey("REPLICAS"))
		Expect(capturedExtraVars["REPLICAS"]).To(BeEquivalentTo(3),
			"REPLICAS value should be preserved (BuildExtraVars coerces numeric strings)")
		Expect(capturedExtraVars).NotTo(HaveKey("HALLUCINATED"),
			"Undeclared param HALLUCINATED should be stripped from AWX extra_vars")
	})

	It("UT-WE-243-041: should pass all params through when DeclaredParameterNames is nil (no schema, backward compat)", func() {
		var capturedExtraVars map[string]interface{}
		awxClient.launchWithCredsFn = func(_ context.Context, _ int, extraVars map[string]interface{}, _ []int) (int, error) {
			capturedExtraVars = extraVars
			return 42, nil
		}

		engineConfig, _ := json.Marshal(map[string]interface{}{
			"playbookPath":    "playbooks/restart.yml",
			"jobTemplateName": "restart-pod",
		})

		wfe := newAnsibleWFE("we-compat-test", "default", engineConfig, map[string]string{
			"NAMESPACE": "default",
			"CUSTOM":    "user-value",
		})

		scheme := runtime.NewScheme()
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())
		fakeClient = fake.NewClientBuilder().WithScheme(scheme).WithObjects(wfe).Build()

		ansibleExec = executor.NewAnsibleExecutor(awxClient, fakeClient, nil, 1, ctrl.Log.WithName("test"))
		ansibleExec.InClusterCredentialsFn = func() (*executor.InClusterCredentials, error) {
			return &executor.InClusterCredentials{Host: "https://localhost:6443", Token: "test-token", CACert: "test-ca"}, nil
		}

		opts := executor.CreateOptions{
			DeclaredParameterNames: nil,
		}

		_, err := ansibleExec.Create(ctx, wfe, "kubernaut-workflows", opts)
		Expect(err).ToNot(HaveOccurred())

		Expect(capturedExtraVars).To(HaveKeyWithValue("NAMESPACE", "default"))
		Expect(capturedExtraVars).To(HaveKeyWithValue("CUSTOM", "user-value"),
			"All params should pass through when no schema exists (backward compat)")
	})

	It("UT-WE-243-042: system params WFE_NAME/WFE_NAMESPACE/RR_NAME/RR_NAMESPACE must overwrite user-supplied values after filtering (F7)", func() {
		var capturedExtraVars map[string]interface{}
		awxClient.launchWithCredsFn = func(_ context.Context, _ int, extraVars map[string]interface{}, _ []int) (int, error) {
			capturedExtraVars = extraVars
			return 42, nil
		}

		engineConfig, _ := json.Marshal(map[string]interface{}{
			"playbookPath":    "playbooks/restart.yml",
			"jobTemplateName": "restart-pod",
		})

		wfe := newAnsibleWFE("real-wfe-name", "prod-ns", engineConfig, map[string]string{
			"NAMESPACE":     "default",
			"WFE_NAME":      "spoofed-wfe",
			"WFE_NAMESPACE": "spoofed-ns",
			"RR_NAME":       "spoofed-rr",
			"RR_NAMESPACE":  "spoofed-rr-ns",
		})

		scheme := runtime.NewScheme()
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		Expect(workflowexecutionv1alpha1.AddToScheme(scheme)).To(Succeed())
		fakeClient = fake.NewClientBuilder().WithScheme(scheme).WithObjects(wfe).Build()

		ansibleExec = executor.NewAnsibleExecutor(awxClient, fakeClient, nil, 1, ctrl.Log.WithName("test"))
		ansibleExec.InClusterCredentialsFn = func() (*executor.InClusterCredentials, error) {
			return &executor.InClusterCredentials{Host: "https://localhost:6443", Token: "test-token", CACert: "test-ca"}, nil
		}

		opts := executor.CreateOptions{
			DeclaredParameterNames: map[string]bool{
				"NAMESPACE":     true,
				"WFE_NAME":      true,
				"WFE_NAMESPACE": true,
				"RR_NAME":       true,
				"RR_NAMESPACE":  true,
			},
		}

		_, err := ansibleExec.Create(ctx, wfe, "kubernaut-workflows", opts)
		Expect(err).ToNot(HaveOccurred())

		Expect(capturedExtraVars).To(HaveKeyWithValue("WFE_NAME", "real-wfe-name"),
			"System-injected WFE_NAME must overwrite user-supplied spoofed value")
		Expect(capturedExtraVars).To(HaveKeyWithValue("WFE_NAMESPACE", "prod-ns"),
			"System-injected WFE_NAMESPACE must overwrite user-supplied spoofed value")
		Expect(capturedExtraVars).To(HaveKeyWithValue("RR_NAME", "rr-real-wfe-name"),
			"System-injected RR_NAME must overwrite user-supplied spoofed value")
		Expect(capturedExtraVars).To(HaveKeyWithValue("RR_NAMESPACE", "prod-ns"),
			"System-injected RR_NAMESPACE must overwrite user-supplied spoofed value")
	})
})
