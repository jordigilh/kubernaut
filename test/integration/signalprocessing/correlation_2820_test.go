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

package signalprocessing

import (
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	spv1 "github.com/jordigilh/kubernaut/api/signalprocessing/v1alpha1"
	kubelog "github.com/jordigilh/kubernaut/pkg/log"
)

var _ = It("IT-SP-2820-010 [BR-LOG-003, BR-AUDIT-005] keeps concurrent signals tied to their own RR throughout enrichment", func() {
	ns := createTestNamespace(ctx, "sp-logs")
	DeferCleanup(deleteTestNamespace, ns)
	out := controllerOutput.Start()
	objects := make(map[string]string)
	for range 2 {
		pod := createTestPod(ns, "worker-"+uuid.NewString(), nil, nil)
		Eventually(func() error {
			return k8sManager.GetClient().Get(ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{})
		}, timeout, interval).Should(Succeed())
		target := spv1.ResourceIdentifier{Kind: "Pod", Namespace: ns, Name: pod.Name}
		fingerprint := GenerateTestFingerprint(pod.Name)
		rr := CreateTestRemediationRequest("rr-"+uuid.NewString(), ns, fingerprint, "critical", target)
		Expect(k8sClient.Create(ctx, rr)).To(Succeed())
		sp := CreateTestSignalProcessingWithParent("sp-"+uuid.NewString(), ns, rr, fingerprint, target)
		Expect(controllerutil.SetControllerReference(rr, sp, k8sManager.GetScheme())).To(Succeed())
		Expect(k8sClient.Create(ctx, sp)).To(Succeed())
		DeferCleanup(deleteAndWait, sp)
		objects[sp.Name] = rr.Name
	}
	for name := range objects {
		Expect(waitForCompletion(name, ns)).To(Succeed())
	}
	out.ExpectJourney(kubelog.ServiceSignalProcessing, objects, "Owner chain built")
	out.ExpectJourney(kubelog.ServiceSignalProcessing, objects, "CustomLabels evaluated")
})
