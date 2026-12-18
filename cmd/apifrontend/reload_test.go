package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/config"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ratelimit"
	"github.com/jordigilh/kubernaut/test/shared/logschema"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("UT-AF-2820-002 [BR-LOG-002] startup-only logging level", func() {
	It("rejects a changed level without mutating the running config", func() {
		cfg := config.DefaultConfig()
		cfg.Logging.Level = "DEBUG"
		reload := configReloadCallback(cfg)

		Expect(reload([]byte("logging: {level: INFO}"))).To(MatchError(ContainSubstring("logging.level change requires restart")))
		Expect(reload([]byte("{}"))).To(MatchError(ContainSubstring("logging.level change requires restart")))
		Expect(cfg.Logging.Level).To(Equal("DEBUG"))
		Expect(reload([]byte("logging: {level: debug}"))).To(Succeed())
	})

	It("accepts the default level and rejects invalid candidates before comparing levels", func() {
		reload := configReloadCallback(config.DefaultConfig())
		Expect(reload([]byte("{}"))).To(Succeed())
		Expect(reload([]byte("logging: {level: INVALID}"))).To(MatchError(ContainSubstring("logging.level must be")))
	})
})

func TestReloadCallback_RateLimits(t *testing.T) {
	ipLimiter := ratelimit.NewIPLimiter(ratelimit.PerIPConfig{
		RequestsPerSecond: 10,
		Burst:             20,
	})
	defer ipLimiter.Stop()

	userLimiter := ratelimit.NewUserLimiter(ratelimit.PerUserConfig{
		RequestsPerMinute:     30,
		MaxConcurrentSessions: 5,
		ToolCallsPerMinute:    60,
	})

	ipLimiter.UpdateLimits(200, 400)
	userLimiter.UpdateRequestRate(120)
	userLimiter.UpdateToolRate(120)

	// After updating to 200 RPS with burst 400, a burst of requests should succeed
	for i := 0; i < 50; i++ {
		if !ipLimiter.Allow("10.0.0.1") {
			t.Fatalf("expected Allow=true after UpdateLimits at request %d", i)
		}
	}

	// After updating to 120 RPM (2/sec burst 120), many rapid requests should succeed
	for i := 0; i < 50; i++ {
		if !userLimiter.AllowRequest("testuser") {
			t.Fatalf("expected AllowRequest=true after UpdateRequestRate at request %d", i)
		}
	}

	for i := 0; i < 50; i++ {
		if !userLimiter.AllowToolCall("testuser") {
			t.Fatalf("expected AllowToolCall=true after UpdateToolRate at request %d", i)
		}
	}
}

var _ = It("IT-AF-2820-002 [BR-LOG-002] audits level drift at watcher startup and keeps watching", func(ctx SpecContext) {
	path := filepath.Join(GinkgoT().TempDir(), "config.yaml")
	initial := []byte("logging: {level: INFO}\n")
	Expect(os.WriteFile(path, initial, 0600)).To(Succeed())
	var out logschema.Capture
	cfg, logger, _, err := setupConfigAndLogger(path, &out)
	Expect(err).NotTo(HaveOccurred())

	// The mounted file changes after AF selects its level but before Start reads it.
	Expect(os.WriteFile(path, []byte("logging: {level: DEBUG}\n"), 0600)).To(Succeed())
	auditor := &collectingAuditor{}
	watcher, err := config.NewFileWatcher(path, configReloadCallback(cfg), config.WithAuditor(auditor), config.WithLogger(logger))
	Expect(err).NotTo(HaveOccurred())
	Expect(watcher.Start(ctx)).To(Succeed())
	defer watcher.Stop()

	events := auditor.Events()
	Expect(events).To(HaveLen(1))
	Expect(events[0].Type).To(Equal(audit.EventConfigRejected))
	Expect(events[0].Detail["rejection_reason"]).To(ContainSubstring("logging.level change requires restart"))
	Expect(watcher.GetLastHash()).To(BeEmpty())
	Expect(watcher.GetLastContent()).To(BeEmpty())
	Expect(logger.V(1).Enabled()).To(BeFalse())

	Expect(os.WriteFile(path, initial, 0600)).To(Succeed())
	Eventually(watcher.GetLastContent, 5*time.Second).Should(Equal(initial))
	Expect(auditor.Events()).To(ContainElement(HaveField("Type", audit.EventConfigReloaded)))
	Expect(cfg.Logging.Level).To(Equal("INFO"))
})
