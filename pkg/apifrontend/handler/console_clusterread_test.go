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

package handler_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/clusterread"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/handler"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/metrics"
	"github.com/jordigilh/kubernaut/pkg/fleet/registry"
)

// clusterRegistryStub doubles the fleet registry seam for handler tests.
type clusterRegistryStub struct {
	clusters []registry.ClusterInfo
	ready    bool
}

func (s *clusterRegistryStub) List() []registry.ClusterInfo { return s.clusters }
func (s *clusterRegistryStub) Get(clusterID string) (registry.ClusterInfo, bool) {
	for _, info := range s.clusters {
		if info.ID == clusterID {
			return info, true
		}
	}
	return registry.ClusterInfo{}, false
}
func (s *clusterRegistryStub) Ready() bool { return s.ready }

// clusterAuthorizerStub doubles the capability SAR seam.
type clusterAuthorizerStub struct {
	allow bool
}

func (a *clusterAuthorizerStub) Check(_ context.Context, _ string, _ []string, _ string) (bool, error) {
	return a.allow, nil
}

type clusterAuditRecorder struct{ events []*audit.Event }

func (r *clusterAuditRecorder) Emit(_ context.Context, event *audit.Event) {
	r.events = append(r.events, event)
}

func newClusterReadHandler(authorizer *clusterAuthorizerStub, source clusterread.RegistrySource, auditor *clusterAuditRecorder) http.Handler {
	svc, err := clusterread.NewService(clusterread.Dependencies{
		Registry: source, Authorizer: authorizer, Auditor: auditor,
	})
	Expect(err).NotTo(HaveOccurred())
	return handler.NewConsoleClusterReadHandler(svc, logr.Discard())
}

// clusterMux routes requests through a pattern mux so {clusterID} path
// values are populated exactly as the production router does.
func clusterMux(handler http.Handler) *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle("GET /api/v1/console/clusters", handler)
	mux.Handle("GET /api/v1/console/clusters/{clusterID}", handler)
	return mux
}

func clusterGet(handler http.Handler, target string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, target, http.NoBody)
	req = req.WithContext(auth.WithUserIdentity(req.Context(), &auth.UserIdentity{Username: "alice"}))
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	return recorder
}

var _ = Describe("BR-API-021: Console cluster read dispatch (DD-AF-020, Issue #2750)", func() {
	var auditor *clusterAuditRecorder

	BeforeEach(func() {
		auditor = &clusterAuditRecorder{}
	})

	It("IT-AF-2750-001 [BR-API-021]: serves the sanitized list projection with provenance for an authorized caller", func() {
		source := &clusterRegistryStub{ready: true, clusters: []registry.ClusterInfo{
			{ID: "prod-east", Labels: map[string]string{"environment": "production"}},
			{ID: "prod-west", Labels: map[string]string{}},
		}}
		response := clusterGet(clusterMux(newClusterReadHandler(&clusterAuthorizerStub{allow: true}, source, auditor)), "/api/v1/console/clusters")

		Expect(response.Code).To(Equal(http.StatusOK))
		var page struct {
			State        string `json:"state"`
			Source       string `json:"source"`
			Topology     string `json:"topology"`
			Completeness string `json:"completeness"`
			Items        []struct {
				ClusterID      string   `json:"cluster_id"`
				Classification *string  `json:"classification"`
				MissingFields  []string `json:"missing_fields"`
			} `json:"items"`
		}
		Expect(json.Unmarshal(response.Body.Bytes(), &page)).To(Succeed())
		Expect(page.State).To(Equal("success"))
		Expect(page.Source).To(Equal("fleet-cluster-registry"))
		Expect(page.Topology).To(Equal("fleet"))
		Expect(page.Completeness).To(Equal("complete"))
		Expect(page.Items).To(HaveLen(2))
		Expect(page.Items[0].ClusterID).To(Equal("prod-east"))
		Expect(*page.Items[0].Classification).To(Equal("production"))
		Expect(page.Items[1].Classification).To(BeNil())
		Expect(page.Items[1].MissingFields).To(ContainElement("classification"))
		Expect(auditor.events).To(HaveLen(1))
		Expect(auditor.events[0].Type).To(Equal(audit.EventConsoleClusterListRead))
		Expect(auditor.events[0].Detail["result_state"]).To(Equal("success"))
	})

	It("IT-AF-2750-002 [BR-API-021, SI-10]: rejects any query parameter on the parameterless list read", func() {
		source := &clusterRegistryStub{ready: true}
		response := clusterGet(clusterMux(newClusterReadHandler(&clusterAuthorizerStub{allow: true}, source, auditor)), "/api/v1/console/clusters?cluster_id=prod-east")

		Expect(response.Code).To(Equal(http.StatusBadRequest))
		Expect(response.Header().Get("Content-Type")).To(ContainSubstring("application/problem+json"))
		Expect(auditor.events).To(HaveLen(1))
		Expect(auditor.events[0].Detail["result_state"]).To(Equal("unavailable"))
	})

	It("IT-AF-2750-002b [BR-API-021, SI-10]: rejects malformed raw query content that decodes to zero parameters", func() {
		source := &clusterRegistryStub{ready: true}
		// A bare "?" with separator-only content still yields a non-empty
		// RawQuery; the handler must reject on raw content, not on the
		// parsed parameter map, so malformed queries cannot slip through.
		response := clusterGet(clusterMux(newClusterReadHandler(&clusterAuthorizerStub{allow: true}, source, auditor)), "/api/v1/console/clusters?&&")

		Expect(response.Code).To(Equal(http.StatusBadRequest))
		Expect(response.Header().Get("Content-Type")).To(ContainSubstring("application/problem+json"))
	})

	It("IT-AF-2750-003 [BR-API-021]: returns 401 problem+json before any projection when unauthenticated", func() {
		handlerHTTP := newClusterReadHandler(&clusterAuthorizerStub{allow: true}, &clusterRegistryStub{ready: true}, auditor)
		req := httptest.NewRequest(http.MethodGet, "/api/v1/console/clusters", http.NoBody)
		recorder := httptest.NewRecorder()
		handlerHTTP.ServeHTTP(recorder, req)

		Expect(recorder.Code).To(Equal(http.StatusUnauthorized))
		Expect(recorder.Header().Get("Content-Type")).To(ContainSubstring("application/problem+json"))
		Expect(auditor.events).To(BeEmpty(), "no projection event is emitted without an authenticated identity")
	})

	It("IT-AF-2750-004 [BR-API-021, AC-6]: returns a typed 403 forbidden envelope when the capability is denied", func() {
		response := clusterGet(clusterMux(newClusterReadHandler(&clusterAuthorizerStub{allow: false}, &clusterRegistryStub{ready: true}, auditor)), "/api/v1/console/clusters")

		Expect(response.Code).To(Equal(http.StatusForbidden))
		Expect(response.Body.String()).To(ContainSubstring(`"state":"forbidden"`))
		Expect(auditor.events).To(HaveLen(1))
		Expect(auditor.events[0].Detail["result_state"]).To(Equal("forbidden"))
	})

	It("IT-AF-2750-005 [BR-API-021]: returns a typed 403 forbidden envelope for a service account even when the authorizer would allow", func() {
		svc, err := clusterread.NewService(clusterread.Dependencies{
			Registry: &clusterRegistryStub{ready: true}, Authorizer: &clusterAuthorizerStub{allow: true}, Auditor: auditor,
		})
		Expect(err).NotTo(HaveOccurred())
		readHandler := clusterMux(handler.NewConsoleClusterReadHandler(svc, logr.Discard()))
		req := httptest.NewRequest(http.MethodGet, "/api/v1/console/clusters", http.NoBody)
		req = req.WithContext(auth.WithUserIdentity(req.Context(), &auth.UserIdentity{Username: "system:sa", IsServiceAccount: true}))
		recorder := httptest.NewRecorder()
		readHandler.ServeHTTP(recorder, req)

		Expect(recorder.Code).To(Equal(http.StatusForbidden))
		Expect(recorder.Body.String()).To(ContainSubstring(`"state":"forbidden"`))
	})

	It("IT-AF-2750-006 [BR-API-021, AC-4]: returns a typed 503 unavailable envelope when the fleet registry is unwired", func() {
		response := clusterGet(clusterMux(newClusterReadHandler(&clusterAuthorizerStub{allow: true}, nil, auditor)), "/api/v1/console/clusters")

		Expect(response.Code).To(Equal(http.StatusServiceUnavailable))
		Expect(response.Body.String()).To(ContainSubstring(`"state":"unavailable"`))
		Expect(response.Body.String()).NotTo(ContainSubstring(`"items"`))
	})

	It("IT-AF-2750-007 [BR-API-021]: serves the exact detail record with explicitly-unassessed operational metadata", func() {
		source := &clusterRegistryStub{ready: true, clusters: []registry.ClusterInfo{
			{ID: "prod-east", Labels: map[string]string{"environment": "production"}},
		}}
		response := clusterGet(clusterMux(newClusterReadHandler(&clusterAuthorizerStub{allow: true}, source, auditor)), "/api/v1/console/clusters/prod-east")

		Expect(response.Code).To(Equal(http.StatusOK))
		var detail struct {
			State   string `json:"state"`
			Cluster struct {
				ClusterID      string   `json:"cluster_id"`
				Classification *string  `json:"classification"`
				MissingFields  []string `json:"missing_fields"`
			} `json:"cluster"`
		}
		Expect(json.Unmarshal(response.Body.Bytes(), &detail)).To(Succeed())
		Expect(detail.State).To(Equal("success"))
		Expect(detail.Cluster.ClusterID).To(Equal("prod-east"))
		Expect(*detail.Cluster.Classification).To(Equal("production"))
		Expect(detail.Cluster.MissingFields).To(ConsistOf("provider", "kubernetes_version", "node_count", "last_seen", "health"))
		Expect(auditor.events).To(HaveLen(1))
		Expect(auditor.events[0].Type).To(Equal(audit.EventConsoleClusterGetRead))
		Expect(auditor.events[0].ClusterID).To(Equal("prod-east"))
	})

	It("IT-AF-2750-008 [BR-API-021]: fails closed typed 404 not_found for an unknown reference with no fallback", func() {
		source := &clusterRegistryStub{ready: true, clusters: []registry.ClusterInfo{
			{ID: "prod-east", Labels: map[string]string{"environment": "production"}},
		}}
		response := clusterGet(clusterMux(newClusterReadHandler(&clusterAuthorizerStub{allow: true}, source, auditor)), "/api/v1/console/clusters/no-such-cluster")

		Expect(response.Code).To(Equal(http.StatusNotFound))
		Expect(response.Body.String()).To(ContainSubstring(`"state":"not_found"`))
		Expect(response.Body.String()).NotTo(ContainSubstring("prod-east"), "an unknown reference must not leak another record")
		Expect(auditor.events).To(HaveLen(1))
		Expect(auditor.events[0].Detail["result_state"]).To(Equal("not_found"))
	})

	It("IT-AF-2750-009 [BR-API-021, SI-10]: rejects a malformed cluster reference with 400 problem+json", func() {
		source := &clusterRegistryStub{ready: true}
		response := clusterGet(clusterMux(newClusterReadHandler(&clusterAuthorizerStub{allow: true}, source, auditor)), "/api/v1/console/clusters/Bad%20Cluster")

		Expect(response.Code).To(Equal(http.StatusBadRequest))
		Expect(response.Header().Get("Content-Type")).To(ContainSubstring("application/problem+json"))
	})
})

var _ = Describe("BR-API-021: Console cluster read router wiring", func() {
	It("IT-AF-2750-010 [BR-API-021]: registers both cluster routes in the authenticated middleware tier", func() {
		consoleHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})
		router, err := handler.NewRouter(handler.RouterConfig{
			MetricsRegistry: metrics.NewRegistry(),
			A2AHandler:      http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
			MCPHandler:      http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
			PublicRoutes: handler.PublicRouteConfig{
				AgentCardHandler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
				BackendContract:  handler.BackendContractConfig{Incarnation: testBackendIncarnation},
			},
			AuthMiddleware:            func(next http.Handler) http.Handler { return next },
			ReadyChecker:              func() bool { return true },
			ConsoleClusterReadHandler: consoleHandler,
		})
		Expect(err).NotTo(HaveOccurred())

		for _, path := range []string{
			"/api/v1/console/clusters",
			"/api/v1/console/clusters/prod-east",
		} {
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, http.NoBody))
			Expect(recorder.Code).To(Equal(http.StatusNoContent), "route %s should dispatch", path)
		}
	})

	It("IT-AF-2750-011 [BR-API-021]: keeps the cluster routes behind the configured authentication middleware", func() {
		var authCalls int
		router, err := handler.NewRouter(handler.RouterConfig{
			MetricsRegistry: metrics.NewRegistry(),
			A2AHandler:      http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
			MCPHandler:      http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
			PublicRoutes: handler.PublicRouteConfig{
				AgentCardHandler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
				BackendContract:  handler.BackendContractConfig{Incarnation: testBackendIncarnation},
			},
			AuthMiddleware: func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					authCalls++
					next.ServeHTTP(w, r)
				})
			},
			ReadyChecker:              func() bool { return true },
			ConsoleClusterReadHandler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }),
		})
		Expect(err).NotTo(HaveOccurred())

		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/console/clusters", http.NoBody))
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(authCalls).To(Equal(1))
	})
})
