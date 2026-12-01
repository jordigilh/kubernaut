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

package processing_test

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/sony/gobreaker/v2"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	remediationv1alpha1 "github.com/jordigilh/kubernaut/api/remediation/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/gateway/config"
	"github.com/jordigilh/kubernaut/pkg/gateway/k8s"
	"github.com/jordigilh/kubernaut/pkg/gateway/metrics"
	"github.com/jordigilh/kubernaut/pkg/gateway/processing"
	"github.com/jordigilh/kubernaut/pkg/gateway/types"
)

// Issue #2718: production wires CRDCreator to the circuit-breaker client,
// whose CreateRemediationRequest used to turn a 409 into nil. The caller then
// counted status="created" for an object it never wrote. These specs drive
// the production wiring (CRDCreator -> ClientWithCircuitBreaker -> fake that
// answers 409) and check the outcome is reported as a reuse, while the
// breaker still doesn't count the 409 as a failure
// (BR-GATEWAY-CIRCUIT-BREAKER-IDEMPOTENT-FIX v3.0).
var _ = Describe("Issue #2718: AlreadyExists through the circuit-breaker client", func() {
	var (
		ctx         context.Context
		metricsInst *metrics.Metrics
		createCalls *atomic.Int32
		cbClient    *k8s.ClientWithCircuitBreaker
	)

	BeforeEach(func() {
		ctx = context.Background()
		metricsInst = metrics.NewMetricsWithRegistry(prometheus.NewRegistry())
		createCalls = &atomic.Int32{}

		fakeClient := fake.NewClientBuilder().
			WithScheme(buildScheme()).
			WithInterceptorFuncs(interceptor.Funcs{
				Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
					createCalls.Add(1)
					return apierrors.NewAlreadyExists(
						schema.GroupResource{Group: "remediation.kubernaut.ai", Resource: "remediationrequests"},
						obj.GetName())
				},
			}).
			Build()
		cbClient = k8s.NewClientWithCircuitBreaker(k8s.NewClient(fakeClient), metricsInst)
	})

	It("[UT-GW-2718-001] counts status=\"reused\" instead of \"created\" and reports CreateOutcomeReused", func() {
		retries := &atomic.Int32{}
		observer := &recordingRetryObserver{onRetry: func(context.Context, *types.NormalizedSignal, int, error) {
			retries.Add(1)
		}}
		creator := processing.NewCRDCreator(cbClient, logr.Discard(), metricsInst, nil, observer, "kubernaut-system")
		signal := newTestSignal("fp-2718-reused-0001", "CollisionAlert")
		signal.Source = "alertmanager"

		rr, outcome, err := creator.CreateRemediationRequest(ctx, signal)

		Expect(err).ToNot(HaveOccurred(), "a 409 is reported through the outcome, not as an error")
		Expect(outcome).To(Equal(processing.CreateOutcomeReused),
			"caller must be able to tell a 409 apart from a real creation")
		Expect(rr).ToNot(BeNil())
		Expect(rr.Name).To(HavePrefix("rr-fp-2718-reus"), "RR must point at the existing object's name")
		Expect(rr.Namespace).To(Equal("kubernaut-system"))

		Expect(testutil.ToFloat64(metricsInst.CRDsCreatedTotal.WithLabelValues("alertmanager", "reused"))).To(Equal(1.0))
		Expect(testutil.ToFloat64(metricsInst.CRDsCreatedTotal.WithLabelValues("alertmanager", "created"))).To(Equal(0.0),
			"a 409 must not be counted as a created CRD")
		Expect(testutil.ToFloat64(metricsInst.CRDCreationErrors.WithLabelValues("k8s_api_error"))).To(Equal(0.0),
			"a 409 is not a creation failure either")
		Expect(createCalls.Load()).To(Equal(int32(1)), "409 is not retryable")
		Expect(retries.Load()).To(Equal(int32(0)), "no gateway.crd.failed retry audit for a 409")
	})

	It("[UT-GW-2718-002] keeps the breaker closed when every create returns 409", func() {
		for i := 0; i < 20; i++ {
			rr := &remediationv1alpha1.RemediationRequest{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("rr-collision-%d", i), Namespace: "kubernaut-system"},
			}
			err := cbClient.CreateRemediationRequest(ctx, rr)
			Expect(errors.Is(err, k8s.ErrRemediationRequestAlreadyExists)).To(BeTrue())
			Expect(apierrors.IsAlreadyExists(err)).To(BeTrue(), "original 409 must stay in the error chain")
		}
		Expect(cbClient.State()).To(Equal(gobreaker.StateClosed),
			"BR-GATEWAY-CIRCUIT-BREAKER-IDEMPOTENT-FIX v3.0: 409 must not count as a breaker failure")
		Expect(createCalls.Load()).To(Equal(int32(20)), "breaker must not short-circuit calls")
	})

	It("[UT-GW-2718-004] treats a 409 on a retry as its own earlier write, not a reuse", func() {
		// Attempt 1 persists the RR but the call fails with a retryable error
		// (e.g. the response is lost); attempt 2 then gets 409 from the store
		// for the name this request just wrote. That RR was created by this
		// request, so the outcome must be Created (BR-GATEWAY-093 FR-03 lists
		// "retry after transient failure, CRD already exists" as idempotent).
		calls := &atomic.Int32{}
		fakeClient := fake.NewClientBuilder().
			WithScheme(buildScheme()).
			WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if calls.Add(1) == 1 {
						// the server stores it, the response never reaches the caller
						// (so the caller's object isn't updated either)
						Expect(c.Create(ctx, obj.DeepCopyObject().(client.Object), opts...)).To(Succeed())
						return apierrors.NewServiceUnavailable("api server overloaded")
					}
					return c.Create(ctx, obj, opts...) // store answers 409 for the name it already holds
				},
			}).
			Build()
		client := k8s.NewClientWithCircuitBreaker(k8s.NewClient(fakeClient), metricsInst)
		retryCfg := &config.RetrySettings{MaxAttempts: 3, InitialBackoff: 10 * time.Millisecond, MaxBackoff: 50 * time.Millisecond}
		creator := processing.NewCRDCreator(client, logr.Discard(), metricsInst, retryCfg, &recordingRetryObserver{}, "kubernaut-system")
		signal := newTestSignal("fp-2718-retry-0001", "RetryAlert")
		signal.Source = "alertmanager"

		rr, outcome, err := creator.CreateRemediationRequest(ctx, signal)

		Expect(err).ToNot(HaveOccurred())
		Expect(outcome).To(Equal(processing.CreateOutcomeCreated),
			"the RR was written by this request's first attempt")
		Expect(calls.Load()).To(Equal(int32(2)))
		stored := &remediationv1alpha1.RemediationRequestList{}
		Expect(fakeClient.List(ctx, stored)).To(Succeed())
		Expect(stored.Items).To(HaveLen(1))
		Expect(rr.Name).To(Equal(stored.Items[0].Name))
		Expect(testutil.ToFloat64(metricsInst.CRDsCreatedTotal.WithLabelValues("alertmanager", "created"))).To(Equal(1.0))
		Expect(testutil.ToFloat64(metricsInst.CRDsCreatedTotal.WithLabelValues("alertmanager", "reused"))).To(Equal(0.0))
	})
})
