package ratelimit_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/ratelimit"
)

// auditRecorder captures emitted audit events for Detail key-contract cells
// (#2991: the #2043 field-name-mismatch defect class).
type auditRecorder struct {
	events []*audit.Event
}

func (r *auditRecorder) Emit(_ context.Context, e *audit.Event) {
	r.events = append(r.events, e)
}

func TestRateLimitSuite(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "RateLimit Suite")
}

func TestDefaultConfig(t *testing.T) {
	cfg := ratelimit.DefaultConfig()
	if cfg.PerIP.RequestsPerSecond != 10 {
		t.Errorf("expected PerIP.RequestsPerSecond=10, got %f", cfg.PerIP.RequestsPerSecond)
	}
	if cfg.PerUser.MaxConcurrentSessions != 3 {
		t.Errorf("expected MaxConcurrentSessions=3, got %d", cfg.PerUser.MaxConcurrentSessions)
	}
	if cfg.PerUser.ToolCallsPerMinute != 60 {
		t.Errorf("expected ToolCallsPerMinute=60, got %d", cfg.PerUser.ToolCallsPerMinute)
	}
}

func TestNewRateLimitDeniedTotal(t *testing.T) {
	c := ratelimit.NewRateLimitDeniedTotal()
	if c == nil {
		t.Fatal("expected non-nil counter")
	}
}

var _ = Describe("Rate limiting", func() {
	Describe("per-IP", func() {
		It("UT-AF-009-001 allows requests under the burst limit", func() {
			cfg := ratelimit.PerIPConfig{
				RequestsPerSecond: 10,
				Burst:             20,
				CleanupInterval:   time.Minute,
				MaxAge:            5 * time.Minute,
			}
			limiter := ratelimit.NewIPLimiter(cfg)
			defer limiter.Stop()

			for i := 0; i < 15; i++ {
				Expect(limiter.Allow("192.168.1.1")).To(BeTrue(), "request %d should be allowed", i)
			}
		})

		It("UT-AF-009-002 returns 429 with Retry-After when over limit", func() {
			cfg := ratelimit.PerIPConfig{
				RequestsPerSecond: 1,
				Burst:             2,
				CleanupInterval:   time.Minute,
				MaxAge:            5 * time.Minute,
			}
			limiter := ratelimit.NewIPLimiter(cfg)
			defer limiter.Stop()

			handler := ratelimit.PreAuthMiddlewareWithConfig(ratelimit.PreAuthMiddlewareConfig{
				Limiter: limiter,
			})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))

			for i := 0; i < 2; i++ {
				req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
				req.RemoteAddr = "192.168.1.1:1234"
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				Expect(rec.Code).To(Equal(http.StatusOK))
			}

			req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
			req.RemoteAddr = "192.168.1.1:1234"
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			Expect(rec.Code).To(Equal(http.StatusTooManyRequests))
			Expect(rec.Header().Get("Retry-After")).NotTo(BeEmpty(), "Retry-After header must be present")
		})

		It("UT-AF-009-003 isolates rate limit buckets per IP", func() {
			cfg := ratelimit.PerIPConfig{
				RequestsPerSecond: 1,
				Burst:             2,
				CleanupInterval:   time.Minute,
				MaxAge:            5 * time.Minute,
			}
			limiter := ratelimit.NewIPLimiter(cfg)
			defer limiter.Stop()

			for i := 0; i < 3; i++ {
				limiter.Allow("10.0.0.1")
			}
			Expect(limiter.Allow("10.0.0.1")).To(BeFalse(), "IP1 should be rate limited")

			Expect(limiter.Allow("10.0.0.2")).To(BeTrue(), "IP2 should not be affected by IP1's limit")
		})
	})

	Describe("per-user", func() {
		It("UT-AF-009-004 allows requests under the per-user limit", func() {
			cfg := ratelimit.PerUserConfig{
				RequestsPerMinute:     60,
				MaxConcurrentSessions: 3,
				ToolCallsPerMinute:    60,
			}
			limiter := ratelimit.NewUserLimiter(cfg)

			for i := 0; i < 10; i++ {
				Expect(limiter.AllowRequest("alice")).To(BeTrue(), "request %d should be allowed", i)
			}
		})

		It("UT-AF-009-005 returns 429 when over per-user limit", func() {
			cfg := ratelimit.PerUserConfig{
				RequestsPerMinute:     5,
				MaxConcurrentSessions: 3,
				ToolCallsPerMinute:    60,
			}
			limiter := ratelimit.NewUserLimiter(cfg)

			handler := ratelimit.PostAuthMiddlewareWithConfig(ratelimit.PostAuthMiddlewareConfig{
				Limiter: limiter,
			})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))

			for i := 0; i < 5; i++ {
				req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
				ctx := auth.WithUserIdentity(req.Context(), &auth.UserIdentity{Username: "alice"})
				req = req.WithContext(ctx)
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				Expect(rec.Code).To(Equal(http.StatusOK))
			}

			req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
			ctx := auth.WithUserIdentity(req.Context(), &auth.UserIdentity{Username: "alice"})
			req = req.WithContext(ctx)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			Expect(rec.Code).To(Equal(http.StatusTooManyRequests))
		})

		It("UT-AF-009-006 enforces concurrent session limit", func() {
			cfg := ratelimit.PerUserConfig{
				RequestsPerMinute:     60,
				MaxConcurrentSessions: 3,
				ToolCallsPerMinute:    60,
			}
			limiter := ratelimit.NewUserLimiter(cfg)

			for i := 0; i < 3; i++ {
				Expect(limiter.AcquireSession("alice")).To(BeTrue(), "session %d should be granted", i)
			}

			Expect(limiter.AcquireSession("alice")).To(BeFalse(), "4th session should be denied")

			limiter.ReleaseSession("alice")
			Expect(limiter.AcquireSession("alice")).To(BeTrue(), "session should be granted after release")
		})

		It("UT-AF-009-007 enforces tool calls per minute", func() {
			cfg := ratelimit.PerUserConfig{
				RequestsPerMinute:     60,
				MaxConcurrentSessions: 3,
				ToolCallsPerMinute:    5,
			}
			limiter := ratelimit.NewUserLimiter(cfg)

			for i := 0; i < 5; i++ {
				Expect(limiter.AllowToolCall("alice")).To(BeTrue(), "tool call %d should be allowed", i)
			}

			Expect(limiter.AllowToolCall("alice")).To(BeFalse(), "6th tool call should be denied")
		})
	})

	Describe("audit emission Detail keys (#2991, BR-AUDIT-005, AU-3)", func() {
		It("UT-AF-2991-001: per-IP denial emits limit_type=ip with the configured burst as limit_value", func() {
			cfg := ratelimit.PerIPConfig{
				RequestsPerSecond: 1,
				Burst:             2,
				CleanupInterval:   time.Minute,
				MaxAge:            5 * time.Minute,
			}
			limiter := ratelimit.NewIPLimiter(cfg)
			defer limiter.Stop()
			recorder := &auditRecorder{}
			handler := ratelimit.PreAuthMiddlewareWithConfig(ratelimit.PreAuthMiddlewareConfig{
				Limiter: limiter,
				Auditor: recorder,
			})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))

			req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
			req.RemoteAddr = "192.168.1.9:1234"
			for i := 0; i < 3; i++ {
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
			}

			Expect(recorder.events).To(HaveLen(1), "the over-limit request must emit exactly one denial")
			d := recorder.events[0].Detail
			Expect(d["limit_type"]).To(Equal("ip"),
				"#2991 (AU-3): the emitter must write the schema key limit_type so the persisted payload carries the tier")
			Expect(d["limit_value"]).To(Equal("2"),
				"AU-3: the configured burst (the cap actually exceeded) must persist as limit_value")
		})

		It("UT-AF-2991-002: per-user denial emits limit_type=user with the configured rate as limit_value", func() {
			cfg := ratelimit.PerUserConfig{
				RequestsPerMinute:     1,
				MaxConcurrentSessions: 3,
				ToolCallsPerMinute:    60,
			}
			limiter := ratelimit.NewUserLimiter(cfg)
			recorder := &auditRecorder{}
			handler := ratelimit.PostAuthMiddlewareWithConfig(ratelimit.PostAuthMiddlewareConfig{
				Limiter: limiter,
				Auditor: recorder,
			})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))

			for i := 0; i < 2; i++ {
				req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
				ctx := auth.WithUserIdentity(req.Context(), &auth.UserIdentity{Username: "alice"})
				req = req.WithContext(ctx)
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
			}

			Expect(recorder.events).To(HaveLen(1), "the over-limit request must emit exactly one denial")
			d := recorder.events[0].Detail
			Expect(d["limit_type"]).To(Equal("user"),
				"#2991 (AU-3): the emitter must write the schema key limit_type so the persisted payload carries the tier")
			Expect(d["limit_value"]).To(Equal("1"),
				"AU-3: the configured per-minute rate must persist as limit_value")
		})
	})

	Describe("per-provider", func() {
		It("UT-AF-009-008 rate-limits JWKS fetches per provider", func() {
			cfg := ratelimit.PerProviderConfig{
				FetchIntervalSeconds: 1,
			}
			limiter := ratelimit.NewProviderLimiter(cfg)

			Expect(limiter.AllowFetch("https://sso.example.com")).To(BeTrue())

			Expect(limiter.AllowFetch("https://sso.example.com")).To(BeFalse(), "rapid second fetch should be rate limited")

			Expect(limiter.AllowFetch("https://other-sso.example.com")).To(BeTrue())
		})
	})

	Describe("global LLM concurrency", func() {
		It("UT-AF-009-009 limits concurrent LLM work with a semaphore", func() {
			sem := ratelimit.NewLLMSemaphore(2)

			Expect(sem.Acquire()).To(BeTrue())
			Expect(sem.Acquire()).To(BeTrue())

			Expect(sem.Acquire()).To(BeFalse(), "should not exceed max concurrency")

			sem.Release()
			Expect(sem.Acquire()).To(BeTrue(), "should succeed after release")
		})
	})

	Describe("LLM semaphore safety", func() {
		It("UT-AF-009-014 Release does not go negative on double-release", func() {
			sem := ratelimit.NewLLMSemaphore(1)

			Expect(sem.Acquire()).To(BeTrue())
			sem.Release()
			sem.Release() // double release — should not panic or go negative

			Expect(sem.Acquire()).To(BeTrue(), "should still be able to acquire after double-release")
			Expect(sem.Acquire()).To(BeFalse(), "only 1 slot available, already acquired")
		})
	})

	Describe("user limiter eviction", func() {
		It("UT-AF-009-015 evicts stale entries after TTL", func() {
			cfg := ratelimit.PerUserConfig{
				RequestsPerMinute:     100,
				MaxConcurrentSessions: 10,
				ToolCallsPerMinute:    100,
				CleanupInterval:       50 * time.Millisecond,
				MaxAge:                100 * time.Millisecond,
			}
			limiter := ratelimit.NewUserLimiter(cfg)
			defer limiter.Stop()

			Expect(limiter.AllowRequest("alice")).To(BeTrue())
			Expect(limiter.AllowToolCall("bob")).To(BeTrue())

			// Wait for eviction to run
			time.Sleep(250 * time.Millisecond)

			// After eviction, new limiters are created (fresh state)
			Expect(limiter.AllowRequest("alice")).To(BeTrue())
		})

		It("UT-AF-009-016 ReleaseSession does not go negative", func() {
			cfg := ratelimit.PerUserConfig{
				RequestsPerMinute:     100,
				MaxConcurrentSessions: 2,
				ToolCallsPerMinute:    100,
			}
			limiter := ratelimit.NewUserLimiter(cfg)
			defer limiter.Stop()

			Expect(limiter.AcquireSession("alice")).To(BeTrue())
			limiter.ReleaseSession("alice")
			limiter.ReleaseSession("alice") // double release

			// Should still be able to acquire up to max
			Expect(limiter.AcquireSession("alice")).To(BeTrue())
			Expect(limiter.AcquireSession("alice")).To(BeTrue())
			Expect(limiter.AcquireSession("alice")).To(BeFalse(), "max 2 sessions")
		})
	})

	Describe("token budget", func() {
		It("UT-AF-009-010 is disabled when token budget is off but LLM semaphore still works", func() {
			cfg := ratelimit.Config{
				Global: ratelimit.GlobalConfig{
					MaxLLMConcurrency:  10,
					TokenBudgetEnabled: false,
				},
			}

			Expect(cfg.Global.TokenBudgetEnabled).To(BeFalse())

			sem := ratelimit.NewLLMSemaphore(cfg.Global.MaxLLMConcurrency)
			Expect(sem.Acquire()).To(BeTrue())
			sem.Release()
		})
	})

	Describe("configurable limits", func() {
		It("UT-AF-009-011 applies burst and limits from config", func() {
			cfg := ratelimit.Config{
				PerIP: ratelimit.PerIPConfig{
					RequestsPerSecond: 25,
					Burst:             50,
				},
				PerUser: ratelimit.PerUserConfig{
					RequestsPerMinute: 100,
				},
			}

			ipLimiter := ratelimit.NewIPLimiter(cfg.PerIP)
			defer ipLimiter.Stop()

			for i := 0; i < 50; i++ {
				Expect(ipLimiter.Allow("10.0.0.1")).To(BeTrue(), "request %d should pass with burst=50", i)
			}
			Expect(ipLimiter.Allow("10.0.0.1")).To(BeFalse(), "should be limited after burst exhausted")
		})
	})

	Describe("middleware", func() {
		It("UT-AF-009-012 uses the IP tier before authentication", func() {
			cfg := ratelimit.PerIPConfig{
				RequestsPerSecond: 1,
				Burst:             1,
				CleanupInterval:   time.Minute,
				MaxAge:            5 * time.Minute,
			}
			limiter := ratelimit.NewIPLimiter(cfg)
			defer limiter.Stop()

			var callCount atomic.Int32
			handler := ratelimit.PreAuthMiddlewareWithConfig(ratelimit.PreAuthMiddlewareConfig{
				Limiter: limiter,
			})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				callCount.Add(1)
				w.WriteHeader(http.StatusOK)
			}))

			for range 3 {
				req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
				req.RemoteAddr = "10.0.0.1:5000"
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
			}

			Expect(callCount.Load()).To(Equal(int32(1)), "only 1 request should reach handler")
		})

		It("UT-AF-009-013 uses the user tier after authentication", func() {
			cfg := ratelimit.PerUserConfig{
				RequestsPerMinute:     2,
				MaxConcurrentSessions: 10,
				ToolCallsPerMinute:    60,
			}
			limiter := ratelimit.NewUserLimiter(cfg)

			var callCount atomic.Int32
			handler := ratelimit.PostAuthMiddlewareWithConfig(ratelimit.PostAuthMiddlewareConfig{
				Limiter: limiter,
			})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				callCount.Add(1)
				w.WriteHeader(http.StatusOK)
			}))

			for range 4 {
				req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
				ctx := auth.WithUserIdentity(req.Context(), &auth.UserIdentity{Username: "bob"})
				req = req.WithContext(ctx)
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
			}

			Expect(callCount.Load()).To(Equal(int32(2)), "only 2 requests should reach handler for bob")
		})
	})
})
