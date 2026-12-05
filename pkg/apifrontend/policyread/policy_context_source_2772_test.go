package policyread_test

import (
	"context"
	"errors"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/policyread"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// policySourceReader returns the fixtures verbatim. The fake client strips
// server-managed metadata (including managedFields), which is exactly the
// field this source reads.
type policySourceReader struct {
	configMaps map[string]*corev1.ConfigMap
}

func (r *policySourceReader) Get(_ context.Context, key client.ObjectKey, object client.Object, _ ...client.GetOption) error {
	configMap, ok := r.configMaps[key.Namespace+"/"+key.Name]
	if !ok {
		return errors.New("configmap not found")
	}
	*object.(*corev1.ConfigMap) = *configMap.DeepCopy()
	return nil
}

func (r *policySourceReader) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return errors.New("list is not used by the policy-context source")
}

func contextConfigMaps(aiSource, spSource string) []*corev1.ConfigMap {
	return []*corev1.ConfigMap{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "aianalysis-config", Namespace: "kubernaut-system"},
			Data:       map[string]string{"config.yaml": "rego:\n  policyConfigMapName: custom-ai-policy\n  policyConfigMapKey: approval.rego\n  confidenceThreshold: \"0.80\"\n"},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "signalprocessing-config", Namespace: "kubernaut-system"},
			Data:       map[string]string{"config.yaml": "classifier:\n  regoConfigMapName: custom-signal-policy\n  regoConfigMapKey: policy.rego\n"},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "custom-ai-policy",
				Namespace: "kubernaut-system",
				ManagedFields: []metav1.ManagedFieldsEntry{
					{Manager: "kubernaut-operator", Operation: metav1.ManagedFieldsOperationApply, APIVersion: "v1", FieldsType: "FieldsV1", Time: ptrTime(time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC))},
					{Manager: "kubectl", Operation: metav1.ManagedFieldsOperationUpdate, APIVersion: "v1", FieldsType: "FieldsV1", Time: ptrTime(time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC))},
				},
			},
			Data: map[string]string{"approval.rego": aiSource, "other.rego": "package other"},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "custom-signal-policy",
				Namespace:         "kubernaut-system",
				CreationTimestamp: metav1.NewTime(time.Date(2026, 11, 20, 7, 0, 0, 0, time.UTC)),
			},
			Data: map[string]string{"policy.rego": spSource},
		},
	}
}

func ptrTime(t time.Time) *metav1.Time {
	value := metav1.NewTime(t)
	return &value
}

func newPolicyContextSource(objects ...*corev1.ConfigMap) *policyread.KubernetesSource {
	reader := &policySourceReader{configMaps: make(map[string]*corev1.ConfigMap, len(objects))}
	for _, object := range objects {
		reader.configMaps[object.Namespace+"/"+object.Name] = object
	}
	source, err := policyread.NewKubernetesSource(reader)
	Expect(err).NotTo(HaveOccurred())
	return source
}

var _ = Describe("BR-AI-085 / BR-AI-030: source-inclusive policy context read (#2772)", func() {
	It("UT-AF-2772-SOURCE-001 [BR-AI-085/088]: reads both engines' content, metadata and threshold", func() {
		source := newPolicyContextSource(contextConfigMaps("package approval\nallow := true", "package signal\ncategory := \"oom\"")...)

		configs, err := source.ReadPolicyContext(context.Background(), "kubernaut-system")
		Expect(err).NotTo(HaveOccurred())
		Expect(configs).To(HaveLen(2))

		ai := configs[0]
		Expect(ai.Type).To(Equal(policyread.PolicyEngineAIAnalysis))
		Expect(ai.ConfigMapName).To(Equal("custom-ai-policy"))
		Expect(ai.ConfigMapKey).To(Equal("approval.rego"))
		Expect(string(ai.Content)).To(Equal("package approval\nallow := true"))
		Expect(ai.Threshold).NotTo(BeNil())
		Expect(ai.Threshold.Value).To(Equal(0.8))
		Expect(ai.UpdatedAtSource).To(Equal("managedFields"))

		sp := configs[1]
		Expect(sp.Type).To(Equal(policyread.PolicyEngineSignalProcessing))
		Expect(string(sp.Content)).To(Equal("package signal\ncategory := \"oom\""))
		Expect(sp.Threshold).To(BeNil())
		Expect(sp.UpdatedAtSource).To(Equal("creationTimestamp"))
	})

	It("UT-AF-2772-SOURCE-002 [SI-10]: fails closed on a missing configured key or runtime reference", func() {
		objects := contextConfigMaps("package approval", "package signal")
		objects[2].Data = map[string]string{"other.rego": "package other"}
		source := newPolicyContextSource(objects...)

		_, err := source.ReadPolicyContext(context.Background(), "kubernaut-system")
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("approval.rego"))
	})

	It("UT-AF-2772-SOURCE-003 [AU-3]: falls back to the creation timestamp when no managedFields time exists", func() {
		objects := contextConfigMaps("package approval", "package signal")
		objects[2].ManagedFields = nil
		objects[2].CreationTimestamp = metav1.NewTime(time.Date(2026, 11, 1, 6, 0, 0, 0, time.UTC))
		source := newPolicyContextSource(objects...)

		configs, err := source.ReadPolicyContext(context.Background(), "kubernaut-system")
		Expect(err).NotTo(HaveOccurred())
		Expect(configs[0].UpdatedAtSource).To(Equal("creationTimestamp"))
		Expect(configs[0].UpdatedAt.UTC()).To(Equal(time.Date(2026, 11, 1, 6, 0, 0, 0, time.UTC)))
	})
})
