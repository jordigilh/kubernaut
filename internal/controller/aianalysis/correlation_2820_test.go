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

package aianalysis_test

import (
	"context"
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/zap"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	aav1 "github.com/jordigilh/kubernaut/api/aianalysis/v1alpha1"
	rrv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	controller "github.com/jordigilh/kubernaut/internal/controller/aianalysis"
	kubelog "github.com/jordigilh/kubernaut/pkg/log"
	"github.com/jordigilh/kubernaut/test/shared/logschema"
)

var _ = Describe("AIAnalysis correlation", func() {
	It("UT-AA-2820-010 [BR-LOG-003] binds the parent after lookup, including cancellation and deletion", func() {
		s := runtime.NewScheme()
		Expect(rrv1.AddToScheme(s)).To(Succeed())
		Expect(aav1.AddToScheme(s)).To(Succeed())
		parent := &rrv1.RemediationRequest{ObjectMeta: metav1.ObjectMeta{Name: "rr-parent", Namespace: "system", UID: "rr-parent-uid"}}
		child := &aav1.AIAnalysis{ObjectMeta: metav1.ObjectMeta{Name: "orphaned-analysis", Namespace: parent.Namespace}}
		child.Spec.RemediationRequestRef.Name = parent.Name
		child.Spec.RemediationRequestRef.Namespace = parent.Namespace
		child.Spec.RemediationRequestRef.UID = parent.UID
		Expect(controllerutil.SetControllerReference(parent, child, s)).To(Succeed())
		deleting := child.DeepCopy()
		deleting.Name = "deleting-analysis"
		deleting.OwnerReferences = nil
		deleting.Finalizers = []string{controller.FinalizerName}
		now := metav1.Now()
		deleting.DeletionTimestamp = &now

		failure := errors.New("status update failed")
		c := fake.NewClientBuilder().WithScheme(s).WithObjects(child, deleting).WithStatusSubresource(child).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourceUpdate: func(_ context.Context, _ client.Client, sub string, obj client.Object, _ ...client.SubResourceUpdateOption) error {
					Expect(sub).To(Equal("status"))
					Expect(obj.GetName()).To(Equal(child.Name))
					return failure
				},
			}).Build()
		var out logschema.Capture
		logger := kubelog.NewControllerLogger(kubelog.Options{ServiceName: kubelog.ServiceAIAnalysis, Output: &out}, zap.NewAtomicLevel())
		r := &controller.AIAnalysisReconciler{Client: c, Log: logger}
		reconcile := func(name string) error {
			ctx := log.IntoContext(context.Background(), logger.WithValues("name", name, "namespace", parent.Namespace, "reconcileID", "test-"+name))
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name, Namespace: parent.Namespace}})
			return err
		}
		Expect(reconcile(child.Name)).To(MatchError(failure))
		Expect(reconcile(deleting.Name)).To(Succeed())
		Expect(reconcile("not-found")).To(Succeed())

		lines := logschema.Lines(out.String())
		Expect(logschema.FindByMessage(lines, "Failed to acknowledge AIAnalysis parent cancellation")).To(HaveLen(1))
		Expect(logschema.FindByMessage(lines, "Handling AIAnalysis deletion")).To(HaveLen(1))
		Expect(logschema.FindByMessage(lines, "Failed to acknowledge AIAnalysis parent cancellation")).To(ConsistOf(HaveKeyWithValue("correlation_id", parent.Name)))
		Expect(logschema.FindByMessage(lines, "AIAnalysis lookup failed")).To(ConsistOf(HaveKeyWithValue("name", "not-found")))
		for _, line := range lines {
			Expect(logschema.CheckLine(line, kubelog.ServiceAIAnalysis)).To(Succeed())
			entry, err := logschema.Decode(line)
			Expect(err).NotTo(HaveOccurred())
			if entry["name"] == "not-found" {
				Expect(entry).NotTo(HaveKey("correlation_id"))
				continue
			}
			Expect(entry).To(HaveKeyWithValue("correlation_id", parent.Name))
			Expect(entry["name"]).To(BeElementOf(child.Name, deleting.Name))
			Expect(entry["reconcileID"]).To(Equal("test-" + entry["name"].(string)))
		}
	})
})
