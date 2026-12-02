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

package main

import (
	"context"
	"net/http"
	"net/http/httptest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/clusterread"
	"github.com/jordigilh/kubernaut/pkg/fleet/registry"
)

// wiredClusterRegistry doubles the fleet registry for the production router
// wiring proof. Unlike stubFleetClusterRegistry (agent-config threading), it
// carries real identity/classification data so the full read can be asserted.
type wiredClusterRegistry struct {
	clusters []registry.ClusterInfo
}

func (w *wiredClusterRegistry) List() []registry.ClusterInfo { return w.clusters }
func (w *wiredClusterRegistry) Get(clusterID string) (registry.ClusterInfo, bool) {
	for _, info := range w.clusters {
		if info.ID == clusterID {
			return info, true
		}
	}
	return registry.ClusterInfo{}, false
}
func (w *wiredClusterRegistry) WatchClusters() <-chan registry.ClusterEvent { return nil }
func (w *wiredClusterRegistry) Ready() bool                                 { return true }
func (w *wiredClusterRegistry) Start(_ context.Context) error               { return nil }
func (w *wiredClusterRegistry) Stop()                                       {}

var _ registry.ClusterRegistry = (*wiredClusterRegistry)(nil)

var _ = Describe("BR-API-021: Console cluster-read production wiring (DD-AF-020, Issue #2750)", func() {
	It("IT-AF-2750-005 [BR-API-021]: buildRouterConfig serves the cluster projection from backendDeps.FleetClusterRegistry", func() {
		params := testRouterBuildParams(&dualToolConsoleAuthorizer{})
		Expect(params.HDeps.Backends).NotTo(BeNil())
		params.HDeps.Backends.FleetClusterRegistry = &wiredClusterRegistry{clusters: []registry.ClusterInfo{
			{ID: "prod-east", Labels: map[string]string{"environment": "production"}},
		}}
		params.AuthMiddleware = func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next.ServeHTTP(w, r.WithContext(auth.WithUserIdentity(r.Context(), &auth.UserIdentity{Username: "alice"})))
			})
		}
		_, router, err := buildRouterConfig(params)
		Expect(err).NotTo(HaveOccurred())

		listRecorder := httptest.NewRecorder()
		router.ServeHTTP(listRecorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/clusters", http.NoBody))
		Expect(listRecorder.Code).To(Equal(http.StatusOK))
		Expect(listRecorder.Body.String()).To(ContainSubstring(`"state":"success"`))
		Expect(listRecorder.Body.String()).To(ContainSubstring(`"cluster_id":"prod-east"`))
		Expect(listRecorder.Body.String()).To(ContainSubstring(`"classification":"production"`))
		Expect(listRecorder.Body.String()).To(ContainSubstring(`"source":"fleet-cluster-registry"`))

		detailRecorder := httptest.NewRecorder()
		router.ServeHTTP(detailRecorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/clusters/prod-east", http.NoBody))
		Expect(detailRecorder.Code).To(Equal(http.StatusOK))
		Expect(detailRecorder.Body.String()).To(ContainSubstring(`"missing_fields":["provider","kubernetes_version","node_count","last_seen","health"]`))
	})

	It("IT-AF-2750-006 [BR-API-021, AC-4]: buildRouterConfig fails the cluster read closed when the fleet registry is unwired", func() {
		params := testRouterBuildParams(&dualToolConsoleAuthorizer{})
		Expect(params.HDeps.Backends).NotTo(BeNil())
		Expect(params.HDeps.Backends.FleetClusterRegistry).To(BeNil(), "fixture must model a fleet-disabled deployment")
		params.AuthMiddleware = func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next.ServeHTTP(w, r.WithContext(auth.WithUserIdentity(r.Context(), &auth.UserIdentity{Username: "alice"})))
			})
		}
		_, router, err := buildRouterConfig(params)
		Expect(err).NotTo(HaveOccurred())

		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/clusters", http.NoBody))
		Expect(recorder.Code).To(Equal(http.StatusServiceUnavailable))
		Expect(recorder.Body.String()).To(ContainSubstring(`"state":"unavailable"`))
		Expect(recorder.Body.String()).NotTo(ContainSubstring(`"items"`))
	})

	It("IT-AF-2750-007 [BR-API-021, AC-6]: keeps the cluster routes behind the configured authentication middleware", func() {
		params := testRouterBuildParams(&dualToolConsoleAuthorizer{})
		params.AuthMiddleware = func(http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("X-Auth-Middleware", "applied")
				w.WriteHeader(http.StatusTeapot)
			})
		}
		_, router, err := buildRouterConfig(params)
		Expect(err).NotTo(HaveOccurred())

		for _, path := range []string{"/api/v1/console/clusters", "/api/v1/console/clusters/prod-east"} {
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, http.NoBody))
			Expect(recorder.Code).To(Equal(http.StatusTeapot), "auth middleware must gate %s", path)
			Expect(recorder.Header().Get("X-Auth-Middleware")).To(Equal("applied"))
		}
	})
})

var _ = Describe("clusterreadRegistry narrowing", func() {
	It("returns nil for a nil backend and a nil registry, and the registry otherwise", func() {
		Expect(clusterreadRegistry(nil)).To(BeNil())
		Expect(clusterreadRegistry(&backendDeps{})).To(BeNil())
		source := &wiredClusterRegistry{}
		Expect(clusterreadRegistry(&backendDeps{FleetClusterRegistry: source})).To(Equal(source))
	})

	It("satisfies the clusterread registry seam", func() {
		var _ clusterread.RegistrySource = &wiredClusterRegistry{}
	})
})
