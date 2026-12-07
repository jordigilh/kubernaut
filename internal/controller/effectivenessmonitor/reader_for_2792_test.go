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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/jordigilh/kubernaut/pkg/fleet"
)

// Issue #2792 (DD-AF-022): a fleet-routed target must never be read against
// the hub cluster when fleet federation is disabled. The nil-factory branch
// previously returned the hub targetReader for ANY cluster ID — the exact
// wrong-cluster fail-open class the cmd wiring itself documents.
var _ = Describe("Reconciler.ReaderFor hub/fleet identity resolution (#2792)", func() {
	var (
		ctx     context.Context
		r       *Reconciler
		localRD client.Reader
	)

	BeforeEach(func() {
		ctx = context.Background()
		localRD = fake.NewClientBuilder().WithObjects(&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "hub-pod", Namespace: "hub-ns"},
		}).Build()
		r = &Reconciler{targetReader: localRD}
	})

	It("UT-EM-2792-001 [BR-FLEET-054, AC-4]: returns the hub reader for an empty cluster identity", func() {
		reader, err := r.ReaderFor(ctx, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(reader).To(Equal(localRD))
	})

	It("UT-EM-2792-002 [BR-FLEET-054, AC-4]: fails closed for the legacy local sentinel — only the empty identity is the hub", func() {
		reader, err := r.ReaderFor(ctx, fleet.ReservedHubClusterID)
		Expect(err).To(HaveOccurred(),
			"the legacy local sentinel is an ordinary fleet identity under the empty-identity hub contract (DD-AF-022 v2)")
		Expect(err.Error()).To(ContainSubstring(fleet.ReservedHubClusterID))
		Expect(reader).To(BeNil())
	})

	It("UT-EM-2792-003 [BR-FLEET-054, AC-4]: fails closed for a fleet cluster identity when no reader factory is configured", func() {
		reader, err := r.ReaderFor(ctx, "prod-east")
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("prod-east"))
		Expect(reader).To(BeNil())
	})

	It("UT-EM-2792-004 [BR-FLEET-054, AC-4]: delegates a fleet cluster identity to the configured factory", func() {
		r.SetReaderFactory(fleet.ReaderFactoryFunc(func(_ context.Context, clusterID string) (client.Reader, error) {
			Expect(clusterID).To(Equal("prod-east"))
			return localRD, nil
		}))
		reader, err := r.ReaderFor(ctx, "prod-east")
		Expect(err).NotTo(HaveOccurred())
		Expect(reader).To(Equal(localRD))
	})
})
