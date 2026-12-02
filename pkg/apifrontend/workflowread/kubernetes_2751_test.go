package workflowread_test

import (
	"context"
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rwv1alpha1 "github.com/jordigilh/kubernaut/api/remediationworkflow/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/policyread"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/workflowread"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// budgetLimitReader simulates the bounded policy-read client: every List
// whose page would exceed the simulated response budget fails with
// policyread.ErrResponseBodyLimitExceeded. recordsPerBudgetByte models the
// worst case where a page of `overLimitAt` records crosses the budget.
type budgetLimitReader struct {
	list          *rwv1alpha1.RemediationWorkflowList
	overLimitAt   int64
	listedLimits  []int64
	listedContIns []string
}

func (r *budgetLimitReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	return errors.New("unsupported")
}

func (r *budgetLimitReader) List(_ context.Context, obj client.ObjectList, opts ...client.ListOption) error {
	options := &client.ListOptions{}
	for _, opt := range opts {
		opt.ApplyToList(options)
	}
	r.listedLimits = append(r.listedLimits, options.Limit)
	r.listedContIns = append(r.listedContIns, options.Continue)
	if options.Limit > r.overLimitAt {
		return policyread.ErrResponseBodyLimitExceeded
	}
	if list, ok := obj.(*rwv1alpha1.RemediationWorkflowList); ok {
		list.Items = append(list.Items, r.list.Items...)
	}
	return nil
}

func budgetWorkflow(id string) rwv1alpha1.RemediationWorkflow {
	return rwv1alpha1.RemediationWorkflow{
		ObjectMeta: metav1.ObjectMeta{Name: "w-" + id},
		Status:     rwv1alpha1.RemediationWorkflowStatus{WorkflowID: id, CatalogStatus: "Active"},
		Spec:       rwv1alpha1.RemediationWorkflowSpec{Version: "1.0.0", ActionType: "RestartPod"},
	}
}

var _ = Describe("UT-AF-2751-SOURCE: bounded-page catalog traversal (#2752 CodeRabbit round 4)", func() {
	It("UT-AF-2751-SOURCE-001 [BR-WORKFLOW-006]: halves the page size and retries when a response exceeds the client budget", func() {
		reader := &budgetLimitReader{
			list:        &rwv1alpha1.RemediationWorkflowList{Items: []rwv1alpha1.RemediationWorkflow{budgetWorkflow("a1"), budgetWorkflow("a2")}},
			overLimitAt: 2, // a 500-record page (and any page > 2) is over budget
		}
		source, err := workflowread.NewKubernetesSource(reader)
		Expect(err).NotTo(HaveOccurred())

		workflows, err := source.ListWorkflows(context.Background())
		Expect(err).NotTo(HaveOccurred(), "the traversal must adapt below the budget instead of failing")
		Expect(workflows).To(HaveLen(2))
		// 500 -> 250 -> ... -> 3 -> 1: strictly halving retries of the same
		// continuation point, then success at the page size that fits.
		Expect(reader.listedLimits).To(Equal([]int64{500, 250, 125, 62, 31, 15, 7, 3, 1}))
		for _, token := range reader.listedContIns {
			Expect(token).To(BeEmpty(), "every retry must resume the same continuation point")
		}
	})

	It("UT-AF-2751-SOURCE-002 [BR-WORKFLOW-006]: fails closed when a single record alone exceeds the budget", func() {
		reader := &budgetLimitReader{
			list:        &rwv1alpha1.RemediationWorkflowList{Items: []rwv1alpha1.RemediationWorkflow{budgetWorkflow("a1")}},
			overLimitAt: 0, // even a one-record page is over budget
		}
		source, err := workflowread.NewKubernetesSource(reader)
		Expect(err).NotTo(HaveOccurred())

		_, err = source.ListWorkflows(context.Background())
		Expect(err).To(MatchError(ContainSubstring("failed to list RemediationWorkflows")), "an oversized single record must fail the read closed, never loop")
		Expect(errors.Is(errors.Unwrap(err), policyread.ErrResponseBodyLimitExceeded)).To(BeTrue())
	})

	It("UT-AF-2751-SOURCE-003 [BR-WORKFLOW-006]: unrelated list errors surface without page-size retries", func() {
		reader := &failingReader{err: errors.New("etcd unavailable")}
		source, err := workflowread.NewKubernetesSource(reader)
		Expect(err).NotTo(HaveOccurred())

		_, err = source.ListWorkflows(context.Background())
		Expect(err).To(MatchError(ContainSubstring("etcd unavailable")))
		Expect(reader.calls).To(Equal(1), "only budget errors are retried with a smaller page")
	})
})

type failingReader struct {
	err   error
	calls int
}

func (r *failingReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	return r.err
}

func (r *failingReader) List(_ context.Context, _ client.ObjectList, _ ...client.ListOption) error {
	r.calls++
	return r.err
}
