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

package signalprocessing_test

import (
	"context"
	"errors"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	rrv1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	spv1 "github.com/jordigilh/kubernaut/api/signalprocessing/v1alpha1"
	controller "github.com/jordigilh/kubernaut/internal/controller/signalprocessing"
	kubelog "github.com/jordigilh/kubernaut/pkg/log"
	"github.com/jordigilh/kubernaut/pkg/signalprocessing/audit"
	"github.com/jordigilh/kubernaut/pkg/signalprocessing/enricher"
	"github.com/jordigilh/kubernaut/pkg/signalprocessing/evaluator"
	"github.com/jordigilh/kubernaut/pkg/signalprocessing/metrics"
	"github.com/jordigilh/kubernaut/pkg/signalprocessing/status"
	"github.com/jordigilh/kubernaut/test/shared/logschema"
)

var _ = Describe("UT-SP-2820-010 [BR-LOG-003] SignalProcessing correlation", func() {
	var sp *spv1.SignalProcessing
	var scheme *runtime.Scheme
	var output *logschema.Capture
	var ctx context.Context
	const service = kubelog.ServiceSignalProcessing
	const parent = "rr-orders"

	BeforeEach(func() {
		scheme = runtime.NewScheme()
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		Expect(rrv1.AddToScheme(scheme)).To(Succeed())
		Expect(spv1.AddToScheme(scheme)).To(Succeed())
		sp = &spv1.SignalProcessing{ObjectMeta: metav1.ObjectMeta{Name: "sp-42", Namespace: "system", Generation: 1}}
		sp.Spec.RemediationRequestRef = spv1.ObjectReference{Name: parent, Namespace: sp.Namespace, UID: "parent-uid"}
		sp.Spec.Signal.TargetResource = spv1.ResourceIdentifier{Namespace: "orders", Kind: "Pod", Name: "worker"}
		sp.Status.Phase = spv1.PhaseEnriching
		output = &logschema.Capture{}
		logger := kubelog.NewControllerLogger(kubelog.Options{ServiceName: service, Output: output}, zap.NewAtomicLevelAt(zap.DebugLevel))
		ctx = log.IntoContext(context.Background(), logger.WithValues("name", sp.Name, "namespace", sp.Namespace, "reconcileID", "reconcile-42"))
	})

	checkLines := func(messages ...string) {
		GinkgoHelper()
		lines := logschema.Lines(output.String())
		for _, message := range messages {
			Expect(logschema.FindByMessage(lines, message)).NotTo(BeEmpty(), message)
		}
		for _, line := range lines {
			Expect(logschema.CheckLine(line, service)).To(Succeed())
			entry, err := logschema.Decode(line)
			Expect(err).NotTo(HaveOccurred())
			switch entry["message"] {
			case "Policy loaded", "Reconciling SignalProcessing":
				Expect(entry).NotTo(HaveKey("correlation_id"))
			default:
				Expect(entry).To(HaveKeyWithValue("correlation_id", parent), line)
				Expect(entry).To(HaveKeyWithValue("reconcileID", "reconcile-42"))
				Expect(entry).To(HaveKeyWithValue("name", sp.Name))
			}
		}
	}

	It("tags the cancellation error when an orphan cannot acknowledge the stop", func() {
		rr := &rrv1.RemediationRequest{ObjectMeta: metav1.ObjectMeta{Name: parent, Namespace: sp.Namespace, UID: "parent-uid"}}
		Expect(controllerutil.SetControllerReference(rr, sp, scheme)).To(Succeed())
		failure := errors.New("status unavailable")
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sp).WithStatusSubresource(sp).
			WithInterceptorFuncs(interceptor.Funcs{SubResourceUpdate: func(_ context.Context, _ client.Client, sub string, _ client.Object, _ ...client.SubResourceUpdateOption) error {
				Expect(sub).To(Equal("status"))
				return failure
			}}).Build()
		r := controller.SignalProcessingReconciler{Client: c}
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sp)})
		Expect(err).To(MatchError(failure))
		checkLines("Reconciling SignalProcessing", "Failed to acknowledge parent cancellation")
	})

	DescribeTable("propagates into enrichment, Rego and audit errors", func(hasPod bool, expected string) {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "orders"}}
		builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sp, ns).WithStatusSubresource(sp)
		if hasPod {
			builder.WithObjects(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: ns.Name}})
		}
		c := builder.Build()
		m := metrics.NewMetricsWithRegistry(prometheus.NewRegistry())
		logger := kubelog.NewControllerLogger(kubelog.Options{ServiceName: service, Output: output}, zap.NewAtomicLevel())
		policy := evaluator.New("", logger)
		Expect(policy.LoadPolicy("package signalprocessing\nimport rego.v1\ndefault labels := {}")).To(Succeed())
		store := &MockAuditStore{StoreError: errors.New("audit unavailable")}
		r := controller.SignalProcessingReconciler{
			Client: c, Metrics: m, StatusManager: status.NewManager(c, c),
			PolicyEvaluator: policy, K8sEnricher: enricher.NewK8sEnricher(c, c, logger, m, time.Second, time.Minute),
			AuditManager: audit.NewManager(audit.NewAuditClient(store, logger)),
		}
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sp)})
		Expect(err).NotTo(HaveOccurred())
		checkLines("Policy loaded", "Processing Enriching phase", expected, "CustomLabels evaluated", "Failed to write enrichment audit", "Failed to write phase transition audit")

		// A single-event audit echo keeps its own ID even on an untagged caller context.
		sp.Status.Phase = spv1.PhaseCompleted
		Expect(r.AuditManager.RecordCompletion(ctx, sp)).To(Succeed())
		lines := logschema.Lines(output.String())
		Expect(logschema.FindByMessage(lines, "Failed to write audit event")).To(ConsistOf(And(HaveKeyWithValue("correlation_id", parent), Not(HaveKey("reconcileID")))))
	}, Entry("owner traversal", true, "Owner chain built"), Entry("missing pod", false, "Target pod not found, entering degraded mode"))
})
