package api_test

import (
	"testing"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

// UT-KA-2895 (issue #2895): std encoding/json value-marshal of generated
// Opt* optional types and of bare payload structs must not emit invalid
// bytes when optional fields are unset.
//
// Business Requirement: BR-STORAGE-033 / BR-AUDIT-005 (audit payload
// integrity). Controls: FedRAMP AU-3, SOC2 CC7.2.
func TestOgenClientJSON(t *testing.T) {
	gomega.RegisterFailHandler(ginkgo.Fail)
	ginkgo.RunSpecs(t, "DataStorage ogen client std-json marshal suite")
}
