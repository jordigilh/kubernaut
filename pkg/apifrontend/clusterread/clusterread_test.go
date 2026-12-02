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
	"encoding/json"
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/clusterread"
	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
	"github.com/jordigilh/kubernaut/pkg/fleet/registry"
)

// stubRegistry is an in-memory RegistrySource double.
type stubRegistry struct {
	clusters []registry.ClusterInfo
	ready    bool
}

func (s *stubRegistry) List() []registry.ClusterInfo { return s.clusters }
func (s *stubRegistry) Get(clusterID string) (registry.ClusterInfo, bool) {
	for _, info := range s.clusters {
		if info.ID == clusterID {
			return info, true
		}
	}
	return registry.ClusterInfo{}, false
}
func (s *stubRegistry) Ready() bool { return s.ready }

// capabilityAuthorizer records the requested capability and answers from a map.
type capabilityAuthorizer struct {
	allowed map[string]bool
	err     error
	checked []string
}

func (a *capabilityAuthorizer) Check(_ context.Context, _ string, _ []string, capability string) (bool, error) {
	a.checked = append(a.checked, capability)
	if a.err != nil {
		return false, a.err
	}
	return a.allowed[capability], nil
}

type auditRecorder struct{ events []*audit.Event }

func (r *auditRecorder) Emit(_ context.Context, event *audit.Event) {
	r.events = append(r.events, event)
}

func user(name string, serviceAccount bool) *auth.UserIdentity {
	return &auth.UserIdentity{Username: name, IsServiceAccount: serviceAccount}
}

func repeatChar(char byte, count int) string {
	runes := make([]byte, count)
	for i := range runes {
		runes[i] = char
	}
	return string(runes)
}

func allowAuthorizer(capabilities ...string) *capabilityAuthorizer {
	allowed := make(map[string]bool, len(capabilities))
	for _, capability := range capabilities {
		allowed[capability] = true
	}
	return &capabilityAuthorizer{allowed: allowed}
}

var _ = Describe("BR-API-021: Console fleet-registry cluster projection", func() {
	var auditor *auditRecorder

	BeforeEach(func() {
		auditor = &auditRecorder{}
	})

	Describe("ListClusters", func() {
		It("UT-AF-2750-001 [BR-API-021]: projects registry identities with classification and provenance for an authorized caller", func() {
			source := &stubRegistry{ready: true, clusters: []registry.ClusterInfo{
				{ID: "prod-east", Labels: map[string]string{"environment": "production"}},
				{ID: "prod-west", Labels: map[string]string{"environment": "production"}},
			}}
			svc, err := clusterread.NewService(clusterread.Dependencies{
				Registry: source, Authorizer: allowAuthorizer(clusterread.ListCapability), Auditor: auditor,
			})
			Expect(err).NotTo(HaveOccurred())

			page, err := svc.ListClusters(context.Background(), user("alice", false))
			Expect(err).NotTo(HaveOccurred())
			Expect(page.State).To(Equal(inventory.StateSuccess))
			Expect(page.Source).To(Equal("fleet-cluster-registry"))
			Expect(page.Topology).To(Equal("fleet"))
			Expect(page.Completeness).To(Equal(inventory.CompletenessComplete))
			Expect(page.Freshness.State).To(Equal(inventory.FreshnessFresh))
			Expect(page.ObservedAt).NotTo(BeZero())
			Expect(page.Items).To(HaveLen(2))
			Expect(page.Items[0].ClusterID).To(Equal("prod-east"))
			Expect(*page.Items[0].Classification).To(Equal("production"))
			// Identity/classification only: the operational set is recorded
			// as explicitly unassessed, never inferred.
			Expect(page.Items[0].MissingFields).To(ConsistOf("provider", "kubernetes_version", "node_count", "last_seen", "health"))
		})

		It("UT-AF-2750-002 [BR-API-021]: surfaces an absent classification as an explicit missing field, never a default, while preserving a present-but-empty label value", func() {
			source := &stubRegistry{ready: true, clusters: []registry.ClusterInfo{
				{ID: "spoke-a", Labels: nil},
				{ID: "spoke-b", Labels: map[string]string{"environment": ""}},
			}}
			svc, err := clusterread.NewService(clusterread.Dependencies{
				Registry: source, Authorizer: allowAuthorizer(clusterread.ListCapability), Auditor: auditor,
			})
			Expect(err).NotTo(HaveOccurred())

			page, err := svc.ListClusters(context.Background(), user("alice", false))
			Expect(err).NotTo(HaveOccurred())
			Expect(page.Items).To(HaveLen(2))
			byID := map[string]clusterread.ClusterRecord{}
			for _, item := range page.Items {
				byID[item.ClusterID] = item
			}
			// Absent label: null classification, explicit missing field.
			Expect(byID["spoke-a"].Classification).To(BeNil())
			Expect(byID["spoke-a"].MissingFields).To(ContainElement("classification"))
			// Present-but-empty label value: faithfully reported as an
			// empty classification (key presence decides, not value
			// emptiness) — a fake missing value would be a coercion.
			Expect(byID["spoke-b"].Classification).NotTo(BeNil())
			Expect(*byID["spoke-b"].Classification).To(BeEmpty())
			Expect(byID["spoke-b"].MissingFields).NotTo(ContainElement("classification"))
		})

		It("UT-AF-2750-003 [BR-API-021]: reports a valid empty registry as the empty state, distinct from unavailable", func() {
			svc, err := clusterread.NewService(clusterread.Dependencies{
				Registry: &stubRegistry{ready: true}, Authorizer: allowAuthorizer(clusterread.ListCapability), Auditor: auditor,
			})
			Expect(err).NotTo(HaveOccurred())

			page, err := svc.ListClusters(context.Background(), user("alice", false))
			Expect(err).NotTo(HaveOccurred())
			Expect(page.State).To(Equal(inventory.StateEmpty))
			Expect(page.Items).To(BeEmpty())
			Expect(page.Completeness).To(Equal(inventory.CompletenessComplete))
		})

		It("UT-AF-2750-004 [BR-API-021, AC-6]: fails closed forbidden when the capability is denied", func() {
			svc, err := clusterread.NewService(clusterread.Dependencies{
				Registry: &stubRegistry{ready: true}, Authorizer: &capabilityAuthorizer{allowed: map[string]bool{}}, Auditor: auditor,
			})
			Expect(err).NotTo(HaveOccurred())

			page, err := svc.ListClusters(context.Background(), user("alice", false))
			Expect(err).To(HaveOccurred())
			Expect(page.State).To(Equal(inventory.StateForbidden))
			Expect(page.Items).To(BeEmpty())
		})

		It("UT-AF-2750-005 [BR-API-021, AC-6]: rejects service accounts regardless of capability grants", func() {
			svc, err := clusterread.NewService(clusterread.Dependencies{
				Registry: &stubRegistry{ready: true}, Authorizer: allowAuthorizer(clusterread.ListCapability), Auditor: auditor,
			})
			Expect(err).NotTo(HaveOccurred())

			page, err := svc.ListClusters(context.Background(), user("system:sa", true))
			Expect(err).To(HaveOccurred())
			Expect(page.State).To(Equal(inventory.StateForbidden))
			Expect(auditor.events).To(HaveLen(1))
			Expect(auditor.events[0].Type).To(Equal(audit.EventConsoleClusterListRead))
			Expect(auditor.events[0].Detail["result_state"]).To(Equal("forbidden"))
		})

		It("UT-AF-2750-006 [BR-API-021]: fails closed unavailable when the authorizer errors", func() {
			svc, err := clusterread.NewService(clusterread.Dependencies{
				Registry:   &stubRegistry{ready: true},
				Authorizer: &capabilityAuthorizer{allowed: map[string]bool{clusterread.ListCapability: true}, err: errors.New("sar down")},
				Auditor:    auditor,
			})
			Expect(err).NotTo(HaveOccurred())

			page, err := svc.ListClusters(context.Background(), user("alice", false))
			Expect(err).To(HaveOccurred())
			Expect(page.State).To(Equal(inventory.StateUnavailable))
		})

		It("UT-AF-2750-007 [BR-API-021]: fails closed unavailable when the fleet registry is unwired (fleet topology required)", func() {
			svc, err := clusterread.NewService(clusterread.Dependencies{
				Registry: nil, Authorizer: allowAuthorizer(clusterread.ListCapability), Auditor: auditor,
			})
			Expect(err).NotTo(HaveOccurred())

			page, err := svc.ListClusters(context.Background(), user("alice", false))
			Expect(err).To(HaveOccurred())
			Expect(page.State).To(Equal(inventory.StateUnavailable))
			Expect(page.Items).To(BeEmpty(), "an unwired registry must never degrade to an empty or local answer")
		})

		It("UT-AF-2750-008 [BR-API-021]: fails closed unavailable when the registry has not completed sync, never partial", func() {
			svc, err := clusterread.NewService(clusterread.Dependencies{
				Registry:   &stubRegistry{ready: false, clusters: []registry.ClusterInfo{{ID: "spoke-a"}}},
				Authorizer: allowAuthorizer(clusterread.ListCapability), Auditor: auditor,
			})
			Expect(err).NotTo(HaveOccurred())

			page, err := svc.ListClusters(context.Background(), user("alice", false))
			Expect(err).To(HaveOccurred())
			Expect(page.State).To(Equal(inventory.StateUnavailable))
			Expect(page.Items).To(BeEmpty(), "a not-ready registry must not be served as a partial or empty page")
		})
	})

	Describe("GetCluster", func() {
		var svc *clusterread.Service

		BeforeEach(func() {
			var err error
			svc, err = clusterread.NewService(clusterread.Dependencies{
				Registry: &stubRegistry{ready: true, clusters: []registry.ClusterInfo{
					{ID: "prod-east", Labels: map[string]string{"environment": "production"}},
				}},
				Authorizer: allowAuthorizer(clusterread.GetCapability),
				Auditor:    auditor,
			})
			Expect(err).NotTo(HaveOccurred())
		})

		It("UT-AF-2750-009 [BR-API-021]: returns the exact referenced record with explicitly-unassessed operational metadata", func() {
			detail, err := svc.GetCluster(context.Background(), user("alice", false), "prod-east")
			Expect(err).NotTo(HaveOccurred())
			Expect(detail.State).To(Equal(inventory.StateSuccess))
			Expect(detail.Cluster.ClusterID).To(Equal("prod-east"))
			Expect(*detail.Cluster.Classification).To(Equal("production"))
			Expect(detail.Cluster.MissingFields).To(ConsistOf("provider", "kubernetes_version", "node_count", "last_seen", "health"))
		})

		It("UT-AF-2750-010 [BR-API-021]: fails closed not_found for an unknown reference with no fallback record", func() {
			detail, err := svc.GetCluster(context.Background(), user("alice", false), "no-such-cluster")
			Expect(err).To(HaveOccurred())
			Expect(detail.State).To(Equal(inventory.StateNotFound))
			Expect(detail.Cluster.ClusterID).To(BeEmpty(), "an unknown reference must never fall back to another record or the list")
		})

		It("UT-AF-2750-011 [BR-API-021, SI-10]: rejects a malformed cluster reference as a permanent input defect", func() {
			detail, err := svc.GetCluster(context.Background(), user("alice", false), "Bad Cluster!")
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, clusterread.ErrInvalidClusterID)).To(BeTrue())
			Expect(detail.State).To(Equal(inventory.StateUnavailable))
		})

		It("UT-AF-2750-012 [BR-API-021, AC-4]: fails closed unavailable for a known-looking reference when the registry is not ready", func() {
			notReady, err := clusterread.NewService(clusterread.Dependencies{
				Registry:   &stubRegistry{ready: false, clusters: []registry.ClusterInfo{{ID: "prod-east"}}},
				Authorizer: allowAuthorizer(clusterread.GetCapability),
				Auditor:    auditor,
			})
			Expect(err).NotTo(HaveOccurred())

			detail, err := notReady.GetCluster(context.Background(), user("alice", false), "prod-east")
			Expect(err).To(HaveOccurred())
			Expect(detail.State).To(Equal(inventory.StateUnavailable), "not-ready is not a not_found determination")
		})

		It("UT-AF-2750-013 [BR-API-021, AC-6]: fails closed forbidden when the exact-read capability is denied", func() {
			denied, err := clusterread.NewService(clusterread.Dependencies{
				Registry:   &stubRegistry{ready: true},
				Authorizer: &capabilityAuthorizer{allowed: map[string]bool{}},
				Auditor:    auditor,
			})
			Expect(err).NotTo(HaveOccurred())

			detail, err := denied.GetCluster(context.Background(), user("alice", false), "prod-east")
			Expect(err).To(HaveOccurred())
			Expect(detail.State).To(Equal(inventory.StateForbidden))
		})

		It("UT-AF-2750-014 [BR-API-021, AU-2/AU-3]: emits one typed audit event with the final state and cluster attribution", func() {
			_, err := svc.GetCluster(context.Background(), user("alice", false), "prod-east")
			Expect(err).NotTo(HaveOccurred())
			Expect(auditor.events).To(HaveLen(1))
			Expect(auditor.events[0].Type).To(Equal(audit.EventConsoleClusterGetRead))
			Expect(auditor.events[0].UserID).To(Equal("alice"))
			Expect(auditor.events[0].ClusterID).To(Equal("prod-east"))
			Expect(auditor.events[0].Detail["result_state"]).To(Equal("success"))
		})

		It("UT-AF-2750-016 [BR-API-021, AU-2/AU-3]: records an invalid cluster reference without the cluster identity so the DS payload stays valid", func() {
			// An adversarial overlong reference must still produce the
			// audit record of the rejected attempt, but the cluster_id
			// (bounded at 253 chars by the DS payload schema) is omitted
			// rather than echoed.
			_, err := svc.GetCluster(context.Background(), user("alice", false), repeatChar('a', 300))
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, clusterread.ErrInvalidClusterID)).To(BeTrue())
			Expect(auditor.events).To(HaveLen(1))
			Expect(auditor.events[0].Type).To(Equal(audit.EventConsoleClusterGetRead))
			Expect(auditor.events[0].ClusterID).To(BeEmpty())
			Expect(auditor.events[0].Detail).NotTo(HaveKey("cluster_id"))
			Expect(auditor.events[0].Detail["result_state"]).To(Equal("unavailable"))
		})
	})

	Describe("sanitization", func() {
		It("UT-AF-2750-015 [BR-API-021]: never exposes internal registry fields in any projection", func() {
			source := &stubRegistry{ready: true, clusters: []registry.ClusterInfo{{
				ID:              "spoke-a",
				MCPEndpoint:     "https://internal.mcp:8443/spoke-a",
				ToolPrefix:      "spoke-a__",
				Namespace:       "kubernaut-system",
				RegistrationUID: "uid-1",
				Labels:          map[string]string{"environment": "staging", "internal.example/secret": "value"},
			}}}
			svc, err := clusterread.NewService(clusterread.Dependencies{
				Registry: source, Authorizer: allowAuthorizer(clusterread.ListCapability, clusterread.GetCapability), Auditor: auditor,
			})
			Expect(err).NotTo(HaveOccurred())

			page, err := svc.ListClusters(context.Background(), user("alice", false))
			Expect(err).NotTo(HaveOccurred())
			detail, err := svc.GetCluster(context.Background(), user("alice", false), "spoke-a")
			Expect(err).NotTo(HaveOccurred())

			for _, record := range append(page.Items, detail.Cluster) {
				encoded, err := json.Marshal(record)
				Expect(err).NotTo(HaveOccurred())
				sanitized := string(encoded)
				Expect(sanitized).NotTo(ContainSubstring("internal.mcp"), "MCP endpoints must never be exposed")
				Expect(sanitized).NotTo(ContainSubstring("spoke-a__"), "tool prefixes must never be exposed")
				Expect(sanitized).NotTo(ContainSubstring("kubernaut-system"), "registration namespace must never be exposed")
				Expect(sanitized).NotTo(ContainSubstring("internal.example"), "arbitrary labels must never be exposed")
				Expect(sanitized).NotTo(ContainSubstring("uid-1"), "registration UIDs must never be exposed")
				Expect(*record.Classification).To(Equal("staging"), "only the classification label convention is read")
			}
		})
	})
})
