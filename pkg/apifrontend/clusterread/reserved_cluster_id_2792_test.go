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

package clusterread_test

import (
	"context"
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/clusterread"
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
	"github.com/jordigilh/kubernaut/pkg/fleet/registry"
)

// Issue #2792: "local" is the reserved hub-local sentinel in the Console read
// contract (DD-AF-018) and is not a fleet cluster identity. A fleet read that
// references the sentinel must fail closed with an explicit reserved-identity
// reason — it must never resolve to a fleet registry record (AC-4: no identity
// aliasing between the fleet and hub-local identity spaces; SI-10: reserved
// input rejected rather than silently dispatched).
var _ = Describe("reserved hub-local identity (BR-API-021, #2792)", func() {
	var auditor *recordingAuditor2792

	BeforeEach(func() {
		auditor = &recordingAuditor2792{}
	})

	It("UT-AF-2792-001 [BR-API-021, AC-4, SI-10]: fails closed unavailable when the exact read references the reserved hub-local sentinel, even if a colliding registry record exists", func() {
		source := &stubRegistry2792{ready: true, clusters: []registry.ClusterInfo{{
			ID:              "local",
			RegistrationUID: "uid-local",
			Namespace:       "kubernaut-system",
		}}}
		svc, err := clusterread.NewService(clusterread.Dependencies{
			Registry:   source,
			Authorizer: allowAuthorizer2792(clusterread.ListCapability, clusterread.GetCapability),
			Auditor:    auditor,
		})
		Expect(err).NotTo(HaveOccurred())

		detail, err := svc.GetCluster(context.Background(), user2792("alice"), "local")
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, clusterread.ErrInvalidClusterID)).To(BeTrue())
		Expect(err.Error()).To(ContainSubstring("reserved"))
		Expect(detail.State).To(Equal(inventory.StateUnavailable))
	})

	It("UT-AF-2792-002 [BR-API-021, AC-4]: fails the fleet list closed when the registry carries a colliding reserved record, never silently omitting it", func() {
		source := &stubRegistry2792{ready: true, clusters: []registry.ClusterInfo{
			{ID: "local", RegistrationUID: "uid-local", Namespace: "kubernaut-system"},
			{ID: "prod-east", RegistrationUID: "uid-east", Namespace: "kubernaut-system"},
		}}
		svc, err := clusterread.NewService(clusterread.Dependencies{
			Registry:   source,
			Authorizer: allowAuthorizer2792(clusterread.ListCapability, clusterread.GetCapability),
			Auditor:    auditor,
		})
		Expect(err).NotTo(HaveOccurred())

		page, err := svc.ListClusters(context.Background(), user2792("alice"))
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, registry.ErrReservedClusterID)).To(BeTrue(),
			"the typed sentinel must survive StateError wrapping (no message-text matching)")
		Expect(err.Error()).To(ContainSubstring("reserved"))
		Expect(page.State).To(Equal(inventory.StateUnavailable))
	})
})

type recordingAuditor2792 struct {
	events []audit.Event
}

func (a *recordingAuditor2792) Emit(_ context.Context, event *audit.Event) {
	a.events = append(a.events, *event)
}

type stubRegistry2792 struct {
	ready    bool
	clusters []registry.ClusterInfo
}

func (s *stubRegistry2792) Ready() bool { return s.ready }

func (s *stubRegistry2792) List() []registry.ClusterInfo { return s.clusters }

func (s *stubRegistry2792) Get(id string) (registry.ClusterInfo, bool) {
	for _, info := range s.clusters {
		if info.ID == id {
			return info, true
		}
	}
	return registry.ClusterInfo{}, false
}

func allowAuthorizer2792(capabilities ...string) *capabilityAuthorizer2792 {
	allowed := map[string]bool{}
	for _, capability := range capabilities {
		allowed[capability] = true
	}
	return &capabilityAuthorizer2792{allowed: allowed}
}

type capabilityAuthorizer2792 struct {
	allowed map[string]bool
}

func (a *capabilityAuthorizer2792) Check(_ context.Context, _ string, _ []string, capability string) (bool, error) {
	return a.allowed[capability], nil
}

func user2792(name string) *auth.UserIdentity {
	return &auth.UserIdentity{Username: name, Groups: []string{"sre"}}
}
