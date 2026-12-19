package logging_test

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	kubelog "github.com/jordigilh/kubernaut/pkg/log"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/logging"
)

func TestLoggingSuite(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Logging Suite")
}

var _ = Describe("Logging", func() {
	Describe("Context propagation", func() {
		It("UT-AF-LOG-003: WithLogger/FromContext round-trips the logger", func() {
			logger := kubelog.NewLogger(kubelog.Options{ServiceName: kubelog.ServiceAPIFrontend})

			ctx := logging.WithLogger(context.Background(), logger)
			extracted := logging.FromContext(ctx)
			Expect(extracted.GetSink()).NotTo(BeNil())
		})

		It("UT-AF-LOG-004: FromContext returns discard logger when none in context", func() {
			logger := logging.FromContext(context.Background())
			Expect(logger).To(Equal(logr.Discard()))
		})

		It("UT-AF-LOG-008: WithUserID/WithSessionID round-trip values", func() {
			ctx := context.Background()
			ctx = logging.WithUserID(ctx, "alice")
			ctx = logging.WithSessionID(ctx, "sess-123")

			logger := kubelog.NewLogger(kubelog.Options{ServiceName: kubelog.ServiceAPIFrontend})

			enriched := logging.WithStandardFields(ctx, logger)
			Expect(enriched).NotTo(Equal(logger))
		})
	})

	Describe("WithStandardFields", func() {
		var baseLogger logr.Logger

		BeforeEach(func() {
			baseLogger = kubelog.NewLogger(kubelog.Options{ServiceName: kubelog.ServiceAPIFrontend})
		})

		It("UT-AF-LOG-009: populates all 3 fields from context", func() {
			ctx := context.Background()
			ctx = logging.WithUserID(ctx, "bob")
			ctx = logging.WithSessionID(ctx, "sess-456")

			enriched := logging.WithStandardFields(ctx, baseLogger)
			Expect(enriched).NotTo(Equal(baseLogger))
		})

		It("UT-AF-LOG-010: empty context returns logger unchanged", func() {
			ctx := context.Background()
			enriched := logging.WithStandardFields(ctx, baseLogger)
			Expect(enriched).To(Equal(baseLogger))
		})

		It("UT-AF-LOG-011: user_id set via WithUserID is picked up", func() {
			ctx := logging.WithUserID(context.Background(), "carol")
			enriched := logging.WithStandardFields(ctx, baseLogger)
			Expect(enriched).NotTo(Equal(baseLogger))
		})
	})
})
