package config

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
)

// BR-AUDIT-005 (#2994 Slice 1): config.reloaded must carry changed_keys —
// audit.buildConfigReloadedPayload reads it (detailStrSlice) and without the
// key the field persists empty (SOC2 CC7.2, FedRAMP AU-2/AU-3, ASVS v5.0.0
// V16.2.1/V16.2.4/V16.5.3). The sibling #2285 CA-cert watcher already
// writes changed_keys ("ca_cert").
type hotreloadAuditSpy struct {
	mu     sync.Mutex
	events []*audit.Event
}

func (s *hotreloadAuditSpy) Emit(_ context.Context, event *audit.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, event)
}

func (s *hotreloadAuditSpy) reloaded() []*audit.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*audit.Event
	for _, e := range s.events {
		if e.Type == audit.EventConfigReloaded {
			out = append(out, e)
		}
	}
	return out
}

var _ = Describe("config.reloaded detail keys (#2994)", func() {
	It("UT-AF-2994-009: initial load writes changed_keys = file base name", func() {
		dir := GinkgoT().TempDir()
		cfgPath := filepath.Join(dir, "policy-config-2994.yaml")
		Expect(os.WriteFile(cfgPath, []byte("logging:\n  level: DEBUG\n"), 0o644)).To(Succeed())

		spy := &hotreloadAuditSpy{}
		w, err := NewFileWatcher(cfgPath, func([]byte) error { return nil }, WithAuditor(spy))
		Expect(err).NotTo(HaveOccurred())
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		Expect(w.Start(ctx)).To(Succeed())
		defer w.Stop()

		events := spy.reloaded()
		Expect(events).To(HaveLen(1))
		Expect(events[0].Detail["changed_keys"]).To(Equal("policy-config-2994.yaml"),
			"BR-AUDIT-005/AU-3: buildConfigReloadedPayload reads changed_keys; without it the field persists empty")
		Expect(events[0].Detail["trigger"]).To(Equal("initial_load"))
	})

	It("UT-AF-2994-010: validate-only reload writes changed_keys = file base name", func() {
		dir := GinkgoT().TempDir()
		cfgPath := filepath.Join(dir, "policy-config-2994b.yaml")
		Expect(os.WriteFile(cfgPath, []byte("logging:\n  level: DEBUG\n"), 0o644)).To(Succeed())

		spy := &hotreloadAuditSpy{}
		w, err := NewFileWatcher(cfgPath, func([]byte) error { return nil }, WithAuditor(spy))
		Expect(err).NotTo(HaveOccurred())
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		Expect(w.Start(ctx)).To(Succeed())
		defer w.Stop()

		Expect(os.WriteFile(cfgPath, []byte("logging:\n  level: INFO\n"), 0o644)).To(Succeed())

		Eventually(func(g Gomega) {
			events := spy.reloaded()
			g.Expect(events).To(HaveLen(2), "initial_load plus one validated reload")
			g.Expect(events[1].Detail["changed_keys"]).To(Equal("policy-config-2994b.yaml"))
			g.Expect(events[1].Detail).To(HaveKey("config_version"))
		}, "5s", "100ms").Should(Succeed())
	})
})
