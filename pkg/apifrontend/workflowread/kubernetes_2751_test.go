package workflowread_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rwv1alpha1 "github.com/jordigilh/kubernaut/api/remediationworkflow/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/policyread"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/workflowread"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// stubRESTMapper resolves only the RemediationWorkflow kind, so the typed
// client can list against the API-server stub without discovery.
type stubRESTMapper struct{}

// remediationWorkflowsPlural is the CRD's plural resource name.
const remediationWorkflowsPlural = "remediationworkflows"

func (*stubRESTMapper) RESTMapping(gk schema.GroupKind, versions ...string) (*meta.RESTMapping, error) {
	if gk.Kind == "RemediationWorkflow" {
		gvk := rwv1alpha1.GroupVersion.WithKind("RemediationWorkflow")
		return &meta.RESTMapping{
			Resource:         schema.GroupVersionResource{Group: gvk.Group, Version: gvk.Version, Resource: remediationWorkflowsPlural},
			GroupVersionKind: gvk,
			// Ground truth (internal/kubernautagent/workflowcatalog/cache.go):
			// the RemediationWorkflow CRD is namespaced. The namespaced wire
			// path (/apis/<gv>/namespaces/<ns>/remediationworkflows) is the
			// shape production AF must issue after #2827.
			Scope: meta.RESTScopeNamespace,
		}, nil
	}
	return nil, &meta.NoKindMatchError{SearchedVersions: versions}
}

func (*stubRESTMapper) RESTMappings(gk schema.GroupKind, versions ...string) ([]*meta.RESTMapping, error) {
	mapping, err := (*stubRESTMapper)(nil).RESTMapping(gk, versions...)
	if err != nil {
		return nil, err
	}
	return []*meta.RESTMapping{mapping}, nil
}

func (*stubRESTMapper) KindFor(input schema.GroupVersionResource) (schema.GroupVersionKind, error) {
	if input.Resource == remediationWorkflowsPlural {
		return rwv1alpha1.GroupVersion.WithKind("RemediationWorkflow"), nil
	}
	return schema.GroupVersionKind{}, &meta.NoResourceMatchError{PartialResource: input}
}

func (*stubRESTMapper) KindsFor(input schema.GroupVersionResource) ([]schema.GroupVersionKind, error) {
	gvk, err := (*stubRESTMapper)(nil).KindFor(input)
	if err != nil {
		return nil, err
	}
	return []schema.GroupVersionKind{gvk}, nil
}

func (*stubRESTMapper) ResourceFor(input schema.GroupVersionResource) (schema.GroupVersionResource, error) {
	if input.Resource == remediationWorkflowsPlural {
		return schema.GroupVersionResource{Group: rwv1alpha1.GroupVersion.Group, Version: rwv1alpha1.GroupVersion.Version, Resource: remediationWorkflowsPlural}, nil
	}
	return schema.GroupVersionResource{}, &meta.NoResourceMatchError{PartialResource: input}
}

func (*stubRESTMapper) ResourcesFor(input schema.GroupVersionResource) ([]schema.GroupVersionResource, error) {
	gvr, err := (*stubRESTMapper)(nil).ResourceFor(input)
	if err != nil {
		return nil, err
	}
	return []schema.GroupVersionResource{gvr}, nil
}

func (*stubRESTMapper) ResourceSingularFor(input schema.GroupVersionResource) (string, error) {
	if input.Resource == remediationWorkflowsPlural {
		return "remediationworkflow", nil
	}
	return "", &meta.NoResourceMatchError{PartialResource: input}
}

func (*stubRESTMapper) ResourceSingularizer(resource string) (string, error) {
	if resource == remediationWorkflowsPlural {
		return "remediationworkflow", nil
	}
	return resource, &meta.NoResourceMatchError{PartialResource: schema.GroupVersionResource{Resource: resource}}
}

// budgetLimitReader simulates the bounded policy-read client: every List
// whose page would exceed the simulated response budget fails with
// policyread.ErrResponseBodyLimitExceeded.
type budgetLimitReader struct {
	list        *rwv1alpha1.RemediationWorkflowList
	overLimitAt int64
	mu          sync.Mutex
	requests    [][2]interface{}
	namespaces  []string
}

func (r *budgetLimitReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	return errors.New("unsupported")
}

func (r *budgetLimitReader) List(_ context.Context, obj client.ObjectList, opts ...client.ListOption) error {
	options := &client.ListOptions{}
	for _, opt := range opts {
		opt.ApplyToList(options)
	}
	r.mu.Lock()
	r.requests = append(r.requests, [2]interface{}{options.Limit, options.Continue})
	r.namespaces = append(r.namespaces, options.Namespace)
	r.mu.Unlock()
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

var _ = Describe("UT-AF-2751-SOURCE: bounded-page catalog traversal (#2752 CodeRabbit rounds 4-5)", func() {
	It("UT-AF-2751-SOURCE-001 [BR-WORKFLOW-006]: restarts the traversal with a smaller constant limit when a response exceeds the client budget", func() {
		reader := &budgetLimitReader{
			list:        &rwv1alpha1.RemediationWorkflowList{Items: []rwv1alpha1.RemediationWorkflow{budgetWorkflow("a1"), budgetWorkflow("a2")}},
			overLimitAt: 2, // any page above 2 records is over the simulated budget
		}
		source, err := workflowread.NewKubernetesSource(reader, "kubernaut-system")
		Expect(err).NotTo(HaveOccurred())

		workflows, err := source.ListWorkflows(context.Background())
		Expect(err).NotTo(HaveOccurred(), "the traversal must adapt below the budget instead of failing")
		Expect(workflows).To(HaveLen(2))
		// Each traversal attempt keeps its limit constant; only whole
		// traversals are retried with halved limits (the ListOptions
		// contract forbids changing limit while reusing a continue token).
		var limits []int64
		for _, req := range reader.requests {
			limits = append(limits, req[0].(int64))
			Expect(req[1]).To(BeEmpty(), "every request starts a fresh traversal from the first page")
		}
		Expect(limits).To(Equal([]int64{500, 250, 125, 62, 31, 15, 7, 3, 1}))
	})

	It("UT-AF-2751-SOURCE-002 [BR-WORKFLOW-006]: fails closed when a single record alone exceeds the budget", func() {
		reader := &budgetLimitReader{
			list:        &rwv1alpha1.RemediationWorkflowList{Items: []rwv1alpha1.RemediationWorkflow{budgetWorkflow("a1")}},
			overLimitAt: 0, // even a one-record page is over budget
		}
		source, err := workflowread.NewKubernetesSource(reader, "kubernaut-system")
		Expect(err).NotTo(HaveOccurred())

		_, err = source.ListWorkflows(context.Background())
		Expect(err).To(MatchError(ContainSubstring("failed to list RemediationWorkflows")), "an oversized single record must fail the read closed, never loop")
		Expect(errors.Is(errors.Unwrap(err), policyread.ErrResponseBodyLimitExceeded)).To(BeTrue())
	})

	It("UT-AF-2751-SOURCE-003 [BR-WORKFLOW-006]: unrelated list errors surface without page-size retries", func() {
		reader := &failingReader{err: errors.New("etcd unavailable")}
		source, err := workflowread.NewKubernetesSource(reader, "kubernaut-system")
		Expect(err).NotTo(HaveOccurred())

		_, err = source.ListWorkflows(context.Background())
		Expect(err).To(MatchError(ContainSubstring("etcd unavailable")))
		Expect(reader.calls).To(Equal(1), "only budget errors are retried with a smaller page")
	})

	It("UT-AF-2751-SOURCE-004 [BR-WORKFLOW-006]: an over-budget response after a successful page restarts the traversal through the real bounded client", func() {
		// Real bounded client (production budget: 16 MiB) against an
		// API-server stub. Page 1 always fits; page 2 exceeds the 16 MiB
		// budget at every limit above 62, so the traversal must restart
		// whole — never retry page 2 with the same continue token at a
		// changed limit, which the ListOptions contract forbids.
		const oversizeThreshold int64 = 62
		type pageRequest struct {
			limit int64
			token string
		}
		var mu sync.Mutex
		var requests []pageRequest
		firstPage := rwv1alpha1.RemediationWorkflowList{
			ListMeta: metav1.ListMeta{Continue: "tok-1"},
			Items:    []rwv1alpha1.RemediationWorkflow{budgetWorkflow("a1")},
		}
		lastPage := rwv1alpha1.RemediationWorkflowList{
			Items: []rwv1alpha1.RemediationWorkflow{budgetWorkflow("a2")},
		}
		// One record whose serialized size pushes the page past 16 MiB.
		oversized := rwv1alpha1.RemediationWorkflowList{
			Items: []rwv1alpha1.RemediationWorkflow{budgetWorkflow("big")},
		}
		oversized.Items[0].Spec.Description.What = string(make([]byte, int(policyread.DefaultInventoryBackendResponseBytes)))

		var recordedPaths sync.Map
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer GinkgoRecover()
			recordedPaths.Store(r.URL.Path, true)
			mu.Lock()
			requests = append(requests, pageRequest{parseInt64Default(r.URL.Query().Get("limit"), 500), r.URL.Query().Get("continue")})
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			var response any
			if r.URL.Query().Get("continue") == "" {
				response = firstPage
			} else if parseInt64Default(r.URL.Query().Get("limit"), 500) > oversizeThreshold {
				response = oversized
			} else {
				response = lastPage
			}
			// The client aborts the connection once the bounded transport
			// exhausts its budget mid-body; that reset is the mechanism
			// under test, not a handler failure, so write errors on the
			// oversized path are intentionally ignored.
			_ = json.NewEncoder(w).Encode(response)
		}))
		DeferCleanup(server.Close)

		scheme := runtime.NewScheme()
		Expect(rwv1alpha1.AddToScheme(scheme)).To(Succeed())
		boundedCfg := policyread.WithResponseBodyLimit(&rest.Config{Host: server.URL}, policyread.DefaultInventoryBackendResponseBytes)
		reader, err := client.New(boundedCfg, client.Options{Scheme: scheme, Mapper: &stubRESTMapper{}})
		Expect(err).NotTo(HaveOccurred())
		source, err := workflowread.NewKubernetesSource(reader, "kubernaut-system")
		Expect(err).NotTo(HaveOccurred())

		workflows, err := source.ListWorkflows(context.Background())
		Expect(err).NotTo(HaveOccurred(), "the traversal must restart below the budget and finish")
		Expect(workflows).To(HaveLen(2), "discarded restart pages must not duplicate records")
		Expect(workflows[0].Status.WorkflowID).To(Equal("a1"))
		Expect(workflows[1].Status.WorkflowID).To(Equal("a2"))

		// Every request carries the first-page token only at a constant
		// limit per traversal: 500 -> 250 -> 125 -> 62, with the token
		// appearing exactly once per traversal.
		var sequence []string
		for _, req := range requests {
			token := "first"
			if req.token == "tok-1" {
				token = "token"
			}
			sequence = append(sequence, fmt.Sprintf("%d:%s", req.limit, token))
		}
		Expect(sequence).To(Equal([]string{
			"500:first", "500:token",
			"250:first", "250:token",
			"125:first", "125:token",
			"62:first", "62:token",
		}), "each traversal keeps a constant limit; only whole traversals are retried smaller")

		// #2827 fixture ground-truth fidelity: the traversal must issue the
		// namespaced wire path, not the cluster-scoped one (request/response
		// symmetry with the operator's namespaced RBAC grants).
		_, namespacedPath := recordedPaths.Load("/apis/kubernaut.ai/v1alpha1/namespaces/kubernaut-system/remediationworkflows")
		Expect(namespacedPath).To(BeTrue(), "the catalog read must be namespace-scoped on the wire")
		_, clusterPath := recordedPaths.Load("/apis/kubernaut.ai/v1alpha1/remediationworkflows")
		Expect(clusterPath).To(BeFalse(), "no cluster-scoped catalog read may be issued")
	})
})

// --- #2827: namespace-scoped catalog reads ----------------------------------
//
// The operator's trustedWorkflowCatalogGrants grant the AF service account
// only namespace-scoped Roles in the controller namespace (kubernaut-operator
// ISSUE-610 posture, ADR-057). Catalog reads must therefore list inside that
// namespace and never at the cluster scope, where they fail with
// "cannot list resource remediationworkflows at the cluster scope" on every
// operator-deployed cluster.
var _ = Describe("UT-AF-2827-SOURCE: namespace-scoped catalog reads (#2827)", func() {
	It("UT-AF-2827-SOURCE-001 [BR-WORKFLOW-006, AC-6]: issues every page list inside the configured namespace", func() {
		reader := &budgetLimitReader{
			list:        &rwv1alpha1.RemediationWorkflowList{Items: []rwv1alpha1.RemediationWorkflow{budgetWorkflow("a1")}},
			overLimitAt: 500, // no page exceeds the simulated budget
		}
		source, err := workflowread.NewKubernetesSource(reader, "kubernaut-system")
		Expect(err).NotTo(HaveOccurred())

		_, err = source.ListWorkflows(context.Background())
		Expect(err).NotTo(HaveOccurred())
		Expect(reader.namespaces).NotTo(BeEmpty())
		for _, ns := range reader.namespaces {
			Expect(ns).To(Equal("kubernaut-system"), "every traversal page must be namespace-scoped, never cluster-scoped")
		}
	})

	It("UT-AF-2827-SOURCE-002 [BR-WORKFLOW-006, AC-6]: fails closed at construction when no namespace is configured", func() {
		source, err := workflowread.NewKubernetesSource(&budgetLimitReader{}, "")
		Expect(err).To(MatchError(ContainSubstring("namespace")), "an absent namespace must fail closed, never fall back to a cluster-scoped list")
		Expect(source).To(BeNil())
	})
})

func parseInt64Default(value string, fallback int64) int64 {
	if value == "" {
		return fallback
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return fallback
	}
	return parsed
}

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
