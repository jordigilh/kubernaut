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

package registry

import (
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Issue #2792: the hub-local sentinel ("local") collides with the
// gateway-MCP-CRD identity space. The gateway CRDs are managed by the external
// MCP Gateway and kubernaut does not control their admission, so the
// reservation lives in this registry/read path: a registration named "local"
// must be rejected fail-closed and never enter the registry. A colliding
// registration's data may never be served under the hub-local identity (AC-4:
// no identity aliasing; SI-10: reserved input rejected).
//
// Internal package so the Kuadrant extractor is exercised through the same
// private name the watch path uses.
var _ = Describe("reserved cluster identity (BR-INTEGRATION-065, #2792)", func() {

	buildBackend := func(name string) *unstructured.Unstructured {
		return &unstructured.Unstructured{
			Object: map[string]interface{}{
				"apiVersion": "gateway.envoyproxy.io/v1alpha1",
				"kind":       "Backend",
				"metadata": map[string]interface{}{
					"name":      name,
					"uid":       "uid-" + name,
					"namespace": "kubernaut-system",
				},
				"status": map[string]interface{}{
					"endpoint": "https://mcp-gateway.example.com/clusters/" + name + "/mcp",
				},
			},
		}
	}

	buildRegistration := func(name string) *unstructured.Unstructured {
		return &unstructured.Unstructured{
			Object: map[string]interface{}{
				"apiVersion": "mcp.kuadrant.io/v1",
				"kind":       "MCPServerRegistration",
				"metadata": map[string]interface{}{
					"name":      name,
					"uid":       "uid-" + name,
					"namespace": "kubernaut-system",
				},
				"spec": map[string]interface{}{
					"prefix": name + "__",
				},
			},
		}
	}

	It("UT-FLEET-2792-001 [BR-INTEGRATION-065, AC-4, SI-10]: rejects an Envoy AI Gateway Backend named with the reserved hub-local sentinel", func() {
		_, err := ExtractClusterInfo(buildBackend(ReservedHubClusterID))
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, ErrReservedClusterID)).To(BeTrue(),
			"the typed sentinel must survive wrapping (no message-text matching)")
	})

	It("UT-FLEET-2792-002 [BR-INTEGRATION-065, AC-4, SI-10]: rejects an MCPServerRegistration named with the reserved hub-local sentinel", func() {
		_, err := extractKuadrantClusterInfo(buildRegistration(ReservedHubClusterID))
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, ErrReservedClusterID)).To(BeTrue(),
			"the typed sentinel must survive wrapping (no message-text matching)")
	})

	It("UT-FLEET-2792-003 [BR-INTEGRATION-065]: accepts registrations whose names merely contain the sentinel as a substring", func() {
		info, err := ExtractClusterInfo(buildBackend("local-prod"))
		Expect(err).NotTo(HaveOccurred())
		Expect(info.ID).To(Equal("local-prod"))

		kuadrantInfo, kuadrantErr := extractKuadrantClusterInfo(buildRegistration("locally-managed"))
		Expect(kuadrantErr).NotTo(HaveOccurred())
		Expect(kuadrantInfo.ID).To(Equal("locally-managed"))
	})

	It("UT-FLEET-2792-004 [#2792]: exports the sentinel matching the AF hub-local identity exactly", func() {
		Expect(ReservedHubClusterID).To(Equal("local"))
	})
})
