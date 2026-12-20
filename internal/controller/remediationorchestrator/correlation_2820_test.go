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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/log"

	eav1 "github.com/jordigilh/kubernaut/api/effectivenessassessment/v1alpha1"
	remediationv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	kubelog "github.com/jordigilh/kubernaut/pkg/log"
	"github.com/jordigilh/kubernaut/pkg/remediationorchestrator/creator"
	rometrics "github.com/jordigilh/kubernaut/pkg/remediationorchestrator/metrics"
	"github.com/jordigilh/kubernaut/test/shared/logschema"
)

var _ = Describe("Remediation log correlation", func() {
	It("UT-RO-2820-010 [BR-LOG-003] keeps one RR name across initialization, approval and assessment", func() {
		s := runtime.NewScheme()
		Expect(remediationv1.AddToScheme(s)).To(Succeed())
		Expect(eav1.AddToScheme(s)).To(Succeed())
		rr := &remediationv1.RemediationRequest{ObjectMeta: metav1.ObjectMeta{Name: "rr-parent", Namespace: "default", UID: "rr-uid"}}
		rar := &remediationv1.RemediationApprovalRequest{ObjectMeta: metav1.ObjectMeta{Name: "approval", Namespace: rr.Namespace}}
		rar.Spec.RemediationRequestRef.Name = rr.Name
		rar.Spec.RemediationRequestRef.Namespace = rr.Namespace
		rar.Status.Decision = remediationv1.ApprovalDecisionApproved
		rar.Status.DecidedBy = "reviewer@example.com"
		rar.Status.DecidedAt = &metav1.Time{Time: time.Now()}
		c := fake.NewClientBuilder().WithScheme(s).WithObjects(rr, rar).WithStatusSubresource(rr, rar).Build()
		metrics := rometrics.NewMetricsWithRegistry(prometheus.NewRegistry())
		r := NewReconciler(ReconcilerDeps{Client: c, APIReader: c, Scheme: s, Metrics: metrics, Recorder: record.NewFakeRecorder(10)})
		var out logschema.Capture
		logger := kubelog.NewControllerLogger(kubelog.Options{ServiceName: kubelog.ServiceRemediationOrchestrator, Output: &out}, zap.NewAtomicLevel())
		reconcileContext := func(name string) context.Context {
			return log.IntoContext(context.Background(), logger.WithValues("name", name, "namespace", rr.Namespace, "reconcileID", "id-"+name))
		}
		_, err := r.Reconcile(reconcileContext(rr.Name), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(rr)})
		Expect(err).NotTo(HaveOccurred())
		store := &cancellationAuditStore{}
		approval := NewRARReconciler(c, c, s, store, metrics)
		_, err = approval.Reconcile(reconcileContext(rar.Name), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(rar)})
		Expect(err).NotTo(HaveOccurred())
		Expect(store.events).To(HaveLen(1))
		Expect(store.events[0].CorrelationID).To(Equal(rr.Name))
		ea := creator.NewEffectivenessAssessmentCreator(c, s, metrics, nil, time.Minute)
		_, err = ea.CreateEffectivenessAssessment(kubelog.WithCorrelationID(reconcileContext(rr.Name), rr.Name), rr, nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		lines := logschema.Lines(out.String())
		for _, msg := range []string{"Initializing new RemediationRequest", "Emitting approval decision audit event", "Approval audit event accepted by audit buffer", "Created EffectivenessAssessment"} {
			Expect(logschema.FindByMessage(lines, msg)).To(HaveLen(1), "%s", msg)
		}
		for _, line := range lines {
			Expect(logschema.CheckLine(line, kubelog.ServiceRemediationOrchestrator)).To(Succeed())
			entry, err := logschema.Decode(line)
			Expect(err).NotTo(HaveOccurred())
			Expect(entry).To(HaveKeyWithValue("correlation_id", rr.Name))
			Expect(entry).NotTo(HaveKey("correlationID"))
		}
	})
})
