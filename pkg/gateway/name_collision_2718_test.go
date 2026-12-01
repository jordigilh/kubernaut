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

package gateway_test

import (
	"context"
	"os"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	remediationv1alpha1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	gatewaypkg "github.com/jordigilh/kubernaut/pkg/gateway"
	"github.com/jordigilh/kubernaut/pkg/gateway/config"
	"github.com/jordigilh/kubernaut/pkg/gateway/metrics"
	testmocks "github.com/jordigilh/kubernaut/test/shared/mocks"
)

// Issue #2718: drives ProcessSignal through the real NewServerForTesting
// wiring (CRDCreator -> ClientWithCircuitBreaker -> fake K8s client) with a
// Create that collides with an RR already holding the generated name. The
// signal must be reported as a duplicate of that RR: status="reused" metric,
// gateway.signal.deduplicated audit, and no gateway.crd.created.
var _ = Describe("Issue #2718: RR name collision through ProcessSignal", func() {
	const testNamespace = "kubernaut-system"

	It("[UT-GW-2718-003] reports a 409 on create as a duplicate, not a created CRD", func() {
		ctx := context.Background()

		// The interceptor plays "another RR already owns this name": it stores
		// an RR under the generated name, then answers the create with 409.
		gwServer, k8sClient, metricsInst, auditStore := newCollisionTestServer(testNamespace,
			func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				rr, ok := obj.(*remediationv1alpha1.RemediationRequest)
				if !ok {
					return c.Create(ctx, obj, opts...)
				}
				existing := rr.DeepCopy()
				existing.Spec.SignalFingerprint = "fingerprint-of-the-older-rr"
				Expect(c.Create(ctx, existing)).To(Succeed())
				existing.Status.Deduplication = &remediationv1alpha1.DeduplicationStatus{OccurrenceCount: 4}
				Expect(c.Status().Update(ctx, existing)).To(Succeed())
				return apierrors.NewAlreadyExists(
					schema.GroupResource{Group: "remediation.kubernaut.ai", Resource: "remediationrequests"},
					rr.Name)
			})

		signal, err := parsePrometheusSignal(ctx, testNamespace, "NameCollision2718", "payment-api-2718")
		Expect(err).ToNot(HaveOccurred())

		response, err := gwServer.ProcessSignal(ctx, signal)
		Expect(err).ToNot(HaveOccurred())
		Expect(response.Status).To(Equal(gatewaypkg.StatusDeduplicated),
			"nothing was created, so the signal must not be reported as created")

		rrList := &remediationv1alpha1.RemediationRequestList{}
		Expect(k8sClient.List(ctx, rrList, client.InNamespace(testNamespace))).To(Succeed())
		Expect(rrList.Items).To(HaveLen(1))
		Expect(response.RemediationRequestName).To(Equal(rrList.Items[0].Name))
		Expect(rrList.Items[0].Spec.SignalFingerprint).To(Equal("fingerprint-of-the-older-rr"),
			"the stored RR is the pre-existing one, not an overwrite")
		Expect(rrList.Items[0].Status.Deduplication).To(HaveField("OccurrenceCount", int32(5)),
			"occurrence must be recorded on the existing RR")

		Expect(testutil.ToFloat64(metricsInst.CRDsCreatedTotal.WithLabelValues(signal.Source, "reused"))).To(Equal(1.0))
		Expect(testutil.ToFloat64(metricsInst.CRDsCreatedTotal.WithLabelValues(signal.Source, "created"))).To(Equal(0.0))

		Expect(auditStore.GetEventsByType(gatewaypkg.EventTypeCRDCreated)).To(BeEmpty(),
			"gateway.crd.created must not be emitted for an RR the gateway didn't create")
		dedupEvents := auditStore.GetEventsByType(gatewaypkg.EventTypeSignalDeduplicated)
		Expect(dedupEvents).To(HaveLen(1))
		Expect(dedupEvents[0].CorrelationID).To(Equal(rrList.Items[0].Name))
	})

	It("[UT-GW-2718-005] reports a 409 on a retry of its own write as created", func() {
		ctx := context.Background()

		// First create: the server stores the RR but the call fails with a
		// retryable error. The retry then gets 409 from the store for the
		// name this request just wrote.
		var calls int
		gwServer, k8sClient, metricsInst, auditStore := newCollisionTestServer(testNamespace,
			func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*remediationv1alpha1.RemediationRequest); !ok {
					return c.Create(ctx, obj, opts...)
				}
				calls++
				if calls == 1 {
					Expect(c.Create(ctx, obj.DeepCopyObject().(client.Object), opts...)).To(Succeed())
					return apierrors.NewServiceUnavailable("api server overloaded")
				}
				return c.Create(ctx, obj, opts...)
			})

		signal, err := parsePrometheusSignal(ctx, testNamespace, "RetryAfterWrite2718", "payment-api-2718")
		Expect(err).ToNot(HaveOccurred())

		response, err := gwServer.ProcessSignal(ctx, signal)
		Expect(err).ToNot(HaveOccurred())
		Expect(response.Status).To(Equal(gatewaypkg.StatusCreated),
			"the RR was written by this request, so it must be reported as created")
		Expect(calls).To(Equal(2))

		rrList := &remediationv1alpha1.RemediationRequestList{}
		Expect(k8sClient.List(ctx, rrList, client.InNamespace(testNamespace))).To(Succeed())
		Expect(rrList.Items).To(HaveLen(1))
		Expect(rrList.Items[0].Spec.SignalFingerprint).To(Equal(signal.Fingerprint))
		Expect(rrList.Items[0].Status.Deduplication).To(HaveField("OccurrenceCount", int32(1)),
			"a new RR gets its deduplication status initialized")

		Expect(testutil.ToFloat64(metricsInst.CRDsCreatedTotal.WithLabelValues(signal.Source, "created"))).To(Equal(1.0))
		Expect(testutil.ToFloat64(metricsInst.CRDsCreatedTotal.WithLabelValues(signal.Source, "reused"))).To(Equal(0.0))

		created := auditStore.GetEventsByType(gatewaypkg.EventTypeCRDCreated)
		Expect(created).To(HaveLen(1), "gateway.crd.created must be emitted for an RR this request wrote")
		Expect(created[0].CorrelationID).To(Equal(rrList.Items[0].Name))
		Expect(auditStore.GetEventsByType(gatewaypkg.EventTypeSignalDeduplicated)).To(BeEmpty())
	})
})

// newCollisionTestServer wires NewServerForTesting (CRDCreator ->
// ClientWithCircuitBreaker -> fake K8s client) with the given Create interceptor.
func newCollisionTestServer(namespace string, create func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error) (*gatewaypkg.Server, client.Client, *metrics.Metrics, *testmocks.MockAuditStore) {
	scheme := runtime.NewScheme()
	Expect(remediationv1alpha1.AddToScheme(scheme)).To(Succeed())
	Expect(corev1.AddToScheme(scheme)).To(Succeed())

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}).
		WithStatusSubresource(&remediationv1alpha1.RemediationRequest{}).
		WithIndex(&remediationv1alpha1.RemediationRequest{}, "spec.signalFingerprint",
			func(obj client.Object) []string {
				return []string{obj.(*remediationv1alpha1.RemediationRequest).Spec.SignalFingerprint}
			}).
		WithInterceptorFuncs(interceptor.Funcs{Create: create}).
		Build()

	metricsInst := metrics.NewMetricsWithRegistry(prometheus.NewRegistry())
	auditStore := testmocks.NewMockAuditStore()

	Expect(os.Setenv("KUBERNAUT_CONTROLLER_NAMESPACE", namespace)).To(Succeed())
	cfg := &config.ServerConfig{
		Server: config.ServerSettings{ListenAddr: "127.0.0.1:0"},
		Processing: config.ProcessingSettings{
			Deduplication: config.DeduplicationSettings{CooldownPeriod: 300 * time.Second},
			Retry:         config.RetrySettings{MaxAttempts: 3, InitialBackoff: 10 * time.Millisecond, MaxBackoff: 50 * time.Millisecond},
		},
	}
	cfg.Server.TLS.CertDir = gatewayTestCertDir()
	gwServer, err := gatewaypkg.NewServerForTesting(gatewaypkg.ServerTestDeps{
		Config: cfg, Logger: logr.Discard(), MetricsInstance: metricsInst,
		CtrlClient: k8sClient, AuditStore: auditStore, ScopeChecker: &mockScopeChecker{managed: true},
	})
	Expect(err).ToNot(HaveOccurred())
	return gwServer, k8sClient, metricsInst, auditStore
}
