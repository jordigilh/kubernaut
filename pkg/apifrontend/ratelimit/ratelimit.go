package ratelimit

import (
	"math"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/time/rate"

	"github.com/jordigilh/kubernaut/pkg/apifrontend/audit"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/auth"
	"github.com/jordigilh/kubernaut/pkg/apifrontend/httputil"
)

// IPLimiter provides per-IP token bucket rate limiting (pre-authentication tier).
type IPLimiter struct {
	mu       sync.Mutex
	limiters map[string]*ipEntry
	cfg      PerIPConfig
	stopCh   chan struct{}
	stopOnce sync.Once
}

// burstSnapshot returns the configured burst as the audit limit_value,
// under the lock so emission cannot race UpdateLimits (OCR #2991 round 1).
func (l *IPLimiter) burstSnapshot() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strconv.Itoa(l.cfg.Burst)
}

type ipEntry struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

// NewIPLimiter creates a per-IP rate limiter and starts background eviction.
func NewIPLimiter(cfg PerIPConfig) *IPLimiter {
	if cfg.CleanupInterval <= 0 {
		cfg.CleanupInterval = 5 * time.Minute
	}
	if cfg.MaxAge <= 0 {
		cfg.MaxAge = 10 * time.Minute
	}
	l := &IPLimiter{
		limiters: make(map[string]*ipEntry),
		cfg:      cfg,
		stopCh:   make(chan struct{}),
	}
	go l.cleanup()
	return l
}

// Allow checks if the given IP is within its rate limit.
func (l *IPLimiter) Allow(ip string) bool {
	l.mu.Lock()
	entry, ok := l.limiters[ip]
	if !ok {
		entry = &ipEntry{
			limiter: rate.NewLimiter(rate.Limit(l.cfg.RequestsPerSecond), l.cfg.Burst),
		}
		l.limiters[ip] = entry
	}
	entry.lastSeen = time.Now()
	l.mu.Unlock()

	return entry.limiter.Allow()
}

// UpdateLimits adjusts the rate and burst for all existing and future IP entries.
func (l *IPLimiter) UpdateLimits(rps float64, burst int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.cfg.RequestsPerSecond = rps
	l.cfg.Burst = burst
	for _, entry := range l.limiters {
		entry.limiter.SetLimit(rate.Limit(rps))
		entry.limiter.SetBurst(burst)
	}
}

// Stop halts the background cleanup goroutine.
func (l *IPLimiter) Stop() {
	l.stopOnce.Do(func() { close(l.stopCh) })
}

func (l *IPLimiter) cleanup() {
	ticker := time.NewTicker(l.cfg.CleanupInterval)
	defer ticker.Stop()
	for {
		select {
		case <-l.stopCh:
			return
		case <-ticker.C:
			l.mu.Lock()
			cutoff := time.Now().Add(-l.cfg.MaxAge)
			for ip, entry := range l.limiters {
				if entry.lastSeen.Before(cutoff) {
					delete(l.limiters, ip)
				}
			}
			l.mu.Unlock()
		}
	}
}

// UserLimiter provides per-user rate limiting (post-authentication tier).
type UserLimiter struct {
	cfg      PerUserConfig
	mu       sync.Mutex
	requests map[string]*userEntry
	sessions map[string]*userEntry
	tools    map[string]*userEntry
	stopCh   chan struct{}
	stopOnce sync.Once
}

// requestRateSnapshot returns the configured per-minute request rate as
// the audit limit_value, under the lock so emission cannot race
// UpdateRequestRate (OCR #2991 round 1).
func (l *UserLimiter) requestRateSnapshot() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strconv.Itoa(l.cfg.RequestsPerMinute)
}

// toolCallsSnapshot returns the configured per-minute tool-call rate as
// the audit limit_value for the a2a_tool tier, under the lock (OCR #2991
// round 2 — parity with requestRateSnapshot). Exported: consumed by the
// agent package's A2A guard emitter.
func (l *UserLimiter) ToolCallsSnapshot() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strconv.Itoa(l.cfg.ToolCallsPerMinute)
}

// SessionCapSnapshot returns the configured concurrent-session cap as the
// audit limit_value for the user_session tier, under the lock (OCR #2991
// round 2 — parity with requestRateSnapshot). Exported: consumed by the
// tools package's session-cap emitter.
func (l *UserLimiter) SessionCapSnapshot() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strconv.Itoa(l.cfg.MaxConcurrentSessions)
}

type userEntry struct {
	limiter  *rate.Limiter
	counter  *atomic.Int32
	lastSeen time.Time
}

// NewUserLimiter creates a per-user rate limiter with background eviction.
func NewUserLimiter(cfg PerUserConfig) *UserLimiter {
	if cfg.CleanupInterval <= 0 {
		cfg.CleanupInterval = 5 * time.Minute
	}
	if cfg.MaxAge <= 0 {
		cfg.MaxAge = 10 * time.Minute
	}
	l := &UserLimiter{
		cfg:      cfg,
		requests: make(map[string]*userEntry),
		sessions: make(map[string]*userEntry),
		tools:    make(map[string]*userEntry),
		stopCh:   make(chan struct{}),
	}
	go l.cleanup()
	return l
}

// UpdateRequestRate adjusts the per-user request rate limit for all entries.
func (l *UserLimiter) UpdateRequestRate(requestsPerMinute int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.cfg.RequestsPerMinute = requestsPerMinute
	rps := rate.Limit(float64(requestsPerMinute) / 60.0)
	for _, e := range l.requests {
		e.limiter.SetLimit(rps)
		e.limiter.SetBurst(requestsPerMinute)
	}
}

// UpdateToolRate adjusts the per-user tool call rate limit for all entries.
func (l *UserLimiter) UpdateToolRate(toolCallsPerMinute int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.cfg.ToolCallsPerMinute = toolCallsPerMinute
	rps := rate.Limit(float64(toolCallsPerMinute) / 60.0)
	for _, e := range l.tools {
		e.limiter.SetLimit(rps)
		e.limiter.SetBurst(toolCallsPerMinute)
	}
}

// Stop halts the background cleanup goroutine.
func (l *UserLimiter) Stop() {
	l.stopOnce.Do(func() { close(l.stopCh) })
}

func (l *UserLimiter) cleanup() {
	ticker := time.NewTicker(l.cfg.CleanupInterval)
	defer ticker.Stop()
	for {
		select {
		case <-l.stopCh:
			return
		case <-ticker.C:
			l.evictStale()
		}
	}
}

// evictStale removes entries from requests/sessions/tools that have not been
// seen since cutoff (session entries are only evicted once their concurrent
// counter has drained to zero, to avoid dropping an in-flight slot).
func (l *UserLimiter) evictStale() {
	l.mu.Lock()
	defer l.mu.Unlock()

	cutoff := time.Now().Add(-l.cfg.MaxAge)
	for k, e := range l.requests {
		if e.lastSeen.Before(cutoff) {
			delete(l.requests, k)
		}
	}
	for k, e := range l.sessions {
		if e.lastSeen.Before(cutoff) && (e.counter == nil || e.counter.Load() == 0) {
			delete(l.sessions, k)
		}
	}
	for k, e := range l.tools {
		if e.lastSeen.Before(cutoff) {
			delete(l.tools, k)
		}
	}
}

// AllowRequest checks if the user is within their per-minute request rate limit.
func (l *UserLimiter) AllowRequest(username string) bool {
	l.mu.Lock()
	e, ok := l.requests[username]
	if !ok {
		e = &userEntry{
			limiter: rate.NewLimiter(rate.Limit(float64(l.cfg.RequestsPerMinute)/60.0), l.cfg.RequestsPerMinute),
		}
		l.requests[username] = e
	}
	e.lastSeen = time.Now()
	l.mu.Unlock()

	return e.limiter.Allow()
}

// AcquireSession attempts to acquire a concurrent session slot for the user.
func (l *UserLimiter) AcquireSession(username string) bool {
	l.mu.Lock()
	e, ok := l.sessions[username]
	if !ok {
		e = &userEntry{counter: &atomic.Int32{}}
		l.sessions[username] = e
	}
	e.lastSeen = time.Now()
	l.mu.Unlock()

	for {
		current := e.counter.Load()
		if int(current) >= l.cfg.MaxConcurrentSessions {
			return false
		}
		if e.counter.CompareAndSwap(current, current+1) {
			return true
		}
	}
}

// ReleaseSession releases a concurrent session slot for the user.
func (l *UserLimiter) ReleaseSession(username string) {
	l.mu.Lock()
	e, ok := l.sessions[username]
	l.mu.Unlock()

	if ok {
		for {
			current := e.counter.Load()
			if current <= 0 {
				return
			}
			if e.counter.CompareAndSwap(current, current-1) {
				return
			}
		}
	}
}

// AllowToolCall checks if the user is within their per-minute tool call rate limit.
func (l *UserLimiter) AllowToolCall(username string) bool {
	l.mu.Lock()
	e, ok := l.tools[username]
	if !ok {
		e = &userEntry{
			limiter: rate.NewLimiter(rate.Limit(float64(l.cfg.ToolCallsPerMinute)/60.0), l.cfg.ToolCallsPerMinute),
		}
		l.tools[username] = e
	}
	e.lastSeen = time.Now()
	l.mu.Unlock()

	return e.limiter.Allow()
}

// ProviderLimiter limits JWKS fetch rate per OIDC provider.
// Wired into the middleware chain in PR6 (A2A handler).
type ProviderLimiter struct {
	mu        sync.Mutex
	lastFetch map[string]time.Time
	interval  time.Duration
}

// NewProviderLimiter creates a per-provider rate limiter.
func NewProviderLimiter(cfg PerProviderConfig) *ProviderLimiter {
	return &ProviderLimiter{
		lastFetch: make(map[string]time.Time),
		interval:  time.Duration(cfg.FetchIntervalSeconds) * time.Second,
	}
}

// AllowFetch checks if a JWKS fetch is allowed for the provider.
func (l *ProviderLimiter) AllowFetch(provider string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	last, ok := l.lastFetch[provider]
	if ok && time.Since(last) < l.interval {
		return false
	}
	l.lastFetch[provider] = time.Now()
	return true
}

// LLMSemaphore limits global LLM concurrency.
// Wired into the middleware chain in PR6 (A2A handler).
type LLMSemaphore struct {
	max     int32
	current atomic.Int32
}

// NewLLMSemaphore creates a semaphore with the given max concurrent slots.
func NewLLMSemaphore(maxSlots int) *LLMSemaphore {
	if maxSlots <= 0 || maxSlots > math.MaxInt32 {
		maxSlots = math.MaxInt32
	}
	return &LLMSemaphore{max: int32(maxSlots)} // #nosec G115 -- bounds checked above
}

// Acquire attempts to acquire a semaphore slot. Returns false if at capacity.
func (s *LLMSemaphore) Acquire() bool {
	for {
		current := s.current.Load()
		if current >= s.max {
			return false
		}
		if s.current.CompareAndSwap(current, current+1) {
			return true
		}
	}
}

// Release releases a semaphore slot. Safe against double-release (floor at 0).
func (s *LLMSemaphore) Release() {
	for {
		current := s.current.Load()
		if current <= 0 {
			return
		}
		if s.current.CompareAndSwap(current, current-1) {
			return
		}
	}
}

// NewRateLimitDeniedTotal creates a fresh rate limit denied counter.
// Call this from the metrics registry to avoid package-level state.
func NewRateLimitDeniedTotal() *prometheus.CounterVec {
	return prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "af",
		Name:      "ratelimit_denied_total",
		Help:      "Total rate limit denials by tier and reason.",
	}, []string{"tier", "reason"})
}

// PreAuthMiddlewareConfig holds dependencies for pre-auth rate limiting.
type PreAuthMiddlewareConfig struct {
	Limiter *IPLimiter
	Auditor audit.Emitter
	Metrics *prometheus.CounterVec
}

// PreAuthMiddlewareWithConfig returns pre-auth rate limiting middleware with audit support.
// Returns RFC 7807 429 with Retry-After header when rate limit is exceeded.
func PreAuthMiddlewareWithConfig(cfg PreAuthMiddlewareConfig) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ip := httputil.ExtractClientIP(r)
			if !cfg.Limiter.Allow(ip) {
				retryAfter := int(1.0 / cfg.Limiter.cfg.RequestsPerSecond)
				if retryAfter < 1 {
					retryAfter = 1
				}
				if cfg.Metrics != nil {
					cfg.Metrics.WithLabelValues("ip", "burst_exceeded").Inc()
				}
				if cfg.Auditor != nil {
					cfg.Auditor.Emit(r.Context(), &audit.Event{
						Type:     audit.EventRateLimitDenied,
						SourceIP: ip,
						// #2991 (AU-3): schema keys — limit_type is the wire
						// contract; burst is the cap actually exceeded.
						Detail: map[string]string{
							"limit_type":  "ip",
							"limit_value": cfg.Limiter.burstSnapshot(),
						},
					})
				}
				w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
				httputil.WriteProblem(w, http.StatusTooManyRequests,
					"Rate Limit Exceeded", "Too many requests from your IP address. Please retry later.")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// PostAuthMiddlewareConfig holds dependencies for post-auth rate limiting.
type PostAuthMiddlewareConfig struct {
	Limiter *UserLimiter
	Auditor audit.Emitter
	Metrics *prometheus.CounterVec
}

// PostAuthMiddlewareWithConfig returns post-auth rate limiting middleware with audit support.
// Reads UserIdentity from context (set by JWT middleware).
func PostAuthMiddlewareWithConfig(cfg PostAuthMiddlewareConfig) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			identity := auth.UserIdentityFromContext(r.Context())
			if identity == nil {
				next.ServeHTTP(w, r)
				return
			}

			if !cfg.Limiter.AllowRequest(identity.Username) {
				if cfg.Metrics != nil {
					cfg.Metrics.WithLabelValues("user", "request_rate").Inc()
				}
				if cfg.Auditor != nil {
					cfg.Auditor.Emit(r.Context(), &audit.Event{
						Type:     audit.EventRateLimitDenied,
						UserID:   identity.Username,
						SourceIP: httputil.ExtractClientIP(r),
						// #2991 (AU-3): schema keys — limit_type is the wire
						// contract; the per-minute rate is the configured limit.
						Detail: map[string]string{
							"limit_type":  "user",
							"limit_value": cfg.Limiter.requestRateSnapshot(),
						},
					})
				}
				w.Header().Set("Retry-After", "1")
				httputil.WriteProblem(w, http.StatusTooManyRequests,
					"Rate Limit Exceeded", "You have exceeded your request rate limit. Please retry later.")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
