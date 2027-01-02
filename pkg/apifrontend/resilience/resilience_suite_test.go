package resilience

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestResilienceSuite(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Resilience Suite")
}
