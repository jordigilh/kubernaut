package inventory_test

import (
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/fleet/inventory"
	"github.com/jordigilh/kubernaut/pkg/shared/scope"
)

func TestInventoryContract(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Inventory Contract Suite")
}

var _ = Describe("BR-SCOPE-001: canonical inventory contract", func() {
	It("UT-AF-2584-005 [BR-SCOPE-001, FedRAMP SI-10]: applies a bounded default limit and rejects a widening exact filter", func() {
		normalized, err := (inventory.Filters{ClusterID: ""}).Normalize()
		Expect(err).NotTo(HaveOccurred())
		Expect(normalized.Limit).To(Equal(inventory.DefaultLimit))

		_, err = (inventory.Filters{ClusterID: "", ResourceID: "r-opaque", Namespace: "payments"}).Normalize()
		Expect(err).To(MatchError(ContainSubstring("resource_id cannot be combined")))
	})

	DescribeTable("UT-AF-2584-005 [FedRAMP SI-10]: rejects unbounded or malformed caller input", func(filters inventory.Filters) {
		_, err := filters.Normalize()
		Expect(err).To(HaveOccurred())
		Expect(err).To(MatchError(ContainSubstring("invalid inventory filter")))
	},
		// DD-AF-022 v2: an empty ClusterID is the valid hub identity, so
		// "missing cluster" is no longer a rejection case.
		Entry("limit above maximum", inventory.Filters{ClusterID: "", Limit: inventory.MaxLimit + 1}),
		Entry("invalid namespace", inventory.Filters{ClusterID: "", Namespace: "payments?all"}),
		Entry("invalid cursor", inventory.Filters{ClusterID: "", Cursor: "../page"}),
		Entry("legacy resource ID", inventory.Filters{ClusterID: "", ResourceID: "opaque-id"}),
	)

	It("UT-AF-2584-005 [FedRAMP SI-10]: rejects legacy and malformed resource IDs", func() {
		validID := "r-" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

		Expect(inventory.ValidateResourceID(validID)).To(Succeed())
		for _, resourceID := range []string{
			"opaque-id",
			"r-0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcde",
			"r-0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0",
			"r-0123456789ABCDEF0123456789abcdef0123456789abcdef0123456789abcdef",
		} {
			Expect(inventory.ValidateResourceID(resourceID)).To(MatchError(ContainSubstring("invalid inventory filter")))
		}
	})

	It("UT-AF-2584-005 [FedRAMP SI-10]: validates canonical identity before hashing", func() {
		identity := scope.ResourceIdentity{
			ClusterID: "prod-east",
			Group:     "apps",
			Version:   "v1",
			Kind:      "Deployment",
			Namespace: "payments",
			Name:      "checkout",
		}
		resourceID, err := inventory.CanonicalResourceIDChecked(identity)
		Expect(err).NotTo(HaveOccurred())
		Expect(resourceID).To(MatchRegexp(`^r-[0-9a-f]{64}$`))
		Expect(inventory.CanonicalResourceID(identity)).To(Equal(resourceID))

		for _, invalid := range []scope.ResourceIdentity{
			{ClusterID: "prod-east", Group: "apps", Kind: "Deployment", Namespace: "payments", Name: "checkout"},
			{ClusterID: "prod-east", Group: "apps", Version: "v1", Kind: "Deployment", Namespace: "payments" + "\x00", Name: "checkout"},
			{ClusterID: "prod-east", Group: "apps", Version: "v1", Kind: "Deployment", Namespace: "payments", Name: "checkout" + "/other"},
			{ClusterID: "prod-east", Group: "apps", Version: "v1", Kind: "Namespace", Namespace: "payments", Name: "cluster-config"},
		} {
			_, err := inventory.CanonicalResourceIDChecked(invalid)
			Expect(err).To(MatchError(ContainSubstring("invalid canonical resource identity")))
			Expect(inventory.CanonicalResourceID(invalid)).To(BeEmpty())
		}
	})

	Describe("Page.Validate", func() {
		validResource := func() inventory.Resource {
			identity := scope.ResourceIdentity{
				ClusterID: "prod-east",
				Group:     "apps",
				Version:   "v1",
				Kind:      "Deployment",
				Namespace: "payments",
				Name:      "checkout",
			}
			return inventory.Resource{
				ID:        inventory.CanonicalResourceID(identity),
				ClusterID: identity.ClusterID,
				Group:     identity.Group,
				Version:   identity.Version,
				Kind:      identity.Kind,
				Namespace: identity.Namespace,
				Name:      identity.Name,
			}
		}

		// DD-FLEET-017 D3 (UT-FMC-INV-2661-007): a page that claims inventory
		// must also carry a supported freshness state and as_of, so every
		// fixture below is contract-valid. The assertions are unchanged.
		freshness := func() inventory.Freshness {
			return inventory.Freshness{State: inventory.FreshnessFresh, AsOf: time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)}
		}

		It("UT-AF-2584-008 [BR-API-001]: requires complete success pages to contain validated items", func() {
			resource := validResource()
			page := inventory.Page{
				State:        inventory.StateSuccess,
				Completeness: inventory.CompletenessComplete,
				Freshness:    freshness(),
				Items:        []inventory.Resource{resource},
			}
			Expect(page.Validate()).To(Succeed())

			page.Items = nil
			Expect(page.Validate()).To(MatchError(ContainSubstring("successful page must contain at least one item")))
		})

		It("UT-AF-2584-008 [BR-API-001]: requires complete empty pages and partial state-only failure pages", func() {
			empty := inventory.Page{State: inventory.StateEmpty, Completeness: inventory.CompletenessComplete, Freshness: freshness()}
			Expect(empty.Validate()).To(Succeed())

			empty.Completeness = inventory.CompletenessPartial
			Expect(empty.Validate()).To(MatchError(ContainSubstring("empty page must be complete")))

			failure := inventory.Page{State: inventory.StateUnavailable, Completeness: inventory.CompletenessPartial}
			Expect(failure.Validate()).To(Succeed())

			failure.Completeness = inventory.CompletenessComplete
			Expect(failure.Validate()).To(MatchError(ContainSubstring("state-only page must be partial")))
		})

		It("UT-AF-2584-008 [BR-API-001]: rejects an item whose ID does not match its identity and a bad cursor", func() {
			resource := validResource()
			page := inventory.Page{
				State:        inventory.StateSuccess,
				Completeness: inventory.CompletenessComplete,
				Freshness:    freshness(),
				Items:        []inventory.Resource{resource},
			}
			resource.ID = "r-" + "1111111111111111111111111111111111111111111111111111111111111111"
			page.Items[0] = resource
			Expect(page.Validate()).To(MatchError(ContainSubstring("does not match canonical identity")))

			resource = validResource()
			page.Items[0] = resource
			page.NextCursor = "opaque-id"
			Expect(page.Validate()).To(MatchError(ContainSubstring("next_cursor is not a valid resource ID")))
		})
	})
})
