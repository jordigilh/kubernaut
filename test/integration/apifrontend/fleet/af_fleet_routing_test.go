package fleet_test

import (
	"context"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/adk/v2/tool"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/tools"
)

var kubectlGVRs = map[schema.GroupVersionResource]string{
	{Group: "", Version: "v1", Resource: "services"}: "ServiceList",
	{Group: "", Version: "v1", Resource: "pods"}:     "PodList",
}

func newService(ns, name, ip string) *unstructured.Unstructured {
	return &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Service",
			"metadata":   map[string]interface{}{"name": name, "namespace": ns},
			"spec":       map[string]interface{}{"clusterIP": ip},
		},
	}
}

// recordingReaderFactory tracks which clusterID was requested.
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

// runKubectlTool executes a tool built by NewKubectlGetTool/NewKubectlListTool
// through the ADK Run contract (the same path the agent uses), so the
// production closure and resolveReader run, not a reader the test picks.
func runKubectlTool(t tool.Tool, callID string, args map[string]any) (map[string]any, error) {
	runnable, ok := t.(runnableFleetTool)
	Expect(ok).To(BeTrue(), "%s must expose the ADK Run contract", t.Name())
	return runnable.Run(newFleetToolContext(callID), args)
}

var _ = Describe("AF Fleet Routing Integration [BR-FLEET-054, AC-3]", func() {

	Describe("NewKubectlGetTool wiring with FleetReaderFactory", func() {
		It("IT-AF-054-001: routes to fleet reader when cluster_id is provided", func() {
			localScheme := runtime.NewScheme()
			localDyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(localScheme, kubectlGVRs,
				newService("local-ns", "local-svc", "10.0.0.1"),
			)
			localFactory := auth.StaticDynamicFactory(localDyn)

			remoteReader := &tools.DynamicResourceReader{
				Client: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
					runtime.NewScheme(), kubectlGVRs,
					newService("remote-ns", "remote-svc", "10.1.0.1"),
				),
			}
			recorder := &recordingReaderFactory{reader: remoteReader}

			getTool, err := tools.NewKubectlGetTool(localFactory, nil, tools.ResourceReaderFactory(recorder.factory))
			Expect(err).NotTo(HaveOccurred())
			Expect(getTool).NotTo(BeNil())

			result, err := runKubectlTool(getTool, "it-af-054-001", map[string]any{
				"kind":       "Service",
				"name":       "remote-svc",
				"namespace":  "remote-ns",
				"cluster_id": "cluster-east",
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(HaveKeyWithValue("name", "remote-svc"))
			Expect(result).To(HaveKeyWithValue("object", HaveKey("spec")))
		})

		It("IT-AF-054-002: falls back to local reader when cluster_id is empty", func() {
			localScheme := runtime.NewScheme()
			localDyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(localScheme, kubectlGVRs,
				newService("default", "web-svc", "10.0.0.1"),
			)
			localFactory := auth.StaticDynamicFactory(localDyn)

			recorder := &recordingReaderFactory{}

			getTool, err := tools.NewKubectlGetTool(localFactory, nil, tools.ResourceReaderFactory(recorder.factory))
			Expect(err).NotTo(HaveOccurred())

			result, err := runKubectlTool(getTool, "it-af-054-002", map[string]any{
				"kind":      "Service",
				"name":      "web-svc",
				"namespace": "default",
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(HaveKeyWithValue("name", "web-svc"))
			Expect(recorder.requested).To(BeEmpty(), "fleet factory should not be called for local reads")
		})
	})

	Describe("NewKubectlListTool wiring with FleetReaderFactory", func() {
		It("IT-AF-054-003: lists from fleet reader when cluster_id is provided", func() {
			localScheme := runtime.NewScheme()
			localDyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(localScheme, kubectlGVRs)
			localFactory := auth.StaticDynamicFactory(localDyn)

			remoteReader := &tools.DynamicResourceReader{
				Client: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
					runtime.NewScheme(), kubectlGVRs,
					newService("remote-ns", "svc-a", "10.1.0.1"),
					newService("remote-ns", "svc-b", "10.1.0.2"),
				),
			}
			recorder := &recordingReaderFactory{reader: remoteReader}

			listTool, err := tools.NewKubectlListTool(localFactory, nil, tools.ResourceReaderFactory(recorder.factory))
			Expect(err).NotTo(HaveOccurred())

			result, err := runKubectlTool(listTool, "it-af-054-003", map[string]any{
				"kind":       "Service",
				"namespace":  "remote-ns",
				"cluster_id": "cluster-east",
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(HaveKeyWithValue("items", HaveLen(2)))
		})
	})

	Describe("AgentConfig FleetReaderFactory integration", func() {
		It("IT-AF-054-004: nil FleetReaderFactory creates tools without fleet support (backward compat)", func() {
			localScheme := runtime.NewScheme()
			localDyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(localScheme, kubectlGVRs,
				newService("default", "local-svc", "10.0.0.1"),
			)
			localFactory := auth.StaticDynamicFactory(localDyn)

			getTool, err := tools.NewKubectlGetTool(localFactory, nil, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(getTool).NotTo(BeNil())

			result, err := runKubectlTool(getTool, "it-af-054-004", map[string]any{
				"kind":       "Service",
				"name":       "local-svc",
				"namespace":  "default",
				"cluster_id": "cluster-east",
			})
			Expect(err).NotTo(HaveOccurred(), "without a fleet factory cluster_id is ignored and the read stays local")
			Expect(result).To(HaveKeyWithValue("name", "local-svc"))
		})
	})

	Describe("Executing the built kubectl_get tool with FleetReaderFactory", func() {
		It("IT-AF-054-006: a cluster_id read goes through the fleet factory for that cluster and returns the remote object", func() {
			localDyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), kubectlGVRs,
				newService("remote-ns", "remote-svc", "10.0.0.1"),
			)
			remoteReader := &tools.DynamicResourceReader{
				Client: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), kubectlGVRs,
					newService("remote-ns", "remote-svc", "10.1.0.1"),
				),
			}
			recorder := &recordingReaderFactory{reader: remoteReader}

			getTool, err := tools.NewKubectlGetTool(auth.StaticDynamicFactory(localDyn), nil, tools.ResourceReaderFactory(recorder.factory))
			Expect(err).NotTo(HaveOccurred())

			result, err := runKubectlTool(getTool, "it-af-054-006", map[string]any{
				"kind":       "Service",
				"name":       "remote-svc",
				"namespace":  "remote-ns",
				"cluster_id": "cluster-east",
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.requested).To(Equal([]string{"cluster-east"}))
			Expect(result).To(HaveKeyWithValue("name", "remote-svc"))
			Expect(result).To(HaveKeyWithValue("object", HaveKeyWithValue("spec", HaveKeyWithValue("clusterIP", "10.1.0.1"))),
				"the object must come from the fleet reader, not the local cluster (10.0.0.1)")
			Expect(localDyn.Actions()).To(BeEmpty(), "a fleet read must not touch the local cluster")
		})

		It("IT-AF-054-007: a read without cluster_id on the same tool instance stays local and does not call the fleet factory again", func() {
			localDyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), kubectlGVRs,
				newService("default", "web-svc", "10.0.0.1"),
			)
			remoteReader := &tools.DynamicResourceReader{
				Client: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), kubectlGVRs,
					newService("remote-ns", "remote-svc", "10.1.0.1"),
					newService("default", "web-svc", "10.1.0.9"),
				),
			}
			recorder := &recordingReaderFactory{reader: remoteReader}

			getTool, err := tools.NewKubectlGetTool(auth.StaticDynamicFactory(localDyn), nil, tools.ResourceReaderFactory(recorder.factory))
			Expect(err).NotTo(HaveOccurred())

			_, err = runKubectlTool(getTool, "it-af-054-007-fleet", map[string]any{
				"kind":       "Service",
				"name":       "remote-svc",
				"namespace":  "remote-ns",
				"cluster_id": "cluster-east",
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.requested).To(Equal([]string{"cluster-east"}))

			result, err := runKubectlTool(getTool, "it-af-054-007-local", map[string]any{
				"kind":      "Service",
				"name":      "web-svc",
				"namespace": "default",
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.requested).To(Equal([]string{"cluster-east"}), "a local read must not call the fleet factory")
			Expect(result).To(HaveKeyWithValue("object", HaveKeyWithValue("spec", HaveKeyWithValue("clusterIP", "10.0.0.1"))),
				"the object must come from the local cluster, not the remote one (10.1.0.9)")
		})

		It("IT-AF-054-008: a fleet factory error is surfaced for the cluster and the read does not fall back to the local cluster", func() {
			localDyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), kubectlGVRs,
				newService("remote-ns", "remote-svc", "10.0.0.1"),
			)
			recorder := &recordingReaderFactory{}

			getTool, err := tools.NewKubectlGetTool(auth.StaticDynamicFactory(localDyn), nil, tools.ResourceReaderFactory(recorder.factory))
			Expect(err).NotTo(HaveOccurred())

			result, err := runKubectlTool(getTool, "it-af-054-008", map[string]any{
				"kind":       "Service",
				"name":       "remote-svc",
				"namespace":  "remote-ns",
				"cluster_id": "cluster-east",
			})
			Expect(err).To(MatchError(ContainSubstring(`fleet reader for cluster "cluster-east"`)))
			Expect(err).To(MatchError(ContainSubstring(`unknown cluster "cluster-east"`)))
			Expect(result).To(BeNil())
			Expect(recorder.requested).To(Equal([]string{"cluster-east"}))
			Expect(localDyn.Actions()).To(BeEmpty(), "a fleet error must not fall back to the local cluster")
		})
	})

	Describe("Executing the built kubectl_list tool with FleetReaderFactory", func() {
		It("IT-AF-054-009: a cluster_id list goes through the fleet factory for that cluster and returns the remote items", func() {
			localDyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), kubectlGVRs,
				newService("remote-ns", "local-only-svc", "10.0.0.1"),
			)
			remoteReader := &tools.DynamicResourceReader{
				Client: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), kubectlGVRs,
					newService("remote-ns", "svc-a", "10.1.0.1"),
					newService("remote-ns", "svc-b", "10.1.0.2"),
				),
			}
			recorder := &recordingReaderFactory{reader: remoteReader}

			listTool, err := tools.NewKubectlListTool(auth.StaticDynamicFactory(localDyn), nil, tools.ResourceReaderFactory(recorder.factory))
			Expect(err).NotTo(HaveOccurred())

			result, err := runKubectlTool(listTool, "it-af-054-009", map[string]any{
				"kind":       "Service",
				"namespace":  "remote-ns",
				"cluster_id": "cluster-east",
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.requested).To(Equal([]string{"cluster-east"}))
			Expect(result).To(HaveKeyWithValue("count", BeNumerically("==", 2)))
			Expect(result).To(HaveKeyWithValue("items", ConsistOf(
				HaveKeyWithValue("metadata", HaveKeyWithValue("name", "svc-a")),
				HaveKeyWithValue("metadata", HaveKeyWithValue("name", "svc-b")),
			)))
			Expect(localDyn.Actions()).To(BeEmpty(), "a fleet list must not touch the local cluster")
		})

		It("IT-AF-054-010: a list without cluster_id on the same tool instance stays local and does not call the fleet factory again", func() {
			localDyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), kubectlGVRs,
				newService("default", "local-svc", "10.0.0.1"),
			)
			remoteReader := &tools.DynamicResourceReader{
				Client: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), kubectlGVRs,
					newService("default", "remote-svc", "10.1.0.1"),
				),
			}
			recorder := &recordingReaderFactory{reader: remoteReader}

			listTool, err := tools.NewKubectlListTool(auth.StaticDynamicFactory(localDyn), nil, tools.ResourceReaderFactory(recorder.factory))
			Expect(err).NotTo(HaveOccurred())

			_, err = runKubectlTool(listTool, "it-af-054-010-fleet", map[string]any{
				"kind":       "Service",
				"namespace":  "default",
				"cluster_id": "cluster-east",
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.requested).To(Equal([]string{"cluster-east"}))

			result, err := runKubectlTool(listTool, "it-af-054-010-local", map[string]any{
				"kind":      "Service",
				"namespace": "default",
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.requested).To(Equal([]string{"cluster-east"}), "a local list must not call the fleet factory")
			Expect(result).To(HaveKeyWithValue("items", ConsistOf(
				HaveKeyWithValue("metadata", HaveKeyWithValue("name", "local-svc")),
			)), "the items must come from the local cluster, not the remote one")
		})

		It("IT-AF-054-011: a fleet factory error is surfaced for the cluster and the list does not fall back to the local cluster", func() {
			localDyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), kubectlGVRs,
				newService("remote-ns", "local-svc", "10.0.0.1"),
			)
			recorder := &recordingReaderFactory{}

			listTool, err := tools.NewKubectlListTool(auth.StaticDynamicFactory(localDyn), nil, tools.ResourceReaderFactory(recorder.factory))
			Expect(err).NotTo(HaveOccurred())

			result, err := runKubectlTool(listTool, "it-af-054-011", map[string]any{
				"kind":       "Service",
				"namespace":  "remote-ns",
				"cluster_id": "cluster-east",
			})
			Expect(err).To(MatchError(ContainSubstring(`fleet reader for cluster "cluster-east"`)))
			Expect(err).To(MatchError(ContainSubstring(`unknown cluster "cluster-east"`)))
			Expect(result).To(BeNil())
			Expect(recorder.requested).To(Equal([]string{"cluster-east"}))
			Expect(localDyn.Actions()).To(BeEmpty(), "a fleet error must not fall back to the local cluster")
		})
	})
})
