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

package enricher_test

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	signalprocessingv1 "github.com/jordigilh/kubernaut/api/signalprocessing/v1alpha1"
	"github.com/jordigilh/kubernaut/pkg/fleet"
	spmetrics "github.com/jordigilh/kubernaut/pkg/signalprocessing/metrics"

	"github.com/jordigilh/kubernaut/pkg/signalprocessing/enricher"
)

// Issue #2792 (DD-AF-022): a fleet-cluster signal must never be enriched
// against the hub cluster. Previously, a non-empty ClusterID with no reader
// factory silently fell through to hub-local enrichment (wrong-cluster data);
// the reserved hub-local sentinel keeps identifying the hub.
var _ = Describe("K8sEnricher cluster identity fail-close (#2792)", func() {
	var (
		ctx         context.Context
		localScheme *runtime.Scheme
		localClient client.Client
		m           *spmetrics.Metrics
	)

	BeforeEach(func() {
		ctx = context.Background()
		localScheme = runtime.NewScheme()
		Expect(corev1.AddToScheme(localScheme)).To(Succeed())
		Expect(appsv1.AddToScheme(localScheme)).To(Succeed())
		localClient = fake.NewClientBuilder().WithScheme(localScheme).WithObjects(
			&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "api-server", Namespace: "prod"}},
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "prod"}},
		).Build()
		reg := prometheus.NewRegistry()
		m = spmetrics.NewMetricsWithRegistry(reg)
	})

	newEnricher := func() *enricher.K8sEnricher {
		logger := zap.New(zap.UseDevMode(true))
		return enricher.NewK8sEnricher(localClient, nil, logger, m, 5*time.Second, 30*time.Second)
	}

	deploySignal := func(clusterID string) *signalprocessingv1.SignalData {
		return &signalprocessingv1.SignalData{
			ClusterID: clusterID,
			TargetResource: signalprocessingv1.ResourceIdentifier{
				APIVersion: "apps/v1",
				Kind:       "Deployment",
				Name:       "api-server",
				Namespace:  "prod",
			},
		}
	}

	It("UT-SP-2792-001 [BR-INTEGRATION-054, AC-4]: fails closed for a fleet-cluster signal when no reader factory is configured", func() {
		e := newEnricher() // no SetReaderFactory: local-only deployment
		_, err := e.Enrich(ctx, deploySignal("prod-east-1"))
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("prod-east-1"))
		Expect(err.Error()).To(ContainSubstring("refusing hub-cluster enrichment"))
	})

	It("UT-SP-2792-002 [BR-INTEGRATION-054, AC-4]: fails closed for the legacy local sentinel — only the empty identity is the hub", func() {
		e := newEnricher() // no SetReaderFactory: local-only deployment
		_, err := e.Enrich(ctx, deploySignal(fleet.ReservedHubClusterID))
		Expect(err).To(HaveOccurred(),
			"the legacy local sentinel is an ordinary fleet identity under the empty-identity hub contract (DD-AF-022 v2)")
		Expect(err.Error()).To(ContainSubstring("refusing hub-cluster enrichment"))
	})
})
