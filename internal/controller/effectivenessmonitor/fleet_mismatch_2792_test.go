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

package controller

import (
	"context"
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	eav1 "github.com/jordigilh/kubernaut/api/effectivenessassessment/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/fleet"
)

// Issue #2792 (DD-AF-022): a fleet-routed EffectivenessAssessment on a
// fleet-disabled deployment is a permanent configuration mismatch. It must
// surface as a terminal PhaseFailed assessment (visible in EA status) instead
// of an endless requeue with only controller logs.
var _ = Describe("EffectivenessAssessment fleet identity mismatch (#2792)", func() {
	It("UT-EM-2792-005 [BR-FLEET-054, AC-4]: fails the assessment terminal when a fleet-routed EA has no fleet reader factory", func() {
		scheme := runtime.NewScheme()
		Expect(eav1.AddToScheme(scheme)).To(Succeed())

		ea := &eav1.EffectivenessAssessment{
			ObjectMeta: metav1.ObjectMeta{Name: "ea-fleet-mismatch", Namespace: "system"},
			Spec:       eav1.EffectivenessAssessmentSpec{CorrelationID: "rr-fleet-mismatch", ClusterID: "prod-east"},
			Status:     eav1.EffectivenessAssessmentStatus{Phase: eav1.PhasePending},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).
			WithStatusSubresource(ea).
			WithObjects(ea).Build()
		// No SetReaderFactory: fleet federation disabled.
		reconciler := NewReconciler(ReconcilerDeps{
			Client: c, APIReader: c, Scheme: scheme,
			Recorder: record.NewFakeRecorder(10),
		}, DefaultReconcilerConfig())

		_, err := reconciler.Reconcile(context.Background(), ctrl.Request{
			NamespacedName: types.NamespacedName{Name: ea.Name, Namespace: ea.Namespace},
		})
		Expect(err).NotTo(HaveOccurred(),
			"a permanent configuration mismatch is terminal, not a requeued error")

		var got eav1.EffectivenessAssessment
		Expect(c.Get(context.Background(), client.ObjectKeyFromObject(ea), &got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(eav1.PhaseFailed),
			"the mismatch must surface in EA status, not only in controller logs")
		Expect(got.Status.AssessmentReason).To(Equal(eav1.AssessmentReasonUnrecoverable))
		Expect(got.Status.Message).To(ContainSubstring("prod-east"))
	})

	It("UT-EM-2792-006 [BR-FLEET-054, AC-4]: keeps transient factory errors retryable — only the permanent fleet-disabled mismatch is terminal", func() {
		scheme := runtime.NewScheme()
		Expect(eav1.AddToScheme(scheme)).To(Succeed())

		ea := &eav1.EffectivenessAssessment{
			ObjectMeta: metav1.ObjectMeta{Name: "ea-fleet-transient", Namespace: "system"},
			Spec:       eav1.EffectivenessAssessmentSpec{CorrelationID: "rr-fleet-transient", ClusterID: "prod-east"},
			Status:     eav1.EffectivenessAssessmentStatus{Phase: eav1.PhasePending},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).
			WithStatusSubresource(ea).
			WithObjects(ea).Build()
		reconciler := NewReconciler(ReconcilerDeps{
			Client: c, APIReader: c, Scheme: scheme,
			Recorder: record.NewFakeRecorder(10),
		}, DefaultReconcilerConfig())
		// Factory configured but erroring (dead session / gateway blip):
		// retryable, never terminal.
		reconciler.SetReaderFactory(fleet.ReaderFactoryFunc(func(_ context.Context, _ string) (client.Reader, error) {
			return nil, errors.New("MCP session not available (gateway disconnected)")
		}))

		result, err := reconciler.Reconcile(context.Background(), ctrl.Request{
			NamespacedName: types.NamespacedName{Name: ea.Name, Namespace: ea.Namespace},
		})
		Expect(err).To(HaveOccurred(),
			"a transient factory error must surface as a requeued error, not a terminal failure")
		// Documentation-only: controller-runtime derives its backoff from the
		// returned error; the load-bearing assertions are the error and the
		// unchanged phase below.
		Expect(result.RequeueAfter).To(BeNumerically(">", 0))

		var got eav1.EffectivenessAssessment
		Expect(c.Get(context.Background(), client.ObjectKeyFromObject(ea), &got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(eav1.PhasePending),
			"a transient gateway failure must not permanently fail the assessment")
	})
})
