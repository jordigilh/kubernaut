package policyread

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
)

// UT-AF-2825-LINK-002: the inventory-link shapes of the ratified Console
// read contract (#2825). The hub arm is live behavior (ListPolicyScope is
// hub-only, service.go:164-168); the FLEET arm is production-unreachable
// today — inventoryLink's only call site is ListPolicyScope, which
// hard-rejects remote scope — so the fleet assertion is a defensive pin on
// the link builder, deliberately kept so a future remote-scope feature
// cannot silently regress the followable-links contract.
var _ = Describe("BR-SCOPE-001: inventory link shapes (#2825 D2)", func() {
	svc := &Service{config: Config{BasePath: "/api/v1/console"}}

	It("UT-AF-2825-LINK-002 [BR-API-021, BR-SCOPE-001]: a hub-local link omits cluster_id entirely", func() {
		hub := svc.inventoryLink(inventory.Resource{
			ID: "r-0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", ClusterID: "",
		})
		Expect(hub).To(Equal("/api/v1/console/inventory/managed-resources/r-0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"))
		Expect(hub).NotTo(ContainSubstring("cluster_id"), "a supplied-but-empty cluster_id is 400 under the ratified contract; hub links must omit the parameter")
	})

	It("UT-AF-2825-LINK-003 [BR-API-021, BR-SCOPE-001]: a fleet link retains its cluster_id", func() {
		// Defensive pin (production-unreachable branch, see Describe comment).
		fleet := svc.inventoryLink(inventory.Resource{
			ID: "r-0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", ClusterID: "prod-east",
		})
		Expect(fleet).To(Equal("/api/v1/console/inventory/managed-resources/r-0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef?cluster_id=prod-east"))
	})
})
