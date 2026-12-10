package fleet_test

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/adk/v2/tool"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/tools"
)

// The local (hub) cluster is the suite's envtest API server (fleetDynamicClient)
// and the remote fleet cluster is a second envtest API server
// (fleetRemoteDynamicClient). Specs create the same namespace name on each
// cluster they use and label every Service with the cluster it lives on, so
// the returned data shows which cluster a read actually reached.
const routingClusterLabel = "kubernaut.ai/it-cluster"

var (
	namespacesGVR = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "namespaces"}
	servicesGVR   = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "services"}
)

func newService(ns, name, cluster string) *unstructured.Unstructured {
	return &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Service",
			"metadata": map[string]interface{}{
				"name":      name,
				"namespace": ns,
				"labels":    map[string]interface{}{routingClusterLabel: cluster},
			},
			"spec": map[string]interface{}{
				"clusterIP": "None",
				"ports":     []interface{}{map[string]interface{}{"name": "http", "port": int64(80)}},
			},
		},
	}
}

// newRoutingNamespace creates a namespace with a uuid suffix on each given
// cluster and issues a delete for it when the spec ends. envtest runs no
// namespace controller, so the namespace stays Terminating and its Services
// are never removed. The spec-ID prefix keeps specs apart; the uuid suffix
// lets a retried spec (--flake-attempts) create a fresh namespace instead of
// colliding with its still-Terminating one.
func newRoutingNamespace(ctx context.Context, specID string, clusters ...dynamic.Interface) string {
	name := specID + "-" + uuid.NewString()[:8]
	for _, c := range clusters {
		ns := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Namespace",
			"metadata":   map[string]interface{}{"name": name},
		}}
		_, err := c.Resource(namespacesGVR).Create(ctx, ns, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func(cleanupCtx context.Context) {
			err := c.Resource(namespacesGVR).Delete(cleanupCtx, name, metav1.DeleteOptions{})
			if !apierrors.IsNotFound(err) {
				Expect(err).NotTo(HaveOccurred())
			}
		})
	}
	return name
}

// createService creates a Service on the given cluster through the real API.
func createService(ctx context.Context, c dynamic.Interface, ns, name, cluster string) {
	_, err := c.Resource(servicesGVR).Namespace(ns).Create(ctx, newService(ns, name, cluster), metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred())
}

// recordingReaderFactory is the fleet gateway boundary: it records which
// clusterID was requested and hands back a real reader for the remote envtest
// cluster, or an error when no reader is set.
type recordingReaderFactory struct {
	reader    tools.ResourceReader
	requested []string
}

func (f *recordingReaderFactory) factory(_ context.Context, clusterID string) (tools.ResourceReader, error) {
	f.requested = append(f.requested, clusterID)
	if f.reader != nil {
		return f.reader, nil
	}
	return nil, fmt.Errorf("unknown cluster %q", clusterID)
}

// newRemoteRecorder returns a recording fleet factory whose reader is a real
// DynamicResourceReader on the remote envtest cluster.
func newRemoteRecorder() *recordingReaderFactory {
	return &recordingReaderFactory{reader: &tools.DynamicResourceReader{Client: fleetRemoteDynamicClient}}
}

// localFactory is the local (hub) cluster's client factory: the suite's
// envtest dynamic client.
func localFactory() auth.DynamicClientFactory {
	return auth.StaticDynamicFactory(fleetDynamicClient)
}

// runKubectlTool executes a tool built by NewKubectlGetTool/NewKubectlListTool
// through the ADK Run contract (the same path the agent uses), so the
// production closure and resolveReader run, not a reader the test picks.
func runKubectlTool(t tool.Tool, callID string, args map[string]any) (map[string]any, error) {
	runnable, ok := t.(runnableFleetTool)
	Expect(ok).To(BeTrue(), "%s must expose the ADK Run contract", t.Name())
	return runnable.Run(newFleetToolContext(callID), args)
}

func fromCluster(cluster string) OmegaMatcher {
	return HaveKeyWithValue("metadata", HaveKeyWithValue("labels", HaveKeyWithValue(routingClusterLabel, cluster)))
}

func namedFromCluster(name, cluster string) OmegaMatcher {
	return And(HaveKeyWithValue("metadata", HaveKeyWithValue("name", name)), fromCluster(cluster))
}

var _ = Describe("AF Fleet Routing Integration [BR-FLEET-054, AC-3]", func() {

	Describe("NewKubectlGetTool wiring with FleetReaderFactory", func() {
		It("IT-AF-054-001: routes to fleet reader when cluster_id is provided", func(ctx SpecContext) {
			ns := newRoutingNamespace(ctx, "it-af-054-001", fleetDynamicClient, fleetRemoteDynamicClient)
			createService(ctx, fleetDynamicClient, ns, "local-svc", "local")
			createService(ctx, fleetRemoteDynamicClient, ns, "remote-svc", "remote")
			recorder := newRemoteRecorder()

			getTool, err := tools.NewKubectlGetTool(localFactory(), nil, tools.ResourceReaderFactory(recorder.factory))
			Expect(err).NotTo(HaveOccurred())
			Expect(getTool).NotTo(BeNil())

			result, err := runKubectlTool(getTool, "it-af-054-001", map[string]any{
				"kind":       "Service",
				"name":       "remote-svc",
				"namespace":  ns,
				"cluster_id": "cluster-east",
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(HaveKeyWithValue("name", "remote-svc"))
			Expect(result).To(HaveKeyWithValue("object", HaveKey("spec")))
		})

		It("IT-AF-054-002: falls back to local reader when cluster_id is empty", func(ctx SpecContext) {
			ns := newRoutingNamespace(ctx, "it-af-054-002", fleetDynamicClient)
			createService(ctx, fleetDynamicClient, ns, "web-svc", "local")

			recorder := &recordingReaderFactory{}

			getTool, err := tools.NewKubectlGetTool(localFactory(), nil, tools.ResourceReaderFactory(recorder.factory))
			Expect(err).NotTo(HaveOccurred())

			result, err := runKubectlTool(getTool, "it-af-054-002", map[string]any{
				"kind":      "Service",
				"name":      "web-svc",
				"namespace": ns,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(HaveKeyWithValue("name", "web-svc"))
			Expect(recorder.requested).To(BeEmpty(), "fleet factory should not be called for local reads")
		})
	})

	Describe("NewKubectlListTool wiring with FleetReaderFactory", func() {
		It("IT-AF-054-003: lists from fleet reader when cluster_id is provided", func(ctx SpecContext) {
			ns := newRoutingNamespace(ctx, "it-af-054-003", fleetDynamicClient, fleetRemoteDynamicClient)
			createService(ctx, fleetRemoteDynamicClient, ns, "svc-a", "remote")
			createService(ctx, fleetRemoteDynamicClient, ns, "svc-b", "remote")
			recorder := newRemoteRecorder()

			listTool, err := tools.NewKubectlListTool(localFactory(), nil, tools.ResourceReaderFactory(recorder.factory))
			Expect(err).NotTo(HaveOccurred())

			result, err := runKubectlTool(listTool, "it-af-054-003", map[string]any{
				"kind":       "Service",
				"namespace":  ns,
				"cluster_id": "cluster-east",
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(HaveKeyWithValue("items", HaveLen(2)))
		})
	})

	Describe("AgentConfig FleetReaderFactory integration", func() {
		It("IT-AF-054-004: nil FleetReaderFactory creates tools without fleet support (backward compat)", func(ctx SpecContext) {
			ns := newRoutingNamespace(ctx, "it-af-054-004", fleetDynamicClient)
			createService(ctx, fleetDynamicClient, ns, "local-svc", "local")

			getTool, err := tools.NewKubectlGetTool(localFactory(), nil, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(getTool).NotTo(BeNil())

			result, err := runKubectlTool(getTool, "it-af-054-004", map[string]any{
				"kind":       "Service",
				"name":       "local-svc",
				"namespace":  ns,
				"cluster_id": "cluster-east",
			})
			Expect(err).NotTo(HaveOccurred(), "without a fleet factory cluster_id is ignored and the read stays local")
			Expect(result).To(HaveKeyWithValue("name", "local-svc"))
		})
	})

	Describe("Executing the built kubectl_get tool with FleetReaderFactory", func() {
		It("IT-AF-054-006: a cluster_id read goes through the fleet factory for that cluster and returns the remote object", func(ctx SpecContext) {
			ns := newRoutingNamespace(ctx, "it-af-054-006", fleetDynamicClient, fleetRemoteDynamicClient)
			createService(ctx, fleetDynamicClient, ns, "web-svc", "local")
			createService(ctx, fleetRemoteDynamicClient, ns, "web-svc", "remote")
			recorder := newRemoteRecorder()

			getTool, err := tools.NewKubectlGetTool(localFactory(), nil, tools.ResourceReaderFactory(recorder.factory))
			Expect(err).NotTo(HaveOccurred())

			result, err := runKubectlTool(getTool, "it-af-054-006", map[string]any{
				"kind":       "Service",
				"name":       "web-svc",
				"namespace":  ns,
				"cluster_id": "cluster-east",
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.requested).To(Equal([]string{"cluster-east"}))
			Expect(result).To(HaveKeyWithValue("name", "web-svc"))
			Expect(result).To(HaveKeyWithValue("object", fromCluster("remote")),
				"the object must come from the remote cluster, not the local one that has the same name")
		})

		It("IT-AF-054-007: a read without cluster_id on the same tool instance stays local and does not call the fleet factory again", func(ctx SpecContext) {
			ns := newRoutingNamespace(ctx, "it-af-054-007", fleetDynamicClient, fleetRemoteDynamicClient)
			createService(ctx, fleetDynamicClient, ns, "web-svc", "local")
			createService(ctx, fleetRemoteDynamicClient, ns, "web-svc", "remote")
			recorder := newRemoteRecorder()

			getTool, err := tools.NewKubectlGetTool(localFactory(), nil, tools.ResourceReaderFactory(recorder.factory))
			Expect(err).NotTo(HaveOccurred())

			fleetResult, err := runKubectlTool(getTool, "it-af-054-007-fleet", map[string]any{
				"kind":       "Service",
				"name":       "web-svc",
				"namespace":  ns,
				"cluster_id": "cluster-east",
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.requested).To(Equal([]string{"cluster-east"}))
			Expect(fleetResult).To(HaveKeyWithValue("object", fromCluster("remote")))

			result, err := runKubectlTool(getTool, "it-af-054-007-local", map[string]any{
				"kind":      "Service",
				"name":      "web-svc",
				"namespace": ns,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.requested).To(Equal([]string{"cluster-east"}), "a local read must not call the fleet factory")
			Expect(result).To(HaveKeyWithValue("object", fromCluster("local")),
				"the object must come from the local cluster, not the remote one that has the same name")
		})

		It("IT-AF-054-008: a fleet factory error is surfaced for the cluster and the read does not fall back to the local cluster", func(ctx SpecContext) {
			ns := newRoutingNamespace(ctx, "it-af-054-008", fleetDynamicClient)
			// The requested object exists locally, so a local fallback would succeed and return it.
			createService(ctx, fleetDynamicClient, ns, "web-svc", "local")
			recorder := &recordingReaderFactory{}

			getTool, err := tools.NewKubectlGetTool(localFactory(), nil, tools.ResourceReaderFactory(recorder.factory))
			Expect(err).NotTo(HaveOccurred())

			result, err := runKubectlTool(getTool, "it-af-054-008", map[string]any{
				"kind":       "Service",
				"name":       "web-svc",
				"namespace":  ns,
				"cluster_id": "cluster-east",
			})
			Expect(err).To(MatchError(ContainSubstring(`fleet reader for cluster "cluster-east"`)))
			Expect(err).To(MatchError(ContainSubstring(`unknown cluster "cluster-east"`)))
			Expect(result).To(BeNil(), "a fleet error must not fall back to the local cluster")
			Expect(recorder.requested).To(Equal([]string{"cluster-east"}))
		})
	})

	Describe("Executing the built kubectl_list tool with FleetReaderFactory", func() {
		It("IT-AF-054-009: a cluster_id list goes through the fleet factory for that cluster and returns the remote items", func(ctx SpecContext) {
			ns := newRoutingNamespace(ctx, "it-af-054-009", fleetDynamicClient, fleetRemoteDynamicClient)
			createService(ctx, fleetDynamicClient, ns, "local-only-svc", "local")
			createService(ctx, fleetRemoteDynamicClient, ns, "svc-a", "remote")
			createService(ctx, fleetRemoteDynamicClient, ns, "svc-b", "remote")
			recorder := newRemoteRecorder()

			listTool, err := tools.NewKubectlListTool(localFactory(), nil, tools.ResourceReaderFactory(recorder.factory))
			Expect(err).NotTo(HaveOccurred())

			result, err := runKubectlTool(listTool, "it-af-054-009", map[string]any{
				"kind":       "Service",
				"namespace":  ns,
				"cluster_id": "cluster-east",
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.requested).To(Equal([]string{"cluster-east"}))
			Expect(result).To(HaveKeyWithValue("count", BeNumerically("==", 2)))
			Expect(result).To(HaveKeyWithValue("items", ConsistOf(
				namedFromCluster("svc-a", "remote"),
				namedFromCluster("svc-b", "remote"),
			)), "the items must come from the remote cluster only")
		})

		It("IT-AF-054-010: a list without cluster_id on the same tool instance stays local and does not call the fleet factory again", func(ctx SpecContext) {
			ns := newRoutingNamespace(ctx, "it-af-054-010", fleetDynamicClient, fleetRemoteDynamicClient)
			createService(ctx, fleetDynamicClient, ns, "local-svc", "local")
			createService(ctx, fleetRemoteDynamicClient, ns, "remote-svc", "remote")
			recorder := newRemoteRecorder()

			listTool, err := tools.NewKubectlListTool(localFactory(), nil, tools.ResourceReaderFactory(recorder.factory))
			Expect(err).NotTo(HaveOccurred())

			fleetResult, err := runKubectlTool(listTool, "it-af-054-010-fleet", map[string]any{
				"kind":       "Service",
				"namespace":  ns,
				"cluster_id": "cluster-east",
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.requested).To(Equal([]string{"cluster-east"}))
			Expect(fleetResult).To(HaveKeyWithValue("items", ConsistOf(namedFromCluster("remote-svc", "remote"))))

			result, err := runKubectlTool(listTool, "it-af-054-010-local", map[string]any{
				"kind":      "Service",
				"namespace": ns,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.requested).To(Equal([]string{"cluster-east"}), "a local list must not call the fleet factory")
			Expect(result).To(HaveKeyWithValue("items", ConsistOf(namedFromCluster("local-svc", "local"))),
				"the items must come from the local cluster, not the remote one")
		})

		It("IT-AF-054-011: a fleet factory error is surfaced for the cluster and the list does not fall back to the local cluster", func(ctx SpecContext) {
			ns := newRoutingNamespace(ctx, "it-af-054-011", fleetDynamicClient)
			// The namespace has a Service locally, so a local fallback would succeed and list it.
			createService(ctx, fleetDynamicClient, ns, "local-svc", "local")
			recorder := &recordingReaderFactory{}

			listTool, err := tools.NewKubectlListTool(localFactory(), nil, tools.ResourceReaderFactory(recorder.factory))
			Expect(err).NotTo(HaveOccurred())

			result, err := runKubectlTool(listTool, "it-af-054-011", map[string]any{
				"kind":       "Service",
				"namespace":  ns,
				"cluster_id": "cluster-east",
			})
			Expect(err).To(MatchError(ContainSubstring(`fleet reader for cluster "cluster-east"`)))
			Expect(err).To(MatchError(ContainSubstring(`unknown cluster "cluster-east"`)))
			Expect(result).To(BeNil(), "a fleet error must not fall back to the local cluster")
			Expect(recorder.requested).To(Equal([]string{"cluster-east"}))
		})
	})
})
