package main

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/go-logr/logr"
	atv1alpha1 "github.com/jordigilh/kubernaut/api/actiontype/v1alpha1"
	remediationworkflowv1 "github.com/jordigilh/kubernaut/api/remediationworkflow/v1alpha1"
	"k8s.io/apimachinery/pkg/runtime"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

var _ = Describe("BR-WORKFLOW-006: workflow-catalog dependency wiring (#2751)", func() {
	It("IT-AF-2751-WIRING-001 [BR-WORKFLOW-006]: builds the catalog source from the bounded typed client", func() {
		scheme := runtime.NewScheme()
		Expect(remediationworkflowv1.AddToScheme(scheme)).To(Succeed())
		Expect(atv1alpha1.AddToScheme(scheme)).To(Succeed())
		client := crfake.NewClientBuilder().WithScheme(scheme).Build()
		deps := &backendDeps{k8sPolicyClient: client}

		buildWorkflowReadDeps(deps, logr.Discard())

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
		buildWorkflowReadDeps(deps, logr.Discard())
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
