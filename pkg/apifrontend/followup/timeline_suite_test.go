package followup_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestFollowupTimeline(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Follow-up Timeline Suite")
}
