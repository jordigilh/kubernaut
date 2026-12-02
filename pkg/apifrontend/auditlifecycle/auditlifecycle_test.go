package auditlifecycle_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestAuditLifecycle(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Audit Lifecycle Suite")
}
