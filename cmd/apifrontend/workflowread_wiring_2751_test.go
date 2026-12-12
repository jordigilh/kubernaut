package main

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/go-logr/logr"
	atv1alpha1 "github.com/jordigilh/kubernaut/api/actiontype/v1alpha1"
	remediationworkflowv1 "github.com/jordigilh/kubernaut/api/remediationworkflow/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/config"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func catalogScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	Expect(remediationworkflowv1.AddToScheme(scheme)).To(Succeed())
	Expect(atv1alpha1.AddToScheme(scheme)).To(Succeed())
	return scheme
}

func catalogConfig(namespace string) *config.Config {
	cfg := &config.Config{}
	cfg.Session.Namespace = namespace
	return cfg
}

func catalogWorkflow(namespace, name, id string) *remediationworkflowv1.RemediationWorkflow {
	return &remediationworkflowv1.RemediationWorkflow{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec:       remediationworkflowv1.RemediationWorkflowSpec{Version: "1.0.0", ActionType: "RestartPod"},
		Status:     remediationworkflowv1.RemediationWorkflowStatus{WorkflowID: id, CatalogStatus: "Active"},
	}
}

func catalogActionType(namespace, name string) *atv1alpha1.ActionType {
	return &atv1alpha1.ActionType{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec:       atv1alpha1.ActionTypeSpec{Name: name},
	}
}

var _ = Describe("BR-WORKFLOW-006: workflow-catalog dependency wiring (#2751)", func() {
	It("IT-AF-2751-WIRING-001 [BR-WORKFLOW-006]: builds the catalog source from the bounded typed client", func() {
		client := crfake.NewClientBuilder().WithScheme(catalogScheme()).Build()
		deps := &backendDeps{k8sPolicyClient: client}

		buildWorkflowReadDeps(catalogConfig("kubernaut-system"), deps, logr.Discard())

		Expect(deps.WorkflowCatalogSource).NotTo(BeNil(), "the Console catalog routes must have a production source")
		workflows, err := deps.WorkflowCatalogSource.ListWorkflows(context.Background())
		Expect(err).NotTo(HaveOccurred())
		Expect(workflows).To(BeEmpty())
		actionTypes, err := deps.WorkflowCatalogSource.ListActionTypes(context.Background())
		Expect(err).NotTo(HaveOccurred())
		Expect(actionTypes).To(BeEmpty())
	})

	It("IT-AF-2751-WIRING-002 [BR-WORKFLOW-006]: fails closed (nil source) when the bounded typed client is unavailable", func() {
		deps := &backendDeps{}
		buildWorkflowReadDeps(catalogConfig("kubernaut-system"), deps, logr.Discard())
		Expect(deps.WorkflowCatalogSource).To(BeNil(), "no fallback reader may widen the catalog read")
	})

	It("IT-AF-2751-WIRING-003 [BR-WORKFLOW-007]: the production typed scheme recognizes ActionType for catalog reads", func() {
		scheme := buildK8sTypedScheme()
		for _, kind := range []string{"ActionType", "ActionTypeList"} {
			gvk := atv1alpha1.GroupVersion.WithKind(kind)
			Expect(scheme.Recognizes(gvk)).To(BeTrue(), "production APIFrontend scheme does not recognize %s", gvk)
		}
	})
})

var _ = Describe("BR-WORKFLOW-006: namespace-scoped catalog wiring (#2827)", func() {
	It("IT-AF-2827-WIRING-001 [BR-WORKFLOW-006, AC-6, AC-4]: the production source lists only the controller namespace", func() {
		// The operator grants AF only a namespace-scoped Role in the
		// controller namespace (kubernaut-operator ISSUE-610 posture). The
		// wired source must therefore read only from that namespace: a
		// workflow recorded in any other namespace is invisible to the
		// Console catalog instead of failing the whole read with a
		// cluster-scope RBAC denial.
		client := crfake.NewClientBuilder().
			WithScheme(catalogScheme()).
			WithObjects(
				catalogWorkflow("kubernaut-system", "restart-pod", "id-hub"),
				catalogWorkflow("tenant-a", "foreign", "id-foreign"),
				catalogActionType("kubernaut-system", "RestartPod"),
				catalogActionType("tenant-a", "TenantAction"),
			).
			Build()
		deps := &backendDeps{k8sPolicyClient: client}

		buildWorkflowReadDeps(catalogConfig("kubernaut-system"), deps, logr.Discard())

		Expect(deps.WorkflowCatalogSource).NotTo(BeNil())
		workflows, err := deps.WorkflowCatalogSource.ListWorkflows(context.Background())
		Expect(err).NotTo(HaveOccurred(), "the read must succeed under the operator's namespaced RBAC grants")
		Expect(workflows).To(HaveLen(1))
		Expect(workflows[0].Status.WorkflowID).To(Equal("id-hub"))
		Expect(workflows[0].Namespace).To(Equal("kubernaut-system"))

		// The ActionType dimension shares the namespaced traversal: catalog
		// descriptions resolve only from the controller namespace too.
		actionTypes, err := deps.WorkflowCatalogSource.ListActionTypes(context.Background())
		Expect(err).NotTo(HaveOccurred())
		Expect(actionTypes).To(HaveLen(1))
		Expect(actionTypes[0].Spec.Name).To(Equal("RestartPod"))
	})

	It("IT-AF-2827-WIRING-002 [BR-WORKFLOW-006, AC-6]: fails closed (nil source) when the controller namespace is not configured", func() {
		client := crfake.NewClientBuilder().WithScheme(catalogScheme()).Build()
		deps := &backendDeps{k8sPolicyClient: client}

		buildWorkflowReadDeps(catalogConfig(""), deps, logr.Discard())

		Expect(deps.WorkflowCatalogSource).To(BeNil(),
			"an unconfigured namespace must leave the source nil so every catalog read fails closed unavailable, never cluster-scoped")
	})
})
