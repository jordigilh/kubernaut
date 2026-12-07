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

package executor_test

import (
	"context"
	"time"

	"github.com/go-logr/logr"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/jordigilh/kubernaut/pkg/fleet"
	"github.com/jordigilh/kubernaut/pkg/fleet/mcpclient"
	"github.com/jordigilh/kubernaut/pkg/workflowexecution/executor"
	mockgw "github.com/jordigilh/kubernaut/test/services/mock-mcp-gateway/testutil"
)

// UT-WE-054-CF: ClientFactory unit tests
// Authority: BR-FLEET-054 (Fleet Multi-Cluster Execution)
// FedRAMP: AC-4/AC-6 -- standalone execution cannot cross cluster boundaries
var _ = Describe("UT-WE-054-CF: ClientFactory", func() {
	var (
		ctx    context.Context
		scheme *runtime.Scheme
	)

	BeforeEach(func() {
		ctx = context.Background()
		scheme = runtime.NewScheme()
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
	})

	Context("LocalClientFactory", func() {
		It("UT-WE-054-CF-001: should return local client for empty clusterID", func() {
			localClient := fake.NewClientBuilder().WithScheme(scheme).Build()
			factory := executor.NewLocalClientFactory(localClient)

			client, err := factory.ClientFor(ctx, "")
			Expect(err).ToNot(HaveOccurred())
			Expect(client).ToNot(BeNil())
		})

		It("UT-WE-2378-001: fails closed for a non-hub clusterID in standalone mode (#2792)", func() {
			localClient := fake.NewClientBuilder().WithScheme(scheme).Build()
			factory := executor.NewLocalClientFactory(localClient)

			execClient, err := factory.ClientFor(ctx, "prod-east")
			Expect(err).To(HaveOccurred(),
				"a fleet-routed workflow must never execute against the hub cluster in standalone mode")
			Expect(err.Error()).To(ContainSubstring("prod-east"))
			Expect(execClient).To(BeNil())
		})

		It("UT-WE-2792-001 [#2792, AC-4]: fails closed for the legacy local sentinel in standalone mode — only the empty identity is the hub", func() {
			localClient := fake.NewClientBuilder().WithScheme(scheme).Build()
			factory := executor.NewLocalClientFactory(localClient)

			execClient, err := factory.ClientFor(ctx, fleet.ReservedHubClusterID)
			Expect(err).To(HaveOccurred(),
				"the legacy local sentinel is an ordinary fleet identity under the empty-identity hub contract (DD-AF-022 v2)")
			Expect(err.Error()).To(ContainSubstring(fleet.ReservedHubClusterID))
			Expect(execClient).To(BeNil())
		})
	})

	Context("MCPClientFactory", func() {
		It("UT-WE-2792-002 [#2792, AC-4]: resolves only the empty identity with the local client; the legacy local sentinel takes the gateway lane", func() {
			localClient := fake.NewClientBuilder().WithScheme(scheme).Build()
			// No session and no provider: any gateway-lane resolution fails
			// with "MCP session not available". Only the empty identity (the
			// hub, DD-AF-022 v2) short-circuits to the local client; the
			// legacy "local" sentinel is a fleet identity like any other.
			factory := executor.NewMCPClientFactory(localClient, nil)

			execClient, err := factory.ClientFor(ctx, "")
			Expect(err).ToNot(HaveOccurred(),
				"the empty hub identity must never consult the gateway lane")
			Expect(execClient).To(BeIdenticalTo(localClient))

			_, err = factory.ClientFor(ctx, fleet.ReservedHubClusterID)
			Expect(err).To(HaveOccurred(),
				"the legacy local sentinel is an ordinary fleet identity and requires the gateway lane")

			_, err = factory.ClientFor(ctx, "prod-east")
			Expect(err).To(HaveOccurred(),
				"a fleet cluster identity still requires the gateway lane (control assertion)")
		})

		It("UT-WE-054-CF-003: should return local client for empty clusterID", func() {
			localClient := fake.NewClientBuilder().WithScheme(scheme).Build()
			factory := executor.NewMCPClientFactory(localClient, nil)

			client, err := factory.ClientFor(ctx, "")
			Expect(err).ToNot(HaveOccurred())
			Expect(client).ToNot(BeNil())
		})

		It("UT-WE-054-CF-004: returns a clean error (not a panic) when session is nil for remote clusterID (issue #2315)", func() {
			// Issue #2315: a nil session for a remote clusterID must be a
			// clean, typed error, not a panic -- once callers build this
			// factory unconditionally (even when the initial MCP Gateway
			// connect attempt failed), a nil/not-yet-connected session is
			// an expected, self-healing-pending runtime state, not a
			// programmer error.
			localClient := fake.NewClientBuilder().WithScheme(scheme).Build()
			factory := executor.NewMCPClientFactory(localClient, nil)

			_, err := factory.ClientFor(ctx, "prod-west")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("prod-west"))
			Expect(err.Error()).To(ContainSubstring("MCP session not available"))
		})
	})

	Context("MCPClientFactoryWithProvider (issue #2315 self-healing fix)", func() {
		It("UT-WE-054-CF-005: returns local client for empty clusterID", func() {
			localClient := fake.NewClientBuilder().WithScheme(scheme).Build()
			factory := executor.NewMCPClientFactoryWithProvider(localClient, func() *mcp.ClientSession { return nil }, nil)

			client, err := factory.ClientFor(ctx, "")
			Expect(err).ToNot(HaveOccurred())
			Expect(client).ToNot(BeNil())
		})

		It("UT-WE-054-CF-006: returns a clean error for a remote clusterID while the provider reports disconnected", func() {
			localClient := fake.NewClientBuilder().WithScheme(scheme).Build()
			factory := executor.NewMCPClientFactoryWithProvider(localClient, func() *mcp.ClientSession { return nil }, nil)

			_, err := factory.ClientFor(ctx, "prod-west")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("prod-west"))
			Expect(err.Error()).To(ContainSubstring("MCP session not available"))
		})
	})

	// =========================================================================
	// Mid-lifetime session death (issue #2317)
	// =========================================================================
	// mcpClientFactory.ClientFor previously built its returned remoteClient
	// via NewFromSession/NewWriterFromSession -- a fixed session snapshot
	// with no reconnect callback, even in the provider-based construction
	// path. A session that died from a protocol-level error between two
	// Get/Create calls on the same returned client (broker healthy, client
	// session dead) failed every subsequent call forever, exactly the
	// failure class already fixed for KA's discoverer and the other
	// services' reader factories (issue #2315/#2317).
	Context("MCPClientFactoryWithProvider reconnect-on-failure (issue #2317)", func() {
		It("UT-WE-054-CF-007: ClientFor's returned client recovers via reconnect after the session dies mid-lifetime", func() {
			gw := mockgw.NewMockGateway(mockgw.WithMultiCluster("prod-east"))
			defer gw.Close()

			cfg := mcpclient.DefaultResilienceConfig()
			cfg.MaxElapsedTime = 5 * time.Second
			rc, err := mcpclient.NewResilient(ctx, gw.URL(), cfg, logr.Discard())
			Expect(err).ToNot(HaveOccurred())
			defer func() { _ = rc.Close() }()

			localClient := fake.NewClientBuilder().WithScheme(scheme).Build()
			factory := executor.NewMCPClientFactoryWithProvider(localClient, rc.SessionProvider(), rc.Reconnect)

			execClient, err := factory.ClientFor(ctx, "prod-east")
			Expect(err).ToNot(HaveOccurred())

			// Simulate the session dying from a protocol-level error while
			// the Gateway itself stays healthy.
			Expect(rc.Session().Close()).ToNot(HaveOccurred())

			obj := &unstructured.Unstructured{}
			obj.SetGroupVersionKind(schema.GroupVersionKind{Version: "v1", Kind: "Pod"})
			err = execClient.Get(ctx, client.ObjectKey{Namespace: "default", Name: "nginx"}, obj)
			Expect(err).ToNot(HaveOccurred(),
				"Get must recover by reconnecting once the session is dead, not fail forever")
		})

		// UT-WE-054-CF-007 above only kills the session *after* ClientFor has
		// already returned a client -- it never exercises ClientFor's own
		// internal DiscoverToolPrefix call against an already-dead session.
		// Issue #2346 (a third instance of #2340's gap): ClientFor is called
		// fresh on every JobExecutor.Create/GetStatus (not cached), so a
		// session that dies *before* ClientFor runs -- e.g. between the
		// AIAnalysis phase and the WorkflowExecution phase -- hit this
		// exact, previously-uncovered path in production.
		It("UT-WE-054-CF-008: ClientFor itself recovers via reconnect when the session is already dead before the call (issue #2346)", func() {
			gw := mockgw.NewMockGateway(mockgw.WithMultiCluster("remote-cluster"))
			defer gw.Close()

			cfg := mcpclient.DefaultResilienceConfig()
			cfg.MaxElapsedTime = 5 * time.Second
			rc, err := mcpclient.NewResilient(ctx, gw.URL(), cfg, logr.Discard())
			Expect(err).ToNot(HaveOccurred())
			defer func() { _ = rc.Close() }()

			localClient := fake.NewClientBuilder().WithScheme(scheme).Build()
			factory := executor.NewMCPClientFactoryWithProvider(localClient, rc.SessionProvider(), rc.Reconnect)

			// Kill the session BEFORE calling ClientFor -- simulates the
			// production scenario where the gateway stays healthy but the
			// client's session died in between two ClientFor calls.
			Expect(rc.Session().Close()).ToNot(HaveOccurred())

			execClient, err := factory.ClientFor(ctx, "remote-cluster")
			Expect(err).ToNot(HaveOccurred(),
				"ClientFor must recover by reconnecting once the session is already dead, not fail forever")
			Expect(execClient).ToNot(BeNil())
		})

		It("IT-FLEET-2518-007 [AC-4, AC-6]: factory mutation path reconciles with one read without replaying the mutation", func() {
			gw := mockgw.NewMockGateway(
				mockgw.WithMultiCluster("prod-east"),
				mockgw.WithAmbiguousMutationFailure(),
			)
			DeferCleanup(gw.Close)

			cfg := mcpclient.DefaultResilienceConfig()
			cfg.MaxElapsedTime = 5 * time.Second
			rc, err := mcpclient.NewResilient(ctx, gw.URL(), cfg, logr.Discard())
			Expect(err).ToNot(HaveOccurred())
			DeferCleanup(func() { _ = rc.Close() })

			localClient := fake.NewClientBuilder().WithScheme(scheme).Build()
			factory := executor.NewMCPClientFactoryWithProvider(localClient, rc.SessionProvider(), rc.Reconnect)
			execClient, err := factory.ClientFor(ctx, "prod-east")
			Expect(err).ToNot(HaveOccurred())

			obj := &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": "v1",
				"kind":       "Pod",
				"metadata": map[string]interface{}{
					"name":      "ambiguous-pod",
					"namespace": "default",
				},
			}}
			err = execClient.Create(ctx, obj)
			Expect(apierrors.IsAlreadyExists(err)).To(BeTrue(),
				"successful read-after-ambiguous-create must surface the typed AlreadyExists result")

			var mutationCalls, reconciliationReads int
			for _, call := range gw.CallLog() {
				switch call.ToolName {
				case "prod-east__resources_create_or_update":
					mutationCalls++
				case "prod-east__resources_get":
					reconciliationReads++
				}
			}
			Expect(mutationCalls).To(Equal(1), "ambiguous mutations must never be replayed")
			Expect(reconciliationReads).To(Equal(1), "existence must be checked through a separate read")
		})
	})
})
